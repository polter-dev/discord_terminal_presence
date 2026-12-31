package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	usagepkg "github.com/polter-dev/discord_terminal_presence/internal/usage"
)

// fakeDaemonWorld is the process list and the Discord client of a run loop
// under test.
type fakeDaemonWorld struct {
	mu        sync.Mutex
	processes []detector.Process
	scans     int
	published []presence.Activity
}

func (w *fakeDaemonWorld) List() ([]detector.Process, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scans++
	return slices.Clone(w.processes), nil
}

func (w *fakeDaemonWorld) Login(string) error { return nil }
func (w *fakeDaemonWorld) Logout() error      { return nil }
func (w *fakeDaemonWorld) SetActivity(activity presence.Activity) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.published = append(w.published, activity)
	return nil
}

func (w *fakeDaemonWorld) startTool(pid int32, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.processes = append(w.processes, detector.Process{
		Pid: pid, Name: name, CreateTime: time.Now().Add(-time.Minute), Owned: true,
		TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"},
	})
}

func (w *fakeDaemonWorld) counts() (scans, published int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.scans, len(w.published)
}

// startRunLoop runs the daemon loop over world in isolated state. The returned
// stop shuts the loop down and gives back its verbose log.
func startRunLoop(t *testing.T, world *fakeDaemonWorld, configText string, restart *updateRestart) (*config.Manager, string, func() string) {
	t.Helper()
	// Not t.TempDir: the discord.json publisher can write once more after run returns.
	state, err := os.MkdirTemp(os.Getenv("TERMP_TEST_ROOT"), "state")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	history := usagepkg.New()
	history.Record("htop", time.Now().Add(-time.Hour))
	if err := usagepkg.Save(usagepkg.StatePath(), history); err != nil {
		t.Fatal(err)
	}
	episodes := detector.NewEpisodeStore()
	episodes.Episodes[detector.EpisodeKey("htop", 100, time.Now().Add(-time.Hour))] = detector.Episode{PresentSince: time.Now().Add(-time.Hour)}
	if err := detector.SaveEpisodeStore(detector.EpisodeStatePath(), episodes); err != nil {
		t.Fatal(err)
	}

	oldLister, oldClient, oldVerbose, oldLog := newDaemonLister, newDiscordClient, verbose, log.Writer()
	var logged bytes.Buffer
	newDaemonLister = func() detector.ProcessLister { return world }
	newDiscordClient = func() presence.Client { return world }
	verbose = true
	log.SetOutput(&logged)

	manager := config.NewManagerPath(configPath)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, manager, newDaemonControl(), restart) }()
	stop := sync.OnceValue(func() string {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run() error = %v", err)
		}
		manager.Close()
		newDaemonLister, newDiscordClient, verbose = oldLister, oldClient, oldVerbose
		log.SetOutput(oldLog)
		return logged.String()
	})
	t.Cleanup(func() { stop() })
	return manager, configPath, stop
}

func readState(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// savedAnchors returns the saved start time of each tool in presence.json.
func savedAnchors(t *testing.T) map[string]time.Time {
	t.Helper()
	var saved struct{ Episodes map[string]detector.Episode }
	if err := json.Unmarshal([]byte(readState(t, detector.EpisodeStatePath())), &saved); err != nil {
		t.Fatal(err)
	}
	anchors := map[string]time.Time{}
	for key, episode := range saved.Episodes {
		id, _, _ := strings.Cut(key, "\x00")
		anchors[id] = episode.PresentSince
	}
	return anchors
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestPresenceOffRecordsNoToolActivity covers the three ways the daemon can be
// off: nothing about the running tools may reach the state files or the log,
// and what they held before stays (issue #879).
func TestPresenceOffRecordsNoToolActivity(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		wait         time.Duration
	}{
		{"enabled is false", "enabled = false\nscan_interval = \"10ms\"\n", 300 * time.Millisecond},
		// The fallback scans every 3 s and debounces over two scans.
		{"invalid config with opted-out tools", "enabled = true\nscan_interval = \"5\"\n[tools.claude-code]\nenabled = false\n[tools.codex-cli]\nenabled = false\n", 3500 * time.Millisecond},
		// Without an enabled key presence stays off for the 3 s horizon.
		{"uncertified startup seed", "scan_interval = \"10ms\"\n", 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := &fakeDaemonWorld{}
			world.startTool(101, "claude")
			world.startTool(102, "codex")
			_, _, stop := startRunLoop(t, world, tc.config, nil)
			usage, episodes := readState(t, usagepkg.StatePath()), readState(t, detector.EpisodeStatePath())

			time.Sleep(tc.wait)
			logged := stop()

			if scans, published := world.counts(); scans != 0 || published != 0 {
				t.Errorf("scans = %d, published = %d, want none while presence is off", scans, published)
			}
			if got := readState(t, usagepkg.StatePath()); got != usage {
				t.Errorf("usage.json changed while presence was off:\n%s", got)
			}
			if got := readState(t, detector.EpisodeStatePath()); got != episodes {
				t.Errorf("presence.json changed while presence was off:\n%s", got)
			}
			if strings.Contains(logged, "claude") || strings.Contains(logged, "codex") {
				t.Errorf("the log names a running tool:\n%s", logged)
			}
		})
	}
}

// TestPresenceOffAndOnAgain turns presence off and on under a running tool:
// the saved episodes are emptied and nothing is recorded while it is off, usage
// history stays, and the tool comes back with the start time it had (#879).
func TestPresenceOffAndOnAgain(t *testing.T) {
	const on, off = "enabled = true\nscan_interval = \"10ms\"\n", "enabled = false\nscan_interval = \"10ms\"\n"
	world := &fakeDaemonWorld{}
	world.startTool(101, "claude")
	restart := &updateRestart{moment: make(chan struct{}, 1)}
	manager, configPath, stop := startRunLoop(t, world, on, restart)
	reload := func(text string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := manager.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the first publication", func() bool { _, published := world.counts(); return published > 0 })
	started := savedAnchors(t)["claude-code"]
	if started.IsZero() {
		t.Fatal("precondition: the running tool has no saved start time")
	}
	eventually(t, "the change to be old", func() bool { restart.refreshDone(); return !restart.safeNow() })

	reload(off)
	eventually(t, "presence.json to be emptied", func() bool { return len(savedAnchors(t)) == 0 })
	// Nothing is shown, so an update may restart the daemon now.
	eventually(t, "a safe restart moment", restart.safeNow)
	scans, _ := world.counts()
	world.startTool(102, "codex")
	time.Sleep(100 * time.Millisecond)
	if now, _ := world.counts(); now != scans {
		t.Errorf("%d scans while presence was off, want none", now-scans)
	}
	if anchors := savedAnchors(t); len(anchors) != 0 {
		t.Errorf("presence.json names %v while presence is off", slices.Collect(maps.Keys(anchors)))
	}

	back := time.Now()
	reload(on)
	eventually(t, "both tools to be saved", func() bool { return len(savedAnchors(t)) == 2 })
	anchors := savedAnchors(t)
	if !anchors["claude-code"].Equal(started) {
		t.Errorf("start time after off and on = %v, want %v", anchors["claude-code"], started)
	}
	if anchors["codex-cli"].Before(back.Round(0)) {
		t.Errorf("a tool started while off has start time %v, before presence came back at %v", anchors["codex-cli"], back)
	}
	stop()
	usage, err := usagepkg.Load(usagepkg.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"htop", "claude-code", "codex-cli"} {
		if usage.Tools[id].Count == 0 {
			t.Errorf("usage.json lost or missed %s: %+v", id, usage.Tools)
		}
	}
}

// TestStatusNamesNoToolWithInvalidConfig: the fallback for an invalid config
// does not know which tools are disabled, so status must not name one (#879).
func TestStatusNamesNoToolWithInvalidConfig(t *testing.T) {
	configHome := withTermpConfigHome(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(t.TempDir(), "no-such-socket"))
	if err := os.MkdirAll(filepath.Join(configHome, "termp"), 0o700); err != nil {
		t.Fatal(err)
	}
	world := &fakeDaemonWorld{}
	world.startTool(101, "claude")
	restore := newOneShotLister
	newOneShotLister = func() detector.ProcessLister { return world }
	t.Cleanup(func() { newOneShotLister = restore })

	for text, want := range map[string]string{
		"enabled = true\nscan_interval = \"5\"\n[tools.claude-code]\nenabled = false\n": "Detected tool  unknown (config is invalid)",
		"enabled = false\n": "Detected tool  claude-code",
	} {
		if err := os.WriteFile(filepath.Join(configHome, "termp", "config.toml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := captureStdout(t, func() error { return status(nil) })
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, want) {
			t.Errorf("config %q: status does not say %q:\n%s", text, want, out)
		}
		card, _, err := watchSnapshot(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(card), "claude") {
			t.Errorf("config %q: watch --once names a tool while presence is off:\n%s", text, card)
		}
	}
}
