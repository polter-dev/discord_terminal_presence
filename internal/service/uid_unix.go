//go:build !windows

package service

import (
	"os"
	"slices"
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

// isUnwritable reports whether the user may not add or remove files in folder. access(2) only asks.
func isUnwritable(folder string) bool {
	const writeOK = 2 // W_OK
	err := syscall.Access(folder, writeOK)
	return slices.Contains([]error{syscall.EACCES, syscall.EPERM, syscall.EROFS}, err)
}
