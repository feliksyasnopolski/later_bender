//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsV2InvocationAndInputAcrossReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	ready := make(chan v2Frame, 4)
	started := make(chan string, 8)
	peerOutput := make(chan v2Frame, 32)
	blockedACK, lostACK := make(chan v2InputACK, 1), make(chan v2InputACK, 1)
	var blockedRef, dropRef, lostID atomic.Pointer[string]
	var lostFrame atomic.Pointer[v2Frame]
	var replay atomic.Bool
	pilot := newV2AdmissionFixture(t, ctx, func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
		if frame.Type == "input_ack" && number == 1 {
			var ack v2InputACK
			if json.Unmarshal(raw, &ack) != nil {
				return false
			}
			if ref := blockedRef.Load(); ref != nil && frame.ExecutionID == *ref {
				blockedACK <- ack
				return true // Leave this input outstanding in Rails, without obstructing the socket.
			}
			if ref := dropRef.Load(); ref != nil && frame.ExecutionID == *ref {
				lostID.Store(&ack.ID)
				lostACK <- ack
				return false // The owner wrote to the live pipe; Rails cannot know that.
			}
		}
		return upstream.WriteMessage(kind, raw) == nil
	}, func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
		switch frame.Type {
		case "ready":
			ready <- frame
			if stale := lostFrame.Load(); number == 2 && stale != nil {
				// Independently exercise the agent's live-owner fence with a
				// stale operation maliciously relabeled for the new socket.
				duplicate := *stale
				duplicate.Generation = frame.Generation
				return client.WriteMessage(kind, raw) == nil && client.WriteJSON(duplicate) == nil
			}
		case "report_ack":
			if frame.Revision == 1 {
				started <- frame.ExecutionID
			}
		case "output_ack":
			if frame.Part == "output_chunk" && frame.Stream == "stdout" && frame.Offset < 128 {
				peerOutput <- frame
			}
		case "input_execution":
			if ref := dropRef.Load(); number == 1 && ref != nil && frame.ExecutionID == *ref && frame.InputFinal {
				lostFrame.Store(&frame)
			}
			if id := lostID.Load(); number > 1 && id != nil && frame.InputID == *id {
				replay.Store(true)
			}
		}
		return client.WriteMessage(kind, raw) == nil
	})
	pilot.startAgent(t, "input-agent")
	first := receiveFixtureEvent(t, ctx, ready)
	provisioned := fixtureEval(t, pilot.fixture, `puts JSON.generate(key: prepare_fixture_workspace(RemoteAgent.find_by!(ref: "RA-1")).reporting_key)`)
	root := filepath.Join(pilot.state, "v2", "workspaces", stringValue(provisioned["key"]))
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pilot.root, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "consume"), []byte(`#!/bin/sh
echo "$MARKER"
while IFS= read -r line; do
  printf '%s\n' "$line" >> lines
  printf '%s\n' "$line"
  [ "$line" != finish ] || exit 0
done
`), 0700); err != nil {
		t.Fatal(err)
	}
	refs := fixtureEval(t, pilot.fixture, `
p = RemoteWorkspacePlacement.sole
submit = ->(**spec) { RemoteAgentRuntime.submit!(p, timeout_seconds: 45, **spec).ref }
puts JSON.generate(
  pipe: submit.call(argv: ["consume"], cwd: "sub", env: { "PATH" => ".:/usr/bin", "MARKER" => "named-argv" }, stdin: "initial\n", interactive: true),
  once: submit.call(command: 'printf "%s\n" "$MARKER"; pwd -P; test "$PWD" = "$(cd /workspace/sub && pwd)" && cat; printf separate >&2',
    cwd: "/workspace/sub", env: { "MARKER" => "shell-env" }, stdin: "text\0\u00e9\n"),
  tty: submit.call(command: 'test -t 0 && test -t 1 && test -t 2 || exit 9; echo terminal >&2; read -r a; read -r b; printf "read:%s:%s\n" "$a" "$b"',
    pty: true, stdin: "first-tty\n"),
  binary: submit.call(argv: ["/usr/bin/head", "-c", "65536"], interactive: true),
  blocked: submit.call(command: "trap '' TERM; echo blocked-ready; exec sleep 40", interactive: true, stdin: "prefill"),
  escape: submit.call(command: "touch ran-outside", cwd: "/workspace/escape"))
`)
	pipe := stringValue(refs["pipe"])
	blocked := stringValue(refs["blocked"])
	blockedRef.Store(&blocked)
	for i := 0; i < len(refs); i++ {
		receiveFixtureEvent(t, ctx, started)
	}
	queued := fixtureEval(t, pilot.fixture, `
input = ->(seq, data) { RemoteAgentRuntime.input!(WorkspaceExecution.find_by!(sequence: seq), data:).operation_id }
puts JSON.generate(blocked: input.call(5, "x" * 65_536), pipe: input.call(1, "normal\n"), tty: input.call(3, "second-tty\n"),
  binary: input.call(4, "\xff\0\x80a".b * 16_384))
`)
	blockedWrite := receiveFixtureEvent(t, ctx, blockedACK)
	if blockedWrite.ID != queued["blocked"] || blockedWrite.Complete || blockedWrite.BytesWritten >= v2InputLimit {
		t.Fatalf("blocked write claimed completion: %+v", blockedWrite)
	}
	for {
		ack := receiveFixtureEvent(t, ctx, peerOutput)
		if ack.ExecutionID == pipe && ack.NextOffset >= len("named-argv\ninitial\nnormal\n") {
			break
		}
	}
	fixtureEval(t, pilot.fixture, `
raise "queued input claimed completion" unless RemoteWorkspaceOperation.order(:id).first.state == "running"
RemoteAgentRuntime.cancel!(WorkspaceExecution.find_by!(sequence: 5))
session = RemoteAgentSession.sole
deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + 5
until session.reload.last_heartbeat_at > session.v2_connected_at
  raise "WSS heartbeat stalled" if Process.clock_gettime(Process::CLOCK_MONOTONIC) >= deadline
  sleep 0.05
end
puts "{}"
`)
	for _, key := range []string{"once", "tty", "binary", "blocked", "escape"} {
		waitV2FixtureTerminal(t, ctx, pilot, stringValue(refs[key]), key != "escape")
	}
	dropRef.Store(&pipe)
	lost := fixtureEval(t, pilot.fixture, `
op = RemoteAgentRuntime.input!(WorkspaceExecution.find_by!(sequence: 1), data: "lost-ack\n")
puts JSON.generate(id: op.operation_id)
`)
	ack := receiveFixtureEvent(t, ctx, lostACK)
	connected := receiveFixtureEvent(t, ctx, ready)
	if ack.ID != lost["id"] || !ack.Complete || ack.BytesWritten != len("lost-ack\n") || connected.Generation <= first.Generation || connected.JournalID != first.JournalID {
		t.Fatalf("lost ACK did not follow one real write and reconnect: %+v, generation %d", ack, connected.Generation)
	}
	fixtureEval(t, pilot.fixture, `RemoteAgentRuntime.input!(WorkspaceExecution.find_by!(sequence: 1), data: "finish\n"); puts "{}"`)
	waitV2FixtureTerminal(t, ctx, pilot, pipe, true)
	results := fixtureEval(t, pilot.fixture, `
puts JSON.generate(executions: WorkspaceExecution.order(:sequence).map { |e| [e.state, e.exit_code, Base64.strict_encode64(e.stdout_data.to_s), Base64.strict_encode64(e.stderr_data.to_s)] },
  input: RemoteWorkspaceOperation.order(:id).map { |op| [op.state, op.result.fetch("outcome"), op.result.fetch("bytes_written"), op.spec.keys] })
`)
	executions := results["executions"].([]any)
	terminalOutput := string(v2FixtureOutput(t, executions, 2, 2))
	if !strings.Contains(terminalOutput, "first-tty\r\n") || !strings.Contains(terminalOutput, "second-tty\r\n") ||
		!strings.Contains(terminalOutput, "terminal\r\n") || !strings.Contains(terminalOutput, "read:first-tty:second-tty\r\n") || len(v2FixtureOutput(t, executions, 2, 3)) != 0 {
		t.Fatalf("PTY output did not preserve echo, terminal newlines and merged streams: %q", terminalOutput)
	}
	if got, stderr := string(v2FixtureOutput(t, executions, 1, 2)), string(v2FixtureOutput(t, executions, 1, 3)); got != "shell-env\n"+sub+"\ntext\x00é\n" || !strings.HasSuffix(stderr, "separate") {
		t.Fatalf("piped stdin, env, cwd or stream split changed: stdout=%q stderr=%q", got, stderr)
	}
	if !bytes.Equal(v2FixtureOutput(t, executions, 3, 2), bytes.Repeat([]byte{0xff, 0, 0x80, 'a'}, 16_384)) {
		t.Fatal("64 KiB binary input was corrupted")
	}
	if executions[4].([]any)[0] != "cancelled" || executions[5].([]any)[0] != "failed_to_start" {
		t.Fatal("cancelled reader or rejected symlink did not settle")
	}
	if _, err := os.Stat(filepath.Join(pilot.root, "ran-outside")); !os.IsNotExist(err) {
		t.Fatalf("symlink cwd reached execution: %v", err)
	}
	lines, err := os.ReadFile(filepath.Join(sub, "lines"))
	if err != nil || string(lines) != "initial\nnormal\nlost-ack\nfinish\n" || replay.Load() {
		t.Fatalf("input was reordered or replayed: %q (%v), replay=%t", lines, err, replay.Load())
	}
	for i, want := range []any{nil, float64(7), float64(11), float64(65536), nil, float64(7)} {
		result := results["input"].([]any)[i].([]any)
		if result[2] != want || len(result[3].([]any)) != 1 || (want == nil && (result[0] != "failed" || result[1] != "unknown")) || (want != nil && result[0] != "succeeded") {
			t.Fatalf("input receipt %d did not distinguish delivery from ambiguity: %v", i, result)
		}
	}
}

func waitV2FixtureTerminal(t *testing.T, ctx context.Context, pilot v2AdmissionFixture, ref string, output bool) {
	t.Helper()
	path := filepath.Join(pilot.state, "v2", ref+".json")
	fixtureWait(t, ctx, ref+" terminal evidence", func() bool {
		entry := readV2FixtureEntry(t, path)
		if output {
			return entry.Acked == 2 && entry.OutputDone["stdout"] && entry.OutputDone["stderr"]
		}
		return entry.Acked == 1 && entry.terminal()
	})
}

func v2FixtureOutput(t *testing.T, executions []any, index, stream int) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(stringValue(executions[index].([]any)[stream]))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
