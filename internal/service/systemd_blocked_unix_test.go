//go:build unix

package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// #1118: systemd keeps running a service whose unit path is blocked. Only `stop` ends it: systemd refuses
// to disable it. An unreadable folder stays the unknown state (#923), and a unit that systemd finds in
// another folder is not termp's to stop.
func TestSystemdRunningServiceBelowABlockedPath(t *testing.T) {
	loop := func(t *testing.T, path string) error { return os.Symlink(path, path) }
	file := func(t *testing.T, path string) error { return os.WriteFile(path, []byte("mine"), 0o644) }
	dangling := func(t *testing.T, path string) error { return os.Symlink(path+".gone", path) }
	closed := func(t *testing.T, path string) error {
		if os.Geteuid() == 0 {
			t.Skip("root can read every folder")
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
		return os.Mkdir(path, 0)
	}
	const unit = ".config/systemd/user/" + ServiceName
	for _, test := range []struct {
		name, at string
		create   func(*testing.T, string) error
		enabled  string // is-enabled's answer, "" for the one of a unit that cannot be found
		orphaned bool
	}{
		{"link loop", unit, loop, "", true},
		{"link loop", ".config/systemd/user", loop, "", true},
		{"link loop", ".config/systemd", loop, "", true},
		{"link loop", ".config", loop, "", true},
		{"file", ".config/systemd/user", file, "", true},
		{"file", ".config/systemd", file, "", true},
		{"file", ".config", file, "", true},
		{"dangling link", ".config/systemd/user", dangling, "", true},
		{"dangling link", ".config/systemd", dangling, "", true},
		{"dangling link", ".config", dangling, "", true},
		{"dangling link", unit, dangling, "", false}, // an install replaces it
		{"no unit", ".config/systemd/user/other.service", file, "", false},
		{"unreadable folder", ".config/systemd/user", closed, "", false},
		{"link into an unreadable folder", ".config/systemd/user", func(t *testing.T, path string) error {
			return errors.Join(closed(t, path+".closed"), os.Symlink(path+".closed/user", path))
		}, "", false},
		{"link loop, and a unit in another folder", ".config/systemd/user", loop, "enabled\n", false},
	} {
		for name, act := range map[string]func(Manager) (State, error){
			"uninstall":         func(m Manager) (State, error) { return m.Uninstall(false) },
			"uninstall --force": func(m Manager) (State, error) { return m.Uninstall(true) },
			"disable":           Manager.Disable,
			"enable":            Manager.Enable,
		} {
			t.Run(test.name+" at "+test.at+"/"+name, func(t *testing.T) {
				home := fakeHome(t)
				path := filepath.Join(home, test.at)
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), test.create(t, path)); err != nil {
					t.Fatal(err)
				}
				runner := newSystemdRunner(t, 259, filepath.Join(home, unit), true, false)
				manager := Manager{GOOS: "linux", Runner: &enabledElsewhere{runner, test.enabled}, Executable: systemdTestExe}

				state := manager.Status()
				if state.Orphaned != test.orphaned || state.Installed {
					t.Errorf("Status() = %+v, want Orphaned %t", state, test.orphaned)
				}
				if unreadable := strings.Contains(test.name, "unreadable"); state.Unreadable != unreadable || unreadable && state.Blocked != "" {
					t.Errorf("Status() = %+v, want Unreadable %t", state, unreadable)
				}
				state, err := act(manager)
				stops := test.orphaned && name != "enable"
				if stops && (err != nil || !state.Orphaned || state.Loaded != "inactive") {
					t.Errorf("state = %+v, error = %v", state, err)
				}
				if runner.running == stops || slices.Contains(runner.calls, "systemctl --user stop "+ServiceName) != stops ||
					slices.Contains(runner.calls, "systemctl --user disable --now "+ServiceName) {
					t.Errorf("service running: %t, calls = %q; want it stopped: %t, without disable", runner.running, runner.calls, stops)
				}
			})
		}
	}
}

// enabledElsewhere gives answer, when there is one, for is-enabled.
type enabledElsewhere struct {
	*systemdRunner
	answer string
}

func (r *enabledElsewhere) Run(name string, args ...string) ([]byte, error) {
	if r.answer != "" && args[1] == "is-enabled" {
		return []byte(r.answer), nil
	}
	return r.systemdRunner.Run(name, args...)
}

// The links that enable a unit are removed when only the unit itself is out of reach, and a folder that
// prevents it is named before the service is stopped, as for a unit termp can read (#1056, #1094).
func TestSystemdBlockedUnitIsNoLongerEnabled(t *testing.T) {
	path := filepath.Join(fakeHome(t), ".config", "systemd", "user", ServiceName)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(path, path)); err != nil {
		t.Fatal(err)
	}
	runner := newSystemdRunner(t, 259, path, true, true)
	manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}
	wants := filepath.Dir(runner.link())
	if syscall.Geteuid() != 0 {
		t.Cleanup(func() { _ = os.Chmod(wants, 0o755) })
		if err := os.Chmod(wants, 0o555); err != nil {
			t.Fatal(err)
		}
		_, err := manager.Uninstall(false)
		if want := "autostart was not turned off; termp cannot remove the link that starts it at login (" + runner.link() + "): "; err == nil || !strings.HasPrefix(err.Error(), want) || !runner.running {
			t.Errorf("Uninstall() error = %v, running %t; want %s and the service left on", err, runner.running, want)
		}
		if err := os.Chmod(wants, 0o755); err != nil { // as it says
			t.Fatal(err)
		}
	}
	if _, err := manager.Uninstall(false); err != nil {
		t.Error(err)
	}
	runner.checkOff(t)
	if _, err := os.Readlink(path); err != nil {
		t.Errorf("the user's link is gone: %v", err)
	}
}
