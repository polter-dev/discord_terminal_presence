//go:build unix

package main

import (
	"errors"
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
