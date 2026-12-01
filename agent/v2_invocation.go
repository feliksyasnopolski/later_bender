//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const v2MaxSpec = 4096

type v2Invocation struct {
	Kind    string   `json:"kind"`
	Command *string  `json:"command"`
	Argv    []string `json:"argv"`
}

func (spec v2ExecutionSpec) validInvocation() bool {
	if spec.Invocation == nil {
		// Journal entries from earlier checkpoints used bare absolute argv.
		return validV2Argv(spec.Argv) && filepath.IsAbs(spec.Argv[0])
	}
	if spec.Argv != nil {
		return false
	}
	invocation := spec.Invocation
	switch invocation.Kind {
	case "shell":
		return invocation.Argv == nil && invocation.Command != nil && !strings.ContainsRune(*invocation.Command, 0)
	case "argv":
		return invocation.Command == nil && validV2Argv(invocation.Argv)
	default:
		return false
	}
}

func validV2Argv(argv []string) bool {
	if len(argv) == 0 || len(argv) > 64 || argv[0] == "" {
		return false
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return false
		}
	}
	return true
}

func v2RelativeCwd(cwd string) (string, error) {
	if cwd == "/workspace" {
		return ".", nil
	}
	cwd = strings.TrimPrefix(cwd, "/workspace/")
	clean := filepath.Clean(cwd)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(cwd, 0) {
		return "", errors.New("cwd escapes v2 workspace")
	}
	return clean, nil
}

// Pin each directory without following symlinks. The child's chdir uses the
// open descriptor before exec closes it, so a concurrent rename cannot replace
// a checked component with a symlink. Native execution is not a sandbox.
func openV2Cwd(root, placement, relative string) (*os.File, error) {
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(root, flags, 0)
	if err != nil {
		return nil, err
	}
	for i, component := range strings.Split(filepath.Join("workspaces", placement, relative), "/") {
		if i < 2 {
			if err := unix.Mkdirat(fd, component, 0700); err != nil && err != unix.EEXIST {
				unix.Close(fd)
				return nil, err
			}
		}
		next, err := unix.Openat(fd, component, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), "workspace cwd"), nil
}

func (spec v2ExecutionSpec) command(workspace string, cwd *os.File) *exec.Cmd {
	argv := spec.Argv
	if spec.Invocation != nil {
		argv = make([]string, 0, len(spec.Invocation.Argv))
		if spec.Invocation.Kind == "shell" {
			argv = shellInvocation(*spec.Invocation.Command, workspace, false)
		} else {
			for _, arg := range spec.Invocation.Argv {
				argv = append(argv, nativeArgValue(arg, workspace, false))
			}
		}
	}
	const defaultPath = "/usr/bin:/bin"
	env := []string{"PATH=" + defaultPath, "LANG=C"}
	path := defaultPath
	for key, value := range spec.Env {
		env = append(env, key+"="+value)
		if key == "PATH" {
			path = value
		}
	}
	dir := fmt.Sprintf("/proc/self/fd/%d", cwd.Fd())
	executable := argv[0]
	if !strings.ContainsRune(executable, '/') {
		for _, entry := range filepath.SplitList(path) {
			candidate := filepath.Join(entry, executable)
			lookup := candidate
			if !filepath.IsAbs(lookup) {
				lookup = filepath.Join(dir, lookup)
			}
			if info, err := os.Stat(lookup); err == nil && info.Mode().IsRegular() && unix.Faccessat(unix.AT_FDCWD, lookup, unix.X_OK, unix.AT_EACCESS) == nil {
				return &exec.Cmd{Path: candidate, Args: argv, Dir: dir, Env: env}
			}
		}
		return &exec.Cmd{Err: exec.ErrNotFound}
	}
	return &exec.Cmd{Path: executable, Args: argv, Dir: dir, Env: env}
}
