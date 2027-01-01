package main

import (
	"errors"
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
	// silent runs termp's own service under a manager that answers no query.
	silent := map[string]func(*testing.T, *matrixEnv){
		"linux": matrixRefusing(matrixLinux(matrixUnit("", ""), "", true), func(call string) string {
			if matrixIsQuery(call) {
				return matrixBusError
			}
			return ""
		}),
		"darwin": matrixDarwin(matrixPlist(""), true, "Operation not permitted\n"),
	}
	// #1056: unremovable is refused before any change. With the manager answering, setup fails as
	// TestUninstallRefusesBeforeItChangesAnything holds.
	unremovable := func(goos string, obstacle func(t *testing.T, path string)) func(*testing.T, *matrixEnv) {
		return func(t *testing.T, env *matrixEnv) {
			silent[goos](t, env)
			obstacle(t, service.Manager{GOOS: goos}.DefinitionState().Path)
			answer := env.runner.answer
			env.runner.answer = func(call string) (string, error) {
				if !matrixIsQuery(call) {
					t.Errorf("%q was run", call)
				}
				return answer(call)
			}
		}
	}
	closed := func(t *testing.T, path string) { closeFolder(t, filepath.Dir(path)) }
	// failsLate is closed only once the service is off, which termp cannot see coming.
	failsLate := func(goos string) func(*testing.T, *matrixEnv) {
		return func(t *testing.T, env *matrixEnv) {
			silent[goos](t, env)
			path, answer := service.Manager{GOOS: goos}.DefinitionState().Path, env.runner.answer
			env.runner.answer = func(call string) (string, error) {
				if !matrixIsQuery(call) {
					closed(t, path)
				}
				return answer(call)
			}
		}
	}
	leftAsItIs := func(advice string) []string {
		return []string{"Autostart: left unchanged and may still be on", "start_at_login = false",
			"autostart could not be checked, so it was left as it is: autostart definition HOME", advice}
	}
	const turnedOff = "setup failed: the service was turned off, but its definition is still in place: remove HOME"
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
		}, []string{"Autostart: skipped", "start_at_login = true", "start at login was not set up: HOME/.config is not a folder; "}},
		{"a link that leads nowhere above the plist of a loaded job", "darwin", false, true,
			matrixDangling(filepath.Join("Library", "LaunchAgents"), matrixDarwin(nil, true, "")),
			[]string{"Autostart: skipped", "start_at_login = true", "autostart was left as it is: HOME/Library/LaunchAgents is a link that leads nowhere; "}},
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
		}, []string{"Autostart: skipped", "start_at_login = true", "start at login was not set up: HOME/.config/systemd/user/termp.service is a link that leads nowhere; "}},
		{"the unit's folder is read-only and systemd gives no answer", "linux", true, false, unremovable("linux", closed),
			leftAsItIs("make that folder writable first")},
		{"the folder of the enablement link is read-only and systemd gives no answer", "linux", true, false, unremovable("linux", func(t *testing.T, path string) {
			wants := filepath.Join(filepath.Dir(path), "default.target.wants")
			if err := errors.Join(os.Mkdir(wants, 0o755), os.Symlink(path, filepath.Join(wants, service.ServiceName))); err != nil {
				t.Fatal(err)
			}
			closeFolder(t, wants)
		}), leftAsItIs("default.target.wants); make that folder writable first")},
		{"the plist's folder is read-only and launchd gives no answer", "darwin", true, false, unremovable("darwin", closed),
			leftAsItIs("make that folder writable first")},
		{"the plist's folder is locked and launchd gives no answer", "darwin", true, false,
			unremovable("darwin", func(t *testing.T, path string) { lockFile(t, filepath.Dir(path)) }), leftAsItIs("unlock that folder first")},
		{"the plist is locked and launchd gives no answer", "darwin", true, false, unremovable("darwin", lockFile),
			leftAsItIs("it is locked; unlock HOME")},
		// The service is off here, so nothing may be called left as it is.
		{"the unit cannot be removed after the service is off", "linux", true, false, failsLate("linux"), []string{turnedOff, put}},
		{"the plist cannot be removed after the service is off", "darwin", true, false, failsLate("darwin"), []string{turnedOff, put}},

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
