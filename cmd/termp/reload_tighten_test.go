package main

import (
	"encoding/json"
	"log"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
)

// reloadHook writes the log to world and calls reloaded while the daemon loop
// is still writing "config reloaded".
type reloadHook struct {
	world    *fakeDaemonWorld
	reloaded func()
}

func (h reloadHook) Write(p []byte) (int, error) {
	n, err := h.world.Write(p)
	if strings.Contains(string(p), "config reloaded") {
		h.reloaded()
	}
	return n, err
}

// TestReloadTightensBeforeItIsLogged connects to Discord at the moment "config
// reloaded" is logged, with the detector's next scan held open: what the new
// config hides must not be sent any more (#981).
func TestReloadTightensBeforeItIsLogged(t *testing.T) {
	const on = `enabled = true
scan_interval = "1h"
pin = "acme"
details_format = "Using {tool}"
[display]
tool_name = true
elapsed_timer = true
small_image = true
collection = true
buttons = true
[privacy]
show_directory = true
directory_basename_only = false
[cta]
enabled = true
[tools.acme]
enabled = true
[tools.codex-cli]
enabled = true
[[custom_tools]]
id = "acme"
display_name = "Acme"
match = { name = "acme" }
image_key = "acme"
`
	off := strings.Replace(on, "enabled = true", "enabled = false", 1)
	const editor = `[[custom_tools]]
id = "editor"
display_name = "Editor"
match = { name = "acme" }
image_key = "editor"
priority = 1000
`
	const acme, codex = `"Name":"Acme"`, `"Name":"Codex CLI"`
	for _, tc := range []struct {
		name, old, new string
		hidden         string // was shown before the reload
		// scans: the reload has a next scan to hold. Without one the loop is held.
		scans bool
		// sent is part of the only activity sent. Without one, presence is cleared.
		cleared bool
		sent    string
	}{
		{"featured tool disabled", "[tools.acme]\nenabled = true", "[tools.acme]\nenabled = false", acme, true, false, codex},
		{"featured tool removed", on[strings.Index(on, "[[custom"):], "", acme, true, false, codex},
		{"featured tool excluded", `image_key = "acme"`, "image_key = \"acme\"\nexclude = \"acme\"", acme, true, false, codex},
		{"featured tool matched by another entry", "[[custom_tools]]", editor + "[[custom_tools]]", acme, true, false, codex},
		{"featured tool renamed", `display_name = "Acme"`, `display_name = "Editor"`, acme, true, false, `"Name":"Editor"`},
		{"pin moved", `pin = "acme"`, `pin = "codex-cli"`, acme, true, false, codex},
		{"pin moved to a tool with tool_name off", on, strings.NewReplacer(`pin = "acme"`, `pin = "codex-cli"`, "[tools.codex-cli]", "[tools.codex-cli]\ntool_name = false").Replace(on), "Codex", true, false, `"Name":"Terminal Presence"`},
		{"pin moved and featured tool disabled", on, strings.NewReplacer(`pin = "acme"`, `pin = "codex-cli"`, "[tools.acme]\nenabled = true", "[tools.acme]\nenabled = false").Replace(on), "Acme", true, false, codex},
		{"presence off", on, off, acme, false, true, ""},
		{"other tool disabled", "[tools.codex-cli]\nenabled = true", "[tools.codex-cli]\nenabled = false", "Codex", true, false, acme},
		{"other tool_name off", "[tools.codex-cli]", "[tools.codex-cli]\ntool_name = false", "Codex", false, false, acme},
		{"tool_name off", "tool_name = true", "tool_name = false", acme, false, false, `"Name":"Terminal Presence"`},
		{"tool_name off with a new scan interval", "\"1h\"\npin = \"acme\"\ndetails_format = \"Using {tool}\"\n[display]\ntool_name = true", "\"2h\"\npin = \"acme\"\n[display]\ntool_name = false", acme, true, false, `"Name":"Terminal Presence"`},
		{"elapsed_timer off", "elapsed_timer = true", "elapsed_timer = false", `"StartTimestamp":"`, false, false, acme},
		{"small_image off", "small_image = true", "small_image = false", `"Text":"Codex CLI"`, false, false, acme},
		{"collection off", "collection = true", "collection = false", "With Codex CLI", false, false, acme},
		{"buttons off", "buttons = true", "buttons = false", "What is this?", false, false, acme},
		{"cta off", "[cta]\nenabled = true", "[cta]\nenabled = false", "What is this?", false, false, acme},
		{"show_directory off", "show_directory = true", "show_directory = false", "secret", false, false, acme},
		{"directory_allowlist set", "show_directory = true", "show_directory = true\ndirectory_allowlist = ['~/none']", "secret", false, false, acme},
		{"directory_basename_only on", "basename_only = false", "basename_only = true", "client", false, false, "secret"},
		{"nothing shown changes", `"1h"`, "\"2h\"\nidle_clear_timeout = \"30m\"", "", true, false, acme},
		{"unrelated custom tool added", "[[custom_tools]]", strings.Replace(editor, `"acme"`, `"other"`, 1) + "[[custom_tools]]", "", true, false, acme},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := &fakeDaemonWorld{gate: make(chan struct{}), connect: make(chan struct{})}
			release := sync.OnceFunc(func() { close(world.connect) })
			finishScans := sync.OnceFunc(func() { close(world.gate) })
			for i, name := range []string{"acme", "codex"} {
				world.processes = append(world.processes, detector.Process{
					Pid: int32(101 + i), Name: name, Cwd: filepath.Join(t.TempDir(), "client", "secret"),
					CreateTime: time.Now().Add(-time.Minute), Owned: true,
					TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"},
				})
			}
			// Every reload that scans makes exactly one scan, without debounce.
			manager, configPath, stop := startRunLoop(t, world, off, nil)
			t.Cleanup(func() { release(); finishScans() }) // the loop waits for both to stop
			reloadConfig(t, manager, configPath, on)
			world.gate <- struct{}{}
			eventually(t, "the connect attempt", func() bool { return strings.Contains(world.log(), "presence connect attempt") })

			sent := func() (sent []string) {
				world.mu.Lock()
				defer world.mu.Unlock()
				for _, activity := range world.published {
					text, err := json.Marshal(activity)
					if err != nil {
						t.Error(err)
					}
					sent = append(sent, string(text))
				}
				return sent
			}
			log.SetOutput(reloadHook{world, func() {
				release()
				if tc.scans {
					return
				}
				// Hold the loop until something is sent. A clear gives no sign from
				// in here, so the old activity gets this long to appear.
				for deadline := time.Now().Add(200 * time.Millisecond); len(sent()) == 0 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				}
			}})
			if strings.Count(on, tc.old) != 1 {
				t.Fatalf("precondition: %q is not in the config once", tc.old)
			}
			started := savedAnchors(t)
			start := len(world.log())
			reloadConfig(t, manager, configPath, strings.Replace(on, tc.old, tc.new, 1))
			eventually(t, "the writer to act", func() bool {
				logged := world.log()[start:]
				return strings.Contains(logged, "presence clear") || strings.Contains(logged, "presence push:")
			})
			if !tc.cleared && strings.Contains(world.log()[start:], "presence clear") {
				t.Fatal("the reload cleared presence, want no clear")
			}
			if got := sent(); tc.cleared && len(got) != 0 {
				t.Errorf("sent before the next scan: %s, want nothing", got)
			}
			finishScans()
			if tc.sent != "" {
				eventually(t, "an activity", func() bool { return len(sent()) != 0 })
			}
			logged := stop()[start:]

			for _, activity := range sent() {
				if tc.hidden != "" && strings.Contains(activity, tc.hidden) {
					t.Errorf("sent %s after the reload hid %s", activity, tc.hidden)
				}
				var times struct{ StartTimestamp *time.Time }
				if err := json.Unmarshal([]byte(activity), &times); err != nil {
					t.Fatal(err)
				}
				id := "acme"
				if tc.sent == codex {
					id = "codex-cli"
				}
				if at := times.StartTimestamp; at != nil && !strings.Contains(activity, `"Key":"editor"`) && !at.Equal(started[id]) {
					t.Errorf("start time = %v, want %v as before the reload", at, started[id])
				}
				if tc.sent == "" || !strings.Contains(activity, tc.sent) {
					t.Errorf("sent %s, want %q in it", activity, tc.sent)
				}
			}
			if cleared := strings.Contains(logged, "presence clear"); cleared != tc.cleared {
				t.Errorf("cleared = %t, want %t:\n%s", cleared, tc.cleared, logged)
			}
		})
	}
}

// TestReloadWithNothingShownClearsOnce: a reload that rescans and changes
// nothing shown leaves the clear to the scan it forces.
func TestReloadWithNothingShownClearsOnce(t *testing.T) {
	const config = "enabled = true\nscan_interval = \"1h\"\n"
	world := &fakeDaemonWorld{gate: make(chan struct{})}
	finishScans := sync.OnceFunc(func() { close(world.gate) })
	manager, configPath, stop := startRunLoop(t, world, "enabled = false\nscan_interval = \"1h\"\n", nil)
	t.Cleanup(finishScans)
	reloadConfig(t, manager, configPath, config)
	world.gate <- struct{}{}
	eventually(t, "the first clear", func() bool { return strings.Contains(world.log(), "presence clear") })

	start := len(world.log())
	reloadConfig(t, manager, configPath, config+"idle_clear_timeout = \"30m\"\n")
	eventually(t, "the reload", func() bool { return strings.Contains(world.log()[start:], "config reloaded") })
	finishScans()
	eventually(t, "the next scan", func() bool { return strings.Contains(world.log()[start:], "scan result: none") })
	eventually(t, "its clear", func() bool { return strings.Contains(world.log()[start:], "presence clear") })
	before, _, _ := strings.Cut(stop()[start:], "scan result: none")
	if strings.Contains(before, "presence clear") {
		t.Errorf("cleared before the next scan:\n%s", before)
	}
}

// TestReloadClearsOnlyWhatIsShown: Discord keeps showing a tool until the next
// allowed write, so a reload makes the writer clear it as soon as no call to
// Discord is open if that tool is now forbidden, and leaves it if only a newer,
// not yet shown one is.
func TestReloadClearsOnlyWhatIsShown(t *testing.T) {
	const on = "enabled = true\nscan_interval = \"1h\"\n"
	acme := func(id, more string) string {
		return on + "pin = \"" + id + "\"\n[[custom_tools]]\nid = \"" + id + "\"\ndisplay_name = \"Acme\"\nmatch = { name = \"acme\" }\nimage_key = \"acme\"\n" + more
	}
	pinCodex := strings.Replace(acme("acme", ""), `pin = "acme"`, `pin = "codex-cli"`, 1)
	const acmeOff, codexOff = "[tools.acme]\nenabled = false\n", "[tools.codex-cli]\nenabled = false\n"
	const plain = "[display]\ncollection = false\nsmall_image = false\n"
	for _, tc := range []struct {
		name    string
		configs []string // Codex CLI is shown under the first one
		slow    bool     // its write is still open when the others arrive
		cleared bool
	}{
		{"tool added and pinned, then undone", []string{on, acme("acme", ""), on}, false, false},
		{"tool added and pinned, then its id corrected", []string{on, acme("acme", ""), acme("acme-2", "")}, false, false},
		{"other tool pinned, then disabled", []string{pinCodex, acme("acme", ""), acme("acme", acmeOff)}, false, false},
		{"tool enabled and pinned, then undone", []string{pinCodex + acmeOff, acme("acme", ""), pinCodex + acmeOff}, false, false},
		{"shown tool disabled", []string{pinCodex, pinCodex + codexOff}, false, true},
		{"other tool pinned, then shown tool disabled", []string{pinCodex, acme("acme", ""), acme("acme", codexOff)}, false, true},
		{"the same without other tools shown", []string{pinCodex + plain, acme("acme", plain), acme("acme", plain+codexOff)}, false, true},
		{"tool being sent is disabled", []string{pinCodex, pinCodex + codexOff}, true, true},
		{"tool being sent is disabled after a pin", []string{pinCodex, acme("acme", ""), acme("acme", codexOff)}, true, true},
		{"tool being sent stays allowed", []string{pinCodex, acme("acme", ""), acme("acme", acmeOff)}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := &fakeDaemonWorld{}
			land := func() {}
			if tc.slow {
				world.write = make(chan struct{})
				land = sync.OnceFunc(func() { close(world.write) })
			}
			world.startTool(101, "codex")
			world.startTool(102, "acme")
			manager, configPath, stop := startRunLoop(t, world, strings.Replace(tc.configs[0], "enabled = true", "enabled = false", 1), nil)
			t.Cleanup(land) // runs before the loop is stopped, which waits for it
			var start int
			for i, text := range tc.configs {
				start = len(world.log())
				reloadConfig(t, manager, configPath, text)
				eventually(t, "the scan after the reload", func() bool { return strings.Contains(world.log()[start:], "scan result: ") })
				if i == 0 {
					eventually(t, "the first activity", func() bool { _, published := world.counts(); return published == 1 })
					if !tc.slow {
						eventually(t, "its log line", func() bool { return strings.Contains(world.log(), "presence push:") })
					}
				}
			}
			land()
			if tc.cleared {
				eventually(t, "the clear", func() bool { return strings.Contains(world.log()[start:], "presence clear") })
			}
			logged := stop()
			logged = logged[strings.Index(logged, "scan result: featured=codex-cli"):]
			if len(world.published) != 1 || world.published[0].Name != "Codex CLI" {
				t.Fatalf("precondition: sent %+v, want only Codex CLI", world.published)
			}
			if got := strings.Count(logged, "presence clear"); got > 1 || (got == 1) != tc.cleared {
				t.Errorf("%d clears, want cleared = %t:\n%s", got, tc.cleared, logged)
			}
			if tc.slow && strings.Contains(logged, "presence push") {
				t.Errorf("the log names the superseded activity:\n%s", logged)
			}
		})
	}
}

// TestQuitToolIsReleased: the loop keeps what a shown tool was matched from for
// the next reload. Once the tool has quit and presence is cleared, nothing may
// hold its arguments any more, also if no detection or reload ever follows (#981).
func TestQuitToolIsReleased(t *testing.T) {
	const on = "enabled = true\nscan_interval = \"1h\"\n"
	world := &fakeDaemonWorld{}
	world.startTool(101, "codex")
	var released atomic.Bool
	func() {
		argv := []string{"codex", "--secret"}
		runtime.AddCleanup(&argv[0], func(released *atomic.Bool) { released.Store(true) }, &released)
		world.processes[0].Argv = argv
	}()
	manager, configPath, _ := startRunLoop(t, world, strings.Replace(on, "true", "false", 1), nil)
	reloadConfig(t, manager, configPath, on)
	eventually(t, "the tool to be shown", func() bool { return strings.Contains(world.log(), "presence push:") })

	world.mu.Lock()
	world.processes = nil // the tool quits
	world.mu.Unlock()
	start := len(world.log())
	reloadConfig(t, manager, configPath, on+"idle_clear_timeout = \"30m\"\n") // only a reload scans
	eventually(t, "the clear", func() bool { return strings.Contains(world.log()[start:], "presence clear") })
	eventually(t, "the arguments of the tool that quit to be released", func() bool {
		runtime.GC()
		return released.Load()
	})
}

// writeSpacing replaces the 15 s between two writes. With 0 the writer writes at
// once, as when the last accepted write is more than 15 s old.
func writeSpacing(t *testing.T, interval time.Duration) {
	old := daemonWriterOptions
	daemonWriterOptions = []presence.WriterOption{presence.WithMinWriteInterval(interval)}
	t.Cleanup(func() { daemonWriterOptions = old })
}

// refusal is an error the writer takes for a permanent one, like code 4000.
func refusal() error {
	return new(presence.RichClient).SetActivity(presence.Activity{LargeImage: presence.Image{URL: "no URL"}})
}

const acmeTool = `[[custom_tools]]
id = "acme"
display_name = "Acme"
match = { name = "acme" }
image_key = "acme"
`

// TestReloadShowsAllowedToolAfterRefusedWrite: Discord refuses the write of
// Acme, so it still shows Codex CLI, which a reload forbade during that write.
// A display-only reload then replaces Codex CLI. It scans nothing, so it must
// also show Acme itself, and presence must not end empty (#1048).
func TestReloadShowsAllowedToolAfterRefusedWrite(t *testing.T) {
	const on = `enabled = true
scan_interval = "1h"
pin = "acme"
[display]
collection = false
small_image = false
` + acmeTool
	const codexOff = on + "[tools.codex-cli]\nenabled = false\n"
	// Holds back the first write of Acme, so that the loop has seen Codex CLI shown.
	writeSpacing(t, 300*time.Millisecond)
	writing, refused, applied := make(chan struct{}), make(chan struct{}), make(chan struct{})
	refuse := sync.OnceFunc(func() { close(refused) })
	accept := sync.OnceFunc(func() { close(applied) })
	var writes atomic.Int32
	world := &fakeDaemonWorld{gate: make(chan struct{}), answer: func(activity presence.Activity) error {
		if activity.Name != "Acme" {
			return nil
		}
		if writes.Add(1) > 1 {
			<-applied
			return nil
		}
		close(writing)
		<-refused
		return refusal()
	}}
	finishScans := sync.OnceFunc(func() { close(world.gate) })
	world.startTool(101, "codex")
	manager, configPath, stop := startRunLoop(t, world, strings.Replace(on, "true", "false", 1), nil)
	t.Cleanup(func() { refuse(); accept(); finishScans() }) // the loop waits for these to stop
	reloadConfig(t, manager, configPath, on)
	world.gate <- struct{}{}
	eventually(t, "Codex CLI", func() bool { return slices.Equal(world.shownSince(0), []string{"Codex CLI"}) })

	world.startTool(102, "acme")
	reloadConfig(t, manager, configPath, strings.Replace(on, `"1h"`, "\"1h\"\nidle_clear_timeout = \"30m\"", 1)) // only a reload scans
	world.gate <- struct{}{}
	<-writing
	reloadConfig(t, manager, configPath, codexOff)
	eventually(t, "the reload during the write", func() bool { return strings.Count(world.log(), "config reloaded") == 3 })
	refuse()
	eventually(t, "the refusal", func() bool { return strings.Contains(world.log(), "rejected permanently") })
	finishScans()
	eventually(t, "the scan after the refusal", func() bool { return strings.Count(world.log(), "scan result: featured=acme") == 2 })
	if got := world.shownSince(0); !slices.Equal(got, []string{"Codex CLI"}) {
		t.Fatalf("precondition: Discord showed %q, want only Codex CLI", got)
	}

	start := len(world.log())
	reloadConfig(t, manager, configPath, strings.Replace(codexOff, "[display]", "[display]\nelapsed_timer = false", 1))
	eventually(t, "the display-only reload", func() bool { return strings.Contains(world.log()[start:], "config reloaded") })
	// The writer has all this reload hands over. It logs no push that a later clear
	// or activity supersedes, so after this line nothing changes any more.
	accept()
	eventually(t, "Acme to stay shown", func() bool { return strings.Contains(world.log()[start:], "presence push:") })
	// Without a clear Acme replaced Codex CLI directly, which is as good.
	if got := world.shownSince(1); !slices.Equal(got, []string{"", "Acme"}) && !slices.Equal(got, []string{"Acme"}) {
		t.Errorf("after the reload Discord showed %q, want Acme last, once, with at most a clear before it", got)
	}
	stop()
}

// TestReloadClearsBeforeItShowsAnotherTool: Discord refused Codex CLI and still
// shows Acme, and the write spacing has passed, so the writer writes what a
// reload hands it at once. If that reload forbids Acme, its clear must not land
// after that write: presence would be empty for the next 15 s (#1048).
func TestReloadClearsBeforeItShowsAnotherTool(t *testing.T) {
	config := func(pin, more string) string {
		return "enabled = true\nscan_interval = \"1h\"\npin = \"" + pin + "\"\n" + acmeTool + more
	}
	// Before the fix the order depended on two goroutines: a quarter to two thirds of
	// the rounds were wrong with two or more cores, and none with one. On a single
	// core this test passes without the fix: it cannot see the bug there.
	const rounds = 20
	writeSpacing(t, 0)
	world := &fakeDaemonWorld{answer: func(activity presence.Activity) error {
		if activity.Name == "Codex CLI" {
			return refusal()
		}
		return nil
	}}
	world.startTool(101, "acme")
	world.startTool(102, "codex")
	world.startTool(103, "gemini")
	manager, configPath, stop := startRunLoop(t, world, strings.Replace(config("acme", ""), "true", "false", 1), nil)
	for n := 1; n <= rounds; n++ {
		reload := func(text, scan string) {
			reloadConfig(t, manager, configPath, text)
			eventually(t, "the scan after the reload", func() bool { return strings.Count(world.log(), "scan result: featured="+scan) == n })
		}
		shows := func(name string) {
			eventually(t, name, func() bool { shown := world.shownSince(0); return len(shown) != 0 && shown[len(shown)-1] == name })
		}
		reload(config("acme", ""), "acme")
		shows("Acme")
		reload(config("codex-cli", ""), "codex-cli")
		eventually(t, "the refusal", func() bool { return strings.Count(world.log(), "rejected permanently") >= n })
		before := len(world.shownSince(0))
		reload(config("gemini-cli", "exclude = \"acme\"\n"), "gemini-cli")
		shows("Gemini CLI")
		if got := world.shownSince(before); slices.Contains(got[1:], "") {
			t.Fatalf("round %d: Discord showed %q after the reload, want no clear after a tool", n, got)
		}
	}
	stop()
}

// TestToolAllowedAgainNeedsNoScan: a tool that one reload forbids and the next
// allows again is shown without waiting for a scan (#981).
func TestToolAllowedAgainNeedsNoScan(t *testing.T) {
	const on = "enabled = true\nscan_interval = \"1h\"\n" + acmeTool
	writeSpacing(t, 0)
	world := &fakeDaemonWorld{gate: make(chan struct{})}
	finishScans := sync.OnceFunc(func() { close(world.gate) })
	world.startTool(101, "acme")
	manager, configPath, stop := startRunLoop(t, world, strings.Replace(on, "true", "false", 1), nil)
	t.Cleanup(finishScans)
	shows := func(want ...string) {
		t.Helper()
		eventually(t, "Discord to show the next change", func() bool { return slices.Equal(world.shownSince(0), want) })
	}
	reloadConfig(t, manager, configPath, on)
	world.gate <- struct{}{}
	shows("Acme")
	// No scan ends from here on.
	reloadConfig(t, manager, configPath, on+"exclude = \"acme\"\n")
	shows("Acme", "")
	reloadConfig(t, manager, configPath, on)
	shows("Acme", "", "Acme")
	finishScans()
	stop()
}
