package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

const refusedPathTestExe = "/opt/it's/\x1b[31mtermp"

// refusedPathManager installs from a path systemd refuses, whatever path it is given.
type refusedPathManager struct{ service.Manager }

func (m refusedPathManager) Install(_ string, force bool) (service.State, error) {
	return m.Manager.Install(refusedPathTestExe, force)
}

func (m refusedPathManager) InstallDefinition(_ string, force bool) (service.State, error) {
	return m.Manager.InstallDefinition(refusedPathTestExe, force)
}

func newRefusedPathManager(t *testing.T) (manager refusedPathManager, runner *activeServiceRunner, configHome string) {
	t.Helper()
	configHome = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	runner = &activeServiceRunner{}
	return refusedPathManager{service.Manager{GOOS: "linux", Runner: runner, Executable: refusedPathTestExe}}, runner, configHome
}

// checkPathRefused wants the refusal, printed as main prints it, and nothing else done.
func checkPathRefused(t *testing.T, err error, runner *activeServiceRunner, configHome string) {
	t.Helper()
	if err == nil {
		t.Error("error = nil, want the path refused")
	} else if text := terminalError(err); !strings.Contains(text, `cannot install autostart from "/opt/it's/\x1b[31mtermp"`) || strings.Contains(text, "\x1b") {
		t.Errorf("error = %q, want a printable refusal that names the path", text)
	}
	for _, call := range runner.calls {
		if !strings.Contains(call, " is-enabled ") && !strings.Contains(call, " is-active ") {
			t.Errorf("systemctl call %q, want only status queries", call)
		}
	}
	if entries, _ := os.ReadDir(configHome); len(entries) != 0 {
		t.Errorf("wrote %s", entries[0].Name())
	}
}

// #941: a path that systemd does not run used to be reported as installed.
func TestAutostartInstallRefusesPathSystemdDoesNotRun(t *testing.T) {
	manager, runner, configHome := newRefusedPathManager(t)
	old := newAutostartManager
	newAutostartManager = func() autostartManager { return manager }
	t.Cleanup(func() { newAutostartManager = old })

	// --force because the test binary lies in a temporary folder.
	out, err := captureStdout(t, func() error { return install([]string{"--force"}) })
	checkPathRefused(t, err, runner, configHome)
	if out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
}

func TestSetupReportsPathSystemdDoesNotRun(t *testing.T) {
	for name, daemonRunning := range map[string]bool{"no daemon": false, "daemon running": true} {
		t.Run(name, func(t *testing.T) {
			manager, runner, configHome := newRefusedPathManager(t)
			original := config.Default()
			original.StartAtLogin = false
			saved := original
			model := tui.NewSetupModel(original, func(next config.Config) (string, error) {
				saved = next
				return "/tmp/config.toml", nil
			}, func(path string) error {
				return installSetupAutostart(manager, path, daemonRunning)
			}, nil, nil, func() (bool, error) {
				return manager.Status().Installed, nil
			})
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
			model = updated.(tui.SetupModel)

			err := model.Err()
			checkPathRefused(t, err, runner, configHome)
			var skipped tui.SetupSkipAutostartError
			if model.Applied() || errors.As(err, &skipped) || saved.StartAtLogin {
				t.Errorf("applied = %t, error = %v, saved start_at_login = %t; want setup to fail and put the config back", model.Applied(), err, saved.StartAtLogin)
			}
			if view := model.View(); strings.Contains(view, "Autostart: installed") {
				t.Errorf("setup says autostart is installed:\n%s", view)
			}
		})
	}
}
