package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

const hideCodex = "enabled = true\n[tools.codex-cli]\nenabled = false\n"

// liveWatch is the real live preview, without a terminal, on a machine that runs Claude Code
// and Codex.
type liveWatch struct {
	world fakeDaemonWorld // the process list and the log
	quit  func()          // presses q and waits for the end

	mu      sync.Mutex
	shown   tui.WatchModel
	reloads int // config changes and errors that reached the view
}

func startLiveWatch(t *testing.T, configPath string, retryInterval time.Duration) *liveWatch {
	t.Helper()
	w := &liveWatch{}
	w.world.startTool(1, "claude")
	w.world.startTool(2, "codex")
	// Codex is the newer one also where the clock is too coarse to tell the two calls apart.
	w.world.processes[0].CreateTime = w.world.processes[1].CreateTime.Add(-time.Minute)
	oldLog := log.Writer()
	log.SetOutput(&w.world)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	input, keys := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- watchLive(context.Background(), configPath, &w.world, retryInterval,
			tea.WithInput(input), tea.WithOutput(io.Discard),
			tea.WithFilter(func(model tea.Model, msg tea.Msg) tea.Msg {
				w.mu.Lock()
				defer w.mu.Unlock()
				w.shown = model.(tui.WatchModel)
				if _, ok := msg.(tui.WarningMsg); ok {
					w.reloads++
				}
				return msg
			}))
	}()
	w.quit = sync.OnceFunc(func() {
		defer keys.Close()
		if _, err := io.WriteString(keys, "q"); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("watchLive() error = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the preview did not end after q")
		}
	})
	t.Cleanup(w.quit)
	return w
}

// wait returns once the card names tool ("" is the empty card) and the load failure banner is
// there or not. The view is seen at the next message, at the latest the tick a second later.
func (w *liveWatch) wait(t *testing.T, when, tool string, banner bool) {
	t.Helper()
	var name string
	var bannerShown bool
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		w.mu.Lock()
		shown := w.shown
		w.mu.Unlock()
		name = ""
		if activity := shown.CurrentActivity(); activity != nil {
			name = activity.Name
		}
		view := shown.View()
		bannerShown = strings.Contains(view, "config load failed")
		if strings.Contains(view, "termp watch") && name == tool && bannerShown == banner {
			return
		}
	}
	t.Fatalf("%s: the card shows %q (banner %t), want %q (banner %t)", when, name, bannerShown, tool, banner)
}

// goroutinesIn counts the goroutines with function in their stack. It reads the profile, which
// groups equal stacks: thousands of goroutines are too many for a runtime.Stack buffer.
func goroutinesIn(function string) int {
	var stacks strings.Builder
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
	_, groups, _ := strings.Cut(stacks.String(), "\n") // the line with the total
	total := 0
	for _, group := range strings.Split(groups, "\n\n") {
		if strings.Contains(group, function) {
			var count int
			_, _ = fmt.Sscan(group, &count)
			total += count
		}
	}
	return total
}

func retryingConfigWatch() bool {
	return goroutinesIn("termp.retryConfigWatch+") > 0
}

func writeWatchConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustDo(t *testing.T, errs ...error) {
	t.Helper()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// The preview follows the config once its folder is repaired, as the daemon does (#1066).
func TestWatchRecoversOnceConfigFolderIsRepaired(t *testing.T) {
	const parentMode, folderMode = 0o755, 0o755
	tests := []struct {
		name   string
		modes  bool // the shape needs folder modes that close a folder
		breaks func(t *testing.T, parent, dir, path string)
		tool   string // on the card before the repair
		banner bool
		repair func(t *testing.T, parent, dir, path string)
	}{
		{"folder 0000", true, func(t *testing.T, _, dir, path string) {
			mustDo(t, os.Mkdir(dir, folderMode))
			writeWatchConfig(t, path, hideCodex)
			mustDo(t, os.Chmod(dir, 0))
		}, "", true, func(t *testing.T, _, dir, _ string) {
			mustDo(t, os.Chmod(dir, folderMode))
		}},
		{"folder 0300, edited while closed", true, func(t *testing.T, _, dir, path string) {
			mustDo(t, os.Mkdir(dir, folderMode))
			writeWatchConfig(t, path, "enabled = true\n")
			mustDo(t, os.Chmod(dir, 0o300))
		}, "Codex CLI", false, func(t *testing.T, _, dir, path string) {
			writeWatchConfig(t, path, hideCodex)
			mustDo(t, os.Chmod(dir, folderMode))
		}},
		{"parent 0000", true, func(t *testing.T, parent, dir, path string) {
			mustDo(t, os.Mkdir(dir, folderMode))
			writeWatchConfig(t, path, hideCodex)
			mustDo(t, os.Chmod(parent, 0))
		}, "", true, func(t *testing.T, parent, _, _ string) {
			mustDo(t, os.Chmod(parent, parentMode))
		}},
		{"parent 0500, no folder", true, func(t *testing.T, parent, _, _ string) {
			mustDo(t, os.Chmod(parent, 0o500))
		}, "Codex CLI", false, func(t *testing.T, parent, dir, path string) {
			mustDo(t, os.Chmod(parent, parentMode), os.MkdirAll(dir, folderMode))
			writeWatchConfig(t, path, hideCodex)
		}},
		{"file in place of the folder", false, func(t *testing.T, _, dir, _ string) {
			writeWatchConfig(t, dir, "not a folder")
		}, map[bool]string{true: "Codex CLI"}[runtime.GOOS == "windows"], runtime.GOOS != "windows", // Windows takes the config for a missing one.
			func(t *testing.T, _, dir, path string) {
				mustDo(t, os.Remove(dir), os.MkdirAll(dir, folderMode))
				writeWatchConfig(t, path, hideCodex)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.modes && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("folder modes do not close a folder for this user")
			}
			parent := filepath.Join(t.TempDir(), "config")
			dir := filepath.Join(parent, "termp")
			path := filepath.Join(dir, "config.toml")
			mustDo(t, os.Mkdir(parent, parentMode))
			t.Cleanup(func() {
				_ = os.Chmod(parent, parentMode)
				_ = os.Chmod(dir, folderMode)
			})
			tt.breaks(t, parent, dir, path)

			w := startLiveWatch(t, path, 20*time.Millisecond)
			w.wait(t, "before the repair", tt.tool, tt.banner)
			tt.repair(t, parent, dir, path)
			w.wait(t, "after the repair", "Claude Code", false)
			writeWatchConfig(t, path, "enabled = false\n")
			w.wait(t, "after a later edit", "", false)
			w.quit()
			// Printed before the view opens. Any later line would be written over the view.
			if got := w.world.log(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "config watch disabled: ") {
				t.Errorf("log = %q, want only the line about the first failure", got)
			}
		})
	}
}

func TestWatchStopsRetryingOnExit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "termp")
	writeWatchConfig(t, dir, "not a folder")
	w := startLiveWatch(t, filepath.Join(dir, "config.toml"), time.Hour)
	for deadline := time.Now().Add(10 * time.Second); !retryingConfigWatch(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the config watch is not retried")
		}
	}
	w.quit()
	for deadline := time.Now().Add(5 * time.Second); retryingConfigWatch(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the config watch is still retried after the preview ended")
		}
	}
}

// With a usable folder the first attempt starts the watch: no wait for a retry, no second load.
func TestWatchFollowsUsableFolderFromTheStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeWatchConfig(t, path, "enabled = true\n")
	w := startLiveWatch(t, path, time.Hour)
	w.wait(t, "at start", "Codex CLI", false)
	if retryingConfigWatch() {
		t.Error("the config watch is retried although the folder is usable")
	}
	w.mu.Lock()
	reloads := w.reloads
	w.mu.Unlock()
	if reloads != 0 {
		t.Errorf("%d reloads before any edit, want 0", reloads)
	}
	writeWatchConfig(t, path, hideCodex)
	w.wait(t, "after an edit", "Claude Code", false)
	w.quit()
	if got := w.world.log(); got != "" {
		t.Errorf("log = %q, want nothing", got)
	}
}
