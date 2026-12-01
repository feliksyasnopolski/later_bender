//go:build linux || darwin

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func startReconnectTestAgent(t *testing.T, handler http.HandlerFunc, failureWindow, httpTimeout time.Duration) <-chan error {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := &Identity{Ref: "RA-1", ServerURL: server.URL, PrivateKey: base64.StdEncoding.EncodeToString(key)}
	store := Store{Dir: t.TempDir()}
	client := &Client{Base: server.URL, HTTP: &http.Client{Timeout: httpTimeout}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- runAgent(ctx, client, store, identity, failureWindow)
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	return done
}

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

func TestAgentRestartsAfterSustainedAuthTimeouts(t *testing.T) {
	var attempts atomic.Int32
	done := startReconnectTestAgent(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/remote-agent/challenge":
			fmt.Fprint(w, `{"challenge_id":"challenge","nonce":"nonce","signed_bytes":"challenge"}`)
		case "/api/remote-agent/authenticate":
			attempts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}, 3*time.Second, 100*time.Millisecond)
	requireControlPlaneRestart(t, done)
	if got := attempts.Load(); got < 2 {
		t.Fatalf("authentication attempts = %d, want at least two", got)
	}
}

func TestAgentRestartsWithoutReady(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{v2Protocol}}
	var upgrades atomic.Int32
	done := startReconnectTestAgent(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/remote-agent/challenge":
			fmt.Fprint(w, `{"challenge_id":"challenge","nonce":"nonce","signed_bytes":"challenge"}`)
		case "/api/remote-agent/authenticate":
			fmt.Fprint(w, `{"session_token":"token"}`)
		case agentStreamPath:
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			upgrades.Add(1)
			// The socket stays open but never completes admission.
			_, _, _ = conn.ReadMessage()
		default:
			http.NotFound(w, r)
		}
	}, 2*time.Second, time.Second)
	requireControlPlaneRestart(t, done)
	if upgrades.Load() == 0 {
		t.Fatal("agent never reached the WebSocket ready exchange")
	}
}

func TestAgentReconnectsAndResetsFailureWindow(t *testing.T) {
	const window = 3 * time.Second
	upgrader := websocket.Upgrader{Subprotocols: []string{v2Protocol}}
	connected := make(chan chan struct{}, 2)
	var upgrades atomic.Int32
	done := startReconnectTestAgent(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/remote-agent/challenge":
			if upgrades.Load() >= 2 {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"challenge_id":"challenge","nonce":"nonce","signed_bytes":"challenge"}`)
		case "/api/remote-agent/authenticate":
			fmt.Fprint(w, `{"session_token":"token"}`)
		case agentStreamPath:
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			generation := upgrades.Add(1)
			ready := v2Frame{Type: "ready", Generation: int64(generation), JournalID: r.Header.Get("X-Remote-Agent-Journal-Id"), ServerTime: time.Now()}
			if err := conn.WriteJSON(ready); err != nil {
				t.Error(err)
				return
			}
			// A pong confirms the Agent is reading before we drop the socket.
			pong := make(chan struct{})
			conn.SetPongHandler(func(string) error { close(pong); return nil })
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
				t.Error(err)
				return
			}
			closed := make(chan struct{})
			go func() { defer close(closed); _, _, _ = conn.ReadMessage() }()
			select {
			case <-pong:
			case <-closed:
				return
			}
			drop := make(chan struct{})
			connected <- drop
			select {
			case <-drop:
			case <-closed:
			}
		default:
			http.NotFound(w, r)
		}
	}, window, time.Second)
	awaitConnection := func() chan struct{} {
		t.Helper()
		select {
		case drop := <-connected:
			return drop
		case err := <-done:
			t.Fatalf("agent exited before reconnecting: %v", err)
		case <-time.After(2 * window):
			t.Fatal("agent did not connect")
		}
		return nil
	}
	first := awaitConnection()
	// Drop while the initial failure window is still in effect.
	close(first)
	second := awaitConnection()
	// The healthy connection must outlive the previous establishment deadline.
	select {
	case err := <-done:
		t.Fatalf("agent exited while connected: %v", err)
	case <-time.After(window):
	}
	lostAt := time.Now()
	close(second)
	requireControlPlaneRestart(t, done)
	if elapsed := time.Since(lostAt); elapsed < window {
		t.Fatalf("agent restarted after only %s of the second outage; want at least %s", elapsed, window)
	}
}
