package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkspaceFileUploadUsesScopedHTTPS(t *testing.T) {
	var requested atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested.Store(r.Header.Get("X-Remote-Operation-Id") == "WSOP-upload" &&
			r.Header.Get("X-Remote-File-Grant") == "grant" && r.Header.Get("Authorization") == "Bearer session")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := &Client{Base: server.URL, Session: "session", HTTP: server.Client()}
	op := Operation{Workspace: "WS-1", OperationID: "WSOP-upload", TransferGrant: "grant"}
	err := client.sendWorkspaceFile(context.Background(), op, "file-upload", strings.NewReader("abc"), 3,
		"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
	if err != nil {
		t.Fatal(err)
	}
	if !requested.Load() {
		t.Fatal("transfer authorization was not sent with the Agent session")
	}
}

func TestFileTransfersHaveNoTotalHTTPClientTimeout(t *testing.T) {
	client := &Client{HTTP: &http.Client{Timeout: 20 * time.Second}}
	transfer := client.fileTransferHTTP()
	if transfer.Timeout != 0 {
		t.Fatalf("file transfer timeout = %s, want no total timeout", transfer.Timeout)
	}
	if client.HTTP.Timeout != 20*time.Second {
		t.Fatal("file transfer timeout mutation leaked into ordinary API client")
	}
}
