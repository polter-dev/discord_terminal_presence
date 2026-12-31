package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// #969: a config that is deleted right after the read that loads it, before anything else looks at
// it, is noticed like any other deleted config.
func TestWatchNoticesConfigDeletedRightAfterLoad(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere the check leaves a missing config to events")
	}
	for _, linked := range []bool{false, true} {
		for _, how := range []string{"replaced", "created", "deleted and written again"} {
			for name, body := range map[string]string{"defaults hide more": deletedShows, "defaults show more": deletedHides} {
				if how == "created" && body == deletedShows {
					continue // such a config needs the hold before it is in force
				}
				kind := map[bool]string{false: "file", true: "linked file"}[linked]
				t.Run(kind+"/"+how+"/"+name, func(t *testing.T) {
					t.Parallel()
					path, file := deletedFixture(t, linked, true, body)
					if how == "created" {
						if err := os.Remove(file); err != nil {
							t.Fatal(err)
						}
					}
					next := strings.Replace(body, "mine", "next", 1)
					var again atomic.Bool
					var reads atomic.Int32 // of next
					snapshot := func(p string) fileSnapshot {
						if again.Swap(false) { // the check found the config deleted and starts to load
							writeDeletedTest(t, file, next)
						}
						snap := snapshotConfigFile(p)
						if string(snap.data) == next && reads.Add(1) == 2 { // the load needs two equal reads
							if err := removeInUse(file); err != nil {
								t.Error(err)
							}
						}
						return snap
					}
					manager := newManagerPathWithHorizon(path, snapshot, time.Now, time.Sleep, time.Hour)
					watchForTest(t, manager)
					if how == "deleted and written again" {
						again.Store(true)
						if err := removeInUse(file); err != nil {
							t.Fatal(err)
						}
					} else {
						writeDeletedTest(t, file+".new", next)
						if err := renameInUse(file+".new", file); err != nil {
							t.Fatal(err)
						}
					}
					awaitManager(t, manager, "the load", func() bool { return reads.Load() == 2 })
					awaitManager(t, manager, "the deletion right after the load", func() bool {
						if body == deletedShows {
							return manager.current.Pin == "" && !manager.current.Privacy.ShowDirectory
						}
						return manager.current.Pin == "next" && manager.pendingLoosening.retry != nil // the hold
					})
				})
			}
		}
	}
}

// #969: a config that was loaded through a repointed link and then moved to the place the config had
// at the start is noticed when it is deleted there, although it is not loaded again.
func TestFileDeletedKnowsMovedConfig(t *testing.T) {
	skipOpenFolder(t)
	path, file := deletedFixture(t, true, false, deletedShows)
	other := filepath.Join(filepath.Dir(file), "other.toml")
	writeDeletedTest(t, other, deletedHides)
	manager := NewManagerPath(path)
	defer manager.Close()
	relink := func(target string) {
		t.Helper()
		replaceBy(t, path, func(next string) { symlinkOrSkip(t, target, next) })
	}
	if err := manager.Reload(); err != nil { // finds the config's place, as in Watch
		t.Fatal(err)
	}
	relink(other)
	if err := manager.Reload(); err != nil {
		t.Fatal(err)
	}
	var last lastFound
	t.Cleanup(func() { last.set(nil) })
	if err := os.Rename(other, file); err != nil {
		t.Fatal(err)
	}
	relink(file)
	if manager.fileChanged() || manager.fileDeleted(&last) {
		t.Fatal("a moved config counts as changed or deleted")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if !manager.fileDeleted(&last) {
		t.Error("the deletion of the moved config was missed")
	}
}

// #969: a config that was loaded through a repointed link between two checks stays when the link is
// put back to the first file, which is gone by now.
func TestFileDeletedKnowsConfigLoadedElsewhere(t *testing.T) {
	skipOpenFolder(t)
	path, file := deletedFixture(t, true, false, deletedShows)
	other := filepath.Join(filepath.Dir(file), "other.toml")
	writeDeletedTest(t, other, deletedHides)
	manager := NewManagerPath(path)
	defer manager.Close()
	var last lastFound
	t.Cleanup(func() { last.set(nil) })
	if err := manager.Reload(); err != nil { // finds the config's place, as in Watch
		t.Fatal(err)
	}
	if manager.fileDeleted(&last) {
		t.Fatal("a config that is there counts as deleted")
	}
	replaceBy(t, path, func(next string) { symlinkOrSkip(t, other, next) })
	if err := errors.Join(manager.Reload(), os.Remove(file)); err != nil {
		t.Fatal(err)
	}
	replaceBy(t, path, func(next string) { symlinkOrSkip(t, file, next) })
	if manager.fileDeleted(&last) {
		t.Error("the config counts as deleted, but it was loaded from another file")
	}
}
