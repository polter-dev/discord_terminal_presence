//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDaemonSurvivesHomebrewUpgrade runs real binaries through Homebrew's cask
// upgrade order (cask/installer.rb): the old version folder is renamed to
// ".upgrading", the new version is linked, then the old folder is deleted (#717).
func TestDaemonSurvivesHomebrewUpgrade(t *testing.T) {
	built := filepath.Join(t.TempDir(), "termp")
	if output, err := exec.Command("go", "build", "-o", built, ".").CombinedOutput(); err != nil {
		t.Fatalf("build termp: %v\n%s", err, output)
	}
	data, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name       string
		viaSymlink bool
		foreground bool
	}{
		{name: "launchd style through the symlink", viaSymlink: true, foreground: true},
		{name: "hand started through the symlink", viaSymlink: true},
		{name: "launchd style through the real path", foreground: true},
		{name: "hand started through the real path"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"NO_UPDATE_CHECK=1", "DISCORD_IPC_PATH=" + filepath.Join(root, "no-discord")}
			for _, name := range []string{"HOME", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"} {
				dir := filepath.Join(root, name)
				must(os.Mkdir(dir, 0o700))
				env = append(env, name+"="+dir)
			}
			stubs := filepath.Join(root, "stubs")
			must(os.Mkdir(stubs, 0o700))
			for _, name := range []string{"launchctl", "systemctl"} {
				must(os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\nexit 1\n"), 0o700))
			}
			env = append(env, "PATH="+stubs+":/usr/bin:/bin")

			link := filepath.Join(root, "termp")
			caskroom := filepath.Join(root, "Caskroom")
			oldDir := filepath.Join(caskroom, "0.1.4")
			install := func(version string) {
				t.Helper()
				dir := filepath.Join(caskroom, version)
				must(os.MkdirAll(dir, 0o700))
				must(os.WriteFile(filepath.Join(dir, "termp"), data, 0o700))
				must(os.Symlink(filepath.Join(dir, "termp"), link))
			}
			run := func(args ...string) (string, error) {
				cmd := exec.Command(link, args...)
				cmd.Env = env
				output, err := cmd.CombinedOutput()
				return string(output), err
			}
			wantRunning := func(when, want string) {
				t.Helper()
				output, err := run("status")
				if fields := strings.Fields(output); err != nil || !strings.Contains(strings.Join(fields, " "), "Running "+want) {
					t.Errorf("%s: status error = %v, want Running %s:\n%s", when, err, want, output)
				}
			}

			install("0.1.4")
			started := link
			if !tt.viaSymlink {
				started = filepath.Join(oldDir, "termp")
			}
			args := []string{"start"}
			if tt.foreground {
				args = []string{"start", "--foreground", "--internal-daemon-log"}
			}
			daemon := exec.Command(started, args...)
			daemon.Env = env
			must(daemon.Start())
			exited := make(chan struct{})
			go func() { _ = daemon.Wait(); close(exited) }()

			pidPath := filepath.Join(root, "XDG_RUNTIME_DIR", "termp.pid")
			pid := 0
			for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
				if record, _, err := readPIDIdentity(pidPath); err == nil {
					pid = record.PID
				} else if time.Now().After(deadline) {
					t.Fatalf("daemon did not write a PID file: %v", err)
				}
			}
			t.Cleanup(func() {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				if record, _, err := readPIDIdentity(pidPath); err == nil {
					_ = syscall.Kill(record.PID, syscall.SIGKILL)
				}
			})
			if !tt.foreground {
				<-exited
			}
			wantRunning("before the upgrade", "yes")

			must(os.Remove(link))
			must(os.Rename(oldDir, oldDir+".upgrading"))
			install("0.1.5")
			wantRunning("before the old version is deleted", "yes")
			must(os.RemoveAll(oldDir + ".upgrading"))
			wantRunning("after the upgrade", "yes")

			output, err := run("start")
			if err == nil || !strings.Contains(output, fmt.Sprintf("a termp daemon is already running (pid %d)", pid)) {
				t.Errorf("start error = %v, want a refusal naming pid %d:\n%s", err, pid, output)
			}
			output, err = run("stop")
			if err != nil || !strings.Contains(output, fmt.Sprintf("stopped (pid %d)", pid)) {
				t.Errorf("stop error = %v, want pid %d stopped:\n%s", err, pid, output)
			}
			if tt.foreground {
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
					t.Error("stop left the original daemon running")
				}
			} else if processAlive(pid) {
				t.Error("stop left the original daemon running")
			}
			wantRunning("after stop", "no")
		})
	}
}
