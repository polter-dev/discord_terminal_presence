package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// The autostart matrix (#830): every command that reads or changes the login
// definition, against each state that definition can be in on each OS. Each cell
// runs the real service.Manager and the real command or setup model in a fresh
// home; only the service-manager program (launchctl, systemctl, schtasks) is
// scripted. testdata/autostart_matrix_<os>.txt holds what every cell printed and
// did; TERMP_MATRIX_UPDATE=1 rewrites it.

// matrixRunner scripts the service-manager program and records its calls.
type matrixRunner struct {
	answer func(call string) (string, error)
	calls  []string
	hang   bool // a bounded query waits for its deadline, as on a machine that is too slow
}

func (r *matrixRunner) Run(name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	out, err := r.answer(call)
	return []byte(out), err
}

func (r *matrixRunner) RunContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	if r.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.Run(name, args...)
}

// changes names the calls that are not status queries.
func (r *matrixRunner) changes() string {
	var verbs []string
	for _, call := range r.calls {
		fields := strings.Fields(call)
		switch {
		case strings.HasPrefix(call, "launchctl print "), strings.HasPrefix(call, "schtasks /Query "),
			strings.Contains(call, " is-enabled "), strings.Contains(call, " is-active "):
		case fields[0] == "systemctl":
			verbs = append(verbs, strings.TrimSuffix(strings.Join(fields[2:], " "), " "+service.ServiceName))
		case fields[1] == "/Change":
			verbs = append(verbs, fields[len(fields)-1])
		default:
			verbs = append(verbs, fields[1])
		}
	}
	if len(verbs) == 0 {
		return "nothing"
	}
	return strings.Join(verbs, ", ")
}

type matrixExit int

func (e matrixExit) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e matrixExit) ExitCode() int { return int(e) }

// matrixEnv is one cell's fresh home, definition and manager.
type matrixEnv struct {
	goos       string
	exe        string
	home       string
	runner     *matrixRunner
	manager    service.Manager
	definition func() string // the definition as it is now, "" when there is none
}

type matrixState struct {
	name        string
	unverified  bool // not provably termp's own: nothing may change it without --force
	unchecked   bool // the service manager could not be asked, so nothing is known to exist
	on          bool // the service manager reports it enabled and running
	boundedOnly bool // only the commands whose query has a deadline are run
	build       func(t *testing.T, env *matrixEnv)
}

const matrixOtherUnixExe = "/opt/other/bin/termp"

func matrixFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func matrixReadFile(path string) func() string {
	return func() string {
		content, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return string(content)
	}
}

// matrixDarwin writes plist (nil for none) and scripts launchd with the job loaded or not.
func matrixDarwin(plist func(exe string) []byte, loaded bool, printFails string) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		loaded := loaded // every cell starts from the same state
		path := filepath.Join(env.home, "Library", "LaunchAgents", service.Label+".plist")
		if plist != nil {
			matrixFile(t, path, plist(env.exe))
		}
		env.definition = matrixReadFile(path)
		env.runner.answer = func(call string) (string, error) {
			switch strings.Fields(call)[1] {
			case "print":
				if printFails != "" {
					return printFails, matrixExit(1)
				}
				if !loaded {
					return "Could not find service \"" + service.Label + "\" in domain for user gui\n", matrixExit(113)
				}
			case "bootout", "unload":
				loaded = false
			case "bootstrap", "load":
				loaded = true
			}
			return "", nil
		}
	}
}

func matrixPlist(target string) func(string) []byte {
	return func(exe string) []byte {
		if target != "" {
			exe = target
		}
		plist, err := service.BuildLaunchAgentPlist(exe)
		if err != nil {
			panic(err)
		}
		return plist
	}
}

// matrixLinux writes a unit (and drop-in) and scripts systemd.
func matrixLinux(unit func(exe string) string, dropIn string, reachable bool) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		path := filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName)
		installed := unit != nil
		if installed {
			matrixFile(t, path, []byte(unit(env.exe)))
		}
		if dropIn != "" {
			matrixFile(t, filepath.Join(path+".d", "override.conf"), []byte(dropIn))
		}
		env.definition = matrixReadFile(path)
		enabled, active := installed, installed
		env.runner.answer = func(call string) (string, error) {
			if !reachable {
				return "Failed to connect to bus: No medium found\n", matrixExit(1)
			}
			_, exists := os.Stat(path)
			switch {
			case strings.Contains(call, " is-enabled "):
				switch {
				case exists != nil:
					return "Failed to get unit file state for " + service.ServiceName + ": No such file or directory\n", matrixExit(1)
				case enabled:
					return "enabled\n", nil
				}
				return "disabled\n", matrixExit(1)
			case strings.Contains(call, " is-active "):
				if active {
					return "active\n", nil
				}
				return "inactive\n", matrixExit(3)
			case strings.Contains(call, " disable --now "):
				enabled, active = false, false
			case strings.Contains(call, " enable --now "):
				enabled, active = true, true
			case strings.Contains(call, " enable "):
				enabled = true
			case strings.Contains(call, " start "):
				active = true
			}
			return "", nil
		}
	}
}

func matrixUnit(target, extra string) func(string) string {
	return func(exe string) string {
		if target != "" {
			exe = target
		}
		unit, err := service.BuildSystemdUnit(exe)
		if err != nil {
			panic(err)
		}
		return string(unit) + extra
	}
}

const (
	matrixHarmlessDropIn = "[Service]\nEnvironment=TERM=xterm\n"
	matrixHook           = "[Service]\nExecStartPre=/usr/bin/logger termp starts\n"
	matrixOtherWindows   = `C:\Users\dev\scoop\apps\termp\current\termpw.exe`
)

// matrixWindows scripts Task Scheduler. command is what the task runs ("" for no
// task, "EXE" for this executable); the query kinds fail as named.
func matrixWindows(command string, invalidXML, cannotRun, xmlQueryFails bool) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		command, invalidXML, xmlQueryFails := command, invalidXML, xmlQueryFails // every cell starts from the same state
		if command == "EXE" {
			command = env.exe
		}
		enabled := true
		task := func() string {
			if command == "" {
				return ""
			}
			return fmt.Sprintf("<Task><Actions><Exec><Command>%s</Command></Exec></Actions><Settings><Enabled>%t</Enabled></Settings></Task>", command, enabled)
		}
		env.definition = task
		env.runner.answer = func(call string) (string, error) {
			if cannotRun {
				return "", errors.New(`exec: "schtasks": executable file not found in %PATH%`)
			}
			fields := strings.Fields(call)
			switch fields[1] {
			case "/Query":
				switch {
				case command == "":
					return "ERROR: The system cannot find the file specified.\n", matrixExit(1)
				case !strings.HasSuffix(call, "/XML"):
					return "", nil
				case xmlQueryFails:
					return "ERROR: Access is denied.\n", matrixExit(1)
				case invalidXML:
					return "<Task><Actions>", nil
				}
				return task(), nil
			case "/Delete":
				command = ""
			case "/Create":
				command, invalidXML, xmlQueryFails = env.exe, false, false
			case "/Change":
				enabled = fields[len(fields)-1] == "/ENABLE"
			}
			return "", nil
		}
	}
}

func matrixStates(goos string) []matrixState {
	switch goos {
	case "darwin":
		return []matrixState{
			{name: "termp's own plist, job loaded", on: true, build: matrixDarwin(matrixPlist(""), true, "")},
			{name: "no plist", build: matrixDarwin(nil, false, "")},
			{name: "plist of another install (two installs), job loaded", unverified: true, on: true, build: matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, "")},
			{name: "damaged plist, job loaded", unverified: true, on: true, build: matrixDarwin(func(string) []byte { return []byte("not a plist") }, true, "")},
			{name: "termp's own plist, launchd cannot be asked", build: matrixDarwin(matrixPlist(""), true, "Operation not permitted\n")},
		}
	case "linux":
		return []matrixState{
			{name: "termp's own unit, enabled and active", on: true, build: matrixLinux(matrixUnit("", ""), "", true)},
			{name: "no unit", build: matrixLinux(nil, "", true)},
			{name: "termp's own unit with a harmless drop-in (Environment=)", on: true, build: matrixLinux(matrixUnit("", ""), matrixHarmlessDropIn, true)},
			{name: "unit of another install, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true)},
			{name: "termp's own unit with an ExecStartPre= hook in the unit, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit("", matrixHook), "", true)},
			{name: "termp's own unit with an ExecStartPre= hook in a drop-in, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit("", ""), matrixHook, true)},
			{name: "termp's own unit, systemd cannot be reached", build: matrixLinux(matrixUnit("", ""), "", false)},
		}
	default:
		return []matrixState{
			{name: "termp's own task, enabled", on: true, build: matrixWindows("EXE", false, false, false)},
			{name: "no task", build: matrixWindows("", false, false, false)},
			{name: "task of another install (Scoop copy), enabled", unverified: true, on: true, build: matrixWindows(matrixOtherWindows, false, false, false)},
			{name: "task exists, schtasks returns invalid XML", unverified: true, build: matrixWindows("EXE", true, false, false)},
			{name: "schtasks cannot run, no task exists", unverified: true, unchecked: true, build: matrixWindows("", false, true, false)},
			{name: "termp's own task, the /XML query is refused", unverified: true, unchecked: true, build: matrixWindows("EXE", false, false, true)},
			{name: "termp's own task, the query runs out of time", unverified: true, unchecked: true, boundedOnly: true, build: func(t *testing.T, env *matrixEnv) {
				matrixWindows("EXE", false, false, false)(t, env)
				env.runner.hang = true
			}},
		}
	}
}

// matrixOwnExe is a path that exists and that `termp autostart install` accepts,
// because setup checks the executable before it registers autostart.
func matrixOwnExe() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	return "/bin/sh"
}

func newMatrixEnv(t *testing.T, goos string, state matrixState) *matrixEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("SHELL", "")
	env := &matrixEnv{goos: goos, exe: matrixOwnExe(), home: home, runner: &matrixRunner{}}
	state.build(t, env)
	env.manager = service.Manager{GOOS: goos, Runner: env.runner, Executable: env.exe}

	oldManager, oldStop := newAutostartManager, stopDaemonAfterAutostart
	newAutostartManager = func() autostartManager { return env.manager }
	stopDaemonAfterAutostart = func() (int, bool, error) { return 0, false, nil }
	t.Cleanup(func() { newAutostartManager, stopDaemonAfterAutostart = oldManager, oldStop })
	return env
}

// matrixCell is what one command printed and did.
type matrixCell struct {
	text       string // the outcome, in one line
	changes    string // service-manager calls other than status queries
	definition string // unchanged, removed, rewritten, created
	saved      bool   // setup only: the choice made beside start-at-login was saved
}

type matrixCommand struct {
	name    string
	forced  bool
	bounded bool // its status query has a deadline
	setup   bool
	run     func(t *testing.T, env *matrixEnv, cell *matrixCell)
}

func matrixOutcome(out string, err error) string {
	var lines []string
	if out = strings.TrimSpace(out); out != "" {
		lines = strings.Split(out, "\n")
	}
	if err != nil {
		lines = append(lines, "error: "+strings.ReplaceAll(err.Error(), "\n", " + "))
	}
	return strings.Join(lines, " / ")
}

func matrixCaptured(t *testing.T, fn func() error) string {
	t.Helper()
	out, err := captureStdout(t, fn)
	return matrixOutcome(out, err)
}

func matrixSetup(from, to bool) func(*testing.T, *matrixEnv, *matrixCell) {
	return func(t *testing.T, env *matrixEnv, cell *matrixCell) {
		cfg := config.Default()
		cfg.StartAtLogin = from
		saved, saves := cfg, 0
		model := newSetupModel(cfg, func(next config.Config) (string, error) {
			saved = next
			saves++
			return "config.toml", nil
		}, env.manager, func() (string, error) { return env.exe, nil })
		keys := []tea.Msg{tea.WindowSizeMsg{Width: 4000, Height: 100}}
		if from != to {
			keys = append(keys, tea.KeyMsg{Type: tea.KeySpace})
		}
		// The third row is "Show your working directory": the choice that has nothing to do with autostart.
		keys = append(keys, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeySpace},
			tea.KeyMsg{Type: tea.KeyEnter}, tea.KeyMsg{Type: tea.KeyEnter})
		var cmd tea.Cmd
		for _, key := range keys {
			var updated tea.Model
			updated, cmd = model.Update(key)
			model = updated.(tui.SetupModel)
		}
		if cmd == nil {
			t.Fatal("setup did not return an apply command")
		}
		updated, _ := model.Update(cmd())
		model = updated.(tui.SetupModel)

		cell.saved = saved.Privacy.ShowDirectory != cfg.Privacy.ShowDirectory
		var parts []string
		switch {
		case model.Err() != nil:
			parts = append(parts, "setup failed: "+strings.ReplaceAll(model.Err().Error(), "\n", " + "))
		case model.Applied():
			for _, line := range strings.Split(model.View(), "\n") {
				if strings.HasPrefix(line, "Autostart: ") {
					parts = append(parts, strings.TrimSpace(line))
				}
			}
		}
		switch {
		case saves == 0:
			parts = append(parts, "config: nothing saved")
		case !cell.saved:
			parts = append(parts, "config: saved, then put back (the other choice is lost)")
		default:
			parts = append(parts, fmt.Sprintf("config: saved with start_at_login = %t", saved.StartAtLogin))
		}
		if warning := model.AutostartWarning(); warning != "" {
			parts = append(parts, "on exit: Warning: setup saved your config but skipped autostart: "+warning)
		}
		cell.text = strings.Join(parts, " / ")
	}
}

func matrixUninstallAll(force bool) func(*testing.T, *matrixEnv, *matrixCell) {
	return func(t *testing.T, env *matrixEnv, cell *matrixCell) {
		configFile := filepath.Join(env.home, "config", "termp", "config.toml")
		matrixFile(t, configFile, []byte("enabled = true\n"))
		running := true
		out, err := captureStdout(t, func() error {
			return uninstallAllWithDeps(force, true, uninstallAllDeps{
				autostartRefusal: autostartRemovalRefusal,
				stopDaemon: func() (int, bool, error) {
					wasRunning := running
					running = false
					return 4242, wasRunning, nil
				},
				removeAutostart:  uninstallAutostart,
				removeCompletion: func(completioninstall.HomeDirFunc) ([]string, error) { return nil, nil },
				homeDir:          func() (string, error) { return env.home, nil },
				targets: func() ([]uninstallRemovalTarget, error) {
					return []uninstallRemovalTarget{{label: "config", path: filepath.Dir(configFile), directory: true}}, nil
				},
				detectInstall: func() updatepkg.InstallMethod { return updatepkg.InstallGeneric },
				genericBinDir: func() (string, error) { return filepath.Join(env.home, "bin"), nil },
				goos:          env.goos,
				stdout:        os.Stdout,
				removeFile:    os.Remove,
				removeAll:     os.RemoveAll,
			})
		})
		// The plan printed first and the binary advice printed last are the same in every cell.
		_, out, _ = strings.Cut(out, "Afterward, remove it with: ")
		_, out, _ = strings.Cut(out, "\n")
		var kept []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line != "" && !strings.HasPrefix(line, "To remove the binary") {
				kept = append(kept, line)
			}
		}
		if running {
			kept = append(kept, "(daemon left running)")
		}
		if _, statErr := os.Stat(configFile); statErr == nil {
			kept = append(kept, "(config kept)")
		}
		cell.text = matrixOutcome(strings.Join(kept, "\n"), err)
	}
}

func matrixCommands() []matrixCommand {
	manager := func(state service.State, err error) string {
		switch {
		case err != nil:
			return matrixOutcome("", err)
		case state.Message != "":
			return "done / Warning: " + state.Message
		}
		return "done"
	}
	return []matrixCommand{
		{name: "status", bounded: true, run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			state := env.manager.StatusContext(ctx)
			_, section, _ := strings.Cut(formatStatus(statusInfo{
				serviceSupported:  state.Supported,
				serviceInstalled:  state.Installed,
				serviceUnverified: state.ForeignTask,
				serviceUnchecked:  state.Unchecked,
				serviceLoaded:     state.Loaded,
				serviceEnabled:    state.Enabled,
				servicePath:       state.Path,
				servicePathLabel:  autostartLocationLabel(env.goos),
				serviceMessage:    state.Message,
			}), "\nAutostart\n")
			section, _, _ = strings.Cut(section, "\n\n")
			var fields []string
			for _, line := range strings.Split(section, "\n") {
				fields = append(fields, strings.Join(strings.Fields(line), " "))
			}
			cell.text = strings.Join(fields, " / ")
		}},
		{name: "stop", bounded: true, run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			state := env.manager.StatusContext(ctx)
			cell.text = matrixCaptured(t, func() error {
				printStopSuccess(1234, state)
				return nil
			}) + fmt.Sprintf(" / (accepts a relaunch by autostart: %t)", serviceMayRelaunch(state))
		}},
		// The install command itself only adds the install-path check and the output format.
		{name: "autostart install", run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = manager(env.manager.Install(env.exe, false))
		}},
		{name: "autostart install --force", forced: true, run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = manager(env.manager.Install(env.exe, true))
		}},
		{name: "autostart uninstall", run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = matrixCaptured(t, func() error { return uninstallAutostart(false, true) })
		}},
		{name: "autostart uninstall --force", forced: true, run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = matrixCaptured(t, func() error { return uninstallAutostart(true, true) })
		}},
		{name: "autostart enable", run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = matrixCaptured(t, func() error { return enable(nil) })
		}},
		{name: "autostart disable", run: func(t *testing.T, env *matrixEnv, cell *matrixCell) {
			cell.text = matrixCaptured(t, func() error { return disable(nil) })
		}},
		{name: "setup, start at login off -> off", setup: true, run: matrixSetup(false, false)},
		{name: "setup, start at login on -> off", setup: true, run: matrixSetup(true, false)},
		{name: "setup, start at login off -> on", setup: true, run: matrixSetup(false, true)},
		{name: "setup, start at login on -> on", setup: true, run: matrixSetup(true, true)},
		{name: "uninstall --all", run: matrixUninstallAll(false)},
		{name: "uninstall --all --force", forced: true, run: matrixUninstallAll(true)},
	}
}

// matrixRun runs one command in a fresh home and reports what it printed and did.
func matrixRun(t *testing.T, goos string, state matrixState, command matrixCommand) matrixCell {
	t.Helper()
	env := newMatrixEnv(t, goos, state)
	before := env.definition()
	var cell matrixCell
	command.run(t, env, &cell)
	cell.changes = env.runner.changes()
	switch after := env.definition(); {
	case after == before:
		cell.definition = "unchanged"
	case after == "":
		cell.definition = "removed"
	case before == "":
		cell.definition = "created"
	default:
		cell.definition = "rewritten"
	}
	launcher := filepath.Join(filepath.Dir(env.exe), "termpw.exe")
	replacer := strings.NewReplacer(
		strconv.Quote(launcher), `"LAUNCHER"`, launcher, "LAUNCHER",
		strconv.Quote(env.exe), `"EXE"`, env.exe, "EXE",
		filepath.Join(env.home, "config", "termp"), "HOME/config/termp", // one spelling on every host
		strconv.Quote(env.home), `"HOME"`, env.home, "HOME",
	)
	cell.text = strings.TrimSpace(replacer.Replace(cell.text))
	return cell
}

// matrixBroken names the rule a cell breaks, whatever its exact words are.
func matrixBroken(state matrixState, command matrixCommand, cell matrixCell) string {
	unforced := state.unverified && !command.forced
	switch {
	case unforced && (cell.changes != "nothing" || cell.definition != "unchanged"):
		return "changed a definition that is not provably termp's own without --force"
	case unforced && strings.Contains(strings.ToLower(cell.text), "stopped daemon"):
		return "stopped the daemon although the removal was refused"
	case state.unverified && command.setup && !cell.saved:
		return "lost the setup choice that has nothing to do with autostart"
	case state.on && command.name == "status" && (strings.Contains(cell.text, "Installed no") ||
		strings.Contains(cell.text, "Loaded no") || strings.Contains(cell.text, "Enabled no")):
		return "reports autostart as off while the service manager runs it"
	case state.on && command.name == "stop" && !strings.HasSuffix(cell.text, "autostart: true)"):
		return "does not expect the daemon to be started again"
	case state.unchecked && command.name == "stop" && strings.Contains(cell.text, "--force"):
		return "offers to remove an autostart that nobody has seen"
	}
	return ""
}

func TestAutostartMatrix(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			if goos != "windows" && runtime.GOOS == "windows" {
				t.Skip("launchd and systemd definitions name Unix paths")
			}
			var transcript strings.Builder
			for _, state := range matrixStates(goos) {
				fmt.Fprintf(&transcript, "## %s: %s\n", goos, state.name)
				for _, command := range matrixCommands() {
					if state.boundedOnly && !command.bounded {
						continue
					}
					cell := matrixRun(t, goos, state, command)
					fmt.Fprintf(&transcript, "%s\n    %s\n    runs: %s; definition: %s\n", command.name, cell.text, cell.changes, cell.definition)
					if broken := matrixBroken(state, command, cell); broken != "" {
						t.Errorf("%s, %s: %s\n    %s\n    runs: %s; definition: %s", state.name, command.name, broken, cell.text, cell.changes, cell.definition)
					}
				}
				transcript.WriteByte('\n')
			}
			golden := filepath.Join("testdata", "autostart_matrix_"+goos+".txt")
			if os.Getenv("TERMP_MATRIX_UPDATE") != "" {
				if err := os.WriteFile(golden, []byte(transcript.String()), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			got, wantLines := strings.Split(transcript.String(), "\n"), strings.Split(strings.ReplaceAll(string(want), "\r\n", "\n"), "\n")
			for i := 0; i < len(got) || i < len(wantLines); i++ {
				if i >= len(got) || i >= len(wantLines) || got[i] != wantLines[i] {
					t.Errorf("%s line %d (TERMP_MATRIX_UPDATE=1 rewrites the file once the change is meant):\n got: %s\nwant: %s",
						golden, i+1, strings.Join(got[min(i, len(got)):min(i+1, len(got))], ""), strings.Join(wantLines[min(i, len(wantLines)):min(i+1, len(wantLines))], ""))
				}
			}
		})
	}
}
