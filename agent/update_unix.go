//go:build !windows

package main

import (
	"log"
	"os"
	"path/filepath"
	"syscall"
)

func replaceAgentBinary(candidate, installed, previous string) error {
	backup := candidate + ".previous"
	if err := os.Link(installed, backup); err != nil {
		return err
	}
	defer os.Remove(backup)
	if err := os.Rename(backup, previous); err != nil {
		return err
	}
	dir := filepath.Dir(installed)
	if err := syncUpdateDir(dir); err != nil {
		return err
	}
	if err := os.Rename(candidate, installed); err != nil {
		return err
	}
	if err := syncUpdateDir(dir); err != nil {
		// The running image has already been replaced. Restart even if the
		// filesystem cannot confirm that the new directory entry is durable.
		log.Printf("remote_agent_update event=activation_sync_failed error=%v", err)
	}
	return nil
}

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
