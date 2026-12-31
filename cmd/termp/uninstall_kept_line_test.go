package main

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// dataPathKinds put something at path; kept is true when full uninstall leaves it there because
// it is not a termp folder. mine is an empty folder of the user's.
var dataPathKinds = []struct {
	name  string
	kept  bool
	plant func(t *testing.T, path, mine string) error
}{
	{"nothing", false, func(*testing.T, string, string) error { return nil }},
	{"termp folder", false, func(_ *testing.T, path, _ string) error {
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(path, "config.toml"), []byte("termp"), 0o600)
	}},
	{"dangling link", true, func(_ *testing.T, path, mine string) error {
		return os.Symlink(filepath.Join(mine, "gone"), path)
	}},
	{"dangling junction", true, func(t *testing.T, path, mine string) error {
		if runtime.GOOS != "windows" {
			t.Skip("junctions exist only on Windows")
		}
		_, _, err := runChild(childTimeout, "", nil, "cmd", "/c", "mklink", "/J", path, filepath.Join(mine, "gone"))
		return err
	}},
	{"link to a file", true, func(_ *testing.T, path, mine string) error {
		file := filepath.Join(mine, "file")
		if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
			return err
		}
		return os.Symlink(file, path)
	}},
	{"link to a folder", false, func(_ *testing.T, path, mine string) error {
		if err := os.WriteFile(filepath.Join(mine, "config.toml"), []byte("termp"), 0o600); err != nil {
			return err
		}
		return os.Symlink(mine, path)
	}},
	{"regular file", true, func(_ *testing.T, path, _ string) error {
		return os.WriteFile(path, []byte("mine"), 0o600)
	}},
	{"pipe", true, func(t *testing.T, path, _ string) error {
		if runtime.GOOS == "windows" {
			t.Skip("Windows has no pipes in a folder")
		}
		return exec.Command("mkfifo", path).Run()
	}},
	{"socket", true, func(t *testing.T, path, _ string) error {
		if runtime.GOOS == "windows" {
			t.Skip("not a Windows data path case")
		}
		t.Chdir(filepath.Dir(path)) // a socket address has room for a short path only
		listener, err := net.Listen("unix", filepath.Base(path))
		if err == nil {
			t.Cleanup(func() { _ = listener.Close() })
		}
		return err
	}},
}

// The plan and the result say what happens to each data folder: a path that is not a termp
// folder stays, so neither may call it removed (#912).
func TestUninstallAllReportsPathsThatAreNotTermpFolders(t *testing.T) {
	notAFolderHome(t)
	targets, err := defaultUninstallTargets()
	if err != nil {
		t.Fatal(err)
	}
	for i, target := range targets {
		if !target.directory {
			continue
		}
		for _, kind := range dataPathKinds {
			t.Run(target.label+"/"+kind.name, func(t *testing.T) {
				root := notAFolderHome(t)
				targets, err := defaultUninstallTargets()
				if err != nil {
					t.Fatal(err)
				}
				target := targets[i]
				writeUninstallTargets(t, target.path)
				mine := filepath.Join(root, "mine")
				for _, dir := range []string{mine, filepath.Dir(target.path)} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := kind.plant(t, target.path, mine); err != nil {
					t.Fatal(err)
				}
				before, _ := os.Lstat(target.path)

				out, err := runDefaultUninstall(t)
				if err != nil {
					t.Fatalf("uninstall --all error = %v:\n%s", err, out)
				}

				after, statErr := os.Lstat(target.path)
				named := target.label + ": " + target.path
				planned, removed := "  "+named+"\n", "Removed "+named+"\n"
				willKeep, kept := "Will keep "+named+" (it is not a termp folder)\n", "Kept "+named+" (it is not a termp folder)\n"
				// Nothing is kept, so not the log, its lock, the rotated logs or the PID file either (#949).
				want, reject := []string{planned, removed}, []string{"Will keep ", "Kept "}
				if kind.kept {
					want, reject = []string{willKeep, kept}, []string{planned, removed}
					if statErr != nil || after.Mode() != before.Mode() {
						t.Errorf("the path was changed: %v, %v", after, statErr)
					}
				} else if !os.IsNotExist(statErr) {
					t.Errorf("the path is still there: %v", statErr)
				}
				for _, line := range want {
					if !strings.Contains(out, line) {
						t.Errorf("output lacks %q:\n%s", line, out)
					}
				}
				for _, line := range reject {
					if strings.Contains(out, line) {
						t.Errorf("output has %q:\n%s", line, out)
					}
				}
			})
		}
	}
}

func TestUninstallAllSanitizesAKeptPath(t *testing.T) {
	name := "a\x1b[31mb\rc\nd\u202ee"
	if runtime.GOOS == "windows" {
		name = "a\u202ee" // the others cannot be in a Windows file name
	}
	path := filepath.Join(t.TempDir(), name, "termp")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	targets := func() ([]uninstallRemovalTarget, error) {
		return []uninstallRemovalTarget{{label: "config", path: path, directory: true}}, nil
	}
	if err := uninstallAllWithDeps(false, true, stubbedUninstallDeps(&out, targets)); err != nil {
		t.Fatal(err)
	}
	line := "config: " + terminaltext.SanitizeSingleLine(path) + " (it is not a termp folder)\n"
	if !strings.Contains(out.String(), "\nWill keep "+line) || !strings.Contains(out.String(), "\nKept "+line) || strings.ContainsAny(out.String(), "\x1b\r\u202e") {
		t.Errorf("output = %q, want the sanitized path in the plan and the result", out.String())
	}
}
