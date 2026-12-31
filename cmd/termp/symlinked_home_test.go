package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

const linkedHomeAccount = "alice_realname"

// publishedDirectory returns what buildActivity would send to Discord for cwd
// ("" when the directory is hidden), and checks the debug log agrees with it.
func publishedDirectory(t *testing.T, allowlist []string, cwd string, basenameOnly bool) string {
	t.Helper()
	cfg := config.Default()
	cfg.DetailsFormat = "{tool}"
	cfg.Privacy.ShowDirectory = true
	cfg.Privacy.DirectoryBasenameOnly = basenameOnly
	cfg.Privacy.DirectoryAllowlist = allowlist
	detection := detector.Detection{Tool: registry.Tool{ID: "test-tool", DisplayName: "Test Tool"}, Cwd: cwd}
	activity := buildActivity(cfg, detection, "fallback")
	if activity == nil {
		t.Fatal("activity = nil, want outgoing activity")
	}
	shown := strings.TrimPrefix(activity.State, "📁 ")
	logged := debugDetectionDirectory(cfg, detection)
	if logged == "hidden" {
		logged = ""
	}
	if logged != shown {
		t.Errorf("debug log says %q, published %q", logged, shown)
	}
	return shown
}

func setHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func symlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func requireUnixHome(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("home links are resolved on Unix only; Windows compares the paths as reported")
	}
}

// physicalTempDir is t.TempDir() as the kernel spells it (macOS keeps it
// behind the /var link), which is how a process scan reports directories.
func physicalTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestSymlinkedHomeRendersTilde covers #734: the scan reports the physical
// directory while $HOME names a link to it, and the account name was published.
func TestSymlinkedHomeRendersTilde(t *testing.T) {
	requireUnixHome(t)
	root := physicalTempDir(t)
	real := mkdir(t, root, "var", "home", linkedHomeAccount)
	mkdir(t, real, "myproject", "src")
	mkdir(t, real+"2", "myproject")
	parentLink := filepath.Join(symlink(t, filepath.Join(root, "var", "home"), filepath.Join(root, "home")), linkedHomeAccount)
	homeLink := symlink(t, real, filepath.Join(root, "home-link"))

	homes := map[string]string{
		"no links":         real,
		"home is a link":   homeLink,
		"parent is a link": parentLink,
		"trailing slash":   homeLink + "/",
		"dot-dot":          parentLink + "/../" + linkedHomeAccount,
	}
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(strings.ToUpper(real)); err == nil { // case-insensitive volume
			homes["different case"] = filepath.Join(root, "HOME", strings.ToUpper(linkedHomeAccount))
		}
	}
	cwds := []struct{ cwd, basename, twoSegments string }{
		{real, "~", "~"},
		{real + "/myproject", "myproject", "~/myproject"},
		{real + "/myproject/src", "src", "myproject/src"},
		{real + "/deleted-project", "deleted-project", "~/deleted-project"},
		{real + "2", linkedHomeAccount + "2", "home/" + linkedHomeAccount + "2"},
		{real + "2/myproject", "myproject", linkedHomeAccount + "2/myproject"},
	}
	for name, home := range homes {
		t.Run(name, func(t *testing.T) {
			setHome(t, home)
			tilde := config.ResolvedTool{Enabled: true, ShowDirectory: true, DirectoryAllowlist: []string{"~"}}
			// The same directories spelled through $HOME's own link.
			raw := filepath.Clean(home)
			sibling := filepath.Base(raw) + "2"
			spelled := append(slices.Clone(cwds), []struct{ cwd, basename, twoSegments string }{
				{raw, "~", "~"},
				{raw + "/myproject", "myproject", "~/myproject"},
				{raw + "2", sibling, filepath.Base(filepath.Dir(raw)) + "/" + sibling},
				{raw + "2/myproject", "myproject", sibling + "/myproject"},
			}...)
			for _, tt := range spelled {
				for basenameOnly, want := range map[bool]string{true: tt.basename, false: tt.twoSegments} {
					if got := publishedDirectory(t, nil, tt.cwd, basenameOnly); got != want {
						t.Errorf("no allowlist, cwd %q, basename_only=%v: published %q, want %q", tt.cwd, basenameOnly, got, want)
					}
					// "~" allowed: either the allowlist does not match and nothing
					// is shown, or the text is the home-relative one above.
					if !tilde.DirectoryAllowed(tt.cwd) {
						want = ""
					}
					if got := publishedDirectory(t, []string{"~"}, tt.cwd, basenameOnly); got != want {
						t.Errorf("allowlist ~, cwd %q, basename_only=%v: published %q, want %q", tt.cwd, basenameOnly, got, want)
					}
				}
			}
			if tilde.DirectoryAllowed(real + "2") {
				t.Error("allowlist ~ matched a sibling that only shares a name prefix with home")
			}
			// Linux compares allowlist entries literally, so "~" matches the
			// physical directory there only when home has no link in it.
			if want := runtime.GOOS == "darwin" || home == real; tilde.DirectoryAllowed(real) != want {
				t.Errorf("allowlist ~ matches physical home = %v, want %v", !want, want)
			}
		})
	}
}

// TestDisplayKeepsWorkingDirectorySpelling: the display must not follow a link
// in cwd, or it would name a location the allowlist check did not approve.
// The scan reports physical paths, so these inputs only guard displayPaths.
func TestDisplayKeepsWorkingDirectorySpelling(t *testing.T) {
	requireUnixHome(t)
	root := physicalTempDir(t)
	home := mkdir(t, root, linkedHomeAccount)
	srv := mkdir(t, root, "srv")
	inLink := symlink(t, mkdir(t, home, "secret-project"), filepath.Join(srv, "in-link"))
	outLink := symlink(t, mkdir(t, srv, "outside"), filepath.Join(home, "out-link"))
	setHome(t, home)
	// macOS resolves both sides of the allowlist check; Linux compares literally.
	inTilde, outTilde := "srv/in-link", ""
	if runtime.GOOS != "darwin" {
		inTilde, outTilde = "", "~/out-link"
	}
	for _, tt := range []struct {
		cwd       string
		allowlist []string
		want      string
	}{
		{inLink, nil, "srv/in-link"},
		{inLink, []string{"~"}, inTilde},
		{inLink, []string{inLink}, "srv/in-link"},
		{outLink, nil, "~/out-link"},
		{outLink, []string{"~"}, outTilde},
		{outLink, []string{outLink}, "~/out-link"},
	} {
		if got := publishedDirectory(t, tt.allowlist, tt.cwd, false); got != tt.want {
			t.Errorf("cwd %q, allowlist %q: published %q, want %q", tt.cwd, tt.allowlist, got, tt.want)
		}
		if want := filepath.Base(tt.want); tt.want != "" {
			if got := publishedDirectory(t, tt.allowlist, tt.cwd, true); got != want {
				t.Errorf("cwd %q, allowlist %q, basename_only: published %q, want %q", tt.cwd, tt.allowlist, got, want)
			}
		}
	}
}

// TestUnknownHomeHidesDirectory: without a resolvable home no path component
// can be told apart from the account name, so nothing is published (#734).
func TestUnknownHomeHidesDirectory(t *testing.T) {
	requireUnixHome(t)
	root := physicalTempDir(t)
	real := mkdir(t, root, "real", linkedHomeAccount)
	mkdir(t, real, "myproject")
	homes := map[string]string{
		"empty":         "",
		"missing":       filepath.Join(root, "missing", linkedHomeAccount),
		"dangling link": symlink(t, filepath.Join(root, "gone", linkedHomeAccount), filepath.Join(root, "dangling")),
		"link loop":     symlink(t, filepath.Join(root, "loop"), filepath.Join(root, "loop")),
	}
	for name, home := range homes {
		t.Run(name, func(t *testing.T) {
			setHome(t, home)
			for _, cwd := range []string{real, real + "/myproject", filepath.Join(root, "gone", linkedHomeAccount)} {
				for _, basenameOnly := range []bool{true, false} {
					if got := publishedDirectory(t, nil, cwd, basenameOnly); got != "" {
						t.Errorf("cwd %q, basename_only=%v: published %q, want nothing", cwd, basenameOnly, got)
					}
				}
			}
		})
	}
	t.Run("unset", func(t *testing.T) {
		setHome(t, "") // restores the variable afterwards
		os.Unsetenv("HOME")
		if got := publishedDirectory(t, nil, real, true); got != "" {
			t.Errorf("published %q, want nothing", got)
		}
	})
}

// TestRootHome pins the "/" home of containers and the root user.
func TestRootHome(t *testing.T) {
	requireUnixHome(t)
	setHome(t, "/")
	for cwd, want := range map[string]string{"/": "", "/no-such-dir-734": "~/no-such-dir-734", "/no-such-dir-734/src": "no-such-dir-734/src"} {
		if got := publishedDirectory(t, nil, cwd, false); got != want {
			t.Errorf("cwd %q: published %q, want %q", cwd, got, want)
		}
	}
}

// BenchmarkBuildActivityDirectory measures the per-publish cost of resolving
// home.
func BenchmarkBuildActivityDirectory(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	cfg := config.Default()
	cfg.Privacy.ShowDirectory = true
	detection := detector.Detection{Tool: registry.Tool{ID: "test-tool", DisplayName: "Test Tool"}, Cwd: home}
	for b.Loop() {
		buildActivity(cfg, detection, "fallback")
	}
}
