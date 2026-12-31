package main

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	usagepkg "github.com/polter-dev/discord_terminal_presence/internal/usage"
)

const (
	npmMods        = "/home/me/.npm/lib/node_modules/"
	upgradeConfig  = "enabled = true\nscan_interval = \"10ms\"\n"
	customFolder   = "[[custom_tools]]\nid = \"acme\"\ndisplay_name = \"Acme\"\nimage_key = \"acme\"\nmatch = { regex = \"/@acme/tool/bin/acme$\" }\n"
	customExcluded = "[[custom_tools]]\nid = \"acme\"\ndisplay_name = \"Acme\"\nimage_key = \"acme\"\nmatch = { name = \"acme\" }\nexclude = \"/@acme/tool/bin/acme$\"\n"
)

// runProgram makes one program, started by its bare command, the whole process list.
func (w *fakeDaemonWorld) runProgram(name, argv0, exe string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.processes = []detector.Process{{Pid: 5230, Name: name, Argv0: argv0, Argv: []string{argv0},
		Cmdline: argv0, Exe: exe, CreateTime: time.UnixMilli(1798734852180), Owned: true,
		TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/pts/1"}}}
}

// waitScans waits until n more scans have been handled, not only started.
func (w *fakeDaemonWorld) waitScans(t *testing.T, n int) {
	t.Helper()
	before, _ := w.counts()
	eventually(t, "more scans", func() bool { scans, _ := w.counts(); return scans > before+n })
}

func skipWithoutRenames(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("executable paths are not remembered on Windows (#1033)")
	}
}

// TestToolStaysAfterNpmUpgrade replays process records measured on GitHub runners
// during `npm install -g <pkg>@latest`: only the executable path of the running
// program changes (#1033). An empty path is macOS, once the file is deleted.
func TestToolStaysAfterNpmUpgrade(t *testing.T) {
	skipWithoutRenames(t)
	for _, tt := range []struct{ id, name, argv0, exe, retired, config string }{
		{"amp", "amp", "amp", npmMods + "@ampcode/cli/bin/amp", npmMods + "@ampcode/.cli-kGEO4K7y/bin/amp", ""},
		{"grok-build", "grok", "grok", npmMods + "@xai-official/grok/bin/grok-native", npmMods + "@xai-official/.grok-LK21Dv0g/bin/grok-native", ""},
		{"kilo-cli", ".kilo", npmMods + "@kilocode/cli/bin/.kilo", npmMods + "@kilocode/cli/bin/.kilo", npmMods + "@kilocode/.cli-d0r2NA5H/bin/.kilo", ""},
		{"acme", "acme", "acme", npmMods + "@acme/tool/bin/acme", npmMods + "@acme/.tool-a1B2c3D4/bin/acme", customFolder},
	} {
		for _, after := range []struct {
			name  string
			paths []string
		}{
			{"retired", []string{tt.retired}},
			{"empty", []string{""}},
			{"retired then empty", []string{tt.retired, ""}},
		} {
			t.Run(tt.id+" "+after.name, func(t *testing.T) {
				world := &fakeDaemonWorld{}
				world.runProgram(tt.name, tt.argv0, tt.exe)
				_, _, stop := startRunLoop(t, world, upgradeConfig+tt.config, nil)
				eventually(t, "the push to be logged", func() bool { return strings.Contains(world.log(), "presence push") })
				started, mark := savedAnchors(t)[tt.id], len(world.log())
				_, published := world.counts()

				for _, exe := range after.paths {
					world.runProgram(tt.name, tt.argv0, exe)
					world.waitScans(t, 10)
				}
				for _, line := range []string{"scan result", "presence ", "candidate changed", npmMods, "/bin/"} {
					if strings.Contains(world.log()[mark:], line) {
						t.Errorf("the log says %q after the upgrade:\n%s", line, world.log()[mark:])
						break
					}
				}
				if _, now := world.counts(); now != published {
					t.Errorf("%d more activities were sent to Discord, want none", now-published)
				}
				if got, ok := savedAnchors(t)[tt.id]; !ok || !got.Equal(started) {
					t.Errorf("%s: start time = %v (saved %t), want %v", tt.id, got, ok, started)
				}
				stop()
				usage, err := usagepkg.Load(usagepkg.StatePath())
				if err != nil {
					t.Fatal(err)
				}
				if got := usage.Tools[tt.id].Count; got != 1 {
					t.Errorf("usage count = %d, want 1", got)
				}
			})
		}
	}
}

// TestExcludedProgramStaysHiddenAfterItsPathChanges: these are not the tools they
// are named like, which only the path tells (#1033).
func TestExcludedProgramStaysHiddenAfterItsPathChanges(t *testing.T) {
	skipWithoutRenames(t)
	for _, tt := range []struct{ name, exe, after, config string }{
		{"crush", "/home/me/.cargo/bin/crush", "", ""},
		{"fresh", "/home/me/go/bin/fresh", "", ""},
		{"acme", npmMods + "@acme/tool/bin/acme", "", customExcluded},
		{"acme", npmMods + "@acme/tool/bin/acme", npmMods + "@acme/.tool-a1B2c3D4/bin/acme", customExcluded},
	} {
		t.Run(tt.name+" to "+tt.after, func(t *testing.T) {
			world := &fakeDaemonWorld{}
			world.runProgram(tt.name, tt.name, tt.exe)
			_, _, stop := startRunLoop(t, world, upgradeConfig+tt.config, nil)
			world.waitScans(t, 5)
			world.runProgram(tt.name, tt.name, tt.after)
			world.waitScans(t, 10)
			if logged := stop(); strings.Contains(logged, tt.name) {
				t.Errorf("%s was detected:\n%s", tt.name, logged)
			}
			if _, published := world.counts(); published != 0 {
				t.Errorf("%d activities were sent to Discord, want none", published)
			}
		})
	}
}

// TestReloadAppliesAfterPathChanges: a remembered path is only an input to the
// current rules, so a tool the config now forbids leaves, and may come back (#1033).
func TestReloadAppliesAfterPathChanges(t *testing.T) {
	skipWithoutRenames(t)
	for name, forbid := range map[string]string{
		"disabled": "[tools.amp]\nenabled = false\n",
		"excluded": "[[custom_tools]]\nid = \"amp\"\ndisplay_name = \"Amp\"\nimage_key = \"amp\"\nmatch = { name = \"amp\" }\nexclude = \"/@ampcode/cli/\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			world := &fakeDaemonWorld{}
			world.runProgram("amp", "amp", npmMods+"@ampcode/cli/bin/amp")
			manager, path, _ := startRunLoop(t, world, upgradeConfig, nil)
			results := func(want string, n int) func() bool {
				return func() bool { return strings.Count(world.log(), "scan result: "+want) == n }
			}
			eventually(t, "Amp", results("featured=amp", 1))
			world.runProgram("amp", "amp", "")
			world.waitScans(t, 10)
			reloadConfig(t, manager, path, upgradeConfig+forbid)
			eventually(t, "Amp to leave", results("none", 1))
			world.waitScans(t, 10)
			if !results("featured=amp", 1)() {
				t.Fatalf("a forbidden tool was detected:\n%s", world.log())
			}
			reloadConfig(t, manager, path, upgradeConfig)
			eventually(t, "Amp to return", results("featured=amp", 2))
		})
	}
}
