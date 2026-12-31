package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

// refusedPathTestExe is refused on Linux and, for its escape character, on macOS.
const refusedPathTestExe = "/opt/it's/\x1b[31mtermp"

// refusedPathManager installs from a path that is refused, whatever path it is given.
type refusedPathManager struct{ service.Manager }

func (m refusedPathManager) Install(_ string, force bool) (service.State, error) {
	return m.Manager.Install(refusedPathTestExe, force)
}

func (m refusedPathManager) InstallDefinition(_ string, force bool) (service.State, error) {
	return m.Manager.InstallDefinition(refusedPathTestExe, force)
}

// newRefusedPathManager keeps the definition of either system in configHome.
func newRefusedPathManager(t *testing.T, goos string) (manager refusedPathManager, runner *activeServiceRunner, configHome string) {
	t.Helper()
	configHome = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("HOME", configHome)
	t.Setenv("USERPROFILE", configHome)
	runner = &activeServiceRunner{}
	return refusedPathManager{service.Manager{GOOS: goos, Runner: runner, Executable: refusedPathTestExe}}, runner, configHome
}

func isStatusQuery(call string) bool {
	return strings.Contains(call, " is-enabled ") || strings.Contains(call, " is-active ") || strings.HasPrefix(call, "launchctl print ")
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
		if !isStatusQuery(call) {
			t.Errorf("service manager call %q, want only status queries", call)
		}
	}
	if entries, _ := os.ReadDir(configHome); len(entries) != 0 {
		t.Errorf("wrote %s", entries[0].Name())
	}
}

func checkInstallRefusesPath(t *testing.T, goos string) {
	t.Helper()
	manager, runner, configHome := newRefusedPathManager(t, goos)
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

// #941: a path that systemd does not run used to be reported as installed.
func TestAutostartInstallRefusesPathSystemdDoesNotRun(t *testing.T) {
	checkInstallRefusesPath(t, "linux")
}

// #968: so was a path that a launchd plist cannot hold.
func TestAutostartInstallRefusesPathPlistCannotHold(t *testing.T) {
	checkInstallRefusesPath(t, "darwin")
}

// Setup says why, leaves autostart alone and still saves the choices, as for any other
// path `termp autostart install` refuses (#664).
func TestSetupReportsPathSystemdDoesNotRun(t *testing.T) {
	const foreign = "[Service]\nExecStart=/opt/other/termp start --foreground\n"
	checkSetupReportsRefusedPath(t, "linux", filepath.Join("systemd", "user", service.ServiceName), foreign)
}

func TestSetupReportsPathPlistCannotHold(t *testing.T) {
	foreign, err := service.BuildLaunchAgentPlist("/opt/other/termp")
	if err != nil {
		t.Fatal(err)
	}
	checkSetupReportsRefusedPath(t, "darwin", filepath.Join("Library", "LaunchAgents", service.Label+".plist"), string(foreign))
}

func checkSetupReportsRefusedPath(t *testing.T, goos, definition, foreign string) {
	t.Helper()
	for name, unit := range map[string]string{"no unit": "", "foreign unit": foreign} {
		t.Run(name, func(t *testing.T) {
			manager, runner, configHome := newRefusedPathManager(t, goos)
			unitPath := filepath.Join(configHome, definition)
			if unit != "" {
				if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, refusal := manager.Install("", false)
			t.Setenv("SHELL", "")
			original := config.Default()
			original.StartAtLogin = false
			configFile := filepath.Join(t.TempDir(), "config.toml")
			model := newSetupModel(original, func(next config.Config) (string, error) {
				return configFile, config.Save(next, configFile)
			}, manager, nil)
			// Turn on start at login, change the working directory choice, apply.
			var cmd tea.Cmd
			for _, key := range []tea.KeyType{tea.KeySpace, tea.KeyDown, tea.KeyDown, tea.KeySpace, tea.KeyEnter, tea.KeyEnter} {
				var updated tea.Model
				updated, cmd = model.Update(tea.KeyMsg{Type: key})
				model = updated.(tui.SetupModel)
			}
			if cmd == nil {
				t.Fatal("setup did not return an apply command")
			}
			updated, _ := model.Update(cmd())
			model = updated.(tui.SetupModel)

			// setup exits 0 when the model has no error, and prints the warning.
			if model.Err() != nil || !model.Applied() {
				t.Errorf("error = %v, applied = %t; want setup to finish", model.Err(), model.Applied())
			}
			if refusal == nil || model.AutostartWarning() != refusal.Error() {
				t.Errorf("warning = %q, want what `termp autostart install` says: %v", model.AutostartWarning(), refusal)
			}
			if view := model.View(); !strings.Contains(view, "Autostart: skipped") || strings.Contains(view, "Autostart: installed") {
				t.Errorf("summary does not say autostart was skipped:\n%s", view)
			}
			saved, err := config.LoadPath(configFile)
			if err != nil || !saved.StartAtLogin || saved.Privacy.ShowDirectory == original.Privacy.ShowDirectory {
				t.Errorf("saved start_at_login = %t, show_directory = %t, %v; want both choices kept", saved.StartAtLogin, saved.Privacy.ShowDirectory, err)
			}
			// While the daemon runs, setup only writes the definition.
			var skipped tui.SetupSkipAutostartError
			if err := installSetupAutostart(manager, "", true); !errors.As(err, &skipped) {
				t.Errorf("error with the daemon running = %v, want autostart skipped", err)
			}
			for _, call := range runner.calls {
				if !isStatusQuery(call) {
					t.Errorf("service manager call %q, want only status queries", call)
				}
			}
			if got, err := os.ReadFile(unitPath); string(got) != unit || unit == "" && !os.IsNotExist(err) {
				t.Errorf("unit = %q, %v; want it as it was: %q", got, err, unit)
			}
		})
	}
}
