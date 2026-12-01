package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdateManifestRequiresEmbeddedSigningKey(t *testing.T) {
	previous, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	current, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.StdEncoding.EncodeToString
	keys, err := updateKeys(encode(previous) + "," + encode(current))
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte(fmt.Sprintf(`{"version":"v1.1.0","commit":%q,"assets":[]}`, strings.Repeat("a", 40)))
	signature := ed25519.Sign(private, manifest)
	if _, err := verifyUpdateManifest(manifest, signature, keys); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyUpdateManifest(manifest, signature, keys[:1]); err == nil {
		t.Fatal("signature from an unknown key was accepted")
	}
	signature[0] ^= 1
	if _, err := verifyUpdateManifest(manifest, signature, keys); err == nil {
		t.Fatal("tampered signature was accepted")
	}
	if _, err := verifyUpdateManifest(manifest, nil, keys); err == nil {
		t.Fatal("unsigned manifest was accepted")
	}
	if _, err := updateKeys(""); err == nil {
		t.Fatal("missing embedded key was accepted")
	}
}

func updateFixture(t *testing.T, tag string, assetBytes []byte, change func(*updateManifest), tamper bool, sendAsset http.HandlerFunc) (string, *http.Client, []ed25519.PublicKey, *atomic.Int32) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	assetHits := new(atomic.Int32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := updateAssetName()
		digest := sha256.Sum256(assetBytes)
		manifest := updateManifest{Version: tag, Commit: strings.Repeat("a", 40), Assets: []updateAsset{{
			Name: name, URL: "https://" + r.Host + "/" + tag + "/" + name,
			Size: int64(len(assetBytes)), SHA256: hex.EncodeToString(digest[:]),
		}}}
		if change != nil {
			change(&manifest)
		}
		raw, err := json.Marshal(manifest)
		if err != nil {
			t.Error(err)
			http.Error(w, "fixture manifest", http.StatusInternalServerError)
			return
		}
		switch filepath.Base(r.URL.Path) {
		case "manifest.json":
			w.Write(raw)
			if tamper {
				w.Write([]byte("\n")) // Same JSON, different signed bytes.
			}
		case "manifest.json.sig":
			w.Write(ed25519.Sign(private, raw))
		case name:
			assetHits.Add(1)
			sendAsset(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.CheckRedirect = updateRedirect
	return server.URL + "/" + tag + "/manifest.json", client, []ed25519.PublicKey{public}, assetHits
}

func TestStageUpdateRejectsInvalidRelease(t *testing.T) {
	asset := []byte("correct asset")
	for _, test := range []struct {
		name, tag, body, want string
		change                func(*updateManifest)
		tamper, downloads     bool
	}{
		{name: "tampered manifest", tag: "v1.1.0", tamper: true, want: "signature did not verify"},
		{name: "older release", tag: "v0.9.9", want: "not newer"},
		{name: "same release", tag: "v1.0.0", want: "not newer"},
		{name: "wrong tag", tag: "v1.1.0", change: func(m *updateManifest) { m.Version = "v1.2.0" }, want: "does not match"},
		{name: "wrong platform", tag: "v1.1.0", change: func(m *updateManifest) { m.Assets[0].Name = "wrong" }, want: "no asset"},
		{name: "duplicate asset", tag: "v1.1.0", change: func(m *updateManifest) { m.Assets = append(m.Assets, m.Assets[0]) }, want: "duplicate"},
		{name: "wrong digest", tag: "v1.1.0", body: "wrong content", want: "SHA-256 mismatch", downloads: true},
		{name: "wrong size", tag: "v1.1.0", body: "shorter", want: "size mismatch", downloads: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := t.TempDir()
			source, client, keys, requests := updateFixture(t, test.tag, asset, test.change, test.tamper, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, test.body)
			})
			_, err := stageUpdate(context.Background(), client, state, "v1.0.0", source, keys)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
			if got := requests.Load() > 0; got != test.downloads {
				t.Fatalf("asset request = %t, want %t", got, test.downloads)
			}
			for _, name := range []string{test.tag, ".incoming"} {
				if _, err := os.Stat(filepath.Join(state, "updates", name)); !os.IsNotExist(err) {
					t.Fatalf("failed stage left %s: %v", name, err)
				}
			}
		})
	}
}

func TestFleetUpdateReportsFailureForTamperedManifest(t *testing.T) {
	state := t.TempDir()
	source, client, keys, requests := updateFixture(t, "v1.1.0", []byte("candidate"), nil, true, func(http.ResponseWriter, *http.Request) {})
	installed, err := parseUpdateVersion("v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updater := agentUpdater{ctx: ctx, store: Store{Dir: state}, keys: keys, http: client, version: "v1.0.0", installed: installed}
	target := updateTarget{"6f189ddd-03db-45f1-b13d-2b46d6529a61", source}
	for {
		var status map[string]any
		if err := updater.handleTarget(target, 1, func() string { return "active" }, func(message map[string]any) error {
			status = message
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if status["stage"] == "failed" {
			if status["work"] != "active" || len(status) != 5 || requests.Load() != 0 {
				t.Fatalf("unexpected failure status or request count: %v, %d", status, requests.Load())
			}
			return
		}
		if err := waitBackoff(ctx, 10*time.Millisecond); err != nil {
			t.Fatal("no failure status for invalid signature")
		}
	}
}

func TestLegacyUpdateDoesNotAssumeSavedStartIsIdle(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	dir := store.executionDir("previous-execution")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), LocalExecution{State: "starting"}, 0600); err != nil {
		t.Fatal(err)
	}
	if !uncertainLegacyWork(store) {
		t.Fatal("an unresolved spawn intent was treated as settled after restart")
	}
	if err := atomicJSON(filepath.Join(dir, "metadata.json"), LocalExecution{State: "lost"}, 0600); err != nil {
		t.Fatal(err)
	}
	if uncertainLegacyWork(store) {
		t.Fatal("a terminal tracked execution blocked activation")
	}
}

func TestActivationReverifiesStagedBytesBeforeReplacing(t *testing.T) {
	state := t.TempDir()
	asset := []byte("candidate executable")
	source, client, keys, _ := updateFixture(t, "v1.1.0", asset, nil, false, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(asset)
	})
	stage, err := stageUpdate(context.Background(), client, state, "v1.0.0", source, keys)
	if err != nil {
		t.Fatal(err)
	}
	updater := agentUpdater{store: Store{Dir: state}, keys: keys}
	installed := filepath.Join(t.TempDir(), updateAssetName())
	old := []byte("installed executable")
	if err := os.WriteFile(installed, old, 0700); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(stage, updateAssetName())
	tampered := bytes.Repeat([]byte("x"), len(asset))
	if err := os.WriteFile(candidate, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if err := updater.activate("v1.1.0", installed); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("activation did not reject changed staged bytes: %v", err)
	}
	assertUpdateFile(t, installed, old)
	if _, err := os.Stat(previousAgentBinary(installed)); !os.IsNotExist(err) {
		t.Fatalf("activation touched the backup before verification: %v", err)
	}
	if err := os.WriteFile(candidate, asset, 0600); err != nil {
		t.Fatal(err)
	}
	if err := updater.activate("v1.1.0", installed); err != nil {
		t.Fatal(err)
	}
	assertUpdateFile(t, installed, asset)
	assertUpdateFile(t, previousAgentBinary(installed), old)
	assertUpdateFile(t, candidate, asset)
}

func TestFailedReplacementLeavesPriorBinaryAtInstallPath(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, updateAssetName())
	old := []byte("installed executable")
	if err := os.WriteFile(installed, old, 0700); err != nil {
		t.Fatal(err)
	}
	if err := replaceAgentBinary(filepath.Join(dir, "missing-candidate"), installed, previousAgentBinary(installed)); err == nil {
		t.Fatal("replacement succeeded with no candidate")
	}
	assertUpdateFile(t, installed, old)
}

func assertUpdateFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s: bytes differ or could not read file: %v", path, err)
	}
}

func TestStageUpdateRecoversAndPreservesState(t *testing.T) {
	state := t.TempDir()
	existing := []string{"identity.json", "workspaces/WS-1/metadata.json", "executions/EX-1/status.json", "v2/journal/example.json"}
	for _, name := range existing {
		path := filepath.Join(state, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	incoming := filepath.Join(state, "updates", ".incoming")
	if err := os.MkdirAll(incoming, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(incoming, "left-by-crashed-process"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	asset := []byte("synthetic executable bytes")
	var attempts atomic.Int32
	source, client, keys, _ := updateFixture(t, "v1.10.0", asset, nil, false, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(asset)))
		if attempts.Add(1) == 1 {
			w.Write(asset[:3]) // Connection ends before the advertised body is complete.
			return
		}
		w.Write(asset)
	})
	stage := func() (string, error) {
		return stageUpdate(context.Background(), client, state, "v1.9.1", source, keys)
	}
	if _, err := stage(); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("expected interrupted transfer, got %v", err)
	}
	if _, err := os.Stat(incoming); !os.IsNotExist(err) {
		t.Fatalf("partial download was not removed: %v", err)
	}
	staged, err := stage()
	if err != nil {
		t.Fatal(err)
	}
	if staged != filepath.Join(state, "updates", "v1.10.0") {
		t.Fatalf("unexpected stage destination %s", staged)
	}
	got, err := os.ReadFile(filepath.Join(staged, updateAssetName()))
	if err != nil || !bytes.Equal(got, asset) {
		t.Fatalf("staged binary = %q, %v", got, err)
	}
	manifest, err := os.ReadFile(filepath.Join(staged, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := os.ReadFile(filepath.Join(staged, "manifest.json.sig"))
	if err != nil || !ed25519.Verify(keys[0], manifest, signature) {
		t.Fatalf("staged signature failed re-verification: %v", err)
	}
	if _, err := stage(); err == nil || !strings.Contains(err.Error(), "not newer") {
		t.Fatalf("expected replay rejection, got %v", err)
	}
	older, olderClient, olderKeys, olderHits := updateFixture(t, "v1.9.2", asset, nil, false, func(w http.ResponseWriter, _ *http.Request) { w.Write(asset) })
	if _, err := stageUpdate(context.Background(), olderClient, state, "v1.9.1", older, olderKeys); err == nil || !strings.Contains(err.Error(), "not newer") || olderHits.Load() != 0 {
		t.Fatalf("expected older-than-staged rejection before asset download, got %v", err)
	}
	for _, name := range existing {
		got, err := os.ReadFile(filepath.Join(state, name))
		if err != nil || string(got) != name {
			t.Fatalf("existing state %s changed: %q, %v", name, got, err)
		}
	}
}

func TestStageUpdateExclusiveLock(t *testing.T) {
	state := t.TempDir()
	asset := []byte("valid asset")
	entered, release := make(chan struct{}), make(chan struct{}, 1)
	var requests atomic.Int32
	source, client, keys, _ := updateFixture(t, "v2.0.0", asset, nil, false, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(entered)
			<-release
		}
		w.Write(asset)
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stage := func() (string, error) {
		return stageUpdate(ctx, client, state, "v1.0.0", source, keys)
	}
	result := make(chan error, 1)
	go func() {
		_, err := stage()
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("first stage failed before download: %v", err)
	}
	_, err := stage()
	if err == nil || !strings.Contains(err.Error(), "staging lock") {
		t.Fatalf("expected second stage to fail on lock, got %v", err)
	}
	// Let the first response finish while still checking its stage result.
	release <- struct{}{}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
