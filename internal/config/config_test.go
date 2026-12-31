package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

func withConfigHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	home = canonicalTestPath(t, home)
	configHome := filepath.Join(canonicalTestPath(t, root), "xdg")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("APPDATA", configHome)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return filepath.Join(configHome, appConfigDir, defaultConfigFile)
}

func canonicalTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(canonical)
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		t.Fatal(err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := renameInUse(tmpPath, path); err != nil {
		t.Fatal(err)
	}
}

// nonAtomicWriter simulates an editor doing a non-atomic save: it truncates
// the destination in place, signals truncated once that has happened, then
// (after an optional delay) writes the final content into the same file
// descriptor and closes it. This reproduces the transient-empty-file window
// that a truncate-then-write save produces, which os.Rename-based atomic
// writes (writeConfig above) never do.
//
// write runs the save on its own goroutine (so the test goroutine can
// synchronize on truncated while the save is still in flight) and reports
// any I/O error over done rather than calling t.Fatal itself: a t.Fatal from
// a non-test goroutine only Goexits that goroutine, it does not reliably
// fail the test, which would let a real write failure hide behind an
// otherwise-passing assertion. Callers must call wait(t) to join and surface
// that error on the test goroutine.
type nonAtomicWriter struct {
	truncated chan struct{}
	done      chan error
}

func newNonAtomicWriter(t *testing.T) *nonAtomicWriter {
	t.Helper()
	return &nonAtomicWriter{truncated: make(chan struct{}), done: make(chan error, 1)}
}

func (w *nonAtomicWriter) write(path, content string, delayBeforeContent time.Duration) {
	go func() {
		w.done <- w.doWrite(path, content, delayBeforeContent)
	}()
}

func (w *nonAtomicWriter) writeChunked(path, prefix, suffix string, delayBeforeSuffix time.Duration) {
	go func() {
		w.done <- w.doWriteChunked(path, prefix, suffix, delayBeforeSuffix)
	}()
}

func (w *nonAtomicWriter) doWrite(path, content string, delayBeforeContent time.Duration) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	close(w.truncated)
	if delayBeforeContent > 0 {
		time.Sleep(delayBeforeContent)
	}
	if _, err := f.Write([]byte(content)); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (w *nonAtomicWriter) doWriteChunked(path, prefix, suffix string, delayBeforeSuffix time.Duration) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(prefix)); err != nil {
		_ = f.Close()
		return err
	}
	close(w.truncated)
	if delayBeforeSuffix > 0 {
		time.Sleep(delayBeforeSuffix)
	}
	if _, err := f.Write([]byte(suffix)); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// wait joins the write goroutine and fails the test (on the test goroutine)
// if the simulated save itself errored.
func (w *nonAtomicWriter) wait(t *testing.T) {
	t.Helper()
	if err := <-w.done; err != nil {
		t.Fatalf("non-atomic writer failed: %v", err)
	}
}

type scheduledConfigWrite struct {
	ready <-chan struct{}
	done  <-chan error
}

func startScheduledConfigWrite(write func(ready chan<- struct{}) error) scheduledConfigWrite {
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- write(ready)
	}()
	return scheduledConfigWrite{ready: ready, done: done}
}

func waitScheduledConfigWrite(t *testing.T, write scheduledConfigWrite) {
	t.Helper()
	if err := <-write.done; err != nil {
		t.Fatalf("scheduled config write failed: %v", err)
	}
}

func waitScheduledConfigReady(t *testing.T, write scheduledConfigWrite) {
	t.Helper()
	select {
	case <-write.ready:
	case err := <-write.done:
		t.Fatalf("scheduled config write failed before ready: %v", err)
	}
}

func assertManagerEnabledFalse(t *testing.T, manager *Manager, stage string) {
	t.Helper()
	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() %s = error %v", stage, err)
	}
	if cfg.Enabled {
		t.Fatalf("enabled observed true %s", stage)
	}
}

// assertManagerLooseningGuardArmed fails unless the manager is holding a
// pending enabled-loosening decision with its retry armed. That combination is
// what makes the fail-closed startup seed temporary rather than permanent, and
// what proves the guard exists for the rest of this manager's life (#548).
func assertManagerLooseningGuardArmed(t *testing.T, manager *Manager, stage string) {
	t.Helper()
	manager.mu.RLock()
	firstSeen := manager.pendingLoosening.firstSeen
	retryArmed := manager.pendingLoosening.retry != nil
	manager.mu.RUnlock()
	if firstSeen.IsZero() || !retryArmed {
		t.Fatalf("loosening guard %s = {firstSeen: %v, retryArmed: %t}, want armed", stage, firstSeen, retryArmed)
	}
}

func writeChunks(f *os.File, data []byte, sizes []int, pauses []time.Duration) error {
	offset := 0
	for i, size := range sizes {
		if offset >= len(data) {
			break
		}
		end := offset + size
		if end > len(data) {
			end = len(data)
		}
		if _, err := f.Write(data[offset:end]); err != nil {
			return err
		}
		offset = end
		if offset < len(data) && i < len(pauses) {
			time.Sleep(pauses[i])
		}
	}
	if offset < len(data) {
		_, err := f.Write(data[offset:])
		return err
	}
	return nil
}

func boolPtr(v bool) *bool {
	return &v
}

func TestDefaultPathForOSBranches(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	configHome := filepath.Join(root, "xdg-config")
	appData := filepath.Join(root, "AppData", "Roaming")
	resolver := func(goos string) pathResolver {
		return pathResolver{
			goos: goos,
			getenv: func(key string) string {
				if key == "XDG_CONFIG_HOME" {
					return configHome
				}
				return ""
			},
			userHomeDir:   func() (string, error) { return home, nil },
			userConfigDir: func() (string, error) { return appData, nil },
			stat:          os.Stat,
			copyFile:      copyFileBestEffort,
		}
	}

	tests := []struct {
		name string
		goos string
		want string
	}{
		{
			name: "windows uses app data",
			goos: "windows",
			want: filepath.Join(appData, appConfigDir, defaultConfigFile),
		},
		{
			name: "linux honors xdg",
			goos: "linux",
			want: filepath.Join(configHome, appConfigDir, defaultConfigFile),
		},
		{
			name: "darwin honors xdg",
			goos: "darwin",
			want: filepath.Join(configHome, appConfigDir, defaultConfigFile),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := defaultPathFor(resolver(tt.goos)); got != tt.want {
				t.Fatalf("defaultPathFor(%q) = %q, want %q", tt.goos, got, tt.want)
			}
		})
	}
}

func TestDefaultPathForUnixHomeFallbackUnchanged(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	resolver := pathResolver{
		goos:          "linux",
		getenv:        func(string) string { return "" },
		userHomeDir:   func() (string, error) { return home, nil },
		userConfigDir: func() (string, error) { return t.TempDir(), nil },
		stat:          os.Stat,
		copyFile:      copyFileBestEffort,
	}

	got := defaultPathFor(resolver)
	want := filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
	if got != want {
		t.Fatalf("defaultPathFor(linux) = %q, want %q", got, want)
	}
}

func TestDefaultPathWindowsMigration(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	appData := filepath.Join(root, "AppData", "Roaming")
	native := filepath.Join(appData, appConfigDir, defaultConfigFile)
	legacy := filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
	base := pathResolver{
		goos:          "windows",
		getenv:        func(string) string { return "" },
		userHomeDir:   func() (string, error) { return home, nil },
		userConfigDir: func() (string, error) { return appData, nil },
		stat:          os.Stat,
		copyFile:      copyFileBestEffort,
	}

	t.Run("new path present ignores legacy", func(t *testing.T) {
		writeConfig(t, native, "enabled = true\n")
		writeConfig(t, legacy, "enabled = false\n")

		path := defaultPathFor(base)
		cfg, err := LoadPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native || !cfg.Enabled {
			t.Fatalf("path = %q enabled = %t, want native enabled", path, cfg.Enabled)
		}
	})

	t.Run("legacy only is read and copied", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		appData := filepath.Join(root, "AppData", "Roaming")
		native := filepath.Join(appData, appConfigDir, defaultConfigFile)
		legacy := filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
		writeConfig(t, legacy, "enabled = false\n")
		resolver := base
		resolver.userHomeDir = func() (string, error) { return home, nil }
		resolver.userConfigDir = func() (string, error) { return appData, nil }

		path := defaultPathFor(resolver)
		cfg, err := LoadPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native || cfg.Enabled {
			t.Fatalf("path = %q enabled = %t, want migrated native disabled config", path, cfg.Enabled)
		}
		if _, err := os.Stat(native); err != nil {
			t.Fatalf("migrated config missing: %v", err)
		}
		data, err := os.ReadFile(native)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "enabled = false\n" {
			t.Fatalf("migrated config = %q, want full legacy contents", data)
		}
	})

	t.Run("neither present uses native default", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		appData := filepath.Join(root, "AppData", "Roaming")
		native := filepath.Join(appData, appConfigDir, defaultConfigFile)
		resolver := base
		resolver.userHomeDir = func() (string, error) { return home, nil }
		resolver.userConfigDir = func() (string, error) { return appData, nil }

		path := defaultPathFor(resolver)
		cfg, err := LoadPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native || !cfg.Enabled {
			t.Fatalf("path = %q enabled = %t, want native default config", path, cfg.Enabled)
		}
	})

	t.Run("copy failure still reads legacy", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		appData := filepath.Join(root, "AppData", "Roaming")
		native := filepath.Join(appData, appConfigDir, defaultConfigFile)
		legacy := filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
		writeConfig(t, legacy, "enabled = false\n")
		resolver := base
		resolver.userHomeDir = func() (string, error) { return home, nil }
		resolver.userConfigDir = func() (string, error) { return appData, nil }
		resolver.copyFile = func(string, string) error { return fmt.Errorf("copy failed") }

		path := defaultPathFor(resolver)
		cfg, err := LoadPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != legacy || cfg.Enabled {
			t.Fatalf("path = %q enabled = %t, want legacy disabled config", path, cfg.Enabled)
		}
		if _, err := os.Stat(native); !os.IsNotExist(err) {
			t.Fatalf("native config err = %v, want not exist", err)
		}
	})
}

// TestDefaultPathWindowsStaysWithinRedirectedTree exercises, through the
// injectable pathResolver seam, the containment property cmd/termp's
// TestMain relies on for its Windows-branch guarantee (issue #616):
// defaultPathFor's `goos == "windows"` branch is an early return before the
// XDG_CONFIG_HOME check, so on that platform only userConfigDir (backed by
// %AppData% via os.UserConfigDir) and userHomeDir (backed by %USERPROFILE%
// via os.UserHomeDir, used for the legacy-migration fallback) determine
// where config.toml lands. This test cannot run the Windows branch on a
// non-Windows host through os.UserConfigDir/os.UserHomeDir directly — it
// drives defaultPathFor's windows path with resolver functions standing in
// for them instead. The first case proves the resolved path stays inside a
// scratch tree when both are redirected into it, matching what TestMain now
// does; the second proves the same containment assertion actually fails
// when they are not redirected (the pre-#616-fix TestMain), so the first
// case is not a tautology.
func TestDefaultPathWindowsStaysWithinRedirectedTree(t *testing.T) {
	tree := t.TempDir()
	outside := t.TempDir()
	withinTree := func(path string) bool {
		rel, err := filepath.Rel(tree, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	redirected := pathResolver{
		goos:          "windows",
		getenv:        func(string) string { return "" },
		userConfigDir: func() (string, error) { return filepath.Join(tree, "AppData", "Roaming"), nil },
		userHomeDir:   func() (string, error) { return filepath.Join(tree, "home"), nil },
		stat:          os.Stat,
		copyFile:      copyFileBestEffort,
	}
	got := defaultPathFor(redirected)
	if !withinTree(got) {
		t.Fatalf("defaultPathFor with APPDATA/USERPROFILE redirected into the tree = %q, want a path inside %q", got, tree)
	}

	unredirected := redirected
	unredirected.userConfigDir = func() (string, error) { return filepath.Join(outside, "AppData", "Roaming"), nil }
	unredirected.userHomeDir = func() (string, error) { return filepath.Join(outside, "home"), nil }
	got = defaultPathFor(unredirected)
	if withinTree(got) {
		t.Fatalf("defaultPathFor with APPDATA/USERPROFILE left unredirected unexpectedly stayed inside %q (got %q) — the containment assertion above would not have caught a missing TestMain redirect", tree, got)
	}
}

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	path := withConfigHome(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != path {
		t.Fatalf("path = %q, want %q", cfg.Path, path)
	}
	if !cfg.Enabled || !cfg.StartAtLogin || !cfg.UpdateCheck || cfg.AutoUpdate || cfg.ScanInterval != "3s" {
		t.Fatalf("unexpected global defaults: %#v", cfg)
	}
	if cfg.IdleClearTimeout != "20m" || cfg.DetailsFormat != "Using {tool}" {
		t.Fatalf("unexpected polish defaults: %#v", cfg)
	}
	if !reflect.DeepEqual(cfg.FallbackMessages, []string{"Working on something", "In the terminal"}) {
		t.Fatalf("fallback_messages default = %#v", cfg.FallbackMessages)
	}
	if cfg.FeedbackURL != DefaultFeedbackURL {
		t.Fatalf("feedback_url default = %q, want %q", cfg.FeedbackURL, DefaultFeedbackURL)
	}
	if cfg.Pin != "" || cfg.HeadlinerIdleTimeout != "60s" || !cfg.ActivitySwitching {
		t.Fatalf("unexpected headliner defaults: %#v", cfg)
	}
	if !cfg.Display.ToolName || !cfg.Display.ElapsedTimer || !cfg.Display.SmallImage || !cfg.Display.Collection || !cfg.Display.Buttons {
		t.Fatalf("display defaults not enabled: %#v", cfg.Display)
	}
	if cfg.Privacy.ShowDirectory {
		t.Fatal("show_directory default should be false")
	}
	if !cfg.Privacy.DirectoryBasenameOnly {
		t.Fatal("directory_basename_only default should be true")
	}
	if !cfg.CTA.Enabled || cfg.CTA.Label != "What is this?" || cfg.CTA.URL != "https://termp.polter.sh/" {
		t.Fatalf("unexpected CTA defaults: %#v", cfg.CTA)
	}
}

// TestLoadThenSaveRejectsChangingNonAtomicTruncationWindow is the #438
// regression. Setup and settings both load the user's whole config and later
// save that whole document. A transient empty read must not seed that write
// with defaults and durably erase the user's opt-out and unrelated settings.
func TestLoadThenSaveRejectsChangingNonAtomicTruncationWindow(t *testing.T) {
	const contents = `enabled = false
pin = "codex-cli"

[[custom_tools]]
id = "mine"
display_name = "Mine"
match = { name = "mine" }
image_key = "mine"
`
	for _, stall := range []time.Duration{
		50 * time.Millisecond,
		250 * time.Millisecond,
		400 * time.Millisecond,
		time.Second,
	} {
		t.Run(stall.String(), func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, contents)

			writer := newNonAtomicWriter(t)
			writer.write(path, contents, stall)
			<-writer.truncated

			// Two outcomes are correct here, and both satisfy the guarantee
			// this test exists for: the load either settles on the real
			// content, or refuses with ErrConfigBeingWritten so setup and
			// settings decline to save a guess. Requiring err == nil asserts
			// a latency property instead — how the stall lands relative to
			// standaloneLoadSettleTimeout — which is not a contract and is
			// load-dependent on CI (this failed on macos-latest at 250ms).
			// Caveat, measured: an implementation that ALWAYS returned
			// ErrConfigBeingWritten would pass this test in isolation. It
			// fails 62 other tests in this package, so the success path is
			// anchored by the suite rather than by this test alone.
			cfg, err := LoadPath(path)
			if errors.Is(err, ErrConfigBeingWritten) {
				before, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatalf("read config after busy load: %v", readErr)
				}
				writer.wait(t)
				after, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatalf("read config after writer finished: %v", readErr)
				}
				if bytes.Contains(before, []byte("enabled = true")) {
					t.Fatalf("%v stall: busy load left defaults on disk:\n%s", stall, before)
				}
				if !bytes.Contains(after, []byte("enabled = false")) {
					t.Fatalf("%v stall: writer's own content lost:\n%s", stall, after)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadPath() during %v non-atomic save = %v", stall, err)
			}
			if err := Save(cfg, path); err != nil {
				t.Fatalf("Save() after protected load = %v", err)
			}
			writer.wait(t)

			onDisk, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read config after whole-document save: %v", err)
			}
			if !bytes.Contains(onDisk, []byte("enabled = false")) {
				t.Fatalf("%v stall: on-disk config lost enabled=false:\n%s", stall, onDisk)
			}
			if !bytes.Contains(onDisk, []byte(`pin = "codex-cli"`)) {
				t.Fatalf("%v stall: on-disk config lost pin:\n%s", stall, onDisk)
			}

			persisted, err := LoadPath(path)
			if err != nil {
				t.Fatalf("LoadPath() after whole-document save = %v", err)
			}
			if persisted.Enabled {
				t.Fatalf("%v stall: whole-document save durably changed enabled=false to true", stall)
			}
			if persisted.Pin != "codex-cli" {
				t.Fatalf("%v stall: whole-document save changed pin to %q, want codex-cli", stall, persisted.Pin)
			}
			if len(persisted.CustomTools) != 1 || persisted.CustomTools[0].ID != "mine" {
				t.Fatalf("%v stall: whole-document save changed custom tools to %#v, want mine", stall, persisted.CustomTools)
			}
		})
	}
}

func TestLoadPathBlankAndNonBlankLatencyPolicy(t *testing.T) {
	t.Run("deliberate blank waits through loosening horizon", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, " \n\t")

		start := time.Now()
		cfg, err := LoadPath(path)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("LoadPath() deliberate blank = %v", err)
		}
		if !cfg.Enabled || cfg.Pin != "" {
			t.Fatalf("LoadPath() deliberate blank = %#v, want defaults", cfg)
		}
		if elapsed < enabledLooseningHorizon {
			t.Fatalf("deliberate blank returned after %v, want at least %v", elapsed, enabledLooseningHorizon)
		}
		t.Logf("deliberate blank update load latency: %v", elapsed)
	})

	t.Run("normal config keeps settle latency", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, `pin = "vim"`)

		start := time.Now()
		cfg, err := LoadPath(path)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("LoadPath() normal config = %v", err)
		}
		if !cfg.Enabled || cfg.Pin != "vim" {
			t.Fatalf("LoadPath() normal config = %#v, want enabled default and pin", cfg)
		}
		if elapsed >= enabledLooseningHorizon {
			t.Fatalf("normal config returned after %v, want less than horizon %v", elapsed, enabledLooseningHorizon)
		}
		t.Logf("normal nonblank update load latency: %v", elapsed)
	})

	t.Run("read-only blank does not pay update horizon", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, "")

		start := time.Now()
		cfg, settled, err := LoadPathReadOnly(path)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("LoadPathReadOnly() blank = %v", err)
		}
		// A file that simply sits there blank is a settled observation, not
		// an uncertified guess (#552).
		if !settled {
			t.Fatal("LoadPathReadOnly() reported a stable blank file as unsettled")
		}
		if !cfg.Enabled {
			t.Fatalf("LoadPathReadOnly() blank = %#v, want defaults", cfg)
		}
		if elapsed >= enabledLooseningHorizon {
			t.Fatalf("read-only blank returned after %v, want less than update horizon %v", elapsed, enabledLooseningHorizon)
		}
		t.Logf("read-only blank load latency: %v", elapsed)
	})
}

// pausedReader is a fake config file and clock. file gives the content at a virtual time, and
// pause[n] freezes termp for that long before its nth read; pause[0] applies before every read.
func pausedReader(file func(time.Duration) string, pause map[int]time.Duration) (func(string) fileSnapshot, func() time.Time, func(time.Duration)) {
	start := time.Unix(0, 0)
	now, reads := start, 0
	snapshot := func(string) fileSnapshot {
		reads++
		now = now.Add(pause[0] + pause[reads])
		return fileSnapshot{exists: true, data: []byte(file(now.Sub(start)))}
	}
	return snapshot, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }
}

// An unchanged file is settled however long termp was paused while reading it (#815).
func TestLoadPathUnchangedConfigSettlesDespitePause(t *testing.T) {
	pauses := map[string]map[int]time.Duration{
		"one pause":         {2: 250 * time.Millisecond},
		"slow first read":   {1: 600 * time.Millisecond},
		"every read slower": {0: 12 * time.Millisecond},
		"late pause":        {20: 5 * time.Second},
	}
	bodies := map[string]string{"empty": "", "broken": `pin = "vim`, "valid": `pin = "vim"`}
	for pauseName, pause := range pauses {
		for bodyName, body := range bodies {
			t.Run(pauseName+"/"+bodyName, func(t *testing.T) {
				_, wantErr := loadSnapshot("config.toml", fileSnapshot{exists: true, data: []byte(body)})
				unchanged := func(time.Duration) string { return body }

				snapshot, now, sleep := pausedReader(unchanged, pause)
				_, settled, err := loadPathReadOnlyWith("config.toml", snapshot, now, sleep)
				if !settled || fmt.Sprint(err) != fmt.Sprint(wantErr) {
					t.Errorf("read-only load = settled %v, err %v; want settled, err %v", settled, err, wantErr)
				}
				snapshot, now, sleep = pausedReader(unchanged, pause)
				if _, err := loadPathWith("config.toml", snapshot, now, sleep); fmt.Sprint(err) != fmt.Sprint(wantErr) {
					t.Errorf("whole-document load err = %v, want %v", err, wantErr)
				}
			})
		}
	}
}

// A pause must not weaken the protection against a half-written file (#815).
func TestLoadPathChangingConfigStaysUnsettledDespitePause(t *testing.T) {
	const ms = time.Millisecond
	rewrite := func(at time.Duration, before, after string) func(time.Duration) string {
		return func(elapsed time.Duration) string {
			if elapsed < at {
				return before
			}
			return after
		}
	}
	tests := []struct {
		name  string
		file  func(time.Duration) string
		pause map[int]time.Duration
	}{
		// 400 ms pause, then only 19 of the 20 equal reads before the write.
		{"write just before the last read", rewrite(695*ms, "", `pin = "vim`), map[int]time.Duration{2: 400 * ms}},
		// A change starts the 500 ms limit, so 20 equal reads after it do not fit.
		{"quiet too late after a change", rewrite(250*ms, "", `pin = "vim`), nil},
		{"valid file rewritten during a pause", rewrite(300*ms, `pin = "vim"`, `pin = "nvim"`), map[int]time.Duration{2: 600 * ms}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot, now, sleep := pausedReader(tt.file, tt.pause)
			if _, settled, _ := loadPathReadOnlyWith("config.toml", snapshot, now, sleep); settled {
				t.Error("read-only load certified a file that changed while it was read")
			}
			snapshot, now, sleep = pausedReader(tt.file, tt.pause)
			if _, err := loadPathWith("config.toml", snapshot, now, sleep); !errors.Is(err, ErrConfigBeingWritten) {
				t.Errorf("whole-document load err = %v, want ErrConfigBeingWritten", err)
			}
		})
	}

	t.Run("blank horizon outlasts a pause during the settle", func(t *testing.T) {
		snapshot, now, sleep := pausedReader(rewrite(5*time.Second, "", `pin = "vim"`), map[int]time.Duration{2: 4 * time.Second})
		cfg, err := loadPathWith("config.toml", snapshot, now, sleep)
		if err != nil || cfg.Pin != "vim" {
			t.Errorf("load = pin %q, err %v; want the content written within the horizon", cfg.Pin, err)
		}
	})

	t.Run("pause after a change seen within the horizon", func(t *testing.T) {
		// Reads 1-21 settle the blank, 22 sees the write, and the pause falls in the settle after it.
		snapshot, now, sleep := pausedReader(rewrite(310*ms, "", `pin = "vim`), map[int]time.Duration{25: 400 * ms})
		if _, err := loadPathWith("config.toml", snapshot, now, sleep); !errors.Is(err, ErrConfigBeingWritten) {
			t.Errorf("load err = %v, want ErrConfigBeingWritten", err)
		}
	})
}

func TestLoadPathNeverSettlingWriterIsBounded(t *testing.T) {
	tests := []struct {
		name string
		load func(string, func(string) fileSnapshot, func() time.Time, func(time.Duration)) (Config, error)
	}{
		{
			name: "read-only returns latest snapshot",
			// This table is about the standalone bound, which is shared with
			// the whole-document loader, so it adapts the read-only
			// signature. The settle verdict for exactly this scenario is
			// asserted in TestLoadPathReadOnlyReportsUnsettledSnapshot
			// (#552).
			load: func(path string, snapshot func(string) fileSnapshot, now func() time.Time, sleep func(time.Duration)) (Config, error) {
				cfg, _, err := loadPathReadOnlyWith(path, snapshot, now, sleep)
				return cfg, err
			},
		},
		{
			name: "whole-document returns busy error",
			load: loadPathWith,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Unix(0, 0)
			sleep := func(delay time.Duration) {
				now = now.Add(delay)
			}
			revision := 0
			snapshot := func(string) fileSnapshot {
				revision++
				if revision > 100 {
					t.Fatalf("snapshot reader called %d times; settle loop exceeded its bound", revision)
				}
				return fileSnapshot{
					exists: true,
					data:   []byte(fmt.Sprintf("pin = %q\n", fmt.Sprintf("revision-%d", revision))),
				}
			}

			start := now
			cfg, err := tt.load("config.toml", snapshot, func() time.Time { return now }, sleep)
			elapsed := now.Sub(start)
			if elapsed > standaloneLoadSettleTimeout {
				t.Fatalf("%s returned after %v virtual time, want no more than %v",
					tt.name, elapsed, standaloneLoadSettleTimeout)
			}
			if tt.name == "read-only returns latest snapshot" {
				if err != nil {
					t.Fatalf("LoadPathReadOnly() error = %v, want latest readable snapshot", err)
				}
				if cfg.Pin == "" {
					t.Fatalf("LoadPathReadOnly() pin = %q, want latest readable snapshot", cfg.Pin)
				}
				return
			}
			if !errors.Is(err, ErrConfigBeingWritten) {
				t.Fatalf("LoadPath() error = %v, want ErrConfigBeingWritten", err)
			}
		})
	}
}

func TestManagerStartupConfigPolicy(t *testing.T) {
	// A missing file at construction is a genuine first run or an
	// unlink/recreate window mid-save, and construction cannot tell them
	// apart (#548, #448 route A). Presence therefore starts off and the
	// first-run enabled default arrives through the loosening guard, so a
	// recreate that restores enabled = false wins the race instead of losing
	// it. The first-run default must still arrive.
	t.Run("absent file reaches enabled defaults through the loosening guard", func(t *testing.T) {
		path := withConfigHome(t)
		manager := NewManagerPath(path)

		cfg, err := manager.Current()
		if err != nil {
			t.Fatalf("Current() error = %v, want nil", err)
		}
		if cfg.Enabled {
			t.Fatal("missing config enabled presence at construction, want fail-closed until the horizon")
		}
		assertManagerLooseningGuardArmed(t, manager, "for a missing config file")

		select {
		case reload := <-manager.Reloads():
			if reload.Err != nil || !reload.Config.Enabled {
				t.Fatalf("missing-file reload = %#v, want enabled first-run defaults", reload)
			}
		case <-time.After(enabledLooseningHorizon + time.Second):
			t.Fatal("timed out waiting for missing config to load enabled first-run defaults")
		}
	})

	t.Run("deliberately blank file resolves to enabled defaults", func(t *testing.T) {
		path := withConfigHome(t)
		writeConfig(t, path, "")
		manager := NewManagerPath(path)

		assertManagerEnabledFalse(t, manager, "while constructor blank is pending")
		select {
		case reload := <-manager.Reloads():
			if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != Default().ScanInterval {
				t.Fatalf("deliberate constructor blank reload = %#v, want enabled defaults", reload)
			}
		case <-time.After(enabledLooseningHorizon + time.Second):
			t.Fatal("timed out waiting for deliberate constructor blank to load defaults")
		}
	})

	t.Run("explicit enabled = true starts enabled immediately", func(t *testing.T) {
		path := withConfigHome(t)
		writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
		manager := NewManagerPath(path)

		cfg, err := manager.Current()
		if err != nil {
			t.Fatalf("Current() error = %v, want nil", err)
		}
		if !cfg.Enabled {
			t.Fatal("settled config with explicit enabled = true did not start with presence on")
		}
		if cfg.ScanInterval != "7s" {
			t.Fatalf("scan interval = %q, want the file's 7s", cfg.ScanInterval)
		}
		manager.mu.RLock()
		pending := !manager.pendingLoosening.firstSeen.IsZero()
		manager.mu.RUnlock()
		if pending {
			t.Fatal("settled config with explicit enabled = true paid a loosening horizon at construction")
		}
	})

	// The documented default is enabled, so a valid config that simply omits
	// the key must still reach presence-on. It just gets there through the
	// guard, because those bytes are byte-identical to a stalled non-atomic
	// writer's first chunk (#548).
	t.Run("file omitting enabled reaches enabled defaults through the loosening guard", func(t *testing.T) {
		path := withConfigHome(t)
		writeConfig(t, path, "scan_interval = \"7s\"\n")
		manager := NewManagerPath(path)

		assertManagerEnabledFalse(t, manager, "while the constructor's defaulted enabled is pending")
		assertManagerLooseningGuardArmed(t, manager, "for a config that omits enabled")

		select {
		case reload := <-manager.Reloads():
			if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != "7s" {
				t.Fatalf("post-horizon reload = %#v, want enabled with scan interval 7s", reload)
			}
		case <-time.After(enabledLooseningHorizon + time.Second):
			t.Fatal("timed out waiting for a config that omits enabled to apply its documented enabled default")
		}
	})

	tests := []struct {
		name    string
		content string
	}{
		{
			name:    "syntax error",
			content: "enabled = false\nthis line is a syntax error\n",
		},
		{
			name:    "validation error",
			content: "enabled = true\nscan_interval = \"not-a-duration\"\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, tt.content)
			manager := NewManagerPath(path)

			cfg, err := manager.Current()
			if err == nil {
				t.Fatal("Current() error = nil, want invalid-config error")
			}
			if cfg.Enabled {
				t.Fatal("invalid existing config left presence enabled")
			}
			if cfg.Path != path {
				t.Fatalf("fallback path = %q, want %q", cfg.Path, path)
			}

			writeConfig(t, path, "enabled = true\n")
			if err := manager.Reload(); err != nil {
				t.Fatalf("Reload() after repair = %v", err)
			}
			cfg, err = manager.Current()
			if err != nil {
				t.Fatalf("Current() after repair = %v", err)
			}
			if !cfg.Enabled {
				t.Fatal("valid reload did not restore enabled presence")
			}
		})
	}
}

// TestManagerStartupTruncatedPastSettleBudgetFailClosesAndKeepsGuardArmed is
// the #440 regression. A stable-for-the-budget empty file is ambiguous at
// construction time, so it must not seed enabled=true and bypass the later
// false-to-true guard.
func TestManagerStartupTruncatedPastSettleBudgetFailClosesAndKeepsGuardArmed(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")

	settleStarted := time.Unix(0, 0)
	settleNow := settleStarted
	snapshot := func(string) fileSnapshot {
		return fileSnapshot{exists: true}
	}
	manager := newManagerPathWith(
		path,
		snapshot,
		func() time.Time { return settleNow },
		func(delay time.Duration) { settleNow = settleNow.Add(delay) },
	)

	manager.mu.RLock()
	accepted := manager.accepted
	pendingSnapshot := manager.pendingLoosening.snapshot
	pendingFirstSeen := manager.pendingLoosening.firstSeen
	pendingRetryArmed := manager.pendingLoosening.retry != nil
	manager.mu.RUnlock()
	if !ambiguousBlankConfigSnapshot(accepted) {
		t.Fatalf("precondition not established: constructor accepted snapshot = %#v, want ambiguous blank", accepted)
	}
	if elapsed := settleNow.Sub(settleStarted); elapsed < reloadSettleInterval*time.Duration(reloadSettleAttempts) {
		t.Fatalf("precondition not established: blank snapshot was stable for %v, want at least the %v settle budget", elapsed, reloadSettleInterval*time.Duration(reloadSettleAttempts))
	}
	if pendingFirstSeen.IsZero() || !pendingRetryArmed || !snapshotsEqual(pendingSnapshot, accepted) {
		t.Fatalf("precondition not established: constructor loosening guard = {snapshot: %#v, firstSeen: %v, retryArmed: %t}, want guard armed for accepted ambiguous blank %#v", pendingSnapshot, pendingFirstSeen, pendingRetryArmed, accepted)
	}
	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() after constructor accepted ambiguous blank = %v", err)
	}
	if cfg.Enabled {
		t.Fatalf("Current().Enabled = true after constructor accepted snapshot %#v; want false while the ambiguous-blank guard is pending", accepted)
	}

	manager.snapshot = snapshotConfigFile // only construction reads the fake
	writeConfig(t, path, "scan_interval = \"5s\"\n")

	start := time.Now()
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() of defaulted final content = %v", err)
	}
	assertManagerEnabledFalse(t, manager, "while constructor-seeded guard is pending")
	select {
	case reload := <-manager.Reloads():
		t.Fatalf("guarded defaulted read published before the horizon: %#v", reload)
	default:
	}

	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != "5s" {
			t.Fatalf("post-horizon reload = %#v, want enabled defaults with scan interval 5s", reload)
		}
		if elapsed := time.Since(start); elapsed < enabledLooseningHorizon {
			t.Fatalf("defaulted read applied after %v, want at least the %v loosening horizon", elapsed, enabledLooseningHorizon)
		}
	case <-time.After(enabledLooseningHorizon + time.Second):
		t.Fatal("timed out waiting for guarded defaulted read to apply")
	}
}

// TestManagerStartupDivergentPartialFailsClosedAndKeepsGuardArmed is the #548
// regression, the shape nothing covered before. A non-atomic editor save that
// stalls after a first chunk which is non-empty, syntactically valid TOML and
// omits enabled is NOT provisional at construction: there is no accepted
// snapshot for the prefix rule to work from, so the settle primitive certifies
// it on two agreeing reads. Accepting it verbatim seeded enabled = true for a
// user whose saved file says enabled = false, and left the loosening guard
// unarmed for the rest of the manager's life.
func TestManagerStartupDivergentPartialFailsClosedAndKeepsGuardArmed(t *testing.T) {
	path := withConfigHome(t)
	// The user's real saved config: presence deliberately off.
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")

	// The stall is expressed structurally rather than as a wall-clock sleep:
	// the injected snapshot function returns the same first chunk for every
	// read the constructor makes, which is exactly what a writer stalled past
	// the settle budget looks like.
	partial := []byte("scan_interval = \"5s\"\n")
	settleStarted := time.Unix(0, 0)
	settleNow := settleStarted
	snapshot := func(string) fileSnapshot {
		return fileSnapshot{exists: true, data: append([]byte(nil), partial...)}
	}
	manager := newManagerPathWith(
		path,
		snapshot,
		func() time.Time { return settleNow },
		func(delay time.Duration) { settleNow = settleNow.Add(delay) },
	)

	partialSnapshot := fileSnapshot{exists: true, data: partial}
	if ambiguousBlankConfigSnapshot(partialSnapshot) {
		t.Fatalf("precondition not established: candidate %#v is the #440 blank shape, not a divergent partial", partialSnapshot)
	}
	if provisionalConfigSnapshot(partialSnapshot, fileSnapshot{}) {
		t.Fatalf("precondition not established: candidate %#v is provisional at construction, so the settle rules alone would have caught it", partialSnapshot)
	}
	manager.mu.RLock()
	accepted := manager.accepted
	manager.mu.RUnlock()
	if !snapshotsEqual(accepted, partialSnapshot) {
		t.Fatalf("precondition not established: constructor accepted snapshot = %#v, want the partial %#v it settled on", accepted, partialSnapshot)
	}

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() after constructor settled on a divergent partial = %v", err)
	}
	if cfg.Enabled {
		t.Fatalf("Current().Enabled = true from partial %q while the user's saved config says enabled = false", partial)
	}
	assertManagerLooseningGuardArmed(t, manager, "for a divergent partial accepted at construction")

	manager.snapshot = snapshotConfigFile // only construction reads the fake
	// The save completing (here: the file on disk, which still holds the
	// user's real opt-out) must apply immediately, not after the horizon.
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() of the completed file = %v", err)
	}
	cfg, err = manager.Current()
	if err != nil {
		t.Fatalf("Current() after reloading the completed file = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("explicit enabled = false did not apply after the fail-closed startup seed")
	}
	if cfg.ScanInterval != "9s" {
		t.Fatalf("scan interval = %q, want the saved file's 9s", cfg.ScanInterval)
	}
}

// TestManagerStartupUnsettledSnapshotFailsClosed covers the second half of
// #548: boundedSettledConfigSnapshotWith reports whether it actually settled,
// and construction used to discard that flag. A snapshot the settle primitive
// admits it could not certify must not be treated as the user's real config,
// even when its bytes explicitly say enabled = true.
func TestManagerStartupUnsettledSnapshotFailsClosed(t *testing.T) {
	path := withConfigHome(t)
	// The user's real saved config: presence deliberately off.
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")

	// Every read returns different, individually valid bytes, so no two
	// consecutive reads ever agree and the bounded settle gives up.
	newSnapshotFunc := func() func(string) fileSnapshot {
		reads := 0
		return func(string) fileSnapshot {
			reads++
			return fileSnapshot{
				exists: true,
				data:   []byte(fmt.Sprintf("enabled = true\nscan_interval = \"%ds\"\n", reads)),
			}
		}
	}

	probeNow := time.Unix(0, 0)
	if _, ok := boundedSettledConfigSnapshotWith(
		path,
		newSnapshotFunc(),
		func() time.Time { return probeNow },
		func(delay time.Duration) { probeNow = probeNow.Add(delay) },
		fileSnapshot{},
	); ok {
		t.Fatal("precondition not established: the bounded settle certified a snapshot that never stops changing")
	}

	settleNow := time.Unix(0, 0)
	manager := newManagerPathWith(
		path,
		newSnapshotFunc(),
		func() time.Time { return settleNow },
		func(delay time.Duration) { settleNow = settleNow.Add(delay) },
	)

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() after an unsettled construction = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("Current().Enabled = true from a snapshot the settle primitive reported as unsettled")
	}
	assertManagerLooseningGuardArmed(t, manager, "for an unsettled snapshot accepted at construction")

	// The file on disk is the user's real config; it must win.
	manager.snapshot = snapshotConfigFile // only construction reads the fake
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() of the settled file = %v", err)
	}
	cfg, err = manager.Current()
	if err != nil {
		t.Fatalf("Current() after reloading the settled file = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("explicit enabled = false did not apply after an unsettled startup seed")
	}
}

// TestManagerStartupUncertifiedSeedWithholdsOnlyPresenceAndPosture is #635.
// An uncertified construction used to replace the whole decoded config with
// defaults, so update_check = false and fallback_messages were ignored for the
// horizon. Only presence and the inputs of the loosening guard's privacy
// posture are uncertain; holding those at defaults keeps the guard comparing
// against defaults, so a settled reload of the same looser bytes still waits
// out the horizon instead of committing on the uncertified baseline.
func TestManagerStartupUncertifiedSeedWithholdsOnlyPresenceAndPosture(t *testing.T) {
	path := withConfigHome(t)
	body := "update_check = false\nfallback_messages = [\"Shipping things\"]\n[privacy]\nshow_directory = true\n"
	writeConfig(t, path, "enabled = true\n"+body)

	// Every read differs, so the bounded settle gives up (unsettled).
	reads := 0
	snapshot := func(string) fileSnapshot {
		reads++
		return fileSnapshot{exists: true, data: []byte(fmt.Sprintf("enabled = true\nscan_interval = \"%ds\"\n", reads) + body)}
	}
	settleNow := time.Unix(0, 0)
	manager := newManagerPathWith(
		path,
		snapshot,
		func() time.Time { return settleNow },
		func(delay time.Duration) { settleNow = settleNow.Add(delay) },
	)
	defer manager.Close()

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("Current().Enabled = true from an unsettled snapshot")
	}
	if cfg.UpdateCheck {
		t.Fatal("Current().UpdateCheck = true, want the file's update_check = false during the horizon")
	}
	if !reflect.DeepEqual(cfg.FallbackMessages, []string{"Shipping things"}) {
		t.Fatalf("Current().FallbackMessages = %q, want the file's list", cfg.FallbackMessages)
	}
	if cfg.Privacy.ShowDirectory {
		t.Fatal("Current().Privacy.ShowDirectory = true from an uncertified snapshot, want the default held")
	}
	assertManagerLooseningGuardArmed(t, manager, "for an uncertified construction")

	manager.snapshot = snapshotConfigFile // only construction reads the fake
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	if cfg, _ := manager.Current(); cfg.Enabled {
		t.Fatal("settled reload with show_directory = true enabled presence before the horizon")
	}
}

func TestInitFileWritesAnnotatedLoadableConfig(t *testing.T) {
	path := withConfigHome(t)
	if err := InitFile(path, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, want := range []string{
		"enabled = true",
		"start_at_login = true",
		"update_check = true",
		"auto_update = false",
		"scan_interval = \"3s\"",
		"idle_clear_timeout = \"20m\"",
		"Clear presence after this much terminal inactivity",
		"headliner_idle_timeout = \"60s\"",
		"activity_switching = true",
		"details_format = \"Using {tool}\"",
		"fallback_messages = [\"Working on something\", \"In the terminal\"]",
		"[ui]",
		"accent_color = \"purple\"",
		"[display]",
		"[privacy]",
		"[cta]",
		"# [[custom_tools]]",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("annotated config missing %q:\n%s", want, content)
		}
	}
	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScanInterval != Default().ScanInterval || cfg.CTA.Label != Default().CTA.Label {
		t.Fatalf("loaded config = %#v, want defaults", cfg)
	}
}

func TestFallbackMessagesLoadAndRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "absent uses default", content: `enabled = true`, want: []string{"Working on something", "In the terminal"}},
		{name: "empty uses default", content: `fallback_messages = []`, want: []string{"Working on something", "In the terminal"}},
		{name: "custom preserved", content: `fallback_messages = ["Shipping code", "Reviewing changes"]`, want: []string{"Shipping code", "Reviewing changes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, tt.content)
			cfg, err := LoadPath(path)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.FallbackMessages, tt.want) {
				t.Fatalf("loaded fallback_messages = %#v, want %#v", cfg.FallbackMessages, tt.want)
			}

			savedPath := filepath.Join(t.TempDir(), "saved.toml")
			if err := Save(cfg, savedPath); err != nil {
				t.Fatal(err)
			}
			roundTripped, err := LoadPath(savedPath)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(roundTripped.FallbackMessages, tt.want) {
				t.Fatalf("round-tripped fallback_messages = %#v, want %#v", roundTripped.FallbackMessages, tt.want)
			}
		})
	}
}

func TestInitFileRefusesExistingWithoutForce(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `enabled = false`)
	if err := InitFile(path, false); err == nil {
		t.Fatal("InitFile without force should refuse existing config")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `enabled = false` {
		t.Fatalf("existing config was overwritten: %q", data)
	}
}

func TestInitFileRefusesSymlink(t *testing.T) {
	path := withConfigHome(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.toml")
	const original = "target contents\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable on this account: %v", err)
	}

	err := InitFile(path, true)
	if err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("InitFile() error = %v, want non-regular file error", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Fatalf("symlink target was overwritten: %q", data)
	}
}

func TestInitFileRefusesNonRegularFile(t *testing.T) {
	path := withConfigHome(t)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}

	err := InitFile(path, true)
	if err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("InitFile() error = %v, want non-regular file error", err)
	}
}

func TestInitFileForceOverwrites(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `enabled = false`)
	if err := InitFile(path, true); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled {
		t.Fatal("force init should overwrite with default enabled=true")
	}
}

func TestLoadValidConfig(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `
enabled = true
start_at_login = false
update_check = false
auto_update = true
scan_interval = "5s"
idle_clear_timeout = "8h"
pin = "codex-cli"
headliner_idle_timeout = "45s"
activity_switching = false
details_format = "Working in {tool}"
feedback_url = "https://example.test/feedback"

[display]
tool_name = false
elapsed_timer = true
small_image = false
collection = false
buttons = true

[privacy]
show_directory = true
directory_allowlist = ["~/dev"]
directory_basename_only = false

[cta]
enabled = false
label = "Preview termp"
url = "https://example.test/dead-cta"

[tools.claude-code]
enabled = true
tool_name = true
show_directory = false
buttons = [{ label = "Claude", url = "https://example.test/claude" }]

[[custom_tools]]
id = "mine"
display_name = "Mine"
match = { name = "mine" }
image_url = "https://example.test/mine.png"
priority = 5
`)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StartAtLogin || cfg.UpdateCheck || !cfg.AutoUpdate || cfg.ScanInterval != "5s" || cfg.Display.ToolName {
		t.Fatalf("unexpected loaded values: %#v", cfg)
	}
	if cfg.IdleClearTimeout != "8h" || cfg.DetailsFormat != "Working in {tool}" {
		t.Fatalf("unexpected polish values: %#v", cfg)
	}
	if cfg.FeedbackURL != "https://example.test/feedback" {
		t.Fatalf("feedback_url = %q", cfg.FeedbackURL)
	}
	if cfg.Pin != "codex-cli" || cfg.HeadlinerIdleTimeout != "45s" || cfg.ActivitySwitching {
		t.Fatalf("unexpected headliner values: %#v", cfg)
	}
	if cfg.Display.Collection {
		t.Fatalf("collection should be false: %#v", cfg.Display)
	}
	if cfg.CTA.Enabled || cfg.CTA.Label != "Preview termp" || cfg.CTA.URL != "https://example.test/dead-cta" {
		t.Fatalf("CTA not loaded: %#v", cfg.CTA)
	}
	if got := cfg.Privacy.DirectoryAllowlist[0]; got != "~/dev" {
		t.Fatalf("allowlist = %q", got)
	}
	if !cfg.Resolve(registry.Tool{ID: "other"}).DirectoryAllowed(filepath.Join(canonicalTestPath(t, os.Getenv("HOME")), "dev", "termp")) {
		t.Fatal("authored ~/ allowlist did not resolve against HOME")
	}
	override := cfg.Tools["claude-code"]
	if override.ToolName == nil || !*override.ToolName || override.ShowDirectory == nil || *override.ShowDirectory {
		t.Fatalf("unexpected override: %#v", override)
	}
	if len(override.Buttons) != 1 || override.Buttons[0].Label != "Claude" {
		t.Fatalf("buttons not loaded: %#v", override.Buttons)
	}
	if len(cfg.CustomTools) != 1 || cfg.CustomTools[0].ID != "mine" || cfg.CustomTools[0].Match.Name != "mine" {
		t.Fatalf("custom tool not loaded: %#v", cfg.CustomTools)
	}
}

func TestCustomToolIconSlugLoadsAndResolves(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `
[[custom_tools]]
id = "slug-tool"
display_name = "Slug Tool"
match = { name = "slug-tool" }
icon_slug = "lazygit"
icon_source = "simpleicons"
priority = 11

[[custom_tools]]
id = "url-wins"
display_name = "URL Wins"
match = { name = "url-wins" }
image_url = "https://example.test/url-wins.png"
icon_slug = "ignored-slug"
icon_source = "simpleicons"
`)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.CustomTools) != 2 {
		t.Fatalf("custom tools = %#v", cfg.CustomTools)
	}
	slugTool := cfg.CustomTools[0]
	if slugTool.IconSlug != "lazygit" || slugTool.IconSource != "simpleicons" {
		t.Fatalf("slug fields not loaded: %#v", slugTool)
	}

	reg, err := registry.NewWithCustom(cfg.CustomTools...)
	if err != nil {
		t.Fatal(err)
	}
	resolvedSlug, ok := reg.Match("slug-tool")
	if !ok {
		t.Fatal("slug-tool did not match")
	}
	if !strings.Contains(resolvedSlug.ImageURL, "cdn.simpleicons.org/lazygit") {
		t.Fatalf("resolved image URL = %q, want Simple Icons CDN slug URL", resolvedSlug.ImageURL)
	}

	resolvedURL, ok := reg.Match("url-wins")
	if !ok {
		t.Fatal("url-wins did not match")
	}
	if resolvedURL.ImageURL != "https://example.test/url-wins.png" {
		t.Fatalf("image_url precedence failed: %q", resolvedURL.ImageURL)
	}
}

func TestDurationFallbacks(t *testing.T) {
	cfg := Default()
	cfg.ScanInterval = "bad"
	cfg.HeadlinerIdleTimeout = "also-bad"

	if got := cfg.ScanIntervalDuration(); got != 3*time.Second {
		t.Fatalf("scan interval duration = %v, want 3s", got)
	}
	if got := cfg.IdleClearTimeoutDuration(); got != 20*time.Minute {
		t.Fatalf("idle clear timeout = %v, want 20m", got)
	}
	if got := cfg.HeadlinerIdleTimeoutDuration(); got != time.Minute {
		t.Fatalf("headliner idle timeout = %v, want 1m", got)
	}

	cfg.IdleClearTimeout = "10m"
	if got := cfg.IdleClearTimeoutDuration(); got != 10*time.Minute {
		t.Fatalf("idle clear timeout = %v, want 10m", got)
	}

	cfg.IdleClearTimeout = "0"
	if got := cfg.IdleClearTimeoutDuration(); got != 0 {
		t.Fatalf("idle clear timeout = %v, want disabled", got)
	}
}

func TestLoadRejectsMalformedDurations(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "scan interval garbage", key: "scan_interval", value: "garbage"},
		{name: "scan interval zero", key: "scan_interval", value: "0"},
		{name: "idle clear garbage", key: "idle_clear_timeout", value: "garbage"},
		{name: "idle clear negative", key: "idle_clear_timeout", value: "-1s"},
		{name: "headliner timeout garbage", key: "headliner_idle_timeout", value: "garbage"},
		{name: "headliner timeout zero", key: "headliner_idle_timeout", value: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, fmt.Sprintf("%s = %q", tt.key, tt.value))

			_, err := Load()
			if err == nil {
				t.Fatalf("Load() accepted %s = %q", tt.key, tt.value)
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Load() error = %v, want field name %q", err, tt.key)
			}
		})
	}
}

func TestManagerKeepsLastGoodOnInvalidDurationReload(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, `
enabled = true
scan_interval = "7s"
idle_clear_timeout = "10m"
headliner_idle_timeout = "45s"
`)
	manager := NewManagerPath(path)
	if _, err := manager.Current(); err != nil {
		t.Fatal(err)
	}

	writeConfig(t, path, `
scan_interval = "7s"
idle_clear_timeout = "not-a-duration"
headliner_idle_timeout = "45s"
`)
	if err := manager.Reload(); err == nil {
		t.Fatal("expected invalid duration reload error")
	}
	cfg, err := manager.Current()
	if err == nil {
		t.Fatal("expected LastError after invalid duration reload")
	}
	if cfg.ScanInterval != "7s" || cfg.IdleClearTimeout != "10m" || cfg.HeadlinerIdleTimeout != "45s" {
		t.Fatalf("last-good durations not preserved: scan=%q idle=%q headliner=%q",
			cfg.ScanInterval, cfg.IdleClearTimeout, cfg.HeadlinerIdleTimeout)
	}
}

func TestResolutionOrder(t *testing.T) {
	tool := registry.Tool{
		ID:      "claude-code",
		Buttons: []registry.Button{{Label: "Default", URL: "https://example.test/default"}},
	}
	cfg := Default()
	cfg.Display.ToolName = false
	cfg.Privacy.ShowDirectory = false
	cfg.Tools["claude-code"] = ToolOverride{
		ToolName:      boolPtr(true),
		SmallImage:    boolPtr(false),
		ShowDirectory: boolPtr(true),
		Buttons:       []registry.Button{{Label: "Override", URL: "https://example.test/override"}},
		buttonsSet:    true,
	}

	resolved := cfg.Resolve(tool)
	if !resolved.Enabled || !resolved.ToolName {
		t.Fatalf("per-tool tool_name should win: %#v", resolved)
	}
	if !resolved.ElapsedTimer {
		t.Fatal("unset per-tool elapsed_timer should fall through to default true")
	}
	if resolved.SmallImage {
		t.Fatal("per-tool small_image=false should win")
	}
	if !resolved.ShowDirectory {
		t.Fatal("per-tool show_directory=true should win")
	}
	if len(resolved.Buttons) != 1 || resolved.Buttons[0].Label != "Override" {
		t.Fatalf("per-tool buttons should override registry defaults: %#v", resolved.Buttons)
	}

	cfg.Tools["claude-code"] = ToolOverride{Enabled: boolPtr(false)}
	if cfg.Resolve(tool).Enabled {
		t.Fatal("tool enabled=false should disable display")
	}

	cfg = Default()
	cfg.Enabled = false
	if cfg.Resolve(tool).Enabled {
		t.Fatal("global enabled=false should short-circuit")
	}
}

func TestPrivacyDirectoryRules(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `
[privacy]
show_directory = true
directory_allowlist = ["~/work"]
directory_basename_only = true
`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	resolved := cfg.Resolve(registry.Tool{ID: "codex-cli"})

	home := canonicalTestPath(t, os.Getenv("HOME"))
	inside := filepath.Join(home, "work", "client")
	if !resolved.DirectoryAllowed(inside) {
		t.Fatalf("expected %q to be allowed", inside)
	}
	outside := filepath.Join(home, "other")
	if resolved.DirectoryAllowed(outside) {
		t.Fatalf("expected %q to be denied", outside)
	}

	defaultResolved := Default().Resolve(registry.Tool{ID: "codex-cli"})
	if defaultResolved.DirectoryAllowed(inside) {
		t.Fatal("default show_directory=false should deny directory display")
	}
}

func TestResolvedToolDoesNotExposeDirectoryFormatting(t *testing.T) {
	if _, ok := reflect.TypeOf(ResolvedTool{}).MethodByName("DisplayDirectory"); ok {
		t.Fatal("ResolvedTool.DisplayDirectory must not expose an independent directory privacy boundary")
	}
}

func TestUnknownKeyWarns(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `
enabled = true
future_key = true
`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "future_key") {
		t.Fatalf("warnings = %#v", cfg.Warnings)
	}
}

// TestUnknownToolIDWarns is the regression for #786: an id that matches no tool
// was accepted in silence, so a tool the user meant to hide stayed visible.
func TestUnknownToolIDWarns(t *testing.T) {
	const custom = "[[custom_tools]]\nid = %q\ndisplay_name = \"My Tool\"\nmatch = { name = \"mytool\" }\nimage_key = \"k\"\n"
	const section = "unknown tool id: %s matches no built-in or custom tool, so its settings have no effect"
	const pin = "unknown tool id: pin %q matches no built-in or custom tool, so it has no effect"
	for _, tt := range []struct {
		name string
		doc  string
		want []string
	}{
		{"command name instead of id", "[tools.claude]\nenabled = false\nshow_directory = false\n", []string{fmt.Sprintf(section, "tools.claude")}},
		{"ids are case-sensitive", "[tools.Claude-Code]\nenabled = false\n", []string{fmt.Sprintf(section, "tools.Claude-Code")}},
		{"one warning per id, in a stable order", "[tools.zz]\nenabled = false\n[tools.vim]\nenabled = false\n[tools.\"a b\"]\nenabled = false\n",
			[]string{fmt.Sprintf(section, `tools."a b"`), fmt.Sprintf(section, "tools.zz")}},
		{"unknown pin", "pin = \"claude\"\n", []string{fmt.Sprintf(pin, "claude")}},
		{"empty pin", "pin = \"\"\n", nil},
		{"custom id differing by case", "[tools.MyTool]\nenabled = false\n" + fmt.Sprintf(custom, "mytool"), []string{fmt.Sprintf(section, "tools.MyTool")}},
		{"custom id", "pin = \"mytool\"\n[tools.mytool]\nenabled = false\n" + fmt.Sprintf(custom, "mytool"), nil},
		{"custom id with dots and spaces", "pin = \"my.tool v2 \"\n[tools.\"my.tool v2 \"]\nenabled = false\n" + fmt.Sprintf(custom, "my.tool v2 "), nil},
		{"custom tool replacing a built-in", "[tools.vim]\nenabled = false\n" + fmt.Sprintf(custom, "vim"), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, tt.doc)
			cfg, err := LoadPathUnsettled(path)
			if err != nil {
				t.Fatalf("LoadPathUnsettled() = %v, want an unknown id to stay a warning", err)
			}
			if !cfg.Enabled {
				t.Fatal("an unknown tool id turned presence off")
			}
			if !slices.Equal(cfg.Warnings, tt.want) {
				t.Fatalf("warnings = %#v, want %#v", cfg.Warnings, tt.want)
			}
		})
	}
}

func TestBuiltInToolIDsDoNotWarn(t *testing.T) {
	reg, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range reg.Tools() {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, fmt.Sprintf("pin = %q\n[tools.%s]\nenabled = false\n", tool.ID, tool.ID))
		cfg, err := LoadPathUnsettled(path)
		if err != nil || len(cfg.Warnings) != 0 {
			t.Errorf("%s: warnings = %#v, err = %v, want none", tool.ID, cfg.Warnings, err)
		}
	}
}

func TestLoadValidAccentColor(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "short hex", in: "#0af", want: "#0af"},
		{name: "long hex", in: "#abcdef", want: "#abcdef"},
		{name: "mixed-case long hex", in: "#12AbEF", want: "#12AbEF"},
		{name: "empty uses default palette", in: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, fmt.Sprintf(`
[ui]
accent_color = %q
`, tt.in))

			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UI.AccentColor != tt.want {
				t.Fatalf("ui.accent_color = %q, want %q", cfg.UI.AccentColor, tt.want)
			}
			if len(cfg.Warnings) != 0 {
				t.Fatalf("warnings = %#v, want none", cfg.Warnings)
			}
		})
	}
}

func TestLoadUnsetAccentColorUsesDefaultPalette(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `enabled = true`)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UI.AccentColor != DefaultAccentColor {
		t.Fatalf("ui.accent_color = %q, want default %q", cfg.UI.AccentColor, DefaultAccentColor)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("warnings = %#v, want none", cfg.Warnings)
	}
}

func TestInvalidAccentColorWarnsAndUsesDefault(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "unsupported name", value: "cyan"},
		{name: "too short hex", value: "#12"},
		{name: "non-hex digits", value: "#gggggg"},
		{name: "four-digit hex", value: "#1234"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, fmt.Sprintf(`
scan_interval = "7s"

[ui]
accent_color = %q
`, tt.value))

			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UI.AccentColor != DefaultAccentColor {
				t.Fatalf("ui.accent_color = %q, want default %q", cfg.UI.AccentColor, DefaultAccentColor)
			}
			if cfg.ScanInterval != "7s" {
				t.Fatalf("valid config was not retained: scan_interval = %q", cfg.ScanInterval)
			}
			if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "ui.accent_color") || !strings.Contains(cfg.Warnings[0], tt.value) {
				t.Fatalf("warnings = %#v, want invalid accent warning for %q", cfg.Warnings, tt.value)
			}
		})
	}
}

func TestManagerKeepsLastGoodOnMalformedReload(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)
	cfg, err := manager.Current()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScanInterval != "7s" {
		t.Fatalf("scan interval = %q", cfg.ScanInterval)
	}

	writeConfig(t, path, `scan_interval = "broken" =`)
	if err := manager.Reload(); err == nil {
		t.Fatal("expected malformed reload error")
	}
	cfg, err = manager.Current()
	if err == nil {
		t.Fatal("expected LastError after malformed reload")
	}
	if cfg.ScanInterval != "7s" {
		t.Fatalf("last-good scan interval = %q, want 7s", cfg.ScanInterval)
	}
}

func TestManagerChangesDeliversSingleReload(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)

	writeConfig(t, path, `scan_interval = "8s"`)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}

	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || reload.Config.ScanInterval != "8s" {
			t.Fatalf("notified reload = %#v, want scan interval 8s", reload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for config reload notification")
	}
}

func TestManagerChangesCoalescesBurstyReloadsToNewest(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)

	writeConfig(t, path, `scan_interval = "8s"`)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, `scan_interval = "9s"`)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}

	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || reload.Config.ScanInterval != "9s" {
			t.Fatalf("notified reload = %#v, want newest value 9s", reload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for coalesced config reload notification")
	}

	current, err := manager.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.ScanInterval != "9s" {
		t.Fatalf("current scan interval = %q, want 9s", current.ScanInterval)
	}

	writeConfig(t, path, `scan_interval = "10s"`)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, `scan_interval = "broken" =`)
	if err := manager.Reload(); err == nil {
		t.Fatal("expected malformed reload error")
	}
	select {
	case reload := <-manager.Reloads():
		if reload.Err == nil {
			t.Fatalf("coalesced reload = %#v, want newest failure", reload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for coalesced failure")
	}
}

func TestManagerWatchReportsMalformedReload(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}

	writeConfig(t, path, `scan_interval = "broken" =`)
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()

waitForMalformedReload:
	for {
		select {
		case reload := <-manager.Reloads():
			if reload.Err == nil {
				continue
			}
			if !strings.Contains(reload.Err.Error(), "expected") {
				t.Fatalf("reload failure = %v, want TOML parse error", reload.Err)
			}
			break waitForMalformedReload
		case <-timeout.C:
			t.Fatal("timed out waiting for malformed reload failure")
		}
	}
	current, err := manager.Current()
	if err == nil {
		t.Fatal("Current() error = nil after malformed watched reload")
	}
	if current.ScanInterval != "7s" {
		t.Fatalf("last-good scan interval = %q, want 7s", current.ScanInterval)
	}
}

func TestManagerWatcherErrorDoesNotInvalidateConfig(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)

	manager.reportWatchFailure(errors.New("watch backend failed"))

	select {
	case watchErr := <-manager.WatchErrors():
		if watchErr == nil || !strings.Contains(watchErr.Error(), "watch backend failed") {
			t.Fatalf("watcher error = %v, want backend failure", watchErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for watcher error")
	}
	current, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v, want valid config after watcher error", err)
	}
	if current.ScanInterval != "7s" {
		t.Fatalf("current scan interval = %q, want 7s", current.ScanInterval)
	}
	select {
	case reload := <-manager.Reloads():
		t.Fatalf("watcher error leaked into reload stream: %#v", reload)
	default:
	}
	t.Logf("watcher error left Current valid with scan_interval=%s", current.ScanInterval)
}

func TestManagerConcurrentCurrentDuringReloadKeepsLastGood(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)

	var wg sync.WaitGroup
	start := make(chan struct{})
	stop := make(chan struct{})
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
					cfg, _ := manager.Current()
					if cfg.ScanInterval != "7s" && cfg.ScanInterval != "9s" {
						errs <- fmt.Errorf("Current() scan_interval = %q, want last-good value", cfg.ScanInterval)
						return
					}
				}
			}
		}()
	}
	close(start)

	writeConfig(t, path, `scan_interval = "broken" =`)
	if err := manager.Reload(); err == nil {
		t.Fatal("expected malformed reload error")
	}
	cfg, err := manager.Current()
	if err == nil {
		t.Fatal("expected LastError after malformed reload")
	}
	if cfg.ScanInterval != "7s" {
		t.Fatalf("last-good scan interval after malformed reload = %q, want 7s", cfg.ScanInterval)
	}

	writeConfig(t, path, `scan_interval = "9s"`)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	cfg, err = manager.Current()
	if err != nil {
		t.Fatalf("Current() err after valid reload = %v", err)
	}
	if cfg.ScanInterval != "9s" {
		t.Fatalf("scan interval after valid reload = %q, want 9s", cfg.ScanInterval)
	}
}

func TestCustomToolMissingRequiredFieldRejected(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `
[[custom_tools]]
id = "missing-image"
display_name = "Missing Image"
match = { name = "missing-image" }
`)
	_, err := Load()
	if err == nil {
		t.Fatal("expected missing image validation error")
	}
	if !strings.Contains(err.Error(), "image_key, image_url, or icon_slug") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFeedbackURLValidationRejectedAtLoad(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "local file",
			value: "file:///Applications/Malicious.app",
			want:  "feedback_url must be a valid absolute http/https URL",
		},
		{
			name:  "invisible character in host",
			value: "https://exa\u00a0mple.com/",
			want:  "feedback_url host must not contain whitespace or invisible characters (found U+00A0)",
		},
		{
			name:  "over length",
			value: "https://example.test/" + strings.Repeat("x", registry.MaxButtonURLLength),
			want:  "feedback_url must be at most 512 characters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, fmt.Sprintf("feedback_url = %q\n", tt.value))
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadPathRejectsOversizedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxConfigFileSize + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = LoadPath(path)
	if err == nil || !strings.Contains(err.Error(), "config file exceeds maximum size") {
		t.Fatalf("LoadPath() error = %v, want maximum-size error", err)
	}
}

func TestToolButtonValidationRejectedAtLoad(t *testing.T) {
	tests := []struct {
		name    string
		buttons string
		want    string
	}{
		{
			name:    "over-length label",
			buttons: `[{ label = "` + strings.Repeat("X", 33) + `", url = "https://example.test" }]`,
			want:    "tools.claude-code: buttons[0].label must be at most 32 characters",
		},
		{
			name: "more than two buttons",
			buttons: `[
				{ label = "One", url = "https://example.test/one" },
				{ label = "Two", url = "https://example.test/two" },
				{ label = "Three", url = "https://example.test/three" },
			]`,
			want: "tools.claude-code: buttons must contain at most 2 entries",
		},
		{
			name:    "malformed URL",
			buttons: `[{ label = "Broken", url = "not-a-valid-url-at-all" }]`,
			want:    "tools.claude-code: buttons[0].url must be a valid absolute http/https URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigHome(t)
			writeConfig(t, path, "[tools.claude-code]\nbuttons = "+tt.buttons+"\n")
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCustomToolDiscordFieldValidationRejectedAtLoad(t *testing.T) {
	tests := []struct {
		name  string
		field string
		want  string
	}{
		{
			name:  "id length",
			field: `id = "` + strings.Repeat("i", registry.MaxToolIDLength+1) + `"`,
			want:  "custom_tools[0]: id must be at most 64 characters",
		},
		{
			name:  "display name length",
			field: `display_name = "` + strings.Repeat("n", registry.MaxDisplayNameLength+1) + `"`,
			want:  "custom_tools[0]: display_name must be at most 128 characters",
		},
		{
			name:  "image URL shape",
			field: `image_url = "not-an-absolute-url"`,
			want:  "custom_tools[0]: image_url must be a valid absolute http/https URL",
		},
		{
			name:  "image key length",
			field: `image_key = "` + strings.Repeat("k", registry.MaxImageValueLength+1) + `"`,
			want:  "custom_tools[0]: image_key must be at most 256 characters",
		},
		{
			name:  "resolved icon URL shape",
			field: "icon_slug = \"file:///tmp/icon.png\"\nicon_source = \"url\"",
			want:  "custom_tools[0]: resolved image_url must be a valid absolute http/https URL",
		},
		{
			name:  "button label length",
			field: `buttons = [{ label = "` + strings.Repeat("X", 33) + `", url = "https://example.test" }]`,
			want:  "custom_tools[0]: buttons[0].label must be at most 32 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := `id = "custom"`
			displayName := `display_name = "Custom"`
			image := `image_url = "https://example.test/custom.png"`
			buttons := ""
			switch tt.name {
			case "id length":
				id = tt.field
			case "display name length":
				displayName = tt.field
			case "image URL shape":
				image = tt.field
			case "image key length", "resolved icon URL shape":
				image = tt.field
			case "button label length":
				buttons = "\n" + tt.field
			}
			path := withConfigHome(t)
			writeConfig(t, path, "[[custom_tools]]\n"+id+"\n"+displayName+
				"\nmatch = { name = \"custom\" }\n"+image+buttons+"\n")
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCustomToolTooShortDisplayNameRejectedAtLoad(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, `[[custom_tools]]
id = "mine"
display_name = "x"
image_key = "mine"
[custom_tools.match]
name = "mine"
`)

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "custom_tools[0]: display_name must be at least 2 characters") {
		t.Fatalf("Load() error = %v, want display_name minimum-length error", err)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	path := withConfigHome(t)
	cfg := Default()
	cfg.Enabled = false
	cfg.StartAtLogin = false
	cfg.UpdateCheck = false
	cfg.AutoUpdate = true
	cfg.ScanInterval = "9s"
	cfg.IdleClearTimeout = "6h"
	cfg.Pin = "codex-cli"
	cfg.HeadlinerIdleTimeout = "2m"
	cfg.ActivitySwitching = false
	cfg.DetailsFormat = "{tool} in {dir}"
	cfg.FallbackMessages = []string{"Building quietly", "Pairing"}
	cfg.FeedbackURL = "https://example.test/feedback"
	cfg.Display.ToolName = false
	cfg.Display.Collection = false
	cfg.CTA.Enabled = false
	cfg.CTA.Label = "Preview termp"
	cfg.CTA.URL = "https://example.test/dead-cta"
	cfg.Privacy.ShowDirectory = true
	cfg.Privacy.DirectoryAllowlist = []string{"~/dev"}
	cfg.Privacy.DirectoryBasenameOnly = false
	cfg.Tools["claude-code"] = ToolOverride{
		Enabled:               boolPtr(true),
		ToolName:              boolPtr(false),
		ShowDirectory:         boolPtr(true),
		DirectoryBasenameOnly: boolPtr(true),
		Buttons:               []registry.Button{{Label: "Claude", URL: "https://example.test/claude"}},
		buttonsSet:            true,
	}
	cfg.CustomTools = []registry.CustomTool{{
		ID:          "mine",
		DisplayName: "Mine",
		Match:       registry.CustomMatch{Name: "mine"},
		IconSlug:    "lazygit",
		IconSource:  "simpleicons",
		Priority:    7,
		Buttons:     []registry.Button{{Label: "Mine", URL: "https://example.test/mine"}},
	}}

	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Enabled || loaded.StartAtLogin || loaded.UpdateCheck || !loaded.AutoUpdate || loaded.ScanInterval != "9s" || loaded.Pin != "codex-cli" {
		t.Fatalf("globals did not round-trip: %#v", loaded)
	}
	if loaded.IdleClearTimeout != "6h" || loaded.DetailsFormat != "{tool} in {dir}" {
		t.Fatalf("polish settings did not round-trip: %#v", loaded)
	}
	if !reflect.DeepEqual(loaded.FallbackMessages, cfg.FallbackMessages) {
		t.Fatalf("fallback_messages = %#v, want %#v", loaded.FallbackMessages, cfg.FallbackMessages)
	}
	if loaded.FeedbackURL != "https://example.test/feedback" {
		t.Fatalf("feedback_url did not round-trip: %#v", loaded)
	}
	if loaded.ActivitySwitching || loaded.HeadlinerIdleTimeout != "2m" {
		t.Fatalf("headliner did not round-trip: %#v", loaded)
	}
	if loaded.Display.ToolName || loaded.Display.Collection {
		t.Fatalf("display did not round-trip: %#v", loaded.Display)
	}
	if loaded.CTA.Enabled || loaded.CTA.Label != "Preview termp" || loaded.CTA.URL != "https://example.test/dead-cta" {
		t.Fatalf("CTA did not round-trip: %#v", loaded.CTA)
	}
	if !loaded.Privacy.ShowDirectory || loaded.Privacy.DirectoryBasenameOnly {
		t.Fatalf("privacy did not round-trip: %#v", loaded.Privacy)
	}
	wantAllow := "~/dev"
	if len(loaded.Privacy.DirectoryAllowlist) != 1 || loaded.Privacy.DirectoryAllowlist[0] != wantAllow {
		t.Fatalf("allowlist = %#v, want %q", loaded.Privacy.DirectoryAllowlist, wantAllow)
	}
	privacyCheck := loaded
	privacyCheck.Enabled = true
	if !privacyCheck.Resolve(registry.Tool{ID: "other"}).DirectoryAllowed(filepath.Join(canonicalTestPath(t, os.Getenv("HOME")), "dev", "termp")) {
		t.Fatal("round-tripped ~/ allowlist did not resolve against HOME")
	}
	override := loaded.Tools["claude-code"]
	if override.ToolName == nil || *override.ToolName || override.ShowDirectory == nil || !*override.ShowDirectory {
		t.Fatalf("override did not round-trip: %#v", override)
	}
	if len(override.Buttons) != 1 || override.Buttons[0].Label != "Claude" {
		t.Fatalf("override buttons = %#v", override.Buttons)
	}
	if len(loaded.CustomTools) != 1 || loaded.CustomTools[0].ID != "mine" || loaded.CustomTools[0].Priority != 7 {
		t.Fatalf("custom tools did not round-trip: %#v", loaded.CustomTools)
	}
	if loaded.CustomTools[0].IconSlug != "lazygit" || loaded.CustomTools[0].IconSource != "simpleicons" {
		t.Fatalf("custom tool slug fields did not round-trip: %#v", loaded.CustomTools[0])
	}
}

func TestCustomToolExcludeLoadSaveLoadRoundTripAndMatch(t *testing.T) {
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "input.toml")
	savedPath := filepath.Join(dir, "saved.toml")
	input := `
[[custom_tools]]
id = "mine"
display_name = "Mine"
match = { regex = "mine" }
exclude = "--helper"
image_url = "https://example.test/mine.png"
`
	if err := os.WriteFile(inputPath, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadPath(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.CustomTools) != 1 || loaded.CustomTools[0].Exclude != "--helper" {
		t.Fatalf("loaded custom tool exclude = %#v", loaded.CustomTools)
	}
	if err := Save(loaded, savedPath); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadPath(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.CustomTools) != 1 || reloaded.CustomTools[0].Exclude != "--helper" {
		t.Fatalf("reloaded custom tool exclude = %#v", reloaded.CustomTools)
	}

	reg, err := registry.NewWithCustom(reloaded.CustomTools...)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.MatchProcess(registry.ProcessInfo{Name: "mine", Cmdline: "mine --helper"}); ok {
		t.Fatal("custom exclude did not reject helper process")
	}
	if tool, ok := reg.MatchProcess(registry.ProcessInfo{Name: "mine", Cmdline: "mine --interactive"}); !ok || tool.ID != "mine" {
		t.Fatalf("interactive process match = (%#v, %t), want custom tool", tool, ok)
	}
}

// reloadDuringRewrite reloads while another program rewrites the config in
// place: the file is already truncated when Reload starts, and the content
// arrives just before a chosen read of that reload. Counting reads, not
// sleeping, fixes the order (#819). enabled must never change, and a reload
// after the write must load the new content. afterBlank is the scan interval
// once a reload has seen nothing but a blank file.
func reloadDuringRewrite(t *testing.T, before, after string, wantEnabled bool, afterBlank string) {
	const lastRead = reloadSettleAttempts + 1
	for _, tc := range []struct {
		name         string
		writeBefore  int // the read since the truncation that first sees the content
		wantInterval string
	}{
		{"before the first read", 1, "9s"}, // a finished save, so it applies at once
		{"after one blank read", 2, "7s"},
		{"after two blank reads", 3, "7s"},
		{"before the last read", lastRead, "7s"},
		{"after the reload", lastRead + 1, afterBlank}, // before the second reload's first read
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, before)
			var file *os.File // set once truncated
			reads := 0        // since the truncation
			snapshot := func(p string) fileSnapshot {
				if file != nil {
					if reads++; reads == tc.writeBefore {
						if _, err := file.WriteString(after); err != nil {
							t.Fatal(err)
						}
					}
				}
				return snapshotConfigFile(p)
			}
			// The hour keeps a held loosening from expiring during the test.
			manager := newManagerPathWithHorizon(path, snapshot, time.Now, time.Sleep, time.Hour)
			defer manager.Close()

			assertCurrent := func(stage, wantInterval string) {
				t.Helper()
				cfg, err := manager.Current()
				if err != nil {
					t.Fatalf("Current() %s: error = %v", stage, err)
				}
				if cfg.Enabled != wantEnabled {
					t.Fatalf("enabled = %t %s, want %t", cfg.Enabled, stage, wantEnabled)
				}
				if cfg.ScanInterval != wantInterval {
					t.Fatalf("scan interval = %q %s, want %q", cfg.ScanInterval, stage, wantInterval)
				}
			}

			assertCurrent("at startup", "7s")
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()

			if err := manager.Reload(); err != nil {
				t.Fatalf("Reload during the rewrite returned error: %v", err)
			}
			assertCurrent("after the reload during the rewrite", tc.wantInterval)
			if want := min(tc.writeBefore, lastRead); reads < want {
				t.Fatalf("Reload stopped after %d reads, want at least %d", reads, want)
			}

			// In production the write's own event triggers this reload.
			if err := manager.Reload(); err != nil {
				t.Fatalf("Reload after the rewrite returned error: %v", err)
			}
			assertCurrent("after the finished rewrite", "9s")
		})
	}
}

// TestManagerReloadRejectsChangingNonAtomicTruncationWindow is the #410
// regression: a
// non-atomic save (truncate, then write the final content after a delay)
// produces a transient empty file that parses as valid TOML. A reload that
// fires during that window must not adopt the transient defaults as
// last-good. If the provisional snapshot changes during the settle
// budget, the reload is a no-op; the write completion's fsnotify event
// triggers a later reload of the final content. A file that stays blank for
// the whole budget counts as deliberately emptied.
func TestManagerReloadRejectsChangingNonAtomicTruncationWindow(t *testing.T) {
	reloadDuringRewrite(t, "enabled = true\nscan_interval = \"7s\"\n", `scan_interval = "9s"`, true, Default().ScanInterval)
}

// TestManagerReloadDeliberatelyEmptiedConfigLoadsDefaults confirms that the
// extended guard delays, but does not reject, an intentional reset.
func TestManagerReloadDeliberatelyEmptiedConfigLoadsDefaults(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)

	writeConfig(t, path, ``)
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload of a deliberately emptied config returned error: %v", err)
	}
	assertManagerEnabledFalse(t, manager, "while deliberate blank is pending")
	if manager.LastError() != nil {
		t.Fatalf("LastError() = %v while deliberate blank is pending", manager.LastError())
	}
	select {
	case reload := <-manager.Reloads():
		t.Fatalf("pending deliberate blank published a misleading reload: %#v", reload)
	default:
	}

	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != Default().ScanInterval {
			t.Fatalf("deliberate blank reload = %#v, want enabled defaults", reload)
		}
	case <-time.After(enabledLooseningHorizon + time.Second):
		t.Fatal("timed out waiting for deliberate blank to load defaults")
	}
}

// TestManagerReloadPreservesEnabledFalseAcrossNonAtomicRewrite is the privacy
// variant of #410: enabled=false travels the same reload path as
// scan_interval, so a non-atomic rewrite of an unrelated field must not let
// the transient empty file flip enabled back to its true default.
func TestManagerReloadPreservesEnabledFalseAcrossNonAtomicRewrite(t *testing.T) {
	// A blank file would turn presence on, so it is held and 7s stays.
	reloadDuringRewrite(t, "enabled = false\nscan_interval = \"7s\"\n", "enabled = false\nscan_interval = \"9s\"\n", false, "7s")
}

func TestManagerReloadPreservesEnabledFalseAcrossUnlinkRecreateWindow(t *testing.T) {
	const contents = "enabled = false\nscan_interval = \"9s\"\n"
	path := withConfigHome(t)
	writeConfig(t, path, contents)
	manager := NewManagerPath(path)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeDone := make(chan error, 1)
	go func() {
		time.Sleep(120 * time.Millisecond)
		writeDone <- os.WriteFile(path, []byte(contents), 0o600)
	}()
	defer func() {
		if err := <-writeDone; err != nil {
			t.Errorf("recreate config: %v", err)
		}
	}()

	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload during unlink-recreate window returned error: %v", err)
	}

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("enabled flipped to true after Reload observed the missing-file window of an unlink-recreate save")
	}
	if cfg.ScanInterval != "9s" {
		t.Fatalf("scan interval = %q, want unchanged last-good value 9s during unlink-recreate save", cfg.ScanInterval)
	}
}

func TestManagerReloadAcceptsStableConfigDeletion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")
	manager := NewManagerPath(path)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload after deliberate deletion returned error: %v", err)
	}

	assertManagerEnabledFalse(t, manager, "while deliberate deletion is pending")
	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != Default().ScanInterval {
			t.Fatalf("deliberate deletion reload = %#v, want defaults", reload)
		}
	case <-time.After(enabledLooseningHorizon + time.Second):
		t.Fatal("timed out waiting for deliberate deletion to load defaults")
	}
}

func TestProvisionalConfigSnapshotMissingDependsOnAcceptedFile(t *testing.T) {
	missing := fileSnapshot{}
	if provisionalConfigSnapshot(missing, fileSnapshot{}) {
		t.Fatal("missing first-run candidate is provisional without a previously accepted file")
	}
	if !provisionalConfigSnapshot(missing, fileSnapshot{exists: true, data: []byte("enabled = false\n")}) {
		t.Fatal("missing candidate is not provisional after a file was previously accepted")
	}
}

func TestManagerReloadRejectsEmptySnapshotThatChangesDuringFullSettleBudget(t *testing.T) {
	path := withConfigHome(t)
	writeConfig(t, path, "scan_interval = \"9s\"\nenabled = false\n")
	manager := NewManagerPath(path)

	writer := newNonAtomicWriter(t)
	defer writer.wait(t)
	writer.write(path, "scan_interval = \"9s\"\nenabled = false\n", 100*time.Millisecond)

	<-writer.truncated
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload during stalled truncation returned error: %v", err)
	}

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("enabled flipped to true after the empty provisional snapshot changed during the settle budget")
	}
}

func TestManagerReloadRejectsPrefixSnapshotThatChangesDuringFullSettleBudget(t *testing.T) {
	const prefix = "scan_interval = \"9s\"\n"
	const suffix = "enabled = false\n"
	path := withConfigHome(t)
	writeConfig(t, path, prefix+suffix)
	manager := NewManagerPath(path)

	writer := newNonAtomicWriter(t)
	defer writer.wait(t)
	writer.writeChunked(path, prefix, suffix, 60*time.Millisecond)

	<-writer.truncated
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload during chunked write returned error: %v", err)
	}

	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if cfg.Enabled {
		t.Fatal("enabled flipped to true after the strict-prefix provisional snapshot changed during the settle budget")
	}
	if cfg.ScanInterval != "9s" {
		t.Fatalf("scan interval = %q, want final value 9s", cfg.ScanInterval)
	}
}

func TestManagerReloadAcceptsStableTrailingLineDeletion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "scan_interval = \"9s\"\nenabled = false\n")
	manager := NewManagerPath(path)

	writeConfig(t, path, "scan_interval = \"9s\"\n")
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload after deliberate trailing-line deletion returned error: %v", err)
	}

	assertManagerEnabledFalse(t, manager, "while trailing-line deletion is pending")
	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != "9s" {
			t.Fatalf("trailing-line deletion reload = %#v, want enabled=true and scan interval 9s", reload)
		}
	case <-time.After(enabledLooseningHorizon + time.Second):
		t.Fatal("timed out waiting for trailing-line deletion to load")
	}
}

func TestManagerReloadRetryRearmsForChangedLoosening(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")
	manager := NewManagerPath(path)

	writeConfig(t, path, "")
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() for initial blank = %v", err)
	}
	assertManagerEnabledFalse(t, manager, "while initial blank is pending")

	// Change to a different loosening before the first retry fires. There is
	// deliberately no further Reload call: the retry that observes this new
	// snapshot must start a fresh horizon and arrange its own successor.
	time.Sleep(500 * time.Millisecond)
	writeConfig(t, path, "scan_interval = \"5s\"\n")

	select {
	case reload := <-manager.Reloads():
		if reload.Err != nil || !reload.Config.Enabled || reload.Config.ScanInterval != "5s" {
			t.Fatalf("changed loosening reload = %#v, want enabled=true and scan interval 5s", reload)
		}
	case <-time.After(2*enabledLooseningHorizon + 2*time.Second):
		t.Fatal("timed out waiting for retry to apply changed loosening without another Reload call")
	}
}

func TestManagerReloadEnabledGuardKnownWriterEscapes(t *testing.T) {
	const (
		initial = "scan_interval = \"9s\"\nenabled = false\n"
		final   = "scan_interval = \"5s\"\nenabled = false\n"
	)

	tests := []struct {
		name  string
		start func(string) scheduledConfigWrite
	}{
		{
			name: "divergent partial",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
					if err != nil {
						return err
					}
					if _, err := f.WriteString("scan_interval = \"5s\"\n"); err != nil {
						_ = f.Close()
						return err
					}
					close(ready)
					time.Sleep(80 * time.Millisecond)
					if _, err := f.WriteString("enabled = false\n"); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
		{
			name: "chunked growing divergent",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
					if err != nil {
						return err
					}
					if _, err := f.WriteString("scan_interval = \"5s\"\n"); err != nil {
						_ = f.Close()
						return err
					}
					close(ready)
					time.Sleep(55 * time.Millisecond)
					if _, err := f.WriteString("idle_clear_timeout = \"10m\"\n"); err != nil {
						_ = f.Close()
						return err
					}
					time.Sleep(55 * time.Millisecond)
					if _, err := f.WriteString("enabled = false\n"); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
		{
			name: "shrinking divergent",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					const partial = "scan_interval = \"5s\"\nidle_clear_timeout = \"10m\"\n"
					if err := os.WriteFile(path, []byte(partial), 0o600); err != nil {
						return err
					}
					close(ready)
					time.Sleep(55 * time.Millisecond)
					if err := os.Truncate(path, int64(len("scan_interval = \"5s\"\n"))); err != nil {
						return err
					}
					time.Sleep(55 * time.Millisecond)
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						return err
					}
					if _, err := f.WriteString("enabled = false\n"); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
		{
			name: "empty beyond settle budget",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
					if err != nil {
						return err
					}
					close(ready)
					time.Sleep(450 * time.Millisecond)
					if _, err := f.WriteString(final); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
		{
			name: "missing beyond settle budget",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					if err := os.Remove(path); err != nil {
						return err
					}
					close(ready)
					time.Sleep(450 * time.Millisecond)
					return os.WriteFile(path, []byte(final), 0o600)
				})
			},
		},
		{
			name: "prefix beyond settle budget",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
					if err != nil {
						return err
					}
					if _, err := f.WriteString("scan_interval = \"9s\"\n"); err != nil {
						_ = f.Close()
						return err
					}
					close(ready)
					time.Sleep(450 * time.Millisecond)
					if _, err := f.WriteString("enabled = false\n"); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
		{
			name: "rename partial then append",
			start: func(path string) scheduledConfigWrite {
				return startScheduledConfigWrite(func(ready chan<- struct{}) error {
					tmp := path + ".partial"
					if err := os.WriteFile(tmp, []byte("scan_interval = \"5s\"\n"), 0o600); err != nil {
						return err
					}
					if err := os.Rename(tmp, path); err != nil {
						return err
					}
					close(ready)
					time.Sleep(80 * time.Millisecond)
					f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						return err
					}
					if _, err := f.WriteString("enabled = false\n"); err != nil {
						_ = f.Close()
						return err
					}
					return f.Close()
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, initial)
			manager := NewManagerPath(path)
			write := tt.start(path)
			waitScheduledConfigReady(t, write)

			if err := manager.Reload(); err != nil {
				t.Fatalf("Reload() during partial write = %v", err)
			}
			assertManagerEnabledFalse(t, manager, "after partial reload")
			waitScheduledConfigWrite(t, write)
			if err := manager.Reload(); err != nil {
				t.Fatalf("Reload() after writer completion = %v", err)
			}
			assertManagerEnabledFalse(t, manager, "after final reload")
		})
	}
}

func TestManagerReloadExplicitEnabledTrueHasNoExtendedDelay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")
	manager := NewManagerPath(path)
	writeConfig(t, path, "enabled = true\nscan_interval = \"5s\"\n")

	start := time.Now()
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	cfg, err := manager.Current()
	if err != nil || !cfg.Enabled || cfg.ScanInterval != "5s" {
		t.Fatalf("explicit true Current() = (%#v, %v)", cfg, err)
	}
	if elapsed := time.Since(start); elapsed >= enabledLooseningHorizon {
		t.Fatalf("explicit enabled=true took %v, want less than extended horizon %v", elapsed, enabledLooseningHorizon)
	}
}

func TestManagerReloadNormalEditKeepsEnabledFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\nscan_interval = \"9s\"\n")
	manager := NewManagerPath(path)
	writeConfig(t, path, "enabled = false\nscan_interval = \"5s\"\n")

	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	cfg, err := manager.Current()
	if err != nil || cfg.Enabled || cfg.ScanInterval != "5s" {
		t.Fatalf("normal enabled=false edit Current() = (%#v, %v)", cfg, err)
	}
}

// TestManagerReloadRandomWriterSchedules is the load-bearing property for
// #434. Every randomized schedule ends with an explicit enabled=false, and
// the invariant is that Manager never exposes enabled=true while getting
// there. The fixed seed set keeps CI reproducible while varying chunk sizes,
// pauses, and save strategy.
//
// Stalls longer than enabledLooseningHorizon are deliberately excluded. Such
// a valid key-omitting snapshot is indistinguishable from an intentional
// blank reset and is the documented residual of the time-bounded guard.
func TestManagerReloadRandomWriterSchedules(t *testing.T) {
	const schedulesPerSeed = 10
	seeds := []int64{434, 410, 425}

	for _, seed := range seeds {
		for schedule := 0; schedule < schedulesPerSeed; schedule++ {
			seed := seed
			schedule := schedule
			t.Run(fmt.Sprintf("seed_%d_schedule_%02d", seed, schedule), func(t *testing.T) {
				t.Parallel()
				rng := rand.New(rand.NewSource(seed*1000 + int64(schedule)))
				path := filepath.Join(t.TempDir(), "config.toml")
				writeConfig(t, path, "scan_interval = \"9s\"\nenabled = false\n")
				manager := NewManagerPath(path)
				var enabledObservations atomic.Int64
				stopObserver := make(chan struct{})
				observerDone := make(chan struct{})
				var stopObserverOnce sync.Once
				stopAndWaitForObserver := func() {
					stopObserverOnce.Do(func() {
						close(stopObserver)
						<-observerDone
					})
				}
				t.Cleanup(stopAndWaitForObserver)
				go func() {
					defer close(observerDone)
					for {
						select {
						case <-stopObserver:
							return
						default:
						}
						cfg, _ := manager.Current()
						if cfg.Enabled {
							enabledObservations.Add(1)
						}
					}
				}()

				scanSeconds := 4 + rng.Intn(5)
				firstLine := fmt.Sprintf("scan_interval = \"%ds\"\n", scanSeconds)
				suffix := []byte("idle_clear_timeout = \"10m\"\nenabled = false\n")
				var sizes []int
				var pauses []time.Duration
				for remaining := len(suffix); remaining > 0; {
					size := 1 + rng.Intn(12)
					sizes = append(sizes, size)
					pauses = append(pauses, time.Duration(3+rng.Intn(15))*time.Millisecond)
					remaining -= size
				}
				initialPause := time.Duration(45+rng.Intn(70)) * time.Millisecond

				var write scheduledConfigWrite
				switch rng.Intn(3) {
				case 0:
					write = startScheduledConfigWrite(func(ready chan<- struct{}) error {
						f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
						if err != nil {
							return err
						}
						if _, err := f.WriteString(firstLine); err != nil {
							_ = f.Close()
							return err
						}
						close(ready)
						time.Sleep(initialPause)
						if err := writeChunks(f, suffix, sizes, pauses); err != nil {
							_ = f.Close()
							return err
						}
						return f.Close()
					})
				case 1:
					write = startScheduledConfigWrite(func(ready chan<- struct{}) error {
						if err := os.Remove(path); err != nil {
							return err
						}
						close(ready)
						// Missing snapshots use the existing ~300ms settle
						// budget, so exercise stalls beyond that budget while
						// remaining far below the extended horizon.
						time.Sleep(time.Duration(350+rng.Intn(150)) * time.Millisecond)
						f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
						if err != nil {
							return err
						}
						if _, err := f.WriteString(firstLine); err != nil {
							_ = f.Close()
							return err
						}
						if err := writeChunks(f, suffix, sizes, pauses); err != nil {
							_ = f.Close()
							return err
						}
						return f.Close()
					})
				default:
					write = startScheduledConfigWrite(func(ready chan<- struct{}) error {
						tmp := path + ".partial"
						if err := os.WriteFile(tmp, []byte(firstLine), 0o600); err != nil {
							return err
						}
						if err := os.Rename(tmp, path); err != nil {
							return err
						}
						close(ready)
						time.Sleep(initialPause)
						f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
						if err != nil {
							return err
						}
						if err := writeChunks(f, suffix, sizes, pauses); err != nil {
							_ = f.Close()
							return err
						}
						return f.Close()
					})
				}

				waitScheduledConfigReady(t, write)
				if err := manager.Reload(); err != nil {
					t.Fatalf("Reload() during randomized write = %v", err)
				}
				waitScheduledConfigWrite(t, write)
				if err := manager.Reload(); err != nil {
					t.Fatalf("Reload() after randomized write = %v", err)
				}
				stopAndWaitForObserver()
				if got := enabledObservations.Load(); got != 0 {
					t.Fatalf("Current() exposed enabled=true %d times during randomized write", got)
				}
			})
		}
	}
}

// TestManagerWatchIgnoresTransientEmptyDuringNonAtomicWrite drives the #410
// scenario through the real fsnotify-backed Watch() pipeline (the same path
// production and CI hit), rather than calling Reload() directly. It confirms
// last-good never regresses to defaults for any reload observed while a
// non-atomic save is in flight, and settles on the final content once the
// filesystem quiets down.
func TestManagerWatchIgnoresTransientEmptyDuringNonAtomicWrite(t *testing.T) {
	path := withConfigHome(t)
	// enabled is stated explicitly so construction certifies presence-on
	// immediately (#548); this test is about reload behavior, not about the
	// constructor's ambiguity handling.
	writeConfig(t, path, "enabled = true\nscan_interval = \"7s\"\n")
	manager := NewManagerPath(path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}

	writer := newNonAtomicWriter(t)
	defer writer.wait(t)
	writer.write(path, `scan_interval = "9s"`, 3*time.Millisecond)

	deadline := time.After(2 * time.Second)
	sawFinal := false
	for !sawFinal {
		select {
		case reload := <-manager.Reloads():
			if reload.Err == nil && reload.Config.ScanInterval == Default().ScanInterval && Default().ScanInterval != "7s" {
				t.Fatalf("watch-driven reload adopted defaults as last-good: %#v", reload)
			}
			if reload.Err == nil && reload.Config.ScanInterval == "9s" {
				sawFinal = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for the fsnotify-driven reload to settle on the final content")
		}
	}

	current, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if current.ScanInterval != "9s" {
		t.Fatalf("last-good scan interval = %q, want settled value 9s", current.ScanInterval)
	}
}

// ---------------------------------------------------------------------------
// #447: the loosening horizon must guard every privacy-loosening transition,
// not just the global enabled flag.
// ---------------------------------------------------------------------------

// TestPrivacyPostureCoversAllPrivacyFields fails the day a field is added to
// Privacy without a conscious decision about whether the loosening-horizon
// posture snapshot (postureFor in config.go) needs to grow to cover it. That
// enumeration-of-one failure mode is what let #447 happen: the #434 guard
// covered exactly the enabled flag and nothing else.
func TestPrivacyPostureCoversAllPrivacyFields(t *testing.T) {
	// Every field of Privacy must be listed here. Add a new field to postureFor
	// (and to permissivenessLoosened's reasoning about it) before adding it here.
	covered := map[string]bool{
		"ShowDirectory":         true,
		"DirectoryAllowlist":    true,
		"DirectoryBasenameOnly": true,
	}
	typ := reflect.TypeOf(Privacy{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if !covered[name] {
			t.Fatalf("Privacy field %q is not covered by the loosening-horizon posture snapshot; "+
				"add it to postureFor/permissivenessLoosened in config.go and to this test's covered list", name)
		}
	}
	if len(covered) != typ.NumField() {
		t.Fatalf("covered-field list is stale: expected %d Privacy fields, list declares %d", typ.NumField(), len(covered))
	}
}

// TestPrivacyPostureCoversToolOverridePrivacyFields is the ToolOverride
// counterpart. ToolOverride mixes privacy fields (Enabled, ShowDirectory,
// DirectoryAllowlist, DirectoryBasenameOnly, ToolName, SmallImage) with
// display-only fields (ElapsedTimer, Buttons) that do not affect what is
// disclosed. A new exported field must be explicitly classified into one of
// the two lists below, so it cannot silently join neither.
//
// SmallImage was misclassified as display-only until #573: when on, it
// publishes another running tool's DisplayName and icon
// (internal/presence/activity.go:354), which is disclosure of a second
// tool's identity by any reading, not merely a display preference for the
// current tool's own presence. #573 also found it absent from postureFor,
// so a truncated config that dropped an explicit `small_image = false`
// silently reverted to the permissive default. It is now covered by
// postureFor/Config.Resolve (see privacyPosture in config.go).
func TestPrivacyPostureCoversToolOverridePrivacyFields(t *testing.T) {
	displayOnly := map[string]bool{
		"ElapsedTimer": true,
		"Buttons":      true,
	}
	privacyRelevant := map[string]bool{
		"Enabled":               true,
		"ToolName":              true,
		"ShowDirectory":         true,
		"DirectoryAllowlist":    true,
		"DirectoryBasenameOnly": true,
		"SmallImage":            true,
	}
	typ := reflect.TypeOf(ToolOverride{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		name := field.Name
		if displayOnly[name] {
			continue
		}
		if !privacyRelevant[name] {
			t.Fatalf("ToolOverride field %q is classified as neither display-only nor privacy-relevant; "+
				"classify it in TestPrivacyPostureCoversToolOverridePrivacyFields and, if privacy-relevant, "+
				"confirm postureFor/Config.Resolve cover it", name)
		}
	}
}

// assertPrivacyHoldsAcrossTruncationStall writes prefix immediately (leaving
// a genuinely truncated, non-empty, stable-looking file on disk), stalls for
// stall (which must exceed the ordinary ~300ms settle budget so the prefix
// itself would otherwise be accepted as final), then appends suffix to
// complete the original content. While the writer is stalled beyond the
// ordinary settle budget but inside the enabledLooseningHorizon, check must
// keep reporting the restrictive state on every observed reload.
func assertPrivacyHoldsAcrossTruncationStall(t *testing.T, path string, manager *Manager, prefix, suffix string, stall time.Duration, check func(Config) error) {
	t.Helper()
	writer := newNonAtomicWriter(t)
	defer writer.wait(t)
	writer.writeChunked(path, prefix, suffix, stall)
	<-writer.truncated

	deadline := time.Now().Add(stall - 50*time.Millisecond)
	if deadline.Before(time.Now().Add(reloadSettleInterval * (reloadSettleAttempts + 5))) {
		t.Fatalf("test stall %v too short to observe the ordinary settle budget elapse", stall)
	}
	observed := 0
	for time.Now().Before(deadline) {
		_ = manager.Reload()
		cfg, err := manager.Current()
		if err != nil {
			t.Fatalf("Current() during stall = %v", err)
		}
		if err := check(cfg); err != nil {
			t.Fatalf("%v (observed %d times before this failure)", err, observed)
		}
		observed++
		time.Sleep(20 * time.Millisecond)
	}
	if observed == 0 {
		t.Fatal("test never actually observed a reload during the stall window")
	}
}

// TestManagerReloadPreservesAllowlistAcrossTruncationStall is the #447
// reproduction: a writer truncates the config to a strict prefix that drops
// the directory_allowlist line, then stalls past the ordinary ~300ms settle
// budget. Before this fix, the guard only covered the enabled flag, so the
// truncated (unrestricted) allowlist was accepted as soon as it looked
// stable, deep inside the 3s horizon.
func TestManagerReloadPreservesAllowlistAcrossTruncationStall(t *testing.T) {
	const prefix = "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n"
	const suffix = "directory_allowlist = [\"/allowed/only\"]\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, prefix+suffix)
	manager := NewManagerPath(path)

	before, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() before truncation = %v", err)
	}
	if resolved := before.Resolve(registry.Tool{ID: "any"}); resolved.DirectoryAllowed("/home/secret") {
		t.Fatal("precondition failed: /home/secret should not be allowed before truncation")
	}

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		if resolved := cfg.Resolve(registry.Tool{ID: "any"}); resolved.DirectoryAllowed("/home/secret") {
			return fmt.Errorf("allowlist lost to a stalled truncation before the loosening horizon elapsed: %#v", cfg.Privacy)
		}
		return nil
	})
}

// TestManagerReloadPreservesEffectiveAllowlistAcrossSwapStall is the #518
// reproduction: a writer changes the global allowlist before restoring vim's
// per-tool override. The valid partial config must not temporarily authorize
// vim for a path that both the previous and final configs deny.
func TestManagerReloadPreservesEffectiveAllowlistAcrossSwapStall(t *testing.T) {
	const prefix = "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n" +
		"directory_allowlist = [\"/transient\"]\n"
	const suffix = "[tools.vim]\n" +
		"directory_allowlist = [\"/original\"]\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n"+
		"[privacy]\n"+
		"show_directory = true\n"+
		"directory_allowlist = [\"/original\"]\n"+
		suffix)
	manager := NewManagerPath(path)

	if resolved := mustCurrent(t, manager).Resolve(registry.Tool{ID: "vim"}); resolved.DirectoryAllowed("/transient/project") {
		t.Fatal("precondition failed: vim should deny /transient before the edit")
	}

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		resolved := cfg.Resolve(registry.Tool{ID: "vim"})
		if resolved.DirectoryAllowed("/transient/project") {
			return fmt.Errorf("vim inherited a transient global allowlist before its final override was restored: %#v", resolved.DirectoryAllowlist)
		}
		return nil
	})
}

func TestAllowlistCoverageLoosened(t *testing.T) {
	tests := []struct {
		name string
		prev []string
		next []string
		want bool
	}{
		{name: "same coverage reordered", prev: []string{"/one", "/two"}, next: []string{"/two", "/one"}},
		{name: "tightened", prev: []string{"/one"}, next: []string{"/one/project"}},
		{name: "redundant child added", prev: []string{"/one"}, next: []string{"/one", "/one/project"}},
		{name: "previously unrestricted", prev: nil, next: []string{"/one"}},
		{name: "widened to parent", prev: []string{"/one/project"}, next: []string{"/one"}, want: true},
		{name: "disjoint swap", prev: []string{"/one"}, next: []string{"/two"}, want: true},
		{name: "new disjoint entry", prev: []string{"/one"}, next: []string{"/one", "/two"}, want: true},
		{name: "became unrestricted", prev: []string{"/one"}, next: nil, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := allowlistCoverageLoosened(tt.prev, tt.next); got != tt.want {
				t.Fatalf("allowlistCoverageLoosened(%q, %q) = %t, want %t", tt.prev, tt.next, got, tt.want)
			}
		})
	}
}

func BenchmarkAllowlistCoverageLoosened(b *testing.B) {
	for _, n := range []int{10, 50, 200, 1000} {
		allowlist := make([]string, n)
		for i := range allowlist {
			allowlist[i] = filepath.Join("allowlist", fmt.Sprintf("entry-%d", i))
		}
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			for b.Loop() {
				if allowlistCoverageLoosened(allowlist, allowlist) {
					b.Fatal("unchanged allowlist reported as loosened")
				}
			}
		})
	}
}

// TestManagerReloadPreservesPerToolShowDirectoryAcrossTruncationStall covers
// a per-tool show_directory=false override (extra privacy for one tool) that
// is lost to a truncating, stalling writer while the global show_directory
// is true. Losing the override must not immediately re-expose that tool's
// directory.
func TestManagerReloadPreservesPerToolShowDirectoryAcrossTruncationStall(t *testing.T) {
	const prefix = "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n"
	const suffix = "[tools.claude-code]\n" +
		"show_directory = false\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, prefix+suffix)
	manager := NewManagerPath(path)

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		resolved := cfg.Resolve(registry.Tool{ID: "claude-code"})
		if resolved.ShowDirectory {
			return fmt.Errorf("per-tool show_directory=false lost to a stalled truncation before the loosening horizon elapsed: %#v", cfg.Tools)
		}
		return nil
	})
}

// TestManagerReloadPreservesPerToolBasenameOnlyAcrossTruncationStall covers a
// per-tool directory_basename_only=true override (extra privacy for one
// tool, hiding nested path segments) that is lost to a truncating, stalling
// writer while the global directory_basename_only is false.
func TestManagerReloadPreservesPerToolBasenameOnlyAcrossTruncationStall(t *testing.T) {
	const prefix = "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n" +
		"directory_basename_only = false\n"
	const suffix = "[tools.claude-code]\n" +
		"directory_basename_only = true\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, prefix+suffix)
	manager := NewManagerPath(path)

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		resolved := cfg.Resolve(registry.Tool{ID: "claude-code"})
		if !resolved.DirectoryBasenameOnly {
			return fmt.Errorf("per-tool directory_basename_only=true lost to a stalled truncation before the loosening horizon elapsed: %#v", cfg.Tools)
		}
		return nil
	})
}

// TestManagerReloadPreservesPerToolOptOutAcrossTruncationStall is the #447
// per-tool reproduction: a `[tools.<id>] enabled = false` opt-out is dropped
// by a stalling truncation and must not silently re-enable that tool.
func TestManagerReloadPreservesPerToolOptOutAcrossTruncationStall(t *testing.T) {
	const prefix = "enabled = true\n"
	const suffix = "[tools.claude-code]\n" +
		"enabled = false\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, prefix+suffix)
	manager := NewManagerPath(path)

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		resolved := cfg.Resolve(registry.Tool{ID: "claude-code"})
		if resolved.Enabled {
			return fmt.Errorf("per-tool opt-out lost to a stalled truncation before the loosening horizon elapsed: %#v", cfg.Tools)
		}
		return nil
	})
}

// TestManagerReloadPreservesPerToolOptOutWhileGlobalEnabledAlsoLoosens is the
// round-3 review finding: Config.Resolve returns early when the global flag
// is off, before applying any per-tool override, so a naive
// prev-posture-vs-next-posture comparison never sees a per-tool tightening
// while the accepted config is globally disabled. Combine that with
// skipEnabledDimension neutralizing the enabled dimension for an explicit
// global enabled transition, and a per-tool opt-out that disappears in the
// SAME edit that flips the global flag on used to pay no horizon at all --
// `enabled` is the first key in the file, so a top-down writer stalling
// after line 1 produces exactly this valid partial. Reproduced by the lead
// at 16ms. permissivenessLoosened now resolves prev with Enabled forced true
// so per-tool overrides are actually applied and compared; only the
// tool-agnostic global posture's enabled dimension is neutralized, never a
// real per-tool id's.
func TestManagerReloadPreservesPerToolOptOutWhileGlobalEnabledAlsoLoosens(t *testing.T) {
	const prefix = "enabled = true\n"
	const suffix = "[tools.vim]\n" +
		"enabled = false\n"

	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = false\n"+suffix)
	manager := NewManagerPath(path)

	if resolved := mustCurrent(t, manager).Resolve(registry.Tool{ID: "vim"}); resolved.Enabled {
		t.Fatal("precondition failed: vim should be disabled before the edit")
	}

	assertPrivacyHoldsAcrossTruncationStall(t, path, manager, prefix, suffix, 900*time.Millisecond, func(cfg Config) error {
		resolved := cfg.Resolve(registry.Tool{ID: "vim"})
		if resolved.Enabled {
			return fmt.Errorf("per-tool opt-out for vim was lost the instant the global enabled flag also flipped true, before the loosening horizon elapsed: %#v", cfg.Tools)
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// #448: the blank-config horizon for whole-document loads must not exit early.
// ---------------------------------------------------------------------------

// TestLoadPathHorizonSurvivesFileDeletionMidHorizon is #448 route A, driven
// by an injected snapshot sequence and virtual clock (not real timing, so it
// cannot be flaky in CI): the file reads as blank, then "disappears" 700ms
// (virtual) into the load. Before the fix, boundedSettledConfigSnapshotWith
// always assumed no file had ever existed, so the missing-file fast path
// fired and handed back defaults at ~700ms, deep inside the 3s horizon.
func TestLoadPathHorizonSurvivesFileDeletionMidHorizon(t *testing.T) {
	start := time.Unix(0, 0)
	current := start
	now := func() time.Time { return current }
	sleep := func(d time.Duration) { current = current.Add(d) }

	const deleteAt = 700 * time.Millisecond
	snapshot := func(string) fileSnapshot {
		if current.Sub(start) < deleteAt {
			return fileSnapshot{exists: true, data: []byte("  \n")}
		}
		return fileSnapshot{exists: false}
	}

	snap, err := settledConfigSnapshotForLoadWith("config.toml", snapshot, now, sleep)
	elapsed := current.Sub(start)
	if err != nil {
		t.Fatalf("settledConfigSnapshotForLoadWith() error = %v", err)
	}
	if elapsed < enabledLooseningHorizon {
		t.Fatalf("returned after %v virtual time with snap=%#v; want at least the %v horizon before accepting a disappearance as a deliberate deletion", elapsed, snap, enabledLooseningHorizon)
	}
	if snap.exists {
		t.Fatalf("snap = %#v, want missing (the deletion is stable at the point the horizon elapses)", snap)
	}
}

// TestLoadPathHorizonSurvivesContentFlickerMidHorizon is #448 route B, also
// driven by an injected snapshot sequence and virtual clock rather than real
// timing (a clock-driven flicker test would be flaky in CI -- exactly the
// mistake #441's first bounded-settle test made). The file reads as blank,
// then for one settle-interval tick shows real content (a writer's single
// exposed poll), then reverts to blank and stalls there for the rest of the
// load. Before the fix, that one non-blank poll caused the horizon loop to
// exit and re-settle once, landing back on blank and returning defaults
// immediately instead of continuing the horizon.
func TestLoadPathHorizonSurvivesContentFlickerMidHorizon(t *testing.T) {
	start := time.Unix(0, 0)
	current := start
	now := func() time.Time { return current }
	sleep := func(d time.Duration) { current = current.Add(d) }

	const flickerAt = 933 * time.Millisecond
	snapshot := func(string) fileSnapshot {
		elapsed := current.Sub(start)
		if elapsed >= flickerAt && elapsed < flickerAt+reloadSettleInterval {
			return fileSnapshot{exists: true, data: []byte("pin = \"flicker\"\n")}
		}
		return fileSnapshot{exists: true, data: []byte("  \n")}
	}

	snap, err := settledConfigSnapshotForLoadWith("config.toml", snapshot, now, sleep)
	elapsed := current.Sub(start)
	if err != nil {
		t.Fatalf("settledConfigSnapshotForLoadWith() error = %v", err)
	}
	if elapsed < enabledLooseningHorizon {
		t.Fatalf("flicker returned after %v virtual time with snap=%#v; want at least the %v horizon", elapsed, snap, enabledLooseningHorizon)
	}
	if !ambiguousBlankConfigSnapshot(snap) {
		t.Fatalf("snap = %#v, want ambiguous-blank (the flicker never produced a genuinely settled non-blank result)", snap)
	}
}

// ---------------------------------------------------------------------------
// #449: a blank directory_allowlist entry must not silently mean allow-all.
// ---------------------------------------------------------------------------

func TestDirectoryAllowlistBlankEntriesRejected(t *testing.T) {
	cases := []string{
		`directory_allowlist = [""]`,
		`directory_allowlist = [" "]`,
		`directory_allowlist = ["", ""]`,
		`directory_allowlist = ["/allowed", " "]`,
	}
	for _, entriesLine := range cases {
		t.Run(entriesLine, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			content := "enabled = true\n[privacy]\nshow_directory = true\n" + entriesLine + "\n"
			writeConfig(t, path, content)

			cfg, err := LoadPath(path)
			if err == nil {
				t.Fatalf("LoadPath() with blank allowlist entry = nil error, want a validation error; resolved allowlist = %#v", cfg.Privacy.DirectoryAllowlist)
			}
			if cfg.Enabled {
				t.Fatalf("invalid config left presence enabled: %#v", cfg)
			}
		})
	}
}

// TestDirectoryAllowlistPresentButEmptyWarnsAndAllowsAll covers the lead's
// review finding on the original #449 fix: `termp config init`'s own
// AnnotatedSample has always emitted a top-level `directory_allowlist = []`
// for every existing user. Rejecting that outright at load would silently
// disable presence on upgrade for every one of them (an invalid config loads
// with presence off per the #395 policy) -- exactly the kind of silent
// failure this issue family exists to eliminate, just moved to a new place.
// A present-but-empty top-level allowlist must instead load successfully,
// keep meaning "no restriction configured" (same as an absent key), and
// surface a Config.Warnings entry so the ambiguity is visible, not silent.
func TestDirectoryAllowlistPresentButEmptyWarnsAndAllowsAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\ndirectory_allowlist = []\n")

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() with present-but-empty top-level allowlist = %v, want success", err)
	}
	if !cfg.Enabled {
		t.Fatal("present-but-empty top-level allowlist disabled presence; want it to load as no-restriction, same as an absent key")
	}
	resolved := cfg.Resolve(registry.Tool{ID: "any"})
	if !resolved.DirectoryAllowed("/anywhere/at/all") {
		t.Fatal("present-but-empty top-level allowlist should mean no restriction, same as an absent key")
	}
	found := false
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "directory_allowlist") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no warning surfaced for a present-but-empty top-level allowlist; warnings = %#v", cfg.Warnings)
	}
}

// TestDirectoryAllowlistLegacyAnnotatedSampleStillLoads is the lead's
// requested regression: a byte-for-byte legacy config as `termp config init`
// generated it before #449 (including the trailing comment) must still load
// with presence enabled and a warning, not fail closed.
func TestDirectoryAllowlistLegacyAnnotatedSampleStillLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	legacy := "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = false         # Show the working directory on Discord. Off by default.\n" +
		"directory_allowlist = []    # Optional path prefixes allowed when show_directory is true.\n" +
		"directory_basename_only = true # Show only the final directory name; false shows at most the last two segments.\n"
	writeConfig(t, path, legacy)

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() legacy config init output = %v, want success (this must not break every user who ever ran `termp config init`)", err)
	}
	if !cfg.Enabled {
		t.Fatal("legacy config from `termp config init` lost presence on load; every existing user would silently stop publishing")
	}
	found := false
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "directory_allowlist") {
			found = true
		}
	}
	if !found {
		t.Fatalf("legacy config loaded but with no warning about the empty allowlist; warnings = %#v", cfg.Warnings)
	}
}

// TestManagerReloadStillGatesGlobalAllowlistBecomingPresentButEmpty confirms
// that downgrading the present-but-empty top-level allowlist from a hard
// validation error to a warning (per the lead's review of the original #449
// fix) did not accidentally route around #447's loosening horizon. The
// resolved allowlist becomes empty (unrestricted) either way; #447's guard
// operates on the resolved posture in Config.Resolve/permissivenessLoosened,
// entirely independent of whether validate() treats the source form as an
// error or a warning, so this transition must still be held pending rather
// than applied on the very next Reload.
func TestManagerReloadStillGatesGlobalAllowlistBecomingPresentButEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\ndirectory_allowlist = [\"/allowed/only\"]\n")
	manager := NewManagerPath(path)

	if resolved := mustCurrent(t, manager).Resolve(registry.Tool{ID: "any"}); resolved.DirectoryAllowed("/home/secret") {
		t.Fatal("precondition failed: /home/secret should not be allowed before the edit")
	}

	writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\ndirectory_allowlist = []\n")
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() = %v", err)
	}

	resolved := mustCurrent(t, manager).Resolve(registry.Tool{ID: "any"})
	if resolved.DirectoryAllowed("/home/secret") {
		t.Fatal("an explicit present-but-empty allowlist bypassed the loosening horizon on the very next reload; #449's warning downgrade must not affect #447's gate")
	}
}

func mustCurrent(t *testing.T, manager *Manager) Config {
	t.Helper()
	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() = %v", err)
	}
	return cfg
}

func TestDirectoryAllowlistAbsentMeansNoRestriction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\n")

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() with absent allowlist = %v, want success", err)
	}
	resolved := cfg.Resolve(registry.Tool{ID: "any"})
	if !resolved.DirectoryAllowed("/anywhere/at/all") {
		t.Fatal("an absent directory_allowlist must still mean no restriction")
	}
}

// TestDirectoryAllowlistToolOverrideEmptyAllowed confirms the #449 fix does
// not regress the documented per-tool behavior (docs/product/config-schema.md):
// an explicit, present-but-empty per-tool allowlist deliberately opts that
// tool out of a restrictive global allowlist, and remains valid.
func TestDirectoryAllowlistToolOverrideEmptyAllowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n" +
		"directory_allowlist = [\"/restricted\"]\n" +
		"[tools.claude-code]\n" +
		"directory_allowlist = []\n"
	writeConfig(t, path, content)

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() with empty per-tool allowlist override = %v, want success", err)
	}
	resolved := cfg.Resolve(registry.Tool{ID: "claude-code"})
	if !resolved.DirectoryAllowed("/anywhere/at/all") {
		t.Fatal("an explicit empty per-tool allowlist should opt that tool out of the global restriction")
	}
	other := cfg.Resolve(registry.Tool{ID: "other-tool"})
	if other.DirectoryAllowed("/anywhere/at/all") {
		t.Fatal("the global allowlist should still restrict tools without an override")
	}
}

// TestDirectoryAllowlistToolOverrideBlankEntryRejected confirms blank entries
// are rejected at the tool-override level too, not just the top level.
func TestDirectoryAllowlistToolOverrideBlankEntryRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "enabled = true\n" +
		"[privacy]\n" +
		"show_directory = true\n" +
		"[tools.claude-code]\n" +
		"directory_allowlist = [\"\"]\n"
	writeConfig(t, path, content)

	if _, err := LoadPath(path); err == nil {
		t.Fatal("LoadPath() with blank per-tool allowlist entry = nil error, want a validation error")
	}
}

// TestSaveDoesNotRewriteAllowlistMeaning is the #449 round-trip guard: a
// valid, non-blank allowlist must come back byte-for-byte equivalent (as a
// resolved value) after Save, and Save must never be reached with a config
// whose allowlist entries were silently altered by loading.
func TestSaveDoesNotRewriteAllowlistMeaning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	entry := filepath.Join(string(filepath.Separator), "allowed", "only")
	writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\ndirectory_allowlist = [\""+filepath.ToSlash(entry)+"\"]\n[tools.vim]\ndirectory_allowlist = []\n")

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() = %v", err)
	}
	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save() = %v", err)
	}

	// Assert the MEANING survives a save/reload round trip rather than the
	// exact bytes: filepath.Clean normalizes separators per platform, so a
	// byte comparison here asserts the host's path style, not the contract.
	reloaded, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() after Save() = %v", err)
	}
	if got := len(reloaded.Privacy.DirectoryAllowlist); got != 1 {
		t.Fatalf("allowlist has %d entries after Save(), want 1: %#v", got, reloaded.Privacy.DirectoryAllowlist)
	}
	tool := registry.Tool{ID: "claude-code"}
	if !reloaded.Resolve(tool).DirectoryAllowed(entry) {
		t.Fatalf("Save() changed the allowlist meaning: %q no longer allowed (allowlist=%#v)", entry, reloaded.Privacy.DirectoryAllowlist)
	}
	if reloaded.Resolve(tool).DirectoryAllowed(filepath.Join(string(filepath.Separator), "somewhere", "else")) {
		t.Fatal("Save() widened the allowlist to allow an unlisted path")
	}

	outside := filepath.Join(string(filepath.Separator), "outside", "global", "allowlist")
	if !reloaded.Resolve(registry.Tool{ID: "vim"}).DirectoryAllowed(outside) {
		t.Fatal("Save() dropped vim's explicit empty allowlist override")
	}
	if reloaded.Resolve(registry.Tool{ID: "other-tool"}).DirectoryAllowed(outside) {
		t.Fatal("Save() stopped a tool without an override from inheriting the global allowlist")
	}
}

func TestSavePreservesAuthoredDirectoryAllowlistPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n"+
		"[privacy]\n"+
		"show_directory = true\n"+
		"directory_allowlist = [\"~/projects\"]\n"+
		"[tools.vim]\n"+
		"directory_allowlist = [\"~/vim-projects\"]\n")

	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() = %v", err)
	}
	if !cfg.Resolve(registry.Tool{ID: "other"}).DirectoryAllowed(filepath.Join(home, "projects", "termp")) {
		t.Fatal("global authored ~/ path did not resolve against HOME")
	}
	if !cfg.Resolve(registry.Tool{ID: "vim"}).DirectoryAllowed(filepath.Join(home, "vim-projects", "plugin")) {
		t.Fatal("per-tool authored ~/ path did not resolve against HOME")
	}

	if err := Save(cfg, path); err != nil {
		t.Fatalf("Save() = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() = %v", err)
	}
	saved := string(data)
	for _, authored := range []string{`"~/projects"`, `"~/vim-projects"`} {
		if !strings.Contains(saved, authored) {
			t.Fatalf("saved config does not preserve authored path %s:\n%s", authored, saved)
		}
	}
	if strings.Contains(saved, home) {
		t.Fatalf("saved config hard-codes HOME %q:\n%s", home, saved)
	}
}

func TestMalformedCustomToolRegexFailsClosedDuringLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n"+
		"[[custom_tools]]\n"+
		"id = \"x\"\n"+
		"display_name = \"xx\"\n"+
		"image_key = \"k\"\n"+
		"match = { regex = \"([a-z\" }\n")

	cfg, err := LoadPathUnsettled(path)
	if err == nil || !strings.Contains(err.Error(), "custom_tools[0]: match.regex: error parsing regexp") {
		t.Fatalf("LoadPathUnsettled() error = %v, want indexed match.regex validation error", err)
	}
	if cfg.Enabled {
		t.Fatal("invalid custom-tool regex must return the fail-closed config with presence disabled")
	}
}

func TestBlankToolOverrideIDIsRejected(t *testing.T) {
	// "" is the sentinel permissivenessLoosened uses for the tool-agnostic
	// global posture, and it is also a legal TOML map key. Rejecting the key
	// removes that collision by construction. Custom tools already reject a
	// blank id; this makes [tools] consistent with them.
	for _, id := range []string{`""`, `" "`, `"\t"`} {
		t.Run(id, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, "enabled = true\n[tools."+id+"]\nenabled = false\n")
			cfg, err := LoadPath(path)
			if err == nil {
				t.Fatalf("LoadPath() = nil error for [tools.%s]; want rejection (tools=%#v)", id, cfg.Tools)
			}
		})
	}
}

func TestNonBlankToolOverrideIDStillLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "enabled = true\n[tools.vim]\nenabled = false\n")
	cfg, err := LoadPath(path)
	if err != nil {
		t.Fatalf("LoadPath() = %v, want nil", err)
	}
	if _, ok := cfg.Tools["vim"]; !ok {
		t.Fatal("a normal per-tool override was lost")
	}
}

// TestManagerReloadWaitsOutTornMidStringWrite is the deterministic form of
// #462. CI saw TestManagerReloadRandomWriterSchedules surface
//
//	toml: line 2 (last key "idle_clear_timeout"): unexpected EOF; expected '"'
//
// from Reload(). The randomized test only hits that window when two settle
// polls happen to straddle one inter-chunk pause, so it is flaky by
// construction; this drives the same state on purpose.
//
// The writer changes line 1 as well as appending line 2, so the torn file is
// NOT a prefix of the accepted content and the prefix-based provisional rule
// does not fire. Under the settled-read model Reload() must wait the torn
// write out and report no new information, never hand partial bytes to the
// decoder.
func TestManagerReloadWaitsOutTornMidStringWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "scan_interval = \"9s\"\nenabled = false\n")
	manager := NewManagerPath(path)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Truncated mid-string-value: exactly the shape CI reported.
	if _, err := f.WriteString("scan_interval = \"5s\"\nidle_clear_timeout = \""); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		// Long enough that consecutive settle polls agree on the torn bytes,
		// short enough that the write completes well inside the settle budget.
		// A slower machine only makes Reload observe the finished file, which
		// also passes: this test can fail only if partial bytes were decoded.
		time.Sleep(60 * time.Millisecond)
		_, err := f.WriteString("10m\"\nenabled = false\n")
		finished <- errors.Join(err, f.Close())
	}()

	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() during torn mid-string write = %v, want nil", err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := manager.Reload(); err != nil {
		t.Fatalf("Reload() after torn write completed = %v", err)
	}
	cfg, err := manager.Current()
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if cfg.ScanInterval != "5s" || cfg.IdleClearTimeout != "10m" || cfg.Enabled {
		t.Fatalf("Current() = %#v, want the completed write applied", cfg)
	}
}

// TestManagerReloadStillReportsGenuineSyntaxError is the other half of #462:
// treating undecodable bytes as provisional must not turn a config a user
// really did save broken into an infinite wait. It has to settle and surface.
func TestManagerReloadStillReportsGenuineSyntaxError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "scan_interval = \"9s\"\nenabled = false\n")
	manager := NewManagerPath(path)
	writeConfig(t, path, "scan_interval = \"5s\"\nidle_clear_timeout = \"")

	start := time.Now()
	err := manager.Reload()
	if err == nil {
		t.Fatal("Reload() = nil for a genuinely unparseable config; want the parse error")
	}
	if !strings.Contains(err.Error(), "toml") {
		t.Fatalf("Reload() = %v, want a TOML parse error", err)
	}
	if elapsed := time.Since(start); elapsed >= enabledLooseningHorizon {
		t.Fatalf("settling a broken config took %v; must stay inside the settle budget, not the %v horizon", elapsed, enabledLooseningHorizon)
	}
	// Last-good is retained: an unparseable edit must not re-enable presence.
	cfg, lastErr := manager.Current()
	if lastErr == nil {
		t.Fatal("Current() lost the load error")
	}
	if cfg.Enabled {
		t.Fatalf("broken config exposed enabled=true: %#v", cfg)
	}
}

// TestLoadPathStillReportsGenuineSyntaxError guards the standalone read path:
// the syntax probe must not push a broken config past the 500ms standalone
// bound and convert a parse error into ErrConfigBeingWritten.
func TestLoadPathStillReportsGenuineSyntaxError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "scan_interval = \"5s\"\nidle_clear_timeout = \"")

	_, err := LoadPath(path)
	if err == nil {
		t.Fatal("LoadPath() = nil for an unparseable config; want the parse error")
	}
	if errors.Is(err, ErrConfigBeingWritten) {
		t.Fatalf("LoadPath() = %v, want the TOML parse error, not a still-being-written verdict", err)
	}
	if !strings.Contains(err.Error(), "toml") {
		t.Fatalf("LoadPath() = %v, want a TOML parse error", err)
	}
}

// TestGeneratedConfigIsNotProvisional is the upgrade trap: a rule about config
// bytes must never classify what `termp config init` writes today as an
// in-flight write, or every existing user's reload would stall. Assert on the
// generated document, not on a hand-written sample.
func TestGeneratedConfigIsNotProvisional(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(Default(), path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !parsesAsTOML(data) {
		t.Fatalf("the freshly generated config does not parse as TOML:\n%s", data)
	}
	if provisionalConfigSnapshot(fileSnapshot{exists: true, data: data}, fileSnapshot{}) {
		t.Fatal("the freshly generated config is classified as an in-flight write")
	}
}

func TestValidateDurationField(t *testing.T) {
	// #475: the exported per-field duration validator the settings TUI calls
	// must apply exactly the rules Load/Save enforce, including each field's
	// zero-value policy.
	tests := []struct {
		field   string
		value   string
		wantErr bool
	}{
		{"scan_interval", "5s", false},
		{"scan_interval", "500ms", false},
		{"scan_interval", "5", true},          // no unit -- the reported bug
		{"scan_interval", "0", true},          // zero not allowed
		{"scan_interval", "fast", true},       // not a duration
		{"scan_interval", "2 minutes", true},  // bad unit
		{"scan_interval", "-1s", true},        // negative
		{"headliner_idle_timeout", "0", true}, // zero not allowed here either
		{"headliner_idle_timeout", "30s", false},
		{"idle_clear_timeout", "0", false}, // zero IS allowed for this field
		{"idle_clear_timeout", "0s", false},
		{"idle_clear_timeout", "5", true},
		{"unknown_field", "5s", true}, // unknown key rejected, not silently OK
	}
	for _, tt := range tests {
		err := ValidateDurationField(tt.field, tt.value)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateDurationField(%q, %q) err = %v, wantErr = %v", tt.field, tt.value, err, tt.wantErr)
		}
	}
}

func TestValidateDurationFieldMatchesLoadValidation(t *testing.T) {
	// The exported validator and the internal load-time validate() must agree
	// on the zero policy so a value accepted at the TUI cannot be rejected on
	// the next load (or vice versa). Drive validate() through a real config for
	// the one field whose policy differs (idle_clear_timeout allows zero).
	cfg := Default()
	cfg.IdleClearTimeout = "0"
	if err := validate(&cfg, false); err != nil {
		t.Fatalf("validate() rejected idle_clear_timeout = 0, which ValidateDurationField allows: %v", err)
	}
	if err := ValidateDurationField("idle_clear_timeout", "0"); err != nil {
		t.Fatalf("ValidateDurationField rejected idle_clear_timeout = 0: %v", err)
	}

	cfg = Default()
	cfg.ScanInterval = "0"
	if err := validate(&cfg, false); err == nil {
		t.Fatal("validate() accepted scan_interval = 0, which ValidateDurationField rejects")
	}
	if err := ValidateDurationField("scan_interval", "0"); err == nil {
		t.Fatal("ValidateDurationField accepted scan_interval = 0")
	}
}

// deeplyNestedInlineTableTOML builds the #497 repro: a syntactically valid
// TOML document containing a single key whose value is an inline table
// nested depth levels deep (`x = {a={a=...1...}}`). BurntSushi/toml v1.6.0
// decodes this shape in O(n^2); at depth ~15000 (~58KB) that takes ~18s with
// no deadline.
func deeplyNestedInlineTableTOML(depth int) string {
	var b strings.Builder
	b.WriteString("x = ")
	for i := 0; i < depth; i++ {
		b.WriteString("{a=")
	}
	b.WriteString("1")
	for i := 0; i < depth; i++ {
		b.WriteString("}")
	}
	b.WriteString("\n")
	return b.String()
}

// TestDeeplyNestedInlineTableRejectedFast is the load-bearing regression for
// #497: the issue's exact repro (~15000 levels of inline-table nesting, well
// under the 1 MiB size cap) must be rejected, and rejected fast, through the
// real LoadPath entry point. If the O(n) depth guard were removed, this test
// would hang for ~18s (or longer once toml.Decode's O(n^2) behavior is
// reached) instead of failing quickly, so a naive "remove the guard, does the
// suite still pass" mutation is not enough on its own — the explicit timing
// assertion is what turns a silent multi-second stall into a fast, loud
// failure.
func TestDeeplyNestedInlineTableRejectedFast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, deeplyNestedInlineTableTOML(15000))

	start := time.Now()
	_, err := LoadPathUnsettled(path)
	elapsed := time.Since(start)

	if elapsed > time.Second {
		t.Fatalf("LoadPathUnsettled took %s for a depth-15000 config; want well under 1s (the O(n) guard must reject before decoding)", elapsed)
	}
	if err == nil {
		t.Fatal("LoadPathUnsettled() = nil for a pathologically deep config; want a rejection")
	}
	if !errors.Is(err, errConfigNestingTooDeep) {
		t.Fatalf("LoadPathUnsettled() err = %v, want errConfigNestingTooDeep", err)
	}
}

// TestDottedKeyNestingRejectedCheaply is the #737 regression: dots nest tables
// just as brackets do, and the decoder's cost is quadratic in that depth too.
// The sizes keep an unguarded decode under about 1 GB and a second or so.
func TestDottedKeyNestingRejectedCheaply(t *testing.T) {
	dotted := "a" + strings.Repeat(".a", 3999)
	// Every key and bracket run here is within the limit; only the path is deep.
	mixed := "x = " + strings.Repeat("{b=1,a"+strings.Repeat(".a", 99)+"=", 40) + "0" + strings.Repeat("}", 40)
	for name, doc := range map[string]string{
		"dotted key":                dotted + " = 1\n",
		"dotted key with spaces":    strings.ReplaceAll(dotted, ".", " . ") + " = 1\n",
		"dotted key, quoted parts":  strings.ReplaceAll(dotted, "a", `"a"`) + " = 1\n",
		"dotted table header":       "[" + dotted + "]\n",
		"dotted array header":       "[[" + dotted + "]]\n",
		"dotted keys across tables": mixed + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, doc)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := LoadPathUnsettled(path)
			runtime.ReadMemStats(&after)

			if allocated := (after.TotalAlloc - before.TotalAlloc) >> 20; allocated > 20 {
				t.Errorf("loading a %d-byte config allocated %d MB, want at most 20 MB", len(doc), allocated)
			}
			if !errors.Is(err, errConfigNestingTooDeep) {
				t.Errorf("LoadPathUnsettled() err = %v, want errConfigNestingTooDeep", err)
			}
		})
	}
}

// TestDotsOutsideDeepKeysStillLoad proves the dot count is per path: a valid
// config may hold any number of dots in values, comments, strings and
// separate keys.
func TestDotsOutsideDeepKeysStillLoad(t *testing.T) {
	many := 3 * maxTOMLNestingDepth
	var keys strings.Builder
	for i := 0; i < many; i++ {
		fmt.Fprintf(&keys, "tools.t%d.enabled = false # a.b.c\n", i)
	}
	for name, doc := range map[string]string{
		"separate dotted keys":   keys.String(),
		"separate table headers": strings.ReplaceAll(strings.ReplaceAll(keys.String(), "tools.", "[tools."), ".enabled", "]\nenabled"),
		"float array":            "x = [" + strings.Repeat("1.5, ", many) + "]\n",
		"multi-line float array": "x = [\n" + strings.Repeat("1.5, # a.b\n", many) + "]\n",
		"inline table array":     "x = [" + strings.Repeat("{a.b = 1.5, c.d = 2.5}, ", many) + "]\n",
		"strings and comments":   "# " + strings.Repeat(".", many) + "\ndetails_format = \"" + strings.Repeat(".", 100) + "\"\n\"" + strings.Repeat("a.", many) + "\" = 1\n",
		"key at the limit":       "a" + strings.Repeat(".a", maxTOMLNestingDepth) + " = 1\n",
		"float at bracket limit": "x = " + strings.Repeat("[", maxTOMLNestingDepth) + "1.5" + strings.Repeat("]", maxTOMLNestingDepth) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, doc)
			if _, err := LoadPathUnsettled(path); err != nil {
				t.Fatalf("LoadPathUnsettled() = %v, want a successful load", err)
			}
		})
	}
}

// TestReasonablyNestedConfigsStillLoad proves the depth guard does not
// false-reject legitimate configs: a config nested 5-10 levels deep, plus a
// normal config using [section] headers, a string array, and an array of
// inline tables (the custom_tools shape) must all still load successfully.
func TestReasonablyNestedConfigsStillLoad(t *testing.T) {
	t.Run("moderate inline nesting", func(t *testing.T) {
		for _, depth := range []int{1, 5, 10} {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, deeplyNestedInlineTableTOML(depth))
			if _, err := LoadPathUnsettled(path); err != nil {
				t.Fatalf("depth %d: LoadPathUnsettled() = %v, want a successful load", depth, err)
			}
		}
	})

	t.Run("normal config with sections and arrays", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, `enabled = true
scan_interval = "5s"
fallback_messages = ["a", "b"]

[privacy]
show_directory = false

[[custom_tools]]
id = "mytool"
display_name = "My Tool"
match = { name = "mytool" }
image_key = "mytool"
`)
		cfg, err := LoadPathUnsettled(path)
		if err != nil {
			t.Fatalf("LoadPathUnsettled() = %v, want a successful load", err)
		}
		if len(cfg.FallbackMessages) != 2 || cfg.FallbackMessages[0] != "a" || cfg.FallbackMessages[1] != "b" {
			t.Fatalf("FallbackMessages = %v, want [a b]", cfg.FallbackMessages)
		}
		if len(cfg.CustomTools) != 1 {
			t.Fatalf("CustomTools = %v, want one entry", cfg.CustomTools)
		}
	})
}

// TestNestingDepthIgnoresStringsAndComments proves the O(n) depth scan does
// not count brackets that appear inside TOML string values or comments —
// only real structural nesting counts.
func TestNestingDepthIgnoresStringsAndComments(t *testing.T) {
	t.Run("brackets in a string value", func(t *testing.T) {
		if checkTOMLCost([]byte(`details_format = "using {tool}"`)) != nil {
			t.Fatal("a single brace pair inside a string value should not count toward nesting depth")
		}
		// A string value containing far more brace pairs than the depth
		// bound, all inside quotes, must not trip the guard.
		var b strings.Builder
		b.WriteString(`details_format = "`)
		for i := 0; i < maxTOMLNestingDepth+50; i++ {
			b.WriteString("{{{")
		}
		b.WriteString(`"` + "\n")
		if checkTOMLCost([]byte(b.String())) != nil {
			t.Fatal("brackets inside a string value must not count toward nesting depth, however many there are")
		}
	})

	t.Run("brackets in a comment", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("# ")
		for i := 0; i < maxTOMLNestingDepth+50; i++ {
			b.WriteString("{{{")
		}
		b.WriteString("\nenabled = true\n")
		if checkTOMLCost([]byte(b.String())) != nil {
			t.Fatal("brackets inside a comment must not count toward nesting depth")
		}
	})

	t.Run("real config with a comment containing braces still loads", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		writeConfig(t, path, "# a comment with {{{ lots of }}} braces [[[ in it\ndetails_format = \"using {tool}\"\nenabled = true\n")
		if _, err := LoadPathUnsettled(path); err != nil {
			t.Fatalf("LoadPathUnsettled() = %v, want a successful load", err)
		}
	})
}

// TestDirectoryAllowedRejectsEmptyPath is the #492 coverage for the
// `path == ""` guard in DirectoryAllowed (config.go, ~line 990). It is a
// real mutant-killer: removing `|| path == ""` from the guard makes this
// test fail, since an enabled, show-directory tool with no allowlist
// otherwise allows every path, including "".
func TestDirectoryAllowedRejectsEmptyPath(t *testing.T) {
	cfg := Default()
	cfg.Enabled = true
	cfg.Privacy.ShowDirectory = true
	resolved := cfg.Resolve(registry.Tool{ID: "any"})
	if !resolved.Enabled || !resolved.ShowDirectory {
		t.Fatalf("resolved tool not enabled/show-directory as set up: %+v", resolved)
	}
	if resolved.DirectoryAllowed("") {
		t.Fatal("DirectoryAllowed(\"\") = true, want false: an empty path must never be treated as an allowed directory")
	}
}

// TestProvisionalConfigSnapshotTreatsEmptyFileAsProvisional is the #492
// coverage for the empty-file branch in provisionalConfigSnapshot
// (config.go, ~line 608: `if len(candidate.data) == 0 { return true }`). It
// is a real mutant-killer: disabling that branch (e.g. forcing it to
// `false`) makes this test fail, since an empty candidate would then only be
// provisional through the unrelated prefix/parse rules below it, which do
// not fire for an empty accepted-nil comparison.
func TestProvisionalConfigSnapshotTreatsEmptyFileAsProvisional(t *testing.T) {
	candidate := fileSnapshot{exists: true, data: nil}
	accepted := fileSnapshot{}
	if !provisionalConfigSnapshot(candidate, accepted) {
		t.Fatal("provisionalConfigSnapshot(empty existing file, no prior accepted) = false, want true: an existing empty file must be treated as an in-flight write, not a settled state")
	}
}
