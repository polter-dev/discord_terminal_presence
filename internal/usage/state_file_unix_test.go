//go:build !windows

package usage

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Anything but a regular file must be refused at once (#733). Unix only: a named
// pipe is not a filesystem entry on Windows.
func TestLoadRefusesNonRegularFile(t *testing.T) {
	pipe := func(t *testing.T, path string) {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, target, path string) {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	for name, create := range map[string]func(*testing.T, string){
		"pipe": pipe,
		"pipe with a writer": func(t *testing.T, path string) {
			pipe(t, path)
			writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writer.Close() })
		},
		"link to a pipe": func(t *testing.T, path string) {
			pipe(t, path+".pipe")
			link(t, path+".pipe", path)
		},
		"device": func(t *testing.T, path string) { link(t, os.DevNull, path) },
		"folder": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"socket": func(t *testing.T, path string) {
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "u") // t.TempDir is too long for a socket
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			path := filepath.Join(dir, "usage.json")
			create(t, path)
			done := make(chan error, 1)
			go func() {
				_, err := Load(path)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Load() accepted it")
				}
			case <-time.After(time.Second):
				t.Error("Load() blocked")
				releasePipeReader(t, path)
			}
		})
	}
}

// releasePipeReader lets a read that is blocked on the pipe at path finish.
func releasePipeReader(t *testing.T, path string) {
	writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // until the blocked open has returned
	_ = writer.Close()
}
