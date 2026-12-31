package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// replaceBy puts what create makes in place of path in one step where the system can.
func replaceBy(t *testing.T, path string, create func(next string)) {
	t.Helper()
	next := filepath.Join(filepath.Dir(path), "next")
	create(next)
	if runtime.GOOS == "windows" { // which does not rename over a link to a folder
		if err := removeInUse(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

// #983: once a config replaced a link, writing to what the link led to does nothing. The library
// still reports those writes: on macOS under the name of the config, on Linux and Windows
// because the folder of the target the link had at the start is watched.
func TestWatchIgnoresFormerTarget(t *testing.T) {
	t.Parallel()
	replacements := map[string]string{
		"good": "enabled = true\npin = \"new\"\n", "invalid": "enabled = maybe\n", "unreadable": "enabled = true\n",
	}
	type watched struct {
		name, replacement, path string
		manager                 *Manager
		touch                   func(time.Time) error
	}
	var all []watched // side by side, so that they share the waits
	for _, former := range []string{"file", "missing file", "file, linked while running", "folder, linked while running", "null device, linked while running"} {
		kind, running := strings.CutSuffix(former, ", linked while running")
		if kind == "null device" && runtime.GOOS == "windows" {
			continue // no /dev/null to link to
		}
		for replacement := range replacements {
			if replacement == "unreadable" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				continue // the mode does not make a file unreadable here
			}
			path, target := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "target")
			touch := func(at time.Time) error {
				return os.WriteFile(target, []byte("enabled = false # "+at.String()+"\n"), 0o600)
			}
			switch kind {
			case "file":
				writeDeletedTest(t, target, "enabled = true\npin = \"old\"\n")
			case "folder":
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				touch = func(at time.Time) error {
					return os.WriteFile(filepath.Join(target, at.Format("150405.000")), nil, 0o600)
				}
			case "null device":
				target = os.DevNull // never touched here: the rest of the machine does that
				touch = func(time.Time) error { return nil }
			}
			link := func(next string) { symlinkOrSkip(t, target, next) }
			if running {
				writeDeletedTest(t, path, "enabled = true\npin = \"start\"\n")
			} else {
				link(path)
			}
			manager := NewManagerPath(path)
			watchForTest(t, manager)
			if running {
				replaceBy(t, path, link)
				awaitManager(t, manager, "the link to a "+kind, func() bool { return manager.lastErr != nil || manager.current.Pin == "old" })
			}
			all = append(all, watched{former + ", replaced by " + replacement, replacement, path, manager, touch})
		}
	}
	for _, w := range all {
		replaceBy(t, w.path, func(next string) {
			writeDeletedTest(t, next, replacements[w.replacement])
			if w.replacement == "unreadable" {
				if err := os.Chmod(next, 0); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	asWanted := func(w watched) bool {
		if w.replacement == "good" {
			return w.manager.lastErr == nil && w.manager.current.Pin == "new"
		}
		return w.manager.lastErr != nil && !strings.Contains(w.manager.lastErr.Error(), "non-regular")
	}
	for _, w := range all {
		awaitManager(t, w.manager, w.name, func() bool { return asWanted(w) })
	}
	time.Sleep(configCheckInterval + reloadSettleInterval*reloadSettleAttempts) // one more check and reload
	for _, w := range all {
		select {
		case <-w.manager.Reloads():
		default:
		}
	}
	counts := make([]int, len(all))
	for range 8 {
		for i, w := range all {
			if err := w.touch(time.Now()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-w.manager.Reloads():
				counts[i]++
			default:
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	for i, w := range all {
		if counts[i] != 0 {
			t.Errorf("%s: %d reloads of an unchanged config, want 0", w.name, counts[i])
		}
		awaitManager(t, w.manager, w.name+", still in force", func() bool { return asWanted(w) })
	}
}

// countingManager counts how often the config is read.
func countingManager(path string) (*Manager, *atomic.Int64) {
	var reads atomic.Int64
	return newManagerPathWith(path, func(p string) fileSnapshot {
		reads.Add(1)
		return snapshotConfigFile(p)
	}, time.Now, time.Sleep), &reads
}

// checkBrake makes events as fast as event can for a second. However many arrive, the config
// may be looked at only a bounded number of times, and a change is still noticed.
func checkBrake(t *testing.T, manager *Manager, reads *atomic.Int64, path string, event func() error) {
	t.Helper()
	reloadsUntilQuiet(t, manager)
	stop, done := make(chan struct{}), make(chan error, 1)
	before, start := reads.Load(), time.Now()
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			case <-time.After(50 * time.Microsecond):
				if err := event(); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	time.Sleep(time.Second)
	n, took := reads.Load()-before, time.Since(start)
	t.Logf("%d reads in %v", n, took)
	// Two for each event, one event for each pause, and a few for the periodic check.
	if most := 2*int64(took/reloadSettleInterval) + 10; n > most {
		t.Errorf("the config was read %d times in %v of events, want at most %d", n, took, most)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	writeDeletedTest(t, path, "enabled = false\n")
	awaitEnabled(t, manager, false, "a good config after the events")
}

// #983: see checkBrake. Windows reports a new file in a folder at the config path as a change of
// the config; macOS has TestWatchBrakesPipeEvents.
func TestWatchBrakesFolderEvents(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("no events for this here")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	manager, reads := countingManager(path)
	watchForTest(t, manager)
	file := filepath.Join(path, "x")
	checkBrake(t, manager, reads, path, func() error {
		return errors.Join(os.WriteFile(file, nil, 0o600), os.Remove(file))
	})
}

// #983: see checkBrake. The link is gone, but its former target is still written to.
func TestWatchBrakesFormerTargetEvents(t *testing.T) {
	t.Parallel()
	path, target := filepath.Join(t.TempDir(), "config.toml"), filepath.Join(t.TempDir(), "target")
	writeDeletedTest(t, target, "enabled = true\n")
	symlinkOrSkip(t, target, path)
	manager, reads := countingManager(path)
	watchForTest(t, manager)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkBrake(t, manager, reads, path, func() error { return os.WriteFile(target, []byte("x"), 0o600) })
}

// An edit that keeps size and time is noticed from its event: the content counts.
func TestWatchReadsFileWithSameSizeAndTime(t *testing.T) {
	t.Parallel()
	const before, after = "enabled = true\npin = \"one\"\n", "enabled = true\npin = \"two\"\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	writeDeletedTest(t, path, before)
	var armed atomic.Bool
	last := "" // only the event loop reads once armed
	manager := newManagerPathWith(path, func(p string) fileSnapshot {
		snap := snapshotConfigFile(p)
		if !armed.Load() {
			return snap
		}
		// The second equal read ends a reload, and the event loop cannot look before it returns.
		if last == before && string(snap.data) == before {
			armed.Store(false)
			writeDeletedTest(t, p, after)
			if err := os.Chtimes(p, snap.info.ModTime(), snap.info.ModTime()); err != nil {
				t.Error(err)
			}
		}
		last = string(snap.data)
		return snap
	}, time.Now, time.Sleep)
	watchForTest(t, manager)
	armed.Store(true)
	writeDeletedTest(t, path, before) // starts that reload
	awaitManager(t, manager, "the edit that kept size and time", func() bool { return manager.current.Pin == "two" })
}

// An event for another refused target is not left to the periodic check: each change here follows
// the report of the one before, so that check alone needs at least an interval for each but the first.
func TestWatchReportsNextRefusedTargetFromEvent(t *testing.T) {
	t.Parallel()
	path, other := filepath.Join(t.TempDir(), "config.toml"), t.TempDir()
	folders := []string{filepath.Join(other, "a"), filepath.Join(other, "b")}
	for _, folder := range folders {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeDeletedTest(t, path, "enabled = true\n")
	manager := NewManagerPath(path)
	watchForTest(t, manager)
	relink := func(i int) {
		replaceBy(t, path, func(next string) { symlinkOrSkip(t, folders[i%2], next) })
	}
	relink(0)
	reloadsUntilQuiet(t, manager)

	const relinks = 5
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	start := time.Now()
	for i := 1; i <= relinks; i++ {
		relink(i)
		for reported, deadline := false, time.After(10*time.Second); !reported; {
			select {
			case result := <-manager.Reloads():
				reported = result.Err != nil
			case at := <-ticker.C: // on macOS only the first folder gives events
				writeDeletedTest(t, filepath.Join(folders[0], at.Format("150405.000")), "")
			case <-deadline:
				t.Fatal("no report for another refused target within 10s")
			}
		}
	}
	if took := time.Since(start); took >= (relinks-1)*configCheckInterval {
		t.Errorf("%d refused targets reported in %v, as slow as without events", relinks, took)
	}
}
