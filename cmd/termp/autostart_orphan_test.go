package main

import (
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
