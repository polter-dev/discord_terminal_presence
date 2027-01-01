package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

// #897: which failures of the autostart step make setup skip autostart and keep the other choices,
// and which still fail setup and put the config back. The matrix holds the states with every command.
func TestSetupAutostartStepFailures(t *testing.T) {
	refuse := func(out string, verbs ...string) func(string) string {
		return func(call string) string {
			for _, verb := range verbs {
				if strings.Contains(call, " "+verb+" ") {
					return out
				}
			}
			return ""
		}
	}
	const put = "config: saved, then put back"
	for _, tt := range []struct {
		name, goos string
		from, to   bool
		build      func(*testing.T, *matrixEnv)
		want       []string
	}{
		{"systemctl is not installed", "linux", true, false, func(t *testing.T, env *matrixEnv) {
			matrixLinux(matrixUnit("", ""), "", true)(t, env)
			env.runner.answer = func(string) (string, error) {
				return "", &exec.Error{Name: "systemctl", Err: exec.ErrNotFound}
			}
		}, []string{"left unchanged and may still be on", "start_at_login = false", "autostart could not be checked, so it was left as it is: systemctl disable failed"}},
		{"the bus error of a newer systemd", "linux", true, false, matrixRefusing(matrixLinux(matrixUnit("", ""), "", true), func(string) string {
			return "Failed to connect to user scope bus via local transport: $DBUS_SESSION_BUS_ADDRESS and $XDG_RUNTIME_DIR not defined\n"
		}), []string{"left unchanged and may still be on", "start_at_login = false", "autostart could not be checked, so it was left as it is: systemctl disable failed"}},
		// Measured with systemd 249 and 255 in a container, where systemd is not init.
		{"systemctl removes the enablement link before it needs the bus", "linux", true, false, matrixRefusing(matrixLinux(matrixUnit("", ""), "", false), func(call string) string {
			if strings.Contains(call, " disable ") {
				return "Removed \"/home/dev/.config/systemd/user/default.target.wants/termp.service\".\n" + matrixBusError
			}
			return ""
		}), []string{"Autostart: not finished", "start_at_login = false", "autostart could not be changed completely, so it may be on or off; run `termp status`"}},
		{"a file in the place of a folder", "linux", false, true, func(t *testing.T, env *matrixEnv) {
			matrixLinux(nil, "", true)(t, env)
			matrixFile(t, filepath.Join(env.home, ".config"), nil)
		}, []string{"Autostart: skipped", "start_at_login = true", "start at login was not set up: mkdir "}},
		{"a link that leads nowhere above the plist of a loaded job", "darwin", false, true,
			matrixDangling(filepath.Join("Library", "LaunchAgents"), matrixDarwin(nil, true, "")),
			[]string{"Autostart: skipped", "start_at_login = true", "autostart was left as it is: mkdir "}},
		{"the unit is a link through a file", "linux", false, true, func(t *testing.T, env *matrixEnv) {
			matrixLinux(nil, "", true)(t, env)
			matrixFile(t, filepath.Join(env.home, "file"), nil)
			folder := filepath.Join(env.home, ".config", "systemd", "user")
			if err := os.MkdirAll(folder, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(env.home, "file", "unit"), filepath.Join(folder, service.ServiceName)); err != nil {
				t.Fatal(err)
			}
		}, []string{"Autostart: skipped", "start_at_login = true", "start at login was not set up: snapshot systemd unit definition: "}},

		{"systemd answers and refuses to enable", "linux", false, true, matrixRefusing(matrixLinux(nil, "", true), refuse("Failed to enable unit: Unit file is masked\n", "enable")),
			[]string{"setup failed: systemctl enable failed", put}},
		{"systemd answers and refuses to disable", "linux", true, false, matrixRefusing(matrixLinux(matrixUnit("", ""), "", true), refuse("Failed to disable unit: Access denied\n", "disable")),
			[]string{"setup failed: systemctl disable failed", put}},
		{"the unit is read-only while systemd cannot be reached", "linux", true, true, func(t *testing.T, env *matrixEnv) {
			if os.Geteuid() == 0 {
				t.Skip("root writes a read-only file")
			}
			matrixLinux(matrixUnit("", ""), "", false)(t, env)
			if err := os.Chmod(filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName), 0o444); err != nil {
				t.Fatal(err)
			}
		}, []string{"setup failed: open ", "permission denied", put}},
		{"launchd answers and refuses the new job", "darwin", false, true, matrixRefusing(matrixDarwin(nil, false, ""), refuse("Load failed: 5: Input/output error\n", "bootstrap", "load")),
			[]string{"setup failed: install launch agent failed", put}},
		{"launchd answers and keeps the loaded job", "darwin", true, true, matrixRefusing(matrixDarwin(matrixPlist(""), true, ""), refuse("Operation not permitted\n", "bootout", "unload")),
			[]string{"setup failed: cannot replace launch agent", put}},
		{"the new task does not run", "windows", false, true, matrixRefusing(matrixWindows("", false, false, false), refuse("ERROR: The system cannot find the file specified.\n", "/Run")),
			[]string{"setup failed: schtasks run failed", put}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.goos != "windows" && runtime.GOOS == "windows" {
				t.Skip("launchd and systemd definitions name Unix paths")
			}
			cell := matrixRun(t, tt.goos, matrixState{build: tt.build}, matrixCommand{setup: true, run: matrixSetup(tt.from, tt.to)})
			for _, want := range tt.want {
				if !strings.Contains(cell.text, want) {
					t.Errorf("setup printed\n    %s\nwant %q", cell.text, want)
				}
			}
			if cell.definition != "unchanged" {
				t.Errorf("definition: %s, want unchanged", cell.definition)
			}
		})
	}
}
