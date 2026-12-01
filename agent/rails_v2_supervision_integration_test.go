//go:build rails_integration && (linux || darwin)

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type reconnectFixtureTransport func(*http.Request) (*http.Response, error)

func (transport reconnectFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestRailsV2NetworkRestartWaitsForRunningExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	ready := make(chan v2Frame, 2)
	var offline atomic.Bool
	pilot := newV2AdmissionFixture(t, ctx, func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
		if number == 1 && frame.Type == "report" && frame.Revision == 1 {
			offline.Store(true)
			return false
		}
		return upstream.WriteMessage(kind, raw) == nil
	}, func(frame v2Frame, _ int32, client *websocket.Conn, kind int, raw []byte) bool {
		if err := client.WriteMessage(kind, raw); err != nil {
			return false
		}
		if frame.Type == "ready" {
			ready <- frame
		}
		return true
	})
	store := Store{Dir: pilot.state}
	identity, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	var offlineAttempts atomic.Int32
	retriedAfterDeadline := make(chan struct{})
	transport := reconnectFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if offline.Load() {
			switch offlineAttempts.Add(1) {
			case 1:
				// Simulate a wedged auth POST through the recovery deadline.
				<-req.Context().Done()
				return nil, req.Context().Err()
			case 2:
				close(retriedAfterDeadline)
			}
			return nil, errors.New("fixture control plane offline")
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	client := &Client{Base: pilot.url, HTTP: &http.Client{Transport: transport, Timeout: 20 * time.Second}}
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- runAgent(ctx, client, store, identity, 3*time.Second)
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	first := receiveFixtureEvent(t, ctx, ready)
	submission := pilot.submit(t, "while [ ! -f release ]; do sleep 0.05; done; exit 7")
	select {
	case <-retriedAfterDeadline:
	case err := <-done:
		t.Fatalf("agent exited while an execution was running: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	workspace := filepath.Join(pilot.state, "v2", "workspaces", stringValue(submission["placement"]))
	if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	requireControlPlaneRestart(t, done)
	entryPath := filepath.Join(pilot.state, "v2", stringValue(submission["ref"])+".json")
	entry := readV2FixtureEntry(t, entryPath)
	if len(entry.Reports) != 2 || entry.Reports[1].Event != "finished" || entry.Reports[1].StopCause != "" ||
		entry.Reports[1].ExitCode == nil || *entry.Reports[1].ExitCode != 7 {
		t.Fatalf("execution did not finish naturally before network recovery exit: %+v", entry.Reports)
	}
	pilot.startAgent(t, "network-recovery-restarted")
	if next := receiveFixtureEvent(t, ctx, ready); next.Generation <= first.Generation {
		t.Fatalf("replacement did not establish a new session: %+v", next)
	}
	fixtureWait(t, ctx, "terminal report replayed after recovery restart", func() bool {
		return readV2FixtureEntry(t, entryPath).Acked == 2
	})
}

func TestRailsV2SupervisesParallelExecutionsAcrossReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
	defer cancel()
	ready := make(chan v2Frame, 8)
	heldGrant := make(chan v2Frame, 1)
	liveOutput := make(chan v2Frame, 16)
	cancelDelivery := make(chan v2Frame, 8)
	var noSpawn, runningCancel string // Only the first socket's Railsward relay touches these.
	var delayedGrant []byte
	pilot := newV2AdmissionFixture(t, ctx, func(_ v2Frame, _ int32, upstream *websocket.Conn, kind int, raw []byte) bool {
		return upstream.WriteMessage(kind, raw) == nil
	}, func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
		if number == 1 {
			switch {
			case frame.Type == "command" && strings.Contains(frame.SpecJSON, "never-spawn"):
				noSpawn = frame.ExecutionID
			case frame.Type == "command" && strings.Contains(frame.SpecJSON, "cancel-live"):
				runningCancel = frame.ExecutionID
			case frame.Type == "command_ack" && frame.ExecutionID == noSpawn && frame.Disposition == "authorized":
				delayedGrant = raw
				heldGrant <- frame
				return true
			case frame.Type == "cancel_execution" && frame.ExecutionID == noSpawn:
				if client.WriteMessage(kind, raw) != nil || client.WriteMessage(kind, delayedGrant) != nil {
					return false
				}
				cancelDelivery <- frame
				return true
			case frame.Type == "cancel_execution" && frame.ExecutionID == runningCancel:
				cancelDelivery <- frame
				return false // The committed cancellation must replay on the next socket.
			}
		}
		switch frame.Type {
		case "ready":
			ready <- frame
		case "output_ack":
			if frame.Stream == "stdout" && frame.Part == "output_chunk" {
				liveOutput <- frame
			}
		case "cancel_execution":
			cancelDelivery <- frame
		}
		return client.WriteMessage(kind, raw) == nil
	})
	agent, _, exited := pilot.startAgent(t, "supervision-agent")
	first := receiveFixtureEvent(t, ctx, ready)
	refs := fixtureEval(t, pilot.fixture, `
placement = prepare_fixture_workspace(RemoteAgent.find_by!(ref: "RA-1"))
submit = ->(script, seconds) { RemoteAgentRuntime.submit!(placement, argv: ["/bin/sh", "-c", script], timeout_seconds: seconds).ref }
puts JSON.generate(placement: placement.reporting_key,
  cancel: submit.call("trap '' TERM; printf cancel-live; for i in $(seq 1 400); do sleep 0.05; done", 25),
  peer: submit.call("printf peer-live; for i in $(seq 1 400); do if [ -f release ]; then printf '%s' -done; exit 7; fi; sleep 0.05; done", 25),
  never: submit.call("touch never-spawn", 25))
`)
	grant := receiveFixtureEvent(t, ctx, heldGrant)
	if grant.ExecutionID != refs["never"] {
		t.Fatal("did not delay the intended committed grant")
	}
	seen := make(map[string]bool)
	for len(seen) < 2 {
		ack := receiveFixtureEvent(t, ctx, liveOutput)
		if ack.ExecutionID == refs["peer"] || ack.ExecutionID == refs["cancel"] {
			seen[ack.ExecutionID] = true
		}
	}
	workspace := filepath.Join(pilot.state, "v2", "workspaces", stringValue(refs["placement"]))
	for ref := range seen {
		if entry := readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", ref+".json")); len(entry.Reports) != 1 || entry.Reports[0].Event != "started" {
			t.Fatalf("%s did not produce live output while its peer was running: %+v", ref, entry.Reports)
		}
	}
	fixtureEval(t, pilot.fixture, `RemoteAgentRuntime.cancel!(WorkspaceExecution.find_by!(sequence: 3)); puts "{}"`)
	if stop := receiveFixtureEvent(t, ctx, cancelDelivery); stop.ExecutionID != refs["never"] || stop.ReceiptID != grant.ReceiptID {
		t.Fatalf("stop was not bound to the committed claim: %+v", stop)
	}
	neverPath := filepath.Join(pilot.state, "v2", grant.ExecutionID+".json")
	fixtureWait(t, ctx, "no-spawn cancellation committed", func() bool { return readV2FixtureEntry(t, neverPath).Acked == 1 })
	if entry := readV2FixtureEntry(t, neverPath); entry.SpawnIntent || entry.Reports[0].Event != "not_started" || entry.Reports[0].Reason != "cancelled" {
		t.Fatalf("a superseded grant reached spawn or changed the report: %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(workspace, "never-spawn")); !os.IsNotExist(err) {
		t.Fatalf("cancelled command left a spawn marker: %v", err)
	}
	fixtureEval(t, pilot.fixture, `RemoteAgentRuntime.cancel!(WorkspaceExecution.find_by!(sequence: 1)); puts "{}"`)
	lost := receiveFixtureEvent(t, ctx, cancelDelivery)
	second := receiveFixtureEvent(t, ctx, ready)
	replayed := receiveFixtureEvent(t, ctx, cancelDelivery)
	if lost.ExecutionID != refs["cancel"] || lost.Generation != first.Generation || replayed.Generation != second.Generation ||
		replayed.Generation <= lost.Generation || replayed.CancelID != lost.CancelID || replayed.ReceiptID != lost.ReceiptID {
		t.Fatalf("a dropped stop did not replay with the same identity: %+v => %+v", lost, replayed)
	}
	if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	timeout := fixtureEval(t, pilot.fixture, `
placement = RemoteWorkspacePlacement.sole
execution = RemoteAgentRuntime.submit!(placement, timeout_seconds: 0.75,
  argv: ["/bin/sh", "-c", "trap 'printf term >&2; exit 42' TERM; printf timeout-live; for i in $(seq 1 400); do sleep 0.05; done"])
puts JSON.generate(ref: execution.ref)
`)
	refs["timeout"] = timeout["ref"]
	for _, key := range []string{"cancel", "peer", "timeout"} {
		path := filepath.Join(pilot.state, "v2", stringValue(refs[key])+".json")
		fixtureWait(t, ctx, key+" finished with verified output", func() bool {
			if _, err := os.Stat(path); err != nil {
				return false
			}
			entry := readV2FixtureEntry(t, path)
			return entry.Acked == 2 && entry.OutputDone["stdout"] && entry.OutputDone["stderr"]
		})
		if key == "timeout" {
			entry := readV2FixtureEntry(t, path)
			elapsed := entry.Reports[1].FinishedAt.Sub(*entry.Reports[0].StartedAt)
			if elapsed < 750*time.Millisecond || elapsed > 5*time.Second {
				t.Fatalf("configured timeout did not bound the observed run: %s", elapsed)
			}
		}
	}
	data := fixtureEval(t, pilot.fixture, `
puts JSON.generate(WorkspaceExecution.order(:sequence).to_h { |execution|
  [execution.ref, RemoteAgentRuntime.projection(execution).merge(stdout: execution.stdout_data, stderr: execution.stderr_data,
    revisions: execution.remote_execution_reports.order(:revision).pluck(:revision))]
})
`)
	for key, want := range map[string]map[string]any{
		"never":   {"state": "not_started", "started_at": nil, "exit_code": nil, "revisions": []any{float64(1)}},
		"cancel":  {"state": "cancelled", "stop_cause": "cancelled", "terminating_signal": "SIGKILL", "exit_code": float64(-1), "stdout": "cancel-live"},
		"peer":    {"state": "exited", "stop_cause": nil, "terminating_signal": nil, "exit_code": float64(7), "stdout": "peer-live-done"},
		"timeout": {"state": "timed_out", "stop_cause": "timeout", "terminating_signal": nil, "exit_code": float64(42), "stdout": "timeout-live"},
	} {
		got := mapValue(data[stringValue(refs[key])])
		if key != "never" {
			want["revisions"] = []any{float64(1), float64(2)}
			want["output_delivery"] = "complete"
		}
		for field, value := range want {
			if !reflect.DeepEqual(got[field], value) {
				t.Fatalf("%s %s: got %v, want %v (projection: %v)", key, field, got[field], value, got)
			}
		}
		if key == "timeout" && !strings.HasSuffix(stringValue(got["stderr"]), "term") {
			t.Fatalf("timeout did not retain the TERM handler output: %v", got["stderr"])
		}
	}

	// An interrupt of the agent is a graceful service stop. A live child is reaped
	// and the terminal observation is durable even though WSS is closed.
	shutdown := pilot.submit(t, "printf shutdown-live; for i in $(seq 1 400); do sleep 0.05; done")
	shutdownRef := stringValue(shutdown["ref"])
	for receiveFixtureEvent(t, ctx, liveOutput).ExecutionID != shutdownRef {
	}
	if err := agent.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	receiveFixtureEvent(t, ctx, exited)
	entry := readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", shutdownRef+".json"))
	if len(entry.Reports) != 2 || entry.Reports[1].StopCause != "agent_shutdown" || entry.Reports[1].TerminatingSignal != "SIGTERM" {
		t.Fatalf("agent shutdown did not durably observe child exit: %+v", entry.Reports)
	}
	pilot.startAgent(t, "supervision-agent-restarted")
	if newSession := receiveFixtureEvent(t, ctx, ready); newSession.Generation <= second.Generation {
		t.Fatal("agent did not reconnect in a new generation after graceful stop")
	}
	fixtureWait(t, ctx, "graceful exit replayed after restart", func() bool {
		return readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", shutdownRef+".json")).Acked == 2
	})
}
