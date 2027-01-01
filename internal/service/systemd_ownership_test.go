package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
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
	const replace = "[Service]\nExecStart=\n" + foreign
	const restore = "[Service]\nExecStart=\n" + own
	for _, unit := range []struct {
		name, content string
		dropIns       []string // name, content pairs
	}{
		{name: "case 1 reset then foreign command", content: "[Service]\n" + own + "ExecStart=\n" + foreign},
		{name: "case 2 several commands", content: "[Service]\nType=oneshot\n" + own + foreign},
		{name: "case 2 several commands on one line", content: "[Service]\nType=oneshot\nExecStart=" + systemdTestExe + " start ; /opt/foreign/daemon\n"},
		{name: "case 2 several commands across sections", content: "[Service]\nType=oneshot\n" + own + "[Install]\nWantedBy=default.target\n[Service]\n" + foreign},
		{name: "case 3 trailing reset", content: "[Service]\n" + own + "ExecStart=\n"},
		{name: "case 4 continued description", content: "[Service]\nDescription=foreign \\\n" + own + foreign},
		{name: "case 4 continuation around a comment", content: "[Service]\nDescription=foreign \\\n# comment \\\n" + own + foreign},
		{name: "case 4 continuation to the end of the file", content: "[Service]\nDescription=foreign \\\n" + own},
		{name: "case 5 drop-in replaces the command", content: ownSystemdUnit, dropIns: []string{"override.conf", "[Service]\nExecStart=\n" + foreign}},
		{name: "case 5 drop-in adds a command", content: ownSystemdUnit, dropIns: []string{"a.conf", "[Service]\nType=oneshot\n" + foreign}},
		{name: "case 5 drop-in only resets", content: ownSystemdUnit, dropIns: []string{"a.conf", "[Service]\nExecStart=\n"}},
		{name: "case 5 last drop-in by name wins", content: ownSystemdUnit, dropIns: []string{
			"20.conf", "[Service]\nExecStart=\n" + foreign, "10.conf", "[Service]\nExecStart=\n" + own}},
		{name: "case 5 drop-in adds a hook", content: ownSystemdUnit, dropIns: []string{"a.conf", "[Service]\nExecStartPre=/opt/foreign/hook\n"}},
		{name: "case 5 drop-in is not modelled", content: ownSystemdUnit, dropIns: []string{"a.conf", ".include /opt/foreign/a.conf\n"}},
		{name: "case 5 drop-in redirects a foreign unit to termp", content: "[Service]\n" + foreign, dropIns: []string{"a.conf", "[Service]\nExecStart=\n" + own}},
		{name: "masked by an empty unit", content: "", dropIns: []string{"a.conf", "[Service]\n" + own}},
		{name: "case 6 ExecStartPre", content: "[Service]\nExecStartPre=/opt/foreign/hook\n" + own},
		{name: "case 6 ExecStartPost", content: "[Service]\n" + own + "ExecStartPost=/opt/foreign/hook\n"},
		{name: "misspelled section", content: "[ Service ]\n" + own},
		{name: "broken section header", content: "[Service]\n" + own + "[Install\n"},
		{name: "included file", content: "[Service]\n" + own + ".include /opt/foreign/a=b.conf\n"},
		{name: "shell command", content: "[Service]\nExecStart=|" + systemdTestExe + " start\n"},
		{name: "empty first word", content: "[Service]\nExecStart=\"\" " + systemdTestExe + "\n"},
		{name: "byte-order mark inside the file", content: "[Service]\n" + own + "\ufeffExecStartPre=/opt/foreign/hook\n"},
		{name: "invalid UTF-8", content: "[Service]\n" + own + "[Inst\xffall]\nExecStart=\n" + foreign},
		{name: "over-long line", content: "[Service]\n" + own + "Environment=" + strings.Repeat("a", 1<<20) + "\n"},
		{name: "bare carriage return", content: "[Service]\n" + own + "Nice=5\rExecStart=\n"},
		// systemd stops reading a file at a line it refuses (v255 config_parse). In a drop-in
		// the lines above stay in force and the lines below, here the restore, never apply.
		{name: "restore below a section header with a quote", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[X-Don't edit]\n" + restore}},
		{name: "restore below a section header with a control character", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[X-a\tb]\n" + restore}},
		{name: "restore below a command with an unclosed quote", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nExecStart=/bin/true \"unclosed\n" + restore}},
		{name: "restore below a command path systemd refuses", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nExecStart=\"/opt/a\\\"b\" run\n" + restore}},
		{name: "restore below a command without its argv[0]", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nExecStart=@/bin/true\n" + restore}},
		{name: "restore below a setting systemd refuses", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nWorkingDirectory=not/absolute\n" + restore}},
		// systemd v256 and later refuse a path ending in "/." or "/..", every version one ending in "/" (#938).
		{name: "restore below a command path ending in /.", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nExecStart=/bin/.\n" + restore}},
		{name: "restore below a command path ending in /..", content: ownSystemdUnit, dropIns: []string{
			"10-replace.conf", replace, "20-restore.conf", "[Service]\nExecStart=/bin/..\n" + restore}},
		{name: "own path ending in /. in a drop-in", content: ownSystemdUnit, dropIns: []string{
			"a.conf", "[Service]\nExecStart=\nExecStart=" + systemdTestExe + "/. start\n"}},
		{name: "own path ending in / in the unit", content: "[Service]\nExecStart=" + systemdTestExe + "/ start\n"},
		{name: "own path ending in /. in the unit", content: "[Service]\nExecStart=" + systemdTestExe + "/. start\n"},
		{name: "own path ending in /.. in the unit", content: "[Service]\nExecStart=" + systemdTestExe + "/x/.. start\n"},
		{name: "command path ending in /. that is reset in the unit", content: "[Service]\nExecStart=/bin/.\nExecStart=\n" + own},
		{name: "command . that is reset in the unit", content: "[Service]\nExecStart=.\nExecStart=\n" + own},
		// systemd keeps every character inside the quotes, and any space other than " " and tab outside them (#938).
		{name: "quoted trailing space in the path", content: "[Service]\nExecStart=\"" + systemdTestExe + " \" start\n"},
		{name: "quoted trailing tab in the path", content: "[Service]\nExecStart='" + systemdTestExe + "\t' start\n"},
		{name: "quoted line continuation in the path", content: "[Service]\nExecStart=\"" + systemdTestExe + "\\\n\" start\n"},
		{name: "no-break space after the path", content: "[Service]\nExecStart=" + systemdTestExe + "\u00a0 start\n"},
		{name: "quoted trailing space in a drop-in", content: ownSystemdUnit, dropIns: []string{
			"a.conf", "[Service]\nExecStart=\nExecStart=\"" + systemdTestExe + " \" start\n"}},
		{name: "path in another case", content: "[Service]\nExecStart=/opt/termp/Termp start\n"},
		{name: "escaped space in the path", content: "[Service]\nExecStart=" + systemdTestExe + "\\x20 start\n"},
		{name: "section header with a quote in the unit", content: "[Service]\n" + own + "[X-Don't edit]\n"},
		{name: "unclosed quote in an argument", content: "[Service]\nExecStart=" + systemdTestExe + " start \"--foreground\n"},
		{name: "unclosed quote in a command that is reset", content: "[Service]\nExecStart=/bin/true \"unclosed\nExecStart=\n" + own},
	} {
		for action, run := range unforcedActions {
			t.Run(unit.name+"/"+action, func(t *testing.T) {
				path := writeDefinition(t, "linux", unit.content)
				files := map[string]string{path: unit.content}
				for i := 0; i < len(unit.dropIns); i += 2 {
					files[writeDropIn(t, path, unit.dropIns[i], unit.dropIns[i+1])] = unit.dropIns[i+1]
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
				state, err := run(manager)
				if strings.HasPrefix(action, "install") && strings.ContainsAny(form.exe, `"'\`) {
					// Own, but systemd runs no such path, so it is not written again (#941).
					if err == nil || state.ForeignTask || !strings.Contains(err.Error(), "cannot install autostart from") {
						t.Fatalf("state = %+v, error = %v, want the path refused", state, err)
					}
					return
				}
				if err != nil || state.ForeignTask {
					t.Fatalf("state = %+v, error = %v, want no --force needed", state, err)
				}
			})
		}
	}
}

// Every path BuildSystemdUnit accepts and systemdLogicalLines can read comes back byte for byte.
func TestSystemdUnitRoundTripsInstallPaths(t *testing.T) {
	random := rand.New(rand.NewSource(938))
	alphabet := []rune("aZ0.-_ \t%;#@:+!|=$\"'\\[]\u00a0\u3000éßñ日🙂")
	for i := 0; i < 5000; i++ {
		exe := ""
		for range 1 + random.Intn(4) {
			name := ""
			for range 1 + random.Intn(8) {
				name += string(alphabet[random.Intn(len(alphabet))])
			}
			if name == "." || name == ".." { // ResolveExecutable returns a clean path
				name = "termp"
			}
			exe += "/" + name
		}
		unit, err := BuildSystemdUnit(exe)
		if err != nil {
			t.Fatal(err)
		}
		got, err := systemdUnitExecutable(unit)
		if err != nil || got != exe || isForeignUnixExecutable(got, exe) {
			t.Fatalf("path %q reads back as %q, foreign %v, error %v", exe, got, isForeignUnixExecutable(got, exe), err)
		}
	}
}

// The kernel follows ".." from where a link leads, so dropping "link/.." as text names another file (#938).
func TestSystemdPathComparisonKeepsTheFileSystemdRuns(t *testing.T) {
	requireSymlink(t)
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix paths")
	}
	dir := t.TempDir()
	for _, folder := range []string{"bin", "elsewhere/sub"} {
		if err := os.MkdirAll(filepath.Join(dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"bin/termp", "elsewhere/termp"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"bin/link": "elsewhere/sub", "termp": "bin/termp"} {
		if err := os.Symlink(filepath.Join(dir, target), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, own := range map[string]bool{
		"/bin/termp":             true,
		"//bin/.///termp":        true,
		"/termp":                 true, // a link to it
		"/elsewhere/../termp":    true,
		"/bin/link/../termp":     false,
		"/bin/missing/../termp":  false,
		"/bin/link/../sub/termp": false,
	} {
		writeDefinition(t, "linux", "[Service]\nExecStart=\""+dir+path+"\" start\n")
		state := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: filepath.Join(dir, "bin", "termp")}.Status()
		if state.Installed != own || state.ForeignTask == own {
			t.Errorf("%s: Status() = %+v, want own %v", path, state, own)
		}
	}
}

var unforcedActions = map[string]func(Manager) (State, error){
	"install":            func(m Manager) (State, error) { return m.Install(systemdTestExe, false) },
	"install definition": func(m Manager) (State, error) { return m.InstallDefinition(systemdTestExe, false) },
	"uninstall":          func(m Manager) (State, error) { return m.Uninstall(false) },
	"enable":             Manager.Enable,
	"disable":            Manager.Disable,
}

// A drop-in that leaves termp as the only command must not cost the user
// unforced control, and must be left alone.
func TestSystemdHarmlessDropInsStayOwned(t *testing.T) {
	const own = "[Service]\nExecStart=\nExecStart=" + systemdTestExe + " start --foreground\n"
	for name, dropIns := range map[string][]string{
		"environment":                {"override.conf", "[Service]\nEnvironment=DISCORD_IPC_PATH=/run/user/1000/app\n"},
		"restart":                    {"override.conf", "[Service]\nRestart=always\nRestartSec=5\n"},
		"unit section only":          {"override.conf", "[Unit]\nAfter=graphical-session.target\n"},
		"empty file":                 {"override.conf", ""},
		"comments only":              {"override.conf", "### Editing\n; note \\\n"},
		"own command again":          {"override.conf", own},
		"foreign then own":           {"10.conf", "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n", "20.conf", own},
		"section is per file":        {"10.conf", "[Service]\nNice=5\n", "20.conf", "ExecStart=/opt/foreign/daemon\n"},
		"continuation is by file":    {"10.conf", "[Service]\nNice=5 \\", "20.conf", "[Service]\nNice=6\n"},
		"settings below the command": {"override.conf", own + "WorkingDirectory=not/absolute\nEnvironment=A=1\n"},
		"section systemd ignores":    {"override.conf", "[X-Note]\nWorkingDirectory=not/absolute\nExecStart=/opt/foreign/daemon\n" + own},
	} {
		for action, run := range unforcedActions {
			t.Run(name+"/"+action, func(t *testing.T) {
				writeDefinition(t, "linux", ownSystemdUnit)
				plain := activeSystemdRunner()
				if _, err := run(Manager{GOOS: "linux", Runner: plain, Executable: systemdTestExe}); err != nil {
					t.Fatal(err)
				}

				path := writeDefinition(t, "linux", ownSystemdUnit)
				files := map[string]string{}
				for i := 0; i < len(dropIns); i += 2 {
					files[writeDropIn(t, path, dropIns[i], dropIns[i+1])] = dropIns[i+1]
				}
				runner := activeSystemdRunner()
				manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}
				if state, err := run(manager); err != nil || state.ForeignTask {
					t.Fatalf("state = %+v, error = %v, want no --force needed", state, err)
				}
				if strings.Join(runner.calls, "\n") != strings.Join(plain.calls, "\n") {
					t.Errorf("systemctl calls = %q, want the same as without a drop-in: %q", runner.calls, plain.calls)
				}
				for file, want := range files {
					if got, err := os.ReadFile(file); err != nil || string(got) != want {
						t.Errorf("%s changed: %q, %v", filepath.Base(file), got, err)
					}
				}
			})
		}
	}
}

// What systemd itself ignores in the drop-in folder must not cost unforced control;
// a drop-in termp cannot read may still be read by systemd, so it does.
func TestSystemdDropInsSystemdIgnoresStayOwned(t *testing.T) {
	const foreign = "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n"
	link := func(target string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			requireSymlink(t)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
	}
	file := func(t *testing.T, path string) {
		if err := os.WriteFile(path, []byte(foreign), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dropIn := range []struct {
		name, file string
		create     func(t *testing.T, path string)
		ignored    bool
	}{
		{"hidden file", ".a.conf", file, true},
		{"folder", "a.conf", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"dangling link", "a.conf", link("missing.conf"), true},
		{"link to the null device", "a.conf", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" {
				t.Skip("masking a drop-in with /dev/null needs a Unix host")
			}
			link(os.DevNull)(t, path)
		}, true},
		{"link to a file", "a.conf", func(t *testing.T, path string) {
			file(t, path+".target")
			link(path+".target")(t, path)
		}, false},
		{"unreadable", "a.conf", func(t *testing.T, path string) {
			file(t, path)
			makeUnreadable(t, path)
		}, false},
	} {
		t.Run(dropIn.name, func(t *testing.T) {
			path := writeDefinition(t, "linux", ownSystemdUnit)
			if err := os.Mkdir(path+".d", 0o755); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(path+".d", dropIn.file)
			dropIn.create(t, entry)
			manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}
			state := manager.Status()
			if !dropIn.ignored {
				if !state.ForeignTask || !strings.Contains(state.Message, entry) {
					t.Errorf("Status() = %+v, want unknown ownership naming %s", state, entry)
				}
				return
			}
			if !state.Installed || state.ForeignTask || state.Message != "" {
				t.Fatalf("Status() = %+v, want an owned unit", state)
			}
			if _, err := manager.Uninstall(false); err != nil {
				t.Errorf("Uninstall() error = %v, want no --force needed", err)
			}
			if _, err := os.Lstat(entry); err != nil {
				t.Errorf("drop-in folder entry was touched: %v", err)
			}
		})
	}
}

// #830: a unit that is not provably termp's own must not read as off while systemd
// runs it. Only the status that is shown asks; a refused action still runs nothing.
func TestSystemdStatusShowsLiveStateOfUnverifiedUnit(t *testing.T) {
	writeDefinition(t, "linux", ownSystemdUnit+"[Service]\nExecStartPre=/opt/foreign/hook\n")
	runner := activeSystemdRunner()
	manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}

	state := manager.StatusContext(context.Background())
	if state.Installed || !state.ForeignTask || state.Enabled != "enabled" || state.Loaded != "active" ||
		!strings.Contains(state.Message, "ExecStartPre") {
		t.Errorf("StatusContext() = %+v, want an unverified unit that is enabled and active", state)
	}
	runner.calls = nil
	if _, err := manager.Disable(); err == nil || len(runner.calls) != 0 {
		t.Errorf("Disable() error = %v, systemctl calls = %q; want a refusal that runs nothing", err, runner.calls)
	}
}

// The advice has to work: --force on install leaves a drop-in in place, and
// disable and enable have no --force, so they name the commands that do.
func TestSystemdRefusalAdviceWorks(t *testing.T) {
	const hook = "[Service]\nExecStartPre=/opt/foreign/hook\n"
	for name, run := range unforcedActions {
		t.Run("drop-in/"+name, func(t *testing.T) {
			path := writeDefinition(t, "linux", ownSystemdUnit)
			harmless := writeDropIn(t, path, "10.conf", "[Service]\nNice=5\n")
			dropIn := writeDropIn(t, path, "20.conf", hook)
			manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}
			_, err := run(manager)
			if err == nil || !strings.Contains(err.Error(), dropIn) || strings.Contains(err.Error(), harmless) ||
				!strings.HasSuffix(err.Error(), "remove them or run `termp autostart uninstall --force`") {
				t.Fatalf("error = %v, want it to name only %s and end with advice that works", err, dropIn)
			}
			if err := os.Remove(dropIn); err != nil {
				t.Fatal(err)
			}
			if _, err := run(manager); err != nil {
				t.Errorf("after removing the named file: %v", err)
			}
		})
	}
	for _, name := range []string{"enable", "disable"} {
		t.Run("hook in the unit/"+name, func(t *testing.T) {
			writeDefinition(t, "linux", ownSystemdUnit+hook)
			manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}
			_, err := unforcedActions[name](manager)
			if err == nil || !strings.HasSuffix(err.Error(), "re-run autostart install or uninstall with --force to take it over") {
				t.Fatalf("error = %v, want it to name the commands that accept --force", err)
			}
			if _, err := manager.Install(systemdTestExe, true); err != nil {
				t.Fatal(err)
			}
			if _, err := unforcedActions[name](manager); err != nil {
				t.Errorf("after install --force: %v", err)
			}
		})
	}
}

// #830: a drop-in left without a unit applies to the unit an install writes. If it
// changes what runs, that unit would be enabled without being termp's own.
func TestSystemdInstallRefusesBesideLeftoverDropIn(t *testing.T) {
	path := writeDefinition(t, "linux", ownSystemdUnit)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dropIn := writeDropIn(t, path, "override.conf", "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n")
	runner := activeSystemdRunner()
	manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}
	for name, install := range map[string]func(string, bool) (State, error){"Install": manager.Install, "InstallDefinition": manager.InstallDefinition} {
		state, err := install(systemdTestExe, false)
		if err == nil || !state.ForeignTask || !strings.Contains(err.Error(), dropIn) || !strings.Contains(err.Error(), "termp autostart install --force") {
			t.Errorf("%s() = %+v, %v; want a refusal that names %s and the command that installs anyway", name, state, err, dropIn)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s() wrote the unit: %v", name, err)
		}
	}
	for _, call := range runner.calls {
		if !strings.Contains(call, " is-enabled ") && !strings.Contains(call, " is-active ") {
			t.Errorf("systemctl call %q, want only status queries", call)
		}
	}
	if state := manager.Status(); state.Installed || state.ForeignTask {
		t.Errorf("Status() = %+v, want no autostart: a drop-in alone starts nothing", state)
	}
	if err := os.WriteFile(dropIn, []byte("[Service]\nEnvironment=A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if state, err := manager.Install(systemdTestExe, false); err != nil || !state.Installed {
		t.Errorf("Install() beside a harmless drop-in = %+v, %v; want it installed", state, err)
	}
}

// #830: a drop-in folder that is a file, or lies below one, holds no drop-ins (systemd
// cannot open it either), so a refusal must not blame drop-in files that do not exist.
func TestSystemdDropInFolderThatIsNotAFolderHoldsNoDropIns(t *testing.T) {
	file := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}
	installFailsAsWithoutDropIns := func(t *testing.T) {
		for _, force := range []bool{false, true} {
			state, err := manager.Install(systemdTestExe, force)
			if err == nil || state.ForeignTask || strings.Contains(err.Error(), "drop-in") {
				t.Errorf("Install(force=%t) = %+v, %v; want only the failure to create the folder", force, state, err)
			}
		}
	}
	t.Run("the config home is a file", func(t *testing.T) {
		config := filepath.Join(fakeHome(t), "config")
		file(t, config)
		t.Setenv("XDG_CONFIG_HOME", config)
		installFailsAsWithoutDropIns(t)
	})
	t.Run("systemd/user is a file", func(t *testing.T) {
		file(t, filepath.Join(fakeHome(t), ".config", "systemd", "user"))
		installFailsAsWithoutDropIns(t)
	})
	t.Run("termp.service.d is a file", func(t *testing.T) {
		path := writeDefinition(t, "linux", ownSystemdUnit)
		file(t, path+".d")
		if state := manager.Status(); !state.Installed || state.ForeignTask {
			t.Errorf("Status() = %+v, want termp's own unit", state)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if state, err := manager.Install(systemdTestExe, false); err != nil || !state.Installed {
			t.Errorf("Install() = %+v, %v; want it installed", state, err)
		}
	})
}

// #830: with no unit and no drop-in, whatever is wrong with a folder on the way to the
// unit must give what it gave before drop-ins were looked at: the check has blamed
// drop-in files that do not exist for "not a directory" and for "permission denied".
// Since #923 the latter is a refusal that says what helps, at every level, and since #1089
// the former names what is in the way, as a link loop does since #1084.
func TestSystemdInstallBlamesNoDropInsForABrokenFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix permissions and symbolic links")
	}
	const user = "HOME/.config/systemd/user"
	const unreadable = "systemd unit could not be checked: stat " + user + "/termp.service: permission denied; give your user access to the folder " + user + " and the folders above it"
	const notAFolder = " is not a folder; move or remove it to set autostart up"
	const inCircle = " is a link that leads in a circle, or through too many links; remove it to set autostart up"
	const limit = "the known limit" // a drop-in folder that exists and cannot be listed may hold drop-ins systemd reads
	for _, level := range []struct {
		path                                  string
		notADirectory, noPermission, linkLoop string
	}{
		{".config", "HOME/.config" + notAFolder, unreadable, "HOME/.config" + inCircle},
		{".config/systemd", "HOME/.config/systemd" + notAFolder, unreadable, "HOME/.config/systemd" + inCircle},
		{".config/systemd/user", user + notAFolder, unreadable, user + inCircle},
		{".config/systemd/user/termp.service.d", "<nil>", limit, limit},
	} {
		for name, broken := range map[string]struct {
			want  string
			build func(t *testing.T, path string) error
		}{
			"does not exist":  {"<nil>", func(*testing.T, string) error { return nil }},
			"not a directory": {level.notADirectory, func(_ *testing.T, path string) error { return os.WriteFile(path, nil, 0o600) }},
			"permission denied": {level.noPermission, func(t *testing.T, path string) error {
				if os.Geteuid() == 0 {
					t.Skip("root reads every folder")
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
				return os.Mkdir(path, 0)
			}},
			"link loop": {level.linkLoop, func(_ *testing.T, path string) error { return os.Symlink(filepath.Base(path), path) }},
		} {
			t.Run(filepath.Base(level.path)+"/"+name, func(t *testing.T) {
				install := func(force bool) (State, string) {
					home := fakeHome(t)
					path := filepath.Join(home, level.path)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := broken.build(t, path); err != nil {
						t.Fatal(err)
					}
					state, err := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}.Install(systemdTestExe, force)
					return state, strings.ReplaceAll(fmt.Sprint(err), home, "HOME")
				}
				state, unforced := install(false)
				_, forced := install(true)
				if broken.want == limit {
					if !state.ForeignTask || !strings.Contains(unforced, "termp.service.d") || forced != "<nil>" {
						t.Errorf("Install() = %+v, %s; with --force: %s; want a refusal naming the folder that --force gets past", state, unforced, forced)
					}
					return
				}
				if unforced != broken.want || forced != broken.want || state.ForeignTask != (broken.want == unreadable) {
					t.Errorf("Install() = %+v, %s; with --force: %s; want both: %s", state, unforced, forced, broken.want)
				}
			})
		}
	}
}

func TestSystemdForceStillTakesOverUnitWithDropIn(t *testing.T) {
	path := writeDefinition(t, "linux", "[Service]\nExecStart=/opt/foreign/daemon\n")
	const override = "[Service]\nExecStartPre=/opt/foreign/hook\n"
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
	state, err = manager.Uninstall(true)
	if err != nil {
		t.Fatalf("Uninstall(force) error = %v", err)
	}
	if state.ForeignTask || !strings.Contains(state.Message, dropIn) {
		t.Errorf("Uninstall(force) state = %+v, want it to name the drop-in left in place", state)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Uninstall(force) left the unit: %v", err)
	}
	if got, err := os.ReadFile(dropIn); err != nil || string(got) != override {
		t.Errorf("drop-in = %q, %v; want it untouched", got, err)
	}
}

func TestSystemdForceTakesOverUnitWithRefusedPath(t *testing.T) {
	for _, value := range []string{systemdTestExe + "/. start", `"` + systemdTestExe + ` " start`} {
		path := writeDefinition(t, "linux", "[Service]\nExecStart="+value+"\n")
		manager := Manager{GOOS: "linux", Runner: &recordingRunner{}, Executable: systemdTestExe}
		if _, err := manager.Install(systemdTestExe, true); err != nil {
			t.Fatalf("%s: Install(force) error = %v", value, err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != ownSystemdUnit {
			t.Errorf("%s: unit after Install(force) = %q, %v", value, got, err)
		}
		if err := os.WriteFile(path, []byte("[Service]\nExecStart="+value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Uninstall(true); err != nil {
			t.Fatalf("%s: Uninstall(force) error = %v", value, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s: Uninstall(force) left the unit: %v", value, err)
		}
	}
}

// #1122: the folders follow XDG_CONFIG_HOME, XDG_DATA_HOME and XDG_RUNTIME_DIR as systemd's do.
func TestSystemdDropInFoldersFollowTheEnvironment(t *testing.T) {
	for _, test := range []struct{ config, data, runtime, dropIn, want string }{
		{"cfg", "", "", "cfg/systemd/user.control/termp.service.d/x.conf", "applied"},
		{"cfg", "", "", ".config/systemd/user.control/termp.service.d/x.conf", "ignored"},
		{"", "data", "", "data/systemd/user/termp.service.d/x.conf", "applied"},
		{"", "data", "", ".local/share/systemd/user/termp.service.d/x.conf", "ignored"},
		{"", "", "", ".local/share/systemd/user/service.d/x.conf", "applied"},
		{"", "./data", "", ".local/share/systemd/user/termp.service.d/x.conf", "applied"},
		{"", "", "run", "run/systemd/user/termp.service.d/x.conf", "applied"},
		{"", "", "", "run/systemd/user/termp.service.d/x.conf", "ignored"},
		{"", "", "./run", "run/systemd/user/termp.service.d/x.conf", "ignored"},
	} {
		t.Run(fmt.Sprintf("%s,%s,%s/%s", test.config, test.data, test.runtime, test.dropIn), func(t *testing.T) {
			home := fakeHome(t)
			for name, value := range map[string]string{"XDG_CONFIG_HOME": test.config, "XDG_DATA_HOME": test.data, "XDG_RUNTIME_DIR": test.runtime} {
				if value != "" && !strings.HasPrefix(value, ".") { // a relative one is ignored
					value = filepath.Join(home, value)
				}
				t.Setenv(name, value)
			}
			path, err := systemdUnitPath()
			if err != nil {
				t.Fatal(err)
			}
			dropIn := filepath.Join(home, filepath.FromSlash(test.dropIn))
			for file, content := range map[string]string{path: ownSystemdUnit, dropIn: "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n"} {
				if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), 0o644)); err != nil {
					t.Fatal(err)
				}
			}
			state := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: systemdTestExe}.Status()
			if applied := test.want == "applied"; state.ForeignTask != applied || strings.HasSuffix(state.Message, ": "+dropIn) != applied {
				t.Errorf("Status() = %+v, want the drop-in %s", state, test.want)
			}
		})
	}
}

// #1122: systemd cannot read a folder with mode 0 either, so elsewhere it refuses nothing. Beside the unit it
// does, as before, and then a drop-in in another folder is named too, in the refusal and after a forced removal.
func TestSystemdDropInsBesideAFolderThatCannotBeRead(t *testing.T) {
	const foreign = "[Service]\nExecStart=\nExecStart=/opt/foreign/daemon\n"
	runner := &recordingRunner{out: map[string]string{"systemctl --user is-active " + ServiceName: "inactive\n"}}
	manager := Manager{GOOS: "linux", Runner: runner, Executable: systemdTestExe}
	unitWith := func(t *testing.T) (folder, other string) {
		path := writeDefinition(t, "linux", ownSystemdUnit)
		t.Setenv("XDG_DATA_HOME", "")
		other = filepath.Join(os.Getenv("HOME"), ".local", "share", "systemd", "user", "termp.service.d", "x.conf")
		if err := errors.Join(os.MkdirAll(filepath.Dir(other), 0o755), os.WriteFile(other, []byte(foreign), 0o644)); err != nil {
			t.Fatal(err)
		}
		return path + ".d", other
	}
	t.Run("elsewhere", func(t *testing.T) {
		_, other := unitWith(t)
		makeFolderUnreadable(t, filepath.Dir(other))
		if state := manager.Status(); !state.Installed || state.ForeignTask {
			t.Errorf("Status() = %+v, want termp's own unit", state)
		}
	})
	t.Run("beside the unit", func(t *testing.T) {
		folder, other := unitWith(t)
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		makeFolderUnreadable(t, folder)
		if state := manager.Status(); !strings.HasSuffix(state.Message, ": "+folder+", "+other) {
			t.Errorf("Status() = %+v, want it to name %s and %s", state, folder, other)
		}
		state, err := manager.Uninstall(true)
		if err != nil || !strings.HasPrefix(state.Message, "the drop-in folder could not be read") || !strings.HasSuffix(state.Message, "; drop-in files were left in place and will apply again if autostart is reinstalled: "+other) {
			t.Errorf("Uninstall(force) = %+v, %v; want it to name %s and %s", state, err, folder, other)
		}
	})
}

func makeFolderUnreadable(t *testing.T, folder string) {
	t.Helper()
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(folder); err == nil {
		t.Skip("test account can read mode-000 folders")
	}
}

// recordingRunner answers like a running unit.
func activeSystemdRunner() *recordingRunner {
	return &recordingRunner{out: map[string]string{
		"systemctl --user is-enabled " + ServiceName: "enabled\n",
		"systemctl --user is-active " + ServiceName:  "active\n",
	}}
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
