package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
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

// landingRunner is an installer that exits 0 and puts version on disk. A
// non-nil check replaces what the next version check answers.
type landingRunner struct {
	recordingUpdateRunner
	t       *testing.T
	version string
	check   func(context.Context) (string, error)
}

func (r *landingRunner) Run(ctx context.Context, command updatepkg.Command, in io.Reader, out, errOut io.Writer) error {
	stubNextDaemonVersion(r.t, r.version)
	if r.check != nil {
		nextDaemonVersion = r.check
	}
	return r.recordingUpdateRunner.Run(ctx, command, in, out, errOut)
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
			r := newUpdateRestart("linux")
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

// A config reload is a moment only for an armed restart on an idle daemon.
func TestConfigReloadIsARestartMomentOnlyWhenIdle(t *testing.T) {
	(*updateRestart)(nil).configReloaded() // Windows

	idle, tool := detector.Detection{None: true}, detected("claude")
	for name, tt := range map[string]struct {
		target     string
		detections []detector.Detection
		want       bool
	}{
		"idle":             {"v1.1.0", []detector.Detection{idle}, true},
		"tool open":        {"v1.1.0", []detector.Detection{tool}, false},
		"tool just opened": {"v1.1.0", []detector.Detection{idle, tool}, false},
		"no detection yet": {"v1.1.0", nil, false},
		"nothing armed":    {"", []detector.Detection{idle}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newUpdateRestart("linux")
			r.arm(tt.target)
			for _, d := range tt.detections {
				r.observe(d)
			}
			hasMoment(r) // refused by the config
			r.configReloaded()
			r.configReloaded()
			if got := hasMoment(r); got != tt.want {
				t.Fatalf("restart moment = %t, want %t", got, tt.want)
			}
			if hasMoment(r) {
				t.Fatal("two reloads left two moments")
			}
			if tt.target != "" {
				r.observe(idle)
				if !hasMoment(r) {
					t.Fatal("no moment once the tool closed")
				}
			}
		})
	}
}

// However often auto_update is toggled, a refused restart is tried at most once
// per reload, never happens while the setting is off, and happens once when it
// ends up on, also if an even newer release is on disk by then.
func TestTogglingAutoUpdateRestartsAtMostOnce(t *testing.T) {
	for _, endsOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("ends on %t", endsOn), func(t *testing.T) {
			checker := updatepkg.NewChecker(fixedReleaseSource("v1.0.0"), isolateUpdateState(t, "1.2.0")) // nothing to install
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var on atomic.Bool
			var reads, restarts atomic.Int32
			r := newUpdateRestart("linux")
			r.stopRun = func(error) { restarts.Add(1) }
			r.observe(detector.Detection{None: true})
			r.arm("v1.1.0")
			done := make(chan struct{})
			go func() {
				defer close(done)
				runPeriodicAutomaticUpdate(ctx, func() (config.Config, error) {
					reads.Add(1)
					return autoUpdateConfig(on.Load())()
				}, "1.0.0", checker, &recordingUpdateRunner{}, time.Hour, r)
			}()
			const offReloads = 200
			for i := 0; i < offReloads; i++ {
				r.configReloaded()
				time.Sleep(50 * time.Microsecond)
			}
			// The second read has to wait for the first refresh, which writes files (#1004).
			eventually(t, "a second config read", func() bool { return reads.Load() >= 2 })
			time.Sleep(100 * time.Millisecond) // a loop would keep reading
			if got := reads.Load(); got < 2 || got > offReloads+2 {
				t.Fatalf("config read %d times for %d reloads", got, offReloads)
			}
			if restarts.Load() != 0 {
				t.Fatal("restarted with auto_update off")
			}
			if endsOn {
				for i := 0; i < 101; i++ { // on, off, ..., on
					on.Store(i%2 == 0)
					r.configReloaded()
				}
			} else {
				cancel()
			}
			waitForStop(t, done)
			r.configReloaded()
			want := int32(0)
			if endsOn {
				want = 1
			}
			if got := restarts.Load(); got != want {
				t.Fatalf("%d restarts, want %d", got, want)
			}
		})
	}
}

// A daemon started by hand while a restart was pending is already the new
// version: it clears the record and a reload does not restart it.
func TestManualRestartClearsThePendingOne(t *testing.T) {
	statePath := isolateUpdateState(t, "1.1.0")
	if err := updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := updatepkg.MarkAutomaticUpdateRestartPending(statePath, "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	r := newUpdateRestart("linux")
	r.observe(detector.Detection{None: true})
	checker := updatepkg.NewChecker(fixedReleaseSource("v1.1.0"), statePath)
	runPeriodicAutomaticUpdate(context.Background(), autoUpdateConfig(true), "1.1.0", checker, &recordingUpdateRunner{}, 0, r)
	r.configReloaded()
	if hasMoment(r) {
		t.Fatal("the new version would restart itself")
	}
	if attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath); ok {
		t.Fatalf("the pending restart is still recorded: %+v", attempt)
	}
}

// The run loop calls observe, so it must return even when nobody is listening,
// as during a five-minute install.
func TestRestartObserveNeverBlocks(t *testing.T) {
	r := newUpdateRestart("linux")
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
	statePath := isolateUpdateState(t, "1.0.0")
	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCtx, stopRun := context.WithCancelCause(timeout)
	defer stopRun(nil)
	r := newUpdateRestart("linux")
	r.stopRun = stopRun
	r.observe(detector.Detection{None: true})

	runner := &landingRunner{t: t, version: "1.1.0"}
	runPeriodicAutomaticUpdate(runCtx, autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.1.0"}, runner, time.Hour, r)

	if !errors.Is(context.Cause(runCtx), errRestartForUpdate) {
		t.Fatalf("run loop cause = %v, want a restart", context.Cause(runCtx))
	}
	last, ok := updatepkg.ReadLastUpdate(statePath)
	if !ok || last.Previous != "1.0.0" || last.Version != "1.1.0" {
		t.Fatalf("last update = %+v, %t", last, ok)
	}
}

// slowInstall installs v1.2.0, and during runs in the middle of it.
type slowInstall struct {
	during func()
	fails  bool
}

func (s slowInstall) Run(context.Context, updatepkg.Command, io.Reader, io.Writer, io.Writer) error {
	s.during()
	if s.fails {
		return errors.New("install failed")
	}
	nextDaemonVersion = func(context.Context) (string, error) { return "1.2.0", nil }
	return nil
}

// A restart moment from the middle of an install is not acted on once a tool is
// in use, and the next one still restarts, once (issue #867).
func TestMomentDuringAnInstallIsNotUsedLater(t *testing.T) {
	idle, claude, codex := detector.Detection{None: true}, detected("claude"), detected("codex")
	for name, tt := range map[string]struct {
		during []detector.Detection
		reload bool // a config reload after the first of them
		fails  bool
		atOnce bool // the restart follows the install
		next   detector.Detection
	}{
		"another tool opens, then closes":      {during: []detector.Detection{codex}, next: idle},
		"another tool opens, then another":     {during: []detector.Detection{codex}, next: claude},
		"closes and another opens":             {during: []detector.Detection{idle, codex}, next: idle},
		"closes, reload, another opens":        {during: []detector.Detection{idle, codex}, reload: true, next: idle},
		"another tool opens, install fails":    {during: []detector.Detection{codex}, fails: true, next: idle},
		"closes and stays closed":              {during: []detector.Detection{idle}, atOnce: true},
		"another opens and closes":             {during: []detector.Detection{codex, idle}, atOnce: true},
		"closes and install fails, stays idle": {during: []detector.Detection{idle}, fails: true, atOnce: true},
	} {
		t.Run(name, func(t *testing.T) {
			isolateUpdateState(t, "1.1.0")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r := newUpdateRestart("linux")
			restarted := make(chan struct{}, 2)
			r.stopRun = func(error) { restarted <- struct{}{} }
			r.observe(claude)
			r.arm("v1.1.0")
			observed := make(chan struct{})
			runner := slowInstall{fails: tt.fails, during: func() {
				defer close(observed)
				for i, d := range tt.during {
					r.observe(d)
					if i == 0 && tt.reload {
						r.configReloaded()
					}
				}
			}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				runPeriodicAutomaticUpdate(ctx, autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.2.0"}, runner, time.Hour, r)
			}()
			if !tt.atOnce {
				select {
				case <-observed:
				case <-done:
					t.Fatal("loop ended without an install")
				}
				// The buffer holds one moment. The first send fits once the loop has
				// taken the one from the install, the second once it was refused.
				for range 2 {
					select {
					case r.moment <- struct{}{}:
					case <-done:
						t.Fatalf("loop ended with %d restarts while codex was in use", len(restarted))
					}
				}
				r.observe(tt.next)
			}
			waitForStop(t, done)
			if ctx.Err() != nil || len(restarted) != 1 {
				t.Fatalf("%d restarts, %v; want one", len(restarted), ctx.Err())
			}
		})
	}
}

// What changes while `termp --version` runs counts too (issue #867).
func TestRestartChecksAgainAfterTheVersionCheck(t *testing.T) {
	idle := detector.Detection{None: true}
	for name, tt := range map[string]struct {
		during func(r *updateRestart, on *atomic.Bool)
		want   bool
	}{
		"nothing":                {func(*updateRestart, *atomic.Bool) {}, true},
		"auto_update turned off": {func(_ *updateRestart, on *atomic.Bool) { on.Store(false) }, false},
		"a tool just opened": {func(r *updateRestart, _ *atomic.Bool) {
			r.observe(detected("codex"))
			time.Sleep(300 * time.Millisecond) // a normal check
		}, true},
		"a tool opened earlier": {func(r *updateRestart, _ *atomic.Bool) {
			r.observe(detected("codex"))
			time.Sleep(2500 * time.Millisecond)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			isolateUpdateState(t, "1.1.0")
			var on atomic.Bool
			on.Store(true)
			currentConfig := func() (config.Config, error) { return autoUpdateConfig(on.Load())() }
			r := newUpdateRestart("linux")
			restarts := 0
			r.stopRun = func(error) { restarts++ }
			r.observe(idle)
			r.arm("v1.1.0")
			nextDaemonVersion = func(context.Context) (string, error) { tt.during(r, &on); return "1.1.0", nil }
			if got := r.approve(context.Background(), currentConfig); got != tt.want || (restarts == 1) != tt.want {
				t.Fatalf("approved = %t with %d restarts, want %t", got, restarts, tt.want)
			}
			if tt.want {
				return
			}
			// Still armed for the next moment.
			on.Store(true)
			nextDaemonVersion = func(context.Context) (string, error) { return "1.1.0", nil }
			hasMoment(r)
			r.observe(idle)
			if !hasMoment(r) || !r.approve(context.Background(), currentConfig) || restarts != 1 {
				t.Fatalf("%d restarts at the next idle moment, want one", restarts)
			}
		})
	}
}

func TestRefusedRestartRunsNoVersionCheck(t *testing.T) {
	isolateUpdateState(t, "1.1.0")
	nextDaemonVersion = func(context.Context) (string, error) {
		t.Error("the new binary was run")
		return "1.1.0", nil
	}
	for _, tt := range []struct {
		detection detector.Detection
		on        bool
	}{{detected("claude"), true}, {detector.Detection{None: true}, false}} {
		r := newUpdateRestart("linux")
		r.stopRun = func(error) { t.Error("restarted") }
		r.observe(tt.detection)
		r.arm("v1.1.0")
		if r.approve(context.Background(), autoUpdateConfig(tt.on)) {
			t.Errorf("approved with auto_update %t, idle %t", tt.on, tt.detection.None)
		}
	}
}

func TestRestartNeedsAutoUpdateAtTheMoment(t *testing.T) {
	isolateUpdateState(t, "1.1.0")
	r := newUpdateRestart("linux")
	r.stopRun = func(error) { t.Fatal("restarted with auto_update off") }
	r.observe(detector.Detection{None: true})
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
	r := newUpdateRestart("linux")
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

// startedDaemon is what one simulated daemon process did.
type startedDaemon struct{ installs, restarts int }

// runSimulatedDaemon is a new idle 1.0.0 daemon that refreshes at least 20
// times, unless a restart ends it first.
func runSimulatedDaemon(t *testing.T, runner *landingRunner) startedDaemon {
	t.Helper()
	before := runner.calls
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newUpdateRestart("linux")
	restarts := 0
	r.stopRun = func(error) { restarts++; cancel() }
	r.observe(detector.Detection{None: true})
	checker := newSignallingChecker("v1.1.0")
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPeriodicAutomaticUpdate(ctx, autoUpdateConfig(true), "1.0.0", checker, runner, time.Millisecond, r)
	}()
	for i := 0; i < 20 && ctx.Err() == nil; i++ {
		select {
		case <-checker.seen:
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the daemon stopped refreshing")
		}
	}
	cancel()
	waitForStop(t, done)
	return startedDaemon{installs: runner.calls - before, restarts: restarts}
}

// An installer that exits 0 without a confirmed new binary is a failed install:
// one run per daemon start, no restart, and it recovers once it works (#760).
func TestUnconfirmedInstallIsRetriedOncePerDaemonStart(t *testing.T) {
	for name, tt := range map[string]struct {
		check  func(context.Context) (string, error)
		reason string
	}{
		"binary unchanged": {func(context.Context) (string, error) { return "1.0.0", nil }, "the binary on disk is still 1.0.0"},
		"check times out":  {func(context.Context) (string, error) { return "", context.DeadlineExceeded }, "could not be confirmed: context deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			statePath := isolateUpdateState(t, "1.0.0")
			runner := &landingRunner{t: t, check: tt.check}
			for i := 0; i < 25; i++ {
				if got, want := runSimulatedDaemon(t, runner), (startedDaemon{installs: 1}); got != want {
					t.Fatalf("daemon start %d: %+v, want %+v", i, got, want)
				}
				attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
				if !ok || !strings.Contains(attempt.Error, tt.reason) {
					t.Fatalf("recorded attempt = %+v, want the reason %q", attempt, tt.reason)
				}
			}
			if _, ok := updatepkg.ReadLastUpdate(statePath); ok {
				t.Fatal("an install that was not confirmed was recorded as an update")
			}

			runner.check, runner.version = nil, "1.1.0"
			if got, want := runSimulatedDaemon(t, runner), (startedDaemon{installs: 1, restarts: 1}); got != want {
				t.Fatalf("the release became installable: %+v, want %+v", got, want)
			}
		})
	}
}

// A daemon stopped while it checks the new binary must not leave a success, and
// a failed exec must keep its guard.
func TestOnlyAConfirmedReleaseSurvivesAsInstalled(t *testing.T) {
	statePath := isolateUpdateState(t, "1.0.0")
	if err := updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", time.Now(), errUnconfirmedUpdate); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if confirmAutomaticUpdate(stopped, "1.0.0", "v1.1.0") || installedReleases(statePath)["v1.1.0"] {
		t.Fatal("an unconfirmed release counts as installed")
	}
	recordUnappliedUpdate("v1.1.0", errors.New("exec refused"), true)
	if !installedReleases(statePath)["v1.1.0"] {
		t.Fatal("a confirmed release would be installed again")
	}
}

// Each pass is a new daemon process that still reports the old version even
// though the installer did put the release on disk.
func TestRestartedDaemonDoesNotInstallAgain(t *testing.T) {
	statePath := isolateUpdateState(t, "1.0.0")
	runner := &landingRunner{t: t, version: "1.1.0"}
	if got, want := runSimulatedDaemon(t, runner), (startedDaemon{installs: 1, restarts: 1}); got != want {
		t.Fatalf("first daemon: %+v, want %+v", got, want)
	}
	for i := 0; i < 25; i++ {
		if got := runSimulatedDaemon(t, runner); got != (startedDaemon{}) {
			t.Fatalf("daemon start %d after the restart: %+v, want nothing", i, got)
		}
	}
	if _, ok := updatepkg.ReadLastUpdate(statePath); !ok {
		t.Fatal("no last update recorded")
	}
}

// inheritReplacedPID gives this process the marker a process started with env
// would read: the first entry, as os.Getenv resolves duplicates.
func inheritReplacedPID(t *testing.T, env []string) {
	t.Helper()
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, replacedPIDEnv+"="); ok {
			t.Setenv(replacedPIDEnv, value)
			return
		}
	}
	t.Error("the new process got no " + replacedPIDEnv)
}

func TestReplaceDaemonHandsOverThePIDFile(t *testing.T) {
	oldExec := execDaemon
	t.Cleanup(func() { execDaemon = oldExec })
	pidPath := filepath.Join(t.TempDir(), "termp.pid")
	if err := writePID(pidPath, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	// Without the marker, a file naming a live process still blocks a start.
	dropReplacedPIDFile(pidPath)
	if owner, err := readPID(pidPath); err != nil || owner != os.Getpid() {
		t.Fatalf("PID file dropped without a restart: %d, %v", owner, err)
	}

	execDaemon = func(path string, argv, env []string) error {
		if !filepath.IsAbs(path) || argv[0] != path || strings.Join(argv[1:], " ") != strings.Join(os.Args[1:], " ") {
			t.Errorf("exec %q %q, want the same arguments at an absolute path", path, argv)
		}
		if owner, err := readPID(pidPath); err != nil || owner != os.Getpid() {
			t.Errorf("PID file at exec = %d, %v; want it still held", owner, err)
		}
		inheritReplacedPID(t, env)
		return errors.New("exec refused")
	}
	if err := replaceDaemon(pidPath); err == nil || !strings.Contains(err.Error(), "exec refused") {
		t.Fatalf("replaceDaemon() = %v", err)
	}
	dropReplacedPIDFile(pidPath)
	if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the new process kept its old PID file: %v", err)
	}
	if value, ok := os.LookupEnv(replacedPIDEnv); ok {
		t.Errorf("%s=%s would reach child processes", replacedPIDEnv, value)
	}
}

// A termp that appears on PATH, or in the working folder, after the start must
// not be the one an update restarts into (issue #827).
func TestRestartRunsTheTermpResolvedAtStart(t *testing.T) {
	name := "termp"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, invoked := range []string{"termp", "." + string(filepath.Separator) + name} {
		t.Run(invoked, func(t *testing.T) {
			withTermpConfigHome(t)
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			started, other := t.TempDir(), t.TempDir()
			for _, dir := range []string{started, other} {
				if err := os.WriteFile(filepath.Join(dir, name), nil, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if runtime.GOOS != "windows" {
				// Like Homebrew: the link must be kept, not the versioned file.
				link, versioned := filepath.Join(started, name), filepath.Join(started, "termp-1.0.0")
				if err := errors.Join(os.Rename(link, versioned), os.Symlink(versioned, link)); err != nil {
					t.Fatal(err)
				}
			}
			oldArgs, oldExec := os.Args, execDaemon
			t.Cleanup(func() { os.Args, execDaemon = oldArgs, oldExec })
			os.Args = []string{invoked, "start"}
			var restarted string
			execDaemon = func(path string, _, _ []string) error {
				restarted = path
				return errors.New("exec refused")
			}

			t.Setenv("PATH", started)
			t.Chdir(started)
			// This process owns the PID file, so start resolves and then stops here.
			if err := writePID(pidFilePath(), os.Getpid()); err != nil {
				t.Fatal(err)
			}
			if _, err := captureStdout(t, func() error { return start(nil) }); err == nil || !strings.Contains(err.Error(), "already running") {
				t.Fatalf("start() = %v, want already running", err)
			}

			t.Setenv("PATH", other+string(os.PathListSeparator)+started)
			t.Chdir(other)
			if err := replaceDaemon(pidFilePath()); err == nil || !strings.Contains(err.Error(), "exec refused") {
				t.Fatalf("replaceDaemon() = %v", err)
			}
			if want := filepath.Join(started, name); restarted != want {
				t.Errorf("restarted into %s, want %s", restarted, want)
			}
		})
	}
}

// A marker inherited from an unrelated process names another PID (issue #826).
func TestStaleReplacedPIDDoesNotBlockTheRestartedDaemon(t *testing.T) {
	oldExec := execDaemon
	t.Cleanup(func() { execDaemon = oldExec })
	pidPath := filepath.Join(t.TempDir(), "termp.pid")
	if err := writePID(pidPath, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	t.Setenv(replacedPIDEnv, strconv.Itoa(os.Getppid()))
	execDaemon = func(_ string, _, env []string) error {
		inheritReplacedPID(t, env)
		return errors.New("exec refused")
	}
	if err := replaceDaemon(pidPath); err == nil || !strings.Contains(err.Error(), "exec refused") {
		t.Fatalf("replaceDaemon() = %v", err)
	}
	dropReplacedPIDFile(pidPath)
	if record := knownPIDFileDaemon(t, pidPath); record.PID != 0 {
		t.Fatalf("the restarted daemon would refuse to start: %v", daemonAlreadyRunningError(record, ""))
	}
}

// knownPIDFileDaemon is the live-daemon check start makes after
// dropReplacedPIDFile, with every process taken for a live termp.
func knownPIDFileDaemon(t *testing.T, pidPath string) daemonPIDRecord {
	t.Helper()
	return knownDaemonRecord(pidPath, filepath.Join(t.TempDir(), "discord.json"),
		func(int) bool { return true }, func(int, string) bool { return true })
}

// The marker is consumed whatever it says, and no value of it gets a start past
// a live daemon: not even this process's own PID, which a stale marker can name
// once the PID is reused.
func TestReplacedPIDIsConsumedOnceAndNeverFreesALiveDaemonsPIDFile(t *testing.T) {
	self, other := os.Getpid(), os.Getppid()
	for name, tt := range map[string]struct {
		marker, owner int
		kept          bool
	}{
		"restart":                             {self, self, false},
		"stale marker, own PID file":          {other, self, true},
		"stale marker names the live daemon":  {other, other, true},
		"stale marker matches the reused PID": {self, other, true},
	} {
		t.Run(name, func(t *testing.T) {
			pidPath := filepath.Join(t.TempDir(), "termp.pid")
			if err := writePID(pidPath, tt.owner); err != nil {
				t.Fatal(err)
			}
			t.Setenv(replacedPIDEnv, strconv.Itoa(tt.marker))
			dropReplacedPIDFile(pidPath)
			want := 0
			if tt.kept {
				want = tt.owner
			}
			if got := knownPIDFileDaemon(t, pidPath).PID; got != want {
				t.Errorf("live-daemon check found pid %d, want %d", got, want)
			}
			if value, ok := os.LookupEnv(replacedPIDEnv); ok {
				t.Errorf("%s=%s would reach child processes", replacedPIDEnv, value)
			}
		})
	}
}

// Windows gets no updateRestart: the update is installed and the loop goes on.
func TestWindowsNeverRestarts(t *testing.T) {
	r := newUpdateRestart("windows")
	if r != nil {
		t.Fatal("Windows got an updateRestart")
	}
	isolateUpdateState(t, "1.0.0")
	runner := &landingRunner{t: t, version: "1.1.0"}
	checker := newSignallingChecker("v1.1.0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPeriodicAutomaticUpdate(ctx, autoUpdateConfig(true), "1.0.0", checker, runner, time.Millisecond, r)
	}()
	r.observe(detector.Detection{None: true})
	checker.waitForRefreshes(t, 4)
	cancel()
	waitForStop(t, done)
	if runner.calls != 1 {
		t.Fatalf("installer ran %d times, want 1", runner.calls)
	}
}

// `termp update` put the release on disk while an older daemon runs: the daemon
// moves onto it without installing it again or moving the recorded time.
func TestDaemonDoesNotReinstallAManualUpdate(t *testing.T) {
	statePath := isolateUpdateState(t, "1.1.0")
	want := updatepkg.LastUpdate{Previous: "1.0.0", Version: "1.1.0", UpdatedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Second)}
	if err := updatepkg.RecordLastUpdate(statePath, want); err != nil {
		t.Fatal(err)
	}
	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCtx, stopRun := context.WithCancelCause(timeout)
	defer stopRun(nil)
	r := newUpdateRestart("linux")
	r.stopRun = stopRun
	r.observe(detector.Detection{None: true})
	runner := &recordingUpdateRunner{}
	runPeriodicAutomaticUpdate(runCtx, autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.1.0"}, runner, time.Hour, r)
	if !errors.Is(context.Cause(runCtx), errRestartForUpdate) || runner.calls != 0 {
		t.Fatalf("cause = %v after %d installs, want a restart and no install", context.Cause(runCtx), runner.calls)
	}
	if last, _ := updatepkg.ReadLastUpdate(statePath); !last.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("last update moved from %s to %s", want.UpdatedAt, last.UpdatedAt)
	}
}

type stubReconnector bool

func (s stubReconnector) Reconnect(context.Context, bool) (bool, error) { return bool(s), nil }

// A second run loop registers its writer while the control server may be
// reading the first one. The race detector checks the hand-over.
func TestDaemonControlAcceptsASecondRunLoop(t *testing.T) {
	control := newDaemonControl()
	control.setReconnector(stubReconnector(false))
	done := make(chan struct{})
	go func() {
		defer close(done)
		control.handle(context.Background(), controlRequest{Command: "connect"})
	}()
	control.setReconnector(stubReconnector(true))
	waitForStop(t, done)
	if got := control.handle(context.Background(), controlRequest{Command: "connect"}); got.Status != "already_connected" {
		t.Fatalf("control answered %+v, want the second run loop's writer", got)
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
	recordUnappliedUpdate("v1.1.0", errors.New("could not restart"), true)
	attempt, _ := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	for offset, want := range map[time.Duration]bool{-time.Minute: true, time.Minute: false} {
		daemon := runningDaemonEvidence{running: true, startedAt: attempt.AttemptedAt.Add(offset)}
		got := automaticUpdatePendingRestart(statePath, "1.1.0", daemon, time.Now())
		if strings.Contains(got, "still on the previous version") != want {
			t.Errorf("notice for a daemon started %s from the attempt = %q", offset, got)
		}
	}
}

// While one tool stays open, the daemon that installed an update is about to
// restart by itself, so status must not ask for it. A daemon without an
// updateRestart (Windows, or after a refused restart) never does (issue #763).
func TestStatusAsksForARestartOnlyWhenTheDaemonWillNotDoIt(t *testing.T) {
	statusLine := func(statePath string) string {
		daemon := runningDaemonEvidence{running: true, startedAt: time.Now().Add(-time.Hour)}
		return automaticUpdateStatus(statePath, true, "1.1.0", "linux", updatepkg.InstallGeneric, daemon, time.Now())
	}
	const byHand = `Run "termp stop" then "termp start" to finish updating.`
	for goos, automatic := range map[string]bool{"linux": true, "windows": false} {
		t.Run(goos, func(t *testing.T) {
			statePath := isolateUpdateState(t, "1.0.0")
			r := newUpdateRestart(goos)
			r.observe(detected("claude"))
			runner := &landingRunner{t: t, version: "1.1.0"}
			runPeriodicAutomaticUpdate(context.Background(), autoUpdateConfig(true), "1.0.0", &flagIgnoringChecker{latest: "v1.1.0"}, runner, 0, r)

			got := statusLine(statePath)
			if !strings.Contains(got, "installed v1.1.0") || strings.Contains(got, "by itself") != automatic || strings.Contains(got, byHand) == automatic {
				t.Errorf("status = %q, want an automatic restart = %t", got, automatic)
			}
			// With auto_update off the daemon does not switch, so nothing may say it does.
			daemon := runningDaemonEvidence{running: true, startedAt: time.Now().Add(-time.Hour)}
			if got := automaticUpdateStatus(statePath, false, "1.1.0", goos, updatepkg.InstallGeneric, daemon, time.Now()); got != "" {
				t.Errorf("status with auto_update off = %q, want no row", got)
			}

			recordUnappliedUpdate("v1.1.0", errors.New("exec refused"), true)
			if got := statusLine(statePath); !strings.Contains(got, byHand) {
				t.Errorf("status after a refused restart = %q, want the commands to run", got)
			}
		})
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

// An installer that exits 0 has not necessarily installed anything (issue #761).
func TestManualUpdateIsReportedOnlyWhenItLanded(t *testing.T) {
	notRunnable := errors.New("exec format error")
	for _, method := range []updatepkg.InstallMethod{updatepkg.InstallHomebrew, updatepkg.InstallGeneric} {
		if method == updatepkg.InstallGeneric && runtime.GOOS == "windows" {
			continue // never installs there
		}
		for _, tt := range []struct {
			name, onDisk string
			checkErr     error
			wantErr      string
		}{
			{name: "installed", onDisk: "1.1.0"},
			{name: "unchanged", onDisk: "1.0.0", wantErr: "the installer finished, but the binary on disk is still 1.0.0"},
			{name: "does not run", checkErr: notRunnable, wantErr: "the new binary could not be confirmed: exec format error"},
		} {
			t.Run(string(method)+"/"+tt.name, func(t *testing.T) {
				statePath := isolateUpdateState(t, tt.onDisk)
				nextDaemonVersion = func(context.Context) (string, error) { return tt.onDisk, tt.checkErr }
				checker := stubLatestChecker{result: updatepkg.Result{Latest: "v1.1.0", Method: method}}
				var out, stderr strings.Builder
				err := runUpdate(context.Background(), context.Background(), "1.0.0", checker, &recordingUpdateRunner{}, nil, &out, &stderr, daemonIsRunning)

				landed := tt.wantErr == ""
				if landed && err != nil || !landed && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				for _, line := range []string{"Updated termp from 1.0.0 to v1.1.0.", "termp stop"} {
					if strings.Contains(out.String(), line) != landed {
						t.Errorf("output has %q = %t, want %t:\n%s", line, !landed, landed, &out)
					}
				}
				if strings.Contains(stderr.String(), "retry") == landed {
					t.Errorf("retry hint = %q, landed = %t", &stderr, landed)
				}
				if last, ok := updatepkg.ReadLastUpdate(statePath); ok != landed {
					t.Errorf("last update = %+v, %t, want %t", last, ok, landed)
				}
			})
		}
	}
}

// Homebrew exits 0 and changes nothing while its copy of the tap is stale, so
// repeating the upgrade alone never helps (issue #789).
func TestHomebrewUpdateThatChangedNothingSaysToRefreshTheTap(t *testing.T) {
	const upgrade, refresh = "brew upgrade polter-dev/tap/termp", "brew update && brew upgrade polter-dev/tap/termp"
	notRunnable := errors.New("exec format error")
	for _, tt := range []struct {
		name               string
		method             updatepkg.InstallMethod
		runErr, checkErr   error
		wantRetry, wantRun string
	}{
		{"homebrew unchanged", updatepkg.InstallHomebrew, nil, nil, refresh, "`" + refresh + "`"},
		{"homebrew fails", updatepkg.InstallHomebrew, errors.New("exit status 1"), nil, upgrade, "`termp update` manually"},
		{"homebrew does not run", updatepkg.InstallHomebrew, nil, notRunnable, upgrade, "`termp update` manually"},
		{"go unchanged", updatepkg.InstallGo, nil, nil, updatepkg.GoCommand("v1.1.0"), "`termp update` manually"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			statePath := isolateUpdateState(t, "1.0.0")
			nextDaemonVersion = func(context.Context) (string, error) { return "1.0.0", tt.checkErr }
			checker := updatepkg.NewChecker(fixedReleaseSource("v1.1.0"), statePath)
			checker.DetectInstall = func() updatepkg.InstallMethod { return tt.method }
			runner := &recordingUpdateRunner{err: tt.runErr}
			oldChecker := releaseChecker
			t.Cleanup(func() { releaseChecker = oldChecker })
			releaseChecker = checker

			var out, stderr strings.Builder
			if err := runUpdate(context.Background(), context.Background(), "1.0.0", checker, runner, nil, &out, &stderr, noDaemonRunning); err == nil {
				t.Error("termp update reported success")
			}
			if want := "termp update: retry with: " + tt.wantRetry + "\n"; stderr.String() != want {
				t.Errorf("termp update hint = %q, want %q", &stderr, want)
			}

			target, installed := runAutomaticUpdate(context.Background(), config.Config{UpdateCheck: true, AutoUpdate: true}, "1.0.0", checker, runner)
			if installed {
				confirmAutomaticUpdate(context.Background(), "1.0.0", target)
			}
			// status passes InstallGeneric everywhere but on Windows.
			status := automaticUpdateStatus(statePath, true, "1.0.0", "linux", updatepkg.InstallGeneric, runningDaemonEvidence{}, time.Now())
			if !strings.HasPrefix(status, "failed for v1.1.0") || !strings.HasSuffix(status, "; run "+tt.wantRun) {
				t.Errorf("termp status = %q, want a failure ending in run %s", status, tt.wantRun)
			}
		})
	}
}

// packageRunner downloads a package whose checksum matches.
type packageRunner struct{ recordingUpdateRunner }

func (r *packageRunner) Run(ctx context.Context, command updatepkg.Command, in io.Reader, out, errOut io.Writer) error {
	if err := r.recordingUpdateRunner.Run(ctx, command, in, out, errOut); err != nil || !strings.Contains(strings.Join(command.Args, " "), "/checksums.txt") {
		return err
	}
	line := fmt.Sprintf("%x  termp_1.1.0_linux_%s.deb\n", sha256.Sum256([]byte("#!/bin/sh\n")), runtime.GOARCH)
	return os.WriteFile(command.Args[len(command.Args)-1], []byte(line), 0o600)
}

func TestManualSystemPackageUpdateIsReportedOnlyWhenItLanded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("system package updates run only on Linux")
	}
	for _, onDisk := range []string{"1.0.0", "1.1.0"} {
		statePath := isolateUpdateState(t, onDisk)
		checker := stubLatestChecker{result: updatepkg.Result{Latest: "v1.1.0", Method: updatepkg.InstallDebian}}
		var out, stderr strings.Builder
		err := runUpdate(context.Background(), context.Background(), "1.0.0", checker, &packageRunner{}, nil, &out, &stderr, nil)
		landed := onDisk == "1.1.0"
		last, recorded := updatepkg.ReadLastUpdate(statePath)
		if (err == nil) != landed || recorded != landed ||
			strings.Contains(out.String(), "Updated termp from") != landed || strings.Contains(out.String(), "To update:") == landed {
			t.Errorf("with %s on disk: error = %v, last update = %+v, %t\n%s%s", onDisk, err, last, recorded, &out, &stderr)
		}
	}
}
