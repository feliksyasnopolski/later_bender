package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	workspaceReadLimit = 16 * 1024
	transferPrefix     = ".later-bender-transfer-"
)

type Operation struct {
	Workspace     string         `json:"workspace"`
	OperationID   string         `json:"operation_id"`
	Digest        string         `json:"-"`
	Spec          map[string]any `json:"spec"`
	TransferGrant string         `json:"transfer_grant"`
	Type          string         `json:"-"`
	Placement     string         `json:"-"`
}

type workspaceFileError string

func (e workspaceFileError) Error() string { return string(e) }

const (
	fileUnavailable workspaceFileError = "workspace_unavailable"
	filePathInvalid workspaceFileError = "path_invalid"
	fileNotFound    workspaceFileError = "path_not_found"
	fileNotRegular  workspaceFileError = "path_not_file"
	filePathExists  workspaceFileError = "path_exists"
	fileTooLarge    workspaceFileError = "file_too_large"
)

func remoteFileOperation(ctx context.Context, c *Client, store Store, op Operation) (map[string]string, error) {
	if op.TransferGrant == "" {
		return nil, fileUnavailable
	}
	name, err := workspaceFilePath(stringValue(op.Spec["path"]))
	if err != nil {
		return nil, err
	}
	root, err := openWorkspaceFiles(store, op.Placement)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if op.Type == "put_file" {
		return importWorkspaceFile(ctx, c, root, name, op)
	}
	f, info, err := openRegularWorkspaceFile(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if op.Type == "read_file" {
		result, err := readWorkspaceFile(ctx, f, info.Size(), op.Spec)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(result)
		if err != nil {
			return nil, fileUnavailable
		}
		return nil, c.sendWorkspaceFile(ctx, op, "file-read", bytes.NewReader(body), int64(len(body)), "")
	}
	limit := int64(numberValue(op.Spec["max_bytes"]))
	if info.Size() > limit {
		return nil, fileTooLarge
	}
	digest := sha256.New()
	size, err := io.Copy(digest, io.LimitReader(f, limit+1))
	if err != nil || size != info.Size() {
		return nil, fileUnavailable
	}
	return nil, c.sendWorkspaceFile(ctx, op, "file-upload", f, size, hex.EncodeToString(digest.Sum(nil)))
}

func workspaceFilePath(value string) (string, error) {
	value = strings.TrimPrefix(value, "/workspace/")
	if strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\:\x00") {
		return "", filePathInvalid
	}
	for _, part := range strings.Split(value, "/") {
		if part == ".." || strings.HasPrefix(strings.ToLower(part), transferPrefix) {
			return "", filePathInvalid
		}
	}
	clean := path.Clean(value)
	name, err := filepath.Localize(clean)
	if err != nil || clean == "." {
		return "", filePathInvalid
	}
	return name, nil
}

func openWorkspaceFiles(store Store, placement string) (*os.Root, error) {
	if !v2UUID.MatchString(placement) {
		return nil, filePathInvalid
	}
	state, err := os.OpenRoot(store.Dir)
	if err != nil {
		return nil, fileUnavailable
	}
	defer state.Close()
	name := filepath.Join("workspaces", placement)
	if err := checkWorkspacePath(state, name, false); err != nil {
		return nil, err
	}
	root, err := openVerifiedRoot(state, name)
	if err != nil {
		return nil, filePathInvalid
	}
	return root, nil
}

func openVerifiedRoot(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, filePathInvalid
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, filePathInvalid
	}
	return root, nil
}

// Every operation is rooted at an open directory, including publication.
// Reject symlinks even when their target would be within that root.
func checkWorkspacePath(root *os.Root, name string, createParents bool) error {
	parts := strings.Split(name, string(filepath.Separator))
	for i := range parts {
		current := filepath.Join(parts[:i+1]...)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) && createParents {
			if i == len(parts)-1 {
				return nil
			}
			if err := root.Mkdir(current, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return filePathInvalid
			}
			info, err = root.Lstat(current)
		}
		if errors.Is(err, os.ErrNotExist) {
			return fileNotFound
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || (i < len(parts)-1 && !info.IsDir()) {
			return filePathInvalid
		}
	}
	return nil
}

func openRegularWorkspaceFile(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	if err := checkWorkspacePath(root, name, false); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(name)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, filePathInvalid
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fileNotRegular
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, filePathInvalid
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, nil, filePathInvalid
	}
	return f, opened, nil
}

func importWorkspaceFile(ctx context.Context, c *Client, root *os.Root, name string, op Operation) (map[string]string, error) {
	sizeText, expectedSHA := stringValue(op.Spec["byte_size"]), stringValue(op.Spec["sha256"])
	size, err := strconv.ParseInt(sizeText, 10, 64)
	if err != nil || size < 0 || size == 1<<63-1 || len(expectedSHA) != sha256.Size*2 {
		return nil, fileUnavailable
	}
	stage := fmt.Sprintf("%s%x", transferPrefix, sha256.Sum256([]byte(op.OperationID)))
	// The operation owns only this staging name. Retrying after a process
	// restart removes its old partial before taking any fast path.
	if err := root.Remove(stage); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fileUnavailable
	}
	defer root.Remove(stage)
	result := map[string]string{"byte_size": sizeText, "sha256": expectedSHA}
	overwrite := boolValue(op.Spec["overwrite"])
	if f, info, err := openRegularWorkspaceFile(root, name); err == nil {
		if info.Size() == size {
			digest := sha256.New()
			n, readErr := io.Copy(digest, io.LimitReader(f, size+1))
			if readErr == nil && n == size && hex.EncodeToString(digest.Sum(nil)) == expectedSHA {
				f.Close()
				return result, nil
			}
		}
		f.Close()
		if !overwrite {
			return nil, filePathExists
		}
	} else if err != fileNotFound {
		return nil, err
	}
	endpoint := "files/" + url.PathEscape(stringValue(op.Spec["file"]))
	err = retryWorkspaceTransfer(ctx, func() error {
		return c.downloadWorkspaceFile(ctx, root, stage, op, endpoint, size, expectedSHA)
	})
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, fileUnavailable
	}
	if err := checkWorkspacePath(root, name, true); err != nil {
		return nil, err
	}
	if overwrite {
		err = root.Rename(stage, name)
	} else {
		// Link is an atomic no-replace publish; the staging name is removed
		// by the defer regardless of whether the destination already exists.
		err = root.Link(stage, name)
	}
	if errors.Is(err, os.ErrExist) {
		return nil, filePathExists
	}
	if err != nil {
		return nil, filePathInvalid
	}
	return result, nil
}

func (c *Client) downloadWorkspaceFile(ctx context.Context, root *os.Root, stage string, op Operation, endpoint string, size int64, expectedSHA string) error {
	req, err := c.workspaceTransferRequest(ctx, op, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.fileTransferHTTP().Do(req)
	if err != nil {
		return errRetryWorkspaceTransfer
	}
	defer resp.Body.Close()
	if err := workspaceTransferStatus(resp.StatusCode, http.StatusOK); err != nil {
		return err
	}
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fileUnavailable
	}
	digest := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, digest), io.LimitReader(resp.Body, size+1))
	if copyErr != nil {
		f.Close()
		_ = root.Remove(stage)
		return errRetryWorkspaceTransfer
	}
	if n != size || hex.EncodeToString(digest.Sum(nil)) != expectedSHA {
		f.Close()
		return fileUnavailable
	}
	syncErr := f.Sync()
	if closeErr := f.Close(); syncErr != nil || closeErr != nil {
		return fileUnavailable
	}
	return nil
}

func (c *Client) sendWorkspaceFile(ctx context.Context, op Operation, endpoint string, body io.ReaderAt, size int64, sha string) error {
	return retryWorkspaceTransfer(ctx, func() error {
		var reader io.Reader = io.NewSectionReader(body, 0, size)
		if size == 0 {
			reader = http.NoBody
		}
		req, err := c.workspaceTransferRequest(ctx, op, http.MethodPost, endpoint, reader)
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		if sha != "" {
			req.Header.Set("X-Byte-Size", strconv.FormatInt(size, 10))
			req.Header.Set("X-SHA256", sha)
		}
		resp, err := c.fileTransferHTTP().Do(req)
		if err != nil {
			return errRetryWorkspaceTransfer
		}
		resp.Body.Close()
		return workspaceTransferStatus(resp.StatusCode, http.StatusNoContent)
	})
}

func (c *Client) workspaceTransferRequest(ctx context.Context, op Operation, method, endpoint string, body io.Reader) (*http.Request, error) {
	endpointURL := c.Base + "/api/remote-agent/workspaces/" + url.PathEscape(op.Workspace) + "/" + endpoint
	req, err := http.NewRequestWithContext(ctx, method, endpointURL, body)
	if err != nil || req.URL.Scheme != "https" {
		return nil, fileUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+c.session())
	req.Header.Set("X-Remote-Operation-Id", op.OperationID)
	req.Header.Set("X-Remote-File-Grant", op.TransferGrant)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func (c *Client) fileTransferHTTP() *http.Client {
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	copy.Timeout = 0
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy
}

var errRetryWorkspaceTransfer = errors.New("retry Workspace transfer")

func workspaceTransferStatus(status, expected int) error {
	if status == expected {
		return nil
	}
	if status == http.StatusUnauthorized || status == http.StatusNotFound || status >= 500 {
		return errRetryWorkspaceTransfer
	}
	return fileUnavailable
}

func retryWorkspaceTransfer(ctx context.Context, attempt func() error) error {
	delays := [...]time.Duration{time.Second, 3 * time.Second}
	for i := 0; i <= len(delays); i++ {
		if err := attempt(); err != errRetryWorkspaceTransfer {
			return err
		}
		if i == len(delays) || waitBackoff(ctx, delays[i]) != nil {
			break
		}
	}
	return fileUnavailable
}

type workspaceFileRead struct {
	Format string  `json:"format"`
	Data   string  `json:"data"`
	Chunk  int     `json:"chunk_byte_size"`
	Total  int64   `json:"total_byte_size"`
	Next   *string `json:"next_cursor"`
}

func readWorkspaceFile(ctx context.Context, f *os.File, size int64, spec map[string]any) (workspaceFileRead, error) {
	result := workspaceFileRead{Total: size}
	format := stringValue(spec["format"])
	if locator, ok := spec["locator"].(map[string]any); ok {
		selected, err := readWorkspaceLines(ctx, f, numberValue(locator["start"]), numberValue(locator["end"]))
		result.Format, result.Data, result.Chunk = "text", string(selected), len(selected)
		return result, err
	}
	var offset int64
	if spec["cursor"] != nil {
		var err error
		offset, err = strconv.ParseInt(fmt.Sprint(spec["cursor"]), 10, 64)
		if err != nil || offset < 0 || offset > size {
			return result, workspaceFileError("invalid_cursor")
		}
	}
	chunk, err := io.ReadAll(io.NewSectionReader(f, offset, min(workspaceReadLimit, size-offset)))
	if err != nil {
		return result, fileUnavailable
	}
	text := utf8.Valid(chunk) && bytes.IndexByte(chunk, 0) < 0
	if format == "text" && !text {
		return result, workspaceFileError("not_text")
	}
	result.Format, result.Data = "base64", base64.StdEncoding.EncodeToString(chunk)
	if format == "text" || (format != "base64" && text) {
		result.Format, result.Data = "text", string(chunk)
	}
	result.Chunk = len(chunk)
	if next := offset + int64(len(chunk)); next < size && len(chunk) > 0 {
		cursor := strconv.FormatInt(next, 10)
		result.Next = &cursor
	}
	return result, nil
}

func readWorkspaceLines(ctx context.Context, f *os.File, start, end int) ([]byte, error) {
	if start < 1 || start > end {
		return nil, workspaceFileError("invalid_range")
	}
	reader := bufio.NewReaderSize(f, workspaceReadLimit+1)
	var selected []byte
	for line := 1; line <= end; line++ {
		if ctx.Err() != nil {
			return nil, fileUnavailable
		}
		raw, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull || len(raw) > workspaceReadLimit {
			return nil, fileTooLarge
		}
		if err == io.EOF && (len(raw) == 0 || line < end) {
			return nil, workspaceFileError("invalid_range")
		}
		if err != nil && err != io.EOF {
			return nil, fileUnavailable
		}
		if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
			return nil, workspaceFileError("not_text")
		}
		if line >= start {
			if len(selected)+len(raw) > workspaceReadLimit {
				return nil, fileTooLarge
			}
			selected = append(selected, raw...)
		}
	}
	return selected, nil
}
