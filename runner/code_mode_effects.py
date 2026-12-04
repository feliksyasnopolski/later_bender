"""Durable evidence for the built-in Code Mode dispatch paths."""

import hmac
import json
import os
import re
import secrets
import tempfile
import time


MAX_EFFECTS = 128  # Per retained cell, including pre-dispatch failures.
PAGE_SIZE = 6
EFFECT_ID = r"EFF-[a-f0-9]{24}"
DIGEST = r"[a-f0-9]{64}"
METHODS = ("GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE", "<custom>")
PROTOCOLS = ("http:", "https:", "data:", "blob:", "other:")
CORRELATIONS = {"request-id": "x-request-id", "idempotency-key": "idempotency-key"}
RESPONSE_ID = r"(?:[0-9]{1,20}|[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12})"
SIGNALS = ("SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE", "SIGKILL",
           "SIGUSR1", "SIGSEGV", "SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM", "SIGSTKFLT", "SIGCHLD", "SIGCONT",
           "SIGSTOP", "SIGTSTP", "SIGTTIN", "SIGTTOU", "SIGURG", "SIGXCPU", "SIGXFSZ", "SIGVTALRM", "SIGPROF",
           "SIGWINCH", "SIGIO", "SIGPWR", "SIGSYS", "other")
OBSERVATIONS = {
    "not_dispatched": ("cancelled_before_call", "spawn_failed", "dns_failed", "invalid_invocation"),
    "unknown": ("abort", "timeout", "transport_error", "shell_error", "unverified_response"),
    "response_observed": (), "local_response_observed": (), "process_exit_observed": (),
}


def matches(pattern, value):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


class Effects:
    def __init__(self, storage, sync_directory):
        path = storage / "effect-fingerprint.key"
        if not path.exists():
            # Publish only a complete key. Keep it separate from DB exports.
            with tempfile.NamedTemporaryFile(dir=storage) as temp:
                temp.write(secrets.token_bytes(32))
                temp.flush()
                os.fsync(temp.fileno())
                try:
                    os.link(temp.name, path)
                except FileExistsError:
                    pass
        sync_directory(storage)
        self.key = path.read_bytes()
        if len(self.key) != 32:
            raise RuntimeError("Invalid Code Mode effect fingerprint key")

    def setup(self, db):
        db.executescript("""
            CREATE TABLE IF NOT EXISTS code_effects (
                ordinal INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
                cell TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL, intent TEXT NOT NULL,
                intent_at REAL NOT NULL, granted_at REAL, attempted_at REAL,
                attempts INTEGER NOT NULL DEFAULT 0, correlated_attempts INTEGER NOT NULL DEFAULT 0,
                observed_at REAL, observation TEXT, state TEXT NOT NULL DEFAULT 'not_dispatched', reconciliation TEXT,
                UNIQUE(cell, seq)
            );
        """)

    def fingerprint(self, cell, scope, value):
        if not matches(DIGEST, value):
            raise ValueError("invalid_effect_fingerprint")
        return hmac.digest(self.key, f"{cell['workspace']}:{scope}:{value}".encode(), "sha256").hex()

    def intent(self, db, worker, cell, message):
        seq, kind, metadata = message["seq"], message["kind"], message["intent"]
        if type(seq) is not int or not 1 <= seq <= 2**31 - 1:
            raise ValueError("invalid_effect_sequence")
        id = cell["id"]
        reply = {"type": "effect_grant", "id": id, "seq": seq}
        if db.execute("SELECT 1 FROM code_effects WHERE cell=? AND seq=?", (id, seq)).fetchone():
            return  # A duplicate cannot get a second grant.
        if db.execute("SELECT count(*) FROM code_effects WHERE cell=?", (id,)).fetchone()[0] >= MAX_EFFECTS:
            worker.enqueue({**reply, "error": "Effect limit reached; no operation was dispatched"})
            return
        if kind == "sh":
            cwd = metadata["cwd"]
            if cwd not in ("workspace", "session", "shared", "other") or type(metadata["capture"]) is not bool:
                raise ValueError("invalid_shell_effect")
            intent = {"argv": ["/bin/bash", "-c", "<redacted>"], "cwd": cwd, "capture": metadata["capture"]}
            for name in ("command", "cwd", "environment"):
                intent[f"{name}_fingerprint"] = self.fingerprint(cell, name, metadata[f"{name}_digest"])
            intent["correlation"] = {"kind": "child_environment", "variable": "LB_EFFECT_ID"}
        elif kind == "fetch":
            method, protocol = metadata["method"], metadata["protocol"]
            correlation, response_id = metadata.get("correlation"), metadata.get("response_id_header")
            if (method not in METHODS or protocol not in PROTOCOLS or correlation not in (None, *CORRELATIONS)
                    or response_id not in (None, "x-request-id", "x-resource-id")):
                raise ValueError("invalid_fetch_effect")
            intent = {"method": method, "url": f"{protocol}<redacted>"}
            intent["request_fingerprint"] = self.fingerprint(cell, "request", metadata["request_digest"])
            if correlation:
                intent["correlation"] = {"kind": correlation, "header": CORRELATIONS[correlation]}
            if response_id:
                intent["response_id_header"] = response_id
        else:
            raise ValueError("invalid_effect_kind")
        effect = "EFF-" + secrets.token_hex(12)
        with db:
            db.execute("INSERT INTO code_effects (id,cell,seq,kind,intent,intent_at) VALUES (?,?,?,?,?,?)",
                       (effect, id, seq, kind, json.dumps(intent), time.time()))
        now = time.time()
        allowed = not worker.broken and cell["cancel_requested"] is None and (not cell["deadline"] or now < cell["deadline"])
        with db:
            if allowed:
                db.execute("UPDATE code_effects SET granted_at=?, state='unknown' WHERE id=?", (now, effect))
            else:
                db.execute("UPDATE code_effects SET observed_at=?, observation=? WHERE id=?",
                           (now, '{"reason":"cancelled_before_call"}', effect))
        # A lost grant is ambiguous. The worker must never dispatch without it.
        worker.enqueue({**reply, "effect": effect} if allowed else {**reply, "error": "Cell stopped before effect dispatch"})

    def event(self, db, worker, cell, message):
        effect = db.execute("SELECT * FROM code_effects WHERE id=? AND cell=? AND granted_at IS NOT NULL",
                            (message["effect"], cell["id"])).fetchone()
        if not effect or effect["observed_at"] is not None:
            return
        if message["type"] == "effect_attempt":
            correlated = message.get("correlated") is True and "correlation" in json.loads(effect["intent"])
            with db:
                db.execute("""UPDATE code_effects SET attempted_at=COALESCE(attempted_at,?), attempts=attempts+1,
                              correlated_attempts=correlated_attempts+? WHERE id=?""", (time.time(), correlated, effect["id"]))
            return
        state = message["state"]
        if state not in OBSERVATIONS:
            raise ValueError("invalid_effect_observation")
        observation = {}
        if OBSERVATIONS[state]:
            reason = message["reason"]
            if reason not in OBSERVATIONS[state] or (state == "not_dispatched" and effect["attempts"]):
                raise ValueError("invalid_effect_reason")
            observation["reason"] = reason
        if state == "process_exit_observed":
            code, signal = message["exit_code"], message["signal"]
            if effect["kind"] != "sh" or (code is not None and (type(code) is not int or not 0 <= code <= 255)):
                raise ValueError("invalid_shell_observation")
            observation.update(exit_code=code, signal=signal if signal in (None, *SIGNALS) else "other")
        elif state in ("response_observed", "local_response_observed"):
            status = message["status"]
            if effect["kind"] != "fetch" or type(status) is not int or not 0 <= status <= 599:
                raise ValueError("invalid_fetch_observation")
            observation["status"] = status
            remote_id = message.get("response_id")
            if matches(RESPONSE_ID, remote_id) and "response_id_header" in json.loads(effect["intent"]):
                observation["response_id"] = remote_id
        prior = message.get("last_http_status")
        if effect["kind"] == "fetch" and type(prior) is int and 100 <= prior <= 599:
            observation["last_http_status"] = prior
        with db:
            db.execute("UPDATE code_effects SET state=?, observation=?, observed_at=? WHERE id=?",
                       (state, json.dumps(observation), time.time(), effect["id"]))
        worker.enqueue({"type": "effect_observed", "id": cell["id"], "effect": effect["id"]})

    def inspect(self, db, workspace, session, cell, payload):
        scope, args = "c.workspace=? AND c.session=?", [workspace, session]
        if cell:
            scope += " AND c.id=?"
            args.append(cell)
        reconciliation = payload.get("reconciliation")
        if reconciliation is not None:
            if not isinstance(reconciliation, dict):
                raise ValueError("invalid_effect_query")
            effect, result, note = (reconciliation.get(key) for key in ("effect", "result", "note_id"))
            if not matches(EFFECT_ID, effect) or result not in ("confirmed_effect", "confirmed_no_effect", "inconclusive") or type(note) is not int or not 0 < note < 2**53:
                raise ValueError("invalid_effect_query")
            scope += " AND e.id=?"
            args.append(effect)
            with db:
                updated = db.execute(f"""UPDATE code_effects SET reconciliation=? WHERE id IN (
                    SELECT e.id FROM code_effects e JOIN code_cells c ON e.cell=c.id WHERE {scope})""",
                    (json.dumps({"reported_result": result, "note_id": note, "reported_at": time.time()}), *args)).rowcount
            if not updated:
                raise ValueError("effect_not_found")
        else:
            before, all_effects = payload.get("before"), payload.get("all_effects", False)
            if type(all_effects) is not bool or before is not None and not matches(EFFECT_ID, before):
                raise ValueError("invalid_effect_query")
            if before is not None:
                cursor = db.execute(f"""SELECT e.ordinal FROM code_effects e JOIN code_cells c ON e.cell=c.id
                                        WHERE {scope} AND e.id=?""", (*args, before)).fetchone()
                if cursor is None:
                    raise ValueError("effect_not_found")
                scope += " AND e.ordinal<?"
                args.append(cursor["ordinal"])
            if not all_effects:
                scope += " AND e.state='unknown' AND COALESCE(json_extract(e.reconciliation, '$.reported_result'), 'inconclusive')='inconclusive'"
        rows = db.execute(f"""
            SELECT e.*, c.epoch FROM code_effects e JOIN code_cells c ON e.cell=c.id
            WHERE {scope} ORDER BY e.ordinal DESC LIMIT ?
        """, (*args, PAGE_SIZE + 1)).fetchall()
        effects = []
        for row in rows[:PAGE_SIZE]:
            item = {key: row[key] for key in ("id", "cell", "epoch", "kind", "state", "intent_at", "granted_at",
                                              "attempted_at", "attempts", "correlated_attempts", "observed_at")}
            for key in ("intent", "observation", "reconciliation"):
                if row[key]:
                    item[key] = json.loads(row[key])
            if row["kind"] == "sh":
                item["streams"] = {"cell": row["cell"], "effect": row["id"]}
            effects.append(item)
        result = {"session": session, "effects": effects}
        if len(rows) > PAGE_SIZE:
            result["next_before"] = rows[PAGE_SIZE - 1]["id"]
        return result
