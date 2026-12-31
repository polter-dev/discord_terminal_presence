package main

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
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

type advice struct {
	command string
	run     func() error
}

// adviceIn returns the autostart commands that text tells the user to run.
func adviceIn(text string) (found []advice) {
	commands := map[string]func([]string) error{"install": install, "uninstall": uninstall, "enable": enable, "disable": disable}
	for _, match := range regexp.MustCompile(`termp autostart (\w+)`).FindAllStringSubmatch(text, -1) {
		args := []string(nil)
		if match[1] == "install" {
			args = []string{"--force"} // the test binary is in a temporary folder
		}
		found = append(found, advice{match[0], func() error { return commands[match[1]](args) }})
	}
	return found
}

// A file in the place of the definition's folder, or of one above it, leaves no definition,
// so enable and disable act as for a missing one (#913). An install cannot work there, so
// the text names the file instead of advising one.
func TestEnableAndDisableBelowARegularFileActAsForAMissingDefinition(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	const (
		stopped       = "stopped daemon (pid 4242) / "
		blocked       = "FILE is not a folder; move or remove it to set autostart up"
		noLoginDomain = "Could not find domain for user gui: 501\n"
	)
	type want struct {
		missing string // the output for a missing definition
		blocked string // the output for a blocked path; FILE is what blocks it
		changes string
		stops   int
	}
	nothing := want{stopped + "autostart not installed (nothing to disable); run: termp autostart install",
		stopped + "autostart not installed (nothing to disable): " + blocked, "nothing", 1}
	notInstalled := want{"autostart not installed; run: termp autostart install", "autostart not installed: " + blocked, "nothing", 0}
	const (
		orphan = "autostart not enabled: the launchd plist is gone, but launchd still has its job loaded and restarts the daemon; run `termp autostart uninstall` to remove the job"
		silent = "error: the launchd job dev.termp.daemon may still be loaded (launchd did not say) although its plist is gone, so the daemon may start again; run `launchctl bootout gui/501/dev.termp.daemon`, then run this command again"
	)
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
		{"linux", "not running", matrixLinux(nil, "", true), nothing, notInstalled},
		{"linux", "still running", runningUnit, nothing, notInstalled},
		{"linux", "systemd cannot be reached", matrixLinux(nil, "", false), nothing, notInstalled},
		{"darwin", "job not loaded", matrixDarwin(nil, false, ""), nothing, notInstalled},
		{"darwin", "job loaded", matrixDarwin(nil, true, ""),
			want{stopped + "disabled: unloaded the launchd job, whose plist was already gone (set autostart up again with: termp autostart install)",
				stopped + "disabled: unloaded the launchd job, whose plist was already gone; " + blocked, "bootout", 1},
			want{orphan + ", or `termp autostart install` to set autostart up again", orphan + "; " + blocked, "nothing", 0}},
		{"darwin", "no login domain", matrixDarwin(nil, false, noLoginDomain), nothing, notInstalled},
		{"darwin", "with sudo", matrixSudo(matrixDarwin(nil, false, "")), nothing, notInstalled},
		{"darwin", "launchctl print fails", matrixDarwin(nil, true, "Operation not permitted\n"),
			want{silent, silent, "bootout", 0}, notInstalled},
	} {
		// "" is the missing definition; "XDG_CONFIG_HOME" names a file by the variable.
		blocks := map[string][]string{
			"linux":  {"", ".config", ".config/systemd", ".config/systemd/user", "XDG_CONFIG_HOME"},
			"darwin": {"", "Library", "Library/LaunchAgents"},
		}[test.goos]
		for command, want := range map[string]want{"disable": test.disable, "enable": test.enable} {
			for _, block := range blocks {
				t.Run(test.goos+"/"+test.state+"/"+command+"/file at "+block, func(t *testing.T) {
					env := newMatrixEnv(t, test.goos, matrixState{build: test.build})
					env.home = filepath.Join(env.home, "a\x1b[31m\u202eb") // must not be printed raw
					t.Setenv("HOME", env.home)
					file := filepath.Join(env.home, block)
					if block != "" {
						matrixFile(t, file, []byte("mine"))
					}
					if block == "XDG_CONFIG_HOME" {
						t.Setenv(block, file)
					}
					text, changes, stops, _ := enableOrDisable(t, command, env)
					wantText := want.missing
					if block != "" {
						wantText = strings.ReplaceAll(want.blocked, "FILE", terminaltext.SanitizeSingleLine(file))
					}
					if text != wantText {
						t.Errorf("printed %q\nwant    %q", text, wantText)
					}
					if changes != want.changes || stops != want.stops {
						t.Errorf("changing calls: %s, daemon stops: %d; want %s, %d", changes, stops, want.changes, want.stops)
					}
					if data, err := os.ReadFile(file); block != "" && (err != nil || string(data) != "mine") {
						t.Errorf("the user's file changed: %q, %v", data, err)
					}
					for _, advised := range adviceIn(text) {
						if block == "" {
							break
						}
						if out, err := captureStdout(t, advised.run); err != nil {
							t.Errorf("advised `%s`, which fails: %s", advised.command, matrixOutcome(out, err))
						}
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
			for _, name := range []string{"link loop", "unreadable folder"} {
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
					if err == nil || strings.Contains(text, "not installed") || changes != "nothing" || stops != 0 {
						t.Errorf("printed %q, changing calls: %s, daemon stops: %d; want only an error", text, changes, stops)
					}
				})
			}
		}
	}
}
