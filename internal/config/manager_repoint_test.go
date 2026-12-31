package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// reloadsUntilQuiet counts reload results until none arrives for longer than
// one file check, so a repeating reload fails instead of passing late.
func reloadsUntilQuiet(t *testing.T, manager *Manager) int {
	t.Helper()
	for n := 0; ; n++ {
		if n > 10 {
			t.Fatal("reloads keep repeating")
		}
		select {
		case <-manager.Reloads():
		case <-time.After(1500 * time.Millisecond):
			return n
		}
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable on this account: %v", err)
	}
}

func awaitEnabled(t *testing.T, manager *Manager, want bool, after string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cfg, err := manager.Current(); err == nil && cfg.Enabled == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("running config is not enabled=%v within 10s after %s", want, after)
}

// #770: whatever changes which file config.toml resolves to, the running
// manager reloads, follows later edits of the new file, and never applies the old one.
func TestWatchFollowsRepointedConfig(t *testing.T) {
	const pause = 1200 * time.Millisecond
	for _, tc := range []struct {
		name     string
		links    [][2]string // link, target; config is always conf/termp/config.toml
		old, new string      // files holding the settings before and after
		repoint  func(ln func(target, link string), mv func(from, to string), rm func(string))
	}{
		{"link replaced", [][2]string{{"conf/termp/config.toml", "a/x.toml"}}, "a/x.toml", "b/x.toml",
			func(ln func(_, _ string), _ func(_, _ string), rm func(string)) {
				rm("conf/termp/config.toml")
				ln("b/x.toml", "conf/termp/config.toml")
			}},
		{"link removed then created", [][2]string{{"conf/termp/config.toml", "a/x.toml"}}, "a/x.toml", "b/x.toml",
			func(ln func(_, _ string), _ func(_, _ string), rm func(string)) {
				rm("conf/termp/config.toml")
				time.Sleep(pause)
				ln("b/x.toml", "conf/termp/config.toml")
			}},
		{"link renamed over", [][2]string{{"conf/termp/config.toml", "a/x.toml"}}, "a/x.toml", "b/x.toml",
			func(ln, mv func(_, _ string), _ func(string)) {
				ln("b/x.toml", "conf/termp/l")
				mv("conf/termp/l", "conf/termp/config.toml")
			}},
		{"link renamed over, same folder", [][2]string{{"conf/termp/config.toml", "conf/termp/work.toml"}}, "conf/termp/work.toml", "conf/termp/private.toml",
			func(ln, mv func(_, _ string), _ func(string)) {
				ln("conf/termp/private.toml", "conf/termp/l")
				mv("conf/termp/l", "conf/termp/config.toml")
			}},
		{"link replaced by a file", [][2]string{{"conf/termp/config.toml", "a/x.toml"}}, "a/x.toml", "conf/termp/config.toml",
			func(_, mv func(_, _ string), _ func(string)) {
				mv("conf/termp/config.toml.new", "conf/termp/config.toml")
			}},
		{"folder link moved", [][2]string{{"conf/termp", "a"}}, "a/config.toml", "b/config.toml",
			func(ln func(_, _ string), _ func(_, _ string), rm func(string)) {
				rm("conf/termp")
				ln("b", "conf/termp")
			}},
		{"parent folder link moved", [][2]string{{"conf", "a"}}, "a/termp/config.toml", "b/termp/config.toml",
			func(ln func(_, _ string), _ func(_, _ string), rm func(string)) {
				rm("conf")
				ln("b", "conf")
			}},
		{"middle link moved", [][2]string{{"mid/x.toml", "a/x.toml"}, {"conf/termp/config.toml", "mid/x.toml"}}, "a/x.toml", "b/x.toml",
			func(ln, mv func(_, _ string), _ func(string)) {
				ln("b/x.toml", "mid/l")
				mv("mid/l", "mid/x.toml")
			}},
		{"folder swapped", nil, "conf/old/config.toml", "conf/termp/config.toml",
			func(_, mv func(_, _ string), _ func(string)) {
				mv("conf/termp", "conf/old")
				mv("conf/new", "conf/termp")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			at := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			write := func(p, body string) {
				t.Helper()
				must(os.MkdirAll(filepath.Dir(at(p)), 0o755))
				must(os.WriteFile(at(p), []byte(body), 0o600))
			}
			ln := func(target, link string) {
				t.Helper()
				must(os.MkdirAll(filepath.Dir(at(link)), 0o755))
				symlinkOrSkip(t, at(target), at(link))
			}
			mv := func(from, to string) { t.Helper(); must(renameInUse(at(from), at(to))) }
			rm := func(p string) { t.Helper(); must(os.Remove(at(p))) }

			// Where the two files sit before the repoint, if it moves them.
			before := map[string]string{"link replaced by a file": tc.new + ".new", "folder swapped": "conf/new/config.toml"}[tc.name]
			if before == "" {
				before = tc.new
			}
			write(before, "enabled = false\n")
			if tc.links == nil {
				write("conf/termp/config.toml", "enabled = true\n")
			} else {
				write(tc.old, "enabled = true\n")
			}
			for _, l := range tc.links {
				ln(l[1], l[0])
			}

			manager := newManagerPathWithHorizon(at("conf/termp/config.toml"), snapshotConfigFile, time.Now, time.Sleep, 50*time.Millisecond)
			defer manager.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			must(manager.Watch(ctx))
			awaitEnabled(t, manager, true, "startup")

			start := time.Now()
			tc.repoint(ln, mv, rm)
			awaitEnabled(t, manager, false, "the repoint")
			took := time.Since(start)
			t.Logf("repoint applied after %v, %d reloads", took.Round(time.Millisecond), reloadsUntilQuiet(t, manager))

			write(tc.new, "enabled = true\n")
			awaitEnabled(t, manager, true, "editing the new file")
			reloadsUntilQuiet(t, manager)

			write(tc.old, "enabled = false\n")
			// The old watch may still report it, once for the truncation and once for the write.
			if n := reloadsUntilQuiet(t, manager); n > 2 {
				t.Errorf("editing the old file caused %d reloads", n)
			}
			awaitEnabled(t, manager, true, "editing the old file, which must change nothing")
		})
	}
}

// #770: a link to itself neither hangs nor spins, and a later repoint is seen.
func TestWatchSurvivesSelfLinkedConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link, work, private := filepath.Join(dir, "config.toml"), filepath.Join(dir, "work.toml"), filepath.Join(dir, "private.toml")
	relink := func(target string) {
		t.Helper()
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		symlinkOrSkip(t, target, link)
	}
	for file, body := range map[string]string{work: "enabled = true\n", private: "enabled = false\n"} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	relink(work)
	manager := NewManagerPath(link)
	defer manager.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	relink(link)
	t.Logf("%d reloads for the self link", reloadsUntilQuiet(t, manager))
	relink(private)
	awaitEnabled(t, manager, false, "repointing the self link")
}

// #770: when the file a repointed link leads to disappears, the last config
// stays, rather than defaults that turn presence back on, until it returns.
func TestWatchKeepsConfigWhenRepointedTargetDisappears(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	link, work, private := filepath.Join(root, "conf", "config.toml"), filepath.Join(root, "a", "work.toml"), filepath.Join(root, "b", "private.toml")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(path string) {
		t.Helper()
		if err := removeInUse(path); err != nil {
			t.Fatal(err)
		}
	}
	write(work, "enabled = true\n")
	write(private, "enabled = false\n")
	if err := os.Mkdir(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, work, link)
	manager := newManagerPathWithHorizon(link, snapshotConfigFile, time.Now, time.Sleep, 50*time.Millisecond)
	defer manager.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Watch(ctx); err != nil {
		t.Fatal(err)
	}
	remove(link)
	symlinkOrSkip(t, private, link)
	awaitEnabled(t, manager, false, "the repoint")
	reloadsUntilQuiet(t, manager)

	remove(private)
	if n := reloadsUntilQuiet(t, manager); n != 0 {
		t.Errorf("removing the new target caused %d reloads", n)
	}
	if cfg, err := manager.Current(); err != nil || cfg.Enabled {
		t.Errorf("after removing the new target: enabled=%v err=%v, want the last config", cfg.Enabled, err)
	}
	write(private, "enabled = true\n")
	awaitEnabled(t, manager, true, "putting the new target back")
}
