"""Host-side Code Mode supervisor. Workers have no access to the runner DB."""

import base64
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


MAX_SESSIONS = 8
MAX_ACTIVE = 16  # Started and awaiting settlement, per interpreter.
MAX_PENDING = 64  # Per interpreter, including started cells.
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
    def __init__(self, runtime, workspace, session, epoch):
        self.runtime = runtime
        self.workspace = workspace
        self.session = session
        self.epoch = epoch
        self.token = secrets.token_hex(16)
        self.pid = None
        self.group = None
        self.pending = None
        self.last_message = None
        self.created = time.monotonic()
        self.broken = False
        self.failure = None
        self.retired = False
        self.messages = queue.Queue()
        self.process = subprocess.Popen(
            ["docker", "exec", "-i", workspace, "/bin/bash", "-c", LAUNCH, "--", session, WORKER_SCRIPT, self.token],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        )

    def start(self):
        threading.Thread(target=self.read, daemon=True).start()
        threading.Thread(target=self.write, daemon=True).start()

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
        self.messages.put(None)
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
        self.container = container
        self.fence = fence
        self.stop_worker = stop_worker
        self.workers = {}
        self.generations = {}
        self.locks = {}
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
                log_truncated INTEGER NOT NULL DEFAULT 0
              );
              CREATE INDEX IF NOT EXISTS code_cell_sessions ON code_cells (workspace, session);
            """)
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
            if worker.retired:
                return
            worker.last_message = time.time()
            kind = message["type"]
            if kind == "ready" and worker.pid is None:
                pid, group = int(message["pid"]), int(message["group"])
                if min(pid, group) < 2:
                    raise ValueError("invalid_worker_pid")
                worker.pid, worker.group = pid, group
            elif kind == "start" and message["id"] == worker.pending:
                id = worker.pending
                started = time.time()
                with db:
                    granted = db.execute("""
                        UPDATE code_cells SET phase='started', started=?, deadline=?+timeout
                        WHERE id=? AND phase='dispatched' AND cancel_requested IS NULL
                    """, (started, started, id)).rowcount == 1
                worker.messages.put({"type": "start", "id": id, "granted": granted})
                worker.pending = None
            else:
                cell = db.execute("""
                    SELECT * FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND id=? AND phase='started'
                """, (worker.workspace, worker.session, worker.epoch, message.get("id"))).fetchone()
                if not cell:
                    return
                if kind == "result":
                    result = message["result"]
                    if result["status"] not in ("ok", "error"):
                        raise ValueError("invalid_worker_result")
                    with db:
                        db.execute("UPDATE code_cells SET phase=?, finished=?, outcome=? WHERE id=?",
                                   (result["status"], time.time(), json.dumps(result), cell["id"]))
                        db.execute("UPDATE code_sessions SET manifest=? WHERE workspace=? AND session=? AND epoch=?",
                                   (json.dumps(message["manifest"]), worker.workspace, worker.session, worker.epoch))
                elif kind == "log":
                    self.log(db, cell, message)
            self.dispatch(db, worker)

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
            SELECT id, source FROM code_cells WHERE workspace=? AND session=? AND epoch=? AND phase='accepted'
            ORDER BY rowid LIMIT 1
        """, args).fetchone()
        if job:
            with db:
                db.execute("UPDATE code_cells SET phase='dispatched', dispatched=? WHERE id=?", (time.time(), job["id"]))
            worker.pending = job["id"]
            worker.messages.put({"type": "dispatch", **dict(job)})

    def log(self, db, cell, message):
        path = self.log_path(cell["workspace"], cell["id"])
        # Bounded by the worker's raw byte cap plus base64/record overhead;
        # separately cap record-heavy log streams on the host.
        record = json.dumps({"stream": message["stream"], "base64": message["data"]}).encode() + b"\n"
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
                loss = {"reason": reason, "epoch": row["epoch"], "last_known_bindings": json.loads(row["manifest"])}
                jobs = db.execute("""
                    SELECT id, phase FROM code_cells WHERE workspace=? AND session=? AND epoch=?
                    AND phase IN ('accepted','dispatched','started') ORDER BY rowid
                """, (workspace, row["session"], row["epoch"])).fetchall()
                for job in jobs:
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
            db.execute("""
                UPDATE code_cells SET phase='cancelled', cancel_requested=?, cancel_reason=?, finished=?, outcome=?
                WHERE id=? AND phase IN ('accepted','dispatched')
            """, (time.time(), reason, time.time(), json.dumps({"status": "cancelled", "ran": False, "reason": reason}), id))
            requested = db.execute("""
                UPDATE code_cells SET cancel_requested=?, cancel_reason=? WHERE id=? AND phase='started' AND cancel_requested IS NULL
            """, (time.time(), reason, id)).rowcount
        if requested and worker:
            worker.messages.put({"type": "cancel", "id": id})

    def submit(self, db, workspace, session, payload):
        source, label, timeout = payload.get("source"), payload.get("label"), payload.get("timeout_seconds")
        if not isinstance(source, str) or len(source.encode()) > MAX_SOURCE:
            raise ValueError("invalid_source")
        if label is not None and (not isinstance(label, str) or len(label) > 160):
            raise ValueError("invalid_label")
        if timeout is not None and (type(timeout) not in (int, float) or not 0 < timeout <= 3600):
            raise ValueError("invalid_timeout")
        row = db.execute("SELECT * FROM code_sessions WHERE workspace=? AND session=?", (workspace, session)).fetchone()
        if not row:
            if db.execute("SELECT COUNT(*) FROM code_sessions WHERE workspace=?", (workspace,)).fetchone()[0] >= MAX_SESSIONS:
                raise ValueError("session_limit")
            epoch = 1
        else:
            epoch = row["epoch"]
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
            if not row:
                db.execute("INSERT INTO code_sessions (workspace,session,epoch) VALUES (?,?,?)", (workspace, session, epoch))
            db.execute("""
                INSERT INTO code_cells (id,workspace,session,epoch,source,label,previous,accepted,timeout,phase)
                VALUES (?,?,?,?,?,?,?,?,?,'accepted')
            """, (id, workspace, session, epoch, source, label, previous["id"] if previous else None, time.time(), timeout))
        key = (workspace, session)
        worker = self.workers.get(key)
        if not worker:
            try:
                worker = Worker(self, workspace, session, epoch)
            except OSError:
                self.lose(workspace, "interpreter_failed_to_start", session)
                return id
            with self.registry:
                self.workers[key] = worker
            worker.start()
        self.dispatch(db, worker)
        return id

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
        return {"id": cell["id"], "session": session, "epoch": cell["epoch"], "current_epoch": state["epoch"],
                "loss": json.loads(state["loss"]) if state["loss"] else None,
                "previous": cell["previous"], "label": cell["label"], "source_head": cell["source"][:160],
                "status": status, "phase": cell["phase"], "behind": behind,
                "accepted_at": cell["accepted"], "dispatched_at": cell["dispatched"], "started_at": cell["started"],
                "finished_at": cell["finished"], "cancel_requested_at": cell["cancel_requested"],
                "cancel_reason": cell["cancel_reason"],
                "elapsed_ms": max(0, round(((cell["finished"] or current) - cell["started"]) * 1000)) if cell["started"] else None,
                "start_ack_overdue": status == "queued" and current - (cell["dispatched"] or cell["accepted"]) >= START_ACK_SECONDS,
                "worker_last_message_at": worker.last_message if worker and worker.epoch == cell["epoch"] else None,
                "outcome": json.loads(cell["outcome"]) if cell["outcome"] else None,
                "log_bytes": cell["log_bytes"], "log_truncated": bool(cell["log_truncated"])}

    def action(self, workspace, action, payload):
        session, id = payload.get("session"), payload.get("id")
        if action != "reset-container" and (not isinstance(session, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}", session)):
            raise ValueError("invalid_session")
        if id is not None and (not isinstance(id, str) or not re.fullmatch(r"CELL-[0-9a-f]{24}", id)):
            raise ValueError("invalid_cell_id")
        wait = payload.get("wait_seconds", 0)
        if type(wait) not in (int, float) or not 0 <= wait <= 5:
            raise ValueError("invalid_wait")
        mutex = self.mutex(workspace)
        runtime_unverified = False
        with mutex, closing(self.connect()) as db:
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
                self.fence(workspace)
                affected = self.lose(workspace, "container_reset")
                self.generations[workspace] = None
                self.generations[workspace] = self.container(workspace, start=True)
                return {"affected": affected}
            if action == "reset-interpreter":
                worker = self.workers.get((workspace, session))
                if worker:
                    self.stop_worker(workspace, worker)
                return {"affected": self.lose(workspace, "interpreter_reset", session)}
            if action == "submit":
                id = self.submit(db, workspace, session, payload)
            cell = self.observe(db, workspace, session, id)
            id = cell["id"]
            if action == "cancel":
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
        return cell

    def destroy(self, workspace):
        for worker in self.workspace_workers(workspace):
            worker.retire()
            with self.registry:
                self.workers.pop((workspace, worker.session))
        with closing(self.connect()) as db, db:
            db.execute("DELETE FROM code_cells WHERE workspace=?", (workspace,))
            db.execute("DELETE FROM code_sessions WHERE workspace=?", (workspace,))
        self.generations.pop(workspace, None)
        for path in self.storage.glob(f"{workspace}.CELL-*.jsonl"):
            path.unlink()
