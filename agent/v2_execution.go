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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const v2OutputLimit = 1024 * 1024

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
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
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

func (command v2Command) argv() ([]string, error) {
	if !wssExecutionID.MatchString(command.ExecutionID) || !wssOperationID.MatchString(command.CommandID) ||
		!v2UUID.MatchString(command.PlacementID) || command.AdmitBefore.IsZero() || len(command.SpecJSON) > 4096 {
		return nil, errors.New("invalid v2 command identity")
	}
	sum := sha256.Sum256([]byte(command.SpecJSON))
	var spec struct {
		Argv []string `json:"argv"`
	}
	if hex.EncodeToString(sum[:]) != command.SpecHash || json.Unmarshal([]byte(command.SpecJSON), &spec) != nil ||
		len(spec.Argv) == 0 || len(spec.Argv) > 64 || !filepath.IsAbs(spec.Argv[0]) {
		return nil, errors.New("invalid v2 command spec")
	}
	for _, arg := range spec.Argv {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("invalid v2 command argument")
		}
	}
	return spec.Argv, nil
}

func (j *v2Journal) execute(ctx context.Context, offer v2Offer) error {
	if !j.claimUnattempted(offer.claim) || ctx.Err() != nil || offer.socket.Err() != nil {
		return nil
	}
	command := offer.claim.Command
	ref := command.ExecutionID
	if offer.expired || !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	argv, err := command.argv()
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

	if offer.socket.Err() != nil || ctx.Err() != nil {
		return nil // No spawn intent yet; a fresh generation can reauthorize it.
	}
	if !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	processCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(processCtx, argv[0], argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	cmd.Cancel = func() error { return terminateProcess(cmd.Process.Pid, true) }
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
	if _, err := startNativeCommand(cmd, false); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "spawn_failed"})
	}
	started := time.Now().UTC()
	stdout.drain()
	stderr.drain()
	startedErr := j.append(ref, v2Report{Event: "started", StartedAt: &started})
	_ = cmd.Wait()
	finished := time.Now().UTC()
	drainBy := time.Now().Add(time.Second)
	stdout.boundDrain(drainBy)
	stderr.boundDrain(drainBy)
	output := map[string]v2Stream{"stdout": stdout.finish(), "stderr": stderr.finish()}
	if startedErr != nil {
		return startedErr
	}
	if cmd.ProcessState == nil {
		return j.append(ref, v2Report{Event: "unknown", Reason: "wait_unconfirmed"})
	}
	code := cmd.ProcessState.ExitCode()
	return j.append(ref, v2Report{Event: "finished", FinishedAt: &finished, ExitCode: &code, Output: output})
}
