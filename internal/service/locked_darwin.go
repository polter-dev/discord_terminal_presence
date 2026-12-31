package service

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// isLocked reports a file that `chflags uchg` or Finder's "Locked" protects, also from removal.
func isLocked(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Flags&(unix.UF_IMMUTABLE|unix.SF_IMMUTABLE) != 0
}
