//go:build darwin || linux

package detector

import (
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestSelectorReleasesLargeCommandLines scans real processes with large command
// lines and checks that the no-match memo does not keep them in memory (#730).
func TestSelectorReleasesLargeCommandLines(t *testing.T) {
	const helpers = 8
	const maxRetained = 2 << 20 // the bounded fields need about 160 KiB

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
	// Eight 100 KiB arguments fit both macOS's 1 MiB limit for a command line
	// and Linux's 128 KiB limit for one argument.
	// Each helper gets its own letter, because equal processes share one entry.
	var pids []int32
	for i := range helpers {
		args := []string{"-c", "echo ready; read line", "sh"}
		for range 8 {
			args = append(args, strings.Repeat(string(rune('a'+i)), 100<<10))
		}
		cmd := exec.Command("/bin/sh", args...)
		cmd.Env = []string{}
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
