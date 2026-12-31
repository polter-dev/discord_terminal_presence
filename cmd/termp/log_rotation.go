package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	detachedLogMaxBytes = 1 << 20
	detachedLogRetained = 3
)

type rotatingLogWriter struct {
	path     string
	maxBytes int64
	retained int
	lockFile *os.File
	file     *os.File
	stderr   bool
	mu       sync.Mutex
}

func newRotatingLogWriter(path string, maxBytes int64, retained int) (*rotatingLogWriter, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("invalid daemon log size cap %d", maxBytes)
	}
	if retained < 1 {
		return nil, fmt.Errorf("invalid retained daemon log count %d", retained)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create daemon log directory: %w", err)
	}
	// MkdirAll is a no-op on an already-existing directory, so it never
	// tightens a directory that was created earlier under a looser umask or
	// by an older version (issue #561).
	if err := tightenLogDirectoryPermissions(dir); err != nil {
		return nil, fmt.Errorf("tighten daemon log directory permissions: %w", err)
	}
	lockFile, err := openLogLockFile(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("open daemon log rotation lock: %w", err)
	}
	writer := &rotatingLogWriter{
		path:     path,
		maxBytes: maxBytes,
		retained: retained,
		lockFile: lockFile,
	}
	if err := writer.withRotationLock(func() error {
		if err := writer.openCurrentLocked(); err != nil {
			return err
		}
		rotate, err := writer.rotationNeededLocked(0)
		if err != nil {
			return err
		}
		if rotate {
			return writer.rotateLocked()
		}
		return nil
	}); err != nil {
		_ = lockFile.Close()
		return nil, err
	}
	return writer, nil
}

func (w *rotatingLogWriter) Write(line []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	originalLength := len(line)
	boundedLength := originalLength
	written := 0
	err := w.withRotationLock(func() error {
		if err := w.openCurrentLocked(); err != nil {
			return err
		}
		// Cap the record itself first: without this, a single record larger
		// than maxBytes goes straight into an empty file whole, and the same
		// record fills the very generation rotation just created, defeating
		// the size cap regardless of how aggressively rotation runs
		// (issue #563).
		line = boundLogRecord(line, w.maxBytes)
		boundedLength = len(line)
		rotate, err := w.rotationNeededLocked(int64(boundedLength))
		if err != nil {
			return err
		}
		if rotate {
			// Appending to a log that is still full would defeat the cap.
			if err := w.rotateLocked(); err != nil {
				return err
			}
		}
		written, err = w.file.Write(line)
		return err
	})
	if err == nil && written == boundedLength {
		return originalLength, nil
	}
	return written, err
}

// boundLogRecord caps a log record written through rotatingLogWriter so one
// oversized managed write cannot itself exceed the rotation cap, whether it
// lands in an empty file or one rotation just created (issue #563). Writes
// made directly to the stderr file descriptor bypass this function and may
// exceed the cap until the next managed write or writer startup rotates the
// active generation (issue #604). Records within the cap are returned
// unmodified. A truncated record that originally ended in a newline keeps
// ending in one, so it still reads as a complete (if cut short) line rather
// than blurring into whatever gets appended next.
func boundLogRecord(line []byte, maxBytes int64) []byte {
	if maxBytes <= 0 || int64(len(line)) <= maxBytes {
		return line
	}
	truncated := append([]byte(nil), line[:maxBytes]...)
	if len(line) > 0 && line[len(line)-1] == '\n' && truncated[len(truncated)-1] != '\n' {
		truncated[len(truncated)-1] = '\n'
	}
	return truncated
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var fileErr error
	if w.file != nil {
		fileErr = w.file.Close()
		w.file = nil
	}
	lockErr := w.lockFile.Close()
	return errors.Join(fileErr, lockErr)
}

// RedirectStderr duplicates the current log file descriptor onto stderr so
// runtime panic output is retained. Direct descriptor writes bypass Write and
// can temporarily exceed the cap; the next managed write or writer startup
// rotates an active generation at or over the cap. Rotation rebinds stderr to
// the newly opened current generation (issue #604).
func (w *rotatingLogWriter) RedirectStderr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.withRotationLock(func() error {
		if err := w.openCurrentLocked(); err != nil {
			return err
		}
		rotate, err := w.rotationNeededLocked(0)
		if err != nil {
			return err
		}
		if rotate {
			if err := w.rotateLocked(); err != nil {
				return fmt.Errorf("rotate daemon log before redirecting stderr: %w", err)
			}
		}
		if err := redirectStderr(w.file); err != nil {
			return fmt.Errorf("redirect daemon stderr: %w", err)
		}
		w.stderr = true
		return nil
	})
}

// rotationNeededLocked reports whether the active generation has reached the
// cap already (including through a direct stderr descriptor write), or whether
// appending nextBytes would exceed the cap.
func (w *rotatingLogWriter) rotationNeededLocked(nextBytes int64) (bool, error) {
	info, err := w.file.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() >= w.maxBytes ||
		(info.Size() > 0 && nextBytes > w.maxBytes-info.Size()) {
		return true, nil
	}
	return false, nil
}

func (w *rotatingLogWriter) withRotationLock(fn func() error) error {
	if err := lockLogRotation(w.lockFile); err != nil {
		return err
	}
	defer unlockLogRotation(w.lockFile)
	return fn()
}

func (w *rotatingLogWriter) openCurrentLocked() error {
	if w.file != nil {
		currentInfo, currentErr := w.file.Stat()
		pathInfo, pathErr := os.Stat(w.path)
		if currentErr == nil && pathErr == nil && os.SameFile(currentInfo, pathInfo) {
			return nil
		}
		_ = w.file.Close()
		w.file = nil
	}
	file, err := openLogFile(w.path, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon log: %w", err)
	}
	w.file = file
	if w.stderr {
		if err := redirectStderr(file); err != nil {
			_ = file.Close()
			w.file = nil
			return fmt.Errorf("redirect daemon stderr after log rotation: %w", err)
		}
	}
	return nil
}

// rotateLocked moves every generation one slot older and starts an empty live
// log. A slot that holds anything but termp's own regular file, or a file that
// cannot be moved, is left alone and the other generations go around it. A live
// log that cannot be renamed is copied to the free slot and emptied in place.
// With no free slot, or when the copy fails, it is emptied all the same, which
// loses its records but holds the size cap (issue #881).
func (w *rotatingLogWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	free := "" // the nearest older slot, now empty
	for generation := w.retained; generation >= 1; generation-- {
		slot := fmt.Sprintf("%s.%d", w.path, generation)
		info, err := os.Lstat(slot)
		if err == nil {
			if !info.Mode().IsRegular() || secureLogBackup(slot, info) != nil {
				continue
			}
			if free == "" {
				err = os.Remove(slot)
			} else {
				err = os.Rename(slot, free)
			}
		}
		if err == nil || os.IsNotExist(err) {
			free = slot
		}
	}
	if free != "" {
		if err := os.Rename(w.path, free); err == nil || os.IsNotExist(err) {
			return w.openCurrentLocked()
		}
	}
	// The lock's open has the log's checks and, on Windows, the write access
	// that emptying needs and the append-only log handle lacks.
	file, err := openLogLockFile(w.path)
	if err != nil {
		return fmt.Errorf("empty daemon log: %w", err)
	}
	defer file.Close()
	if free != "" {
		_ = copyLogToSlot(file, free)
	}
	if err := file.Truncate(0); err != nil {
		return fmt.Errorf("empty daemon log: %w", err)
	}
	return w.openCurrentLocked()
}

// copyLogToSlot copies the whole live log to a slot that must still be empty.
// It creates the slot as the PID file is created, which refuses whatever has
// appeared there: os.OpenFile with O_EXCL follows a dangling link on Windows in
// Go 1.24.2. An incomplete copy is removed.
func copyLogToSlot(live *os.File, slot string) error {
	info, err := live.Stat()
	if err != nil {
		return err
	}
	backup, err := createPIDFile(slot)
	if err != nil {
		return err
	}
	// Bounded by the size now, because raw stderr may append during the copy.
	_, err = io.CopyN(backup, live, info.Size())
	if err = errors.Join(err, backup.Close()); err != nil {
		_ = os.Remove(slot)
	}
	return err
}
