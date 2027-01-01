package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// fakeDaemonWorld is the process list, the Discord client and the log of a run
// loop under test.
type fakeDaemonWorld struct {
	// gate, if set, holds every scan open until the test sends to it.
	gate chan struct{}
	// connect, if set, holds the connection to Discord open until it is closed.
	connect chan struct{}
	// write, if set, holds the first write to Discord open until it is closed.
	write chan struct{}
	// answer, if set, is what Discord says to each write.
	answer func(presence.Activity) error

	mu        sync.Mutex
	logged    bytes.Buffer
	processes []detector.Process
	scans     int
	published []presence.Activity
	// shown is what Discord showed, in order: a tool name, or "" once cleared.
	shown []string
}

func (w *fakeDaemonWorld) List() ([]detector.Process, error) {
	w.mu.Lock()
	w.scans++
	processes := slices.Clone(w.processes)
	w.mu.Unlock()
	if w.gate != nil {
		<-w.gate
	}
	return processes, nil
}

func (w *fakeDaemonWorld) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.logged.Write(p)
}

func (w *fakeDaemonWorld) log() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.logged.String()
}

func (w *fakeDaemonWorld) Login(string) error {
	if w.connect != nil {
		<-w.connect
	}
	return nil
}
func (w *fakeDaemonWorld) Logout() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shown = append(w.shown, "")
	return nil
}
func (w *fakeDaemonWorld) SetActivity(activity presence.Activity) error {
	w.mu.Lock()
	w.published = append(w.published, activity)
	w.mu.Unlock()
	if w.write != nil {
		<-w.write
	}
	if w.answer != nil {
		if err := w.answer(activity); err != nil {
			return err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shown = append(w.shown, activity.Name)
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

// shownSince returns what Discord showed after the first n changes.
func (w *fakeDaemonWorld) shownSince(n int) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.shown[n:])
}

// startRunLoop runs the daemon loop over world in isolated state. The returned
// stop shuts the loop down and gives back its verbose log.
func startRunLoop(t *testing.T, world *fakeDaemonWorld, configText string, restart *updateRestart) (*config.Manager, string, func() string) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := config.NewManagerPath(configPath)
	return manager, configPath, startRunLoopWith(t, world, manager, restart)
}

// startRunLoopWith is startRunLoop for a manager that the test made.
func startRunLoopWith(t *testing.T, world *fakeDaemonWorld, manager *config.Manager, restart *updateRestart) func() string {
	t.Helper()
	// Not t.TempDir: the discord.json publisher can write once more after run returns.
	state, err := os.MkdirTemp(os.Getenv("TERMP_TEST_ROOT"), "state")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("LOCALAPPDATA", state)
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
	newDaemonLister = func() detector.ProcessLister { return world }
	newDiscordClient = func() presence.Client { return world }
	verbose = true
	log.SetOutput(world)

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
		return world.log()
	})
	t.Cleanup(func() { stop() })
	return stop
}

func reloadConfig(t *testing.T, manager *config.Manager, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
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
	eventually(t, "the first publication", func() bool { _, published := world.counts(); return published > 0 })
	started := savedAnchors(t)["claude-code"]
	if started.IsZero() {
		t.Fatal("precondition: the running tool has no saved start time")
	}
	eventually(t, "the change to be old", func() bool { restart.refreshDone(); return !restart.safeNow() })

	reloadConfig(t, manager, configPath, off)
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
	reloadConfig(t, manager, configPath, on)
	eventually(t, "both tools to be saved", func() bool { return len(savedAnchors(t)) == 2 })
	// The detector saves before the loop takes the detection and counts its tools.
	eventually(t, "the loop to take the detection", func() bool { return strings.Count(world.log(), "scan result: featured=") == 2 })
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

// TestPresenceOffDropsDetectionInFlight turns presence off while a scan that
// finds a tool is still open: the loop must drop what that scan detects (#953).
func TestPresenceOffDropsDetectionInFlight(t *testing.T) {
	reloadDropsDetectionInFlight(t, "enabled = false\nscan_interval = \"1h\"\n")
}

// TestToolRemovedDropsDetectionInFlight: the same when the reload only makes the
// tool match nothing (#981).
func TestToolRemovedDropsDetectionInFlight(t *testing.T) {
	reloadDropsDetectionInFlight(t, `enabled = true
scan_interval = "1h"
[[custom_tools]]
id = "claude-code"
display_name = "Claude Code"
match = { name = "no-such-command" }
image_key = "claude-code"
`)
}

func reloadDropsDetectionInFlight(t *testing.T, off string) {
	// Only reloads scan, so every "on" makes exactly one scan.
	const on = "enabled = true\nscan_interval = \"1h\"\n"
	// After the release the detector picks at random between handing over the
	// detection and taking the reload. Only the first tests the loop, so a
	// missing guard goes unseen with a chance of 1 in 2^20.
	const toggles = 20
	world := &fakeDaemonWorld{gate: make(chan struct{})}
	world.startTool(101, "claude")
	manager, configPath, stop := startRunLoop(t, world, "enabled = false\nscan_interval = \"1h\"\n", nil)
	reload := func(text string) {
		t.Helper()
		reloadConfig(t, manager, configPath, text)
		eventually(t, "the loop to take the reload", func() bool { return len(manager.Reloads()) == 0 })
	}
	for n := 1; n <= toggles; n++ {
		reload(on)
		reload(off) // The loop now waits for the detector, which is in the held scan.
		eventually(t, "the held scan", func() bool {
			select {
			case world.gate <- struct{}{}:
				return true
			default:
				return false
			}
		})
		// The detector's channel holds one detection, so the tool's is out of it.
		eventually(t, "the detection to be handled", func() bool {
			select {
			case world.gate <- struct{}{}: // the scan of "off", if that scans
			default:
			}
			return strings.Count(world.log(), "detection emitted: none") == n
		})
	}
	logged := stop()

	if found := strings.Count(logged, "detection candidate changed: featured=claude-code"); found != toggles {
		t.Fatalf("precondition: %d scans found the tool, want %d", found, toggles)
	}
	// Presence is off before the first reload and after every second one.
	for i, part := range strings.Split(logged, "config reloaded") {
		if i%2 == 0 && strings.Contains(part, "claude") {
			t.Errorf("the log names the tool after toggle %d turned presence off:\n%s", i/2, part)
		}
	}
	if got := readState(t, usagepkg.StatePath()); strings.Contains(got, "claude") {
		t.Errorf("usage.json names the tool:\n%s", got)
	}
	if got := readState(t, detector.EpisodeStatePath()); strings.Contains(got, "claude") {
		t.Errorf("presence.json names the tool:\n%s", got)
	}
}

// TestPresenceOffDuringSlowConnectSendsNothing turns presence off while the
// daemon waits for Discord: the update it was connecting for must not be sent or
// logged afterwards, nor one that came in between (#975).
func TestPresenceOffDuringSlowConnectSendsNothing(t *testing.T) {
	const on, off = "enabled = true\nscan_interval = \"10ms\"\n", "enabled = false\nscan_interval = \"10ms\"\n"
	for _, another := range []bool{false, true} {
		t.Run(fmt.Sprintf("another tool starts first=%t", another), func(t *testing.T) {
			world := &fakeDaemonWorld{connect: make(chan struct{})}
			release := sync.OnceFunc(func() { close(world.connect) })
			world.startTool(101, "claude")
			world.startTool(102, "codex")
			manager, configPath, stop := startRunLoop(t, world, on, nil)
			t.Cleanup(release) // runs before the loop is stopped, which waits for it
			eventually(t, "the connect attempt", func() bool { return strings.Contains(world.log(), "presence connect attempt") })
			if another {
				world.startTool(103, "gemini")
				eventually(t, "the third tool", func() bool { return strings.Count(world.log(), "scan result: featured=") == 2 })
			}

			reloadConfig(t, manager, configPath, off)
			// A daemon stuck behind Discord never gets there, and fails below.
			reached := func(ok func() bool) {
				for deadline := time.Now().Add(5 * time.Second); !ok() && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				}
			}
			reached(func() bool { return strings.Contains(world.log(), "scan result: none") })
			// Taking one more reload proves the loop has handed over the clear.
			reloadConfig(t, manager, configPath, off+"[display]\nelapsed_timer = false\n")
			reached(func() bool { return len(manager.Reloads()) == 0 })
			release()
			eventually(t, "the clear", func() bool { return strings.Contains(world.log(), "presence clear") })
			logged := stop()

			if _, published := world.counts(); published != 0 {
				t.Errorf("%d activities were sent after presence went off, want none: %+v", published, world.published)
			}
			_, after, reloaded := strings.Cut(logged, "config reloaded")
			if !reloaded {
				t.Fatalf("precondition: the reload was not applied:\n%s", logged)
			}
			for _, name := range []string{"presence push", "claude", "codex", "gemini"} {
				if strings.Contains(strings.ToLower(after), name) {
					t.Errorf("the log says %q after presence went off:\n%s", name, after)
				}
			}
		})
	}
}

// startThenTurnOff runs the loop with one tool open and turns presence off once
// the tool is saved. It returns the tool's saved start time.
func startThenTurnOff(t *testing.T, world *fakeDaemonWorld) (started time.Time, turnOn func(), stop func() string) {
	t.Helper()
	const on, off = "enabled = true\nscan_interval = \"10ms\"\n", "enabled = false\nscan_interval = \"10ms\"\n"
	world.startTool(101, "claude")
	manager, configPath, stop := startRunLoop(t, world, on, nil)
	eventually(t, "the first publication", func() bool { _, published := world.counts(); return published > 0 })
	started = savedAnchors(t)["claude-code"]
	if started.IsZero() {
		t.Fatal("precondition: the running tool has no saved start time")
	}
	reloadConfig(t, manager, configPath, off)
	eventually(t, "the reload to be applied", func() bool { return strings.Contains(world.log(), "config reloaded") })
	if anchors := savedAnchors(t); len(anchors) != 0 {
		t.Fatalf("precondition: turning presence off left %v in presence.json", slices.Collect(maps.Keys(anchors)))
	}
	return started, func() { reloadConfig(t, manager, configPath, on) }, stop
}

// TestShutdownWhilePresenceIsOffSavesNoEpisodes: the start times kept in memory
// while presence is off must not be written when the daemon stops (#953).
func TestShutdownWhilePresenceIsOffSavesNoEpisodes(t *testing.T) {
	_, _, stop := startThenTurnOff(t, &fakeDaemonWorld{})
	stop()
	if anchors := savedAnchors(t); len(anchors) != 0 {
		t.Errorf("presence.json names %v after a shutdown with presence off", slices.Collect(maps.Keys(anchors)))
	}
}

// TestPresenceBackOnSavesEpisodesAgain: the first scan after presence returns
// saves a tool that ran the whole time, so a later daemon can resume it (#953).
func TestPresenceBackOnSavesEpisodesAgain(t *testing.T) {
	world := &fakeDaemonWorld{}
	started, turnOn, _ := startThenTurnOff(t, world)
	before, _ := world.counts()
	turnOn()
	// The second scan starts after the first has saved.
	eventually(t, "two scans", func() bool { scans, _ := world.counts(); return scans >= before+2 })
	if got := savedAnchors(t)["claude-code"]; !got.Equal(started) {
		t.Errorf("saved start time after off and on = %v, want %v", got, started)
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
	withoutAutostart(t)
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
