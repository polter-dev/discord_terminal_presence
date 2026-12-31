package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// #984, #1013: a link that the macOS library cannot open does not keep Watch from starting, whether
// it is the config or sorts before or after it. A refused config is reported through LastError alone,
// presence is off, and a repaired config is noticed.
func TestWatchStartsBesideBadLink(t *testing.T) {
	for _, tc := range []struct {
		name  string
		links map[string]string
	}{
		{"to itself", map[string]string{"config.toml": "config.toml"}},
		{"through a second link", map[string]string{"config.toml": "another", "another": "config.toml"}},
		{"next to a config", map[string]string{"another": "another"}},
		{"through a file", map[string]string{"config.toml": "file/config.toml"}},
		{"through a file, before a config", map[string]string{"another": "file/config.toml"}},
		{"through a file, after a config", map[string]string{"stray": "file/config.toml"}},
		{"too long a name", map[string]string{"config.toml": strings.Repeat("x", 300)}},
		{"too long a name, next to a config", map[string]string{"another": strings.Repeat("x", 300)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.name == "through a file" {
				t.Skip("Windows takes such a path for a missing config, not a refused one")
			}
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			writeDeletedTest(t, filepath.Join(dir, "file"), "")
			for link, target := range tc.links {
				symlinkOrSkip(t, target, filepath.Join(dir, link))
			}
			refused := tc.links["config.toml"] != ""
			if !refused {
				writeDeletedTest(t, path, "enabled = false\n")
			}
			manager := NewManagerPath(path) // reports a refused config through LastError, not Reloads
			watchForTest(t, manager)
			if n := reportsWhile(t, manager, 2500*time.Millisecond, func(time.Time) error {
				return os.WriteFile(filepath.Join(dir, "unrelated"), nil, 0o600)
			}); n != 0 {
				t.Errorf("%d more reports for an unchanged config", n)
			}
			select {
			case err := <-manager.WatchErrors():
				t.Errorf("reported as a watcher error too: %v", err)
			default:
			}
			if cfg, err := manager.Current(); cfg.Enabled || (err != nil) != refused {
				t.Errorf("enabled=%v, error %v", cfg.Enabled, err)
			}
			replaceBy(t, path, func(next string) { writeDeletedTest(t, next, "enabled = true\n") })
			awaitEnabled(t, manager, true, "repairing the config")
		})
	}
}

// #1013: a config folder that cannot be listed is still an error, so that callers report it and try again.
func TestWatchFailsWhenFolderIsUnreadable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only the macOS library lists the folder")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the folder's mode")
	}
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeDeletedTest(t, path, "enabled = true\n")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	manager := NewManagerPath(path)
	if err := manager.Watch(t.Context()); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Watch() = %v, want a permission error", err)
	}
	if cfg, err := manager.Current(); cfg.Enabled || err == nil {
		t.Errorf("enabled=%v, error %v", cfg.Enabled, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	watchForTest(t, manager)
	awaitEnabled(t, manager, true, "making the folder readable")
}

// #1013: a file that vanishes between the library's listing of the folder and its look at the file,
// as when an editor saves, does not make adding the folder fail. Without this about one in three did.
func TestAddDirWhileFilesVanish(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only the macOS library lists the folder")
	}
	dir := t.TempDir()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				writeDeletedTest(t, filepath.Join(dir, "next"), "")
				if err := os.Rename(filepath.Join(dir, "next"), filepath.Join(dir, "config.toml")); err != nil {
					t.Error(err)
				}
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	for range 300 {
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			t.Fatal(err)
		}
		err = addDir(watcher, dir)
		_ = watcher.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// #984: a loop in place of the config's folder is still reported, so that callers try again.
func TestWatchFailsWhenFolderIsLinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the library watches the folder above the link here")
	}
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "termp")
	symlinkOrSkip(t, "termp", dir)
	manager := NewManagerPath(filepath.Join(dir, "config.toml"))
	defer manager.Close()
	if err := manager.Watch(t.Context()); err == nil {
		t.Error("Watch() = nil")
	}
}
