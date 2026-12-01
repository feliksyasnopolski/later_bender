package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAdvertisementIncludesExecutionStatusPollCapability(t *testing.T) {
	if got := advertise("test").Capabilities["execution_status_poll"]; got != true {
		t.Fatalf("execution_status_poll capability = %#v, want true", got)
	}
}

func TestPrintVersionIncludesVersionAndCommit(t *testing.T) {
	oldVersion, oldCommit := Version, Commit
	Version, Commit = "v0.1.0", "0123456789abcdef"
	t.Cleanup(func() { Version, Commit = oldVersion, oldCommit })
	var out bytes.Buffer
	printVersion(&out)
	if got, want := out.String(), "Later Bender Remote Agent v0.1.0 (commit 0123456789abcdef)\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}

func TestRestoredRunningExecutionBecomesLostWhenProcessDisappears(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-12", "native", "WSOP-recovery", "workspace-hash"); err != nil {
		t.Fatal(err)
	}
	ref := "WSE-12"
	dir := s.executionDir(ref)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	e := &LocalExecution{
		Execution: ref, Workspace: "WS-12", SpecHash: "execution-hash",
		State: "running", PID: 99999999, ProcessGroup: 99999999,
		StartedAt: time.Now().Add(-time.Minute), Stdout: filepath.Join(dir, "stdout"),
		Stderr: filepath.Join(dir, "stderr"),
	}
	if err := os.WriteFile(e.Stdout, []byte("before restart\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), e, 0600); err != nil {
		t.Fatal(err)
	}
	executionMu.Lock()
	executions[ref] = e
	executionMu.Unlock()
	defer func() {
		executionMu.Lock()
		delete(executions, ref)
		executionMu.Unlock()
	}()

	op := Operation{Type: "start_execution", Workspace: e.Workspace, Execution: ref, OperationID: "WSOP-execution-recovery", Executor: "native", SpecHash: e.SpecHash}
	result, err := startNativeWithClient(context.Background(), &Client{}, s, op)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != "lost" || result.FinishedAt == nil {
		t.Fatalf("reconciled execution = state %q, finished_at %v", result.State, result.FinishedAt)
	}
	var persisted LocalExecution
	b, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.State != "lost" {
		t.Fatalf("persisted state = %q, want lost", persisted.State)
	}
}

func TestNativeExecutionCapturesOutputAndUsesStableIdentity(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-8", "native", "WSOP-prepare", "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.prepare("WS-9", "native", "WSOP-prepare-9", "hash-9"); err != nil {
		t.Fatal(err)
	}
	op := Operation{Type: "start_execution", Workspace: "WS-8", Execution: "WSE-8", OperationID: "WSOP-exec", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-c", "printf native-output"}},
		"cwd":        "/workspace", "env": map[string]any{},
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.mu.Lock()
	state := e.State
	e.mu.Unlock()
	if state != "exited" {
		t.Fatalf("state = %s", state)
	}
	output, err := os.ReadFile(e.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	if string(output) != "native-output" {
		t.Fatalf("output = %q", output)
	}
	if again, ok := localExecution(op); !ok || again != e {
		t.Fatal("execution identity was not reused")
	}
}

func TestPollExecutionReportsTerminalResultWithoutRestartingProcess(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-13", "native", "WSOP-prepare-poll", "hash"); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "invocations")
	op := Operation{Type: "start_execution", Workspace: "WS-13", Execution: "WSE-13", OperationID: "WSOP-poll", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-c", "printf x >> '" + marker + "'; printf terminal-output"}},
		"cwd":        "/workspace", "env": map[string]any{},
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	poll := op
	poll.Type = "poll_execution"
	var status string
	var fields map[string]string
	if err := handleOperationWithResult(context.Background(), &Client{}, s, poll, func(got string, extra map[string]string) error {
		status, fields = got, extra
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if status != "exited" || fields["stdout_base64"] != base64.StdEncoding.EncodeToString([]byte("terminal-output")) {
		t.Fatalf("poll result status=%q fields=%#v", status, fields)
	}
	calls, err := os.ReadFile(marker)
	if err != nil || string(calls) != "x" {
		t.Fatalf("command invoked again: contents=%q err=%v", calls, err)
	}
}

func TestInterruptedStartIntentIsLostInsteadOfSpawningDuplicate(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-14", "native", "WSOP-prepare-intent", "hash"); err != nil {
		t.Fatal(err)
	}
	op := Operation{Type: "start_execution", Workspace: "WS-14", Execution: "WSE-14", OperationID: "WSOP-intent", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-c", "touch " + filepath.Join(t.TempDir(), "spawned")}},
		"cwd":        "/workspace", "env": map[string]any{},
	}}
	dir := s.executionDir(op.Execution)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	intent := &LocalExecution{Execution: op.Execution, Workspace: op.Workspace, SpecHash: op.SpecHash, State: "starting"}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), intent, 0600); err != nil {
		t.Fatal(err)
	}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	if e.State != "lost" || e.FinishedAt == nil {
		t.Fatalf("interrupted start state=%q finished_at=%v", e.State, e.FinishedAt)
	}
}

func TestPollWithoutMetadataCannotSpawnExecution(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	marker := filepath.Join(t.TempDir(), "spawned")
	op := Operation{Type: "poll_execution", Workspace: "WS-15", Execution: "WSE-15", OperationID: "WSOP-poll-missing", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-c", "touch " + marker}},
		"cwd":        "/workspace", "env": map[string]any{},
	}}
	var status string
	if err := handleOperationWithResult(context.Background(), &Client{}, s, op, func(got string, _ map[string]string) error {
		status = got
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if status != "lost" {
		t.Fatalf("status = %q, want lost", status)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("status poll spawned command; stat error=%v", err)
	}
}

func TestRESTPollWithoutMetadataCannotSpawnExecution(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	marker := filepath.Join(t.TempDir(), "rest-spawned")
	var reportedStatus string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode result: %v", err)
		}
		reportedStatus, _ = payload["status"].(string)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	op := Operation{Type: "poll_execution", Workspace: "WS-17", Execution: "WSE-17", OperationID: "WSOP-rest-poll-missing", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-c", "touch " + marker}},
		"cwd":        "/workspace", "env": map[string]any{},
	}}
	c := &Client{Base: server.URL, Session: "session", HTTP: server.Client()}
	if err := handleOperation(context.Background(), c, s, op); err != nil {
		t.Fatal(err)
	}
	if reportedStatus != "lost" {
		t.Fatalf("REST reported status = %q, want lost", reportedStatus)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("REST status poll spawned command; stat error=%v", err)
	}
}

func TestRecoveredExecutionDoesNotSignalPossiblyReusedPID(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-16", "native", "WSOP-prepare-pid", "hash"); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("/bin/sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = other.Process.Kill()
		_, _ = other.Process.Wait()
	})
	op := Operation{Type: "start_execution", Workspace: "WS-16", Execution: "WSE-16", OperationID: "WSOP-recover-pid", Executor: "native", SpecHash: "exec-hash"}
	dir := s.executionDir(op.Execution)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	saved := &LocalExecution{Execution: op.Execution, Workspace: op.Workspace, SpecHash: op.SpecHash, State: "running", PID: other.Process.Pid, ProcessGroup: other.Process.Pid, Stdout: filepath.Join(dir, "stdout"), Stderr: filepath.Join(dir, "stderr")}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), saved, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := startNativeWithClient(context.Background(), &Client{}, s, op)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "lost" {
		t.Fatalf("recovered execution state = %q, want lost", got.State)
	}
	if !processIsAlive(other.Process.Pid) {
		t.Fatal("reconciliation signaled an unrelated process using the saved PID")
	}
}

func TestSecondWorkspacePreparationDoesNotBreakFirstWorkspaceExecution(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	first, err := s.prepare("WS-1", "native", "WSOP-1", "hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.prepare("WS-2", "native", "WSOP-2", "hash-2"); err != nil {
		t.Fatal(err)
	}
	op := Operation{Type: "start_execution", Workspace: "WS-1", Execution: "WSE-2", OperationID: "WSOP-exec-2", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/pwd"}}, "cwd": "/workspace", "env": map[string]any{},
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.State != "exited" {
		t.Fatalf("execution state = %s", e.State)
	}
	output, err := os.ReadFile(e.Stdout)
	expected, evalErr := filepath.EvalSymlinks(filepath.Join(first.Root, "root"))
	if err != nil || evalErr != nil || string(output) != expected+"\n" {
		t.Fatalf("pwd output = %q, error = %v", output, err)
	}
}

func TestFailedSecondWorkspacePreparationDoesNotBreakFirstWorkspaceExecution(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-1", "native", "WSOP-1", "hash-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.prepare("WS-2", "native", "WSOP-2", "hash-2"); err != nil {
		t.Fatal(err)
	}
	failed := false
	prepare := Operation{Type: "prepare_workspace", Workspace: "WS-2", OperationID: "WSOP-2", Executor: "native", SpecHash: "wrong-hash"}
	if err := handleOperationWithResult(context.Background(), &Client{}, s, prepare, func(status string, extra map[string]string) error {
		failed = status == "failed" && extra["code"] == "workspace_prepare_failed" && extra["stage"] == "prepare" && strings.Contains(extra["message"], "incompatible spec")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !failed {
		t.Fatal("incompatible prepare did not return structured failure details")
	}
	op := Operation{Type: "start_execution", Workspace: "WS-1", Execution: "WSE-1", OperationID: "WSOP-exec-1", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/pwd"}}, "cwd": "/workspace", "env": map[string]any{},
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.State != "exited" {
		t.Fatalf("execution state = %s", e.State)
	}
}

func TestCancelUnknownExecutionReportsLostRatherThanCancelled(t *testing.T) {
	op := Operation{Type: "cancel_execution", Workspace: "WS-404", Execution: "WSE-404", OperationID: "WSOP-cancel-404", SpecHash: "hash"}
	var status string
	var fields map[string]string
	if err := handleOperationWithResult(context.Background(), &Client{}, Store{Dir: t.TempDir()}, op, func(got string, extra map[string]string) error {
		status, fields = got, extra
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if status != "lost" || fields["execution"] != op.Execution {
		t.Fatalf("unknown execution cancel result = status %q, fields %#v", status, fields)
	}
}

func TestNativeExecutionAllowsArbitraryHostWorkingDirectory(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-10", "native", "WSOP-10", "hash-10"); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	op := Operation{Type: "start_execution", Workspace: "WS-10", Execution: "WSE-outside-cwd", OperationID: "WSOP-outside-cwd", Executor: "native", SpecHash: "exec-hash", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/pwd"}}, "cwd": cwd, "env": map[string]any{},
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatalf("arbitrary host cwd rejected: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.State != "exited" {
		t.Fatalf("execution state = %s", e.State)
	}
	out, err := os.ReadFile(e.Stdout)
	if err != nil || !strings.Contains(string(out), cwd) {
		t.Fatalf("stdout %q, error %v; expected cwd %q", out, err, cwd)
	}
}

func TestNativePTYAcceptsInputAndRetainsOutput(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if _, err := s.prepare("WS-11", "native", "WSOP-11", "hash-11"); err != nil {
		t.Fatal(err)
	}
	op := Operation{Type: "start_execution", Workspace: "WS-11", Execution: "WSE-pty", OperationID: "WSOP-pty", Executor: "native", SpecHash: "exec-pty", Spec: map[string]any{
		"invocation": map[string]any{"kind": "argv", "argv": []any{"/bin/sh", "-i"}}, "cwd": "/workspace", "env": map[string]any{}, "pty": true,
	}}
	e, err := startNative(s, op)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.input != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.input == nil {
		t.Fatal("PTY input is unavailable")
	}
	if _, err := e.input.Write([]byte("printf 'PTY_OK\n'\nexit\n")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		state := e.State
		e.mu.Unlock()
		if state != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out, err := os.ReadFile(e.Stdout)
	if err != nil || !strings.Contains(string(out), "PTY_OK") {
		t.Fatalf("PTY output %q, error %v", out, err)
	}
}

func TestCredentialFilesAreCreateOnlyAndWorkspaceScoped(t *testing.T) {
	root := t.TempDir()
	w := &Workspace{Root: root}
	workspaceRoot := filepath.Join(root, "root")
	if err := os.MkdirAll(workspaceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(workspaceRoot, "root", "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := []byte("pre-existing sentinel")
	if err := os.WriteFile(target, sentinel, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureCredentialPathAvailable(w, target); err == nil {
		t.Fatal("accepted an existing credential target")
	}
	after, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if before.Sys().(*syscall.Stat_t).Ino != after.Sys().(*syscall.Stat_t).Ino {
		t.Fatal("existing credential inode changed")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(sentinel) || after.Mode().Perm() != 0600 {
		t.Fatal("existing credential file changed")
	}

	symlink := filepath.Join(workspaceRoot, "root", "linked")
	if err := os.Symlink(target, symlink); err != nil {
		t.Fatal(err)
	}
	if err := ensureCredentialPathAvailable(w, symlink); err == nil {
		t.Fatal("accepted a symlink credential target")
	}
	if _, err := os.Lstat(symlink); err != nil {
		t.Fatal(err)
	}
}

func TestRewriteNativePathsKeepsLogicalWorkspacePathsAgentOwned(t *testing.T) {
	root := "/private/var/felix/workspaces/WS-1/root"
	got := rewriteNativePaths("cat /workspace/input && test -f /root/id_ed25519", root)
	want := "cat /private/var/felix/workspaces/WS-1/root/input && test -f /root/id_ed25519"
	if got != want {
		t.Fatalf("rewritten command = %q, want %q", got, want)
	}
	shell := rewriteShellNativePaths("sha256sum /workspace/input && test -f /root/ad-secrets/samba-admin-auth", root)
	if shell != "sha256sum '/private/var/felix/workspaces/WS-1/root'/input && test -f /root/ad-secrets/samba-admin-auth" {
		t.Fatalf("shell rewrite = %q", shell)
	}
}

func TestExternalRootPreservesLiteralNativeCommandAndArgvPaths(t *testing.T) {
	root := "/Users/felix/rails/later_bender"
	command := "sed -n '1,20p' mcp/src'/Users/felix/rails/later_bender'.ts; printf ''/Users/felix/rails/later_bender' '/Users/felix/rails/later_bender/root'\\n'"
	if got := nativeShellCommand(command, root, true); got != command {
		t.Fatalf("external shell command was rewritten: %q", got)
	}
	arg := "'/Users/felix/rails/later_bender'/should-be-literal"
	if got := nativeArgValue(arg, root, true); got != arg {
		t.Fatalf("external argv path was rewritten: %q", got)
	}
	if got := nativeShellCommand("cat '/Users/felix/rails/later_bender'/input", root, false); got != "cat '"+root+"'/input" {
		t.Fatalf("internal Workspace alias mapping changed: %q", got)
	}
}

func TestStorePrepareIsIdempotentAndRejectsChangedSpec(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	a, err := s.prepare("WS-7", "native", "WSOP-1", "abc")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.prepare("WS-7", "native", "WSOP-1", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if a.Root != b.Root {
		t.Fatalf("duplicate prepare changed root: %q != %q", a.Root, b.Root)
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir, "workspaces"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d workspace directories, want 1", len(entries))
	}
	if _, err := s.prepare("WS-7", "native", "WSOP-1", "different"); err == nil {
		t.Fatal("changed spec unexpectedly succeeded for same operation")
	}
	if err := os.WriteFile(filepath.Join(a.Root, "root", "retained.txt"), []byte("old data"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := s.prepare("WS-7", "native", "WSOP-2", "different")
	if err != nil {
		t.Fatal(err)
	}
	if c.Root != a.Root {
		t.Fatalf("new incarnation changed active workspace root: %q != %q", c.Root, a.Root)
	}
	archived := s.retiredWorkspaceDir("WS-7", "WSOP-1")
	if got, err := os.ReadFile(filepath.Join(archived, "root", "retained.txt")); err != nil || string(got) != "old data" {
		t.Fatalf("prior Workspace data was not retained: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(c.Root, "root", "retained.txt")); !os.IsNotExist(err) {
		t.Fatalf("new Workspace inherited prior filesystem data: %v", err)
	}
	if err := s.destroy("WS-7"); err != nil {
		t.Fatal(err)
	}
	if err := s.destroy("WS-7"); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceRefCannotEscapeState(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	for _, ref := range []string{"../x", "WS-../x", "WS-1/root", "WS-abc"} {
		if _, err := s.prepare(ref, "native", "op", "hash"); err == nil {
			t.Errorf("accepted malformed ref %q", ref)
		}
	}
}

func TestWorkspaceDestroyDoesNotFollowSymlinkedStateDirectory(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	outside := t.TempDir()
	protected := filepath.Join(outside, "WS-1")
	if err := os.Mkdir(protected, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.Dir, "workspaces")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if err := store.destroy("WS-1"); err == nil {
		t.Fatal("destroy accepted a symlinked Workspace state directory")
	}
	if _, err := os.Stat(protected); err != nil {
		t.Fatalf("destroy crossed the Agent-owned state directory: %v", err)
	}
}

func TestIdentityRoundTripAndRestrictiveMode(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := Store{Dir: t.TempDir()}
	id := &Identity{Ref: "RA-1", ServerURL: "https://example.test", PrivateKey: base64.StdEncoding.EncodeToString(private)}
	if err := s.saveIdentity(id); err != nil {
		t.Fatal(err)
	}
	got, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != id.Ref || got.PrivateKey != id.PrivateKey {
		t.Fatal("identity did not round trip")
	}
	info, err := os.Stat(s.identityPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("identity mode %o is not private", info.Mode().Perm())
	}
}
