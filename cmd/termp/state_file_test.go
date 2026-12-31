package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	usagepkg "github.com/polter-dev/discord_terminal_presence/internal/usage"
)

// A PID or Discord state file above the size limit is invalid, whatever it holds (#733).
func TestDaemonFilesRejectOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	data := append([]byte(`{"pid":1}`), bytes.Repeat([]byte(" "), usagepkg.MaxStateFileSize)...)
	for size, want := range map[int]bool{usagepkg.MaxStateFileSize: true, usagepkg.MaxStateFileSize + 1: false} {
		if err := os.WriteFile(path, data[:size], 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := readDaemonDiscordState(path); ok != want {
			t.Errorf("readDaemonDiscordState() of %d bytes = %t, want %t", size, ok, want)
		}
		if _, _, err := readPIDIdentity(path); errors.Is(err, errPIDRecordUnparseable) == want || (err == nil) != want {
			t.Errorf("readPIDIdentity() of %d bytes = %v, want accepted %t", size, err, want)
		}
	}
}
