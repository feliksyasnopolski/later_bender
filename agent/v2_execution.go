//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const v2OutputLimit = 1024 * 1024

type v2Offer struct {
	command  v2Command
	socket   context.Context
	deadline time.Time
}

type v2Stream struct {
	RetainedBytes int  `json:"retained_bytes"`
	Truncated     bool `json:"truncated"`
	CaptureFailed bool `json:"capture_failed"`
}

type v2Capture struct {
	file  *os.File
	state v2Stream
}

func (c *v2Capture) Write(p []byte) (int, error) {
	keep := min(len(p), v2OutputLimit-c.state.RetainedBytes)
	if keep < len(p) {
		c.state.Truncated = true
	}
	if keep > 0 && !c.state.CaptureFailed {
		n, err := c.file.Write(p[:keep])
		c.state.RetainedBytes += n
		c.state.CaptureFailed = err != nil || n != keep
	}
	// Drain even after capture failure, with failure recorded in the manifest.
	return len(p), nil
}

func (c *v2Capture) finish() v2Stream {
	if c.file.Sync() != nil {
		c.state.CaptureFailed = true
	}
	if c.file.Close() != nil {
		c.state.CaptureFailed = true
	}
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
	command := offer.command
	argv, err := command.argv()
	if err != nil {
		return err
	}
	claimed, err := j.claim(command)
	if err != nil || !claimed {
		return err
	}
	ref := command.ExecutionID
	workspace := filepath.Join(j.root, "workspaces", command.PlacementID)
	if err := os.MkdirAll(workspace, 0700); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	stdout, err := os.OpenFile(filepath.Join(j.root, ref+".stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	defer stdout.Close()
	stderr, err := os.OpenFile(filepath.Join(j.root, ref+".stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	defer stderr.Close()

	// Check the connection and the conservative server deadline again after the
	// durable claim and preflight, immediately before the unavoidable OS race.
	if offer.socket.Err() != nil || ctx.Err() != nil || !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	processCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(processCtx, argv[0], argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error { return terminateProcess(cmd.Process.Pid, true) }
	out, errout := &v2Capture{file: stdout}, &v2Capture{file: stderr}
	cmd.Stdout, cmd.Stderr = out, errout
	if _, err := startNativeCommand(cmd, false); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "spawn_failed"})
	}
	started := time.Now().UTC()
	startedErr := j.append(ref, v2Report{Event: "started", StartedAt: &started})
	waitErr := cmd.Wait()
	finished := time.Now().UTC()
	output := map[string]v2Stream{"stdout": out.finish(), "stderr": errout.finish()}
	if startedErr != nil {
		return startedErr
	}
	if cmd.ProcessState == nil {
		return j.append(ref, v2Report{Event: "unknown", Reason: "wait_unconfirmed"})
	}
	// An exit error can mask a WaitDelay that discarded bytes. Keep the
	// observed exit code, but conservatively mark capture unavailable.
	if waitErr != nil || processCtx.Err() != nil {
		for name, stream := range output {
			stream.CaptureFailed = true
			output[name] = stream
		}
	}
	code := cmd.ProcessState.ExitCode()
	return j.append(ref, v2Report{Event: "finished", FinishedAt: &finished, ExitCode: &code, Output: output})
}
