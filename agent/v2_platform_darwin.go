//go:build darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const v2CwdOpenMode = unix.O_RDONLY

// These public libSystem calls are not wrapped by x/sys on Darwin. Use
// libSystem rather than raw syscall numbers, including in CGO-free builds.
type v2DarwinCalls struct {
	errno        func() *int32
	waitid       func(int32, uint32, *v2DarwinSiginfo, int32) int32
	fgetattrlist func(int32, *unix.Attrlist, *v2DarwinMountStatus, uintptr, uintptr) int32
}

var loadV2DarwinCalls = sync.OnceValues(func() (v2DarwinCalls, error) {
	var calls v2DarwinCalls
	for _, symbol := range []struct {
		name string
		fn   any
	}{{"__error", &calls.errno}, {"waitid", &calls.waitid}, {"fgetattrlist", &calls.fgetattrlist}} {
		addr, err := purego.Dlsym(purego.RTLD_DEFAULT, symbol.name)
		if err != nil {
			return calls, fmt.Errorf("v2 requires libSystem %s: %w", symbol.name, err)
		}
		purego.RegisterFunc(symbol.fn, addr)
	}
	return calls, nil
})

func v2PlatformReady() error {
	_, err := loadV2DarwinCalls()
	return err
}

// Darwin's 64-bit siginfo_t begins with four ints ending in si_pid.
// Reserve aligned space for the full ABI record; only si_pid is read.
type v2DarwinSiginfo struct {
	_   [3]int32
	pid int32
	_   [14]uint64
}

func observeV2Exit(pid, options int) (bool, error) {
	const pPID = 1 // Darwin <sys/wait.h>: P_PID.
	calls, err := loadV2DarwinCalls()
	if err != nil {
		return false, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	errno := calls.errno()
	for {
		var info v2DarwinSiginfo // XNU can leave it untouched on WNOHANG.
		if calls.waitid(pPID, uint32(pid), &info, int32(unix.WEXITED|unix.WNOWAIT|options)) == 0 {
			switch {
			case info.pid == int32(pid):
				return true, nil
			case info.pid == 0 && options&unix.WNOHANG != 0:
				return false, nil
			default:
				return false, errors.New("v2 waitid did not identify the child")
			}
		}
		if err := unix.Errno(*errno); err != unix.EINTR {
			return false, fmt.Errorf("v2 waitid: %w", err)
		}
	}
}

func v2CommandDir(_ *os.File) string { return "" } // Fork inherits the thread's cwd.

func v2WithSpawnCwd(cwd *os.File, spawn func() error) error {
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		var pinned, current unix.Stat_t
		fd := int(cwd.Fd())
		if err := unix.Fstat(fd, &pinned); err != nil {
			runtime.UnlockOSThread()
			result <- err
			return
		}
		if err := unix.PthreadFchdir(fd); err != nil {
			runtime.UnlockOSThread()
			result <- err
			return
		}
		// XNU fork inherits the calling thread's directory vnode. This
		// override never changes the agent's process-wide cwd. If restoring
		// it fails, exiting this locked goroutine retires the thread.
		defer func() {
			if unix.PthreadFchdir(-1) == nil {
				runtime.UnlockOSThread()
			}
		}()
		// XNU fchdir can follow a mount over the open vnode. Verify the
		// actual thread cwd before dispatching from it.
		if err := unix.Fstatat(unix.AT_FDCWD, ".", &current, 0); err != nil {
			result <- err
			return
		}
		if current.Dev != pinned.Dev || current.Ino != pinned.Ino {
			result <- unix.EXDEV
			return
		}
		result <- spawn()
	}()
	return <-result
}

// getattrlist packs a length, attribute_set_t, then the requested directory
// attribute. Check that the kernel actually returned ATTR_DIR_MOUNTSTATUS.
type v2DarwinMountStatus struct {
	length uint32
	attrs  [5]uint32
	status uint32
}

func v2OpenCleanupDir(parent int, name string) (int, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := v2CheckCleanupMount(parent, fd); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func v2CheckCleanupMount(parent, fd int) error {
	const dirMountStatus = 0x4 // ATTR_DIR_MOUNTSTATUS, <sys/attr.h>.
	const replySize = 28
	var from, to unix.Statfs_t
	if unix.Fstatfs(parent, &from) != nil || unix.Fstatfs(fd, &to) != nil {
		return errors.New("cannot verify v2 cleanup filesystem identity")
	}
	if from.Fsid != to.Fsid {
		return unix.EXDEV
	}
	// XNU reports both mounted-on vnodes and mount roots, independent of
	// filesystem identity. Reject either, as well as an automount trigger.
	calls, err := loadV2DarwinCalls()
	if err != nil {
		return err
	}
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS, Dirattr: dirMountStatus}
	var reply v2DarwinMountStatus
	if calls.fgetattrlist(int32(fd), &attrs, &reply, replySize, 0) != 0 || reply.length != replySize || reply.attrs[2]&dirMountStatus == 0 {
		return errors.New("cannot verify v2 cleanup mount status")
	}
	if reply.status != 0 {
		return unix.EXDEV
	}
	return nil
}

// Darwin returns EPERM for unlinking a directory. Only a no-follow,
// mount-checked directory open can proceed to traversal in either case.
func v2UnlinkDirectory(err error) bool { return err == unix.EPERM || err == unix.EISDIR }
