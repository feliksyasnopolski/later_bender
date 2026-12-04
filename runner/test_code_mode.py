"""Local acceptance against a real Docker runner (set LB_CODE_MODE_TEST_IMAGE)."""

import base64
import concurrent.futures
import json
import os
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from contextlib import closing
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace

from code_mode_runtime import CodeMode, MAX_RETAINED_SESSIONS, MAX_SESSION_CELLS


IMAGE = os.environ.get("LB_CODE_MODE_TEST_IMAGE")
RUNNER = Path(__file__).with_name("server.py")


class CodeModeJournalTest(unittest.TestCase):
    def test_existing_string_cursor_keeps_its_original_rendering_after_ledger_upgrade(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "ledger.sqlite3"

            def connect():
                connection = sqlite3.connect(path)
                connection.row_factory = sqlite3.Row
                return connection

            logs = Path(directory) / "logs"
            CodeMode(connect, logs, None, None, None).closed.set()
            workspace, session = "WSR-test", "alpha"
            with closing(connect()) as db, db:
                db.execute("ALTER TABLE code_cells DROP COLUMN recover_bindings")
                db.execute("ALTER TABLE code_cells DROP COLUMN render_version")
                db.execute("INSERT INTO code_sessions (workspace,session,epoch) VALUES (?,?,1)", (workspace, session))
                outcome = json.dumps({"status": "ok", "value": {"kind": "json", "persisted": True, "data": "🍊\n"}})
                db.execute("""INSERT INTO code_cells (id,workspace,session,epoch,source,accepted,finished,phase,outcome)
                              VALUES ('old',?,?,1,'code',0,1,'ok',?)""", (workspace, session, outcome))
            runtime = CodeMode(connect, logs, None, None, None)
            runtime.closed.set()
            with closing(connect()) as db:
                cell = runtime.observe(db, workspace, session, "old")
                page = runtime.project(db, workspace, cell, 7, 100)
                self.assertEqual([{"kind": "value (JSON)", "text": r'\udf4a\n"'}], page["sections"])
                self.assertEqual(len(json.dumps("🍊\n")), page["next_since"])

    def test_dispatch_and_start_are_committed_at_the_transport_boundary(self):
        phases = []
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "ledger.sqlite3"

            def connect():
                connection = sqlite3.connect(path)
                connection.row_factory = sqlite3.Row
                return connection

            def send(message):
                # An independent connection must already see the committed
                # phase even if the host dies inside this transport call.
                with closing(connect()) as db:
                    phases.append(db.execute("SELECT phase, source FROM code_cells WHERE id=?", (message["id"],)).fetchone())

            runtime = CodeMode(connect, Path(directory) / "logs", None, None, None)
            runtime.closed.set()
            worker = SimpleNamespace(workspace="WSR-test", session="alpha", epoch=1, pid=2, broken=False,
                                     pending=None, retired=False, enqueue=send)
            runtime.workers[(worker.workspace, worker.session)] = worker
            with closing(connect()) as db:
                id = runtime.submit(db, worker.workspace, worker.session, {"source": "2 + 3"})
            runtime.message(worker, {"type": "start", "id": id})
            self.assertEqual([("dispatched", "2 + 3"), ("started", "2 + 3")], [tuple(row) for row in phases])

    def test_retention_reclaims_only_dormant_sessions_and_keeps_latest_other_cells(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "ledger.sqlite3"

            def connect():
                connection = sqlite3.connect(path)
                connection.row_factory = sqlite3.Row
                return connection

            runtime = CodeMode(connect, Path(directory) / "logs", None, None, None)
            runtime.closed.set()
            workspace = "WSR-test"
            runtime.workers[(workspace, "live")] = object()

            def cell(db, session, id):
                db.execute("INSERT INTO code_cells (id,workspace,session,epoch,source,accepted,finished,phase) VALUES (?,?,?,1,'code',0,1,'ok')",
                           (id, workspace, session))
                db.execute("INSERT INTO code_sdk_calls VALUES (?,1,'create_note','digest','returned',NULL)", (id,))
                runtime.log_path(workspace, id).write_text("spill")

            with closing(connect()) as db, db:
                for session in ["live", *map(str, range(MAX_RETAINED_SESSIONS - 1))]:
                    db.execute("INSERT INTO code_sessions (workspace,session,epoch) VALUES (?,?,1)", (workspace, session))
                    cell(db, session, "initial-" + session)
                for index in range(MAX_SESSION_CELLS + 4):
                    cell(db, "live", str(index))
                runtime.prune(db, workspace, "live", reclaim_session=True)
                self.assertEqual(MAX_SESSION_CELLS, db.execute("SELECT COUNT(*) FROM code_cells WHERE session='live'").fetchone()[0])
                self.assertIsNone(db.execute("SELECT 1 FROM code_sessions WHERE session='0'").fetchone())
                self.assertIsNotNone(db.execute("SELECT 1 FROM code_cells WHERE id='initial-1'").fetchone())
                self.assertFalse(runtime.log_path(workspace, "initial-0").exists())
                self.assertIsNone(db.execute("SELECT 1 FROM code_sdk_calls WHERE cell='initial-0'").fetchone())


@unittest.skipUnless(IMAGE, "set LB_CODE_MODE_TEST_IMAGE to a local Code Mode image")
class CodeModeAcceptance(unittest.TestCase):
    def setUp(self):
        scratch = "/tmp/opencode" if Path("/tmp/opencode").is_dir() else None
        self.storage = tempfile.TemporaryDirectory(prefix="lb137-", dir=scratch)
        self.workspaces = set()
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.process = None
        self.addCleanup(self.cleanup)
        self.start_runner()

    def start_runner(self):
        env = dict(os.environ, WORKSPACE_RUNNER_TOKEN="local-lb137-token", WORKSPACE_RUNNER_HOST="127.0.0.1",
                   WORKSPACE_RUNNER_PORT=str(self.port), WORKSPACE_STORAGE=self.storage.name,
                   WORKSPACE_CODE_MODE_IMAGE=IMAGE, WORKSPACE_IMAGE=IMAGE, WORKSPACE_DOCKER_NETWORK="none",
                   WORKSPACE_REAPER_INTERVAL_SECONDS="1")
        if hasattr(self, "sdk_url"):
            env.update(LB_CODE_MODE_MCP_URL=self.sdk_url, LB_CODE_MODE_BRIDGE_KEY="local-sdk-key")
        self.process = subprocess.Popen([sys.executable, str(RUNNER)], env=env)
        self.until(lambda: self.request("/health"), lambda value: value.get("ok"))

    def stop_runner(self):
        if self.process and self.process.poll() is None:
            self.process.kill()
            self.process.wait(timeout=10)

    def cleanup(self):
        for workspace in self.workspaces:
            if self.process and self.process.poll() is None:
                # The production runner is root; this acceptance runner and
                # checkout are unprivileged, while container root writes files.
                subprocess.run(["docker", "exec", workspace, "chown", "-R", f"{os.getuid()}:{os.getgid()}", "/workspace"],
                               timeout=15, capture_output=True)
                self.request(f"/workspaces/{workspace}", method="DELETE")
            else:
                subprocess.run(["docker", "rm", "-f", workspace], timeout=15, capture_output=True)
        self.stop_runner()
        self.storage.cleanup()

    def request(self, path, body=None, method=None, auth=True):
        data = json.dumps(body).encode() if body is not None else None
        headers = {"Content-Type": "application/json"}
        if auth:
            headers["Authorization"] = "Bearer local-lb137-token"
        request = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", data, headers, method=method)
        with urllib.request.urlopen(request, timeout=35) as response:
            return json.load(response)

    def test_projected_output_and_sdk_journal_across_an_ambiguous_callback(self):
        storage = Path(self.storage.name)
        observed = []

        class Callback(BaseHTTPRequestHandler):
            def do_POST(self):
                request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                with closing(sqlite3.connect(storage / "runner.sqlite3")) as db:
                    state = db.execute("SELECT state FROM code_sdk_calls WHERE name=? ORDER BY rowid DESC LIMIT 1",
                                       (request["name"],)).fetchone()[0]
                observed.append((self.headers["Authorization"], self.headers["X-Code-Mode-Key"], state, request))
                if request["args"]["title"] == "Unconfirmed":
                    self.send_error(503)
                    return
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"value":{"note":{"id":123}}}')

            def log_message(self, *_):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Callback) as callback:
            thread = threading.Thread(target=callback.serve_forever, daemon=True)
            thread.start()
            try:
                self.sdk_url = f"http://127.0.0.1:{callback.server_port}"
                self.stop_runner()
                self.start_runner()
                workspace = self.provision()
                session = "JS-" + "a" * 48
                first = self.action(workspace, "submit", session=session, projection=True, allow_create=True,
                                    sdk_token="caller-token", sdk_names=["create_note"], conversation="caller-conversation",
                                    source='console.log("π🍊"); await lb.create_note({title:"Confirmed"})', max_chars=2, wait_seconds=3)
                self.assertEqual("ok", first["status"])
                self.assertEqual("π🍊", first["sections"][0]["text"])
                self.assertEqual(2, first["next_since"])
                self.assertTrue(first["more"])
                for field in ("current_epoch", "loss", "source_head", "behind", "runtime_unverified", "sdk_unresolved", "sdk_recent"):
                    self.assertNotIn(field, first)
                rest = self.action(workspace, "observe", session=session, projection=True, id=first["id"], since=2, wait_seconds=0)
                self.assertEqual([{"kind": "stdout", "text": "\n"}, {"kind": "value (JSON)", "text": '{"note":{"id":123}}'}], rest["sections"])
                self.assertFalse(rest["more"])
                self.assertNotIn("source_head", rest)
                details = self.action(workspace, "observe", session=session, projection=True, diagnostics=True, id=first["id"], since=2)
                self.assertEqual(rest["sections"], details["sections"])
                self.assertEqual(0, details["sdk_unresolved"])
                self.assertEqual([{"id": 123}], details["sdk_recent"][0]["result"]["refs"])
                self.assertIn('console.log("π🍊")', details["source_head"])
                self.assertEqual(sorted(details[field] for field in ("accepted_at", "dispatched_at", "started_at", "finished_at")),
                                 [details[field] for field in ("accepted_at", "dispatched_at", "started_at", "finished_at")])

                ambiguous = self.action(workspace, "submit", session=session, projection=True, allow_create=False,
                                        sdk_token="caller-token", sdk_names=["create_note"],
                                        source='await lb.create_note({title:"Unconfirmed"})', wait_seconds=3)
                self.assertEqual("backend_unavailable", ambiguous["outcome"]["error"]["code"])
                self.assertEqual(1, ambiguous["sdk_unresolved"])
                self.assertEqual("unresolved", ambiguous["sdk_recent"][0]["state"])
                self.assertEqual(2, len(observed))  # No automatic retry.
                self.assertEqual(("Bearer caller-token", "local-sdk-key", "intent"), observed[0][:3])
                self.assertEqual("intent", observed[1][2])
                self.assertEqual("caller-conversation", observed[0][3]["conversation"])
                self.assertNotIn(b"caller-token", (storage / "runner.sqlite3").read_bytes())
                # Leaving a call unawaited does not keep a usable Promise or
                # cause an unhandled rejection to take down the interpreter.
                pending = self.action(workspace, "submit", session=session, projection=True, allow_create=False,
                                      sdk_token="caller-token", sdk_names=["create_note"],
                                      source='let unfinished = lb.create_note({title:"Unconfirmed"}); 42', wait_seconds=3)
                self.assertEqual("ok", pending["status"])
                next_cell = self.action(workspace, "submit", session=session, projection=True, allow_create=False,
                                        sdk_token="caller-token", sdk_names=["create_note"],
                                        source='try { await unfinished; } catch (error) { console.log(error.code); }', wait_seconds=3)
                self.assertEqual("ok", next_cell["status"])
                self.assertEqual("cell_settled\n", next_cell["sections"][0]["text"])
            finally:
                callback.shutdown()
                thread.join()

    def test_projected_recovery_capture_help_and_history(self):
        workspace = self.provision()
        failing = self.submit(workspace, 'const sh1 = await sh("true")', wait_seconds=3)
        self.assertEqual(["sh1"], failing["outcome"]["error"]["uninitialized_bindings"])
        rejected = self.submit(workspace, 'const sh1 = await lb.sh("true")', wait_seconds=3)
        self.assertEqual("compile", rejected["outcome"]["error"]["phase"])
        self.assertIn("recover_bindings:true", rejected["outcome"]["error"]["message"])
        fixed = self.submit(workspace, r'''const sh1 = await lb.sh("printf 'π🍊\n'; printf 'err\n' >&2; exit 7", {capture:true}); sh1''',
                            recover_bindings=True, wait_seconds=3)
        self.assertEqual({"exit_code": 7, "signal": None, "stdout": "π🍊\n", "stderr": "err\n", "stdout_truncated": False,
                          "stderr_truncated": False}, self.value(fixed))
        self.assertEqual({"exit_code": 0, "signal": None}, self.value(self.submit(workspace, 'lb.sh("true")', wait_seconds=3)))
        capped = self.submit(workspace, '''const capped = await lb.sh("printf '%*s' 16383 ''; printf '🍊x'; printf 'ok' >&2", {capture:true});
            [capped.stdout.length, capped.stdout_truncated, capped.stderr, capped.stderr_truncated]''', wait_seconds=3)
        self.assertEqual([16383, True, "ok", False], self.value(capped))
        paged = self.submit(workspace, '''const pages = ({before_id}) => before_id ? {notes:[3]} : {notes:[1, 2], next_before_id: 7};
            [await Array.fromAsync(lb.paginate.items(pages, {}, "notes")), (await Array.fromAsync(lb.paginate(pages))).length]''', wait_seconds=3)
        self.assertEqual([[1, 2, 3], 2], self.value(paged))

        def wait(id=None, **options):
            return self.action(workspace, "observe", projection=True, id=id, **options)

        first = wait(fixed["id"])
        self.assertEqual({"stdout": "π🍊\n", "stderr": "err\n"}, {s["kind"]: s["text"] for s in first["sections"] if s["kind"] in ("stdout", "stderr")})
        text = self.submit(workspace, "sh1.stdout + sh1.stderr", wait_seconds=3)
        chunks = wait(text["id"], max_chars=2)
        self.assertEqual([{"kind": "value (text)", "text": "π🍊"}], chunks["sections"])
        self.assertEqual(2, chunks["next_since"])
        self.assertEqual([{"kind": "value (text)", "text": "\nerr\n"}], wait(text["id"], since=2)["sections"])
        self.assertEqual("π🍊\nerr\n", self.value(text))
        empty = self.submit(workspace, "''", wait_seconds=3)
        self.assertEqual("text", wait(empty["id"])["outcome"]["value"]["presentation"])
        odd = self.submit(workspace, r"'\ud800'", wait_seconds=3)
        self.assertEqual([{"kind": "value (JSON)", "text": r'"\ud800"'}], wait(odd["id"])["sections"])
        help_cell = self.submit(workspace, 'await lb.help("sh")', wait_seconds=3)
        latest = wait()
        self.assertEqual(help_cell["id"], latest["id"])
        self.assertNotIn("prev", latest)
        self.assertNotIn("status", latest["outcome"])
        history = self.action(workspace, "observe", projection=True, diagnostics=True)
        self.assertEqual(odd["id"], history["prev"])
        self.assertEqual("ok", history["outcome"]["status"])
        self.assertEqual("value (help)", latest["sections"][0]["kind"])
        self.assertIn("\ndeclare namespace lb {\n", latest["sections"][0]["text"])
        self.assertIn("capture: true", self.value(help_cell)["types"])
        help_index = self.value(self.submit(workspace, "lb.help()", wait_seconds=3))
        self.assertIn("AbortSignal", help_index["globals"])
        self.assertNotIn("sh", help_index["globals"])
        for name in ("signal", "fetch", "progress", "paginate", "help"):
            helper = self.value(self.submit(workspace, f'await lb.help("{name}")', wait_seconds=3))
            self.assertIn("namespace lb", helper["types"])
        reset = self.action(workspace, "reset-interpreter", projection=True)
        self.assertNotIn("id", reset)
        self.assertNotIn("prev", reset)
        self.assertNotIn("loss", reset["affected"][0])
        self.assertIn("sh1", [entry["name"] for entry in reset["loss"]["last_known_bindings"]])
        self.assertEqual(latest["sections"], wait(help_cell["id"])["sections"])

    def test_loss_marker_is_scoped_to_observer_session_and_epoch(self):
        workspace = self.provision()
        first = self.submit(workspace, "1", wait_seconds=3)
        second = self.submit(workspace, "2", wait_seconds=3)
        self.submit(workspace, "3", session="other", wait_seconds=3)
        self.stop_runner()
        self.start_runner()

        def wait(**options):
            return self.action(workspace, "observe", projection=True, wait_seconds=0, **options)

        dropped = wait()  # Simulate a response that was never received by the observer.
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            repeated = list(pool.map(lambda _: wait(), range(2)))
        self.assertTrue(all(result == dropped for result in repeated))
        self.assertEqual(second["id"], dropped["id"])
        self.assertNotIn("prev", dropped)
        self.assertEqual({"reason", "epoch", "marker"}, dropped["loss"].keys())
        notice = repeated[0]["loss"]
        self.assertEqual("supervisor_restarted", notice["reason"])
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            acknowledged = pool.submit(wait, seen_loss=notice["marker"])
            independent = pool.submit(wait)
            self.assertNotIn("loss", acknowledged.result())
            self.assertEqual(notice, independent.result()["loss"])
        other = self.action(workspace, "observe", session="other", projection=True, seen_loss=notice["marker"])
        self.assertNotEqual(notice["marker"], other["loss"]["marker"])

        history = wait(diagnostics=True, seen_loss=notice["marker"])
        self.assertEqual(first["id"], history["prev"])
        historical_cell = wait(id=history["prev"], diagnostics=True, seen_loss=notice["marker"])
        self.assertEqual(first["id"], historical_cell["id"])
        self.assertEqual(notice["marker"], historical_cell["loss"]["marker"])
        self.assertEqual([], history["loss"]["last_known_bindings"])
        self.assertIn("restart cause is unknown", history["loss"]["detail"])
        self.assertIn("No checkpointed bindings were recorded", history["loss"]["checkpoint_detail"])

        self.stop_runner()
        self.start_runner()
        # There has been no cell/worker in the current epoch to lose again.
        self.assertEqual(dropped["current_epoch"], wait()["current_epoch"])
        self.assertEqual(notice, wait()["loss"])
        idle_reset = self.action(workspace, "reset-interpreter", projection=True)
        self.assertEqual([], idle_reset["affected"])
        self.assertEqual(notice, idle_reset["loss"])
        self.assertEqual(notice, wait()["loss"])

        fresh = self.submit(workspace, "const fresh = 4", wait_seconds=3)
        reset = self.action(workspace, "reset-interpreter", projection=True)
        latest = wait(id=first["id"], seen_loss=notice["marker"])
        self.assertEqual(reset["loss"], latest["loss"])
        self.assertEqual(fresh["epoch"], latest["loss"]["epoch"])
        self.assertEqual("fresh", latest["loss"]["last_known_bindings"][0]["name"])

    def test_observation_waits_over_five_seconds_without_cancelling_cell(self):
        workspace = self.provision()
        cell = self.submit(workspace, "await new Promise(r => setTimeout(r, 7000)); 42")
        self.until(lambda: self.observe(workspace, cell), lambda result: result["status"] == "running")
        started = time.monotonic()
        observed = self.action(workspace, "observe", projection=True, id=cell["id"], wait_seconds=6)
        self.assertGreaterEqual(time.monotonic() - started, 5.9)
        self.assertEqual("running", observed["status"])
        self.assertNotIn("deadline_exceeded", observed)
        self.assertEqual(42, self.value(self.observe(workspace, cell, wait=45)))
        for action in ("submit", "observe"):
            with self.assertRaises(urllib.error.HTTPError) as error:
                self.action(workspace, action, id=cell["id"], wait_seconds=45.01)
            self.assertEqual(422, error.exception.code)
            with error.exception as response:
                self.assertEqual("invalid_wait", json.load(response)["error"]["code"])

    def test_synchronous_completion_after_deadline_retains_actual_outcome(self):
        workspace = self.provision()
        late = self.submit(workspace, "const end = Date.now() + 400; while (Date.now() < end) {} 42",
                           timeout_seconds=0.1, wait_seconds=3)
        self.assertEqual(42, self.value(late))
        projected = self.action(workspace, "observe", projection=True, id=late["id"])
        self.assertTrue(projected["deadline_exceeded"])
        self.assertGreaterEqual(projected["ms"], 100)
        self.assertNotIn("blocked_ms", projected)

    def provision(self, owner=1):
        row = self.request("/code-mode/workspaces", {"owner": owner})
        self.workspaces.add(row["ref"])
        self.assertIsNone(row["expires_at"])
        return row["ref"]

    def action(self, workspace, action, session="alpha", **payload):
        return self.request(f"/workspaces/{workspace}/code-mode/{action}", {"session": session, **payload})

    def submit(self, workspace, source, session="alpha", wait_seconds=0, **payload):
        return self.action(workspace, "submit", session, source=source, wait_seconds=wait_seconds, **payload)

    def observe(self, workspace, cell, wait=0):
        return self.action(workspace, "observe", cell["session"], id=cell["id"], wait_seconds=wait)

    def value(self, cell):
        self.assertEqual("ok", cell["status"], cell)
        return cell["outcome"]["value"]["data"]

    def until(self, read, condition, timeout=8):
        deadline = time.monotonic() + timeout
        value = None
        while time.monotonic() < deadline:
            try:
                value = read()
            except urllib.error.URLError as error:
                if isinstance(error, urllib.error.HTTPError):
                    error.add_note(error.read().decode())
                    raise
            else:
                if condition(value):
                    return value
            time.sleep(0.04)
        self.fail(f"Condition not reached: {value}")

    def test_overlap_cancel_signal_and_isolation(self):
        workspace = self.provision()
        self.assertEqual(0, self.value(self.submit(workspace, "0", wait_seconds=3)))
        interrupted = self.submit(workspace, """
            const fs = require('node:fs');
            let release; let returnValue; let before = 1;
            await new Promise(resolve => { release = resolve });
            await new Promise(resolve => setTimeout(resolve, 0));
            lb.progress('resumed');
            try { await lb.sh('touch /workspace/shared/should-not-exist') }
            catch (e) { returnValue = e.message }
            let fetchAborted = false;
            try { await lb.fetch('data:text/plain,ok') }
            catch (e) { fetchAborted = e === lb.signal.reason }
            const after = before + 1;
            [after, lb.signal.aborted, returnValue, fetchAborted]
        """, wait_seconds=0.3)
        self.assertEqual("running", interrupted["status"])
        other = self.submit(workspace, "before = 10; typeof fs", wait_seconds=3)
        self.assertEqual("object", self.value(other))
        isolated = self.submit(workspace, "typeof before", session="beta", wait_seconds=3)
        self.assertEqual("undefined", self.value(isolated))
        with self.assertRaises(urllib.error.HTTPError) as error:
            self.action(workspace, "cancel", "alpha", id=isolated["id"])
        self.assertEqual(422, error.exception.code)
        error.exception.close()
        cancelled = self.action(workspace, "cancel", id=interrupted["id"])
        self.assertIn(cancelled["status"], ("cancelling", "abandoned"))
        self.assertEqual("ok", self.submit(workspace, "release();", wait_seconds=3)["status"])
        settled = self.observe(workspace, interrupted, wait=3)
        self.assertEqual([11, True, "Cell cancellation requested", True], self.value(settled))
        self.assertIsNotNone(settled["cancel_requested_at"])
        self.assertFalse(self.value(self.submit(workspace, "fs.existsSync('/workspace/shared/should-not-exist')", wait_seconds=3)))
        log = self.action(workspace, "log", id=interrupted["id"])
        entry = json.loads(base64.b64decode(log["base64"]))
        self.assertEqual("progress", entry["stream"])
        self.assertEqual(b"resumed\n", base64.b64decode(entry["base64"]))

    def test_infinite_loop_revoke_start_guard_and_reset(self):
        workspace = self.provision()
        healthy = self.submit(workspace, "let healthy = 42; healthy", session="beta", wait_seconds=3)
        self.assertEqual(42, self.value(healthy))
        self.assertEqual(0, self.value(self.submit(workspace, "let ran = 0; ran", wait_seconds=3)))
        finite = self.submit(workspace, "{ const fs = require('node:fs'); while (!fs.existsSync('/workspace/shared/release')) {} }")
        self.until(lambda: self.observe(workspace, finite), lambda cell: cell["status"] == "running")
        revoked = self.submit(workspace, "ran++")
        self.assertEqual("dispatched", revoked["phase"])
        self.assertEqual(finite["id"], revoked["behind"])
        result = self.action(workspace, "cancel", id=revoked["id"])
        self.assertEqual({"status": "cancelled", "ran": False, "reason": "requested"}, result["outcome"])
        self.request(f"/workspaces/{workspace}/executions", {"command": "touch /workspace/shared/release"})
        self.assertEqual(0, self.value(self.submit(workspace, "ran", wait_seconds=3)))
        hung = self.submit(workspace, "while (true) {}", timeout_seconds=0.15)
        self.until(lambda: self.observe(workspace, hung), lambda cell: cell["cancel_reason"] == "deadline")
        queued = self.submit(workspace, "ran++")
        self.assertEqual(hung["id"], queued["behind"])
        before = time.monotonic()
        self.assertEqual(42, self.value(self.submit(workspace, "healthy", session="beta", wait_seconds=1)))
        self.assertLess(time.monotonic() - before, 2)
        late = self.until(lambda: self.observe(workspace, queued), lambda cell: cell["start_ack_overdue"])
        self.assertEqual("queued", late["status"])
        self.until(lambda: self.observe(workspace, hung), lambda cell: cell["status"] == "abandoned")
        reset = self.action(workspace, "reset-interpreter")["affected"]
        self.assertEqual([hung["id"], queued["id"]], reset[0]["cells"])
        self.assertEqual([{"name": "ran", "initialized": True, "approximate_bytes": 8}], reset[0]["loss"]["last_known_bindings"])
        for job in (hung, queued):
            lost = self.observe(workspace, job)
            self.assertEqual("unknown", lost["outcome"]["ran"])
            self.assertEqual("lost", lost["status"])
        fresh = self.submit(workspace, "typeof ran", wait_seconds=3)
        self.assertEqual(2, fresh["epoch"])
        self.assertEqual("undefined", self.value(fresh))
        self.assertEqual(42, self.value(self.submit(workspace, "healthy", session="beta", wait_seconds=3)))

    def test_cancel_tracked_shell_and_recover_an_interpreter_crash(self):
        workspace = self.provision()
        waiting = self.submit(workspace, "let alive = 1; await lb.sh('echo began; exec sleep 30', {capture:true}); 0")
        self.until(lambda: self.observe(workspace, waiting), lambda cell: cell["log_bytes"] > 0)
        self.action(workspace, "cancel", id=waiting["id"])
        stopped = self.observe(workspace, waiting, wait=3)
        self.assertEqual("error", stopped["status"])
        self.assertEqual("Cell cancellation requested", stopped["outcome"]["error"]["message"])
        self.assertEqual(1, self.value(self.submit(workspace, "alive", wait_seconds=3)))
        self.assertEqual(2, self.value(self.submit(workspace, "let alive = 2; alive", session="beta", wait_seconds=3)))
        crash = self.submit(workspace, "require('node:process').exit(1)")
        lost = self.until(lambda: self.observe(workspace, crash), lambda cell: cell["status"] == "lost")
        self.assertEqual({"status": "lost", "reason": "interpreter_exited", "ran": "unknown"}, lost["outcome"])
        self.assertEqual("alive", lost["loss"]["last_known_bindings"][0]["name"])
        fresh = self.submit(workspace, "typeof alive", wait_seconds=3)
        self.assertEqual("undefined", self.value(fresh))
        self.assertEqual(2, fresh["epoch"])
        other = self.submit(workspace, "alive", session="beta", wait_seconds=3)
        self.assertEqual(2, self.value(other))
        self.assertEqual(1, other["epoch"])

    def test_supervisor_crash_durable_windows_and_spill(self):
        workspace = self.provision()
        completed = self.submit(workspace, """
            require('node:fs').writeFileSync('/workspace/shared/marker', 'retained', {flush:true});
            for(let i=0; i<80; i++) console.log('x'.repeat(16000));
            const persisted = { answer: 42 }; persisted
        """, wait_seconds=5)
        self.assertEqual(42, self.value(completed)["answer"])
        self.assertTrue(completed["log_truncated"])
        self.assertGreater(completed["log_bytes"], 16 * 1024)
        cycle = self.submit(workspace, "const cycle = []; cycle.push(cycle); cycle", wait_seconds=3)
        self.assertEqual("ok", cycle["status"])
        self.assertEqual({"persisted": False, "reason": "cyclic_value"}, cycle["outcome"]["value"])
        hung = self.submit(workspace, "console.log('started before loop'); while (true) {}")
        self.until(lambda: self.observe(workspace, hung), lambda cell: cell["log_bytes"] > 0)
        dispatched = self.submit(workspace, "throw new Error('do not replay dispatched')")
        accepted = self.submit(workspace, "throw new Error('do not replay accepted')")
        self.assertEqual("dispatched", dispatched["phase"])
        self.assertEqual("accepted", accepted["phase"])
        cid = subprocess.check_output(["docker", "inspect", "--format", "{{.Id}}", workspace], text=True)
        self.stop_runner()
        # Simulate a writer crash after append but before committing the byte cursor.
        spill = Path(self.storage.name) / "code-mode-logs" / f"{workspace}.{completed['id']}.jsonl"
        with spill.open("ab") as output:
            output.write(b'{"base64":"uncommitted')
        self.start_runner()
        latest = self.action(workspace, "observe")
        self.assertEqual(accepted["id"], latest["id"])
        self.assertEqual("lost", latest["status"])
        self.assertIs(latest["outcome"]["ran"], False)
        self.assertIsNone(latest["dispatched_at"])
        for cell in (dispatched, hung):
            outcome = self.observe(workspace, cell)
            self.assertEqual({"status": "lost", "reason": "supervisor_restarted", "ran": "unknown"}, outcome["outcome"])
        self.assertEqual(completed["outcome"], self.observe(workspace, completed)["outcome"])
        self.assertEqual(cycle["outcome"], self.observe(workspace, cycle)["outcome"])
        self.assertEqual("retained", self.value(self.submit(workspace, "require('node:fs').readFileSync('/workspace/shared/marker','utf8')", wait_seconds=3)))
        self.assertNotEqual(cid, subprocess.check_output(["docker", "inspect", "--format", "{{.Id}}", workspace], text=True))
        output = bytearray()
        while True:
            page = self.action(workspace, "log", id=completed["id"], offset=len(output))
            output.extend(base64.b64decode(page["base64"]))
            if page["complete"]:
                self.assertTrue(page["truncated"])
                break
            self.assertLess(len(output), 2 * 1024 * 1024)
        self.assertEqual(completed["log_bytes"], len(output))
        entries = [json.loads(line) for line in output.splitlines()]
        self.assertEqual(b"x" * 16000 + b"\n", base64.b64decode(entries[0]["base64"]))
        self.assertEqual(1024 * 1024, sum(len(base64.b64decode(entry["base64"])) for entry in entries))

    def test_provision_is_unique_and_container_reset_keeps_host_storage(self):
        with self.assertRaises(urllib.error.HTTPError) as error:
            self.request("/code-mode/workspaces", {"owner": 1}, auth=False)
        self.assertEqual(401, error.exception.code)
        error.exception.close()
        with concurrent.futures.ThreadPoolExecutor(5) as pool:
            handles = list(pool.map(self.provision, [1] * 5))
        workspace = handles[0]
        self.assertEqual(1, len(set(handles)))
        mounts = json.loads(subprocess.check_output(["docker", "inspect", "--format", "{{json .Mounts}}", workspace]))
        self.assertEqual({"workspace", "outputs"}, {Path(mount["Source"]).name for mount in mounts})
        second_user = self.provision(2)
        self.assertNotEqual(workspace, second_user)
        ordinary = self.request("/workspaces", {"ttl_seconds": 3600, "credential_injections": [
            {"ref": "C-test", "kind": "env", "env_name": "LB_TEST_SECRET", "secret": "local = fixture"}]})
        self.workspaces.add(ordinary["ref"])
        self.assertIsNotNone(ordinary["expires_at"])
        self.assertFalse(ordinary["capabilities"].get("code_mode"))
        normal_shell = self.request(f"/workspaces/{ordinary['ref']}/executions", {"argv": ["printenv", "LB_TEST_SECRET"]})
        self.until(lambda: self.request(f"/executions/{normal_shell['ref']}"), lambda result: result["state"] == "exited")
        normal_output = self.request(f"/executions/{normal_shell['ref']}/output", {"stream": "stdout"})
        self.assertEqual("local = fixture\n", normal_output["data"])
        shell = self.request(f"/workspaces/{workspace}/executions", {"command": "mkdir -p shared; echo shared > shared/shell"})
        self.until(lambda: self.request(f"/executions/{shell['ref']}"), lambda result: result["state"] == "exited")
        self.assertEqual("shared", self.value(self.submit(workspace, "require('node:fs').readFileSync('/workspace/shared/shell','utf8').trim()", wait_seconds=3)))
        self.assertFalse(self.value(self.submit(second_user, "require('node:fs').existsSync('/workspace/shared/shell')", wait_seconds=3)))
        for session in ("alpha", "beta"):
            cell = self.submit(workspace, "let heap = 123; heap", session=session, wait_seconds=3)
            self.assertEqual(123, self.value(cell))
        self.assertEqual(123, self.value(self.submit(workspace, "heap", wait_seconds=3)))
        affected = self.action(workspace, "reset-container")["affected"]
        self.assertEqual({"alpha": 2, "beta": 2}, {row["session"]: row["epoch"] for row in affected})
        fresh = self.submit(workspace, "[typeof heap, require('node:fs').existsSync('/workspace/shared/shell')]", wait_seconds=3)
        self.assertEqual(["undefined", True], self.value(fresh))
        self.assertEqual(1, self.submit(second_user, "42", wait_seconds=3)["epoch"])
        subprocess.run(["docker", "restart", "--time", "0", workspace], check=True, capture_output=True)
        observed = self.observe(workspace, fresh)
        self.assertEqual(3, observed["current_epoch"])
        self.assertEqual("container_restarted", observed["loss"]["reason"])
        with closing(sqlite3.connect(Path(self.storage.name) / "runner.sqlite3")) as connection:
            self.assertEqual("ok", connection.execute("PRAGMA integrity_check").fetchone()[0])
