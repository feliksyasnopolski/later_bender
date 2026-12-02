//go:build windows

package main

import (
	"context"
	"os"
	"path/filepath"
)

func createWorkspaceStage(_ context.Context, parent, name string) error {
	if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
		return err
	}
	return os.Mkdir(filepath.Join(parent, name), 0700)
}
func removeWorkspaceStage(_ context.Context, parent, name string) error {
	return os.RemoveAll(filepath.Join(parent, name))
}
func publishWorkspaceStage(parent, stage, placement string) error {
	return os.Rename(filepath.Join(parent, stage), filepath.Join(parent, placement))
}
