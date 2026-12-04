"""Host-side Code Mode supervisor. Workers have no access to the runner DB."""

import base64
import hashlib
import json
import os
import queue
import re
import secrets
import sqlite3
import subprocess
import threading
import time
from contextlib import closing
from concurrent.futures import ThreadPoolExecutor

import code_mode_bridge as bridge
from code_mode_effects import EFFECT_ID, Effects, matches


MAX_SESSIONS = 8
MAX_RETAINED_SESSIONS = 32
MAX_ACTIVE = 4  # Started and awaiting settlement, per interpreter.
MAX_PENDING = 16  # Per interpreter, including started cells.
MAX_RETAINED_CELLS = 64  # Finished, per managed Workspace.
MAX_SESSION_CELLS = 16   # Finished, per interpreter identity.
MAX_SDK_CALLS = 128      # Per cell, including reads.
MAX_CONCURRENT_SDK_CALLS = 16  # Host-wide; no unbounded executor queue.
MAX_SOURCE = 64 * 1024
MAX_LOG = 1024 * 1024
CHUNK_SIZE = 16 * 1024
START_ACK_SECONDS = 2
CANCEL_GRACE_SECONDS = 2
TERMINAL = ("ok", "error", "cancelled", "lost")
WORKER_SCRIPT = "/opt/lb-code-mode/worker.mjs"
LAUNCH = '''set -eu
cd /workspace
mkdir -p -- shared "work/$1"
cd -- "work/$1"
# Keep the group leader alive until Node exits, and reap any remaining group
# members on worker death. Shells deliberately detached by user code can escape.
exec setsid --wait /bin/bash -c '
  export LB_CODE_MODE_GROUP=$$
  node --max-old-space-size=96 "$1" "$2" <&0 &
  wait "$!" || :
  kill -KILL -- "-$$"
' -- "$2" "$3"
'''


def sync_directory(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


class Worker:
    def __init__(self, runtime, workspace, session, epoch, generation):
        self.runtime = runtime
        self.workspace = workspace
        self.session = session
        self.epoch = epoch
        self.generation = generation
        self.token = secrets.token_hex(16)
        self.pid = None
        self.group = None
        self.pending = None
        self.last_message = None
        self.created = time.monotonic()
        self.broken = False
        self.failure = None
        self.retired = False
        self.messages = queue.Queue(maxsize=64)
        self.process = subprocess.Popen(
            ["docker", "exec", "-i", workspace, "/bin/bash", "-c", LAUNCH, "--", session, WORKER_SCRIPT, self.token],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        )

    def start(self):
        threading.Thread(target=self.read, daemon=True).start()
        threading.Thread(target=self.write, daemon=True).start()

    def enqueue(self, message):
        try:
            self.messages.put_nowait(message)
        except queue.Full:
            self.failure = "interpreter_backpressure"
            self.broken = True

    def read(self):
        try:
            with self.process.stdout as output:
                while line := output.readline(2 * MAX_LOG):
                    self.runtime.message(self, json.loads(line))
        except (sqlite3.Error, OSError):
            self.failure = "interpreter_io_failed"
        except (ValueError, KeyError, TypeError):
            # Invalid protocol or an uncommitted ledger write fences the worker.
            self.failure = "interpreter_protocol_error"
        finally:
            self.broken = True

    def write(self):
        try:
            with self.process.stdin as pipe:
                while (message := self.messages.get()) is not None and not self.retired:
                    pipe.write(json.dumps(message, ensure_ascii=True).encode() + b"\n")
                    pipe.flush()
        except OSError:
            self.failure = "interpreter_transport_failed"
            self.broken = True

    def retire(self):
        self.retired = True
        self.enqueue(None)
        # The container worker is fenced separately. Closing the Docker client
        # alone does not stop a synchronous loop inside a Docker exec.
        self.process.kill()
        self.process.wait(timeout=5)


class CodeMode:
    def __init__(self, connect, storage, container, fence, stop_worker):
        self.connect = connect
        self.storage = storage
        self.storage.mkdir(mode=0o700, exist_ok=True)
        sync_directory(self.storage.parent)
        self.effects = Effects(self.storage, sync_directory)
        self.container = container
        self.fence = fence
        self.stop_worker = stop_worker
        self.workers = {}
        self.generations = {}
        self.locks = {}
        self.sdk_contexts = {}
        self.sdk_slots = threading.BoundedSemaphore(MAX_CONCURRENT_SDK_CALLS)
        self.sdk_pool = ThreadPoolExecutor(max_workers=MAX_CONCURRENT_SDK_CALLS)
        self.registry = threading.Lock()
        self.closed = threading.Event()
        with closing(self.connect()) as db, db:
            db.executescript("""
              CREATE TABLE IF NOT EXISTS code_sessions (
                workspace TEXT NOT NULL, session TEXT NOT NULL, epoch INTEGER NOT NULL,
                manifest TEXT NOT NULL DEFAULT '[]', loss TEXT,
                PRIMARY KEY (workspace, session)
              );
              CREATE TABLE IF NOT EXISTS code_cells (
                id TEXT PRIMARY KEY, workspace TEXT NOT NULL, session TEXT NOT NULL, epoch INTEGER NOT NULL,
                source TEXT NOT NULL, label TEXT, previous TEXT, accepted REAL NOT NULL, dispatched REAL,
                started REAL, finished REAL, cancel_requested REAL, cancel_reason TEXT, deadline REAL, timeout REAL,
                phase TEXT NOT NULL, outcome TEXT, log_bytes INTEGER NOT NULL DEFAULT 0,
                log_truncated INTEGER NOT NULL DEFAULT 0, recover_bindings INTEGER NOT NULL DEFAULT 0,
                render_version INTEGER NOT NULL DEFAULT 1
              );
              CREATE INDEX IF NOT EXISTS code_cell_sessions ON code_cells (workspace, session);
              CREATE TABLE IF NOT EXISTS code_sdk_calls (
                cell TEXT NOT NULL, seq INTEGER NOT NULL, name TEXT NOT NULL, args_digest TEXT NOT NULL,
                state TEXT NOT NULL, result TEXT, PRIMARY KEY (cell, seq)
              );
            """)
            self.effects.setup(db)
            columns = {row["name"] for row in db.execute("PRAGMA table_info(code_cells)")}
            if "recover_bindings" not in columns:
                db.execute("ALTER TABLE code_cells ADD COLUMN recover_bindings INTEGER NOT NULL DEFAULT 0")
            if "render_version" not in columns:
                db.execute("ALTER TABLE code_cells ADD COLUMN render_version INTEGER NOT NULL DEFAULT 1")
            retained = {f"{row['workspace']}.{row['id']}.jsonl" for row in db.execute(
                "SELECT workspace, id FROM code_cells WHERE log_bytes > 0")}
            for path in self.storage.glob("WSR-*.CELL-*.jsonl"):
                if path.name not in retained:
                    path.unlink()
        threading.Thread(target=self.monitor, daemon=True).start()

    def mutex(self, workspace):
        with self.registry:
            return self.locks.setdefault(workspace, threading.RLock())

    def monitor(self):
        while not self.closed.wait(0.1):
            with self.registry:
                workspaces = list(self.locks)
            for workspace in workspaces:
                lock = self.mutex(workspace)
                if not lock.acquire(blocking=False):
                    continue
                try:
                    for worker in self.workspace_workers(workspace):
                        if worker.broken or (worker.pid is None and time.monotonic() - worker.created > 10):
                            current = self.container(workspace, start=False)
                            if current != self.generations[workspace]:
                                self.lose(workspace, "container_restarted")
                                self.generations[workspace] = current
                                break
                            self.stop_worker(workspace, worker)
                            reason = worker.failure or ("interpreter_exited" if worker.pid else "interpreter_failed_to_start")
                            self.lose(workspace, reason, worker.session)
                        else:
                            self.expire(worker)
                except (OSError, RuntimeError, sqlite3.Error, subprocess.SubprocessError):
                    # No terminal claim until the interpreter can be fenced.
                    pass
                finally:
                    lock.release()

    def workspace_workers(self, workspace):
        with self.registry:
            return [worker for (handle, _), worker in self.workers.items() if handle == workspace]

    def ensure(self, workspace, start=True):
        """Called under the workspace mutex. Identity changes invalidate heaps."""
        current = self.container(workspace, start=False)
        if workspace not in self.generations:
            with closing(self.connect()) as db:
                has_sessions = db.execute("SELECT 1 FROM code_sessions WHERE workspace=? LIMIT 1", (workspace,)).fetchone()
            if has_sessions:
                # The previous host process may have left Docker execs alive.
                self.fence(workspace)
                self.lose(workspace, "supervisor_restarted")
                current = None
                self.generations[workspace] = None
        elif self.generations[workspace] is not None and current != self.generations[workspace]:
            self.lose(workspace, "container_restarted")
        if current is None and start:
            current = self.container(workspace, start=True)
        self.generations[workspace] = current

    def log_path(self, workspace, id):
        return self.storage / f"{workspace}.{id}.jsonl"

    def message(self, worker, message):
        with self.mutex(worker.workspace), closing(self.connect()) as db:
            if worker.retired or self.workers.get((worker.workspace, worker.session)) is not worker:
                return
            worker.last_message = time.time()
            kind = message["type"]
            if kind == "ready" and worker.pid is None:
                pid, group = int(message["pid"]), int(message["group"])
                if min(pid, group) < 2:
                    raise ValueError("invalid_worker_pid")
                worker.pid, worker.group = pid, group
                if message.get("effect_protocol") != 2:
                    worker.failure = "interpreter_effect_protocol_mismatch"
                    worker.broken = True
            elif kind in ("effect_attempt", "effect_observation"):
                # The registered worker can deliver evidence even after the
                # ordinary cell has been evicted or while fencing is pending.
                self.effects.event(db, worker, message)
            elif kind == "start" and message["id"] == worker.pending:
                id = worker.pending
                started = time.time()
                with db:
                    granted = db.execute("""
                        UPDATE code_cells SET phase='started', started=?, deadline=?+timeout
                        WHERE id=? AND phase='dispatched' AND cancel_requested IS NULL
                    """, (started, started, id)).rowcount == 1
                worker.enqueue({"type": "start", "id": id, "granted": granted})
                worker.pending = None
            else:
                cell = db.execute("""
                    SELECT * FROM code_cells WHERE workspace=? AND session=? AND generation=? AND epoch=? AND id=? AND phase='started'
                """, (worker.workspace, worker.session, worker.generation, worker.epoch, message.get("id"))).fetchone()
                if not cell:
                    return
                if kind == "result":
                    result = message["result"]
                    if result["status"] not in ("ok", "error"):
                        raise ValueError("invalid_worker_result")
                    encoded_result = json.dumps(result, separators=(",", ":"))
                    if len(encoded_result) > 1024 * 1024:
                        raise ValueError("invalid_worker_result")
                    bindings = message["manifest"]
                    manifest = {"bindings": bindings[:32], "truncated": len(bindings) > 32 or message.get("manifest_truncated", False)}
                    with db:
                        db.execute("UPDATE code_cells SET phase=?, finished=?, outcome=? WHERE id=?",
                                   (result["status"], time.time(), encoded_result, cell["id"]))
                        db.execute("UPDATE code_sessions SET manifest=? WHERE workspace=? AND session=? AND epoch=?",
                                   (json.dumps(manifest), worker.workspace, worker.session, worker.epoch))
                    self.sdk_contexts.pop(cell["id"], None)
                elif kind == "log":
                    self.log(db, cell, message)
                elif kind == "sdk":
                    self.sdk(db, worker, cell, message)
                elif kind == "effect_intent":
                    self.effects.intent(db, worker, cell, message)
            self.dispatch(db, worker)

    def effect_epoch_live(self, effect):
        worker = self.workers.get((effect["workspace"], effect["session"]))
        return bool(worker and not worker.retired and not worker.broken and worker.generation == effect["generation"]
                    and worker.epoch == effect["epoch"])

    def dispatch(self, db, worker):
        if worker.pid is None or worker.pending or worker.broken:
            return
        args = (worker.workspace, worker.session, worker.epoch)
        active = db.execute("""
            SELECT COUNT(*) FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND phase='started'
        """, args).fetchone()[0]
        if active >= MAX_ACTIVE:
            return
        job = db.execute("""
            SELECT id, source, recover_bindings FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND phase='accepted'
            ORDER BY rowid LIMIT 1
        """, args).fetchone()
        if job:
            with db:
                db.execute("UPDATE code_cells SET phase='dispatched', dispatched=? WHERE id=?", (time.time(), job["id"]))
            worker.pending = job["id"]
            message = {"type": "dispatch", **dict(job), "recover_bindings": bool(job["recover_bindings"])}
            if job["id"] in self.sdk_contexts:
                message["sdk_names"] = self.sdk_contexts[job["id"]]["names"]
            worker.enqueue(message)

    def sdk(self, db, worker, cell, message):
        id, seq, name = cell["id"], message["seq"], message["name"]
        if type(seq) is not int or not 1 <= seq <= 2**31 - 1:
            raise ValueError("invalid_sdk_sequence")
        context = self.sdk_contexts.get(id)
        request = {"name": name, "args": message["args"]}
        if context and context["conversation"]:
            request["conversation"] = context["conversation"]
        body = json.dumps(request, separators=(",", ":"), allow_nan=False).encode()
        if cell["cancel_requested"] is not None or (cell["deadline"] and time.time() >= cell["deadline"]):
            error = bridge.failure("cell_cancelled", "Cell cancelled or deadline elapsed")
        elif not context:
            error = bridge.failure("code_mode_unavailable", "SDK is not available for this cell")
        elif not isinstance(name, str) or (name not in context["names"] and name != "$help") or not isinstance(message["args"], dict):
            error = bridge.failure("validation_failed", "Invalid SDK method or argument object")
        elif len(body) > bridge.MAX_REQUEST:
            error = bridge.failure("sdk_request_too_large", "SDK arguments exceed the 96 KiB transport limit")
        elif seq <= context["last_seq"]:
            return  # Duplicate worker message: never replay an operation.
        elif context["count"] >= MAX_SDK_CALLS or not self.sdk_slots.acquire(blocking=False):
            error = bridge.failure("sdk_capacity", "SDK call capacity reached; no operation was sent", True)
        else:
            context["count"] += 1
            context["last_seq"] = seq
            journal = not name.startswith("$")
            try:
                if journal:
                    with db:
                        db.execute("INSERT INTO code_sdk_calls VALUES (?, ?, ?, ?, 'intent', NULL)",
                                   (id, seq, name, hashlib.sha256(body).hexdigest()))
                self.sdk_pool.submit(self.finish_sdk, worker, id, seq, context["token"], body, journal)
            except BaseException:
                self.sdk_slots.release()
                raise
            return
        worker.enqueue({"type": "sdk", "id": id, "seq": seq, **error})

    def finish_sdk(self, worker, id, seq, token, body, journal):
        try:
            with self.mutex(worker.workspace), closing(self.connect()) as db:
                row = db.execute("SELECT phase, cancel_requested, deadline FROM code_cells WHERE id=?", (id,)).fetchone()
                allowed = (not worker.retired and not worker.broken and row and row["phase"] == "started" and row["cancel_requested"] is None
                           and (not row["deadline"] or time.time() < row["deadline"]))
            # Once admitted here the operation is in flight. Cancellation can
            # still prevent later calls, but cannot undo this HTTP request.
            result = bridge.call(token, body) if allowed else bridge.failure("cell_inactive", "Cell stopped before SDK dispatch")
            no_effects = result.pop("no_effects", False)
            with self.mutex(worker.workspace), closing(self.connect()) as db:
                if journal:
                    error = result.get("error")
                    if error:
                        code = error["code"]
                        state = "not_sent" if not allowed else "unresolved"
                        if no_effects:
                            state = "rejected"
                        summary = {"code": code}
                    else:
                        state, summary = "returned", {"refs": bridge.references(result["value"])}
                    with db:
                        db.execute("UPDATE code_sdk_calls SET state=?, result=? WHERE cell=? AND seq=?",
                                   (state, json.dumps(summary), id, seq))
                if id in self.sdk_contexts and not worker.retired:
                    worker.enqueue({"type": "sdk", "id": id, "seq": seq, **result})
        except (OSError, sqlite3.Error, ValueError, KeyError, TypeError):
            # Without a durable result, fence this worker and leave the intent
            # unresolved rather than claiming the operation did not happen.
            worker.broken = True
            worker.failure = "sdk_journal_failed"
        finally:
            self.sdk_slots.release()

    def log(self, db, cell, message):
        path = self.log_path(cell["workspace"], cell["id"])
        if message["stream"] not in ("stdout", "stderr", "progress"):
            raise ValueError("invalid_log_stream")
        data = base64.b64decode(message["data"], validate=True)
        if len(data) > MAX_LOG:
            raise ValueError("invalid_log_length")
        # Bounded by the worker's raw byte cap plus base64/record overhead;
        # separately cap record-heavy log streams on the host.
        record = {"stream": message["stream"], "base64": message["data"]}
        if matches(EFFECT_ID, message.get("effect")):
            record["effect"] = message["effect"]
        record = json.dumps(record).encode() + b"\n"
        length = cell["log_bytes"]
        fits = length + len(record) <= 2 * MAX_LOG
        if cell["log_truncated"]:
            return
        if fits:
            with path.open("ab" if length else "wb") as output:
                output.write(record)
                output.flush()
                os.fsync(output.fileno())
            if not length:
                sync_directory(self.storage)
            length += len(record)
        # A writer crash can leave an uncommitted tail. Readers use only the
        # committed byte count and never report that tail as durable output.
        with db:
            db.execute("UPDATE code_cells SET log_bytes=?, log_truncated=? WHERE id=?",
                       (length, not fits or bool(message["truncated"]), cell["id"]))

    def lose(self, workspace, reason, session=None):
        """Only called after fencing. Atomically close the epoch and unresolved cells."""
        scope, args = ("workspace=?", [workspace]) if session is None else ("workspace=? AND session=?", [workspace, session])
        for worker in self.workspace_workers(workspace):
            if session is None or session == worker.session:
                worker.retire()
                with self.registry:
                    self.workers.pop((workspace, worker.session))
        affected = []
        with closing(self.connect()) as db, db:
            sessions = db.execute(f"SELECT * FROM code_sessions WHERE {scope} ORDER BY session", args).fetchall()
            for row in sessions:
                # The latest cell is retained, and admission commits a cell
                # before creating a worker. No cell in this epoch means there
                # was no new interpreter after the previous fence.
                if not db.execute("""
                    SELECT 1 FROM code_cells WHERE workspace=? AND session=? AND epoch=? LIMIT 1
                """, (workspace, row["session"], row["epoch"])).fetchone():
                    continue
                manifest = json.loads(row["manifest"])
                if isinstance(manifest, list):  # Pre-existing Stage 1 ledger.
                    manifest = {"bindings": manifest[:32], "truncated": len(manifest) > 32}
                loss = {"reason": reason, "epoch": row["epoch"], "last_known_bindings": manifest["bindings"],
                        "bindings_truncated": manifest["truncated"]}
                jobs = db.execute("""
                    SELECT id, phase FROM code_cells WHERE workspace=? AND session=? AND epoch=?
                    AND phase IN ('accepted','dispatched','started') ORDER BY rowid
                """, (workspace, row["session"], row["epoch"])).fetchall()
                for job in jobs:
                    self.sdk_contexts.pop(job["id"], None)
                    revoked = job["phase"] == "accepted" and reason.endswith("_reset")
                    result = {"status": "cancelled" if revoked else "lost", "reason": reason,
                              "ran": False if job["phase"] == "accepted" else "unknown"}
                    db.execute("UPDATE code_cells SET phase=?, finished=?, outcome=? WHERE id=?",
                               (result["status"], time.time(), json.dumps(result), job["id"]))
                db.execute("""
                    UPDATE code_sessions SET epoch=epoch+1, manifest='[]', loss=? WHERE workspace=? AND session=?
                """, (json.dumps(loss), workspace, row["session"]))
                affected.append({"session": row["session"], "epoch": row["epoch"] + 1, "loss": loss,
                                 "cells": [job["id"] for job in jobs]})
        return affected

    def expire(self, worker):
        with closing(self.connect()) as db:
            rows = db.execute("""
                SELECT id FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND phase='started'
                AND cancel_requested IS NULL AND deadline<=?
            """, (worker.workspace, worker.session, worker.epoch, time.time())).fetchall()
            for row in rows:
                self.cancel(db, worker, row["id"], "deadline")

    def cancel(self, db, worker, id, reason):
        with db:
            revoked = db.execute("""
                UPDATE code_cells SET phase='cancelled', cancel_requested=?, cancel_reason=?, finished=?, outcome=?
                WHERE id=? AND phase IN ('accepted','dispatched')
            """, (time.time(), reason, time.time(), json.dumps({"status": "cancelled", "ran": False, "reason": reason}), id)).rowcount
            requested = db.execute("""
                UPDATE code_cells SET cancel_requested=?, cancel_reason=? WHERE id=? AND phase='started' AND cancel_requested IS NULL
            """, (time.time(), reason, id)).rowcount
        if requested and worker:
            worker.enqueue({"type": "cancel", "id": id})
        if revoked:
            self.sdk_contexts.pop(id, None)

    def submit(self, db, workspace, session, payload):
        source, label, timeout = payload.get("source"), payload.get("label"), payload.get("timeout_seconds")
        recover_bindings = payload.get("recover_bindings", False)
        if not isinstance(source, str) or len(source.encode(errors="surrogatepass")) > MAX_SOURCE or any(0xD800 <= ord(c) <= 0xDFFF for c in source):
            raise ValueError("invalid_source")
        if label is not None and (not isinstance(label, str) or len(label) > 160):
            raise ValueError("invalid_label")
        if timeout is not None and (type(timeout) not in (int, float) or not 0 < timeout <= 3600):
            raise ValueError("invalid_timeout")
        if type(recover_bindings) is not bool:
            raise ValueError("invalid_recovery")
        row = db.execute("SELECT * FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone()
        if not row and payload.get("allow_create", True) is not True:
            raise ValueError("session_not_found")
        worker = self.workers.get((workspace, session))
        if not worker and len(self.workspace_workers(workspace)) >= MAX_SESSIONS:
            raise ValueError("session_limit")
        self.prune(db, workspace, session, reclaim_session=not row)
        # A reclaimed implicit session may later be recreated. A fresh epoch
        # seed prevents that from looking like the old interpreter survived.
        epoch = row["epoch"] if row else 1 + (secrets.randbits(48) if payload.get("projection") else 0)
        generation = row["generation"] if row else secrets.token_hex(16)
        previous = db.execute("""
            SELECT id FROM code_cells WHERE workspace=? AND session=? ORDER BY rowid DESC LIMIT 1
        """, (workspace, session)).fetchone()
        if db.execute("""
            SELECT COUNT(*) FROM code_cells WHERE workspace=? AND session=? AND epoch=?
            AND phase IN ('accepted','dispatched','started')
        """, (workspace, session, epoch)).fetchone()[0] >= MAX_PENDING:
            raise ValueError("cell_limit")
        id = "CELL-" + secrets.token_hex(12)
        with db:
            now = time.time()
            cell_seq = self.effects.admit_cell(db, workspace, session, generation, now)
            if not row:
                db.execute("INSERT INTO code_sessions (workspace,session,epoch,generation) VALUES (?,?,?,?)",
                           (workspace, session, epoch, generation))
            db.execute("""
                INSERT INTO code_cells (id,workspace,session,epoch,generation,cell_seq,source,label,previous,accepted,
                                        timeout,recover_bindings,render_version,phase)
                VALUES (?,?,?,?,?,?,?,?,?,?,?,?,2,'accepted')
            """, (id, workspace, session, epoch, generation, cell_seq, source, label, previous["id"] if previous else None,
                  now, timeout, recover_bindings))
        if payload.get("sdk_token"):
            self.sdk_contexts[id] = {"token": payload["sdk_token"], "conversation": payload.get("conversation"), "names": payload["sdk_names"],
                                     "count": 0, "last_seq": 0}
        key = (workspace, session)
        if not worker:
            try:
                worker = Worker(self, workspace, session, epoch, generation)
            except OSError:
                self.lose(workspace, "interpreter_failed_to_start", session)
                return id
            with self.registry:
                self.workers[key] = worker
            worker.start()
        self.dispatch(db, worker)
        return id

    def prune(self, db, workspace, session, reclaim_session):
        victims = set()
        reclaimed = None
        sessions = db.execute("""
            SELECT s.session, MAX(c.rowid) AS recent FROM code_sessions s
            LEFT JOIN code_cells c ON s.workspace=c.workspace AND s.session=c.session
            WHERE s.workspace=? GROUP BY s.session ORDER BY recent
        """, (workspace,)).fetchall()
        if reclaim_session and len(sessions) >= MAX_RETAINED_SESSIONS:
            reclaimed = next((row["session"] for row in sessions if (workspace, row["session"]) not in self.workers), None)
            if reclaimed is None:
                raise ValueError("session_limit")
        # Keep each session's most recent cell even under aggregate pressure.
        latest = {row[0] for row in db.execute("SELECT MAX(rowid) FROM code_cells WHERE workspace=? AND session IS NOT ? GROUP BY session", (workspace, reclaimed))}
        finished = db.execute("SELECT rowid, id, session FROM code_cells WHERE workspace=? AND finished IS NOT NULL ORDER BY rowid DESC",
                              (workspace,)).fetchall()
        retained = len(latest)
        per_session = 0
        for row in finished:
            same = row["session"] == session
            if row["session"] == reclaimed or (row["rowid"] not in latest and
                    (retained >= MAX_RETAINED_CELLS or same and per_session >= MAX_SESSION_CELLS)):
                victims.add(row["id"])
            else:
                retained += int(row["rowid"] not in latest)
                per_session += int(same)
        with db:
            db.executemany("DELETE FROM code_sdk_calls WHERE cell=?", [(id,) for id in victims])
            self.effects.prune(db, workspace, victims)
            db.executemany("DELETE FROM code_cells WHERE id=?", [(id,) for id in victims])
            if reclaimed:
                db.execute("DELETE FROM code_sessions WHERE workspace=? AND session=?", (workspace, reclaimed))
            self.effects.prune_generations(db, workspace)
        for id in victims:
            self.log_path(workspace, id).unlink(missing_ok=True)

    def observe(self, db, workspace, session, id):
        cell = db.execute("""
            SELECT * FROM code_cells WHERE workspace=? AND session=? AND (? IS NULL OR id=?) ORDER BY rowid DESC LIMIT 1
        """, (workspace, session, id, id)).fetchone()
        if not cell:
            raise ValueError("cell_not_found")
        state = db.execute("SELECT * FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone()
        worker = self.workers.get((workspace, session))
        current = time.time()
        behind = None
        status = cell["phase"]
        if status in ("accepted", "dispatched"):
            status = "queued"
            ahead = db.execute("""
                SELECT id FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND accepted<=? AND id!=?
                AND phase IN ('accepted','dispatched','started') ORDER BY rowid DESC LIMIT 1
            """, (workspace, session, cell["epoch"], cell["accepted"], cell["id"])).fetchone()
            behind = ahead["id"] if ahead else None
        elif status == "started":
            if cell["cancel_requested"] is None:
                status = "running"
            elif current - cell["cancel_requested"] < CANCEL_GRACE_SECONDS:
                status = "cancelling"
            else:
                status = "abandoned"
        deadline_exceeded = cell["deadline"] is not None and (
            cell["cancel_reason"] == "deadline" or (
                status != "lost" and (cell["finished"] or current) >= cell["deadline"]
            )
        )
        return {"id": cell["id"], "session": session, "generation": cell["generation"],
                "effects_refused": cell["effects_refused"], "epoch": cell["epoch"], "current_epoch": state["epoch"],
                "loss": json.loads(state["loss"]) if state["loss"] else None,
                "previous": cell["previous"], "label": cell["label"], "source_head": cell["source"][:160],
                "status": status, "phase": cell["phase"], "behind": behind,
                "accepted_at": cell["accepted"], "dispatched_at": cell["dispatched"], "started_at": cell["started"],
                "finished_at": cell["finished"], "cancel_requested_at": cell["cancel_requested"],
                "cancel_reason": cell["cancel_reason"],
                "deadline_exceeded": deadline_exceeded,
                "elapsed_ms": max(0, round(((cell["finished"] or current) - cell["started"]) * 1000)) if cell["started"] else None,
                "start_ack_overdue": status == "queued" and current - (cell["dispatched"] or cell["accepted"]) >= START_ACK_SECONDS,
                "worker_last_message_at": worker.last_message if worker and worker.epoch == cell["epoch"] else None,
                "outcome": json.loads(cell["outcome"]) if cell["outcome"] else None,
                "log_bytes": cell["log_bytes"], "log_truncated": bool(cell["log_truncated"])}

    def value_section(self, cell, value):
        if value.get("kind") != "json":
            return None
        data = value["data"]
        # A retained cursor must keep counting over the original rendering.
        if cell["render_version"] >= 2:
            if isinstance(data, str) and not re.search(r"[\ud800-\udfff]", data):
                return "value (text)", data
            if value.get("presentation") == "help" and isinstance(data, dict) and data.keys() <= {"description", "types"}:
                description, types = data.get("description", ""), data.get("types")
                if isinstance(description, str) and isinstance(types, str):
                    text = f"{description}\n\n{types}" if description else types
                    if not re.search(r"[\ud800-\udfff]", text):
                        return "value (help)", text
        return "value (JSON)", json.dumps(data, separators=(",", ":"))

    def output_sections(self, cell, value_section):
        remaining = cell["log_bytes"]
        if remaining:
            with self.log_path(cell["workspace"], cell["id"]).open("rb") as file:
                while remaining:
                    line = file.readline(remaining)
                    if not line.endswith(b"\n"):
                        raise RuntimeError("Committed Code Mode output is missing")
                    remaining -= len(line)
                    record = json.loads(line)
                    yield record["stream"], base64.b64decode(record["base64"], validate=True).decode(errors="replace")
        if value_section is not None:
            yield value_section

    def loss_notice(self, workspace, session, loss, *, diagnostics=False, seen_loss=None):
        if loss is None:
            return None
        # Derived from the durable event, including for pre-existing ledgers.
        # Acknowledgement is per request and never changes the ledger.
        marker = hashlib.sha256(json.dumps([workspace, session, loss["epoch"]]).encode()).hexdigest()
        if not diagnostics and marker == seen_loss:
            return None
        notice = {"reason": loss["reason"], "epoch": loss["epoch"], "marker": marker}
        if diagnostics or loss["last_known_bindings"]:
            notice["last_known_bindings"] = loss["last_known_bindings"]
        if diagnostics or loss["bindings_truncated"]:
            notice["bindings_truncated"] = loss["bindings_truncated"]
        if diagnostics:
            if loss["reason"] == "supervisor_restarted":
                notice["detail"] = "A new runner supervisor fenced the previous runtime. The restart cause is unknown."
            if not loss["last_known_bindings"]:
                notice["checkpoint_detail"] = "No checkpointed bindings were recorded. This does not establish that the heap was empty or that no work ran."
        return notice

    def project(self, db, workspace, cell, since, budget, *, diagnostics=False, submitted=False, seen_loss=None):
        row = db.execute("SELECT * FROM code_cells WHERE id=? AND workspace=?", (cell["id"], workspace)).fetchone()
        outcome = cell["outcome"] or {}
        value = outcome.get("value", {})
        section = self.value_section(row, value)
        offset, sections, progress = 0, [], None
        for kind, text in self.output_sections(row, section):
            end = offset + len(text)
            if kind == "progress":
                progress = text[:160]
            if budget and since < end:
                piece = text[max(0, since - offset):][:budget]
                if piece:
                    if sections and sections[-1]["kind"] == kind:
                        sections[-1]["text"] += piece
                    elif len(sections) >= 24:
                        budget = 0
                        offset = end
                        continue
                    else:
                        sections.append({"kind": kind, "text": piece})
                    budget -= len(piece)
            offset = end
        if since > offset:
            raise ValueError("invalid_offset")
        next_since = since + sum(len(section["text"]) for section in sections)
        if section:
            value.pop("data", None)
            value.pop("presentation", None)
            if section[0] != "value (JSON)":
                value["presentation"] = "text" if section[0] == "value (text)" else "help"
        if not diagnostics and outcome.get("status") == cell["status"]:
            outcome.pop("status")
        pending = db.execute("SELECT COUNT(*) FROM code_sdk_calls WHERE cell=? AND state IN ('intent','unresolved')", (cell["id"],)).fetchone()[0]
        header = {"id": cell["id"], "session": cell["session"], "generation": cell["generation"], "epoch": cell["epoch"], "status": cell["status"],
                  "next_since": next_since, "more": next_since < offset, "sections": sections}
        optional = {"current_epoch": cell["current_epoch"] if cell["current_epoch"] != cell["epoch"] else None,
                    "loss": self.loss_notice(workspace, cell["session"], cell["loss"], diagnostics=diagnostics, seen_loss=seen_loss),
                    "prev": cell["previous"] if diagnostics or submitted else None, "label": cell["label"], "ms": cell["elapsed_ms"],
                    "first_cell": True if submitted and not cell["previous"] else None, "behind": cell["behind"],
                    "start_ack_overdue": cell["start_ack_overdue"] or None, "progress": progress,
                    "cancel_reason": cell["cancel_reason"], "deadline_exceeded": cell["deadline_exceeded"] or None,
                    "runtime_unverified": cell.get("runtime_unverified"), "outcome": outcome or None,
                     "log_truncated": cell["log_truncated"] or None, "sdk_unresolved": pending or None,
                     "effects_refused": cell["effects_refused"] or None}
        header.update({key: value for key, value in optional.items() if value is not None})
        if diagnostics:
            header.update({key: cell[key] for key in ("current_epoch", "phase", "accepted_at", "dispatched_at", "started_at",
                          "finished_at", "cancel_requested_at", "source_head", "worker_last_message_at")})
            header["sdk_unresolved"] = pending
        if diagnostics or pending:
            where = "" if diagnostics else " AND state IN ('intent','unresolved')"
            journal = db.execute(f"SELECT seq, name, state, result FROM code_sdk_calls WHERE cell=?{where} ORDER BY seq DESC LIMIT 8", (cell["id"],))
            header["sdk_recent"] = [{**dict(event), "result": json.loads(event["result"]) if event["result"] else None} for event in journal]
        return header

    def action(self, workspace, action, payload):
        session, id = payload.get("session"), payload.get("id")
        projection = payload.get("projection", False)
        session_optional = action == "effects" or action == "reset-container" and not projection
        if not (session_optional and session is None) and (not isinstance(session, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}", session)):
            raise ValueError("invalid_session")
        if id is not None and (not isinstance(id, str) or not re.fullmatch(r"CELL-[0-9a-f]{24}", id)):
            raise ValueError("invalid_cell_id")
        wait = payload.get("wait_seconds", 1 if projection else 0)
        if type(wait) not in (int, float) or not 0 <= wait <= 45:
            raise ValueError("invalid_wait")
        seen_loss = payload.get("seen_loss")
        if "seen_loss" in payload and (not isinstance(seen_loss, str) or not re.fullmatch(r"[a-f0-9]{64}", seen_loss)):
            raise ValueError("invalid_loss_marker")
        since, budget = payload.get("since", 0), payload.get("max_chars", 4000)
        if projection and (type(since) is not int or not 0 <= since <= 4 * MAX_LOG or type(budget) is not int or not 1 <= budget <= CHUNK_SIZE):
            raise ValueError("invalid_projection")
        mutex = self.mutex(workspace)
        runtime_unverified = False
        with mutex, closing(self.connect()) as db:
            if action == "effects":
                return self.effects.inspect(db, workspace, session, id, payload, self.effect_epoch_live)
            if projection and (action != "submit" or not payload.get("allow_create")):
                if not db.execute("SELECT 1 FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone():
                    raise ValueError("session_not_found")
            if projection and action == "submit":
                names = payload.get("sdk_names")
                if (not bridge.configured() or not payload.get("sdk_token") or not isinstance(names, list) or not 1 <= len(names) <= 128
                        or any(not isinstance(name, str) or not re.fullmatch(r"[a-z][a-z0-9_]{0,79}", name) for name in names)):
                    raise ValueError("code_mode_unavailable")
            if action != "log":
                try:
                    self.ensure(workspace, start=action == "submit")
                except (RuntimeError, subprocess.SubprocessError):
                    # Previously acknowledged outcomes and cancellation guards
                    # remain available while Docker health cannot be confirmed.
                    if action not in ("observe", "cancel"):
                        raise
                    runtime_unverified = True
            if action == "reset-container":
                shell_lost = self.fence(workspace)
                affected = self.lose(workspace, "container_reset")
                self.generations[workspace] = None
                status = "reset"
                try:
                    self.generations[workspace] = self.container(workspace, start=True)
                except (RuntimeError, subprocess.SubprocessError):
                    if not projection:
                        raise
                    status = "container_unavailable"
                if projection:
                    return {**self.reset_projection(db, workspace, session, affected, status), "shell_lost": shell_lost}
                return {"affected": affected}
            if action == "reset-interpreter":
                worker = self.workers.get((workspace, session))
                if worker:
                    self.stop_worker(workspace, worker)
                affected = self.lose(workspace, "interpreter_reset", session)
                return self.reset_projection(db, workspace, session, affected, "reset") if projection else {"affected": affected}
            if action == "submit":
                id = self.submit(db, workspace, session, payload)
            cell = self.observe(db, workspace, session, id)
            id = cell["id"]
            if action == "cancel":
                if projection and since:
                    self.project(db, workspace, cell, since, 0)  # Validate the cursor before requesting cancellation.
                self.cancel(db, self.workers.get((workspace, session)), id, "requested")
                cell = self.observe(db, workspace, session, id)
            if action == "log":
                offset, size = payload.get("offset", 0), cell["log_bytes"]
                if type(offset) is not int or not 0 <= offset <= size:
                    raise ValueError("invalid_offset")
                data = b""
                if offset < size:
                    with self.log_path(workspace, id).open("rb") as file:
                        file.seek(offset)
                        data = file.read(min(CHUNK_SIZE, size - offset))
                    if not data:
                        raise RuntimeError("Committed Code Mode output is missing")
                return {"id": id, "base64": base64.b64encode(data).decode(), "next_offset": offset + len(data),
                        "complete": offset + len(data) == size and cell["status"] in TERMINAL,
                        "truncated": cell["log_truncated"]}
        deadline = time.monotonic() + wait
        while cell["status"] not in TERMINAL and (remaining := deadline - time.monotonic()) > 0:
            time.sleep(min(0.05, remaining))
            with mutex, closing(self.connect()) as db:
                cell = self.observe(db, workspace, session, id)
        if runtime_unverified:
            cell["runtime_unverified"] = True
        if projection:
            with mutex, closing(self.connect()) as db:
                cell = self.observe(db, workspace, session, id)
                if runtime_unverified:
                    cell["runtime_unverified"] = True
                return self.project(db, workspace, cell, since, budget, diagnostics=payload.get("diagnostics") is True,
                                    submitted=action == "submit", seen_loss=seen_loss)
        return cell

    def reset_projection(self, db, workspace, session, affected, status):
        state = db.execute("SELECT epoch, loss FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone()
        result = {"status": status, "session": session, "epoch": state["epoch"], "affected": []}
        if state["loss"]:
            result["loss"] = self.loss_notice(workspace, session, json.loads(state["loss"]))
        for item in affected:
            summary = {key: value for key, value in item.items() if key != "loss"}
            if item["session"] != session:
                summary["loss"] = self.loss_notice(workspace, item["session"], item["loss"])
            result["affected"].append(summary)
        return result

    def destroy(self, workspace):
        for worker in self.workspace_workers(workspace):
            worker.retire()
            with self.registry:
                self.workers.pop((workspace, worker.session))
        with closing(self.connect()) as db, db:
            for row in db.execute("SELECT id FROM code_cells WHERE workspace=? AND finished IS NULL", (workspace,)):
                self.sdk_contexts.pop(row["id"], None)
            db.execute("DELETE FROM code_sdk_calls WHERE cell IN (SELECT id FROM code_cells WHERE workspace=?)", (workspace,))
            db.execute("DELETE FROM code_effects WHERE workspace=?", (workspace,))
            db.execute("DELETE FROM code_effect_generations WHERE workspace=?", (workspace,))
            db.execute("DELETE FROM code_effect_workspaces WHERE workspace=?", (workspace,))
            db.execute("DELETE FROM code_cells WHERE workspace=?", (workspace,))
            db.execute("DELETE FROM code_sessions WHERE workspace=?", (workspace,))
        self.generations.pop(workspace, None)
        for path in self.storage.glob(f"{workspace}.CELL-*.jsonl"):
            path.unlink()
