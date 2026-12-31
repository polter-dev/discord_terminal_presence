//go:build windows && integration

package service

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsSchtasksIntegration(t *testing.T) {
	manager := NewManager()
	if manager.GOOS != "windows" {
		t.Fatalf("NewManager().GOOS = %q, want windows", manager.GOOS)
	}

	exe := buildWindowsIntegrationHelper(t)
	manager.Executable = exe
	aliases := []struct {
		name string
		path string
	}{
		{name: "junction", path: junctionExecutable(t, exe)},
	}
	if short := shortWindowsPath(t, exe); short != "" &&
		!strings.EqualFold(normalizeWindowsPath(short), normalizeWindowsPath(exe)) {
		aliases = append(aliases, struct {
			name string
			path string
		}{name: "8.3 short path", path: short})
	} else {
		t.Log("8.3 short-name alias unavailable; verify on hardware with 8.3 names enabled")
	}
	if substituted := substitutedWindowsExecutable(t, exe); substituted != "" {
		aliases = append(aliases, struct {
			name string
			path string
		}{name: "substituted drive", path: substituted})
	}
	for _, alias := range aliases {
		t.Run(alias.name, func(t *testing.T) {
			testWindowsSchtasksLifecycle(t, manager, alias.path)
		})
	}
	t.Run("task with a second action", func(t *testing.T) {
		testWindowsTaskWithSecondAction(t, manager)
	})
	t.Run("task that ended with a failure code", func(t *testing.T) {
		testWindowsTaskFailureResult(t, manager)
	})
}

// testWindowsTaskFailureResult reads the result of a task that ended with 0x80070002
// back from the real Task Scheduler, which prints it as a negative number (#885).
func testWindowsTaskFailureResult(t *testing.T, manager Manager) {
	// Refuses a real install's task, so nothing below can replace or remove one.
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
	t.Cleanup(func() { _, _ = manager.Uninstall(true) })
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
func testWindowsTaskWithSecondAction(t *testing.T, manager Manager) {
	// Refuses a real install's task, so nothing below can replace or remove one.
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
	t.Cleanup(func() { _, _ = manager.Uninstall(true) })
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

func testWindowsSchtasksLifecycle(t *testing.T, manager Manager, installExe string) {
	t.Helper()
	t.Cleanup(func() {
		// The task normally exits promptly, but explicitly end it so Windows
		// releases the helper binary before TempDir cleanup removes it.
		_, _ = manager.Runner.Run("schtasks", "/End", "/TN", TaskName)
		if _, err := manager.Uninstall(false); err != nil {
			t.Errorf("cleanup Uninstall() error = %v", err)
		}
	})

	// Remove a task left behind by an interrupted earlier run before asserting
	// the complete lifecycle from a known state.
	state, err := manager.Uninstall(false)
	if err != nil {
		t.Fatalf("initial Uninstall() error = %v", err)
	}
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

func buildWindowsIntegrationHelper(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Program Files termp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create helper directory: %v", err)
	}
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(source, []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(30 * time.Second) }\n"), 0o600); err != nil {
		t.Fatalf("write helper source: %v", err)
	}
	exe := filepath.Join(dir, "termp-integration-helper.exe")
	// These fixtures cover path identity through junction, short-name, and
	// substituted-drive aliases. Supply the normal sibling launcher so they do
	// not incidentally exercise the separately tested missing-launcher fallback.
	for _, outputPath := range []string{exe, filepath.Join(dir, windowsLauncherName)} {
		if output, err := exec.Command("go", "build", "-o", outputPath, source).CombinedOutput(); err != nil {
			t.Fatalf("build helper executable %s: %v\n%s", outputPath, err, output)
		}
	}
	return exe
}

func junctionExecutable(t *testing.T, exe string) string {
	t.Helper()
	junction := filepath.Join(t.TempDir(), "helper-junction")
	if output, err := exec.Command("cmd", "/c", "mklink", "/j", junction, filepath.Dir(exe)).CombinedOutput(); err != nil {
		t.Fatalf("create executable junction: %v\n%s", err, output)
	}
	return filepath.Join(junction, filepath.Base(exe))
}

func shortWindowsPath(t *testing.T, exe string) string {
	t.Helper()
	pointer, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		t.Logf("encode path for 8.3 resolution: %v", err)
		return ""
	}
	buffer := make([]uint16, 260)
	for {
		length, err := windows.GetShortPathName(pointer, &buffer[0], uint32(len(buffer)))
		if err != nil {
			t.Logf("resolve 8.3 short path: %v", err)
			return ""
		}
		if length < uint32(len(buffer)) {
			return windows.UTF16ToString(buffer[:length])
		}
		buffer = make([]uint16, length+1)
	}
}

func substitutedWindowsExecutable(t *testing.T, exe string) string {
	t.Helper()
	const drive = `T:`
	if _, err := os.Stat(drive + `\`); err == nil {
		t.Logf("substituted-drive alias skipped because %s is already in use", drive)
		return ""
	}
	if output, err := exec.Command("subst", drive, filepath.Dir(exe)).CombinedOutput(); err != nil {
		t.Logf("create substituted drive: %v: %s", err, output)
		return ""
	}
	t.Cleanup(func() {
		if output, err := exec.Command("subst", drive, "/D").CombinedOutput(); err != nil {
			t.Errorf("remove substituted drive: %v: %s", err, output)
		}
	})
	return drive + `\` + filepath.Base(exe)
}

func assertWindowsIntegrationState(
	t *testing.T,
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
