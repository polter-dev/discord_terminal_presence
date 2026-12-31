//go:build !windows

// FIFO and symlink behavior is exercised on Unix only: syscall.Mkfifo does
// not exist on Windows, and creating a symlink there needs elevation the CI
// runner does not have.

package config

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestHuntFifoConfigPathDoesNotHang is the #576 reproduction: a named pipe
// with no writer at the config path used to block os.Open inside
// snapshotConfigFile forever, since it opened with no O_NONBLOCK and no mode
// check. Every settled-read path funnels through snapshotConfigFile
// (LoadPath, LoadPathReadOnly, LoadPathUnsettled, manager construction, and
// Manager.Reload), so this hung the whole read path. Manager.Reload also
// holds reloadMu on the fsnotify goroutine, so the watcher stopped too.
// Unix only: Windows named pipes are a different object entirely and are
// not reachable through a filesystem path the same way.
func TestHuntFifoConfigPathDoesNotHang(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s) = %v", path, err)
	}

	type result struct {
		cfg     Config
		settled bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		cfg, settled, err := LoadPathReadOnly(path)
		done <- result{cfg: cfg, settled: settled, err: err}
	}()

	select {
	case r := <-done:
		if r.err == nil {
			t.Fatalf("LoadPathReadOnly() on a FIFO config path = nil error, want a refusal error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("UNBOUNDED: LoadPathReadOnly on a FIFO config path did not return within 5s")
	}
}

// TestHuntFifoConfigPathDoesNotHangManagerConstruction is the manager
// construction counterpart: NewManagerPath must not hang either, since a
// stuck construction call also means a stuck daemon startup.
func TestHuntFifoConfigPathDoesNotHangManagerConstruction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s) = %v", path, err)
	}

	done := make(chan *Manager, 1)
	go func() {
		done <- NewManagerPath(path)
	}()

	select {
	case <-done:
		// Construction must complete (fail-closed, presence off), not hang.
	case <-time.After(5 * time.Second):
		t.Fatal("UNBOUNDED: NewManagerPath on a FIFO config path did not return within 5s")
	}
}

// TestSymlinkedConfigPathStillReadable is the lead-review regression for the
// #576 fix: pointing the config path at a symlink (a common dotfiles-repo
// setup, where ~/.config/termp/config.toml is a symlink into a separately
// version-controlled directory) must keep working. The first cut of the fix
// used os.Lstat, which does not follow symlinks and refused every symlinked
// config outright. Reading through a symlink is equivalent to reading
// whatever the user could already open by that path directly, so it is not
// a new capability the way InitFile's write-side symlink refusal defends
// against, and snapshotConfigFile now uses os.Stat (which follows the link)
// instead.
func TestSymlinkedConfigPathStillReadable(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real-config.toml")
	writeConfig(t, real, "enabled = true\n")

	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "config.toml")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("Symlink(%s, %s) = %v", real, link, err)
	}

	cfg, settled, err := LoadPathReadOnly(link)
	if err != nil {
		t.Fatalf("LoadPathReadOnly() on a symlinked config path = %v, want a successful load", err)
	}
	if !settled {
		t.Fatal("LoadPathReadOnly() on a symlinked config path = unsettled, want settled")
	}
	if !cfg.Enabled {
		t.Fatal("LoadPathReadOnly() on a symlinked config path = enabled false, want true")
	}
}

// TestSymlinkToFifoConfigPathDoesNotHang confirms the symlink fix does not
// reopen the #576 hang: a symlink whose target is a FIFO, not a regular
// file, must still be refused. os.Stat follows the link and reports the
// FIFO's mode, so this is caught the same way a direct FIFO is.
func TestSymlinkToFifoConfigPathDoesNotHang(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "real-fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%s) = %v", fifo, err)
	}
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "config.toml")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatalf("Symlink(%s, %s) = %v", fifo, link, err)
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := LoadPathReadOnly(link)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("LoadPathReadOnly() on a symlink-to-FIFO config path = nil error, want a refusal error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("UNBOUNDED: LoadPathReadOnly on a symlink-to-FIFO config path did not return within 5s")
	}
}

// #770: a running watch survives the config link pointing at a named pipe. The
// last config stays, and the next good link is loaded.
func TestWatchSurvivesConfigRepointedToFifo(t *testing.T) {
	t.Parallel()
	dir, other := t.TempDir(), t.TempDir()
	link, work, private, fifo := filepath.Join(dir, "config.toml"), filepath.Join(other, "work.toml"), filepath.Join(other, "private.toml"), filepath.Join(other, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}
	for file, body := range map[string]string{work: "enabled = true\n", private: "enabled = false\n"} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symlinkOrSkip(t, work, link)
	manager := NewManagerPath(link)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	relink := func(target string) {
		t.Helper()
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, target, link)
	}
	// Every wait below has a deadline, so a watch blocked on the pipe fails the test instead of hanging it.
	relink(fifo)
	for deadline := time.Now().Add(10 * time.Second); manager.LastError() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the pipe was not reported as a config error within 10s")
		}
	}
	if cfg, _ := manager.Current(); !cfg.Enabled {
		t.Error("the pipe replaced the last config")
	}
	relink(private)
	awaitEnabled(t, manager, false, "repointing from the pipe to a good file")
}

// #805 B: a config that cannot be read is reported once, and loaded once chmod
// makes it readable, which changes neither its content, time nor size.
func TestWatchLoadsConfigOnceReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	for name, viaLink := range map[string]bool{"link repointed": true, "plain file replaced": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path, work, private := filepath.Join(dir, "config.toml"), filepath.Join(dir, "work.toml"), filepath.Join(dir, "private.toml")
			for file, mode := range map[string]os.FileMode{work: 0o600, private: 0} {
				body := "enabled = true\n"
				if file == private {
					body = "enabled = false\n"
				}
				if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, mode); err != nil {
					t.Fatal(err)
				}
			}
			use := func(file string) {
				t.Helper()
				from := file
				if viaLink {
					from = filepath.Join(dir, "l")
					symlinkOrSkip(t, file, from)
				}
				if err := os.Rename(from, path); err != nil {
					t.Fatal(err)
				}
			}
			use(work)
			manager := NewManagerPath(path)
			watchForTest(t, manager)
			use(private)
			for deadline := time.Now().Add(10 * time.Second); manager.LastError() == nil; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the unreadable config was not reported within 10s")
				}
			}
			reloadsUntilQuiet(t, manager) // events may report the replacement more than once
			if n := reloadsUntilQuiet(t, manager); n != 0 {
				t.Errorf("%d more reports for a config that stays unreadable", n)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			awaitEnabled(t, manager, false, "chmod made the config readable")
		})
	}
}

// #806: a watch that starts while a link in the config folder leads to a pipe,
// device, socket or folder neither blocks nor fails, and loads the next good config.
func TestWatchStartsOnNonRegularTarget(t *testing.T) {
	for _, tc := range []struct{ name, target, linkName string }{
		{"pipe", "pipe", "config.toml"},
		{"device", "/dev/zero", "config.toml"},
		{"folder", "folder", "config.toml"},
		{"socket", "socket", "config.toml"},
		{"another link leads to a pipe", "pipe", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			other, err := os.MkdirTemp("", "t") // t.TempDir is too long for a socket path on macOS
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(other) })
			path, private, target := filepath.Join(dir, "config.toml"), filepath.Join(other, "private.toml"), tc.target
			if !filepath.IsAbs(target) {
				target = filepath.Join(other, target)
			}
			if err := os.WriteFile(private, []byte("enabled = false\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			switch tc.target {
			case "pipe":
				if err := syscall.Mkfifo(target, 0o600); err != nil {
					t.Skipf("named pipes unavailable here: %v", err)
				}
			case "folder":
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
			case "socket":
				l, err := net.Listen("unix", target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { l.Close() })
			}
			symlinkOrSkip(t, target, filepath.Join(dir, tc.linkName))
			nonRegular := tc.linkName == "config.toml"
			if !nonRegular {
				if err := os.WriteFile(path, []byte("enabled = true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			manager := NewManagerPath(path)
			defer manager.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan error, 1)
			go func() { started <- manager.Watch(ctx) }()
			select {
			case err := <-started:
				if err != nil {
					t.Fatalf("Watch() = %v", err)
				}
			case <-time.After(5 * time.Second):
				if tc.target == "pipe" { // opening the other end lets the blocked open return
					end, err := os.OpenFile(target, os.O_RDWR|syscall.O_NONBLOCK, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer end.Close()
					cancel()
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						t.Error("Watch is still blocked after the pipe was opened")
					}
				}
				t.Fatal("Watch did not return within 5s")
			}
			if _, err := manager.Current(); (err != nil) != nonRegular {
				t.Errorf("config error = %v, want one: %v", err, nonRegular)
			}
			if n := reloadsUntilQuiet(t, manager); n != 0 {
				t.Errorf("%d more reports for a config that did not change", n)
			}
			next := filepath.Join(other, "next")
			symlinkOrSkip(t, private, next)
			if err := os.Rename(next, path); err != nil {
				t.Fatal(err)
			}
			awaitEnabled(t, manager, false, "repointing to a good file")
			if err := os.WriteFile(private, []byte("enabled = true\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			awaitEnabled(t, manager, true, "editing the good file")
		})
	}
}

// #898: a link to something that is not a file is reported once, although other programs keep
// changing the target's times (any of them writing to /dev/null does). The last config stays.
func TestWatchReportsRefusedTargetOnce(t *testing.T) {
	for _, kind := range []string{"null device", "pipe", "folder"} {
		for _, running := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, linked while running %v", kind, running), func(t *testing.T) {
				t.Parallel()
				dir, other := t.TempDir(), t.TempDir()
				path, target, private := filepath.Join(dir, "config.toml"), filepath.Join(other, "target"), filepath.Join(other, "private.toml")
				writeConfig(t, private, "enabled = false\n")
				touch := func(at time.Time) error { return os.Chtimes(target, at, at) }
				switch kind {
				case "null device":
					target = os.DevNull // never touched here: the rest of the machine does that
					touch = func(time.Time) error { return nil }
				case "pipe":
					if err := syscall.Mkfifo(target, 0o600); err != nil {
						t.Skipf("named pipes unavailable here: %v", err)
					}
					// Both ends, so that nothing blocks.
					end, err := os.OpenFile(target, os.O_RDWR|syscall.O_NONBLOCK, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer end.Close()
					touch = func(at time.Time) error {
						if _, err := end.Write([]byte("x")); err != nil {
							return err
						}
						return os.Chtimes(target, at, at)
					}
				case "folder":
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				relink := func(to string) {
					t.Helper()
					symlinkOrSkip(t, to, filepath.Join(other, "next"))
					if err := os.Rename(filepath.Join(other, "next"), path); err != nil {
						t.Fatal(err)
					}
				}

				want := 0 // construction reports through LastError
				if running {
					want = 1
					writeConfig(t, path, "enabled = true\npin = \"mine\"\n")
				} else {
					relink(target)
				}
				manager := NewManagerPath(path)
				watchForTest(t, manager)
				if running {
					relink(target)
				}
				if n := reportsWhile(t, manager, 3500*time.Millisecond, touch); n != want {
					t.Errorf("%d reports for one unchanged target, want %d", n, want)
				}
				if cfg, err := manager.Current(); err == nil || cfg.Enabled != running || (cfg.Pin == "mine") != running {
					t.Errorf("enabled=%v pin=%q err=%v, want an error and the last config", cfg.Enabled, cfg.Pin, err)
				}

				relink(dir) // another target of the wrong kind is a new problem
				if n := reportsWhile(t, manager, 2500*time.Millisecond, touch); n != 1 {
					t.Errorf("%d reports for the next target, want 1", n)
				}
				relink(private)
				awaitEnabled(t, manager, false, "repointing to a good file")
			})
		}
	}
}

// #983: see checkBrake. The pipe takes the place of the link's file, so that macOS watches it.
// Linux gives no events for writing to a pipe, so it passes there either way.
func TestWatchBrakesPipeEvents(t *testing.T) {
	t.Parallel()
	path, target := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "target")
	writeConfig(t, target, "enabled = true\n")
	symlinkOrSkip(t, target, path)
	manager, reads := countingManager(path)
	watchForTest(t, manager)

	var end *os.File // both ends, so that nothing blocks
	replaceBy(t, target, func(next string) {
		if err := syscall.Mkfifo(next, 0o600); err != nil {
			t.Skipf("named pipes unavailable here: %v", err)
		}
		var err error
		if end, err = os.OpenFile(next, os.O_RDWR|syscall.O_NONBLOCK, 0); err != nil {
			t.Fatal(err)
		}
	})
	defer end.Close()
	one := make([]byte, 1)
	checkBrake(t, manager, reads, path, func() error {
		if _, err := end.Write(one); err != nil {
			return err
		}
		_, err := end.Read(one) // so that the pipe never fills up
		return err
	})
}

// A check finds another kind of thing with the same device and inode number, which a system may
// give out again: here a file had the folder's.
func TestFileChangedSeesAnotherKindWithSameInode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeConfig(t, path, "enabled = true\n")
	manager := NewManagerPath(path)
	defer manager.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	folder, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Sys points into the FileInfo, which is what os.SameFile compares.
	seen, now := manager.seen.info.Sys().(*syscall.Stat_t), folder.Sys().(*syscall.Stat_t)
	seen.Dev, seen.Ino = now.Dev, now.Ino
	if !os.SameFile(manager.seen.info, folder) {
		t.Fatal("precondition not established: not the same file")
	}
	if !manager.fileChanged() {
		t.Error("a folder in place of the config is not a change")
	}
}
