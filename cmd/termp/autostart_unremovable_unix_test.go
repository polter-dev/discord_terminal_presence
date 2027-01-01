//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// closeFolder makes folder read-only until the test ends.
func closeFolder(t *testing.T, folder string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may change any folder")
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	if err := os.Chmod(folder, 0o555); err != nil {
		t.Error(err)
	}
}

func commandNamed(t *testing.T, name string) matrixCommand {
	t.Helper()
	for _, command := range matrixCommands() {
		if command.name == name {
			return command
		}
	}
	t.Fatalf("no command %q", name)
	return matrixCommand{}
}

// runCell runs the command in env as it is now and returns what it printed.
func runCell(t *testing.T, env *matrixEnv, name string) string {
	t.Helper()
	env.runner.calls = nil
	var cell matrixCell
	commandNamed(t, name).run(t, env, &cell)
	return strings.ReplaceAll(cell.text, env.home, "HOME")
}

// #1056: a removal that termp can see will fail turned the service off, and `uninstall --all` stopped
// the daemon, before it failed. Now it changes nothing and says what to do first, and then it works.
func TestUninstallRefusesBeforeItChangesAnything(t *testing.T) {
	const ownUnit = "autostart definition HOME/.config/systemd/user/termp.service was not removed"
	pipe := func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0o600) }
	for name, definition := range map[string]struct {
		goos   string
		build  func(*testing.T, *matrixEnv)
		own    bool
		reason string
	}{
		"darwin, termp's own": {"darwin", matrixDarwin(matrixPlist(""), true, ""), true,
			"autostart definition HOME/Library/LaunchAgents/dev.termp.daemon.plist was not removed"},
		"darwin, foreign": {"darwin", matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, ""), false,
			`launchd plist HOME/Library/LaunchAgents/dev.termp.daemon.plist belongs to a different installation: targets "/opt/homebrew/bin/termp", running executable is "/bin/sh"`},
		"linux, termp's own": {"linux", matrixLinux(matrixUnit("", ""), "", true), true, ownUnit},
		"linux, foreign": {"linux", matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true), false,
			`systemd unit HOME/.config/systemd/user/termp.service belongs to a different installation: targets "/opt/other/bin/termp", running executable is "/bin/sh"`},
		"linux, drop-in": {"linux", matrixLinux(matrixUnit("", ""), matrixHook, true), false,
			"systemd unit HOME/.config/systemd/user/termp.service ownership could not be verified because of drop-in files that may change what it runs: HOME/.config/systemd/user/termp.service.d/override.conf"},
		// atUnitPath fails the test on any systemctl call while the pipe is there (#1031).
		"linux, pipe": {"linux", atUnitPath(pipe).build, false,
			"systemd unit HOME/.config/systemd/user/termp.service is a pipe, not a file, so systemd was not asked about it"},
		"linux, link to a pipe": {"linux", atUnitPath(linkTo(pipe)).build, false,
			"systemd unit HOME/.config/systemd/user/termp.service is a pipe, not a file, so systemd was not asked about it"},
	} {
		for place, obstacle := range map[string]struct {
			put    func(t *testing.T, path string)
			advice string // FOLDER and PATH are the definition's
		}{
			"0555 folder": {func(t *testing.T, path string) { closeFolder(t, filepath.Dir(path)) },
				"it is in a folder you cannot write to (FOLDER); make that folder writable first"},
			"locked folder": {func(t *testing.T, path string) { lockFile(t, filepath.Dir(path)) },
				"it is in a locked folder (FOLDER); unlock that folder first"},
			"locked": {func(t *testing.T, path string) {
				if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
					t.Skip("locks regular files only")
				}
				lockFile(t, path)
			}, "it is locked; unlock PATH first"},
		} {
			for _, command := range []string{
				"autostart uninstall", "autostart uninstall --force", "uninstall --all", "uninstall --all --force",
				"setup, start at login on -> off", "setup, start at login off -> off",
			} {
				if !definition.own && !commandNamed(t, command).forced {
					continue // refused before #1056 already
				}
				t.Run(name+"/"+place+"/"+command, func(t *testing.T) {
					env := newMatrixEnv(t, definition.goos, matrixState{build: definition.build})
					path := env.manager.DefinitionState().Path
					obstacle.put(t, path)
					stops := 0
					stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 4242, true, nil }
					before, state := env.definition(), env.manager.StatusContext(t.Context())
					if hint := runCell(t, env, "stop"); definition.own && !strings.Contains(hint, `Autostart is on — run "termp autostart disable"`) {
						t.Errorf("stop: %s", hint)
					}

					text := runCell(t, env, command)
					folder := strings.Replace(filepath.Dir(path), env.home, "HOME", 1)
					want := definition.reason + "; termp cannot change or remove it: " +
						strings.NewReplacer("FOLDER", folder, "PATH", folder+"/"+filepath.Base(path)).Replace(obstacle.advice)
					switch {
					case strings.HasPrefix(command, "setup"):
						want = "setup failed: " + want + " / config: saved, then put back (the other choice is lost)"
					case strings.HasPrefix(command, "uninstall --all"):
						want = "(daemon left running) / (config kept) / error: " + want
					default:
						want = "error: " + want
					}
					if text != want {
						t.Errorf("\n got: %s\nwant: %s", text, want)
					}
					if changes := env.runner.summary(false); changes != "nothing" || stops != 0 {
						t.Errorf("service manager changes: %s; daemon stops: %d; want none", changes, stops)
					}
					if after := env.manager.StatusContext(t.Context()); env.definition() != before || after != state {
						t.Errorf("definition %q is now %q; state %+v is now %+v", before, env.definition(), state, after)
					}

					// Do what the text says, no more, and run the same command again.
					var fix *exec.Cmd
					if _, advice, found := strings.Cut(text, "unlock HOME"); found {
						file, _, _ := strings.Cut(advice, " first")
						fix = exec.Command("/usr/bin/chflags", "nouchg", env.home+file)
					} else if strings.Contains(text, "unlock that folder first") {
						fix = exec.Command("/usr/bin/chflags", "nouchg", filepath.Dir(path))
					} else {
						fix = exec.Command("/bin/chmod", "u+w", filepath.Dir(path))
					}
					if out, err := fix.CombinedOutput(); err != nil {
						t.Fatalf("%v: %s", err, out)
					}
					text = runCell(t, env, command)
					if _, err := os.Lstat(path); !os.IsNotExist(err) || strings.Contains(text, "error: ") || strings.Contains(text, "failed") {
						t.Errorf("after following the advice: %s; definition: %v", text, err)
					}
					if place == "locked" {
						matrixFile(t, path, nil) // lockFile unlocks it once more
					}
				})
			}
		}
	}
}

// #1056: where nothing predicts that the removal fails, the error says what was already done.
func TestUninstallThatFailsLateSaysTheServiceIsOff(t *testing.T) {
	for name, definition := range map[string]struct {
		goos  string
		build func(*testing.T, *matrixEnv)
	}{
		"darwin, termp's own": {"darwin", matrixDarwin(matrixPlist(""), true, "")},
		"darwin, foreign":     {"darwin", matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, "")},
		"linux, termp's own":  {"linux", matrixLinux(matrixUnit("", ""), "", true)},
		"linux, foreign":      {"linux", matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true)},
	} {
		t.Run(name, func(t *testing.T) {
			env := newMatrixEnv(t, definition.goos, matrixState{build: definition.build})
			path := env.manager.DefinitionState().Path
			answer := env.runner.answer
			env.runner.answer = func(call string) (string, error) {
				if strings.Contains(call, " disable ") || strings.Contains(call, " bootout ") {
					closeFolder(t, filepath.Dir(path)) // after termp has looked
				}
				return answer(call)
			}
			shown := strings.Replace(path, env.home, "HOME", 1)
			want := "error: the service was turned off, but its definition is still in place: remove " + shown +
				": permission denied; once it can be removed, run this command again"
			if text := runCell(t, env, "autostart uninstall --force"); text != want {
				t.Errorf("\n got: %s\nwant: %s", text, want)
			}
			if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			env.runner.answer = answer
			text := runCell(t, env, "autostart uninstall --force")
			if _, err := os.Lstat(path); !os.IsNotExist(err) || strings.Contains(text, "error: ") {
				t.Errorf("run again: %s; definition: %v", text, err)
			}
		})
	}
}

// #1031, #1056: an ACL that denies only the deletion is not seen in advance. systemd must still not
// be asked when the pipe could not be removed; atUnitPath fails the test on any call.
func TestPipeThatCannotBeRemovedKeepsSystemdOut(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS can deny the deletion of one file")
	}
	env := newMatrixEnv(t, "linux", atUnitPath(func(t *testing.T, path string) error {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			return err
		}
		t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", path).Run() })
		out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", path).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}))
	text := runCell(t, env, "autostart uninstall --force")
	want := "error: remove HOME/.config/systemd/user/termp.service: permission denied"
	if calls := env.runner.summary(true); text != want || calls != "nothing" || env.definition() == "" {
		t.Errorf("text = %s; calls: %s; pipe: %q; want %s and no call", text, calls, env.definition(), want)
	}
}

// A writable foreign definition in a folder the user cannot write to can be replaced in place, but
// not removed (#1005). Known limit: the refusal of an unforced command still names both.
func TestWritableDefinitionInClosedFolder(t *testing.T) {
	for goos, build := range map[string]func(*testing.T, *matrixEnv){
		"darwin": matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, ""),
		"linux":  matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true),
	} {
		t.Run(goos, func(t *testing.T) {
			env := newMatrixEnv(t, goos, matrixState{build: build})
			closeFolder(t, filepath.Dir(env.manager.DefinitionState().Path))
			for _, command := range []string{"autostart install", "autostart uninstall"} {
				if text := runCell(t, env, command); !strings.HasSuffix(text, "; re-run autostart install or uninstall with --force to take it over") {
					t.Errorf("%s: %s", command, text)
				}
			}
			if text := runCell(t, env, "autostart uninstall --force"); !strings.Contains(text, "make that folder writable first") || env.runner.summary(false) != "nothing" {
				t.Errorf("uninstall --force: %s; calls: %s", text, env.runner.summary(true))
			}
			if text := runCell(t, env, "autostart install --force"); text != "done" || !env.manager.Status().Installed {
				t.Errorf("install --force: %s; %+v", text, env.manager.Status())
			}
		})
	}
}

// A folder in the definition's place may stay after a forced uninstall, which succeeds all the
// same, so a closed folder around it refuses nothing, and `stop` offers that command (#1056).
func TestFolderAtDefinitionPathIsNoObstacle(t *testing.T) {
	for goos, build := range map[string]func(*testing.T, *matrixEnv){
		"darwin": matrixDarwin(nil, true, ""),
		"linux":  atUnitPath(func(_ *testing.T, path string) error { return os.Mkdir(path, 0o755) }).build,
	} {
		t.Run(goos, func(t *testing.T) {
			env := newMatrixEnv(t, goos, matrixState{build: build})
			path := env.manager.DefinitionState().Path
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			closeFolder(t, filepath.Dir(path))
			if text := runCell(t, env, "stop"); !strings.Contains(text, `or "termp autostart uninstall --force" to remove it`) {
				t.Errorf("stop: %s", text)
			}
			for _, command := range []string{"autostart uninstall --force", "uninstall --all --force"} {
				if text := runCell(t, env, command); strings.Contains(text, "error: ") ||
					!strings.Contains(text, "turned autostart off: ") || !strings.Contains(text, "the folder was left in place") {
					t.Errorf("%s: %s", command, text)
				}
			}
		})
	}
}
