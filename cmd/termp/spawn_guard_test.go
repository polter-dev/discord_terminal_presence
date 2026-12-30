package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDaemonLaunchIsRefusedUnderTest covers #744. Under `go test` the daemon
// executable is this test binary, so a launch reruns the suite and multiplies.
//
// The first two checks name a file that does not exist, so they start nothing
// even without the refusal. They must stay fatal and stay first: only they make
// it safe to call spawnDetachedStart.
func TestDaemonLaunchIsRefusedUnderTest(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if err := startDetachedProcess(exec.Command(missing)); err == nil || !strings.Contains(err.Error(), "refused under go test") {
		t.Fatalf("startDetachedProcess() = %v, want a refusal", err)
	}
	if err := execDaemon(missing, []string{missing}, nil); err == nil || !strings.Contains(err.Error(), "refused under go test") {
		t.Fatalf("execDaemon() = %v, want a refusal", err)
	}

	if _, _, err := spawnDetachedStart(false); err == nil || !strings.Contains(err.Error(), "refused under go test") {
		t.Fatalf("spawnDetachedStart() = %v, want a refusal", err)
	}
}

// TestTestBinaryRefusesToRunAsDetachedChild covers the backstop in TestMain. The
// child selects no tests, so without the backstop it exits 0 and starts nothing.
func TestTestBinaryRefusesToRunAsDetachedChild(t *testing.T) {
	args := append([]string{"-test.run=^$"}, detachedChildArgs(false)...)
	out, err := exec.Command(os.Args[0], args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "refused under go test") {
		t.Fatalf("test binary as detached child: err = %v, output %q; want a refusal", err, out)
	}
}
