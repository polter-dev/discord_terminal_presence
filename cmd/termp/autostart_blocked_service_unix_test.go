//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// #1118: systemd runs the service on while the path of its unit is blocked. `status` said nothing
// about it, setup called it "already disabled" and the removals found nothing to remove, or failed.
func TestRunningServiceBelowABlockedUnitPath(t *testing.T) {
	const (
		off      = "turned autostart off: stopped the systemd service, whose unit cannot be reached (binary was not removed) / Warning: BLOCKED"
		setupOff = "Autostart: removed / config: saved with start_at_login = false"
		setupOn  = "Autostart: skipped (the reason is printed when setup exits) / config: saved with start_at_login = true / on exit: Warning: setup saved your config but skipped autostart: autostart was left as it is: BLOCKED"
		all      = off + "AGAIN / Stopped daemon (pid 4242). / Removed config: CONFIG / All termp-created data was removed. The binary is still installed."
		again    = "; if the folder that was there is put back, the daemon starts again at login: run this command again then"
	)
	for command, want := range map[string]struct{ text, changes string }{
		"status": {"Supported yes / Installed no / Loaded active / Enabled unknown / Path ~/.config/systemd/user/termp.service / Message the systemd unit cannot be reached, " +
			"but systemd still runs its service; run `termp autostart uninstall` to turn it off; BLOCKED", "nothing"},
		"stop": {"stopped (pid 1234) / The daemon may start again: its systemd unit cannot be reached (BLOCKED), but starts the daemon at login if it is put back; " +
			`run "termp autostart uninstall" then to remove it. / (accepts a relaunch by autostart: true)`, "nothing"},
		"autostart uninstall":              {off + "AGAIN", "stop"},
		"autostart uninstall --force":      {off + "AGAIN", "stop"},
		"autostart disable":                {"disabled: stopped the systemd service, whose unit cannot be reached; BLOCKEDAGAIN", "stop"},
		"setup, start at login off -> off": {setupOff, "stop"},
		"setup, start at login on -> off":  {setupOff, "stop"},
		"setup, start at login off -> on":  {setupOn, "nothing"},
		"setup, start at login on -> on":   {setupOn, "nothing"},
		"uninstall --all":                  {all, "stop"},
		"uninstall --all --force":          {all, "stop"},
	} {
		for _, shape := range blockedShapes("linux") {
			if shape.says == "" {
				continue
			}
			t.Run(command+"/"+shape.kind+" at "+shape.at, func(t *testing.T) {
				env := newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
					env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb") // must not be printed raw
					t.Setenv("HOME", env.home)
				}})
				path := shape.build(t, env.home)
				runningService(t, env)
				unit := env.manager.DefinitionState().Path
				link, blocker := filepath.Join(filepath.Dir(unit), "default.target.wants", service.ServiceName), fileAt(path)
				putBack := again
				if path == unit { // only the unit itself is out of reach
					putBack = ""
					if err := errors.Join(os.Mkdir(filepath.Dir(link), 0o755), os.Symlink(unit, link)); err != nil {
						t.Fatal(err)
					}
				}
				text := strings.NewReplacer("BLOCKED", terminaltext.SanitizeSingleLine(path)+shape.says, "AGAIN", putBack,
					"CONFIG", terminaltext.SanitizeSingleLine(filepath.Join(env.home, "config", "termp"))).Replace(want.text)
				if shape.at == "XDG_CONFIG_HOME" {
					text = strings.Replace(text, "~/.config/", "~/XDG_CONFIG_HOME/", 1)
				}

				var cell matrixCell
				commandNamed(t, command).run(t, env, &cell)
				if cell.text != text || env.runner.summary(false) != want.changes {
					t.Errorf("changing calls: %s; printed\n     %q\nwant %q", env.runner.summary(false), cell.text, text)
				}
				if command == "status" { // do what it says
					for _, advised := range adviceIn(cell.text) {
						if out, err := captureStdout(t, advised.run); err != nil {
							t.Errorf("advised `%s`, which fails: %q", advised.command, matrixOutcome(out, err))
						}
					}
				}
				if want.changes == "stop" || command == "status" {
					if state := env.manager.Status(); state.Loaded != "inactive" || state.Orphaned {
						t.Errorf("the service still runs: %+v", state)
					}
					if _, err := os.Readlink(link); err == nil {
						t.Error("the enablement link is still there")
					}
				}
				if now := fileAt(path); now != blocker {
					t.Errorf("what is in the way changed from %q to %q", blocker, now)
				}
				// The other half of the advice: with the path clear again, an install works.
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if text := runCell(t, env, "autostart install"); text != "done" {
					t.Errorf("termp autostart install: %q", text)
				}
				// With a unit in its place again, as in a folder put back, so does the uninstall that `stop` and the removals name.
				if text := runCell(t, env, "autostart uninstall"); strings.Contains(text, "error: ") {
					t.Errorf("termp autostart uninstall: %q", text)
				}
				if _, err := os.Lstat(unit); err == nil || env.manager.Status().Loaded != "inactive" {
					t.Errorf("the unit or its service is left: %v", err)
				}
			})
		}
	}
}

// fileAt is what the user has at path: the target of a link or the contents of a file.
func fileAt(path string) string {
	if target, err := os.Readlink(path); err == nil {
		return "link to " + target
	}
	content, _ := os.ReadFile(path)
	return string(content)
}

// A service that cannot be stopped, and one whose enablement link cannot be removed, is not called off,
// and `uninstall --all` stops no daemon and keeps the config.
func TestBlockedServiceThatStaysOnIsNotCalledRemoved(t *testing.T) {
	for name, test := range map[string]struct {
		prevent func(t *testing.T, env *matrixEnv, folder string)
		want    string
	}{
		"stop fails": {func(_ *testing.T, env *matrixEnv, _ string) {
			answer := env.runner.answer
			env.runner.answer = func(call string) (string, error) {
				if strings.Contains(call, " stop ") {
					return "Failed to stop termp.service: Access denied\n", matrixExit(1)
				}
				return answer(call)
			}
		}, "autostart could not be turned off: the daemon may still be running (systemctl is-active says \"active\"); run `systemctl --user stop termp.service` and try again; systemctl stop failed: exit status 1: Failed to stop termp.service: Access denied"},
		"read-only folder of the enablement link": {func(t *testing.T, _ *matrixEnv, folder string) { closeFolder(t, folder) },
			"autostart was not turned off; termp cannot remove the link that starts it at login (HOME/.config/systemd/user/default.target.wants/termp.service): " +
				"it is in a folder you cannot write to (HOME/.config/systemd/user/default.target.wants); make that folder writable first"},
	} {
		for command, want := range map[string]string{"autostart uninstall": "error: ", "autostart uninstall --force": "error: ", "autostart disable": "error: ",
			"uninstall --all": "(daemon left running) / (config kept) / error: ", "uninstall --all --force": "(daemon left running) / (config kept) / error: ",
			"setup, start at login on -> off": "setup failed: "} {
			t.Run(name+"/"+command, func(t *testing.T) {
				env := newMatrixEnv(t, "linux", matrixState{build: runningService})
				unit := blockedShape{kind: "link loop", at: ".config/systemd/user/" + service.ServiceName}.build(t, env.home)
				wants := filepath.Join(filepath.Dir(unit), "default.target.wants")
				if err := errors.Join(os.Mkdir(wants, 0o755), os.Symlink(unit, filepath.Join(wants, service.ServiceName))); err != nil {
					t.Fatal(err)
				}
				test.prevent(t, env, wants)
				stopDaemonAfterAutostart = func() (int, bool, error) { t.Error("the daemon was stopped"); return 0, false, nil }
				var cell matrixCell
				commandNamed(t, command).run(t, env, &cell)
				if text := strings.ReplaceAll(cell.text, env.home, "HOME"); !strings.HasPrefix(text, want+test.want) {
					t.Errorf("printed %q\nwant    %q", text, want+test.want)
				}
			})
		}
	}
}

// #1127: the same with the unit only missing. systemd then does disable it, and removes the link that
// enabled it. A link that leads nowhere in the unit's place is no unit either.
func TestRunningServiceWhoseUnitIsGone(t *testing.T) {
	const (
		off      = "removed autostart: stopped the systemd service, whose unit was already gone (binary was not removed)"
		setupOff = "Autostart: removed / config: saved with start_at_login = false"
		setupOn  = "Autostart: installed / config: saved with start_at_login = true"
		all      = off + " / Stopped daemon (pid 4242). / Removed config: CONFIG / All termp-created data was removed. The binary is still installed."
	)
	for command, want := range map[string]struct{ text, changes string }{
		"status": {"Supported yes / Installed no / Loaded active / Enabled unknown / Path ~/.config/systemd/user/termp.service / " +
			"Message the systemd unit is gone, but systemd still runs its service; run `termp autostart uninstall` to turn it off", "nothing"},
		"stop": {"stopped (pid 1234) / The daemon may start again: its systemd unit is gone, but starts the daemon at login if it is put back; " +
			`run "termp autostart uninstall" then to remove it. / (accepts a relaunch by autostart: true)`, "nothing"},
		"autostart uninstall":              {off, "disable --now"},
		"autostart uninstall --force":      {off, "disable --now"},
		"autostart disable":                {"disabled: stopped the systemd service, whose unit was already gone (set autostart up again with: termp autostart install)", "disable --now"},
		"autostart enable":                 {"autostart not installed; run: termp autostart install", "nothing"},
		"setup, start at login off -> off": {setupOff, "disable --now"},
		"setup, start at login on -> off":  {setupOff, "disable --now"},
		"setup, start at login off -> on":  {setupOn, "daemon-reload, enable --now"}, // which was right before
		"setup, start at login on -> on":   {setupOn, "daemon-reload, enable --now"},
		"uninstall --all":                  {all, "disable --now"},
		"uninstall --all --force":          {all, "disable --now"},
	} {
		for _, kind := range []string{"gone", "dangling link"} {
			t.Run(command+"/"+kind, func(t *testing.T) {
				env, unit, link := serviceWithoutUnit(t)
				if kind == "dangling link" {
					if err := os.Symlink(unit+".gone", unit); err != nil {
						t.Fatal(err)
					}
				}
				var cell matrixCell
				commandNamed(t, command).run(t, env, &cell)
				text := strings.Replace(want.text, "CONFIG", terminaltext.SanitizeSingleLine(filepath.Join(env.home, "config", "termp")), 1)
				if cell.text != text || env.runner.summary(false) != want.changes {
					t.Errorf("changing calls: %s; printed\n     %q\nwant %q", env.runner.summary(false), cell.text, text)
				}
				turnsOff := strings.Contains(want.changes, "disable --now")
				if command == "status" { // do what it says; what the others advise is done below
					for _, advised := range adviceIn(cell.text) {
						if out, err := captureStdout(t, advised.run); err != nil {
							t.Errorf("advised `%s`, which fails: %q", advised.command, matrixOutcome(out, err))
						}
					}
					turnsOff = true
				}
				if turnsOff {
					if state := env.manager.Status(); state.Loaded != "inactive" || state.Orphaned {
						t.Errorf("the service still runs: %+v", state)
					}
					if _, err := os.Readlink(link); err == nil {
						t.Error("the enablement link is still there")
					}
				}
				if text := runCell(t, env, "autostart install"); text != "done" {
					t.Errorf("termp autostart install: %q", text)
				}
				if text := runCell(t, env, "autostart uninstall"); text != "removed autostart: "+terminaltext.SanitizeSingleLine(unit)+" (binary was not removed)" {
					t.Errorf("termp autostart uninstall with a unit put back: %q", text)
				}
				if _, err := os.Lstat(unit); err == nil || env.manager.Status().Loaded != "inactive" {
					t.Errorf("the unit or its service is left: %v", err)
				}
			})
		}
	}
}

// serviceWithoutUnit is an enabled service that systemd runs although its unit is gone, in a home whose
// name must not be printed raw.
func serviceWithoutUnit(t *testing.T) (env *matrixEnv, unit, link string) {
	t.Helper()
	env = newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
		env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb")
		t.Setenv("HOME", env.home)
		runningService(t, env)
	}})
	unit = env.manager.DefinitionState().Path
	return env, unit, enablementLinkFor(t, unit)
}

func enablementLinkFor(t *testing.T, unit string) string {
	t.Helper()
	link := filepath.Join(filepath.Dir(unit), "default.target.wants", service.ServiceName)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(unit, link)); err != nil {
		t.Fatal(err)
	}
	return link
}

// Where that service cannot be turned off for good, nothing is called removed and the daemon and config
// stay; a folder that prevents it is named before any change.
func TestServiceWhoseUnitIsGoneThatStaysOnIsNotCalledRemoved(t *testing.T) {
	for name, test := range map[string]struct {
		prevent func(t *testing.T, env *matrixEnv, folder string)
		want    string
		changes string
	}{
		"systemd refuses": {func(_ *testing.T, env *matrixEnv, _ string) {
			answer := env.runner.answer
			env.runner.answer = func(call string) (string, error) {
				if !matrixIsQuery(call) {
					return "Access denied\n", matrixExit(1)
				}
				return answer(call)
			}
		}, "autostart could not be turned off: the daemon may still be running (systemctl is-active says \"active\"); run `systemctl --user stop termp.service` and try again; " +
			"systemctl disable failed: exit status 1: Access denied; systemctl stop failed: exit status 1: Access denied", "disable --now, stop"},
		"read-only folder of the enablement link": {func(t *testing.T, _ *matrixEnv, folder string) { closeFolder(t, folder) },
			"autostart was not turned off; termp cannot remove the link that starts it at login (FOLDER/termp.service): " +
				"it is in a folder you cannot write to (FOLDER); make that folder writable first", "nothing"},
	} {
		for command, want := range map[string]string{"autostart uninstall": "error: ", "autostart uninstall --force": "error: ", "autostart disable": "error: ",
			"uninstall --all": "(daemon left running) / (config kept) / error: ", "uninstall --all --force": "(daemon left running) / (config kept) / error: ",
			"setup, start at login on -> off": "setup failed: "} {
			t.Run(name+"/"+command, func(t *testing.T) {
				env, _, link := serviceWithoutUnit(t)
				test.prevent(t, env, filepath.Dir(link))
				stopDaemonAfterAutostart = func() (int, bool, error) { t.Error("the daemon was stopped"); return 0, false, nil }
				var cell matrixCell
				commandNamed(t, command).run(t, env, &cell)
				// main sanitizes an error as it prints it, and setup puts " + " for its newlines.
				text := strings.NewReplacer(filepath.Dir(link), "FOLDER", strings.ReplaceAll(filepath.Dir(link), "\n", " + "), "FOLDER").Replace(cell.text)
				if !strings.HasPrefix(text, want+test.want) || env.runner.summary(false) != test.changes {
					t.Errorf("changing calls: %s; printed %q\nwant    %q", env.runner.summary(false), text, want+test.want)
				}
				if _, err := os.Readlink(link); err != nil {
					t.Errorf("the enablement link was removed: %v", err)
				}
			})
		}
	}
}

// #1127: with the service not running, a removal below a link loop ends as below a file in the way, where
// it printed the system's error, and `uninstall --all` had stopped the daemon before it did. The links
// beside a loop in the unit's own place are removed.
func TestUninstallBelowABlockedPathWithTheServiceOff(t *testing.T) {
	const nothing = "autostart not installed (nothing to remove)"
	all := func(result string) string {
		return "Stopped daemon (pid 4242). / " + result + " / Removed config: CONFIG / All termp-created data was removed. The binary is still installed."
	}
	for _, reachable := range []bool{true, false} {
		for _, enabled := range []bool{true, false} {
			for _, shape := range blockedShapes("linux") {
				if shape.says == "" || enabled && (shape.says != inCircle || !strings.HasSuffix(shape.at, service.ServiceName)) {
					continue
				}
				for _, command := range []string{"autostart uninstall", "autostart uninstall --force", "uninstall --all", "uninstall --all --force"} {
					t.Run(fmt.Sprintf("%s/%s at %s/enabled %t/systemd answers %t", command, shape.kind, shape.at, enabled, reachable), func(t *testing.T) {
						env := newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
							env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb") // must not be printed raw
							t.Setenv("HOME", env.home)
							matrixLinux(nil, "", reachable)(t, env)
						}})
						path := shape.build(t, env.home)
						blocker, unit, link := fileAt(path), env.manager.DefinitionState().Path, ""
						want := nothing
						if enabled {
							link = enablementLinkFor(t, unit)
							want = "turned autostart off: UNIT (binary was not removed) / Warning: UNIT" + inCircle
						}
						if strings.Contains(command, "--all") {
							want = all(want)
						}
						want = strings.NewReplacer("UNIT", terminaltext.SanitizeSingleLine(unit),
							"CONFIG", terminaltext.SanitizeSingleLine(filepath.Join(env.home, "config", "termp"))).Replace(want)

						if enabled { // a folder that prevents it is named before the daemon is stopped
							closed := filepath.Dir(link)
							closeFolder(t, closed)
							text := runCell(t, env, command)
							refusal := "error: autostart was not turned off; termp cannot remove the link that starts it at login ("
							if strings.Contains(command, "--all") {
								refusal = "(daemon left running) / (config kept) / " + refusal
							}
							if !strings.HasPrefix(text, refusal) {
								t.Errorf("printed %q\nwant    %q", text, refusal)
							}
							if err := os.Chmod(closed, 0o755); err != nil { // as it says
								t.Fatal(err)
							}
						}
						var cell matrixCell
						env.runner.calls = nil
						commandNamed(t, command).run(t, env, &cell)
						if cell.text != want || env.runner.summary(false) != "nothing" {
							t.Errorf("changing calls: %s; printed\n     %q\nwant %q", env.runner.summary(false), cell.text, want)
						}
						if _, err := os.Readlink(link); err == nil {
							t.Error("the enablement link is still there")
						}
						if now := fileAt(path); now != blocker {
							t.Errorf("what is in the way changed from %q to %q", blocker, now)
						}
						if text := runCell(t, env, "autostart uninstall"); text != nothing {
							t.Errorf("a second uninstall: %q", text)
						}
					})
				}
			}
		}
	}
}

// #1133: with the unit gone and its service off, the removals found nothing to remove and left the links that
// enable a unit of that name once one is put back. Now they remove the links and say so; a folder that
// prevents it is named before any change. The daemon ends first, as after `termp stop`.
func TestLeftoverLinksOfAUnitThatIsGone(t *testing.T) {
	const nothing = "autostart not installed (nothing to remove)"
	for _, shape := range blockedShapes("linux") {
		if shape.kind != "" && (shape.says == inCircle || !strings.HasSuffix(shape.at, service.ServiceName)) {
			continue // with the folder itself blocked no link is within reach, and a loop has its own test
		}
		for _, reachable := range []bool{true, false} {
			for _, command := range []string{"autostart uninstall", "autostart uninstall --force", "uninstall --all", "uninstall --all --force"} {
				t.Run(fmt.Sprintf("%s/%s/systemd answers %t", command, shape.kind, reachable), func(t *testing.T) {
					env := newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
						env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb") // must not be printed raw
						t.Setenv("HOME", env.home)
						shape.build(t, env.home)
						runningService(t, env)
						env.daemonStopped() // what `termp stop` does to the service
						if !reachable {
							matrixLinux(nil, "", false)(t, env)
						}
					}})
					unit := env.manager.DefinitionState().Path
					enablementLinkFor(t, unit)
					second := filepath.Join(filepath.Dir(unit), "x.requires", service.ServiceName)
					if err := errors.Join(os.Mkdir(filepath.Dir(second), 0o755), os.Symlink(unit, second)); err != nil {
						t.Fatal(err)
					}
					blocker, all := fileAt(unit), strings.Contains(command, "--all")
					stops := 0
					stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 0, false, nil }

					closeFolder(t, filepath.Dir(second)) // the last one: the first link must not be removed before
					env.runner.calls = nil
					var refused matrixCell
					commandNamed(t, command).run(t, env, &refused)
					folder := strings.ReplaceAll(filepath.Dir(second), "\n", " + ")
					want := "error: autostart was not turned off; termp cannot remove the link that starts it at login (" + folder +
						"/termp.service): it is in a folder you cannot write to (" + folder + "); make that folder writable first"
					if all {
						want = "(daemon left running) / (config kept) / " + want
					}
					if refused.text != want || env.runner.summary(false) != "nothing" || stops != 0 || len(unitLinks(t, env)) != 2 {
						t.Errorf("changing calls: %s; daemon stops: %d; links: %q; printed\n     %q\nwant %q", env.runner.summary(false), stops, unitLinks(t, env), refused.text, want)
					}
					if err := os.Chmod(filepath.Dir(second), 0o755); err != nil { // as it says
						t.Fatal(err)
					}

					want = "turned autostart off: UNIT (binary was not removed)"
					if shape.says != "" {
						want += " / Warning: UNIT" + shape.says
					}
					if all {
						want += " / Stopped daemon (pid 4242). / Removed config: CONFIG / All termp-created data was removed. The binary is still installed."
					}
					want = strings.NewReplacer("UNIT", terminaltext.SanitizeSingleLine(unit),
						"CONFIG", terminaltext.SanitizeSingleLine(filepath.Join(env.home, "config", "termp"))).Replace(want)
					env.runner.calls = nil
					var cell matrixCell
					commandNamed(t, command).run(t, env, &cell)
					if cell.text != want || env.runner.summary(false) != "nothing" {
						t.Errorf("changing calls: %s; printed\n     %q\nwant %q", env.runner.summary(false), cell.text, want)
					}
					if left := unitLinks(t, env); len(left) != 0 {
						t.Errorf("links left: %q", left)
					}
					if now := fileAt(unit); now != blocker {
						t.Errorf("what is in the unit's place changed from %q to %q", blocker, now)
					}
					if text := runCell(t, env, "autostart uninstall"); text != nothing {
						t.Errorf("a second uninstall: %q", text)
					}
				})
			}
		}
	}
}

// A link that enables a unit which systemd has in another folder is not termp's, whatever the state of that
// unit, and with the unit's folder unreadable nothing is known (#923). Beside a loop only the words that
// State.Enabled knows count as an answer (#1127).
func TestLeftoverLinkThatIsNotTermpsStays(t *testing.T) {
	const nothing = "autostart not installed (nothing to remove)"
	answers := []string{"enabled", "enabled-runtime", "disabled", "static", "indirect", "generated", "linked", "linked-runtime",
		"alias", "masked", "masked-runtime", "bad", "transient"}
	for _, command := range []string{"autostart uninstall", "autostart uninstall --force", "uninstall --all", "uninstall --all --force"} {
		run := func(name, want string, prepare func(t *testing.T, env *matrixEnv, unit string)) {
			t.Run(command+"/"+name, func(t *testing.T) {
				env := newMatrixEnv(t, "linux", matrixState{build: matrixLinux(nil, "", true)})
				unit := env.manager.DefinitionState().Path
				link := enablementLinkFor(t, unit)
				prepare(t, env, unit)
				text := runCell(t, env, command)
				if strings.Contains(command, "--all") {
					if strings.HasPrefix(want, "error: ") {
						want = "(daemon left running) / (config kept) / " + want
					} else {
						want = "Stopped daemon (pid 4242). / " + want + " / Removed config: HOME/config/termp / All termp-created data was removed. The binary is still installed."
					}
				}
				if text != want || env.runner.summary(false) != "nothing" {
					t.Errorf("changing calls: %s\n got: %s\nwant: %s", env.runner.summary(false), text, want)
				}
				_ = os.Chmod(filepath.Dir(unit), 0o755)
				if _, err := os.Readlink(link); err != nil {
					t.Errorf("the link was removed: %v", err)
				}
			})
		}
		answering := func(word string) func(*testing.T, *matrixEnv, string) {
			return func(_ *testing.T, env *matrixEnv, _ string) {
				answer := env.runner.answer
				env.runner.answer = func(call string) (string, error) {
					if strings.Contains(call, " is-enabled ") {
						return word + "\n", nil
					}
					return answer(call)
				}
			}
		}
		for _, word := range answers {
			run("no unit, "+word, nothing, answering(word))
		}
		for _, word := range []string{"enabled", "disabled", "static", "masked", "linked"} {
			run("link loop, "+word, nothing, func(t *testing.T, env *matrixEnv, unit string) {
				answering(word)(t, env, unit)
				if err := os.Symlink(unit, unit); err != nil {
					t.Fatal(err)
				}
			})
		}
		run("unreadable folder", "error: systemd unit could not be checked: stat HOME/.config/systemd/user/termp.service: permission denied; "+
			"give your user access to the folder HOME/.config/systemd/user and the folders above it", func(t *testing.T, _ *matrixEnv, unit string) {
			closeFolder(t, filepath.Dir(unit))
			if err := os.Chmod(filepath.Dir(unit), 0); err != nil {
				t.Fatal(err)
			}
		})
	}
}
