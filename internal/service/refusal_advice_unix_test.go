//go:build unix

package service

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// boundedAction runs action and fails when it waits on the pipe at path, which it then releases.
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
			return state, err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// #939: the refusal advised `install --force` for a definition that no install can replace,
// where it failed or waited on a pipe forever. Everything a refusal names must work.
func TestRefusalAdviceWorksForDefinitionThatCannotBeRead(t *testing.T) {
	const uninstallAdvice = "; run `termp autostart uninstall --force` to remove it"
	const folderAdvice = "; it is a folder, so run `termp autostart uninstall --force`, then move or remove the folder yourself if it is still there"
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
		"pipe": {func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0o600) }, uninstallAdvice, false},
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
		"empty folder":            {func(_ *testing.T, path string) error { return os.Mkdir(path, 0o755) }, folderAdvice, false},
		"folder with a file":      {func(_ *testing.T, path string) error { return filledFolder(path) }, folderAdvice, true},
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
				runner := &recordingRunner{}
				return Manager{GOOS: goos, Runner: runner, Executable: systemdTestExe}, path, func() {
					t.Helper()
					after, err := os.Lstat(path)
					if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
						t.Errorf("definition changed: %v, %v", after, err)
					}
					if len(runner.calls) != 0 {
						t.Errorf("service manager calls = %q, want none", runner.calls)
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
						if state, err := action(manager); err != nil || state.ForeignTask {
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
			t.Run(goos+"/"+kind+"/uninstall --force", func(t *testing.T) {
				manager, path, _ := setup(t)
				state, err := boundedAction(t, path, func() (State, error) { return manager.Uninstall(true) })
				// The real launchctl opens a path it is given, and waits on a pipe forever.
				calls := manager.Runner.(*recordingRunner).calls
				if slices.ContainsFunc(calls, func(call string) bool { return strings.Contains(call, path) }) {
					t.Errorf("service manager calls = %q, want none that names the path", calls)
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
				if err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != filepath.Base(path)+".target" }) {
					t.Errorf("folder holds %v, %v", entries, err)
				}
				if kind == "link to a folder" {
					if mine, err := os.ReadFile(filepath.Join(path+".target", "mine")); err != nil || string(mine) != "mine" {
						t.Errorf("file in the linked folder = %q, %v", mine, err)
					}
				}
			})
		}
	}
}
