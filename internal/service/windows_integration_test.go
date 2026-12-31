//go:build windows && integration

package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsSchtasksIntegration(t *testing.T) {
	allowRealCommands(t)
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
