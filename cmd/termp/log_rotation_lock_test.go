package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// openLogWriterWithin opens a writer at path and closes it again. An open still
// blocked after the deadline is a failure; unblock then lets it finish, so no
// goroutine is left holding files in the test's folder.
func openLogWriterWithin(t *testing.T, path string, unblock func()) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		writer, err := newRotatingLogWriter(path, 1<<20, 3)
		if err == nil {
			err = writer.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		unblock()
		<-done
		t.Fatal("newRotatingLogWriter() was still blocked after 5s")
		return nil
	}
}

func requireLockRefused(t *testing.T, path string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("newRotatingLogWriter() accepted the rotation lock path")
	}
	t.Logf("refused: %v", err)
	if !strings.Contains(err.Error(), "rotation lock") || !strings.Contains(err.Error(), filepath.Base(path)+".lock") {
		t.Fatalf("error %q does not name the refused lock path", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("daemon log exists after its lock was refused: %v", err)
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		// CI's Windows runner may create symlinks, so there a skip would hide lost coverage.
		if runtime.GOOS == "windows" && os.Getenv("CI") == "" {
			t.Skipf("creating a symlink on Windows needs elevated privileges or developer mode: %v", err)
		}
		t.Fatal(err)
	}
}

// Issue #735: the rotation lock must be refused where the log itself is.
func TestLogRotationLockRefusesUnsafePath(t *testing.T) {
	t.Run("dangling link", func(t *testing.T) {
		dir := t.TempDir()
		path, target := filepath.Join(dir, "termp.log"), filepath.Join(dir, "created")
		symlinkOrSkip(t, target, path+".lock")
		err := openLogWriterWithin(t, path, func() {})
		if _, statErr := os.Lstat(target); !os.IsNotExist(statErr) {
			t.Errorf("link target was created: %v", statErr)
		}
		requireLockRefused(t, path, err)
	})

	t.Run("link to a file", func(t *testing.T) {
		dir := t.TempDir()
		path, target := filepath.Join(dir, "termp.log"), filepath.Join(dir, "owner-data.txt")
		if err := os.WriteFile(target, []byte("owner data\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(target, old, old); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, target, path+".lock")
		// Holding the target's lock makes any attempt to lock it block.
		held, err := os.OpenFile(target, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		if err := lockLogRotation(held); err != nil {
			t.Fatal(err)
		}
		err = openLogWriterWithin(t, path, func() { unlockLogRotation(held) })
		unlockLogRotation(held)
		requireLockRefused(t, path, err)

		after, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("link target is now %v %v, was %v %v", after.Mode(), after.ModTime(), before.Mode(), before.ModTime())
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "owner data\n" {
			t.Errorf("link target = %q, %v; want it unchanged", data, err)
		}
	})

	t.Run("link to a folder", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "termp.log")
		symlinkOrSkip(t, t.TempDir(), path+".lock")
		requireLockRefused(t, path, openLogWriterWithin(t, path, func() {}))
	})

	t.Run("link loop", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "termp.log")
		symlinkOrSkip(t, path+".lock", path+".lock")
		requireLockRefused(t, path, openLogWriterWithin(t, path, func() {}))
	})

	t.Run("folder", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "termp.log")
		if err := os.Mkdir(path+".lock", 0o700); err != nil {
			t.Fatal(err)
		}
		requireLockRefused(t, path, openLogWriterWithin(t, path, func() {}))
	})
}

func TestLogRotationLockMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX permission bits; ownership is enforced via SID instead")
	}
	for name, mode := range map[string]os.FileMode{"loose": 0o644, "already private": 0o600} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "termp.log")
			if err := os.WriteFile(path+".lock", nil, mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			if err := openLogWriterWithin(t, path, func() {}); err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			if got := after.Mode().Perm(); got != 0o600 {
				t.Errorf("rotation lock mode = %o, want 0600", got)
			}
			if !os.SameFile(before, after) {
				t.Error("rotation lock was replaced, want the existing file kept")
			}
		})
	}
}

// A hard link is an ordinary file owned by the user, so the lock accepts it and
// tightens it, the same as the log itself does; its content is never written.
func TestLogRotationLockHardLink(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "termp.log"), filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(other, path+".lock"); err != nil {
		t.Fatal(err)
	}
	if err := openLogWriterWithin(t, path, func() {}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "data\n" {
		t.Fatalf("hard-linked file = %q, %v; want it unchanged", data, err)
	}
}

// The first handle is opened the way releases before #735 opened the lock, so
// an old and a new daemon must also exclude each other.
func TestLogRotationLockExcludesSecondWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termp.log")
	held, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := lockLogRotation(held); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		writer, err := newRotatingLogWriter(path, 1<<20, 3)
		if err == nil {
			err = writer.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("second writer did not wait for the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlockLogRotation(held)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second writer still blocked after the lock was released")
	}
}
