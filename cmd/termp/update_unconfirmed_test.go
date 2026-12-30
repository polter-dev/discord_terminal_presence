package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

const unconfirmedReason = "the installer finished, but the new version has not been confirmed on disk"

// daemonEndedDuringConfirmation runs a 1.0.0 daemon that ends while it asks the
// new binary for its version, and returns how often it installed. A killed
// daemon leaves the state file exactly as it was during that check.
func daemonEndedDuringConfirmation(t *testing.T, statePath string, killed bool) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var during []byte
	runner := &landingRunner{t: t, check: func(ctx context.Context) (string, error) {
		during, _ = os.ReadFile(statePath)
		cancel()
		return "", ctx.Err()
	}}
	r := newUpdateRestart("linux")
	r.stopRun = func(error) { t.Error("restarted onto an unconfirmed release") }
	r.observe(detector.Detection{None: true})
	checker := updatepkg.NewChecker(fixedReleaseSource("v1.1.0"), statePath)
	checker.DetectInstall = func() updatepkg.InstallMethod { return updatepkg.InstallGo }
	runPeriodicAutomaticUpdate(ctx, autoUpdateConfig(true), "1.0.0", checker, runner, time.Hour, r)
	if killed {
		if err := os.WriteFile(statePath, during, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return runner.calls
}

// A daemon that ends before it has seen the release on disk must not leave a
// record that says it is there (issue #828).
func TestDaemonEndedDuringConfirmationIsNotAnUpdate(t *testing.T) {
	running := runningDaemonEvidence{running: true, startedAt: time.Now().Add(-time.Hour)}
	status := func(statePath, onDisk string, daemon runningDaemonEvidence) string {
		return automaticUpdateStatus(statePath, true, onDisk, "linux", updatepkg.InstallGo, daemon, time.Now())
	}
	for name, killed := range map[string]bool{"stopped": false, "killed": true} {
		setup := func(t *testing.T) (string, updatepkg.AutomaticUpdateAttempt) {
			statePath := isolateUpdateState(t, "1.0.0")
			if got := daemonEndedDuringConfirmation(t, statePath, killed); got != 1 {
				t.Fatalf("installer ran %d times, want 1", got)
			}
			attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
			if !ok || attempt.Error != unconfirmedReason || !attempt.Unapplied || attempt.Confirmed || attempt.RestartPending {
				t.Fatalf("record = %+v, %t, want an unconfirmed release", attempt, ok)
			}
			if _, ok := updatepkg.ReadLastUpdate(statePath); ok {
				t.Fatal("recorded as the last update")
			}
			return statePath, attempt
		}

		t.Run(name+", binary still old", func(t *testing.T) {
			statePath, _ := setup(t)
			for _, daemon := range []runningDaemonEvidence{running, {}} {
				got := status(statePath, "1.0.0", daemon)
				if !strings.HasPrefix(got, "failed for v1.1.0 at ") || !strings.HasSuffix(got, ": "+unconfirmedReason+"; run `termp update` manually") {
					t.Errorf("status = %q", got)
				}
			}
			for i := 0; i < 5; i++ {
				stubNextDaemonVersion(t, "1.0.0")
				if got := daemonEndedDuringConfirmation(t, statePath, killed); got != 1 {
					t.Fatalf("start %d installed %d times, want 1", i, got)
				}
			}
			stubNextDaemonVersion(t, "1.0.0")
			runner := &landingRunner{t: t, version: "1.1.0"}
			if got, want := runSimulatedDaemon(t, runner), (startedDaemon{installs: 1, restarts: 1}); got != want {
				t.Fatalf("next daemon: %+v, want %+v", got, want)
			}
			attempt, _ := updatepkg.ReadAutomaticUpdateAttempt(statePath)
			if last, ok := updatepkg.ReadLastUpdate(statePath); !ok || last.Version != "1.1.0" || attempt.Error != "" || !attempt.RestartPending {
				t.Fatalf("last update = %+v, record = %+v", last, attempt)
			}
		})

		t.Run(name+", binary new", func(t *testing.T) {
			statePath, attempt := setup(t)
			if got := status(statePath, "1.1.0", running); !strings.Contains(got, "installed v1.1.0") || !strings.Contains(got, `Run "termp stop"`) {
				t.Errorf("status during the check = %q", got)
			}
			if got := status(statePath, "1.1.0", runningDaemonEvidence{}); got != "" {
				t.Errorf("status with no daemon = %q, want no row", got)
			}
			nextStart := func() {
				checker := updatepkg.NewChecker(fixedReleaseSource("v1.1.0"), statePath)
				runner := &recordingUpdateRunner{}
				runPeriodicAutomaticUpdate(context.Background(), autoUpdateConfig(true), "1.1.0", checker, runner, 0, newUpdateRestart("linux"))
				if runner.calls != 0 {
					t.Fatal("installed a release that is already on disk")
				}
			}
			nextStart()
			nextStart()
			if left, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath); ok {
				t.Errorf("record not retired: %+v", left)
			}
			if last, ok := updatepkg.ReadLastUpdate(statePath); !ok || last.Version != "1.1.0" || !last.UpdatedAt.Equal(attempt.AttemptedAt) {
				t.Errorf("last update = %+v, %t, want 1.1.0 at the install time", last, ok)
			}
		})

		t.Run(name+", binary new under an old daemon", func(t *testing.T) {
			statePath, _ := setup(t)
			stubNextDaemonVersion(t, "1.1.0")
			if got, want := runSimulatedDaemon(t, &landingRunner{t: t, version: "1.1.0"}), (startedDaemon{restarts: 1}); got != want {
				t.Fatalf("next daemon: %+v, want %+v", got, want)
			}
			attempt, _ := updatepkg.ReadAutomaticUpdateAttempt(statePath)
			if last, ok := updatepkg.ReadLastUpdate(statePath); !ok || last.Version != "1.1.0" || attempt.Error != "" {
				t.Fatalf("last update = %+v, record = %+v", last, attempt)
			}
		})
	}
}

// The first `termp update` after such a stop already names the new version, and
// an unconfirmed attempt never replaces a later update or claims another version.
func TestUnconfirmedUpdateInLastUpdated(t *testing.T) {
	at := time.Date(2026, 12, 29, 18, 40, 0, 0, time.Local)
	for name, tt := range map[string]struct {
		running string
		last    *updatepkg.LastUpdate
		want    string
	}{
		"landed":                   {"1.1.0", nil, "Last updated: v1.1.0 on 2026-12-29 18:40\n"},
		"landed, older record":     {"1.1.0", &updatepkg.LastUpdate{Version: "1.0.0", UpdatedAt: at.Add(-time.Hour)}, "Last updated: v1.1.0 on 2026-12-29 18:40\n"},
		"landed, already recorded": {"1.1.0", &updatepkg.LastUpdate{Version: "1.1.0", UpdatedAt: at.Add(time.Minute)}, "Last updated: v1.1.0 on 2026-12-29 18:41\n"},
		"other version":            {"1.2.0", nil, ""},
		"did not land":             {"1.0.0", nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			statePath := isolateUpdateState(t, tt.running)
			if err := updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", at, unappliedUpdateError{errors.New(unconfirmedReason), false}); err != nil {
				t.Fatal(err)
			}
			if tt.last != nil {
				if err := updatepkg.RecordLastUpdate(statePath, *tt.last); err != nil {
					t.Fatal(err)
				}
			}
			oldChecker, oldVersion := releaseChecker, version
			t.Cleanup(func() { releaseChecker, version = oldChecker, oldVersion })
			// Nothing newer is offered, so the command cannot run an installer.
			releaseChecker, version = updatepkg.NewChecker(fixedReleaseSource("v"+tt.running), statePath), tt.running
			out, err := captureStdout(t, func() error { return updateCommand(nil) })
			if want := "You're already on the latest version (v" + tt.running + ").\n" + tt.want; err != nil || out != want {
				t.Fatalf("termp update = %q, %v; want %q", out, err, want)
			}
		})
	}
}

// What a daemon does with other records it can find, with 1.0.0 still on disk.
// Two starts, so a repeated install would show.
func TestRecordsFoundAtTheNextStart(t *testing.T) {
	for name, tt := range map[string]struct {
		record   string
		latest   string
		installs int
	}{
		"unconfirmed, then superseded": {`{"automatic_update":{"attempted_at":"2026-12-29T18:40:00Z","target_version":"v1.1.0","error":"` + unconfirmedReason + `","unapplied":true}}`, "v1.2.0", 1},
		"success from an older termp":  {`{"automatic_update":{"attempted_at":"2026-12-29T18:40:00Z","target_version":"v1.1.0"}}`, "v1.1.0", 0},
		"corrupt":                      {`{"automatic_update":`, "v1.1.0", 1},
	} {
		t.Run(name, func(t *testing.T) {
			statePath := isolateUpdateState(t, "1.0.0")
			if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath, []byte(tt.record), 0o600); err != nil {
				t.Fatal(err)
			}
			runner := &landingRunner{t: t, version: strings.TrimPrefix(tt.latest, "v")}
			for i := 0; i < 2; i++ {
				runPeriodicAutomaticUpdate(context.Background(), autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: tt.latest}, runner, 0, newUpdateRestart("linux"))
			}
			attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
			if runner.calls != tt.installs || !ok || attempt.Target != tt.latest || attempt.Error != "" {
				t.Fatalf("%d installs, want %d; record = %+v, %t", runner.calls, tt.installs, attempt, ok)
			}
			if last, ok := updatepkg.ReadLastUpdate(statePath); ok != (tt.installs == 1) || (ok && !updatepkg.SameVersion(last.Version, tt.latest)) {
				t.Errorf("last update = %+v, %t", last, ok)
			}
		})
	}
}
