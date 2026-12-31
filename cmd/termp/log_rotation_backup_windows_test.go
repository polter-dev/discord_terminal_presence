//go:build windows

package main

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// holdWithoutDeleteSharing opens path as a program following the log does
// (Get-Content -Wait), so the file cannot be renamed or deleted.
func holdWithoutDeleteSharing(t *testing.T, path string) (release func()) {
	t.Helper()
	file, err := openWindowsPIDFile(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = file.Close() }
	t.Cleanup(release)
	return release
}

func TestLogRotationSkipsBackupHeldOpen(t *testing.T) {
	checkBlockedBackupStates(t, []backupState{{"held open", func(t *testing.T, slot, _ string) {
		if err := os.WriteFile(slot, []byte("held\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		holdWithoutDeleteSharing(t, slot)
	}}})
}

func TestLogRotationKeepsRecordsWhileLogIsHeldOpen(t *testing.T) {
	checkLogHeldInPlace(t, holdWithoutDeleteSharing)
}
