package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// nextDaemonVersionTimeout is generous because macOS can scan a new binary the
// first time it runs. It never delays the run loop.
const nextDaemonVersionTimeout = 30 * time.Second

// restartChangeWindow is how long a change of featured tool counts as the start
// of its session. It only has to cover the --version check.
const restartChangeWindow = 2 * time.Second

var errRestartForUpdate = errors.New("restarting to finish an update")

// updateRestart holds an installed update until the daemon may move onto it:
// when no tool is detected, or when the featured tool changes (issue #686).
// A nil *updateRestart never restarts.
type updateRestart struct {
	stopRun context.CancelCauseFunc
	moment  chan struct{} // says to look; safeNow decides (issue #867)

	mu       sync.Mutex
	target   string    // installed release waiting for a restart, or ""
	seen     bool      // whether any detection has arrived yet
	featured string    // featured tool ID, or "" when no tool is detected
	changed  time.Time // when featured last changed, or zero once that is stale
}

// newUpdateRestart returns nil on Windows, which cannot replace a process in
// place.
func newUpdateRestart(goos string) *updateRestart {
	if goos == "windows" {
		return nil
	}
	return &updateRestart{moment: make(chan struct{}, 1)}
}

// observe is called by the run loop for every detection and never blocks.
func (r *updateRestart) observe(detection detector.Detection) {
	if r == nil {
		return
	}
	featured := ""
	if !detection.None {
		featured = detection.Tool.ID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := r.seen && featured != r.featured
	r.seen, r.featured = true, featured
	if changed {
		r.changed = time.Now()
	}
	if featured == "" || changed {
		r.signalLocked()
	}
}

// arm sets the installed release to move onto. Detections arrive only on
// change, so a daemon that is already idle gets its moment here.
func (r *updateRestart) arm(target string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.target = target
	r.signalIfIdleLocked()
}

// configReloaded is called by the run loop for every config it accepts. The
// config may have refused the last moment, and an idle daemon gets no other
// (issue #824).
func (r *updateRestart) configReloaded() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signalIfIdleLocked()
}

// refreshDone makes a tool change seen during an update refresh stale, because
// an install can take minutes. An idle daemon keeps its moment.
func (r *updateRestart) refreshDone() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changed = time.Time{}
}

// safeNow reports whether no tool is detected or the featured one just changed.
func (r *updateRestart) safeNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen && (r.featured == "" || time.Since(r.changed) < restartChangeWindow)
}

func (r *updateRestart) signalIfIdleLocked() {
	if r.seen && r.featured == "" {
		r.signalLocked()
	}
}

func (r *updateRestart) signalLocked() {
	if r.target == "" {
		return
	}
	select {
	case r.moment <- struct{}{}:
	default:
	}
}

func (r *updateRestart) moments() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.moment
}

func (r *updateRestart) pending() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.target
}

// approve runs at a restart moment, which may be an old one. It stops the run
// loop, and reports true, only if the moment is still safe, auto_update is still
// on and the binary is still the installed release. A restart refused by the
// moment or the config stays armed for the next moment.
func (r *updateRestart) approve(ctx context.Context, currentConfig func() (config.Config, error)) bool {
	target := r.pending()
	if target == "" {
		return false
	}
	allowed := func() bool {
		if cfg, err := currentConfig(); err != nil || !cfg.AutoUpdate {
			debugf("restart for %s skipped: auto_update is not on", target)
			return false
		}
		if !r.safeNow() {
			debugf("restart for %s skipped: a tool is in use", target)
			return false
		}
		return true
	}
	if !allowed() {
		return false
	}
	if _, err := checkNextDaemon(ctx, target); err != nil {
		if ctx.Err() == nil {
			recordUnappliedUpdate(target, err, false)
			r.arm("")
		}
		return false
	}
	if !allowed() { // the check can take seconds
		return false
	}
	r.stopRun(errRestartForUpdate)
	return true
}

// daemonExecutable returns the stable path an update restarts into. start pins
// it, because a later lookup could find another termp on PATH (issue #827).
var daemonExecutable = service.ResolveExecutable

func pinDaemonExecutable() {
	path, err := service.ResolveExecutable()
	daemonExecutable = func() (string, error) { return path, err }
}

// nextDaemonVersion asks the binary this process would restart into for its
// version. `--version` prints and exits without reading config or the network.
var nextDaemonVersion = func(ctx context.Context) (string, error) {
	path, err := daemonExecutable()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, nextDaemonVersionTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err() // instead of "signal: killed"
	}
	if err != nil {
		return "", fmt.Errorf("run %s --version: %w", path, err)
	}
	fields := strings.Fields(string(output))
	if len(fields) < 2 || fields[0] != "termp" {
		return "", fmt.Errorf("%s --version did not report a termp version", path)
	}
	return fields[1], nil
}

const unchangedBinary = "the installer finished, but the binary on disk is still "

// installerChangedNothing recognizes that reason in an error or in a recorded
// attempt, which keeps only the text.
func installerChangedNothing(reason string) bool {
	return strings.HasPrefix(reason, unchangedBinary)
}

// checkNextDaemon returns the version on disk, or an error unless it is target
// or newer: a package manager can install a release published after the check.
func checkNextDaemon(ctx context.Context, target string) (string, error) {
	installed, err := nextDaemonVersion(ctx)
	if err != nil {
		return "", fmt.Errorf("installed, but the new binary could not be confirmed: %w", err)
	}
	if !updatepkg.SameVersion(installed, target) && !updatepkg.IsNewer(target, installed) {
		return "", errors.New(unchangedBinary + installed)
	}
	return installed, nil
}

// confirmAutomaticUpdate checks what an exit code of 0 cannot say: that the
// release is on disk. It records the outcome either way.
func confirmAutomaticUpdate(ctx context.Context, previous, target string) bool {
	installed, err := checkNextDaemon(ctx, target)
	if err != nil {
		// On shutdown the unconfirmed record stays for the next daemon.
		if ctx.Err() == nil {
			recordUnappliedUpdate(target, err, false)
		}
		return false
	}
	// In this order, a daemon killed in between leaves nothing false.
	recordLastUpdate(previous, installed)
	if err := updatepkg.RecordAutomaticUpdateAttempt(updatepkg.DefaultCachePath(), target, time.Now(), nil); err != nil {
		debugf("automatic update success could not be recorded: %v", err)
	}
	return true
}

// errUnconfirmedUpdate is recorded from the moment the installer exits 0 until
// the release is seen on disk, so a daemon that ends in between, in any way,
// leaves an attempt the next one retries (issue #828).
var errUnconfirmedUpdate = unappliedUpdateError{errors.New("the installer finished, but the new version has not been confirmed on disk"), false}

// settleUnconfirmedUpdate completes the last-update record when such a daemon's
// release turns out to be on disk. The attempt itself is left alone.
func settleUnconfirmedUpdate(statePath, onDisk string) {
	attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	if !ok || attempt.Error != errUnconfirmedUpdate.Error() || !updatepkg.SameVersion(onDisk, attempt.Target) {
		return
	}
	if last, ok := updatepkg.ReadLastUpdate(statePath); ok && !last.UpdatedAt.Before(attempt.AttemptedAt) {
		return
	}
	// The previous version is not known here, and no command shows it.
	last := updatepkg.LastUpdate{Version: onDisk, UpdatedAt: attempt.AttemptedAt}
	if err := updatepkg.RecordLastUpdate(statePath, last); err != nil {
		debugf("last update could not be recorded: %v", err)
	}
}

// confirmManualUpdate is the same check for `termp update`, which shows the
// error to the user instead of recording it.
func confirmManualUpdate(ctx context.Context, previous, target string) error {
	installed, err := checkNextDaemon(ctx, target)
	if err != nil {
		return err
	}
	recordLastUpdate(previous, installed)
	return nil
}

func recordLastUpdate(previous, installed string) {
	last := updatepkg.LastUpdate{Previous: previous, Version: installed, UpdatedAt: time.Now()}
	if err := updatepkg.RecordLastUpdate(updatepkg.DefaultCachePath(), last); err != nil {
		debugf("last update could not be recorded: %v", err)
	}
}

type unappliedUpdateError struct {
	error
	confirmed bool
}

func (e unappliedUpdateError) AutomaticUpdateUnapplied() bool { return e.confirmed }

// recordUnappliedUpdate records why an installer that exited 0 did not lead to
// an update. confirmed reports whether the release was seen on disk.
func recordUnappliedUpdate(target string, err error, confirmed bool) {
	log.Print(terminaltext.SanitizeSingleLine(fmt.Sprintf("automatic update to %s not applied: %v", target, err)))
	if recordErr := updatepkg.RecordAutomaticUpdateAttempt(updatepkg.DefaultCachePath(), target, time.Now(), unappliedUpdateError{err, confirmed}); recordErr != nil {
		debugf("automatic update failure could not be recorded: %v", recordErr)
	}
}

// installedReleases seeds installOncePerTarget from disk, so the guard survives
// a restart: a release that is already on disk is not installed again, even when
// this daemon still reports an older version. One that was not confirmed on disk
// is retried like a failed install (issue #760).
func installedReleases(statePath string) map[string]bool {
	installed := map[string]bool{}
	if attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath); ok && (attempt.Error == "" || attempt.Confirmed) {
		installed[attempt.Target] = true
	}
	return installed
}

var execDaemon = syscall.Exec

// replacedPIDEnv tells the new process that the PID file naming its own PID is
// its own, from before the exec.
const replacedPIDEnv = "TERMP_REPLACED_PID"

// replaceDaemon runs the installed binary in place of this process with the
// same arguments. The PID does not change, so launchd, systemd and a terminal
// all see one daemon that never exited, and no second one ever exists.
//
// It returns only on failure. This process keeps the PID file until the new one
// has started, so a failure needs no recovery.
func replaceDaemon(pidPath string) error {
	path, err := daemonExecutable()
	if err != nil {
		return err
	}
	if owner, err := readPID(pidPath); err == nil && owner != os.Getpid() {
		return errors.New("the PID file belongs to another daemon")
	}
	return execDaemon(path, append([]string{path}, os.Args[1:]...), replacementEnv(os.Environ(), os.Getpid()))
}

// replacementEnv drops any inherited marker, because the new process would read
// the first one.
func replacementEnv(inherited []string, pid int) []string {
	env := slices.DeleteFunc(inherited, func(entry string) bool {
		return strings.HasPrefix(entry, replacedPIDEnv+"=")
	})
	return append(env, fmt.Sprintf("%s=%d", replacedPIDEnv, pid))
}

// dropReplacedPIDFile removes the PID file this process held before it replaced
// itself. Any other start leaves the file for the live-daemon check. The marker
// is unset either way, so no child process inherits it.
func dropReplacedPIDFile(pidPath string) {
	pid := os.Getpid()
	replaced := os.Getenv(replacedPIDEnv)
	_ = os.Unsetenv(replacedPIDEnv)
	if replaced != strconv.Itoa(pid) {
		return
	}
	if owner, info, err := readPIDRecord(pidPath); err == nil && owner == pid {
		if _, err := removePIDIfOwned(pidPath, pid, info); err != nil {
			log.Printf("could not release the PID file held before the restart: %v", err)
		}
	}
}
