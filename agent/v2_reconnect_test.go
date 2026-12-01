//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func requireControlPlaneRestart(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, errControlPlaneRestart) {
			t.Fatalf("agent exit = %v, want control-plane restart", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("agent did not request a control-plane restart")
	}
}

func TestAgentReconnect(t *testing.T) {
	for _, test := range []struct {
		name     string
		attempts []string
	}{
		{"idle auth failure requests restart", []string{"ready", "auth failure"}},
		{"idle socket without ready requests restart", []string{"ready", "no ready"}},
		{"successful reconnect keeps running", []string{"ready", "ready"}},
		{"startup retries until ready", []string{"auth failure", "no ready", "auth failure", "ready"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var attempts atomic.Int32
			connected := make(chan chan struct{}, 1)
			upgrader := websocket.Upgrader{Subprotocols: []string{v2Protocol}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/remote-agent/challenge" {
					attempts.Add(1)
					fmt.Fprint(w, `{"challenge_id":"challenge","nonce":"nonce","signed_bytes":"challenge"}`)
					return
				}
				attempt := int(attempts.Load())
				if attempt < 1 || attempt > len(test.attempts) {
					t.Errorf("unexpected connection attempt %d", attempt)
					http.Error(w, "offline", http.StatusServiceUnavailable)
					return
				}
				outcome := test.attempts[attempt-1]
				switch r.URL.Path {
				case "/api/remote-agent/authenticate":
					if outcome == "auth failure" {
						http.Error(w, "offline", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `{"session_token":"token"}`)
				case agentStreamPath:
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if outcome == "no ready" {
						return
					}
					exchangeReconnectTestFrames(t, ctx, conn, attempt, r.Header.Get("X-Remote-Agent-Journal-Id"), connected)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			client := &Client{Base: server.URL, HTTP: &http.Client{Timeout: time.Second}}
			store := Store{Dir: t.TempDir()}
			identity := &Identity{Ref: "RA-1", ServerURL: server.URL, PrivateKey: base64.StdEncoding.EncodeToString(key)}
			done := make(chan error, 1)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				done <- runAgent(ctx, client, store, identity)
			}()
			t.Cleanup(func() { cancel(); <-stopped })
			last := len(test.attempts) - 1
			for i, outcome := range test.attempts {
				if outcome != "ready" {
					continue
				}
				select {
				case drop := <-connected:
					if i < last {
						close(drop)
					}
				case err := <-done:
					t.Fatalf("agent exited before ready on attempt %d: %v", i+1, err)
				case <-ctx.Done():
					t.Fatalf("waiting for ready on attempt %d: %v", i+1, ctx.Err())
				}
			}
			if test.attempts[last] == "ready" {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("agent did not stay running until canceled: %v", err)
				}
			} else {
				requireControlPlaneRestart(t, done)
			}
			if got := int(attempts.Load()); got != len(test.attempts) {
				t.Fatalf("connection attempts = %d, want %d", got, len(test.attempts))
			}
		})
	}
}

func exchangeReconnectTestFrames(t *testing.T, ctx context.Context, conn *websocket.Conn, generation int, journalID string, connected chan<- chan struct{}) {
	t.Helper()
	if err := conn.WriteJSON(map[string]any{"type": "ready", "generation": generation, "server_time": time.Now(), "journal_id": journalID}); err != nil {
		t.Error(err)
		return
	}
	// An operation result confirms the Agent is usable before we drop the socket.
	// Leave it unacknowledged to exercise the restart gate for completed work.
	if err := conn.WriteJSON(map[string]any{
		"type": "prepare_workspace", "generation": generation, "journal_id": journalID,
		"workspace": "WS-1", "placement_id": "550e8400-e29b-41d4-a716-446655440000",
		"operation_id": "WSOP-" + strings.Repeat("a", 32), "spec_hash": strings.Repeat("b", 64),
	}); err != nil {
		t.Error(err)
		return
	}
	var result map[string]any
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := conn.ReadJSON(&result); err != nil || result["status"] != "prepared" {
		t.Errorf("Workspace preparation = %v (%v)", result, err)
		return
	}
	drop := make(chan struct{})
	connected <- drop
	select {
	case <-drop:
	case <-ctx.Done():
	}
}
