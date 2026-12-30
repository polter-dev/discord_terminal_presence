//go:build unix

package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// fakeLaunchd tracks whether the job is loaded, so a test can check that a
// failed install left it as it was.
type fakeLaunchd struct{ loaded bool }

func (r *fakeLaunchd) Run(_ string, args ...string) ([]byte, error) {
	switch args[0] {
	case "print":
		if !r.loaded {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
	case "bootout":
		r.loaded = false
	case "bootstrap":
		r.loaded = true
	}
	return nil, nil
}

func assertOnlyFile(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != filepath.Base(path) {
			t.Errorf("install left %s behind", entry.Name())
		}
	}
}

// writeOldPlist installs a plist owned by exe that differs from the one an
// install would write, and returns its path and bytes.
func writeOldPlist(t *testing.T, exe string) (string, []byte) {
	t.Helper()
	path, err := launchAgentPath()
	if err != nil {
		t.Fatal(err)
	}
	plist, err := BuildLaunchAgentPlist(exe)
	if err != nil {
		t.Fatal(err)
	}
	plist = append(plist, "<!-- local edit -->\n"...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, plist, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, plist
}

// #724: a failed plist write used to leave an empty plist, which then made a
// plain retry refuse termp's own file.
func TestDarwinInstallWriteFailureKeepsPreviousPlist(t *testing.T) {
	if inSubprocess(t) {
		return
	}
	const exe = "/opt/termp/termp"
	for _, tc := range []struct {
		name                  string
		launch, prior, loaded bool
	}{
		{"Install over a loaded plist", true, true, true},
		{"Install over an unloaded plist", true, true, false},
		{"Install with no plist", true, false, false},
		{"InstallDefinition over a loaded plist", false, true, true},
		{"InstallDefinition with no plist", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeHome(t)
			path, plist := writeOldPlist(t, exe)
			if !tc.prior {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			launchd := &fakeLaunchd{loaded: tc.loaded}
			manager := Manager{GOOS: "darwin", Runner: launchd, Executable: exe}
			install := manager.InstallDefinition
			if tc.launch {
				install = manager.Install
			}

			var installErr error
			failFileWrites(t, func() { _, installErr = install(exe, false) })
			if installErr == nil {
				t.Fatal("install error = nil, want the plist write to fail")
			}
			t.Logf("install error: %v", installErr)

			got, readErr := os.ReadFile(path)
			if tc.prior && string(got) != string(plist) {
				t.Errorf("previous plist lost: file is now %d bytes, was %d", len(got), len(plist))
			}
			if !tc.prior && !os.IsNotExist(readErr) {
				t.Errorf("failed first install left a %d-byte plist behind", len(got))
			}
			if launchd.loaded != tc.loaded {
				t.Errorf("job loaded = %v after the failed install, was %v", launchd.loaded, tc.loaded)
			}
			assertOnlyFile(t, path)
			if _, err := install(exe, false); err != nil {
				t.Errorf("retry after the disk recovered was refused: %v", err)
			}
		})
	}
}

type runnerFunc func(name string, args ...string) ([]byte, error)

func (f runnerFunc) Run(name string, args ...string) ([]byte, error) { return f(name, args...) }

// The new definition is written, the service manager refuses it, and the disk
// is full by the time rollback restores the previous one (#724).
func TestRollbackWriteFailureKeepsADefinition(t *testing.T) {
	if inSubprocess(t) {
		return
	}
	const exe = "/opt/termp/termp"
	for _, tc := range []struct {
		name, goos string
		refused    []string
		path       func() (string, error)
		build      func(string) ([]byte, error)
	}{
		{"linux daemon-reload", "linux", []string{"daemon-reload"}, systemdUnitPath, BuildSystemdUnit},
		{"linux enable", "linux", []string{"enable"}, systemdUnitPath, BuildSystemdUnit},
		{"darwin load", "darwin", []string{"bootstrap", "load"}, launchAgentPath, BuildLaunchAgentPlist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeHome(t)
			path, err := tc.path()
			if err != nil {
				t.Fatal(err)
			}
			want, err := tc.build(exe)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(slices.Clone(want), '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			var limit syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
				t.Fatal(err)
			}
			setLimit := func(cur uint64) {
				if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: cur, Max: limit.Max}); err != nil {
					t.Fatal(err)
				}
			}
			defer setLimit(limit.Cur)
			runner := runnerFunc(func(_ string, args ...string) ([]byte, error) {
				for _, verb := range tc.refused {
					if slices.Contains(args, verb) {
						setLimit(0)
						return []byte("injected failure"), errors.New("exit status 1")
					}
				}
				return nil, nil
			})

			_, installErr := (Manager{GOOS: tc.goos, Runner: runner, Executable: exe}).Install(exe, false)
			setLimit(limit.Cur)
			if installErr == nil || !strings.Contains(installErr.Error(), "restore previous") {
				t.Fatalf("Install() error = %v, want the rollback write to fail too", installErr)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
				t.Errorf("definition after the failed rollback is %d bytes, %v; want the complete new one of %d", len(got), err, len(want))
			}
			assertOnlyFile(t, path)
			if _, err := (Manager{GOOS: tc.goos, Runner: &recordingRunner{}, Executable: exe}).Install(exe, false); err != nil {
				t.Errorf("retry after the disk recovered was refused: %v", err)
			}
		})
	}
}

// Replacing the plist must behave like the in-place write did: keep its mode,
// write through a symlink, and work in a folder that refuses new files.
func TestDarwinInstallReplacesPlistInPlace(t *testing.T) {
	const exe = "/opt/termp/termp"
	want, err := BuildLaunchAgentPlist(exe)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, path string) {
		t.Helper()
		if _, err := (Manager{GOOS: "darwin", Runner: &fakeLaunchd{}, Executable: exe}).Install(exe, false); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
			t.Errorf("plist = %q, %v; want the new definition", got, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("plist info = %v, %v; want mode 0600", info, err)
		}
		assertOnlyFile(t, path)
	}
	setup := func(t *testing.T) string {
		fakeHome(t)
		path, _ := writeOldPlist(t, exe)
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("symlink", func(t *testing.T) {
		path := setup(t)
		target := filepath.Join(t.TempDir(), "plist")
		if err := os.Rename(path, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		check(t, path)
		if got, err := os.Readlink(path); err != nil || got != target {
			t.Errorf("plist link = %q, %v; want it still pointing at %q", got, err, target)
		}
	})
	t.Run("read-only folder", func(t *testing.T) {
		path := setup(t)
		if err := os.Chmod(filepath.Dir(path), 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o755) })
		check(t, path)
	})
	t.Run("ACL that denies replacing the file", func(t *testing.T) {
		requireGOOS(t, "darwin")
		path := setup(t)
		if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", path).CombinedOutput(); err != nil {
			t.Fatalf("chmod +a: %v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", path).Run() })
		check(t, path)
	})
}

// Rename would hand another user's definition to the user running termp. Without
// root the owner cannot be kept, so the write has to happen in place.
func TestReplaceDefinitionKeepsAnotherUsersFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns the stand-in")
	}
	rootOwned, err := os.Stat("/")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "definition")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceDefinition(path, []byte("new"), definitionSnapshot{mode: 0o644, info: rootOwned, exists: true}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" || !os.SameFile(before, after) {
		t.Errorf("definition = %q, %v, same file %v; want the same file rewritten", got, err, os.SameFile(before, after))
	}
	assertOnlyFile(t, path)
}

// `systemctl disable` removes the link of a linked unit, so rollback has to put
// a unit back where there is no file any more.
func TestLinuxRollbackRestoresUnitWhoseLinkWasRemoved(t *testing.T) {
	const exe = "/opt/termp/termp"
	home := fakeHome(t)
	path, err := systemdUnitPath()
	if err != nil {
		t.Fatal(err)
	}
	unit, err := BuildSystemdUnit(exe)
	if err != nil {
		t.Fatal(err)
	}
	unit = append(unit, "# local edit\n"...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "unit")
	if err := os.WriteFile(target, unit, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	runner := runnerFunc(func(_ string, args ...string) ([]byte, error) {
		switch args[1] {
		case "enable":
			return []byte("injected failure"), errors.New("exit status 1")
		case "disable":
			return nil, os.Remove(path)
		}
		return nil, nil
	})
	if _, err := (Manager{GOOS: "linux", Runner: runner, Executable: exe}).Install(exe, false); err == nil {
		t.Fatal("Install() error = nil, want the injected enable failure")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(unit) {
		t.Errorf("unit after rollback = %q, %v; want the previous definition", got, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("unit info = %v, %v; want mode 0600", info, err)
	}
}
