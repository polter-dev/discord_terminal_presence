//go:build !windows

package main

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestUninstallAllReportsKeptPipe(t *testing.T) {
	path := filepath.Join(notAFolderHome(t), "termp")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	checkUninstallKeptNonDirectory(t, path)
}
