package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

func TestTerminalError(t *testing.T) {
	sentinel := errors.New("boom")
	joined := errors.Join(errors.New("first"), errors.New("second"))
	for _, err := range []error{
		sentinel,
		fmt.Errorf("stop daemon: %w", sentinel),
		fmt.Errorf("naïve 漢字 👩‍👩‍👧 «путь» \"C:\\x\\u202e\" `(\\x1b`: %w  ", &fs.PathError{Op: "open", Path: "/tmp/é 1", Err: fs.ErrNotExist}),
		joined,
		fmt.Errorf("autostart was removed, but: %w", joined),
		errors.Join(joined, fmt.Errorf("rollback: %w", joined)),
		fmt.Errorf("%w: %w", sentinel, fs.ErrPermission),
		errors.New(startupConfigError("/tmp/a\nb", errors.New("x\x1b[31m\u202e"))), // already sanitized
	} {
		if got := terminalError(err); got != err.Error() {
			t.Errorf("terminalError changed ordinary text: got %q, want %q", got, err.Error())
		}
	}

	hostile := errors.New("read /a\r\nFORGED\x1b[2J: no")
	for _, tt := range []struct {
		err  error
		want string
	}{
		{hostile, "read /a ; FORGED: no"},
		{errors.Join(hostile, sentinel), "read /a ; FORGED: no\nboom"},
		{fmt.Errorf("x\ty\nz: %w", errors.Join(sentinel, hostile)), "xy ; z: boom\nread /a ; FORGED: no"},
		{fmt.Errorf("%w: %w", hostile, joined), "read /a ; FORGED: no: first ; second"},
	} {
		if got := terminalError(tt.err); got != tt.want {
			t.Errorf("terminalError(%q) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

func TestTerminalLog(t *testing.T) {
	var output bytes.Buffer
	logger := log.New(terminalLog{&output}, "termp: ", log.Lmsgprefix)
	logger.Print("naïve 漢字 👩‍👩‍👧 trailing ")
	logger.Printf("remove %s: no", "/a\nFORGED\x1b]0;x\x07\u009b")
	if got, want := output.String(), "termp: naïve 漢字 👩‍👩‍👧 trailing \ntermp: remove /a ; FORGED: no\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

// TestInvalidFlagCostIsLinear pins #989 where a user meets it: 16 times the hostile flag
// costs about 16 times the time, not 256 times. The limit of 80 is for a loaded machine.
func TestInvalidFlagCostIsLinear(t *testing.T) {
	perCall := func(size int) time.Duration {
		args := []string{"-" + strings.Repeat("\x9d", size)}
		calls, start := 0, time.Now()
		for time.Since(start) < 20*time.Millisecond { // longer than a coarse clock's tick
			fs := flag.NewFlagSet("status", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			if err := parseCommandFlags(fs, args); !errors.Is(err, errCommandUsage) {
				t.Fatalf("parseCommandFlags error = %v, want errCommandUsage", err)
			}
			calls++
		}
		return time.Since(start) / time.Duration(calls)
	}
	var short, long time.Duration
	for range 20 { // one quiet attempt is enough
		if short, long = perCall(2048), perCall(16*2048); long < 80*short {
			return
		}
	}
	t.Errorf("a flag of 2 KB takes %v, one of 32 KB takes %v", short, long)
}

// captureTerminal runs fn with stdout, stderr and the logger set up as main does, and
// returns everything they received, including the error main would print on exit.
func captureTerminal(t *testing.T, fn func() error) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "terminal"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	stdout, stderr, logged, wasVerbose := os.Stdout, os.Stderr, log.Writer(), verbose
	os.Stdout, os.Stderr = file, file
	log.SetOutput(terminalLog{file})
	defer func() {
		os.Stdout, os.Stderr, verbose = stdout, stderr, wasVerbose
		log.SetOutput(logged)
	}()
	if err := fn(); err != nil && !printDispatchUsageError(err, os.Stderr) {
		logExitError(err)
	}
	output, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

type hostileRunner struct{ err error }

func (r hostileRunner) Run(context.Context, updatepkg.Command, io.Reader, io.Writer, io.Writer) error {
	return r.err
}

// hostileManager answers every autostart action with the same state and error.
type hostileManager struct {
	state service.State
	err   error
}

func (m hostileManager) Install(string, bool) (service.State, error) { return m.state, m.err }
func (m hostileManager) Uninstall(bool) (service.State, error)       { return m.state, m.err }
func (m hostileManager) Enable() (service.State, error)              { return m.state, m.err }
func (m hostileManager) Disable() (service.State, error)             { return m.state, m.err }
func (m hostileManager) Status() service.State                       { return m.state }
func (m hostileManager) StatusContext(context.Context) service.State { return m.state }
func (m hostileManager) DefinitionState() service.State              { return m.state }

type fixedRelease struct {
	result updatepkg.Result
	err    error
}

func (r fixedRelease) Latest(context.Context, string) (updatepkg.Result, error) {
	return r.result, r.err
}

// TestNoCommandPrintsRawUntrustedText crosses the commands with the untrusted text each can
// print: arguments, config, paths from the environment, state files, the service manager,
// the updater and the process list (#799).
func TestNoCommandPrintsRawUntrustedText(t *testing.T) {
	var c0, c1, bidi strings.Builder
	for r := rune(1); r < 0x20; r++ {
		c0.WriteString("a" + string(r))
	}
	for r := rune(0x7f); r <= 0x9f; r++ {
		c1.WriteString("a" + string(r))
	}
	for _, r := range "\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069" {
		bidi.WriteString("a" + string(r))
	}
	for name, hostile := range map[string]string{
		"C0":        c0.String(),
		"DEL C1":    c1.String(),
		"bidi":      bidi.String(),
		"sequences": "\x1b]0;x\x07\x1b[31m\x1bPq\x1b\\\x1bc\x1b]52;c;eA",
		"lines":     "a\nFORGED\r\nFORGED\rFORGED",
		"raw bytes": "a\x9b2J\x9d0;x\x9c\xff",
	} {
		t.Run(name, func(t *testing.T) { testHostileText(t, hostile) })
	}
}

func testHostileText(t *testing.T, hostile string) {
	hostileErr := fmt.Errorf("tool said %s: %w", hostile, errors.Join(errors.New(hostile), &fs.PathError{Op: "open", Path: hostile, Err: fs.ErrNotExist}))
	check := func(name string, setup func(t *testing.T), fn func() error) {
		t.Run(name, func(t *testing.T) {
			configHome := withTermpConfigHome(t)
			for _, name := range []string{"XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "LOCALAPPDATA"} {
				t.Setenv(name, t.TempDir())
			}
			t.Setenv("DISCORD_IPC_PATH", filepath.Join(configHome, "no-such-socket"))
			t.Setenv("PATH", t.TempDir()) // no launchctl, systemctl, brew or go
			withFakeAutostartManager(t, fakeAutostartManager{})
			withFakeAutostartStop(t, func() (int, bool, error) { return 0, false, nil })
			lister := newOneShotLister
			newOneShotLister = func() detector.ProcessLister { return watchTestLister{} }
			t.Cleanup(func() { newOneShotLister = lister })
			if setup != nil {
				setup(t)
			}
			output := captureTerminal(t, fn)
			if output == "" {
				t.Error("printed nothing")
			}
			assertTerminalSafe(t, output)
		})
	}
	command := func(args ...string) func() error {
		return func() error { return dispatchCommand(args[0], args[1:]) }
	}

	// Arguments. Every one of these is refused before the command acts.
	prefixes := [][]string{{"completion", "uninstall"}, {"config", "init"}, {"autostart", "status"}}
	for _, name := range commandNames() {
		prefixes = append(prefixes, []string{name})
	}
	for _, prefix := range prefixes {
		for _, arg := range []string{"x" + hostile, "-" + hostile, "--verbose=" + hostile, "--force=" + hostile} {
			check(fmt.Sprintf("arg/%s/%.3q", strings.Join(prefix, " "), arg), nil, command(append(prefix[:len(prefix):len(prefix)], arg)...))
		}
	}
	check("arg/unknown command", nil, command(hostile))
	check("arg/root", nil, func() error { _, _, _, err := parseRoot([]string{"-" + hostile}); return err })

	// Config text, written with TOML escapes.
	var toml strings.Builder
	for _, r := range hostile {
		fmt.Fprintf(&toml, `\U%08X`, r)
	}
	for name, text := range map[string]string{
		"regex":       "[[custom_tools]]\nid = \"tool\"\ndisplay_name = \"Tool\"\nimage_key = \"tool\"\nmatch = { name = \"tool\" }\nexclude = \"(%s\"\n",
		"tool id":     "[tools.\"t%s\"]\nbuttons = [{ label = \"\", url = \"https://example.com\" }]\n",
		"custom id":   "[[custom_tools]]\nid = \"tool%s\"\ndisplay_name = \"Tool\"\nimage_key = \"tool\"\nmatch = { name = \"tool\" }\n",
		"image url":   "[[custom_tools]]\nid = \"tool\"\ndisplay_name = \"Tool\"\nimage_url = \"https://example.com/%s\"\nmatch = { name = \"tool\" }\n",
		"accent":      "[ui]\naccent_color = \"%s\"\n",
		"unknown key": "\"key%s\" = 1\n",
		"interval":    "scan_interval = \"%s\"\n",
		"pin":         "pin = \"%s\"\n",
	} {
		write := func(t *testing.T) {
			path := config.DefaultPath()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(fmt.Sprintf(text, toml.String())), 0o600); err != nil {
				t.Fatal(err)
			}
			started := time.Now().Add(-time.Minute)
			newOneShotLister = func() detector.ProcessLister {
				return watchTestLister{processes: []detector.Process{{
					Pid: 101, Name: "tool", Cwd: "/" + hostile, CreateTime: started, Owned: true,
					TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"},
				}}}
			}
		}
		for _, args := range [][]string{{"setup"}, {"status"}, {"watch", "--once"}, {"start"}, {"version"}, {"config", "init"}} {
			check("config/"+name+"/"+strings.Join(args, " "), write, command(args...))
		}
	}

	// Paths from the environment. Where the system refuses such a name the command
	// prints the refusal, which repeats it.
	for name, variables := range map[string][]string{
		"config":  {"XDG_CONFIG_HOME", "APPDATA"},
		"home":    {"HOME", "USERPROFILE"},
		"state":   {"XDG_STATE_HOME", "LOCALAPPDATA"},
		"cache":   {"XDG_CACHE_HOME", "XDG_RUNTIME_DIR"},
		"data":    {"XDG_DATA_HOME"},
		"discord": {"DISCORD_IPC_PATH"},
	} {
		set := func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "d"+hostile)
			for _, variable := range variables {
				t.Setenv(variable, dir)
			}
			if name == "home" {
				_ = os.Unsetenv("XDG_CONFIG_HOME") // restored by withTermpConfigHome's Setenv
				_ = os.Unsetenv("XDG_DATA_HOME")
			}
		}
		for _, args := range [][]string{{"config", "init"}, {"config", "init", "--force"}, {"setup"}, {"status"}, {"watch", "--once"}, {"watch"}, {"settings"}, {"start"}, {"stop"}, {"completion", "uninstall"}} {
			check("env/"+name+"/"+strings.Join(args, " "), set, command(args...))
		}
		check("env/"+name+"/installed completion", set, func() error {
			if _, err := completioninstall.Install("bash", "# script\n", os.UserHomeDir); err != nil {
				return err
			}
			return completion([]string{"uninstall"})
		})
	}

	// State files.
	check("state/pid file", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Dir(pidFilePath()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pidFilePath(), []byte(hostile), 0o600); err != nil {
			t.Fatal(err)
		}
	}, command("stop"))
	check("state/last update", nil, func() error {
		if err := updatepkg.RecordLastUpdate(updatepkg.DefaultCachePath(), updatepkg.LastUpdate{Version: "v1.0.0" + hostile, UpdatedAt: time.Now()}); err != nil {
			return err
		}
		printLastUpdate(os.Stdout, updatepkg.DefaultCachePath())
		return nil
	})

	// The service manager.
	state := service.State{Supported: true, Installed: true, Path: "/" + hostile, Message: hostile}
	for _, manager := range []hostileManager{{state, nil}, {state, hostileErr}} {
		for _, args := range [][]string{{"install", "--force"}, {"uninstall"}, {"disable"}, {"enable"}, {"status"}} {
			check(fmt.Sprintf("service/%s/error=%t", args[0], manager.err != nil), func(*testing.T) {
				newAutostartManager = func() autostartManager { return manager } // restored by withFakeAutostartManager
			}, command(args...))
		}
	}

	// The full uninstall, with every effect stubbed.
	uninstallDeps := func(kept bool) uninstallAllDeps {
		dir := filepath.Join(t.TempDir(), "d"+hostile, "termp")
		if kept {
			_ = os.MkdirAll(filepath.Join(dir, "unknown"), 0o700)
		}
		return uninstallAllDeps{
			stopDaemon:       func(bool) (int, bool, error) { return 1, true, nil },
			removeAutostart:  func(bool, bool) error { return nil },
			removeCompletion: func(completioninstall.HomeDirFunc) ([]string, error) { return []string{dir}, nil },
			homeDir:          func() (string, error) { return dir, nil },
			targets: func() ([]uninstallRemovalTarget, error) {
				return []uninstallRemovalTarget{{label: "config", path: dir, directory: true}, {label: "log", path: filepath.Join(dir, "log")}}, nil
			},
			confirm:       func(string) (bool, error) { return true, nil },
			detectInstall: func() updatepkg.InstallMethod { return updatepkg.InstallGeneric },
			genericBinDir: func() (string, error) { return dir, nil },
			goos:          "linux",
			stdout:        os.Stdout,
			removeFile:    func(string) error { return nil },
			removeAll:     func(string) error { return nil },
		}
	}
	for _, kept := range []bool{false, true} {
		check(fmt.Sprintf("uninstall --all/kept=%t", kept), nil, func() error { return uninstallAllWithDeps(false, true, uninstallDeps(kept)) })
	}
	check("uninstall --all/error", nil, func() error {
		deps := uninstallDeps(false)
		deps.removeFile = func(string) error { return hostileErr }
		return uninstallAllWithDeps(false, true, deps)
	})

	// The updater. The runner is a stub, so nothing is downloaded or installed.
	update := func(checker fixedRelease, goos string) func() error {
		return func() error {
			return runUpdateForPlatform(context.Background(), context.Background(), "1.0.0", checker, hostileRunner{hostileErr}, strings.NewReader(""), os.Stdout, os.Stderr, func() bool { return true }, goos)
		}
	}
	check("update/check", nil, update(fixedRelease{err: hostileErr}, "linux"))
	for _, method := range []updatepkg.InstallMethod{updatepkg.InstallGeneric, updatepkg.InstallHomebrew, updatepkg.InstallGo, updatepkg.InstallDebian, updatepkg.InstallScoop} {
		check(fmt.Sprintf("update/%v", method), nil, update(fixedRelease{result: updatepkg.Result{Current: "1.0.0", Latest: "v2.0.0", Method: method}}, "linux"))
	}

	// Log records, and the daemon's own start-up failure to watch the config.
	check("log/config watch", nil, func() error {
		file := filepath.Join(t.TempDir(), "d"+hostile)
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			return err
		}
		tryStartConfigWatch(context.Background(), nil, filepath.Join(file, "config.toml"), log.Printf)
		return nil
	})
	check("log/other packages", nil, func() error {
		log.Printf("presence state temp cleanup: %v", hostileErr)
		return nil
	})
}
