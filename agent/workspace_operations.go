//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const workspaceOperationWindow = 8

var specDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type workspaceJob struct {
	op     Operation
	cancel context.CancelFunc
	done   chan struct{}
	result map[string]any
}

// Preparation and HTTPS transfers run off the socket and survive reconnects.
// Only the socket consumes results; it replays them until Rails commits an ACK.
type workspaceOperations struct {
	ctx     context.Context
	client  *Client
	journal *v2Journal
	mu      sync.Mutex
	jobs    map[string]*workspaceJob
	workers sync.WaitGroup
}

func (d *workspaceOperations) submit(op Operation) error {
	if !wssOperationID.MatchString(op.OperationID) || !v2UUID.MatchString(op.Placement) || !validWorkspaceRef(op.Workspace) || !specDigest.MatchString(op.Digest) {
		return errors.New("invalid Workspace operation identity")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing := d.jobs[op.OperationID]; existing != nil {
		if old := existing.op; old.Digest != op.Digest || old.Type != op.Type || old.Placement != op.Placement || old.Workspace != op.Workspace {
			return errors.New("Workspace operation identity conflict")
		}
		return nil
	}
	if len(d.jobs) >= workspaceOperationWindow {
		return errors.New("Workspace operation window is full")
	}
	ctx, cancel := context.WithCancel(d.ctx)
	job := &workspaceJob{op: op, cancel: cancel, done: make(chan struct{})}
	d.jobs[op.OperationID] = job
	d.workers.Add(1)
	go func() {
		defer d.workers.Done()
		defer cancel()
		result := d.perform(ctx, op)
		d.mu.Lock()
		job.result = result
		close(job.done)
		d.mu.Unlock()
	}()
	return nil
}

func (d *workspaceOperations) perform(ctx context.Context, op Operation) map[string]any {
	result := map[string]any{"type": "workspace_operation_result", "kind": op.Type, "workspace": op.Workspace, "placement_id": op.Placement,
		"operation_id": op.OperationID, "spec_hash": op.Digest}
	if op.Type == "prepare_workspace" {
		result["status"] = "prepared"
		if stage, err := d.journal.prepareWorkspace(ctx, d.client, op); err != nil {
			result["status"], result["stage"] = "failed", stage
		}
		return result
	}
	extra, err := remoteFileOperation(ctx, d.client, Store{Dir: d.journal.root}, op)
	if err != nil {
		result["status"], result["code"] = "failed", err.Error()
		return result
	}
	result["status"] = "succeeded"
	for key, value := range extra {
		result[key] = value
	}
	return result
}

func (d *workspaceOperations) cancelPlacement(ctx context.Context, placement string) bool {
	d.mu.Lock()
	var jobs []*workspaceJob
	for _, job := range d.jobs {
		if job.op.Placement == placement {
			job.cancel()
			jobs = append(jobs, job)
		}
	}
	d.mu.Unlock()
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func (d *workspaceOperations) results(generation int64, sent map[string]time.Time) ([]map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var results []map[string]any
	for id, job := range d.jobs {
		if job.result == nil {
			continue
		}
		if when, ok := sent[id]; ok {
			if time.Since(when) > v2AckDeadline {
				return nil, errors.New("Workspace operation ACK deadline")
			}
			continue
		}
		frame := maps.Clone(job.result)
		frame["generation"] = generation
		results = append(results, frame)
	}
	return results, nil
}

func (d *workspaceOperations) acknowledge(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if job := d.jobs[id]; job != nil && job.result != nil {
		delete(d.jobs, id)
	}
}

func (d *workspaceOperations) busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.jobs) > 0
}

func (d *workspaceOperations) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, job := range d.jobs {
		if job.result == nil {
			return true
		}
	}
	// An unacknowledged result alone cannot drain offline. Rails can replay
	// the operation after restart if it hasn't committed a result yet.
	return false
}

type preparedWorkspace struct {
	OperationID  string `json:"operation_id"`
	SpecHash     string `json:"spec_hash"`
	ResourcePath string `json:"resource_path,omitempty"`
}

func workspaceStagingName(placement string) string { return ".prepare-" + placement }

func (j *v2Journal) preparedWorkspace(placement string) (preparedWorkspace, error) {
	var result preparedWorkspace
	data, err := os.ReadFile(filepath.Join(j.root, "prepared-"+placement))
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(data, &result)
	return result, err
}

func (j *v2Journal) prepareWorkspace(ctx context.Context, client *Client, op Operation) (string, error) {
	if _, err := os.Lstat(filepath.Join(j.root, "destroy-"+op.Placement)); !errors.Is(err, os.ErrNotExist) {
		return "prepare", errors.New("Workspace was destroyed")
	}
	prepared, err := j.preparedWorkspace(op.Placement)
	if err != nil {
		return "prepare", err
	}
	parent := filepath.Join(j.root, "workspaces")
	root := filepath.Join(parent, op.Placement)
	if prepared.OperationID != "" {
		if prepared.OperationID != op.OperationID || prepared.SpecHash != op.Digest {
			return "prepare", errors.New("Workspace preparation identity conflict")
		}
		if info, err := os.Lstat(root); err == nil && info.IsDir() {
			return "prepare", v2SyncDir(parent)
		}
	} else {
		prepared = preparedWorkspace{OperationID: op.OperationID, SpecHash: op.Digest}
		if requested := stringValue(op.Spec["resource_path"]); requested != "" {
			prepared.ResourcePath, err = canonicalResourcePath(requested)
			if err != nil {
				return "prepare", err
			}
		}
	}
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "prepare", err
	}
	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "prepare", err
	}
	defer unix.Close(fd)
	stageName := workspaceStagingName(op.Placement)
	if err := v2RemoveWorkspaceDir(ctx, fd, stageName, 0); err != nil {
		return "prepare", err
	}
	if err := unix.Mkdirat(fd, stageName, 0700); err != nil {
		return "prepare", err
	}
	stage := filepath.Join(parent, stageName)
	defer v2RemoveWorkspaceDir(context.WithoutCancel(ctx), fd, stageName, 0)
	if op.Spec["credential_files"] == true {
		credentials, err := client.workspaceCredentials(ctx, op.Workspace, "")
		if err != nil {
			return "materialize_workspace", err
		}
		if err := materializeCredentialFiles(stage, credentials); err != nil {
			return "materialize_workspace", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "prepare", err
	}
	if err := j.write("prepared-"+op.Placement, func(file *os.File) error { return json.NewEncoder(file).Encode(prepared) }); err != nil {
		return "prepare", err
	}
	if err := unix.Renameat(fd, stageName, fd, op.Placement); err != nil {
		return "prepare", err
	}
	return "prepare", unix.Fsync(fd)
}

func canonicalResourcePath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("resource_path must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("resource_path must be an existing directory")
	}
	return resolved, nil
}

func materializeCredentialFiles(root string, credentials map[string]any) error {
	bindings, _ := credentials["__bindings"].([]any)
	for _, raw := range bindings {
		binding, _ := raw.(map[string]any)
		if binding["kind"] != "file" {
			continue
		}
		declared := stringValue(binding["file_path"])
		name := strings.TrimPrefix(declared, "/root/")
		if name == declared || !filepath.IsLocal(name) || filepath.Clean(name) == "." {
			return errors.New("credential path is outside the controlled Workspace area")
		}
		path := filepath.Join(root, "root", name)
		mode := os.FileMode(0400)
		if numberValue(binding["file_mode"]) == 600 {
			mode = 0600
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|credentialOpenFlags(), mode)
		if err != nil {
			return err
		}
		_, err = file.WriteString(stringValue(credentials[stringValue(binding["ref"])]))
		if err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		for dir := filepath.Dir(path); dir != filepath.Dir(root); dir = filepath.Dir(dir) {
			if err := v2SyncDir(dir); err != nil {
				return err
			}
		}
	}
	return nil
}
