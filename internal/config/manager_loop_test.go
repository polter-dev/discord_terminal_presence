package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// #984: a link loop at the start, in the config or next to it, does not keep Watch from starting.
// It is reported through LastError alone, presence is off, and a repaired config is noticed.
func TestWatchStartsOnLinkLoop(t *testing.T) {
	for _, tc := range []struct {
		name  string
		links map[string]string
	}{
		{"to itself", map[string]string{"config.toml": "config.toml"}},
		{"through a second link", map[string]string{"config.toml": "another", "another": "config.toml"}},
		{"next to a config", map[string]string{"another": "another"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			for link, target := range tc.links {
				symlinkOrSkip(t, target, filepath.Join(dir, link))
			}
			refused := tc.links["config.toml"] != ""
			if !refused {
				writeDeletedTest(t, path, "enabled = false\n")
			}
			manager := NewManagerPath(path) // reports a loop through LastError, not Reloads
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
