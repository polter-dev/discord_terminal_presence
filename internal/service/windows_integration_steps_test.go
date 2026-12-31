package service

import (
	"bytes"
	"context"
	"os/user"
	"strings"
	"testing"
	"time"
)

// testWindowsTaskFailureResult reads the result of a task that ended with 0x80070002
// back from the real Task Scheduler, which prints it as a negative number (#885).
func testWindowsTaskFailureResult(t testing.TB, manager Manager) {
	// Refuses a real install's task, so nothing below can replace or remove one.
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
	t.Cleanup(func() {
		if _, err := manager.Uninstall(true); err != nil {
			t.Errorf("cleanup may have left the task %s behind: %v", TaskName, err)
		}
	})
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	task, err := BuildWindowsTaskXML(`C:\Windows\System32\cmd.exe`, "/c exit -2147024894", account.Username)
	if err != nil {
		t.Fatal(err)
	}
	service := windowsService{runner: manager.Runner, executable: manager.Executable}
	if err := service.createTask(task); err != nil {
		t.Fatal(err)
	}
	if err := service.runTask(); err != nil {
		t.Fatal(err)
	}
	var out []byte
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		out, err = manager.Runner.Run("schtasks", "/Query", "/TN", TaskName, "/FO", "CSV", "/V", "/NH")
		if err == nil && bytes.Contains(out, []byte(`,"-2147024894",`)) {
			if running, known := windowsTaskCSVRunningState(out); running || !known {
				t.Fatalf("running, known = %t, %t, want false, true for %s", running, known, out)
			}
			return
		}
	}
	t.Fatalf("no -2147024894 result within a minute: %v: %s", err, out)
}

// testWindowsTaskWithSecondAction reads a task with an action before termp's back
// from the real Task Scheduler (#884). The task only starts at logon, so nothing runs.
func testWindowsTaskWithSecondAction(t testing.TB, manager Manager) {
	// Refuses a real install's task, so nothing below can replace or remove one.
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
	t.Cleanup(func() {
		if _, err := manager.Uninstall(true); err != nil {
			t.Errorf("cleanup may have left the task %s behind: %v", TaskName, err)
		}
	})
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	task, err := BuildWindowsTaskXML(manager.Executable, windowsFallbackArguments, account.Username)
	if err != nil {
		t.Fatal(err)
	}
	service := windowsService{runner: manager.Runner, executable: manager.Executable}
	if err := service.createTask(task); err != nil {
		t.Fatal(err)
	}
	assertWindowsIntegrationState(t, "one action", manager.Status(), true, "true", "true")

	second := utf16LE(`<Exec><Command>C:\Windows\System32\whoami.exe</Command></Exec><Exec>`)
	if err := service.createTask(bytes.Replace(task, utf16LE("<Exec>"), second, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Uninstall(false); err == nil || !strings.Contains(err.Error(), unknownMessage) {
		t.Fatalf("unforced Uninstall() error = %v, want a refusal", err)
	}
	if exists, err := service.taskExists(context.Background()); err != nil || !exists {
		t.Fatalf("task exists = %t, %v after a refused Uninstall(), want it kept", exists, err)
	}
	state, err := manager.Uninstall(true)
	if err != nil {
		t.Fatalf("Uninstall(force) error = %v", err)
	}
	assertWindowsIntegrationState(t, "forced uninstall", state, false, "false", "false")
}

func testWindowsSchtasksLifecycle(t testing.TB, manager Manager, installExe string) {
	t.Helper()
	// Remove a task left behind by an interrupted earlier run before asserting
	// the complete lifecycle from a known state. This refuses a real install's
	// task, so nothing that changes the scheduler, cleanup included, may precede it.
	state, err := manager.Uninstall(false)
	if err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
	t.Cleanup(func() {
		// The task normally exits promptly, but explicitly end it so Windows
		// releases the helper binary before TempDir cleanup removes it. This fails
		// when the task is already gone; for one that is not, Uninstall ends it
		// again and reports the failure.
		_, _ = manager.Runner.Run("schtasks", "/End", "/TN", TaskName)
		if _, err := manager.Uninstall(false); err != nil {
			t.Errorf("cleanup may have left the task %s behind: %v", TaskName, err)
		}
	})
	assertWindowsIntegrationState(t, "initial uninstall", state, false, "false", "false")

	state, err = manager.Install(installExe, false)
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	assertWindowsIntegrationState(t, "install", state, true, "true", "unknown", "true")

	// Query separately so the test directly covers the /XML status path. The
	// task may not launch a process on a headless CI runner, so Loaded may stay
	// unknown and is not used as proof that installation succeeded.
	state = manager.Status()
	assertWindowsIntegrationState(t, "status", state, true, "true", "unknown", "true")

	// The helper sleeps long enough for this second run request to exercise the
	// already-running result on interactive hardware. Headless CI may not launch
	// the task, but still covers the remainder of the scheduler lifecycle.
	state, err = manager.Enable()
	if err != nil {
		t.Fatalf("Enable() while running error = %v", err)
	}
	assertWindowsIntegrationState(t, "enable while running", state, true, "true", "unknown", "true")

	state, err = manager.Disable()
	if err != nil {
		t.Fatalf("Disable() error = %v", err)
	}
	assertWindowsIntegrationState(t, "disable", state, true, "false", "unknown", "false")

	state, err = manager.Enable()
	if err != nil {
		t.Fatalf("Enable() error = %v", err)
	}
	assertWindowsIntegrationState(t, "enable", state, true, "true", "unknown", "true")

	state, err = manager.Uninstall(false)
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	assertWindowsIntegrationState(t, "uninstall", state, false, "false", "false")
}

func assertWindowsIntegrationState(
	t testing.TB,
	step string,
	state State,
	installed bool,
	enabled string,
	allowedLoaded ...string,
) {
	t.Helper()

	if !state.Supported {
		t.Fatalf("%s: Supported = false", step)
	}
	if state.Path != TaskName {
		t.Fatalf("%s: Path = %q, want %q", step, state.Path, TaskName)
	}
	if state.Message != "" {
		t.Fatalf("%s: Message = %q, want empty", step, state.Message)
	}
	if state.Installed != installed {
		t.Fatalf("%s: Installed = %t, want %t", step, state.Installed, installed)
	}
	if state.Enabled != enabled {
		t.Fatalf("%s: Enabled = %q, want %q", step, state.Enabled, enabled)
	}
	for _, allowed := range allowedLoaded {
		if state.Loaded == allowed {
			return
		}
	}
	t.Fatalf("%s: Loaded = %q, want one of %v", step, state.Loaded, allowedLoaded)
}
