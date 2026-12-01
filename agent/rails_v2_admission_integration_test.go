//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsV2AdmissionRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	ready := make(chan v2Frame, 8)
	offers := make(chan v2Frame, 8)
	receipts := make(chan v2Frame, 8)
	lostGrant := make(chan v2Frame, 1)
	started, finished := make(chan v2Frame, 1), make(chan v2Frame, 1)
	var original atomic.Pointer[v2Frame]
	pilot := newV2AdmissionFixture(t, ctx,
		func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
			if frame.Type == "command_receipt" {
				receipts <- frame
				if number == 2 {
					return false // Lose the receipt before Rails sees it.
				}
			}
			return upstream.WriteMessage(kind, raw) == nil
		},
		func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
			switch frame.Type {
			case "ready":
				ready <- frame
			case "command":
				offers <- frame
				if number == 1 {
					original.Store(&frame)
					return false // Committed Rails offer never reaches the agent.
				}
			case "command_ack":
				if number == 3 {
					lostGrant <- frame
					return true // Leave the socket up but withhold the committed grant.
				}
			case "report_ack":
				if frame.Revision == 1 {
					replay := *original.Load()
					replay.Generation = frame.Generation
					if client.WriteJSON(replay) != nil {
						return false
					}
					started <- frame
				} else if frame.Revision == 2 {
					finished <- frame
				}
			}
			return client.WriteMessage(kind, raw) == nil
		})
	first, _, exited := pilot.startAgent(t, "agent-before-restart")
	firstReady := receiveFixtureEvent(t, ctx, ready)
	submission := pilot.submit(t, "printf 'run\n' >> runs; while [ ! -f release ]; do sleep 0.05; done")
	ref := stringValue(submission["ref"])
	firstOffer, secondOffer := receiveFixtureEvent(t, ctx, offers), receiveFixtureEvent(t, ctx, offers)
	if firstOffer.Generation != firstReady.Generation || secondOffer.Generation <= firstOffer.Generation ||
		firstOffer.v2Command != secondOffer.v2Command || firstOffer.JournalID != secondOffer.JournalID {
		t.Fatal("an undelivered offer did not replay with the same command and deadline")
	}
	lostReceipt, retriedReceipt := receiveFixtureEvent(t, ctx, receipts), receiveFixtureEvent(t, ctx, receipts)
	assertSameClaim(t, lostReceipt, retriedReceipt)
	grant := receiveFixtureEvent(t, ctx, lostGrant)
	if grant.Disposition != "authorized" || grant.ReceiptID != retriedReceipt.ReceiptID || grant.ExecutionID != ref {
		t.Fatal("a replayed claim did not receive a committed grant")
	}
	stopV2FixtureAgent(t, ctx, first, exited)
	entry := readV2FixtureEntry(t, filepath.Join(pilot.state, "v2", ref+".json"))
	if !entry.waitingForGrant() || entry.ReceiptID != grant.ReceiptID {
		t.Fatal("losing the grant ACK changed the durable pre-spawn claim")
	}
	_, restartedLog, _ := pilot.startAgent(t, "agent-after-restart")
	assertSameClaim(t, retriedReceipt, receiveFixtureEvent(t, ctx, receipts))
	startedACK := receiveFixtureEvent(t, ctx, started)
	if startedACK.ExecutionID != ref || startedACK.Generation <= grant.Generation {
		t.Fatal("restarted agent did not start in the new generation")
	}
	fixtureWait(t, ctx, "agent observed duplicate command after spawn", func() bool {
		log, _ := os.ReadFile(restartedLog)
		return bytes.Contains(log, []byte("event=command_replayed execution="+ref+" spawn_intent=true"))
	})
	workspace := filepath.Join(pilot.state, "v2", "workspaces", stringValue(submission["placement"]))
	if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ack := receiveFixtureEvent(t, ctx, finished); ack.ExecutionID != ref || ack.Disposition != "committed" {
		t.Fatal("terminal report did not converge")
	}
	runs, err := os.ReadFile(filepath.Join(workspace, "runs"))
	if err != nil || string(runs) != "run\n" {
		t.Fatalf("spawn marker = %q (%v), want one start", runs, err)
	}
	data := pilot.result(t)
	if data["receipt_id"] != grant.ReceiptID || data["started_in_window"] != true ||
		!reflect.DeepEqual(data["events"], []any{"queued", "running", "exited"}) {
		t.Fatalf("unexpected claim, deadline or transcript: %v", data)
	}
	t.Logf("lost offer, receipt and grant recovered under the original 20s lease; one start in generation %d", startedACK.Generation)
}

func TestRailsV2ReplacementJournalCannotSpawn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ready, withheld := make(chan v2Frame, 4), make(chan v2Frame, 1)
	var replacementOffers atomic.Int32
	pilot := newV2AdmissionFixture(t, ctx,
		func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
			if number == 1 && frame.Type == "report" {
				withheld <- frame // Spawn occurred, but Rails cannot know it.
				return true
			}
			return upstream.WriteMessage(kind, raw) == nil
		},
		func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
			if frame.Type == "ready" {
				ready <- frame
			}
			if number > 1 && frame.Type == "command" {
				replacementOffers.Add(1)
			}
			return client.WriteMessage(kind, raw) == nil
		})
	first, _, exited := pilot.startAgent(t, "agent-original-journal")
	original := receiveFixtureEvent(t, ctx, ready)
	submission := pilot.submit(t, "printf 'run\n' >> runs")
	started := receiveFixtureEvent(t, ctx, withheld)
	if started.ExecutionID != submission["ref"] || started.Revision != 1 {
		t.Fatal("did not intercept the spawn report")
	}
	entryPath := filepath.Join(pilot.state, "v2", started.ExecutionID+".json")
	fixtureWait(t, ctx, "observed exit in original journal", func() bool { return readV2FixtureEntry(t, entryPath).terminal() })
	stopV2FixtureAgent(t, ctx, first, exited)
	retired := filepath.Join(pilot.root, "retired-v2")
	if err := os.Rename(filepath.Join(pilot.state, "v2"), retired); err != nil {
		t.Fatal(err)
	}
	pilot.startAgent(t, "agent-replacement-journal")
	replacement := receiveFixtureEvent(t, ctx, ready)
	if replacement.JournalID == "" || replacement.JournalID == original.JournalID {
		t.Fatal("fixture did not replace the journal identity")
	}
	data := pilot.result(t)
	view := mapValue(data["projection"])
	if view["state"] != "unknown" || view["started_at"] != nil || data["still_authorized"] != true || data["receipt_id"] == nil || replacementOffers.Load() != 0 {
		t.Fatalf("replacement journal changed ambiguous execution: %v, offers=%d", data, replacementOffers.Load())
	}
	if matches, err := filepath.Glob(filepath.Join(pilot.state, "v2", "WSE-*.json")); err != nil || len(matches) != 0 {
		t.Fatalf("replacement journal unexpectedly claimed work: %v %v", matches, err)
	}
	runs, err := os.ReadFile(filepath.Join(retired, "workspaces", stringValue(submission["placement"]), "runs"))
	if err != nil || string(runs) != "run\n" {
		t.Fatalf("original spawn marker = %q (%v)", runs, err)
	}
}

type v2AdmissionFixture struct {
	fixture                  railsWSSFixture
	root, state, binary, url string
}

type v2FrameForwarder func(v2Frame, int32, *websocket.Conn, int, []byte) bool

func newV2AdmissionFixture(t *testing.T, ctx context.Context, agentward, railsward v2FrameForwarder) v2AdmissionFixture {
	t.Helper()
	root := railsFixtureDir(t)
	binary := filepath.Join(root, "agent")
	runFixtureCommand(t, exec.CommandContext(ctx, "go", "build", "-race", "-o", binary, "."))
	fixture := newRailsWSSFixture(t, ctx, root)
	first, _ := fixture.startPuma(t, ctx, "rails-a")
	second, _ := fixture.startPuma(t, ctx, "rails-b")
	proxy := httptest.NewServer(v2FixtureProxy(first, second, func(client, upstream *websocket.Conn, number int32) {
		go relayV2Frames(client, upstream, number, agentward)
		relayV2Frames(upstream, client, number, railsward)
	}))
	t.Cleanup(proxy.Close)
	state := filepath.Join(root, "state")
	runFixtureCommand(t, exec.CommandContext(ctx, binary, "enroll", "-server", proxy.URL, "-state", state, "-token", fixture.tokens.EnrollmentToken))
	fixtureEval(t, fixture, `RemoteAgentV2.enable!(RemoteAgent.find_by!(ref: "RA-1")); puts "{}"`)
	return v2AdmissionFixture{fixture: fixture, root: root, state: state, binary: binary, url: proxy.URL}
}

func relayV2Frames(source, destination *websocket.Conn, number int32, forward v2FrameForwarder) {
	defer destination.Close()
	for {
		kind, raw, err := source.ReadMessage()
		if err != nil {
			return
		}
		var frame v2Frame
		if json.Unmarshal(raw, &frame) != nil || !forward(frame, number, destination, kind, raw) {
			return
		}
	}
}

func (pilot v2AdmissionFixture) startAgent(t *testing.T, name string) (*exec.Cmd, string, <-chan struct{}) {
	t.Helper()
	command := exec.Command(pilot.binary, "run", "-protocol", "v2", "-server", pilot.url, "-state", pilot.state)
	command.Env = append(os.Environ(), "GORACE=halt_on_error=1")
	log, done := startControlledFixtureProcess(t, pilot.root, name, command)
	return command, log, done
}

func (pilot v2AdmissionFixture) submit(t *testing.T, script string) map[string]any {
	t.Helper()
	argv, err := json.Marshal([]string{"/bin/sh", "-c", script})
	if err != nil {
		t.Fatal(err)
	}
	return fixtureEval(t, pilot.fixture, strings.Replace(`
placement = RemoteAgentV2.provision!(RemoteAgent.find_by!(ref: "RA-1"))
argv = JSON.parse(Base64.strict_decode64("ARGV_FIXTURE").force_encoding("UTF-8"))
execution = RemoteAgentV2.submit!(placement, argv:)
puts JSON.generate(ref: execution.ref, placement: placement.reporting_key)
`, "ARGV_FIXTURE", base64.StdEncoding.EncodeToString(argv), 1))
}

func (pilot v2AdmissionFixture) result(t *testing.T) map[string]any {
	t.Helper()
	return fixtureEval(t, pilot.fixture, `
execution = WorkspaceExecution.sole
events = execution.workspace.workspace_events.order(:sequence).map { |event| event.payload.fetch("state") }
puts JSON.generate(projection: RemoteAgentV2.projection(execution), receipt_id: execution.v2_claim_receipt_id, still_authorized: execution.v2_admit_before > Time.current, started_in_window: execution.started_at && execution.started_at < execution.v2_admit_before, events:)
`)
}

func stopV2FixtureAgent(t *testing.T, ctx context.Context, agent *exec.Cmd, exited <-chan struct{}) {
	t.Helper()
	if err := agent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	receiveFixtureEvent(t, ctx, exited)
}

func assertSameClaim(t *testing.T, previous, current v2Frame) {
	t.Helper()
	if previous.ReceiptID == "" || previous.ReceiptID != current.ReceiptID || previous.ExecutionID != current.ExecutionID ||
		previous.CommandID != current.CommandID || previous.SpecHash != current.SpecHash || previous.PlacementID != current.PlacementID || current.Generation <= previous.Generation {
		t.Fatalf("reconciliation did not preserve the exact durable claim: generation %d => %d", previous.Generation, current.Generation)
	}
}
