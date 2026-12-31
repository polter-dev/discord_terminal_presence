//go:build unix

package service

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// boundedAction runs action. When that waits on the pipe at path, it releases the pipe and ends
// the test as failed.
func boundedAction(t *testing.T, path string, action func() (State, error)) (state State, err error) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		state, err = action()
	}()
	select {
	case <-done:
		return state, err
	case <-time.After(2 * time.Second):
		t.Error("did not return in 2 s")
	}
	for {
		// Both ends at once end a wait for a writer and one for a reader.
		if pipe, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			time.Sleep(10 * time.Millisecond)
			_ = pipe.Close()
		}
		select {
		case <-done:
			t.FailNow()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// #939: the refusal advised `install --force` for a definition that no install can replace,
// where it failed or waited on a pipe forever; #1005: and for a read-only one, where the write
// was refused. Everything a refusal names must work.
func TestRefusalAdviceWorksForDefinitionThatCannotBeReplaced(t *testing.T) {
	const uninstallAdvice = "; run `termp autostart uninstall --force` to remove it"
	const folderAdvice = "; it is a folder, so run `termp autostart uninstall --force`, then move or remove the folder yourself if it is still there"
	const readOnlyAdvice = "; it is read-only, so run `termp autostart uninstall --force` to remove it"
	readOnly := func(t *testing.T, path, file string) error {
		content := releasedUnit("/opt/foreign/daemon")
		if strings.HasSuffix(path, ".plist") {
			content = plistWith("<key>Program</key><string>/opt/foreign/daemon</string>")
		}
		if err := os.WriteFile(file, []byte(content), 0o444); err != nil {
			return err
		}
		if handle, err := os.OpenFile(file, os.O_WRONLY, 0); err == nil {
			_ = handle.Close()
			t.Skip("test account can write mode-0444 files")
		}
		return nil
	}
	filledFolder := func(path string) error {
		if err := os.Mkdir(path, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(path, "mine"), []byte("mine"), 0o644)
	}
	for kind, fixture := range map[string]struct {
		create   func(t *testing.T, path string) error
		advice   string
		leftOver bool // uninstall --force turns autostart off and leaves it in place
	}{
		"unreadable file": {func(t *testing.T, path string) error {
			if err := os.WriteFile(path, []byte("existing definition"), 0o600); err != nil {
				return err
			}
			makeUnreadable(t, path)
			return nil
		}, uninstallAdvice, false},
		"link to an unreadable file": {func(t *testing.T, path string) error {
			if err := os.WriteFile(path+".target", []byte("mine"), 0o600); err != nil {
				return err
			}
			makeUnreadable(t, path+".target")
			return os.Symlink(path+".target", path)
		}, uninstallAdvice, false},
		"pipe": {func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0o600) }, uninstallAdvice, false},
		"link to a pipe": {func(_ *testing.T, path string) error {
			if err := syscall.Mkfifo(path+".target", 0o600); err != nil {
				return err
			}
			return os.Symlink(path+".target", path)
		}, uninstallAdvice, false},
		"socket": {func(t *testing.T, path string) error {
			t.Chdir(filepath.Dir(path)) // a socket's path may have about 100 bytes
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Base(path), Net: "unix"})
			if err != nil {
				return err
			}
			listener.SetUnlinkOnClose(false)
			return listener.Close()
		}, uninstallAdvice, false},
		"link to a folder": {func(_ *testing.T, path string) error {
			if err := filledFolder(path + ".target"); err != nil {
				return err
			}
			return os.Symlink(path+".target", path)
		}, uninstallAdvice, false},
		"link to the null device": {func(_ *testing.T, path string) error { return os.Symlink(os.DevNull, path) }, uninstallAdvice, false},
		"read-only file":          {func(t *testing.T, path string) error { return readOnly(t, path, path) }, readOnlyAdvice, false},
		"link to a read-only file": {func(t *testing.T, path string) error {
			if err := readOnly(t, path, path+".target"); err != nil {
				return err
			}
			before := fileTree(t, path+".target")
			t.Cleanup(func() {
				info, err := os.Stat(path + ".target")
				if err != nil || info.Mode() != 0o444 || !maps.Equal(fileTree(t, path+".target"), before) {
					t.Errorf("the linked file was touched: %v, %v", info, err)
				}
			})
			return os.Symlink(path+".target", path)
		}, readOnlyAdvice, false},
		"empty folder":       {func(_ *testing.T, path string) error { return os.Mkdir(path, 0o755) }, folderAdvice, false},
		"folder with a file": {func(_ *testing.T, path string) error { return filledFolder(path) }, folderAdvice, true},
	} {
		for _, goos := range []string{"linux", "darwin"} {
			// setup returns a check that nothing was changed and no service manager asked.
			setup := func(t *testing.T) (manager Manager, path string, checkUntouched func()) {
				path = writeDefinition(t, goos, "")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := fixture.create(t, path); err != nil {
					t.Fatal(err)
				}
				before, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				var runner Runner = &recordingRunner{}
				if goos == "linux" {
					runner = newSystemdRunner(t, 259, path, true, true)
				}
				return Manager{GOOS: goos, Runner: runner, Executable: systemdTestExe}, path, func() {
					t.Helper()
					after, err := os.Lstat(path)
					if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
						t.Errorf("definition changed: %v, %v", after, err)
					}
					if calls := runnerCalls(runner); len(calls) != 0 {
						t.Errorf("service manager calls = %q, want none", calls)
					}
				}
			}
			refused := func(t *testing.T, state State, err error) {
				t.Helper()
				if err == nil || !strings.HasSuffix(err.Error(), fixture.advice) || !state.ForeignTask {
					t.Errorf("state = %+v, error = %v; want a refusal that ends with %q", state, err, fixture.advice)
				}
			}
			for name, action := range unforcedActions {
				t.Run(goos+"/"+kind+"/"+name, func(t *testing.T) {
					manager, path, checkUntouched := setup(t)
					state, err := boundedAction(t, path, func() (State, error) { return action(manager) })
					refused(t, state, err)
					checkUntouched()
					if err == nil {
						return
					}

					follow := map[string]func(Manager) error{}
					if strings.Contains(err.Error(), "install or uninstall with --force") {
						follow["install --force"] = func(m Manager) error { _, err := m.Install(systemdTestExe, true); return err }
					}
					if strings.Contains(err.Error(), "uninstall") && strings.Contains(err.Error(), "--force") {
						follow["uninstall --force"] = func(m Manager) error { _, err := m.Uninstall(true); return err }
					}
					for advice, step := range follow {
						manager, path, _ := setup(t)
						if _, err := boundedAction(t, path, func() (State, error) { return State{}, step(manager) }); err != nil {
							t.Errorf("advised %s: %v", advice, err)
							continue
						}
						if strings.Contains(err.Error(), "move or remove the folder") {
							if err := os.Rename(path, path+".old"); err != nil && !os.IsNotExist(err) {
								t.Fatal(err)
							}
						}
						if state, err := boundedAction(t, path, func() (State, error) { return action(manager) }); err != nil || state.ForeignTask {
							t.Errorf("after the advised %s: %+v, %v", advice, state, err)
						}
					}
				})
			}
			for name, install := range map[string]func(Manager, string, bool) (State, error){
				"install --force": Manager.Install, "install definition --force": Manager.InstallDefinition,
			} {
				t.Run(goos+"/"+kind+"/"+name, func(t *testing.T) {
					manager, path, checkUntouched := setup(t)
					state, err := boundedAction(t, path, func() (State, error) { return install(manager, systemdTestExe, true) })
					refused(t, state, err)
					checkUntouched()
				})
			}
			uninstall := func(t *testing.T, manager Manager, path string) {
				state, err := boundedAction(t, path, func() (State, error) { return manager.Uninstall(true) })
				// The real launchctl opens a path it is given, and waits on a pipe forever. It can read a read-only file.
				calls := runnerCalls(manager.Runner)
				wantPath := goos == "darwin" && fixture.advice == readOnlyAdvice
				if slices.ContainsFunc(calls, func(call string) bool { return strings.Contains(call, path) }) != wantPath {
					t.Errorf("service manager calls = %q, want one that names the path: %t", calls, wantPath)
				}
				if err != nil || state.ForeignTask {
					t.Fatalf("state = %+v, error = %v; want autostart removed", state, err)
				}
				if off := len(calls) > 0 && (strings.Contains(calls[0], " disable --now ") || strings.HasPrefix(calls[0], "launchctl bootout ")); !off {
					t.Errorf("service manager calls = %q, want the service turned off first", calls)
				}
				if fixture.leftOver {
					if mine, err := os.ReadFile(filepath.Join(path, "mine")); err != nil || string(mine) != "mine" ||
						!strings.Contains(state.Message, "the folder was left in place; move or remove it yourself") {
						t.Errorf("file in the folder = %q, %v; message = %q", mine, err, state.Message)
					}
					return
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("definition left behind: %v", err)
				}
				entries, err := os.ReadDir(filepath.Dir(path))
				if err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool {
					return e.Name() != filepath.Base(path)+".target" && e.Name() != "default.target.wants"
				}) {
					t.Errorf("folder holds %v, %v", entries, err)
				}
				if kind == "link to a folder" {
					if mine, err := os.ReadFile(filepath.Join(path+".target", "mine")); err != nil || string(mine) != "mine" {
						t.Errorf("file in the linked folder = %q, %v", mine, err)
					}
				}
			}
			if goos == "darwin" {
				t.Run(goos+"/"+kind+"/uninstall --force", func(t *testing.T) {
					manager, path, _ := setup(t)
					uninstall(t, manager, path)
				})
				continue
			}
			// #1030: systemd cannot disable most of these.
			for _, version := range []int{255, 259} {
				for service, on := range map[string]struct{ running, enabled bool }{
					"running": {true, true}, "stopped": {false, true}, "never on": {false, false},
				} {
					t.Run(fmt.Sprintf("%s/%s/uninstall --force/systemd %d, service %s", goos, kind, version, service), func(t *testing.T) {
						manager, path, _ := setup(t)
						if err := os.RemoveAll(filepath.Join(filepath.Dir(path), "default.target.wants")); err != nil {
							t.Fatal(err)
						}
						runner := newSystemdRunner(t, version, path, on.running, on.enabled)
						manager.Runner = runner
						uninstall(t, manager, path)
						runner.checkOff(t)
						if !slices.Contains(runner.calls, "systemctl --user daemon-reload") {
							t.Errorf("systemctl calls = %q, want systemd to forget the unit", runner.calls)
						}
					})
				}
			}
		}
	}
}

func runnerCalls(runner Runner) []string {
	if systemd, ok := runner.(*systemdRunner); ok {
		return systemd.calls
	}
	return runner.(*recordingRunner).calls
}

// #942: drop-ins in a folder that cannot be listed were left behind without a word.
func TestSystemdForcedUninstallWarnsAboutDropInFolderThatCannotBeListed(t *testing.T) {
	const warning = "the drop-in folder could not be read, so any drop-in files in it were left in place and will apply again if autostart is reinstalled: open DIR: "
	unreadable := func(t *testing.T, dir string) error {
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "a.conf"), []byte("[Service]\nNice=5\n"), 0o644); err != nil {
			return err
		}
		t.Cleanup(func() {
			_ = os.Chmod(dir, 0o755)
			if _, err := os.Stat(filepath.Join(dir, "a.conf")); err != nil {
				t.Errorf("drop-in was touched: %v", err)
			}
		})
		if err := os.Chmod(dir, 0); err != nil {
			return err
		}
		if _, err := os.ReadDir(dir); err == nil {
			t.Skip("test account can list mode-000 folders")
		}
		return nil
	}
	// uninstall removes a unit with what create puts in the place of its drop-in folder.
	uninstall := func(t *testing.T, unit string, create func(t *testing.T, dir string) error) (message, calls string) {
		path := writeDefinition(t, "linux", unit)
		dir := path + ".d"
		if err := create(t, dir); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Lstat(dir)
		runner := newSystemdRunner(t, 259, path, true, true)
		state, err := boundedAction(t, dir, func() (State, error) {
			return Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}.Uninstall(true)
		})
		if err != nil || state.ForeignTask {
			t.Errorf("Uninstall(force) = %+v, %v; want it to succeed", state, err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("unit left behind: %v", err)
		}
		if after, _ := os.Lstat(dir); (before == nil) != (after == nil) || before != nil && (!os.SameFile(before, after) || before.Mode() != after.Mode()) {
			t.Errorf("drop-in folder changed from %v to %v", before, after)
		}
		runner.checkOff(t)
		return strings.ReplaceAll(state.Message, dir, "DIR"), strings.Join(runner.calls, "\n")
	}
	for name, folder := range map[string]struct {
		want   string
		create func(t *testing.T, dir string) error
	}{
		"unreadable": {warning + "permission denied", unreadable},
		"link to an unreadable folder": {warning + "permission denied", func(t *testing.T, dir string) error {
			if err := unreadable(t, dir+".target"); err != nil {
				return err
			}
			return os.Symlink(dir+".target", dir)
		}},
		"link loop": {warning + syscall.ELOOP.Error(), func(_ *testing.T, dir string) error { return os.Symlink(filepath.Base(dir), dir) }},
		// Nothing can be left in these.
		"missing":       {"", func(*testing.T, string) error { return nil }},
		"empty":         {"", func(_ *testing.T, dir string) error { return os.Mkdir(dir, 0o755) }},
		"file":          {"", func(_ *testing.T, dir string) error { return os.WriteFile(dir, nil, 0o600) }},
		"dangling link": {"", func(_ *testing.T, dir string) error { return os.Symlink("missing", dir) }},
		"pipe":          {"", func(_ *testing.T, dir string) error { return syscall.Mkfifo(dir, 0o600) }},
	} {
		for owner, unit := range map[string]string{"own": ownSystemdUnit, "foreign": releasedUnit("/opt/foreign/daemon")} {
			t.Run(name+"/"+owner, func(t *testing.T) {
				const isActive = "systemctl --user is-active termp.service"
				const queries = "systemctl --user is-enabled termp.service\n" + isActive
				wantCalls := "systemctl --user disable --now termp.service\n" + isActive + "\nsystemctl --user daemon-reload\n" + queries
				if owner == "own" && folder.want == "" {
					// systemd is asked about termp's own unit first, and disable needs no check afterwards.
					wantCalls = queries + "\nsystemctl --user disable --now termp.service\nsystemctl --user daemon-reload\n" + queries
				} else if name == "unreadable" { // here disable fails, and the daemon runs on (#1030)
					wantCalls = strings.Replace(wantCalls, isActive, isActive+"\nsystemctl --user stop termp.service\n"+isActive, 1)
				}
				message, calls := uninstall(t, unit, folder.create)
				if message != folder.want {
					t.Errorf("message = %q, want %q", message, folder.want)
				}
				if calls != wantCalls {
					t.Errorf("systemctl calls = %q, want %q", calls, wantCalls)
				}
			})
		}
	}
}

// plistRunner answers every launchctl call alike and keeps the plists it was given.
type plistRunner struct {
	out    string
	err    error
	plists []string
}

func (r *plistRunner) Run(_ string, args ...string) ([]byte, error) {
	if args[0] == "bootout" || args[0] == "unload" {
		content, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		r.plists = append(r.plists, string(content))
	}
	return []byte(r.out), r.err
}

// The plist launchctl gets instead of an unreadable one names the job, and is not left behind.
func TestForcedUninstallRemovesTemporaryPlist(t *testing.T) {
	failed := errors.New("exit status 5")
	for name, launchctl := range map[string]struct {
		runner plistRunner
		calls  int
		fails  bool
	}{
		"unloaded":        {plistRunner{}, 1, false},
		"job not loaded":  {plistRunner{out: "Could not find specified service", err: failed}, 1, false},
		"both calls fail": {plistRunner{out: "Input/output error", err: failed}, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeDefinition(t, "darwin", "")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			_, err := Manager{GOOS: "darwin", Runner: &launchctl.runner, Executable: systemdTestExe}.Uninstall(true)
			if (err != nil) != launchctl.fails {
				t.Errorf("Uninstall(force) error = %v, want one: %t", err, launchctl.fails)
			}
			plists := launchctl.runner.plists
			if len(plists) != launchctl.calls || slices.ContainsFunc(plists, func(plist string) bool {
				return !strings.Contains(plist, "<string>"+Label+"</string>")
			}) {
				t.Errorf("launchctl got the plists %q, want %d with the job's label", plists, launchctl.calls)
			}
			if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
				t.Errorf("temporary folder holds %v, %v; want nothing", left, err)
			}
		})
	}
}
