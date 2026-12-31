package service

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

type definitionSnapshot struct {
	data   []byte
	mode   os.FileMode
	info   os.FileInfo
	exists bool
}

func snapshotDefinition(path string) (definitionSnapshot, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return definitionSnapshot{}, nil
	}
	if err != nil {
		return definitionSnapshot{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return definitionSnapshot{}, err
	}
	return definitionSnapshot{data: data, mode: info.Mode(), info: info, exists: true}, nil
}

// unixRefusal explains a refused action and names only what works for what is at the path (#939).
func unixRefusal(status State) error {
	if advice := definitionAdvice(status.Path); advice != "" {
		return errors.New(status.Message + "; " + advice)
	}
	return foreignTaskError(status.Message)
}

// definitionAdvice says how to clear a definition that no install can replace, because it
// cannot be read back for a rollback. It is "" for a readable regular file.
func definitionAdvice(path string) string {
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return "it is a folder, so move or remove it yourself"
	}
	// Opening a pipe would wait for a writer.
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if file, err := os.Open(path); err == nil {
			_ = file.Close()
			return ""
		}
	}
	return "remove it or run `termp autostart uninstall --force`"
}

// isFilledFolder reports a folder that --force must not remove: its contents are not termp's.
func isFilledFolder(path string) bool {
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(path)
	return err != nil || len(entries) > 0
}

func restoreDefinition(path string, snapshot definitionSnapshot) error {
	if !snapshot.exists {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	// A write refused before truncating (read-only or immutable file) left the
	// previous definition intact, and rewriting it would be refused the same way.
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, snapshot.data) {
		return nil
	}
	return replaceDefinition(path, snapshot.data, snapshot)
}

// replaceDefinition writes the definition beside its final path and renames it
// into place, so a write that fails part-way leaves the current one, or none,
// untouched. Where a rename is impossible or unsafe it writes in place, without
// that guarantee.
func replaceDefinition(path string, content []byte, previous definitionSnapshot) error {
	if previous.exists && !previous.mode.IsRegular() {
		// A masked unit links to /dev/null, which root's rename would replace.
		return os.WriteFile(path, content, 0o644)
	}
	if previous.exists {
		// Rename would replace a symlinked definition with a regular file.
		target, err := filepath.EvalSymlinks(path)
		// `systemctl disable` removes a linked unit, so rollback may find no file.
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			path = target
			// Rename would also overwrite a definition the user made read-only.
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_ = file.Close()
		}
	}
	// A temporary directory, not os.CreateTemp, so a new definition's mode follows the umask.
	dir, err := os.MkdirTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if errors.Is(err, os.ErrPermission) {
		// The definition itself may still be writable in a read-only folder.
		return os.WriteFile(path, content, 0o644)
	}
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tmpPath := filepath.Join(dir, filepath.Base(path))
	if err := os.WriteFile(tmpPath, content, 0o644); err != nil {
		return err
	}
	if previous.exists {
		if err := os.Chmod(tmpPath, previous.mode.Perm()); err != nil {
			return err
		}
		// launchd refuses an agent its user does not own, so sudo must not take it over.
		if err := keepOwner(tmpPath, previous.info); err != nil {
			return os.WriteFile(path, content, 0o644)
		}
	}
	err = os.Rename(tmpPath, path)
	if errors.Is(err, syscall.EBUSY) || errors.Is(err, os.ErrPermission) {
		// A bind-mounted definition, or one whose ACL denies deletion, cannot be renamed over.
		return os.WriteFile(path, content, 0o644)
	}
	return err
}
