#!/usr/bin/env python3
"""Small host-side Workspace runner.

The process is deliberately independent of Rails and Kubernetes.  It owns the
Docker calls and all transient workspace/output storage; Rails only receives
opaque handles and execution state through this HTTP API.
"""
import base64
import fcntl
import hashlib
import json
import mimetypes
import os
import platform
import secrets
import shlex
import signal
import sqlite3
import subprocess
import threading
import time
from contextlib import closing, nullcontext
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import unquote, urlparse

from code_mode_runtime import CodeMode

ROOT = Path(os.environ.get("WORKSPACE_STORAGE", "/var/lib/later-bender/workspaces"))
DB = ROOT / "runner.sqlite3"
IMAGE = os.environ.get("WORKSPACE_IMAGE", "ubuntu:24.04")
CODE_MODE_IMAGE = os.environ.get("WORKSPACE_CODE_MODE_IMAGE")
TOKEN = os.environ.get("WORKSPACE_RUNNER_TOKEN", "")
HOST = os.environ.get("WORKSPACE_RUNNER_HOST", "127.0.0.1")
PORT = int(os.environ.get("WORKSPACE_RUNNER_PORT", "8787"))
NETWORK = os.environ.get("WORKSPACE_DOCKER_NETWORK", "none")
DEFAULT_TTL_SECONDS = int(os.environ.get("WORKSPACE_DEFAULT_TTL_SECONDS", "86400"))
REAPER_INTERVAL_SECONDS = int(os.environ.get("WORKSPACE_REAPER_INTERVAL_SECONDS", "60"))
MAX_CHUNK = 16 * 1024
OUTPUT_QUIET_PERIOD_SECONDS = 0.15
lock = threading.RLock()
BASELINE_ENV_NAMES = {}
INTERACTIVE_PROCESSES = {}
CODE_MODE = None


def now():
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def expiry(payload):
    requested = int(payload.get("ttl_seconds", DEFAULT_TTL_SECONDS))
    if requested < 1 or requested > 7 * 24 * 60 * 60:
        raise ValueError("invalid_expiry")
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + requested))


def docker(*args, check=True, env_values=None, stdin=None, timeout=None):
    child_env = os.environ.copy()
    child_env.update(env_values or {})
    try:
        return subprocess.run(["docker", *args], check=check, text=stdin is None, input=stdin, capture_output=True, env=child_env, timeout=timeout)
    except subprocess.CalledProcessError as error:
        raise RuntimeError("Docker operation failed") from None


def db():
    connection = sqlite3.connect(DB)
    connection.execute("PRAGMA synchronous=FULL")
    connection.row_factory = sqlite3.Row
    return connection


def setup():
    global CODE_MODE
    ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    with db() as connection:
        connection.executescript("""
          CREATE TABLE IF NOT EXISTS workspaces (
            handle TEXT PRIMARY KEY, label TEXT, state TEXT NOT NULL,
            environment TEXT NOT NULL, architecture TEXT NOT NULL,
            created_at TEXT NOT NULL, last_activity_at TEXT NOT NULL,
            expires_at TEXT, limits_json TEXT NOT NULL, capabilities_json TEXT NOT NULL,
            workspace_dir TEXT NOT NULL
          );
          CREATE TABLE IF NOT EXISTS executions (
            handle TEXT PRIMARY KEY, workspace_handle TEXT NOT NULL,
            sequence INTEGER NOT NULL, state TEXT NOT NULL, invocation_json TEXT NOT NULL,
            cwd TEXT NOT NULL, env_json TEXT NOT NULL, secret_env_names_json TEXT NOT NULL,
            started_at TEXT NOT NULL, finished_at TEXT, exit_code INTEGER,
            terminating_signal TEXT, timeout_seconds REAL, output_dir TEXT NOT NULL
          );
          CREATE TABLE IF NOT EXISTS managed_code_workspaces (
            owner INTEGER PRIMARY KEY, workspace TEXT NOT NULL UNIQUE
          );
        """)
    if CODE_MODE_IMAGE:
        storage = ROOT / "code-mode-logs"
        CODE_MODE = CodeMode(db, storage, code_mode_container, fence_code_mode_container, stop_code_mode_worker)
    reconcile_starting()


def remove_workspace_runtime(row):
    if managed_workspace(row["handle"]):
        if not CODE_MODE:
            raise RuntimeError("Code Mode image must be configured to destroy a managed Workspace")
        with CODE_MODE.mutex(row["handle"]):
            fence_code_mode_container(row["handle"])
            CODE_MODE.destroy(row["handle"])
            remove_workspace_files_and_rows(row)
    else:
        docker("rm", "-f", row["handle"], check=False)
        remove_workspace_files_and_rows(row)


def remove_workspace_files_and_rows(row):
    try:
        import shutil
        shutil.rmtree(row["workspace_dir"], ignore_errors=False)
    except FileNotFoundError:
        pass
    with db() as connection:
        connection.execute("DELETE FROM executions WHERE workspace_handle=?", (row["handle"],))
        connection.execute("DELETE FROM managed_code_workspaces WHERE workspace=?", (row["handle"],))
        connection.execute("DELETE FROM workspaces WHERE handle=?", (row["handle"],))
    BASELINE_ENV_NAMES.pop(row["handle"], None)


def reconcile_starting():
    with db() as connection:
        rows = connection.execute("""
            SELECT * FROM workspaces WHERE state='starting' AND handle NOT IN (SELECT workspace FROM managed_code_workspaces)
        """).fetchall()
    for row in rows:
        remove_workspace_runtime(row)


def reap_expired():
    with db() as connection:
        rows = connection.execute("SELECT handle FROM workspaces WHERE expires_at IS NOT NULL AND expires_at <= ?", (now(),)).fetchall()
    for row in rows:
        remove_workspace_runtime(row)


def reaper_loop():
    while True:
        try:
            reap_expired()
        except Exception:
            pass
        time.sleep(REAPER_INTERVAL_SECONDS)


def limits(payload):
    requested = payload.get("resources") or {}
    values = {"cpus": float(os.environ.get("WORKSPACE_DEFAULT_CPUS", "2")),
              "memory_bytes": int(os.environ.get("WORKSPACE_DEFAULT_MEMORY", str(2 * 1024**3))),
              "disk_bytes": int(os.environ.get("WORKSPACE_DEFAULT_DISK", str(10 * 1024**3))),
              "pids": int(os.environ.get("WORKSPACE_DEFAULT_PIDS", "256"))}
    checks = {"min_cpus": "cpus", "min_memory_bytes": "memory_bytes", "min_disk_bytes": "disk_bytes", "min_pids": "pids"}
    for source, target in checks.items():
        if source in requested and float(requested[source]) > values[target]:
            raise ValueError("workspace_quota_exceeded")
    return values


def workspace_json(row):
    return {"ref": row["handle"], "runner_handle": row["handle"], "label": row["label"], "state": row["state"],
            "environment": row["environment"], "architecture": row["architecture"],
            "os": {"name": "Linux", "version": platform.release()}, "shell": "/bin/bash",
            "workspace_root": "/workspace", "limits": json.loads(row["limits_json"]),
            "capabilities": json.loads(row["capabilities_json"]), "created_at": row["created_at"],
            "last_activity_at": row["last_activity_at"], "expires_at": row["expires_at"]}


def execution_state(row):
    marker = Path(row["output_dir"]) / "exit.json"
    if row["state"] == "running" and marker.exists():
        try:
            result = json.loads(marker.read_text())
            with db() as connection:
                connection.execute("UPDATE executions SET state=?, finished_at=?, exit_code=?, terminating_signal=? WHERE handle=?",
                                  (result.get("state", "exited"), now(), result.get("exit_code"), result.get("signal"), row["handle"]))
            row = db().execute("SELECT * FROM executions WHERE handle=?", (row["handle"],)).fetchone()
        except (OSError, ValueError, json.JSONDecodeError):
            pass
    return row


def stream(row, name, cursor, format_name, wait_seconds=0):
    path = Path(row["output_dir"]) / name
    offset = int(cursor or 0)
    try:
        wait_seconds = float(wait_seconds or 0)
    except (TypeError, ValueError):
        raise ValueError("invalid_range") from None
    if not 0 <= wait_seconds <= 5:
        raise ValueError("invalid_range")
    if wait_seconds:
        deadline = time.monotonic() + wait_seconds
        last_size = None
        last_change = time.monotonic()
        while True:
            row = execution_state(row)
            size = path.stat().st_size if path.exists() else 0
            current = time.monotonic()
            if size != last_size:
                last_size = size
                last_change = current
            elif size > offset and current - last_change >= OUTPUT_QUIET_PERIOD_SECONDS:
                break
            if row["state"] != "running" or current >= deadline:
                break
            time.sleep(0.05)
    data = path.read_bytes() if path.exists() else b""
    chunk = data[offset:offset + MAX_CHUNK]
    next_offset = offset + len(chunk)
    terminal = execution_state(row)["state"] != "running"
    complete = terminal and next_offset >= len(data)
    output_format = "text" if format_name == "text" else "base64"
    if format_name in (None, "auto"):
        try:
            if b"\x00" in chunk:
                raise UnicodeDecodeError("utf-8", chunk, chunk.index(b"\x00"), chunk.index(b"\x00") + 1, "NUL is not text")
            chunk.decode("utf-8")
            output_format = "text"
        except UnicodeDecodeError:
            output_format = "base64"
    encoded = chunk.decode("utf-8") if output_format == "text" else base64.b64encode(chunk).decode("ascii")
    return {"execution": row["handle"], "stream": name, "format": output_format, "data": encoded,
            "chunk_byte_size": len(chunk), "total_byte_size": len(data), "next_cursor": None if complete else str(next_offset),
            "stream_complete": complete, "state": execution_state(row)["state"]}


def workspace_row(handle):
    with db() as connection:
        return connection.execute("SELECT * FROM workspaces WHERE handle=?", (handle,)).fetchone()


def managed_workspace(handle):
    with closing(db()) as connection:
        return connection.execute("SELECT 1 FROM managed_code_workspaces WHERE workspace=?", (handle,)).fetchone() is not None


def start_workspace_container(row, image, baseline_env, managed=False):
    directory = Path(row["workspace_dir"])
    workspace = directory / "workspace"
    # A managed container is recreated with the same mounts. Do not mount
    # their parent into it: code could rename a future bind-mount source.
    output = directory / "outputs" if managed else directory
    for path in (workspace, output):
        path.mkdir(mode=0o700, parents=True, exist_ok=True)
    resource_limits = json.loads(row["limits_json"])
    args = ["run", "-d", "--name", row["handle"], "--network", NETWORK,
            "--sysctl", "net.ipv6.conf.all.disable_ipv6=1", "--sysctl", "net.ipv6.conf.default.disable_ipv6=1",
            "--pids-limit", str(resource_limits["pids"]), "--memory", str(resource_limits["memory_bytes"]),
            "--cpus", str(resource_limits["cpus"])]
    if managed:
        args += ["--init"]
    args += [item for key in baseline_env for item in ("--env", key)]
    args += ["-v", f"{workspace}:/workspace", "-v", f"{output}:/runner-output", image, "sleep", "infinity"]
    docker(*args, env_values=baseline_env, timeout=30 if managed else None)


def container_state(handle):
    result = docker("container", "inspect", handle, "--format", "{{json .State}}", check=False, timeout=5)
    if result.returncode:
        if "No such container:" in result.stderr:
            return None
        raise RuntimeError("Managed Workspace container status unavailable")
    return json.loads(result.stdout)


def mark_managed_executions_lost(handle):
    with closing(db()) as connection, connection:
        active = connection.execute("SELECT * FROM executions WHERE workspace_handle=? AND state='running'", (handle,)).fetchall()
    for row in active:
        # A recorded exit survives a restart and wins over inferred loss.
        execution_state(row)
        with closing(db()) as connection, connection:
            connection.execute("UPDATE executions SET state='lost', finished_at=? WHERE handle=? AND state='running'",
                               (now(), row["handle"]))


def fence_code_mode_container(handle):
    if container_state(handle) is not None:
        docker("rm", "-f", handle, timeout=10)
    mark_managed_executions_lost(handle)


def code_mode_container(handle, start):
    row = workspace_row(handle)
    if not row or not managed_workspace(handle):
        raise ValueError("workspace_not_found")
    state = container_state(handle)
    if state and state["Status"] in ("running", "paused"):
        return state["StartedAt"]
    if not start:
        return None
    fence_code_mode_container(handle)
    start_workspace_container(row, CODE_MODE_IMAGE, {}, managed=True)
    state = container_state(handle)
    if not state or state["Status"] != "running":
        raise RuntimeError("Managed Workspace did not start")
    return state["StartedAt"]


def stop_code_mode_worker(handle, worker):
    if worker.pid is None:
        return
    # setsid gives each interpreter an independent process group. Check both
    # the worker and the group leader in case either died or was recycled.
    script = '''set -eu
      token=$3
      same_launch() {
        local path=/proc/$1/cmdline
        [ -r "$path" ] && [ "$(tr '\\000' '\\n' < "$path" 2>/dev/null | tail -n 1)" = "$token" ]
      }
      if same_launch "$1" || same_launch "$2"; then
        kill -KILL -- "-$2" || { ! same_launch "$1" && ! same_launch "$2"; }
        for i in {1..100}; do
          if ! same_launch "$1" && ! same_launch "$2"; then exit 0; fi
          sleep 0.02
        done
        exit 1
      fi'''
    state = container_state(handle)
    if state and state["Status"] in ("running", "paused"):
        docker("exec", handle, "/bin/bash", "-c", script, "--", str(worker.pid), str(worker.group), worker.token, timeout=5)


def ensure_managed_workspace(owner):
    if not CODE_MODE:
        raise ValueError("code_mode_unavailable")
    if type(owner) is not int or not 1 <= owner <= 2**63 - 1:
        raise ValueError("invalid_owner")
    timestamp = now()
    resource_limits = limits({})
    for key, maximum in {"cpus": 1.5, "memory_bytes": 1024**3, "pids": 128}.items():
        resource_limits[key] = min(resource_limits[key], maximum)
    capabilities = {"internet": NETWORK != "none", "gpu": False, "nested_virtualization": False, "code_mode": True}
    with closing(db()) as connection, connection:
        connection.execute("BEGIN IMMEDIATE")
        existing = connection.execute("SELECT workspace FROM managed_code_workspaces WHERE owner=?", (owner,)).fetchone()
        handle = existing["workspace"] if existing else "WSR-" + secrets.token_hex(12)
        if not existing:
            connection.execute("INSERT INTO workspaces VALUES (?,?,?,?,?,?,?,?,?,?,?)", (
                handle, "Code Mode", "starting", "linux", platform.machine(), timestamp, timestamp, None,
                json.dumps(resource_limits), json.dumps(capabilities), str(ROOT / handle),
            ))
            connection.execute("INSERT INTO managed_code_workspaces (owner, workspace) VALUES (?,?)", (owner, handle))
    with CODE_MODE.mutex(handle), closing(db()) as connection:
        CODE_MODE.ensure(handle)
        with connection:
            connection.execute("UPDATE workspaces SET state='ready' WHERE handle=?", (handle,))
        return workspace_json(workspace_row(handle))


def safe_workspace_path(row, relative):
    root = (Path(row["workspace_dir"]) / "workspace").resolve()
    candidate = (root / str(relative).lstrip("/")).resolve()
    try:
        candidate.relative_to(root)
    except ValueError:
        raise ValueError("path_invalid")
    return candidate


def validate_credential_path(value):
    path = str(value)
    if not path.startswith("/root/") or "/workspace" in path or "/runner-output" in path or "//" in path:
        raise ValueError("path_invalid")
    parts = path.split("/")
    if any(part in ("", ".", "..") for part in parts[1:]):
        raise ValueError("path_invalid")
    return path


def materialize_file(container, path, mode, secret):
    if int(mode) not in (400, 600):
        raise ValueError("path_invalid")
    script = "set -eu; target=$1; mode=$2; parent=$(dirname -- \"$target\"); mkdir -p -- \"$parent\"; chmod 700 -- \"$parent\"; if [ -e \"$target\" ] || [ -L \"$target\" ]; then exit 73; fi; umask 077; cat > \"$target\"; chown root:root -- \"$target\"; chmod \"$mode\" -- \"$target\""
    docker("exec", "-i", container, "/bin/bash", "-lc", script, "--", path, str(mode), stdin=str(secret).encode("utf-8"))


def media_type_for(filename, data):
    guessed, _ = mimetypes.guess_type(filename)
    try:
        if b"\x00" in data:
            raise UnicodeDecodeError("utf-8", data, data.index(b"\x00"), data.index(b"\x00") + 1, "control byte")
        data.decode("utf-8")
        return guessed or "text/plain"
    except UnicodeDecodeError:
        return guessed if guessed and not guessed.startswith("text/") else "application/octet-stream"


def execution_json(row):
    row = execution_state(row)
    output = {"format": "base64", "data": "", "total_byte_size": 0, "inline_complete": False}
    for name in ("stdout", "stderr"):
        path = Path(row["output_dir"]) / name
        output["total_byte_size"] = path.stat().st_size if path.exists() else 0
        output["inline_complete"] = row["state"] != "running"
        yield_name = name
        if name == "stdout": stdout = dict(output)
        else: stderr = dict(output)
    return {"ref": row["handle"], "workspace": row["workspace_handle"], "sequence": row["sequence"],
            "state": row["state"], "invocation": json.loads(row["invocation_json"]), "cwd": row["cwd"],
            "env": json.loads(row["env_json"]), "secret_env_names": json.loads(row["secret_env_names_json"]),
            "started_at": row["started_at"], "finished_at": row["finished_at"], "exit_code": row["exit_code"],
            "terminating_signal": row["terminating_signal"], "requested_timeout_seconds": row["timeout_seconds"],
            "stdout": stdout, "stderr": stderr, "stdout_handle": row["handle"] + ":stdout", "stderr_handle": row["handle"] + ":stderr"}


def start_execution(row, payload, container):
    out = Path(row["output_dir"])
    out.mkdir(mode=0o700, parents=True, exist_ok=True)
    command = payload.get("command")
    invocation = ["/bin/bash", "-lc", command] if command is not None else payload.get("argv")
    env = dict(payload.get("env") or {})
    env.update(payload.get("secret_env") or {})
    env_args = [item for key in env for item in ("--env", key)]
    stdin = payload.get("stdin")
    if stdin is not None:
        (out / "stdin").write_bytes(str(stdin).encode())
    if payload.get("pty") or payload.get("interactive"):
        if payload.get("timeout_seconds"):
            invocation = ["/usr/bin/timeout", "--foreground", "--signal=TERM", "--kill-after=2s", str(payload["timeout_seconds"]), *invocation]
        args = ["docker", "exec", "-i", *( ["-t"] if payload.get("pty") else [] ), *env_args, "-w", payload.get("cwd", "/workspace"), container, *invocation]
        child_env = os.environ.copy()
        child_env.update(env)
        stdout = open(out / "stdout", "wb")
        stderr = open(out / "stderr", "wb")
        try:
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=stdout, stderr=stderr, env=child_env)
        except Exception:
            stdout.close(); stderr.close()
            raise RuntimeError("Interactive execution failed to start") from None
        stdout.close(); stderr.close()
        with lock:
            INTERACTIVE_PROCESSES[row["handle"]] = process
        if stdin is not None and process.stdin:
            process.stdin.write(str(stdin).encode()); process.stdin.flush()
        def monitor():
            try:
                code = process.wait()
                state = "timed_out" if code == 124 else "exited"
                marker = out / "exit.json"
                marker.write_text(json.dumps({"state": state, "exit_code": code}))
            finally:
                with lock:
                    INTERACTIVE_PROCESSES.pop(row["handle"], None)
        threading.Thread(target=monitor, daemon=True).start()
        return
    quoted = " ".join(shlex.quote(item) for item in invocation)
    if payload.get("timeout_seconds"):
        quoted = f"timeout --foreground --signal=TERM --kill-after=2s {shlex.quote(str(payload['timeout_seconds']))} {quoted}"
    input_redirect = f" < /runner-output/{row['handle']}/stdin" if stdin is not None else ""
    wrapper = f"( {quoted}{input_redirect} > /runner-output/{row['handle']}/stdout 2> /runner-output/{row['handle']}/stderr; code=$?; state=exited; if [ $code -eq 124 ]; then state=timed_out; fi; printf '{{\"state\":\"%s\",\"exit_code\":%s}}' $state $code > /runner-output/{row['handle']}/exit.json )"
    args = ["exec", "-d", *env_args, "-w", payload.get("cwd", "/workspace"), container, "/bin/bash", "-lc", wrapper]
    docker(*args, env_values=env)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        return

    def body(self):
        length = int(self.headers.get("Content-Length", "0"))
        return json.loads(self.rfile.read(length) or b"{}")

    def send_json(self, status, value):
        raw = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        path = [unquote(part) for part in urlparse(self.path).path.split("/") if part]
        # Liveness probes must not need the application bearer token. Keep this
        # response deliberately minimal; all operational routes remain protected.
        if path == ["health"]:
            self.send_json(200, {"ok": True})
            return
        if not self.authorized(): return
        try:
            if path == ["capabilities"]:
                default_limits = limits({})
                capabilities = {"internet": NETWORK != "none", "gpu": False, "nested_virtualization": False}
                offering = {"environment": "linux", "description": "General-purpose Linux engineering environment", "architectures": [{"architecture": platform.machine() or "arm64", "os": {"name": "Linux", "version": platform.release()}, "shell": "/bin/bash", "resources": {"default": default_limits, "max": default_limits}, "capabilities": capabilities}]}
                self.send_json(200, {"default_environment": "linux", "default_architecture": platform.machine() or "arm64", "environments": [offering], "capability_definitions": {"internet": "Outbound public internet access", "gpu": "GPU acceleration", "nested_virtualization": "Nested virtualization"}})
            elif len(path) == 2 and path[0] == "workspaces":
                with db() as connection: row = connection.execute("SELECT * FROM workspaces WHERE handle=?", (path[1],)).fetchone()
                if not row: self.send_json(404, {"error": {"code": "workspace_not_found", "message": "Workspace not found"}})
                else: self.send_json(200, workspace_json(row))
            elif len(path) == 2 and path[0] == "executions":
                with db() as connection: row = connection.execute("SELECT * FROM executions WHERE handle=?", (path[1],)).fetchone()
                if not row: self.send_json(404, {"error": {"code": "execution_not_found", "message": "Execution not found"}})
                else: self.send_json(200, execution_json(row))
            else: self.send_json(404, {"error": {"code": "not_found", "message": "Not found"}})
        except Exception as error:
            self.send_json(503, {"error": {"code": "workspace_unavailable", "message": str(error)}})

    def do_POST(self):
        if not self.authorized(): return
        path = [unquote(part) for part in urlparse(self.path).path.split("/") if part]
        try:
            payload = self.body()
            if path == ["workspaces"]:
                self.create_workspace(payload)
            elif path == ["code-mode", "workspaces"]:
                self.send_json(200, ensure_managed_workspace(payload.get("owner")))
            elif len(path) == 4 and path[0] == "workspaces" and path[2] == "code-mode":
                action = path[3]
                if action not in ("submit", "observe", "cancel", "log", "reset-interpreter", "reset-container"):
                    raise ValueError("invalid_action")
                if not CODE_MODE or not managed_workspace(path[1]):
                    raise ValueError("workspace_not_found")
                self.send_json(200, CODE_MODE.action(path[1], action, payload))
            elif len(path) == 3 and path[0] == "workspaces" and path[2] == "executions": self.create_execution(path[1], payload)
            elif len(path) == 3 and path[0] == "workspaces" and path[2] == "files": self.put_file(path[1], payload)
            elif len(path) == 3 and path[0] == "workspaces" and path[2] == "file-read": self.read_file(path[1], payload)
            elif len(path) == 3 and path[0] == "workspaces" and path[2] == "file-promote": self.promote_file(path[1], payload)
            elif len(path) == 3 and path[0] == "workspaces" and path[2] == "transcript-promote": raise ValueError("workspace_unavailable")
            elif len(path) == 3 and path[0] == "executions" and path[2] in ("output", "cancel", "input"): self.execution_action(path[1], path[2], payload)
            else: self.send_json(404, {"error": {"code": "not_found", "message": "Not found"}})
        except ValueError as error:
            self.send_json(422, {"error": {"code": str(error), "message": str(error)}})
        except Exception as error:
            self.send_json(503, {"error": {"code": "workspace_unavailable", "message": str(error)}})

    def do_DELETE(self):
        if not self.authorized(): return
        path = [unquote(part) for part in urlparse(self.path).path.split("/") if part]
        if len(path) != 2 or path[0] != "workspaces": self.send_json(404, {"error": {"code": "not_found", "message": "Not found"}}); return
        with db() as connection: row = connection.execute("SELECT * FROM workspaces WHERE handle=?", (path[1],)).fetchone()
        if not row: self.send_json(404, {"error": {"code": "workspace_not_found", "message": "Workspace not found"}}); return
        try:
            remove_workspace_runtime(row)
            self.send_json(200, {"ref": path[1], "destroyed": True})
        except Exception as error:
            self.send_json(503, {"error": {"code": "workspace_unavailable", "message": str(error)}})

    def authorized(self):
        if TOKEN and self.headers.get("Authorization") != f"Bearer {TOKEN}": self.send_json(401, {"error": "Authentication required"}); return False
        return True

    def create_workspace(self, payload):
        handle = "WSR-" + secrets.token_hex(12)
        limits_value = limits(payload)
        requested_capabilities = set(payload.get("required_capabilities") or [])
        capabilities = {"internet": NETWORK != "none", "gpu": False, "nested_virtualization": False}
        unavailable = requested_capabilities - {name for name, enabled in capabilities.items() if enabled}
        if unavailable: raise ValueError("capability_unavailable")
        workspace_dir = ROOT / handle
        timestamp = now()
        values = (handle, payload.get("label"), "starting", payload.get("environment", "linux"), payload.get("architecture", "arm64"), timestamp, timestamp, expiry(payload), json.dumps(limits_value), json.dumps(capabilities), str(workspace_dir))
        with db() as connection: connection.execute("INSERT INTO workspaces VALUES (?,?,?,?,?,?,?,?,?,?,?)", values)
        try:
            applied = []
            baseline_env = {}
            for injection in payload.get("credential_injections") or []:
                if injection.get("kind") == "env":
                    baseline_env[injection["env_name"]] = str(injection["secret"])
            start_workspace_container(workspace_row(handle), IMAGE, baseline_env)
            BASELINE_ENV_NAMES[handle] = set(baseline_env)
            for injection in payload.get("credential_injections") or []:
                if injection["kind"] == "env":
                    applied.append({key: injection[key] for key in ("ref", "kind", "env_name")})
                else:
                    path = validate_credential_path(injection["file_path"])
                    materialize_file(handle, path, injection["file_mode"], injection["secret"])
                    applied.append({key: injection[key] for key in ("ref", "kind", "file_path", "file_mode")})
            with db() as connection:
                connection.execute("UPDATE workspaces SET state='ready' WHERE handle=?", (handle,))
                row = connection.execute("SELECT * FROM workspaces WHERE handle=?", (handle,)).fetchone()
            self.send_json(201, dict(workspace_json(row), credential_injections_applied=applied))
        except Exception:
            with db() as connection:
                row = connection.execute("SELECT * FROM workspaces WHERE handle=?", (handle,)).fetchone()
            if row:
                remove_workspace_runtime(row)
            BASELINE_ENV_NAMES.pop(handle, None)
            raise ValueError("credential_injection_failed")

    def _unused(self):
        pass

    def create_execution(self, workspace, payload):
        managed = managed_workspace(workspace)
        if managed and not CODE_MODE:
            raise ValueError("code_mode_unavailable")
        with CODE_MODE.mutex(workspace) if managed else nullcontext():
            if managed:
                CODE_MODE.ensure(workspace)
            return self.create_workspace_execution(workspace, payload, managed)

    def create_workspace_execution(self, workspace, payload, managed):
        with db() as connection: w = connection.execute("SELECT * FROM workspaces WHERE handle=?", (workspace,)).fetchone()
        if not w: raise ValueError("workspace_not_found")
        if w["state"] != "ready": raise ValueError("workspace_not_ready")
        if ("command" in payload) == ("argv" in payload): raise ValueError("invalid_invocation")
        handle = "WSE-" + secrets.token_hex(12)
        directory = Path(w["workspace_dir"])
        output = (directory / "outputs" if managed else directory) / handle
        with db() as connection:
            sequence = int(connection.execute("SELECT COALESCE(MAX(sequence), 0) + 1 FROM executions WHERE workspace_handle=?", (workspace,)).fetchone()[0])
        row = (handle, workspace, sequence, "running", json.dumps({"kind": "shell", "command": payload["command"]} if "command" in payload else {"kind": "argv", "argv": payload["argv"]}), payload.get("cwd", "/workspace"), json.dumps(payload.get("env", {})), json.dumps(sorted((payload.get("secret_env") or {}).keys())), now(), None, None, None, payload.get("timeout_seconds"), str(output))
        with db() as connection: connection.execute("INSERT INTO executions VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)", row)
        start_execution({"handle": handle, "output_dir": str(output)}, payload, workspace)
        with db() as connection: result = connection.execute("SELECT * FROM executions WHERE handle=?", (handle,)).fetchone()
        self.send_json(201, execution_json(result))

    def put_file(self, workspace, payload):
        row = workspace_row(workspace)
        if not row: raise ValueError("workspace_not_found")
        target = safe_workspace_path(row, payload.get("path") or payload.get("filename") or "input")
        if target.exists() and not payload.get("overwrite", False): raise ValueError("path_exists")
        target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        data = base64.b64decode(payload.get("bytes_base64", ""), validate=True)
        if target.exists() and not payload.get("overwrite", False):
            existing = target.read_bytes()
            if existing == data:
                self.send_json(200, {"workspace": workspace, "path": str(target.relative_to(Path(row["workspace_dir"]) / "workspace")), "byte_size": len(data), "sha256": hashlib.sha256(data).hexdigest()})
                return
            raise ValueError("path_exists")
        target.write_bytes(data)
        self.send_json(200, {"workspace": workspace, "path": str(target.relative_to(Path(row["workspace_dir"]) / "workspace")), "byte_size": len(data), "sha256": hashlib.sha256(data).hexdigest()})

    def read_file(self, workspace, payload):
        row = workspace_row(workspace)
        if not row: raise ValueError("workspace_not_found")
        path = safe_workspace_path(row, payload.get("path", ""))
        if not path.exists(): raise ValueError("path_not_found")
        if not path.is_file(): raise ValueError("path_not_file")
        size = path.stat().st_size
        requested_format = payload.get("format", "auto")
        if requested_format not in ("auto", "text", "base64"):
            raise ValueError("invalid_format")
        if payload.get("locator"):
            # Line locators are retained for existing clients. New callers use
            # byte cursors and the bounded representation below.
            start = max(0, int(payload["locator"].get("start", 1)) - 1)
            end = int(payload["locator"].get("end", start + 1))
            if start < 0 or end < start + 1: raise ValueError("invalid_range")
            selected = bytearray()
            line_number = 0
            with path.open("rb") as handle:
                for raw in handle:
                    if b"\x00" in raw:
                        raise ValueError("not_text")
                    try: raw.decode("utf-8")
                    except UnicodeDecodeError as error: raise ValueError("not_text") from error
                    if start <= line_number < end:
                        selected.extend(raw)
                        if len(selected) > MAX_CHUNK: raise ValueError("file_too_large")
                    line_number += 1
            if start >= line_number or end > line_number: raise ValueError("invalid_range")
            content = bytes(selected).decode("utf-8")
            self.send_json(200, {"workspace": workspace, "path": str(path.relative_to(Path(row["workspace_dir"]) / "workspace")), "format": "text", "data": content, "content": content, "media_type": "text/plain", "chunk_byte_size": len(content.encode()), "total_byte_size": size, "stream_complete": True, "next_cursor": None, "range": {"kind": "lines", "start": start + 1, "end": end, "complete": True}})
            return
        try: offset = int(payload.get("cursor", "0") or 0)
        except (TypeError, ValueError): raise ValueError("invalid_cursor")
        if offset < 0 or offset > size: raise ValueError("invalid_cursor")
        with path.open("rb") as handle:
            handle.seek(offset)
            chunk = handle.read(MAX_CHUNK)
        is_text = b"\x00" not in chunk
        try: chunk.decode("utf-8")
        except UnicodeDecodeError: is_text = False
        if requested_format == "text" and not is_text: raise ValueError("not_text")
        output_format = "text" if requested_format == "text" or (requested_format == "auto" and is_text) else "base64"
        data = chunk.decode("utf-8") if output_format == "text" else base64.b64encode(chunk).decode("ascii")
        next_cursor = str(offset + len(chunk)) if offset + len(chunk) < size else None
        self.send_json(200, {"workspace": workspace, "path": str(path.relative_to(Path(row["workspace_dir"]) / "workspace")), "format": output_format, "data": data, "media_type": mimetypes.guess_type(path.name)[0] or "application/octet-stream", "chunk_byte_size": len(chunk), "total_byte_size": size, "stream_complete": next_cursor is None, "next_cursor": next_cursor})

    def promote_file(self, workspace, payload):
        row = workspace_row(workspace)
        if not row: raise ValueError("workspace_not_found")
        path = safe_workspace_path(row, payload.get("path", ""))
        if not path.is_file(): raise ValueError("path_not_file")
        data = path.read_bytes()
        filename = payload.get("filename") or path.name
        self.send_json(200, {"filename": filename, "media_type": media_type_for(filename, data), "bytes_base64": base64.b64encode(data).decode(), "byte_size": len(data), "sha256": hashlib.sha256(data).hexdigest()})

    def execution_action(self, handle, action, payload):
        with db() as connection: row = connection.execute("SELECT * FROM executions WHERE handle=?", (handle,)).fetchone()
        if not row: raise ValueError("execution_not_found")
        if action == "output": self.send_json(200, stream(row, payload.get("stream", "stdout"), payload.get("cursor"), payload.get("format"), payload.get("wait_seconds", 0))); return
        if action == "input":
            data = payload.get("data")
            if not isinstance(data, str) or len(data.encode()) > 65536: raise ValueError("invalid_invocation")
            with lock: process = INTERACTIVE_PROCESSES.get(handle)
            if not process or process.poll() is not None or process.stdin is None: raise ValueError("execution_not_running")
            try:
                process.stdin.write(data.encode("utf-8")); process.stdin.flush()
            except (BrokenPipeError, OSError): raise ValueError("execution_not_running") from None
            self.send_json(200, {"execution": handle, "bytes_written": len(data.encode("utf-8"))}); return
        if execution_state(row)["state"] != "running": self.send_json(200, execution_json(row)); return
        with lock: process = INTERACTIVE_PROCESSES.get(handle)
        if process and process.poll() is None: process.terminate()
        elif managed_workspace(row["workspace_handle"]): raise ValueError("execution_cancel_unavailable")
        else: docker("exec", row["workspace_handle"], "/bin/bash", "-lc", "kill -TERM -- -1", check=False)
        with db() as connection: connection.execute("UPDATE executions SET state=?, finished_at=? WHERE handle=?", ("cancelled", now(), handle))
        with db() as connection: row = connection.execute("SELECT * FROM executions WHERE handle=?", (handle,)).fetchone()
        self.send_json(200, execution_json(row))


if __name__ == "__main__":
    if not TOKEN:
        raise SystemExit("WORKSPACE_RUNNER_TOKEN is required")
    ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    lease = (ROOT / "runner.lock").open("a")
    try:
        fcntl.flock(lease, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        raise SystemExit("A Workspace runner already owns this storage directory") from None
    setup()
    threading.Thread(target=reaper_loop, daemon=True).start()
    ThreadingHTTPServer((HOST, PORT), Handler).serve_forever()
