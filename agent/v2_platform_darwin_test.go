//go:build darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestV2DarwinSpawnInheritsPinnedCwd(t *testing.T) {
	root := t.TempDir()
	placement := fixtureV2Command().PlacementID
	workspace := filepath.Join(root, "workspaces", placement)
	external := t.TempDir()
	cwd, err := openV2Cwd(root, placement, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer cwd.Close()
	moved := workspace + "-moved"
	if err := os.Rename(workspace, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, workspace); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openV2Cwd(root, placement, "."); err == nil {
		reopened.Close()
		t.Fatal("opened replacement symlink as cwd")
	}
	for dir, marker := range map[string]string{moved: "pinned", external: "external"} {
		if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("#!/bin/sh\necho "+marker+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	spec := v2ExecutionSpec{Invocation: &v2Invocation{Kind: "argv", Argv: []string{"marker"}}, Env: map[string]string{"PATH": "."}}
	cmd := spec.command(workspace, cwd, false, nil)
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := v2WithSpawnCwd(cwd, func() error { return (&v2ProcessIO{}).start(cmd) }); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil || output.String() != "pinned\n" {
		t.Fatalf("spawn did not inherit the pinned cwd: %q, %v", output.String(), err)
	}
	if after, err := os.Getwd(); err != nil || after != before {
		t.Fatalf("spawn changed the agent cwd: %q, %v", after, err)
	}
	missing := &exec.Cmd{Path: "./not-installed", Args: []string{"./not-installed"}}
	if err := v2WithSpawnCwd(cwd, func() error { return (&v2ProcessIO{}).start(missing) }); !errors.Is(err, os.ErrNotExist) || missing.Process != nil {
		t.Fatalf("failed exec was treated as a successful spawn: %v", err)
	}
}

func TestV2DarwinPTYReportsOutput(t *testing.T) {
	j, err := openV2Journal(Store{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer j.lock.Close()
	command := fixtureV2Command()
	command.SpecJSON = `{"invocation":{"kind":"argv","argv":["/bin/sh","-c","echo controlling >/dev/tty && read -r line && printf 'read:%s\\n' \"$line\" >&2"]},"pty":true,"stdin":"input\n","timeout_seconds":3}`
	command.SpecHash = fmt.Sprintf("%x", sha256.Sum256([]byte(command.SpecJSON)))
	if err := j.claim(command); err != nil {
		t.Fatal(err)
	}
	claim, _ := j.nextClaim(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	offer := v2Offer{claim: claim, socket: ctx, deadline: time.Now().Add(5 * time.Second)}
	if err := j.execute(ctx, offer, nil, newV2InputMailbox()); err != nil {
		t.Fatal(err)
	}
	reports := j.items[command.ExecutionID].Reports
	if len(reports) != 2 || reports[0].Event != "started" || reports[1].Event != "finished" || *reports[1].ExitCode != 0 || reports[1].StopCause != "" {
		t.Fatalf("unexpected PTY evidence: %+v", reports)
	}
	stdout, err := os.ReadFile(filepath.Join(j.root, command.ExecutionID+".stdout"))
	if err != nil || !bytes.Contains(stdout, []byte("input\r\n")) || !bytes.Contains(stdout, []byte("controlling\r\n")) || !bytes.Contains(stdout, []byte("read:input\r\n")) {
		t.Fatalf("PTY lost line discipline or controlling-terminal output: %q, %v", stdout, err)
	}
	manifest := reports[1].Output
	if manifest["stdout"].CaptureFailed || manifest["stdout"].RetainedBytes != len(stdout) || manifest["stderr"].RetainedBytes != 0 || manifest["stderr"].CaptureFailed {
		t.Fatalf("PTY streams did not finalize: %+v", manifest)
	}
}

func TestV2DarwinCleanupRejectsMountRootOnSameFilesystem(t *testing.T) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := v2CheckCleanupMount(fd, fd); !errors.Is(err, unix.EXDEV) {
		t.Fatalf("same-fsid mount root did not trigger the vnode guard: %v", err)
	}
}

func TestV2DarwinCleanupDefersMountedWorkspaceData(t *testing.T) {
	if os.Getenv("LB_TEST_DARWIN_DISK_IMAGE") != "1" {
		t.Skip("set LB_TEST_DARWIN_DISK_IMAGE=1 to attach a temporary disk image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	root := t.TempDir()
	j := &v2Journal{root: root}
	command := v2Cleanup{fixtureV2Command().PlacementID, fixtureV2Command().CommandID}
	workspace := filepath.Join(root, "workspaces", command.Placement)
	mount := filepath.Join(workspace, "volume")
	image := filepath.Join(root, "fixture.dmg")
	if err := os.MkdirAll(mount, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, args ...string) error {
		output, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("hdiutil %s: %w\n%s", args[0], err, output)
		}
		return nil
	}
	if err := run(ctx, "create", "-size", "32m", "-format", "UDRW", "-fs", "HFS+", "-volname", "LB134Fixture", image); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, "attach", "-nobrowse", "-mountpoint", mount, image); err != nil {
		t.Fatal(err)
	}
	attached := true
	t.Cleanup(func() {
		if attached {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := run(ctx, "detach", mount); err != nil {
				t.Error(err)
			}
		}
	})
	marker := filepath.Join(mount, "keep")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := j.cleanWorkspace(ctx, command); err == nil {
		t.Fatal("cleanup confirmed while a child volume was mounted")
	}
	if _, err := os.Stat(filepath.Join(root, "destroy-"+command.Placement)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blocked cleanup recorded a receipt: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("cleanup entered the mounted volume: %q, %v", data, err)
	}
	if err := run(ctx, "detach", mount); err != nil {
		t.Fatal(err)
	}
	attached = false
	if err := j.cleanWorkspace(ctx, command); err != nil {
		t.Fatalf("cleanup did not reconcile after unmount: %v", err)
	}
	if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace not removed: %v", err)
	}
}
