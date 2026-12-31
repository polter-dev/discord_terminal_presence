package completioninstall

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A path below a regular file cannot hold a completion file, so there is nothing to
// remove and nothing to report (#794).
func TestUninstallIgnoresPathBelowRegularFile(t *testing.T) {
	for _, tt := range xdgShells {
		for _, blocked := range []string{"", filepath.Dir(filepath.Dir(tt.relative)), filepath.Dir(tt.relative)} {
			t.Run(tt.shell+"/"+filepath.ToSlash(blocked), func(t *testing.T) {
				home := t.TempDir()
				homeDir := func() (string, error) { return home, nil }
				t.Setenv(tt.variable, "")
				fixed, err := Install(tt.shell, "old", homeDir)
				if err != nil {
					t.Fatal(err)
				}
				base := filepath.Join(home, "xdg")
				file := filepath.Join(base, blocked)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(tt.variable, base)

				removed, err := UninstallAll(homeDir)
				if err != nil || !reflect.DeepEqual(removed, fixed) {
					t.Fatalf("UninstallAll() = %q, %v; want %q and no error", removed, err, fixed)
				}
				assertFileContents(t, file, "mine")
			})
		}
	}
}

// Install writes regular files only, so a folder at the path is never termp's, empty or not.
func TestUninstallNeverRemovesFolder(t *testing.T) {
	home := t.TempDir()
	homeDir := func() (string, error) { return home, nil }
	path, err := TargetPath("zsh", homeDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := Uninstall("zsh", homeDir)
	if len(removed) != 0 || err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Uninstall() = %q, %v; want nothing removed and an error naming %q", removed, err, path)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Errorf("folder at the completion path is gone: %v", err)
	}
}

// A link at the path is removed itself; what it points to is not touched.
func TestUninstallRemovesLinkNotTarget(t *testing.T) {
	outside := t.TempDir()
	file, folder := filepath.Join(outside, "file"), filepath.Join(outside, "folder")
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"file": file, "folder": folder, "dangling": filepath.Join(outside, "missing")} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			homeDir := func() (string, error) { return home, nil }
			path, err := TargetPath("zsh", homeDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("symlinks unavailable on this account: %v", err)
			}
			if removed, err := Uninstall("zsh", homeDir); err != nil || !reflect.DeepEqual(removed, []string{path}) {
				t.Fatalf("Uninstall() = %q, %v; want %q", removed, err, path)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("link still exists: %v", err)
			}
			assertFileContents(t, file, "mine")
			if _, err := os.Stat(folder); err != nil {
				t.Fatal(err)
			}
		})
	}
}
