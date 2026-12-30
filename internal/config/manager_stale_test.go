package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// staleFixture reaches the config through a folder link outside every watched
// directory, so relinking it causes no event and only the periodic check sees it.
func staleFixture(t *testing.T, files map[string]string, first string) (path string, unlink func() error, link func(folder string) error) {
	t.Helper()
	root := t.TempDir()
	for folder, body := range files {
		if err := os.Mkdir(filepath.Join(root, folder), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, folder, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(root, "conf")
	symlinkOrSkip(t, filepath.Join(root, first), conf)
	return filepath.Join(conf, "config.toml"),
		func() error { return os.Remove(conf) },
		func(folder string) error { return os.Symlink(filepath.Join(root, folder), conf) }
}

func watchForTest(t *testing.T, manager *Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); manager.Close() })
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}
}

// #805 A: the check looks at private, but the path leads to work for as long as
// the reload reads it. The check must not take private for loaded.
func TestWatchLoadsFileRelinkedDuringReload(t *testing.T) {
	t.Parallel()
	path, unlink, link := staleFixture(t, map[string]string{
		"start": "enabled = true\n", "private": "enabled = false\n", "work": "enabled = true\npin = \"vim\"\n",
	}, "start")
	var armed atomic.Bool
	var reads atomic.Int32 // since armed
	snapshot := func(p string) fileSnapshot {
		if !armed.Load() {
			return snapshotConfigFile(p)
		}
		n := reads.Add(1)
		if n == 1 {
			if err := errors.Join(unlink(), link("work")); err != nil {
				t.Error(err)
			}
		}
		snap := snapshotConfigFile(p)
		if n == 2 { // two equal reads settle the reload
			if err := errors.Join(unlink(), link("private")); err != nil {
				t.Error(err)
			}
		}
		return snap
	}
	manager := newManagerPathWithHorizon(path, snapshot, time.Now, time.Sleep, 50*time.Millisecond)
	watchForTest(t, manager)

	if err := unlink(); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if err := link("private"); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-manager.Reloads():
		if result.Err != nil || result.Config.Pin != "vim" {
			t.Fatalf("precondition not established: the first reload gave pin %q, err %v, want work's", result.Config.Pin, result.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("precondition not established: no reload within 10s of the relink")
	}
	awaitEnabled(t, manager, false, "the last relink, to private")
	if n := reloadsUntilQuiet(t, manager); n != 1 {
		t.Errorf("%d reloads for the last relink, want 1", n)
	}
}

// #805 C: a file that vanishes while its loosening change is held leaves the
// last config, not defaults that turn presence on, and is loaded once it is back.
func TestWatchKeepsConfigWhenFileVanishesDuringHold(t *testing.T) {
	t.Parallel()
	path, unlink, link := staleFixture(t, map[string]string{
		"private": "enabled = false\npin = \"last\"\n", "loose": "pin = \"loose\"\n",
	}, "private")
	var flicker atomic.Bool
	snapshot := func(p string) fileSnapshot {
		if flicker.CompareAndSwap(true, false) {
			return fileSnapshot{}
		}
		return snapshotConfigFile(p)
	}
	// The hold ends when the test sets the horizon to 0, not by the clock.
	manager := newManagerPathWithHorizon(path, snapshot, time.Now, time.Sleep, time.Hour)
	setHorizon := func(d time.Duration) {
		manager.mu.Lock()
		manager.horizon = d
		manager.mu.Unlock()
	}
	awaitHold := func(after string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			manager.mu.RLock()
			held := manager.pendingLoosening.retry != nil
			manager.mu.RUnlock()
			if held {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no change is held 10s after %s", after)
			}
		}
	}
	watchForTest(t, manager)

	if err := errors.Join(unlink(), link("loose")); err != nil {
		t.Fatal(err)
	}
	awaitHold("the relink")
	if err := unlink(); err != nil {
		t.Fatal(err)
	}
	setHorizon(0)
	for range 2 { // the retry, then an event for the same disappearance
		if err := manager.Reload(); err != nil {
			t.Fatal(err)
		}
		if cfg, err := manager.Current(); err != nil || cfg.Enabled || cfg.Pin != "last" {
			t.Fatalf("file missing: enabled=%v pin=%q err=%v, want the last config", cfg.Enabled, cfg.Pin, err)
		}
	}

	setHorizon(time.Hour)
	if err := link("loose"); err != nil {
		t.Fatal(err)
	}
	awaitHold("the same file came back")
	if cfg, _ := manager.Current(); cfg.Enabled {
		t.Fatal("the file that came back was applied without a new hold")
	}

	// The retry fires once. If its read does not settle, the check has to finish the job.
	setHorizon(0)
	flicker.Store(true)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	awaitEnabled(t, manager, true, "the hold ended")
	if cfg, _ := manager.Current(); cfg.Pin != "loose" {
		t.Errorf("pin = %q, want loose", cfg.Pin)
	}
}
