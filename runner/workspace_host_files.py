"""Access container-writable mounts without following links on the runner host."""

import errno
import os
import stat
from contextlib import contextmanager
from pathlib import PurePosixPath


def workspace_parts(relative):
    parts = PurePosixPath(str(relative).lstrip("/")).parts
    if not parts or ".." in parts or any("\x00" in part for part in parts):
        raise ValueError("path_invalid")
    return parts


def open_regular_at(directory, name, flags):
    if flags & os.O_CREAT:
        try:
            return os.open(name, flags | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=directory)
        except FileExistsError:
            if flags & os.O_EXCL:
                raise
    # Inspect the inode before opening it for I/O. O_PATH can identify links,
    # FIFOs and device nodes without opening their target or driver.
    path_fd = os.open(name, os.O_PATH | os.O_NOFOLLOW, dir_fd=directory)
    try:
        if not stat.S_ISREG(os.fstat(path_fd).st_mode):
            raise OSError(errno.EINVAL, "Not a regular file")
        return os.open(f"/proc/self/fd/{path_fd}", flags & ~os.O_CREAT)
    finally:
        os.close(path_fd)


@contextmanager
def regular_file(root, parts, flags=os.O_RDONLY, create_parents=False):
    directory_flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    directory = os.open(root, directory_flags)
    try:
        for part in parts[:-1]:
            if create_parents:
                try:
                    os.mkdir(part, mode=0o700, dir_fd=directory)
                except FileExistsError:
                    pass
            child = os.open(part, directory_flags, dir_fd=directory)
            os.close(directory)
            directory = child
        fd = open_regular_at(directory, parts[-1], flags)
        try:
            with open(fd, "rb" if flags == os.O_RDONLY else "wb", closefd=False) as handle:
                yield handle
        finally:
            os.close(fd)
    finally:
        os.close(directory)
