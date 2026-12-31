package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

// TestOneShotDetectionSkipsDisabledTools proves status and watch --once honor
// per-tool enabled = false like the daemon does, instead of featuring the
// disabled tool (issue #637).
func TestOneShotDetectionSkipsDisabledTools(t *testing.T) {
	configHome := withTermpConfigHome(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(t.TempDir(), "no-such-socket"))
	if err := os.MkdirAll(filepath.Join(configHome, "termp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "termp", "config.toml"), []byte("enabled = true\n[tools.nano]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Minute)
	restore := newOneShotLister
	newOneShotLister = func() detector.ProcessLister {
		return watchTestLister{processes: []detector.Process{
			{Pid: 101, Name: "nano", CreateTime: started, Owned: true, TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"}},
			{Pid: 102, Name: "htop", CreateTime: started, Owned: true, TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys002"}},
		}}
	}
	t.Cleanup(func() { newOneShotLister = restore })

	card, _, err := watchSnapshot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(card, "idle") || !strings.Contains(card, "htop") {
		t.Errorf("watch --once card does not feature htop:\n%s", card)
	}

	withoutAutostart(t)
	out, err := captureStdout(t, func() error { return status(nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Detected tool  htop") {
		t.Fatalf("status does not name htop as the detected tool:\n%s", out)
	}
}

// TestWatchElapsedMatchesPayload proves that the card of watch --once and of the live view
// has an elapsed line exactly when the payload has a start timestamp (issue #906).
func TestWatchElapsedMatchesPayload(t *testing.T) {
	configHome := withTermpConfigHome(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(t.TempDir(), "no-such-socket"))
	configPath := filepath.Join(configHome, "termp", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}

	reg, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	created := now.Add(-2 * time.Hour)
	htop := detector.Process{Pid: 101, Name: "htop", CreateTime: created, Owned: true, TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"}}
	var processes []detector.Process
	restore := newOneShotLister
	newOneShotLister = func() detector.ProcessLister { return watchTestLister{processes: processes} }
	t.Cleanup(func() { newOneShotLister = restore })

	starts := []struct {
		name  string
		saved time.Time // zero: nothing saved
		want  string
	}{
		{"nothing saved", time.Time{}, "0:00"},
		{"saved before now", now.Add(-754 * time.Second), "12:34"},
		{"saved at now", now, "0:00"},
		{"saved after now", now.Add(time.Hour), "0:00"},
	}
	settings := []struct {
		name, toml string
		timer      bool
	}{
		{"defaults", "", true},
		{"tool_name off", "[display]\ntool_name = false\n", true},
		{"elapsed_timer off", "[display]\nelapsed_timer = false\n", false},
		{"elapsed_timer off for the tool", "[tools.htop]\nelapsed_timer = false\n", false},
		{"elapsed_timer on for the tool", "[display]\nelapsed_timer = false\n[tools.htop]\nelapsed_timer = true\n", true},
		{"tool disabled", "[tools.htop]\nenabled = false\n", false},
		{"presence off", "enabled = false\n", false},
	}
	for _, start := range starts {
		for _, setting := range settings {
			for _, running := range []bool{true, false} {
				name := start.name + "/" + setting.name + "/running"
				processes = []detector.Process{htop}
				if !running {
					name = start.name + "/" + setting.name + "/not running"
					processes = nil
				}
				t.Run(name, func(t *testing.T) {
					if err := os.WriteFile(configPath, []byte(setting.toml), 0o600); err != nil {
						t.Fatal(err)
					}
					statePath := detector.EpisodeStatePath()
					if err := os.RemoveAll(filepath.Dir(statePath)); err != nil {
						t.Fatal(err)
					}
					if !start.saved.IsZero() {
						store := detector.NewEpisodeStore()
						store.Episodes[detector.EpisodeKey("htop", htop.Pid, created)] = detector.Episode{PresentSince: start.saved}
						if err := detector.SaveEpisodeStore(statePath, store); err != nil {
							t.Fatal(err)
						}
					}
					savedState, _ := os.ReadFile(statePath)

					card, _, err := watchSnapshot(now)
					if err != nil {
						t.Fatal(err)
					}
					cfg, _, err := config.LoadReadOnly()
					if err != nil {
						t.Fatal(err)
					}
					detection, err := detector.ActiveDetectionWithPresence(reg, newOneShotLister(), detectorConfig(cfg))
					if err != nil {
						t.Fatal(err)
					}
					activity := buildActivity(cfg, detection, "Working")
					sent := presence.PublishedActivity(activity)
					live, _ := tui.NewWatchModelWithClock(func() time.Time { return now }).Update(tui.ActivityMsg{Activity: activity})

					hasStart := sent != nil && sent.StartTimestamp != nil
					if want := setting.timer && running; hasStart != want {
						t.Fatalf("payload has a start timestamp = %v, want %v", hasStart, want)
					}
					want := ""
					if hasStart {
						want = start.want
					}
					for view, text := range map[string]string{"watch --once": card, "live watch": live.View()} {
						got := ""
						if _, rest, ok := strings.Cut(text, "elapsed: "); ok {
							got = strings.Fields(rest)[0]
						}
						if got != want {
							t.Errorf("%s: elapsed = %q, want %q (payload has a start timestamp: %v)", view, got, want, hasStart)
						}
					}
					if after, _ := os.ReadFile(statePath); string(after) != string(savedState) {
						t.Errorf("watch --once changed the saved state: %q, want %q", after, savedState)
					}
				})
			}
		}
	}
}
