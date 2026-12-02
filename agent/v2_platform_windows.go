//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const v2TerminateGrace = 2 * time.Second
const v2CwdOpenMode = 0
const ptySupported = false

func v2PlatformReady() error                              { return nil }
func v2CommandDir(cwd *os.File) string                    { return cwd.Name() }
func v2WithSpawnCwd(_ *os.File, spawn func() error) error { return spawn() }
func lockV2Journal(f *os.File) error {
	var o windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &o)
}
func platformV2SyncDir(string) error { return nil }
func observeV2Exit(pid, options int) (bool, error) {
	p, e := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if e != nil {
		return false, e
	}
	defer windows.CloseHandle(p)
	wait := uint32(windows.INFINITE)
	if options != 0 {
		wait = 0
	}
	n, e := windows.WaitForSingleObject(p, wait)
	return n == windows.WAIT_OBJECT_0, e
}
func processIsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if e != nil {
		return false
	}
	defer windows.CloseHandle(p)
	var code uint32
	return windows.GetExitCodeProcess(p, &code) == nil && code == 259
}
func terminateProcess(pid int, force bool) error {
	if pid <= 0 {
		return errors.New("invalid process id")
	}
	a := []string{"/T", "/PID", strconv.Itoa(pid)}
	if force {
		a = append(a, "/F")
	}
	return exec.Command("taskkill.exe", a...).Run()
}
func shellInvocation(command, root string, external bool) []string {
	if !external {
		command = rewriteWindowsShellPaths(command, root)
	}
	return []string{"cmd.exe", "/D", "/S", "/C", command}
}
func rewriteWindowsShellPaths(value, root string) string {
	q := `"` + strings.ReplaceAll(root, `"`, `\"`) + `"`
	return strings.ReplaceAll(value, "/workspace", q)
}
func nativeShellCommand(command, root string, external bool) string {
	if external {
		return command
	}
	return rewriteWindowsShellPaths(command, root)
}
func startNativeCommand(cmd *exec.Cmd, pty bool) (*os.File, error) {
	if pty {
		return nil, errors.New("PTY execution is not supported on Windows")
	}
	return nil, cmd.Start()
}
func credentialOpenFlags() int { return 0 }
func openPlatformV2HostCwd(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("native working directory must be absolute")
	}
	resolved, e := filepath.EvalSymlinks(path)
	if e != nil {
		return nil, e
	}
	i, e := os.Stat(resolved)
	if e != nil {
		return nil, e
	}
	if !i.IsDir() {
		return nil, errors.New("native working directory is not a directory")
	}
	return os.Open(resolved)
}
func openV2CaptureFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
}
func openV2OutputFile(path string) (*os.File, error) { return os.Open(path) }
func checkV2Cwd(cwd *os.File) error {
	info, err := os.Stat(cwd.Name())
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("cwd is not a directory")
	}
	return nil
}
