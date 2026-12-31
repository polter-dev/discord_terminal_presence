package service

import (
	"bytes"
	"errors"
	"fmt"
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
// cannot be read back for a rollback. It is "" for a readable regular file. Removing the
// file by hand is not advised: launchd would keep running a loaded job.
func definitionAdvice(path string) string {
	if isFolder(path) {
		return "it is a folder, so run `termp autostart uninstall --force`, then move or remove the folder yourself if it is still there"
	}
	// Opening a pipe would wait for a writer.
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if file, err := os.Open(path); err == nil {
			_ = file.Close()
			return ""
		}
	}
	return "run `termp autostart uninstall --force` to remove it"
}

func isFolder(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// folderLeftBehind is the state after a forced uninstall that turned the service off but
// could not remove the folder in the definition's place. Its contents are not termp's.
func folderLeftBehind(path string, err error) State {
	return State{Supported: true, Path: path, Loaded: "false", Enabled: "false",
		Message: fmt.Sprintf("%v, so the folder was left in place; move or remove it yourself", err)}
}

// blockedBy names what is in the place of a folder above path, or returns "" when nothing is.
// An install fails until it is gone, so enable and disable say this instead of advising one (#913).
func blockedBy(path string) string {
	for folder := filepath.Dir(path); folder != path; path, folder = folder, filepath.Dir(folder) {
		if info, err := os.Stat(folder); err == nil && !info.IsDir() {
			return folder + " is not a folder; move or remove it to set autostart up"
		} else if err == nil {
			break
		}
	}
	return ""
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
