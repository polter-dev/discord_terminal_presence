//go:build darwin || linux

package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	psprocess "github.com/shirou/gopsutil/v4/process"
)

// lifelineTag builds a termp that exits with the test binary (daemon_lifeline.go).
const lifelineTag = "-tags=termp_test_lifeline"

// lifeline returns the ExtraFiles for every command that runs such a build. The
// pipe closes when the test ends or the test binary dies, whichever is first.
func lifeline(t *testing.T) []*os.File {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = write.Close()
		_ = read.Close()
	})
	return []*os.File{read}
}

// TestNoDaemonOutlivesAKilledTestBinary runs the tests that start a real daemon
// in a second test binary and kills that one with SIGKILL, so none of its own
// clean-up runs (#901).
func TestNoDaemonOutlivesAKilledTestBinary(t *testing.T) {
	for _, tt := range []struct{ name, run, ready string }{
		{"foreground", "^TestDaemonSurvivesHomebrewUpgrade$/^launchd_style_through_the_real_path$", "daemon started:"},
		{"detached", "^TestDaemonSurvivesHomebrewUpgrade$/^hand_started_through_the_real_path$", "daemon started:"},
		{"detached and replaced by an update", "^TestInstalledUpdateRestartsTheRealDaemon$/^started_by_hand$", "daemon started: version=1.1.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			output, err := os.Create(filepath.Join(root, "output"))
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			inner := exec.Command(os.Args[0], "-test.run="+tt.run)
			// Its own TestMain redirects this environment again, as for any go test run.
			inner.Env = slices.Concat(hostEnviron, []string{"TMPDIR=" + root, fmt.Sprintf("TERMP_TEST_PARENT=%d", os.Getpid())})
			inner.Stdout, inner.Stderr = output, output
			if err := inner.Start(); err != nil {
				t.Fatal(err)
			}
			killInner := func() { _ = inner.Process.Kill(); _ = inner.Wait() }
			t.Cleanup(func() {
				killInner()
				// Repeated, because a killed `termp start` may just have started its child.
				for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
					left := processesUnder(t, root)
					if len(left) == 0 {
						return
					}
					for pid := range left {
						_ = syscall.Kill(int(pid), syscall.SIGKILL)
					}
				}
				t.Errorf("could not stop %v", processesUnder(t, root))
			})

			for deadline := time.Now().Add(90 * time.Second); !strings.Contains(daemonLogsUnder(root), tt.ready); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					data, _ := os.ReadFile(output.Name())
					t.Fatalf("no %q in the daemon log:\n%s\n%s", tt.ready, daemonLogsUnder(root), data)
				}
			}
			before := processesUnder(t, root)
			if len(before) == 0 {
				t.Fatal("no daemon was running when the test binary was killed")
			}
			killInner()
			killed := time.Now()
			for len(processesUnder(t, root)) > 0 {
				if time.Since(killed) > 5*time.Second {
					t.Fatalf("still running 5s after the test binary was killed: %v", processesUnder(t, root))
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Logf("%v ended within %v", before, time.Since(killed))
		})
	}
}

// processesUnder returns the processes whose executable lies inside root.
func processesUnder(t *testing.T, root string) map[int32]string {
	t.Helper()
	processes, err := psprocess.Processes()
	if err != nil {
		t.Fatal(err)
	}
	found := map[int32]string{}
	for _, process := range processes {
		if path, err := process.Exe(); err == nil && strings.HasPrefix(path, root+string(os.PathSeparator)) {
			found[process.Pid] = strings.TrimPrefix(path, root)
		}
	}
	return found
}

// daemonLogsUnder returns every log the daemons under root write.
func daemonLogsUnder(root string) string {
	var logs strings.Builder
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && (entry.Name() == "termp.log" || entry.Name() == "stderr.log") {
			data, _ := os.ReadFile(path)
			logs.Write(data)
		}
		return nil
	})
	return logs.String()
}
