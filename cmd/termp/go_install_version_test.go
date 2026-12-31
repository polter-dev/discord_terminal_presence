package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
)

func TestReleaseVersion(t *testing.T) {
	const pseudo = "20261230120000-0123456789ab"
	for _, tt := range []struct{ stamped, module, want string }{
		{"dev", "v1.2.3", "v1.2.3"},
		{"dev", "v1.2.3-rc.1", "v1.2.3-rc.1"},
		{"dev", "", "dev"},
		{"dev", "(devel)", "dev"},
		{"dev", "v0.0.0-" + pseudo, "dev"},
		{"dev", "v1.2.4-0." + pseudo, "dev"},
		{"dev", "v1.2.3-rc.1.0." + pseudo, "dev"},
		{"dev", "v1.2.4-0." + pseudo + "+dirty", "dev"},
		{"dev", "v1.2.3+dirty", "dev"},
		{"dev", "v2.0.0+incompatible", "dev"},
		{"dev", "1.2.3", "dev"},
		{"dev", "v1.2", "dev"},
		{"1.2.3", "v9.9.9", "1.2.3"}, // release archives and packages are stamped
	} {
		got := releaseVersion(tt.stamped, func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Version: tt.module}}, true
		})
		if got != tt.want {
			t.Errorf("releaseVersion(%q, %q) = %q, want %q", tt.stamped, tt.module, got, tt.want)
		}
	}
	if got := releaseVersion("dev", func() (*debug.BuildInfo, bool) { return nil, false }); got != "dev" {
		t.Errorf("releaseVersion without build info = %q, want dev", got)
	}
}

// A login service usually has no Go on its PATH, and does not see a GOBIN set
// in the shell. `termp status` must then name the command that works, and the
// release installer must not replace the source build (issue #762).
func TestAutomaticUpdateOfSourceBuildWithoutGoIsReported(t *testing.T) {
	for _, tt := range []struct {
		method updatepkg.InstallMethod
		want   string
	}{
		{updatepkg.InstallGo, `exec: "go": executable file not found`},
		{updatepkg.InstallGeneric, "skipped for v1.1.0"},
	} {
		t.Run(string(tt.method), func(t *testing.T) {
			t.Setenv("NO_UPDATE_CHECK", "")
			_ = os.Unsetenv("NO_UPDATE_CHECK")
			t.Setenv("PATH", t.TempDir())
			builtFromSource = true
			t.Cleanup(func() { builtFromSource = false })
			statePath := filepath.Join(t.TempDir(), "update-check.json")
			checker := updatepkg.NewChecker(fixedReleaseSource("v1.1.0"), statePath)
			checker.DetectInstall = func() updatepkg.InstallMethod { return tt.method }
			cfg := config.Default()
			cfg.AutoUpdate = true
			// Not Windows, where a generic install is refused earlier.
			if target, _ := runAutomaticUpdateWithStatePathForPlatform(t.Context(), cfg, "v1.0.0", checker, updatepkg.ExecRunner{}, statePath, "linux"); target != "" {
				t.Errorf("update to %s reported as installed", target)
			}
			got := automaticUpdateFailure(statePath, "v1.0.0")
			for _, want := range []string{tt.want, "run `termp update` manually"} {
				if !strings.Contains(got, want) {
					t.Errorf("status %q does not contain %q", got, want)
				}
			}
		})
	}
}

// TestGoInstalledCopyIsOfferedUpdates builds termp the way `go install
// module@v1.0.0` leaves it: a release in the build info and no stamped version
// (issue #762). The tag exists only in a throwaway repository.
func TestGoInstalledCopyIsOfferedUpdates(t *testing.T) {
	root := t.TempDir()
	src, gopath := filepath.Join(root, "src"), filepath.Join(root, "gopath")
	for _, dir := range []string{"cmd", "internal"} {
		if err := os.CopyFS(filepath.Join(src, dir), os.DirFS(filepath.Join("..", "..", dir))); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	termp := filepath.Join(gopath, "bin", "termp")
	if runtime.GOOS == "windows" {
		termp += ".exe"
	}
	run := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = src
		cmd.Env = slices.Concat(env, []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"})
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	// Under a git hook, inherited GIT_ variables name the developer's repository.
	// Put them back, aimed at a decoy, and drop them all for every child (#875).
	decoy := filepath.Join(root, "decoy")
	withoutGitVars := func(env []string) []string {
		return slices.DeleteFunc(slices.Concat(env, []string{
			"GIT_DIR=" + filepath.Join(decoy, ".git"),
			"GIT_WORK_TREE=" + src,
			"GIT_INDEX_FILE=" + filepath.Join(decoy, ".git", "index"),
		}), func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
	}
	testEnv, goEnv := withoutGitVars(os.Environ()), withoutGitVars(hostEnviron)
	run(testEnv, "git", "init", "-q", decoy)
	for _, args := range [][]string{
		{"git", "init", "-q"},
		{"git", "add", "."},
		{"git", "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-q", "-m", "release"},
		{"git", "tag", "v1.0.0"},
	} {
		run(testEnv, args...)
	}
	run(goEnv, "go", "build", "-buildvcs=true", "-o", termp, "./cmd/termp")
	if got := run(testEnv, "git", "-C", decoy, "for-each-ref") + run(testEnv, "git", "-C", decoy, "ls-files"); got != "" {
		t.Errorf("the test's git wrote to the repository named by inherited GIT_ variables:\n%s", got)
	}

	// A fresh cached check: the command makes no network request.
	cache := filepath.Join(root, "cache")
	if err := os.MkdirAll(filepath.Join(cache, "termp"), 0o700); err != nil {
		t.Fatal(err)
	}
	entry := fmt.Sprintf(`{"checked_at":%q,"latest_version":"v1.1.0"}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(cache, "termp", "update-check.json"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_UPDATE_CHECK", "")
	_ = os.Unsetenv("NO_UPDATE_CHECK")
	env := append(os.Environ(), "XDG_CACHE_HOME="+cache, "GOPATH="+gopath, "HTTPS_PROXY=http://127.0.0.1:9")
	stdout, stderr, err := runChild(childTimeout, "", env, termp, "version")
	if err != nil {
		t.Fatalf("termp version: %v", err)
	}
	for _, want := range []string{"v1.0.0\n", "Update available: v1.0.0 -> v1.1.0", "cmd/termp@v1.1.0"} {
		if out := stdout + stderr; !strings.Contains(out, want) {
			t.Errorf("termp version does not contain %q:\n%s", want, out)
		}
	}
}
