//go:build windows

package main

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Throwaway probe. Never merge. Reports results; it does not assert.
func TestProbeLogSharing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	parent, err := openLogFile(path, 0o600)
	t.Logf("openLogFile, first (parent): %v", err)
	child, err := openLogFile(path, 0o600)
	t.Logf("openLogFile, second while first is open (child): %v", err)
	if child != nil {
		_ = child.Close()
	}
	_ = parent.Close()
	child, err = openLogFile(path, 0o600)
	t.Logf("openLogFile, after first is closed: %v", err)
	if child != nil {
		_ = child.Close()
	}

	open := func(share uint32) (windows.Handle, error) {
		name, _ := windows.UTF16PtrFromString(path)
		return windows.CreateFile(name, windows.FILE_APPEND_DATA|windows.READ_CONTROL, share, nil, windows.OPEN_ALWAYS,
			windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	}
	for _, c := range []struct {
		name  string
		share uint32
	}{
		{"READ|DELETE", windows.FILE_SHARE_READ | windows.FILE_SHARE_DELETE},
		{"READ|WRITE|DELETE", windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE},
	} {
		first, err1 := open(c.share)
		second, err2 := open(c.share)
		t.Logf("CreateFile append, share %s: first=%v second=%v (%#v)", c.name, err1, err2, err2)
		if err1 == nil {
			_ = windows.CloseHandle(first)
		}
		if err2 == nil {
			_ = windows.CloseHandle(second)
		}
	}
}
