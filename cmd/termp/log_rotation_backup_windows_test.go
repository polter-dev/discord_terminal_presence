//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// holdWithoutDeleteSharing opens path as a program following the log does
// (Get-Content -Wait), so the file cannot be renamed or deleted.
func holdWithoutDeleteSharing(t *testing.T, path string) {
	t.Helper()
	file, err := openWindowsPIDFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
}

func TestLogRotationSkipsBackupHeldOpen(t *testing.T) {
	checkBlockedBackupStates(t, []backupState{{"held open", func(t *testing.T, slot, _ string) {
		if err := os.WriteFile(slot, []byte("held\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		holdWithoutDeleteSharing(t, slot)
	}}})
}

func TestLogRotationKeepsCapWhileLogIsHeldOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	writer, err := newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	holdWithoutDeleteSharing(t, path)
	largest, writeErr := writeBackupTestRecords(t, writer, path)
	kept, _ := readBackupTestRecords(t, []string{path})
	t.Logf("largest live log %d, records kept %d, first write error: %v", largest, len(kept), writeErr)
	if largest > detachedLogMaxBytes {
		t.Errorf("live log reached %d bytes, cap is %d", largest, detachedLogMaxBytes)
	}
	if writeErr != nil {
		t.Errorf("Write() error = %v", writeErr)
	}
	if len(kept) == 0 || kept[len(kept)-1] != backupTestRecords-1 {
		t.Errorf("newest record is missing")
	}
}
