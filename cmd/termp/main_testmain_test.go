package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

// hostEnviron is the environment before TestMain redirects it, for tests that
// run the go tool and need its real caches.
var hostEnviron []string

// refuseServiceManager ends the run when a test reaches launchctl, systemctl or schtasks.
// Without a definition in the test's home these still act on the developer's own autostart,
// by its label (#1012). A test that needs autostart gives newAutostartManager a scripted
// runner; withoutAutostart is the simplest.
func refuseServiceManager(_ context.Context, name string, args ...string) *exec.Cmd {
	panic(fmt.Sprintf("a test reached the real service manager (#1012): %s %s", name, strings.Join(args, " ")))
}

// absentRunner answers that nothing is installed or loaded.
type absentRunner struct{}

func (absentRunner) Run(string, ...string) ([]byte, error) {
	return []byte("Could not find service"), matrixExit(1)
}

func withoutAutostart(t *testing.T) {
	t.Helper()
	old := newAutostartManager
	newAutostartManager = func() autostartManager {
		return service.Manager{GOOS: runtime.GOOS, Runner: absentRunner{}, Executable: "/opt/termp"}
	}
	t.Cleanup(func() { newAutostartManager = old })
}

// The managers the product uses by default must hit the guard, on every OS.
func TestDefaultManagerNeverReachesTheRealServiceManager(t *testing.T) {
	runners := map[string]service.Runner{
		"NewManager":          service.NewManager().Runner,
		"newAutostartManager": newAutostartManager().(service.Manager).Runner,
	}
	for name, runner := range runners {
		for _, program := range []string{"launchctl", "systemctl", "schtasks"} {
			for way, run := range map[string]func(){
				"Run":        func() { _, _ = runner.Run(program, "guard-check") },
				"RunContext": func() { _, _ = runner.(service.ExecRunner).RunContext(t.Context(), program, "guard-check") },
			} {
				func() {
					defer func() {
						if got := fmt.Sprint(recover()); !strings.Contains(got, program+" guard-check") {
							t.Errorf("%s: %s %s was not refused: %s", name, way, program, got)
						}
					}()
					run()
				}()
			}
		}
	}
}

// TestMain redirects user cache and runtime paths away from the developer's
// real ones.
//
// runAutomaticUpdate reaches the state file through updatepkg.DefaultCachePath
// rather than an injected path, so any test that drives it — the periodic-loop
// tests among them — read and *wrote* whatever cache the ambient environment
// pointed at. Probed on this branch before the redirect: a seeded
// ~/.cache/termp/update-check.json holding a recorded attempt for 9.9.9 came
// out of `go test ./cmd/termp` with the attempt deleted. No network call was
// involved; the damage was local state.
//
// Tests that need a specific cache location still override XDG_CACHE_HOME with
// t.Setenv, which wins over this. HOME and XDG_RUNTIME_DIR must be redirected
// too: on darwin, os.UserCacheDir ignores XDG_CACHE_HOME and resolves beneath
// $HOME/Library/Caches, and pidFilePath does not go through
// updatepkg.DefaultCachePath. Without those redirects, stop-path tests can read
// and signal the developer's real daemon (issue #590).
//
// XDG_STATE_HOME and XDG_CONFIG_HOME get the same treatment for the same
// reason, closing the part of that defect class #590 left open:
// config.DefaultPath (internal/config/config.go), usage.StatePath
// (internal/usage/usage.go), detector.EpisodeStatePath
// (internal/detector/episode.go), and daemonDiscordStatePath (derived from
// usage's state directory, cmd/termp/main.go) all honor an exported
// XDG_STATE_HOME or XDG_CONFIG_HOME ahead of HOME. Redirecting only HOME, as
// above, is not enough: any developer or CI runner with either variable set
// in their ambient shell would otherwise have `go test ./cmd/termp` read and
// write their real config.toml, usage.json, presence.json, and discord.json.
// It is dormant on a machine that happens not to export them, which is
// exactly how the #590 fix still missed it. os.Setenv unconditionally
// overwrites whatever the ambient shell exported, so a hostile inherited
// value is replaced rather than merely shadowed. See
// TestPIDFilePathStaysInsideTestTree, which now also asserts these paths.
//
// XDG_STATE_HOME and XDG_CONFIG_HOME do nothing on Windows, though: both
// config.defaultPathFor and usage/detector's Windows path functions take an
// early `goos == "windows"` branch (internal/config/config.go,
// internal/usage/usage.go, internal/detector/episode.go) before ever
// consulting those two variables, so on that platform the redirect above is
// a no-op — closing #616 there needs the actual Windows-native variables:
// APPDATA, which os.UserConfigDir reads for config's native
// (%AppData%\termp\config.toml) path, and USERPROFILE, which os.UserHomeDir
// reads for every package's legacy home-relative fallback path
// (%USERPROFILE%\.config\termp\config.toml,
// %USERPROFILE%\.local\state\termp\{usage,presence}.json). LOCALAPPDATA
// (already redirected above) already covers usage/detector's Windows native
// path via os.UserCacheDir, so those two were only exposed through the
// legacy fallback; APPDATA was not covered at all, so config.toml's native
// Windows path escaped unconditionally. Windows env var lookups are
// case-insensitive, so os.Setenv("APPDATA", ...) here is read by
// os.UserConfigDir's internal Getenv("AppData") on a real Windows host.
func TestMain(m *testing.M) {
	// The daemon executable is this binary under test, so a launch would rerun
	// the suite and multiply (#744). Refuse to launch, and refuse to be launched.
	refused := errors.New("starting a daemon is refused under go test (#744)")
	if slices.Contains(os.Args, "--"+detachedChildFlag) {
		fmt.Fprintln(os.Stderr, refused)
		os.Exit(1)
	}
	startDetachedProcess = func(*exec.Cmd) error { return refused }
	execDaemon = func(string, []string, []string) error { return refused }
	service.ExecCommand = refuseServiceManager
	hostEnviron = os.Environ()
	// A test binary started by a test ends with its parent, which may be killed
	// before it can clean up (#901). On Windows the parent id never changes.
	if parent := os.Getenv("TERMP_TEST_PARENT"); parent != "" {
		go func() {
			for strconv.Itoa(os.Getppid()) == parent {
				time.Sleep(100 * time.Millisecond)
			}
			os.Exit(1)
		}()
	}
	if err := os.Setenv("TERMP_TEST_PARENT", strconv.Itoa(os.Getpid())); err != nil {
		panic(err)
	}
	// A test binary started by a test makes its tree inside its parent's, because
	// a helper that is killed, panics or calls os.Exit never removes its own (#875).
	testRoot, err := os.MkdirTemp(os.Getenv("TERMP_TEST_ROOT"), "termp-test-cache")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("TERMP_TEST_ROOT", testRoot); err != nil {
		panic(err)
	}
	// Nothing exists here. Without it the Discord dialer searches the real temp
	// folders, or the fixed pipe names on Windows, and finds a running client (#875).
	if err := os.Setenv("DISCORD_IPC_PATH", filepath.Join(testRoot, "no-discord")); err != nil {
		panic(err)
	}
	home := filepath.Join(testRoot, "home")
	runtimeDir := filepath.Join(testRoot, "run")
	localAppData := filepath.Join(testRoot, "local")
	xdgConfigHome := filepath.Join(testRoot, "xdg-config")
	xdgStateHome := filepath.Join(testRoot, "xdg-state")
	roamingAppData := filepath.Join(testRoot, "roaming")
	for _, dir := range []string{
		home,
		filepath.Join(home, "Library", "Caches"),
		runtimeDir,
		localAppData,
		xdgConfigHome,
		xdgStateHome,
		roamingAppData,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			panic(err)
		}
	}
	if err := os.Setenv("HOME", home); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_RUNTIME_DIR", runtimeDir); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CACHE_HOME", testRoot); err != nil {
		panic(err)
	}
	// DefaultCachePath prefers XDG_CACHE_HOME on every platform, but belt and
	// braces for Windows: with it unset there, os.UserCacheDir reads
	// LOCALAPPDATA, so redirect that too.
	if err := os.Setenv("LOCALAPPDATA", localAppData); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", xdgConfigHome); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_DATA_HOME", filepath.Join(testRoot, "data")); err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_STATE_HOME", xdgStateHome); err != nil {
		panic(err)
	}
	// APPDATA backs config's native Windows path (os.UserConfigDir) and
	// USERPROFILE backs every package's legacy home-relative Windows
	// fallback path (os.UserHomeDir) — see the package comment above (#616).
	if err := os.Setenv("APPDATA", roamingAppData); err != nil {
		panic(err)
	}
	if err := os.Setenv("USERPROFILE", home); err != nil {
		panic(err)
	}
	// The default runs this test binary with --version.
	nextDaemonVersion = func(context.Context) (string, error) {
		return "", errors.New("nextDaemonVersion is not stubbed")
	}
	testSignalRoot = testRoot
	commandSignalTermpProcessAtPath = guardedTestSignalTermpProcessAtPath
	code := m.Run()
	os.RemoveAll(testRoot)
	os.Exit(code)
}
