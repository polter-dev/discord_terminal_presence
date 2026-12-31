package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestMain refuses every program ExecRunner would start: a real launchctl acts on the
// developer's own job, by its label (#1012).
func TestMain(m *testing.M) {
	ExecCommand = func(_ context.Context, name string, args ...string) *exec.Cmd {
		panic(fmt.Sprintf("a test reached the real service manager (#1012): %s %s", name, strings.Join(args, " ")))
	}
	os.Exit(m.Run())
}

// allowRealCommands is for the tests of ExecRunner itself, which name harmless programs,
// and for the integration test, which means the CI runner's real schtasks.
func allowRealCommands(t *testing.T) {
	t.Helper()
	guard := ExecCommand
	ExecCommand = exec.CommandContext
	t.Cleanup(func() { ExecCommand = guard })
}

func TestDefaultRunnersAreRefused(t *testing.T) {
	for name, runner := range map[string]Runner{
		"NewManager": NewManager().Runner, "no runner": Manager{}.runner(), "ExecRunner": ExecRunner{},
	} {
		for way, run := range map[string]func(){
			"Run":        func() { _, _ = runner.Run("launchctl", "guard-check") },
			"RunContext": func() { _, _ = runner.(contextRunner).RunContext(t.Context(), "launchctl", "guard-check") },
		} {
			func() {
				defer func() {
					if got := fmt.Sprint(recover()); !strings.Contains(got, "launchctl guard-check") {
						t.Errorf("%s: %s was not refused: %s", name, way, got)
					}
				}()
				run()
			}()
		}
	}
}
