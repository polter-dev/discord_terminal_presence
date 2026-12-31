package service

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// These tests run the steps of TestWindowsSchtasksIntegration against a scripted
// scheduler, on every OS, because the guard they need cannot be tried on a real task.

// stepsTB records how a set of steps ends instead of failing the calling test.
type stepsTB struct {
	testing.TB
	reports  []string
	cleanups []func()
}

func (s *stepsTB) Helper() {}

func (s *stepsTB) Cleanup(f func()) { s.cleanups = append(s.cleanups, f) }

func (s *stepsTB) Errorf(format string, args ...any) {
	s.reports = append(s.reports, fmt.Sprintf(format, args...))
}

func (s *stepsTB) Fatalf(format string, args ...any) {
	s.Errorf(format, args...)
	runtime.Goexit()
}

func (s *stepsTB) Fatal(args ...any) { s.Fatalf("%s", fmt.Sprint(args...)) }

// stepsRunner fails /End and /Delete without a task and applies /Change, as schtasks does.
type stepsRunner struct {
	windowsRollbackRunner
	xmlDenied bool
	fails     func(call int, verb string) bool
}

func (r *stepsRunner) Run(name string, args ...string) ([]byte, error) {
	verb := args[0]
	if (r.fails != nil && r.fails(len(r.calls), verb)) ||
		(r.xmlDenied && hasArg(args, "/XML") && verb == "/Query") ||
		(r.taskXML == nil && (verb == "/End" || verb == "/Delete")) {
		r.calls = append(r.calls, name+" "+strings.Join(args, " "))
		return []byte("ERROR: scripted failure.\n"), simulatedExitError{code: 1}
	}
	if verb == "/Change" {
		from, to := "<Enabled>true<", "<Enabled>false<"
		if hasArg(args, "/ENABLE") {
			from, to = to, from
		}
		r.taskXML = bytes.ReplaceAll(r.taskXML, utf16LE(from), utf16LE(to))
	}
	out, err := r.windowsRollbackRunner.Run(name, args...)
	if r.lastResult != "" {
		r.running = false // a task with a result to report has already ended
	}
	return out, err
}

var windowsIntegrationSteps = []struct {
	name       string
	lastResult string
	run        func(testing.TB, Manager)
}{
	{"lifecycle", "", func(t testing.TB, m Manager) { testWindowsSchtasksLifecycle(t, m, m.Executable) }},
	{"task with a second action", "", testWindowsTaskWithSecondAction},
	// The extra column makes the row continue after the result, as a real one does.
	{"task that ended with a failure code", `-2147024894","DOMAIN\user`, testWindowsTaskFailureResult},
}

// runWindowsIntegrationSteps returns what the steps reported, how many cleanups they
// registered, and how many commands they had run before those cleanups.
func runWindowsIntegrationSteps(t *testing.T, runner *stepsRunner, exe string, steps func(testing.TB, Manager)) (reports []string, cleanups, calls int) {
	t.Helper()
	tb := &stepsTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		steps(tb, Manager{GOOS: "windows", Runner: runner, Executable: exe})
	}()
	<-done
	calls = len(runner.calls)
	for _, cleanup := range slices.Backward(tb.cleanups) {
		cleanup()
	}
	return tb.reports, len(tb.cleanups), calls
}

func windowsStepsExecutable(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"termp.exe", windowsLauncherName} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "termp.exe")
}

// TestWindowsSchedulerStepsLeaveAnExistingTaskAlone covers #960: the lifecycle steps
// registered a cleanup that ends the task before the check that refuses a real one.
func TestWindowsSchedulerStepsLeaveAnExistingTaskAlone(t *testing.T) {
	exe := windowsStepsExecutable(t)
	ownAction := `<Exec><Command>` + exe + `</Command></Exec>`
	realInstall := taskWithActions(`<Exec><Command>C:\Users\someone\termp\termpw.exe</Command></Exec>`)
	for _, existing := range []struct {
		name, task         string
		running, xmlDenied bool
	}{
		{"real install, running", realInstall, true, false},
		{"real install, not running", realInstall, false, false},
		{"another program", taskWithActions(otherExec), true, false},
		{"second action", taskWithActions(ownAction + otherExec), true, false},
		{"XML query denied", realInstall, true, true},
	} {
		for _, steps := range windowsIntegrationSteps {
			for _, cleanPassFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/clean pass first %t", existing.name, steps.name, cleanPassFirst), func(t *testing.T) {
					runner := &stepsRunner{}
					if cleanPassFirst {
						runner.lastResult = steps.lastResult
						if reports, _, _ := runWindowsIntegrationSteps(t, runner, exe, steps.run); len(reports) != 0 {
							t.Fatalf("clean pass reported %q", reports)
						}
						runner.lastResult, runner.calls = "", nil
					}
					runner.taskXML, runner.running, runner.xmlDenied = []byte(existing.task), existing.running, existing.xmlDenied
					// The integration test goes on to the next subtest after a failed one.
					for pass := range 3 {
						reports, cleanups, _ := runWindowsIntegrationSteps(t, runner, exe, steps.run)
						if len(reports) != 1 || !strings.Contains(reports[0], "--force") {
							t.Errorf("pass %d reported %q, want one refusal", pass, reports)
						}
						if cleanups != 0 {
							t.Errorf("pass %d registered %d cleanups before the refusal", pass, cleanups)
						}
					}
					for _, call := range runner.calls {
						if !strings.HasPrefix(call, "schtasks /Query ") {
							t.Errorf("ran %q on a task that is not the test's own", call)
						}
					}
					if string(runner.taskXML) != existing.task || runner.running != existing.running {
						t.Errorf("task = %q, running %t, want it unchanged", runner.taskXML, runner.running)
					}
				})
			}
		}
	}
}

// TestWindowsSchedulerStepsLeaveNothingUnreported fails one command of the steps at a
// time, then every /End or /Delete: the task is gone afterwards, or the cleanup says so.
func TestWindowsSchedulerStepsLeaveNothingUnreported(t *testing.T) {
	exe := windowsStepsExecutable(t)
	for _, steps := range windowsIntegrationSteps {
		run := func(fails func(int, string) bool) (*stepsRunner, []string, int) {
			runner := &stepsRunner{fails: fails}
			runner.lastResult = steps.lastResult
			reports, _, calls := runWindowsIntegrationSteps(t, runner, exe, steps.run)
			return runner, reports, calls
		}
		runner, reports, calls := run(nil)
		if len(reports) != 0 || runner.taskXML != nil {
			t.Fatalf("%s: clean run reported %q, task left = %t", steps.name, reports, runner.taskXML != nil)
		}
		for failing := range calls {
			runner, reports, _ := run(func(call int, _ string) bool { return call == failing })
			if runner.taskXML != nil || runner.running {
				t.Errorf("%s: a failed %q left the task behind; reported %q", steps.name, runner.calls[failing], reports)
			}
		}
		for _, failing := range []string{"/End", "/Delete"} {
			runner, reports, _ := run(func(_ int, verb string) bool { return verb == failing })
			if runner.taskXML == nil {
				t.Fatalf("%s: task gone although every %s failed", steps.name, failing)
			}
			if !strings.Contains(strings.Join(reports, "\n"), "cleanup may have left the task "+TaskName+" behind") {
				t.Errorf("%s: every %s failed and the cleanup did not report the task: %q", steps.name, failing, reports)
			}
		}
	}
}
