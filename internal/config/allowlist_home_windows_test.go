package config

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestDirectoryAllowlistBackslashHomeOnWindows is #883 with the real home
// lookup (%USERPROFILE%, here containing a space) and the real separator.
func TestDirectoryAllowlistBackslashHomeOnWindows(t *testing.T) {
	home := setTestHome(t)
	for entry, want := range map[string][]string{
		`~\dev`:                underDev,
		`~\dev\`:               underDev,
		`~\dev\oss`:            underOss,
		`~\dev/oss`:            underOss,
		`~/dev\oss`:            underOss,
		`~\DEV\Oss\`:           underOss,
		`~\`:                   underHome,
		`~\..`:                 underParent,
		`~\..\other user`:      {"../other user"},
		`~/..\other user`:      {"../other user"},
		`~\..\..\Windows`:      nil,
		`~user\dev`:            nil,
		`~~\dev`:               nil,
		`\~\dev`:               nil,
		`a\~\dev`:              nil,
		`C:\~\dev`:             nil,
		`\\server\share\~\dev`: nil,
	} {
		if got := allowedHomeDirs("windows", home, entry); !slices.Equal(got, want) {
			t.Errorf("entry %q allows %q, want %q", entry, got, want)
		}
	}
}

// TestManagerReloadBackslashHomeOnWindows runs the user's path end to end:
// respelling an entry with `\` applies at once, and a wider entry still waits
// out the hold.
func TestManagerReloadBackslashHomeOnWindows(t *testing.T) {
	home := setTestHome(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	write := func(entry string) {
		writeConfig(t, path, "enabled = true\n[privacy]\nshow_directory = true\ndirectory_allowlist = ['"+entry+"']\n")
	}
	write(`~/dev`)
	manager := newManagerPathWithHorizon(path, snapshotConfigFile, time.Now, time.Sleep, time.Hour)
	defer manager.Close()
	if got := mustCurrent(t, manager).Privacy.DirectoryAllowlist; !slices.Equal(got, []string{`~/dev`}) {
		t.Fatalf("starting allowlist is %q", got)
	}

	for _, tt := range []struct{ entry, live string }{
		{`~\dev`, `~\dev`},
		{`~\`, `~\dev`},
		{`~\dev\oss`, `~\dev\oss`},
	} {
		write(tt.entry)
		if err := manager.Reload(); err != nil {
			t.Fatalf("Reload() with %q = %v", tt.entry, err)
		}
		resolved := mustCurrent(t, manager).Resolve(registry.Tool{ID: "any"})
		if got := resolved.DirectoryAllowlist; !slices.Equal(got, []string{tt.live}) {
			t.Fatalf("after writing %q the live allowlist is %q, want %q", tt.entry, got, tt.live)
		}
		if !resolved.DirectoryAllowed(filepath.Join(home, "dev", "oss", "myrepo")) {
			t.Errorf("live allowlist %q hides a folder it names", resolved.DirectoryAllowlist)
		}
		if resolved.DirectoryAllowed(filepath.Join(home, "other")) {
			t.Errorf("live allowlist %q shows a folder it does not name", resolved.DirectoryAllowlist)
		}
	}
}
