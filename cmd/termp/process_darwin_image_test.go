//go:build darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestDarwinUnrelatedProgramThroughMovedSymlink is #726: the kernel names
// /bin/cat, so a symlink that now leads to termp must not make it termp.
func TestDarwinUnrelatedProgramThroughMovedSymlink(t *testing.T) {
	current, err := currentProcessExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "termp")
	if err := os.Symlink("/bin/cat", link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link)
	// cat ends when this pipe closes, even if this test binary is killed (#901).
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(current, link); err != nil {
		t.Fatal(err)
	}

	pid := cmd.Process.Pid
	if image, err := darwinKernelProcessImage(pid); err != nil || image != "/bin/cat" {
		t.Fatalf("darwinKernelProcessImage() = %q, %v; want /bin/cat", image, err)
	}
	startTime, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	if processLooksLikeTermpAtPath(pid, current) {
		t.Error("/bin/cat was identified as termp")
	}
	if processIsUpgradedDaemon(pid, current, startTime) {
		t.Error("/bin/cat was identified as an upgraded termp")
	}
	// The only process these can signal is the child started above.
	for _, known := range []bool{false, true} {
		if err := signalTermpProcessAtPath(pid, current, startTime, known); err == nil {
			t.Errorf("signaled /bin/cat (start time known: %v)", known)
		}
	}
	select {
	case err := <-exited:
		t.Errorf("/bin/cat did not survive: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
}

// startImageHelper runs a copy of this test binary, or another program that
// prints "ready", and waits until it is up. Both end by themselves.
func startImageHelper(t *testing.T, path string) int {
	t.Helper()
	cmd := exec.Command(path, "-test.run=^TestDarwinProcessStartedWithRelativePath$")
	cmd.Env = append(os.Environ(), "TERMP_RELATIVE_PROCESS_HELPER=1")
	startUpgradeHelper(t, cmd)
	return cmd.Process.Pid
}

func imageTestPaths(t *testing.T) (root, current string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	current, err = currentProcessExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	return root, current
}

func copyProgram(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return errors.Join(os.MkdirAll(filepath.Dir(to), 0o700), os.WriteFile(to, data, 0o700))
}

// TestDarwinTermpLayouts holds what a running termp is recognized as in the
// layouts where the kernel's path and the recorded one can differ.
func TestDarwinTermpLayouts(t *testing.T) {
	for _, tt := range []struct {
		name string
		// layout returns the path to start and the recorded path, both absolute.
		layout func(t *testing.T, root, termp string) (start, recorded string)
		// after changes the disk once the process runs. current is this binary.
		after func(root, termp, current string) error
		want  bool
	}{
		{name: "Homebrew, old version kept", layout: throughLink, after: moveLink, want: true},
		{
			name: "Homebrew, old version kept, record without a path",
			layout: func(t *testing.T, root, termp string) (string, string) {
				start, _ := throughLink(t, root, termp)
				return start, ""
			},
			after: moveLink, want: true,
		},
		{
			name: "Homebrew, upgrade in progress, record without a path",
			layout: func(t *testing.T, root, termp string) (string, string) {
				start, _ := throughLink(t, root, termp)
				return start, ""
			},
			after: func(root, termp, current string) error {
				return errors.Join(os.Rename(filepath.Dir(termp), filepath.Dir(termp)+".upgrading"), moveLink(root, termp, current))
			},
			want: true,
		},
		{
			name:   "binary set aside and replaced by hand",
			layout: func(_ *testing.T, _, termp string) (string, string) { return termp, termp },
			after: func(_, termp, current string) error {
				return errors.Join(os.Rename(termp, termp+".old"), copyProgram(current, termp))
			},
			want: true,
		},
		{name: "through a symlink", layout: throughLink, want: true},
		{
			name: "hard link under another name",
			layout: func(t *testing.T, root, termp string) (string, string) {
				hard := filepath.Join(root, "presence")
				if err := os.Link(termp, hard); err != nil {
					t.Fatal(err)
				}
				return hard, hard
			},
			want: true,
		},
		{
			name: "wrapper script",
			layout: func(t *testing.T, root, termp string) (string, string) {
				wrapper := filepath.Join(root, "wrapper")
				if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec '"+termp+"' \"$@\"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				return wrapper, termp
			},
			want: true,
		},
		{
			name: "path typed in another case",
			layout: func(t *testing.T, _, termp string) (string, string) {
				other := filepath.Join(filepath.Dir(termp), "TERMP")
				if _, err := os.Stat(other); err != nil {
					t.Skip("case-sensitive volume")
				}
				return other, other
			},
			want: true,
		},
		{
			name: "/var for /private/var",
			layout: func(t *testing.T, _, termp string) (string, string) {
				short, ok := strings.CutPrefix(termp, "/private")
				if !ok {
					t.Skip("temp folder is not under /private")
				}
				return short, termp
			},
			want: true,
		},
		{
			name: "another copy of termp",
			layout: func(t *testing.T, _, termp string) (string, string) {
				current, err := currentProcessExecutablePath()
				if err != nil {
					t.Fatal(err)
				}
				return termp, current
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, current := imageTestPaths(t)
			termp := filepath.Join(root, "Caskroom", "termp", "0.1.4", "termp")
			if err := copyProgram(current, termp); err != nil {
				t.Fatal(err)
			}
			start, recorded := tt.layout(t, root, termp)
			pid := startImageHelper(t, start)
			if tt.after != nil {
				if err := tt.after(root, termp, current); err != nil {
					t.Fatal(err)
				}
			}
			if got := processLooksLikeTermpAtPath(pid, recorded); got != tt.want {
				image, err := darwinKernelProcessImage(pid)
				t.Errorf("processLooksLikeTermpAtPath() = %v, want %v (kernel: %q, %v)", got, tt.want, image, err)
			}
		})
	}
}

func throughLink(t *testing.T, root, termp string) (string, string) {
	t.Helper()
	link := filepath.Join(root, "termp")
	if err := os.Symlink(termp, link); err != nil {
		t.Fatal(err)
	}
	return link, termp
}

func moveLink(root, _, current string) error {
	link := filepath.Join(root, "termp")
	return errors.Join(os.Remove(link), os.Symlink(current, link))
}

// darwinProcessImageBefore726 is darwinProcessImage as it was before #726.
func darwinProcessImageBefore726(pid int, expectedPath string, startTimeMatches bool) (string, error) {
	if path, err := darwinKernelProcessImage(pid); err == nil && path == expectedPath {
		return path, nil
	}
	procArgs, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", err
	}
	startedBy, ok := darwinExecutableFromProcArgs(procArgs)
	if !ok {
		return "", errors.New("cannot parse process image")
	}
	resolved, err := normalizeDarwinExecutablePath(startedBy)
	if err != nil {
		return filepath.Abs(startedBy)
	}
	if _, err := os.Lstat(expectedPath); startTimeMatches && errors.Is(err, os.ErrNotExist) {
		if current, err := currentProcessExecutablePath(); err == nil && resolved == current {
			return expectedPath, nil
		}
	}
	return resolved, nil
}

// TestDarwinProcessImageOnlyStricter runs the old and new decision over every
// combination of program, start path, disk change, recorded path and start time.
// The new one may differ only by refusing a program that is not termp.
func TestDarwinProcessImageOnlyStricter(t *testing.T) {
	changes := []struct {
		name  string
		apply func(root, old, current string) error
	}{
		{"untouched", func(string, string, string) error { return nil }},
		{"link moved, old kept", moveLink},
		{"link moved, old folder renamed", func(root, old, current string) error {
			return errors.Join(moveLink(root, old, current), os.Rename(filepath.Dir(old), filepath.Dir(old)+".upgrading"))
		}},
		{"link moved, old folder deleted", func(root, old, current string) error {
			return errors.Join(moveLink(root, old, current), os.RemoveAll(filepath.Dir(old)))
		}},
		{"binary deleted", func(_, old, _ string) error { return os.Remove(old) }},
		{"binary renamed over", func(_, old, current string) error {
			return errors.Join(copyProgram(current, old+".new"), os.Rename(old+".new", old))
		}},
		{"binary set aside and replaced", func(_, old, current string) error {
			return errors.Join(os.Rename(old, old+".old"), copyProgram(current, old))
		}},
	}
	// macOS kills copies of its own programs, so the unrelated one is built.
	source := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(source, []byte("package main\n\nimport \"os\"\n\nfunc main() { os.Stdout.WriteString(\"ready\\n\"); os.Stdin.Read(make([]byte, 1)) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(filepath.Dir(source), "unrelated")
	build := exec.Command("go", "build", "-o", unrelated, source)
	build.Env = hostEnviron // the real Go caches
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the unrelated program: %v\n%s", err, output)
	}
	cases, refused := 0, 0
	for _, program := range []string{"termp", "unrelated"} {
		for _, start := range []string{"link", "real path"} {
			for _, change := range changes {
				t.Run(fmt.Sprintf("%s/%s/%s", program, start, change.name), func(t *testing.T) {
					root, current := imageTestPaths(t)
					old, from := filepath.Join(root, "old", "termp"), current
					if program == "unrelated" {
						from = unrelated
					}
					if err := copyProgram(from, old); err != nil {
						t.Fatal(err)
					}
					link, _ := throughLink(t, root, old)
					started := link
					if start == "real path" {
						started = old
					}
					pid := startImageHelper(t, started)
					if err := change.apply(root, old, current); err != nil {
						t.Fatal(err)
					}
					if err := syscall.Kill(pid, 0); err != nil {
						t.Fatalf("helper is gone: %v", err)
					}
					image, imageErr := darwinKernelProcessImage(pid)
					for _, expected := range []string{old, current} {
						for _, startTimeMatches := range []bool{false, true} {
							path, err := darwinProcessImage(pid, expected, startTimeMatches)
							accepts := err == nil && path == expected
							path, err = darwinProcessImageBefore726(pid, expected, startTimeMatches)
							accepted := err == nil && path == expected
							cases++
							if accepts == accepted {
								continue
							}
							where := fmt.Sprintf("recorded %q, start time matches %v, kernel %q (%v)",
								strings.TrimPrefix(expected, root), startTimeMatches, strings.TrimPrefix(image, root), imageErr)
							if accepts {
								t.Errorf("newly accepted: %s", where)
							} else if program == "termp" {
								t.Errorf("termp newly refused: %s", where)
							} else {
								refused++
								t.Logf("newly refused: %s", where)
							}
						}
					}
				})
			}
		}
	}
	t.Logf("%d cases, %d newly refused", cases, refused)
	if refused == 0 {
		t.Error("no case differs, so the generator misses #726")
	}
}
