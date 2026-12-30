package termp_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallerFailuresPrintRetryCommandAndLeaveNoBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}

	tests := []struct {
		name       string
		curlScript string
		tarScript  string
	}{
		{
			name: "checksum download",
			curlScript: `case "$url" in
	*/checksums.txt) exit 22 ;;
	*) printf 'partial archive' >"$dest" ;;
esac`,
		},
		{
			name: "fallback archive download",
			curlScript: `case "$url" in
	https://termp.polter.sh/*) exit 22 ;;
	*/checksums.txt) printf '%064d  termp_1.2.3_linux_amd64.tar.gz\n' 0 >"$dest" ;;
	*) exit 22 ;;
esac`,
		},
		{
			name: "archive extraction",
			curlScript: `case "$url" in
	*/checksums.txt) printf '%064d  termp_1.2.3_linux_amd64.tar.gz\n' 0 >"$dest" ;;
	*) printf 'archive' >"$dest" ;;
esac`,
			tarScript: "exit 2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			binDir := filepath.Join(root, "install bin")
			if err := os.Mkdir(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fakeBin := filepath.Join(root, "fakebin")
			if err := os.Mkdir(fakeBin, 0o755); err != nil {
				t.Fatal(err)
			}
			curlLog := filepath.Join(root, "curl.log")
			writeExecutable(t, fakeBin, "uname", `#!/bin/sh
case "$1" in
	-s) printf 'Linux\n' ;;
	-m) printf 'x86_64\n' ;;
	*) exit 1 ;;
esac
`)
			writeExecutable(t, fakeBin, "curl", `#!/bin/sh
printf '%s\n' "$*" >>"$CURL_LOG"
while [ "$#" -gt 0 ]; do
	case "$1" in
		--connect-timeout | --max-time) shift 2 ;;
		-o) dest=$2; shift 2 ;;
		*) url=$1; shift ;;
	esac
done
`+tt.curlScript+`
`)
			writeExecutable(t, fakeBin, "sha256sum", `#!/bin/sh
printf '%064d  %s\n' 0 "$1"
`)
			tarScript := tt.tarScript
			if tarScript == "" {
				tarScript = "exit 99"
			}
			writeExecutable(t, fakeBin, "tar", "#!/bin/sh\n"+tarScript+"\n")

			command := exec.Command("sh", "install.sh")
			command.Env = append(os.Environ(),
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"VERSION=v1.2.3",
				"BINDIR="+binDir,
				"TERMP_DOWNLOAD_CHANNEL=update",
				"NO_UPDATE_CHECK=1",
				"CURL_LOG="+curlLog,
				"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
				"XDG_STATE_HOME="+filepath.Join(root, "state"),
				"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
			)
			output, err := command.CombinedOutput()
			if err == nil {
				t.Fatalf("installer succeeded unexpectedly:\n%s", output)
			}

			wantRetry := "termp install: retry with: curl -fsSL https://termp.polter.sh/install.sh | " +
				"VERSION='v1.2.3' BINDIR='" + binDir + "' TERMP_DOWNLOAD_CHANNEL='update' sh"
			if got := string(output); !strings.Contains(got, wantRetry) {
				t.Fatalf("installer output missing retry command %q:\n%s", wantRetry, got)
			}
			if strings.Contains(string(output), " sh install.sh") {
				t.Fatalf("retry guidance refers to a local install.sh:\n%s", output)
			}
			if _, statErr := os.Stat(filepath.Join(binDir, "termp")); !os.IsNotExist(statErr) {
				t.Fatalf("failed install left destination binary behind: %v", statErr)
			}
			curlCalls, readErr := os.ReadFile(curlLog)
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, call := range strings.Split(strings.TrimSpace(string(curlCalls)), "\n") {
				if !strings.Contains(call, "--connect-timeout 10 --max-time 300 -fsSL") {
					t.Fatalf("installer curl call has no bounded transfer: %q", call)
				}
			}
		})
	}
}

// The stub answers every download with a redirect to $REDIRECT_TARGET and, like
// curl, refuses a plain HTTP target only when told to allow nothing but HTTPS.
// The checksums come from the same target as the archive, so they match it.
func TestInstallerDownloadsFollowOnlyHTTPSRedirects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}
	for _, tt := range []struct {
		name, target, version string
		wantInstall           bool
	}{
		{name: "https", target: "https://cdn.invalid/", wantInstall: true},
		{name: "https pinned", target: "https://cdn.invalid/", version: "v1.2.3", wantInstall: true},
		{name: "http", target: "http://cdn.invalid/"},
		{name: "http pinned", target: "http://cdn.invalid/", version: "v1.2.3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			stubs, binDir := filepath.Join(root, "stubs"), filepath.Join(root, "bin")
			for _, dir := range []string{stubs, binDir} {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeExecutable(t, stubs, "uname", "#!/bin/sh\n[ \"$1\" = -s ] && echo Linux || echo x86_64\n")
			writeExecutable(t, stubs, "sha256sum", "#!/bin/sh\nprintf '%064d  %s\\n' 0 \"$1\"\n")
			writeExecutable(t, stubs, "tar", "#!/bin/sh\ntouch \"$4/termp\"\n")
			writeExecutable(t, stubs, "curl", `#!/bin/sh
case "$REDIRECT_TARGET $*" in
	http://*" --proto =https "*) exit 1 ;;
esac
while [ "$2" != -o ]; do shift; done
case "$1" in
	*/releases/latest) echo '"tag_name": "v1.2.3"' >"$3" ;;
	*/checksums.txt) printf '%064d  termp_1.2.3_linux_amd64.tar.gz\n' 0 >"$3" ;;
	*) echo archive >"$3" ;;
esac
`)
			command := exec.Command("sh", "install.sh")
			command.Env = append(os.Environ(),
				"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
				"VERSION="+tt.version,
				"BINDIR="+binDir,
				"TMPDIR="+root,
				"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
				"REDIRECT_TARGET="+tt.target,
			)
			output, err := command.CombinedOutput()
			_, statErr := os.Stat(filepath.Join(binDir, "termp"))
			if (statErr == nil) != tt.wantInstall || (err == nil) != tt.wantInstall {
				t.Fatalf("installed = %t, error = %v, want install %t:\n%s", statErr == nil, err, tt.wantInstall, output)
			}
		})
	}
}

func TestInstallerWgetDownloadsAreBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}

	root := t.TempDir()
	binDir := filepath.Join(root, "install bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(root, "fakebin")
	if err := os.Mkdir(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"awk", "mkdir", "mktemp", "rm", "sed", "tr"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("find test dependency %s: %v", name, err)
		}
		if err := os.Symlink(path, filepath.Join(fakeBin, name)); err != nil {
			t.Fatalf("link test dependency %s: %v", name, err)
		}
	}

	wgetLog := filepath.Join(root, "wget.log")
	writeExecutable(t, fakeBin, "uname", `#!/bin/sh
case "$1" in
	-s) printf 'Linux\n' ;;
	-m) printf 'x86_64\n' ;;
	*) exit 1 ;;
esac
`)
	writeExecutable(t, fakeBin, "wget", `#!/bin/sh
printf '%s\n' "$*" >>"$WGET_LOG"
while [ "$#" -gt 0 ]; do
	case "$1" in
		--timeout=10 | --tries=1 | -q) shift ;;
		-O) dest=$2; shift 2 ;;
		*) url=$1; shift ;;
	esac
done
case "$url" in
	*/checksums.txt) printf '%064d  termp_1.2.3_linux_amd64.tar.gz\n' 0 >"$dest" ;;
	*) printf 'archive' >"$dest" ;;
esac
`)
	writeExecutable(t, fakeBin, "sha256sum", `#!/bin/sh
printf '%064d  %s\n' 0 "$1"
`)
	writeExecutable(t, fakeBin, "tar", "#!/bin/sh\nexit 2\n")

	command := exec.Command("sh", "install.sh")
	command.Env = append(os.Environ(),
		"PATH="+fakeBin,
		"VERSION=v1.2.3",
		"BINDIR="+binDir,
		"TERMP_DOWNLOAD_CHANNEL=update",
		"NO_UPDATE_CHECK=1",
		"WGET_LOG="+wgetLog,
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_STATE_HOME="+filepath.Join(root, "state"),
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
	)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("installer succeeded unexpectedly:\n%s", output)
	}

	wgetCalls, readErr := os.ReadFile(wgetLog)
	if readErr != nil {
		t.Fatalf("read wget log: %v\ninstaller output:\n%s", readErr, output)
	}
	for _, call := range strings.Split(strings.TrimSpace(string(wgetCalls)), "\n") {
		if !strings.Contains(call, "--timeout=10 --tries=1 -q") {
			t.Fatalf("installer wget call has no bounded retry/transfer: %q", call)
		}
	}
}

func TestInstallerLabelsUninstallAsLoginOnly(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(script)
	if strings.Contains(text, "remove:   termp uninstall") {
		t.Fatal("installer still labels the start-at-login alias as full removal")
	}
	if !strings.Contains(text, "login off: termp uninstall") {
		t.Fatal("installer missing login-only guidance")
	}
}

// A tag the script accepts goes into download URLs as it is, so one it cannot use
// must stop it before the first download (#825).
func TestInstallerRefusesHostileTagBeforeDownloading(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}
	tag := `v1.2.3\0/../../../../../attacker/repo/releases/download/v1.0.0`
	for _, source := range []string{"VERSION", "latest.json"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			stubs, log := filepath.Join(root, "stubs"), filepath.Join(root, "curl.log")
			if err := os.Mkdir(stubs, 0o755); err != nil {
				t.Fatal(err)
			}
			writeExecutable(t, stubs, "uname", "#!/bin/sh\n[ \"$1\" = -s ] && echo Linux || echo x86_64\n")
			writeExecutable(t, stubs, "curl", `#!/bin/sh
while [ "$2" != -o ]; do shift; done
case "$1" in
	*/releases/latest) printf '"tag_name": "%s"\n' "$LATEST_TAG" >"$3" ;;
	*) printf '%s\n' "$1" >>"$CURL_LOG"; exit 22 ;;
esac
`)
			version := tag
			if source == "latest.json" {
				version = ""
			}
			command := exec.Command("sh", "install.sh")
			command.Env = append(os.Environ(),
				"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
				"VERSION="+version,
				"LATEST_TAG="+tag,
				"CURL_LOG="+log,
				"BINDIR="+root,
				"TMPDIR="+root,
			)
			output, err := command.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "invalid release tag: "+tag) {
				t.Errorf("error = %v, want invalid release tag:\n%s", err, output)
			}
			if urls, err := os.ReadFile(log); !os.IsNotExist(err) {
				t.Errorf("installer downloaded with a hostile tag (%v):\n%s", err, urls)
			}
		})
	}
}

func TestInstallerTagGrammar(t *testing.T) {
	accepted := []string{
		"v1.2.3", "1.2.3", "v0.0.0", "v10.20.30", "v1.0.0-alpha.1", "v1.0.0-0.3.7", "v1.0.0-x-y-z.--",
		"v1.0.0+001", "v1.0.0-beta+exp.sha.5114f85",
	}
	rejected := []string{
		"", "v", "latest", "V1.2.3", "v1.2", "v1.2.3.4", "v01.2.3", "v1.2.3-", "v1.2.3+", "v1.2.3-01",
		"v1.2.3-a..b", "v1.2.3+a+b", "v1.2.3/..", "../v1.2.3", "v1.2.3?x=1", "v1.2.3%2f", "v1.2.3$(id)",
		`v1.2.3\0`, `v1.2.3\0?x=1`, `v1.2.3\000/x`, `v1.2.3-a\0/../b`, `v1.2.\063`, `v1.2.3-\141`, `v1.2.3\nfoo`, `v1.2.3\`,
		"v1.2.3 ", " v1.2.3", "v1.2.3\t", "v1.2.3\n", "v1.2\n3", "v1.2.3\nfoo", "v1.2.3\r", "v1.2.3\x1b[31m",
		"v1.2.3-é", "v1.2.3-\xe9", "v1.2.3\xff",
	}
	eachInstallerShell(t, func(t *testing.T, run func(string, ...string) string) {
		for want, tags := range map[string][]string{"accepted": accepted, "rejected": rejected} {
			for _, tag := range tags {
				got := run(`if valid_semver_tag "$TAG"; then echo accepted; else echo rejected; fi`, "TAG="+tag)
				if got != want+"\n" {
					t.Errorf("tag %q: %q, want %s", tag, got, want)
				}
			}
		}
	})
}

func TestInstallerVerifyChecksumMatchesOneExactEntry(t *testing.T) {
	const name = "termp_1.2.3_linux_amd64.tar.gz"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("archive")))
	other := strings.Repeat("0", 64)
	entry := digest + "  " + name + "\n"
	root := t.TempDir()
	archive, checksums := filepath.Join(root, "archive"), filepath.Join(root, "checksums.txt")
	if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, contents, archiveName string
		verified                    bool
	}{
		{"only entry", entry, name, true},
		{"among others", other + "  termp_1.2.3_darwin_arm64.tar.gz\n" + entry + other + "  .*\n", name, true},
		{"very long other name", other + "  " + strings.Repeat("a", 100000) + "\n" + entry, name, true},
		{"empty file", "", name, false},
		{"no entry", digest + "  other\n", name, false},
		{"two entries", entry + entry, name, false},
		{"wrong digest", other + "  " + name + "\n", name, false},
		{"empty line", entry + "\n", name, false},
		{"malformed line", "junk\n" + entry, name, false},
		{"short digest", digest[:63] + "  " + name + "\n", name, false},
		{"long digest", "0" + entry, name, false},
		{"short digest on another line", "abc  other\n" + entry, name, false},
		{"not hexadecimal", "g" + entry[1:], name, false},
		{"CRLF", strings.ReplaceAll(entry, "\n", "\r\n"), name, false},
		{"regular expression", digest + "  .*\n", name, false},
		{"dots as wildcards", digest + "  termp-1-2-3_linux_amd64-tar-gz\n", name, false},
		{"prefix", digest + "  termp_1.2.3\n", name, false},
		{"longer name", digest + "  " + name + ".sig\n", name, false},
		{"name with a space", digest + "  " + name + " evil\n", name, false},
		{"name with a NUL", digest + "  " + name + "\x00evil\n", name, false},
		{"escape in entry", digest + `  \164` + name[1:] + "\n", name, false},
		{"truncating escape in archive name", digest + "  termp_1.2.3\n", `termp_1.2.3\0?x=1_linux_amd64.tar.gz`, false},
		{"octal escape in archive name", entry, `\164` + name[1:], false},
	}
	eachInstallerShell(t, func(t *testing.T, run func(string, ...string) string) {
		for _, tt := range tests {
			if err := os.WriteFile(checksums, []byte(tt.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			want := "refused\n"
			if tt.verified {
				want = "verified\n"
			}
			got := run(`if verify_checksum "$SUMS" "$ARCHIVE" "$NAME" 2>/dev/null; then echo verified; else echo refused; fi`,
				"SUMS="+checksums, "ARCHIVE="+archive, "NAME="+tt.archiveName)
			if got != want {
				t.Errorf("%s: %q, want %q", tt.name, got, want)
			}
		}
	})
}

// The failing sed stands in for macOS's, which gives up on invalid UTF-8.
func TestInstallerShellQuoteAlwaysQuotes(t *testing.T) {
	eachInstallerShell(t, func(t *testing.T, run func(string, ...string) string) {
		for _, value := range []string{"", "v1.2.3", "it's", "'''", "\xff'; echo injected #", `a\'b\`, "$(id)`id`", "%s\n\n", "\x01\x7f'"} {
			for _, sed := range []string{"", "sed() { return 1; }; "} {
				got := run(sed+`printf 'set -- %s; printf %%s "$1"' "$(shell_quote "$VALUE")" | sh`, "VALUE="+value)
				if got != value {
					t.Errorf("sed stub %q: %q came back from the shell as %q", sed, value, got)
				}
			}
		}
	})
}

// eachInstallerShell runs test under every installed sh and awk that install.sh
// may meet. run executes code after install.sh's function definitions.
func eachInstallerShell(t *testing.T, test func(t *testing.T, run func(code string, env ...string) string)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is not used on Windows")
	}
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions, _, found := strings.Cut(string(script), "\nif ! tmpdir=")
	if !found {
		t.Fatal("install.sh no longer starts its work with tmpdir")
	}
	for _, awk := range []string{"awk", "mawk", "gawk", "busybox"} {
		awkPath, err := exec.LookPath(awk)
		if err != nil {
			continue
		}
		bin := t.TempDir()
		if err := os.Symlink(awkPath, filepath.Join(bin, "awk")); err != nil {
			t.Fatal(err)
		}
		for _, shell := range []string{"sh", "dash", "bash", "busybox"} {
			shellPath, err := exec.LookPath(shell)
			if err != nil {
				continue
			}
			t.Run(shell+" with "+awk, func(t *testing.T) {
				resolvedShell, _ := filepath.EvalSymlinks(shellPath)
				resolvedAwk, _ := filepath.EvalSymlinks(awkPath)
				t.Logf("shell %s, awk %s", resolvedShell, resolvedAwk)
				test(t, func(code string, env ...string) string {
					args := []string{"-c", functions + "\n" + code}
					if shell == "busybox" {
						args = append([]string{"sh"}, args...)
					}
					command := exec.Command(shellPath, args...)
					command.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "LC_ALL=en_US.UTF-8")
					command.Env = append(command.Env, env...)
					output, err := command.Output()
					if err != nil {
						t.Errorf("run %q with %q: %v", code, env, err)
					}
					return string(output)
				})
			})
		}
	}
}

func writeExecutable(t *testing.T, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}
