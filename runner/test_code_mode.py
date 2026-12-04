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
import time
import unittest
import urllib.error
import urllib.request
from contextlib import closing
from pathlib import Path
from types import SimpleNamespace

from code_mode_runtime import CodeMode


IMAGE = os.environ.get("LB_CODE_MODE_TEST_IMAGE")
RUNNER = Path(__file__).with_name("server.py")


class CodeModeJournalTest(unittest.TestCase):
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
                                     pending=None, retired=False, messages=SimpleNamespace(put=send))
            runtime.workers[(worker.workspace, worker.session)] = worker
            with closing(connect()) as db:
                id = runtime.submit(db, worker.workspace, worker.session, {"source": "2 + 3"})
            runtime.message(worker, {"type": "start", "id": id})
            self.assertEqual([("dispatched", "2 + 3"), ("started", "2 + 3")], [tuple(row) for row in phases])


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
        waiting = self.submit(workspace, "let alive = 1; await lb.sh('echo began; exec sleep 30'); 0")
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
        ordinary = self.request("/workspaces", {"ttl_seconds": 3600})
        self.workspaces.add(ordinary["ref"])
        self.assertIsNotNone(ordinary["expires_at"])
        self.assertFalse(ordinary["capabilities"].get("code_mode"))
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
