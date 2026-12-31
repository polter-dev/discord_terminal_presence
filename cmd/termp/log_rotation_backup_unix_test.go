//go:build !windows

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestLogRotationLeavesForeignBackupEntriesAloneUnix(t *testing.T) {
	states := []backupState{
		{"named pipe", func(t *testing.T, slot, _ string) {
			if err := syscall.Mkfifo(slot, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		// Its owner cannot open it, so only the file type gives it away.
		{"unreadable named pipe", func(t *testing.T, slot, _ string) {
			if err := syscall.Mkfifo(slot, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"socket", func(t *testing.T, slot, _ string) {
			// Bound under a short path, because a socket address has a length limit.
			dir, err := os.MkdirTemp("", "s")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s"), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			listener.SetUnlinkOnClose(false)
			defer listener.Close()
			if err := os.Rename(filepath.Join(dir, "s"), slot); err != nil {
				t.Fatal(err)
			}
		}},
	}
	if runtime.GOOS == "darwin" {
		// Linux needs root to make a file undeletable.
		states = append(states, backupState{"immutable file", func(t *testing.T, slot, _ string) {
			if err := os.WriteFile(slot, []byte("locked\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			setFileFlag(t, "uchg", slot)
		}})
	}
	checkBlockedBackupStates(t, states)
}

func setFileFlag(t *testing.T, flag, path string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/chflags", flag, path).CombinedOutput(); err != nil {
		t.Fatalf("chflags: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/usr/bin/chflags", "no"+flag, path).Run() })
}

// Backups termp left under another mode still rotate, and become 0600 as the
// live log does. One its owner cannot read has no handle to tighten it through.
func TestLogRotationTightensOwnBackups(t *testing.T) {
	for _, test := range []struct{ mode, want os.FileMode }{
		{0o644, 0o600}, {0o666, 0o600}, {0o400, 0o600}, {0o600, 0o600}, {0, 0},
	} {
		t.Run(test.mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "termp.log")
			for suffix, content := range map[string]string{"": "live, at the cap\n", ".1": "one\n", ".2": "two\n", ".3": "three\n"} {
				if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				if suffix != "" {
					if err := os.Chmod(path+suffix, test.mode); err != nil {
						t.Fatal(err)
					}
				}
			}
			writer, err := newRotatingLogWriter(path, 16, 3)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			requireMode(t, path, 0o600)
			requireMode(t, path+".1", 0o600)
			for _, suffix := range []string{".2", ".3"} {
				requireMode(t, path+suffix, test.want)
				if err := os.Chmod(path+suffix, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			requireLogFiles(t, map[string]string{path: "", path + ".1": "live, at the cap\n", path + ".2": "one\n", path + ".3": "two\n"})
		})
	}
}

// The access rule refuses a rename but not writing or emptying, as a Windows
// program that holds the log open without delete sharing does.
func TestLogRotationKeepsRecordsWhenLogCannotBeRenamed(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs a macOS access rule that denies deletion")
	}
	checkLogHeldInPlace(t, func(t *testing.T, path string) func() {
		if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", path).CombinedOutput(); err != nil {
			t.Fatalf("chmod +a: %v: %s", err, out)
		}
		release := func() { _ = exec.Command("/bin/chmod", "-N", path).Run() }
		t.Cleanup(release)
		return release
	})
}

// Nothing can be renamed or created in a folder made read-only under a running daemon.
func TestLogRotationKeepsCapInReadOnlyFolder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "termp.log")
	writer, err := newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	largest, writeErr := writeBackupTestRecords(t, writer, path, 0, backupTestRecords)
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

// A live log that can be neither moved nor emptied takes no more records.
func TestLogRotationKeepsCapOnAppendOnlyLog(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("making a file append-only needs root on Linux")
	}
	path := filepath.Join(t.TempDir(), "termp.log")
	writer, err := newRotatingLogWriter(path, detachedLogMaxBytes, detachedLogRetained)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	setFileFlag(t, "uappnd", path)
	largest, writeErr := writeBackupTestRecords(t, writer, path, 0, backupTestRecords)
	t.Logf("largest live log %d, first write error: %v", largest, writeErr)
	if largest > detachedLogMaxBytes {
		t.Errorf("live log reached %d bytes, cap is %d", largest, detachedLogMaxBytes)
	}
	if writeErr == nil {
		t.Error("Write() reported no error for records it dropped")
	}
}
