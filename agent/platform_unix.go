//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const ptySupported = true

func shellInvocation(command, root string, externalRoot bool) []string {
	// The agent already captured the account's login environment at startup.
	return []string{"/bin/bash", "--noprofile", "-lc", nativeShellCommand(command, root, externalRoot)}
}

func nativeShellCommand(command, root string, externalRoot bool) string {
	if externalRoot {
		return command
	}
	return rewriteShellNativePaths(command, root)
}

func credentialOpenFlags() int { return syscall.O_NOFOLLOW }

func startNativeCommand(cmd *exec.Cmd, usePTY bool) (*os.File, error) {
	if usePTY {
		return pty.Start(cmd)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil, cmd.Start()
}

func terminateProcess(pid int, force bool) error {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	return syscall.Kill(-pid, signal)
}

func rewriteShellNativePaths(value, root string) string {
	quotedRoot := "'" + strings.ReplaceAll(root, "'", "'\\''") + "'"
	return strings.ReplaceAll(value, "/workspace", quotedRoot)
}

func lockV2Journal(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
func platformV2SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func openPlatformV2HostCwd(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("native working directory must be absolute")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	return openPinnedCwd("/", strings.TrimPrefix(resolved, "/"), 0)
}
func openV2CaptureFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
}
func openV2OutputFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
func checkV2Cwd(cwd *os.File) error {
	return unix.Faccessat(int(cwd.Fd()), ".", unix.X_OK, unix.AT_EACCESS)
}
