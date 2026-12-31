package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// reportsWhile counts reload results for d and calls touch five times a second.
func reportsWhile(t *testing.T, manager *Manager, d time.Duration, touch func(at time.Time) error) int {
	t.Helper()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for n, end := 0, time.After(d); ; {
		select {
		case <-manager.Reloads():
			n++
		case at := <-ticker.C:
			if err := touch(at); err != nil {
				t.Fatal(err)
			}
		case <-end:
			return n
		}
	}
}

// #898: a folder in place of the config is not reported again when files in it change its time.
func TestWatchReportsFolderOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	manager := NewManagerPath(path) // reports the folder through LastError, not Reloads
	watchForTest(t, manager)
	if n := reportsWhile(t, manager, 3500*time.Millisecond, func(at time.Time) error {
		return os.Chtimes(path, at, at)
	}); n != 0 || manager.LastError() == nil {
		t.Errorf("%d more reports for an unchanged folder, LastError %v", n, manager.LastError())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeDeletedTest(t, path, "enabled = true\n")
	awaitEnabled(t, manager, true, "replacing the folder by a config")
}
