//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsV2DurableReport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	root := railsFixtureDir(t)
	binary := filepath.Join(root, "agent")
	runFixtureCommand(t, exec.CommandContext(ctx, "go", "build", "-o", binary, "."))
	fixture := newRailsWSSFixture(t, ctx, root)
	first, _ := fixture.startPuma(t, ctx, "rails-a")
	second, _ := fixture.startPuma(t, ctx, "rails-b")
	fault := &v2LostACK{
		ready: make(chan struct{}, 1), lost: make(chan v2Frame, 1),
		reports: make(chan map[string]any, 4), replayACK: make(chan v2Frame, 1), started: make(chan struct{}, 1),
	}
	proxy := httptest.NewServer(fault.proxy(first, second))
	t.Cleanup(proxy.Close)
	state := filepath.Join(root, "agent-state")
	runFixtureCommand(t, exec.CommandContext(ctx, binary, "enroll", "-server", proxy.URL, "-state", state, "-token", fixture.tokens.EnrollmentToken))

	firstAgent := exec.Command(binary, "run", "-server", proxy.URL, "-state", state)
	firstLog, exited := startControlledFixtureProcess(t, root, "agent-a", firstAgent)
	receiveFixtureEvent(t, ctx, fault.ready)
	api := railsFixtureAPI{base: proxy.URL, token: fixture.tokens.APIToken, client: &http.Client{Timeout: 10 * time.Second}}
	workspaceRef := stringValue(api.request(t, http.MethodPost, "/api/workspaces", `{"target":"RA-1","executor":"native"}`)["ref"])
	submission := api.request(t, http.MethodPost, "/api/workspaces/"+workspaceRef+"/executions",
		`{"argv":["/bin/sh","-c","printf 'run\n' >> runs; while [ ! -f release ]; do sleep 0.05; done; printf 'durable-output-proof'"],"timeout_seconds":30}`)
	ref := stringValue(submission["ref"])
	receiveFixtureEvent(t, ctx, fault.started)
	placement := fixtureEval(t, fixture, `puts JSON.generate(key: RemoteWorkspacePlacement.sole.reporting_key)`)
	workspace := filepath.Join(state, "v2", "workspaces", stringValue(placement["key"]))
	if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	original := receiveFixtureEvent(t, ctx, fault.reports)
	lost := receiveFixtureEvent(t, ctx, fault.lost)
	if lost.Revision != 2 || lost.ExecutionID != ref || lost.ReportID != original["report_id"] || lost.Disposition != "committed" {
		t.Fatal("fault did not capture the exact post-commit terminal ACK")
	}
	fixtureWait(t, ctx, "agent processing the stale ACK", func() bool {
		log, _ := os.ReadFile(firstLog)
		return bytes.Contains(log, []byte("event=ack_ignored generation=1 revision=1"))
	})
	// This is an actual process death, after the first Rails instance committed
	// but before the agent was allowed to read the terminal ACK.
	if err := firstAgent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	receiveFixtureEvent(t, ctx, exited)
	entryPath := filepath.Join(state, "v2", ref+".json")
	entry := readV2FixtureEntry(t, entryPath)
	if entry.Acked != 1 || len(entry.Reports) != 2 || entry.Reports[1].ReportID != lost.ReportID {
		t.Fatal("terminal report was not durable and outstanding after process death")
	}
	assertV2Committed(t, fixture, "pending")

	startFixtureProcess(t, root, "agent-b", exec.Command(binary, "run", "-server", proxy.URL, "-state", state))
	replay := receiveFixtureEvent(t, ctx, fault.reports)
	ack := receiveFixtureEvent(t, ctx, fault.replayACK)
	if ack.ReportID != lost.ReportID || ack.Revision != lost.Revision || ack.ExecutionID != lost.ExecutionID || ack.Generation <= lost.Generation || ack.Disposition != lost.Disposition {
		t.Fatal("the second Rails process did not return the same durable receipt in the new generation")
	}
	delete(original, "generation")
	delete(replay, "generation")
	if !reflect.DeepEqual(original, replay) {
		t.Fatal("agent restart changed terminal report evidence")
	}
	fixtureWait(t, ctx, "durably retired terminal report", func() bool { return readV2FixtureEntry(t, entryPath).Acked == 2 })
	assertV2Committed(t, fixture, "pending", "complete")
	if fault.commandCount.Load() != 1 {
		t.Fatalf("v2 sent %d commands; want one start and no polls", fault.commandCount.Load())
	}
	for path, expected := range map[string]string{filepath.Join(workspace, "runs"): "run\n", filepath.Join(state, "v2", ref+".stdout"): "durable-output-proof"} {
		actual, err := os.ReadFile(path)
		if err != nil || string(actual) != expected {
			t.Fatalf("unexpected local evidence in %s: %v", filepath.Base(path), err)
		}
	}
	if listed := api.request(t, http.MethodGet, "/api/workspaces", ""); len(listed["workspaces"].([]any)) != 1 {
		t.Fatal("current Remote Agent Workspace was not visible through the Workspace API")
	}

	t.Logf("terminal revision 2 survived agent death and was ACKed by a second Puma in generation %d", ack.Generation)
}

const fixtureWorkspaceHelper = `
def prepare_fixture_workspace(agent)
  session = agent.remote_agent_sessions.find_by!(generation: agent.session_generation)
  workspace = agent.user.workspaces.create!(state: "ready", environment: agent.platform,
    architecture: agent.architecture, os_name: agent.platform, os_version: "test", shell: "/bin/bash", last_activity_at: Time.current)
  workspace.create_remote_workspace_placement!(remote_agent: agent, executor: "native", state: "ready", journal_id: session.v2_journal_id,
    operation_id: "WSOP-#{SecureRandom.hex(16)}", spec: { "environment" => agent.platform }, spec_hash: Digest::SHA256.hexdigest(agent.platform))
end
`

func fixtureEval(t *testing.T, fixture railsWSSFixture, code string) map[string]any {
	t.Helper()
	output, err := fixture.command("bundle", "exec", "rails", "runner", fixtureWorkspaceHelper+code).CombinedOutput()
	if err != nil {
		t.Fatalf("Rails fixture: %v\n%s", err, output)
	}
	var result map[string]any
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("Rails fixture JSON: %v\n%s", err, output)
	}
	return result
}

func assertV2Committed(t *testing.T, fixture railsWSSFixture, deliveries ...string) {
	t.Helper()
	data := fixtureEval(t, fixture, `
execution = WorkspaceExecution.sole
events = execution.workspace.workspace_events.where(kind: "execution").order(:sequence).map { |event| event.payload.fetch("state") }
puts JSON.generate(projection: RemoteAgentRuntime.projection(execution), revisions: execution.remote_execution_reports.order(:revision).pluck(:revision), events:)
`)
	view := mapValue(data["projection"])
	if view["state"] != "exited" || view["exit_code"] != float64(0) || view["started_at"] == nil || view["finished_at"] == nil || !slices.Contains(deliveries, stringValue(view["output_delivery"])) {
		t.Fatalf("unexpected terminal projection: %v", view)
	}
	manifest := mapValue(mapValue(view["output"])["stdout"])
	if manifest["retained_bytes"] != float64(len("durable-output-proof")) || manifest["capture_failed"] != false {
		t.Fatal("invalid retained-output manifest")
	}
	if !reflect.DeepEqual(data["revisions"], []any{float64(1), float64(2)}) || !reflect.DeepEqual(data["events"], []any{"queued", "running", "exited"}) {
		t.Fatalf("unexpected transcript or receipts: %v", data)
	}
}

func readV2FixtureEntry(t *testing.T, path string) v2Entry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entry v2Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

type v2LostACK struct {
	commandCount    atomic.Int32
	ready, started  chan struct{}
	reports         chan map[string]any
	lost, replayACK chan v2Frame
}

func (fault *v2LostACK) proxy(first, second *http.Transport) http.Handler {
	return v2FixtureProxy(first, second, func(client, upstream *websocket.Conn, connection int32) {
		go fault.forwardReports(client, upstream)
		fault.forwardFrames(upstream, client, connection)
	})
}

func v2FixtureProxy(first, second *http.Transport, bridge func(client, upstream *websocket.Conn, connection int32)) http.Handler {
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "localhost"})
	forward.Transport = first
	var connections atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != agentStreamPath {
			forward.ServeHTTP(w, r)
			return
		}
		number := connections.Add(1)
		server := first
		if number > 1 {
			server = second
		}
		dialer := websocket.Dialer{NetDialContext: server.DialContext, HandshakeTimeout: 5 * time.Second, Subprotocols: websocket.Subprotocols(r)}
		upstream, response, err := dialer.DialContext(r.Context(), "ws://localhost"+agentStreamPath, http.Header{
			"Authorization": r.Header.Values("Authorization"), "X-Remote-Agent-Journal-Id": r.Header.Values("X-Remote-Agent-Journal-Id"),
		})
		if err != nil {
			status := http.StatusBadGateway
			if response != nil {
				status = response.StatusCode
			}
			http.Error(w, "fixture could not negotiate v2", status)
			return
		}
		defer upstream.Close()
		upgrader := websocket.Upgrader{Subprotocols: []string{upstream.Subprotocol()}}
		client, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer client.Close()
		upstream.SetPingHandler(func(data string) error {
			return client.WriteControl(websocket.PingMessage, []byte(data), time.Now().Add(time.Second))
		})
		client.SetPongHandler(func(data string) error {
			return upstream.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
		})
		bridge(client, upstream, number)
	})
}

func (fault *v2LostACK) forwardReports(client, upstream *websocket.Conn) {
	defer upstream.Close()
	for {
		kind, data, err := client.ReadMessage()
		if err != nil {
			return
		}
		var report map[string]any
		if json.Unmarshal(data, &report) != nil || bytes.Contains(data, []byte("durable-output-proof")) || bytes.Contains(data, []byte("base64")) {
			return
		}
		if report["event"] == "finished" {
			fault.reports <- report
		}
		if upstream.WriteMessage(kind, data) != nil {
			return
		}
	}
}

func (fault *v2LostACK) forwardFrames(upstream, client *websocket.Conn, connection int32) {
	var staleACK []byte
	for {
		kind, data, err := upstream.ReadMessage()
		if err != nil {
			return
		}
		var frame v2Frame
		if json.Unmarshal(data, &frame) != nil {
			return
		}
		if frame.Type == "command" {
			fault.commandCount.Add(1)
		}
		if connection == 1 && frame.Type == "report_ack" && frame.Revision == 2 {
			// An earlier ACK must not retire the newer in-flight report.
			_ = client.WriteMessage(kind, staleACK)
			fault.lost <- frame
			continue
		}
		if client.WriteMessage(kind, data) != nil {
			return
		}
		if connection == 1 && frame.Type == "ready" {
			fault.ready <- struct{}{}
		}
		if frame.Type == "report_ack" && frame.Revision == 1 && connection == 1 {
			staleACK = data
			fault.started <- struct{}{}
		}
		if connection == 2 && frame.Type == "report_ack" && frame.Revision == 2 {
			fault.replayACK <- frame
		}
	}
}
