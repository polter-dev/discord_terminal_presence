//go:build !darwin

package service

import "os"

// shortcut: Linux's immutable attribute is not seen, read it with FS_IOC_GETFLAGS if it matters
func isLocked(os.FileInfo) bool {
	return false
}
