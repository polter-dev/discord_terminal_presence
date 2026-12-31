package config

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// openHandles returns the open descriptors of dir in this process.
func openHandles(t *testing.T, dir string) (fds []int) {
	t.Helper()
	var want, got syscall.Stat_t
	if err := syscall.Stat(dir, &want); err != nil {
		t.Fatal(err)
	}
	for fd := range 1024 {
		if syscall.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			fds = append(fds, fd)
		}
	}
	return fds
}

// #969: the check holds the config's folder open once, in the way that lets its volume be ejected,
// and lets go of it when the path leads elsewhere and when Watch ends.
func TestWatchHoldsOneFolder(t *testing.T) {
	path, file := deletedFixture(t, true, true, deletedHides) // the device keeps the library out of the folder
	folder := filepath.Dir(file)
	expect := func(after string, want int) {
		t.Helper()
		if fds := openHandles(t, folder); len(fds) != want {
			t.Errorf("the folder is open %d times after %s, want %d", len(fds), after, want)
		}
	}
	manager := NewManagerPath(path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer manager.Close()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	expect("the start", 1)
	for _, fd := range openHandles(t, folder) {
		const evtOnly = 0x8000 // O_EVTONLY
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
		if errno != 0 || flags&evtOnly == 0 {
			t.Errorf("the folder is open with flags %#x (%v), which keep its volume from being ejected", flags, errno)
		}
	}
	cancel()
	for deadline := time.Now().Add(2 * time.Second); len(openHandles(t, folder)) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	expect("the end of Watch", 0)

	// The steps of the check, without waiting for it.
	var last lastFound
	defer last.set(nil)
	other := filepath.Join(t.TempDir(), "other.toml")
	writeDeletedTest(t, other, deletedHides)
	for _, step := range []struct {
		name string
		act  func() error
		want int
	}{
		{"a check", func() error { return nil }, 1},
		{"a check without a change", func() error { return nil }, 1},
		{"a replaced file", func() error {
			writeDeletedTest(t, file+".new", deletedHides+"# new\n")
			return os.Rename(file+".new", file)
		}, 1},
		{"a repoint", func() error { replaceBy(t, path, func(next string) { symlinkOrSkip(t, other, next) }); return nil }, 0},
		{"the link put back", func() error { replaceBy(t, path, func(next string) { symlinkOrSkip(t, file, next) }); return nil }, 1},
		{"a deletion", func() error { return os.Remove(file) }, 1},
		{"a removed link", func() error { return os.Remove(path) }, 0},
	} {
		if err := step.act(); err != nil {
			t.Fatal(err)
		}
		manager.fileDeleted(&last)
		expect(step.name, step.want)
	}
}
