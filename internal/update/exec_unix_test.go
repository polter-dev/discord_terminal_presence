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
	"strings"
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

// TestUpdateWithServicePath runs a real binary with the PATH launchd gives a
// service, which has no Homebrew folder (#708), so a Homebrew in a non-standard
// prefix can only be recognized from the binary's own location (#759).
func TestUpdateWithServicePath(t *testing.T) {
	built := filepath.Join(t.TempDir(), "termp")
	if output, err := exec.Command("go", "build", "-o", built, "./testdata/detect-install").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	const (
		cask    = "Caskroom/termp/1.2.3/termp"
		upgrade = " upgrade polter-dev/tap/termp\n"
	)
	for _, tt := range []struct {
		name, installed      string
		ownBrew, brewOnPath  bool
		want, wantErr        string
		wantGenericInstaller bool
	}{
		{name: "cask", installed: cask, ownBrew: true, want: "owner" + upgrade},
		{name: "formula", installed: "Cellar/termp/1.2.3/bin/termp", ownBrew: true, want: "owner" + upgrade},
		{name: "another brew on PATH", installed: cask, ownBrew: true, brewOnPath: true, want: "owner" + upgrade},
		{name: "only a brew on PATH", installed: cask, brewOnPath: true, want: "path" + upgrade},
		{name: "no brew", installed: cask, wantErr: "prefix/bin/brew: no such file or directory"},
		{name: "script install", installed: ".local/bin/termp", wantGenericInstaller: true},
		{name: "script install below an unrelated Cellar", installed: "Cellar/tools/bin/termp", wantGenericInstaller: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			write := func(name, content string) string {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
				return path
			}
			installed := write(filepath.Join("prefix", tt.installed), string(binary))
			// Stands in for the download of install.sh; nothing leaves the machine.
			write("stubs/curl", `#!/bin/sh
while [ "$1" != -o ]; do shift; done
echo 'echo "installer BINDIR=$BINDIR"' >"$2"
`)
			// A real go in /usr/bin would leave a telemetry process writing to HOME.
			write("stubs/go", "#!/bin/sh\nexit 1\n")
			if tt.ownBrew {
				write("prefix/bin/brew", "#!/bin/sh\necho owner \"$@\"\n")
			}
			if tt.brewOnPath {
				write("stubs/brew", "#!/bin/sh\necho path \"$@\"\n")
			}
			want := tt.want
			if tt.wantGenericInstaller {
				want = "installer BINDIR=" + filepath.Dir(installed) + "\n"
			}
			// The service definition records the link, not the versioned file.
			link := filepath.Join(root, "link/termp")
			if err := os.Mkdir(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(installed, link); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(link, "update")
			cmd.Env = []string{"HOME=" + root, "TMPDIR=" + root, "PATH=" + filepath.Join(root, "stubs") + ":/usr/bin:/bin:/usr/sbin:/sbin"}
			output, err := cmd.CombinedOutput()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(string(output), tt.wantErr) || strings.Contains(string(output), "installer") {
					t.Fatalf("update error = %v, output:\n%swant an error containing:\n%s", err, output, tt.wantErr)
				}
				return
			}
			if err != nil || string(output) != want {
				t.Fatalf("update error = %v, output:\n%swant:\n%s", err, output, want)
			}
		})
	}
}
