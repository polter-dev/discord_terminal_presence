//go:build !windows

package detector

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A named pipe at the path must be refused without blocking (#733). Unix only: a
// named pipe is not a filesystem entry on Windows.
func TestLoadEpisodeStoreRefusesNamedPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presence.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	refused := make(chan bool, 1)
	go func() {
		_, err := LoadEpisodeStore(path)
		refused <- err != nil
	}()
	select {
	case ok := <-refused:
		if !ok {
			t.Fatal("the named pipe was accepted")
		}
	case <-time.After(time.Second):
		t.Error("the read blocked on a named pipe")
		// Opening and closing the other end lets the blocked read finish.
		if writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			time.Sleep(50 * time.Millisecond)
			_ = writer.Close()
		}
		<-refused
	}
}
