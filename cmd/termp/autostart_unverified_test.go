package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

const unverifiedTestExe = "/opt/termp/termp"

// activeServiceRunner stands in for a service manager that runs termp now, until it is
// disabled, and at login, or, when down, for one that cannot be reached.
type activeServiceRunner struct {
	calls    []string
	down     bool
	disabled bool
}

func (r *activeServiceRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if r.down {
		return []byte("Failed to connect to bus: No medium found\n"), errors.New("exit status 1")
	}
	if args[0] == "print" && !strings.Contains(strings.Join(r.calls, "\n"), "launchctl bootstrap ") {
		return []byte("Could not find service"), errors.New("exit status 113")
	}
	switch args[1] {
	case "is-enabled":
		return []byte("enabled\n"), nil
	case "is-active":
		if r.disabled {
			return []byte("inactive\n"), errors.New("exit status 3")
		}
		return []byte("active\n"), nil
	case "disable":
		r.disabled = true
	}
	return nil, nil
}

// systemdUnit writes termp's own unit plus extra lines and an optional drop-in.
func systemdUnit(t *testing.T, extra, dropIn string) (manager service.Manager, runner *activeServiceRunner, unitPath string) {
	t.Helper()
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	unitPath = filepath.Join(config, "systemd", "user", service.ServiceName)
	unit, err := service.BuildSystemdUnit(unverifiedTestExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unitPath+".d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, append(unit, extra...), 0o644); err != nil {
		t.Fatal(err)
	}
	if dropIn != "" {
		if err := os.WriteFile(filepath.Join(unitPath+".d", "override.conf"), []byte(dropIn), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runner = &activeServiceRunner{}
	return service.Manager{GOOS: "linux", Runner: runner, Executable: unverifiedTestExe}, runner, unitPath
}

const startPreHook = "[Service]\nExecStartPre=/opt/foreign/hook\n"

// setupTurnsLoginOff applies setup with start-at-login switched off and returns
// the model and the config that was saved last.
func setupTurnsLoginOff(t *testing.T, manager setupServiceManager) (tui.SetupModel, config.Config) {
	t.Helper()
	t.Setenv("SHELL", "")
	cfg := config.Default()
	cfg.StartAtLogin = true
	saved := cfg
	model := newSetupModel(cfg, func(next config.Config) (string, error) {
		saved = next
		return "/tmp/config.toml", nil
	}, manager, nil)
	var cmd tea.Cmd
	for _, key := range []tea.KeyType{tea.KeySpace, tea.KeyEnter, tea.KeyEnter} {
		var updated tea.Model
		updated, cmd = model.Update(tea.KeyMsg{Type: key})
		model = updated.(tui.SetupModel)
	}
	if cmd == nil {
		t.Fatal("setup did not return an apply command")
	}
	updated, _ := model.Update(cmd())
	return updated.(tui.SetupModel), saved
}

// #830: setup leaves alone a unit that is not provably termp's own, saves the
// choices all the same, and says that start at login is still on and why.
func TestSetupLeavesUnverifiedAutostartAndSaves(t *testing.T) {
	for _, tt := range []struct{ name, extra, dropIn string }{
		{name: "hook in the unit", extra: startPreHook},
		{name: "hook in a drop-in", dropIn: startPreHook},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager, runner, unitPath := systemdUnit(t, tt.extra, tt.dropIn)
			before, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatal(err)
			}
			model, saved := setupTurnsLoginOff(t, manager)
			if model.Err() != nil || !model.Applied() || saved.StartAtLogin {
				t.Errorf("setup error = %v, applied = %t, saved start_at_login = %t; want the choices saved", model.Err(), model.Applied(), saved.StartAtLogin)
			}
			if !strings.Contains(model.View(), "Autostart: left unchanged and may still be on") {
				t.Errorf("summary does not say autostart was left alone:\n%s", model.View())
			}
			warning := model.AutostartWarning()
			if !strings.Contains(warning, "start at login is still on and was not removed") || !strings.Contains(warning, "--force") {
				t.Errorf("warning = %q, want it to say autostart is still on and how to remove it", warning)
			}
			for _, call := range runner.calls {
				if !strings.Contains(call, " is-enabled ") && !strings.Contains(call, " is-active ") {
					t.Errorf("systemctl call %q, want only status queries", call)
				}
			}
			if after, err := os.ReadFile(unitPath); err != nil || string(after) != string(before) {
				t.Errorf("unit changed: %q, %v", after, err)
			}
		})
	}
}

func TestSetupRemovesAutostartDespiteHarmlessDropIn(t *testing.T) {
	apply := func(dropIn string) []string {
		manager, runner, unitPath := systemdUnit(t, "", dropIn)
		model, saved := setupTurnsLoginOff(t, manager)
		if model.Err() != nil || !strings.Contains(model.View(), "Autostart: removed") || saved.StartAtLogin {
			t.Fatalf("setup error = %v, saved start_at_login = %t\n%s", model.Err(), saved.StartAtLogin, model.View())
		}
		if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
			t.Fatalf("unit left behind: %v", err)
		}
		return runner.calls
	}
	plain, withDropIn := apply(""), apply("[Service]\nEnvironment=A=1\nRestart=always\n")
	if !slices.Equal(plain, withDropIn) {
		t.Errorf("systemctl calls = %q, want %q", withDropIn, plain)
	}
}

// #830: `termp stop` must say that an unverified unit may bring presence back,
// and must accept the restart as systemd's doing.
func TestStopExpectsRelaunchByUnverifiedUnit(t *testing.T) {
	useFixtureProcessStartTime(t)
	manager, _, _ := systemdUnit(t, startPreHook, "")
	state := manager.StatusContext(context.Background())

	path := filepath.Join(t.TempDir(), "termp.pid")
	if err := writePID(path, 1234); err != nil {
		t.Fatal(err)
	}
	live := map[int]bool{1234: true}
	pid, err := stopDaemonAndPublisher(path, daemonPIDRecord{}, time.Second, time.Millisecond,
		func(pid int) bool { return live[pid] },
		func(int, string) bool { return true },
		func(pid int, _ string, _ uint64, _ bool) error {
			live[pid], live[5678] = false, true
			return writePID(path, 5678)
		},
		func(time.Duration) {},
		serviceMayRelaunch(state),
	)
	if err != nil || pid != 1234 {
		t.Errorf("stopDaemonAndPublisher() = %d, %v; want 1234, nil", pid, err)
	}
	out, err := captureStdout(t, func() error {
		printStopSuccess(1234, state)
		return nil
	})
	if err != nil || !strings.Contains(out, "may start again") || !strings.Contains(out, "termp autostart uninstall --force") ||
		strings.Contains(out, "autostart disable") {
		t.Errorf("stop output = %q, %v; want a relaunch hint naming a command that works", out, err)
	}
	if _, err := manager.Uninstall(true); err != nil {
		t.Errorf("the hinted command fails: %v", err)
	}
}

// #830: while systemd gives no answer, `uninstall --force` fails too, so neither
// stop nor setup offers it; both say that autostart could not be checked.
func TestNoForceAdviceWhileServiceManagerIsUnreachable(t *testing.T) {
	manager, runner, _ := systemdUnit(t, startPreHook, "")
	runner.down = true
	if _, err := manager.Uninstall(true); err == nil {
		t.Fatal("uninstall --force worked without systemd; the fixture is wrong")
	}
	out, err := captureStdout(t, func() error {
		printStopSuccess(1234, manager.StatusContext(context.Background()))
		return nil
	})
	if err != nil || !strings.Contains(out, "could not be checked") || strings.Contains(out, "--force") {
		t.Errorf("stop output = %q, %v; want it to say autostart could not be checked and offer no --force", out, err)
	}
	model, saved := setupTurnsLoginOff(t, manager)
	warning := model.AutostartWarning()
	if model.Err() != nil || saved.StartAtLogin || !strings.Contains(warning, "could not be checked") ||
		!strings.Contains(warning, "ExecStartPre") || strings.Contains(warning, "--force") {
		t.Errorf("setup error = %v, saved start_at_login = %t, warning = %q; want the reason and no --force", model.Err(), saved.StartAtLogin, warning)
	}
}

// #830: a drop-in left beside a removed unit would replace what a new unit runs, so
// setup must not enable one in silence. It skips with the refusal `termp autostart
// install` gives, which names the file to remove.
func TestSetupSkipsAutostartBesideLeftoverDropIn(t *testing.T) {
	manager, runner, unitPath := systemdUnit(t, "", "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n")
	if _, err := manager.Uninstall(true); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	_, refusal := manager.Install(unverifiedTestExe, false)
	var skipped tui.SetupSkipAutostartError
	if err := installSetupAutostart(manager, unverifiedTestExe, false); refusal == nil || !errors.As(err, &skipped) ||
		skipped.Err.Error() != refusal.Error() || !strings.Contains(refusal.Error(), filepath.Join(unitPath+".d", "override.conf")) {
		t.Errorf("setup error = %v, install error = %v; want both to refuse and name the drop-in", err, refusal)
	}
	for _, call := range runner.calls {
		if !strings.Contains(call, " is-enabled ") && !strings.Contains(call, " is-active ") {
			t.Errorf("systemctl call %q, want only status queries", call)
		}
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Errorf("a unit was written: %v", err)
	}
}

func TestForcedUninstallNamesDropInLeftBehind(t *testing.T) {
	manager, _, unitPath := systemdUnit(t, "", startPreHook)
	old := newAutostartManager
	newAutostartManager = func() autostartManager { return manager }
	t.Cleanup(func() { newAutostartManager = old })
	out, err := captureStdout(t, func() error { return uninstallAutostart(true, false) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "removed autostart: "+unitPath) || !strings.Contains(out, "Warning: ") ||
		!strings.Contains(out, filepath.Join(unitPath+".d", "override.conf")) {
		t.Errorf("uninstall output = %q, want a warning naming the drop-in", out)
	}
}

// #942: the same warning for a drop-in folder that cannot be listed, once and without raw
// characters from its path. An unforced removal refuses and names the folder instead.
func TestForcedUninstallWarnsAboutUnreadableDropInFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix permissions")
	}
	const hostile = "a\x1b[31mb\nFORGED\u202ec"
	for _, command := range matrixCommands() {
		if !strings.Contains(command.name, "uninstall") {
			continue
		}
		t.Run(command.name, func(t *testing.T) {
			var dir string
			env := newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
				env.home = filepath.Join(env.home, hostile)
				t.Setenv("HOME", env.home)
				matrixLinux(matrixUnit("", ""), matrixHarmlessDropIn, true)(t, env)
				dir = filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName+".d")
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadDir(dir); err == nil {
					t.Skip("test account can list mode-000 folders")
				}
			}})
			var cell matrixCell
			command.run(t, env, &cell)
			if !command.forced {
				if !strings.Contains(cell.text, "error: ") || !strings.Contains(cell.text, strings.ReplaceAll(dir, "\n", " + ")+"; remove them or run `termp autostart uninstall --force`") {
					t.Errorf("output = %q, want a refusal that names the folder", cell.text)
				}
				return
			}
			want := "Warning: the drop-in folder could not be read, so any drop-in files in it were left in place and will apply again if autostart is reinstalled: open " +
				terminaltext.SanitizeSingleLine(dir) + ": permission denied"
			if strings.Count(cell.text, want) != 1 || strings.Count(cell.text, "Warning: ") != 1 || strings.Contains(cell.text, "error: ") {
				t.Errorf("output = %q, want one warning and no error: %q", cell.text, want)
			}
			// matrixOutcome joins the printed lines with " / ".
			if strings.ContainsAny(cell.text, "\x1b\n\u202e") || strings.Contains(cell.text, " / FORGED") {
				t.Errorf("output = %q, want no raw character from the path", cell.text)
			}
		})
	}
}

// #1005: `install --force` was advised for a read-only definition, where the write fails. Every
// command is run, what it advises is followed, and then the command is run again. Where
// `uninstall --force` would fail too, a refusal says what to change and names no command.
func TestReadOnlyDefinitionAdviceWorks(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions")
	}
	commands := map[string]matrixCommand{}
	for _, command := range matrixCommands() {
		commands[command.name] = command
	}
	advising := 0
	for goos, build := range map[string]func(*testing.T, *matrixEnv){
		"darwin": matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, ""),
		"linux":  matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true),
	} {
		for shape, kind := range map[string]struct{ link, locked, folder bool }{
			"file":                    {},
			"link":                    {link: true},
			"link to a locked file":   {link: true, locked: true},
			"locked file":             {locked: true},
			"file in a locked folder": {folder: true, locked: true},
			"file in a 0555 folder":   {folder: true},
			"link in a 0555 folder":   {link: true, folder: true},
		} {
			setup := func(t *testing.T) (env *matrixEnv, target string) {
				env = newMatrixEnv(t, goos, matrixState{build: build})
				path := env.manager.DefinitionState().Path
				target = path
				if kind.link {
					target = filepath.Join(env.home, "dotfiles")
					if err := os.Rename(path, target); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chmod(target, 0o444); err != nil {
					t.Fatal(err)
				}
				folder := filepath.Dir(path)
				switch {
				case kind.locked && kind.folder:
					lockFile(t, folder)
				case kind.locked: // its mode would allow writing
					if err := os.Chmod(target, 0o644); err != nil {
						t.Fatal(err)
					}
					lockFile(t, target)
				case kind.folder:
					t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
					if err := os.Chmod(folder, 0o555); err != nil {
						t.Fatal(err)
					}
				}
				return env, target
			}
			run := func(t *testing.T, env *matrixEnv, command string) string {
				var cell matrixCell
				commands[command].run(t, env, &cell)
				return cell.text
			}
			for name := range commands {
				t.Run(goos+"/"+shape+"/"+name, func(t *testing.T) {
					env, target := setup(t)
					definition := env.definition()
					text := run(t, env, name)
					if kind.folder || kind.locked && !kind.link {
						path := env.manager.DefinitionState().Path
						want := "; termp cannot change or remove it: it is locked; unlock " + path + " first"
						if kind.folder && kind.locked {
							want = "; termp cannot change or remove it: it is in a locked folder (" + filepath.Dir(path) + "); unlock that folder first"
						} else if kind.folder {
							want = "; termp cannot change or remove it: it is in a folder you cannot write to (" + filepath.Dir(path) + "); make that folder writable first"
						}
						if name != "status" && name != "stop" && !strings.Contains(text, want) ||
							strings.Contains(text, "install --force") || strings.Contains(text, "with --force") {
							t.Errorf("text = %s\nwant no --force command and %q", text, want)
						}
						if env.definition() != definition || env.runner.summary(false) != "nothing" {
							t.Errorf("a refusal changed something: %s", env.runner.summary(true))
						}
						return
					}
					mode := os.FileMode(0o444)
					if info, err := os.Stat(target); err == nil {
						mode = info.Mode()
					}
					var advised []string
					if strings.Contains(text, "install or uninstall with --force") {
						advised = append(advised, "autostart install --force")
					}
					if strings.Contains(text, "uninstall --force") || strings.Contains(text, "uninstall with --force") {
						advised = append(advised, "autostart uninstall --force")
					}
					if len(advised) == 0 {
						if strings.Contains(text, "error: ") || strings.Contains(text, "skipped autostart") {
							t.Errorf("refused without advice: %s", text)
						}
						return
					}
					advising++
					if env.definition() != definition || env.runner.summary(false) != "nothing" {
						t.Errorf("a refusal changed something: %s", env.runner.summary(true))
					}
					for _, advice := range advised {
						env, target := setup(t)
						run(t, env, name)
						if out := run(t, env, advice); strings.Contains(out, "error: ") {
							t.Errorf("advised by %q: %q fails: %s", text, advice, out)
							continue
						}
						if again := run(t, env, name); strings.Contains(again, "error: ") || strings.Contains(again, "--force") {
							t.Errorf("after the advised %q: %s", advice, again)
						}
						if kind.link {
							content, err := os.ReadFile(target)
							info, statErr := os.Stat(target)
							if err != nil || statErr != nil || string(content) != definition || info.Mode() != mode {
								t.Errorf("the linked file was touched: %q, %v", content, info)
							}
						}
					}
				})
			}
		}
	}
	t.Logf("%d commands gave advice", advising)
}

// #1005: a folder that is left in place was not removed, and drop-ins beside it stay too.
func TestForcedUninstallSaysFolderWasNotRemoved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	for goos, build := range map[string]func(*testing.T, *matrixEnv){
		"darwin":                           matrixDarwin(nil, true, ""),
		"linux":                            matrixLinux(nil, matrixHarmlessDropIn, true),
		"linux, unreadable drop-in folder": matrixLinux(nil, matrixHarmlessDropIn, true),
	} {
		t.Run(goos, func(t *testing.T) {
			goos, unreadable, _ := strings.Cut(goos, ", ")
			env := newMatrixEnv(t, goos, matrixState{build: build})
			path := env.manager.DefinitionState().Path
			matrixFile(t, filepath.Join(path, "mine"), []byte("mine"))
			want := "turned autostart off: " + path + " (binary was not removed)\nWarning: remove " + path +
				": directory not empty, so the folder was left in place; move or remove it yourself"
			if unreadable != "" {
				t.Cleanup(func() { _ = os.Chmod(path+".d", 0o755) })
				if err := os.Chmod(path+".d", 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadDir(path + ".d"); err == nil {
					t.Skip("test account can list mode-000 folders")
				}
				want += "; the drop-in folder could not be read, so any drop-in files in it were left in place and will apply again if autostart is reinstalled: open " + path + ".d: permission denied"
			} else if goos == "linux" {
				want += "; drop-in files were left in place and will apply again if autostart is reinstalled: " + filepath.Join(path+".d", "override.conf")
			}
			out, err := captureStdout(t, func() error { return uninstallAutostart(true, false) })
			if err != nil || strings.TrimSpace(out) != want {
				t.Errorf("output = %q, %v; want %q", out, err, want)
			}
		})
	}
}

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

// lockFile sets the flag of `chflags uchg` on a file or folder of this test.
func lockFile(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS has the user-immutable flag")
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/usr/bin/chflags", "nouchg", path).CombinedOutput(); err != nil {
			t.Errorf("unlock: %v: %s", err, out)
		}
	})
	if out, err := exec.Command("/usr/bin/chflags", "uchg", path).CombinedOutput(); err != nil {
		t.Fatalf("lock: %v: %s", err, out)
	}
}

// #1005: the refusal for drop-ins offers no forced uninstall where the unit cannot be removed.
func TestDropInAdviceWhereUnitCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions")
	}
	manager, runner, unitPath := systemdUnit(t, "", startPreHook)
	folder := filepath.Dir(unitPath)
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	if err := errors.Join(os.Chmod(unitPath, 0o444), os.Chmod(folder, 0o555)); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		_, err := manager.Install(unverifiedTestExe, force)
		if err == nil || !strings.HasSuffix(err.Error(), "override.conf; remove them") || len(runner.calls) != 0 {
			t.Errorf("Install(force %t) error = %v, calls = %q; want only the drop-in named", force, err, runner.calls)
		}
	}
}
