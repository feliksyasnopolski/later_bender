//go:build rails_integration && (linux || darwin)

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsV2DestroyFencesAndReplaysCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	ready, started := make(chan v2Frame, 8), make(chan v2Frame, 8)
	heldGrant, stopped := make(chan v2Frame, 1), make(chan v2Frame, 8)
	input := make(chan v2InputACK, 4)
	inputDispatched := make(chan v2Frame, 2)
	results := make(chan v2CleanupResult, 8)
	var delayed []byte
	var delayedRef string // Only the first socket's outbound relay touches these.
	pilot := newV2AdmissionFixture(t, ctx, func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
		switch frame.Type {
		case "input_ack":
			var ack v2InputACK
			if json.Unmarshal(raw, &ack) != nil {
				return false
			}
			input <- ack
		case "cleanup_result":
			var result v2CleanupResult
			if json.Unmarshal(raw, &result) != nil {
				return false
			}
			results <- result
			if number == 1 && result.Outcome == "confirmed" {
				return true // Leave Rails with no cleanup evidence until restart.
			}
		}
		return upstream.WriteMessage(kind, raw) == nil
	}, func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
		switch frame.Type {
		case "ready":
			ready <- frame
		case "report_ack":
			if frame.Revision == 1 {
				started <- frame
			}
		case "command":
			if number == 1 && strings.Contains(frame.SpecJSON, "must-not-spawn") {
				delayedRef = frame.ExecutionID
			}
		case "command_ack":
			if number == 1 && frame.ExecutionID == delayedRef && frame.Disposition == "authorized" {
				delayed = raw
				heldGrant <- frame
				return true
			}
		case "cancel_execution":
			stopped <- frame
			if number == 1 && frame.ExecutionID == delayedRef {
				return client.WriteMessage(kind, raw) == nil && client.WriteMessage(kind, delayed) == nil
			}
		case "input_execution":
			if frame.InputFinal {
				if client.WriteMessage(kind, raw) != nil {
					return false
				}
				inputDispatched <- frame
				return true
			}
		}
		return client.WriteMessage(kind, raw) == nil
	})
	agent, _, exited := pilot.startAgent(t, "destroy-agent")
	first := receiveFixtureEvent(t, ctx, ready)
	refs := fixtureEval(t, pilot.fixture, `
agent = RemoteAgent.find_by!(ref: "RA-1")
p = prepare_fixture_workspace(agent)
peer = prepare_fixture_workspace(agent)
pipe = RemoteAgentRuntime.submit!(p, command: "trap '' TERM; echo pipe; touch keep; exec sleep 45", cwd: "/workspace", stdin: "prefill", interactive: true, timeout_seconds: 45)
tty = RemoteAgentRuntime.submit!(p, command: "stty -icanon -echo; trap '' TERM; echo tty; exec sleep 45", pty: true, timeout_seconds: 45)
other = RemoteAgentRuntime.submit!(peer, command: "while [ ! -f release ]; do sleep 0.05; done; printf peer-finished", cwd: "/workspace", timeout_seconds: 45)
puts JSON.generate(workspace: p.workspace.ref, key: p.reporting_key, peer: peer.reporting_key, pipe: pipe.ref, tty: tty.ref, other: other.ref)
`)
	for i := 0; i < 3; i++ {
		receiveFixtureEvent(t, ctx, started)
	}
	delayedStart := fixtureEval(t, pilot.fixture, `
p = Workspace.find_by!(ref: "WS-1").remote_workspace_placement
puts JSON.generate(ref: RemoteAgentRuntime.submit!(p, command: "touch must-not-spawn", cwd: "/workspace").ref)
`)
	grant := receiveFixtureEvent(t, ctx, heldGrant)
	if grant.ExecutionID != delayedStart["ref"] {
		t.Fatal("wrong in-flight grant")
	}
	root := filepath.Join(pilot.state, "v2", "workspaces", stringValue(refs["key"]))
	external := filepath.Join(pilot.root, "outside")
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "keep"), []byte("external"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	fixtureEval(t, pilot.fixture, `
p = Workspace.find_by!(ref: "WS-1")
p.workspace_executions.where(sequence: [1, 2]).order(:id).each { |e| RemoteAgentRuntime.input!(e, data: "x" * 65_536) }
puts "{}"
`)
	for i := 0; i < 2; i++ {
		receiveFixtureEvent(t, ctx, inputDispatched)
	}
	api := railsFixtureAPI{base: pilot.url, token: pilot.fixture.tokens.APIToken, client: &http.Client{Timeout: 5 * time.Second}}
	path := "/api/workspaces/" + stringValue(refs["workspace"])
	assertStopping := func() {
		t.Helper()
		if status := api.request(t, http.MethodDelete, path, ""); status["destroyed"] != false || status["state"] != "stopping" {
			t.Fatalf("destroy claimed cleanup without a receipt: %v", status)
		}
	}
	assertStopping()
	for i := 0; i < 2; i++ {
		ack := receiveFixtureEvent(t, ctx, input)
		if ack.Complete || ack.BytesWritten >= v2InputLimit {
			t.Fatalf("blocked stdin/PTY unexpectedly completed: %+v", ack)
		}
	}
	firstStop := receiveFixtureEvent(t, ctx, stopped)
	if firstStop.Generation != first.Generation {
		t.Fatal("stop was not delivered to its original generation")
	}
	if _, err := os.Stat(filepath.Join(root, "keep")); err != nil {
		t.Fatalf("workspace data disappeared during the stop grace period: %v", err)
	}
	peerRoot := filepath.Join(pilot.state, "v2", "workspaces", stringValue(refs["peer"]))
	if err := os.WriteFile(filepath.Join(peerRoot, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	state := fixtureEval(t, pilot.fixture, `
p = Workspace.find_by!(ref: "WS-1").remote_workspace_placement
begin
  RemoteAgentRuntime.submit!(p, command: "touch after-fence")
  raise "submit passed the destroy gate"
rescue RemoteAgentRuntime::Invalid
end
puts JSON.generate(id: p.operation_id)
`)
	var result v2CleanupResult
	for result.Outcome != "confirmed" {
		result = receiveFixtureEvent(t, ctx, results)
	}
	if result.Operation != state["id"] || result.Generation != first.Generation {
		t.Fatalf("unexpected first cleanup receipt: %+v", result)
	}
	assertStopping()
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("local receipt without cleanup: %v", err)
	}
	stopV2FixtureAgent(t, ctx, agent, exited)
	pilot.startAgent(t, "destroy-agent-restarted")
	second := receiveFixtureEvent(t, ctx, ready)
	for result.Generation != second.Generation || result.Outcome != "confirmed" {
		result = receiveFixtureEvent(t, ctx, results)
	}
	if result.Operation != state["id"] || second.Generation <= first.Generation || result.JournalID != first.JournalID {
		t.Fatalf("cleanup did not reconcile across a new agent process: %+v", result)
	}
	fixtureWait(t, ctx, "public destroy confirmation", func() bool {
		return api.request(t, http.MethodDelete, path, "")["destroyed"] == true
	})
	for _, key := range []string{"pipe", "tty", "other"} {
		ref := stringValue(refs[key])
		waitV2FixtureTerminal(t, ctx, pilot, ref, true)
		entry := readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", ref+".json"))
		if key != "other" && (entry.Reports[1].StopCause != "cancelled" || entry.Reports[1].TerminatingSignal != "SIGKILL") {
			t.Fatalf("%s did not reap under destroy: %+v", key, entry.Reports)
		}
		if key == "other" && entry.Reports[1].StopCause != "" {
			t.Fatalf("unrelated placement stopped: %+v", entry.Reports)
		}
	}
	delayedEntry := readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", grant.ExecutionID+".json"))
	if delayedEntry.SpawnIntent || len(delayedEntry.Reports) != 1 || delayedEntry.Reports[0].Event != "not_started" {
		t.Fatalf("delayed grant crossed the local fence: %+v", delayedEntry)
	}
	if data, err := os.ReadFile(filepath.Join(external, "keep")); err != nil || string(data) != "external" {
		t.Fatalf("external data changed: %q, %v", data, err)
	}
	if detail := api.request(t, http.MethodGet, path+"/executions/"+stringValue(refs["pipe"]), ""); detail["state"] != "cancelled" {
		t.Fatalf("execution evidence unavailable after destroy: %v", detail)
	}
}

func TestRailsV2DestroyAfterAbruptOwnerLossStaysPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	ready, startACK, lostStop := make(chan v2Frame, 4), make(chan v2Frame, 1), make(chan v2Frame, 1)
	pilot := newV2AdmissionFixture(t, ctx, func(_ v2Frame, _ int32, upstream *websocket.Conn, kind int, raw []byte) bool {
		return upstream.WriteMessage(kind, raw) == nil
	}, func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
		switch frame.Type {
		case "ready":
			ready <- frame
		case "report_ack":
			if frame.Revision == 1 {
				startACK <- frame
			}
		case "cancel_execution":
			if number == 1 {
				lostStop <- frame
				return true // Leave the stop undelivered while the owner is killed.
			}
		}
		return client.WriteMessage(kind, raw) == nil
	})
	agent, _, exited := pilot.startAgent(t, "before-owner-crash")
	first := receiveFixtureEvent(t, ctx, ready)
	refs := fixtureEval(t, pilot.fixture, `
p = prepare_fixture_workspace(RemoteAgent.find_by!(ref: "RA-1"))
e = RemoteAgentRuntime.submit!(p, command: "touch evidence; exec sleep 8", cwd: "/workspace", timeout_seconds: 20)
puts JSON.generate(workspace: p.workspace.ref, key: p.reporting_key, execution: e.ref)
`)
	receiveFixtureEvent(t, ctx, startACK)
	root := filepath.Join(pilot.state, "v2", "workspaces", stringValue(refs["key"]))
	fixtureWait(t, ctx, "workspace data from live owner", func() bool {
		_, err := os.Stat(filepath.Join(root, "evidence"))
		return err == nil
	})
	api := railsFixtureAPI{base: pilot.url, token: pilot.fixture.tokens.APIToken, client: &http.Client{Timeout: 5 * time.Second}}
	path := "/api/workspaces/" + stringValue(refs["workspace"])
	if status := api.request(t, http.MethodDelete, path, ""); status["destroyed"] != false {
		t.Fatalf("accepted destroy while owner was alive: %v", status)
	}
	receiveFixtureEvent(t, ctx, lostStop)
	stopV2FixtureAgent(t, ctx, agent, exited)
	pilot.startAgent(t, "after-owner-crash")
	second := receiveFixtureEvent(t, ctx, ready)
	if second.Generation <= first.Generation || second.JournalID != first.JournalID {
		t.Fatal("restart did not reconnect with the same journal")
	}
	fixtureWait(t, ctx, "public lost execution", func() bool {
		return api.request(t, http.MethodGet, path+"/executions/"+stringValue(refs["execution"]), "")["state"] == "lost"
	})
	if status := api.request(t, http.MethodDelete, path, ""); status["destroyed"] != false || status["state"] != "stopping" {
		t.Fatalf("unknown process exit authorized cleanup: %v", status)
	}
	if _, err := os.Stat(filepath.Join(root, "evidence")); err != nil {
		t.Fatalf("workspace data disappeared after an unobserved exit: %v", err)
	}
}
