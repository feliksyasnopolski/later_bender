package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func replaceAgentBinary(candidate, installed, previous string) error {
	// An in-use image can be renamed, but it cannot be overwritten. Move it
	// out of the way first, and restore it if placing the verified image fails.
	if err := moveAgentBinary(installed, previous, windows.MOVEFILE_REPLACE_EXISTING); err != nil {
		return err
	}
	if err := moveAgentBinary(candidate, installed, 0); err != nil {
		if restore := moveAgentBinary(previous, installed, 0); restore != nil {
			return errors.Join(err, fmt.Errorf("restore prior agent from %s: %w", previous, restore))
		}
		return err
	}
	return nil
}

func moveAgentBinary(from, to string, flags uint32) error {
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	destination, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, destination, flags|windows.MOVEFILE_WRITE_THROUGH)
}

func lockUpdate(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}

func publishStagedUpdate(incoming, final string) error {
	return moveAgentBinary(incoming, final, 0)
}
