//go:build !windows

package service

import (
	"os"
	"strconv"
	"syscall"
)

func currentUID() string {
	return strconv.Itoa(os.Getuid())
}

// keepOwner gives path the owner recorded in info when that is another user.
func keepOwner(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) == os.Geteuid() {
		return nil
	}
	return os.Chown(path, int(stat.Uid), int(stat.Gid))
}
