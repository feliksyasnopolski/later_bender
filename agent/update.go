package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Set at build time to comma-separated base64 raw Ed25519 public keys. An
// unprovisioned binary can run or enroll, but cannot stage an update.
var UpdatePublicKeys string

const (
	maxUpdateManifestSize = 64 << 10
	maxUpdateAssetSize    = 128 << 20
)

var (
	updateTagPattern    = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	updateCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type updateVersion [3]uint64

func parseUpdateVersion(tag string) (updateVersion, error) {
	var version updateVersion
	parts := updateTagPattern.FindStringSubmatch(tag)
	if parts == nil {
		return version, fmt.Errorf("invalid stable release tag %q", tag)
	}
	for i, part := range parts[1:] {
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return version, fmt.Errorf("invalid stable release tag %q", tag)
		}
		version[i] = value
	}
	return version, nil
}

func (v updateVersion) newerThan(other updateVersion) bool {
	for i, part := range v {
		if part != other[i] {
			return part > other[i]
		}
	}
	return false
}

type updateManifest struct {
	Version string        `json:"version"`
	Commit  string        `json:"commit"`
	Assets  []updateAsset `json:"assets"`
}

type signedUpdateManifest struct {
	updateManifest
	version        updateVersion
	raw, signature []byte
}

type updateAsset struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func updateKeys(encoded string) ([]ed25519.PublicKey, error) {
	if encoded == "" {
		return nil, errors.New("no embedded update verification keys")
	}
	var keys []ed25519.PublicKey
	for _, value := range strings.Split(encoded, ",") {
		key, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, errors.New("invalid embedded update verification key")
		}
		keys = append(keys, ed25519.PublicKey(key))
	}
	return keys, nil
}

func verifyUpdateManifest(raw, signature []byte, keys []ed25519.PublicKey) (updateManifest, error) {
	for _, key := range keys {
		if ed25519.Verify(key, raw, signature) {
			var manifest updateManifest
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return manifest, fmt.Errorf("decode signed manifest: %w", err)
			}
			if !updateCommitPattern.MatchString(manifest.Commit) {
				return manifest, errors.New("invalid commit in signed manifest")
			}
			return manifest, nil
		}
	}
	return updateManifest{}, errors.New("update manifest signature did not verify")
}

func updateAssetName() string {
	name := "later-bender-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func (m updateManifest) platformAsset() (updateAsset, []byte, error) {
	var asset updateAsset
	for _, candidate := range m.Assets {
		if candidate.Name == updateAssetName() {
			if asset.Name != "" {
				return asset, nil, errors.New("duplicate platform asset in signed manifest")
			}
			asset = candidate
		}
	}
	if asset.Name == "" {
		return asset, nil, errors.New("signed manifest has no asset for this platform")
	}
	source, err := url.Parse(asset.URL)
	if err != nil || !validUpdateURL(source) || path.Base(source.Path) != asset.Name || path.Base(path.Dir(source.Path)) != m.Version {
		return asset, nil, errors.New("invalid versioned platform asset URL in signed manifest")
	}
	digest, err := hex.DecodeString(asset.SHA256)
	if err != nil || len(digest) != sha256.Size || asset.Size <= 0 || asset.Size > maxUpdateAssetSize {
		return asset, nil, errors.New("invalid platform asset size or digest in signed manifest")
	}
	return asset, digest, nil
}

func validUpdateURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func updateRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || !validUpdateURL(req.URL) {
		return errors.New("invalid HTTPS release redirect")
	}
	return nil
}

func getUpdate(ctx context.Context, client *http.Client, source string, limit int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil || !validUpdateURL(req.URL) {
		return nil, errors.New("update downloads require HTTPS URLs without credentials")
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK || response.ContentLength > limit {
		response.Body.Close()
		return nil, fmt.Errorf("update response rejected (HTTP %d, length %d)", response.StatusCode, response.ContentLength)
	}
	return response.Body, nil
}

func readUpdate(ctx context.Context, client *http.Client, source string, limit int64) ([]byte, error) {
	body, err := getUpdate(ctx, client, source, limit)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("update metadata exceeds size limit")
	}
	return data, err
}

func stageUpdateCommand(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("stage-update", flag.ContinueOnError)
	state := flags.String("state", defaultState(), "enrolled Agent state directory")
	source := flags.String("manifest", "", "versioned HTTPS manifest.json URL")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *source == "" {
		return errors.New("stage-update requires -manifest and no positional arguments")
	}
	keys, err := updateKeys(UpdatePublicKeys)
	if err != nil {
		return err
	}
	if _, err := (Store{Dir: *state}).load(); err != nil {
		return fmt.Errorf("load enrolled agent state: %w", err)
	}
	client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: updateRedirect}
	path, err := stageUpdate(ctx, client, *state, Version, *source, keys)
	if err != nil {
		return err
	}
	fmt.Printf("Verified update staged at %s\n", path)
	return nil
}

func downloadUpdateManifest(ctx context.Context, client *http.Client, source string, keys []ed25519.PublicKey) (signedUpdateManifest, error) {
	manifestURL, err := url.Parse(source)
	if err != nil || !validUpdateURL(manifestURL) || !strings.HasSuffix(manifestURL.Path, "/manifest.json") {
		return signedUpdateManifest{}, errors.New("expected a versioned HTTPS manifest.json URL")
	}
	tag := path.Base(path.Dir(manifestURL.Path))
	version, err := parseUpdateVersion(tag)
	if err != nil {
		return signedUpdateManifest{}, err
	}
	signatureURL := *manifestURL
	signatureURL.Path += ".sig"
	raw, err := readUpdate(ctx, client, source, maxUpdateManifestSize)
	if err != nil {
		return signedUpdateManifest{}, fmt.Errorf("download manifest: %w", err)
	}
	signature, err := readUpdate(ctx, client, signatureURL.String(), ed25519.SignatureSize)
	if err != nil {
		return signedUpdateManifest{}, fmt.Errorf("download manifest signature: %w", err)
	}
	manifest, err := verifyUpdateManifest(raw, signature, keys)
	if err != nil {
		return signedUpdateManifest{}, err
	}
	if manifest.Version != tag {
		return signedUpdateManifest{}, errors.New("signed manifest tag does not match requested release")
	}
	return signedUpdateManifest{updateManifest: manifest, version: version, raw: raw, signature: signature}, nil
}

func stageUpdate(ctx context.Context, client *http.Client, state, installed, source string, keys []ed25519.PublicKey) (string, error) {
	floor, err := parseUpdateVersion(installed)
	if err != nil {
		return "", fmt.Errorf("stage updates from a stable release build: %w", err)
	}
	manifest, err := downloadUpdateManifest(ctx, client, source, keys)
	if err != nil {
		return "", err
	}
	asset, digest, err := manifest.platformAsset()
	if err != nil {
		return "", err
	}
	root := filepath.Join(state, "updates")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(root, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := lockUpdate(lock); err != nil {
		return "", fmt.Errorf("acquire update staging lock: %w", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Name() == "lock" || entry.Name() == ".incoming" {
			continue
		}
		staged, err := parseUpdateVersion(entry.Name())
		if err != nil || !entry.IsDir() {
			return "", fmt.Errorf("invalid entry in update staging directory: %q", entry.Name())
		}
		if staged.newerThan(floor) {
			floor = staged
		}
	}
	if !manifest.version.newerThan(floor) {
		return "", fmt.Errorf("update %s is not newer than the installed and staged releases", manifest.Version)
	}

	incoming := filepath.Join(root, ".incoming")
	// An interrupted process can only leave partial bytes here. The OS released
	// its lock; discard the partial and start the download again.
	if err := os.RemoveAll(incoming); err != nil {
		return "", err
	}
	if err := os.Mkdir(incoming, 0700); err != nil {
		return "", err
	}
	defer os.RemoveAll(incoming)
	if err := writeUpdateAsset(ctx, client, filepath.Join(incoming, asset.Name), asset, digest); err != nil {
		return "", err
	}
	for name, data := range map[string][]byte{"manifest.json": manifest.raw, "manifest.json.sig": manifest.signature} {
		if err := writeUpdateFile(filepath.Join(incoming, name), func(file *os.File) error {
			_, err := file.Write(data)
			return err
		}); err != nil {
			return "", err
		}
	}
	final := filepath.Join(root, manifest.Version)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := publishStagedUpdate(incoming, final); err != nil {
		return "", err
	}
	return final, nil
}

func writeUpdateAsset(ctx context.Context, client *http.Client, path string, asset updateAsset, digest []byte) error {
	body, err := getUpdate(ctx, client, asset.URL, asset.Size)
	if err != nil {
		return fmt.Errorf("download update asset: %w", err)
	}
	defer body.Close()
	return writeUpdateFile(path, func(file *os.File) error {
		return verifyUpdateAsset(file, body, asset, digest)
	})
}

func verifyUpdateAsset(dst io.Writer, src io.Reader, asset updateAsset, digest []byte) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, asset.Size+1))
	if err != nil {
		return err
	}
	if n != asset.Size {
		return fmt.Errorf("update asset size mismatch: received %d, expected %d", n, asset.Size)
	}
	if !bytes.Equal(hash.Sum(nil), digest) {
		return errors.New("update asset SHA-256 mismatch")
	}
	return nil
}

func writeUpdateFile(path string, write func(*os.File) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = write(file); err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}
