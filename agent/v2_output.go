//go:build linux || darwin

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const v2OutputChunkSize = 8 * 1024

type v2OutputKey struct {
	execution string
	stream    string
}

type v2OutputTarget struct {
	key      v2OutputKey
	command  v2Command
	manifest *v2Stream // nil while the process is still being observed
	sha256   string
}

type v2OutputCursor struct {
	offset  int
	blocked bool
}

type v2OutputPiece struct {
	target    v2OutputTarget
	offset    int
	available int
	data      []byte
	status    string
	sha256    string
}

type v2OutputACK struct {
	Part       string `json:"part"`
	Stream     string `json:"stream"`
	Offset     int    `json:"offset"`
	ByteCount  int    `json:"byte_count"`
	NextOffset int    `json:"next_offset"`
	Status     string `json:"status"`
	SHA256     string `json:"sha256"`
}

func (piece v2OutputPiece) frame(generation int64) map[string]any {
	cmd := piece.target.command
	frame := map[string]any{"generation": generation, "execution_id": cmd.ExecutionID, "placement_id": cmd.PlacementID,
		"start_command_id": cmd.CommandID, "spec_hash": cmd.SpecHash, "stream": piece.target.key.stream}
	if piece.status == "" {
		frame["type"], frame["offset"], frame["data"] = "output_chunk", piece.offset, piece.data
	} else {
		frame["type"], frame["status"] = "output_end", piece.status
		if piece.sha256 != "" {
			frame["sha256"] = piece.sha256
		}
	}
	return frame
}

func (piece v2OutputPiece) matches(frame v2Frame) bool {
	if frame.ExecutionID != piece.target.key.execution || frame.Stream != piece.target.key.stream {
		return false
	}
	if piece.status != "" {
		return frame.Part == "output_end" && frame.Status == piece.status && frame.SHA256 == piece.sha256
	}
	return frame.Part == "output_chunk" && frame.Offset == piece.offset && frame.ByteCount == len(piece.data)
}

func (j *v2Journal) outputTargets() []v2OutputTarget {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var targets []v2OutputTarget
	for ref, entry := range j.items {
		if entry.Acked == 0 {
			continue
		}
		last := entry.Reports[len(entry.Reports)-1]
		if last.Event != "started" && (last.Event != "finished" || entry.Acked != last.Revision) {
			continue // Finish must be visible in Rails before output finalization.
		}
		for _, stream := range []string{"stdout", "stderr"} {
			if entry.OutputDone[stream] {
				continue
			}
			target := v2OutputTarget{key: v2OutputKey{ref, stream}, command: entry.Command, sha256: entry.OutputSHA[stream]}
			if last.Event == "finished" {
				manifest := last.Output[stream]
				target.manifest = &manifest
			}
			targets = append(targets, target)
		}
	}
	return targets
}

func (j *v2Journal) outputPiece(target v2OutputTarget, cursor v2OutputCursor) (v2OutputPiece, bool) {
	piece := v2OutputPiece{target: target, offset: cursor.offset}
	unavailable := func() (v2OutputPiece, bool) {
		piece.status, piece.sha256, piece.data = "unavailable", "", nil
		return piece, target.manifest != nil
	}
	if cursor.blocked {
		return unavailable()
	}
	file, err := os.OpenFile(filepath.Join(j.root, target.key.execution+"."+target.key.stream), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return unavailable()
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > v2OutputLimit {
		return unavailable()
	}
	available := int(info.Size())
	if target.manifest != nil {
		available = min(available, target.manifest.RetainedBytes)
	}
	if available > cursor.offset {
		piece.available = available
		piece.data = make([]byte, min(available-cursor.offset, v2OutputChunkSize))
		if _, err := file.ReadAt(piece.data, int64(cursor.offset)); err != nil {
			return unavailable()
		}
		// Successful terminal captures were synced before the journal entry.
		if (target.manifest == nil || target.manifest.CaptureFailed) && file.Sync() != nil {
			return unavailable()
		}
		return piece, true
	}
	if target.manifest == nil {
		return piece, false
	}
	if target.manifest.CaptureFailed || info.Size() != int64(target.manifest.RetainedBytes) || cursor.offset != available {
		return unavailable()
	}
	piece.status, piece.sha256 = "complete", target.sha256
	if piece.sha256 == "" {
		// Older pilot journals recorded immutable sizes, but not checksums.
		// Derive the digest from the retained, finalized file on upgrade.
		digest := sha256.New()
		if _, err := io.CopyN(digest, file, int64(available)); err != nil {
			return unavailable()
		}
		piece.sha256 = hex.EncodeToString(digest.Sum(nil))
	}
	return piece, true
}

func (j *v2Journal) streamOutput(ctx context.Context, sends chan<- v2OutputPiece, replies <-chan v2Frame) error {
	cursors := make(map[v2OutputKey]v2OutputCursor)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		advanced := false
		for _, target := range j.outputTargets() {
			piece, ok := j.outputPiece(target, cursors[target.key])
			if !ok {
				continue
			}
			select {
			case sends <- piece:
			case <-ctx.Done():
				return ctx.Err()
			}
			ack, err := waitOutputACK(ctx, piece, replies)
			if err != nil {
				return err
			}
			if piece.status != "" && (ack.Disposition == "committed" || ack.Disposition == "settled") {
				if err := j.markOutputDone(target.key); err != nil {
					return v2ProtocolError{"cannot persist output receipt"}
				}
				delete(cursors, target.key)
			} else if piece.status == "" && ack.Disposition == "committed" &&
				ack.NextOffset >= piece.offset+len(piece.data) && ack.NextOffset <= v2OutputLimit {
				// The server may already have more than this matching prefix if
				// the agent restarted. Never resend the committed suffix.
				cursors[target.key] = v2OutputCursor{offset: ack.NextOffset}
			} else if piece.status == "unavailable" {
				return v2ProtocolError{"Rails rejected an unavailable output receipt"}
			} else {
				cursors[target.key] = v2OutputCursor{blocked: true}
			}
			advanced = true
		}
		if !advanced {
			select {
			case <-tick.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return ctx.Err()
}

func waitOutputACK(ctx context.Context, piece v2OutputPiece, replies <-chan v2Frame) (v2Frame, error) {
	deadline := time.NewTimer(v2AckDeadline)
	defer deadline.Stop()
	for {
		select {
		case ack := <-replies:
			if piece.matches(ack) {
				return ack, nil
			}
		case <-deadline.C:
			return v2Frame{}, errors.New("v2 output ACK deadline")
		case <-ctx.Done():
			return v2Frame{}, ctx.Err()
		}
	}
}

func (j *v2Journal) markOutputDone(key v2OutputKey) error {
	j.disk.Lock()
	defer j.disk.Unlock()
	entry := j.items[key.execution]
	entry.OutputDone = maps.Clone(entry.OutputDone)
	if entry.OutputDone == nil {
		entry.OutputDone = make(map[string]bool, 2)
	}
	entry.OutputDone[key.stream] = true
	return j.save(entry)
}
