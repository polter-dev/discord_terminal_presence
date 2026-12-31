package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// A development build's own version says nothing about what a release daemon
// installed, so its status claims an install only when the state file confirms
// it (issue #934).
func TestDevelopmentBuildStatusClaimsOnlyAConfirmedInstall(t *testing.T) {
	// A 1.0.0 daemon runs an installer that exits 0 and leaves onDisk behind.
	install := func(t *testing.T, onDisk string) {
		runner := &landingRunner{t: t, version: onDisk}
		runPeriodicAutomaticUpdate(context.Background(), autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.1.0"}, runner, 0, newUpdateRestart("linux"))
		if runner.calls != 1 {
			t.Fatalf("installer ran %d times, want 1", runner.calls)
		}
	}
	for name, tt := range map[string]struct {
		setup     func(t *testing.T)
		release   string // the release now on disk
		row       string // what that release prints
		confirmed bool   // whether a development build prints the same
	}{
		"landed": {func(t *testing.T) { install(t, "1.1.0") }, "1.1.0", "installed v1.1.0", true},
		"landed, restart refused": {func(t *testing.T) {
			recordUnappliedUpdate("v1.1.0", errors.New("exec refused"), true)
		}, "1.1.0", "installed v1.1.0", true},
		"binary unchanged": {func(t *testing.T) { install(t, "1.0.0") }, "1.0.0", "failed for v1.1.0", false},
		"binary unchanged after an earlier update and a downgrade": {func(t *testing.T) {
			recordLastUpdate("1.0.0", "1.1.0")
			install(t, "1.0.0")
		}, "1.0.0", "failed for v1.1.0", false},
		"binary unchanged, then updated by hand": {func(t *testing.T) {
			install(t, "1.0.0")
			recordLastUpdate("1.0.0", "1.2.0")
		}, "1.2.0", "installed v1.1.0", true},
		"binary unchanged, then the target by hand": {func(t *testing.T) {
			install(t, "1.0.0")
			recordLastUpdate("1.0.0", "1.1.0")
		}, "1.1.0", "installed v1.1.0", true},
		"unconfirmed, then settled at the attempt time": {func(t *testing.T) {
			recordUnappliedUpdate("v1.1.0", errUnconfirmedUpdate.error, false)
			settleUnconfirmedUpdate(updatepkg.DefaultCachePath(), "1.1.0")
		}, "1.1.0", "installed v1.1.0", true},
		"binary unchanged, then an older release by hand": {func(t *testing.T) {
			install(t, "1.0.0")
			recordLastUpdate("1.0.0", "1.0.5")
		}, "1.0.5", "failed for v1.1.0", false},
	} {
		t.Run(name, func(t *testing.T) {
			statePath := isolateUpdateState(t, "1.0.0")
			tt.setup(t)
			status := func(current string) string {
				daemon := runningDaemonEvidence{running: true, startedAt: time.Now().Add(-time.Hour)}
				return automaticUpdateStatus(statePath, true, current, "linux", updatepkg.InstallGeneric, daemon, time.Now())
			}
			want := status(tt.release)
			if !strings.HasPrefix(want, tt.row) {
				t.Fatalf("release status = %q, want %q", want, tt.row)
			}
			if !tt.confirmed {
				want = ""
			}
			for _, current := range []string{"dev", "v1.0.0-3-gabc1234", "v1.2.0-3-gabc1234", "1.0.0-SNAPSHOT-30f8a53"} {
				if got := status(current); got != want {
					t.Errorf("status of %s = %q, want %q", current, got, want)
				}
			}
		})
	}
}

// Where termp never updates itself, status sends a release build to a manual
// update. A development build cannot follow that: `termp update` refuses it
// (issue #957).
func TestDevelopmentBuildStatusHasNoManualUpdateAdvice(t *testing.T) {
	for _, tt := range []struct {
		goos   string
		method updatepkg.InstallMethod
	}{
		{"windows", updatepkg.InstallScoop},
		{"windows", updatepkg.InstallGeneric},
		{"linux", updatepkg.InstallDebian},
		{"linux", updatepkg.InstallRPM},
		{"linux", updatepkg.InstallSystemPackage},
	} {
		for name, record := range map[string]func(statePath string) error{
			"no attempt": func(string) error { return nil },
			"failed": func(statePath string) error {
				return updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", time.Now(), errors.New("install failed"))
			},
			"installed": func(statePath string) error {
				return updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", time.Now(), nil)
			},
		} {
			t.Run(tt.goos+"/"+string(tt.method)+"/"+name, func(t *testing.T) {
				statePath := isolateUpdateState(t, "1.0.0")
				if err := record(statePath); err != nil {
					t.Fatal(err)
				}
				status := func(current string) string {
					daemon := runningDaemonEvidence{running: true, startedAt: time.Now().Add(-time.Hour)}
					return automaticUpdateStatus(statePath, true, current, tt.goos, tt.method, daemon, time.Now())
				}
				if got := status("1.0.0"); !strings.HasPrefix(got, "skipped: ") {
					t.Errorf("status of a release = %q, want its skipped row", got)
				}
				for _, current := range []string{"dev", "abc1234", "v1.0.0-3-gabc1234", "1.0.0-SNAPSHOT-30f8a53"} {
					if got := status(current); got != "" {
						t.Errorf("status of %s = %q, want no row", current, got)
					}
				}
			})
		}
	}
}
