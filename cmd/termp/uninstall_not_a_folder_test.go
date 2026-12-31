package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

// notAFolderHome points every location at a temporary home and returns that home's parent.
func notAFolderHome(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(root, "roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local"))
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(name, "")
	}
	return root
}

type silentRunner struct{}

func (silentRunner) Run(string, ...string) ([]byte, error) { return nil, nil }

// runDefaultUninstall runs full uninstall with the production targets, daemon stop, autostart
// removal and completion removal. The autostart commands go nowhere.
func runDefaultUninstall(t *testing.T) (string, error) {
	t.Helper()
	goos := runtime.GOOS
	if goos == "windows" {
		goos = "linux" // the Windows one needs real schtasks output
	}
	oldManager := newAutostartManager
	newAutostartManager = func() autostartManager { return service.Manager{GOOS: goos, Runner: silentRunner{}} }
	defer func() { newAutostartManager = oldManager }()
	var out bytes.Buffer
	deps := stubbedUninstallDeps(&out, defaultUninstallTargets)
	deps.stopDaemon = stopRunningDaemon
	deps.removeAutostart = uninstallAutostart
	deps.removeCompletion = completioninstall.UninstallAll
	err := uninstallAllWithDeps(false, true, deps)
	return out.String(), err
}

// writeUninstallTargets puts a termp file at every production target outside skip.
func writeUninstallTargets(t *testing.T, skip string) {
	t.Helper()
	targets, err := defaultUninstallTargets()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		path := target.path
		if strings.HasPrefix(path, skip) {
			continue
		}
		if target.directory {
			path = filepath.Join(path, "config.toml")
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("termp"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// listFiles describes everything below root that is not a folder: mode, link target, content.
func listFiles(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link, _ := os.Readlink(path)
		data, err := os.ReadFile(path)
		fmt.Fprintf(&b, "%s %s -> %q %q\n", info.Mode(), path, link, data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A path that is not a folder cannot hold termp's files, so full uninstall finishes and
// leaves what is there alone (#886).
func TestUninstallAllTreatsNotAFolderAsClean(t *testing.T) {
	blocks := map[string]func(*testing.T, string) string{
		"regular file": func(_ *testing.T, file string) string { return file },
		"link to a file": func(t *testing.T, file string) string {
			link := file + "-link"
			if err := os.Symlink(file, link); err != nil {
				t.Skipf("cannot create a link: %v", err)
			}
			return link
		},
		"termp is a file": func(_ *testing.T, file string) string { return filepath.Dir(file) },
	}
	for _, variable := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		for name, block := range blocks {
			if variable == "XDG_RUNTIME_DIR" && name == "termp is a file" {
				continue // the PID file is directly in this folder
			}
			t.Run(variable+"/"+name, func(t *testing.T) {
				root := notAFolderHome(t)
				mine := filepath.Join(root, "mine")
				file := filepath.Join(mine, "termp")
				if err := os.Mkdir(mine, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(variable, block(t, file))
				before := listFiles(t, root)
				writeUninstallTargets(t, mine)

				for _, run := range []string{"first", "second"} {
					out, err := runDefaultUninstall(t)
					if err != nil || !strings.Contains(out, "All termp-created data was removed") {
						t.Errorf("%s run error = %v, want a finished uninstall:\n%s", run, err, out)
					}
					if after := listFiles(t, root); after != before {
						t.Errorf("files after the %s run:\n%s\nwant only the user's own:\n%s", run, after, before)
					}
				}
			})
		}
	}
}

// A non-directory at the target itself survives uninstall and must be reported as kept (#912).
func TestUninstallAllReportsKeptNonDirectory(t *testing.T) {
	for _, kind := range []string{"regular file", "link to a file", "dangling link"} {
		t.Run(kind, func(t *testing.T) {
			root := notAFolderHome(t)
			path := filepath.Join(root, "termp")
			file := path
			if kind != "regular file" {
				file = filepath.Join(root, "mine")
			}
			if kind != "dangling link" {
				if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if path != file {
				if err := os.Symlink(file, path); err != nil {
					t.Skipf("cannot create a link: %v", err)
				}
			}
			checkUninstallKeptNonDirectory(t, path)
		})
	}
}

func checkUninstallKeptNonDirectory(t *testing.T, path string) {
	t.Helper()
	targets := func() ([]uninstallRemovalTarget, error) {
		return []uninstallRemovalTarget{{label: "config", path: path, directory: true}}, nil
	}
	var out bytes.Buffer
	if err := uninstallAllWithDeps(false, true, stubbedUninstallDeps(&out, targets)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to survive uninstall: %v", path, err)
	}
	if strings.Contains(out.String(), "Removed config:") || !strings.Contains(out.String(), "Kept config: "+path+" (not a termp folder)") {
		t.Errorf("expected a kept path and the reason:\n%s", out.String())
	}
}

// Only "not a folder" counts as clean: a folder termp may not read is still a failure (#886).
func TestUninstallAllStillFailsOnUnreadableFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder permission bits do not stop reading on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	root := notAFolderHome(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	writeUninstallTargets(t, filepath.Join(root, "none"))
	dir := filepath.Join(root, "config", "termp")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	out, err := runDefaultUninstall(t)
	want := fmt.Sprintf("read config directory %s: open %s: permission denied", dir, dir)
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %s", err, want)
	}
	if strings.Contains(out, "All termp-created data was removed") {
		t.Errorf("output claims a finished uninstall:\n%s", out)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.toml")); err != nil {
		t.Errorf("the config was removed: %v", err)
	}
}
