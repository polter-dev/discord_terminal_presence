package config

import (
	"errors"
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
				if err := os.Remove(file); err != nil {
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
			if err := os.Remove(file); err != nil {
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

// #770, #859: where the old file still exists, a removed link and a removed new
// target keep the last config, as they do when events report deletions.
func TestWatchKeepsConfigWhenLinkIsRemovedNextToDevice(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere an event reports the removed link, and the defaults apply")
	}
	for _, tc := range []struct {
		name             string
		created, repoint bool
	}{
		{"link removed", false, false},
		{"new target removed", false, true},
		{"new target removed, link created after start", true, true},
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
			gone := path
			if tc.repoint {
				gone = filepath.Join(filepath.Dir(file), "other.toml")
				writeDeletedTest(t, gone, deletedHides)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				symlinkOrSkip(t, gone, path)
				awaitEnabled(t, manager, false, "the repoint")
			}
			reloadsUntilQuiet(t, manager)
			before, _ := manager.Current()
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			if n := reloadsUntilQuiet(t, manager); n != 0 {
				t.Errorf("%d reloads", n)
			}
			if cfg, err := manager.Current(); err != nil || cfg.Enabled != before.Enabled || cfg.Pin != "mine" {
				t.Errorf("enabled=%v pin=%q err=%v, want the last config", cfg.Enabled, cfg.Pin, err)
			}
		})
	}
}

// #859: when the periodic check takes a missing config for a deleted one.
func TestPeriodicCheckOfMissingConfig(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		home                   string // below the test's folder, which holds only "kept"
		allWatched, neverFound bool
		want                   bool
	}{
		{"deleted", "gone.toml", true, false, true},
		{"already loaded as missing", "gone.toml", true, true, false},
		{"file still at its place", "kept", false, false, false},
		{"folder gone, may be an ejected drive", "folder/gone.toml", true, false, false},
		{"folder gone, events never expected", "folder/gone.toml", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			writeDeletedTest(t, filepath.Join(dir, "kept"), "")
			if !tc.neverFound {
				writeDeletedTest(t, path, deletedShows)
			}
			manager := NewManagerPath(path)
			defer manager.Close()
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if manager.fileChanged() {
				t.Error("a missing config counts as changed although Watch set no home")
			}
			manager.home, manager.allWatched = filepath.Join(dir, filepath.FromSlash(tc.home)), tc.allWatched
			if got := manager.fileChanged(); got != tc.want {
				t.Errorf("fileChanged() = %v, want %v", got, tc.want)
			}
		})
	}
}

// #859: elsewhere events report a deletion, so there the check leaves a missing config alone.
func TestWatchSetsHomeOnMacOnly(t *testing.T) {
	path, _ := deletedFixture(t, false, false, deletedShows)
	manager := NewManagerPath(path)
	watchForTest(t, manager)
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if got, want := manager.home != "", runtime.GOOS == "darwin"; got != want {
		t.Errorf("home = %q, want one on macOS only", manager.home)
	}
}
