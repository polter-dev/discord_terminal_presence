//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func mkdirMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil { // past the umask
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
	}
}

// Issue #868: a linked log folder works, and its target keeps its own mode.
func TestLogFolderLinkTargetKeepsItsMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o700, 0o755, 0o777} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			target, link := filepath.Join(root, "target"), filepath.Join(root, "logs")
			mkdirMode(t, target, mode)
			symlinkOrSkip(t, target, link)
			if err := openLogWriterWithin(t, filepath.Join(link, "termp.log"), func() {}); err != nil {
				t.Fatal(err)
			}
			requireMode(t, target, mode)
			requireMode(t, filepath.Join(target, "termp.log"), 0o600)
			requireMode(t, filepath.Join(target, "termp.log.lock"), 0o600)
		})
	}
}

// The link is in place before the tightening starts, or before its fallback for
// an unreadable folder does.
func TestTightenLogDirectoryNeverChangesALinkTarget(t *testing.T) {
	root := t.TempDir()
	folder, file := filepath.Join(root, "folder"), filepath.Join(root, "file")
	mkdirMode(t, folder, 0o755)
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	for target, mode := range map[string]os.FileMode{folder: 0o755, file: 0o644} {
		link := target + "-link"
		symlinkOrSkip(t, target, link)
		t.Logf("link to %s: %v", filepath.Base(target), tightenLogDirectoryPermissions(link))
		requireMode(t, target, mode)
		t.Logf("fallback, link to %s: %v", filepath.Base(target), chmodUnreadableDirectory(link, 0o700))
		requireMode(t, target, mode)
	}
}

// The log folder becomes a link while the tightening runs: "current" flips
// between a parent holding a real folder and one holding a link to the victim.
// The victim must never change, so this cannot fail by chance; a chmod by path
// is caught with high probability, not certainty.
func TestTightenLogDirectorySurvivesASwap(t *testing.T) {
	root := t.TempDir()
	victim, current := filepath.Join(root, "victim"), filepath.Join(root, "current")
	real, linked := filepath.Join(root, "real"), filepath.Join(root, "linked")
	for _, dir := range []string{victim, real, filepath.Join(real, "logs"), linked} {
		mkdirMode(t, dir, 0o755)
	}
	symlinkOrSkip(t, victim, filepath.Join(linked, "logs"))
	symlinkOrSkip(t, real, current)

	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		next := filepath.Join(root, "next")
		for i := 0; ; i++ {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			err := os.Symlink([]string{linked, real}[i%2], next)
			if err == nil {
				err = os.Rename(next, current)
			}
			if err != nil {
				stopped <- err
				return
			}
		}
	}()
	for i := 0; i < 20000 && !t.Failed(); i++ {
		// A swap may also make a call fail, which is safe.
		_ = tightenLogDirectoryPermissions(filepath.Join(current, "logs"))
		requireMode(t, victim, 0o755)
	}
	close(stop)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// What stands at the log folder is refused, and nothing is created or changed.
func TestLogFolderRefusesLinkToNoFolder(t *testing.T) {
	root := t.TempDir()
	file, missing := filepath.Join(root, "file"), filepath.Join(root, "missing")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{file, missing} {
		link := target + "-link"
		symlinkOrSkip(t, target, link)
		err := openLogWriterWithin(t, filepath.Join(link, "termp.log"), func() {})
		if err == nil {
			t.Errorf("newRotatingLogWriter() accepted a link to %s", filepath.Base(target))
		}
		t.Logf("link to %s: %v", filepath.Base(target), err)
	}
	requireMode(t, file, 0o644)
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("dangling link target was created: %v", err)
	}
}

// A real folder is still tightened: whatever its mode, and below a linked parent.
func TestLogFolderRealFolderIsTightened(t *testing.T) {
	for _, mode := range []os.FileMode{0o777, 0o755, 0o500, 0o300, 0} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "logs")
			mkdirMode(t, dir, mode)
			if err := openLogWriterWithin(t, filepath.Join(dir, "termp.log"), func() {}); err != nil {
				t.Fatal(err)
			}
			requireMode(t, dir, 0o700)
		})
	}
	t.Run("linked parent", func(t *testing.T) {
		root := t.TempDir()
		parent, link := filepath.Join(root, "parent"), filepath.Join(root, "link")
		mkdirMode(t, parent, 0o755)
		mkdirMode(t, filepath.Join(parent, "logs"), 0o755)
		symlinkOrSkip(t, parent, link)
		if err := openLogWriterWithin(t, filepath.Join(link, "logs", "termp.log"), func() {}); err != nil {
			t.Fatal(err)
		}
		requireMode(t, parent, 0o755)
		requireMode(t, filepath.Join(parent, "logs"), 0o700)
	})
}
