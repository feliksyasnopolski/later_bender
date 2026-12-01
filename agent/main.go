package main

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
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
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Version and Commit are set by the release build through Go linker flags.
var Version = "dev"
var Commit = "unknown"

var errControlPlaneRestart = errors.New("Remote Agent control plane unavailable; exiting for supervisor restart")

type Identity struct {
	Name       string `json:"name"`
	Ref        string `json:"ref"`
	ServerURL  string `json:"server_url"`
	PrivateKey string `json:"private_key"`
}

type Store struct{ Dir string }

func (s Store) identityPath() string { return filepath.Join(s.Dir, "identity.json") }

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
	Base      string
	HTTP      *http.Client
	Session   string
	sessionMu sync.RWMutex
	updates   *agentUpdater
}

func (c *Client) session() string {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	return c.Session
}

func (c *Client) post(ctx context.Context, path string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+path, strings.NewReader(string(b)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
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

func (c *Client) workspaceCredentials(ctx context.Context, workspace, execution string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/api/remote-agent/workspaces/"+url.PathEscape(workspace)+"/credentials", nil)
	if err != nil || req.URL.Scheme != "https" {
		return nil, errors.New("Workspace credential delivery requires HTTPS")
	}
	req.Header.Set("Authorization", "Bearer "+c.session())
	if execution != "" {
		req.Header.Set("X-Remote-Execution-Id", execution)
	}
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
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

type Advertisement struct {
	Name               string         `json:"name"`
	Platform           string         `json:"platform"`
	Architecture       string         `json:"architecture"`
	SupportedExecutors []string       `json:"supported_executors"`
	Capabilities       map[string]any `json:"capabilities"`
}

func advertise(name string) Advertisement {
	return Advertisement{Name: name, Platform: runtime.GOOS, Architecture: runtime.GOARCH, SupportedExecutors: []string{"native"}, Capabilities: map[string]any{"process_control": "process_group", "pty": true, "https_workspace_files": true, "isolation": "none", "hardware_access": "host"}}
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
	if err := c.post(ctx, "/api/remote-agent/enroll", payload, &result); err != nil {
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

func authenticate(ctx context.Context, c *Client, id *Identity) error {
	var ch struct {
		ChallengeID string `json:"challenge_id"`
		Nonce       string `json:"nonce"`
		SignedBytes string `json:"signed_bytes"`
	}
	keyBytes, _ := base64.StdEncoding.DecodeString(id.PrivateKey)
	if len(keyBytes) != ed25519.PrivateKeySize {
		return errors.New("invalid Agent private key")
	}
	publicKey := ed25519.PrivateKey(keyBytes).Public().(ed25519.PublicKey)
	if err := c.post(ctx, "/api/remote-agent/challenge", map[string]string{
		"agent": id.Ref, "public_key": base64.StdEncoding.EncodeToString(publicKey),
	}, &ch); err != nil {
		return err
	}
	sig, err := ed25519.PrivateKey(keyBytes).Sign(rand.Reader, []byte(ch.SignedBytes), crypto.Hash(0))
	if err != nil {
		return fmt.Errorf("sign challenge: %w", err)
	}
	var result struct {
		SessionToken string `json:"session_token"`
	}
	payload := map[string]string{"agent": id.Ref, "challenge_id": ch.ChallengeID, "nonce": ch.Nonce, "signature": base64.StdEncoding.EncodeToString(sig)}
	if err := c.post(ctx, "/api/remote-agent/authenticate", payload, &result); err != nil {
		return err
	}
	if result.SessionToken == "" {
		return errors.New("authentication response omitted session token")
	}
	c.sessionMu.Lock()
	c.Session = result.SessionToken
	c.sessionMu.Unlock()
	return nil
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
func nativeArgValue(value, root string, externalRoot bool) string {
	if externalRoot {
		return value
	}
	return rewriteNativePaths(value, root)
}

func rewriteNativePaths(value, root string) string {
	return strings.ReplaceAll(value, "/workspace", root)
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
	u.Path = agentStreamPath
	u.RawQuery = ""
	return u.String()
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

func stringValue(v any) string { value, _ := v.(string); return value }

func defaultState() string {
	d, err := os.UserConfigDir()
	if err != nil || d == "" {
		return ".later-bender-agent"
	}
	return filepath.Join(d, "later-bender-agent")
}
func main() {
	log.Printf("REMOTE_AGENT_SELF_UPDATE_SMOKE_CANARY: active version=%s commit=%s", Version, Commit)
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
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		log.Fatal("Remote Agent enrollment and execution require Linux or macOS")
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	server := fs.String("server", "http://127.0.0.1:3000", "Later Bender API URL")
	state := fs.String("state", defaultState(), "Agent state directory")
	name := fs.String("name", "Later Bender Agent", "Agent name")
	token := fs.String("token", "", "one-use enrollment token")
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
	shutdown, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if strings.HasPrefix(websocketURL(c.Base), "wss://") {
		c.updates = newAgentUpdater(shutdown, s)
	}
	err = runAgent(shutdown, c, s, id)
	if errors.Is(err, errUpdateActivated) {
		log.Print(err)
		return
	}
	if errors.Is(err, errControlPlaneRestart) {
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
