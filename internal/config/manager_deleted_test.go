package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

const (
	deletedShows = "enabled = true\npin = \"mine\"\n[privacy]\nshow_directory = true\n" // the defaults hide more
	deletedHides = "enabled = false\npin = \"mine\"\n"                                  // the defaults show more
)

// deletedFixture makes conf/config.toml, as a file or as a link to home/termp.toml. With device,
// both folders hold a link to /dev/null, so on macOS only the periodic check looks at them.
func deletedFixture(t *testing.T, linked, device bool, body string) (path, file string) {
	t.Helper()
	root := t.TempDir()
	path = filepath.Join(root, "conf", "config.toml")
	file = path
	for _, dir := range []string{"conf", "home"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if device {
			if runtime.GOOS == "windows" {
				t.Skip("Windows has no /dev/null to link to")
			}
			symlinkOrSkip(t, os.DevNull, filepath.Join(root, dir, "extra"))
		}
	}
	if linked {
		file = filepath.Join(root, "home", "termp.toml")
		symlinkOrSkip(t, file, path)
	}
	writeDeletedTest(t, file, body)
	return path, file
}

func writeDeletedTest(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Error(err)
	}
}

// awaitManager waits until ok accepts the manager, which it may read under the lock.
func awaitManager(t *testing.T, manager *Manager, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		manager.mu.RLock()
		done := ok()
		manager.mu.RUnlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not within 10s: %s", what)
		}
	}
}

// #859: deleting the config returns to the defaults, at once if they hide more
// and after the hold if they show more, also where events do not report it.
func TestWatchNoticesDeletedConfig(t *testing.T) {
	for _, tc := range []struct {
		name           string
		linked, device bool
	}{
		{"file", false, false},
		{"file, device in the folder", false, true},
		{"linked file", true, false},
		{"linked file, device in both folders", true, true},
	} {
		t.Run(tc.name+"/defaults hide more", func(t *testing.T) {
			t.Parallel()
			path, file := deletedFixture(t, tc.linked, tc.device, deletedShows)
			// Nothing here may need the hold, so it never ends.
			manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, time.Hour)
			watchForTest(t, manager)
			for _, after := range []string{"the first deletion", "the second deletion"} {
				if err := removeInUse(file); err != nil {
					t.Fatal(err)
				}
				awaitManager(t, manager, "defaults after "+after, func() bool {
					return !manager.current.Privacy.ShowDirectory && manager.current.Pin == ""
				})
				reloadsUntilQuiet(t, manager) // events may report one deletion more than once
				if n := reloadsUntilQuiet(t, manager); n != 0 {
					t.Errorf("%d more reports for a config that stays missing", n)
				}
				// Hides the directory too, so that putting it back needs no hold.
				writeDeletedTest(t, file, "enabled = true\npin = \"back\"\n")
				awaitManager(t, manager, "the config that came back", func() bool { return manager.current.Pin == "back" })
			}
		})
		t.Run(tc.name+"/defaults show more", func(t *testing.T) {
			t.Parallel()
			path, file := deletedFixture(t, tc.linked, tc.device, deletedHides)
			// The hold ends when the test sets the horizon to 0, not by the clock.
			manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, time.Hour)
			watchForTest(t, manager)
			if err := removeInUse(file); err != nil {
				t.Fatal(err)
			}
			awaitManager(t, manager, "a hold for the deletion", func() bool { return manager.pendingLoosening.retry != nil })
			if cfg, err := manager.Current(); err != nil || cfg.Enabled || cfg.Pin != "mine" {
				t.Fatalf("during the hold: enabled=%v pin=%q err=%v, want the last config", cfg.Enabled, cfg.Pin, err)
			}
			manager.mu.Lock()
			manager.horizon = 0
			manager.mu.Unlock()
			if err := manager.Reload(); err != nil { // stands in for the retry
				t.Fatal(err)
			}
			if cfg, err := manager.Current(); err != nil || !cfg.Enabled || cfg.Pin != "" {
				t.Errorf("after the hold: enabled=%v pin=%q err=%v, want the defaults", cfg.Enabled, cfg.Pin, err)
			}
		})
	}
}

// #859: a save that removes the file and writes it again while the reload still looks at the
// missing file never shows the defaults. If the file is then deleted for good, that is noticed.
func TestWatchIgnoresShortDisappearance(t *testing.T) {
	for _, again := range []bool{false, true} {
		name := map[bool]string{false: "written again", true: "written again, then deleted"}[again]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path, _ := deletedFixture(t, false, true, deletedShows)
			var armed atomic.Bool
			var reads atomic.Int32 // since armed
			snapshot := func(p string) fileSnapshot {
				if !armed.Load() {
					return snapshotConfigFile(p)
				}
				n := reads.Add(1)
				if n == 3 { // the reload has seen the file missing twice
					writeDeletedTest(t, path, "enabled = true\npin = \"new\"\n")
				}
				snap := snapshotConfigFile(p)
				if n == 3 && again {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
				}
				return snap
			}
			manager := newManagerPathWithHorizon(path, snapshot, time.Now, time.Sleep, time.Hour)
			watchForTest(t, manager)
			armed.Store(true)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			want := "new"
			if again {
				want = ""
			}
			select {
			case result := <-manager.Reloads():
				if result.Err != nil || result.Config.Pin != want {
					t.Errorf("first reload gave pin %q, err %v, want pin %q", result.Config.Pin, result.Err, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no reload within 10s")
			}
		})
	}
}

// #770, #859: whatever happened before, a removed link and a removed new target
// keep the last config.
func TestWatchKeepsConfigWhenLinkIsRemovedNextToDevice(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere an event reports the removed link, and the defaults apply")
	}
	for _, tc := range []struct {
		name                      string
		created, repoint, oldGone bool // set up before the last step
		removeLink                bool // the last step; otherwise the target is removed
	}{
		{"link removed", false, false, false, true},
		{"new target removed", false, true, false, false},
		{"new target removed, link created after start", true, true, false, false},
		{"link removed after its old target", false, true, true, true},
		{"new target removed after the old one", false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, file := deletedFixture(t, true, true, deletedShows)
			if tc.created {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, 50*time.Millisecond)
			watchForTest(t, manager)
			if tc.created {
				symlinkOrSkip(t, file, path)
				awaitManager(t, manager, "the created link", func() bool { return manager.current.Pin == "mine" })
			}
			gone := file
			if tc.repoint {
				gone = filepath.Join(filepath.Dir(file), "other.toml")
				writeDeletedTest(t, gone, deletedHides)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				symlinkOrSkip(t, gone, path)
				awaitEnabled(t, manager, false, "the repoint")
			}
			if tc.oldGone {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			if tc.removeLink {
				gone = path
			}
			reloadsUntilQuiet(t, manager)
			before, _ := manager.Current()
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			// Twice, because a check, a settle, a hold and another settle can outlast one wait.
			if n := reloadsUntilQuiet(t, manager) + reloadsUntilQuiet(t, manager); n != 0 {
				t.Errorf("%d reloads", n)
			}
			if cfg, err := manager.Current(); err != nil || cfg.Enabled != before.Enabled || cfg.Pin != "mine" {
				t.Errorf("enabled=%v pin=%q err=%v, want the last config", cfg.Enabled, cfg.Pin, err)
			}
		})
	}
}

// #859: a config whose folder disappears, or is replaced by another one, was not deleted. That is
// how an ejected drive looks: a volume mounted on a folder leaves that folder behind, empty.
func TestWatchKeepsConfigWhenFolderDisappears(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		linked, device, replaced bool
	}{
		{"config folder replaced", false, false, true},
		{"config folder replaced, device", false, true, true},
		{"target's folder replaced", true, false, true},
		{"target's folder replaced, device", true, true, true},
		{"config folder gone, device", false, true, false},
		{"target's folder gone, device", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, file := deletedFixture(t, tc.linked, tc.device, deletedHides)
			manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, 50*time.Millisecond)
			watchForTest(t, manager)
			folder, away := filepath.Dir(file), filepath.Join(filepath.Dir(filepath.Dir(file)), "away")
			if err := renameInUse(folder, away); err != nil {
				t.Fatal(err)
			}
			if tc.replaced {
				if err := os.Mkdir(folder, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// Twice, because a check, a settle, a hold and another settle can outlast one wait.
			if n := reloadsUntilQuiet(t, manager) + reloadsUntilQuiet(t, manager); n != 0 {
				t.Errorf("%d reloads", n)
			}
			if cfg, err := manager.Current(); err != nil || cfg.Enabled || cfg.Pin != "mine" {
				t.Errorf("enabled=%v pin=%q err=%v, want the last config", cfg.Enabled, cfg.Pin, err)
			}
			if tc.replaced {
				if err := os.Remove(folder); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(away, folder); err != nil {
				t.Fatal(err)
			}
			writeDeletedTest(t, file, "enabled = false\npin = \"back\"\n")
			awaitManager(t, manager, "an edit after the folder is back", func() bool { return manager.current.Pin == "back" })
		})
	}
}

// #859: what the periodic check takes for a deleted config, step by step. Watch asks it on macOS only.
func TestFileDeleted(t *testing.T) {
	skipOpenFolder(t)
	for _, tc := range []struct {
		name string
		act  func(manager *Manager, file string) error // file is the config or what it links to
		want bool
	}{
		{"deleted", func(_ *Manager, file string) error { return os.Remove(file) }, true},
		{"folder deleted", func(_ *Manager, file string) error { return os.RemoveAll(filepath.Dir(file)) }, false},
		{"folder replaced", func(_ *Manager, file string) error {
			dir := filepath.Dir(file)
			return errors.Join(os.Rename(dir, dir+".old"), os.Mkdir(dir, 0o755))
		}, false},
		{"folder unreadable", func(_ *Manager, file string) error { return os.Chmod(filepath.Dir(file), 0) }, false},
		{"another file loaded, then deleted", func(manager *Manager, file string) error {
			return errors.Join(
				os.WriteFile(file+".new", []byte(deletedHides+"# new\n"), 0o600),
				os.Rename(file+".new", file), manager.Reload(), os.Remove(file))
		}, false}, // the check has not seen where that one was loaded from
	} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, linked %v", tc.name, linked), func(t *testing.T) {
				path, file := deletedFixture(t, linked, false, deletedHides)
				manager := NewManagerPath(path)
				defer manager.Close()
				if err := manager.Reload(); err != nil { // finds the config's place, as in Watch
					t.Fatal(err)
				}
				var last lastFound
				t.Cleanup(func() { last.set(nil, nil) })
				if manager.fileDeleted(&last) {
					t.Fatal("a config that is there counts as deleted")
				}
				t.Cleanup(func() { os.Chmod(filepath.Dir(file), 0o755) })
				if err := tc.act(manager, file); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if got := manager.fileDeleted(&last); got != tc.want {
						t.Errorf("fileDeleted() = %v, want %v", got, tc.want)
					}
				}
				if !tc.want {
					return
				}
				if err := manager.Reload(); err != nil {
					t.Fatal(err)
				}
				if manager.fileDeleted(&last) {
					t.Error("a config already loaded as missing counts as deleted again")
				}
			})
		}
	}
}

// skipOpenFolder skips tests that move or delete a folder which the check holds open.
func skipOpenFolder(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("only macOS asks this, and Windows does not let go of a folder that is open")
	}
}

// #859: another volume mounted at the same place has a folder with the same device and inode
// numbers. What tells them apart is that the folder held open is gone.
func TestSameFolderNeedsMoreThanNumbers(t *testing.T) {
	skipOpenFolder(t)
	dir := t.TempDir()
	open := func(path string) *os.File {
		t.Helper()
		held, err := openFolder(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Close() })
		return held
	}
	if !sameFolder(dir, open(dir)) {
		t.Error("a folder is not the same as itself")
	}
	if sameFolder(dir, open(t.TempDir())) {
		t.Error("two folders are the same")
	}
	gone := open(dir)
	gone.Close() // fails like a folder whose volume is gone, while the numbers at dir stay equal
	if sameFolder(dir, gone) {
		t.Error("equal numbers count although the folder held is gone")
	}
	if sameFolder(dir, nil) {
		t.Error("a folder that could not be opened counts as the same")
	}
	file := filepath.Join(dir, "file")
	writeDeletedTest(t, file, "")
	if held, err := openFolder(file); err == nil {
		held.Close()
		t.Error("something that is not a folder was opened")
	}
}

// #770, #859: a config that was not found because its link was gone stays, although its file was
// deleted before the link came back.
func TestFileDeletedForgetsHomeWithoutLink(t *testing.T) {
	skipOpenFolder(t)
	path, file := deletedFixture(t, true, false, deletedHides)
	manager := NewManagerPath(path)
	defer manager.Close()
	if err := manager.Reload(); err != nil { // finds the config's place, as in Watch
		t.Fatal(err)
	}
	var last lastFound
	t.Cleanup(func() { last.set(nil, nil) })
	for _, step := range []struct {
		name string
		act  func() error
	}{
		{"the start", func() error { return nil }},
		{"the link was removed", func() error { return os.Remove(path) }},
		{"the file was deleted and the link came back", func() error { return errors.Join(os.Remove(file), os.Symlink(file, path)) }},
	} {
		if err := step.act(); err != nil {
			t.Fatal(err)
		}
		if manager.fileDeleted(&last) {
			t.Errorf("the config counts as deleted after %s", step.name)
		}
	}
}

// #770, #859: a config loaded from another file stays when the link is put back to the first
// file, which is gone by now, even if a reload in between did not settle.
func TestFileDeletedForgetsHomeAfterRepoint(t *testing.T) {
	skipOpenFolder(t)
	path, file := deletedFixture(t, true, false, deletedShows)
	other := filepath.Join(filepath.Dir(file), "other.toml")
	writeDeletedTest(t, other, deletedHides)
	manager := NewManagerPath(path)
	defer manager.Close()
	var last lastFound
	t.Cleanup(func() { last.set(nil, nil) })
	relink := func(target string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, target, path)
	}
	check := func(after string) {
		t.Helper()
		if manager.fileDeleted(&last) {
			t.Errorf("the config counts as deleted after %s", after)
		}
	}
	if err := manager.Reload(); err != nil { // finds the config's place, as in Watch
		t.Fatal(err)
	}
	check("the start")
	relink(other)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	check("the repoint")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	manager.seen = fileSnapshot{exists: true} // as after a reload that did not settle
	manager.mu.Unlock()
	relink(file)
	check("the link was put back")
}

// #859: a config folder that is deleted and made again while termp runs has no events any more.
func TestWatchNoticesDeletedConfigInRecreatedFolder(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere the check leaves a missing config to events")
	}
	t.Parallel()
	path, _ := deletedFixture(t, false, false, deletedShows)
	manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, 50*time.Millisecond)
	watchForTest(t, manager)
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	awaitManager(t, manager, "defaults for the deleted folder", func() bool { return manager.current.Pin == "" })
	if err := os.Mkdir(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDeletedTest(t, path, deletedShows)
	awaitManager(t, manager, "the config in the new folder", func() bool { return manager.current.Pin == "mine" })
	reloadsUntilQuiet(t, manager)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	awaitManager(t, manager, "defaults for the deleted config", func() bool { return manager.current.Pin == "" })
}
