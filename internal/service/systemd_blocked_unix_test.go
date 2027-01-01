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
// to disable it. For a unit that is only gone `disable` is tried first (#1127), which here, where no link
// enables it, is refused too. An unreadable folder stays the unknown state (#923), and a unit that systemd
// finds in another folder is not termp's to stop. A service that is just starting is on as well.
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
		{"dangling link", unit, dangling, "", true}, // no unit either (#1127)
		{"no unit", ".config/systemd/user/other.service", file, "", true},
		{"link loop, service starting", unit, loop, "", true},
		{"no unit, service starting", ".config/systemd/user/other.service", file, "", true},
		{"no unit, and a unit in another folder", ".config/systemd/user/other.service", file, "enabled\n", false},
		{"no unit, and a unit made by systemd-run", ".config/systemd/user/other.service", file, "transient\n", false},
		{"no unit, and the user masked one until the next start", ".config/systemd/user/other.service", file, "masked-runtime\n", false},
		{"no unit, in the words of an older systemd", ".config/systemd/user/other.service", file,
			"Failed to get unit file state for " + ServiceName + ": No such file or directory\n", true},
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
				manager := Manager{GOOS: "linux", Runner: &answers{runner, test.enabled, strings.Contains(test.name, "starting")}, Executable: systemdTestExe}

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
					slices.Contains(runner.calls, "systemctl --user disable --now "+ServiceName) != (stops && state.Blocked == "") {
					t.Errorf("service running: %t, calls = %q; want it stopped: %t, and disable only without a unit", runner.running, runner.calls, stops)
				}
			})
		}
	}
}

// answers gives enabled, when it is not "", for is-enabled, and "activating" for a running service that is starting.
type answers struct {
	*systemdRunner
	enabled  string
	starting bool
}

func (r *answers) Run(name string, args ...string) ([]byte, error) {
	if r.enabled != "" && args[1] == "is-enabled" {
		if r.enabled != "enabled\n" && r.enabled != "transient\n" {
			return []byte(r.enabled), simulatedExitError{code: 1}
		}
		return []byte(r.enabled), nil
	}
	if r.starting && r.running && args[1] == "is-active" {
		return []byte("activating\n"), simulatedExitError{code: 3}
	}
	return r.systemdRunner.Run(name, args...)
}

// The links that enable a unit are removed when only the unit itself is out of reach, or gone (#1127), and a
// folder that prevents it is named before the service is stopped, as for a unit termp can read (#1056, #1094).
func TestSystemdBlockedUnitIsNoLongerEnabled(t *testing.T) {
	t.Run("link loop", func(t *testing.T) { testNoLongerEnabled(t, 259, true, false) })
	t.Run("no unit", func(t *testing.T) { testNoLongerEnabled(t, 259, false, false) })
	t.Run("no unit, systemd 255 refuses to disable it", func(t *testing.T) { testNoLongerEnabled(t, 255, false, false) })
	t.Run("no unit, the folder of the links is a link", func(t *testing.T) { testNoLongerEnabled(t, 255, false, true) })
}

func testNoLongerEnabled(t *testing.T, version int, loop, linked bool) {
	path := filepath.Join(fakeHome(t), ".config", "systemd", "user", ServiceName)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if loop {
		err = errors.Join(err, os.Symlink(path, path))
	}
	if linked {
		outside := t.TempDir()
		err = errors.Join(err, os.Symlink(outside, filepath.Join(filepath.Dir(path), "default.target.wants")))
	}
	if err != nil {
		t.Fatal(err)
	}
	runner := newSystemdRunner(t, version, path, true, true)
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
	if _, err := os.Readlink(path); loop && err != nil {
		t.Errorf("the user's link is gone: %v", err)
	}
}

// #1133: a link left of a unit that is gone would enable the next one of that name. After the uninstall
// there is none, and an install puts back the one that systemd makes.
func TestSystemdInstallAfterALeftoverLinkWasRemoved(t *testing.T) {
	path := filepath.Join(fakeHome(t), ".config", "systemd", "user", ServiceName)
	runner := newSystemdRunner(t, 259, path, false, true)
	manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}
	second := filepath.Join(filepath.Dir(path), "x.requires", ServiceName)
	if err := errors.Join(os.Mkdir(filepath.Dir(second), 0o755), os.Symlink(path, second)); err != nil {
		t.Fatal(err)
	}
	if state, err := manager.Uninstall(false); err != nil || !state.FolderLeft || len(enablementLinks(path)) != 0 {
		t.Errorf("state = %+v, error = %v, links = %q; want them removed", state, err, enablementLinks(path))
	}
	if state, err := manager.Install(systemdTestExe, false); err != nil || !state.Installed || !slices.Equal(enablementLinks(path), []string{runner.link()}) {
		t.Errorf("state = %+v, error = %v, links = %q; want an install with one link", state, err, enablementLinks(path))
	}
}
