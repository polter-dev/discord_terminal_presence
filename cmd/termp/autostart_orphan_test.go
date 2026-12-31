package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// orphanedJob is a home without a plist whose job launchd still has loaded.
func orphanedJob(t *testing.T, stuck bool) *matrixEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("launchd definitions name Unix paths")
	}
	env := newMatrixEnv(t, "darwin", matrixState{build: matrixDarwin(nil, true, "")})
	if stuck {
		answer := env.runner.answer
		env.runner.answer = func(call string) (string, error) {
			if strings.Contains(call, " unload ") {
				return "Unload failed: 5: Input/output error\n", nil // as the real one: exit 0
			}
			if strings.Contains(call, " bootout ") {
				return "Boot-out failed: 5: Input/output error\n", matrixExit(5)
			}
			return answer(call)
		}
	}
	return env
}

// #1012: "All termp-created data was removed" was printed while launchd restarted the daemon.
func TestUninstallAllFailsWhileTheJobIsStillLoaded(t *testing.T) {
	env := orphanedJob(t, true)
	var cell matrixCell
	matrixUninstallAll(false)(t, env, &cell)
	if !strings.Contains(cell.text, "error: the launchd job dev.termp.daemon is still loaded") ||
		!strings.Contains(cell.text, "(config kept)") || strings.Contains(cell.text, "was removed") ||
		strings.Contains(cell.text, "nothing to remove") {
		t.Errorf("uninstall --all: %s", cell.text)
	}
}

// Under sudo the user's daemon cannot be stopped; without a plist too, that is the error (#1027).
func TestSudoWithoutPlistReportsTheDaemonItCannotStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd definitions name Unix paths")
	}
	newMatrixEnv(t, "darwin", matrixState{build: matrixSudo(matrixDarwin(nil, true, ""))})
	foreign := errors.New("PID file is owned by uid 501, not current uid 0")
	stopDaemonAfterAutostart = func() (int, bool, error) { return 0, false, foreign }
	for want, act := range map[string]func() error{
		"autostart was removed, but the daemon could not be stopped: ":  func() error { return uninstallAutostart(false, true) },
		"autostart was disabled, but the daemon could not be stopped: ": func() error { return disable(nil) },
	} {
		if err := act(); err == nil || err.Error() != want+foreign.Error() {
			t.Errorf("error = %v, want %q", err, want+foreign.Error())
		}
	}
}

func TestOrphanedJobMessagesHoldNoRawPath(t *testing.T) {
	for _, command := range matrixCommands() {
		t.Run(command.name, func(t *testing.T) {
			env := orphanedJob(t, false)
			env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb")
			if err := os.Mkdir(env.home, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", env.home)
			var cell matrixCell
			command.run(t, env, &cell)
			if strings.ContainsAny(cell.text, "\x1b\u202e") {
				t.Errorf("raw control characters: %q", cell.text)
			}
		})
	}
}
