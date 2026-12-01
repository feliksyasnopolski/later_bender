//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestRailsWSSRecovery runs the CLI Agent and real Puma/Rails on an isolated
// PostgreSQL cluster. Only the test proxy drops frames; neither endpoint has
// test-only protocol paths or shortened heartbeat timers.
func TestRailsWSSRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root := railsFixtureDir(t)
	binary := filepath.Join(root, "agent")
	runFixtureCommand(t, exec.CommandContext(ctx, "go", "build", "-o", binary, "."))
	transport, fixture, railsLog := startRailsWSSFixture(t, ctx, root)
	fault := &wssRecoveryFault{
		withheldReport: make(chan string, 1), deadlineEOF: make(chan int, 1),
		withheldACK: make(chan string, 1), deliveredACK: make(chan string, 1),
	}
	proxy := httptest.NewServer(fault.proxy(transport))
	t.Cleanup(proxy.Close)
	state := filepath.Join(root, "agent-state")
	runFixtureCommand(t, exec.CommandContext(ctx, binary, "enroll", "-server", proxy.URL, "-state", state, "-token", fixture.EnrollmentToken))
	agentRun := exec.Command(binary, "run", "-server", proxy.URL, "-state", state)
	agentRun.Env = append(os.Environ(), "REMOTE_AGENT_WSS_TRACE=1")
	agentLog := startFixtureProcess(t, root, "agent", agentRun)
	api := railsFixtureAPI{base: proxy.URL, token: fixture.APIToken, client: &http.Client{Timeout: 10 * time.Second}}

	// Give authentication a chance to establish the first session before create.
	fixtureWait(t, ctx, "WSS ready", func() bool { return fault.ready.Load() })
	workspace := api.request(t, http.MethodPost, "/api/workspaces", `{"target":"RA-1","executor":"native"}`)
	if workspace["state"] != "ready" {
		t.Fatalf("workspace state = %v, want ready", workspace["state"])
	}
	workspaceRef := stringValue(workspace["ref"])
	w, err := (Store{Dir: state}).loadWorkspace(workspaceRef)
	if err != nil {
		t.Fatal(err)
	}
	execution := api.request(t, http.MethodPost, "/api/workspaces/"+workspaceRef+"/executions",
		`{"command":"printf 'run\n' >> runs; while [ ! -f release ]; do sleep 0.05; done; printf 'stdout-proof'; printf 'stderr-proof' >&2","timeout_seconds":12}`)
	ref := stringValue(execution["ref"])
	statusPath := "/api/workspace-executions/" + ref
	fixtureWait(t, ctx, "confirmed start result in Rails", func() bool {
		return fault.runningACK.Load()
	})
	if err := os.WriteFile(filepath.Join(w.Root, "root", "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	if got := receiveFixtureEvent(t, ctx, fault.withheldReport); got != ref {
		t.Fatalf("withheld execution = %q, want %q", got, ref)
	}
	if got := api.request(t, http.MethodGet, statusPath, ""); got["state"] != "running" || mapValue(got["stdout"])["data"] != "" {
		t.Fatalf("before report delivery: state=%v, want running with no stdout", got["state"])
	}
	if code := receiveFixtureEvent(t, ctx, fault.deadlineEOF); code != websocket.CloseAbnormalClosure {
		t.Fatalf("Rails socket close observed at proxy = %d, want synthesized 1006", code)
	}
	if got := receiveFixtureEvent(t, ctx, fault.withheldACK); got != ref {
		t.Fatalf("withheld ACK execution = %q, want %q", got, ref)
	}
	if got := receiveFixtureEvent(t, ctx, fault.deliveredACK); got != ref {
		t.Fatalf("delivered ACK execution = %q, want %q", got, ref)
	}

	result := api.request(t, http.MethodGet, statusPath, "")
	if result["state"] != "exited" || result["exit_code"] != float64(0) {
		t.Fatalf("terminal result: state=%v exit_code=%v", result["state"], result["exit_code"])
	}
	for stream, expected := range map[string]string{"stdout": "stdout-proof", "stderr": "stderr-proof"} {
		output := mapValue(result[stream])
		if output["data"] != expected || output["inline_complete"] != true {
			t.Fatalf("%s projection did not match retained bytes", stream)
		}
	}
	runs, err := os.ReadFile(filepath.Join(w.Root, "root", "runs"))
	if err != nil || string(runs) != "run\n" {
		t.Fatalf("spawn marker = %q (%v), want one start", runs, err)
	}
	transcript := api.request(t, http.MethodPost, "/api/workspaces/"+workspaceRef+"/transcript", `{}`)
	terminals := 0
	for _, event := range transcript["events"].([]any) {
		if fields := mapValue(event); fields["execution"] == ref && fields["state"] == "exited" {
			terminals++
		}
	}
	if terminals != 1 {
		t.Fatalf("terminal transcript events = %d, want 1", terminals)
	}

	assertWSSRecoveryLogs(t, ctx, railsLog, agentLog, ref, fixture)
}

type wssRecoveryFault struct {
	ready          atomic.Bool
	runningACK     atomic.Bool
	connections    atomic.Int32
	withheldReport chan string
	deadlineEOF    chan int
	withheldACK    chan string
	deliveredACK   chan string
}

func (fault *wssRecoveryFault) proxy(transport *http.Transport) http.Handler {
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "localhost"})
	forward.Transport = transport
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/remote-agent/stream" {
			forward.ServeHTTP(w, r)
			return
		}
		dialer := websocket.Dialer{NetDialContext: transport.DialContext, HandshakeTimeout: 5 * time.Second}
		upstream, response, err := dialer.DialContext(r.Context(), "ws://localhost"+r.URL.Path, http.Header{"Authorization": r.Header.Values("Authorization")})
		if err != nil {
			http.Error(w, "fixture could not dial Rails WSS", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		upgrader := websocket.Upgrader{}
		client, err := upgrader.Upgrade(w, r, http.Header{
			"X-Remote-Agent-Connection-Id": response.Header.Values("X-Remote-Agent-Connection-Id"),
			"X-Remote-Agent-Generation":    response.Header.Values("X-Remote-Agent-Generation"),
		})
		if err != nil {
			return
		}
		defer client.Close()
		connection := fault.connections.Add(1)
		go fault.forwardAgent(client, upstream, connection)
		fault.forwardRails(upstream, client, connection)
	})
}

func (fault *wssRecoveryFault) forwardAgent(client, upstream *websocket.Conn, connection int32) {
	defer upstream.Close()
	withheld := false
	for {
		frame, body, err := client.ReadMessage()
		if err != nil {
			return
		}
		if connection == 1 {
			var msg map[string]any
			if json.Unmarshal(body, &msg) == nil {
				switch msg["type"] {
				case "heartbeat", "pong":
					continue
				case "result":
					if msg["status"] == "exited" {
						if !withheld {
							fault.withheldReport <- stringValue(msg["execution"])
							withheld = true
						}
						continue
					}
				}
			}
		}
		if upstream.WriteMessage(frame, body) != nil {
			return
		}
	}
}

func (fault *wssRecoveryFault) forwardRails(upstream, client *websocket.Conn, connection int32) {
	delivered := false
	for {
		frame, body, err := upstream.ReadMessage()
		if err != nil {
			if connection == 1 {
				code, _ := websocketClose(err)
				fault.deadlineEOF <- code
			}
			return
		}
		var msg map[string]any
		_ = json.Unmarshal(body, &msg)
		if connection == 2 && msg["type"] == "ack" && msg["state"] == "exited" {
			fault.withheldACK <- stringValue(msg["execution"])
			return
		}
		if client.WriteMessage(frame, body) != nil {
			return
		}
		switch msg["type"] {
		case "ready":
			fault.ready.Store(true)
		case "ack":
			if msg["state"] == "running" {
				fault.runningACK.Store(true)
			}
			if connection == 3 && msg["state"] == "exited" && !delivered {
				fault.deliveredACK <- stringValue(msg["execution"])
				delivered = true
			}
		}
	}
}

type railsFixtureTokens struct {
	APIToken        string `json:"api_token"`
	EnrollmentToken string `json:"enrollment_token"`
}

func startRailsWSSFixture(t *testing.T, ctx context.Context, root string) (*http.Transport, railsFixtureTokens, string) {
	t.Helper()
	fixture := newRailsWSSFixture(t, ctx, root)
	transport, log := fixture.startPuma(t, ctx, "rails")
	return transport, fixture.tokens, log
}

type railsWSSFixture struct {
	root, backend string
	command       func(string, ...string) *exec.Cmd
	tokens        railsFixtureTokens
}

func railsFixtureDir(t *testing.T) string {
	t.Helper()
	// PostgreSQL and Puma need short Unix socket paths even on macOS, where
	// TMPDIR already includes a long per-user prefix. Canonicalize it for cwd checks.
	root, err := os.MkdirTemp("", "lbwss-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func newRailsWSSFixture(t *testing.T, ctx context.Context, root string) railsWSSFixture {
	t.Helper()
	pgData := filepath.Join(root, "pgdata")
	runFixtureCommand(t, exec.CommandContext(ctx, "initdb", "-D", pgData, "-A", "trust", "-U", "postgres", "--encoding=UTF8", "--locale=C"))
	startFixtureProcess(t, root, "postgres", exec.Command("postgres", "-D", pgData, "-h", "", "-k", root, "-p", "5432", "-c", "logging_collector=off"))
	fixtureWait(t, ctx, "disposable PostgreSQL", func() bool {
		return exec.CommandContext(ctx, "pg_isready", "-h", root, "-p", "5432", "-U", "postgres").Run() == nil
	})

	backend, err := filepath.Abs("../backend")
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "tokens.json")
	command := func(name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = backend
		cmd.Env = append(os.Environ(), "RAILS_ENV=test", "RACK_ENV=test", "REMOTE_AGENT_WSS_TRACE=1", "LB_WSS_FIXTURE_TOKENS="+tokenPath,
			"REDIS_URL=", "WORKSPACE_RUNNER_URL=", "ELASTICSEARCH_URL=http://127.0.0.1:1",
			"DATABASE_URL=postgresql:///later_bender_test?host="+url.PathEscape(root)+"&port=5432&username=postgres")
		return cmd
	}
	runFixtureCommand(t, command("bundle", "exec", "rails", "db:create", "db:schema:load"))
	runFixtureCommand(t, command("bundle", "exec", "rails", "runner", `
user = User.create!(username: "wss-fixture", password: SecureRandom.hex(16))
_, api_token = ApiToken.issue!(user:, name: "wss-fixture")
_, enrollment_token = RemoteAgentEnrollmentToken.issue!(user:)
File.write(ENV.fetch("LB_WSS_FIXTURE_TOKENS"), JSON.generate(api_token:, enrollment_token:))
`))
	tokenData, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	var tokens railsFixtureTokens
	if err := json.Unmarshal(tokenData, &tokens); err != nil {
		t.Fatal(err)
	}
	return railsWSSFixture{root: root, backend: backend, command: command, tokens: tokens}
}

func (fixture railsWSSFixture) startPuma(t *testing.T, ctx context.Context, name string) (*http.Transport, string) {
	t.Helper()
	pumaSocket := filepath.Join(fixture.root, name+".sock")
	rackup := filepath.Join(fixture.root, name+".ru")
	config := fmt.Sprintf("require %q\nRails.logger = ActiveSupport::Logger.new($stdout)\nRails.logger.level = Logger::INFO\nrun Rails.application\n", filepath.Join(fixture.backend, "config/environment"))
	if err := os.WriteFile(rackup, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	railsLog := startFixtureProcess(t, fixture.root, name, fixture.command("bundle", "exec", "puma", "-C", "-", "-b", "unix://"+pumaSocket, rackup))
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", pumaSocket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	fixtureWait(t, ctx, "real Rails over Puma", func() bool {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/up", nil)
		response, err := transport.RoundTrip(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	return transport, railsLog
}

type railsFixtureAPI struct {
	base, token string
	client      *http.Client
}

func (api railsFixtureAPI) request(t *testing.T, method, path, body string) map[string]any {
	t.Helper()
	request, err := http.NewRequest(method, api.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+api.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := api.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		t.Fatalf("%s %s: %s", method, path, response.Status)
	}
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func runFixtureCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(cmd.Path), err, output)
	}
}

func startFixtureProcess(t *testing.T, root, name string, cmd *exec.Cmd) string {
	t.Helper()
	path, _ := startControlledFixtureProcess(t, root, name, cmd)
	return path
}

func startControlledFixtureProcess(t *testing.T, root, name string, cmd *exec.Cmd) (string, <-chan struct{}) {
	t.Helper()
	path := filepath.Join(root, name+".log")
	logFile, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			output, _ := os.ReadFile(path)
			t.Logf("%s fixture log:\n%s", name, output)
		}
	})
	return path, done
}

func fixtureWait(t *testing.T, ctx context.Context, description string, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

func receiveFixtureEvent[T any](t *testing.T, ctx context.Context, event <-chan T) T {
	t.Helper()
	select {
	case value := <-event:
		return value
	case <-ctx.Done():
		t.Fatalf("waiting for injected WSS event: %v", ctx.Err())
		var zero T
		return zero
	}
}

func assertWSSRecoveryLogs(t *testing.T, ctx context.Context, railsLog, agentLog, ref string, tokens railsFixtureTokens) {
	t.Helper()
	contains := func(line []byte, fields ...string) bool {
		for _, field := range fields {
			if !bytes.Contains(line, []byte(field)) {
				return false
			}
		}
		return true
	}
	hasLine := func(output []byte, fields ...string) bool {
		for _, line := range bytes.Split(output, []byte("\n")) {
			if contains(line, fields...) {
				return true
			}
		}
		return false
	}
	fixtureWait(t, ctx, "Agent ACK diagnostic", func() bool {
		output, _ := os.ReadFile(agentLog)
		return hasLine(output, "INFO ack_received", "status=exited", "execution="+ref)
	})
	railsOutput, err := os.ReadFile(railsLog)
	if err != nil {
		t.Fatal(err)
	}
	var connectionID string
	var closedGeneration string
	for _, line := range bytes.Split(railsOutput, []byte("\n")) {
		_, body, found := bytes.Cut(line, []byte("remote_agent_wss {"))
		if !found {
			continue
		}
		var event map[string]any
		if json.Unmarshal(append([]byte("{"), body...), &event) == nil && event["reason"] == "heartbeat_deadline" {
			connectionID = stringValue(event["connection_id"])
			closedGeneration = fmt.Sprint(event["generation"])
			if event["heartbeat_age_ms"] != nil || event["matched_pong_age_ms"] != nil {
				t.Fatal("Rails counted a heartbeat or matched pong that the proxy withheld")
			}
			break
		}
	}
	if connectionID == "" {
		t.Fatal("Rails did not identify heartbeat_deadline as its close reason")
	}
	agentOutput, err := os.ReadFile(agentLog)
	if err != nil {
		t.Fatal(err)
	}
	if !hasLine(agentOutput, "INFO connection_closed", "connection_id="+connectionID, "generation="+closedGeneration+" ", "close_code=1006") {
		t.Fatal("Agent did not record code 1006 for the same Rails connection")
	}
	if !hasLine(railsOutput, `"event":"ping_sent"`, connectionID) || !hasLine(agentOutput, "INFO pong_matched", "connection_id="+connectionID, "rtt_ms=") {
		t.Fatal("missing heartbeat timings for the failing connection")
	}
	for _, check := range []struct {
		output []byte
		key    string
		status string
	}{
		{railsOutput, `"event":"result_ingested"`, `"status":"exited"`}, {railsOutput, `"event":"ack_sent"`, `"status":"exited"`},
		{agentOutput, "INFO result_sent", "status=exited"}, {agentOutput, "INFO ack_received", "status=exited"},
	} {
		if !hasLine(check.output, check.key, check.status, ref) {
			t.Fatalf("missing execution diagnostic %q", check.key)
		}
	}
	for _, output := range [][]byte{railsOutput, agentOutput} {
		for _, private := range []string{tokens.APIToken, tokens.EnrollmentToken, "stdout-proof", "stderr-proof",
			base64.StdEncoding.EncodeToString([]byte("stdout-proof")), base64.StdEncoding.EncodeToString([]byte("stderr-proof"))} {
			if hasLine(output, "remote_agent_wss", private) {
				t.Fatal("WSS diagnostics contained a fixture token, command or output data")
			}
		}
	}
	t.Logf("Rails heartbeat_deadline and Agent 1006 matched on generation %s; terminal result and lost ACK recovered", closedGeneration)
}
