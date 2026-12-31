//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

// TestInstalledUpdateRestartsTheRealDaemon runs real termp binaries: a 1.0.0
// daemon installs 1.1.0 through a stand-in downloader, and must move onto it
// with no command. The service modes use the exact arguments of the launchd and
// systemd definitions, with this test as the supervisor: a daemon that exited
// would be reaped here, as it would be by the service manager.
func TestInstalledUpdateRestartsTheRealDaemon(t *testing.T) {
	builds := t.TempDir()
	for _, v := range []string{"1.0.0", "1.1.0"} {
		build := exec.Command("go", "build", lifelineTag, "-ldflags", "-X main.version="+v, "-o", filepath.Join(builds, v), ".")
		build.Env = append(hostEnviron, "GOFLAGS=-buildvcs=false")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build termp %s: %v\n%s", v, err, out)
		}
	}

	for name, args := range map[string][]string{
		"started by hand": nil,
		"launchd job":     {"start", "--foreground", "--internal-daemon-log"},
		"systemd unit":    {"start", "--foreground"},
		"typed bare name": {"start", "--foreground"},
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
mv '%s' '%s'
INSTALLER
`, installs, filepath.Join(builds, "1.1.0"), filepath.Join(root, "other"), filepath.Join(stubs, "termp")), 0o755)
			// Another termp that lands earlier on PATH during the update (issue #827).
			otherRuns := filepath.Join(root, "other-runs")
			write(filepath.Join(root, "other"), fmt.Sprintf("#!/bin/sh\necho run >>'%s'\n", otherRuns), 0o755)

			write(filepath.Join(root, "config/termp/config.toml"), idleAutoUpdateConfig(t), 0o600)
			// A fresh cached check: the daemon makes no network request.
			cache := filepath.Join(root, "cache/termp/update-check.json")
			write(cache, fmt.Sprintf(`{"checked_at":%q,"latest_version":"v1.1.0"}`, time.Now().Format(time.RFC3339)), 0o600)

			env := []string{
				"HOME=" + mkdir("home"), "TMPDIR=" + mkdir("tmp"), "PATH=" + stubs + ":" + filepath.Dir(termp) + ":/usr/bin:/bin",
				"DISCORD_IPC_PATH=" + filepath.Join(root, "no-discord"), "XDG_RUNTIME_DIR=" + mkdir("run"),
				"XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_CACHE_HOME=" + filepath.Join(root, "cache"),
				"XDG_STATE_HOME=" + mkdir("state"), "XDG_DATA_HOME=" + mkdir("data"),
				replacedPIDEnv + "=1", // stale, never the daemon's PID (issue #826)
			}
			alive := lifeline(t)
			command := func(args ...string) *exec.Cmd {
				cmd := exec.Command(termp, args...)
				cmd.Env, cmd.ExtraFiles = env, alive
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
				if name == "typed bare name" {
					daemon.Args[0] = "termp"
				}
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
			if data, err := os.ReadFile(otherRuns); err == nil {
				t.Errorf("the other termp on PATH ran: %q", data)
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

// idleAutoUpdateConfig turns every known tool off, so the daemon is idle
// whatever the machine running the test has open.
func idleAutoUpdateConfig(t *testing.T) string {
	t.Helper()
	reg, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	var cfg strings.Builder
	cfg.WriteString("auto_update = true\nscan_interval = \"1s\"\n")
	for _, tool := range reg.Tools() {
		fmt.Fprintf(&cfg, "[tools.%q]\nenabled = false\n", tool.ID)
	}
	return cfg.String()
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// inProcessDaemonState isolates a 1.0.0 daemon that start runs in this process,
// with 1.1.0 released, and returns its log. The caller stubs execDaemon.
func inProcessDaemonState(t *testing.T) *lockedBuffer {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "HOME"} {
		t.Setenv(name, filepath.Join(root, name))
	}
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(root, "no-discord"))
	t.Setenv("NO_UPDATE_CHECK", "")
	_ = os.Unsetenv("NO_UPDATE_CHECK")
	// An installer that does nothing, so no code path can download.
	t.Setenv("PATH", filepath.Join(root, "stubs")+":/usr/bin:/bin")
	for path, file := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		"stubs/curl":                             {"#!/bin/sh\nwhile [ \"$1\" != -o ]; do shift; done\necho exit 0 >\"$2\"\n", 0o755},
		"XDG_CONFIG_HOME/termp/config.toml":      {idleAutoUpdateConfig(t), 0o600},
		"XDG_CACHE_HOME/termp/update-check.json": {fmt.Sprintf(`{"checked_at":%q,"latest_version":"v1.1.0"}`, time.Now().Format(time.RFC3339)), 0o600},
	} {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file.content), file.mode); err != nil {
			t.Fatal(err)
		}
	}

	oldExec, oldVersion, oldVerbose, oldChecker, oldNext := execDaemon, version, verbose, releaseChecker, nextDaemonVersion
	logs := &lockedBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() {
		execDaemon, version, verbose, releaseChecker, nextDaemonVersion = oldExec, oldVersion, oldVerbose, oldChecker, oldNext
		log.SetOutput(os.Stderr)
	})
	version, releaseChecker = "1.0.0", updatepkg.NewChecker(nil, updatepkg.DefaultCachePath())
	return logs
}

// TestDaemonSurvivesARestartThatCannotGoAhead runs the real start command in
// this process, so the race detector sees the second run loop too.
func TestDaemonSurvivesARestartThatCannotGoAhead(t *testing.T) {
	for _, foreignOwner := range []bool{false, true} {
		name, reason := "exec fails", "exec refused"
		if foreignOwner {
			name, reason = "PID file belongs to another daemon", "the PID file belongs to another daemon"
		}
		t.Run(name, func(t *testing.T) {
			logs := inProcessDaemonState(t)
			var execs atomic.Int32
			execDaemon = func(string, []string, []string) error { execs.Add(1); return errors.New("exec refused") }
			nextDaemonVersion = func(context.Context) (string, error) {
				if foreignOwner {
					_ = os.Remove(pidFilePath())
					if err := writePID(pidFilePath(), os.Getppid()); err != nil {
						t.Error(err)
					}
				}
				return "1.1.0", nil
			}

			done := make(chan error, 1)
			go func() { done <- start([]string{"--foreground", "--verbose"}) }()
			// Two full scans after the refusal: the second run loop detects.
			deadline := time.Now().Add(30 * time.Second)
			for {
				_, after, refused := strings.Cut(logs.String(), reason)
				if refused && strings.Count(after, "process scan: ") >= 2 && strings.Contains(after, "scan result: none") {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("daemon stopped: %v\n%s", err, logs)
				case <-time.After(50 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					t.Fatalf("daemon is not detecting after the refusal:\n%s", logs)
				}
			}
			wantOwner, wantExecs := os.Getpid(), int32(1)
			if foreignOwner {
				wantOwner, wantExecs = os.Getppid(), 0
			}
			if owner, err := readPID(pidFilePath()); err != nil || owner != wantOwner {
				t.Errorf("PID file = %d, %v; want %d", owner, err, wantOwner)
			}
			if got := execs.Load(); got != wantExecs {
				t.Errorf("exec attempted %d times, want %d", got, wantExecs)
			}
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("start() = %v after SIGTERM", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("daemon did not stop on SIGTERM")
			}
		})
	}
}

// A restart moment that arrives while auto_update is off, or while the config
// is broken, is not used up: the reload that fixes it brings the restart, with
// no detection in between (issue #824).
func TestSkippedRestartHappensOnceTheConfigAllowsIt(t *testing.T) {
	for name, tt := range map[string]struct {
		edit   func(good string) string
		reload string
	}{
		"auto_update off then on":   {func(good string) string { return strings.Replace(good, "auto_update = true", "auto_update = false", 1) }, "config reloaded"},
		"invalid config then fixed": {func(good string) string { return good + "[broken\n" }, "config reload failed"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := inProcessDaemonState(t)
			// Not Fatal: the daemon has to be stopped below either way.
			waitForLog := func(text string) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); !strings.Contains(logs.String(), text); time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Errorf("no %q in the daemon log:\n%s", text, logs)
						return
					}
				}
			}
			configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "termp/config.toml")
			// An explicit enabled is applied at once at startup. Without it the first
			// reload changes the detector, which detects again and hides the bug.
			good := "enabled = true\n" + idleAutoUpdateConfig(t)
			save := func(content string) {
				if err := os.WriteFile(configPath+".new", []byte(content), 0o600); err != nil {
					t.Error(err)
				}
				if err := os.Rename(configPath+".new", configPath); err != nil {
					t.Error(err)
				}
			}
			save(good)
			var execs atomic.Int32
			execDaemon = func(string, []string, []string) error { execs.Add(1); return errors.New("exec refused") }
			// The user edits the config while the daemon confirms the install.
			var edit sync.Once
			nextDaemonVersion = func(context.Context) (string, error) {
				edit.Do(func() {
					waitForLog("scan result: none")
					save(tt.edit(good))
					waitForLog(tt.reload)
				})
				return "1.1.0", nil
			}

			done := make(chan error, 1)
			go func() { done <- start([]string{"--foreground", "--verbose"}) }()
			const skipped = "restart for v1.1.0 skipped"
			waitForLog(skipped)
			time.Sleep(2500 * time.Millisecond) // two more scans: a skipped restart must not spin
			// One attempt when the install finished, and one per reload at most.
			skips, reloads := strings.Count(logs.String(), skipped), strings.Count(logs.String(), "config reloaded")
			if skips > 1+reloads || execs.Load() != 0 {
				t.Errorf("%d skips after %d reloads, and %d execs while the config refuses", skips, reloads, execs.Load())
			}
			save(good)
			waitForLog("exec refused")
			if got := execs.Load(); got != 1 {
				t.Errorf("exec attempted %d times, want 1", got)
			}
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("start() = %v after SIGTERM", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("daemon did not stop on SIGTERM")
			}
		})
	}
}

// SIGTERM during the version check, through the real start command: the stop is
// not held up, and the next start installs the release again, once (issue #828).
func TestSIGTERMDuringConfirmationLeavesTheReleaseToTheNextStart(t *testing.T) {
	logs := inProcessDaemonState(t)
	execDaemon = func(string, []string, []string) error {
		t.Error("restarted onto an unconfirmed release")
		return errors.New("exec refused")
	}
	const installed = "automatic update installed v1.1.0"
	for starts := 1; starts <= 2; starts++ {
		checking := make(chan struct{})
		var checks atomic.Int32
		nextDaemonVersion = func(ctx context.Context) (string, error) {
			if checks.Add(1) == 1 {
				return "1.0.0", nil // before the install
			}
			close(checking)
			<-ctx.Done()
			return "", ctx.Err()
		}
		done := make(chan error, 1)
		go func() { done <- start([]string{"--foreground", "--verbose"}) }()
		inWindow := false
		select {
		case <-checking:
			inWindow = true
		case <-time.After(10 * time.Second):
			t.Errorf("start %d never checked an install:\n%s", starts, logs)
		}
		// What a process that is gone at once leaves behind.
		attempt, ok := updatepkg.ReadAutomaticUpdateAttempt(updatepkg.DefaultCachePath())
		if !ok || attempt.Error == "" || attempt.Confirmed {
			t.Errorf("record during the check = %+v, %t, want an unconfirmed release", attempt, ok)
		}
		stopped := time.Now()
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("start() = %v after SIGTERM", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("daemon did not stop on SIGTERM")
		}
		t.Logf("start %d stopped in %s", starts, time.Since(stopped))
		if got := strings.Count(logs.String(), installed); !inWindow || got != starts {
			t.Fatalf("%d installs after %d starts, want one each", got, starts)
		}
		if after, _ := updatepkg.ReadAutomaticUpdateAttempt(updatepkg.DefaultCachePath()); after != attempt {
			t.Errorf("the stop changed the record from %+v to %+v", attempt, after)
		}
	}
}
