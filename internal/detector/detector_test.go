package detector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

type fakeLister struct {
	snapshots [][]Process
	index     int
}

type countingLister struct {
	calls atomic.Int32
}

func (l *countingLister) List() ([]Process, error) {
	l.calls.Add(1)
	return []Process{{Owned: true, Name: "bash"}}, nil
}

func (f *fakeLister) List() ([]Process, error) {
	if len(f.snapshots) == 0 {
		return nil, nil
	}
	idx := f.index
	if idx >= len(f.snapshots) {
		idx = len(f.snapshots) - 1
	}
	f.index++
	return f.snapshots[idx], nil
}

type processListResult struct {
	processes []Process
	err       error
}

type controlledLister struct {
	calls   chan struct{}
	results chan processListResult
}

func newControlledLister() *controlledLister {
	return &controlledLister{
		calls:   make(chan struct{}),
		results: make(chan processListResult),
	}
}

func TestEpisodeStatePathForOSBranches(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateHome := filepath.Join(root, "xdg-state")
	localAppData := filepath.Join(root, "AppData", "Local")
	resolver := func(goos string) episodePathResolver {
		return episodePathResolver{
			goos: goos,
			getenv: func(key string) string {
				if key == "XDG_STATE_HOME" {
					return stateHome
				}
				return ""
			},
			userHomeDir:  func() (string, error) { return home, nil },
			userCacheDir: func() (string, error) { return localAppData, nil },
			stat:         os.Stat,
			copyFile:     copyEpisodeFileBestEffort,
		}
	}

	tests := []struct {
		name string
		goos string
		want string
	}{
		{
			name: "windows uses local app data",
			goos: "windows",
			want: filepath.Join(localAppData, "termp", episodeStateFile),
		},
		{
			name: "linux honors xdg",
			goos: "linux",
			want: filepath.Join(stateHome, "termp", episodeStateFile),
		},
		{
			name: "darwin honors xdg",
			goos: "darwin",
			want: filepath.Join(stateHome, "termp", episodeStateFile),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := episodeStatePathFor(resolver(tt.goos)); got != tt.want {
				t.Fatalf("episodeStatePathFor(%q) = %q, want %q", tt.goos, got, tt.want)
			}
		})
	}
}

func TestEpisodeStatePathForUnixHomeFallbackUnchanged(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	resolver := episodePathResolver{
		goos:         "linux",
		getenv:       func(string) string { return "" },
		userHomeDir:  func() (string, error) { return home, nil },
		userCacheDir: func() (string, error) { return t.TempDir(), nil },
		stat:         os.Stat,
		copyFile:     copyEpisodeFileBestEffort,
	}

	got := episodeStatePathFor(resolver)
	want := filepath.Join(home, ".local", "state", "termp", episodeStateFile)
	if got != want {
		t.Fatalf("episodeStatePathFor(linux) = %q, want %q", got, want)
	}
}

func TestEpisodeStatePathWindowsMigration(t *testing.T) {
	makeResolver := func(root string, copyFile func(string, string) error) (episodePathResolver, string, string) {
		home := filepath.Join(root, "home")
		localAppData := filepath.Join(root, "AppData", "Local")
		native := filepath.Join(localAppData, "termp", episodeStateFile)
		legacy := filepath.Join(home, ".local", "state", "termp", episodeStateFile)
		return episodePathResolver{
			goos:         "windows",
			getenv:       func(string) string { return "" },
			userHomeDir:  func() (string, error) { return home, nil },
			userCacheDir: func() (string, error) { return localAppData, nil },
			stat:         os.Stat,
			copyFile:     copyFile,
		}, native, legacy
	}
	writeStore := func(t *testing.T, path, key string) {
		t.Helper()
		store := NewEpisodeStore()
		store.Episodes[key] = Episode{PresentSince: time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)}
		if err := SaveEpisodeStore(path, store); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("new path present ignores legacy", func(t *testing.T) {
		resolver, native, legacy := makeResolver(t.TempDir(), copyEpisodeFileBestEffort)
		writeStore(t, native, "native")
		writeStore(t, legacy, "legacy")

		path := episodeStatePathFor(resolver)
		store, err := LoadEpisodeStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native {
			t.Fatalf("path = %q, want %q", path, native)
		}
		if _, ok := store.Episodes["native"]; !ok {
			t.Fatalf("native episode missing: %#v", store.Episodes)
		}
		if _, ok := store.Episodes["legacy"]; ok {
			t.Fatalf("legacy episode was read despite native file: %#v", store.Episodes)
		}
	})

	t.Run("legacy only is read and copied", func(t *testing.T) {
		resolver, native, legacy := makeResolver(t.TempDir(), copyEpisodeFileBestEffort)
		writeStore(t, legacy, "legacy")

		path := episodeStatePathFor(resolver)
		store, err := LoadEpisodeStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native {
			t.Fatalf("path = %q, want %q", path, native)
		}
		if _, ok := store.Episodes["legacy"]; !ok {
			t.Fatalf("legacy episode missing after migration: %#v", store.Episodes)
		}
		if _, err := os.Stat(native); err != nil {
			t.Fatalf("migrated episode state missing: %v", err)
		}
		nativeData, err := os.ReadFile(native)
		if err != nil {
			t.Fatal(err)
		}
		legacyData, err := os.ReadFile(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if string(nativeData) != string(legacyData) {
			t.Fatalf("migrated episode state = %q, want full legacy contents %q", nativeData, legacyData)
		}
	})

	t.Run("neither present uses native empty store", func(t *testing.T) {
		resolver, native, _ := makeResolver(t.TempDir(), copyEpisodeFileBestEffort)

		path := episodeStatePathFor(resolver)
		store, err := LoadEpisodeStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != native || len(store.Episodes) != 0 {
			t.Fatalf("path = %q episodes = %#v, want native empty store", path, store.Episodes)
		}
	})

	t.Run("copy failure still reads legacy", func(t *testing.T) {
		resolver, native, legacy := makeResolver(t.TempDir(), func(string, string) error {
			return errors.New("copy failed")
		})
		writeStore(t, legacy, "legacy")

		path := episodeStatePathFor(resolver)
		store, err := LoadEpisodeStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if path != legacy {
			t.Fatalf("path = %q, want %q", path, legacy)
		}
		if _, ok := store.Episodes["legacy"]; !ok {
			t.Fatalf("legacy episode missing after failed migration: %#v", store.Episodes)
		}
		if _, err := os.Stat(native); !os.IsNotExist(err) {
			t.Fatalf("native episode state err = %v, want not exist", err)
		}
	})
}

// TestEpisodeStatePathWindowsStaysWithinRedirectedTree exercises, through
// the injectable episodePathResolver seam, the containment property
// cmd/termp's TestMain relies on for its Windows-branch guarantee (issue
// #616). episodeWindowsStatePathFor's native path is already anchored to
// userCacheDir (backed by %LocalAppData% via os.UserCacheDir, which
// TestMain redirects via LOCALAPPDATA), but its legacy-migration fallback
// also consults userHomeDir (backed by %USERPROFILE% via os.UserHomeDir)
// whenever a legacy presence.json already exists there and cannot be
// copied forward — the exact "a legacy file exists at the real
// %USERPROFILE% location" scenario issue #616 called out. This test cannot
// run the Windows branch on a non-Windows host directly — it drives
// episodeStatePathFor's windows path with resolver functions standing in
// for os.UserCacheDir/os.UserHomeDir instead. The first case proves the
// resolved path stays inside a scratch tree when both are redirected into
// it and no legacy file exists yet, matching what TestMain now does; the
// second proves the same containment assertion actually fails once
// userHomeDir is left pointing outside the tree at a real pre-existing
// legacy file whose migration fails — the pre-#616-fix TestMain state — so
// the first case is not a tautology.
func TestEpisodeStatePathWindowsStaysWithinRedirectedTree(t *testing.T) {
	tree := t.TempDir()
	outside := t.TempDir()
	withinTree := func(path string) bool {
		rel, err := filepath.Rel(tree, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	redirected := episodePathResolver{
		goos:         "windows",
		getenv:       func(string) string { return "" },
		userCacheDir: func() (string, error) { return filepath.Join(tree, "AppData", "Local"), nil },
		userHomeDir:  func() (string, error) { return filepath.Join(tree, "home"), nil },
		stat:         os.Stat,
		copyFile:     copyEpisodeFileBestEffort,
	}
	got := episodeStatePathFor(redirected)
	if !withinTree(got) {
		t.Fatalf("episodeStatePathFor with LOCALAPPDATA/USERPROFILE redirected into the tree = %q, want a path inside %q", got, tree)
	}

	legacyOutside := filepath.Join(outside, "home", ".local", "state", "termp", episodeStateFile)
	if err := os.MkdirAll(filepath.Dir(legacyOutside), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyOutside, []byte(`{"episodes":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unredirected := redirected
	unredirected.userHomeDir = func() (string, error) { return filepath.Join(outside, "home"), nil }
	unredirected.copyFile = func(string, string) error { return errors.New("simulated migration failure") }
	got = episodeStatePathFor(unredirected)
	if withinTree(got) {
		t.Fatalf("episodeStatePathFor with USERPROFILE left unredirected at a real legacy file unexpectedly stayed inside %q (got %q) — the containment assertion above would not have caught a missing TestMain redirect", tree, got)
	}
}

func (f *controlledLister) List() ([]Process, error) {
	f.calls <- struct{}{}
	result := <-f.results
	return append([]Process(nil), result.processes...), result.err
}

type fakePresenceLister struct {
	processes []Process
	enricher  ProcessEnricher
}

func (f *fakePresenceLister) List() ([]Process, error) {
	return append([]Process(nil), f.processes...), nil
}

func (f *fakePresenceLister) NewScanProcessEnricher() ProcessEnricher {
	return f.enricher
}

type fakeEnricher struct {
	processes map[int32]Process
	enriched  []int32
}

func newFakeEnricher(processes []Process) *fakeEnricher {
	enricher := &fakeEnricher{processes: make(map[int32]Process, len(processes))}
	for _, process := range processes {
		enricher.processes[process.Pid] = process
	}
	return enricher
}

func (f *fakeEnricher) Enrich(process Process) Process {
	f.enriched = append(f.enriched, process.Pid)
	if enriched, ok := f.processes[process.Pid]; ok {
		return enriched
	}
	return process
}

type channelLister struct {
	snapshots chan []Process
	last      []Process
}

func newChannelLister(snapshots ...[]Process) *channelLister {
	lister := &channelLister{snapshots: make(chan []Process, len(snapshots))}
	for _, snapshot := range snapshots {
		lister.snapshots <- append([]Process(nil), snapshot...)
	}
	close(lister.snapshots)
	return lister
}

func (f *channelLister) List() ([]Process, error) {
	snapshot, ok := <-f.snapshots
	if !ok {
		return append([]Process(nil), f.last...), nil
	}
	f.last = append([]Process(nil), snapshot...)
	return append([]Process(nil), snapshot...), nil
}

func testRegistry(t testing.TB) *registry.Registry {
	t.Helper()

	reg, err := registry.New(
		registry.Tool{
			ID:          "tie-low",
			DisplayName: "Tie Low",
			Match:       registry.MatchSpec{Name: "tie-low"},
			Priority:    1,
		},
		registry.Tool{
			ID:          "tie-high",
			DisplayName: "Tie High",
			Match:       registry.MatchSpec{Name: "tie-high"},
			Priority:    10,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

type fakeClock struct {
	now time.Time
}

type fakeTTYResolver struct {
	resolutions map[int32]TTYResolution
	errors      map[int32]error
}

func (f fakeTTYResolver) Resolve(pid int32) (TTYResolution, error) {
	return f.resolutions[pid], f.errors[pid]
}

type fakeTmuxSnapshot struct {
	detached map[string]bool
	known    map[string]bool
}

func (f fakeTmuxSnapshot) Detached(tty string) (bool, bool) {
	return f.detached[tty], f.known[tty]
}

type fakeAtimeSource struct {
	atimes map[string]time.Time
	errors map[string]error
}

func (f fakeAtimeSource) Atime(tty string) (time.Time, error) {
	return f.atimes[tty], f.errors[tty]
}

// fakeOwnerResolver defaults every pid to "owned by the current user" so
// tests that are exercising TTY/atime/tmux logic (not ownership) do not need
// to separately fake up UID plumbing. Tests that specifically exercise the
// ownership gate configure owned/errs explicitly.
type fakeOwnerResolver struct {
	owned map[int32]bool
	errs  map[int32]error
}

func (f fakeOwnerResolver) Owned(pid int32, createTime time.Time) (bool, error) {
	if err, ok := f.errs[pid]; ok {
		return false, err
	}
	if owned, ok := f.owned[pid]; ok {
		return owned, nil
	}
	return true, nil
}

func presenceEnricher(resolver TTYResolver, tmux TmuxPaneSnapshot, atime TTYAtimeSource) ProcessEnricher {
	return newPresenceProcessEnricher(nil, resolver, tmux, atime, fakeOwnerResolver{})
}

func (f *fakeClock) Now() time.Time {
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.now = f.now.Add(d)
}

func TestActiveDetectionPicksMostRecentlyStarted(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	detection := testActiveDetection(testRegistry(t), []Process{
		{Owned: true, Name: "claude", CreateTime: base, Cwd: "/old"},
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/new"},
	})

	if detection.None {
		t.Fatal("expected active detection")
	}
	if detection.Tool.ID != "codex-cli" {
		t.Fatalf("tool ID = %q, want codex-cli", detection.Tool.ID)
	}
	if detection.Cwd != "/new" {
		t.Fatalf("cwd = %q, want /new", detection.Cwd)
	}
}

func TestActiveDetectionWithPresenceUsesScanEnricherEligibility(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	lister := &fakePresenceLister{
		processes: []Process{
			{Owned: true, Pid: 1, Name: "claude", CreateTime: now.Add(-4 * time.Minute)},
			{Owned: true, Pid: 2, Name: "codex", CreateTime: now.Add(-3 * time.Minute)},
			{Owned: true, Pid: 3, Name: "tie-high", CreateTime: now.Add(-2 * time.Minute)},
			{Owned: true, Pid: 4, Name: "tie-low", CreateTime: now.Add(-time.Minute)},
		},
		enricher: newFakeEnricher([]Process{
			{Owned: true, Pid: 1, Name: "claude", CreateTime: now.Add(-4 * time.Minute), TTY: TTYInfo{State: TTYResolved, Path: "/dev/ttys001", Atime: now.Add(-21 * time.Minute), AtimeKnown: true}},
			{Owned: true, Pid: 2, Name: "codex", CreateTime: now.Add(-3 * time.Minute), TTY: TTYInfo{State: TTYResolved, Path: "/dev/ttys002", Atime: now, AtimeKnown: true, DetachedTmux: true}},
			{Owned: true, Pid: 3, Name: "tie-high", CreateTime: now.Add(-2 * time.Minute), TTY: TTYInfo{State: TTYUnknown}},
			{Owned: true, Pid: 4, Name: "tie-low", CreateTime: now.Add(-time.Minute), TTY: TTYInfo{State: TTYResolved, Path: "/dev/ttys004", Atime: now, AtimeKnown: true}},
		}),
	}

	detection, err := ActiveDetectionWithPresence(testRegistry(t), lister, Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true})
	if err != nil {
		t.Fatal(err)
	}
	if detection.None || detection.Tool.ID != "tie-high" {
		t.Fatalf("detection = %#v, want unknown-tty tie-high featured", detection)
	}
	if len(detection.Others) != 1 || detection.Others[0].ID != "tie-low" {
		t.Fatalf("others = %#v, want only fresh tie-low", detection.Others)
	}
}

func TestActiveDetectionWithPresenceLoadsEpisodesReadOnly(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Now().Truncate(time.Second)
	created := now.Add(-time.Hour)
	anchor := now.Add(-30 * time.Minute)
	tty := "/dev/ttys007"
	store := NewEpisodeStore()
	store.Episodes[EpisodeKey("tie-high", 7, created)] = Episode{
		PresentSince: anchor,
		TTY:          tty,
		LastAtime:    now.Add(-time.Minute),
	}
	statePath := EpisodeStatePath()
	if err := SaveEpisodeStore(statePath, store); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	lister := &fakePresenceLister{
		processes: []Process{{Owned: true, Pid: 7, Name: "tie-high", CreateTime: created}},
		enricher: newFakeEnricher([]Process{{Owned: true,
			Pid:        7,
			Name:       "tie-high",
			CreateTime: created,
			TTY:        TTYInfo{State: TTYResolved, Path: tty, Atime: now, AtimeKnown: true},
		}}),
	}
	detection, err := ActiveDetectionWithPresence(testRegistry(t), lister, Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true})
	if err != nil {
		t.Fatal(err)
	}
	if !detection.StartedAt.Equal(anchor) {
		t.Fatalf("started at = %s, want loaded anchor %s", detection.StartedAt, anchor)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("one-shot detection mutated the episode store")
	}
}

func TestSelectorPinOverridesHeadliner(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		Pin:               "claude-code",
		ActivitySwitching: true,
	}, clock)

	detection := selector.Select([]Process{
		{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude", CPUTime: 1, CPUTimeKnown: true},
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/codex", CPUTime: 100, CPUTimeKnown: true},
	})

	if detection.Tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want pinned claude-code", detection.Tool.ID)
	}
	if detection.Cwd != "/claude" {
		t.Fatalf("cwd = %q, want pinned cwd", detection.Cwd)
	}
}

// TestSelectorExcludesForeignOwnedProcess is the #450 reproduction: a
// process belonging to another local user must not become featured and must
// not leak into Others either, even when it has a much stronger CPU/recency
// signal than the caller's own process. Before the ownership gate landed in
// SelectWithEnricher this test failed with tool ID "codex-cli" and codex-cli
// present in Others.
func TestSelectorExcludesForeignOwnedProcess(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)

	detection := selector.Select([]Process{
		{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude", CPUTime: 1, CPUTimeKnown: true},
		// codex belongs to another local user: far more CPU activity and a
		// newer process, which would otherwise win featured selection.
		{Owned: false, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/codex", CPUTime: 100, CPUTimeKnown: true},
	})

	if detection.None || detection.Tool.ID != "claude-code" {
		t.Fatalf("tool ID = %#v, want claude-code featured (foreign-owned codex must never be selected)", detection)
	}
	for _, other := range detection.Others {
		if other.ID == "codex-cli" {
			t.Fatalf("others = %#v, foreign-owned codex must not appear in the collection either", detection.Others)
		}
	}
}

// TestSelectorStillSelectsCurrentUserProcess proves the ownership gate does
// not regress normal, single-user detection: a process affirmatively proven
// to belong to the current effective user is still detected and featured.
func TestSelectorStillSelectsCurrentUserProcess(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)

	detection := selector.Select([]Process{
		{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude"},
	})

	if detection.None || detection.Tool.ID != "claude-code" {
		t.Fatalf("detection = %#v, want claude-code featured for a process owned by the current user", detection)
	}
}

// TestSelectorExcludesProcessWhenOwnerLookupFails drives the indeterminate
// case through the real enrichment path (tty.go's presenceProcessEnricher),
// not just a hand-set Process.Owned literal: a TTY-resolvable process whose
// ownership lookup errors (permission denied, process exited mid-scan) must
// still fail closed and be excluded, exactly like a confirmed-foreign one.
//
// It also asserts the #566 short-circuit: once ownership is known to be
// false, enrich() must not go on to resolve TTY for a process the selector's
// ownership gate is going to discard anyway. Ownership itself must still be
// resolved unconditionally (never skipped, never reordered after TTY) --
// that invariant is the process.Owned assertion below, not the TTY state.
func TestSelectorExcludesProcessWhenOwnerLookupFails(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)

	resolver := fakeTTYResolver{resolutions: map[int32]TTYResolution{7: {Path: "/dev/ttys007"}}}
	atime := fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys007": base}}
	owner := fakeOwnerResolver{errs: map[int32]error{7: errors.New("permission denied reading /proc/7/status")}}
	enricher := newPresenceProcessEnricher(nil, resolver, fakeTmuxSnapshot{}, atime, owner)

	process := enricher.Enrich(Process{Pid: 7, Name: "claude", CreateTime: base})
	if process.Owned {
		t.Fatalf("enriched process.Owned = true, want false after a failed ownership lookup")
	}
	if process.TTY.State != TTYUnknown {
		t.Fatalf("TTY state = %v, want unknown: TTY resolution must be skipped once ownership fails (#566)", process.TTY.State)
	}

	detection := selector.Select([]Process{process})
	if !detection.None {
		t.Fatalf("detection = %#v, want none: indeterminate ownership must fail closed", detection)
	}
}

func TestSelectorStickyKeepsPreviousHeadliner(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)

	first := selector.Select([]Process{
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), CPUTime: 1, CPUTimeKnown: true},
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 1, CPUTimeKnown: true},
	})
	if first.Tool.ID != "codex-cli" {
		t.Fatalf("first tool = %q, want codex-cli", first.Tool.ID)
	}

	clock.Advance(time.Second)
	next := selector.Select([]Process{
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), CPUTime: 1, CPUTimeKnown: true},
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 1.5, CPUTimeKnown: true},
	})
	if next.Tool.ID != "codex-cli" {
		t.Fatalf("sticky tool = %q, want codex-cli", next.Tool.ID)
	}
}

func TestSelectorSwitchesAfterIdleTimeoutToActiveChallenger(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		HeadlinerIdleTimeout: 30 * time.Second,
		ActivitySwitching:    true,
	}, clock)

	first := selector.Select([]Process{
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), CPUTime: 10, CPUTimeKnown: true},
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 1, CPUTimeKnown: true},
	})
	if first.Tool.ID != "codex-cli" {
		t.Fatalf("first tool = %q, want codex-cli", first.Tool.ID)
	}

	clock.Advance(time.Second)
	sticky := selector.Select([]Process{
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), CPUTime: 10, CPUTimeKnown: true},
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 2, CPUTimeKnown: true},
	})
	if sticky.Tool.ID != "codex-cli" {
		t.Fatalf("tool before timeout = %q, want codex-cli", sticky.Tool.ID)
	}

	clock.Advance(31 * time.Second)
	switched := selector.Select([]Process{
		{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), CPUTime: 10, CPUTimeKnown: true},
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 4, CPUTimeKnown: true},
	})
	if switched.Tool.ID != "claude-code" {
		t.Fatalf("tool after timeout = %q, want claude-code", switched.Tool.ID)
	}
}

func TestSelectorUnavailableCPUDoesNotFabricateChallengerActivity(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		HeadlinerIdleTimeout: 30 * time.Second,
		ActivitySwitching:    true,
	}, clock)
	claude := Process{Owned: true, Pid: 1, Name: "claude", CreateTime: base, CPUTime: 100, CPUTimeKnown: true}
	codex := Process{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(-time.Minute), CPUTime: 100, CPUTimeKnown: true}

	if detection := selector.Select([]Process{claude}); detection.Tool.ID != "claude-code" {
		t.Fatalf("initial tool = %q, want claude-code", detection.Tool.ID)
	}
	clock.Advance(time.Second)
	claude.CPUTime++
	if detection := selector.Select([]Process{claude, codex}); detection.Tool.ID != "claude-code" {
		t.Fatalf("tool after codex baseline = %q, want claude-code", detection.Tool.ID)
	}

	clock.Advance(time.Second)
	codex.CPUTime = 0
	codex.CPUTimeKnown = false
	if detection := selector.Select([]Process{claude, codex}); detection.Tool.ID != "claude-code" {
		t.Fatalf("tool during unavailable sample = %q, want claude-code", detection.Tool.ID)
	}

	clock.Advance(31 * time.Second)
	codex.CPUTime = 100
	codex.CPUTimeKnown = true
	if detection := selector.Select([]Process{claude, codex}); detection.Tool.ID != "claude-code" {
		t.Fatalf("tool after unchanged CPU sample recovered = %q, want claude-code", detection.Tool.ID)
	}
}

func TestSelectorUnavailableCPUSiblingKeepsAvailableActivity(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	reg := testRegistry(t)
	selector := NewSelector(reg, Config{
		Pin:                  "claude-code",
		HeadlinerIdleTimeout: 30 * time.Second,
		ActivitySwitching:    true,
	}, clock)
	claude := Process{Owned: true, Pid: 1, Name: "claude", CreateTime: base, CPUTime: 100, CPUTimeKnown: true}
	activeCodex := Process{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(-time.Minute), CPUTime: 100, CPUTimeKnown: true}
	unavailableCodex := Process{Owned: true, Pid: 3, Name: "codex", CreateTime: base.Add(-2 * time.Minute), CPUTime: 100, CPUTimeKnown: true}
	processes := []Process{claude, activeCodex, unavailableCodex}

	if detection := selector.Select(processes); detection.Tool.ID != "claude-code" {
		t.Fatalf("initial tool = %q, want claude-code", detection.Tool.ID)
	}
	selector.Reconfigure(reg, Config{HeadlinerIdleTimeout: 30 * time.Second, ActivitySwitching: true})
	clock.Advance(time.Second)
	if detection := selector.Select(processes); detection.Tool.ID != "claude-code" {
		t.Fatalf("tool before timeout = %q, want claude-code", detection.Tool.ID)
	}

	clock.Advance(31 * time.Second)
	activeCodex.CPUTime += 50
	unavailableCodex.CPUTimeKnown = false
	if detection := selector.Select([]Process{claude, activeCodex, unavailableCodex}); detection.Tool.ID != "codex-cli" {
		t.Fatalf("tool with active codex and unavailable sibling = %q, want codex-cli", detection.Tool.ID)
	}
}

func TestSelectorCPUAggregateRebaselinesAfterProcessIdentityChanges(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oldCodex := Process{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(-time.Hour), CPUTime: 100, CPUTimeKnown: true}
	tests := []struct {
		name    string
		initial []Process
		next    []Process
	}{
		{
			name:    "new process",
			initial: []Process{oldCodex},
			next: []Process{
				oldCodex,
				{Owned: true, Pid: 3, Name: "codex", CreateTime: base.Add(-time.Minute), CPUTime: 1000, CPUTimeKnown: true},
			},
		},
		{
			name: "exited process",
			initial: []Process{
				oldCodex,
				{Owned: true, Pid: 3, Name: "codex", CreateTime: base.Add(-time.Minute), CPUTime: 1000, CPUTimeKnown: true},
			},
			next: []Process{oldCodex},
		},
		{
			name:    "reused PID",
			initial: []Process{oldCodex},
			next: []Process{
				{Owned: true, Pid: oldCodex.Pid, Name: "codex", CreateTime: base.Add(-time.Minute), CPUTime: 1000, CPUTimeKnown: true},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clock := &fakeClock{now: base}
			reg := testRegistry(t)
			selector := NewSelector(reg, Config{
				Pin:                  "claude-code",
				HeadlinerIdleTimeout: 30 * time.Second,
				ActivitySwitching:    true,
			}, clock)
			claude := Process{Owned: true, Pid: 1, Name: "claude", CreateTime: base, CPUTime: 100, CPUTimeKnown: true}
			initial := append([]Process{claude}, test.initial...)
			if detection := selector.Select(initial); detection.Tool.ID != "claude-code" {
				t.Fatalf("initial tool = %q, want claude-code", detection.Tool.ID)
			}

			selector.Reconfigure(reg, Config{HeadlinerIdleTimeout: 30 * time.Second, ActivitySwitching: true})
			clock.Advance(time.Second)
			selector.Select(initial)
			clock.Advance(31 * time.Second)
			next := append([]Process{claude}, test.next...)
			if detection := selector.Select(next); detection.Tool.ID != "claude-code" {
				t.Fatalf("tool after identity change = %q, want claude-code", detection.Tool.ID)
			}
		})
	}
}

func TestSelectorStaleAtimeExcludedFromCandidatesAndOthers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("presence detection unimplemented on Windows — see #183")
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:  20 * time.Minute,
		ActivitySwitching: true,
	}, clock)
	enricher := presenceEnricher(
		fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/ttys001"}, 2: {Path: "/dev/ttys002"}}},
		fakeTmuxSnapshot{},
		fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys001": base.Add(-21 * time.Minute), "/dev/ttys002": base}},
	)
	detection := selector.SelectWithEnricher([]Process{
		{Owned: true, Pid: 1, Name: "claude", CreateTime: base.Add(-time.Hour)},
		{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(-time.Minute)},
	}, enricher)
	if detection.None || detection.Tool.ID != "codex-cli" || len(detection.Others) != 0 {
		t.Fatalf("detection = %#v, want only fresh codex", detection)
	}
	if staleOnly := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base.Add(-time.Hour)}}, enricher); !staleOnly.None {
		t.Fatalf("stale-only detection = %#v, want none", staleOnly)
	}
}

func TestSelectorIdleClearDisabledNeverClears(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:  0,
		ActivitySwitching: true,
	}, clock)

	processes := []Process{{Owned: true, Name: "claude", CreateTime: base, CPUTime: 0}}
	first := selector.Select(processes)
	if first.None {
		t.Fatal("expected detection while idle clear is disabled")
	}

	clock.Advance(24 * time.Hour)
	stillActive := selector.Select(processes)
	if stillActive.None {
		t.Fatal("idle_clear_timeout=0 should never clear a running known tool")
	}
}

func TestSelectorCPUIdleCorroborationDisabledPreservesAtimeBehavior(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:       20 * time.Minute,
		CorroborateIdleWithCPU: false,
		ActivitySwitching:      true,
	}, clock)
	process := Process{Owned: true,
		Pid:          1,
		Name:         "claude",
		CreateTime:   base.Add(-time.Hour),
		CPUTime:      10,
		CPUTimeKnown: true,
		TTY:          TTYInfo{State: TTYResolved, Atime: base, AtimeKnown: true},
	}

	if detection := selector.Select([]Process{process}); detection.None {
		t.Fatal("new process with fresh atime should be eligible")
	}
	clock.Advance(time.Hour)
	process.TTY.Atime = clock.Now()
	if detection := selector.Select([]Process{process}); detection.None {
		t.Fatal("flat CPU must not affect eligibility when corroboration is disabled")
	}
}

func TestSelectorCPUIdleCorroborationExcludesFlatProcessAfterTimeout(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:       20 * time.Minute,
		CorroborateIdleWithCPU: true,
		ActivitySwitching:      true,
	}, clock)
	process := Process{Owned: true,
		Pid:          1,
		Name:         "claude",
		CreateTime:   base.Add(-time.Hour),
		CPUTime:      10,
		CPUTimeKnown: true,
		TTY:          TTYInfo{State: TTYResolved, Atime: base, AtimeKnown: true},
	}

	if detection := selector.Select([]Process{process}); detection.None {
		t.Fatal("new process must not be judged idle immediately")
	}
	clock.Advance(20 * time.Minute)
	process.TTY.Atime = clock.Now()
	if detection := selector.Select([]Process{process}); !detection.None {
		t.Fatalf("flat process detection = %#v, want none after timeout", detection)
	}
}

func TestSelectorCPUIdleCorroborationKeepsMovingProcessEligible(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:       20 * time.Minute,
		CorroborateIdleWithCPU: true,
		ActivitySwitching:      true,
	}, clock)
	process := Process{Owned: true,
		Pid:          1,
		Name:         "claude",
		CreateTime:   base.Add(-time.Hour),
		CPUTimeKnown: true,
		TTY:          TTYInfo{State: TTYResolved, Atime: base, AtimeKnown: true},
	}

	for scan := 0; scan < 4; scan++ {
		process.CPUTime += 0.1
		process.TTY.Atime = clock.Now()
		if detection := selector.Select([]Process{process}); detection.None {
			t.Fatalf("scan %d: CPU-moving process should remain eligible", scan)
		}
		clock.Advance(10 * time.Minute)
	}
}

func TestSelectorUnknownAtimeFallsBackToCPUActivity(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const episodeKey = "claude-code:1:episode"
	process := Process{Owned: true,
		TTY: TTYInfo{State: TTYResolved},
	}
	tests := []struct {
		name        string
		observation *processCPUObservation
		want        bool
	}{
		{
			name:        "recent CPU remains eligible",
			observation: &processCPUObservation{lastChanged: base.Add(-time.Minute), available: true},
			want:        true,
		},
		{
			name:        "long-idle CPU becomes ineligible",
			observation: &processCPUObservation{lastChanged: base.Add(-21 * time.Minute), available: true},
			want:        false,
		},
		{
			name: "missing CPU data fails open",
			want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selector := NewSelector(testRegistry(t), Config{
				IdleClearTimeout: 20 * time.Minute,
			}, &fakeClock{now: base})
			if test.observation != nil {
				selector.processCPU[episodeKey] = *test.observation
			}
			if got := selector.presenceEligible(process, episodeKey, base); got != test.want {
				t.Fatalf("presenceEligible() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestSelectorUnknownAtimeUnavailableCPURemainsEligible(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout: 20 * time.Minute,
	}, clock)
	process := Process{Owned: true,
		Pid:        1,
		Name:       "claude",
		CreateTime: base.Add(-time.Hour),
		TTY:        TTYInfo{State: TTYResolved},
	}

	for scan := 0; scan < 4; scan++ {
		if detection := selector.Select([]Process{process}); detection.None {
			t.Fatalf("scan %d: unavailable CPU data should fail open", scan)
		}
		clock.Advance(time.Hour)
	}
}

func TestSelectorFreshAndFutureAtimeArePresent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("presence detection unimplemented on Windows — see #183")
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		IdleClearTimeout:  20 * time.Minute,
		ActivitySwitching: true,
	}, clock)
	for name, atime := range map[string]time.Time{"fresh": base.Add(-time.Minute), "future": base.Add(time.Hour)} {
		t.Run(name, func(t *testing.T) {
			enricher := presenceEnricher(fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/ttys001"}}}, fakeTmuxSnapshot{}, fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys001": atime}})
			if detection := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base.Add(-time.Hour)}}, enricher); detection.None {
				t.Fatalf("%s atime should remain present", name)
			}
		})
	}
}

func TestSelectorDetachedTmuxExcludedImmediately(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base})
	enricher := presenceEnricher(fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/ttys001"}}}, fakeTmuxSnapshot{detached: map[string]bool{"/dev/ttys001": true}, known: map[string]bool{"/dev/ttys001": true}}, fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys001": base}})
	if detection := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base}}, enricher); !detection.None {
		t.Fatalf("detached tmux detection = %#v, want none", detection)
	}
}

func TestSelectorTmuxUnknownFallsThroughToAtime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("presence detection unimplemented on Windows — see #183")
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, name := range []string{"query error", "missing tmux", "unmatched tty"} {
		t.Run(name, func(t *testing.T) {
			selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base})
			enricher := presenceEnricher(fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/ttys001"}}}, fakeTmuxSnapshot{}, fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys001": base}})
			if detection := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base}}, enricher); detection.None {
				t.Fatal("unknown tmux state must fall through to fresh atime")
			}
		})
	}
}

func TestSelectorTTYResolutionFailureKeepsAndDefinitiveNoTTYExcludes(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base})
	resolver := fakeTTYResolver{
		resolutions: map[int32]TTYResolution{2: {NoTTY: true}},
		errors:      map[int32]error{1: errors.New("sysctl denied")},
	}
	enricher := presenceEnricher(resolver, fakeTmuxSnapshot{}, fakeAtimeSource{})
	kept := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base}}, enricher)
	if kept.None {
		t.Fatal("tty resolution failure must fail open")
	}
	excluded := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 2, Name: "claude", CreateTime: base}}, enricher)
	if !excluded.None {
		t.Fatalf("definitive no-tty detection = %#v, want none", excluded)
	}
}

func TestSelectorAtimeStatFailureKeeps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("presence detection unimplemented on Windows — see #183")
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base})
	enricher := presenceEnricher(
		fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/ttys001"}}},
		fakeTmuxSnapshot{},
		fakeAtimeSource{errors: map[string]error{"/dev/ttys001": errors.New("stat denied")}},
	)
	if detection := selector.SelectWithEnricher([]Process{{Owned: true, Pid: 1, Name: "claude", CreateTime: base}}, enricher); detection.None {
		t.Fatal("atime stat failure must fail open")
	}
}

func TestTmuxPaneSnapshotRequiresEveryOwningSessionDetached(t *testing.T) {
	panes, err := parseTmuxPanes("0 /dev/ttys001\n1 /dev/ttys001\n0 /dev/ttys002\n")
	if err != nil {
		t.Fatal(err)
	}
	if detached, matched := panes.Detached("/dev/ttys001"); !matched || detached {
		t.Fatal("a pane linked into an attached session must be kept")
	}
	if detached, matched := panes.Detached("/dev/ttys002"); !matched || !detached {
		t.Fatal("a pane owned only by detached sessions must be excluded")
	}
	for _, output := range []string{"malformed", "0", "0 \n", " /dev/ttys001", "-1 /dev/ttys001", "/dev/ttys001 0"} {
		if _, err := parseTmuxPanes(output); err == nil {
			t.Fatalf("malformed tmux output %q must produce an unknown snapshot", output)
		}
	}
}

func TestTmuxPanePathMayHoldTheSeparator(t *testing.T) {
	path := "/dev/a b\tc\u00e9 "
	panes, err := parseTmuxPanes("0 " + path + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if detached, matched := panes.Detached(path); !matched || !detached {
		t.Fatalf("Detached(%q) = (%t, %t), want (true, true)", path, detached, matched)
	}
}

func TestSelectorPresenceEpisodeAnchorsAndPIDReuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("presence detection unimplemented on Windows — see #183")
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, clock)
	resolver := fakeTTYResolver{resolutions: map[int32]TTYResolution{7: {Path: "/dev/ttys007"}}}
	atimes := fakeAtimeSource{atimes: map[string]time.Time{"/dev/ttys007": base}}
	enricher := presenceEnricher(resolver, fakeTmuxSnapshot{}, atimes)
	process := Process{Owned: true, Pid: 7, Name: "claude", CreateTime: base.Add(-time.Hour)}

	first := selector.SelectWithEnricher([]Process{process}, enricher)
	if !first.StartedAt.Equal(base) {
		t.Fatalf("first anchor = %s, want %s", first.StartedAt, base)
	}
	clock.Advance(5 * time.Minute)
	continuous := selector.SelectWithEnricher([]Process{process}, enricher)
	if !continuous.StartedAt.Equal(base) {
		t.Fatalf("continuous anchor = %s, want %s", continuous.StartedAt, base)
	}

	selector.Select(nil)
	clock.Advance(time.Minute)
	afterAbsence := selector.SelectWithEnricher([]Process{process}, enricher)
	if !afterAbsence.StartedAt.Equal(clock.Now()) {
		t.Fatalf("post-absence anchor = %s, want %s", afterAbsence.StartedAt, clock.Now())
	}

	clock.Advance(time.Minute)
	reused := process
	reused.CreateTime = process.CreateTime.Add(30 * time.Minute)
	pidReuse := selector.SelectWithEnricher([]Process{reused}, enricher)
	if !pidReuse.StartedAt.Equal(clock.Now()) {
		t.Fatalf("PID-reuse anchor = %s, want %s", pidReuse.StartedAt, clock.Now())
	}
}

func TestEpisodePersistenceRoundTripAndCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "presence.json")
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	store := NewEpisodeStore()
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	tty := TTYInfo{State: TTYResolved, Path: "/dev/ttys007", Atime: base, AtimeKnown: true}
	anchor, _ := store.Observe(key, tty, base)
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEpisodeStore(path)
	if err != nil {
		t.Fatal(err)
	}
	resumed, _ := loaded.Observe(key, tty, base.Add(time.Minute))
	if !resumed.Equal(anchor) {
		t.Fatalf("round-trip anchor = %s, want %s", resumed, anchor)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A corrupt file must report a non-nil error, not the same nil error as a
	// missing one: a caller (e.g. the detector's run loop) uses that
	// distinction to refuse to save the returned empty store back over the
	// real file (#567). The returned store is still safe to keep using
	// in-memory for the rest of this scan, which the assertions below cover.
	corrupt, err := LoadEpisodeStore(path)
	if err == nil {
		t.Fatal("LoadEpisodeStore() of a corrupt file returned a nil error, want an error distinguishing corrupt from absent (#567)")
	}
	if got, _ := corrupt.Observe(key, tty, base.Add(2*time.Minute)); !got.Equal(base.Add(2 * time.Minute)) {
		t.Fatalf("corrupt state anchor = %s, want a safe new episode", got)
	}
	selector := newSelectorWithEpisodes(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base.Add(2 * time.Minute)}, corrupt, nil)
	if detection := selector.Select([]Process{{Owned: true, Pid: 7, Name: "claude", CreateTime: base.Add(-time.Hour)}}); detection.None {
		t.Fatal("corrupt state must not exclude an otherwise uncertain process")
	}
}

func TestSaveEpisodeStoreScavengesOnlyStaleTemps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "presence.json")
	stale := path + ".tmp-stale"
	fresh := path + ".tmp-fresh"
	other := filepath.Join(dir, "other.json.tmp-stale")
	for _, temp := range []string{stale, fresh, other} {
		if err := os.WriteFile(temp, []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	if err := os.Chtimes(stale, now.Add(-episodeTempMaxAge-time.Minute), now.Add(-episodeTempMaxAge-time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := SaveEpisodeStore(path, NewEpisodeStore()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temp still exists: %v", err)
	}
	for _, temp := range []string{fresh, other} {
		if _, err := os.Stat(temp); err != nil {
			t.Fatalf("protected temp %q: %v", temp, err)
		}
	}
}

func TestSaveEpisodeStoreCleanupFailureDoesNotPreventWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "presence.json")
	stale := path + ".tmp-stale"
	if err := os.WriteFile(stale, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-episodeTempMaxAge - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	if err := saveEpisodeStore(path, NewEpisodeStore(), func(string) error {
		return errors.New("injected cleanup failure")
	}); err != nil {
		t.Fatalf("write failed after cleanup error: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("presence state was not written: %v", err)
	}
}

func TestSaveEpisodeStoreLeavesNoTempResidue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "presence.json")
	if err := SaveEpisodeStore(path, NewEpisodeStore()); err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(path + ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temp residue: %v", matches)
	}
}

func TestEpisodeAtimeUpdatesArePersistedAtMostOncePerMinute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presence.json")
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	store := NewEpisodeStore()
	tty := TTYInfo{State: TTYResolved, Path: "/dev/ttys007", Atime: base, AtimeKnown: true}

	if _, changed := store.Observe(key, tty, base); !changed {
		t.Fatal("new episode was not dirty")
	}
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}

	tty.Atime = base.Add(30 * time.Second)
	if _, changed := store.Observe(key, tty, tty.Atime); changed {
		t.Fatal("sub-minute atime advance should be throttled")
	}
	tty.Atime = base.Add(time.Minute)
	if _, changed := store.Observe(key, tty, tty.Atime); !changed {
		t.Fatal("minute atime advance was not marked dirty")
	}
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadEpisodeStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Episodes[key].LastAtime; !got.Equal(tty.Atime) {
		t.Fatalf("saved LastAtime = %s, want %s", got, tty.Atime)
	}
	crashRecoveryAtime := tty.Atime.Add(20 * time.Minute)
	crashTTY := tty
	crashTTY.Atime = crashRecoveryAtime
	anchor, _ := loaded.Observe(key, crashTTY, crashRecoveryAtime)
	if !anchor.Equal(base) {
		t.Fatalf("crash recovery anchor = %s, want %s", anchor, base)
	}
}

func TestEpisodeTTYChangeIsImmediatelyDirty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presence.json")
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	store := NewEpisodeStore()
	tty := TTYInfo{State: TTYResolved, Path: "/dev/ttys007", Atime: base, AtimeKnown: true}
	store.Observe(key, tty, base)
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}

	tty.Path = "/dev/ttys008"
	if _, changed := store.Observe(key, tty, base); !changed {
		t.Fatal("TTY identity change was not marked dirty")
	}
}

// TestEpisodeRestartWithSameKeyResumesDespiteAtimeGap covers the owner
// decision (2026-09-09, docs/context/detector.md): resumption is keyed on
// process identity (tool, pid, and process create time — see EpisodeKey),
// not on TTY atime freshness. Before this decision, an atime gap wider than
// the timeout discarded the anchor even when the key (and therefore the
// underlying OS process) was unchanged; this test used to assert that
// discarding as correct (as TestEpisodeRestartAfterAtimeGapStartsNewAnchor)
// and is now inverted to assert the resumption the owner chose instead.
func TestEpisodeRestartWithSameKeyResumesDespiteAtimeGap(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	store := NewEpisodeStore()
	oldTTY := TTYInfo{State: TTYResolved, Path: "/dev/ttys007", Atime: base, AtimeKnown: true}
	store.Observe(key, oldTTY, base)
	path := filepath.Join(t.TempDir(), "presence.json")
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}
	loaded, _ := LoadEpisodeStore(path)
	now := base.Add(time.Hour)
	newTTY := oldTTY
	newTTY.Atime = base.Add(21 * time.Minute)
	anchor, _ := loaded.Observe(key, newTTY, now)
	if !anchor.Equal(base) {
		t.Fatalf("anchor after atime gap with unchanged key = %s, want resumed %s", anchor, base)
	}
}

// TestEpisodeResumesOnIdentityWithoutKnownAtime is the core Fix 2 regression:
// on a stock Linux relatime/noatime mount, linuxTTYAtimeSource.Atime never
// reports AtimeKnown=true (tty_linux_logic.go), so before the owner decision
// above, canResumeEpisode's precondition on AtimeKnown made every anchor
// discardable on every daemon restart, autostart relaunch, and auto-update
// restart even though the same OS process (same pid + create time) was still
// running the whole time. Resumption must now succeed on the matching
// episode key alone.
func TestEpisodeResumesOnIdentityWithoutKnownAtime(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	store := NewEpisodeStore()
	unknownTTY := TTYInfo{State: TTYResolved, Path: "/dev/pts/3", AtimeKnown: false}
	store.Observe(key, unknownTTY, base)
	path := filepath.Join(t.TempDir(), "presence.json")
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEpisodeStore(path)
	if err != nil {
		t.Fatal(err)
	}
	restart := base.Add(time.Hour)
	anchor, _ := loaded.Observe(key, unknownTTY, restart)
	if !anchor.Equal(base) {
		t.Fatalf("anchor after restart with unknown atime = %s, want resumed %s", anchor, base)
	}
}

// TestEpisodeResumesOnIdentityWhenIdleClearTimeoutDisabled covers the other
// documented precondition that used to block resumption outright:
// idle_clear_timeout = 0 (config.IdleClearTimeout <= 0). Process identity
// must still resume the anchor even when idle-based clearing is disabled.
func TestEpisodeResumesOnIdentityWhenIdleClearTimeoutDisabled(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	key := EpisodeKey("claude-code", 7, base.Add(-time.Hour))
	store := NewEpisodeStore()
	tty := TTYInfo{State: TTYResolved, Path: "/dev/ttys007", Atime: base, AtimeKnown: true}
	store.Observe(key, tty, base)
	path := filepath.Join(t.TempDir(), "presence.json")
	if err := SaveEpisodeStore(path, store); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEpisodeStore(path)
	if err != nil {
		t.Fatal(err)
	}
	restart := base.Add(time.Hour)
	anchor, _ := loaded.Observe(key, tty, restart)
	if !anchor.Equal(base) {
		t.Fatalf("anchor after restart with idle_clear_timeout disabled = %s, want resumed %s", anchor, base)
	}
}

func TestSelectorOrdersOthersByActivityThenPriority(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{
		Pin:               "claude-code",
		ActivitySwitching: true,
	}, clock)

	detection := selector.Select([]Process{
		{Owned: true, Name: "claude", CreateTime: base, CPUTime: 1, CPUTimeKnown: true},
		{Owned: true, Name: "nvim", CreateTime: base, CPUTime: 2, CPUTimeKnown: true},
		{Owned: true, Name: "lazygit", CreateTime: base, CPUTime: 2, CPUTimeKnown: true},
		{Owned: true, Name: "htop", CreateTime: base, CPUTime: 5, CPUTimeKnown: true},
	})

	got := []string{}
	for _, tool := range detection.Others {
		got = append(got, tool.ID)
	}
	want := []string{"htop", "lazygit", "nvim"}
	if len(got) != len(want) {
		t.Fatalf("others = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("others = %#v, want %#v", got, want)
		}
	}
}

func TestActiveDetectionUsesPriorityOnCreateTimeTie(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	detection := testActiveDetection(testRegistry(t), []Process{
		{Owned: true, Name: "tie-low", CreateTime: started},
		{Owned: true, Name: "tie-high", CreateTime: started},
	})

	if detection.Tool.ID != "tie-high" {
		t.Fatalf("tool ID = %q, want tie-high", detection.Tool.ID)
	}
}

func TestActiveDetectionDedupesToolInstances(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	detection := testActiveDetection(testRegistry(t), []Process{
		{Owned: true, Pid: 1, Name: "claude", CreateTime: base, Cwd: "/old"},
		{Owned: true, Pid: 2, Name: "claude", CreateTime: base.Add(time.Minute), Cwd: "/new"},
		{Owned: true, Name: "htop", CreateTime: base.Add(-time.Minute)},
	})

	if detection.Tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", detection.Tool.ID)
	}
	if detection.Cwd != "/new" {
		t.Fatalf("cwd = %q, want /new", detection.Cwd)
	}
}

func TestSelectorSameToolInstanceActivitySwitchesWithoutAlternatingFlaps(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)
	older := Process{Owned: true, Pid: 1, Name: "claude", CreateTime: base.Add(-time.Hour), Cwd: "/older", CPUTime: 1, CPUTimeKnown: true}
	newer := Process{Owned: true, Pid: 2, Name: "claude", CreateTime: base.Add(-time.Minute), Cwd: "/newer", CPUTime: 1, CPUTimeKnown: true}

	if detection := selector.Select([]Process{older, newer}); detection.Cwd != newer.Cwd {
		t.Fatalf("initial cwd = %q, want creation-time fallback %q", detection.Cwd, newer.Cwd)
	}

	for scan := 0; scan < instanceSwitchConfirmations; scan++ {
		clock.Advance(DefaultScanInterval)
		older.CPUTime++
		detection := selector.Select([]Process{older, newer})
		if scan+1 < instanceSwitchConfirmations && detection.Cwd != newer.Cwd {
			t.Fatalf("cwd after %d active older scan = %q, want hysteresis to retain %q", scan+1, detection.Cwd, newer.Cwd)
		}
	}
	if detection := selector.Select([]Process{older, newer}); detection.Cwd != older.Cwd {
		t.Fatalf("cwd after sustained older activity = %q, want %q", detection.Cwd, older.Cwd)
	}

	for scan := 0; scan < 6; scan++ {
		clock.Advance(DefaultScanInterval)
		if scan%2 == 0 {
			newer.CPUTime++
		} else {
			older.CPUTime++
		}
		if detection := selector.Select([]Process{older, newer}); detection.Cwd != older.Cwd {
			t.Fatalf("cwd after alternating activity scan %d = %q, want stable %q", scan+1, detection.Cwd, older.Cwd)
		}
	}
}

func TestSelectorSameToolInstanceUsesRecentTTYActivity(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := &fakeClock{now: base}
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, clock)
	older := Process{Owned: true,
		Pid:        1,
		Name:       "claude",
		CreateTime: base.Add(-time.Hour),
		Cwd:        "/older",
		TTY:        TTYInfo{State: TTYResolved, Atime: base, AtimeKnown: true},
	}
	newer := Process{Owned: true,
		Pid:        2,
		Name:       "claude",
		CreateTime: base.Add(-time.Minute),
		Cwd:        "/newer",
		TTY:        TTYInfo{State: TTYResolved, Atime: base, AtimeKnown: true},
	}

	if detection := selector.Select([]Process{older, newer}); detection.Cwd != newer.Cwd {
		t.Fatalf("initial cwd = %q, want creation-time fallback %q", detection.Cwd, newer.Cwd)
	}
	clock.Advance(DefaultScanInterval)
	older.TTY.Atime = clock.Now()
	if detection := selector.Select([]Process{older, newer}); detection.Cwd != newer.Cwd {
		t.Fatalf("cwd after first recent TTY scan = %q, want hysteresis to retain %q", detection.Cwd, newer.Cwd)
	}
	clock.Advance(DefaultScanInterval)
	if detection := selector.Select([]Process{older, newer}); detection.Cwd != older.Cwd {
		t.Fatalf("cwd after confirmed recent TTY activity = %q, want %q", detection.Cwd, older.Cwd)
	}
}

func TestActiveDetectionMatchesClaudeVersionBinaryAndDedupes(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	detection := testActiveDetection(testRegistry(t), []Process{
		{Owned: true,
			Pid:        1,
			Name:       "2.1.201",
			Exe:        "/home/u/.local/share/claude/versions/2.1.201",
			Cmdline:    "claude --dangerously-skip-permissions",
			CreateTime: base,
			Cwd:        "/old",
		},
		{Owned: true,
			Pid:        2,
			Name:       "2.1.201",
			Exe:        "/home/u/.local/share/claude/versions/2.1.201",
			Cmdline:    "2.1.201 --worker",
			CreateTime: base.Add(time.Minute),
			Cwd:        "/new",
		},
	})

	if detection.None {
		t.Fatal("expected active detection")
	}
	if detection.Tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", detection.Tool.ID)
	}
	if detection.Cwd != "/new" {
		t.Fatalf("cwd = %q, want /new", detection.Cwd)
	}
}

func TestSelectorClaudeHelpersDoNotChurnFeaturedInstance(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, &fakeClock{now: base})
	real := Process{Owned: true,
		Pid:        94948,
		Name:       "2.1.211",
		Exe:        "/Users/test/.local/share/claude/versions/2.1.211",
		Cmdline:    "claude -c --dangerously-skip-permissions",
		CreateTime: base,
		Cwd:        "/real-session",
	}

	first := selector.Select([]Process{
		real,
		{Owned: true, Pid: 94887, Name: "2.1.211", Cmdline: "claude bg-pty-host --bg-pty-host /tmp/cc-daemon-501/pty", CreateTime: base.Add(time.Minute), Cwd: "/helper"},
		{Owned: true, Pid: 94892, Name: "2.1.211", Cmdline: "claude bg-spare --bg-spare /tmp/cc-daemon-501/spare", CreateTime: base.Add(time.Minute), Cwd: "/helper"},
		{Owned: true, Pid: 95000, Name: "2.1.211", Cmdline: "claude daemon run --json-path /tmp/daemon.json", CreateTime: base.Add(2 * time.Minute), Cwd: "/helper"},
	})
	second := selector.Select([]Process{
		real,
		{Owned: true, Pid: 95009, Name: "2.1.211", Cmdline: "claude bg-pty-host --bg-pty-host /tmp/cc-daemon-501/pty", CreateTime: base.Add(3 * time.Minute), Cwd: "/respawned-helper"},
		{Owned: true, Pid: 95014, Name: "2.1.211", Cmdline: "claude bg-spare --bg-spare /tmp/cc-daemon-501/spare", CreateTime: base.Add(3 * time.Minute), Cwd: "/respawned-helper"},
	})

	for _, detection := range []Detection{first, second} {
		if detection.None {
			t.Fatal("expected interactive Claude session to remain detected")
		}
		if detection.Tool.ID != "claude-code" || detection.Cwd != real.Cwd || !detection.StartedAt.Equal(base) {
			t.Fatalf("featured = %#v, want real session cwd=%q episode=%s", detection.Featured, real.Cwd, base)
		}
	}
}

func TestSelectWithEnricherMatchesFullSnapshotResults(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full := []Process{
		{Owned: true, Pid: 1, Name: "bash", Cwd: "/ignored", CreateTime: base.Add(10 * time.Minute), CPUTime: 50, CPUTimeKnown: true},
		{Owned: true, Pid: 2, Name: "claude", Cwd: "/claude-old", CreateTime: base, CPUTime: 2, CPUTimeKnown: true},
		{Owned: true, Pid: 3, Name: "codex", Cwd: "/codex", CreateTime: base.Add(time.Minute), CPUTime: 3, CPUTimeKnown: true},
		{Owned: true, Pid: 4, Name: "nvim", Cwd: "/nvim", CreateTime: base.Add(-time.Minute), CPUTime: 4, CPUTimeKnown: true},
		{Owned: true, Pid: 5, Name: "claude", Cwd: "/claude-new", CreateTime: base.Add(2 * time.Minute), CPUTime: 5, CPUTimeKnown: true},
		{Owned: true, Pid: 6, Name: "zsh", Cwd: "/ignored-too", CreateTime: base.Add(20 * time.Minute), CPUTime: 60, CPUTimeKnown: true},
	}
	identities := make([]Process, 0, len(full))
	for _, process := range full {
		identities = append(identities, Process{Owned: true,
			Pid:     process.Pid,
			Name:    process.Name,
			Exe:     process.Exe,
			Cmdline: process.Cmdline,
			Argv0:   process.Argv0,
		})
	}

	reg := testRegistry(t)
	clock := &fakeClock{now: base.Add(time.Hour)}
	fullDetection := NewSelector(reg, Config{ActivitySwitching: true}, clock).Select(full)
	enricher := newFakeEnricher(full)
	lazyDetection := NewSelector(reg, Config{ActivitySwitching: true}, clock).
		SelectWithEnricher(identities, enricher)

	if !sameDetection(fullDetection, lazyDetection) {
		t.Fatalf("lazy detection = %#v, want %#v", lazyDetection, fullDetection)
	}
	wantEnriched := []int32{2, 3, 4, 5}
	if len(enricher.enriched) != len(wantEnriched) {
		t.Fatalf("enriched PIDs = %#v, want %#v", enricher.enriched, wantEnriched)
	}
	for i := range wantEnriched {
		if enricher.enriched[i] != wantEnriched[i] {
			t.Fatalf("enriched PIDs = %#v, want %#v", enricher.enriched, wantEnriched)
		}
	}
}

func TestActiveDetectionReturnsNoneWhenNothingMatches(t *testing.T) {
	detection := testActiveDetection(testRegistry(t), []Process{
		{Owned: true, Name: "bash", CreateTime: time.Now()},
	})

	if !detection.None {
		t.Fatalf("expected none detection, got %#v", detection)
	}
}

func TestRunDebouncesBeforeEmitting(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lister := &fakeLister{snapshots: [][]Process{
		{{Owned: true, Name: "claude", CreateTime: base}},
		{{Owned: true, Name: "claude", CreateTime: base}},
	}}
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Millisecond,
		DebounceCycles: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())

	ch := det.Run(ctx)

	select {
	case detection := <-ch:
		if detection.Tool.ID != "claude-code" {
			t.Fatalf("tool ID = %q, want claude-code", detection.Tool.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debounced detection")
	}
	cancel()
	for range ch {
	}
}

func TestRunReadOnlyLoadsEpisodeStoreWithoutSaving(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	created := now.Add(-time.Hour)
	anchor := now.Add(-30 * time.Minute)
	tty := "/dev/ttys007"
	statePath := filepath.Join(t.TempDir(), "presence.json")
	store := NewEpisodeStore()
	store.Episodes[EpisodeKey("claude-code", 7, created)] = Episode{
		PresentSince: anchor,
		TTY:          tty,
		LastAtime:    now.Add(-5 * time.Minute),
	}
	if err := SaveEpisodeStore(statePath, store); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	lister := &fakeLister{snapshots: [][]Process{{{Owned: true,
		Pid:        7,
		Name:       "claude",
		CreateTime: created,
		TTY: TTYInfo{
			State:      TTYResolved,
			Path:       tty,
			Atime:      now,
			AtimeKnown: true,
		},
	}}}}
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:     time.Hour,
		DebounceCycles:   1,
		IdleClearTimeout: 20 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = statePath

	ctx, cancel := context.WithCancel(context.Background())
	detections := det.RunReadOnly(ctx)
	select {
	case detection := <-detections:
		if !detection.StartedAt.Equal(anchor) {
			t.Fatalf("started at = %s, want loaded anchor %s", detection.StartedAt, anchor)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for read-only detection")
	}
	cancel()
	for range detections {
	}

	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("read-only detector mutated the episode store")
	}
}

func TestRunDebugfEmitsScanAndDetectionDiagnostics(t *testing.T) {
	det, err := New(testRegistry(t), &fakeLister{}, Config{DebounceCycles: 1})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")
	lines := make(chan string, 8)
	det.SetDebugf(func(format string, args ...any) {
		lines <- fmt.Sprintf(format, args...)
	})

	ctx, cancel := context.WithCancel(context.Background())
	detections := det.Run(ctx)
	select {
	case <-detections:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detection")
	}
	cancel()
	for range detections {
	}
	close(lines)

	var output strings.Builder
	for line := range lines {
		output.WriteString(line)
		output.WriteByte('\n')
	}
	for _, marker := range []string{"process scan:", "detection candidate changed:", "detection emitted:"} {
		if !strings.Contains(output.String(), marker) {
			t.Fatalf("debug output = %q, want marker %q", output.String(), marker)
		}
	}
}

func TestRunDebugfReportsEpisodeStoreLoadFailure(t *testing.T) {
	det, err := New(testRegistry(t), &fakeLister{}, Config{
		ScanInterval:   time.Hour,
		DebounceCycles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = t.TempDir()
	lines := make(chan string, 16)
	det.SetDebugf(func(format string, args ...any) {
		lines <- fmt.Sprintf(format, args...)
	})

	ctx, cancel := context.WithCancel(context.Background())
	detections := det.Run(ctx)
	select {
	case <-detections:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detection")
	}
	cancel()
	for range detections {
	}
	close(lines)

	var output strings.Builder
	for line := range lines {
		output.WriteString(line)
		output.WriteByte('\n')
	}
	if !strings.Contains(output.String(), "episode store load failed:") {
		t.Fatalf("debug output = %q, want episode store load failure", output.String())
	}
}

func TestRunDebugfReportsEpisodeStoreSaveFailure(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.Mkdir(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	lister := newControlledLister()
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Hour,
		DebounceCycles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(stateDir, "presence.json")
	lines := make(chan string, 16)
	det.SetDebugf(func(format string, args ...any) {
		lines <- fmt.Sprintf(format, args...)
	})

	ctx, cancel := context.WithCancel(context.Background())
	detections := det.Run(ctx)
	select {
	case <-lister.calls:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for process scan")
	}
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateDir, []byte("block"), 0o600); err != nil {
		t.Fatal(err)
	}
	lister.results <- processListResult{processes: []Process{{Owned: true,
		Pid:        7,
		Name:       "claude",
		CreateTime: time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC),
	}}}
	select {
	case <-detections:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detection")
	}
	cancel()
	for range detections {
	}
	close(lines)

	var output strings.Builder
	for line := range lines {
		output.WriteString(line)
		output.WriteByte('\n')
	}
	if !strings.Contains(output.String(), "episode store save failed:") {
		t.Fatalf("debug output = %q, want episode store save failure", output.String())
	}
}

func TestRunEmitsNoneAfterDebounce(t *testing.T) {
	lister := &fakeLister{snapshots: [][]Process{
		{{Owned: true, Name: "bash"}},
		{{Owned: true, Name: "bash"}},
	}}
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Millisecond,
		DebounceCycles: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())

	ch := det.Run(ctx)

	select {
	case detection := <-ch:
		if !detection.None {
			t.Fatalf("expected none detection, got %#v", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for none detection")
	}
	cancel()
	for range ch {
	}
}

func TestRunScanErrorsClearPresenceAtThresholdAndRecoverWithDebounce(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	process := Process{Owned: true, Pid: 7, Name: "claude", CreateTime: base, Cwd: "/project"}
	lister := newControlledLister()
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Nanosecond,
		DebounceCycles: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	ch := det.Run(ctx)
	waitForCall := func() {
		t.Helper()
		select {
		case <-lister.calls:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for process scan")
		}
	}
	completeScan := func(result processListResult) {
		t.Helper()
		lister.results <- result
		waitForCall()
	}
	assertNoDetection := func(stage string) {
		t.Helper()
		select {
		case detection := <-ch:
			t.Fatalf("%s emitted unexpected detection: %#v", stage, detection)
		default:
		}
	}
	assertEpisodePresent := func(stage string) {
		t.Helper()
		store, loadErr := LoadEpisodeStore(det.presenceStatePath)
		if loadErr != nil {
			t.Fatalf("%s load episode store: %v", stage, loadErr)
		}
		key := EpisodeKey("claude-code", process.Pid, process.CreateTime)
		if _, ok := store.Episodes[key]; !ok {
			t.Fatalf("%s removed active episode %q", stage, key)
		}
	}

	waitForCall()
	completeScan(processListResult{processes: []Process{process}})
	assertNoDetection("first active scan")
	completeScan(processListResult{processes: []Process{process}})
	select {
	case detection := <-ch:
		if detection.None || detection.Tool.ID != "claude-code" {
			t.Fatalf("initial detection = %#v, want active claude-code", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial detection")
	}
	assertEpisodePresent("initial detection")

	for scan := 1; scan < ScanFailureClearThreshold; scan++ {
		completeScan(processListResult{err: errors.New("transient process scan failure")})
		assertNoDetection("failed scan")
		assertEpisodePresent("failed scan")
	}
	completeScan(processListResult{err: errors.New("persistent process scan failure")})
	select {
	case detection := <-ch:
		if !detection.None {
			t.Fatalf("threshold detection = %#v, want none", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for none after repeated scan failures")
	}
	assertEpisodePresent("threshold failed scan")

	completeScan(processListResult{processes: []Process{process}})
	assertNoDetection("first recovery scan")
	assertEpisodePresent("recovery scan")
	completeScan(processListResult{processes: []Process{process}})
	select {
	case detection := <-ch:
		if detection.None || detection.Tool.ID != "claude-code" {
			t.Fatalf("recovery detection = %#v, want active claude-code", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for active detection after recovery debounce")
	}

	completeScan(processListResult{processes: []Process{}})
	assertNoDetection("first successful empty scan")
	store, loadErr := LoadEpisodeStore(det.presenceStatePath)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(store.Episodes) != 0 {
		t.Fatalf("successful empty scan retained episodes: %#v", store.Episodes)
	}

	completeScan(processListResult{processes: []Process{}})
	select {
	case detection := <-ch:
		if !detection.None {
			t.Fatalf("post-recovery empty detection = %#v, want none", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for none after successful empty scans")
	}

	cancel()
	lister.results <- processListResult{processes: []Process{}}
	for {
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("detection channel remained open after cancellation")
			}
			return
		case <-lister.calls:
			lister.results <- processListResult{processes: []Process{}}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for detector shutdown")
		}
	}
}

// TestRunReconfigureDoesNotDisarmScanFailureClear guards against a regression
// where applyReconfigure reset hasEmitted (the "did we successfully emit
// something" bookkeeping flag) without also resetting emitted (the actual
// published Detection). The scan-failure guard reads hasEmitted as a proxy for
// "is something currently published"; once the two disagreed after any hot
// reload, the guard's `!hasEmitted` check short-circuited every failed scan
// forever, and None was never emitted no matter how many consecutive scan
// failures followed. See TestRunScanErrorsClearPresenceAtThresholdAndRecoverWithDebounce
// for the no-reload control this test complements: that test proves the
// threshold-clear behavior works before any reload ever happens, so this test
// alone cannot pass vacuously from a change that broke the guard outright.
func TestRunReconfigureDoesNotDisarmScanFailureClear(t *testing.T) {
	base := time.Date(2026, 9, 9, 3, 4, 5, 0, time.UTC)
	process := Process{Owned: true, Pid: 9, Name: "claude", CreateTime: base, Cwd: "/project"}
	lister := newControlledLister()
	reg := testRegistry(t)
	// ScanInterval is deliberately long (not the usual time.Nanosecond used
	// elsewhere in this file) so the ticker cannot fire an unsolicited scan
	// between the initial detection and the Reconfigure call below: an
	// uncontrolled extra scan would block forever on lister.calls with
	// nothing to service it, deadlocking the test rather than exercising
	// the bug. Every scan after the initial one is driven explicitly by
	// Reconfigure's own forced immediate scan and by waitForCall/completeScan.
	det, err := New(reg, lister, Config{
		ScanInterval:   time.Hour,
		DebounceCycles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	ch := det.Run(ctx)

	waitForCall := func() {
		t.Helper()
		select {
		case <-lister.calls:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for process scan")
		}
	}
	assertNoDetection := func(stage string) {
		t.Helper()
		select {
		case detection := <-ch:
			t.Fatalf("%s emitted unexpected detection: %#v", stage, detection)
		default:
		}
	}

	waitForCall()
	lister.results <- processListResult{processes: []Process{process}}
	select {
	case detection := <-ch:
		if detection.None || detection.Tool.ID != "claude-code" {
			t.Fatalf("initial detection = %#v, want active claude-code", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial detection")
	}

	// reload triggers one immediate scan itself (this is the only way this
	// test advances the detector, since ScanInterval is deliberately set to
	// an hour above so the ticker never fires and races the assertions
	// below); calling it again before each subsequent failure below drives
	// each successive scan just as deterministically, without depending on
	// ticker timing at all.
	reload := func() {
		t.Helper()
		if err := det.Reconfigure(ctx, reg, Config{
			ScanInterval:   time.Hour,
			DebounceCycles: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A live config reload (e.g. a settings save) while presence is active
	// and scanning is healthy, immediately followed by a failed scan.
	reload()
	waitForCall()
	lister.results <- processListResult{err: errors.New("post-reload scan failure 1")}
	assertNoDetection("post-reload failure 1")

	// Reload again (simulating further settings saves) before each
	// remaining failure below the threshold. Every one of these must stay
	// silent, exactly as the no-reload control
	// (TestRunScanErrorsClearPresenceAtThresholdAndRecoverWithDebounce) proves
	// for scans 1..ScanFailureClearThreshold-1.
	for scan := 2; scan < ScanFailureClearThreshold; scan++ {
		reload()
		waitForCall()
		lister.results <- processListResult{err: fmt.Errorf("post-reload scan failure %d", scan)}
		assertNoDetection(fmt.Sprintf("post-reload failure %d", scan))
	}

	// The threshold-th failure must clear the stale presence, exactly as it
	// does with no reload in between. Pre-fix, this never fires: reloading
	// leaves hasEmitted permanently false while emitted still holds the
	// active detection, so the guard's `!hasEmitted` term returns early
	// forever regardless of scanFailures.
	reload()
	waitForCall()
	lister.results <- processListResult{err: errors.New("post-reload scan failure at threshold")}
	select {
	case detection := <-ch:
		if !detection.None {
			t.Fatalf("threshold detection after reload = %#v, want none", detection)
		}
	case <-time.After(time.Second):
		t.Fatal("config reload disarmed the scan-failure clear: no none emitted at threshold")
	}

	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("detection channel remained open after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detector shutdown")
	}
}

// TestRunReconfigureEmitsAfterFailedScans pins that the emission a reload owes
// survives failed scans: the selected IDs are unchanged, so nothing else would
// ever publish the new metadata (#688). Clearing presence at the threshold
// settles that debt, so recovery from there debounces as usual.
func TestRunReconfigureEmitsAfterFailedScans(t *testing.T) {
	registryNamed := func(name string) *registry.Registry {
		t.Helper()
		reg, err := registry.New(registry.Tool{
			ID: "my-tool", DisplayName: name, Match: registry.MatchSpec{Name: "my-tool"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}
	healthy := processListResult{processes: []Process{{
		Owned: true, Pid: 9, Name: "my-tool", Cwd: "/project",
		CreateTime: time.Date(2026, 9, 9, 3, 4, 5, 0, time.UTC),
	}}}

	for failures := 1; failures <= ScanFailureClearThreshold; failures++ {
		t.Run(fmt.Sprintf("%d failed", failures), func(t *testing.T) {
			lister := newControlledLister()
			det, err := New(registryNamed("Old Name"), lister, Config{ScanInterval: time.Hour, DebounceCycles: 1})
			if err != nil {
				t.Fatal(err)
			}
			det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch := det.Run(ctx)
			waitForCall := func() {
				t.Helper()
				select {
				case <-lister.calls:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for process scan")
				}
			}
			// Returns once the next scan has started, so any emission from
			// this one is already buffered.
			completeScan := func(result processListResult) *Detection {
				t.Helper()
				lister.results <- result
				waitForCall()
				select {
				case detection := <-ch:
					return &detection
				default:
					return nil
				}
			}

			waitForCall()
			lister.results <- healthy
			select {
			case initial := <-ch:
				if initial.Tool.DisplayName != "Old Name" {
					t.Fatalf("initial detection = %#v, want Old Name", initial)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for initial detection")
			}

			if err := det.Reconfigure(ctx, registryNamed("New Name"), Config{ScanInterval: time.Millisecond, DebounceCycles: 2}); err != nil {
				t.Fatal(err)
			}
			waitForCall()
			for i := 1; i <= failures; i++ {
				got := completeScan(processListResult{err: errors.New("transient process scan failure")})
				if i < ScanFailureClearThreshold && got != nil {
					t.Fatalf("failed scan %d emitted %#v", i, *got)
				}
				if i == ScanFailureClearThreshold && (got == nil || !got.None) {
					t.Fatalf("threshold scan emitted %v, want none", got)
				}
			}
			if failures == ScanFailureClearThreshold {
				if got := completeScan(healthy); got != nil {
					t.Fatalf("first recovery scan skipped debounce: %#v", *got)
				}
			}
			got := completeScan(healthy)
			if got == nil || got.Tool.DisplayName != "New Name" {
				t.Fatalf("recovery detection = %v, want New Name", got)
			}
			if got := completeScan(healthy); got != nil {
				t.Fatalf("forced emission repeated: %#v", *got)
			}

			// Wait for the shutdown episode save before TempDir is removed.
			cancel()
			lister.results <- healthy
			for {
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				case <-lister.calls:
					lister.results <- healthy
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for detector shutdown")
				}
			}
		})
	}
}

func TestRunEmitsDebouncedSequenceAndClosesOnCancel(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lister := newChannelLister(
		[]Process{{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude"}},
		[]Process{{Owned: true, Name: "bash"}},
		[]Process{{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude"}},
		[]Process{{Owned: true, Name: "claude", CreateTime: base, Cwd: "/claude"}},
		[]Process{{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/codex"}},
		[]Process{{Owned: true, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/codex"}},
		[]Process{{Owned: true, Name: "bash"}},
		[]Process{{Owned: true, Name: "bash"}},
	)
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Nanosecond,
		DebounceCycles: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	ch := det.Run(ctx)

	got := make([]Detection, 0, 3)
	for len(got) < 3 {
		select {
		case detection, ok := <-ch:
			if !ok {
				t.Fatalf("detection channel closed after %d emissions, want 3", len(got))
			}
			got = append(got, detection)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for detection %d", len(got)+1)
		}
	}
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("detection channel remained open after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detector shutdown")
	}

	if got[0].Tool.ID != "claude-code" || got[0].Cwd != "/claude" {
		t.Fatalf("first detection = %#v, want claude-code /claude", got[0])
	}
	if got[1].Tool.ID != "codex-cli" || got[1].Cwd != "/codex" {
		t.Fatalf("second detection = %#v, want codex-cli /codex", got[1])
	}
	if !got[2].None {
		t.Fatalf("third detection = %#v, want none", got[2])
	}
}

func TestReconfigureResetsTickerCadence(t *testing.T) {
	lister := &countingLister{}
	det, err := New(testRegistry(t), lister, Config{
		ScanInterval:   time.Hour,
		DebounceCycles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	ch := det.Run(ctx)
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial scan")
	}

	if err := det.Reconfigure(ctx, testRegistry(t), Config{
		ScanInterval:   5 * time.Millisecond,
		DebounceCycles: 1,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for lister.calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := lister.calls.Load(); got < 3 {
		t.Fatalf("scan calls = %d, want immediate reload scan plus reset ticker scan", got)
	}

	cancel()
	for range ch {
	}
}

func TestReconfigureCompletesWhileDetectionEmitIsBlocked(t *testing.T) {
	base := time.Date(2026, 7, 27, 12, 0, 0, 0, time.UTC)
	lister := newControlledLister()
	reg := testRegistry(t)
	det, err := New(reg, lister, Config{
		ScanInterval:      time.Millisecond,
		DebounceCycles:    1,
		ActivitySwitching: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	detections := det.Run(ctx)
	waitForScan := func() {
		t.Helper()
		select {
		case <-lister.calls:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for process scan")
		}
	}
	completeScan := func(processes []Process) {
		t.Helper()
		select {
		case lister.results <- processListResult{processes: processes}:
		case <-time.After(time.Second):
			t.Fatal("timed out completing process scan")
		}
	}

	waitForScan()
	completeScan([]Process{{Owned: true,
		Pid:        1,
		Name:       "claude",
		CreateTime: base,
		Cwd:        "/initial",
	}})

	// Leave the first detection buffered, then change the candidate so the next
	// scan blocks trying to emit into the full one-slot channel.
	waitForScan()
	completeScan([]Process{{Owned: true,
		Pid:        2,
		Name:       "codex",
		CreateTime: base.Add(time.Minute),
		Cwd:        "/stale",
	}})

	reconfigured := make(chan error, 1)
	go func() {
		reconfigured <- det.Reconfigure(ctx, reg, Config{
			ScanInterval:      time.Hour,
			DebounceCycles:    1,
			Pin:               "claude-code",
			ActivitySwitching: true,
		})
	}()
	select {
	case err := <-reconfigured:
		if err != nil {
			t.Fatalf("Reconfigure() error = %v", err)
		}
	case <-time.After(time.Second):
		cancel()
		select {
		case <-reconfigured:
		case <-time.After(time.Second):
		}
		t.Fatal("Reconfigure blocked while detector was waiting to emit")
	}

	// Reconfiguration invalidates the blocked old-config candidate and performs
	// an immediate scan. The next emission must be derived from the new config.
	waitForScan()
	completeScan([]Process{
		{Owned: true, Pid: 1, Name: "claude", CreateTime: base, Cwd: "/reconfigured"},
		{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(time.Minute), Cwd: "/stale"},
	})
	select {
	case initial := <-detections:
		if initial.Tool.ID != "claude-code" || initial.Cwd != "/initial" {
			t.Fatalf("initial detection = %#v, want claude-code /initial", initial)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out draining initial detection")
	}
	select {
	case reloaded := <-detections:
		if reloaded.Tool.ID != "claude-code" || reloaded.Cwd != "/reconfigured" {
			t.Fatalf("reloaded detection = %#v, want re-derived claude-code /reconfigured", reloaded)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for re-derived detection")
	}

	cancel()
	select {
	case _, ok := <-detections:
		if ok {
			t.Fatal("detection channel remained open after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detector shutdown")
	}
}

func TestReconfigureAppliesPinOnImmediateScan(t *testing.T) {
	base := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{snapshots: [][]Process{{
		{Owned: true, Pid: 1, Name: "claude", CreateTime: base},
		{Owned: true, Pid: 2, Name: "codex", CreateTime: base.Add(time.Minute)},
	}}}
	reg := testRegistry(t)
	det, err := New(reg, lister, Config{
		ScanInterval:      time.Hour,
		DebounceCycles:    1,
		ActivitySwitching: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")

	ctx, cancel := context.WithCancel(context.Background())
	ch := det.Run(ctx)
	select {
	case initial := <-ch:
		if initial.None || initial.Tool.ID != "codex-cli" {
			t.Fatalf("initial selection = %#v, want codex-cli", initial)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial scan")
	}

	if err := det.Reconfigure(ctx, reg, Config{
		ScanInterval:      time.Hour,
		DebounceCycles:    1,
		Pin:               "claude-code",
		ActivitySwitching: true,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case reloaded := <-ch:
		if reloaded.None || reloaded.Tool.ID != "claude-code" {
			t.Fatalf("reloaded selection = %#v, want claude-code", reloaded)
		}
	case <-time.After(time.Second):
		t.Fatal("pin reload waited for the old ticker")
	}

	cancel()
	for range ch {
	}
}

func TestSelectorReconfigurePreservesEpisodeAnchor(t *testing.T) {
	base := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: base}
	reg := testRegistry(t)
	selector := NewSelector(reg, Config{
		IdleClearTimeout:  20 * time.Minute,
		ActivitySwitching: true,
	}, clock)
	process := Process{Owned: true, Pid: 42, Name: "claude", CreateTime: base.Add(-time.Hour)}
	first := selector.Select([]Process{process})
	if first.None {
		t.Fatal("initial selection was none")
	}

	clock.Advance(5 * time.Minute)
	selector.Reconfigure(reg, Config{
		Pin:                  "claude-code",
		IdleClearTimeout:     10 * time.Minute,
		ActivitySwitching:    false,
		HeadlinerIdleTimeout: 30 * time.Second,
	})
	next := selector.Select([]Process{process})
	if next.None || !next.StartedAt.Equal(first.StartedAt) {
		t.Fatalf("episode anchor after reload = %s, want %s", next.StartedAt, first.StartedAt)
	}
}
