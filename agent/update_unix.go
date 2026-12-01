//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

func lockUpdate(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func publishStagedUpdate(incoming, final string) error {
	if err := syncUpdateDir(incoming); err != nil {
		return err
	}
	if err := os.Rename(incoming, final); err != nil {
		return err
	}
	root := filepath.Dir(final)
	if err := syncUpdateDir(root); err != nil {
		return err
	}
	return syncUpdateDir(filepath.Dir(root))
}

func syncUpdateDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
