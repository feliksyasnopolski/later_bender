//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestV2CleanupDoesNotCrossBindMount(t *testing.T) {
	const child = "LB_TEST_V2_CLEANUP_MOUNT"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestV2CleanupDoesNotCrossBindMount$")
		cmd.Env = append(os.Environ(), child+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
			UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			GidMappingsEnableSetgroups: false,
		}
		if out, err := cmd.CombinedOutput(); errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) {
			t.Skipf("mount namespace unavailable: %v", err)
		} else if err != nil {
			t.Fatalf("mount namespace check: %v\n%s", err, out)
		}
		return
	}

	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	command := v2Cleanup{"fd518502-45bb-4a2d-83e4-d7d0224a8f1b", "WSOP-00000000000000000000000000000000"}
	journal := &v2Journal{root: root}
	workspace := filepath.Join(root, "workspaces", command.Placement)
	external := filepath.Join(root, "external")
	mount := filepath.Join(workspace, "bind")
	for _, dir := range []string{mount, external} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(external, "keep")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(external, mount, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(mount, unix.MNT_DETACH) })
	if err := journal.cleanWorkspace(t.Context(), command); !errors.Is(err, unix.EXDEV) {
		t.Fatalf("cleanup did not refuse the same-filesystem bind mount: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "destroy-"+command.Placement)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe cleanup produced a receipt: %v", err)
	}
	if err := unix.Unmount(mount, 0); err != nil {
		t.Fatal(err)
	}
	if err := journal.cleanWorkspace(t.Context(), command); err != nil {
		t.Fatalf("retry after unmount: %v", err)
	}
	if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace not removed: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("external data was modified: %q, %v", data, err)
	}
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := journal.cleanWorkspace(t.Context(), command); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("receipt replay touched a directory that appeared after cleanup: %v", err)
	}
}
