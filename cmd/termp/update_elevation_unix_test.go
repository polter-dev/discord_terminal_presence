//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
	"golang.org/x/sys/unix"
)

func stubGenericInstallDirAccess(t *testing.T, err error) {
	t.Helper()
	original := genericInstallDirAccess
	genericInstallDirAccess = func(string, uint32) error {
		return err
	}
	t.Cleanup(func() {
		genericInstallDirAccess = original
	})
}

func stubGenericUpdateInstallDir(t *testing.T, destination string, err error) {
	t.Helper()
	original := genericUpdateInstallDir
	genericUpdateInstallDir = func() (string, error) {
		return destination, err
	}
	t.Cleanup(func() {
		genericUpdateInstallDir = original
	})
}

func automaticGenericUpdateTestInputs(t *testing.T) (config.Config, *updatepkg.Checker, string) {
	t.Helper()
	cfg := config.Default()
	cfg.AutoUpdate = true
	statePath := filepath.Join(t.TempDir(), "update-check.json")
	checker := updatepkg.NewChecker(&staticReleaseSource{latest: "v1.1.0"}, statePath)
	checker.DetectInstall = func() updatepkg.InstallMethod { return updatepkg.InstallGeneric }
	return cfg, checker, statePath
}

func TestAutomaticGenericUpdateSkipsNonWritableDestination(t *testing.T) {
	const destination = "/system/bin"
	stubGenericUpdateInstallDir(t, destination, nil)
	stubGenericInstallDirAccess(t, unix.EACCES)
	cfg, checker, statePath := automaticGenericUpdateTestInputs(t)
	runner := &recordingUpdateRunner{}

	runAutomaticUpdateWithStatePath(context.Background(), cfg, "1.0.0", checker, runner, statePath)

	if runner.calls != 0 {
		t.Fatalf("non-writable destination ran updater %d times", runner.calls)
	}
	attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	if !ok || !attempt.Skipped || attempt.Target != "v1.1.0" {
		t.Fatalf("recorded attempt = (%+v, %t), want skipped v1.1.0 attempt", attempt, ok)
	}
	for _, want := range []string{destination, "not writable", "elevated permissions"} {
		if !strings.Contains(attempt.Error, want) {
			t.Fatalf("recorded skip %q missing %q", attempt.Error, want)
		}
	}
	status := automaticUpdateFailure(statePath, "1.0.0")
	for _, want := range []string{"skipped for v1.1.0", "elevated permissions", "run `termp update` manually"} {
		if !strings.Contains(status, want) {
			t.Fatalf("status update reason %q missing %q", status, want)
		}
	}
}

func TestAutomaticGenericUpdateSkipsInstallDirResolutionFailure(t *testing.T) {
	stubGenericUpdateInstallDir(t, "", errors.New("locate running executable: unavailable"))
	cfg, checker, statePath := automaticGenericUpdateTestInputs(t)
	runner := &recordingUpdateRunner{}

	runAutomaticUpdateWithStatePath(context.Background(), cfg, "1.0.0", checker, runner, statePath)

	if runner.calls != 0 {
		t.Fatalf("install-dir resolution failure ran updater %d times", runner.calls)
	}
	attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	if !ok || !attempt.Skipped || attempt.Target != "v1.1.0" {
		t.Fatalf("recorded attempt = (%+v, %t), want skipped v1.1.0 attempt", attempt, ok)
	}
	if !strings.Contains(attempt.Error, "locate running executable: unavailable") {
		t.Fatalf("recorded skip %q missing install-dir error", attempt.Error)
	}
	status := automaticUpdateFailure(statePath, "1.0.0")
	if !strings.Contains(status, "skipped for v1.1.0") {
		t.Fatalf("status update reason %q does not report a skip", status)
	}
}

func TestAutomaticGenericUpdateAttemptsWritableDestination(t *testing.T) {
	stubGenericUpdateInstallDir(t, t.TempDir(), nil)
	stubGenericInstallDirAccess(t, nil)
	cfg, checker, statePath := automaticGenericUpdateTestInputs(t)
	runner := &recordingUpdateRunner{}

	runAutomaticUpdateWithStatePath(context.Background(), cfg, "1.0.0", checker, runner, statePath)

	if runner.calls != 2 || runner.command.Name != "sh" {
		t.Fatalf("writable destination runner = (%d, %#v), want two calls ending in sh", runner.calls, runner.command)
	}
}

func TestAutomaticGenericUpdateSkipsOnNonEACCESUnwritableErrno(t *testing.T) {
	// A non-EACCES, non-ENOENT access(2) failure — EROFS is the realistic
	// case (a read-only mount) — used to fail open and let the updater run,
	// which would then hit install.sh's `[ -w "$bindir" ]` sudo branch for a
	// non-interactive automatic update (issue #495). It must skip like
	// EACCES does.
	const destination = "/mnt/readonly/termp"
	stubGenericUpdateInstallDir(t, destination, nil)
	stubGenericInstallDirAccess(t, unix.EROFS)
	cfg, checker, statePath := automaticGenericUpdateTestInputs(t)
	runner := &recordingUpdateRunner{}

	runAutomaticUpdateWithStatePath(context.Background(), cfg, "1.0.0", checker, runner, statePath)

	if runner.calls != 0 {
		t.Fatalf("EROFS destination ran updater %d times, want 0 (no sudo on an unattended update)", runner.calls)
	}
	attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath)
	if !ok || !attempt.Skipped || attempt.Target != "v1.1.0" {
		t.Fatalf("recorded attempt = (%+v, %t), want skipped v1.1.0 attempt", attempt, ok)
	}
	for _, want := range []string{destination, "not writable", "elevated permissions"} {
		if !strings.Contains(attempt.Error, want) {
			t.Fatalf("recorded skip %q missing %q", attempt.Error, want)
		}
	}
}

func TestAutomaticGenericUpdatePreflightFailsOpen(t *testing.T) {
	stubGenericUpdateInstallDir(t, filepath.Join(t.TempDir(), "missing"), nil)
	stubGenericInstallDirAccess(t, unix.ENOENT)
	cfg, checker, statePath := automaticGenericUpdateTestInputs(t)
	runner := &recordingUpdateRunner{}

	runAutomaticUpdateWithStatePath(context.Background(), cfg, "1.0.0", checker, runner, statePath)

	if runner.calls != 2 {
		t.Fatalf("indeterminate preflight ran updater %d times, want 2", runner.calls)
	}
}

func TestInteractiveGenericUpdateDoesNotRunElevationPreflight(t *testing.T) {
	t.Setenv("BINDIR", "/system/bin")
	stubNextDaemonVersion(t, "1.1.0")
	stubGenericInstallDirAccess(t, unix.EACCES)
	checker := stubLatestChecker{result: updatepkg.Result{
		Current: "1.0.0",
		Latest:  "v1.1.0",
		Method:  updatepkg.InstallGeneric,
	}}
	runner := &recordingUpdateRunner{}

	if err := runUpdate(context.Background(), context.Background(), "1.0.0", checker, runner, strings.NewReader("password\n"), io.Discard, io.Discard, noDaemonRunning); err != nil {
		t.Fatal(err)
	}
	if runner.calls != 2 || runner.command.Name != "sh" {
		t.Fatalf("interactive update runner = (%d, %#v), want two calls ending in sh", runner.calls, runner.command)
	}
}
