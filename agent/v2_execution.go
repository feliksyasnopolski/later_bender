//go:build linux || darwin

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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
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
	terminal             bool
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
		// A PTY master can return EIO when the last slave closes.
		if c.terminal && errors.Is(err, syscall.EIO) {
			err = nil
		}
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
	Invocation     *v2Invocation     `json:"invocation"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Stdin          string            `json:"stdin"`
	Interactive    bool              `json:"interactive"`
	PTY            bool              `json:"pty"`
	TimeoutSeconds *float64          `json:"timeout_seconds"`
	WorkspaceRef   string            `json:"workspace_ref"`
	Credentials    bool              `json:"credentials"`
	SecretEnvNames []string          `json:"secret_env_names"`
}

func (spec v2ExecutionSpec) deadline(started time.Time) time.Time {
	if spec.TimeoutSeconds == nil {
		return time.Time{}
	}
	return started.Add(time.Duration(math.Round(*spec.TimeoutSeconds * float64(time.Second))))
}

func (command v2Command) spec() (v2ExecutionSpec, error) {
	var spec v2ExecutionSpec
	if !wssExecutionID.MatchString(command.ExecutionID) || !wssOperationID.MatchString(command.CommandID) ||
		!v2UUID.MatchString(command.PlacementID) || command.AdmitBefore.IsZero() || len(command.SpecJSON) > v2MaxSpec {
		return spec, errors.New("invalid v2 command identity")
	}
	sum := sha256.Sum256([]byte(command.SpecJSON))
	decoder := json.NewDecoder(strings.NewReader(command.SpecJSON))
	decoder.DisallowUnknownFields() // In particular, never accept secret_env in a journaled spec.
	if hex.EncodeToString(sum[:]) != command.SpecHash || decoder.Decode(&spec) != nil || decoder.Decode(new(any)) != io.EOF || !spec.validInvocation() {
		return spec, errors.New("invalid v2 command spec")
	}
	if strings.ContainsRune(spec.Cwd, 0) || ((spec.Credentials || len(spec.SecretEnvNames) > 0) && !validWorkspaceRef(spec.WorkspaceRef)) {
		return spec, errors.New("invalid Workspace execution metadata")
	}
	for key, value := range spec.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, 0) {
			return spec, errors.New("invalid v2 execution environment")
		}
	}
	if seconds := spec.TimeoutSeconds; seconds != nil && (*seconds < 0.001 || *seconds > 3600) {
		return spec, errors.New("invalid v2 execution timeout")
	}
	return spec, nil
}

func (j *v2Journal) execute(ctx context.Context, offer v2Offer, stopped <-chan struct{}, input *v2InputMailbox) error {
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
	prepared, err := j.preparedWorkspace(command.PlacementID)
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "workspace_metadata_unavailable"})
	}
	workspace, cwd, err := j.executionCwd(command.PlacementID, prepared.ResourcePath, spec.Cwd)
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: v2CwdFailureReason(err)})
	}
	defer cwd.Close()
	if err := unix.Faccessat(int(cwd.Fd()), ".", unix.X_OK, unix.AT_EACCESS); err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: v2CwdFailureReason(err)})
	}
	if spec.Credentials || len(spec.SecretEnvNames) > 0 {
		if err := spec.loadCredentials(offer.socket, j.client, ref); err != nil {
			if offer.socket.Err() != nil || ctx.Err() != nil {
				return nil
			}
			return j.append(ref, v2Report{Event: "failed_to_start", Reason: "credentials_unavailable"})
		}
	}
	cmd := spec.command(workspace, cwd, prepared.ResourcePath != "", j.loginEnvironment)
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
	cmd.Stdout, cmd.Stderr = stdout.writer, stderr.writer
	terminal, err := prepareV2ProcessIO(cmd, spec, stdout)
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "capture_open_failed"})
	}
	defer terminal.close()

	if v2Stopped(stopped) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "cancelled"})
	}
	if offer.socket.Err() != nil || ctx.Err() != nil {
		return nil // No spawn intent yet; a fresh generation can reauthorize it.
	}
	if !time.Now().Before(offer.deadline) {
		return j.append(ref, v2Report{Event: "not_started", Reason: "lease_expired"})
	}
	attempt, err := j.beginSpawn(offer.claim)
	if err != nil || !attempt {
		return err
	}
	// After this durable boundary a crash is ambiguous. Recheck authority
	// after fsync, as close to the OS call as possible.
	var denied string
	err = v2WithSpawnCwd(cwd, func() error {
		switch {
		case offer.socket.Err() != nil || ctx.Err() != nil:
			denied = "authority_lost"
		case !time.Now().Before(offer.deadline):
			denied = "lease_expired"
		case v2Stopped(stopped):
			denied = "cancelled"
		default:
			// Cancellation after this check belongs to the live owner.
			return terminal.start(cmd)
		}
		return nil
	})
	if denied != "" {
		return j.append(ref, v2Report{Event: "not_started", Reason: denied})
	}
	if err != nil {
		return j.append(ref, v2Report{Event: "failed_to_start", Reason: "spawn_failed"})
	}
	started := time.Now()
	_ = cwd.Close()
	stdout.drain()
	stderr.drain()
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan v2Report, 1)
	go func() {
		result <- superviseV2Process(processCtx, stopped, cmd, spec.deadline(started), terminal, input)
	}()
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

func (j *v2Journal) executionCwd(placement, resourcePath, cwd string) (string, *os.File, error) {
	if resourcePath == "" {
		workspace, err := filepath.Abs(filepath.Join(j.root, "workspaces", placement))
		if err != nil {
			return "", nil, err
		}
		if cwd == "" {
			// Use the execution account's baseline HOME, before per-command overrides.
			pinned, err := openV2HostCwd(j.loginEnvironment["HOME"])
			return workspace, pinned, err
		}
		relative, err := v2RelativeCwd(cwd)
		if err != nil {
			return "", nil, err
		}
		pinned, err := openV2Cwd(j.root, placement, relative)
		return workspace, pinned, err
	}
	var path string
	if filepath.IsAbs(cwd) && cwd != "/workspace" && !strings.HasPrefix(cwd, "/workspace/") {
		path = cwd
	} else {
		relative, err := v2RelativeCwd(cwd)
		if err != nil {
			return "", nil, err
		}
		path = filepath.Join(resourcePath, relative)
	}
	pinned, err := openV2HostCwd(path)
	return resourcePath, pinned, err
}

func openV2HostCwd(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("native working directory must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	return openPinnedCwd("/", strings.TrimPrefix(resolved, "/"), 0)
}

func v2CwdFailureReason(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "cwd_not_found"
	case errors.Is(err, os.ErrPermission):
		return "cwd_permission_denied"
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
		return "cwd_not_traversable"
	default:
		return "invalid_cwd"
	}
}

func (spec *v2ExecutionSpec) loadCredentials(ctx context.Context, client *Client, execution string) error {
	env := make(map[string]string)
	if spec.Credentials {
		credentials, err := client.workspaceCredentials(ctx, spec.WorkspaceRef, "")
		if err != nil {
			return err
		}
		bindings, _ := credentials["__bindings"].([]any)
		for _, raw := range bindings {
			binding, _ := raw.(map[string]any)
			if binding["kind"] == "env" {
				env[stringValue(binding["env_name"])] = stringValue(credentials[stringValue(binding["ref"])])
			}
		}
	}
	for key, value := range spec.Env {
		env[key] = value
	}
	if len(spec.SecretEnvNames) > 0 {
		secrets, err := client.workspaceCredentials(ctx, spec.WorkspaceRef, execution)
		if err != nil {
			return err
		}
		for _, name := range spec.SecretEnvNames {
			secret, ok := secrets[name].(string)
			if !ok {
				return errors.New("execution secret environment is incomplete")
			}
			env[name] = secret
		}
	}
	spec.Env = env
	return nil
}
