//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

type v2Cleanup struct {
	Placement string `json:"placement_id"`
	Operation string `json:"destroy_command_id"`
}

type v2CleanupRequest struct {
	socket  context.Context
	command v2Cleanup
	reply   func(string)
}

type v2CleanupResult struct {
	v2Cleanup
	Type       string `json:"type"`
	Generation int64  `json:"generation"`
	JournalID  string `json:"journal_id"`
	Outcome    string `json:"outcome"`
}

func (s *v2Supervisor) cleanup(ctx context.Context, command v2Cleanup) string {
	if s.ownsPlacement(command.Placement) || !s.journal.stoppedPlacement(command.Placement) {
		return "pending"
	}
	// This work runs independently of the socket, output, and execution slots.
	// A deadline bounds traversal between syscalls; it cannot interrupt a stuck filesystem syscall.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.journal.cleanWorkspace(ctx, command); err != nil {
		log.Printf("remote_agent_v2 event=cleanup_pending placement=%s error_type=%T", command.Placement, err)
		return "pending"
	}
	return "confirmed"
}

func (j *v2Journal) stoppedPlacement(placement string) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	observed := false
	for _, entry := range j.items {
		if entry.Command.PlacementID != placement {
			continue
		}
		observed = true
		if !entry.terminal() || entry.Reports[len(entry.Reports)-1].Event == "unknown" {
			return false
		}
	}
	return observed
}

func (j *v2Journal) cleanWorkspace(ctx context.Context, command v2Cleanup) error {
	name := "destroy-" + command.Placement
	receipt, err := os.ReadFile(filepath.Join(j.root, name))
	switch {
	case err == nil:
		if string(receipt) != command.Operation {
			return errors.New("v2 cleanup identity conflict")
		}
		// A previous attempt may have renamed the receipt but failed directory fsync.
		return v2SyncDir(j.root)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	root, err := unix.Open(j.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	workspaces, err := v2OpenCleanupDir(root, "workspaces")
	if err == nil {
		defer unix.Close(workspaces)
		if err := v2RemoveWorkspaceDir(ctx, workspaces, command.Placement, 0); err != nil {
			return err
		}
		if err := unix.Fsync(workspaces); err != nil {
			return err
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	return j.write(name, func(file *os.File) error {
		_, err := file.WriteString(command.Operation)
		return err
	})
}

func v2OpenCleanupDir(parent int, name string) (int, error) {
	// NO_XDEV includes bind mounts, even on the same filesystem. Fail closed
	// if the kernel does not support this check. All names are single components.
	return unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	})
}

func v2RemoveWorkspaceDir(ctx context.Context, parent int, name string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth >= 128 {
		return errors.New("v2 workspace directory nesting exceeds cleanup limit")
	}
	fd, err := v2OpenCleanupDir(parent, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(64)
		if err != nil && len(names) == 0 {
			if !errors.Is(err, io.EOF) {
				return err
			}
			break
		}
		for _, child := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Unlink files and symlinks themselves. A mounted file fails unlink;
			// a mounted directory cannot be opened for recursive traversal.
			err := unix.Unlinkat(fd, child, 0)
			if errors.Is(err, unix.EISDIR) {
				err = v2RemoveWorkspaceDir(ctx, fd, child, depth+1)
			}
			if err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
		}
	}
	return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
}
