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
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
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
	hang   bool // a bounded query gets no answer before its deadline, as on a machine that is too slow
	// late, when set, holds a hung query until it is closed: the real runner returns
	// only after its child is killed, which is later than `termp status` waits.
	late chan struct{}
	// mu guards calls and gaveUp, which the status probe's goroutine shares with the test.
	mu     sync.Mutex
	gaveUp bool // the command has returned; what its abandoned probe does next is not its doing
}

func (r *matrixRunner) Run(name string, args ...string) ([]byte, error) {
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	out, err := r.answer(call)
	return []byte(out), err
}

func (r *matrixRunner) RunContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	if r.hang {
		r.mu.Lock()
		if !r.gaveUp {
			r.calls = append(r.calls, name+" "+strings.Join(args, " "))
		}
		r.mu.Unlock()
		<-ctx.Done()
		if r.late != nil {
			<-r.late
		}
		return nil, ctx.Err()
	}
	return r.Run(name, args...)
}

func matrixIsQuery(call string) bool {
	verb := strings.Fields(call)[1]
	return verb == "print" || verb == "/Query" || strings.Contains(call, " is-enabled ") || strings.Contains(call, " is-active ")
}

// summary names the service-manager calls in order: all of them, or only those
// that are not status queries.
func (r *matrixRunner) summary(queries bool) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var verbs []string
	for _, call := range r.calls {
		fields := strings.Fields(call)
		switch {
		case matrixIsQuery(call) && !queries:
		case fields[0] == "systemctl":
			verbs = append(verbs, strings.TrimSuffix(strings.Join(fields[2:], " "), " "+service.ServiceName))
		case fields[1] == "/Change", fields[1] == "/Query" && strings.HasPrefix(fields[len(fields)-1], "/"):
			verbs = append(verbs, fields[1]+" "+fields[len(fields)-1])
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
	uid        string // whose launchd domain is asked
	runner     *matrixRunner
	manager    service.Manager
	definition func() string // the definition as it is now, "" when there is none

	daemonStopped func() // optional: what `uninstall --all` stopping the daemon does to the service (#1118)
}

type matrixState struct {
	name        string
	unverified  bool // not provably termp's own: nothing may change it without --force
	unreachable bool // the service manager gives no answer, so no command that needs it can work
	on          bool // the service manager reports it enabled and running
	hangs       bool // no answer in time; only the commands whose query has a deadline are run
	present     bool // with hangs: a definition exists, or only the service manager could tell
	halfDone    bool // a change begins and cannot be finished or undone, so nothing may be called unchanged
	build       func(t *testing.T, env *matrixEnv)
}

// matrixHung is build with a service manager that does not answer in time.
func matrixHung(build func(*testing.T, *matrixEnv)) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		env.runner.hang = true
	}
}

// matrixRefusing is build with a service manager that refuses a call for which refusal is not "" (#897).
func matrixRefusing(build func(*testing.T, *matrixEnv), refusal func(call string) string) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		answer := env.runner.answer
		env.runner.answer = func(call string) (string, error) {
			if out := refusal(call); out != "" {
				return out, matrixExit(1)
			}
			return answer(call)
		}
	}
}

// matrixLost is build with a service manager that refuses everything after the first change it makes.
func matrixLost(build func(*testing.T, *matrixEnv), out string) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		changed := false
		matrixRefusing(build, func(call string) string {
			if changed {
				return out
			}
			changed = !matrixIsQuery(call)
			return ""
		})(t, env)
	}
}

// matrixDangling is build with link, a folder above the definition, linked to a folder that was deleted.
func matrixDangling(link string, build func(*testing.T, *matrixEnv)) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		path := filepath.Join(env.home, link)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(env.home, "deleted"), path); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	matrixBusError = "Failed to connect to bus: No medium found\n"
	matrixDenied   = "ERROR: Access is denied.\n"
)

// matrixNoDomain is what launchctl says without a login session, as over ssh.
func matrixNoDomain(call string) string {
	switch strings.Fields(call)[1] {
	case "print":
		return "Bad request.\nCould not find domain for user gui: 501\n"
	case "load", "unload":
		return "Load failed: 5: Input/output error\n"
	}
	return "125: Domain does not support specified action\n"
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

// matrixSudo is build run as root: gui/0 can hold no job, so it answers the same wherever the job is.
func matrixSudo(build func(*testing.T, *matrixEnv)) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		env.uid = "0"
		env.runner.answer = func(call string) (string, error) {
			const unsupported = "125: Domain does not support specified action\n"
			switch strings.Fields(call)[1] {
			case "print":
				return "Could not print domain: " + unsupported, matrixExit(125)
			case "bootout":
				return "Boot-out failed: " + unsupported, matrixExit(125)
			case "bootstrap":
				return "Bootstrap failed: " + unsupported, matrixExit(125)
			}
			return "", nil // load and unload use the system domain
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

// matrixLinux writes a unit (and a drop-in named override.conf, or dropInName) and scripts systemd.
func matrixLinux(unit func(exe string) string, dropIn string, reachable bool, dropInName ...string) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		path := filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName)
		installed := unit != nil
		if installed {
			matrixFile(t, path, []byte(unit(env.exe)))
		}
		if dropIn != "" {
			matrixFile(t, filepath.Join(path+".d", append(dropInName, "override.conf")[0]), []byte(dropIn))
		}
		env.definition = matrixReadFile(path)
		enabled, active := installed, installed
		env.runner.answer = func(call string) (string, error) {
			if !reachable {
				return matrixBusError, matrixExit(1)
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
	matrixOtherCommand   = "[Service]\nExecStart=\nExecStart=/opt/other/bin/daemon\n"
	matrixOtherWindows   = `C:\Users\dev\scoop\apps\termp\current\termpw.exe`
	matrixMixedWindows   = `C:\Tools\backup.exe</Command></Exec><Exec><Command>EXE`
)

// matrixWindows scripts Task Scheduler. command is what the task runs ("" for no
// task, "EXE" stands for this executable); the query kinds fail as named.
func matrixWindows(command string, invalidXML, cannotRun, xmlQueryFails bool) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		command, invalidXML, xmlQueryFails := command, invalidXML, xmlQueryFails // every cell starts from the same state
		command = strings.Replace(command, "EXE", env.exe, 1)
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

func matrixDeniesChanges(call string) string {
	if matrixIsQuery(call) {
		return ""
	}
	return matrixDenied
}

func matrixStates(goos string) []matrixState {
	switch goos {
	case "darwin":
		return []matrixState{
			{name: "termp's own plist, job loaded", on: true, build: matrixDarwin(matrixPlist(""), true, "")},
			{name: "no plist", build: matrixDarwin(nil, false, "")},
			{name: "no plist, job loaded (the plist was deleted by hand)", build: matrixDarwin(nil, true, "")},
			{name: "no plist, no login domain (over ssh)", build: matrixDarwin(nil, false, "Bad request.\nCould not find domain for user gui: 501\n")},
			{name: "no plist, with sudo", build: matrixSudo(matrixDarwin(nil, false, ""))},
			{name: "termp's own plist, with sudo", build: matrixSudo(matrixDarwin(matrixPlist(""), true, ""))},
			{name: "no plist, launchctl print fails", build: matrixDarwin(nil, true, "Operation not permitted\n")},
			{name: "plist of another install (two installs), job loaded", unverified: true, on: true, build: matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, "")},
			{name: "damaged plist, job loaded", unverified: true, on: true, build: matrixDarwin(func(string) []byte { return []byte("not a plist") }, true, "")},
			{name: "termp's own plist, launchctl print fails", build: matrixDarwin(matrixPlist(""), true, "Operation not permitted\n")},
			{name: "plist of another install, launchctl print fails", unverified: true, unreachable: true, build: matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, "Operation not permitted\n")},
			{name: "termp's own plist, launchd does not answer in time", unreachable: true, hangs: true, present: true, build: matrixHung(matrixDarwin(matrixPlist(""), true, ""))},
			{name: "no plist, launchd does not answer in time", unreachable: true, hangs: true, build: matrixHung(matrixDarwin(nil, false, ""))},
			{name: "plist of another install, launchd does not answer in time", unverified: true, unreachable: true, hangs: true, present: true, build: matrixHung(matrixDarwin(matrixPlist("/opt/homebrew/bin/termp"), true, ""))},
			{name: "termp's own plist, no login domain, launchctl refuses every call", unreachable: true, build: matrixRefusing(matrixDarwin(matrixPlist(""), true, ""), matrixNoDomain)},
			{name: "no plist, no login domain, launchctl refuses every call", unreachable: true, build: matrixRefusing(matrixDarwin(nil, false, ""), matrixNoDomain)},
			{name: "no plist, launchctl refuses every call", unreachable: true, build: matrixRefusing(matrixDarwin(nil, true, ""), func(string) string { return "Operation not permitted\n" })},
			{name: "termp's own plist, launchctl refuses everything after its first change", halfDone: true, build: matrixLost(matrixDarwin(matrixPlist(""), true, ""), "Operation not permitted\n")},
			{name: "no plist, launchctl refuses everything after its first change", halfDone: true, build: matrixLost(matrixDarwin(nil, false, ""), "Operation not permitted\n")},
			{name: "no plist, its folder is a link that leads nowhere", build: matrixDangling(filepath.Join("Library", "LaunchAgents"), matrixDarwin(nil, false, ""))},
		}
	case "linux":
		return []matrixState{
			{name: "termp's own unit, enabled and active", on: true, build: matrixLinux(matrixUnit("", ""), "", true)},
			{name: "no unit", build: matrixLinux(nil, "", true)},
			{name: "termp's own unit with a harmless drop-in (Environment=)", on: true, build: matrixLinux(matrixUnit("", ""), matrixHarmlessDropIn, true)},
			{name: "unit of another install, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true)},
			{name: "termp's own unit with an ExecStartPre= hook in the unit, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit("", matrixHook), "", true)},
			{name: "termp's own unit with an ExecStartPre= hook in a drop-in, enabled and active", unverified: true, on: true, build: matrixLinux(matrixUnit("", ""), matrixHook, true)},
			{name: "termp's own unit, systemd cannot be reached", unreachable: true, build: matrixLinux(matrixUnit("", ""), "", false)},
			{name: "unit of another install, systemd cannot be reached", unverified: true, unreachable: true, build: matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", false)},
			{name: "no unit, a drop-in that replaces the command is left", build: matrixLinux(nil, matrixOtherCommand, true)},
			{name: "no unit, a harmless drop-in (Environment=) is left", build: matrixLinux(nil, matrixHarmlessDropIn, true)},
			{name: "no unit, a drop-in systemd ignores (hidden name) is left", build: matrixLinux(nil, matrixOtherCommand, true, ".override.conf")},
			{name: "termp's own unit, systemd does not answer in time", unreachable: true, hangs: true, present: true, build: matrixHung(matrixLinux(matrixUnit("", ""), "", true))},
			{name: "no unit, systemd does not answer in time", unreachable: true, hangs: true, build: matrixHung(matrixLinux(nil, "", true))},
			{name: "unit of another install, systemd does not answer in time", unverified: true, unreachable: true, hangs: true, present: true, build: matrixHung(matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true))},
			{name: "no unit, systemd cannot be reached", unreachable: true, build: matrixLinux(nil, "", false)},
			{name: "termp's own unit, systemd cannot be reached after its first change", halfDone: true, build: matrixLost(matrixLinux(matrixUnit("", ""), "", true), matrixBusError)},
			{name: "termp's own unit, systemd does not finish turning it off", halfDone: true, build: matrixRefusing(matrixLinux(matrixUnit("", ""), "", true), func(call string) string {
				if matrixIsQuery(call) || strings.Contains(call, " disable ") {
					return "Failed to disable unit: Connection timed out\n"
				}
				return ""
			})},
			{name: "no unit, a folder above it is a link that leads nowhere", build: matrixDangling(".config", matrixLinux(nil, "", true))},
			{name: "no unit, a folder above it is a link that leads nowhere, systemd cannot be reached", unreachable: true, build: matrixDangling(".config", matrixLinux(nil, "", false))},
		}
	default:
		return []matrixState{
			{name: "termp's own task, enabled", on: true, build: matrixWindows("EXE", false, false, false)},
			{name: "no task", build: matrixWindows("", false, false, false)},
			{name: "task of another install (Scoop copy), enabled", unverified: true, on: true, build: matrixWindows(matrixOtherWindows, false, false, false)},
			{name: "termp's own task with another program added as an action, enabled", unverified: true, on: true, build: matrixWindows(matrixMixedWindows, false, false, false)},
			{name: "task exists, schtasks returns invalid XML", unverified: true, build: matrixWindows("EXE", true, false, false)},
			{name: "schtasks cannot run, no task exists", unverified: true, unreachable: true, build: matrixWindows("", false, true, false)},
			{name: "termp's own task, the /XML query is refused", unverified: true, unreachable: true, build: matrixWindows("EXE", false, false, true)},
			{name: "termp's own task, schtasks does not answer in time", unverified: true, unreachable: true, hangs: true, present: true, build: matrixHung(matrixWindows("EXE", false, false, false))},
			{name: "no task, schtasks does not answer in time", unverified: true, unreachable: true, hangs: true, present: true, build: matrixHung(matrixWindows("", false, false, false))},
			{name: "task of another install, schtasks does not answer in time", unverified: true, unreachable: true, hangs: true, present: true, build: matrixHung(matrixWindows(matrixOtherWindows, false, false, false))},
			{name: "termp's own task, changes are denied", on: true, build: matrixRefusing(matrixWindows("EXE", false, false, false), matrixDeniesChanges)},
			{name: "termp's own task, only its removal is denied", on: true, build: matrixRefusing(matrixWindows("EXE", false, false, false), func(call string) string {
				if strings.Contains(call, "/Delete") {
					return matrixDenied
				}
				return ""
			})},
			{name: "no task, changes are denied", build: matrixRefusing(matrixWindows("", false, false, false), matrixDeniesChanges)},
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
	env := &matrixEnv{goos: goos, exe: matrixOwnExe(), home: home, uid: "501", runner: &matrixRunner{}}
	state.build(t, env)
	env.manager = service.Manager{GOOS: goos, Runner: env.runner, Executable: env.exe, UID: env.uid}

	oldManager, oldStop := newAutostartManager, stopDaemonAfterAutostart
	newAutostartManager = func() autostartManager { return env.manager }
	stopDaemonAfterAutostart = func() (int, bool, error) { return 0, false, nil }
	t.Cleanup(func() { newAutostartManager, stopDaemonAfterAutostart = oldManager, oldStop })
	return env
}

// matrixCell is what one command printed and did.
type matrixCell struct {
	text           string // the outcome, in one line
	calls          string // every service-manager call, in order
	changes        string // those that are not status queries
	definition     string // unchanged, removed, rewritten, created
	saved          bool   // setup only: the choice made beside start-at-login was saved
	startAtLogin   bool   // setup only: the start_at_login that was saved
	installed      bool   // a definition exists afterwards
	leftUnverified bool   // it wrote a definition without --force that is then not provably termp's own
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

		cell.startAtLogin = saved.StartAtLogin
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
			parts = append(parts, "on exit: Warning: setup saved your config but skipped autostart: "+terminaltext.SanitizeSingleLine(warning))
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
				blockedService:   blockedServiceRuns,
				stopDaemon: func(bool) (int, bool, error) {
					wasRunning := running
					running = false
					if env.daemonStopped != nil {
						env.daemonStopped()
					}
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
			cell.text = matrixStatus(t, env)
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

// matrixStatus runs the real `termp status` and keeps its Autostart section.
func matrixStatus(t *testing.T, env *matrixEnv) string {
	t.Helper()
	oldLister, oldTimeout := newOneShotLister, statusTimeout
	newOneShotLister = func() detector.ProcessLister { return watchTestLister{} }
	defer func() { newOneShotLister, statusTimeout = oldLister, oldTimeout }()
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(env.home, "no-discord"))
	if env.runner.hang {
		// The query returns only after status has stopped waiting for it.
		env.runner.late, statusTimeout = make(chan struct{}), 100*time.Millisecond
		defer func() {
			env.runner.mu.Lock()
			env.runner.gaveUp = true
			env.runner.mu.Unlock()
			close(env.runner.late)
		}()
	}
	out, err := captureStdout(t, func() error { return status(nil) })
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(out, "\nAutostart\n")
	section, _, _ = strings.Cut(section, "\n\n")
	var fields []string
	for _, line := range strings.Split(section, "\n") {
		words := strings.Fields(line)
		// status labels the location for the host it runs on; the cell is about env.goos.
		if len(words) > 0 && words[0] == autostartLocationLabel(runtime.GOOS) {
			words[0] = autostartLocationLabel(env.goos)
		}
		fields = append(fields, strings.Join(words, " "))
	}
	return strings.Join(fields, " / ")
}

// matrixRun runs one command in a fresh home and reports what it printed and did.
func matrixRun(t *testing.T, goos string, state matrixState, command matrixCommand) matrixCell {
	t.Helper()
	env := newMatrixEnv(t, goos, state)
	before := env.definition()
	var cell matrixCell
	command.run(t, env, &cell)
	cell.calls, cell.changes = env.runner.summary(true), env.runner.summary(false)
	cell.installed = env.definition() != ""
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
	if !command.forced && (cell.definition == "created" || cell.definition == "rewritten") {
		cell.leftUnverified = env.manager.Status().ForeignTask
	}
	launcher := filepath.Join(filepath.Dir(env.exe), "termpw.exe")
	replacer := strings.NewReplacer(
		strconv.Quote(launcher), `"LAUNCHER"`, launcher, "LAUNCHER",
		strconv.Quote(env.exe), `"EXE"`, env.exe, "EXE",
		filepath.Join(env.home, "config", "termp"), "HOME/config/termp", // one spelling on every host
		strconv.Quote(env.home), `"HOME"`, env.home, "HOME",
		"gui/501/", "gui/UID/",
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
	case command.setup && !cell.saved:
		return "lost the setup choice that has nothing to do with autostart"
	case command.setup && cell.startAtLogin != cell.installed && !strings.Contains(cell.text, "skipped autostart: "):
		return "saved a start_at_login that differs from what is installed, without saying so"
	case state.halfDone && command.setup && (strings.Contains(cell.text, "left unchanged") || strings.Contains(cell.text, "left as it")):
		return "calls a half-done change unchanged"
	case state.unreachable && command.setup && (strings.Contains(cell.text, "Autostart: installed") || strings.Contains(cell.text, "Autostart: removed") || strings.Contains(cell.text, "is still on")):
		return "claims to know the state while the service manager gives no answer"
	case state.unreachable && command.setup && strings.Contains(cell.text, "autostart install"):
		return "advises an install while the service manager gives no answer"
	case cell.leftUnverified:
		return "wrote a definition without --force that is then not provably termp's own"
	case state.on && command.name == "status" && (strings.Contains(cell.text, "Installed no") ||
		strings.Contains(cell.text, "Loaded no") || strings.Contains(cell.text, "Enabled no")):
		return "reports autostart as off while the service manager runs it"
	case state.on && command.name == "stop" && !strings.HasSuffix(cell.text, "autostart: true)"):
		return "does not expect the daemon to be started again"
	case state.unreachable && (command.name == "stop" || command.setup) && strings.Contains(cell.text, "--force"):
		return "offers a --force command while the service manager gives no answer"
	case state.hangs && state.present && command.name == "status" && strings.Contains(cell.text, "Installed no"):
		return "says not installed although the service manager never answered"
	case state.hangs && state.unverified && command.name == "status" &&
		!strings.Contains(cell.text, "different installation") && !strings.Contains(cell.text, "Installed unknown"):
		return "lost what the definition file says because the service manager never answered"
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
					if state.hangs && !command.bounded {
						continue
					}
					cell := matrixRun(t, goos, state, command)
					fmt.Fprintf(&transcript, "%s\n    %s\n    calls: %s; definition: %s\n", command.name, cell.text, cell.calls, cell.definition)
					if broken := matrixBroken(state, command, cell); broken != "" {
						t.Errorf("%s, %s: %s\n    %s\n    calls: %s; definition: %s", state.name, command.name, broken, cell.text, cell.calls, cell.definition)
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
