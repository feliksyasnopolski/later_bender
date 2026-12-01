//go:build rails_integration && (linux || darwin)

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mapValue(v any) map[string]any { value, _ := v.(map[string]any); return value }
func intValue(v any) int            { value, _ := v.(float64); return int(value) }

type railsFixtureTokens struct {
	APIToken        string `json:"api_token"`
	EnrollmentToken string `json:"enrollment_token"`
}

type railsWSSFixture struct {
	root, backend string
	command       func(string, ...string) *exec.Cmd
	tokens        railsFixtureTokens
}

func railsFixtureDir(t *testing.T) string {
	t.Helper()
	// PostgreSQL and Puma need short Unix socket paths even on macOS, where
	// TMPDIR already includes a long per-user prefix. Canonicalize it for cwd checks.
	root, err := os.MkdirTemp("", "lbwss-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func newRailsWSSFixture(t *testing.T, ctx context.Context, root string) railsWSSFixture {
	t.Helper()
	pgData := filepath.Join(root, "pgdata")
	runFixtureCommand(t, exec.CommandContext(ctx, "initdb", "-D", pgData, "-A", "trust", "-U", "postgres", "--encoding=UTF8", "--locale=C"))
	startFixtureProcess(t, root, "postgres", exec.Command("postgres", "-D", pgData, "-h", "", "-k", root, "-p", "5432", "-c", "logging_collector=off"))
	fixtureWait(t, ctx, "disposable PostgreSQL", func() bool {
		return exec.CommandContext(ctx, "pg_isready", "-h", root, "-p", "5432", "-U", "postgres").Run() == nil
	})

	backend, err := filepath.Abs("../backend")
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "tokens.json")
	command := func(name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = backend
		cmd.Env = append(os.Environ(), "RAILS_ENV=test", "RACK_ENV=test", "LB_WSS_FIXTURE_TOKENS="+tokenPath,
			"REDIS_URL=", "WORKSPACE_RUNNER_URL=", "ELASTICSEARCH_URL=http://127.0.0.1:1",
			"DATABASE_URL=postgresql:///later_bender_test?host="+url.PathEscape(root)+"&port=5432&username=postgres")
		return cmd
	}
	runFixtureCommand(t, command("bundle", "exec", "rails", "db:create", "db:schema:load"))
	runFixtureCommand(t, command("bundle", "exec", "rails", "runner", `
user = User.create!(username: "wss-fixture", password: SecureRandom.hex(16))
_, api_token = ApiToken.issue!(user:, name: "wss-fixture")
_, enrollment_token = RemoteAgentEnrollmentToken.issue!(user:)
File.write(ENV.fetch("LB_WSS_FIXTURE_TOKENS"), JSON.generate(api_token:, enrollment_token:))
`))
	tokenData, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	var tokens railsFixtureTokens
	if err := json.Unmarshal(tokenData, &tokens); err != nil {
		t.Fatal(err)
	}
	return railsWSSFixture{root: root, backend: backend, command: command, tokens: tokens}
}

func (fixture railsWSSFixture) startPuma(t *testing.T, ctx context.Context, name string) (*http.Transport, string) {
	t.Helper()
	pumaSocket := filepath.Join(fixture.root, name+".sock")
	rackup := filepath.Join(fixture.root, name+".ru")
	config := fmt.Sprintf("require %q\nRails.logger = ActiveSupport::Logger.new($stdout)\nRails.logger.level = Logger::INFO\nrun Rails.application\n", filepath.Join(fixture.backend, "config/environment"))
	if err := os.WriteFile(rackup, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	railsLog := startFixtureProcess(t, fixture.root, name, fixture.command("bundle", "exec", "puma", "-C", "-", "-b", "unix://"+pumaSocket, rackup))
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", pumaSocket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	fixtureWait(t, ctx, "real Rails over Puma", func() bool {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/up", nil)
		response, err := transport.RoundTrip(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	return transport, railsLog
}

type railsFixtureAPI struct {
	base, token string
	client      *http.Client
}

func (api railsFixtureAPI) request(t *testing.T, method, path, body string) map[string]any {
	t.Helper()
	request, err := http.NewRequest(method, api.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+api.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := api.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		t.Fatalf("%s %s: %s", method, path, response.Status)
	}
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func runFixtureCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(cmd.Path), err, output)
	}
}

func startFixtureProcess(t *testing.T, root, name string, cmd *exec.Cmd) string {
	t.Helper()
	path, _ := startControlledFixtureProcess(t, root, name, cmd)
	return path
}

func startControlledFixtureProcess(t *testing.T, root, name string, cmd *exec.Cmd) (string, <-chan struct{}) {
	t.Helper()
	path := filepath.Join(root, name+".log")
	logFile, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			output, _ := os.ReadFile(path)
			t.Logf("%s fixture log:\n%s", name, output)
		}
	})
	return path, done
}

func fixtureWait(t *testing.T, ctx context.Context, description string, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

func receiveFixtureEvent[T any](t *testing.T, ctx context.Context, event <-chan T) T {
	t.Helper()
	select {
	case value := <-event:
		return value
	case <-ctx.Done():
		t.Fatalf("waiting for injected WSS event: %v", ctx.Err())
		var zero T
		return zero
	}
}
