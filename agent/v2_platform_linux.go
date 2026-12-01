//go:build linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const v2CwdOpenMode = unix.O_PATH

func v2PlatformReady() error { return nil }

func v2CommandDir(cwd *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", cwd.Fd())
}

func v2WithSpawnCwd(_ *os.File, spawn func() error) error { return spawn() }

// Observe without reaping: the unreaped child pins its PID (also the PGID)
// until all group signaling is done. Never do this with a PID from the journal.
func observeV2Exit(pid, options int) (bool, error) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|options, nil)
		if err != unix.EINTR {
			return info.Signo != 0, err
		}
	}
}

func v2OpenCleanupDir(parent int, name string) (int, error) {
	// NO_XDEV includes bind mounts, even on the same filesystem. Fail closed
	// if the kernel does not support this check. All names are single components.
	return unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	})
}

func v2UnlinkDirectory(err error) bool { return err == unix.EISDIR }
