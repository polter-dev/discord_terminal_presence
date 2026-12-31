package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// enableOrDisable runs the real command and reports what it printed, which service-manager
// calls changed something, and how often it went on to stop the daemon.
func enableOrDisable(t *testing.T, command string, env *matrixEnv) (text, changes string, stops int, err error) {
	t.Helper()
	stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 4242, true, nil }
	act := map[string]func([]string) error{"enable": enable, "disable": disable}[command]
	out, err := captureStdout(t, func() error { return act(nil) })
	return matrixOutcome(out, err), env.runner.summary(false), stops, err
}

// A file in the place of the definition's folder, or of one above it, leaves no definition,
// so enable and disable answer as for a missing one (#913).
func TestEnableAndDisableBelowARegularFileActAsForAMissingDefinition(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	const (
		stopped       = "stopped daemon (pid 4242) / "
		nothing       = "autostart not installed (nothing to disable); run: termp autostart install"
		notInstalled  = "autostart not installed; run: termp autostart install"
		noLoginDomain = "Could not find domain for user gui: 501\n"
	)
	type want struct {
		text    string // how the output starts
		changes string
		stops   int
	}
	runningUnit := func(t *testing.T, env *matrixEnv) {
		matrixLinux(nil, "", true)(t, env)
		answer := env.runner.answer
		env.runner.answer = func(call string) (string, error) {
			if strings.Contains(call, " is-active ") {
				return "active\n", nil
			}
			return answer(call)
		}
	}
	for _, test := range []struct {
		goos, state     string
		build           func(*testing.T, *matrixEnv)
		disable, enable want
	}{
		{"linux", "not running", matrixLinux(nil, "", true), want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"linux", "still running", runningUnit, want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"linux", "systemd cannot be reached", matrixLinux(nil, "", false), want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"darwin", "job not loaded", matrixDarwin(nil, false, ""), want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"darwin", "job loaded", matrixDarwin(nil, true, ""),
			want{stopped + "disabled: unloaded the launchd job, whose plist was already gone", "bootout", 1},
			want{"autostart not enabled: the launchd plist is gone, but launchd still has its job loaded", "nothing", 0}},
		{"darwin", "no login domain", matrixDarwin(nil, false, noLoginDomain), want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"darwin", "with sudo", matrixSudo(matrixDarwin(nil, false, "")), want{stopped + nothing, "nothing", 1}, want{notInstalled, "nothing", 0}},
		{"darwin", "launchctl print fails", matrixDarwin(nil, true, "Operation not permitted\n"),
			want{"error: the launchd job dev.termp.daemon may still be loaded (launchd did not say)", "bootout", 0}, want{notInstalled, "nothing", 0}},
	} {
		// "" is the missing definition; "XDG_CONFIG_HOME" names a file by the variable.
		blocks := map[string][]string{
			"linux":  {"", ".config", ".config/systemd", ".config/systemd/user", "XDG_CONFIG_HOME"},
			"darwin": {"", "Library", "Library/LaunchAgents"},
		}[test.goos]
		for command, want := range map[string]want{"disable": test.disable, "enable": test.enable} {
			missing := ""
			for _, block := range blocks {
				t.Run(test.goos+"/"+test.state+"/"+command+"/file at "+block, func(t *testing.T) {
					env := newMatrixEnv(t, test.goos, matrixState{build: test.build})
					file := filepath.Join(env.home, block)
					if block != "" {
						matrixFile(t, file, []byte("mine"))
					}
					if block == "XDG_CONFIG_HOME" {
						t.Setenv(block, file)
					}
					text, changes, stops, _ := enableOrDisable(t, command, env)
					if block == "" {
						missing = text
					}
					if !strings.HasPrefix(text, want.text) || text != missing {
						t.Errorf("printed %q\nwant %q..., as for a missing definition: %q", text, want.text, missing)
					}
					if changes != want.changes || stops != want.stops {
						t.Errorf("changing calls: %s, daemon stops: %d; want %s, %d", changes, stops, want.changes, want.stops)
					}
					if data, err := os.ReadFile(file); block != "" && (err != nil || string(data) != "mine") {
						t.Errorf("the user's file changed: %q, %v", data, err)
					}
				})
			}
		}
	}
}

// Only "not a folder" counts as missing: where termp cannot look, it still fails (#913).
func TestEnableAndDisableStillFailWhereTheDefinitionCannotBeLookedAt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	builds := map[string]func(*testing.T, *matrixEnv){"linux": matrixLinux(nil, "", true), "darwin": matrixDarwin(nil, true, "")}
	for goos, folder := range map[string]string{"linux": ".config/systemd/user", "darwin": "Library/LaunchAgents"} {
		for _, command := range []string{"disable", "enable"} {
			for name, cause := range map[string]error{"link loop": syscall.ELOOP, "unreadable folder": os.ErrPermission} {
				t.Run(goos+"/"+command+"/"+name, func(t *testing.T) {
					env := newMatrixEnv(t, goos, matrixState{build: builds[goos]})
					path := filepath.Join(env.home, folder)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if name == "link loop" {
						if err := os.Symlink(path, path); err != nil {
							t.Fatal(err)
						}
					} else {
						if os.Geteuid() == 0 {
							t.Skip("root ignores folder permissions")
						}
						if err := os.Mkdir(path, 0); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
					}
					text, changes, stops, err := enableOrDisable(t, command, env)
					if !errors.Is(err, cause) || changes != "nothing" || stops != 0 {
						t.Errorf("printed %q, changing calls: %s, daemon stops: %d; want only the error %v", text, changes, stops, cause)
					}
				})
			}
		}
	}
}
