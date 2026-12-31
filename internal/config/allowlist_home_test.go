package config

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// allowlistHomeDirs are the directories, relative to home, that the tests below
// ask about.
var allowlistHomeDirs = []string{"..", "../other user", ".", "dev", "dev/oss", "dev/oss/repo", "dev2", "other"}

var (
	underParent = allowlistHomeDirs
	underHome   = allowlistHomeDirs[2:]
	underDev    = []string{"dev", "dev/oss", "dev/oss/repo"}
	underOss    = []string{"dev/oss", "dev/oss/repo"}
)

// allowedHomeDirs lists the allowlistHomeDirs that one allowlist entry shows on
// goos.
func allowedHomeDirs(goos, home, entry string) []string {
	var allowed []string
	for _, dir := range allowlistHomeDirs {
		if allowlistTool(entry).directoryAllowedOn(goos, filepath.Join(home, dir)) {
			allowed = append(allowed, dir)
		}
	}
	return allowed
}

func setTestHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(canonicalTestPath(t, t.TempDir()), "some user")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// TestDirectoryAllowlistBackslashHomePerPlatform covers #883. Entries whose
// remainder needs `\` to be a separator are in the Windows-only test, because
// the separator follows the host.
func TestDirectoryAllowlistBackslashHomePerPlatform(t *testing.T) {
	home := setTestHome(t)
	for _, tt := range []struct {
		entry   string
		windows []string
		unix    []string
	}{
		{entry: `~\dev`, windows: underDev},
		{entry: `~\dev/`, windows: underDev},
		{entry: `~\dev/oss`, windows: underOss},
		{entry: `~\`, windows: underHome},
		{entry: ` ~\dev `, windows: underDev},
		// `..` reaches exactly as far as it does in the `/` spelling.
		{entry: `~\..`, windows: underParent},
		{entry: `~/..`, windows: underParent, unix: underParent},
		{entry: `~\../other user`, windows: []string{"../other user"}},
		{entry: `~/../other user`, windows: []string{"../other user"}, unix: []string{"../other user"}},
		{entry: `~`, windows: underHome, unix: underHome},
		{entry: `~/dev`, windows: underDev, unix: underDev},
		// Not home-relative anywhere.
		{entry: `~dev`},
		{entry: `~user\dev`},
		{entry: `~~\dev`},
		{entry: `\~\dev`},
		{entry: `a\~\dev`},
		{entry: `C:\~\dev`},
		{entry: `\\server\share\~\dev`},
	} {
		for _, goos := range []string{"windows", "darwin", "linux", "freebsd"} {
			want := tt.unix
			if goos == "windows" {
				want = tt.windows
			}
			if got := allowedHomeDirs(goos, home, tt.entry); !slices.Equal(got, want) {
				t.Errorf("%s: entry %q allows %q, want %q", goos, tt.entry, got, want)
			}
		}
	}

	// On Unix the entry keeps naming the literal relative path it always has.
	if !allowlistTool(`~\dev`).directoryAllowedOn("linux", `~\dev`) {
		t.Error("linux: `~\\dev` no longer matches its own literal spelling")
	}
}

// TestDirectoryAllowlistBackslashHomeDecodes feeds the seam what the TOML
// decoder really produces for each way of writing the entry.
func TestDirectoryAllowlistBackslashHomeDecodes(t *testing.T) {
	home := setTestHome(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, authored := range []string{`'~\dev'`, `"~\\dev"`} {
		writeConfig(t, path, "[privacy]\nshow_directory = true\ndirectory_allowlist = ["+authored+"]\n")
		cfg, err := LoadPath(path)
		if err != nil {
			t.Fatalf("LoadPath() with %s = %v", authored, err)
		}
		resolved := cfg.Resolve(registry.Tool{ID: "any"})
		if !resolved.directoryAllowedOn("windows", filepath.Join(home, "dev", "myrepo")) {
			t.Errorf("%s decoded to %q, which hides the folder it names", authored, resolved.DirectoryAllowlist)
		}
		if resolved.directoryAllowedOn("windows", filepath.Join(home, "other")) {
			t.Errorf("%s decoded to %q, which shows a folder it does not name", authored, resolved.DirectoryAllowlist)
		}
	}
}
