//go:build rails_integration && linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRailsNativeWorkspaceFilesHTTPS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root := railsFixtureDir(t)
	binary := filepath.Join(root, "agent")
	runFixtureCommand(t, exec.CommandContext(ctx, "go", "build", "-o", binary, "."))
	fixture := newRailsWSSFixture(t, ctx, root)
	exact := bytes.Repeat([]byte{0, 0xff, 0xfe, 0x80, 'L', 'B', '\n'}, 48*1024)
	digest := fmt.Sprintf("%x", sha256.Sum256(exact))
	runFixtureCommand(t, fixture.command("bundle", "exec", "rails", "runner", `
user = User.find_by!(username: "wss-fixture")
project = user.projects.create!(name: "Files", slug: "files", shorthand: "FL")
user.credentials.create!(name: "Environment", kind: "env", env_name: "LB_FIXTURE_ENV", secret: "binding-value")
user.credentials.create!(name: "File", kind: "file", file_path: "/root/fixture", file_mode: 400, secret: "file-value")
bytes = "\x00\xff\xfe\x80LB\n".b * (48 * 1024)
file = StoredFileBytesCreator.call(project:, bytes:, filename: "input.bin")
raise "Unexpected fixture File identity" unless file.ref == "FL-F1"
`))
	transport, railsLog := fixture.startPuma(t, ctx, "rails-files")
	fault := &workspaceFileFault{exact: exact, stalled: make(chan string, 1)}
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "localhost"})
	forward.Transport = transport
	forward.ModifyResponse = fault.modifyResponse
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Forwarded-Proto", "https")
		if strings.HasSuffix(r.URL.Path, "/file-upload") && fault.badUpload.Load() {
			r.Header.Set("X-SHA256", strings.Repeat("0", 64))
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	cert := filepath.Join(root, "fixture-ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	state := filepath.Join(root, "agent-state")
	runFixtureCommand(t, exec.CommandContext(ctx, binary, "enroll", "-server", proxy.URL, "-state", state, "-token", fixture.tokens.EnrollmentToken))
	startAgent := func(name string) (*exec.Cmd, string, <-chan struct{}) {
		cmd := exec.Command(binary, "run", "-server", proxy.URL, "-state", state)
		log, done := startControlledFixtureProcess(t, root, name, cmd)
		return cmd, log, done
	}
	first, _, firstDone := startAgent("agent-files-before-restart")
	api := railsFixtureAPI{base: proxy.URL, token: fixture.tokens.APIToken, client: proxy.Client()}
	fixtureWait(t, ctx, "authenticated Agent socket", func() bool { return fault.connections.Load() == 1 })
	workspace := api.request(t, http.MethodPost, "/api/workspaces", `{"target":"RA-1","executor":"native","credentials":["CRED-1","CRED-2"]}`)
	if workspace["state"] != "ready" {
		t.Fatalf("Workspace state = %v", workspace["state"])
	}
	ref := stringValue(workspace["ref"])
	placement := fixtureEval(t, fixture, `puts JSON.generate(key: RemoteWorkspacePlacement.sole.reporting_key)`)
	dir := filepath.Join(state, "v2", "workspaces", stringValue(placement["key"]))
	apiPath := "/api/workspaces/" + ref
	credentialProof := api.request(t, http.MethodPost, apiPath+"/executions", `{"command":"test \"$LB_FIXTURE_ENV\" = binding-\"value\" && test \"$LB_RUN_SECRET\" = execution-\"value\" && test \"$(cat root/fixture)\" = file-\"value\" && printf credential-ok","cwd":"/workspace","secret_env":{"LB_RUN_SECRET":"execution-value"}}`)
	if mapValue(credentialProof["stdout"])["data"] != "credential-ok" || credentialProof["exit_code"] != float64(0) {
		t.Fatal("existing credential bindings or secret_env were not available to the process")
	}
	entry, err := os.ReadFile(filepath.Join(state, "v2", stringValue(credentialProof["ref"])+".json"))
	if err != nil || bytes.Contains(entry, []byte("execution-value")) {
		t.Fatal("execution secret was present in the journal", err)
	}
	const fileRef = "FL-F1"
	putPayload := func(name string, overwrite bool) string {
		return fmt.Sprintf(`{"file":%q,"path":%q,"overwrite":%t}`, fileRef, name, overwrite)
	}
	assertFileError := func(route, payload string, status int, code string) {
		t.Helper()
		got := callFixtureFile(ctx, api, apiPath+route, payload)
		if got.err != nil || got.status != status || mapValue(got.body["error"])["code"] != code {
			t.Fatalf("%s: expected %d/%s, got %d %v (%v)", route, status, code, got.status, got.body["error"], got.err)
		}
	}

	text := "one\r\ntwo\n" + strings.Repeat("a", workspaceReadLimit) + "last"
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	// Stall the first download after some bytes reach staging, then kill the
	// Agent. The same durable operation must finish on the new connection.
	fault.downloadMode.Store(fileDownloadStall)
	putDone := make(chan fixtureFileResult, 1)
	go func() { putDone <- callFixtureFile(ctx, api, apiPath+"/files", putPayload("nested/input.bin", false)) }()
	opID := receiveFixtureEvent(t, ctx, fault.stalled)
	fixtureWait(t, ctx, "partial bytes in Agent staging", func() bool {
		paths, _ := filepath.Glob(filepath.Join(dir, transferPrefix+"*"))
		if len(paths) != 1 {
			return false
		}
		info, err := os.Stat(paths[0])
		return err == nil && info.Size() > 0 && info.Size() < int64(len(exact))
	})
	assertFixtureFileAbsent(t, filepath.Join(dir, "nested", "input.bin"))
	page := api.request(t, http.MethodPost, apiPath+"/file-read", `{"path":"/workspace/note.txt","format":"text"}`)
	if page["chunk_byte_size"] != float64(workspaceReadLimit) || page["stream_complete"] != false || page["path"] != "note.txt" || page["next_cursor"] != strconv.Itoa(workspaceReadLimit) {
		t.Fatal("a bounded text page did not complete over HTTP while ingress was stalled")
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	receiveFixtureEvent(t, ctx, firstDone)
	_, agentLog, _ := startAgent("agent-files-after-restart")
	put := receiveFixtureEvent(t, ctx, putDone)
	if put.err != nil || put.status != 200 || put.body["sha256"] != digest || put.body["byte_size"] != float64(len(exact)) || fault.lastDownload.Load() != opID || fault.connections.Load() < 2 {
		t.Fatalf("replayed import did not complete on a new connection: %d %#v %v", put.status, put.body, put.err)
	}
	imported := filepath.Join(dir, "nested", "input.bin")
	if got, err := os.ReadFile(imported); err != nil || !bytes.Equal(got, exact) {
		t.Fatalf("published bytes differ from the canonical File: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, transferPrefix+"*")); len(matches) != 0 {
		t.Fatal("staging remained after the Agent retried")
	}

	page2 := api.request(t, http.MethodPost, apiPath+"/file-read", fmt.Sprintf(`{"path":"note.txt","cursor":%q,"format":"text"}`, page["next_cursor"]))
	if stringValue(page["data"])+stringValue(page2["data"]) != text || page2["next_cursor"] != nil || page2["stream_complete"] != true {
		t.Fatal("text cursor did not reconstruct the original bytes")
	}
	lines := api.request(t, http.MethodPost, apiPath+"/file-read", `{"path":"note.txt","locator":{"kind":"lines","start":1,"end":2}}`)
	if lines["content"] != "one\r\ntwo\n" || mapValue(lines["range"])["complete"] != true {
		t.Fatal("line locator changed line endings or omitted its range")
	}
	assertFileError("/file-read", `{"path":"note.txt","locator":{"kind":"lines","start":3,"end":3}}`, 422, "file_too_large")
	assertFileError("/file-read", `{"path":"note.txt","cursor":"99999"}`, 422, "invalid_cursor")
	assertFileError("/file-read", `{"path":"nested/input.bin","format":"text"}`, 422, "not_text")
	assertFileError("/file-read", `{"path":"missing"}`, 422, "path_not_found")
	binaryPage := api.request(t, http.MethodPost, apiPath+"/file-read", `{"path":"nested/input.bin"}`)
	decoded, err := base64.StdEncoding.DecodeString(stringValue(binaryPage["data"]))
	if err != nil || binaryPage["format"] != "base64" || !bytes.Equal(decoded, exact[:workspaceReadLimit]) {
		t.Fatal("automatic read did not preserve the bounded binary chunk")
	}

	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "leaf")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../outside", "/workspace/nested/../outside", "link/outside", "leaf"} {
		assertFileError("/files", putPayload(name, true), 422, "path_invalid")
	}
	assertFileError("/file-promote", `{"path":"leaf","project":"files"}`, 422, "path_invalid")
	assertFileError("/file-read", `{"path":"link/outside"}`, 422, "path_invalid")

	fault.downloadMode.Store(fileDownloadBadSize)
	assertFileError("/files", putPayload("bad-size.bin", false), 503, "workspace_unavailable")
	assertFixtureFileAbsent(t, filepath.Join(dir, "bad-size.bin"))
	protected := filepath.Join(dir, "protected.bin")
	if err := os.WriteFile(protected, []byte("old destination"), 0600); err != nil {
		t.Fatal(err)
	}
	fault.downloadMode.Store(fileDownloadBadHash)
	assertFileError("/files", putPayload("protected.bin", true), 503, "workspace_unavailable")
	if got, err := os.ReadFile(protected); err != nil || string(got) != "old destination" {
		t.Fatal("failed overwrite changed its destination")
	}
	assertFileError("/files", putPayload("protected.bin", false), 422, "path_exists")

	fault.badUpload.Store(true)
	assertFileError("/file-promote", `{"path":"nested/input.bin","project":"files","filename":"rejected.bin"}`, 503, "workspace_unavailable")
	fault.badUpload.Store(false)
	fault.dropUploadResponse.Store(true)
	promoted := api.request(t, http.MethodPost, apiPath+"/file-promote", `{"path":"/workspace/nested/input.bin","project":"files","filename":"promoted.bin","tags":["test"]}`)
	if promoted["byte_size"] != float64(len(exact)) || promoted["sha256"] != digest || promoted["ref"] == fileRef {
		t.Fatalf("promotion metadata = %v", promoted)
	}
	fixtureWait(t, ctx, "promotion replay after a lost HTTP acknowledgment", func() bool { return fault.uploadSuccesses.Load() == 2 })
	transcript := api.request(t, http.MethodPost, apiPath+"/transcript", `{}`)
	imports, promotions := 0, 0
	for _, item := range transcript["events"].([]any) {
		event := mapValue(item)
		switch event["kind"] {
		case "file_imported":
			imports++
			if event["file"] != fileRef || event["sha256"] != digest {
				t.Fatal("wrong import provenance")
			}
		case "file_promoted":
			promotions++
			if event["file"] != promoted["ref"] || event["path"] != "nested/input.bin" {
				t.Fatal("wrong promotion provenance")
			}
		}
	}
	if imports != 1 || promotions != 1 {
		t.Fatalf("transcript contains %d imports and %d promotions", imports, promotions)
	}
	receipt := fixtureEval(t, fixture, `
project = Project.find_by!(slug: "files")
file = project.stored_files.find_by!(filename: "promoted.bin")
puts JSON.generate(count: project.stored_files.count, sha256: Digest::SHA256.hexdigest(file.original.download), tags: file.tags.pluck(:name))
`)
	if receipt["count"] != float64(2) || receipt["sha256"] != digest || fmt.Sprint(receipt["tags"]) != "[test]" {
		t.Fatalf("Active Storage receipt = %v", receipt)
	}
	fault.downloadMode.Store(fileDownloadStall)
	go func() { putDone <- callFixtureFile(ctx, api, apiPath+"/files", putPayload("destroyed.bin", false)) }()
	receiveFixtureEvent(t, ctx, fault.stalled)
	fixtureWait(t, ctx, "confirmed cleanup of Workspace with an active File operation", func() bool {
		return api.request(t, http.MethodDelete, apiPath, "")["destroyed"] == true
	})
	assertFixtureFileAbsent(t, dir)
	if got := receiveFixtureEvent(t, ctx, putDone); got.err != nil || got.status != http.StatusServiceUnavailable {
		t.Fatalf("destroyed Workspace still reported an active import: %d %#v %v", got.status, got.body, got.err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "outside" {
		t.Fatal("Workspace operations changed an outside file")
	}
	external := filepath.Join(root, "external-workspace")
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	externalRef := stringValue(api.request(t, http.MethodPost, "/api/workspaces", fmt.Sprintf(`{"target":"RA-1","resource_path":%q}`, external))["ref"])
	externalAPI := "/api/workspaces/" + externalRef
	if result := api.request(t, http.MethodPost, externalAPI+"/executions", fmt.Sprintf(`{"command":"printf external > sentinel","cwd":%q}`, external)); result["exit_code"] != float64(0) {
		t.Fatal("external resource_path was not used for execution")
	}
	fixtureWait(t, ctx, "confirmed cleanup of an external Workspace", func() bool {
		return api.request(t, http.MethodDelete, externalAPI, "")["destroyed"] == true
	})
	if got, err := os.ReadFile(filepath.Join(external, "sentinel")); err != nil || string(got) != "external" {
		t.Fatal("Workspace cleanup removed an external directory or its contents")
	}
	for _, log := range []string{railsLog, agentLog} {
		content, err := os.ReadFile(log)
		if err != nil || bytes.Contains(content, []byte(`one\r\ntwo`)) || bytes.Contains(content, []byte(strings.Repeat("a", 100))) {
			t.Fatal("fixture logs exposed Workspace File content")
		}
	}
}

const (
	fileDownloadStall = iota + 1
	fileDownloadBadSize
	fileDownloadBadHash
)

type workspaceFileFault struct {
	exact              []byte
	stalled            chan string
	connections        atomic.Int32
	downloadMode       atomic.Int32
	lastDownload       atomic.Value
	badUpload          atomic.Bool
	dropUploadResponse atomic.Bool
	uploadSuccesses    atomic.Int32
}

func (fault *workspaceFileFault) modifyResponse(resp *http.Response) error {
	path := resp.Request.URL.Path
	if path == "/api/remote-agent/stream" && resp.StatusCode == http.StatusSwitchingProtocols {
		fault.connections.Add(1)
	}
	if strings.HasSuffix(path, "/file-upload") && resp.StatusCode == http.StatusNoContent {
		fault.uploadSuccesses.Add(1)
		if fault.dropUploadResponse.Swap(false) {
			return errors.New("fixture dropped promotion response after commit")
		}
	}
	if !strings.HasPrefix(path, "/api/remote-agent/workspaces/") || !strings.Contains(path, "/files/") || resp.StatusCode != http.StatusOK {
		return nil
	}
	operation := resp.Request.Header.Get("X-Remote-Operation-Id")
	fault.lastDownload.Store(operation)
	switch fault.downloadMode.Swap(0) {
	case fileDownloadStall:
		resp.Body = &stalledFileResponse{ReadCloser: resp.Body, ctx: resp.Request.Context(), prefix: 32 * 1024}
		fault.stalled <- operation
	case fileDownloadBadSize:
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(fault.exact[1:]))
		resp.ContentLength = int64(len(fault.exact) - 1)
		resp.Header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	case fileDownloadBadHash:
		resp.Body.Close()
		resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("x"), bytes.NewReader(fault.exact[1:])))
	}
	return nil
}

type stalledFileResponse struct {
	io.ReadCloser
	ctx    context.Context
	prefix int
}

func (r *stalledFileResponse) Read(p []byte) (int, error) {
	if r.prefix == 0 {
		<-r.ctx.Done()
		return 0, r.ctx.Err()
	}
	n, err := r.ReadCloser.Read(p[:min(len(p), r.prefix)])
	r.prefix -= n
	return n, err
}

type fixtureFileResult struct {
	status int
	body   map[string]any
	err    error
}

func callFixtureFile(ctx context.Context, api railsFixtureAPI, path, payload string) fixtureFileResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api.base+path, strings.NewReader(payload))
	if err != nil {
		return fixtureFileResult{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+api.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := api.client.Do(req)
	if err != nil {
		return fixtureFileResult{err: err}
	}
	defer resp.Body.Close()
	result := fixtureFileResult{status: resp.StatusCode}
	result.err = json.NewDecoder(resp.Body).Decode(&result.body)
	return result
}

func assertFixtureFileAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no file at %q, got %v", path, err)
	}
}
