//go:build windows

package main

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const v2MaxSpec = 4096

type v2Invocation struct {
	Kind    string   `json:"kind"`
	Command *string  `json:"command"`
	Argv    []string `json:"argv"`
}

func (spec v2ExecutionSpec) validInvocation() bool {
	if spec.Invocation == nil {
		return false
	}
	i := spec.Invocation
	switch i.Kind {
	case "shell":
		return i.Argv == nil && i.Command != nil && !strings.ContainsRune(*i.Command, 0)
	case "argv":
		return i.Command == nil && validV2Argv(i.Argv)
	default:
		return false
	}
}
func validV2Argv(a []string) bool {
	if len(a) == 0 || len(a) > 64 || a[0] == "" {
		return false
	}
	for _, v := range a {
		if strings.ContainsRune(v, 0) {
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
	c := filepath.Clean(filepath.FromSlash(cwd))
	if filepath.IsAbs(c) || c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) || strings.ContainsRune(cwd, 0) {
		return "", errors.New("cwd escapes v2 workspace")
	}
	return c, nil
}
func openV2Cwd(root, placement, relative string) (*os.File, error) {
	return openPinnedCwd(root, filepath.Join("workspaces", placement, relative), 2)
}
func openPinnedCwd(root, relative string, create int) (*os.File, error) {
	p := root
	for i, c := range strings.Split(relative, string(filepath.Separator)) {
		if c == "" || c == "." {
			continue
		}
		p = filepath.Join(p, c)
		if i < create {
			if e := os.Mkdir(p, 0700); e != nil && !os.IsExist(e) {
				return nil, e
			}
		}
		info, e := os.Lstat(p)
		if e != nil {
			return nil, e
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("symlink cwd component")
		}
		if !info.IsDir() {
			return nil, errors.New("cwd component is not a directory")
		}
	}
	return os.Open(p)
}
func (spec v2ExecutionSpec) command(workspace string, cwd *os.File, external bool, baseline map[string]string) *exec.Cmd {
	var argv []string
	if spec.Invocation.Kind == "shell" {
		argv = shellInvocation(*spec.Invocation.Command, workspace, external)
	} else {
		for _, a := range spec.Invocation.Argv {
			argv = append(argv, nativeArgValue(a, workspace, external))
		}
	}
	env := nativeDefaultEnvironment()
	maps.Copy(env, baseline)
	maps.Copy(env, spec.Env)
	path := windowsExecutable(argv[0], cwd.Name(), env["PATH"])
	if path == "" {
		return &exec.Cmd{Err: exec.ErrNotFound}
	}
	argv[0] = path
	return &exec.Cmd{Path: path, Args: argv, Dir: cwd.Name(), Env: environmentEntries(env)}
}

func windowsExecutable(name, cwd, searchPath string) string {
	if strings.ContainsAny(name, `/\:`) {
		candidate := name
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(cwd, candidate)
		}
		return windowsExecutableFile(candidate)
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" {
			dir = cwd
		}
		candidate := filepath.Join(dir, name)
		if path := windowsExecutableFile(candidate); path != "" {
			return path
		}
		if filepath.Ext(name) == "" {
			for _, ext := range []string{".exe", ".com"} {
				if path := windowsExecutableFile(candidate + ext); path != "" {
					return path
				}
			}
		}
	}
	return ""
}

func windowsExecutableFile(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	return abs
}

func environmentEntries(m map[string]string) []string {
	r := make([]string, 0, len(m))
	for k, v := range m {
		r = append(r, k+"="+v)
	}
	return r
}
