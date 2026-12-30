//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestInstalledUpdateRestartsTheRealDaemon runs real termp binaries: a 1.0.0
// daemon installs 1.1.0 through a stand-in downloader, and must move onto it
// with no command. The service modes use the exact arguments of the launchd and
// systemd definitions, with this test as the supervisor: a daemon that exited
// would be reaped here, as it would be by the service manager.
func TestInstalledUpdateRestartsTheRealDaemon(t *testing.T) {
	builds := t.TempDir()
	for _, v := range []string{"1.0.0", "1.1.0"} {
		build := exec.Command("go", "build", "-ldflags", "-X main.version="+v, "-o", filepath.Join(builds, v), ".")
		build.Env = append(hostEnviron, "GOFLAGS=-buildvcs=false")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build termp %s: %v\n%s", v, err, out)
		}
	}

	for name, args := range map[string][]string{
		"started by hand": nil,
		"launchd job":     {"start", "--foreground", "--internal-daemon-log"},
		"systemd unit":    {"start", "--foreground"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			mkdir := func(name string) string {
				dir := filepath.Join(root, name)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				return dir
			}
			write := func(path, content string, mode os.FileMode) {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			termp := filepath.Join(mkdir("bin"), "termp")
			if out, err := exec.Command("cp", filepath.Join(builds, "1.0.0"), termp).CombinedOutput(); err != nil {
				t.Fatalf("install 1.0.0: %v\n%s", err, out)
			}
			stubs, installs := mkdir("stubs"), filepath.Join(root, "installs")
			write(filepath.Join(stubs, "launchctl"), "#!/bin/sh\nexit 1\n", 0o755)
			write(filepath.Join(stubs, "systemctl"), "#!/bin/sh\nexit 1\n", 0o755)
			write(filepath.Join(stubs, "curl"), fmt.Sprintf(`#!/bin/sh
while [ "$1" != -o ]; do shift; done
cat >"$2" <<'INSTALLER'
echo run >>'%s'
cp '%s' "$BINDIR/termp.new" && mv -f "$BINDIR/termp.new" "$BINDIR/termp"
INSTALLER
`, installs, filepath.Join(builds, "1.1.0")), 0o755)

			// Every known tool is off, so the daemon is idle whatever the
			// machine running this test has open.
			reg, err := registry.New()
			if err != nil {
				t.Fatal(err)
			}
			var cfg strings.Builder
			cfg.WriteString("auto_update = true\nscan_interval = \"1s\"\n")
			for _, tool := range reg.Tools() {
				fmt.Fprintf(&cfg, "[tools.%q]\nenabled = false\n", tool.ID)
			}
			write(filepath.Join(root, "config/termp/config.toml"), cfg.String(), 0o600)
			// A fresh cached check: the daemon makes no network request.
			cache := filepath.Join(root, "cache/termp/update-check.json")
			write(cache, fmt.Sprintf(`{"checked_at":%q,"latest_version":"v1.1.0"}`, time.Now().Format(time.RFC3339)), 0o600)

			env := []string{
				"HOME=" + mkdir("home"), "TMPDIR=" + mkdir("tmp"), "PATH=" + stubs + ":/usr/bin:/bin",
				"DISCORD_IPC_PATH=" + filepath.Join(root, "no-discord"), "XDG_RUNTIME_DIR=" + mkdir("run"),
				"XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_CACHE_HOME=" + filepath.Join(root, "cache"),
				"XDG_STATE_HOME=" + mkdir("state"), "XDG_DATA_HOME=" + mkdir("data"),
			}
			command := func(args ...string) *exec.Cmd {
				cmd := exec.Command(termp, args...)
				cmd.Env = env
				return cmd
			}
			stderrPath := filepath.Join(root, "stderr.log")
			stderr, err := os.Create(stderrPath)
			if err != nil {
				t.Fatal(err)
			}
			defer stderr.Close()

			pidPath := filepath.Join(root, "run/termp.pid")
			exited := make(chan struct{})
			var pid int
			if args == nil {
				if out, err := command("start").CombinedOutput(); err != nil {
					t.Fatalf("termp start: %v\n%s", err, out)
				}
				if pid, err = readPID(pidPath); err != nil {
					t.Fatal(err)
				}
			} else {
				daemon := command(args...)
				daemon.Stderr = stderr
				if err := daemon.Start(); err != nil {
					t.Fatal(err)
				}
				pid = daemon.Process.Pid
				go func() { _ = daemon.Wait(); close(exited) }()
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

			logs := func() string {
				var all strings.Builder
				for _, path := range []string{stderrPath, filepath.Join(root, "home/Library/Logs/termp.log"), filepath.Join(root, "cache/termp/termp.log")} {
					data, _ := os.ReadFile(path)
					all.Write(data)
				}
				return all.String()
			}
			deadline := time.Now().Add(30 * time.Second)
			for !strings.Contains(logs(), "daemon started: version=1.1.0") {
				if time.Now().After(deadline) {
					t.Fatalf("daemon did not move onto 1.1.0:\n%s", logs())
				}
				time.Sleep(50 * time.Millisecond)
			}
			// Long enough for further scans, so a restart loop would show.
			time.Sleep(3 * time.Second)

			select {
			case <-exited:
				t.Fatal("the supervised process exited instead of restarting in place")
			default:
			}
			if owner, err := readPID(pidPath); err != nil || owner != pid {
				t.Errorf("PID file = %d, %v; want the original pid %d", owner, err, pid)
			}
			if got := strings.Count(logs(), "daemon started:"); got != 2 {
				t.Errorf("daemon started %d times, want 2 (1.0.0 then 1.1.0):\n%s", got, logs())
			}
			if data, _ := os.ReadFile(installs); string(data) != "run\n" {
				t.Errorf("installer runs = %q, want one", data)
			}
			if data, _ := os.ReadFile(cache); !strings.Contains(string(data), `"previous_version":"1.0.0","version":"1.1.0"`) {
				t.Errorf("no record of the update: %s", data)
			}
			if out, err := command("start").CombinedOutput(); err == nil || !strings.Contains(string(out), fmt.Sprintf("already running with pid %d", pid)) {
				t.Errorf("a second start was not refused: %v\n%s", err, out)
			}
			if out, err := command("stop").CombinedOutput(); err != nil || !strings.Contains(string(out), fmt.Sprintf("stopped (pid %d)", pid)) {
				t.Errorf("termp stop: %v\n%s", err, out)
			}
			if t.Failed() {
				t.Logf("%s\n%s", runtime.GOOS, logs())
			}
		})
	}
}
