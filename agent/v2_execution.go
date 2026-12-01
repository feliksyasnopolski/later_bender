//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const v2OutputLimit = 1024 * 1024
const v2DefaultTimeout = 10 * time.Second

type v2Offer struct {
	claim    v2Entry
	socket   context.Context
	deadline time.Time
	expired  bool
}

type v2Stream struct {
	RetainedBytes int  `json:"retained_bytes"`
	Truncated     bool `json:"truncated"`
	CaptureFailed bool `json:"capture_failed"`
	checksum      string
}

type v2Capture struct {
	file, reader, writer *os.File
	digest               hash.Hash
	done                 chan error
	state                v2Stream
}

func openV2Capture(path string) (*v2Capture, error) {
	// An interrupted preflight can leave empty files. Only an unattempted
	// claim reaches here; previously observed bytes stay intact.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("invalid v2 capture file")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		file.Close()
		return nil, err
	}
	return &v2Capture{file: file, reader: reader, writer: writer, digest: sha256.New(), done: make(chan error, 1)}, nil
}

func (c *v2Capture) close() {
	_ = c.writer.Close()
	_ = c.reader.Close()
	_ = c.file.Close()
}

func (c *v2Capture) drain() {
	_ = c.writer.Close()
	go func() {
		_, err := io.Copy(c, c.reader)
		c.done <- err
	}()
}

func (c *v2Capture) Write(p []byte) (int, error) {
	keep := min(len(p), v2OutputLimit-c.state.RetainedBytes)
	if keep < len(p) {
		c.state.Truncated = true
	}
	if keep > 0 && !c.state.CaptureFailed {
		n, err := c.file.Write(p[:keep])
		c.state.RetainedBytes += n
		_, _ = c.digest.Write(p[:n])
		c.state.CaptureFailed = err != nil || n != keep
	}
	// Drain even after capture failure, with failure recorded in the manifest.
	return len(p), nil
}

func (c *v2Capture) boundDrain(deadline time.Time) {
	// Keep pipe drainage independent of the child's exit code. An inherited
	// descriptor can outlive the leader, so bound the read after Wait.
	if c.reader.SetReadDeadline(deadline) != nil {
		_ = c.reader.Close()
	}
}

func (c *v2Capture) finish() v2Stream {
	if err := <-c.done; err != nil {
		c.state.CaptureFailed = true
	}
	if c.file.Sync() != nil {
		c.state.CaptureFailed = true
	}
	if c.file.Close() != nil {
		c.state.CaptureFailed = true
	}
	c.state.checksum = hex.EncodeToString(c.digest.Sum(nil))
	return c.state
}

type v2ExecutionSpec struct {
	Argv           []string `json:"argv"`
	TimeoutSeconds *float64 `json:"timeout_seconds"`
}

func (spec v2ExecutionSpec) timeout() time.Duration {
	if spec.TimeoutSeconds == nil {
		return v2DefaultTimeout
	}
	return time.Duration(math.Round(*spec.TimeoutSeconds * float64(time.Second)))
}

func (command v2Command) spec() (v2ExecutionSpec, error) {
	var spec v2ExecutionSpec
	if !wssExecutionID.MatchString(command.ExecutionID) || !wssOperationID.MatchString(command.CommandID) ||
		!v2UUID.MatchString(command.PlacementID) || command.AdmitBefore.IsZero() || len(command.SpecJSON) > 4096 {
		return spec, errors.New("invalid v2 command identity")
	}
	sum := sha256.Sum256([]byte(command.SpecJSON))
	if hex.EncodeToString(sum[:]) != command.SpecHash || json.Unmarshal([]byte(command.SpecJSON), &spec) != nil ||
		len(spec.Argv) == 0 || len(spec.Argv) > 64 || !filepath.IsAbs(spec.Argv[0]) {
		return spec, errors.New("invalid v2 command spec")
	}
	for _, arg := range spec.Argv {
		if strings.ContainsRune(arg, 0) {
			return spec, errors.New("invalid v2 command argument")
		}
	}
	if seconds := spec.TimeoutSeconds; seconds != nil && (*seconds < 0.001 || *seconds > 3600) {
		return spec, errors.New("invalid v2 execution timeout")
	}
	return spec, nil
}

func (j *v2Journal) execute(ctx context.Context, offer v2Offer, stopped <-chan struct{}) error {
	if !j.claimUnattempted(offer.claim) || ctx.Err() != nil {
		return nil
	}
	command := offer.claim.Command
	ref := command.ExecutionID
	if v2Stopped(stopped) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "cancelled"})
	}
	if offer.socket.Err() != nil {
		return nil
	}
	if offer.expired || !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	spec, err := command.spec()
	if err != nil {
		return err
	}
	workspace := filepath.Join(j.root, "workspaces", command.PlacementID)
	if err := os.MkdirAll(workspace, 0700); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	stdout, err := openV2Capture(filepath.Join(j.root, ref+".stdout"))
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	defer stdout.close()
	stderr, err := openV2Capture(filepath.Join(j.root, ref+".stderr"))
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	defer stderr.close()

	if v2Stopped(stopped) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "cancelled"})
	}
	if offer.socket.Err() != nil || ctx.Err() != nil {
		return nil // No spawn intent yet; a fresh generation can reauthorize it.
	}
	if !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	cmd.Stdout, cmd.Stderr = stdout.writer, stderr.writer
	attempt, err := j.beginSpawn(offer.claim)
	if err != nil || !attempt {
		return err
	}
	// After this durable boundary a crash is ambiguous. Recheck authority
	// after fsync, as close to the OS call as possible.
	if offer.socket.Err() != nil || ctx.Err() != nil {
		return j.append(ref, v2Report{Event: "not_started", Reason: "authority_lost"})
	}
	if !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	// This is the dispatch boundary: cancellation published before this
	// check prevents Start; cancellation after it belongs to the live owner.
	if v2Stopped(stopped) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "cancelled"})
	}
	if _, err := startNativeCommand(cmd, false); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "spawn_failed"})
	}
	started := time.Now()
	stdout.drain()
	stderr.drain()
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan v2Report, 1)
	go func() { result <- superviseV2Process(processCtx, stopped, cmd, started.Add(spec.timeout())) }()
	startedUTC := started.UTC()
	startedErr := j.append(ref, v2Report{Event: "started", StartedAt: &startedUTC})
	if startedErr != nil {
		cancel() // Still stop, reap and drain the child before releasing ownership.
	}
	report := <-result
	drainBy := time.Now().Add(time.Second)
	stdout.boundDrain(drainBy)
	stderr.boundDrain(drainBy)
	output := map[string]v2Stream{"stdout": stdout.finish(), "stderr": stderr.finish()}
	if startedErr != nil {
		return startedErr
	}
	if report.Event == "finished" {
		report.Output = output
	}
	return j.append(ref, report)
}
