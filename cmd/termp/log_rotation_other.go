//go:build !linux && !windows

package main

import "golang.org/x/sys/unix"

// chmodUnreadableDirectory chmods dir without following a link at it (issue #868).
func chmodUnreadableDirectory(dir string, mode uint32) error {
	return unix.Fchmodat(unix.AT_FDCWD, dir, mode, unix.AT_SYMLINK_NOFOLLOW)
}
