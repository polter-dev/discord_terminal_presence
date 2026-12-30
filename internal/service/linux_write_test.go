//go:build unix

package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// failFileWrites sets a zero file-size limit, so write(2) fails after a
// truncating open succeeded, as it does on a full disk.
func failFileWrites(t *testing.T, during func()) {
	t.Helper()
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
			t.Fatal(err)
		}
	}()
	during()
}

// inSubprocess reruns the calling test in a child process and reports whether it
// did. The file-size limit is process-wide, and under it the log `go test` keeps
// for its result cache can fail to flush, which fails the whole package.
func inSubprocess(t *testing.T) bool {
	t.Helper()
	const child = "TERMP_TEST_FILE_LIMIT_CHILD"
	if os.Getenv(child) != "" {
		return false
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Errorf("child test process: %v", err)
	}
	return true
}

func activeUnitRunner() *recordingRunner {
	return &recordingRunner{out: map[string]string{
		"systemctl --user is-enabled " + ServiceName: "enabled\n",
		"systemctl --user is-active " + ServiceName:  "active\n",
	}}
}

// #712: a failed unit write used to leave an empty termp.service, which then
// made a plain retry refuse termp's own file.
func TestLinuxInstallWriteFailureKeepsPreviousUnit(t *testing.T) {
	if inSubprocess(t) {
		return
	}
	const exe = "/opt/termp/termp"
	for _, prior := range []bool{true, false} {
		name := "no previous unit"
		if prior {
			name = "previous unit"
		}
		t.Run(name, func(t *testing.T) {
			fakeHome(t)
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
			if prior {
				if err := os.WriteFile(path, unit, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			manager := Manager{GOOS: "linux", Runner: activeUnitRunner(), Executable: exe}

			var installErr error
			failFileWrites(t, func() { _, installErr = manager.Install(exe, false) })
			if installErr == nil {
				t.Fatal("Install() error = nil, want the unit write to fail")
			}
			t.Logf("install error: %v", installErr)

			got, readErr := os.ReadFile(path)
			if prior && string(got) != string(unit) {
				t.Errorf("previous unit lost: file is now %d bytes, was %d", len(got), len(unit))
			}
			if !prior && !os.IsNotExist(readErr) {
				t.Errorf("failed first install left a %d-byte unit behind", len(got))
			}
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != ServiceName {
					t.Errorf("failed install left %s behind", entry.Name())
				}
			}
			if _, err := manager.Install(exe, false); err != nil {
				t.Errorf("retry after the disk recovered was refused: %v", err)
			}
		})
	}
}

// Replacing the unit must behave like the in-place write did: keep its mode,
// write through a symlink, and refuse a read-only file.
func TestLinuxInstallReplacesUnitInPlace(t *testing.T) {
	const exe = "/opt/termp/termp"
	want, err := BuildSystemdUnit(exe)
	if err != nil {
		t.Fatal(err)
	}
	old := append([]byte("# old\n"), want...)
	setup := func(t *testing.T, mode os.FileMode) (path, target string) {
		home := fakeHome(t)
		path, err := systemdUnitPath()
		if err != nil {
			t.Fatal(err)
		}
		target = filepath.Join(home, "dotfiles", "unit")
		for _, dir := range []string{filepath.Dir(path), filepath.Dir(target)} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(target, old, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return path, target
	}

	t.Run("symlink and mode kept", func(t *testing.T) {
		path, target := setup(t, 0o600)
		if _, err := (Manager{GOOS: "linux", Runner: activeUnitRunner(), Executable: exe}).Install(exe, false); err != nil {
			t.Fatal(err)
		}
		if got, err := os.Readlink(path); err != nil || got != target {
			t.Errorf("unit link = %q, %v; want it still pointing at %q", got, err, target)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != string(want) {
			t.Errorf("unit = %q, %v; want the new definition", got, err)
		}
		if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("unit info = %v, %v; want mode 0600", info, err)
		}
	})
	t.Run("read-only refused", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file modes")
		}
		_, target := setup(t, 0o444)
		if _, err := (Manager{GOOS: "linux", Runner: activeUnitRunner(), Executable: exe}).Install(exe, false); !os.IsPermission(err) {
			t.Errorf("Install() error = %v, want permission denied", err)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != string(old) {
			t.Errorf("read-only unit = %q, %v; want it unchanged", got, err)
		}
	})
}

// A masked unit is a link to /dev/null, and root may rename over a device. A
// FIFO stands in for it; replaceDefinition is called directly because reading the
// FIFO for the snapshot would block.
func TestReplaceUnitKeepsNonRegularTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "device")
	if err := syscall.Mkfifo(target, 0o600); err != nil {
		t.Fatal(err)
	}
	// Holding both ends open keeps the write from blocking.
	fifo, err := os.OpenFile(target, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifo.Close()
	path := filepath.Join(dir, ServiceName)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceDefinition(path, []byte("unit"), definitionSnapshot{mode: before.Mode(), exists: true}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Errorf("non-regular target was replaced: mode %v, was %v", after.Mode(), before.Mode())
	}
}

func TestLinuxInstallWritesUnitInReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	const exe = "/opt/termp/termp"
	fakeHome(t)
	path, err := systemdUnitPath()
	if err != nil {
		t.Fatal(err)
	}
	want, err := BuildSystemdUnit(exe)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("# old\n"), want...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := (Manager{GOOS: "linux", Runner: activeUnitRunner(), Executable: exe}).Install(exe, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
		t.Errorf("unit = %q, %v; want the new definition", got, err)
	}
}
