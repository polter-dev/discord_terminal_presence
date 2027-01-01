package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shirou/gopsutil/v4/process"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

// unreadableFolder is build with the definition's folder closed to the user, as after a command
// run with sudo made it root's own with mode 0700 (#923). Only the test itself opens it again.
func unreadableFolder(goos string, build func(*testing.T, *matrixEnv)) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		t.Helper()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a folder this user cannot read")
		}
		build(t, env)
		dir := unreadableFolderPath(env.home, goos)
		mode := func(mode os.FileMode) {
			if err := os.Chmod(dir, mode); err != nil {
				t.Error(err)
			}
		}
		read := env.definition
		env.definition = func() string {
			mode(0o700)
			defer mode(0)
			return read()
		}
		mode(0)
		t.Cleanup(func() { mode(0o700) })
		if _, err := os.Stat(filepath.Join(dir, "any")); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("the folder is still readable: %v", err)
		}
	}
}

func unreadableFolderPath(home, goos string) string {
	if goos == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents")
	}
	return filepath.Join(home, ".config", "systemd", "user")
}

// #923: with the definition's folder unreadable while autostart runs, `status` said "Installed
// no", setup "already disabled", `stop` nothing about a relaunch, and `uninstall --all` stopped the
// daemon before it failed. Whether a definition exists is unknown then: every command says so
// or refuses with the way out, and none changes anything.
func TestUnreadableDefinitionFolderIsUnknown(t *testing.T) {
	builds := map[string]func(*testing.T, *matrixEnv){
		"linux":  matrixLinux(matrixUnit("", ""), "", true),
		"darwin": matrixDarwin(matrixPlist(""), true, ""),
	}
	for goos, live := range map[string]struct{ reason, location, fields, queries string }{
		"linux": {
			"systemd unit could not be checked: stat HOME/.config/systemd/user/termp.service: permission denied; give your user access to the folder HOME/.config/systemd/user and the folders above it",
			"Path ~/.config/systemd/user/termp.service", "Loaded active / Enabled unknown", "is-enabled, is-active",
		},
		"darwin": {
			"launchd plist could not be checked: stat HOME/Library/LaunchAgents/dev.termp.daemon.plist: permission denied; give your user access to the folder HOME/Library/LaunchAgents and the folders above it",
			"Path ~/Library/LaunchAgents/dev.termp.daemon.plist", "Loaded yes / Enabled —", "print",
		},
	} {
		refused := "error: " + live.reason
		skipped := " / on exit: Warning: setup saved your config but skipped autostart: "
		leftOn := "Autostart: left unchanged and may still be on (the reason is printed when setup exits) / config: saved with start_at_login = false" +
			skipped + "start at login is still on and was not removed: " + live.reason
		notInstalled := "Autostart: skipped (the reason is printed when setup exits) / config: saved with start_at_login = true" + skipped + live.reason
		untouched := "(daemon left running) / (config kept) / " + refused
		status := "Supported yes / Installed unknown / " + live.fields + " / " + live.location + " / Message " + live.reason
		want := map[string]struct{ text, calls string }{
			"status": {status, live.queries},
			"stop": {`stopped (pid 1234) / Autostart could not be checked, so the daemon may start again if autostart is on; run "termp autostart status" to see why. / (accepts a relaunch by autostart: true)`,
				live.queries},
			"autostart install":                {refused, "nothing"},
			"autostart install --force":        {refused, "nothing"},
			"autostart uninstall":              {refused, "nothing"},
			"autostart uninstall --force":      {refused, "nothing"},
			"autostart enable":                 {refused, "nothing"},
			"autostart disable":                {refused, "nothing"},
			"setup, start at login off -> off": {leftOn, live.queries},
			"setup, start at login on -> off":  {leftOn, live.queries},
			"setup, start at login off -> on":  {notInstalled, live.queries},
			"setup, start at login on -> on":   {notInstalled, live.queries},
			"uninstall --all":                  {untouched, "nothing"},
			"uninstall --all --force":          {untouched, "nothing"},
		}
		state := matrixState{build: unreadableFolder(goos, builds[goos])}
		check := func(t *testing.T, state matrixState, command matrixCommand, text, calls string) {
			t.Helper()
			cell := matrixRun(t, goos, state, command)
			if cell.text != text || cell.calls != calls || cell.definition != "unchanged" {
				t.Errorf("%s\n got: %s\n      calls: %s; definition: %s\nwant: %s\n      calls: %s; definition: unchanged",
					command.name, cell.text, cell.calls, cell.definition, text, calls)
			}
		}
		for _, command := range matrixCommands() {
			t.Run(goos+"/"+command.name, func(t *testing.T) {
				check(t, state, command, want[command.name].text, want[command.name].calls)
			})
		}
		t.Run(goos+"/status, no answer in time", func(t *testing.T) {
			hung := matrixState{hangs: true, build: matrixHung(state.build)}
			text := strings.Replace(status, live.fields, "Loaded unknown / Enabled "+strings.Fields(live.fields)[4], 1) + "; status probe timed out"
			check(t, hung, matrixCommands()[0], text, strings.Fields(strings.ReplaceAll(live.queries, ",", ""))[0])
		})
	}
}

// #923: opening the folder the message names, and those above it, must be enough, also where a
// link on the way to the definition leads into the closed folder. A link loop is no closed folder.
func TestUnreadableDefinitionAdviceWorksThroughLinks(t *testing.T) {
	move := func(t *testing.T, from, to string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, from); err != nil {
			t.Fatal(err)
		}
	}
	shapes := map[string]func(t *testing.T, definition, home string) (closed string){
		"plain": func(_ *testing.T, definition, _ string) string { return filepath.Dir(definition) },
		"linked definition": func(t *testing.T, definition, home string) string {
			move(t, definition, filepath.Join(home, "dotfiles", "definition"))
			return filepath.Join(home, "dotfiles")
		},
		"linked twice": func(t *testing.T, definition, home string) string {
			move(t, definition, filepath.Join(home, "open", "definition"))
			move(t, filepath.Join(home, "open", "definition"), filepath.Join(home, "dotfiles", "definition"))
			return filepath.Join(home, "dotfiles")
		},
		"linked folder": func(t *testing.T, definition, home string) string {
			move(t, filepath.Dir(definition), filepath.Join(home, "dotfiles", "folder"))
			return filepath.Join(home, "dotfiles")
		},
		"link loop": nil,
	}
	for goos, fixture := range map[string]struct {
		build func(*testing.T, *matrixEnv)
		name  string
	}{
		"linux":  {matrixLinux(matrixUnit("", ""), "", true), service.ServiceName},
		"darwin": {matrixDarwin(matrixPlist(""), true, ""), service.Label + ".plist"},
	} {
		for shape, arrange := range shapes {
			t.Run(goos+"/"+shape, func(t *testing.T) {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("needs a folder this user cannot read")
				}
				env := newMatrixEnv(t, goos, matrixState{build: fixture.build})
				definition := filepath.Join(unreadableFolderPath(env.home, goos), fixture.name)
				if arrange == nil {
					if err := os.Remove(definition); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(fixture.name, definition); err != nil {
						t.Fatal(err)
					}
					if text := matrixStatus(t, env); !strings.Contains(text, "Installed no") || strings.Contains(text, "could not be checked") {
						t.Errorf("status = %s, want a link loop not to read as a closed folder", text)
					}
					return
				}
				closed := arrange(t, definition, env.home)
				if err := os.Chmod(closed, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })

				text := matrixStatus(t, env)
				_, advice, _ := strings.Cut(text, "give your user access to the folder ")
				folder, _, found := strings.Cut(advice, " and the folders above it")
				if !strings.Contains(text, "Installed unknown") || !found {
					t.Fatalf("status = %s, want an unknown state and a folder to open", text)
				}
				home, err := filepath.EvalSymlinks(env.home)
				if err != nil {
					t.Fatal(err)
				}
				for dir := folder; pathWithinTree(env.home, dir) || pathWithinTree(home, dir); dir = filepath.Dir(dir) {
					if err := os.Chmod(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if text := matrixStatus(t, env); !strings.Contains(text, "Installed yes") {
					t.Errorf("after opening %s and the folders above it, status = %s", folder, text)
				}
			})
		}
	}
}

// #923: `termp stop` must accept that the service manager relaunches the daemon although the
// definition cannot be read, or its path is blocked with the job loaded (#1055), instead of the
// changed-ownership error (#736). No process is
// signalled: this test's parent stands in for the daemon and this process for the relaunched one.
func TestStopAcceptsRelaunchWithUnreadableDefinitionFolder(t *testing.T) {
	first, relaunched := os.Getppid(), os.Getpid()
	parent, err := process.NewProcess(int32(first))
	if err != nil {
		t.Fatal(err)
	}
	firstPath, err := parent.Exe()
	if err != nil {
		t.Fatal(err)
	}
	ownPath, err := currentProcessExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	const unchecked = "Autostart could not be checked, so the daemon may start again"
	blocked := func(kind string) func(*testing.T, *matrixEnv) {
		return func(t *testing.T, env *matrixEnv) {
			if runtime.GOOS == "windows" {
				t.Skip("launchd definitions name Unix paths")
			}
			matrixDarwin(nil, true, "")(t, env)
			blockedShape{kind: kind, at: "Library/LaunchAgents"}.build(t, env.home)
		}
	}
	for name, test := range map[string]struct {
		goos, hint string
		build      func(*testing.T, *matrixEnv)
	}{
		"linux":                     {"linux", unchecked, unreadableFolder("linux", matrixLinux(matrixUnit("", ""), "", true))},
		"darwin":                    {"darwin", unchecked, unreadableFolder("darwin", matrixDarwin(matrixPlist(""), true, ""))},
		"darwin, a file in the way": {"darwin", "The daemon will start again", blocked("file")}, // #1055
		"darwin, a dangling link":   {"darwin", "The daemon will start again", blocked("dangling link")},
		"darwin, a link loop":       {"darwin", "The daemon will start again", blocked("link loop")}, // #1084
	} {
		t.Run(name, func(t *testing.T) {
			newMatrixEnv(t, test.goos, matrixState{build: test.build})
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			writeRecord := func(pid int, path string) {
				t.Helper()
				data, err := json.Marshal(daemonPIDRecord{PID: pid, StartTime: fixtureProcessStartTime, ExecutablePath: path})
				if err != nil {
					t.Fatal(err)
				}
				// A new file, as a daemon publishes it, not a rewrite of the old one.
				if err := os.Remove(pidFilePath()); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := os.WriteFile(pidFilePath(), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeRecord(first, firstPath)
			stopped := false
			oldLookup, oldSignal := lookupProcessStartTime, commandSignalTermpProcessAtPath
			t.Cleanup(func() { lookupProcessStartTime, commandSignalTermpProcessAtPath = oldLookup, oldSignal })
			lookupProcessStartTime = func(pid int) (uint64, error) {
				if stopped && pid == first {
					return fixtureProcessStartTime + 1, nil // it exited
				}
				return fixtureProcessStartTime, nil
			}
			commandSignalTermpProcessAtPath = func(int, string, uint64, bool) error {
				stopped = true
				writeRecord(relaunched, ownPath)
				return nil
			}

			out, err := captureStdout(t, func() error { return stop(nil) })
			if err != nil || !stopped || !strings.Contains(out, test.hint) {
				t.Errorf("stop = %v, signalled = %t, output:\n%s\nwant success and a relaunch hint", err, stopped, out)
			}
		})
	}
}
