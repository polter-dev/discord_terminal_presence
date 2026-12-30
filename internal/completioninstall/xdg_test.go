package completioninstall

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// The developer's own XDG folders must never reach these tests: they install and remove files.
func TestMain(m *testing.M) {
	os.Unsetenv("XDG_DATA_HOME")
	os.Unsetenv("XDG_CONFIG_HOME")
	os.Exit(m.Run())
}

var xdgShells = []struct{ shell, variable, fixedBase, relative string }{
	{"bash", "XDG_DATA_HOME", filepath.Join(".local", "share"), filepath.Join("bash-completion", "completions", "termp")},
	{"fish", "XDG_CONFIG_HOME", ".config", filepath.Join("fish", "completions", "termp.fish")},
}

// Each shell looks for user completions under its XDG folder (#787).
func TestInstallFollowsXDG(t *testing.T) {
	for _, tt := range xdgShells {
		t.Run(tt.shell, func(t *testing.T) {
			home, base := t.TempDir(), t.TempDir()
			homeDir := func() (string, error) { return home, nil }
			fixed := filepath.Join(home, tt.fixedBase, tt.relative)

			// An earlier version installed at the fixed path whatever the variable said.
			if _, err := Install(tt.shell, "old", homeDir); err != nil {
				t.Fatal(err)
			}
			assertFileContents(t, fixed, "old")

			t.Setenv(tt.variable, base)
			want := filepath.Join(base, tt.relative)
			if paths, err := Install(tt.shell, "new", homeDir); err != nil || !reflect.DeepEqual(paths, []string{want}) {
				t.Fatalf("Install() = %q, %v; want %q", paths, err, want)
			}
			assertFileContents(t, want, "new")
			if _, err := os.Lstat(fixed); !os.IsNotExist(err) {
				t.Fatalf("old copy left at %s: %v", fixed, err)
			}

			// Uninstall also removes a copy the earlier version left behind.
			if err := os.WriteFile(fixed, []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}
			if paths, err := UninstallAll(homeDir); err != nil || !reflect.DeepEqual(paths, []string{want, fixed}) {
				t.Fatalf("UninstallAll() = %q, %v; want %q and %q", paths, err, want, fixed)
			}
		})
	}
}

// The XDG specification says to ignore a relative path and treat an empty value as unset.
func TestInvalidXDGValueIsUnset(t *testing.T) {
	for _, tt := range xdgShells {
		for _, value := range []string{"", "relative/dir"} {
			t.Setenv(tt.variable, value)
			home := t.TempDir()
			got, err := TargetPath(tt.shell, func() (string, error) { return home, nil })
			if want := filepath.Join(home, tt.fixedBase, tt.relative); err != nil || got != want {
				t.Errorf("%s=%q: TargetPath(%s) = %q, %v; want %q", tt.variable, value, tt.shell, got, err, want)
			}
		}
	}
}

// With ~/.config linked to the XDG folder both paths are one file, which must survive.
func TestInstallKeepsFileReachedThroughLinkedFolder(t *testing.T) {
	home, base := t.TempDir(), t.TempDir()
	if err := os.Symlink(base, filepath.Join(home, ".config")); err != nil {
		t.Skipf("symlinks unavailable on this account: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", base)
	paths, err := Install("fish", "new", func() (string, error) { return home, nil })
	if err != nil {
		t.Fatal(err)
	}
	assertFileContents(t, paths[0], "new")
}

func TestUninstallRemovesOtherCopyAfterFailure(t *testing.T) {
	home := t.TempDir()
	homeDir := func() (string, error) { return home, nil }
	fixed, err := Install("fish", "old", homeDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	blocked, err := TargetPath("fish", homeDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(blocked, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := UninstallAll(homeDir)
	if err == nil || !strings.Contains(err.Error(), blocked) || !reflect.DeepEqual(removed, fixed) {
		t.Fatalf("UninstallAll() = %q, %v; want %q removed and an error naming %q", removed, err, fixed, blocked)
	}
}

func TestBashNoteLineFollowsXDG(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup installs bash completion for Unix login shells")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	const fixed = "source ~/.local/share/bash-completion/completions/termp 2>/dev/null"
	lastLine := func() string {
		note := Note("bash")
		return note[strings.LastIndex(note, "\n")+1:]
	}
	if got := lastLine(); got != fixed {
		t.Fatalf("unset: %q, want %q", got, fixed)
	}
	outside := t.TempDir()
	for _, tt := range []struct{ value, want string }{
		{"relative/dir", fixed},
		{filepath.Join(home, ".local", "share"), fixed},
		{filepath.Join(home, "data"), "source ~/data/bash-completion/completions/termp 2>/dev/null"},
		{filepath.Join(home, "it's $my data"), `source ~/'it'\''s $my data/bash-completion/completions/termp' 2>/dev/null`},
		{filepath.Join(outside, "my data"), "source '" + outside + "/my data/bash-completion/completions/termp' 2>/dev/null"},
	} {
		t.Setenv("XDG_DATA_HOME", tt.value)
		got := lastLine()
		if got != tt.want {
			t.Errorf("%q: %q, want %q", tt.value, got, tt.want)
		}
		if _, err := Install("bash", "complete -W start termp\n", os.UserHomeDir); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/bin/bash", "-c", got+"\ncomplete -p termp").CombinedOutput(); err != nil {
			t.Errorf("%q did not load the installed file: %v\n%s", got, err, out)
		}
	}
}
