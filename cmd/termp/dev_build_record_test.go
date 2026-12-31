package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// A development build's daemon is never behind a release, which does not mean
// the release daemon's update is done: it removes only a record that the state
// file shows was installed (issue #956).
func TestDevelopmentDaemonKeepsAnUnfinishedUpdateRecord(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error  // what the release daemon recorded for v1.1.0
		last string // a release `termp update` installed later, or ""
		kept bool
	}{
		"failed":                       {errors.New("install failed"), "", true},
		"unconfirmed":                  {errUnconfirmedUpdate, "", true},
		"unapplied":                    {unappliedUpdateError{errors.New(unchangedBinary + "1.0.0"), false}, "", true},
		"skipped on Windows":           {automaticUpdatePlatformError{}, "", true},
		"skipped source build":         {automaticSourceBuildError{}, "", true},
		"skipped system package":       {automaticManagedPackageError{guidance: "install it"}, "", true},
		"failed, then an older update": {errors.New("install failed"), "1.0.5", true},
		"failed, then updated by hand": {errors.New("install failed"), "1.1.0", false},
		"installed":                    {nil, "", false},
		"installed, restart refused":   {unappliedUpdateError{errors.New("exec refused"), true}, "", false},
	} {
		for _, current := range []string{"dev", "abc1234", "v1.0.0-3-gabc1234", "v1.2.0-3-gabc1234", "1.0.0-SNAPSHOT-30f8a53"} {
			for _, updateCheck := range []bool{true, false} {
				for _, autoUpdate := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s/%s/update_check=%t/auto_update=%t", name, current, updateCheck, autoUpdate), func(t *testing.T) {
						statePath := isolateUpdateState(t, "1.0.0")
						// v1.1.0 is no longer the latest, which must not remove the record either.
						checker := updatepkg.NewChecker(fixedReleaseSource("v1.2.0"), statePath)
						checker.DetectInstall = func() updatepkg.InstallMethod { return updatepkg.InstallGo }
						if _, ok := checker.Refresh(context.Background(), "1.0.0", true); !ok {
							t.Fatal("no latest release cached")
						}
						if err := updatepkg.RecordAutomaticUpdateAttempt(statePath, "v1.1.0", time.Now(), tt.err); err != nil {
							t.Fatal(err)
						}
						if tt.last != "" {
							recordLastUpdate("1.0.0", tt.last)
						}
						written := time.Now().Add(-time.Hour).Truncate(time.Second)
						if err := os.Chtimes(statePath, written, written); err != nil {
							t.Fatal(err)
						}
						before, err := os.ReadFile(statePath)
						if err != nil {
							t.Fatal(err)
						}

						cfg := config.Default()
						cfg.UpdateCheck, cfg.AutoUpdate = updateCheck, autoUpdate
						runner := &recordingUpdateRunner{}
						for i := 0; i < 2; i++ {
							runPeriodicAutomaticUpdate(context.Background(), staticConfig(cfg), current, checker, runner, 0, newUpdateRestart("linux"))
						}

						if runner.calls != 0 {
							t.Errorf("a development build ran an installer %d times", runner.calls)
						}
						if !tt.kept && updateCheck {
							if left, ok := updatepkg.ReadAutomaticUpdateAttempt(statePath); ok {
								t.Errorf("record of a finished update is still there: %+v", left)
							}
							return
						}
						after, err := os.ReadFile(statePath)
						if err != nil {
							t.Fatal(err)
						}
						if string(after) != string(before) {
							t.Errorf("state file changed\nbefore: %s\nafter:  %s", before, after)
						}
						info, err := os.Stat(statePath)
						if err != nil {
							t.Fatal(err)
						}
						if !info.ModTime().Equal(written) {
							t.Errorf("state file was rewritten at %v", info.ModTime())
						}
						if tt.kept && automaticUpdateFailure(statePath, "1.0.0") == "" {
							t.Error("status of the release build has no failure row")
						}
					})
				}
			}
		}
	}
}
