package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/usage"
)

type fakeSource struct {
	mu     sync.Mutex
	latest string
	err    error
	calls  int
}

type recordingRunner struct {
	command  Command
	commands []Command
	calls    int
	err      error
}

type skippedUpdateError struct{}

func (skippedUpdateError) Error() string { return "update skipped" }

func (skippedUpdateError) AutomaticUpdateSkipped() bool { return true }

func (r *recordingRunner) Run(_ context.Context, command Command, _ io.Reader, _, _ io.Writer) error {
	r.calls++
	r.command = command
	r.commands = append(r.commands, command)
	if r.err != nil {
		return r.err
	}
	if command.Name == "curl" {
		for i, arg := range command.Args {
			if arg == "-o" && i+1 < len(command.Args) {
				return os.WriteFile(command.Args[i+1], []byte("#!/bin/sh\n"), 0o600)
			}
		}
	}
	return nil
}

func (s *fakeSource) Latest(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.latest, s.err
}

func (s *fakeSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func requireSymlink(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlinks unavailable on this account: %v", err)
	}
}

func TestIsNewerSemver(t *testing.T) {
	tests := []struct {
		name    string
		current string
		latest  string
		want    bool
	}{
		{name: "patch", current: "1.2.3", latest: "1.2.4", want: true},
		{name: "v prefix", current: "v1.2.3", latest: "v2.0.0", want: true},
		{name: "build metadata ignored", current: "1.2.3+abc123", latest: "1.2.3+def456", want: false},
		{name: "newer despite metadata", current: "1.2.3+abc123", latest: "1.2.4+def456", want: true},
		{name: "stable after prerelease", current: "1.2.3-rc.1", latest: "1.2.3", want: true},
		{name: "prerelease numeric", current: "1.2.3-rc.2", latest: "1.2.3-rc.10", want: true},
		{name: "older", current: "2.0.0", latest: "1.9.9", want: false},
		{name: "equal", current: "1.2.3", latest: "1.2.3", want: false},
		{name: "dev", current: "dev", latest: "99.0.0", want: false},
		{name: "invalid current", current: "main", latest: "1.0.0", want: false},
		{name: "invalid latest", current: "1.0.0", latest: "release", want: false},
		{name: "invalid leading zero", current: "1.0.0", latest: "1.01.0", want: false},
		{name: "invalid metadata", current: "1.0.0", latest: "1.0.1+", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNewer(tt.current, tt.latest); got != tt.want {
				t.Fatalf("IsNewer(%q, %q) = %t, want %t", tt.current, tt.latest, got, tt.want)
			}
		})
	}
}

// The Makefile stamps `git describe --tags --always --dirty`. Output past a tag is
// a development build (issue #798), and so is a GoReleaser snapshot (issue #933);
// every other version keeps its meaning.
func TestDescribeVersionsAreDevelopmentBuilds(t *testing.T) {
	sha1, sha256 := strings.Repeat("0123456789", 4), strings.Repeat("0123456789abcdef", 4)
	for _, tt := range []struct {
		version string
		updates bool
	}{
		{"dev", false},
		{"v1.0.0-3-gabc1234", false},
		{"1.0.0-3-gabc1234", false},
		{" v1.0.0-3-gabc1234 ", false},
		{"v1.0.0-3-g1234", false}, // git's shortest abbreviation
		{"v1.0.0-1234-g" + sha1, false},
		{"v1.0.0-1-g" + sha256, false},
		{"v1.0.0-0-gabc1234", false}, // --long at the tag
		{"v1.0.0-dirty", false},
		{"v1.0.0-3-gabc1234-dirty", false},
		{"v1.0.0-rc.1-3-gabc1234", false},
		{"v1.0.0-rc.1-dirty", false},
		{"v1.0.0+build-3-gabc1234", false},
		{"abc1234", false}, // no tag to describe
		{"abc1234-dirty", false},
		{"1234567", false},
		{"0.1.4-SNAPSHOT-30f8a53", false}, // at the tag or past it
		{"v0.1.4-SNAPSHOT-30f8a53", false},
		{" 0.1.4-SNAPSHOT-30f8a53 ", false},
		{"0.1.4-SNAPSHOT-0123456", false},
		{"0.1.4-SNAPSHOT-1234", false},
		{"0.1.4-SNAPSHOT-" + sha1, false},
		{"0.1.4-SNAPSHOT-" + sha256, false},
		{"0.2.0-rc.1-SNAPSHOT-30f8a53", false},
		{"0.1.4+build-SNAPSHOT-30f8a53", false},
		{"0.0.0-SNAPSHOT-30f8a53", false}, // no tag
		{"0.0.0-SNAPSHOT-none", false},    // no git repository

		{"v0.1.4", true},
		{"0.1.4", true}, // GoReleaser stamps the tag without its "v"
		{"v1.0.0", true},
		{"v1.0.0-rc.1", true},
		{"v1.0.0-beta.2", true},
		{"v1.0.0-rc1", true},
		{"v1.0.0+dirty", true},
		{"v1.0.0-3-gamma", true},
		{"v1.0.0-1-g1", true},
		{"v1.0.0-1-gabc", true},
		{"v1.0.0-3-gABC1234", true},
		{"v1.0.0-3-gabc1234.1", true},
		{"v1.0.0-3-gabc1234-rc1", true},
		{"v1.0.0-3-abc1234", true},
		{"v1.0.0-rc.3-gabc1234", true},
		{"v1.0.0-gabc1234", true},
		{"v1.0.0-rc.dirty", true},
		{"v1.0.0-dirty.1", true},
		{"v1.0.0-SNAPSHOT", true},
		{"v1.0.0-SNAPSHOT.1", true},
		{"v1.0.0-SNAPSHOT.30f8a53", true},
		{"v1.0.0-SNAPSHOT-1", true},
		{"v1.0.0-SNAPSHOT-abc", true},
		{"v1.0.0-SNAPSHOT-rc.1", true},
		{"v1.0.0-SNAPSHOT-nonesuch", true},
		{"v1.0.0-SNAPSHOT-30F8A53", true},
		{"v1.0.0-SNAPSHOT-30f8a53.1", true},
		{"v1.0.0-snapshot-30f8a53", true}, // GoReleaser writes upper case
		{"v1.0.0-rc.SNAPSHOT-30f8a53", true},
		// Valid pre-release tags the rule cannot tell from a development stamp.
		{"v1.0.0-3-gbeef", false},
		{"v1.0.0-rc.1-2-gface", false},
		{"v1.0.0-SNAPSHOT-20261231", false},
	} {
		t.Run(tt.version, func(t *testing.T) {
			if got := IsNewer(tt.version, "v99.0.0"); got != tt.updates {
				t.Errorf("IsNewer = %t, want %t", got, tt.updates)
			}
			source := &fakeSource{latest: "v99.0.0"}
			checker := NewChecker(source, filepath.Join(t.TempDir(), "update-check.json"))
			checker.DetectInstall = func() InstallMethod { return InstallGeneric }
			if _, err := checker.Latest(t.Context(), tt.version); (err == nil) != tt.updates {
				t.Errorf("Latest error = %v, want updates %t", err, tt.updates)
			}
			if got := source.callCount() != 0; got != tt.updates {
				t.Errorf("release source asked = %t, want %t", got, tt.updates)
			}
		})
	}
}

func TestIsDevelopmentVersion(t *testing.T) {
	for version, want := range map[string]bool{
		"dev":                     true,
		"v0.1.3-3-gabc1234":       true,
		"v0.1.4-dirty":            true,
		"0.1.4-SNAPSHOT-30f8a53":  true,
		"0.0.0-SNAPSHOT-none":     true,
		"":                        true,
		"abc1234":                 true, // git describe with no tag
		"junk":                    true,
		"v1.2":                    true,
		"0.1.4":                   false,
		"v0.1.4":                  false,
		"v0.2.0-rc.1":             false,
		"v0.1.4-snapshot-30f8a53": false,
	} {
		if got := IsDevelopmentVersion(version); got != want {
			t.Errorf("IsDevelopmentVersion(%q) = %t, want %t", version, got, want)
		}
	}
}

func TestSameVersion(t *testing.T) {
	tests := []struct {
		name  string
		left  string
		right string
		want  bool
	}{
		{name: "identical", left: "1.2.3", right: "1.2.3", want: true},
		{name: "v prefix on one side", left: "v1.1.0", right: "1.1.0", want: true},
		{name: "surrounding space", left: " 1.1.0 ", right: "v1.1.0", want: true},
		{name: "build metadata ignored", left: "1.2.3+abc123", right: "1.2.3+def456", want: true},
		{name: "different patch", left: "1.2.3", right: "1.2.4", want: false},
		{name: "prerelease is not the release", left: "1.2.3-rc.1", right: "1.2.3", want: false},
		{name: "bogus target vs real latest", left: "1.1.0", right: "0.1.3", want: false},
		// An unparseable version is the same as nothing, including itself:
		// it cannot be a release the source is offering.
		{name: "invalid left", left: "main", right: "1.0.0", want: false},
		{name: "invalid right", left: "1.0.0", right: "release", want: false},
		{name: "both invalid and equal", left: "main", right: "main", want: false},
		{name: "dev", left: "dev", right: "dev", want: false},
		{name: "empty", left: "", right: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SameVersion(tt.left, tt.right); got != tt.want {
				t.Fatalf("SameVersion(%q, %q) = %t, want %t", tt.left, tt.right, got, tt.want)
			}
			if got := SameVersion(tt.right, tt.left); got != tt.want {
				t.Fatalf("SameVersion(%q, %q) = %t, want %t (not symmetric)", tt.right, tt.left, got, tt.want)
			}
		})
	}
}

func TestGenericCommandPinsInstallerAndVersionToReleaseTag(t *testing.T) {
	const tag = "v1.2.3"
	command := GenericCommand(tag)
	if strings.Contains(command, "/main/") {
		t.Fatalf("generic command uses mutable main branch: %q", command)
	}
	if want := "raw.githubusercontent.com/polter-dev/discord_terminal_presence/" + tag + "/install.sh"; !strings.Contains(command, want) {
		t.Fatalf("generic command = %q, want tagged installer URL containing %q", command, want)
	}
	if !strings.Contains(command, "curl --proto '=https' --connect-timeout 10 --max-time 300 -fsSL") {
		t.Fatalf("generic command = %q, want bounded curl transfer", command)
	}
	if !strings.Contains(command, "VERSION="+tag+" sh") {
		t.Fatalf("generic command = %q, want installer version pinned to %q", command, tag)
	}
}

func TestGoCommandPinsReleaseTag(t *testing.T) {
	const tag = "v1.2.3"
	want := "go install github.com/polter-dev/discord_terminal_presence/cmd/termp@" + tag
	if got := GoCommand(tag); got != want {
		t.Fatalf("GoCommand(%q) = %q, want %q", tag, got, want)
	}
	for _, invalid := range []string{"", "latest", "v1.2.3; id"} {
		if got := GoCommand(invalid); got != "" {
			t.Fatalf("GoCommand(%q) = %q, want empty command", invalid, got)
		}
	}
}

func TestGenericUpdateRejectsUnsafeReleaseTagsWithoutRunning(t *testing.T) {
	for _, tag := range []string{"", "latest", "v1.2.3; id", "../v1.2.3", "v1.2.3\nmain"} {
		t.Run(strings.ReplaceAll(tag, "/", "_"), func(t *testing.T) {
			runner := &recordingRunner{}
			err := PerformUpdate(context.Background(), InstallGeneric, tag, runner, nil, io.Discard, io.Discard)
			if err == nil {
				t.Fatalf("PerformUpdate() accepted unsafe release tag %q", tag)
			}
			if runner.calls != 0 {
				t.Fatalf("PerformUpdate() ran command for unsafe release tag %q", tag)
			}
		})
	}
}

func TestPerformGenericUpdateUsesResolvedReleaseTag(t *testing.T) {
	t.Setenv("BINDIR", "/wrong/install/directory")
	runner := &recordingRunner{}
	err := PerformUpdate(context.Background(), InstallGeneric, "v2.3.4", runner, nil, io.Discard, io.Discard)
	if runtime.GOOS == "windows" {
		if err == nil || !strings.Contains(err.Error(), "not supported on Windows") ||
			!strings.Contains(err.Error(), "go install") {
			t.Fatalf("Windows generic update error = %v, want supported-path guidance", err)
		}
		if runner.calls != 0 {
			t.Fatalf("unsupported Windows generic update invoked runner %d times", runner.calls)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if runner.calls != 2 {
		t.Fatalf("runner calls = %d, want 2", runner.calls)
	}
	download, install := runner.commands[0], runner.commands[1]
	wantURL := "https://raw.githubusercontent.com/polter-dev/discord_terminal_presence/v2.3.4/install.sh"
	wantDownloadArgs := []string{"--proto", "=https", "--connect-timeout", "10", "--max-time", "300", "-fsSL", wantURL, "-o", download.Args[len(download.Args)-1]}
	if download.Name != "curl" || !reflect.DeepEqual(download.Args, wantDownloadArgs) {
		t.Fatalf("download command = %#v", download)
	}
	wantEnv := []string{
		"VERSION=v2.3.4",
		"BINDIR=" + filepath.Dir(mustResolvedExecutable(t)),
		"TERMP_DOWNLOAD_URL=https://termp.polter.sh/dl/update/" + runtime.GOOS + "/" + runtime.GOARCH + "/v2.3.4",
	}
	if install.Name != "sh" || len(install.Args) != 1 || !reflect.DeepEqual(install.Env, wantEnv) {
		t.Fatalf("install command = %#v", install)
	}
	if install.Args[0] != download.Args[9] {
		t.Fatalf("installer path = %q, downloaded path = %q", install.Args[0], download.Args[9])
	}
	if _, err := os.Stat(download.Args[9]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary installer was not cleaned up: %v", err)
	}
}

func mustResolvedExecutable(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestGenericInstallDirUsesResolvedExecutableDirectory(t *testing.T) {
	got, err := genericInstallDir(
		func() (string, error) { return "/custom/bin/termp-link", nil },
		func(path string) (string, error) {
			if path != "/custom/bin/termp-link" {
				t.Fatalf("evalSymlinks(%q), want symlink path", path)
			}
			return "/srv/termp/bin/termp", nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Clean("/srv/termp/bin"); got != want {
		t.Fatalf("genericInstallDir() = %q, want %q", got, want)
	}
}

func TestUpdateArchiveURLMapsSupportedTargets(t *testing.T) {
	tests := []struct {
		goos   string
		goarch string
		want   string
	}{
		{goos: "darwin", goarch: "amd64", want: "https://termp.polter.sh/dl/update/darwin/amd64/v2.3.4"},
		{goos: "darwin", goarch: "arm64", want: "https://termp.polter.sh/dl/update/darwin/arm64/v2.3.4"},
		{goos: "linux", goarch: "amd64", want: "https://termp.polter.sh/dl/update/linux/amd64/v2.3.4"},
		{goos: "linux", goarch: "arm64", want: "https://termp.polter.sh/dl/update/linux/arm64/v2.3.4"},
	}
	for _, tt := range tests {
		t.Run(tt.goos+"/"+tt.goarch, func(t *testing.T) {
			got, err := updateArchiveURL(tt.goos, tt.goarch, "v2.3.4")
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("updateArchiveURL(%q, %q, %q) = %q, want %q", tt.goos, tt.goarch, "v2.3.4", got, tt.want)
			}
		})
	}
}

func TestUpdateArchiveURLRejectsUnsupportedTargets(t *testing.T) {
	for _, target := range [][2]string{{"windows", "amd64"}, {"linux", "386"}} {
		if got, err := updateArchiveURL(target[0], target[1], "v2.3.4"); err == nil || got != "" {
			t.Fatalf("updateArchiveURL(%q, %q, %q) = (%q, %v), want error", target[0], target[1], "v2.3.4", got, err)
		}
	}
}

func TestHomebrewUpdateUsesQualifiedCommand(t *testing.T) {
	want := Command{Name: "brew", Args: []string{"upgrade", "polter-dev/tap/termp"}}
	got, err := UpdateCommandForMethod(InstallHomebrew, "v2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UpdateCommandForMethod(InstallHomebrew) = %#v, want %#v", got, want)
	}
	if BrewCommand != "brew upgrade polter-dev/tap/termp" {
		t.Fatalf("BrewCommand = %q, want fully qualified upgrade command", BrewCommand)
	}
}

// pinRPMManager forces the detected RPM front-end for the duration of a test so
// guidance does not depend on what is installed on the machine running it.
func pinRPMManager(t *testing.T, manager string) {
	t.Helper()
	previous := resolveRPMManager
	resolveRPMManager = func() string { return manager }
	t.Cleanup(func() { resolveRPMManager = previous })
}

// pinZypperVersion forces the detected zypper version for the duration of a
// test so the version-adaptive flag choice does not depend on whether zypper
// is installed, or which version, on the machine running the test.
func pinZypperVersion(t *testing.T, version string) {
	t.Helper()
	previous := resolveZypperVersion
	resolveZypperVersion = func() string { return version }
	t.Cleanup(func() { resolveZypperVersion = previous })
}

func TestDetectRPMManagerPrefersDependencyResolvingFrontEnds(t *testing.T) {
	for _, tt := range []struct {
		name      string
		available map[string]bool
		want      string
	}{
		{name: "fedora", available: map[string]bool{"dnf": true, "yum": true, "rpm": true}, want: "dnf"},
		{name: "opensuse", available: map[string]bool{"zypper": true, "rpm": true}, want: "zypper"},
		{name: "centos7", available: map[string]bool{"yum": true, "rpm": true}, want: "yum"},
		{name: "rpm only", available: map[string]bool{"rpm": true}, want: "rpm"},
		{name: "none", available: map[string]bool{}, want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lookPath := func(name string) (string, error) {
				if tt.available[name] {
					return "/usr/bin/" + name, nil
				}
				return "", errors.New("not found")
			}
			if got := detectRPMManager(lookPath); got != tt.want {
				t.Fatalf("detectRPMManager() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRPMCommandsNameTheDetectedManager(t *testing.T) {
	for _, tt := range []struct {
		manager   string
		install   string
		remove    string
		argsAfter []string
	}{
		{manager: "dnf", install: "sudo dnf install ./pkg.rpm", remove: "sudo dnf remove termp", argsAfter: []string{"dnf", "install", "-y", "/tmp/pkg.rpm"}},
		{manager: "zypper", install: "sudo zypper install ./pkg.rpm", remove: "sudo zypper remove termp", argsAfter: []string{"zypper", "--non-interactive", "--no-gpg-checks", "install", "/tmp/pkg.rpm"}},
		{manager: "yum", install: "sudo yum install ./pkg.rpm", remove: "sudo yum remove termp", argsAfter: []string{"yum", "install", "-y", "/tmp/pkg.rpm"}},
		{manager: "rpm", install: "sudo rpm -U ./pkg.rpm", remove: "sudo rpm -e termp", argsAfter: []string{"rpm", "-U", "/tmp/pkg.rpm"}},
		{
			manager: "",
			install: "install ./pkg.rpm with your RPM package manager (sudo dnf, sudo zypper, sudo yum, or sudo rpm)",
			remove:  "remove termp with your RPM package manager (sudo dnf, sudo zypper, sudo yum, or sudo rpm)",
		},
	} {
		t.Run(tt.manager, func(t *testing.T) {
			if tt.manager == "zypper" {
				// rpmInstallArgs(zypper) is version-adaptive (#407); pin an
				// old version here so this table continues to exercise the
				// long-standing global-flag argv regardless of what zypper
				// version (if any) is installed on the machine running the
				// test. TestZypperInstallArgsAreVersionAdaptive covers the
				// >= 1.14 branch.
				pinZypperVersion(t, "1.13.44")
			}
			if got := RPMInstallCommand(tt.manager, "./pkg.rpm"); got != tt.install {
				t.Fatalf("RPMInstallCommand(%q) = %q, want %q", tt.manager, got, tt.install)
			}
			if got := RPMRemoveCommand(tt.manager); got != tt.remove {
				t.Fatalf("RPMRemoveCommand(%q) = %q, want %q", tt.manager, got, tt.remove)
			}
			if got := rpmInstallArgs(tt.manager, "/tmp/pkg.rpm"); !reflect.DeepEqual(got, tt.argsAfter) && !(len(got) == 0 && len(tt.argsAfter) == 0) {
				t.Fatalf("rpmInstallArgs(%q) = %#v, want %#v", tt.manager, got, tt.argsAfter)
			}
		})
	}
}

// TestZypperInstallArgsAreVersionAdaptive covers #407: zypper >= 1.14 should
// use the semantically scoped --allow-unsigned-rpm install option, while
// 1.13 and any unparseable/unknown version must keep the long-standing
// global --no-gpg-checks flag chosen in #394 (1.13 does not recognize
// --allow-unsigned-rpm at all).
func TestZypperInstallArgsAreVersionAdaptive(t *testing.T) {
	for _, tt := range []struct {
		name    string
		version string
		want    []string
	}{
		{
			name:    "1.14 supports the scoped flag",
			version: "1.14.63",
			want:    []string{"zypper", "--non-interactive", "install", "--allow-unsigned-rpm", "/tmp/pkg.rpm"},
		},
		{
			name:    "newer major version supports the scoped flag",
			version: "2.0.0",
			want:    []string{"zypper", "--non-interactive", "install", "--allow-unsigned-rpm", "/tmp/pkg.rpm"},
		},
		{
			name:    "1.13 falls back to the global flag",
			version: "1.13.44",
			want:    []string{"zypper", "--non-interactive", "--no-gpg-checks", "install", "/tmp/pkg.rpm"},
		},
		{
			name:    "older major version falls back to the global flag",
			version: "0.9.0",
			want:    []string{"zypper", "--non-interactive", "--no-gpg-checks", "install", "/tmp/pkg.rpm"},
		},
		{
			name:    "unknown version fails closed to the global flag",
			version: "",
			want:    []string{"zypper", "--non-interactive", "--no-gpg-checks", "install", "/tmp/pkg.rpm"},
		},
		{
			name:    "unparseable version fails closed to the global flag",
			version: "not-a-version",
			want:    []string{"zypper", "--non-interactive", "--no-gpg-checks", "install", "/tmp/pkg.rpm"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pinZypperVersion(t, tt.version)
			if got := rpmInstallArgs("zypper", "/tmp/pkg.rpm"); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("rpmInstallArgs(zypper) with version %q = %#v, want %#v", tt.version, got, tt.want)
			}
		})
	}
}

// TestDetectZypperVersionParsesVersionOutput covers the raw `zypper
// --version` output parsing that feeds the version-adaptive flag choice.
func TestDetectZypperVersionParsesVersionOutput(t *testing.T) {
	for _, tt := range []struct {
		name   string
		output string
		err    error
		want   string
	}{
		{name: "typical output", output: "zypper 1.14.63\n", want: "1.14.63"},
		{name: "command error", output: "", err: errors.New("not found"), want: ""},
		{name: "unparseable output", output: "zypper unknown\n", want: ""},
		{
			name:   "libzypp line precedes the zypper line",
			output: "libzypp 17.31.7\nzypper 1.14.68\n",
			want:   "1.14.68",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := detectZypperVersion(func() (string, error) { return tt.output, tt.err })
			if got != tt.want {
				t.Fatalf("detectZypperVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSystemPackageGuidanceNamesDetectedManager(t *testing.T) {
	rpmAsset := fmt.Sprintf("termp_2.3.4_linux_%s.rpm", runtime.GOARCH)
	for _, manager := range []string{"dnf", "zypper", "yum", "rpm", ""} {
		t.Run("manager="+manager, func(t *testing.T) {
			pinRPMManager(t, manager)
			text := GuidanceForMethod(InstallRPM, "v2.3.4").Text
			want := RPMInstallCommand(manager, "./"+rpmAsset)
			if !strings.Contains(text, want) {
				t.Fatalf("GuidanceForMethod(InstallRPM) = %q, want it to contain %q", text, want)
			}
			if manager != "dnf" && strings.Contains(text, "dnf install") {
				t.Fatalf("GuidanceForMethod(InstallRPM) named dnf while %q was detected: %q", manager, text)
			}
		})
	}
}

func TestSystemPackageGuidance(t *testing.T) {
	pinRPMManager(t, "dnf")
	debianAsset := fmt.Sprintf("termp_2.3.4_linux_%s.deb", runtime.GOARCH)
	rpmAsset := fmt.Sprintf("termp_2.3.4_linux_%s.rpm", runtime.GOARCH)
	debian := fmt.Sprintf(
		"curl -fLO https://github.com/polter-dev/discord_terminal_presence/releases/download/v2.3.4/%s\nsudo apt install ./%s",
		debianAsset,
		debianAsset,
	)
	rpm := fmt.Sprintf(
		"curl -fLO https://github.com/polter-dev/discord_terminal_presence/releases/download/v2.3.4/%s\nsudo dnf install ./%s",
		rpmAsset,
		rpmAsset,
	)
	tests := []struct {
		method InstallMethod
		want   string
	}{
		{method: InstallScoop, want: ScoopCommand},
		{method: InstallDebian, want: debian},
		{method: InstallRPM, want: rpm},
		{method: InstallSystemPackage, want: "Debian/Ubuntu:\n" + debian + "\n\nRPM-based Linux:\n" + rpm},
	}
	for _, tt := range tests {
		t.Run(string(tt.method), func(t *testing.T) {
			guidance := GuidanceForMethod(tt.method, "v2.3.4")
			if guidance.Text != tt.want || guidance.Runnable {
				t.Fatalf("GuidanceForMethod(%q) = %#v, want non-runnable %q", tt.method, guidance, tt.want)
			}
			if _, err := UpdateCommandForMethod(tt.method, "v2.3.4"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("UpdateCommandForMethod(%q) error = %v, want package guidance", tt.method, err)
			}
			if tt.method == InstallScoop {
				runner := &recordingRunner{}
				err := PerformUpdate(context.Background(), tt.method, "v2.3.4", runner, nil, io.Discard, io.Discard)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("PerformUpdate(%q) error = %v, want package guidance", tt.method, err)
				}
				if runner.calls != 0 {
					t.Fatalf("PerformUpdate(%q) ran %d commands, want none", tt.method, runner.calls)
				}
			}
		})
	}
}

func TestPerformGenericUpdateReturnsDownloadFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("generic shell updater is unsupported on Windows")
	}
	runner := &recordingRunner{err: errors.New("simulated fetch failure")}
	err := PerformUpdate(context.Background(), InstallGeneric, "v2.3.4", runner, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "simulated fetch failure") {
		t.Fatalf("PerformUpdate() error = %v, want fetch failure", err)
	}
	if runner.calls != 1 || runner.command.Name != "curl" {
		t.Fatalf("runner = (%d, %#v), want one curl call", runner.calls, runner.command)
	}
}

func TestPerformGenericUpdateLogsTemporaryInstallerCleanupFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("generic shell updater is unsupported on Windows")
	}
	originalRemove := removeTemporaryInstaller
	originalLogOutput := log.Writer()
	t.Cleanup(func() {
		removeTemporaryInstaller = originalRemove
		log.SetOutput(originalLogOutput)
	})

	removeTemporaryInstaller = func(path string) error {
		_ = os.Remove(path)
		return errors.New("simulated cleanup failure")
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)

	if err := PerformUpdate(context.Background(), InstallGeneric, "v2.3.4", &recordingRunner{}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "simulated cleanup failure") {
		t.Fatalf("cleanup failure was not logged: %q", logs.String())
	}
}

func TestGenericUpdateSupportRejectsStandardWindows(t *testing.T) {
	err := genericUpdatePlatformError("windows", "v2.3.4")
	if err == nil || !strings.Contains(err.Error(), "not supported on Windows") ||
		!strings.Contains(err.Error(), "go install") {
		t.Fatalf("Windows generic update error = %v, want supported-path guidance", err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if err := genericUpdatePlatformError(goos, "v2.3.4"); err != nil {
			t.Fatalf("generic updater unexpectedly rejects %s: %v", goos, err)
		}
	}
}

func TestInstallerRejectsMalformedSemverTags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}
	script := filepath.Join("..", "..", "install.sh")
	for _, tag := range []string{"v1.2.3foo", "1.2.3.4", "1.02.3", "1.2.3-01"} {
		t.Run(tag, func(t *testing.T) {
			cmd := exec.Command("sh", script)
			cmd.Env = append(os.Environ(), "VERSION="+tag, "BINDIR="+t.TempDir())
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "invalid release tag") {
				t.Fatalf("install.sh VERSION=%q = %v, output %q; want invalid release tag", tag, err, output)
			}
		})
	}
}

func TestPerformGoUpdateUsesResolvedReleaseTag(t *testing.T) {
	runner := &recordingRunner{}
	if err := PerformUpdate(context.Background(), InstallGo, "v2.3.4", runner, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := Command{Name: "go", Args: []string{"install", "github.com/polter-dev/discord_terminal_presence/cmd/termp@v2.3.4"}}
	if runner.calls != 1 || runner.command.Name != want.Name || strings.Join(runner.command.Args, "\x00") != strings.Join(want.Args, "\x00") {
		t.Fatalf("runner = (%d, %#v), want (1, %#v)", runner.calls, runner.command, want)
	}
}

func TestGoUpdateRejectsInvalidReleaseTagsWithoutRunning(t *testing.T) {
	for _, tag := range []string{"", "latest", "v1.2.3; id"} {
		t.Run(tag, func(t *testing.T) {
			runner := &recordingRunner{}
			err := PerformUpdate(context.Background(), InstallGo, tag, runner, nil, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "invalid release tag") {
				t.Fatalf("PerformUpdate() error = %v, want invalid release tag", err)
			}
			if runner.calls != 0 {
				t.Fatalf("PerformUpdate() ran command for invalid release tag %q", tag)
			}
		})
	}
}

func TestInstallMethodDetection(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "Users", "test")
	goBin := filepath.Join(string(filepath.Separator), "Users", "test", "bin") + string(filepath.Separator)
	goPathRoot := filepath.Join(string(filepath.Separator), "opt", "gopath")
	goPath := strings.Join([]string{filepath.Join(string(filepath.Separator), "opt", "other"), goPathRoot}, string(os.PathListSeparator))
	defaultScoop := filepath.Join(home, "scoop")
	relocatedScoop := filepath.Join(string(filepath.Separator), "tools", "scoop")
	globalScoop := filepath.Join(string(filepath.Separator), "ProgramData", "scoop")
	tests := []struct {
		name          string
		path          string
		goos          string
		scoopRoots    []string
		systemPackage InstallMethod
		want          InstallMethod
	}{
		{name: "Homebrew Cellar", path: filepath.Join("/opt/homebrew/Cellar/termp/1.2.3/bin/termp"), goos: "darwin", want: InstallHomebrew},
		{name: "Homebrew Caskroom", path: filepath.Join("/usr/local/Caskroom/termp/1.2.3/termp"), goos: "darwin", want: InstallHomebrew},
		{name: "Linuxbrew Cellar", path: filepath.Join("/home/linuxbrew/.linuxbrew/Cellar/termp/1.2.3/bin/termp"), goos: "linux", want: InstallHomebrew},
		{name: "non-standard prefix Cellar", path: filepath.Join(home, "homebrew [1]", "Cellar", "termp", "1.2.3", "bin", "termp"), goos: "darwin", want: InstallHomebrew},
		{name: "non-standard prefix Caskroom", path: filepath.Join(home, "homebrew [1]", "Caskroom", "termp", "1.2.3", "termp"), goos: "darwin", want: InstallHomebrew},
		{name: "folder named Caskroom", path: filepath.Join(home, "Caskroom", "termp", "termp"), goos: "darwin", want: InstallGeneric},
		{name: "folder named Cellar", path: filepath.Join(home, "Cellar", "termp", "bin", "termp"), goos: "darwin", want: InstallGeneric},
		{name: "below a Homebrew layout", path: filepath.Join(home, "Caskroom", "termp", "1.2.3", "extra", "termp"), goos: "darwin", want: InstallGeneric},
		{name: "unrelated Cellar", path: filepath.Join("/home/alice/Cellar/archive/termp"), goos: "linux", want: InstallGeneric},
		{name: "wrong Cellar package", path: filepath.Join("/opt/homebrew/Cellar/archive/1.2.3/bin/termp"), goos: "darwin", want: InstallGeneric},
		{name: "wrong Caskroom layout", path: filepath.Join("/usr/local/Caskroom/termp/1.2.3/bin/termp"), goos: "darwin", want: InstallGeneric},
		{name: "Scoop shim", path: filepath.Join(defaultScoop, "shims", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", ""), want: InstallScoop},
		{name: "Scoop app", path: filepath.Join(defaultScoop, "apps", "termp", "current", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", ""), want: InstallScoop},
		{name: "Scoop versioned app", path: filepath.Join(defaultScoop, "apps", "termp", "0.1.0", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", ""), want: InstallScoop},
		{name: "relocated SCOOP", path: filepath.Join(relocatedScoop, "apps", "termp", "current", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, relocatedScoop, "", ""), want: InstallScoop},
		{name: "relocated SCOOP_GLOBAL", path: filepath.Join(globalScoop, "shims", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", globalScoop, ""), want: InstallScoop},
		{name: "global Scoop", path: filepath.Join(globalScoop, "apps", "termp", "current", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", filepath.Dir(globalScoop)), want: InstallScoop},
		{name: "unrecognized Scoop-like path", path: filepath.Join(home, "elsewhere", "apps", "termp", "current", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", ""), want: InstallGeneric},
		{name: "nested Scoop app path", path: filepath.Join(defaultScoop, "apps", "termp", "0.1.0", "bin", "termp.exe"), goos: "windows", scoopRoots: scoopInstallRoots(home, "", "", ""), want: InstallGeneric},
		{name: "GOBIN", path: filepath.Join(goBin, "termp"), goos: "linux", want: InstallGo},
		{name: "nested under GOBIN", path: filepath.Join(goBin, "portable", "termp"), goos: "linux", want: InstallGeneric},
		{name: "GOPATH bin", path: filepath.Join(goPathRoot, "bin", "termp"), goos: "linux", want: InstallGo},
		{name: "nested under GOPATH bin", path: filepath.Join(goPathRoot, "bin", "portable", "termp"), goos: "linux", want: InstallGeneric},
		{name: "default home Go bin", path: filepath.Join(home, "go", "bin", "termp"), goos: "linux", want: InstallGo},
		{name: "case-sensitive Linux GOBIN", path: filepath.Join(strings.ToUpper(goBin), "termp"), goos: "linux", want: InstallGeneric},
		{name: "Debian package", path: filepath.Join("/usr/bin/termp"), goos: "linux", systemPackage: InstallDebian, want: InstallDebian},
		{name: "RPM package", path: filepath.Join("/usr/bin/termp"), goos: "linux", systemPackage: InstallRPM, want: InstallRPM},
		{name: "ambiguous system package", path: filepath.Join("/usr/bin/termp"), goos: "linux", systemPackage: InstallSystemPackage, want: InstallSystemPackage},
		{name: "non-Linux usr bin", path: filepath.Join("/usr/bin/termp"), goos: "darwin", systemPackage: InstallDebian, want: InstallGeneric},
		{name: "generic installer in home", path: filepath.Join(home, ".local", "bin", "termp"), goos: "darwin", want: InstallGeneric},
		{name: "generic installer", path: filepath.Join("/usr/local/bin/termp"), goos: "linux", want: InstallGeneric},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			systemPackage := func(string) InstallMethod { return tt.systemPackage }
			got := detectInstall(tt.path, func(path string) (string, error) { return path, nil }, tt.goos, systemPackage, goBin, goPath, home, tt.scoopRoots)
			if got != tt.want {
				t.Fatalf("detectInstall(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// TestInstallDetectionOnCaseSensitiveVolume covers #530: on a case-sensitive
// volume two directories whose names differ only by case are different
// directories, so a binary in one of them is not a Go install just because the
// other one is GOBIN. Case sensitivity is a per-volume property, so the test
// skips itself when the temporary directory lives on a case-insensitive volume
// (the macOS and Windows defaults); it runs for real on Linux and on a
// case-sensitive APFS or HFS+ volume.
func TestInstallDetectionOnCaseSensitiveVolume(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks() error = %v", err)
	}
	goBin := filepath.Join(root, "gobin")
	shoutedBin := filepath.Join(root, "GOBIN")
	for _, dir := range []string{goBin, shoutedBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v", dir, err)
		}
	}
	goBinInfo, err := os.Stat(goBin)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", goBin, err)
	}
	shoutedInfo, err := os.Stat(shoutedBin)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", shoutedBin, err)
	}
	if os.SameFile(goBinInfo, shoutedInfo) {
		t.Skipf("%q is case-insensitive, so %q and %q are one directory", root, goBin, shoutedBin)
	}
	identity := func(path string) (string, error) { return path, nil }
	for _, goos := range []string{"darwin", "windows"} {
		executable := filepath.Join(shoutedBin, "termp")
		if got := detectInstall(executable, identity, goos, nil, goBin, "", "", nil); got != InstallGeneric {
			t.Fatalf("detectInstall(%q, %q) = %q, want %q", executable, goos, got, InstallGeneric)
		}
		executable = filepath.Join(goBin, "termp")
		if got := detectInstall(executable, identity, goos, nil, goBin, "", "", nil); got != InstallGo {
			t.Fatalf("detectInstall(%q, %q) = %q, want %q", executable, goos, got, InstallGo)
		}
	}
}

func TestParseGoEnvPaths(t *testing.T) {
	t.Run("custom GOBIN and GOPATH", func(t *testing.T) {
		goBin := filepath.Join(string(filepath.Separator), "custom", "bin")
		goPath := filepath.Join(string(filepath.Separator), "custom", "gopath")
		got := parseGoEnvPaths([]byte(goBin+"\n"+goPath+"\n"), nil)
		if got != (goInstallPaths{goBin: goBin, goPath: goPath}) {
			t.Fatalf("parseGoEnvPaths() = %#v", got)
		}
		if method := detectResolvedInstall(filepath.Join(goBin, "termp"), "linux", nil, got.goBin, got.goPath, "", nil); method != InstallGo {
			t.Fatalf("go env GOBIN install = %q, want %q", method, InstallGo)
		}
		if method := detectResolvedInstall(filepath.Join(goPath, "bin", "termp"), "linux", nil, got.goBin, got.goPath, "", nil); method != InstallGo {
			t.Fatalf("custom go env GOPATH install = %q, want %q", method, InstallGo)
		}
	})

	t.Run("absent toolchain falls back safely", func(t *testing.T) {
		got := parseGoEnvPaths(nil, exec.ErrNotFound)
		if got != (goInstallPaths{}) {
			t.Fatalf("parseGoEnvPaths() = %#v, want empty paths", got)
		}
		rawGoPath := filepath.Join(string(filepath.Separator), "fallback", "gopath")
		if method := detectResolvedInstall(filepath.Join(rawGoPath, "bin", "termp"), "linux", nil, got.goBin, rawGoPath, "", nil); method != InstallGo {
			t.Fatalf("raw GOPATH fallback install = %q, want %q", method, InstallGo)
		}
		if method := detectResolvedInstall(filepath.Join(string(filepath.Separator), "usr", "local", "bin", "termp"), "linux", nil, got.goBin, "", "", nil); method != InstallGeneric {
			t.Fatalf("unknown install without toolchain = %q, want %q", method, InstallGeneric)
		}
	})

	t.Run("empty output falls back safely", func(t *testing.T) {
		if got := parseGoEnvPaths(nil, nil); got != (goInstallPaths{}) {
			t.Fatalf("parseGoEnvPaths() = %#v, want empty paths", got)
		}
	})
}

func TestInstallDetectionResolvesSymlinkBeforeMatching(t *testing.T) {
	requireSymlink(t)

	root := t.TempDir()
	target := filepath.Join(root, "Caskroom", "termp", "1.2.3", "termp")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin", "termp")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := detectInstall(link, filepath.EvalSymlinks, runtime.GOOS, nil, "", "", root, nil); got != InstallHomebrew {
		t.Fatalf("symlinked Homebrew install = %q, want %q", got, InstallHomebrew)
	}
}

func TestGoInstallDetectionResolvesSymlinkBeforeMatching(t *testing.T) {
	requireSymlink(t)

	root := t.TempDir()
	goPath := filepath.Join(root, "go")
	target := filepath.Join(goPath, "bin", "termp")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "portable", "termp")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := detectInstall(link, filepath.EvalSymlinks, runtime.GOOS, nil, "", goPath, "", nil); got != InstallGo {
		t.Fatalf("symlinked Go install = %q, want %q", got, InstallGo)
	}
}

func TestInstallDetectionResolvesSymlinkBeforeSystemPackageMatching(t *testing.T) {
	const link = "/usr/local/bin/termp"
	systemPackage := func(path string) InstallMethod {
		if path != "/usr/bin/termp" {
			t.Fatalf("system package lookup path = %q, want resolved path", path)
		}
		return InstallDebian
	}
	got := detectInstall(link, func(path string) (string, error) {
		if path != link {
			t.Fatalf("evalSymlinks(%q), want %q", path, link)
		}
		return "/usr/bin/termp", nil
	}, "linux", systemPackage, "", "", "", nil)
	if got != InstallDebian {
		t.Fatalf("symlinked system package install = %q, want %q", got, InstallDebian)
	}
}

func TestInstallDetectionFallsBackWhenResolutionFails(t *testing.T) {
	t.Run("Scoop junction", func(t *testing.T) {
		root := filepath.Join(string(filepath.Separator), "Users", "test", "scoop")
		executable := filepath.Join(root, "apps", "termp", "current", "termp.exe")
		got := detectInstall(executable, func(string) (string, error) {
			return "", errors.New("cannot resolve junction")
		}, "windows", nil, "", "", "", []string{root})
		if got != InstallScoop {
			t.Fatalf("unresolved Scoop install = %q, want %q", got, InstallScoop)
		}
	})

	t.Run("non-Scoop Windows path", func(t *testing.T) {
		root := filepath.Join(string(filepath.Separator), "Users", "test", "scoop")
		executable := filepath.Join(string(filepath.Separator), "tools", "termp.exe")
		got := detectInstall(executable, func(string) (string, error) {
			return "", errors.New("cannot resolve")
		}, "windows", nil, "", "", "", []string{root})
		if got != InstallGeneric {
			t.Fatalf("unresolved non-Scoop install = %q, want %q", got, InstallGeneric)
		}
	})

	t.Run("non-Windows path", func(t *testing.T) {
		got := detectInstall("/opt/homebrew/Cellar/termp/1.2.3/termp", func(string) (string, error) {
			return "", errors.New("cannot resolve")
		}, "darwin", nil, "", "", "", nil)
		if got != InstallGeneric {
			t.Fatalf("ambiguous install = %q, want %q", got, InstallGeneric)
		}
	})
}

func TestClassifySystemPackage(t *testing.T) {
	tests := []struct {
		name          string
		dpkgOwns      bool
		rpmOwns       bool
		dpkgAvailable bool
		rpmAvailable  bool
		want          InstallMethod
	}{
		{name: "dpkg owns file", dpkgOwns: true, rpmAvailable: true, want: InstallDebian},
		{name: "rpm owns file", rpmOwns: true, dpkgAvailable: true, want: InstallRPM},
		{name: "both databases own file", dpkgOwns: true, rpmOwns: true, want: InstallSystemPackage},
		{name: "only dpkg present", dpkgAvailable: true, want: InstallDebian},
		{name: "only rpm present", rpmAvailable: true, want: InstallRPM},
		{name: "both tools present", dpkgAvailable: true, rpmAvailable: true, want: InstallSystemPackage},
		{name: "no tools present", want: InstallSystemPackage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifySystemPackage(
				"/usr/bin/termp",
				func(string) bool { return tt.dpkgOwns },
				func(string) bool { return tt.rpmOwns },
				func() bool { return tt.dpkgAvailable },
				func() bool { return tt.rpmAvailable },
			)
			if got != tt.want {
				t.Fatalf("classifySystemPackage() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCheckerUsesFreshCache(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "update.json")
	if err := writeCache(path, cacheEntry{CheckedAt: now.Add(-time.Hour), Latest: "v1.2.0"}); err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{latest: "v9.0.0"}
	checker := NewChecker(source, path)
	checker.Now = func() time.Time { return now }
	checker.DetectInstall = func() InstallMethod { return InstallGo }

	result, ok := checker.Check(context.Background(), "1.0.0+sha", true)
	if !ok || result.Latest != "v1.2.0" || result.Guidance != (Guidance{Text: GoCommand("v1.2.0"), Runnable: true}) {
		t.Fatalf("cached result = (%#v, %t)", result, ok)
	}
	if source.callCount() != 0 {
		t.Fatalf("fresh cache made %d source calls", source.callCount())
	}
}

func TestReleaseCacheWritesPreserveAutomaticUpdateAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	attemptedAt := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	if err := RecordAutomaticUpdateAttempt(path, "v1.2.0", attemptedAt, errors.New("permission denied")); err != nil {
		t.Fatal(err)
	}
	if err := writeCache(path, cacheEntry{CheckedAt: attemptedAt.Add(time.Hour), Latest: "v1.3.0"}); err != nil {
		t.Fatal(err)
	}

	attempt, ok := ReadAutomaticUpdateAttempt(path)
	if !ok || attempt.AttemptedAt != attemptedAt || attempt.Target != "v1.2.0" || attempt.Error != "permission denied" {
		t.Fatalf("automatic update attempt after cache write = (%+v, %t)", attempt, ok)
	}
}

func TestConcurrentCacheWritersPreserveAutomaticUpdateAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	attemptedAt := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	start := make(chan struct{})
	errs := make(chan error, 2)

	go func() {
		<-start
		errs <- writeCache(path, cacheEntry{CheckedAt: attemptedAt.Add(time.Hour), Latest: strings.Repeat("v1.3.0", 1<<17)})
	}()
	go func() {
		<-start
		errs <- RecordAutomaticUpdateAttempt(path, "v1.2.0", attemptedAt, errors.New("permission denied"))
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	attempt, ok := ReadAutomaticUpdateAttempt(path)
	if !ok || attempt.AttemptedAt != attemptedAt || attempt.Target != "v1.2.0" || attempt.Error != "permission denied" {
		t.Fatalf("automatic update attempt after concurrent cache writes = (%+v, %t)", attempt, ok)
	}
}

func TestAcquireCacheLockReclaimsStaleLock(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "update.json")
	lockPath := path + ".lock"
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleAt := now.Add(-cacheLockStaleAfter - time.Second)
	if err := os.Chtimes(lockPath, staleAt, staleAt); err != nil {
		t.Fatal(err)
	}

	// The stale lock goes first; the lock is granted on the next try.
	if _, ok := acquireCacheLock(path, now); ok {
		t.Error("acquireCacheLock() created a lock in the same try that removed a stale lock")
	}
	release, ok := acquireCacheLock(path, now)
	if !ok {
		t.Fatal("acquireCacheLock() did not reclaim stale lock")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("reclaimed lock stat error = %v", err)
	}
	release()
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released lock stat error = %v, want not exist", err)
	}
}

func TestAcquireCacheLockRespectsFreshLock(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "update.json")
	lockPath := path + ".lock"
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	freshAt := now.Add(-cacheLockStaleAfter + time.Second)
	if err := os.Chtimes(lockPath, freshAt, freshAt); err != nil {
		t.Fatal(err)
	}

	if release, ok := acquireCacheLock(path, now); ok || release != nil {
		if release != nil {
			release()
		}
		t.Fatal("acquireCacheLock() stole fresh lock")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("fresh lock stat error = %v", err)
	}
}

// Issue #925: on Windows, Go before 1.24.4 follows a dangling link on an
// exclusive create and creates its target.
func TestAcquireCacheLockDoesNotFollowDanglingLink(t *testing.T) {
	dir := t.TempDir()
	path, victim := filepath.Join(dir, "update.json"), filepath.Join(dir, "victim")
	if err := os.Symlink(victim, path+".lock"); err != nil {
		// CI's Windows runner may create symlinks, so there a skip would hide lost coverage.
		if runtime.GOOS == "windows" && os.Getenv("CI") == "" {
			t.Skipf("creating a symlink on Windows needs elevated privileges or developer mode: %v", err)
		}
		t.Fatal(err)
	}

	if _, ok := acquireCacheLock(path, time.Now()); ok {
		t.Error("acquireCacheLock() took a lock path held by a dangling link")
	}
	if _, err := os.Lstat(victim); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("link target after acquireCacheLock(): Lstat error = %v, want not exist", err)
	}
	if target, err := os.Readlink(path + ".lock"); err != nil || target != victim {
		t.Errorf("lock link after acquireCacheLock() = (%q, %v), want it untouched", target, err)
	}
}

// Issue #929: a link at the lock path ages by its own timestamp, never by its
// target's, and taking it over leaves the target alone.
func TestAcquireCacheLockAgesLinkByItsOwnTimestamp(t *testing.T) {
	mkdir := func(path string) error { return os.Mkdir(path, 0o700) }
	write := func(path string) error { return os.WriteFile(path, []byte("keep"), 0o600) }
	tests := []struct {
		name      string
		target    string
		create    func(string) error
		targetAge time.Duration
	}{
		{name: "dangling", target: "missing"},
		{name: "loop", target: "update.json.lock"},
		{name: "recent file", target: "target", create: write, targetAge: -time.Hour},
		{name: "old file", target: "target", create: write, targetAge: time.Hour},
		{name: "recent folder", target: "target", create: mkdir, targetAge: -time.Hour},
		{name: "old folder", target: "target", create: mkdir, targetAge: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path, target := filepath.Join(dir, "update.json"), filepath.Join(dir, tt.target)
			lockPath := path + ".lock"
			modified := time.Now().Add(-tt.targetAge).Truncate(time.Second)
			if tt.create != nil {
				if err := tt.create(target); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(target, modified, modified); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, lockPath); err != nil {
				if runtime.GOOS == "windows" && os.Getenv("CI") == "" {
					t.Skipf("creating a symlink on Windows needs elevated privileges or developer mode: %v", err)
				}
				t.Fatal(err)
			}
			link, err := os.Lstat(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			staleAt := link.ModTime().Add(cacheLockStaleAfter)

			if _, ok := acquireCacheLock(path, staleAt.Add(-time.Second)); ok {
				t.Error("acquireCacheLock() took over a fresh link")
			}
			if got, err := os.Readlink(lockPath); err != nil || got != target {
				t.Fatalf("fresh link after acquireCacheLock() = (%q, %v), want it untouched", got, err)
			}

			// The link goes first; the lock is granted on the next try.
			if _, ok := acquireCacheLock(path, staleAt); ok {
				t.Error("acquireCacheLock() created a lock in the same try that removed a stale link")
			}
			release, ok := acquireCacheLock(path, staleAt)
			if !ok {
				t.Fatal("acquireCacheLock() did not take over a stale link")
			}
			if info, err := os.Lstat(lockPath); err != nil || !info.Mode().IsRegular() {
				t.Errorf("lock after takeover = (%v, %v), want a regular file", info, err)
			}
			release()

			info, err := os.Lstat(target)
			if tt.create == nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("link target Lstat error = %v, want not exist", err)
				}
				return
			}
			if err != nil || !info.ModTime().Equal(modified) {
				t.Fatalf("link target = (%v, %v), want modification time %v", info, err, modified)
			}
			if data, err := os.ReadFile(target); info.Mode().IsRegular() && (err != nil || string(data) != "keep") {
				t.Errorf("link target content = (%q, %v), want it unchanged", data, err)
			}
		})
	}
}

// Issue #929: Windows reports a folder at the lock path with its own error.
func TestAcquireCacheLockReclaimsOnlyEmptyStaleFolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	inside := filepath.Join(path+".lock", "keep")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(2 * cacheLockStaleAfter)
	if _, ok := acquireCacheLock(path, stale); ok {
		t.Error("acquireCacheLock() took over a folder that is not empty")
	}
	if err := os.Remove(inside); err != nil {
		t.Fatalf("content of the folder at the lock path: %v", err)
	}
	if _, ok := acquireCacheLock(path, time.Now()); ok {
		t.Error("acquireCacheLock() took over a fresh folder")
	}
	if _, ok := acquireCacheLock(path, stale); ok {
		t.Error("acquireCacheLock() created a lock in the same try that removed a stale folder")
	}
	release, ok := acquireCacheLock(path, stale)
	if !ok {
		t.Fatal("acquireCacheLock() did not take over a stale empty folder")
	}
	release()
}

// runTakeoverSchedule lets contenders use the cache lock one step at a time, in
// a seeded random order. A step ends right after a contender has looked at a
// lock's age, the moment another one can act on the same answer (issue #978).
func runTakeoverSchedule(t *testing.T, path string, contenders int, seed int64) {
	t.Helper()
	resume := make([]chan struct{}, contenders)
	parked := make(chan struct{})
	current, inside := 0, 0
	left := make([]bool, contenders)
	lstatCacheLock = func(name string) (os.FileInfo, error) {
		info, err := os.Lstat(name)
		self := current
		parked <- struct{}{}
		<-resume[self]
		return info, err
	}
	defer func() { lstatCacheLock = os.Lstat }()
	for i := range contenders {
		resume[i] = make(chan struct{})
		go func() {
			<-resume[i]
			release, ok := acquireCacheLock(path, time.Now())
			for !ok {
				parked <- struct{}{}
				<-resume[i]
				release, ok = acquireCacheLock(path, time.Now())
			}
			inside++
			parked <- struct{}{}
			<-resume[i]
			inside--
			release()
			left[i] = true
			parked <- struct{}{}
		}()
	}
	order := rand.New(rand.NewSource(seed))
	for step := 0; slices.Contains(left, false); step++ {
		if step == 10000 {
			t.Fatalf("%d contenders, seed %d: the lock was not granted to all of them", contenders, seed)
		}
		if current = order.Intn(contenders); left[current] {
			continue
		}
		resume[current] <- struct{}{}
		<-parked
		if inside > 1 {
			t.Fatalf("%d contenders, seed %d, step %d: %d hold the cache lock at once", contenders, seed, step, inside)
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 0 {
		t.Fatalf("%d contenders, seed %d: files left after the takeover = (%v, %v), want none", contenders, seed, entries, err)
	}
}

// Issue #978: contenders that saw the same stale lock must not remove the lock
// one of them created since.
func TestStaleCacheLockTakeoverAdmitsOneAtATime(t *testing.T) {
	write := func(path string) error { return os.WriteFile(path, nil, 0o600) }
	mkdir := func(path string) error { return os.Mkdir(path, 0o700) }
	tests := []struct {
		name     string
		create   func(string) error
		suffixes []string
	}{
		{name: "file", create: write, suffixes: []string{".lock"}},
		{name: "empty folder", create: mkdir, suffixes: []string{".lock"}},
		{name: "file and a dead takeover", create: write, suffixes: []string{".lock", ".lock.tmp-takeover.lock"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "update.json")
			old := time.Now().Add(-time.Hour)
			for contenders := 2; contenders <= 4; contenders++ {
				for seed := range int64(100) {
					for _, suffix := range tt.suffixes {
						if err := tt.create(path + suffix); err != nil {
							t.Fatal(err)
						}
						if err := os.Chtimes(path+suffix, old, old); err != nil {
							t.Fatal(err)
						}
					}
					runTakeoverSchedule(t, path, contenders, seed)
				}
			}
		})
	}
}

func TestRecordAutomaticUpdateAttemptPreservesSkippedOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	attemptedAt := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	if err := RecordAutomaticUpdateAttempt(path, "v1.2.0", attemptedAt, fmt.Errorf("preflight: %w", skippedUpdateError{})); err != nil {
		t.Fatal(err)
	}
	attempt, ok := ReadAutomaticUpdateAttempt(path)
	if !ok || !attempt.Skipped || attempt.Error != "preflight: update skipped" {
		t.Fatalf("skipped automatic update attempt = (%+v, %t)", attempt, ok)
	}
}

func TestClearAutomaticUpdateAttemptRemovesRecordButKeepsCacheMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	attemptedAt := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	if err := writeCache(path, cacheEntry{CheckedAt: attemptedAt, Latest: "v1.2.0"}); err != nil {
		t.Fatal(err)
	}
	if err := RecordAutomaticUpdateAttempt(path, "v1.2.0", attemptedAt, errors.New("boom")); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadAutomaticUpdateAttempt(path); !ok {
		t.Fatal("expected attempt to be recorded before clearing")
	}

	if err := ClearAutomaticUpdateAttempt(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadAutomaticUpdateAttempt(path); ok {
		t.Fatal("ClearAutomaticUpdateAttempt() left an attempt behind")
	}
	entry, ok := readCache(path)
	if !ok || entry.Latest != "v1.2.0" || entry.CheckedAt.IsZero() {
		t.Fatalf("ClearAutomaticUpdateAttempt() lost release-check metadata: %+v (ok=%t)", entry, ok)
	}

	// Clearing an already-clear cache (or a missing one) must be a no-op, not
	// an error, so callers can call it unconditionally once they've decided
	// a recorded attempt is stale.
	if err := ClearAutomaticUpdateAttempt(path); err != nil {
		t.Fatalf("ClearAutomaticUpdateAttempt() on already-clear cache = %v", err)
	}
	if err := ClearAutomaticUpdateAttempt(filepath.Join(t.TempDir(), "missing.json")); err != nil {
		t.Fatalf("ClearAutomaticUpdateAttempt() on missing cache = %v", err)
	}
}

func TestCachedCheckNeverUsesReleaseSource(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		checkedAt time.Time
		latest    string
		want      bool
	}{
		{name: "fresh newer", checkedAt: now.Add(-time.Hour), latest: "v1.1.0", want: true},
		{name: "fresh equal", checkedAt: now.Add(-time.Hour), latest: "v1.0.0"},
		{name: "stale newer", checkedAt: now.Add(-cacheLifetime), latest: "v1.1.0"},
		{name: "failed cached check", checkedAt: now.Add(-time.Hour), latest: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "update.json")
			if err := writeCache(path, cacheEntry{CheckedAt: tt.checkedAt, Latest: tt.latest}); err != nil {
				t.Fatal(err)
			}
			source := &fakeSource{err: errors.New("network must not be used")}
			checker := NewChecker(source, path)
			checker.Now = func() time.Time { return now }
			_, got := checker.CachedCheck("1.0.0", true)
			if got != tt.want {
				t.Fatalf("CachedCheck() available = %t, want %t", got, tt.want)
			}
			if source.callCount() != 0 {
				t.Fatalf("CachedCheck made %d source calls", source.callCount())
			}
		})
	}
}

func TestCheckerRefreshesExpiredCache(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "update.json")
	if err := writeCache(path, cacheEntry{CheckedAt: now.Add(-cacheLifetime), Latest: "v1.1.0"}); err != nil {
		t.Fatal(err)
	}
	source := &fakeSource{latest: "v1.3.0"}
	checker := NewChecker(source, path)
	checker.Now = func() time.Time { return now }
	checker.DetectInstall = func() InstallMethod { return InstallHomebrew }

	result, ok := checker.Check(context.Background(), "1.2.0", true)
	if !ok || result.Latest != "v1.3.0" || result.Guidance != (Guidance{Text: BrewCommand, Runnable: true}) {
		t.Fatalf("refreshed result = (%#v, %t)", result, ok)
	}
	if source.callCount() != 1 {
		t.Fatalf("expired cache made %d source calls, want 1", source.callCount())
	}
	entry, fresh := readFreshCache(path, now)
	if !fresh || entry.Latest != "v1.3.0" {
		t.Fatalf("refreshed cache = (%#v, %t)", entry, fresh)
	}
}

func TestCheckerChecksAtMostOncePerProcess(t *testing.T) {
	source := &fakeSource{latest: "v2.0.0"}
	checker := NewChecker(source, filepath.Join(t.TempDir(), "update.json"))
	checker.DetectInstall = func() InstallMethod { return InstallGeneric }
	for range 2 {
		result, ok := checker.Check(context.Background(), "1.0.0", true)
		if !ok {
			t.Fatal("expected update")
		}
		if result.Guidance != (Guidance{Text: GenericCommand("v2.0.0"), Runnable: true}) {
			t.Fatalf("generic update guidance = %#v, want runnable %q", result.Guidance, GenericCommand("v2.0.0"))
		}
	}
	if source.callCount() != 1 {
		t.Fatalf("source calls = %d, want 1", source.callCount())
	}
}

func TestCheckerOptOutsAndDevSkipEntirely(t *testing.T) {
	tests := []struct {
		name          string
		version       string
		configEnabled bool
		envSet        bool
	}{
		{name: "config", version: "1.0.0", configEnabled: false},
		{name: "environment", version: "1.0.0", configEnabled: true, envSet: true},
		{name: "dev", version: "dev", configEnabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envSet {
				t.Setenv("NO_UPDATE_CHECK", "")
			} else {
				old, existed := os.LookupEnv("NO_UPDATE_CHECK")
				_ = os.Unsetenv("NO_UPDATE_CHECK")
				t.Cleanup(func() {
					if existed {
						_ = os.Setenv("NO_UPDATE_CHECK", old)
					} else {
						_ = os.Unsetenv("NO_UPDATE_CHECK")
					}
				})
			}
			source := &fakeSource{latest: "v9.0.0"}
			cachePath := filepath.Join(t.TempDir(), "update.json")
			checker := NewChecker(source, cachePath)
			if result, ok := checker.Check(context.Background(), tt.version, tt.configEnabled); ok || result != (Result{}) {
				t.Fatalf("opt-out result = (%#v, %t)", result, ok)
			}
			if source.callCount() != 0 {
				t.Fatalf("opt-out made %d source calls", source.callCount())
			}
			if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("opt-out cache stat error = %v, want not exist", err)
			}
		})
	}
}

func TestCheckerFailureIsSilentAndCached(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "update.json")
	source := &fakeSource{err: errors.New("offline")}
	checker := NewChecker(source, path)
	checker.Now = func() time.Time { return now }

	if result, ok := checker.Check(context.Background(), "1.0.0", true); ok || result != (Result{}) {
		t.Fatalf("failed lookup result = (%#v, %t)", result, ok)
	}
	entry, fresh := readFreshCache(path, now)
	if !fresh || entry.Latest != "" {
		t.Fatalf("failure cache = (%#v, %t)", entry, fresh)
	}
}

func TestCheckerHTTPFailuresStaySilent(t *testing.T) {
	tests := []struct {
		name      string
		transport roundTripFunc
	}{
		{name: "network error", transport: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline")
		}},
		{name: "non-200", transport: func(*http.Request) (*http.Response, error) {
			return response(http.StatusTooManyRequests, `{"message":"rate limited"}`), nil
		}},
		{name: "malformed JSON", transport: func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"tag_name":`), nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := GitHubReleaseSource{
				Client:   &http.Client{Transport: tt.transport},
				Endpoint: "https://offline.invalid/latest",
			}
			checker := NewChecker(source, filepath.Join(t.TempDir(), "update.json"))
			if result, ok := checker.Check(context.Background(), "1.0.0", true); ok || result != (Result{}) {
				t.Fatalf("failure result = (%#v, %t)", result, ok)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func TestGitHubReleaseSourceOfflineResponses(t *testing.T) {
	tests := []struct {
		name      string
		transport roundTripFunc
		want      string
		wantErr   bool
	}{
		{
			name: "success",
			transport: func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("User-Agent"); got != "termp/1.2.3" {
					t.Fatalf("User-Agent = %q", got)
				}
				if req.Header.Get("Authorization") != "" {
					t.Fatal("anonymous request unexpectedly has Authorization")
				}
				return response(http.StatusOK, `{"tag_name":"v1.3.0"}`), nil
			},
			want: "v1.3.0",
		},
		{name: "network error", transport: func(*http.Request) (*http.Response, error) {
			return nil, errors.New("offline")
		}, wantErr: true},
		{name: "non-200", transport: func(*http.Request) (*http.Response, error) {
			return response(http.StatusInternalServerError, `{"message":"nope"}`), nil
		}, wantErr: true},
		{name: "malformed JSON", transport: func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"tag_name":`), nil
		}, wantErr: true},
		{name: "missing tag", transport: func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{}`), nil
		}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := GitHubReleaseSource{
				Client:   &http.Client{Transport: tt.transport},
				Endpoint: "https://offline.invalid/latest",
			}
			got, err := source.Latest(context.Background(), "1.2.3")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Latest() error = %v, wantErr %t", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("Latest() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGitHubReleaseSourceFollowsOnlyHTTPSRedirects(t *testing.T) {
	release := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"tag_name":"v9.9.9"}`)
	})
	secure := httptest.NewTLSServer(release)
	defer secure.Close()
	plain := httptest.NewServer(release)
	defer plain.Close()

	// The default client has no transport of its own, so it picks up this one.
	original := http.DefaultTransport
	http.DefaultTransport = secure.Client().Transport
	defer func() { http.DefaultTransport = original }()

	for _, tt := range []struct {
		name, target, want string
	}{
		{name: "https", target: secure.URL, want: "v9.9.9"},
		{name: "http", target: plain.URL},
		{name: "loop"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, tt.target+"/latest", http.StatusFound)
			}))
			defer origin.Close()
			got, err := GitHubReleaseSource{Endpoint: origin.URL}.Latest(context.Background(), "1.2.3")
			if got != tt.want || (err == nil) != (tt.want != "") {
				t.Fatalf("Latest() = (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}

// The stub answers every download with a redirect to $REDIRECT_TARGET and, like
// curl, refuses a plain HTTP target only when told to allow nothing but HTTPS.
func TestGenericInstallerDownloadFollowsOnlyHTTPSRedirects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the generic updater is not used on Windows")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(`#!/bin/sh
case "$REDIRECT_TARGET $*" in
	http://*" --proto =https "*) exit 1 ;;
esac
while [ "$1" != -o ]; do shift; done
echo 'touch "$INSTALLER_RAN"' >"$2"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", t.TempDir())

	for name, update := range map[string]func() error{
		"PerformUpdate": func() error {
			return PerformUpdate(context.Background(), InstallGeneric, "v2.3.4", ExecRunner{}, nil, io.Discard, io.Discard)
		},
		"GenericCommand": func() error {
			return exec.Command("sh", "-c", GenericCommand("v2.3.4")).Run()
		},
	} {
		for target, wantRun := range map[string]bool{"https://cdn.invalid/": true, "http://cdn.invalid/": false} {
			t.Run(name+" "+strings.TrimSuffix(target, "://cdn.invalid/"), func(t *testing.T) {
				ran := filepath.Join(t.TempDir(), "ran")
				t.Setenv("INSTALLER_RAN", ran)
				t.Setenv("REDIRECT_TARGET", target)
				err := update()
				_, statErr := os.Stat(ran)
				if (statErr == nil) != wantRun || (err == nil) != wantRun {
					t.Fatalf("installer ran = %t, update error = %v, want run %t", statErr == nil, err, wantRun)
				}
			})
		}
	}
}

func TestDefaultCachePathUsesXDGCacheHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", root)
	want := filepath.Join(root, "termp", "update-check.json")
	if got := DefaultCachePath(); got != want {
		t.Fatalf("DefaultCachePath() = %q, want %q", got, want)
	}
}

func TestDefaultCachePathUsesXDGDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", home)
	var want string
	if runtime.GOOS == "windows" {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		want = filepath.Join(cacheDir, "termp", "update-check.json")
	} else {
		want = filepath.Join(home, ".cache", "termp", "update-check.json")
	}
	if got := DefaultCachePath(); got != want {
		t.Fatalf("DefaultCachePath() = %q, want %q", got, want)
	}
}

func TestReadCacheRejectsOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check.json")
	data := append([]byte(`{"latest_version":"v1.2.0"}`), bytes.Repeat([]byte(" "), usage.MaxStateFileSize)...)
	for size, want := range map[int]bool{usage.MaxStateFileSize: true, usage.MaxStateFileSize + 1: false} {
		if err := os.WriteFile(path, data[:size], 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := readCache(path); ok != want {
			t.Errorf("readCache() of %d bytes = %t, want %t", size, ok, want)
		}
	}
}
