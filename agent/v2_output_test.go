//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestV2CaptureRetainsAndHashesOnlyCappedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout")
	capture, err := openV2Capture(path)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.close()
	data := bytes.Repeat([]byte{0, 0xff, 0xc3, 0xa9}, v2OutputLimit/4+3)
	if n, err := capture.Write(data); err != nil || n != len(data) {
		t.Fatalf("capture did not drain input: %d %v", n, err)
	}
	capture.drain()
	capture.boundDrain(time.Now().Add(time.Second))
	manifest := capture.finish()
	if manifest.CaptureFailed || !manifest.Truncated || manifest.RetainedBytes != v2OutputLimit ||
		manifest.checksum != fmt.Sprintf("%x", sha256.Sum256(data[:v2OutputLimit])) {
		t.Fatalf("incorrect retained manifest: %+v", manifest)
	}
	retained, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(retained, data[:v2OutputLimit]) {
		t.Fatalf("retained bytes differ: %v", err)
	}
}

func TestV2CaptureDoesNotCompleteWhenInheritedPipeStaysOpen(t *testing.T) {
	capture, err := openV2Capture(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer capture.close()
	fd, err := syscall.Dup(int(capture.writer.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	inherited := os.NewFile(uintptr(fd), "inherited write pipe")
	defer inherited.Close()
	if _, err := inherited.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	capture.drain()
	capture.boundDrain(time.Now().Add(100 * time.Millisecond))
	manifest := capture.finish()
	if !manifest.CaptureFailed || manifest.RetainedBytes != len("partial") {
		t.Fatalf("expected bounded partial capture: %+v", manifest)
	}
}

func TestV2OutputFrameAndACKAreBoundedAndExact(t *testing.T) {
	cmd := fixtureV2Command()
	piece := v2OutputPiece{target: v2OutputTarget{key: v2OutputKey{cmd.ExecutionID, "stdout"}, command: cmd},
		offset: 0, data: make([]byte, v2OutputChunkSize)}
	encoded, err := json.Marshal(piece.frame(12))
	if err != nil || len(encoded) > v2MaxFrame {
		t.Fatalf("output frame exceeded %d bytes: %d, %v", v2MaxFrame, len(encoded), err)
	}
	replies := make(chan v2Frame, 2)
	wanted := v2Frame{v2Command: cmd, v2OutputACK: v2OutputACK{Part: "output_chunk", Stream: "stdout", ByteCount: len(piece.data), NextOffset: 16000}}
	wrong := wanted
	wrong.ByteCount--
	replies <- wrong
	replies <- wanted
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := waitOutputACK(ctx, piece, replies)
	if err != nil || got != wanted {
		t.Fatalf("unexpected ACK: %+v %v", got.v2OutputACK, err)
	}
}

func TestV2OutputReportsMissingOrFailedSpoolWithoutCompletingIt(t *testing.T) {
	j := &v2Journal{root: t.TempDir()}
	cmd := fixtureV2Command()
	target := v2OutputTarget{key: v2OutputKey{cmd.ExecutionID, "stderr"}, command: cmd}
	if _, ok := j.outputPiece(target, v2OutputCursor{}); ok {
		t.Fatal("absence in a live stream prematurely finalized it")
	}
	target.manifest = &v2Stream{RetainedBytes: 8, CaptureFailed: true}
	if piece, ok := j.outputPiece(target, v2OutputCursor{}); !ok || piece.status != "unavailable" {
		t.Fatal("missing finished spool did not produce unavailable receipt")
	}
	if err := os.WriteFile(filepath.Join(j.root, cmd.ExecutionID+".stderr"), []byte("partial!"), 0600); err != nil {
		t.Fatal(err)
	}
	if piece, ok := j.outputPiece(target, v2OutputCursor{}); !ok || string(piece.data) != "partial!" {
		t.Fatal("retained partial bytes were discarded")
	}
	if piece, ok := j.outputPiece(target, v2OutputCursor{offset: 8}); !ok || piece.status != "unavailable" {
		t.Fatal("failed capture was treated as complete")
	}
}
