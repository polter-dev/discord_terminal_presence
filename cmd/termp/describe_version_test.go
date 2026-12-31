package main

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// A `make build` binary past a release tag (issue #798) and any `make snapshot`
// binary (issue #933) must be left alone like a "dev" one, by the daemon and by
// `termp update`, however it was installed.
func TestDescribeStampedBuildIsNotUpdated(t *testing.T) {
	for _, current := range []string{
		"dev",
		"v0.1.3-3-gabc1234", // behind the latest release
		"v0.1.4-3-gabc1234", // ahead of it, though semver sorts it before v0.1.4
		"v0.1.4-dirty",
		"v0.1.4-3-gabc1234-dirty",
		"0.1.3-SNAPSHOT-30f8a53",
		"0.1.4-SNAPSHOT-30f8a53",
	} {
		for _, method := range []updatepkg.InstallMethod{updatepkg.InstallGeneric, updatepkg.InstallHomebrew, updatepkg.InstallGo, updatepkg.InstallScoop} {
			t.Run(current+"/"+string(method), func(t *testing.T) {
				statePath := isolateUpdateState(t, current)
				checker := updatepkg.NewChecker(fixedReleaseSource("v0.1.4"), statePath)
				checker.DetectInstall = func() updatepkg.InstallMethod { return method }
				cfg := config.Default()
				cfg.AutoUpdate = true
				runner := &recordingUpdateRunner{}

				// A generic install is refused earlier on Windows; Scoop is only there.
				goos := "linux"
				if method == updatepkg.InstallScoop {
					goos = "windows"
				}
				target, _ := runAutomaticUpdateWithStatePathForPlatform(t.Context(), cfg, current, checker, runner, statePath, goos)
				if target != "" || len(runner.commands) != 0 {
					t.Errorf("automatic update: target %q, commands %v; want none", target, runner.commands)
				}
				if attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath); ok {
					t.Errorf("automatic update recorded %+v; a dev build records nothing", attempt)
				}
				// Scoop's fixed "skipped" row does not depend on the version.
				if got := automaticUpdateStatus(statePath, true, current, goos, method, runningDaemonEvidence{}, time.Now()); got != "" && method != updatepkg.InstallScoop {
					t.Errorf("status row = %q, want none", got)
				}

				var stdout strings.Builder
				err := runUpdateForPlatform(t.Context(), t.Context(), current, checker, runner, nil, &stdout, io.Discard, nil, goos)
				want := `unable to check for updates: cannot update development build "` + current + `"`
				if current == "dev" {
					want = `unable to check for updates: cannot update unversioned build "dev"`
				}
				if err == nil || err.Error() != want {
					t.Errorf("termp update error = %v, want %s", err, want)
				}
				if stdout.Len() != 0 || len(runner.commands) != 0 {
					t.Errorf("termp update printed %q and ran %v; want neither", stdout.String(), runner.commands)
				}
			})
		}
	}
}
