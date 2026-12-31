//go:build unix

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Issue #929: an old dangling link at the lock path must not cost any user of
// the cache its result. Unix only, because the callers use the real clock and
// os.Chtimes, the portable way to age a file, follows links.
func TestCacheUsersTakeOverOldDanglingLockLink(t *testing.T) {
	t.Setenv("NO_UPDATE_CHECK", "") // restores the variable after the test
	if err := os.Unsetenv("NO_UPDATE_CHECK"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tests := []struct {
		name string
		use  func(c *Checker) bool
	}{
		{name: "termp version", use: func(c *Checker) bool {
			result, ok := c.Check(ctx, "1.0.0", true)
			return ok && result.Latest == "v1.1.0" && LastKnownLatest(c.CachePath) == "v1.1.0"
		}},
		{name: "daemon check", use: func(c *Checker) bool {
			result, ok := c.Refresh(ctx, "1.0.0", true)
			return ok && result.Latest == "v1.1.0" && LastKnownLatest(c.CachePath) == "v1.1.0"
		}},
		{name: "termp update", use: func(c *Checker) bool {
			result, err := c.Latest(ctx, "1.0.0")
			return err == nil && result.Latest == "v1.1.0" && LastKnownLatest(c.CachePath) == "v1.1.0"
		}},
		{name: "record attempt", use: func(c *Checker) bool {
			err := RecordAutomaticUpdateAttempt(c.CachePath, "v1.1.0", time.Now(), nil)
			_, ok := ReadAutomaticUpdateAttempt(c.CachePath)
			return err == nil && ok
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path, victim := filepath.Join(dir, "update.json"), filepath.Join(dir, "victim")
			if err := os.Symlink(victim, path+".lock"); err != nil {
				t.Fatal(err)
			}
			old := unix.NsecToTimeval(time.Now().Add(-time.Hour).UnixNano())
			if err := unix.Lutimes(path+".lock", []unix.Timeval{old, old}); err != nil {
				t.Fatal(err)
			}
			checker := NewChecker(&fakeSource{latest: "v1.1.0"}, path)
			checker.DetectInstall = func() InstallMethod { return InstallGeneric }

			if !tt.use(checker) {
				t.Error("an old dangling link at the lock path blocked the update cache")
			}
			for _, name := range []string{victim, path + ".lock"} {
				if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(%q) error = %v, want not exist", filepath.Base(name), err)
				}
			}
		})
	}
}

// Issue #978, for a link: see TestStaleCacheLockTakeoverAdmitsOneAtATime.
func TestOldLockLinkTakeoverAdmitsOneAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	old := unix.NsecToTimeval(time.Now().Add(-time.Hour).UnixNano())
	for contenders := 2; contenders <= 4; contenders++ {
		for seed := range int64(100) {
			if err := os.Symlink(path+".missing", path+".lock"); err != nil {
				t.Fatal(err)
			}
			if err := unix.Lutimes(path+".lock", []unix.Timeval{old, old}); err != nil {
				t.Fatal(err)
			}
			runTakeoverSchedule(t, path, contenders, seed)
		}
	}
}
