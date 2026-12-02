//go:build linux || darwin

package main

import (
	"context"

	"golang.org/x/sys/unix"
)

func workspaceParent(path string) (int, error) {
	return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}
func createWorkspaceStage(ctx context.Context, parent, name string) error {
	fd, err := workspaceParent(parent)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err = v2RemoveWorkspaceDir(ctx, fd, name, 0); err != nil {
		return err
	}
	return unix.Mkdirat(fd, name, 0700)
}
func removeWorkspaceStage(ctx context.Context, parent, name string) error {
	fd, err := workspaceParent(parent)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return v2RemoveWorkspaceDir(ctx, fd, name, 0)
}
func publishWorkspaceStage(parent, stage, placement string) error {
	fd, err := workspaceParent(parent)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err = unix.Renameat(fd, stage, fd, placement); err != nil {
		return err
	}
	return unix.Fsync(fd)
}
