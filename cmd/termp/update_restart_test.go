package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

func detected(id string) detector.Detection {
	return detector.Detection{Tool: registry.Tool{ID: id}}
}

func hasMoment(r *updateRestart) bool {
	select {
	case <-r.moments():
		return true
	default:
		return false
	}
}

// isolateUpdateState gives a test its own update cache and puts installed on
// disk as the version the next daemon would report.
func isolateUpdateState(t *testing.T, installed string) string {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("NO_UPDATE_CHECK", "")
	_ = os.Unsetenv("NO_UPDATE_CHECK")
	stubNextDaemonVersion(t, installed)
	return updatepkg.DefaultCachePath()
}

func stubNextDaemonVersion(t *testing.T, installed string) {
	t.Helper()
	old := nextDaemonVersion
	t.Cleanup(func() { nextDaemonVersion = old })
	nextDaemonVersion = func(context.Context) (string, error) { return installed, nil }
}

func autoUpdateConfig(on bool) func() (config.Config, error) {
	cfg := config.Default()
	cfg.UpdateCheck, cfg.AutoUpdate = true, on
	return staticConfig(cfg)
}

func TestRestartMoments(t *testing.T) {
	tool := detected("claude")
	moved := detected("claude")
	moved.Cwd = "/elsewhere"
	restarted := detected("claude")
	restarted.StartedAt = time.Unix(1, 0)
	joined := detected("claude")
	joined.Others = []registry.Tool{{ID: "vim"}}

	for _, tt := range []struct {
		name          string
		before, after []detector.Detection
		want          bool
	}{
		{name: "already idle when the install finishes", before: []detector.Detection{{None: true}}, want: true},
		{name: "becomes idle", before: []detector.Detection{tool}, after: []detector.Detection{{None: true}}, want: true},
		{name: "featured tool changes", before: []detector.Detection{tool}, after: []detector.Detection{detected("codex")}, want: true},
		{name: "first detection is idle", after: []detector.Detection{{None: true}}, want: true},
		{name: "first detection is a tool", after: []detector.Detection{tool}},
		{name: "no detection yet"},
		{name: "same tool still running", before: []detector.Detection{tool}},
		{name: "folder, start time and secondary tools change", before: []detector.Detection{tool}, after: []detector.Detection{moved, restarted, joined}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newUpdateRestart()
			for _, d := range tt.before {
				r.observe(d)
			}
			if hasMoment(r) {
				t.Fatal("restart moment without an installed update")
			}
			r.arm("v1.1.0")
			for _, d := range tt.after {
				r.observe(d)
			}
			if got := hasMoment(r); got != tt.want {
				t.Fatalf("restart moment = %t, want %t", got, tt.want)
			}
		})
	}
}

// The run loop calls observe, so it must return even when nobody is listening,
// as during a five-minute install.
func TestRestartObserveNeverBlocks(t *testing.T) {
	r := newUpdateRestart()
	r.arm("v1.1.0")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			r.observe(detected("claude"))
			r.observe(detector.Detection{None: true})
		}
	}()
	waitForStop(t, done)
}

// An idle daemon installs, confirms, records the update and stops its run loop
// for the restart, all without a further detection.
func TestIdleDaemonRestartsAfterAutomaticInstall(t *testing.T) {
	statePath := isolateUpdateState(t, "1.1.0")
	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCtx, stopRun := context.WithCancelCause(timeout)
	defer stopRun(nil)
	r := newUpdateRestart()
	r.stopRun = stopRun
	r.observe(detector.Detection{None: true})

	runner := &recordingUpdateRunner{}
	runPeriodicAutomaticUpdate(runCtx, autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.1.0"}, runner, time.Hour, r)

	if !errors.Is(context.Cause(runCtx), errRestartForUpdate) {
		t.Fatalf("run loop cause = %v, want a restart", context.Cause(runCtx))
	}
	last, ok := updatepkg.ReadLastUpdate(statePath)
	if !ok || last.Previous != "1.0.0" || last.Version != "1.1.0" {
		t.Fatalf("last update = %+v, %t", last, ok)
	}
}

func TestRestartNeedsAutoUpdateAtTheMoment(t *testing.T) {
	isolateUpdateState(t, "1.1.0")
	r := newUpdateRestart()
	r.stopRun = func(error) { t.Fatal("restarted with auto_update off") }
	r.arm("v1.1.0")
	if r.approve(context.Background(), autoUpdateConfig(false)) {
		t.Fatal("approved with auto_update off")
	}
	unreadable := func() (config.Config, error) {
		cfg, _ := autoUpdateConfig(true)()
		return cfg, errors.New("unreadable")
	}
	if r.approve(context.Background(), unreadable) {
		t.Fatal("approved with an unreadable config")
	}
}

func TestRestartConfirmsTheBinaryFirst(t *testing.T) {
	statePath := isolateUpdateState(t, "1.0.0")
	r := newUpdateRestart()
	r.stopRun = func(error) { t.Fatal("restarted onto the wrong binary") }
	r.observe(detector.Detection{None: true})
	r.arm("v1.1.0")
	if r.approve(context.Background(), autoUpdateConfig(true)) {
		t.Fatal("approved a binary that is still 1.0.0")
	}
	attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	if !ok || !attempt.Unapplied || !strings.Contains(attempt.Error, "still 1.0.0") {
		t.Fatalf("recorded attempt = %+v, want the reason", attempt)
	}
	// Not retried in this process.
	stubNextDaemonVersion(t, "1.1.0")
	if r.approve(context.Background(), autoUpdateConfig(true)) {
		t.Fatal("retried after a failed confirmation")
	}
}

func TestCheckNextDaemonVersions(t *testing.T) {
	for installed, want := range map[string]bool{
		"1.1.0": true, "v1.1.0": true, "1.2.0": true, "1.0.0": false, "dev": false, "": false,
	} {
		stubNextDaemonVersion(t, installed)
		if _, err := checkNextDaemon(context.Background(), "v1.1.0"); (err == nil) != want {
			t.Errorf("checkNextDaemon with %q installed: err = %v, want ok = %t", installed, err, want)
		}
	}
}

// Each pass is a new daemon process that still reports the old version. The
// installer exits 0 every time, whether or not it put the release on disk.
func TestRestartedDaemonDoesNotInstallAgain(t *testing.T) {
	for _, onDisk := range []string{"1.0.0", "1.1.0"} {
		t.Run(onDisk+" on disk", func(t *testing.T) {
			statePath := isolateUpdateState(t, onDisk)
			runner := &recordingUpdateRunner{}
			for i := 0; i < 3; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				r := newUpdateRestart()
				restarts := 0
				r.stopRun = func(error) { restarts++; cancel() }
				r.observe(detector.Detection{None: true})
				done := make(chan struct{})
				checker := newSignallingChecker("v1.1.0")
				go func() {
					defer close(done)
					runPeriodicAutomaticUpdate(ctx, autoUpdateConfig(true), "1.0.0", checker, runner, time.Millisecond, r)
				}()
				if onDisk == "1.0.0" || i > 0 {
					checker.waitForRefreshes(t, 3)
					cancel()
				}
				waitForStop(t, done)
				cancel()
				if want := onDisk == "1.1.0" && i == 0; (restarts == 1) != want || restarts > 1 {
					t.Fatalf("daemon %d restarted %d times", i, restarts)
				}
			}
			if runner.calls != 1 {
				t.Fatalf("installer ran %d times across 3 daemons, want 1", runner.calls)
			}
			if _, ok := updatepkg.ReadLastUpdate(statePath); ok != (onDisk == "1.1.0") {
				t.Fatalf("last update recorded = %t with %s on disk", ok, onDisk)
			}
		})
	}
}

func TestReplaceDaemon(t *testing.T) {
	oldExec := execDaemon
	t.Cleanup(func() { execDaemon = oldExec })
	pidPath := filepath.Join(t.TempDir(), "termp.pid")
	pidInfo, err := writePIDOwned(pidPath, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	execDaemon = func(path string, argv, _ []string) error {
		calls++
		if !filepath.IsAbs(path) || argv[0] != path || strings.Join(argv[1:], " ") != strings.Join(os.Args[1:], " ") {
			t.Errorf("exec %q %q, want the same arguments at an absolute path", path, argv)
		}
		if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("PID file still present at exec: %v", err)
		}
		return errors.New("exec refused")
	}
	pidInfo, err = replaceDaemon(pidPath, pidInfo)
	if err == nil || !strings.Contains(err.Error(), "exec refused") || calls != 1 {
		t.Fatalf("replaceDaemon() error = %v after %d execs", err, calls)
	}
	// A failed exec leaves this daemon in charge, not zero daemons.
	if pid, err := readPID(pidPath); err != nil || pid != os.Getpid() || pidInfo == nil {
		t.Fatalf("PID file after a failed exec = %d, %v", pid, err)
	}

	// Another daemon owns the PID file: never start on top of it.
	if err := os.Remove(pidPath); err != nil {
		t.Fatal(err)
	}
	if err := writePID(pidPath, os.Getppid()); err != nil {
		t.Fatal(err)
	}
	if _, err := replaceDaemon(pidPath, pidInfo); err == nil || calls != 1 {
		t.Fatalf("replaceDaemon() over another owner = %v after %d execs", err, calls)
	}
}

func TestOwnDiscordStateIsNotAnotherDaemon(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "discord.json")
	oldLookup := lookupProcessStartTime
	t.Cleanup(func() { lookupProcessStartTime = oldLookup })
	lookupProcessStartTime = func(int) (uint64, error) { return 7, nil }
	yes := func(int) bool { return true }
	looks := func(int, string) bool { return true }
	for pid, want := range map[int]int{os.Getpid(): 0, os.Getppid(): os.Getppid()} {
		if err := writeDaemonDiscordState(statePath, daemonDiscordState{PID: pid, StartTime: 7, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if got := knownDaemonPID(filepath.Join(dir, "termp.pid"), statePath, yes, looks); got != want {
			t.Errorf("knownDaemonPID() with state for pid %d = %d, want %d", pid, got, want)
		}
	}
}

// A release that is on disk but could not be applied leaves today's reminder in
// place for the old daemon, and never for one that started afterwards (#606).
func TestStatusStillReportsAnUnappliedUpdate(t *testing.T) {
	statePath := isolateUpdateState(t, "1.1.0")
	recordUnappliedUpdate("v1.1.0", errors.New("could not restart"))
	attempt, _ := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	for offset, want := range map[time.Duration]bool{-time.Minute: true, time.Minute: false} {
		daemon := runningDaemonEvidence{running: true, startedAt: attempt.AttemptedAt.Add(offset)}
		got := automaticUpdatePendingRestart(statePath, "1.1.0", daemon, time.Now())
		if strings.Contains(got, "still on the previous version") != want {
			t.Errorf("notice for a daemon started %s from the attempt = %q", offset, got)
		}
	}
}

func TestUpdateCommandPrintsLastUpdate(t *testing.T) {
	statePath := isolateUpdateState(t, "0.1.5")
	oldChecker, oldVersion := releaseChecker, version
	t.Cleanup(func() { releaseChecker, version = oldChecker, oldVersion })
	releaseChecker, version = updatepkg.NewChecker(fixedReleaseSource("v0.1.5"), statePath), "0.1.5"

	const upToDate = "You're already on the latest version (v0.1.5).\n"
	out, err := captureStdout(t, func() error { return updateCommand(nil) })
	if err != nil || out != upToDate {
		t.Fatalf("termp update with no record = %q, %v", out, err)
	}

	at := time.Date(2026, 12, 29, 18, 40, 0, 0, time.Local)
	if err := updatepkg.RecordLastUpdate(statePath, updatepkg.LastUpdate{Previous: "0.1.4", Version: "0.1.5", UpdatedAt: at.UTC()}); err != nil {
		t.Fatal(err)
	}
	out, err = captureStdout(t, func() error { return updateCommand(nil) })
	if want := upToDate + "Last updated: v0.1.5 on 2026-12-29 18:40\n"; err != nil || out != want {
		t.Fatalf("termp update = %q, %v; want %q", out, err, want)
	}
}

type fixedReleaseSource string

func (s fixedReleaseSource) Latest(context.Context, string) (string, error) { return string(s), nil }

func TestManualUpdateIsRecordedOnlyWhenItLanded(t *testing.T) {
	for _, onDisk := range []string{"1.0.0", "1.1.0"} {
		statePath := isolateUpdateState(t, onDisk)
		checker := stubLatestChecker{result: updatepkg.Result{Latest: "v1.1.0", Method: updatepkg.InstallHomebrew}}
		var out, stderr strings.Builder
		if err := runUpdate(context.Background(), context.Background(), "1.0.0", checker, &recordingUpdateRunner{}, nil, &out, &stderr, nil); err != nil {
			t.Fatal(err)
		}
		if last, ok := updatepkg.ReadLastUpdate(statePath); ok != (onDisk == "1.1.0") {
			t.Errorf("with %s on disk, last update = %+v, %t", onDisk, last, ok)
		}
	}
}
