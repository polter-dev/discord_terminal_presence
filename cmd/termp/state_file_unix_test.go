//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// withinLimit makes path a named pipe and fails the test if read has not returned
// after limit. It then lets the blocked read finish, so nothing outlives the test.
func withinLimit(t *testing.T, path string, limit time.Duration, read func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		read()
		t.Logf("returned after %v", time.Since(start).Round(time.Millisecond))
	}()
	select {
	case <-done:
		return
	case <-time.After(limit):
		t.Errorf("still blocked on the named pipe after %v", limit)
	}
	for { // one round for each blocked read
		if writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			time.Sleep(20 * time.Millisecond)
			_ = writer.Close()
		}
		select {
		case <-done:
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A named pipe at a daemon file must be refused without blocking (#733). Unix
// only: a named pipe is not a filesystem entry on Windows.
func TestDaemonFilesRefuseNamedPipe(t *testing.T) {
	t.Run("discord.json", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "discord.json")
		withinLimit(t, path, time.Second, func() {
			if _, ok := readDaemonDiscordState(path); ok {
				t.Error("readDaemonDiscordState() accepted a named pipe")
			}
		})
	})
	t.Run("termp.pid", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "termp.pid")
		withinLimit(t, path, time.Second, func() {
			if _, _, err := readPIDIdentity(path); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Errorf("readPIDIdentity() = %v, want not a regular file", err)
			}
		})
	})
}

func TestStatusReturnsWithNamedPipeAtStateFile(t *testing.T) {
	withoutAutostart(t)
	oldLister, oldLoader := newOneShotLister, readOnlyConfigLoader
	t.Cleanup(func() { newOneShotLister, readOnlyConfigLoader = oldLister, oldLoader })
	newOneShotLister = func() detector.ProcessLister { return watchTestLister{} }
	readOnlyConfigLoader = func() (config.Config, bool, error) {
		cfg := config.Default()
		cfg.AutoUpdate = true // status reads the update cache only then
		return cfg, true, nil
	}
	for name, path := range map[string]func() string{
		"discord.json":      daemonDiscordStatePath,
		"termp.pid":         pidFilePath,
		"update-check.json": updatepkg.DefaultCachePath,
		"presence.json":     detector.EpisodeStatePath,
	} {
		t.Run(name, func(t *testing.T) {
			for _, variable := range []string{"XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
				t.Setenv(variable, t.TempDir())
			}
			withinLimit(t, path(), 2*statusTimeout, func() {
				out, err := captureStdout(t, func() error { return status(nil) })
				if err != nil || !strings.Contains(out, "Detected tool  none") {
					t.Errorf("status() = %v:\n%s", err, out)
				}
			})
		})
	}
}
