package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/shirou/gopsutil/v4/process"
)

// TestUninstallAllSurvivesRelaunchBeforeAutostartRemoval runs the production daemon stop while
// the service manager brings the daemon back between the first stop and the removal of autostart
// (#736). No process is started or signalled: this test's parent stands in for the first daemon
// and this process for the relaunched one, and one that "exited" has another start time.
// Once autostart is gone nothing may take over: a daemon that does so during the second stop is
// an error (#949). The parent stands in for that one too.
func TestUninstallAllSurvivesRelaunchBeforeAutostartRemoval(t *testing.T) {
	first, relaunched := os.Getppid(), os.Getpid()
	parent, err := process.NewProcess(int32(first))
	if err != nil {
		t.Fatal(err)
	}
	firstPath, err := parent.Exe()
	if err != nil {
		t.Fatal(err)
	}
	ownPath, err := currentProcessExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	firstLine := fmt.Sprintf("Stopped daemon (pid %d).\n", first)
	relaunchedLine := fmt.Sprintf("Stopped relaunched daemon (pid %d).\n", relaunched)

	for name, tt := range map[string]struct {
		newOwnerPath string
		removalStops bool // removing autostart ends the relaunched daemon
		lateOwner    bool // another verified daemon takes the PID file during the second stop
		wantSignals  []int
		wantOutput   string
		wantErr      string
	}{
		"removal stops the relaunched daemon": {ownPath, true, false, []int{first}, firstLine, ""},
		"relaunched daemon is still running":  {ownPath, false, false, []int{first, relaunched}, firstLine + relaunchedLine, ""},
		"new owner is not a verified daemon": {filepath.Join(t.TempDir(), "other"), false, false, []int{first}, "",
			"PID file changed ownership and was not removed"},
		"new owner during the second stop": {ownPath, false, true, []int{first, relaunched}, firstLine,
			"confirm daemon remained stopped after removing autostart: daemon exited, but PID file changed ownership and was not removed"},
	} {
		t.Run(name, func(t *testing.T) {
			notAFolderHome(t)
			writeUninstallTargets(t, "\x00")
			pidPath := pidFilePath()
			writeRecord := func(pid int, path string) {
				t.Helper()
				data, err := json.Marshal(daemonPIDRecord{PID: pid, StartTime: fixtureProcessStartTime, ExecutablePath: path})
				if err != nil {
					t.Fatal(err)
				}
				// A new file, as a daemon publishes it, not a rewrite of the old one.
				if err := os.Remove(pidPath); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(pidPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeRecord(first, firstPath)

			exited := map[int]bool{}
			oldLookup, oldSignal := lookupProcessStartTime, commandSignalTermpProcessAtPath
			t.Cleanup(func() { lookupProcessStartTime, commandSignalTermpProcessAtPath = oldLookup, oldSignal })
			lookupProcessStartTime = func(pid int) (uint64, error) {
				if exited[pid] {
					return fixtureProcessStartTime + 1, nil
				}
				return fixtureProcessStartTime, nil
			}
			var signals []int
			commandSignalTermpProcessAtPath = func(pid int, _ string, _ uint64, _ bool) error {
				signals = append(signals, pid)
				exited[pid] = true
				if pid == first {
					writeRecord(relaunched, tt.newOwnerPath)
				} else if tt.lateOwner {
					exited[first] = false
					writeRecord(first, firstPath)
				}
				return nil
			}

			var out bytes.Buffer
			deps := stubbedUninstallDeps(&out, defaultUninstallTargets)
			deps.stopDaemon = stopRunningDaemon
			autostartRemoved := false
			deps.removeAutostart = func(bool, bool) error {
				autostartRemoved = true
				if tt.removalStops {
					exited[relaunched] = true
				}
				return nil
			}
			err := uninstallAllWithDeps(false, true, deps)

			if !reflect.DeepEqual(signals, tt.wantSignals) {
				t.Errorf("signalled pids = %v, want %v", signals, tt.wantSignals)
			}
			_, printed, _ := strings.Cut(out.String(), "Afterward, remove it with: ")
			_, printed, _ = strings.Cut(printed, "\n")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("uninstall --all error = %v, want %q", err, tt.wantErr)
				}
				wantOwner := relaunched
				if tt.lateOwner {
					wantOwner = first
				}
				if owner, readErr := readPID(pidPath); readErr != nil || owner != wantOwner || autostartRemoved != tt.lateOwner {
					t.Errorf("PID file owner = %d, %v, autostart removed = %t; want %d, nil, %t", owner, readErr, autostartRemoved, wantOwner, tt.lateOwner)
				}
				if printed != tt.wantOutput {
					t.Errorf("output after the plan = %q, want %q", printed, tt.wantOutput)
				}
				targets, targetsErr := defaultUninstallTargets()
				if targetsErr != nil {
					t.Fatal(targetsErr)
				}
				for _, target := range targets {
					if _, statErr := os.Stat(target.path); statErr != nil {
						t.Errorf("%s was not left alone: %v", target.label, statErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("uninstall --all error = %v (autostart removed: %t)", err, autostartRemoved)
			}
			if !strings.HasPrefix(printed, tt.wantOutput+"Removed config: ") {
				t.Errorf("output after the plan = %q, want it to start with %q", printed, tt.wantOutput)
			}
			if _, statErr := os.Stat(pidPath); !autostartRemoved || !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("autostart removed = %t, PID file stat = %v; want true and not exist", autostartRemoved, statErr)
			}
		})
	}
}
