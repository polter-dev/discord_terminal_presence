//go:build unix

package service

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// systemdRunner answers like a real `systemctl --user` whose unit is at path (#1030). The texts,
// the exit statuses and what is left after each call were measured on Ubuntu runners with
// systemd 255 and 259. Its enablement link is a real link beside the unit.
type systemdRunner struct {
	recordingRunner
	version int
	path    string
	running bool
	stuck   bool // the daemon cannot be stopped
	blocked bool // it was asked with a pipe at path (#1031)

	asked func() // what happens once it is asked, after termp has looked (#1094)
}

func newSystemdRunner(t *testing.T, version int, path string, running, enabled bool) *systemdRunner {
	t.Helper()
	r := &systemdRunner{version: version, path: path, running: running}
	if enabled {
		r.enable()
	}
	return r
}

func (r *systemdRunner) link() string {
	return filepath.Join(filepath.Dir(r.path), "default.target.wants", ServiceName)
}

func (r *systemdRunner) enabled() bool {
	_, err := os.Lstat(r.link())
	return err == nil
}

func (r *systemdRunner) enable() {
	_ = os.MkdirAll(filepath.Dir(r.link()), 0o755)
	_ = os.Symlink(r.path, r.link())
}

// unreadable is systemd's error for the unit, "" when it can be read.
func (r *systemdRunner) unreadable() string {
	item, err := os.Lstat(r.path)
	if err != nil {
		return "does not exist"
	}
	info, err := os.Stat(r.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "does not exist"
	case err != nil:
		return err.Error()
	case info.IsDir():
		return "File " + ServiceName + ": Is a directory"
	case info.Mode()&os.ModeSocket != 0:
		return "File " + ServiceName + ": No such device or address"
	case !info.Mode().IsRegular():
		return "" // the null device; Run answers for a pipe
	}
	if file, err := os.Open(r.path); err == nil {
		_ = file.Close()
		return ""
	}
	if item.Mode()&os.ModeSymlink != 0 {
		return "Access denied"
	}
	return "does not exist"
}

func (r *systemdRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if r.asked != nil {
		r.asked()
	}
	answer := func(code int, text string) ([]byte, error) {
		if code == 0 {
			return []byte(text), nil
		}
		return []byte(text), simulatedExitError{code: code}
	}
	if info, err := os.Stat(r.path); err == nil && info.Mode()&os.ModeNamedPipe != 0 {
		r.blocked = true // the real one opens the pipe and answers nobody any more
	}
	if r.blocked {
		return answer(1, "Connection timed out\n")
	}
	stop := func() ([]byte, error) {
		if r.stuck {
			return answer(1, "Failed to stop "+ServiceName+": Connection timed out\n")
		}
		if !r.running {
			return answer(5, "Failed to stop "+ServiceName+": Unit "+ServiceName+" not loaded.\n")
		}
		r.running = false
		return answer(0, "")
	}
	unreadable := r.unreadable()
	switch strings.Join(args[1:], " ") {
	case "disable --now " + ServiceName:
		if unreadable == "does not exist" {
			if r.version < 256 {
				return answer(1, "Failed to disable unit: Unit file "+ServiceName+" does not exist.\n")
			}
			if !r.enabled() {
				return answer(1, "Failed to disable unit: Unit "+ServiceName+" does not exist\n")
			}
		} else if unreadable != "" {
			return answer(1, "Failed to disable unit: "+unreadable+"\n")
		}
		if target, _ := os.Readlink(r.path); target == os.DevNull {
			_, _ = stop() // a masked unit: the enablement link stays
			return answer(0, "Unit "+r.path+" is masked, ignoring.\n")
		}
		if err := os.Remove(r.link()); errors.Is(err, fs.ErrPermission) {
			return answer(1, "Failed to disable unit: Access denied\n")
		}
		if _, err := os.ReadDir(r.path + ".d"); errors.Is(err, fs.ErrPermission) && unreadable == "" {
			if info, _ := os.Lstat(r.path + ".d"); info.IsDir() { // a link to such a folder does no harm
				return answer(1, "Failed to disable unit: Access denied\n")
			}
		}
		if unreadable == "" && !r.running {
			return answer(0, "")
		}
		return stop()
	case "stop " + ServiceName:
		return stop()
	case "enable --now " + ServiceName, "enable " + ServiceName:
		if unreadable != "" {
			return answer(1, "Failed to enable unit: "+unreadable+"\n")
		}
		r.enable()
		r.running = r.running || args[2] == "--now"
	case "is-active " + ServiceName:
		if r.running {
			return answer(0, "active\n")
		}
		return answer(3, "inactive\n")
	case "is-enabled " + ServiceName:
		switch {
		case unreadable == "does not exist":
			return answer(4, "not-found\n")
		case unreadable != "":
			return answer(1, "Failed to get unit file state for "+ServiceName+": "+unreadable+"\n")
		case r.enabled():
			return answer(0, "enabled\n")
		}
		return answer(1, "disabled\n")
	}
	return answer(0, "")
}

// checkOff fails the test unless the daemon has ended and nothing starts it at login.
func (r *systemdRunner) checkOff(t *testing.T) {
	t.Helper()
	if r.running || r.enabled() {
		t.Errorf("daemon running: %t, enablement link left: %t; want neither; calls = %q", r.running, r.enabled(), r.calls)
	}
}

// #1030: a forced uninstall must not report success, or remove the definition, while the service is on.
func TestSystemdForcedUninstallFailsWhileServiceIsOn(t *testing.T) {
	for kind, create := range map[string]func(path string) error{
		"empty folder":            func(path string) error { return os.Mkdir(path, 0o755) },
		"link to the null device": func(path string) error { return os.Symlink(os.DevNull, path) }, // disable exits 0
	} {
		for name, test := range map[string]struct {
			breakIt func(t *testing.T, r *systemdRunner)
			want    string
			running bool
		}{
			"daemon cannot be stopped": {func(_ *testing.T, r *systemdRunner) { r.stuck = true },
				`(systemctl is-active says "active"); run ` + "`systemctl --user stop termp.service` and try again", true},
			"link cannot be removed": {func(t *testing.T, r *systemdRunner) {
				folder := filepath.Dir(r.link())
				t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
				r.asked = func() {
					if err := os.Chmod(folder, 0o555); err != nil {
						t.Fatal(err)
					}
				}
				if syscall.Geteuid() == 0 {
					t.Skip("root may change any folder")
				}
			}, "the daemon is stopped, but would start again at login: remove ", false},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				path := writeDefinition(t, "linux", "")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := create(path); err != nil {
					t.Fatal(err)
				}
				runner := newSystemdRunner(t, 259, path, true, true)
				test.breakIt(t, runner)
				_, err := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}.Uninstall(true)
				if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "<nil>") {
					t.Errorf("Uninstall(force) error = %v, want one with %q", err, test.want)
				}
				if _, err := os.Lstat(path); err != nil {
					t.Errorf("definition removed while the service is on: %v", err)
				}
				if runner.running != test.running || !runner.enabled() {
					t.Errorf("daemon running: %t, enabled: %t", runner.running, runner.enabled())
				}
			})
		}
	}
}

// Each systemctl call to a manager that does not answer takes 25 seconds.
func TestSystemdForcedUninstallStopsAtSystemdThatDoesNotAnswer(t *testing.T) {
	path := writeDefinition(t, "linux", releasedUnit("/opt/foreign/daemon"))
	const disable = "systemctl --user disable --now " + ServiceName
	runner := &recordingRunner{
		fail: map[string]error{disable: simulatedExitError{code: 1}},
		out:  map[string]string{disable: "Failed to disable unit: Connection timed out\n"},
	}
	_, err := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}.Uninstall(true)
	want := "systemctl disable failed; service definition kept at " + path + " so uninstall can be retried: exit status 1: Failed to disable unit: Connection timed out"
	if err == nil || err.Error() != want {
		t.Errorf("Uninstall(force) error = %v, want %s", err, want)
	}
	if got := strings.Join(runner.calls, "\n"); got != disable {
		t.Errorf("systemctl calls = %q, want only %q", got, disable)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("definition: %v, want it kept", err)
	}
}

// #1031: systemd must not be asked before the pipe is gone. So where turning the service off then
// fails, the error must not call the definition kept, and must name what still works.
func TestSystemdForcedUninstallThatFailsSaysThePipeIsGone(t *testing.T) {
	const disable, isActive = "systemctl --user disable --now " + ServiceName, "systemctl --user is-active " + ServiceName
	for name, test := range map[string]struct {
		runner recordingRunner
		want   string
	}{
		"no answer": {recordingRunner{
			fail: map[string]error{disable: simulatedExitError{code: 1}},
			out:  map[string]string{disable: "Failed to connect to bus: No medium found\n"},
		}, "systemctl disable failed; REMOVED: exit status 1: Failed to connect to bus: No medium found"},
		"daemon cannot be stopped": {recordingRunner{out: map[string]string{isActive: "active\n"}},
			"autostart could not be turned off; REMOVED: the daemon may still be running "},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeDefinition(t, "linux", "")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			state, err := Manager{GOOS: "linux", Runner: &test.runner, Executable: systemdTestExe}.Uninstall(true)
			want := strings.Replace(test.want, "REMOVED", path+" was a pipe, not a file, and was removed first; run `termp stop` if the daemon still runs", 1)
			if err == nil || !strings.HasPrefix(err.Error(), want) || state.Installed {
				t.Errorf("Uninstall(force) = %+v, %v; want an error that starts with %q", state, err, want)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("pipe left behind: %v", err)
			}
		})
	}
}

// fileTree maps everything below root to its kind and content; links are not followed.
func fileTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		content := ""
		switch entry.Type() {
		case fs.ModeSymlink:
			content, err = os.Readlink(path)
		case 0:
			var data []byte
			data, err = os.ReadFile(path)
			content = string(data)
		}
		name, _ := filepath.Rel(root, path)
		tree[name] = entry.Type().String() + " " + content
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// #1030: a forced uninstall removes links by hand. Only those that start termp may go.
func TestSystemdForcedUninstallRemovesOnlyTermpsEnablementLinks(t *testing.T) {
	const user = "home/.config/systemd/user/"
	for name, wants := range map[string]string{
		"plain wants folder": user + "default.target.wants/",
		// As a dotfiles manager may set it up: systemd reads the links through it.
		"wants folder is a link to an outside folder": "home/dotfiles/wants/",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeDefinition(t, "linux", "")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			root := strings.TrimSuffix(path, "/"+user+ServiceName)
			if root == path {
				t.Fatalf("unit path %s is not in %s", path, user)
			}
			create := func(name string, write func(path string) error) {
				t.Helper()
				full := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := write(full); err != nil {
					t.Fatal(err)
				}
			}
			file := func(path string) error { return os.WriteFile(path, []byte("mine"), 0o644) }
			folder := func(path string) error { return os.Mkdir(path, 0o755) }
			link := func(target string) func(string) error {
				return func(path string) error { return os.Symlink(filepath.Join(root, target), path) }
			}

			create(user+ServiceName, folder)
			create(wants+"keep", file)
			if wants != user+"default.target.wants/" {
				create(user+"default.target.wants", link(wants))
			}
			for _, unit := range []string{"other.service", "xtermp.service", "termp.service.bak"} {
				create(user+unit, file)
				create(wants+unit, link(user+unit))
			}
			create(user+"file.wants/"+ServiceName, file)
			create(user+"folder.wants/"+ServiceName, folder)
			create(user+"x.upholds/"+ServiceName, link(user+ServiceName))
			create(user+"sub/z.wants/"+ServiceName, link(user+ServiceName))
			create(user+"y.requires/"+ServiceName, link(user+ServiceName))
			runner := newSystemdRunner(t, 259, path, true, true)

			want := fileTree(t, root)
			for _, gone := range []string{user + ServiceName, wants + ServiceName, user + "y.requires/" + ServiceName} {
				if _, ok := want[gone]; !ok {
					t.Fatalf("the fixture has no %s", gone)
				}
				delete(want, gone)
			}
			if _, err := (Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}).Uninstall(true); err != nil {
				t.Fatal(err)
			}
			got := fileTree(t, root)
			for name, content := range want {
				if got[name] != content {
					t.Errorf("%s = %q, want it untouched: %q", name, got[name], content)
				}
			}
			for name, content := range got {
				if _, ok := want[name]; !ok {
					t.Errorf("%s = %q, want it gone", name, content)
				}
			}
		})
	}
}

// Only "inactive" and "failed" say that no daemon runs.
func TestSystemdForcedUninstallTakesNoOtherAnswerForOff(t *testing.T) {
	const isActive = "systemctl --user is-active " + ServiceName
	for name, answer := range map[string]string{
		"active": "active\n", "activating": "activating\n", "deactivating": "deactivating\n", "reloading": "reloading\n",
		"empty": "\n", "bus error": "Failed to connect to bus: No medium found\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeDefinition(t, "linux", releasedUnit("/opt/foreign/daemon"))
			runner := &recordingRunner{out: map[string]string{isActive: answer}}
			_, err := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}.Uninstall(true)
			if err == nil || !strings.Contains(err.Error(), "the daemon may still be running") {
				t.Errorf("Uninstall(force) error = %v, want one that says the daemon may still be running", err)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Errorf("definition: %v, want it kept", err)
			}
		})
	}
}
