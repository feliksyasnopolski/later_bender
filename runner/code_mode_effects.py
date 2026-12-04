"""Durable evidence for the built-in Code Mode dispatch paths."""

import hmac
import json
import os
import re
import secrets
import tempfile
import time


MAX_EFFECTS = 128  # Per retained cell, including pre-dispatch failures.
MAX_PROTECTED_WORKSPACE = 1024
MAX_PROTECTED_GENERATION = 256
PAGE_SIZE = 6
EFFECT_ID = r"EFF-[a-f0-9]{24}"
GENERATION = r"[a-f0-9]{32}"
CURSOR = r"EFC-([a-f0-9]{24})-([a-f0-9]{32})-([a-f0-9]{32})"
UNINSTRUMENTED = "Raw network calls and subprocess/transitive shell effects are not tracked."
UNRESOLVED = "COALESCE(json_extract(e.reconciliation, '$.reported_result'), 'inconclusive') = 'inconclusive'"
# An early disposition cannot release a live operation's reservation before its
# observation. An interrupted, ungranted intent only reserves in its own epoch.
PROTECTED = f"""(e.state='unknown' AND {UNRESOLVED} OR e.observed_at IS NULL AND EXISTS (
    SELECT 1 FROM code_sessions s WHERE s.workspace=e.workspace AND s.session=e.session
    AND s.generation=e.generation AND s.epoch=e.epoch))"""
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
        self.storage = storage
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
        # Backfill in place: effect IDs, order, and original evidence stay intact.
        # Readers must never see a partially attributed ledger after a restart.
        with db:
            db.execute("BEGIN IMMEDIATE")
            for sql in (
                """CREATE TABLE IF NOT EXISTS code_effect_workspaces (
                    workspace TEXT PRIMARY KEY, cell_seq INTEGER NOT NULL,
                    tracked_at REAL, tracked_seq INTEGER, pruned_count INTEGER)""",
                """CREATE TABLE IF NOT EXISTS code_effect_generations (
                    workspace TEXT NOT NULL, session TEXT NOT NULL, generation TEXT NOT NULL,
                    tracked_at REAL, tracked_seq INTEGER, pruned_count INTEGER,
                    PRIMARY KEY (workspace, session, generation))""",
            ):
                db.execute(sql)
            if not any(row["name"] == "generation" for row in db.execute("PRAGMA table_info(code_effects)")):
                for table, columns in (
                    ("code_sessions", ("generation TEXT",)),
                    ("code_cells", ("generation TEXT", "cell_seq INTEGER", "effects_refused INTEGER NOT NULL DEFAULT 0")),
                    ("code_effects", ("workspace TEXT", "session TEXT", "generation TEXT", "epoch INTEGER",
                                      "cell_seq INTEGER", "last_attempt_at REAL", "late_after_eviction INTEGER NOT NULL DEFAULT 0")),
                ):
                    for column in columns:
                        db.execute(f"ALTER TABLE {table} ADD COLUMN {column}")
                db.execute("UPDATE code_sessions SET generation=lower(hex(randomblob(16)))")
                db.execute("""UPDATE code_cells SET generation=(SELECT s.generation FROM code_sessions s
                              WHERE s.workspace=code_cells.workspace AND s.session=code_cells.session), cell_seq=rowid""")
                db.execute("""UPDATE code_effects SET (workspace,session,generation,epoch,cell_seq)=(
                              SELECT c.workspace,c.session,c.generation,c.epoch,c.cell_seq
                              FROM code_cells c WHERE c.id=code_effects.cell)""")
                if db.execute("SELECT 1 FROM code_effects WHERE generation IS NULL LIMIT 1").fetchone():
                    raise RuntimeError("Cannot attribute retained Code Mode effect evidence")
                db.execute("""INSERT INTO code_effect_workspaces (workspace,cell_seq)
                              SELECT workspace, COALESCE(MAX(cell_seq),0) FROM code_sessions
                              LEFT JOIN code_cells USING (workspace,session) GROUP BY workspace""")
                db.execute("""INSERT INTO code_effect_generations (workspace,session,generation)
                              SELECT workspace,session,generation FROM code_sessions""")
            db.execute("CREATE INDEX IF NOT EXISTS code_effect_workspace_order ON code_effects (workspace, ordinal)")
            db.execute("""CREATE INDEX IF NOT EXISTS code_effect_generation_order
                          ON code_effects (workspace,session,generation,ordinal)""")
            db.execute("""CREATE INDEX IF NOT EXISTS code_effect_reservations ON code_effects (workspace,generation)
                          WHERE state='unknown' OR observed_at IS NULL""")

    def admit_cell(self, db, workspace, session, generation, now):
        seq = db.execute("""INSERT INTO code_effect_workspaces VALUES (?,1,?,1,0)
                            ON CONFLICT(workspace) DO UPDATE SET cell_seq=cell_seq+1,
                            tracked_at=COALESCE(tracked_at,excluded.tracked_at),
                            tracked_seq=COALESCE(tracked_seq,cell_seq+1) RETURNING cell_seq""", (workspace, now)).fetchone()[0]
        db.execute("""INSERT INTO code_effect_generations VALUES (?,?,?,?,?,0)
                      ON CONFLICT(workspace,session,generation) DO UPDATE SET
                      tracked_at=COALESCE(tracked_at,excluded.tracked_at), tracked_seq=COALESCE(tracked_seq,excluded.tracked_seq)""",
                   (workspace, session, generation, now, seq))
        return seq

    def prune(self, db, workspace, victims):
        # Detached settled rows (e.g. a late observation or disposition) are
        # readable until the next admission. Never remove an active reservation.
        db.execute(f"""DELETE FROM code_effects AS e WHERE e.workspace=? AND NOT {PROTECTED}
                       AND NOT EXISTS (SELECT 1 FROM code_cells c WHERE c.id=e.cell)""", (workspace,))
        for cell in victims:
            db.execute(f"DELETE FROM code_effects AS e WHERE e.cell=? AND NOT {PROTECTED}", (cell,))
            db.execute("""UPDATE code_effect_generations SET pruned_count=pruned_count+1
                          WHERE workspace=? AND (session,generation)=(SELECT session,generation FROM code_cells WHERE id=?)""",
                       (workspace, cell))
        db.execute("UPDATE code_effect_workspaces SET pruned_count=pruned_count+? WHERE workspace=?", (len(victims), workspace))

    def prune_generations(self, db, workspace):
        db.execute("""DELETE FROM code_effect_generations AS g WHERE g.workspace=? AND NOT EXISTS (
                      SELECT 1 FROM code_sessions s WHERE s.workspace=g.workspace AND s.session=g.session AND s.generation=g.generation)
                      AND NOT EXISTS (SELECT 1 FROM code_effects e WHERE e.workspace=g.workspace AND e.session=g.session
                                      AND e.generation=g.generation)""", (workspace,))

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
            db.execute("BEGIN IMMEDIATE")
            if db.execute("SELECT count(*) FROM code_effects WHERE cell=?", (id,)).fetchone()[0] >= MAX_EFFECTS:
                scope = "cell"
            else:
                total, generation = db.execute(f"""SELECT count(*), count(CASE WHEN e.generation=? THEN 1 END)
                    FROM code_effects e WHERE e.workspace=? AND (e.state='unknown' OR e.observed_at IS NULL)
                    AND {PROTECTED}""", (cell["generation"], cell["workspace"])).fetchone()
                scope = ("workspace" if total >= MAX_PROTECTED_WORKSPACE else
                         "generation" if generation >= MAX_PROTECTED_GENERATION else None)
            if scope:
                db.execute("UPDATE code_cells SET effects_refused=effects_refused+1 WHERE id=?", (id,))
            else:
                db.execute("""INSERT INTO code_effects (id,cell,seq,kind,intent,intent_at,workspace,session,generation,epoch,cell_seq)
                              VALUES (?,?,?,?,?,?,?,?,?,?,?)""",
                           (effect, id, seq, kind, json.dumps(intent), time.time(), cell["workspace"], cell["session"],
                            cell["generation"], cell["epoch"], cell["cell_seq"]))
        if scope:
            worker.enqueue({**reply, "error": "Effect limit reached; no operation was dispatched",
                            "code": "effect_capacity_exceeded" if scope == "cell" else "effect_quota_exceeded",
                            "scope": scope, "dispatched": False})
            return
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

    def event(self, db, worker, message):
        cell = message["id"]
        effect = db.execute("""SELECT e.*, NOT EXISTS (SELECT 1 FROM code_cells c WHERE c.id=e.cell) AS evicted
                               FROM code_effects e WHERE e.id=? AND e.cell=? AND e.workspace=? AND e.session=?
                               AND e.generation=? AND e.epoch=? AND e.granted_at IS NOT NULL""",
                            (message["effect"], cell, worker.workspace, worker.session, worker.generation, worker.epoch)).fetchone()
        if not effect or effect["observed_at"] is not None:
            return
        if message["type"] == "effect_attempt":
            correlated = message.get("correlated") is True and "correlation" in json.loads(effect["intent"])
            now = time.time()
            with db:
                db.execute("""UPDATE code_effects SET attempted_at=COALESCE(attempted_at,?), last_attempt_at=?, attempts=attempts+1,
                              correlated_attempts=correlated_attempts+?, late_after_eviction=MAX(late_after_eviction,?) WHERE id=?""",
                           (now, now, correlated, effect["evicted"], effect["id"]))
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
            db.execute("""UPDATE code_effects SET state=?, observation=?, observed_at=?,
                          late_after_eviction=MAX(late_after_eviction,?) WHERE id=?""",
                       (state, json.dumps(observation), time.time(), effect["evicted"], effect["id"]))
        worker.enqueue({"type": "effect_observed", "id": cell, "effect": effect["id"]})

    def disposition(self, db, where, args, report):
        if not isinstance(report, dict):
            raise ValueError("invalid_effect_query")
        effect, result, note, actor = (report.get(key) for key in ("effect", "result", "note_id", "actor"))
        if not matches(EFFECT_ID, effect) or not matches(r"[A-Za-z0-9:_-]{1,64}", actor):
            raise ValueError("invalid_effect_query")
        if result == "dismissed":
            if report.get("acknowledge_unknown") is not True or note is not None:
                raise ValueError("invalid_effect_query")
        elif (result not in ("confirmed_effect", "confirmed_no_effect", "inconclusive") or
              type(note) is not int or not 0 < note < 2**53 or "acknowledge_unknown" in report):
            raise ValueError("invalid_effect_query")
        with db:
            db.execute("BEGIN IMMEDIATE")
            row = db.execute(f"SELECT state,reconciliation FROM code_effects e WHERE {where} AND e.id=?", (*args, effect)).fetchone()
            if row is None:
                raise ValueError("effect_not_found")
            prior = json.loads(row["reconciliation"] or "{}")
            current = {"reported_result": result, "note_id": note, "actor": actor}
            if prior and all(prior.get(key) == value for key, value in current.items()):
                return effect
            if row["state"] != "unknown" or prior.get("reported_result", "inconclusive") != "inconclusive":
                raise ValueError("effect_disposition_conflict")
            db.execute("UPDATE code_effects SET reconciliation=? WHERE id=?",
                       (json.dumps({**current, "reported_at": time.time()}), effect))
        return effect

    def cursor(self, effect, scope, cell, all_effects):
        signed = json.dumps([scope["workspace"], scope["session"], scope["generation"], cell, all_effects, effect]).encode()
        signature = hmac.digest(self.key, b"effect-cursor:" + signed, "sha256").hex()[:32]
        return f"EFC-{effect[4:]}-{scope['generation'] or '0' * 32}-{signature}"

    def coverage(self, db, workspace, session, generation):
        where, args = "workspace=?", [workspace]
        if session is None:
            history = db.execute("SELECT * FROM code_effect_workspaces WHERE workspace=?", args).fetchone()
        else:
            where += " AND session=? AND generation=?"
            args.extend((session, generation))
            history = db.execute(f"SELECT * FROM code_effect_generations WHERE {where}", args).fetchone()
        first = db.execute(f"SELECT accepted,cell_seq FROM code_cells WHERE {where} ORDER BY cell_seq LIMIT 1", args).fetchone()
        count = history["pruned_count"] if history else (0 if session is None else None)
        return {"tracked_since": {"at": history["tracked_at"] if history else None,
                                  "cell_seq": history["tracked_seq"] if history else None},
                "retained_from": {"at": first["accepted"] if first else None, "cell_seq": first["cell_seq"] if first else None},
                "pruned_any": count != 0, "pruned_count": count, "prior_history_unknown": count is None,
                "uninstrumented": UNINSTRUMENTED}

    def cell_available(self, db, scope, cell, where, args):
        workspace, session, generation = (scope[key] for key in ("workspace", "session", "generation"))
        return (db.execute("""SELECT 1 FROM code_cells WHERE workspace=? AND id=?
                             AND (? IS NULL OR (session=? AND generation=?))""",
                           (workspace, cell, session, session, generation)).fetchone() is not None
                or db.execute(f"SELECT 1 FROM code_effects e WHERE {where} LIMIT 1", args).fetchone() is not None)

    def inspect(self, db, workspace, session, cell, payload, epoch_live):
        generation, before = payload.get("generation"), payload.get("before")
        all_effects, report = payload.get("all_effects", False), payload.get("reconciliation")
        if (type(all_effects) is not bool or before is not None and not (matches(CURSOR, before) or matches(EFFECT_ID, before))
                or generation is not None and (session is None or not matches(GENERATION, generation))
                or report is not None and (before is not None or all_effects)):
            raise ValueError("invalid_effect_query")
        where, args = "e.workspace=?", [workspace]
        if session is not None:
            if generation is None:
                if matches(CURSOR, before):
                    generation = before.split("-")[2]
                else:
                    current = db.execute("SELECT generation FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone()
                    if current is None:
                        raise ValueError("session_not_found")
                    generation = current["generation"]
            where += " AND e.session=? AND e.generation=?"
            args.extend((session, generation))
        scope = {"workspace": workspace, "session": session, "generation": generation}
        if cell:
            where += " AND e.cell=?"
            args.append(cell)
        result = {"session": session, "scope": scope, "coverage": self.coverage(db, workspace, session, generation), "effects": []}
        scope_exists = session is None or db.execute("""SELECT 1 FROM code_effect_generations
                WHERE workspace=? AND session=? AND generation=?""", (workspace, session, generation)).fetchone() is not None
        if before is not None:
            signed = matches(CURSOR, before)
            anchor = "EFF-" + before[4:28] if signed else before
            if signed and not hmac.compare_digest(before, self.cursor(anchor, scope, cell, all_effects)):
                raise ValueError("effect_not_found")
            cursor = db.execute(f"SELECT e.ordinal FROM code_effects e WHERE {where} AND e.id=?", (*args, anchor)).fetchone()
            if cursor is None:
                if not signed:
                    raise ValueError("effect_not_found")
                restart = {"all": all_effects}
                if scope_exists and session is not None:
                    restart.update(session=session, generation=generation)
                else:
                    restart["workspace_scope"] = True
                if scope_exists and cell and self.cell_available(db, scope, cell, where, args):
                    restart["id"] = cell
                return {**result, "error": {"code": "cursor_expired", "message": "Effect cursor expired; use the restart arguments to reread retained evidence."},
                        "restart": restart}
            where += " AND e.ordinal<?"
            args.append(cursor["ordinal"])
        if not scope_exists:
            raise ValueError("session_not_found")
        if report is not None:
            args.append(self.disposition(db, where, args, report))
            where += " AND e.id=?"
        else:
            if cell and before is None and not self.cell_available(db, scope, cell, where, args):
                raise ValueError("cell_not_found")
            if not all_effects:
                where += f" AND e.state='unknown' AND {UNRESOLVED}"
        rows = db.execute(f"""SELECT e.*, c.id IS NOT NULL AS source_available, c.log_bytes
                            FROM code_effects e LEFT JOIN code_cells c ON e.cell=c.id
                            WHERE {where} ORDER BY e.ordinal DESC LIMIT ?""", (*args, PAGE_SIZE + 1)).fetchall()
        result["effects"] = [self.project(row, epoch_live) for row in rows[:PAGE_SIZE]]
        if len(rows) > PAGE_SIZE:
            result["next_before"] = self.cursor(rows[PAGE_SIZE - 1]["id"], scope, cell, all_effects)
        return result

    def project(self, row, epoch_live):
        item = {key: row[key] for key in ("id", "cell", "epoch", "kind", "state", "intent_at", "granted_at",
                                          "attempted_at", "attempts", "correlated_attempts", "observed_at")}
        for key in ("intent", "observation", "reconciliation"):
            if row[key]:
                item[key] = json.loads(row[key])
        report = item.get("reconciliation", {})
        item["disposition"] = {"status": report.get("reported_result", "unresolved" if row["state"] == "unknown" else "none"),
                               "evidence_note_id": report.get("note_id"), "actor": report.get("actor"), "at": report.get("reported_at")}
        item["last_transition_at"] = max(value for value in (row["intent_at"], row["granted_at"], row["attempted_at"],
                                         row["last_attempt_at"], row["observed_at"], report.get("reported_at")) if value is not None)
        if row["attempts"] > 1 and row["last_attempt_at"] is None and row["observed_at"] is None:
            # The legacy format stored only the first attempt timestamp.
            item["last_transition_at"] = None
        item["origin"] = {key: row[key] for key in ("session", "generation", "cell", "epoch", "seq", "cell_seq")}
        item["origin"]["epoch_live"] = epoch_live(row)
        item["source_available"] = bool(row["source_available"])
        item["logs_available"] = item["source_available"] and (not row["log_bytes"] or
            (self.storage / f"{row['workspace']}.{row['cell']}.jsonl").is_file())
        strategy = item["intent"].get("correlation", {}).get("kind")
        propagated = row["kind"] == "fetch" and row["correlated_attempts"] > 0
        status = "propagated" if propagated else "not_propagated" if not strategy or row["state"] == "not_dispatched" else "unknown"
        item["correlation"] = {"status": status, "strategy": strategy}
        if propagated:
            item["correlation"]["key"] = row["id"]
        if row["late_after_eviction"]:
            item["late_after_eviction"] = True
        if row["kind"] == "sh" and item["logs_available"]:
            item["streams"] = {"cell": row["cell"], "effect": row["id"]}
        return item
