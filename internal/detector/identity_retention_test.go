//go:build darwin || linux

package detector

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const retentionHelperEnv = "RETENTION_TEST_HELPER"

// longHelperName has at least 15 bytes, so the listers take the process name
// from argv[0]. TestRetentionHelperNameMatchesNoTool checks that it is neutral.
const longHelperName = "zz_retention_probe"

// TestSelectorReleasesLargeCommandLines scans real processes with large command
// lines and checks that the no-match memo does not keep them in memory (#730).
func TestSelectorReleasesLargeCommandLines(t *testing.T) {
	const helpers = 8

	t.Run("large arguments", func(t *testing.T) {
		// Eight 100 KiB arguments fit both macOS's 1 MiB limit for a command line
		// and Linux's 128 KiB limit for one argument.
		// Each helper gets its own letter, because equal processes share one entry.
		// The bounded fields need about 160 KiB.
		checkRetained(t, helpers, 2<<20, func(ctx context.Context, i int) *exec.Cmd {
			args := []string{"-c", "echo ready; read line", "sh"}
			for range 8 {
				args = append(args, strings.Repeat(string(rune('a'+i)), 100<<10))
			}
			cmd := exec.CommandContext(ctx, "/bin/sh", args...)
			cmd.Env = []string{}
			return cmd
		})
	})

	// A long kernel name is replaced by the end of argv[0], which must not keep
	// the rest of argv[0] in memory (#832). The bounded fields need about 96 KiB.
	t.Run("large argv0 of a long name", func(t *testing.T) {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), longHelperName)
		if err := os.WriteFile(path, contents, 0o700); err != nil {
			t.Fatal(err)
		}
		checkRetained(t, helpers, 400<<10, func(ctx context.Context, i int) *exec.Cmd {
			cmd := exec.CommandContext(ctx, path, "-test.run=^TestRetentionHelperProcess$")
			cmd.Args[0] = strings.Repeat(string(rune('a'+i)), 120<<10) + "/" + longHelperName
			cmd.Env = []string{retentionHelperEnv + "=1"}
			return cmd
		})
	})
}

// TestRetentionHelperProcess is the process the test above starts. It stays
// alive until its stdin closes.
func TestRetentionHelperProcess(t *testing.T) {
	if os.Getenv(retentionHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestRetentionHelperNameMatchesNoTool keeps the helper out of a real presence.
func TestRetentionHelperNameMatchesNoTool(t *testing.T) {
	proc := scannedProcess(longHelperName, "/w/"+longHelperName, "a/"+longHelperName, "-test.run=^TestRetentionHelperProcess$")
	if id := matchID(testRegistry(t), proc); id != "" {
		t.Fatalf("helper process matches %q", id)
	}
}

// checkRetained scans the processes start returns and checks how much heap the
// selector keeps because of them.
func checkRetained(t *testing.T, helpers int, maxRetained int64, start func(context.Context, int) *exec.Cmd) {
	t.Helper()
	lister := NewGopsutilLister()
	selector := NewSelector(testRegistry(t), Config{ActivitySwitching: true}, nil)
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	scan := func(want []int32) {
		t.Helper()
		processes, err := lister.ListIdentities()
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, process := range processes {
			if slices.Contains(want, process.Pid) && len(process.Cmdline) > 4000 {
				seen++
			}
		}
		if seen != len(want) {
			t.Fatalf("scan saw %d of %d large command lines", seen, len(want))
		}
		selector.Select(processes)
	}

	scan(nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel) // runs after the helpers have exited
	var pids []int32
	for i := range helpers {
		cmd := start(ctx, i)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			_ = cmd.Wait()
		})
		// macOS's /bin/sh execs the real shell, so wait until that one runs.
		if _, err := io.ReadFull(stdout, make([]byte, len("ready\n"))); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, int32(cmd.Process.Pid))
	}
	before := heap()
	scan(pids)
	retained := heap() - before
	runtime.KeepAlive(selector)

	t.Logf("retained %d KiB for %d processes", retained>>10, helpers)
	if retained > maxRetained {
		t.Errorf("selector retains %d KiB after the scan, want at most %d KiB", retained>>10, maxRetained>>10)
	}
}
