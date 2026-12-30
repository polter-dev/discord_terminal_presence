package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const systemdTestExe = "/opt/termp/termp"

const ownSystemdUnit = "[Unit]\nDescription=termp Discord Rich Presence daemon\n\n" +
	"[Service]\nExecStart=" + systemdTestExe + " start --foreground\nRestart=on-failure\n\n" +
	"[Install]\nWantedBy=default.target\n"

// #830: a unit is termp's only when termp is the one command systemd would run.
func TestSystemdOwnershipFollowsWhatSystemdRuns(t *testing.T) {
	const own = "ExecStart=" + systemdTestExe + " start --foreground\n"
	const foreign = "ExecStart=/opt/foreign/daemon\n"
	for _, unit := range []struct {
		name, content, dropIn string
	}{
		{name: "case 1 reset then foreign command", content: "[Service]\n" + own + "ExecStart=\n" + foreign},
		{name: "case 2 several commands", content: "[Service]\nType=oneshot\n" + own + foreign},
		{name: "case 2 several commands on one line", content: "[Service]\nType=oneshot\nExecStart=" + systemdTestExe + " start ; /opt/foreign/daemon\n"},
		{name: "case 2 several commands across sections", content: "[Service]\nType=oneshot\n" + own + "[Install]\nWantedBy=default.target\n[Service]\n" + foreign},
		{name: "case 3 trailing reset", content: "[Service]\n" + own + "ExecStart=\n"},
		{name: "case 4 continued description", content: "[Service]\nDescription=foreign \\\n" + own + foreign},
		{name: "case 4 continuation around a comment", content: "[Service]\nDescription=foreign \\\n# comment \\\n" + own + foreign},
		{name: "case 4 continuation to the end of the file", content: "[Service]\nDescription=foreign \\\n" + own},
		{name: "case 5 drop-in replaces the command", content: ownSystemdUnit, dropIn: "[Service]\nExecStart=\n" + foreign},
		{name: "case 5 drop-in adds a setting", content: ownSystemdUnit, dropIn: "[Service]\nNice=5\n"},
		{name: "case 6 ExecStartPre", content: "[Service]\nExecStartPre=/opt/foreign/hook\n" + own},
		{name: "case 6 ExecStartPost", content: "[Service]\n" + own + "ExecStartPost=/opt/foreign/hook\n"},
		{name: "misspelled section", content: "[ Service ]\n" + own},
		{name: "broken section header", content: "[Service]\n" + own + "[Install\n"},
		{name: "included file", content: "[Service]\n" + own + ".include /opt/foreign/a=b.conf\n"},
		{name: "shell command", content: "[Service]\nExecStart=|" + systemdTestExe + " start\n"},
		{name: "empty first word", content: "[Service]\nExecStart=\"\" " + systemdTestExe + "\n"},
		{name: "bare carriage return", content: "[Service]\n" + own + "Nice=5\rExecStart=\n"},
	} {
		for action, run := range map[string]func(Manager) (State, error){
			"install":            func(m Manager) (State, error) { return m.Install(systemdTestExe, false) },
			"install definition": func(m Manager) (State, error) { return m.InstallDefinition(systemdTestExe, false) },
			"uninstall":          func(m Manager) (State, error) { return m.Uninstall(false) },
			"enable":             Manager.Enable,
			"disable":            Manager.Disable,
		} {
			t.Run(unit.name+"/"+action, func(t *testing.T) {
				path := writeDefinition(t, "linux", unit.content)
				files := map[string]string{path: unit.content}
				if unit.dropIn != "" {
					files[writeDropIn(t, path, "override.conf", unit.dropIn)] = unit.dropIn
				}
				runner := &recordingRunner{}
				state, err := run(Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe})
				if err == nil || !strings.Contains(err.Error(), "--force") || !state.ForeignTask || state.Installed {
					t.Errorf("state = %+v, error = %v, want a refusal naming --force", state, err)
				}
				if len(runner.calls) != 0 {
					t.Errorf("systemctl calls = %q, want none", runner.calls)
				}
				for file, want := range files {
					if got, err := os.ReadFile(file); err != nil || string(got) != want {
						t.Errorf("%s changed without --force: %q, %v", filepath.Base(file), got, err)
					}
				}
			})
		}
	}
}

// v0.1.0 to v0.1.4 wrote one template; only the escaping of the path varied.
// The expected lines are spelled out so that a template or escaping change
// cannot hide a break in recognising them.
func TestSystemdReleasedUnitsStayOwned(t *testing.T) {
	for _, form := range []struct {
		name, exe, unit string
	}{
		{"plain path", systemdTestExe, ownSystemdUnit},
		{"space", "/opt/Term Presence/termp", releasedUnit(`"/opt/Term Presence/termp" start --foreground`)},
		{"percent", "/opt/100%/termp", releasedUnit(`/opt/100%%/termp start --foreground`)},
		{"single quote", "/opt/it's/termp", releasedUnit(`"/opt/it's/termp" start --foreground`)},
		{"double quote and backslash", `/opt/a"b\c/termp`, releasedUnit(`"/opt/a\"b\\c/termp" start --foreground`)},
		{"semicolon", "/opt/a ; b/termp", releasedUnit(`"/opt/a ; b/termp" start --foreground`)},
		{"before --foreground, never released", systemdTestExe, releasedUnit(systemdTestExe + " start")},
		{"CRLF line ends", systemdTestExe, strings.ReplaceAll(ownSystemdUnit, "\n", "\r\n")},
		{"user setting and comments", systemdTestExe, ownSystemdUnit + "# note \\\n[Service]\n; note\nEnvironment=A=1 \\\n  B=2\n"},
		{"reset before the command", systemdTestExe, "[Service]\nExecStart=/opt/foreign/daemon\nExecStart=\nExecStart=@-:!!" + systemdTestExe + " termp start\n"},
		{"continued command", systemdTestExe, "[Service]\nExecStart=\\\n  # note\n  " + systemdTestExe + " \\\n  start\n"},
	} {
		for action, run := range map[string]func(Manager) (State, error){
			"install":            func(m Manager) (State, error) { return m.Install(form.exe, false) },
			"install definition": func(m Manager) (State, error) { return m.InstallDefinition(form.exe, false) },
			"uninstall":          func(m Manager) (State, error) { return m.Uninstall(false) },
			"enable":             Manager.Enable,
			"disable":            Manager.Disable,
		} {
			t.Run(form.name+"/"+action, func(t *testing.T) {
				path := writeDefinition(t, "linux", form.unit)
				// Neither an empty drop-in folder nor an editor backup changes the unit.
				writeDropIn(t, path, "override.conf~", "[Service]\nExecStart=\n")
				manager := Manager{GOOS: "linux", Runner: &recordingRunner{}, Executable: form.exe}
				if state := manager.Status(); !state.Installed || state.ForeignTask {
					t.Fatalf("Status() = %+v, want an owned unit", state)
				}
				if state, err := run(manager); err != nil || state.ForeignTask {
					t.Fatalf("state = %+v, error = %v, want no --force needed", state, err)
				}
			})
		}
	}
}

func TestSystemdForceStillTakesOverUnitWithDropIn(t *testing.T) {
	path := writeDefinition(t, "linux", "[Service]\nExecStart=/opt/foreign/daemon\n")
	const override = "[Service]\nNice=5\n"
	dropIn := writeDropIn(t, path, "override.conf", override)
	manager := Manager{GOOS: "linux", Runner: &recordingRunner{}, Executable: systemdTestExe}

	state, err := manager.Install(systemdTestExe, true)
	if err != nil {
		t.Fatalf("Install(force) error = %v", err)
	}
	if !strings.Contains(state.Message, dropIn) {
		t.Errorf("Install(force) message = %q, want it to name the drop-in left in place", state.Message)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != ownSystemdUnit {
		t.Errorf("unit after Install(force) = %q, %v", got, err)
	}
	if _, err := manager.Uninstall(true); err != nil {
		t.Fatalf("Uninstall(force) error = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Uninstall(force) left the unit: %v", err)
	}
	if got, err := os.ReadFile(dropIn); err != nil || string(got) != override {
		t.Errorf("drop-in = %q, %v; want it untouched", got, err)
	}
}

func releasedUnit(command string) string {
	return strings.Replace(ownSystemdUnit, systemdTestExe+" start --foreground", command, 1)
}

func writeDropIn(t *testing.T, unitPath, name, content string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(unitPath), "termp.service.d", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
