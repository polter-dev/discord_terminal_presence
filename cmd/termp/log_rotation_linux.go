package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// chmodUnreadableDirectory chmods dir without following a link at it. Linux has
// a no-follow chmod only since 6.6, so an O_PATH handle, which needs no read
// permission, is changed through /proc (issue #868).
func chmodUnreadableDirectory(dir string, mode uint32) error {
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == nil {
		defer unix.Close(fd)
		// ENOENT means /proc is not mounted.
		if err := unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), mode); err != unix.ENOENT {
			return err
		}
	}
	return unix.Fchmodat(unix.AT_FDCWD, dir, mode, unix.AT_SYMLINK_NOFOLLOW)
}
