//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsV2OutputResumesAfterCommitAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	ready := make(chan v2Frame, 2)
	live, lost, terminal, resumed := make(chan v2Frame, 1), make(chan v2Frame, 1), make(chan v2Frame, 1), make(chan v2Frame, 1)
	ends := make(chan v2Frame, 2)
	var chunks atomic.Int32
	var oversized atomic.Bool
	var replayedReports atomic.Int32
	pilot := newV2AdmissionFixture(t, ctx,
		func(frame v2Frame, number int32, upstream *websocket.Conn, kind int, raw []byte) bool {
			if number > 1 && frame.Type == "report" {
				replayedReports.Add(1)
			}
			if frame.Type == "output_chunk" {
				chunks.Add(1)
				if len(raw) > v2MaxFrame {
					oversized.Store(true)
					return false
				}
			}
			return upstream.WriteMessage(kind, raw) == nil
		},
		func(frame v2Frame, number int32, client *websocket.Conn, kind int, raw []byte) bool {
			switch frame.Type {
			case "ready":
				ready <- frame
			case "report_ack":
				if number == 1 && frame.Revision == 2 {
					terminal <- frame
				}
			case "output_ack":
				if number == 1 && frame.Part == "output_chunk" && frame.Stream == "stdout" {
					if frame.Offset == 0 {
						live <- frame
					} else {
						lost <- frame
						return true // Rails committed this range; let report ACKs pass.
					}
				}
				if number == 2 && frame.Part == "output_chunk" && frame.Stream == "stdout" && frame.Offset == 0 {
					resumed <- frame
				}
				if number == 2 && frame.Part == "output_end" {
					ends <- frame
				}
			}
			return client.WriteMessage(kind, raw) == nil
		})
	process, _, exited := pilot.startAgent(t, "output-agent-before-restart")
	if handshake := receiveFixtureEvent(t, ctx, ready); !handshake.OutputChunks {
		t.Fatal("output protocol was not enabled")
	}
	submission := pilot.submit(t, `printf '\000\377\303\251'; while [ ! -f release ]; do sleep 0.05; done; /usr/bin/head -c 1048576 /dev/zero; printf 'Grüße\n' >&2; exit 7`)
	ref := stringValue(submission["ref"])
	api := railsFixtureAPI{base: pilot.url, token: pilot.fixture.tokens.APIToken, client: &http.Client{Timeout: 5 * time.Second}}
	execPath := "/api/workspace-executions/" + ref
	publicOutput := func(path, stream, cursor, format string) map[string]any {
		body, err := json.Marshal(map[string]string{"stream": stream, "cursor": cursor, "format": format})
		if err != nil {
			t.Fatal(err)
		}
		return api.request(t, http.MethodPost, path+"/output", string(body))
	}
	if ack := receiveFixtureEvent(t, ctx, live); ack.Disposition != "committed" || ack.NextOffset != 4 {
		t.Fatalf("expected the short live prefix, got %+v", ack.v2OutputACK)
	}
	liveRead := publicOutput(execPath, "stdout", "", "auto")
	if liveRead["state"] != "running" || liveRead["format"] != "base64" || liveRead["next_cursor"] != "4" || liveRead["stream_complete"] != false {
		t.Fatalf("unexpected live public output: %v", liveRead)
	}
	collected := decodeV2PublicBytes(t, liveRead)
	workspace := filepath.Join(pilot.state, "v2", "workspaces", stringValue(submission["placement"]))
	if err := os.WriteFile(filepath.Join(workspace, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	missingACK := receiveFixtureEvent(t, ctx, lost)
	if missingACK.Disposition != "committed" || missingACK.Offset != 4 || missingACK.NextOffset <= 4 {
		t.Fatalf("did not withhold a committed chunk ACK: %+v", missingACK.v2OutputACK)
	}
	if ack := receiveFixtureEvent(t, ctx, terminal); ack.Disposition != "committed" {
		t.Fatal("exit report was blocked by the lost chunk ACK")
	}
	preview := api.request(t, http.MethodGet, execPath, "")
	stdout := mapValue(preview["stdout"])
	if preview["state"] != "exited" || preview["exit_code"] != float64(7) || stdout["inline_complete"] != false || stdout["total_byte_size"] != float64(missingACK.NextOffset) {
		t.Fatalf("terminal preview did not preserve the pending stream: state=%v, stdout bytes=%v", preview["state"], stdout["total_byte_size"])
	}
	if atEnd := publicOutput(execPath, "stdout", stringValue(stdout["next_cursor"]), "auto"); atEnd["stream_complete"] != false || atEnd["next_cursor"] != stdout["next_cursor"] {
		t.Fatal("a pending terminal stream did not keep its cursor at the committed prefix")
	}
	entryPath := filepath.Join(pilot.state, "v2", ref+".json")
	fixtureWait(t, ctx, "durably retired terminal report before the output restart", func() bool {
		return readV2FixtureEntry(t, entryPath).Acked == 2
	})
	// Lose process memory and the WSS connection while most output is pending.
	stopV2FixtureAgent(t, ctx, process, exited)
	pilot.startAgent(t, "output-agent-after-restart")
	if later := receiveFixtureEvent(t, ctx, ready); later.Generation <= missingACK.Generation {
		t.Fatal("output did not reconnect in a new generation")
	}
	if ack := receiveFixtureEvent(t, ctx, resumed); ack.NextOffset != missingACK.NextOffset || ack.Disposition != "committed" {
		t.Fatal("same-byte replay did not recover Rails' durable cursor")
	}
	for i := 0; i < 2; i++ {
		if ack := receiveFixtureEvent(t, ctx, ends); ack.Disposition != "committed" || ack.Status != "complete" || len(ack.SHA256) != 64 {
			t.Fatalf("stream did not converge with a verified digest: %+v", ack.v2OutputACK)
		}
	}
	fixtureWait(t, ctx, "durably retired stream receipts", func() bool {
		entry := readV2FixtureEntry(t, entryPath)
		return entry.OutputDone["stdout"] && entry.OutputDone["stderr"] && entry.Acked == 2
	})
	stdoutComplete := false
	for cursor, reads := "4", 0; cursor != "" && reads < 70; reads++ {
		chunk := publicOutput(execPath, "stdout", cursor, "base64")
		collected = append(collected, decodeV2PublicBytes(t, chunk)...)
		cursor = stringValue(chunk["next_cursor"])
		if cursor == "" {
			stdoutComplete = chunk["stream_complete"] == true
		}
	}
	expected := make([]byte, v2OutputLimit)
	copy(expected, []byte{0, 0xff, 0xc3, 0xa9})
	if !stdoutComplete || !bytes.Equal(collected, expected) || chunks.Load() < 100 || oversized.Load() {
		t.Fatal("public cursors did not reconstruct the exact capped binary output via bounded WSS frames")
	}
	scopedPath := "/api/workspaces/" + stringValue(preview["workspace"]) + "/executions/" + ref
	stderr := publicOutput(scopedPath, "stderr", "", "auto")
	if stderr["format"] != "text" || stderr["data"] != "Grüße\n" || stderr["stream_complete"] != true || stderr["next_cursor"] != nil {
		t.Fatalf("nested public stderr did not preserve UTF-8 output: %v", stderr)
	}
	preview = api.request(t, http.MethodGet, scopedPath, "")
	if mapValue(preview["stderr"])["inline_complete"] != true || mapValue(preview["stdout"])["next_cursor"] != "16384" {
		t.Fatal("scoped execution preview changed the public pagination contract")
	}
	result := pilot.result(t)
	projection := mapValue(result["projection"])
	if projection["output_delivery"] != "complete" || mapValue(mapValue(projection["output"])["stdout"])["truncated"] != true || len(result["events"].([]any)) != 3 || replayedReports.Load() != 0 {
		t.Fatalf("capture/truncation or process events did not converge: %v", result)
	}
	t.Logf("verified %d retained binary bytes and UTF-8 stderr after %d bounded frames, a lost ACK, and agent restart", len(collected), chunks.Load())
}

func decodeV2PublicBytes(t *testing.T, chunk map[string]any) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(stringValue(chunk["data"]))
	if err != nil || len(data) != int(chunk["chunk_byte_size"].(float64)) {
		t.Fatalf("public chunk was not byte-preserving: %v", err)
	}
	return data
}
