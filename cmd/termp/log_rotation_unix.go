//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func lockLogRotation(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
}

func unlockLogRotation(file *os.File) {
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}

// openLogFile opens the daemon log for append, refusing to follow a symlink
// left (or planted) at path, then verifies the opened file is a regular file
// owned by the current user and tightens it to perm regardless of whatever
// mode it was created or left with (issue #561). O_NOFOLLOW makes the open
// itself fail closed on a symlink rather than silently writing through it.
// O_RDWR, not O_WRONLY: opening a named pipe for writing only blocks until it
// has a reader, before the regular-file check can refuse it (issue #735).
func openLogFile(path string, perm os.FileMode) (*os.File, error) {
	flags := os.O_CREATE | os.O_APPEND | os.O_RDWR | syscall.O_NOFOLLOW
	file, err := os.OpenFile(path, flags, perm)
	if err != nil {
		return nil, err
	}
	if err := secureLogFileHandle(file, perm); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// openLogLockFile opens the rotation lock with the log file's own checks
// (issue #735).
func openLogLockFile(path string) (*os.File, error) {
	return openLogFile(path, 0o600)
}

// secureLogBackup applies the live log's checks to the regular file info
// describes at a backup path, without following a link swapped in for it
// (issue #881).
func secureLogBackup(path string, info os.FileInfo) error {
	if err := requireCurrentUserOwner(info, fmt.Sprintf("daemon log %q", path)); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrPermission) {
		return nil // Unreadable to its owner: still termp's own, but no handle to tighten it through.
	}
	if err != nil {
		return err
	}
	defer file.Close()
	return secureLogFileHandle(file, 0o600)
}

// tightenLogDirectoryPermissions chmods dir to 0700. os.MkdirAll no-ops on an
// already-existing directory and never tightens its mode, so a log directory
// created earlier under a looser umask stays loose until this runs
// (issue #561). A linked log directory keeps working, but its target keeps its
// own mode (issue #868): the chmod goes to a handle opened with O_NOFOLLOW, so
// swapping dir for a link at any point cannot redirect it.
func tightenLogDirectoryPermissions(dir string) error {
	file, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err == nil {
		defer file.Close()
		return file.Chmod(0o700)
	}
	if info, statErr := os.Lstat(dir); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Stat(dir)
		if err != nil {
			return err
		}
		return requireCurrentUserOwner(target, fmt.Sprintf("daemon log directory %q", dir))
	}
	if errors.Is(err, os.ErrPermission) {
		// Its owner cannot read it, so there is no readable handle to chmod.
		if err := chmodUnreadableDirectory(dir, 0o700); err != nil {
			return &os.PathError{Op: "chmod", Path: dir, Err: err}
		}
		return nil
	}
	return err
}

func secureLogFileHandle(file *os.File, perm os.FileMode) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("daemon log %q is not a regular file", file.Name())
	}
	if err := requireCurrentUserOwner(info, fmt.Sprintf("daemon log %q", file.Name())); err != nil {
		return err
	}
	if info.Mode().Perm() != perm {
		if err := file.Chmod(perm); err != nil {
			return fmt.Errorf("tighten daemon log permissions: %w", err)
		}
	}
	return nil
}
