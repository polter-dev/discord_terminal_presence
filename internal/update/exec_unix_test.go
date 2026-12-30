//go:build !windows

package update

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestExecRunnerProcessGroupMatchesInteractivity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		interactive bool
		wantSetpgid bool
	}{
		{name: "interactive", interactive: true, wantSetpgid: false},
		{name: "automatic", interactive: false, wantSetpgid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("true")
			configureUpdateCommand(cmd, tt.interactive)
			if tt.interactive {
				if cmd.SysProcAttr != nil {
					t.Fatalf("interactive command SysProcAttr = %#v, want nil", cmd.SysProcAttr)
				}
				return
			}
			if cmd.SysProcAttr == nil {
				t.Fatal("automatic command has nil SysProcAttr")
			}
			if got := cmd.SysProcAttr.Setpgid; got != tt.wantSetpgid {
				t.Fatalf("configured command Setpgid = %t, want %t", got, tt.wantSetpgid)
			}
		})
	}
}

func TestAutomaticExecRunnerCancellationKillsInstallerProcessGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stdoutReader, stdoutWriter := io.Pipe()
	result := make(chan error, 1)
	go func() {
		result <- (ExecRunner{Interactive: false}).Run(ctx, Command{
			Name: "sh",
			Args: []string{"-c", "sleep 30 & child=$!; echo $child; wait"},
		}, nil, stdoutWriter, io.Discard)
		_ = stdoutWriter.Close()
	}()

	line, err := bufio.NewReader(stdoutReader).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(line[:len(line)-1])
	if err != nil {
		t.Fatalf("parse child PID %q: %v", line, err)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecRunner cancellation error = %v, want context.Canceled", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for processExists(childPID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if processExists(childPID) {
		t.Fatalf("installer descendant pid %d survived cancellation", childPID)
	}
}

func processExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// TestHomebrewUpdateFindsBrewWithServicePath runs a real binary from a Homebrew
// layout with the PATH launchd gives a service, which has no Homebrew folder (#708).
func TestHomebrewUpdateFindsBrewWithServicePath(t *testing.T) {
	const servicePath = "/usr/bin:/bin:/usr/sbin:/sbin"
	built := filepath.Join(t.TempDir(), "termp")
	if output, err := exec.Command("go", "build", "-o", built, "./testdata/detect-install").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, installed string
		brewOnPath      bool
		want            string
	}{
		{name: "cask", installed: "Caskroom/termp/1.2.3/termp", want: "owner upgrade polter-dev/tap/termp\n"},
		{name: "formula", installed: "Cellar/termp/1.2.3/bin/termp", want: "owner upgrade polter-dev/tap/termp\n"},
		{name: "brew on PATH", installed: "Caskroom/termp/1.2.3/termp", brewOnPath: true, want: "path upgrade polter-dev/tap/termp\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name string, content []byte) string {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, content, 0o700); err != nil {
					t.Fatal(err)
				}
				return path
			}
			installed := write(filepath.Join("prefix", tt.installed), binary)
			write("prefix/bin/brew", []byte("#!/bin/sh\necho owner \"$@\"\n"))
			path := servicePath
			if tt.brewOnPath {
				path = filepath.Dir(write("stubs/brew", []byte("#!/bin/sh\necho path \"$@\"\n"))) + ":" + path
			}
			// The service definition records the link, not the versioned file.
			link := filepath.Join(root, "prefix/bin/termp")
			if err := os.Symlink(installed, link); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(link, "homebrew-update")
			cmd.Env = []string{"HOME=" + root, "TMPDIR=" + root, "PATH=" + path}
			output, err := cmd.CombinedOutput()
			if err != nil || string(output) != tt.want {
				t.Fatalf("automatic Homebrew update error = %v, output:\n%swant:\n%s", err, output, tt.want)
			}
		})
	}
}
