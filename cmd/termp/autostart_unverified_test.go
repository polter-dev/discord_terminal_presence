package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

const unverifiedTestExe = "/opt/termp/termp"

// activeServiceRunner stands in for a service manager that runs termp now and at
// login, or, when down, for one that cannot be reached.
type activeServiceRunner struct {
	calls []string
	down  bool
}

func (r *activeServiceRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if r.down {
		return []byte("Failed to connect to bus: No medium found\n"), errors.New("exit status 1")
	}
	switch args[1] {
	case "is-enabled":
		return []byte("enabled\n"), nil
	case "is-active":
		return []byte("active\n"), nil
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
