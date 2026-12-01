package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

type updateTarget struct {
	DirectiveID string `json:"directive_id,omitempty"`
	ManifestURL string `json:"manifest_url,omitempty"`
}

var updateDirectiveID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// One bounded asynchronous staging attempt per running agent. The socket
// drives retries and observations; neither owns the download's lifetime.
type agentUpdater struct {
	ctx       context.Context
	store     Store
	keys      []ed25519.PublicKey
	http      *http.Client
	installed updateVersion
	version   string
	mu        sync.Mutex
	target    updateTarget
	stage     string
	retryAt   time.Time
}

func newAgentUpdater(ctx context.Context, store Store) *agentUpdater {
	keys, keyErr := updateKeys(UpdatePublicKeys)
	version, versionErr := parseUpdateVersion(Version)
	if keyErr != nil || versionErr != nil {
		return nil
	}
	return &agentUpdater{ctx: ctx, store: store, keys: keys, installed: version, version: Version,
		http: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: updateRedirect}}
}

func (u *agentUpdater) advertise(headers http.Header) {
	if u != nil {
		headers.Set("X-Remote-Agent-Update-Version", u.version)
	}
}

func (u *agentUpdater) observe(target updateTarget, generation int64, work func() string) map[string]any {
	if u == nil || generation <= 0 || !updateDirectiveID.MatchString(target.DirectiveID) || len(target.ManifestURL) > 512 {
		return nil
	}
	source, err := url.Parse(target.ManifestURL)
	if err != nil || !validUpdateURL(source) || source.RawQuery != "" || source.ForceQuery || path.Base(source.Path) != "manifest.json" {
		return nil
	}
	tag := path.Base(path.Dir(source.Path))
	version, err := parseUpdateVersion(tag)
	if err != nil {
		return nil
	}
	stage := u.stageFor(target, tag, version)
	return map[string]any{"type": "update_status", "directive_id": target.DirectiveID, "generation": generation, "stage": stage, "work": work()}
}

func (u *agentUpdater) stageFor(target updateTarget, tag string, version updateVersion) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !version.newerThan(u.installed) {
		return "installed"
	}
	if u.stage == "staging" || (u.target == target && (u.stage == "staged" || time.Now().Before(u.retryAt))) {
		return u.stage
	}
	u.target, u.stage = target, "staging"
	go func() {
		stage := "staged"
		ctx, cancel := context.WithTimeout(u.ctx, 5*time.Minute)
		defer cancel()
		if !u.alreadyStaged(tag) {
			if _, err := stageUpdate(ctx, u.http, u.store.Dir, u.version, target.ManifestURL, u.keys); err != nil {
				stage = "failed"
			}
		}
		u.mu.Lock()
		u.stage = stage
		u.retryAt = time.Now().Add(time.Minute)
		u.mu.Unlock()
	}()
	return u.stage
}

// A restart or overlapping manual staging may leave an already published
// release. Reverify its bytes before calling it staged; no network is needed.
func (u *agentUpdater) alreadyStaged(tag string) bool {
	dir := filepath.Join(u.store.Dir, "updates", tag)
	raw, err := readStagedMetadata(dir, "manifest.json", maxUpdateManifestSize)
	if err != nil || len(raw) > maxUpdateManifestSize {
		return false
	}
	sig, err := readStagedMetadata(dir, "manifest.json.sig", ed25519.SignatureSize)
	if err != nil {
		return false
	}
	manifest, err := verifyUpdateManifest(raw, sig, u.keys)
	if err != nil || manifest.Version != tag {
		return false
	}
	asset, digest, err := manifest.platformAsset()
	if err != nil {
		return false
	}
	file, err := os.Open(filepath.Join(dir, asset.Name))
	if err != nil {
		return false
	}
	defer file.Close()
	return verifyUpdateAsset(io.Discard, file, asset, digest) == nil
}

func readStagedMetadata(dir, name string, limit int64) ([]byte, error) {
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit+1))
}

// A legacy start intent without its original waiter may hide an orphan.
// Do not infer death from a bare saved PID or from the socket becoming idle.
func uncertainLegacyWork(store Store) bool {
	entries, err := os.ReadDir(filepath.Join(store.Dir, "executions"))
	if err != nil {
		return !os.IsNotExist(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(store.executionDir(entry.Name()), "metadata.json"))
		var saved LocalExecution
		if err != nil || json.Unmarshal(raw, &saved) != nil || saved.State == "starting" || saved.State == "running" || saved.State == "lost" || saved.State == "" {
			return true
		}
	}
	return false
}
