package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// removeInUse and renameInUse are for a config that a running watcher may be reading (#1003).
func removeInUse(path string) error {
	return retryInUse(runtime.GOOS, func() error { return os.Remove(path) })
}

func renameInUse(from, to string) error {
	return retryInUse(runtime.GOOS, func() error { return os.Rename(from, to) })
}

// retryInUse calls op once. Windows refuses to remove or replace a file that is open for reading,
// so there it tries again for up to 2 s, on the errors package testing retries to clean up TempDir.
func retryInUse(goos string, op func() error) error {
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		err := op()
		if goos != "windows" || !inUse(err) || time.Now().After(deadline) {
			return err
		}
	}
}

func inUse(err error) bool {
	return errors.Is(err, syscall.Errno(5)) || // ERROR_ACCESS_DENIED
		errors.Is(err, syscall.Errno(32)) // ERROR_SHARING_VIOLATION
}

func TestRetryInUse(t *testing.T) {
	t.Parallel()
	const always = 1 << 30
	for _, tc := range []struct {
		name, goos string
		code       syscall.Errno
		failures   int // before op succeeds
		wantCalls  int // 0 for any number above 1
		wantErr    bool
	}{
		{"sharing violation, then free", "windows", 32, 3, 4, false},
		{"access denied, then free", "windows", 5, 3, 4, false},
		{"always in use", "windows", 32, always, 0, true},
		{"not found", "windows", 2, always, 1, true},
		{"other systems", "linux", 32, always, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls, fail, start := 0, &os.PathError{Op: "remove", Path: "termp.toml", Err: tc.code}, time.Now()
			err := retryInUse(tc.goos, func() error {
				if calls++; calls <= tc.failures {
					return fail
				}
				return nil
			})
			t.Logf("%d calls in %v, err %v", calls, time.Since(start).Round(time.Millisecond), err)
			if tc.wantErr && err != error(fail) || !tc.wantErr && err != nil {
				t.Errorf("err = %v, want the operation's own error: %v", err, tc.wantErr)
			}
			if tc.wantCalls == 0 && calls < 2 || tc.wantCalls != 0 && calls != tc.wantCalls {
				t.Errorf("%d calls, want %d (0: more than one)", calls, tc.wantCalls)
			}
		})
	}
}

// The errors above are the ones Windows gives for a file that is open the way the watcher opens it.
func TestRetryInUseWithOpenFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses this")
	}
	t.Parallel()
	for name, op := range map[string]func(path, next string) error{
		"remove":      func(path, _ string) error { return os.Remove(path) },
		"rename over": func(path, next string) error { return os.Rename(next, path) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeDeletedTest(t, path, "")
			writeDeletedTest(t, path+".next", "")
			held, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			err = op(path, path+".next")
			t.Logf("while the file is open: %v", err)
			if !inUse(err) {
				t.Fatal("not an error that is retried")
			}
			time.AfterFunc(50*time.Millisecond, func() { held.Close() })
			if err := retryInUse(runtime.GOOS, func() error { return op(path, path+".next") }); err != nil {
				t.Errorf("after the file was closed: %v", err)
			}
		})
	}
}
