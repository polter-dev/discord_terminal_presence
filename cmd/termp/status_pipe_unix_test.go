//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

// #830: `termp status` reads the definition before its time limit starts, so a named
// pipe where the unit or plist should be must not hold it, and is not "no autostart".
func TestStatusDoesNotBlockOnDefinitionThatIsAPipe(t *testing.T) {
	for goos, fixture := range map[string]struct {
		build func(*testing.T, *matrixEnv)
		path  string
	}{
		"linux":  {matrixLinux(nil, "", true), filepath.Join(".config", "systemd", "user", service.ServiceName)},
		"darwin": {matrixDarwin(nil, false, ""), filepath.Join("Library", "LaunchAgents", service.Label+".plist")},
	} {
		t.Run(goos, func(t *testing.T) {
			env := newMatrixEnv(t, goos, matrixState{build: fixture.build})
			pipe := filepath.Join(env.home, fixture.path)
			if err := os.MkdirAll(filepath.Dir(pipe), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(pipe, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { // a reader still waiting on the pipe gets its writer
				if writer, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					writer.Close()
				}
			})
			read := make(chan service.State, 1)
			go func() { read <- env.manager.DefinitionState() }()
			select {
			case state := <-read:
				if state.Installed || !state.ForeignTask {
					t.Errorf("DefinitionState() = %+v, want a definition that is not verified", state)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reading the definition still waits on the pipe after 5s")
			}
			if text := matrixStatus(t, env); !strings.Contains(text, "but not verified") {
				t.Errorf("status = %q, want the definition shown as not verified", text)
			}
		})
	}
}
