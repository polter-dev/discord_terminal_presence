//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A named pipe at the lock or log path must be refused without blocking daemon
// start (issue #735). Unix only: Windows named pipes are not filesystem entries.
func TestRotatingLogWriterRefusesNamedPipe(t *testing.T) {
	for _, suffix := range []string{".lock", ""} {
		t.Run("termp.log"+suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "termp.log")
			if err := syscall.Mkfifo(path+suffix, 0o600); err != nil {
				t.Fatal(err)
			}
			err := openLogWriterWithin(t, path, func() {
				reader, err := os.OpenFile(path+suffix, os.O_RDWR|syscall.O_NONBLOCK, 0)
				if err == nil {
					t.Cleanup(func() { _ = reader.Close() })
				}
			})
			if err == nil {
				t.Fatal("newRotatingLogWriter() accepted a named pipe")
			}
			t.Logf("refused: %v", err)
			if suffix != "" {
				requireLockRefused(t, path, err)
			}
		})
	}
}
