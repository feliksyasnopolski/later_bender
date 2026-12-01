package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type updateTarget struct {
	DirectiveID string `json:"directive_id,omitempty"`
	ManifestURL string `json:"manifest_url,omitempty"`
}

var updateDirectiveID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var errUpdateActivated = errors.New("update activated; restart under the service supervisor")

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

func (u *agentUpdater) handleTarget(target updateTarget, generation int64, work func() string, send func(map[string]any) error) error {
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
	state := work()
	if err := send(map[string]any{"type": "update_status", "directive_id": target.DirectiveID, "generation": generation, "stage": stage, "work": state}); err != nil {
		return err
	}
	if stage != "staged" || state != "idle" {
		return nil
	}
	// Consume the target in the same socket loop that admits operations. Rails
	// committed its fence before this frame; local workers have now drained.
	executable, err := os.Executable()
	if err == nil {
		err = u.activate(tag, executable)
	}
	if err != nil {
		log.Printf("remote_agent_update event=activation_failed version=%s error=%v", tag, err)
		u.mu.Lock()
		u.stage, u.retryAt = "failed", time.Now().Add(time.Minute)
		u.mu.Unlock()
		return nil
	}
	return errUpdateActivated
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
		if u.copyVerifiedStage(tag, io.Discard) != nil {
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

// Reverify on restart and verify the actual bytes copied for activation.
func (u *agentUpdater) copyVerifiedStage(tag string, dst io.Writer) error {
	dir := filepath.Join(u.store.Dir, "updates", tag)
	raw, err := readStagedMetadata(dir, "manifest.json", maxUpdateManifestSize)
	if err != nil {
		return err
	}
	if len(raw) > maxUpdateManifestSize {
		return errors.New("staged manifest exceeds size limit")
	}
	sig, err := readStagedMetadata(dir, "manifest.json.sig", ed25519.SignatureSize)
	if err != nil {
		return err
	}
	manifest, err := verifyUpdateManifest(raw, sig, u.keys)
	if err != nil {
		return err
	}
	if manifest.Version != tag {
		return errors.New("staged manifest does not match target version")
	}
	asset, digest, err := manifest.platformAsset()
	if err != nil {
		return err
	}
	file, err := os.Open(filepath.Join(dir, asset.Name))
	if err != nil {
		return err
	}
	defer file.Close()
	return verifyUpdateAsset(dst, file, asset, digest)
}

func (u *agentUpdater) activate(tag, executable string) error {
	installed, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	info, err := os.Stat(installed)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("installed agent is not a regular file")
	}
	// Copy to the installation filesystem. The executable path is untouched
	// until the entire copy is verified, synced and closed.
	file, err := os.CreateTemp(filepath.Dir(installed), ".later-bender-agent-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = u.copyVerifiedStage(tag, file)
	if err == nil {
		err = file.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return replaceAgentBinary(file.Name(), installed, previousAgentBinary(installed))
}

func previousAgentBinary(installed string) string {
	ext := filepath.Ext(installed)
	if strings.EqualFold(ext, ".exe") {
		return installed[:len(installed)-len(ext)] + ".previous" + ext
	}
	return installed + ".previous"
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
		if err != nil || json.Unmarshal(raw, &saved) != nil {
			return true
		}
		switch saved.State {
		case "exited", "timed_out", "cancelled", "lost":
		default:
			return true
		}
	}
	return false
}
