//go:build rails_integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRailsFleetUpdate(t *testing.T) {
	root := railsFixtureDir(t)
	binary := filepath.Join(root, "agent")
	key, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runFixtureCommand(t, exec.Command("go", "build", "-ldflags", "-X main.Version=v1.0.0 -X main.UpdatePublicKeys="+base64.StdEncoding.EncodeToString(key), "-o", binary, "."))
	for _, protocol := range []string{"v1", "v2"} {
		t.Run(protocol, func(t *testing.T) { testRailsFleetUpdate(t, protocol, binary, signer) })
	}
}

func testRailsFleetUpdate(t *testing.T, protocol, binary string, signer ed25519.PrivateKey) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	root := railsFixtureDir(t)
	fixture := newRailsWSSFixture(t, ctx, root)
	transport, _ := fixture.startPuma(t, ctx, "rails")
	fault := &fleetUpdateFault{}
	proxy := httptest.NewTLSServer(fault.proxy(transport))
	t.Cleanup(proxy.Close)
	state := filepath.Join(root, "state")
	api := railsFixtureAPI{base: proxy.URL, token: fixture.tokens.APIToken, client: proxy.Client()}

	asset := []byte("candidate bytes, never executed")
	digest := sha256.Sum256(asset)
	downloadStarted, finishDownload := make(chan struct{}, 1), make(chan struct{})
	var downloads atomic.Int32
	release := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("release download included authorization")
		}
		name := updateAssetName()
		manifest, _ := json.Marshal(updateManifest{Version: "v1.1.0", Commit: strings.Repeat("a", 40), Assets: []updateAsset{{
			Name: name, URL: "https://" + r.Host + "/v1.1.0/" + name, Size: int64(len(asset)), SHA256: hex.EncodeToString(digest[:]),
		}}})
		switch filepath.Base(r.URL.Path) {
		case "manifest.json":
			_, _ = w.Write(manifest)
		case "manifest.json.sig":
			_, _ = w.Write(ed25519.Sign(signer, manifest))
		case name:
			downloads.Add(1)
			select {
			case downloadStarted <- struct{}{}:
			default:
			}
			select {
			case <-finishDownload:
				_, _ = w.Write(asset)
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(release.Close)
	ca := filepath.Join(root, "ca.pem")
	certificates := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: release.Certificate().Raw}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})...)
	if err := os.WriteFile(ca, certificates, 0600); err != nil {
		t.Fatal(err)
	}
	agentCommand := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, append(args, "-server", proxy.URL, "-state", state)...)
		cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+ca)
		return cmd
	}
	runFixtureCommand(t, agentCommand("enroll", "-token", fixture.tokens.EnrollmentToken))
	if protocol == "v2" {
		fixtureEval(t, fixture, `RemoteAgentV2.enable!(RemoteAgent.first!); puts "{}"`)
	}
	wsPath := "/api/remote-agent/stream"
	if protocol == "v2" {
		wsPath = v2Path
	}
	unauth := websocket.Dialer{TLSClientConfig: proxy.Client().Transport.(*http.Transport).TLSClientConfig, Subprotocols: []string{v2Protocol}}
	bad, response, err := unauth.DialContext(ctx, "wss"+strings.TrimPrefix(proxy.URL, "https")+wsPath, nil)
	if bad != nil {
		bad.Close()
	}
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upgrade: response=%v err=%v", response, err)
	}
	first := agentCommand("run", "-protocol", protocol)
	_, exited := startControlledFixtureProcess(t, root, "agent", first)
	fixtureWait(t, ctx, "authenticated WSS ready", fault.ready.Load)

	command := `while [ ! -f release ]; do sleep 0.05; done; printf workload-ok`
	var workspace, workDir, ref string
	if protocol == "v1" {
		workspace = stringValue(api.request(t, "POST", "/api/workspaces", `{"target":"RA-1","executor":"native"}`)["ref"])
		w, err := (Store{Dir: state}).loadWorkspace(workspace)
		if err != nil {
			t.Fatal(err)
		}
		workDir = filepath.Join(w.Root, "root")
		ref = stringValue(api.request(t, "POST", "/api/workspaces/"+workspace+"/executions", fmt.Sprintf(`{"command":%q,"timeout_seconds":45}`, command))["ref"])
	} else {
		data := fixtureEval(t, fixture, fmt.Sprintf(`
placement = RemoteAgentV2.provision!(RemoteAgent.first!)
execution = RemoteAgentV2.submit!(placement, command: %q, timeout_seconds: 45)
puts JSON.generate(ref: execution.ref, placement: placement.reporting_key)
`, command))
		workDir, ref = filepath.Join(state, "v2", "workspaces", stringValue(data["placement"])), stringValue(data["ref"])
	}
	fixtureWait(t, ctx, "Rails acknowledged the active child", fault.started.Load)
	fixtureEval(t, fixture, fmt.Sprintf(`RemoteAgentReleaseTarget.publish!(%q); puts "{}"`, release.URL+"/v1.1.0/manifest.json"))
	receiveFixtureEvent(t, ctx, downloadStarted)
	observation := func() map[string]any {
		return fixtureEval(t, fixture, `agent = RemoteAgent.first!; puts JSON.generate(fence: agent.update_fence, generation: agent.session_generation, observation: agent.update_observation)`)
	}
	fixtureWait(t, ctx, "fenced, staging, active", func() bool {
		value := observation()
		status := mapValue(value["observation"])
		return value["fence"] != nil && status["stage"] == "staging" && status["work"] == "active"
	})
	if protocol == "v1" {
		api.request(t, "POST", "/api/workspaces/"+workspace+"/executions", `{"command":"touch forbidden","timeout_seconds":5}`)
	} else {
		fixtureEval(t, fixture, `RemoteAgentV2.submit!(RemoteWorkspacePlacement.first!, command: "touch forbidden"); puts "{}"`)
	}
	if err := os.WriteFile(filepath.Join(workDir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	close(finishDownload)
	fixtureWait(t, ctx, "terminal Rails result and output while fenced", func() bool {
		if protocol == "v1" {
			value := api.request(t, "GET", "/api/workspace-executions/"+ref, "")
			return value["state"] == "exited" && mapValue(value["stdout"])["data"] == "workload-ok"
		}
		value := fixtureEval(t, fixture, fmt.Sprintf(`e = WorkspaceExecution.find_by!(ref: %q); puts JSON.generate(state: e.state, stdout: e.stdout_data)`, ref))
		return value["state"] == "exited" && value["stdout"] == "workload-ok"
	})
	fixtureWait(t, ctx, "lost idle report replayed on next generation", func() bool {
		value := observation()
		status := mapValue(value["observation"])
		return fault.dropped.Load() && value["generation"] == status["generation"] && intValue(value["generation"]) > 1 && status["stage"] == "staged" && status["work"] == "idle"
	})
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	receiveFixtureEvent(t, ctx, exited)
	startFixtureProcess(t, root, "agent-restarted", agentCommand("run", "-protocol", protocol))
	fixtureWait(t, ctx, "restarted agent verified staged bytes and reported on a still-fenced generation", func() bool {
		value := observation()
		status := mapValue(value["observation"])
		return value["fence"] != nil && value["generation"] == status["generation"] && intValue(value["generation"]) > 2 && status["stage"] == "staged"
	})
	got, err := os.ReadFile(filepath.Join(state, "updates", "v1.1.0", updateAssetName()))
	if err != nil || !bytes.Equal(got, asset) || downloads.Load() != 1 || fault.newCommands.Load() != 0 {
		t.Fatalf("staging/error=%v downloads=%d unexpected commands=%d", err, downloads.Load(), fault.newCommands.Load())
	}
}

type fleetUpdateFault struct {
	ready, started, target, dropped atomic.Bool
	newCommands                     atomic.Int32
}

func (f *fleetUpdateFault) proxy(transport *http.Transport) http.Handler {
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "localhost"})
	forward.Transport = transport
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != v2Path && r.URL.Path != "/api/remote-agent/stream" {
			forward.ServeHTTP(w, r)
			return
		}
		protocols := websocket.Subprotocols(r)
		headers := http.Header{}
		for _, key := range []string{"Authorization", "X-Remote-Agent-Journal-Id", "X-Remote-Agent-Update-Version"} {
			if value := r.Header.Get(key); value != "" {
				headers.Set(key, value)
			}
		}
		dialer := websocket.Dialer{NetDialContext: transport.DialContext, HandshakeTimeout: 5 * time.Second, Subprotocols: protocols}
		upstream, response, err := dialer.DialContext(r.Context(), "ws://localhost"+r.URL.Path, headers)
		if err != nil {
			status := http.StatusBadGateway
			if response != nil {
				status = response.StatusCode
			}
			http.Error(w, "fixture upstream refused upgrade", status)
			return
		}
		defer upstream.Close()
		upgrader := websocket.Upgrader{Subprotocols: []string{upstream.Subprotocol()}}
		client, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer client.Close()
		go func() {
			defer upstream.Close()
			for {
				kind, body, err := client.ReadMessage()
				if err != nil {
					return
				}
				var msg map[string]any
				_ = json.Unmarshal(body, &msg)
				if msg["type"] == "update_status" && msg["work"] == "idle" && msg["stage"] == "staged" && f.dropped.CompareAndSwap(false, true) {
					return
				}
				if upstream.WriteMessage(kind, body) != nil {
					return
				}
			}
		}()
		for {
			kind, body, err := upstream.ReadMessage()
			if err != nil || client.WriteMessage(kind, body) != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(body, &msg)
			switch msg["type"] {
			case "ready":
				f.ready.Store(true)
			case "ack":
				if msg["state"] == "running" {
					f.started.Store(true)
				}
			case "report_ack":
				if msg["revision"] == float64(1) {
					f.started.Store(true)
				}
			case "update_target":
				f.target.Store(true)
			case "command", "operation":
				if f.target.Load() && mapValue(msg["operation"])["type"] != "poll_execution" {
					f.newCommands.Add(1)
				}
			}
		}
	})
}
