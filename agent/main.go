package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const protocolVersion = "later-bender-agent-auth-v1"

// Version and Commit are set by the release build through Go linker flags.
var Version = "dev"
var Commit = "unknown"

type Identity struct {
	Name       string `json:"name"`
	Ref        string `json:"ref"`
	ServerURL  string `json:"server_url"`
	PrivateKey string `json:"private_key"`
}

type Workspace struct {
	Workspace    string    `json:"workspace"`
	Executor     string    `json:"executor"`
	Operation    string    `json:"operation_id"`
	SpecHash     string    `json:"spec_hash"`
	Root         string    `json:"root"`
	ExecRoot     string    `json:"exec_root,omitempty"`
	ExternalRoot bool      `json:"external_root,omitempty"`
	PreparedAt   time.Time `json:"prepared_at"`
}

type Store struct{ Dir string }

type LocalExecution struct {
	Execution         string     `json:"execution"`
	Workspace         string     `json:"workspace"`
	SpecHash          string     `json:"spec_hash"`
	State             string     `json:"state"`
	PID               int        `json:"pid"`
	ProcessGroup      int        `json:"process_group"`
	StartedAt         time.Time  `json:"started_at"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	ExitCode          *int       `json:"exit_code,omitempty"`
	TerminatingSignal string     `json:"terminating_signal,omitempty"`
	Stdout            string     `json:"stdout"`
	Stderr            string     `json:"stderr"`
	PTY               bool       `json:"pty,omitempty"`
	mu                sync.Mutex
	cmd               *exec.Cmd
	input             io.WriteCloser `json:"-"`
	ptyFile           *os.File       `json:"-"`
	outputDone        chan struct{}  `json:"-"`
	timedOut          bool
	cancelled         bool
}

type boundedOutput struct {
	file    *os.File
	written int
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	original := len(p)
	if w.written >= 1024*1024 {
		return original, nil
	}
	limit := 1024*1024 - w.written
	if len(p) > limit {
		p = p[:limit]
	}
	n, err := w.file.Write(p)
	w.written += n
	if n < len(p) {
		return n, err
	}
	return original, err
}

var executionMu sync.Mutex
var executions = map[string]*LocalExecution{}

func (s Store) identityPath() string           { return filepath.Join(s.Dir, "identity.json") }
func (s Store) workspaceDir(ref string) string { return filepath.Join(s.Dir, "workspaces", ref) }
func (s Store) executionDir(ref string) string { return filepath.Join(s.Dir, "executions", ref) }
func (s Store) retiredWorkspaceDir(ref, operation string) string {
	digest := sha256.Sum256([]byte(operation))
	return filepath.Join(s.Dir, "retired-workspaces", ref, fmt.Sprintf("%x", digest[:8]))
}

func (s Store) load() (*Identity, error) {
	b, err := os.ReadFile(s.identityPath())
	if err != nil {
		return nil, err
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return nil, fmt.Errorf("invalid identity state: %w", err)
	}
	if id.Ref == "" || id.ServerURL == "" || id.PrivateKey == "" {
		return nil, errors.New("invalid identity state: incomplete identity")
	}
	key, err := base64.StdEncoding.DecodeString(id.PrivateKey)
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid identity state: private key")
	}
	return &id, nil
}

func atomicJSON(path string, value any, mode os.FileMode) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(append(b, '\n'))
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (s Store) saveIdentity(id *Identity) error {
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	return atomicJSON(s.identityPath(), id, 0600)
}

func (s Store) loadWorkspace(ref string) (*Workspace, error) {
	if !validWorkspaceRef(ref) {
		return nil, errors.New("invalid Workspace ref")
	}
	b, err := os.ReadFile(filepath.Join(s.workspaceDir(ref), "metadata.json"))
	if err != nil {
		return nil, err
	}
	var w Workspace
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("invalid Workspace state: %w", err)
	}
	if w.Workspace != ref || w.Root != s.workspaceDir(ref) || w.SpecHash == "" {
		return nil, errors.New("invalid Workspace state: inconsistent metadata")
	}
	return &w, nil
}

// prepare isolates every active ref and retires a prior incarnation on ref reuse.
func (s Store) prepare(ref, executor, op, specHash string, specs ...map[string]any) (*Workspace, error) {
	spec := map[string]any{}
	if len(specs) > 0 && specs[0] != nil {
		spec = specs[0]
	}
	if !validWorkspaceRef(ref) || executor != "native" || op == "" || specHash == "" {
		return nil, errors.New("invalid prepare request")
	}
	if old, err := s.loadWorkspace(ref); err == nil {
		if old.Operation == op {
			if old.SpecHash != specHash || old.Executor != executor {
				return nil, errors.New("Workspace already prepared with incompatible spec")
			}
			return old, nil
		}
		archive := s.retiredWorkspaceDir(ref, old.Operation)
		if err := os.MkdirAll(filepath.Dir(archive), 0700); err != nil {
			return nil, err
		}
		if _, err := os.Stat(archive); err == nil {
			return nil, errors.New("stale Workspace state archive already exists")
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		if err := os.Rename(s.workspaceDir(ref), archive); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	dir := s.workspaceDir(ref)
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	w := &Workspace{Workspace: ref, Executor: executor, Operation: op, SpecHash: specHash, Root: dir, PreparedAt: time.Now().UTC()}
	if requested, ok := spec["resource_path"].(string); ok && requested != "" {
		if !filepath.IsAbs(requested) {
			return nil, errors.New("resource_path must be absolute")
		}
		info, statErr := os.Stat(requested)
		if statErr != nil || !info.IsDir() {
			return nil, errors.New("resource_path must be an existing directory")
		}
		w.ExecRoot, w.ExternalRoot = filepath.Clean(requested), true
	}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), w, 0600); err != nil {
		return nil, err
	}
	return w, nil
}

func (s Store) destroy(ref string) error {
	if !validWorkspaceRef(ref) {
		return errors.New("invalid Workspace ref")
	}
	dir := s.workspaceDir(ref)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func validWorkspaceRef(ref string) bool {
	if !strings.HasPrefix(ref, "WS-") || len(ref) < 4 || len(ref) > 80 {
		return false
	}
	for _, r := range ref[3:] {
		if !(r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

type Client struct {
	Base    string
	HTTP    *http.Client
	Token   string
	Session string
	updates *agentUpdater
}

const fileTransferTimeout = 15 * time.Minute

func (c *Client) fileTransferHTTP() *http.Client {
	if c.HTTP == nil {
		copy := *http.DefaultClient
		copy.Timeout = fileTransferTimeout
		return &copy
	}
	if c.HTTP.Timeout >= fileTransferTimeout {
		return c.HTTP
	}
	copy := *c.HTTP
	copy.Timeout = fileTransferTimeout
	return &copy
}

func (c *Client) post(ctx context.Context, path string, body any, auth bool, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, strings.NewReader(string(b)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.Session)
	}
	return c.do(req, out)
}
func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Session)
	return c.do(req, out)
}
func (c *Client) do(req *http.Request, out any) error {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("server returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *Client) bytes(ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Session)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.fileTransferHTTP().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, fmt.Errorf("remote transfer failed with status %d", resp.StatusCode)
	}
	return b, resp.Header, nil
}

func (c *Client) workspaceCredentials(ctx context.Context, workspace, execution string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/remote-agent/workspaces/"+url.PathEscape(workspace)+"/credentials", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Session)
	if execution != "" {
		req.Header.Set("X-Remote-Execution-Id", execution)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New("remote credential delivery failed")
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result struct {
		Credentials map[string]any `json:"credentials"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	return result.Credentials, nil
}

func (c *Client) downloadFile(ctx context.Context, workspace, operation, file string) ([]byte, error) {
	reqPath := "/api/remote-agent/workspaces/" + url.PathEscape(workspace) + "/files/" + url.PathEscape(file)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+reqPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Session)
	req.Header.Set("X-Remote-Operation-Id", operation)
	resp, err := c.fileTransferHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New("remote file download failed")
	}
	return io.ReadAll(resp.Body)
}

func (c *Client) uploadFile(ctx context.Context, workspace, operation string, body []byte) (map[string]string, error) {
	path := "/api/remote-agent/workspaces/" + url.PathEscape(workspace) + "/file-upload"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Session)
	req.Header.Set("X-Remote-Operation-Id", operation)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Byte-Size", strconv.Itoa(len(body)))
	digest := sha256.Sum256(body)
	req.Header.Set("X-SHA256", fmt.Sprintf("%x", digest))
	resp, err := c.fileTransferHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New("remote file upload failed")
	}
	var acknowledgement struct {
		Ref       string `json:"ref"`
		Filename  string `json:"filename"`
		MediaType string `json:"media_type"`
		ByteSize  int64  `json:"byte_size"`
		SHA256    string `json:"sha256"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&acknowledgement); err != nil {
		return nil, fmt.Errorf("decode remote file upload acknowledgement: %w", err)
	}
	if acknowledgement.Ref == "" || acknowledgement.Filename == "" || acknowledgement.MediaType == "" || acknowledgement.ByteSize != int64(len(body)) || acknowledgement.SHA256 != fmt.Sprintf("%x", digest) {
		return nil, errors.New("remote file upload returned an incomplete acknowledgement")
	}
	return map[string]string{
		"ref": acknowledgement.Ref, "filename": acknowledgement.Filename,
		"media_type": acknowledgement.MediaType, "byte_size": strconv.FormatInt(acknowledgement.ByteSize, 10),
		"sha256": acknowledgement.SHA256,
	}, nil
}

type Advertisement struct {
	Name               string         `json:"name"`
	Platform           string         `json:"platform"`
	Architecture       string         `json:"architecture"`
	SupportedExecutors []string       `json:"supported_executors"`
	Capabilities       map[string]any `json:"capabilities"`
}

func advertise(name string) Advertisement {
	return Advertisement{Name: name, Platform: runtime.GOOS, Architecture: runtime.GOARCH, SupportedExecutors: []string{"native"}, Capabilities: map[string]any{"process_control": processControlCapability, "pty": ptySupported, "execution_status_poll": true, "isolation": "none", "hardware_access": "host"}}
}

func enroll(ctx context.Context, c *Client, store Store, name, token string) error {
	if _, err := os.Stat(store.identityPath()); err == nil {
		return errors.New("identity already exists; refusing to enroll a second identity")
	} else if !os.IsNotExist(err) {
		return err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	adv := advertise(name)
	payload := map[string]any{"enrollment_token": token, "public_key": base64.StdEncoding.EncodeToString(pub), "name": adv.Name, "platform": adv.Platform, "architecture": adv.Architecture, "supported_executors": adv.SupportedExecutors, "capabilities": adv.Capabilities}
	var result struct {
		Ref string `json:"ref"`
	}
	if err := c.post(ctx, "/api/remote-agent/enroll", payload, false, &result); err != nil {
		return err
	}
	if result.Ref == "" {
		return errors.New("enrollment response omitted agent ref")
	}
	id := &Identity{Name: name, Ref: result.Ref, ServerURL: c.Base, PrivateKey: base64.StdEncoding.EncodeToString(priv)}
	if err := store.saveIdentity(id); err != nil {
		return fmt.Errorf("persist enrollment: %w", err)
	}
	log.Printf("enrolled Agent %s", result.Ref)
	return nil
}

func authenticate(ctx context.Context, c *Client, id *Identity) (int, error) {
	var ch struct {
		ChallengeID string `json:"challenge_id"`
		Nonce       string `json:"nonce"`
		SignedBytes string `json:"signed_bytes"`
	}
	keyBytes, _ := base64.StdEncoding.DecodeString(id.PrivateKey)
	if len(keyBytes) != ed25519.PrivateKeySize {
		return 0, errors.New("invalid Agent private key")
	}
	publicKey := ed25519.PrivateKey(keyBytes).Public().(ed25519.PublicKey)
	if err := c.post(ctx, "/api/remote-agent/challenge", map[string]string{
		"agent": id.Ref, "public_key": base64.StdEncoding.EncodeToString(publicKey),
	}, false, &ch); err != nil {
		return 0, err
	}
	sig, err := ed25519.PrivateKey(keyBytes).Sign(rand.Reader, []byte(ch.SignedBytes), crypto.Hash(0))
	if err != nil {
		return 0, fmt.Errorf("sign challenge: %w", err)
	}
	var result struct {
		SessionToken string `json:"session_token"`
		Heartbeat    int    `json:"heartbeat_interval_seconds"`
	}
	payload := map[string]string{"agent": id.Ref, "challenge_id": ch.ChallengeID, "nonce": ch.Nonce, "signature": base64.StdEncoding.EncodeToString(sig)}
	if err := c.post(ctx, "/api/remote-agent/authenticate", payload, false, &result); err != nil {
		return 0, err
	}
	if result.SessionToken == "" {
		return 0, errors.New("authentication response omitted session token")
	}
	c.Session = result.SessionToken
	if result.Heartbeat < 1 {
		result.Heartbeat = 30
	}
	return result.Heartbeat, nil
}

type Operation struct {
	Type        string         `json:"type"`
	Workspace   string         `json:"workspace"`
	OperationID string         `json:"operation_id"`
	Executor    string         `json:"executor"`
	SpecHash    string         `json:"spec_hash"`
	Spec        map[string]any `json:"spec"`
	Execution   string         `json:"execution"`
}

func failureFields(code, stage string, err error) map[string]string {
	var cleaned strings.Builder
	for _, r := range strings.ToValidUTF8(err.Error(), "�") {
		if !unicode.IsPrint(r) {
			r = ' '
		}
		if cleaned.Len()+utf8.RuneLen(r) > 500 {
			break
		}
		cleaned.WriteRune(r)
	}
	message := strings.TrimSpace(cleaned.String())
	if message == "" {
		message = "Workspace operation failed"
	}
	return map[string]string{"code": code, "stage": stage, "message": message}
}

func (c *Client) result(ctx context.Context, op Operation, status string, extra map[string]string) error {
	p := map[string]any{"operation_id": op.OperationID, "workspace": op.Workspace, "spec_hash": op.SpecHash, "status": status}
	for k, v := range extra {
		p[k] = v
	}
	return c.post(ctx, "/api/remote-agent/operations/"+url.PathEscape(op.OperationID)+"/result", p, true, &struct{}{})
}

func localExecution(op Operation) (*LocalExecution, bool) {
	executionMu.Lock()
	defer executionMu.Unlock()
	e, ok := executions[op.Execution]
	return e, ok
}

func pollNativeExecution(op Operation, s Store) (*LocalExecution, bool) {
	if e, ok := localExecution(op); ok {
		if e.Execution != op.Execution || e.Workspace != op.Workspace || e.SpecHash != op.SpecHash {
			return nil, false
		}
		return e, true
	}
	b, err := os.ReadFile(filepath.Join(s.executionDir(op.Execution), "metadata.json"))
	if err != nil {
		return nil, false
	}
	var saved LocalExecution
	if err := json.Unmarshal(b, &saved); err != nil || saved.Execution != op.Execution || saved.Workspace != op.Workspace || saved.SpecHash != op.SpecHash {
		return nil, false
	}
	switch saved.State {
	case "running", "starting", "exited", "timed_out", "cancelled", "lost":
	default:
		return nil, false
	}
	if saved.State == "running" || saved.State == "starting" {
		// Without the original waiter and verified process identity, report lost
		// without signaling the saved PID. The process can remain orphaned.
		now := time.Now().UTC()
		saved.State, saved.FinishedAt = "lost", &now
	}
	return &saved, true
}

func startNative(s Store, op Operation) (*LocalExecution, error) {
	return startNativeWithClient(context.Background(), &Client{HTTP: http.DefaultClient}, s, op)
}

func startNativeWithClient(ctx context.Context, c *Client, s Store, op Operation) (*LocalExecution, error) {
	if op.Execution == "" || op.SpecHash == "" || op.Executor != "native" {
		return nil, errors.New("invalid execution request")
	}
	if e, ok := localExecution(op); ok {
		if e.SpecHash != op.SpecHash || e.Workspace != op.Workspace {
			return nil, errors.New("execution identity conflicts with existing spec")
		}
		e.mu.Lock()
		if e.State == "running" && e.cmd == nil && !processIsAlive(e.PID) {
			now := time.Now().UTC()
			e.State, e.FinishedAt = "lost", &now
			_ = atomicJSON(filepath.Join(s.executionDir(op.Execution), "metadata.json"), e, 0600)
		}
		e.mu.Unlock()
		return e, nil
	}
	w, err := s.loadWorkspace(op.Workspace)
	if err != nil {
		return nil, err
	}
	if b, readErr := os.ReadFile(filepath.Join(s.executionDir(op.Execution), "metadata.json")); readErr == nil {
		var existing LocalExecution
		if jsonErr := json.Unmarshal(b, &existing); jsonErr == nil {
			if existing.SpecHash != op.SpecHash || existing.Workspace != op.Workspace {
				return nil, errors.New("execution identity conflicts with existing spec")
			}
			if existing.State == "running" {
				// The process may have exited or the PID may have been reused since
				// this metadata was written. Never signal an unverified PID.
				now := time.Now().UTC()
				existing.State = "lost"
				existing.FinishedAt = &now
				_ = atomicJSON(filepath.Join(s.executionDir(op.Execution), "metadata.json"), &existing, 0600)
			} else if existing.State == "starting" {
				// A crash may have happened after spawning but before persisting the
				// PID. Never retry that identity: doing so could launch a duplicate.
				now := time.Now().UTC()
				existing.State, existing.FinishedAt = "lost", &now
				_ = atomicJSON(filepath.Join(s.executionDir(op.Execution), "metadata.json"), &existing, 0600)
			}
			executionMu.Lock()
			executions[op.Execution] = &existing
			executionMu.Unlock()
			return &existing, nil
		}
	}
	invocation, ok := op.Spec["invocation"].(map[string]any)
	if !ok {
		return nil, errors.New("missing invocation")
	}
	var argv []string
	root := filepath.Join(w.Root, "root")
	executionRoot := root
	if w.ExecRoot != "" {
		executionRoot = w.ExecRoot
	}
	switch invocation["kind"] {
	case "shell":
		command, ok := invocation["command"].(string)
		if !ok {
			return nil, errors.New("invalid shell invocation")
		}
		argv = shellInvocation(command, executionRoot, w.ExternalRoot)
	case "argv":
		values, ok := invocation["argv"].([]any)
		if !ok || len(values) == 0 {
			return nil, errors.New("invalid argv invocation")
		}
		for _, value := range values {
			item, ok := value.(string)
			if !ok {
				return nil, errors.New("invalid argv value")
			}
			argv = append(argv, nativeArgValue(item, executionRoot, w.ExternalRoot))
		}
	default:
		return nil, errors.New("invalid invocation kind")
	}
	cwd, _ := op.Spec["cwd"].(string)
	if cwd == "" || cwd == "/workspace" {
		cwd = executionRoot
	} else if strings.HasPrefix(cwd, "/workspace/") {
		cwd = filepath.Join(executionRoot, strings.TrimPrefix(cwd, "/workspace/"))
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(executionRoot, cwd)
	}
	clean, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	cwd = clean
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = os.Environ()
	credentials := map[string]any{}
	if c.Base != "" {
		var credentialErr error
		credentials, credentialErr = c.workspaceCredentials(ctx, op.Workspace, "")
		if credentialErr != nil {
			return nil, credentialErr
		}
	}
	if credentials != nil {
		if bindings, ok := credentials["__bindings"].([]any); ok {
			for _, raw := range bindings {
				binding, _ := raw.(map[string]any)
				ref, _ := binding["ref"].(string)
				secret, _ := credentials[ref].(string)
				if binding["kind"] == "env" {
					if name, ok := binding["env_name"].(string); ok {
						cmd.Env = append(cmd.Env, name+"="+secret)
					}
				}
			}
		}
	}
	if env, ok := op.Spec["env"].(map[string]any); ok {
		for key, value := range env {
			val, ok := value.(string)
			if !ok {
				return nil, errors.New("invalid environment")
			}
			cmd.Env = append(cmd.Env, key+"="+val)
		}
	}
	if secretEnv, fetchErr := c.workspaceCredentials(ctx, op.Workspace, op.Execution); c.Base != "" && fetchErr == nil {
		for key, value := range secretEnv {
			if secret, ok := value.(string); ok {
				cmd.Env = append(cmd.Env, key+"="+secret)
			}
		}
	} else if names, ok := op.Spec["secret_env_names"].([]any); ok && len(names) > 0 {
		return nil, fetchErr
	}
	stdin, _ := op.Spec["stdin"].(string)
	usePTY, _ := op.Spec["pty"].(bool)
	if usePTY && !ptySupported {
		return nil, errors.New("PTY execution is not supported on this platform")
	}
	var sessionInput io.WriteCloser
	if !usePTY {
		if persistent, _ := op.Spec["interactive"].(bool); persistent {
			input, pipeErr := cmd.StdinPipe()
			if pipeErr != nil {
				return nil, pipeErr
			}
			sessionInput = input
		} else if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
	}
	if err := os.MkdirAll(s.executionDir(op.Execution), 0700); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(filepath.Join(s.executionDir(op.Execution), "stdout"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	errout, err := os.OpenFile(filepath.Join(s.executionDir(op.Execution), "stderr"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = &boundedOutput{file: out}, &boundedOutput{file: errout}
	intent := &LocalExecution{Execution: op.Execution, Workspace: op.Workspace, SpecHash: op.SpecHash, State: "starting", StartedAt: time.Now().UTC(), Stdout: filepath.Join(s.executionDir(op.Execution), "stdout"), Stderr: filepath.Join(s.executionDir(op.Execution), "stderr")}
	metadataPath := filepath.Join(s.executionDir(op.Execution), "metadata.json")
	if err := atomicJSON(metadataPath, intent, 0600); err != nil {
		_ = out.Close()
		_ = errout.Close()
		return nil, fmt.Errorf("persist execution start intent: %w", err)
	}
	ptyFile, err := startNativeCommand(cmd, usePTY)
	if err != nil {
		_ = out.Close()
		_ = errout.Close()
		_ = os.Remove(metadataPath)
		return nil, fmt.Errorf("process spawn failed: %w", err)
	}
	e := &LocalExecution{Execution: op.Execution, Workspace: op.Workspace, SpecHash: op.SpecHash, State: "running", PID: cmd.Process.Pid, ProcessGroup: cmd.Process.Pid, StartedAt: time.Now().UTC(), Stdout: filepath.Join(s.executionDir(op.Execution), "stdout"), Stderr: filepath.Join(s.executionDir(op.Execution), "stderr"), cmd: cmd, PTY: usePTY, ptyFile: ptyFile}
	if usePTY {
		e.input = ptyFile
		e.outputDone = make(chan struct{})
		go func() { defer close(e.outputDone); _, _ = io.Copy(&boundedOutput{file: out}, ptyFile) }()
		if stdin != "" {
			_, _ = ptyFile.Write([]byte(stdin))
		}
	} else {
		e.input = sessionInput
		if stdin != "" && sessionInput != nil {
			_, _ = sessionInput.Write([]byte(stdin))
		}
	}
	executionMu.Lock()
	executions[op.Execution] = e
	executionMu.Unlock()
	_ = atomicJSON(metadataPath, e, 0600)
	go func() {
		timeout := 0.0
		if raw, ok := op.Spec["timeout_seconds"].(float64); ok {
			timeout = raw
		}
		var timer *time.Timer
		var timeoutC <-chan time.Time
		if timeout > 0 {
			timer = time.NewTimer(time.Duration(timeout * float64(time.Second)))
			timeoutC = timer.C
			defer timer.Stop()
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-timeoutC:
			e.mu.Lock()
			e.timedOut = true
			e.mu.Unlock()
			_ = terminateProcess(cmd.Process.Pid, false)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = terminateProcess(cmd.Process.Pid, true)
				<-done
			}
		}
		if e.ptyFile != nil {
			_ = e.ptyFile.Close()
			if e.outputDone != nil {
				<-e.outputDone
			}
		}
		_ = out.Close()
		_ = errout.Close()
		now := time.Now().UTC()
		code := cmd.ProcessState.ExitCode()
		e.mu.Lock()
		state := "exited"
		if e.timedOut {
			state = "timed_out"
		}
		if e.cancelled && !e.timedOut {
			state = "cancelled"
		}
		e.State, e.FinishedAt, e.ExitCode = state, &now, &code
		_ = atomicJSON(metadataPath, e, 0600)
		e.mu.Unlock()
	}()
	return e, nil
}

func signalNative(e *LocalExecution) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.State != "running" {
		return nil
	}
	e.cancelled = true
	return terminateProcess(e.ProcessGroup, false)
}

func executionReport(e *LocalExecution) map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		if len(b) > 1024*1024 {
			b = b[:1024*1024]
		}
		return base64.StdEncoding.EncodeToString(b)
	}
	result := map[string]string{"execution": e.Execution, "status": e.State, "stdout_base64": read(e.Stdout), "stderr_base64": read(e.Stderr)}
	if e.ExitCode != nil {
		result["exit_code"] = strconv.Itoa(*e.ExitCode)
	}
	if e.TerminatingSignal != "" {
		result["terminating_signal"] = e.TerminatingSignal
	}
	return result
}

func workspacePath(s Store, ref, value string) (string, error) {
	w, err := s.loadWorkspace(ref)
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(filepath.Join(w.Root, "root"))
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(filepath.Join(root, strings.TrimPrefix(value, "/workspace/")))
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", errors.New("path escapes Workspace root")
	}
	for current := clean; current != root; current = filepath.Dir(current) {
		if info, statErr := os.Lstat(current); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("path traverses symlink")
		}
	}
	return clean, nil
}

func remoteFileOperation(ctx context.Context, c *Client, s Store, op Operation) (string, map[string]string, error) {
	if op.Type == "input_execution" {
		execution := stringValue(op.Spec["execution"])
		e, ok := localExecution(Operation{Execution: execution})
		if !ok {
			if b, err := os.ReadFile(filepath.Join(s.executionDir(execution), "metadata.json")); err == nil {
				var saved LocalExecution
				if json.Unmarshal(b, &saved) == nil {
					e = &saved
					ok = true
				}
			}
		}
		if !ok {
			return "failed", nil, errors.New("execution is not known locally")
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.State != "running" || e.input == nil {
			return "failed", nil, errors.New("execution does not accept input")
		}
		data := stringValue(op.Spec["data"])
		if len(data) > 65536 {
			return "failed", nil, errors.New("input exceeds 64 KiB")
		}
		if _, err := e.input.Write([]byte(data)); err != nil {
			return "failed", nil, err
		}
		return "succeeded", map[string]string{"execution": execution, "bytes_written": strconv.Itoa(len(data))}, nil
	}
	path, err := workspacePath(s, op.Workspace, stringValue(op.Spec["path"]))
	if err != nil {
		return "failed", nil, err
	}
	switch op.Type {
	case "put_file":
		file, _ := op.Spec["file"].(string)
		bytes, err := c.downloadFile(ctx, op.Workspace, op.OperationID, file)
		if err != nil {
			return "failed", nil, err
		}
		if int64(len(bytes)) != int64(numberValue(op.Spec["byte_size"])) || stringValue(op.Spec["sha256"]) != fmt.Sprintf("%x", sha256.Sum256(bytes)) {
			return "failed", nil, errors.New("file integrity check failed")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "failed", nil, err
		}
		if existing, readErr := os.ReadFile(path); readErr == nil {
			if stringValue(op.Spec["sha256"]) == fmt.Sprintf("%x", sha256.Sum256(existing)) && len(existing) == len(bytes) {
				return "succeeded", map[string]string{"byte_size": strconv.Itoa(len(bytes)), "sha256": fmt.Sprintf("%x", sha256.Sum256(bytes))}, nil
			}
			if boolValue(op.Spec["overwrite"]) {
				tmp, err := os.CreateTemp(filepath.Dir(path), ".later-bender-transfer-")
				if err != nil {
					return "failed", nil, err
				}
				tmpName := tmp.Name()
				defer os.Remove(tmpName)
				if _, err = tmp.Write(bytes); err == nil {
					err = tmp.Chmod(0600)
				}
				if closeErr := tmp.Close(); err == nil {
					err = closeErr
				}
				if err == nil {
					err = os.Rename(tmpName, path)
				}
				if err != nil {
					return "failed", nil, err
				}
				return "succeeded", map[string]string{"byte_size": strconv.Itoa(len(bytes)), "sha256": fmt.Sprintf("%x", sha256.Sum256(bytes))}, nil
			}
			return "failed", nil, errors.New("path already exists")
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "failed", nil, err
		}
		_, writeErr := f.Write(bytes)
		closeErr := f.Close()
		if writeErr != nil {
			return "failed", nil, writeErr
		}
		if closeErr != nil {
			return "failed", nil, closeErr
		}
		return "succeeded", map[string]string{"byte_size": strconv.Itoa(len(bytes)), "sha256": fmt.Sprintf("%x", sha256.Sum256(bytes))}, nil
	case "read_file":
		info, err := os.Stat(path)
		if err != nil {
			return "failed", nil, err
		}
		format, _ := op.Spec["format"].(string)
		if format == "" {
			format = "auto"
		}
		if format != "auto" && format != "text" && format != "base64" {
			return "failed", map[string]string{"code": "invalid_format"}, errors.New("invalid file format")
		}
		if locator, ok := op.Spec["locator"].(map[string]any); ok {
			start, end := numberValue(locator["start"])-1, numberValue(locator["end"])
			if start < 0 || end <= start {
				return "failed", map[string]string{"code": "invalid_range"}, errors.New("invalid line range")
			}
			f, openErr := os.Open(path)
			if openErr != nil {
				return "failed", nil, openErr
			}
			defer f.Close()
			var selected []byte
			line := 0
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 1024), 16*1024+1)
			for scanner.Scan() {
				if line >= start && line < end {
					selected = append(selected, scanner.Bytes()...)
					selected = append(selected, '\n')
					if len(selected) > 16*1024 {
						return "failed", map[string]string{"code": "file_too_large"}, errors.New("line range exceeds read limit")
					}
				}
				line++
			}
			if err := scanner.Err(); err != nil {
				return "failed", map[string]string{"code": "file_too_large"}, err
			}
			if start >= line || end > line {
				return "failed", map[string]string{"code": "invalid_range"}, errors.New("invalid line range")
			}
			if !utf8.Valid(selected) || bytesContainsNul(selected) {
				return "failed", map[string]string{"code": "not_text"}, errors.New("file is not text")
			}
			extra := map[string]string{"format": "text", "content": string(selected), "data": string(selected), "media_type": "text/plain", "chunk_byte_size": strconv.Itoa(len(selected)), "total_byte_size": strconv.FormatInt(info.Size(), 10), "stream_complete": "true", "range_json": fmt.Sprintf(`{"kind":"lines","start":%d,"end":%d,"complete":true}`, start+1, end)}
			return "succeeded", extra, nil
		}
		offset := int64(numberValue(op.Spec["cursor"]))
		if offset < 0 || offset > info.Size() {
			return "failed", map[string]string{"code": "invalid_cursor"}, errors.New("invalid file cursor")
		}
		f, err := os.Open(path)
		if err != nil {
			return "failed", nil, err
		}
		defer f.Close()
		if _, err = f.Seek(offset, io.SeekStart); err != nil {
			return "failed", nil, err
		}
		bytes := make([]byte, 16*1024)
		n, err := f.Read(bytes)
		if err != nil && err != io.EOF {
			return "failed", nil, err
		}
		bytes = bytes[:n]
		text := utf8.Valid(bytes) && !bytesContainsNul(bytes)
		if format == "text" && !text {
			return "failed", map[string]string{"code": "not_text"}, errors.New("file is not text")
		}
		outputFormat := "base64"
		data := base64.StdEncoding.EncodeToString(bytes)
		if format == "text" || (format == "auto" && text) {
			outputFormat = "text"
			data = string(bytes)
		}
		next := ""
		if offset+int64(n) < info.Size() {
			next = strconv.FormatInt(offset+int64(n), 10)
		}
		extra := map[string]string{"format": outputFormat, "data": data, "media_type": "application/octet-stream", "chunk_byte_size": strconv.Itoa(n), "total_byte_size": strconv.FormatInt(info.Size(), 10), "stream_complete": strconv.FormatBool(next == "")}
		if outputFormat == "text" {
			extra["media_type"] = "text/plain"
		}
		if next != "" {
			extra["next_cursor"] = next
		}
		return "succeeded", extra, nil
	case "promote_file":
		bytes, err := os.ReadFile(path)
		if err != nil {
			return "failed", nil, err
		}
		acknowledgement, err := c.uploadFile(ctx, op.Workspace, op.OperationID, bytes)
		if err != nil {
			return "failed", nil, err
		}
		return "succeeded", acknowledgement, nil
	default:
		return "failed", nil, errors.New("unknown remote file operation")
	}
}

func numberValue(value any) int {
	switch n := value.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		value, _ := strconv.Atoi(n)
		return value
	default:
		return 0
	}
}

func boolValue(value any) bool {
	v, ok := value.(bool)
	return ok && v
}
func bytesContainsNul(value []byte) bool {
	for _, b := range value {
		if b == 0 {
			return true
		}
	}
	return false
}

func nativeArgValue(value, root string, externalRoot bool) string {
	if externalRoot {
		return value
	}
	return rewriteNativePaths(value, root)
}

func rewriteNativePaths(value, root string) string {
	return strings.ReplaceAll(value, "/workspace", root)
}

func provisionWorkspaceFiles(ctx context.Context, c *Client, s Store, ref string) error {
	if c.Base == "" {
		return nil
	}
	w, err := s.loadWorkspace(ref)
	if err != nil {
		return err
	}
	credentials, err := c.workspaceCredentials(ctx, ref, "")
	if err != nil {
		return err
	}
	bindings, _ := credentials["__bindings"].([]any)
	type materialization struct {
		path, secret string
		mode         os.FileMode
	}
	materializations := make([]materialization, 0, len(bindings))
	for _, raw := range bindings {
		binding, _ := raw.(map[string]any)
		if binding["kind"] != "file" {
			continue
		}
		ref, _ := binding["ref"].(string)
		secret, _ := credentials[ref].(string)
		filePath, _ := binding["file_path"].(string)
		filePath, err := credentialFileDestination(w, filePath)
		if err != nil {
			return err
		}
		mode := os.FileMode(0400)
		if numberValue(binding["file_mode"]) == 600 {
			mode = 0600
		}
		materializations = append(materializations, materialization{path: filePath, secret: secret, mode: mode})
	}
	for _, item := range materializations {
		if err := ensureCredentialPathAvailable(w, item.path); err != nil {
			return err
		}
	}
	for _, item := range materializations {
		if err := os.MkdirAll(filepath.Dir(item.path), 0700); err != nil {
			return err
		}
		file, err := os.OpenFile(item.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|credentialOpenFlags(), item.mode)
		if err != nil {
			return errors.New("credential target is not safely create-only")
		}
		if _, err := file.WriteString(item.secret); err != nil {
			_ = file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	return nil
}

func credentialFileDestination(w *Workspace, declared string) (string, error) {
	if !strings.HasPrefix(declared, "/root/") {
		return "", errors.New("credential path is outside the controlled native Workspace area")
	}
	path := filepath.Join(w.Root, "root", "root", strings.TrimPrefix(declared, "/root/"))
	clean, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(filepath.Join(w.Root, "root", "root"))
	if err != nil {
		return "", err
	}
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", errors.New("credential path escapes Workspace root")
	}
	return clean, nil
}

func ensureCredentialPathAvailable(w *Workspace, path string) error {
	root, err := filepath.Abs(filepath.Join(w.Root, "root", "root"))
	if err != nil {
		return err
	}
	for current := path; current != root; current = filepath.Dir(current) {
		if info, statErr := os.Lstat(current); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return errors.New("credential target path already exists or is unsafe")
			}
		} else if !os.IsNotExist(statErr) {
			return statErr
		}
	}
	return nil
}

const (
	wsHeartbeatInterval = 10 * time.Second
	wsHeartbeatDeadline = 5 * time.Second
	wsMaxRTTSamples     = 8
	wsOperationWorkers  = 4
	wsOperationQueue    = 32
)

type wsMessage struct {
	Type        string         `json:"type"`
	ID          string         `json:"id,omitempty"`
	Operation   map[string]any `json:"operation,omitempty"`
	OperationID string         `json:"operation_id,omitempty"`
	Payload     map[string]any `json:"-"`
	Interval    int            `json:"heartbeat_interval_seconds,omitempty"`
}

type rttHealth struct {
	samples  []time.Duration
	degraded int
}

type operationOutcome struct {
	op          Operation
	payload     map[string]any
	completedAt time.Time
}

type operationJob struct {
	op          Operation
	done        bool
	payload     map[string]any
	completedAt time.Time
}

// operationDispatcher outlives individual WebSocket connections. A connection
// loss therefore does not restart an HTTP/file operation; its cached result is
// offered on the next connection until the server acknowledges it.
type operationDispatcher struct {
	ctx           context.Context
	client        *Client
	store         Store
	execute       func(Operation) map[string]any
	mu            sync.Mutex
	jobs          map[string]*operationJob
	queue         chan Operation
	ready         chan struct{}
	uncertainWork bool
}

func newOperationDispatcher(ctx context.Context, client *Client, store Store) *operationDispatcher {
	return newOperationDispatcherWithExecutor(ctx, client, store, nil)
}

func newOperationDispatcherWithExecutor(ctx context.Context, client *Client, store Store, execute func(Operation) map[string]any) *operationDispatcher {
	d := &operationDispatcher{ctx: ctx, client: client, store: store, execute: execute, jobs: make(map[string]*operationJob), queue: make(chan Operation, wsOperationQueue), ready: make(chan struct{}, 1)}
	for i := 0; i < wsOperationWorkers; i++ {
		go d.worker()
	}
	return d
}

func (d *operationDispatcher) worker() {
	for {
		select {
		case <-d.ctx.Done():
			return
		case op := <-d.queue:
			var payload map[string]any
			if d.execute != nil {
				payload = d.execute(op)
			} else {
				payload = operationResultPayload(d.ctx, d.client, d.store, op)
			}
			d.mu.Lock()
			if job := d.jobs[op.OperationID]; job != nil {
				job.payload = payload
				job.done = true
				job.completedAt = time.Now()
			}
			d.mu.Unlock()
			select {
			case d.ready <- struct{}{}:
			default:
			}
		}
	}
}

func operationResultPayload(ctx context.Context, client *Client, store Store, op Operation) map[string]any {
	status := "failed"
	extra := map[string]string{"code": "workspace_operation_failed", "stage": op.Type}
	err := handleOperationWithResult(ctx, client, store, op, func(resultStatus string, fields map[string]string) error {
		status = resultStatus
		extra = fields
		return nil
	})
	if err != nil {
		extra["message"] = err.Error()
	}
	payload := map[string]any{"type": "result", "operation_id": op.OperationID, "workspace": op.Workspace, "spec_hash": op.SpecHash, "status": status}
	for key, value := range extra {
		payload[key] = value
	}
	if op.Execution != "" {
		payload["execution"] = op.Execution
	}
	return payload
}

func (d *operationDispatcher) submit(op Operation) error {
	if op.OperationID == "" {
		return errors.New("operation is missing operation_id")
	}
	d.mu.Lock()
	if existing := d.jobs[op.OperationID]; existing != nil {
		if existing.op.Workspace != op.Workspace || existing.op.SpecHash != op.SpecHash {
			d.mu.Unlock()
			return errors.New("operation ID was reused with different content")
		}
		if existing.op.Type == "start_execution" && op.Type == "poll_execution" && existing.done && existing.payload["status"] == "running" {
			previousOp := existing.op
			existing.op = op
			existing.done = false
			d.mu.Unlock()
			select {
			case d.queue <- op:
				return nil
			default:
				d.mu.Lock()
				if current := d.jobs[op.OperationID]; current != nil && current.op.Type == op.Type && !current.done {
					current.op = previousOp
					current.done = true
				}
				d.mu.Unlock()
				return errors.New("operation queue is full; operation will be retried")
			}
		}
		if existing.op.Type != op.Type {
			d.mu.Unlock()
			return errors.New("operation ID was reused with different content")
		}
		d.mu.Unlock()
		select {
		case d.ready <- struct{}{}:
		default:
		}
		return nil
	}
	job := &operationJob{op: op}
	d.jobs[op.OperationID] = job
	d.mu.Unlock()
	select {
	case d.queue <- op:
		return nil
	case <-d.ctx.Done():
		d.mu.Lock()
		delete(d.jobs, op.OperationID)
		d.mu.Unlock()
		return d.ctx.Err()
	default:
		d.mu.Lock()
		delete(d.jobs, op.OperationID)
		d.mu.Unlock()
		return errors.New("operation queue is full; operation will be retried")
	}
}

func (d *operationDispatcher) completed() []operationOutcome {
	d.mu.Lock()
	defer d.mu.Unlock()
	var outcomes []operationOutcome
	for _, job := range d.jobs {
		if job.done {
			outcomes = append(outcomes, operationOutcome{op: job.op, payload: job.payload, completedAt: job.completedAt})
		}
	}
	return outcomes
}

func (d *operationDispatcher) acknowledge(operationID string) {
	d.mu.Lock()
	delete(d.jobs, operationID)
	d.mu.Unlock()
}

func (d *operationDispatcher) updateWork() string {
	d.mu.Lock()
	busy := len(d.jobs) != 0
	d.mu.Unlock()
	if busy {
		return "active"
	}
	executionMu.Lock()
	defer executionMu.Unlock()
	for _, execution := range executions {
		if !execution.mu.TryLock() {
			return "active"
		}
		state := execution.State
		execution.mu.Unlock()
		if state == "running" || state == "starting" {
			return "active"
		}
	}
	if d.uncertainWork {
		return "unknown"
	}
	return "idle"
}

func (h *rttHealth) observe(sample time.Duration) bool {
	baseline := sample
	if len(h.samples) > 0 {
		var total time.Duration
		for _, value := range h.samples {
			total += value
		}
		baseline = total / time.Duration(len(h.samples))
	}
	if len(h.samples) < 2 || sample <= 2*baseline+250*time.Millisecond {
		h.degraded = 0
	} else {
		h.degraded++
	}
	if h.degraded == 0 {
		if len(h.samples) >= wsMaxRTTSamples {
			h.samples = h.samples[1:]
		}
		h.samples = append(h.samples, sample)
	}
	return h.degraded >= 2
}

func websocketURL(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/api/remote-agent/stream"
	u.RawQuery = ""
	return u.String()
}

func run(ctx context.Context, c *Client, store Store, id *Identity) error {
	backoff := time.Second
	dispatcher := newOperationDispatcher(ctx, c, store)
	if c.updates != nil {
		dispatcher.uncertainWork = uncertainLegacyWork(store)
	}
	for {
		if _, err := authenticate(ctx, c, id); err != nil {
			log.Printf("remote_agent_wss event=authentication_failed agent=%q error_type=%T", id.Ref, err)
			if err := waitBackoff(ctx, backoff); err != nil {
				return err
			}
			backoff = minDuration(backoff*2, 30*time.Second)
			continue
		}
		if err := runWSS(ctx, c, store, id, dispatcher); errors.Is(err, errUpdateActivated) {
			return err
		}
		if err := waitBackoff(ctx, backoff); err != nil {
			return err
		}
		backoff = minDuration(backoff*2, 30*time.Second)
		if backoff >= 4*time.Second {
			backoff = 2 * time.Second
		}
	}
}

func runWSS(ctx context.Context, c *Client, store Store, id *Identity, dispatcher *operationDispatcher) (returnErr error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	header := http.Header{"Authorization": []string{"Bearer " + c.Session}}
	c.updates.advertise(header)
	conn, response, err := dialer.DialContext(ctx, websocketURL(c.Base), header)
	diagnostics := newWSSDiagnostics(id, response)
	if err != nil {
		diagnostics.log.Warn("dial_failed", "error_type", fmt.Sprintf("%T", err))
		return err
	}
	openedAt := time.Now()
	diagnostics.log.Info("connection_opened", "pid", os.Getpid(), "build", Version, "commit", Commit)
	defer conn.Close()
	connectionDone := make(chan struct{})
	defer close(connectionDone)
	// This loop is the only writer of application frames.
	send := func(frame string, value any) error {
		started := time.Now()
		err := conn.WriteJSON(value)
		if elapsed := time.Since(started); elapsed >= wssSlowThreshold {
			diagnostics.log.Warn("slow_frame_send", "frame", frame, "duration_ms", elapsed.Milliseconds(), "sent", err == nil)
		}
		return err
	}
	readCh := make(chan wsMessage, 16)
	errCh := make(chan error, 1)
	go func() {
		for {
			var raw map[string]any
			if err := conn.ReadJSON(&raw); err != nil {
				errCh <- err
				return
			}
			message := wsMessage{Type: stringValue(raw["type"]), ID: stringValue(raw["id"]), OperationID: stringValue(raw["operation_id"]), Interval: intValue(raw["heartbeat_interval_seconds"]), Operation: mapValue(raw["operation"])}
			message.Payload = raw
			select {
			case readCh <- message:
			case <-connectionDone:
				return
			}
		}
	}()
	heartbeat := time.NewTicker(wsHeartbeatInterval)
	defer heartbeat.Stop()
	lastPong := time.Now()
	var lastMatchedPong time.Time
	lastRTTMilliseconds := int64(-1)
	lastPing := map[string]time.Time{}
	sentResults := make(map[string]sentWSSResult)
	var health rttHealth
	closeReason := "write_error"
	defer func() {
		code, abnormal := websocketClose(returnErr)
		diagnostics.log.Info("connection_closed", "reason", closeReason, "error_type", fmt.Sprintf("%T", returnErr), "close_code", code, "abnormal_close", abnormal,
			"duration_ms", time.Since(openedAt).Milliseconds(), "liveness_age_ms", wssAge(lastPong),
			"matched_pong_age_ms", wssAge(lastMatchedPong), "last_rtt_ms", lastRTTMilliseconds,
			"read_queue_depth", len(readCh), "operation_queue_depth", len(dispatcher.queue), "unacknowledged_sends", len(sentResults))
	}()
	sendCompleted := func() error {
		completed := dispatcher.completed()
		for _, outcome := range completed {
			if _, ok := sentResults[outcome.op.OperationID]; ok {
				continue
			}
			result := sentWSSResult{sentAt: time.Now(), op: outcome.op, status: wssResultStatus(outcome.payload["status"])}
			diagnostics.executionEvent("result_sending", result.op, result.status, false,
				"result_age_ms", wssAge(outcome.completedAt), "completed_backlog", len(completed))
			err := send("result", outcome.payload)
			diagnostics.executionEvent("result_sent", result.op, result.status, result.status != "running" || err != nil,
				"sent", err == nil, "duration_ms", wssAge(result.sentAt), "result_age_ms", wssAge(outcome.completedAt), "completed_backlog", len(completed))
			if err != nil {
				return err
			}
			sentResults[outcome.op.OperationID] = result
		}
		return nil
	}
	if err := sendCompleted(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			closeReason = "context_done"
			return ctx.Err()
		case err := <-errCh:
			closeReason = "read_error"
			return err
		case <-dispatcher.ready:
			if err := sendCompleted(); err != nil {
				return err
			}
		case <-heartbeat.C:
			if time.Since(lastPong) > wsHeartbeatInterval+wsHeartbeatDeadline {
				closeReason = "heartbeat_deadline"
				return errors.New("WSS heartbeat deadline exceeded")
			}
			pingID := fmt.Sprintf("%d", time.Now().UnixNano())
			lastPing[pingID] = time.Now()
			if err := send("ping", map[string]string{"type": "ping", "id": pingID}); err != nil {
				return err
			}
			diagnostics.traceEvent("ping_sent", "duration_ms", wssAge(lastPing[pingID]))
			if err := send("heartbeat", map[string]any{"type": "heartbeat", "name": id.Name, "platform": runtime.GOOS, "architecture": runtime.GOARCH, "supported_executors": []string{"native"}, "capabilities": advertise(id.Name).Capabilities}); err != nil {
				return err
			}
			diagnostics.traceEvent("heartbeat_sent", "duration_ms", wssAge(lastPing[pingID]))
		case message := <-readCh:
			switch message.Type {
			case "ready":
			case "update_target":
				target := updateTarget{stringValue(message.Payload["directive_id"]), stringValue(message.Payload["manifest_url"])}
				generation, _ := message.Payload["generation"].(float64)
				if err := c.updates.handleTarget(target, int64(generation), dispatcher.updateWork, func(status map[string]any) error {
					return send("update_status", status)
				}); err != nil {
					return err
				}
			case "ping":
				started := time.Now()
				if err := send("pong", map[string]string{"type": "pong", "id": message.ID}); err != nil {
					return err
				}
				diagnostics.traceEvent("pong_sent", "duration_ms", wssAge(started))
			case "ack":
				if result, ok := sentResults[message.OperationID]; ok {
					diagnostics.executionEvent("ack_received", result.op, result.status, result.status != "running",
						"last_result_send_age_ms", wssAge(result.sentAt))
				} else {
					diagnostics.traceEvent("ack_without_tracked_send", "operation_id", wssOperationID.FindString(message.OperationID))
				}
				dispatcher.acknowledge(message.OperationID)
				delete(sentResults, message.OperationID)
			case "operation":
				b, _ := json.Marshal(message.Operation)
				var op Operation
				if err := json.Unmarshal(b, &op); err != nil {
					closeReason = "invalid_operation"
					return err
				}
				delete(sentResults, op.OperationID)
				err := dispatcher.submit(op)
				if err != nil {
					diagnostics.log.Warn("operation_deferred", "operation_id", wssOperationID.FindString(op.OperationID), "operation_queue_depth", len(dispatcher.queue))
				}
				diagnostics.executionEvent("operation_received", op, "", op.Type == "start_execution",
					"accepted_by_dispatcher", err == nil, "operation_queue_depth", len(dispatcher.queue))
			case "pong":
				lastPong = time.Now()
				if sent, ok := lastPing[message.ID]; ok {
					delete(lastPing, message.ID)
					lastMatchedPong = lastPong
					rtt := lastPong.Sub(sent)
					lastRTTMilliseconds = rtt.Milliseconds()
					diagnostics.traceEvent("pong_matched", "rtt_ms", lastRTTMilliseconds)
					if health.observe(rtt) {
						closeReason = "degraded_rtt"
						return errors.New("sustained degraded WSS RTT")
					}
				} else {
					diagnostics.traceEvent("pong_unmatched")
				}
			}
		}
	}
}

func handleOperationWithResult(ctx context.Context, c *Client, s Store, op Operation, result func(string, map[string]string) error) error {
	switch op.Type {
	case "put_file", "read_file", "promote_file", "input_execution":
		status, extra, err := remoteFileOperation(ctx, c, s, op)
		if err != nil {
			if extra == nil {
				extra = map[string]string{}
			}
			if extra["code"] == "" {
				extra["message"] = err.Error()
			}
			return result("failed", extra)
		}
		return result(status, extra)
	case "prepare_workspace":
		w, err := s.prepare(op.Workspace, op.Executor, op.OperationID, op.SpecHash, op.Spec)
		if err != nil {
			return result("failed", failureFields("workspace_prepare_failed", "prepare", err))
		}
		if err := provisionWorkspaceFiles(ctx, c, s, op.Workspace); err != nil {
			return result("failed", failureFields("workspace_prepare_failed", "materialize_workspace", err))
		}
		return result("prepared", map[string]string{"provider_workspace_ref": w.Root})
	case "destroy_workspace":
		if err := s.destroy(op.Workspace); err != nil {
			return err
		}
		return result("destroyed", nil)
	case "start_execution":
		e, err := startNativeWithClient(ctx, c, s, op)
		if err != nil {
			code, stage := "execution_start_failed", "process_start"
			if strings.Contains(err.Error(), "cwd escapes Workspace root") || strings.Contains(err.Error(), "invalid invocation") {
				code, stage = "invalid_invocation", "validate_invocation"
			} else if strings.Contains(err.Error(), "process spawn failed:") {
				stage = "process_spawn"
			}
			fields := failureFields(code, stage, err)
			fields["execution"] = op.Execution
			return result("failed", fields)
		}
		report := executionReport(e)
		return result(report["status"], report)
	case "poll_execution":
		e, _ := pollNativeExecution(op, s)
		if e == nil {
			return result("lost", map[string]string{"execution": op.Execution})
		}
		return result(executionReport(e)["status"], executionReport(e))
	case "cancel_execution":
		e, ok := localExecution(op)
		if !ok {
			// Do not report cancellation success for a process this Agent cannot
			// signal. Mark it lost so the backend reaches an honest terminal state.
			return result("lost", map[string]string{"execution": op.Execution})
		}
		if err := signalNative(e); err != nil {
			return err
		}
		// The process waiter owns the terminal transition. Reporting cancelled
		// here would claim success before the OS confirms that it exited.
		return result("running", executionReport(e))
	default:
		return fmt.Errorf("unknown operation type %q", op.Type)
	}
}

func waitBackoff(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration/2 + time.Duration(time.Now().UnixNano()%int64(duration/2)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
func stringValue(v any) string      { value, _ := v.(string); return value }
func intValue(v any) int            { value, _ := v.(float64); return int(value) }
func mapValue(v any) map[string]any { value, _ := v.(map[string]any); return value }

func handleOperation(ctx context.Context, c *Client, s Store, op Operation) error {
	log.Printf("handling %s for %s", op.Type, op.Workspace)
	switch op.Type {
	case "put_file", "read_file", "promote_file", "input_execution":
		status, extra, err := remoteFileOperation(ctx, c, s, op)
		if err != nil {
			if extra == nil {
				extra = map[string]string{}
			}
			extra["message"] = err.Error()
			return c.result(ctx, op, "failed", extra)
		}
		return c.result(ctx, op, status, extra)
	case "prepare_workspace":
		w, err := s.prepare(op.Workspace, op.Executor, op.OperationID, op.SpecHash, op.Spec)
		if err != nil {
			return err
		}
		if err := provisionWorkspaceFiles(ctx, c, s, op.Workspace); err != nil {
			return err
		}
		return c.result(ctx, op, "prepared", map[string]string{"provider_workspace_ref": w.Root})
	case "destroy_workspace":
		if err := s.destroy(op.Workspace); err != nil {
			return err
		}
		return c.result(ctx, op, "destroyed", nil)
	case "start_execution":
		e, err := startNativeWithClient(ctx, c, s, op)
		if err != nil {
			return c.result(ctx, op, "failed", map[string]string{"execution": op.Execution, "message": err.Error()})
		}
		extra := executionReport(e)
		status := extra["status"]
		return c.result(ctx, op, status, extra)
	case "poll_execution":
		e, ok := pollNativeExecution(op, s)
		if !ok {
			return c.result(ctx, op, "lost", map[string]string{"execution": op.Execution})
		}
		report := executionReport(e)
		return c.result(ctx, op, report["status"], report)
	case "cancel_execution":
		e, ok := localExecution(op)
		if !ok {
			return errors.New("execution is not known locally")
		}
		if err := signalNative(e); err != nil {
			return err
		}
		return c.result(ctx, op, "running", executionReport(e))
	default:
		return fmt.Errorf("unknown operation type %q", op.Type)
	}
}

func defaultState() string {
	d, err := os.UserConfigDir()
	if err != nil || d == "" {
		return ".later-bender-agent"
	}
	return filepath.Join(d, "later-bender-agent")
}
func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: later-bender-agent enroll|run|version|stage-update [flags]")
	}
	if os.Args[1] == "version" {
		printVersion(os.Stdout)
		return
	}
	ctx := context.Background()
	cmd := os.Args[1]
	if cmd == "stage-update" {
		if err := stageUpdateCommand(ctx, os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	server := fs.String("server", "http://127.0.0.1:3000", "Later Bender API URL")
	state := fs.String("state", defaultState(), "Agent state directory")
	name := fs.String("name", "Later Bender Agent", "Agent name")
	token := fs.String("token", "", "one-use enrollment token")
	protocol := fs.String("protocol", "v1", "control protocol for run (v1 or v2)")
	_ = fs.Parse(os.Args[2:])
	c := &Client{Base: strings.TrimRight(*server, "/"), HTTP: &http.Client{Timeout: 20 * time.Second}}
	s := Store{Dir: *state}
	if cmd == "enroll" {
		if *token == "" {
			log.Fatal("-token is required")
		}
		if err := enroll(ctx, c, s, *name, *token); err != nil {
			log.Fatal(err)
		}
		return
	}
	if cmd != "run" {
		log.Fatal("unknown command " + cmd)
	}
	id, err := s.load()
	if err != nil {
		log.Fatal(err)
	}
	if id.ServerURL != c.Base {
		log.Fatalf("state belongs to server %s", id.ServerURL)
	}
	if strings.HasPrefix(websocketURL(c.Base), "wss://") {
		c.updates = newAgentUpdater(ctx, s)
	}
	switch *protocol {
	case "v1":
		err = run(ctx, c, s, id)
	case "v2":
		shutdown, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		err = runV2(shutdown, c, s, id)
		stop()
	default:
		log.Fatal("unknown control protocol")
	}
	if errors.Is(err, errUpdateActivated) {
		log.Print(err)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func printVersion(w io.Writer) {
	fmt.Fprintf(w, "Later Bender Remote Agent %s (commit %s)\n", Version, Commit)
}
