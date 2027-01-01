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
	if status.Unreadable {
		return errors.New(status.Message)
	}
	if advice := definitionAdvice(status.Path); advice != "" {
		return errors.New(status.Message + "; " + advice)
	}
	return foreignTaskError(status.Message)
}

// unreadableDefinition is state when the user may not look into the folder of its definition:
// whether there is one is unknown, not "no" (#923). The message says what helps.
func unreadableDefinition(state State, kind string, err error) State {
	state.ForeignTask, state.Unchecked, state.Unreadable = true, true, true
	state.Message = fmt.Sprintf("%s could not be checked: %v; give your user access to the folder %s and the folders above it", kind, err, folderToOpen(state.Path))
	return state
}

// folderToOpen is the folder of the definition at path, unless a link on the way to it leads
// into a closed folder elsewhere: then it is that one, because opening the first changes nothing.
func folderToOpen(path string) string {
	folder := filepath.Dir(path)
	var failed *os.PathError // names the first path that could not be looked at, links resolved
	if _, err := filepath.EvalSymlinks(path); !errors.As(err, &failed) {
		return folder
	}
	closed := filepath.Dir(failed.Path)
	for dir := folder; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if reached, err := os.Stat(dir); err == nil {
			if info, err := os.Stat(closed); err == nil && os.SameFile(reached, info) {
				return folder
			}
			break
		}
	}
	return closed
}

// definitionAdvice says how to clear a definition that no install can replace, because it
// cannot be read back for a rollback, or is read-only (#1005). It is "" for a regular file
// that can be read and written. Removing the file by hand is not advised: launchd would keep
// running a loaded job.
func definitionAdvice(path string) string {
	if isFolder(path) && cannotRemove(path, true) == "" {
		return "it is a folder, so run `termp autostart uninstall --force`, then move or remove the folder yourself if it is still there"
	}
	readable := opens(path, os.O_RDONLY)
	if readable && opens(path, os.O_WRONLY) {
		return ""
	}
	if reason := cannotRemove(path, true); reason != "" { // termp's own gets no advice
		return reason
	}
	if readable {
		return "it is read-only, so run `termp autostart uninstall --force` to remove it"
	}
	return "run `termp autostart uninstall --force` to remove it"
}

// cannotRemove says why an uninstall would fail to remove the definition at path, or on Linux a link
// that enables it, and what to change first. It is "" when termp cannot tell. A folder at path may be
// left in place. foreign: it is not provably termp's own.
func cannotRemove(path string, foreign bool) string {
	if isFolder(path) {
		return cannotDisable(path, foreign)
	}
	if info, err := os.Lstat(path); err == nil && isLocked(info) {
		return fmt.Sprintf("termp cannot change or remove it: it is locked; unlock %s first", path)
	}
	if folder := filepath.Dir(path); isUnwritable(folder) {
		if info, err := os.Stat(folder); err == nil && isLocked(info) {
			return fmt.Sprintf("termp cannot change or remove it: it is in a locked folder (%s); unlock that folder first", folder)
		}
		return fmt.Sprintf("termp cannot change or remove it: it is in a folder you cannot write to (%s); make that folder writable first", folder)
	}
	return cannotDisable(path, foreign)
}

// removalRefusal refuses an uninstall that could not remove the definition at path, before it
// turns anything off (#1056).
func removalRefusal(status State, path string) error {
	reason := cannotRemove(path, status.ForeignTask)
	if reason == "" {
		return nil
	}
	what := status.Message
	if !status.ForeignTask {
		what = fmt.Sprintf("autostart definition %s was not removed", path)
	}
	return errors.New(what + "; " + reason)
}

// removedTooLate explains a removal that failed for a reason removalRefusal cannot see.
func removedTooLate(err error) error {
	return fmt.Errorf("the service was turned off, but its definition is still in place: %w; once it can be removed, run this command again", err)
}

// opens reports whether path is, or links to, a regular file that can be opened with flag.
func opens(path string, flag int) bool {
	// Opening a pipe would wait for its other end.
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return false
	}
	_ = file.Close()
	return true
}

func isFolder(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// folderLeftBehind is the state after a forced uninstall that turned the service off but
// could not remove the folder in the definition's place. Its contents are not termp's.
func folderLeftBehind(path string, err error) State {
	return State{Supported: true, Path: path, Loaded: "false", Enabled: "false", FolderLeft: true,
		Message: fmt.Sprintf("%v, so the folder was left in place; move or remove it yourself", err)}
}

// noDefinition reports whether err, from os.Stat of the definition's path, means that there is none:
// nothing is there, or the path is blocked (#886) or runs through a link loop (#1084).
func noDefinition(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

// blockedBy names what is in the place of a folder above path, or the link in path that leads
// nowhere (#1061) or in a circle (#1084), or returns "" when nothing is in the way. An install fails
// until it is gone, so enable and disable say this instead of advising one (#913).
func blockedBy(path string) string {
	brokenLink := func(link string, err error) string {
		if errors.Is(err, syscall.ELOOP) { // the system's answer to a long chain of links as well
			return link + " is a link that leads in a circle, or through too many links; remove it to set autostart up"
		}
		return link + " is a link that leads nowhere; remove it, or restore what it points to, to set autostart up"
	}
	// Not for a target that is only missing: an install replaces a dangling link at path itself.
	if _, err := os.Stat(path); (errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)) && exists(path) {
		return brokenLink(path, err)
	}
	for folder := filepath.Dir(path); folder != path; path, folder = folder, filepath.Dir(folder) {
		if info, err := os.Stat(folder); err == nil && !info.IsDir() {
			return folder + " is not a folder; move or remove it to set autostart up"
		} else if err == nil {
			break
		} else if exists(folder) {
			return brokenLink(folder, err)
		}
	}
	return ""
}

// blockedError says what blocks the definition's path, in the words of blockedBy. The file error
// that caused it stays in the chain.
type blockedError struct {
	blocked string
	cause   error
}

func (e blockedError) Error() string { return e.blocked }
func (e blockedError) Unwrap() error { return e.cause }

// nameBlocker is err, from an action at path, or what blocks path when that is known (#1089).
func nameBlocker(path string, err error) error {
	if _, statErr := os.Stat(path); noDefinition(statErr) {
		if blocked := blockedBy(path); blocked != "" {
			return blockedError{blocked, err}
		}
	}
	return err
}

// exists reports whether something is at path, even a link that leads nowhere.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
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
