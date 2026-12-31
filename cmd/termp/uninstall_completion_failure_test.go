package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
)

// completionFailureHome installs all three completions, with bash both under XDG_DATA_HOME
// and at the fixed path, plus a config folder and a log for full uninstall to remove.
func completionFailureHome(t *testing.T) (xdgBash string, others []string, targets []uninstallRemovalTarget) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	for _, shell := range []string{"bash", "zsh", "fish"} {
		paths, err := completioninstall.Install(shell, "# completion\n", os.UserHomeDir)
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, paths...)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	paths, err := completioninstall.Install("bash", "# completion\n", os.UserHomeDir)
	if err != nil {
		t.Fatal(err)
	}
	targets = []uninstallRemovalTarget{
		{label: "config", path: filepath.Join(home, ".config", "termp"), directory: true},
		{label: "log", path: filepath.Join(home, "termp.log")},
	}
	for _, path := range []string{filepath.Join(targets[0].path, "config.toml"), targets[1].path} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("termp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths[0], others, targets
}

func runCompletionFailureUninstall(targets []uninstallRemovalTarget) (string, error) {
	var out bytes.Buffer
	deps := stubbedUninstallDeps(&out, func() ([]uninstallRemovalTarget, error) { return targets, nil })
	deps.removeCompletion = completioninstall.UninstallAll
	err := uninstallAllWithDeps(false, true, deps)
	return out.String(), err
}

// completionBlockers make the file at path impossible to remove and return the undo.
var completionBlockers = []struct {
	name  string
	block func(*testing.T, string) func()
}{
	{"read-only folder", func(t *testing.T, path string) func() {
		if runtime.GOOS == "windows" {
			t.Skip("a read-only folder does not stop deletion on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root ignores folder permissions")
		}
		dir := filepath.Dir(path)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		undo := func() { _ = os.Chmod(dir, 0o755) }
		t.Cleanup(undo)
		return undo
	}},
	{"folder at the path", func(t *testing.T, path string) func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(path, "keep"), 0o755); err != nil {
			t.Fatal(err)
		}
		return func() { _ = os.RemoveAll(path) }
	}},
}

// One completion file that cannot be removed must not keep the rest of termp's data, and
// the output has to say what went and what stayed (#794).
func TestUninstallAllContinuesAfterCompletionFailure(t *testing.T) {
	for _, tt := range completionBlockers {
		t.Run(tt.name, func(t *testing.T) {
			blocked, others, targets := completionFailureHome(t)
			unblock := tt.block(t, blocked)

			out, err := runCompletionFailureUninstall(targets)
			if err == nil || !strings.Contains(err.Error(), blocked) {
				t.Errorf("error = %v, want one naming the leftover %s", err, blocked)
			}
			if _, statErr := os.Lstat(blocked); statErr != nil {
				t.Errorf("the blocked path is gone, so the test proved nothing: %v", statErr)
			}
			if strings.Contains(out, "Removed shell completion: "+blocked+"\n") || strings.Contains(out, "All termp-created data was removed") {
				t.Errorf("output claims a removal that failed:\n%s", out)
			}
			for _, path := range others {
				if !strings.Contains(out, "Removed shell completion: "+path+"\n") {
					t.Errorf("output does not report %s:\n%s", path, out)
				}
			}
			for _, target := range targets {
				if _, statErr := os.Lstat(target.path); !os.IsNotExist(statErr) {
					t.Errorf("%s was kept: %v", target.path, statErr)
				}
				if !strings.Contains(out, "Removed "+target.label+": "+target.path+"\n") {
					t.Errorf("output does not report %s:\n%s", target.path, out)
				}
			}

			unblock()
			out, err = runCompletionFailureUninstall(targets)
			if err != nil || !strings.Contains(out, "All termp-created data was removed") {
				t.Errorf("second run error = %v, want it to finish:\n%s", err, out)
			}
			if _, statErr := os.Lstat(blocked); !os.IsNotExist(statErr) {
				t.Errorf("%s left after the second run: %v", blocked, statErr)
			}
		})
	}
}

func TestUninstallAllReportsCompletionAndDataFailures(t *testing.T) {
	blocked, _, targets := completionFailureHome(t)
	completionBlockers[1].block(t, blocked)
	log := targets[1].path
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(log, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runCompletionFailureUninstall(targets)
	if err == nil || !strings.Contains(err.Error(), blocked) || !strings.Contains(err.Error(), log) {
		t.Fatalf("error = %v, want both %s and %s\n%s", err, blocked, log, out)
	}
}

func TestUninstallAllIgnoresXDGPathBelowRegularFile(t *testing.T) {
	_, others, targets := completionFailureHome(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", file)
	out, err := runCompletionFailureUninstall(targets)
	if err != nil || !strings.Contains(out, "All termp-created data was removed") {
		t.Errorf("error = %v, want a finished uninstall:\n%s", err, out)
	}
	for _, path := range append(others, targets[0].path, targets[1].path) {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Errorf("%s was kept: %v", path, statErr)
		}
	}
	if data, readErr := os.ReadFile(file); readErr != nil || string(data) != "mine" {
		t.Errorf("the user's file changed: %q, %v", data, readErr)
	}
}

func TestCompletionUninstallReportsRemovedFilesAfterFailure(t *testing.T) {
	for _, tt := range completionBlockers {
		for _, args := range [][]string{{"uninstall"}, {"uninstall", "bash"}} {
			t.Run(tt.name+"/"+strings.Join(args, " "), func(t *testing.T) {
				blocked, others, _ := completionFailureHome(t)
				tt.block(t, blocked)
				if len(args) == 2 {
					others = others[:1]
				}
				out, err := captureStdout(t, func() error { return completion(args) })
				if err == nil || !strings.Contains(err.Error(), blocked) {
					t.Errorf("error = %v, want one naming %s", err, blocked)
				}
				want := ""
				for _, path := range others {
					want += "Removed shell completion: " + path + "\n"
				}
				if out != want {
					t.Errorf("output = %q, want %q", out, want)
				}
			})
		}
	}
}

// Nothing removed and something failed: "No shell completion was installed." would be false.
func TestCompletionUninstallFailureAloneClaimsNothing(t *testing.T) {
	blocked, others, _ := completionFailureHome(t)
	completionBlockers[1].block(t, blocked)
	if err := os.Remove(others[0]); err != nil {
		t.Fatal(err)
	}
	out, err := captureStdout(t, func() error { return completion([]string{"uninstall", "bash"}) })
	if err == nil || out != "" {
		t.Fatalf("output = %q, error = %v; want only an error", out, err)
	}
}
