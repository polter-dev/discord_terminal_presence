package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

const (
	defaultConfigDir  = ".config"
	defaultConfigFile = "config.toml"
	appConfigDir      = "termp"
	maxConfigFileSize = 1 << 20
	// DefaultFeedbackURL deep-links to the live feedback form via the page's only stable anchor, the Turnstile container.
	DefaultFeedbackURL = "https://termp.polter.sh/#feedback-turnstile"
	// maxTOMLNestingDepth bounds how deeply inline tables/arrays (`{`/`[`) may
	// nest before a config is rejected outright, without ever handing the
	// bytes to the TOML decoder. Real configs nest 1-2 levels deep at most;
	// 100 is far beyond any legitimate document. This exists because
	// BurntSushi/toml v1.6.0 decodes deeply-nested inline tables in O(n^2):
	// a syntactically valid ~58KB document nested ~15000 levels deep takes
	// ~18s to decode with no deadline, hanging both the parsesAsTOML probe
	// and the real decode path, including the live daemon's config-reload
	// path (#497). Dots in keys and table headers nest tables at the same
	// cost, so they are held to the same limit, counted separately (#737).
	maxTOMLNestingDepth = 100
	// maxTOMLKeyBytes bounds the key text the decoder has to build. It stores
	// the full path again for every key and bracket under a table, so one long
	// name above many short keys costs their product (#751). The most expensive
	// document found under this limit peaks near 320 MB. Configs made only of
	// documented settings stay under it even at maxConfigFileSize.
	maxTOMLKeyBytes = 32 << 20
	// tomlKeySegmentBytes is the decoder's own overhead per path segment: a
	// 16-byte string header and 25 bytes reserved by toml.Key.String.
	tomlKeySegmentBytes = 40
)

const BuiltInFallbackMessage = "Working on something"

var defaultFallbackMessages = []string{BuiltInFallbackMessage, "In the terminal"}

// ErrConfigBeingWritten reports that a whole-document load could not obtain
// a settled snapshot without risking a destructive writeback from a guess.
var ErrConfigBeingWritten = errors.New("config is being written right now; try again")

// DefaultAccentColor preserves the original adaptive purple TUI palette.
const DefaultAccentColor = "purple"

const maxActivityTextLength = 128

var hexColorPattern = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// UI controls terminal interface appearance.
type UI struct {
	AccentColor string `toml:"accent_color"`
}

// Display controls which activity fields are shown by default.
type Display struct {
	ToolName     bool `toml:"tool_name"`
	ElapsedTimer bool `toml:"elapsed_timer"`
	SmallImage   bool `toml:"small_image"`
	Collection   bool `toml:"collection"`
	Buttons      bool `toml:"buttons"`
}

// Privacy controls directory display. Directory display is off by default.
type Privacy struct {
	ShowDirectory         bool     `toml:"show_directory"`
	DirectoryAllowlist    []string `toml:"directory_allowlist"`
	DirectoryBasenameOnly bool     `toml:"directory_basename_only"`
}

// CTA controls the prototype call-to-action presence button.
type CTA struct {
	Enabled bool   `toml:"enabled"`
	Label   string `toml:"label"`
	URL     string `toml:"url"`
}

// ToolOverride contains optional per-tool display/privacy settings.
type ToolOverride struct {
	Enabled               *bool             `toml:"enabled"`
	ToolName              *bool             `toml:"tool_name"`
	ElapsedTimer          *bool             `toml:"elapsed_timer"`
	SmallImage            *bool             `toml:"small_image"`
	ShowDirectory         *bool             `toml:"show_directory"`
	DirectoryAllowlist    []string          `toml:"directory_allowlist"`
	DirectoryBasenameOnly *bool             `toml:"directory_basename_only"`
	Buttons               []registry.Button `toml:"buttons"`
	buttonsSet            bool
	allowlistSet          bool
}

// Config is the loaded TOML configuration plus load metadata.
type Config struct {
	Enabled              bool                    `toml:"enabled"`
	StartAtLogin         bool                    `toml:"start_at_login"`
	UpdateCheck          bool                    `toml:"update_check"`
	AutoUpdate           bool                    `toml:"auto_update"`
	ScanInterval         string                  `toml:"scan_interval"`
	IdleClearTimeout     string                  `toml:"idle_clear_timeout"`
	Pin                  string                  `toml:"pin"`
	HeadlinerIdleTimeout string                  `toml:"headliner_idle_timeout"`
	ActivitySwitching    bool                    `toml:"activity_switching"`
	DetailsFormat        string                  `toml:"details_format"`
	FallbackMessages     []string                `toml:"fallback_messages"`
	FeedbackURL          string                  `toml:"feedback_url"`
	UI                   UI                      `toml:"ui"`
	Display              Display                 `toml:"display"`
	Privacy              Privacy                 `toml:"privacy"`
	CTA                  CTA                     `toml:"cta"`
	Tools                map[string]ToolOverride `toml:"tools"`
	CustomTools          []registry.CustomTool   `toml:"custom_tools"`
	Path                 string                  `toml:"-"`
	Warnings             []string                `toml:"-"`
}

type pathResolver struct {
	goos          string
	getenv        func(string) string
	userHomeDir   func() (string, error)
	userConfigDir func() (string, error)
	stat          func(string) (os.FileInfo, error)
	copyFile      func(string, string) error
}

type fileConfig struct {
	Enabled              bool                    `toml:"enabled"`
	StartAtLogin         bool                    `toml:"start_at_login"`
	UpdateCheck          bool                    `toml:"update_check"`
	AutoUpdate           bool                    `toml:"auto_update"`
	ScanInterval         string                  `toml:"scan_interval"`
	IdleClearTimeout     string                  `toml:"idle_clear_timeout"`
	Pin                  string                  `toml:"pin"`
	HeadlinerIdleTimeout string                  `toml:"headliner_idle_timeout"`
	ActivitySwitching    bool                    `toml:"activity_switching"`
	DetailsFormat        string                  `toml:"details_format"`
	FallbackMessages     []string                `toml:"fallback_messages"`
	FeedbackURL          string                  `toml:"feedback_url"`
	UI                   UI                      `toml:"ui"`
	Display              Display                 `toml:"display"`
	Privacy              Privacy                 `toml:"privacy"`
	CTA                  CTA                     `toml:"cta"`
	Tools                map[string]ToolOverride `toml:"tools"`
	CustomTools          []customTool            `toml:"custom_tools"`
}

type customTool struct {
	ID          string      `toml:"id"`
	DisplayName string      `toml:"display_name"`
	Match       customMatch `toml:"match"`
	Exclude     string      `toml:"exclude"`
	ImageKey    string      `toml:"image_key"`
	ImageURL    string      `toml:"image_url"`
	IconSlug    string      `toml:"icon_slug"`
	// IconSource optionally selects "simpleicons" or "lobehub"; empty defaults in registry.
	IconSource string            `toml:"icon_source"`
	Priority   int               `toml:"priority"`
	Buttons    []registry.Button `toml:"buttons"`
}

type customMatch struct {
	Name  string `toml:"name"`
	Regex string `toml:"regex"`
}

// ResolvedTool is the effective config for one detected tool.
type ResolvedTool struct {
	Enabled               bool
	ToolName              bool
	ElapsedTimer          bool
	SmallImage            bool
	Collection            bool
	ButtonsEnabled        bool
	ShowDirectory         bool
	DirectoryAllowlist    []string
	DirectoryBasenameOnly bool
	Buttons               []registry.Button
}

// Default returns the privacy-first config defaults.
func Default() Config {
	return Config{
		Enabled:              true,
		StartAtLogin:         true,
		UpdateCheck:          true,
		AutoUpdate:           false,
		ScanInterval:         "3s",
		IdleClearTimeout:     "20m",
		HeadlinerIdleTimeout: "60s",
		ActivitySwitching:    true,
		DetailsFormat:        "Using {tool}",
		FallbackMessages:     append([]string(nil), defaultFallbackMessages...),
		FeedbackURL:          DefaultFeedbackURL,
		UI: UI{
			AccentColor: DefaultAccentColor,
		},
		Display: Display{
			ToolName:     true,
			ElapsedTimer: true,
			SmallImage:   true,
			Collection:   true,
			Buttons:      true,
		},
		Privacy: Privacy{
			ShowDirectory:         false,
			DirectoryBasenameOnly: true,
		},
		CTA: CTA{
			Enabled: true,
			Label:   "What is this?",
			URL:     "https://termp.polter.sh/",
		},
		Tools: make(map[string]ToolOverride),
	}
}

// DefaultPath returns the XDG-aware config path.
func DefaultPath() string {
	return defaultPathFor(pathResolver{
		goos:          runtime.GOOS,
		getenv:        os.Getenv,
		userHomeDir:   os.UserHomeDir,
		userConfigDir: os.UserConfigDir,
		stat:          os.Stat,
		copyFile:      copyFileBestEffort,
	})
}

func defaultPathFor(resolver pathResolver) string {
	if resolver.goos == "windows" {
		return defaultWindowsPathFor(resolver)
	}
	if xdg := resolver.getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, appConfigDir, defaultConfigFile)
	}
	home, err := resolver.userHomeDir()
	if err != nil || home == "" {
		return filepath.Join(appConfigDir, defaultConfigFile)
	}
	return filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
}

func defaultWindowsPathFor(resolver pathResolver) string {
	native := filepath.Join(appConfigDir, defaultConfigFile)
	if configDir, err := resolver.userConfigDir(); err == nil && configDir != "" {
		native = filepath.Join(configDir, appConfigDir, defaultConfigFile)
	}
	home, err := resolver.userHomeDir()
	if err != nil || home == "" {
		return native
	}
	legacy := filepath.Join(home, defaultConfigDir, appConfigDir, defaultConfigFile)
	return migrateLegacyPath(native, legacy, resolver)
}

func migrateLegacyPath(native, legacy string, resolver pathResolver) string {
	// Prefer the native Windows path, but copy an existing legacy file forward
	// before using it; if migration fails, keep reading the legacy file.
	if _, err := resolver.stat(native); err == nil {
		return native
	}
	if _, err := resolver.stat(legacy); err != nil {
		return native
	}
	if err := resolver.copyFile(legacy, native); err != nil {
		return legacy
	}
	return native
}

func copyFileBestEffort(from, to string) error {
	sourceInfo, err := os.Stat(from)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	dir := filepath.Dir(to)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(to)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(sourceInfo.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, to)
}

// AnnotatedSample returns a fully-commented config file containing every default key.
func AnnotatedSample() string {
	cfg := Default()
	return fmt.Sprintf(`# termp config
# This file is hot-reloaded by the daemon.

enabled = %t                # Master switch. When false, no Discord presence is shown.
start_at_login = %t         # Start termp automatically when you log in.
update_check = %t           # Check GitHub Releases for updates; NO_UPDATE_CHECK also disables this.
auto_update = %t            # Silently install newer releases; the daemon restarts itself to apply them. Off by default.
scan_interval = %q        # How often termp scans local processes.
idle_clear_timeout = %q       # Clear presence after this much terminal inactivity; "0" disables idle clear.
#                              On Windows, a system-wide input timer means injected input can prevent idle clear.
pin = %q                    # Prefer this tool ID as the headliner when it is running.
headliner_idle_timeout = %q # How long the current headliner must be idle before switching.
activity_switching = %t     # Let recent activity switch the headliner after the idle timeout.
details_format = %q # Set a custom template to override the default card cascade; supports {tool} and {dir}.
fallback_messages = %s # Random fallback details; one is chosen once per daemon session.
feedback_url = %q # URL opened by the settings feedback action.

[ui]
accent_color = %q          # TUI accent: purple, blue, green, orange, pink, red, or #RRGGBB.

[display]
tool_name = %t              # Show the tool display name in Discord details.
elapsed_timer = %t          # Show Discord's elapsed timer for the session.
small_image = %t            # Show an optional small image for another running tool.
collection = %t             # Show other running tools on the card.
buttons = %t                # Show Discord activity buttons when available.

[privacy]
show_directory = %t         # Show the working directory on Discord. Off by default.
# directory_allowlist = ["~/projects"] # Optional path prefixes allowed when show_directory is true.
#                              Unset (the default) means no restriction. A key that is present must
#                              have at least one non-blank entry: an empty or blank-only list is rejected.
directory_basename_only = %t # Show only the final directory name; false shows at most the last two segments.
#                              Either way, your home folder itself normally shows as "~" rather than
#                              your account name (may fall back on an unusual volume, or a redirected home on Windows).

[cta]
enabled = %t                # Show the "What is this?" button when fewer than two tool buttons exist.
label = %q       # Label for the CTA button.
url = %q       # URL for the CTA button.

# [[custom_tools]]
# id = "lazygit"            # Stable tool ID.
# display_name = "lazygit"  # Name shown in Discord.
# match = { name = "lazygit" } # Exact program name, or a regex: { regex = '(^|/)lazygit(\.exe)?$' }
# #                            A regex is tested on the program's name and on its path, not on its arguments.
# exclude = "--helper"       # Optional regex rejecting helper processes by name, path, or first argument.
# image_url = "https://example.com/lazygit.png" # Logo URL used by Discord.
# priority = 10              # Higher priority wins when multiple tools match.
`, cfg.Enabled, cfg.StartAtLogin, cfg.UpdateCheck, cfg.AutoUpdate, cfg.ScanInterval, cfg.IdleClearTimeout, cfg.Pin, cfg.HeadlinerIdleTimeout,
		cfg.ActivitySwitching, cfg.DetailsFormat, tomlStringArray(cfg.FallbackMessages), cfg.FeedbackURL, cfg.UI.AccentColor,
		cfg.Display.ToolName, cfg.Display.ElapsedTimer, cfg.Display.SmallImage, cfg.Display.Collection, cfg.Display.Buttons,
		cfg.Privacy.ShowDirectory, cfg.Privacy.DirectoryBasenameOnly,
		cfg.CTA.Enabled, cfg.CTA.Label, cfg.CTA.URL)
}

func tomlStringArray(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, strconv.Quote(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// InitFile writes the annotated default config, refusing to overwrite unless force is true.
func InitFile(path string, force bool) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	var (
		existingMode os.FileMode
		replacing    bool
	)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to replace non-regular config file %s", path)
		}
		if !force {
			return fmt.Errorf("config already exists: %s", path)
		}
		existingMode = info.Mode().Perm()
		replacing = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect config file %s: %w", path, err)
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary config file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if replacing {
		if err := tmp.Chmod(existingMode); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("set config file permissions: %w", err)
		}
	} else {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("set config file permissions: %w", err)
		}
	}
	if _, err := tmp.WriteString(AnnotatedSample()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config file %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write config file %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config file %s: %w", path, err)
	}
	return nil
}

// Load reads the default config path for a caller that may write the loaded
// document back. A missing file returns defaults immediately; an existing
// blank must remain blank through the enabled-loosening horizon before it is
// accepted as defaults.
func Load() (Config, error) {
	return LoadPath(DefaultPath())
}

// LoadReadOnly reads a settled snapshot of the default config path without
// extending an ambiguous blank through the update horizon. The second result
// is the settle verdict described on LoadPathReadOnly: false means the
// returned Config is the newest readable snapshot rather than the user's
// saved configuration.
func LoadReadOnly() (Config, bool, error) {
	return LoadPathReadOnly(DefaultPath())
}

// LoadUnsettled reads the default config path once without settle protection.
// Callers should use Load unless they deliberately need a point-in-time read.
func LoadUnsettled() (Config, error) {
	return LoadPathUnsettled(DefaultPath())
}

// Save writes cfg to path as TOML. The write is atomic within the destination directory.
func Save(cfg Config, path string) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(saveDocument(cfg)); err != nil {
		return err
	}

	// A symlinked config (dotfiles setup) is saved to its target so the link survives (#638).
	link := ""
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		link = path
		resolved, err := filepath.EvalSymlinks(path)
		if errors.Is(err, fs.ErrNotExist) {
			resolved, err = danglingTarget(path)
		} else if err != nil {
			err = fmt.Errorf("resolve symlinked config %s: %w", path, err)
		}
		if err != nil {
			return err
		}
		path = resolved
	}

	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		if link != "" {
			// Never fall back to replacing the link, e.g. one into a read-only /nix/store (#652).
			return fmt.Errorf("config %s links to %s, which is not writable: %w", link, path, err)
		}
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// danglingTarget returns the missing file a dangling config link points at, so
// Save can create it and keep the link (#652). It creates no directories: the
// target's directory must already exist.
func danglingTarget(link string) (string, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("resolve symlinked config %s: %w", link, err)
	}
	if !filepath.IsAbs(target) {
		// The kernel resolves ".." from where the link really lives, so resolve its directory first.
		linkDir, err := filepath.EvalSymlinks(filepath.Dir(link))
		if err != nil {
			return "", fmt.Errorf("resolve symlinked config %s: %w", link, err)
		}
		// Joined raw: filepath.Join would cancel ".." as text, which the kernel does not (#656).
		target = linkDir + string(filepath.Separator) + target
	}
	// EvalSymlinks walks the raw directory component by component, so ".." fails
	// on a missing directory and follows a symlinked one, exactly as the kernel does.
	rawDir, base := filepath.Split(target)
	dir, err := filepath.EvalSymlinks(rawDir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("config %s links to %s, whose directory does not exist", link, target)
	}
	if err != nil {
		return "", fmt.Errorf("config %s links to %s, whose directory cannot be resolved: %w", link, target, err)
	}
	resolved := filepath.Join(dir, base)
	// A chain of links ending in a missing file: follow it so no link in it is replaced.
	if info, err := os.Lstat(resolved); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return danglingTarget(resolved)
	}
	return resolved, nil
}

// LoadPath reads a settled TOML config for a caller that may write the loaded
// document back. An existing blank file is ambiguous after the normal settle
// budget: it may be a deliberate reset or a writer stalled after truncation.
// This load waits through the enabled-loosening horizon so a completed write
// is returned instead of allowing defaults to overwrite it.
func LoadPath(path string) (Config, error) {
	return loadPathWith(path, snapshotConfigFile, time.Now, time.Sleep)
}

func loadPathWith(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
) (Config, error) {
	snap, err := settledConfigSnapshotForLoadWith(path, snapshot, now, sleep)
	if err != nil {
		return invalidFallbackWithPath(path), err
	}
	return loadSnapshot(path, snap)
}

// LoadPathReadOnly reads a settled TOML config without extending an ambiguous
// blank through the update horizon. It is for callers that cannot write the
// loaded document back over path.
//
// The second result is the bounded settle's own verdict, returned rather than
// discarded (#552). true means the bytes behind the returned Config held still
// long enough to be certified: this is the user's saved configuration. false
// means the file was still changing when the standalone bound expired, so the
// Config is only the newest readable snapshot, which may describe a
// configuration the user never saved.
//
// The answer here deliberately differs from manager construction, which fails
// closed on this same flag (#548), and the difference is a property of the
// call site rather than of the flag. Construction decides whether to publish
// presence, so uncertified bytes that say enabled = true are a privacy harm
// and the safe answer is to refuse them. A read-only load publishes nothing;
// its only consumers report state back to the user, so refusing outright would
// replace an unlabeled report with no report at all. The safe answer there is
// to return the snapshot and require the caller to label it. Callers must not
// present an uncertified Config as the saved configuration, and must not use
// one to decide anything the user could have opted out of in the bytes that
// failed to settle.
func LoadPathReadOnly(path string) (Config, bool, error) {
	return loadPathReadOnlyWith(path, snapshotConfigFile, time.Now, time.Sleep)
}

func loadPathReadOnlyWith(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
) (Config, bool, error) {
	snap, settled := boundedSettledConfigSnapshotWith(path, snapshot, now, sleep, fileSnapshot{})
	cfg, err := loadSnapshot(path, snap)
	return cfg, settled, err
}

// LoadPathUnsettled reads a TOML config from path once without settle
// protection. Callers should use LoadPath unless they deliberately need a
// point-in-time read.
func LoadPathUnsettled(path string) (Config, error) {
	return loadSnapshot(path, snapshotConfigFile(path))
}

// fileSnapshot is a point-in-time read of a config file, used by protected and
// explicitly unsettled loads so both paths decode identically.
type fileSnapshot struct {
	info   os.FileInfo // the file data came from or err is about; nil if there is none
	place  string      // where path led to just before info was taken, links resolved
	exists bool
	data   []byte
	err    error
}

// snapshotConfigFile reads path once, applying the same existence and size
// rules as LoadPath. It never runs TOML decoding.
//
// It Stats path before opening it and refuses every destination whose
// target is not a regular file. Stat follows symlinks, so a symlinked
// config (a common dotfiles-repo setup) still reads normally, while a FIFO
// is refused whether it sits directly at path or is reached through a
// symlink. This is deliberately unlike InitFile's write-side Lstat: on the
// write side, following a symlink would let an attacker-chosen target
// receive the write, which is a new capability; on the read side, reading
// through a symlink is equivalent to reading whatever the user could
// already open by that path directly, so refusing it would only break
// legitimate setups without closing anything. Without this check at all, a
// named pipe with no writer at the config path blocked os.Open forever:
// every settled-read path funnels through this one primitive, and
// Manager.Reload holds reloadMu on the fsnotify goroutine, so a FIFO at the
// config path stopped the watcher along with every other config read
// (#576). The post-open fstat below re-checks the same property on the
// file descriptor actually opened, closing the Stat-then-Open TOCTOU
// window.
func snapshotConfigFile(path string) fileSnapshot {
	info, err := statConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{exists: false}
	}
	if err != nil {
		return fileSnapshot{exists: true, err: err}
	}
	place, _ := filepath.EvalSymlinks(path) // now, because the file may be gone after the read (#969)
	if !info.Mode().IsRegular() {
		return fileSnapshot{info: info, place: place, exists: true, err: fmt.Errorf("refuse to read non-regular config file %s", path)}
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{exists: false}
	}
	if err != nil {
		return fileSnapshot{info: info, place: place, exists: true, err: err}
	}
	defer file.Close()
	info, err = file.Stat() // before the read, so a change during it still differs from info
	if err != nil {
		return fileSnapshot{exists: true, err: err}
	}
	if !info.Mode().IsRegular() {
		return fileSnapshot{info: info, place: place, exists: true, err: fmt.Errorf("refuse to read non-regular config file %s", path)}
	}
	if info.Size() > maxConfigFileSize {
		return fileSnapshot{info: info, place: place, exists: true, err: fmt.Errorf("config file exceeds maximum size of %d bytes", maxConfigFileSize)}
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigFileSize+1))
	if err != nil {
		return fileSnapshot{info: info, place: place, exists: true, err: err}
	}
	if len(data) > maxConfigFileSize {
		return fileSnapshot{info: info, place: place, exists: true, err: fmt.Errorf("config file exceeds maximum size of %d bytes", maxConfigFileSize)}
	}
	return fileSnapshot{info: info, place: place, exists: true, data: data}
}

// snapshotsEqual reports whether two snapshots observed the same content or error,
// whichever file it came from.
func snapshotsEqual(a, b fileSnapshot) bool {
	if a.exists != b.exists {
		return false
	}
	if (a.err == nil) != (b.err == nil) {
		return false
	}
	if a.err != nil {
		return a.err.Error() == b.err.Error()
	}
	return bytes.Equal(a.data, b.data)
}

const (
	// reloadSettleInterval is the gap between consecutive reads while waiting
	// for a config file to stop changing. It is small enough that a genuinely
	// finished write (the common case) only adds one interval of latency.
	reloadSettleInterval = 15 * time.Millisecond
	// reloadSettleAttempts bounds how long a reload will wait for a file to
	// stabilize before giving up on this reload attempt (~reloadSettleInterval
	// * reloadSettleAttempts, currently ~300ms). A subsequent fsnotify event
	// once the write finishes triggers another attempt.
	reloadSettleAttempts = 20
	// standaloneLoadSettleTimeout bounds loads that cannot retain last-good
	// state. It permits another chance beyond the ordinary ~300ms settle
	// budget without making read-only commands wait for the 3s loosening
	// horizon when another process keeps rewriting the file. It applies only
	// once the file has been seen to change: a slow or paused termp is not
	// evidence of a write (#815).
	standaloneLoadSettleTimeout = 500 * time.Millisecond
)

// provisionalConfigSnapshot reports whether candidate could be an incomplete
// non-atomic rewrite: a previously accepted file that is now missing, an
// existing empty file, a strict prefix of the last successfully accepted file
// content, or bytes that are not even syntactically valid TOML.
//
// The prefix rule alone only recognises a writer that re-emits the accepted
// bytes verbatim before appending. A writer that also changes an earlier line
// (the common case — an editor saving an edited document) diverges from the
// accepted content on its very first chunk, so every later mid-write read is
// a non-prefix, and used to be accepted as settled the moment two polls
// happened to straddle one inter-chunk pause. That is #462: Reload() handed a
// file truncated mid-string-value to the decoder and surfaced
//
//	toml: line 2 (last key "idle_clear_timeout"): unexpected EOF; expected '"'
//
// to the caller, which the settled-read model forbids. Undecodable bytes are
// therefore provisional too: they must stay byte-identical across the full
// settle budget before anyone sees the parse error. That keeps a genuinely
// broken config an error (after ~300ms, not forever) while a torn write is
// waited out and retried.
func provisionalConfigSnapshot(candidate, accepted fileSnapshot) bool {
	if !candidate.exists {
		return accepted.exists && accepted.err == nil
	}
	if candidate.err != nil {
		return false
	}
	if len(candidate.data) == 0 {
		return true
	}
	if accepted.exists &&
		accepted.err == nil &&
		len(candidate.data) < len(accepted.data) &&
		bytes.HasPrefix(accepted.data, candidate.data) {
		return true
	}
	return !parsesAsTOML(candidate.data)
}

// parsesAsTOML reports whether data is syntactically valid TOML. It decodes
// into a generic map so only *syntax* decides the answer: unknown keys,
// wrong-typed values, and failed semantic validation are real config errors
// that must still surface, not evidence of a write in flight.
//
// It rejects excessively deep nesting and overlong key paths before ever
// calling toml.Decode: BurntSushi/toml v1.6.0 decodes deeply-nested inline
// tables/arrays in O(n^2), so a syntactically valid but pathologically
// nested document can hang the decoder well within the 1 MiB file-size cap
// (#497). checkTOMLCost is an O(n) byte scan and runs first so this
// probe can never itself hang.
func parsesAsTOML(data []byte) bool {
	if checkTOMLCost(data) != nil {
		return false
	}
	var probe map[string]any
	_, err := toml.Decode(string(data), &probe)
	return err == nil
}

// errConfigNestingTooDeep is returned when a config's bracket or dotted-key
// nesting exceeds maxTOMLNestingDepth, before any decode is attempted.
var errConfigNestingTooDeep = errors.New("config nesting too deep")

// errConfigKeysTooLong is returned when a config's key paths add up to more
// than maxTOMLKeyBytes, before any decode is attempted.
var errConfigKeysTooLong = errors.New("config key names too long: a long table or key name counts again for every key under it")

// checkTOMLCost returns errConfigNestingTooDeep when data's maximum
// inline-table/array bracket nesting depth (`{`/`[`), or the number of dots
// along any one path of nested keys (`a.b.c`), exceeds maxTOMLNestingDepth, and
// errConfigKeysTooLong when its key paths exceed maxTOMLKeyBytes. It is an O(n)
// byte scan, run before any TOML decode, so a pathologically nested but
// syntactically valid document (#497) is rejected in linear time instead of
// reaching BurntSushi/toml's O(n^2) decode path.
//
// Brackets and dots inside TOML strings and comments do not count: the scan tracks
// basic ("...", including escapes), literal ('...'), multiline-basic
// ("""...""") and multiline-literal (delimited by three apostrophes) string
// states, and a '#'
// comment running to end of line, all while outside any string.
func checkTOMLCost(data []byte) error {
	const (
		stateDefault = iota
		stateComment
		stateBasicString
		stateLiteralString
		stateMultilineBasic
		stateMultilineLiteral
	)

	state := stateDefault
	depth := 0
	dots := 0
	// dotsAt[d] is the dot count where the bracket at depth d opened. A comma or
	// newline returns to it, so sibling keys and float values do not add up.
	var dotsAt [maxTOMLNestingDepth + 1]int
	// table is the cost of the open table header, path that of the keys under it
	// (pathAt mirrors dotsAt), and total what the decoder has had to build so far.
	table, path, total := 0, 0, 0
	var pathAt [maxTOMLNestingDepth + 1]int
	keyStart, header := 0, false
	// endKey adds the key that ends at end. The decoder walks the whole path
	// once per dotted segment.
	endKey := func(end int) {
		segments := dots - dotsAt[depth] + 1
		path += end - keyStart + segments*tomlKeySegmentBytes
		total += segments * (table + path)
	}
	n := len(data)
	for i := 0; i < n; i++ {
		c := data[i]
		switch state {
		case stateDefault:
			switch c {
			case '#':
				state = stateComment
			case '"':
				if i+2 < n && data[i+1] == '"' && data[i+2] == '"' {
					state = stateMultilineBasic
					i += 2
				} else {
					state = stateBasicString
				}
			case '\'':
				if i+2 < n && data[i+1] == '\'' && data[i+2] == '\'' {
					state = stateMultilineLiteral
					i += 2
				} else {
					state = stateLiteralString
				}
			case '{', '[':
				if depth == 0 {
					// No key yet on this line, so this opens a table header.
					header = path == 0
				}
				depth++
				if depth > maxTOMLNestingDepth {
					return errConfigNestingTooDeep
				}
				dotsAt[depth], pathAt[depth] = dots, path
				keyStart = i + 1
				total += table + path
			case '=':
				endKey(i)
			case '}', ']':
				if header {
					header = false
					table, path = 0, 0
					endKey(i)
					table = path
				}
				if depth > 0 {
					dots, path = dotsAt[depth], pathAt[depth]
					depth--
				}
			case '.':
				dots++
				if dots > maxTOMLNestingDepth {
					return errConfigNestingTooDeep
				}
			case ',', '\n':
				dots, path = dotsAt[depth], pathAt[depth]
				keyStart = i + 1
			}
		case stateComment:
			if c == '\n' {
				state = stateDefault
				dots, path = dotsAt[depth], pathAt[depth]
				keyStart = i + 1
			}
		case stateBasicString:
			switch c {
			case '\\':
				i++
			case '"':
				state = stateDefault
			}
		case stateLiteralString:
			if c == '\'' {
				state = stateDefault
			}
		case stateMultilineBasic:
			switch {
			case c == '\\':
				i++
			case c == '"':
				// TOML 1.0 allows up to two extra quotes as literal content
				// immediately before the closing delimiter (so `x""""` inside
				// a multi-line basic string is the content `x"` followed by
				// the closing `"""`). A run of fewer than three quotes can
				// never be a closing delimiter and must stay literal content;
				// a run of three or more closes on its LAST three quotes,
				// with any leading quotes in the run counted as content.
				// Advancing i by only 2 on the naive three-quote check landed
				// back in stateDefault on a leftover quote, which then opened
				// a phantom stateBasicString that swallowed the rest of the
				// document and let every subsequent bracket bypass the depth
				// count entirely (#574).
				j := i
				for j < n && data[j] == '"' {
					j++
				}
				if j-i >= 3 {
					state = stateDefault
				}
				i = j - 1
			}
		case stateMultilineLiteral:
			if c == '\'' {
				// Same quote-run handling as stateMultilineBasic, for the
				// literal-string delimiter instead of the basic-string one.
				j := i
				for j < n && data[j] == '\'' {
					j++
				}
				if j-i >= 3 {
					state = stateDefault
				}
				i = j - 1
			}
		}
		if total > maxTOMLKeyBytes {
			return errConfigKeysTooLong
		}
	}
	return nil
}

// settledConfigSnapshot waits for two consecutive reads of path to agree
// before returning. A provisional snapshot must instead remain byte-identical
// across the full settle budget before it can be returned. This defends
// against non-atomic saves that pause after truncation or after writing a
// valid prefix. It reports ok=false when a provisional snapshot changes, or
// when no candidate satisfies its stability requirement within the budget;
// the caller should treat that as "no new information yet" rather than as
// either a success or a failure.
func settledConfigSnapshot(path string, accepted fileSnapshot, snapshot func(string) fileSnapshot) (fileSnapshot, bool) {
	return settledConfigSnapshotUntilWith(
		path, accepted, time.Time{}, false, snapshot, time.Now, time.Sleep,
	)
}

// settledConfigSnapshotUntilWith applies the normal settle rules but also stops
// at a non-zero deadline once the file has been seen to change, here or earlier
// in the load (changed). On an unsettled result it returns the newest snapshot
// observed so read-only callers can make bounded forward progress.
func settledConfigSnapshotUntilWith(
	path string,
	accepted fileSnapshot,
	deadline time.Time,
	changed bool,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
) (fileSnapshot, bool) {
	candidate := snapshot(path)
	// A caller with no previously accepted file cannot distinguish a genuine
	// first run from an unlink/recreate window. Missing-first-run defaults are
	// intentionally immediate, so do not pay even one poll interval here.
	if !candidate.exists && !accepted.exists {
		return candidate, true
	}
	stableReads := 0
	// Memoised so the TOML syntax probe runs once per distinct candidate
	// rather than once per poll.
	provisional := provisionalConfigSnapshot(candidate, accepted)
	for i := 0; i < reloadSettleAttempts; i++ {
		delay := reloadSettleInterval
		if changed && !deadline.IsZero() {
			remaining := deadline.Sub(now())
			if remaining <= 0 {
				return candidate, false
			}
			delay = min(delay, remaining)
		}
		sleep(delay)
		next := snapshot(path)
		if snapshotsEqual(candidate, next) {
			stableReads++
			if !provisional || stableReads == reloadSettleAttempts {
				return candidate, true
			}
			continue
		}
		if provisional {
			return next, false
		}
		candidate, changed = next, true
		provisional = provisionalConfigSnapshot(candidate, accepted)
		stableReads = 0
	}
	return candidate, false
}

// boundedSettledConfigSnapshotWith settles a snapshot within the standalone
// bound. knownAccepted lets a caller that has already observed this file
// exist during the current load thread that fact through to the settle
// primitive: without it, a missing file always looks like a genuine first
// run (the "no accepted state" fast path), which is exactly how #448 let a
// file deleted mid-horizon be mistaken for one that never existed. Pass a
// zero fileSnapshot{} when there is no such prior knowledge (first read of a
// call, or manager construction), preserving the fast first-run path.
func boundedSettledConfigSnapshotWith(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
	knownAccepted fileSnapshot,
) (fileSnapshot, bool) {
	deadline := now().Add(standaloneLoadSettleTimeout)
	changed := knownAccepted.exists // the caller passes this only after seeing the file change
	for {
		snap, ok := settledConfigSnapshotUntilWith(
			path, knownAccepted, deadline, changed, snapshot, now, sleep,
		)
		if ok {
			return snap, true
		}
		if !now().Before(deadline) {
			return snap, false
		}
		changed = true // an unchanged file always settles
	}
}

// settledConfigSnapshotForLoad extends the normal settled read only for an
// existing blank snapshot. Whole-document editors must not seed a later Save
// with defaults from a truncate-then-write window. A continuously changing
// file fails with ErrConfigBeingWritten rather than seeding a later Save from
// the latest untrusted snapshot.
func settledConfigSnapshotForLoadWith(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
) (fileSnapshot, error) {
	started := now()
	snap, ok := boundedSettledConfigSnapshotWith(path, snapshot, now, sleep, fileSnapshot{})
	if !ok {
		return fileSnapshot{}, ErrConfigBeingWritten
	}
	if !ambiguousBlankConfigSnapshot(snap) {
		return snap, nil
	}

	// A pause during the settle must not use up the horizon, so the settle
	// counts for at most its own limit.
	if latest := now().Add(-standaloneLoadSettleTimeout); started.Before(latest) {
		started = latest
	}

	// The file was observed to exist (blank) at least once during this load.
	// Remember that so a later disappearance cannot take the missing-file
	// fast path meant for a genuine first run (#448 route A).
	existedDuringLoad := fileSnapshot{exists: true}

	for {
		remaining := enabledLooseningHorizon - now().Sub(started)
		if remaining <= 0 {
			return snap, nil
		}
		delay := min(reloadSettleInterval, remaining)
		sleep(delay)

		next := snapshot(path)
		if ambiguousBlankConfigSnapshot(next) {
			snap = next
			continue
		}
		settled, ok := boundedSettledConfigSnapshotWith(path, snapshot, now, sleep, existedDuringLoad)
		if !ok {
			return fileSnapshot{}, ErrConfigBeingWritten
		}
		// Leaving the horizon loop must not hand back a result that is
		// itself still ambiguous: a settle that lands back on blank (#448
		// route B, a brief content flicker inside a stalled truncation), or
		// one that lands on "missing" for a file we know existed moments ago
		// (#448 route A) is not new information. Keep the horizon running
		// instead of returning defaults before it elapses.
		if ambiguousBlankConfigSnapshot(settled) || !settled.exists {
			snap = settled
			continue
		}
		return settled, nil
	}
}

func ambiguousBlankConfigSnapshot(snap fileSnapshot) bool {
	return snap.exists && snap.err == nil && len(bytes.TrimSpace(snap.data)) == 0
}

// loadSnapshot decodes an already-read snapshot into a Config, applying the
// same defaulting, validation, and fail-closed rules as LoadPath.
func loadSnapshot(path string, snap fileSnapshot) (Config, error) {
	cfg, _, err := loadSnapshotWithMetadata(path, snap)
	return cfg, err
}

// loadSnapshotWithMetadata also reports whether enabled was explicitly
// defined. The manager needs that distinction to tell an intentional
// enabled=true from the default produced by an absent key.
func loadSnapshotWithMetadata(path string, snap fileSnapshot) (Config, bool, error) {
	cfg := Default()
	cfg.Path = path

	if snap.err != nil {
		return invalidFallbackWithPath(path), false, snap.err
	}
	if !snap.exists {
		return cloneConfig(cfg), false, nil
	}
	data := snap.data

	raw := fileConfig{
		Enabled:              cfg.Enabled,
		StartAtLogin:         cfg.StartAtLogin,
		UpdateCheck:          cfg.UpdateCheck,
		AutoUpdate:           cfg.AutoUpdate,
		ScanInterval:         cfg.ScanInterval,
		IdleClearTimeout:     cfg.IdleClearTimeout,
		Pin:                  cfg.Pin,
		HeadlinerIdleTimeout: cfg.HeadlinerIdleTimeout,
		ActivitySwitching:    cfg.ActivitySwitching,
		DetailsFormat:        cfg.DetailsFormat,
		FallbackMessages:     append([]string(nil), cfg.FallbackMessages...),
		FeedbackURL:          cfg.FeedbackURL,
		UI:                   cfg.UI,
		Display:              cfg.Display,
		Privacy:              cfg.Privacy,
		CTA:                  cfg.CTA,
		Tools:                cfg.Tools,
	}
	if err := checkTOMLCost(data); err != nil {
		return invalidFallbackWithPath(path), false, err
	}
	meta, err := toml.Decode(string(data), &raw)
	if err != nil {
		return invalidFallbackWithPath(path), false, err
	}
	cfg.Enabled = raw.Enabled
	cfg.StartAtLogin = raw.StartAtLogin
	cfg.UpdateCheck = raw.UpdateCheck
	cfg.AutoUpdate = raw.AutoUpdate
	cfg.ScanInterval = raw.ScanInterval
	cfg.IdleClearTimeout = raw.IdleClearTimeout
	cfg.Pin = raw.Pin
	cfg.HeadlinerIdleTimeout = raw.HeadlinerIdleTimeout
	cfg.ActivitySwitching = raw.ActivitySwitching
	cfg.DetailsFormat = raw.DetailsFormat
	cfg.FallbackMessages = append([]string(nil), raw.FallbackMessages...)
	cfg.FeedbackURL = raw.FeedbackURL
	cfg.UI = raw.UI
	cfg.Display = raw.Display
	cfg.Privacy = raw.Privacy
	cfg.CTA = raw.CTA
	cfg.Tools = raw.Tools
	cfg.CustomTools = convertCustomTools(raw.CustomTools)
	cfg.Path = path
	cfg.Warnings = unknownKeyWarnings(meta.Undecoded())
	markDefinedFields(&cfg, meta)
	privacyAllowlistDefined := meta.IsDefined("privacy", "directory_allowlist")
	if err := validate(&cfg, privacyAllowlistDefined); err != nil {
		return invalidFallbackWithPath(path), false, err
	}
	return cloneConfig(cfg), meta.IsDefined("enabled"), nil
}

func convertCustomTools(raw []customTool) []registry.CustomTool {
	if len(raw) == 0 {
		return nil
	}
	out := make([]registry.CustomTool, 0, len(raw))
	for _, tool := range raw {
		out = append(out, registry.CustomTool{
			ID:          tool.ID,
			DisplayName: tool.DisplayName,
			Match: registry.CustomMatch{
				Name:  tool.Match.Name,
				Regex: tool.Match.Regex,
			},
			Exclude:    tool.Exclude,
			ImageKey:   tool.ImageKey,
			ImageURL:   tool.ImageURL,
			IconSlug:   tool.IconSlug,
			IconSource: tool.IconSource,
			Priority:   tool.Priority,
			Buttons:    append([]registry.Button(nil), tool.Buttons...),
		})
	}
	return out
}

func DefaultWithPath(path string) Config {
	cfg := Default()
	cfg.Path = path
	return cfg
}

func invalidFallbackWithPath(path string) Config {
	cfg := DefaultWithPath(path)
	cfg.Enabled = false
	return cfg
}

// ScanIntervalDuration parses ScanInterval, falling back to 3s for invalid values.
func (c Config) ScanIntervalDuration() time.Duration {
	d, err := time.ParseDuration(c.ScanInterval)
	if err != nil || d <= 0 {
		return 3 * time.Second
	}
	return d
}

// IdleClearTimeoutDuration parses IdleClearTimeout; invalid or non-positive values disable idle clear.
func (c Config) IdleClearTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(c.IdleClearTimeout)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// HeadlinerIdleTimeoutDuration parses HeadlinerIdleTimeout, falling back to 60s for invalid values.
func (c Config) HeadlinerIdleTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(c.HeadlinerIdleTimeout)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

// Resolve computes the effective settings for a detected tool.
func (c Config) Resolve(tool registry.Tool) ResolvedTool {
	resolved := ResolvedTool{
		Enabled:               c.Enabled,
		ToolName:              c.Display.ToolName,
		ElapsedTimer:          c.Display.ElapsedTimer,
		SmallImage:            c.Display.SmallImage,
		Collection:            c.Display.Collection,
		ButtonsEnabled:        c.Display.Buttons,
		ShowDirectory:         c.Privacy.ShowDirectory,
		DirectoryAllowlist:    append([]string(nil), c.Privacy.DirectoryAllowlist...),
		DirectoryBasenameOnly: c.Privacy.DirectoryBasenameOnly,
		Buttons:               append([]registry.Button(nil), tool.Buttons...),
	}
	if !c.Enabled {
		resolved.Enabled = false
		return resolved
	}

	override, ok := c.Tools[tool.ID]
	if !ok {
		return resolved
	}
	if override.Enabled != nil {
		resolved.Enabled = *override.Enabled
		if !resolved.Enabled {
			return resolved
		}
	}
	if override.ToolName != nil {
		resolved.ToolName = *override.ToolName
	}
	if override.ElapsedTimer != nil {
		resolved.ElapsedTimer = *override.ElapsedTimer
	}
	if override.SmallImage != nil {
		resolved.SmallImage = *override.SmallImage
	}
	if override.ShowDirectory != nil {
		resolved.ShowDirectory = *override.ShowDirectory
	}
	if override.allowlistSet {
		resolved.DirectoryAllowlist = append([]string(nil), override.DirectoryAllowlist...)
	}
	if override.DirectoryBasenameOnly != nil {
		resolved.DirectoryBasenameOnly = *override.DirectoryBasenameOnly
	}
	if override.buttonsSet {
		resolved.Buttons = append([]registry.Button(nil), override.Buttons...)
	}
	return resolved
}

// DirectoryAllowed reports whether path may be displayed under the effective privacy rules.
// It does not format path for display.
func (r ResolvedTool) DirectoryAllowed(path string) bool {
	return r.directoryAllowedOn(runtime.GOOS, path)
}

// directoryAllowedOn is DirectoryAllowed with the build platform injected so
// every platform's allowlist decision can be exercised on one host.
//
// Exactly three things follow goos rather than the host: whether `~\` means
// home (expandHomeOn), whether paths are case-folded and symlink-resolved
// before comparison (canonicalPrivacyPathOn), and whether the prefix comparison
// itself is case-sensitive (pathHasPrefixOn). The last two read the same
// pathCaseFoldsOn predicate, so they cannot disagree about a platform.
//
// Everything else still follows the HOST's path/filepath: the separator,
// volume-name parsing, and what counts as an absolute path. Tests must
// therefore build host-shaped paths (t.TempDir() does) regardless of goos --
// a Windows-shaped literal like `C:\x` is not a rooted path to a darwin
// host's filepath and will not behave as one. Injecting goos does not turn
// this host into that platform; it selects those rules only.
//
// #630 is why this is spelled out: goos was injected into the
// canonicalization but not into the comparison, so on a Windows runner
// filepath.Rel folded case for goos "linux" anyway and the seam reported
// matches that Linux would never make.
func (r ResolvedTool) directoryAllowedOn(goos, path string) bool {
	if !r.Enabled || !r.ShowDirectory || path == "" {
		return false
	}
	if len(r.DirectoryAllowlist) == 0 {
		return true
	}
	cleanPath := canonicalPrivacyPathOn(goos, path)
	for _, allowed := range r.DirectoryAllowlist {
		if pathHasPrefixOn(goos, cleanPath, canonicalPrivacyPathOn(goos, expandHomeOn(goos, allowed))) {
			return true
		}
	}
	return false
}

// privacyPosture is a summary of everything that affects what a
// resolved tool may disclose, computed from the SAME Config.Resolve path
// presence mapping uses. It deliberately does not enumerate Config fields by
// name beyond this one place: TestPrivacyPostureCoversAllPrivacyFields,
// TestPrivacyPostureCoversToolOverridePrivacyFields, and
// TestPrivacyPostureCoversDisplayPrivacyFields (config_test.go and
// posture_display_test.go) use reflection to fail the build the day a new
// field is added to Privacy, ToolOverride, or Display without a conscious
// decision about whether postureFor below needs to grow with it. That is the
// actual defect this bug family (#410 -> #425 -> #434 -> #435 -> #438 ->
// #440 -> #447 -> #518 -> #573 -> #591) keeps regenerating: a rule bound to an
// enumeration of one. #573 was display.collection and display.small_image:
// both publish another running tool's name and icon
// (internal/presence/activity.go), so both are privacy-relevant even though
// they live on Display, not Privacy. #591 was display.tool_name: #583 expanded
// it from a rendering preference into the gate for tool identity everywhere
// in the published activity, but the posture classification stayed stale.
// #607 explicitly considered display.elapsed_timer and display.buttons; they
// deliberately remain display-only because they disclose session timing and
// static button links, respectively, not tool identity, which the owner does
// not consider privacy-affecting for termp's purposes.
type privacyPosture struct {
	enabled               bool
	toolName              bool // discloses tool identity throughout the activity
	showDirectory         bool
	directoryBasenameOnly bool // true is MORE private: basename only
	directoryAllowlist    []string
	smallImage            bool // discloses another tool's name/icon
	collection            bool // discloses other tools' names in details/state
}

func postureFor(r ResolvedTool) privacyPosture {
	return privacyPosture{
		enabled:               r.Enabled,
		toolName:              r.ToolName,
		showDirectory:         r.ShowDirectory,
		directoryBasenameOnly: r.DirectoryBasenameOnly,
		directoryAllowlist:    r.DirectoryAllowlist,
		smallImage:            r.SmallImage,
		collection:            r.Collection,
	}
}

// allowlistCoverageLoosened reports whether next authorizes any path that
// prev denied. Each entry authorizes its whole subtree, so every next entry
// must fall under at least one previous entry. An empty allowlist authorizes
// every path.
func allowlistCoverageLoosened(prev, next []string) bool {
	if slices.Equal(prev, next) {
		return false
	}
	if len(prev) == 0 {
		return false
	}
	if len(next) == 0 {
		return true
	}
	prevPaths := make([]string, len(prev))
	for i, entry := range prev {
		prevPaths[i] = canonicalPrivacyPath(expandHome(entry))
	}
	nextPaths := make([]string, len(next))
	for i, entry := range next {
		nextPaths[i] = canonicalPrivacyPath(expandHome(entry))
	}
	for _, nextPath := range nextPaths {
		covered := false
		for _, prevPath := range prevPaths {
			if pathHasPrefixOn(runtime.GOOS, nextPath, prevPath) {
				covered = true
				break
			}
		}
		if !covered {
			return true
		}
	}
	return false
}

// postureLoosened reports whether next could disclose something prev did
// not, for one resolved tool.
func postureLoosened(prev, next privacyPosture) bool {
	if !prev.enabled && next.enabled {
		return true
	}
	if !prev.toolName && next.toolName {
		return true
	}
	if !prev.showDirectory && next.showDirectory {
		return true
	}
	if prev.directoryBasenameOnly && !next.directoryBasenameOnly {
		return true
	}
	if allowlistCoverageLoosened(prev.directoryAllowlist, next.directoryAllowlist) {
		return true
	}
	if !prev.smallImage && next.smallImage {
		return true
	}
	if !prev.collection && next.collection {
		return true
	}
	return false
}

// unionToolIDs returns every tool ID overridden in either config plus "" for
// the tool-agnostic (global) posture.
func unionToolIDs(a, b Config) []string {
	seen := map[string]struct{}{"": {}}
	for id := range a.Tools {
		seen[id] = struct{}{}
	}
	for id := range b.Tools {
		seen[id] = struct{}{}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}

// permissivenessLoosened reports whether next could disclose more than prev
// for any tool (including the tool-agnostic global posture), by resolving
// both configs through Config.Resolve exactly as presence mapping would. A
// new privacy field is covered automatically the moment it participates in
// Resolve/ResolvedTool and postureFor, without a hand-written per-field
// comparison at every call site.
//
// The top-level enabled flag already has its own explicit-vs-defaulted
// tracking (enabledDefined, checked by the caller): an explicit
// `enabled = true` must apply immediately even while other tools resolve as
// newly-enabled purely as a downstream consequence of that same explicit
// flip (every tool is forced disabled while the global flag is off). When
// the global flag itself changes, skipEnabledDimension excludes the enabled
// posture dimension from this generic comparison so that already-vetted,
// explicit transition cannot be redundantly re-gated here; every other
// privacy dimension is still compared normally.
func permissivenessLoosened(prev, next Config, skipEnabledDimension bool) bool {
	// Config.Resolve returns early when the global flag is off, BEFORE
	// applying any per-tool override. If prev were resolved at its real,
	// disabled value, a per-tool tightening (e.g. an explicit
	// `[tools.vim] enabled = false`) would never be visible in prev's
	// posture at all, and neutralizing the enabled dimension on top would
	// then blind the guard completely for the disabled->enabled transition
	// -- exactly the gap an independent reviewer found in round 3. Resolve
	// prev with Enabled forced true so its per-tool overrides are actually
	// applied and can be compared; this only affects the posture snapshot
	// used for comparison here, not the real prev.Enabled used elsewhere.
	prevForPosture := prev
	if skipEnabledDimension {
		prevForPosture.Enabled = true
	}
	for _, id := range unionToolIDs(prev, next) {
		tool := registry.Tool{ID: id}
		p := postureFor(prevForPosture.Resolve(tool))
		n := postureFor(next.Resolve(tool))
		if skipEnabledDimension && id == "" {
			// The tool-agnostic global enabled dimension is already vetted
			// by the caller's own enabledDefined check when the global flag
			// itself changes; neutralize only this one dimension, for only
			// the global posture, so it cannot be redundantly re-gated here.
			// A per-tool id's enabled dimension is NOT neutralized: it is
			// the only place a dropped per-tool opt-out would ever show up
			// while the global flag is simultaneously turning on.
			p.enabled = n.enabled
		}
		if postureLoosened(p, n) {
			return true
		}
	}
	return false
}

func validate(cfg *Config, privacyAllowlistDefined bool) error {
	if err := validateDuration("scan_interval", cfg.ScanInterval, durationFieldsAllowZero["scan_interval"]); err != nil {
		return err
	}
	if err := validateDuration("idle_clear_timeout", cfg.IdleClearTimeout, durationFieldsAllowZero["idle_clear_timeout"]); err != nil {
		return err
	}
	if err := validateDuration("headliner_idle_timeout", cfg.HeadlinerIdleTimeout, durationFieldsAllowZero["headliner_idle_timeout"]); err != nil {
		return err
	}
	if utf8.RuneCountInString(cfg.DetailsFormat) > maxActivityTextLength {
		return fmt.Errorf("details_format must be at most %d characters", maxActivityTextLength)
	}
	if err := ValidateFeedbackURL(cfg.FeedbackURL); err != nil {
		return err
	}
	if cfg.CTA.Enabled {
		if err := registry.ValidateButtons([]registry.Button{{Label: cfg.CTA.Label, URL: cfg.CTA.URL}}); err != nil {
			return fmt.Errorf("cta: %w", err)
		}
	}

	fallbackMessages := cfg.FallbackMessages[:0]
	for i, message := range cfg.FallbackMessages {
		if utf8.RuneCountInString(message) > maxActivityTextLength {
			return fmt.Errorf("fallback_messages[%d] must be at most %d characters", i, maxActivityTextLength)
		}
		if strings.TrimSpace(message) != "" {
			fallbackMessages = append(fallbackMessages, message)
		}
	}
	cfg.FallbackMessages = fallbackMessages
	if len(cfg.FallbackMessages) == 0 {
		cfg.FallbackMessages = append([]string(nil), defaultFallbackMessages...)
	}

	if !validAccentColor(cfg.UI.AccentColor) {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf(
			"invalid config value: ui.accent_color %q; using %q",
			cfg.UI.AccentColor,
			DefaultAccentColor,
		))
		cfg.UI.AccentColor = DefaultAccentColor
	}

	// #449: a blank allowlist entry (e.g. `[""]`) used to be silently dropped
	// by expandPaths, leaving a zero-length allowlist that DirectoryAllowed
	// treats as "no restriction configured" -- the exact opposite of what a
	// user writing an allowlist entry intends. No generated config has ever
	// contained a blank entry, so this is always a typo: reject it rather
	// than guessing. An ABSENT key is unaffected and still means "no
	// restriction configured".
	if err := validateAllowlistEntries("privacy", cfg.Privacy.DirectoryAllowlist); err != nil {
		return err
	}
	// A present-but-empty `directory_allowlist = []` at the TOP LEVEL is
	// different: `termp config init`'s own AnnotatedSample emitted exactly
	// this for every existing user before #449, so rejecting it outright
	// would silently disable presence on upgrade for every one of them (the
	// lead caught this in review). Warn instead of erroring: the config
	// still loads and still means "no restriction configured" (identical to
	// an absent key), but the ambiguity is no longer silent. A present-but-
	// empty PER-TOOL override is unaffected by this warning and stays valid
	// with no message: it is the documented way to opt one tool out of a
	// restrictive global allowlist (docs/product/config-schema.md).
	if privacyAllowlistDefined && len(cfg.Privacy.DirectoryAllowlist) == 0 {
		cfg.Warnings = append(cfg.Warnings, "privacy.directory_allowlist is present but empty, which allows every directory; remove the key to make that explicit, or add at least one path to restrict it")
	}
	for id, override := range cfg.Tools {
		// A blank override ID is rejected for the same reason custom tools
		// reject one: it matches no tool. It also matters structurally here,
		// because "" is the sentinel permissivenessLoosened uses for the
		// tool-agnostic global posture, and "" is a legal TOML map key — so
		// a [tools.""] section would collide with that sentinel. Rejecting
		// the key removes the collision by construction rather than relying
		// on the guard to tolerate it. No generated config has ever emitted
		// this section, so there is no upgrade exposure.
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("tools: override id must not be blank")
		}
		if err := registry.ValidateButtons(override.Buttons); err != nil {
			return fmt.Errorf("tools.%s: %w", id, err)
		}
		if err := validateAllowlistEntries(fmt.Sprintf("tools.%s", id), override.DirectoryAllowlist); err != nil {
			return err
		}
		cfg.Tools[id] = override
	}

	var budget registry.RegexBudget
	for i, customTool := range cfg.CustomTools {
		if strings.TrimSpace(customTool.ID) == "" {
			return fmt.Errorf("custom_tools[%d]: id is required", i)
		}
		if strings.TrimSpace(customTool.DisplayName) == "" {
			return fmt.Errorf("custom_tools[%d]: display_name is required", i)
		}
		if strings.TrimSpace(customTool.Match.Name) == "" && strings.TrimSpace(customTool.Match.Regex) == "" {
			return fmt.Errorf("custom_tools[%d]: match is required", i)
		}
		if strings.TrimSpace(customTool.ImageKey) == "" && strings.TrimSpace(customTool.ImageURL) == "" && strings.TrimSpace(customTool.IconSlug) == "" {
			return fmt.Errorf("custom_tools[%d]: image_key, image_url, or icon_slug is required", i)
		}
		if err := budget.ValidateCustomTool(customTool); err != nil {
			return fmt.Errorf("custom_tools[%d]: %w", i, err)
		}
	}
	warnings, err := unknownToolWarnings(*cfg)
	if err != nil {
		return err
	}
	cfg.Warnings = append(cfg.Warnings, warnings...)
	return nil
}

// unknownToolWarnings names every [tools.<id>] section and pin that matches no
// tool. Ids are compared exactly, as Resolve and the detector look them up.
// These stay warnings: a section left over from a removed tool must not turn
// presence off (#786).
func unknownToolWarnings(cfg Config) ([]string, error) {
	if len(cfg.Tools) == 0 && cfg.Pin == "" {
		return nil, nil
	}
	builtins, err := registry.New()
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool)
	for _, tool := range builtins.Tools() {
		known[tool.ID] = true
	}
	for _, tool := range cfg.CustomTools {
		known[tool.ID] = true
	}
	var warnings []string
	if cfg.Pin != "" && !known[cfg.Pin] {
		warnings = append(warnings, fmt.Sprintf("unknown tool id: pin %q matches no built-in or custom tool, so it has no effect", cfg.Pin))
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Tools)) {
		if !known[id] {
			warnings = append(warnings, fmt.Sprintf("unknown tool id: %s matches no built-in or custom tool, so its settings have no effect", toml.Key{"tools", id}))
		}
	}
	return warnings, nil
}

// ValidateFeedbackURL bounds feedback targets and restricts them to absolute HTTP(S) URLs.
func ValidateFeedbackURL(value string) error {
	if utf8.RuneCountInString(value) > registry.MaxButtonURLLength {
		return fmt.Errorf("feedback_url must be at most %d characters", registry.MaxButtonURLLength)
	}
	if err := registry.ValidateHTTPURL(value); err != nil {
		return fmt.Errorf("feedback_url %w", err)
	}
	return nil
}

// durationFieldsAllowZero is the single source of truth for whether each
// duration-typed config field permits a zero value. Both validate (at
// load/save) and ValidateDurationField (used by the settings TUI to reject a
// bad value at the point of entry, #475) consult it, so the two paths cannot
// diverge on the zero-value policy.
var durationFieldsAllowZero = map[string]bool{
	"scan_interval":          false,
	"idle_clear_timeout":     true,
	"headliner_idle_timeout": false,
}

// ValidateDurationField reports whether value is an acceptable value for the
// named duration-typed config field, applying the same rules Load and Save
// enforce. field must be one of "scan_interval", "idle_clear_timeout", or
// "headliner_idle_timeout". It lets callers such as the settings TUI reject a
// bad value (e.g. "5" with no unit) at the point it is typed instead of writing
// it to disk and locking the user out of the only tool that could repair it
// (#475). Duration parsing lives here, not in the caller, so the two can never
// disagree.
func ValidateDurationField(field, value string) error {
	allowZero, ok := durationFieldsAllowZero[field]
	if !ok {
		return fmt.Errorf("unknown duration field %q", field)
	}
	return validateDuration(field, value, allowZero)
}

func validateDuration(name, value string, allowZero bool) error {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("%s: invalid duration %q: %w", name, value, err)
	}
	if duration < 0 || (!allowZero && duration == 0) {
		requirement := "greater than zero"
		if allowZero {
			requirement = "zero or greater"
		}
		return fmt.Errorf("%s: duration must be %s, got %q", name, requirement, value)
	}
	return nil
}

func saveDocument(cfg Config) map[string]any {
	doc := map[string]any{
		"enabled":                cfg.Enabled,
		"start_at_login":         cfg.StartAtLogin,
		"update_check":           cfg.UpdateCheck,
		"auto_update":            cfg.AutoUpdate,
		"scan_interval":          cfg.ScanInterval,
		"idle_clear_timeout":     cfg.IdleClearTimeout,
		"pin":                    cfg.Pin,
		"headliner_idle_timeout": cfg.HeadlinerIdleTimeout,
		"activity_switching":     cfg.ActivitySwitching,
		"details_format":         cfg.DetailsFormat,
		"fallback_messages":      append([]string(nil), cfg.FallbackMessages...),
		"feedback_url":           cfg.FeedbackURL,
		"ui":                     saveUI(cfg.UI),
		"display":                saveDisplay(cfg.Display),
		"privacy":                savePrivacy(cfg.Privacy),
		"cta":                    saveCTA(cfg.CTA),
		"tools":                  saveTools(cfg.Tools),
		"custom_tools":           saveCustomTools(cfg.CustomTools),
	}
	return doc
}

func saveUI(ui UI) map[string]any {
	return map[string]any{
		"accent_color": ui.AccentColor,
	}
}

func saveDisplay(display Display) map[string]any {
	return map[string]any{
		"tool_name":     display.ToolName,
		"elapsed_timer": display.ElapsedTimer,
		"small_image":   display.SmallImage,
		"collection":    display.Collection,
		"buttons":       display.Buttons,
	}
}

func savePrivacy(privacy Privacy) map[string]any {
	return map[string]any{
		"show_directory":          privacy.ShowDirectory,
		"directory_allowlist":     append([]string(nil), privacy.DirectoryAllowlist...),
		"directory_basename_only": privacy.DirectoryBasenameOnly,
	}
}

func saveCTA(cta CTA) map[string]any {
	return map[string]any{
		"enabled": cta.Enabled,
		"label":   cta.Label,
		"url":     cta.URL,
	}
}

func saveTools(tools map[string]ToolOverride) map[string]any {
	out := make(map[string]any, len(tools))
	for id, override := range tools {
		entry := make(map[string]any)
		if override.Enabled != nil {
			entry["enabled"] = *override.Enabled
		}
		if override.ToolName != nil {
			entry["tool_name"] = *override.ToolName
		}
		if override.ElapsedTimer != nil {
			entry["elapsed_timer"] = *override.ElapsedTimer
		}
		if override.SmallImage != nil {
			entry["small_image"] = *override.SmallImage
		}
		if override.ShowDirectory != nil {
			entry["show_directory"] = *override.ShowDirectory
		}
		if override.allowlistSet || len(override.DirectoryAllowlist) > 0 {
			entry["directory_allowlist"] = append(make([]string, 0, len(override.DirectoryAllowlist)), override.DirectoryAllowlist...)
		}
		if override.DirectoryBasenameOnly != nil {
			entry["directory_basename_only"] = *override.DirectoryBasenameOnly
		}
		if override.buttonsSet || len(override.Buttons) > 0 {
			entry["buttons"] = saveButtons(override.Buttons)
		}
		out[id] = entry
	}
	return out
}

func saveCustomTools(tools []registry.CustomTool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		entry := map[string]any{
			"id":           tool.ID,
			"display_name": tool.DisplayName,
			"match": map[string]any{
				"name":  tool.Match.Name,
				"regex": tool.Match.Regex,
			},
			"exclude":     tool.Exclude,
			"image_key":   tool.ImageKey,
			"image_url":   tool.ImageURL,
			"icon_slug":   tool.IconSlug,
			"icon_source": tool.IconSource,
			"priority":    tool.Priority,
			"buttons":     saveButtons(tool.Buttons),
		}
		out = append(out, entry)
	}
	return out
}

func saveButtons(buttons []registry.Button) []map[string]string {
	out := make([]map[string]string, 0, len(buttons))
	for _, button := range buttons {
		out = append(out, map[string]string{
			"label": button.Label,
			"url":   button.URL,
		})
	}
	return out
}

func validAccentColor(value string) bool {
	switch strings.ToLower(value) {
	case "", "purple", "blue", "green", "orange", "pink", "red":
		return true
	default:
		return hexColorPattern.MatchString(value)
	}
}

func unknownKeyWarnings(keys []toml.Key) []string {
	if len(keys) == 0 {
		return nil
	}
	warnings := make([]string, 0, len(keys))
	for _, key := range keys {
		warnings = append(warnings, "unknown config key: "+key.String())
	}
	return warnings
}

func markDefinedFields(cfg *Config, meta toml.MetaData) {
	for id, override := range cfg.Tools {
		if meta.IsDefined("tools", id, "buttons") {
			override.buttonsSet = true
		}
		if meta.IsDefined("tools", id, "directory_allowlist") {
			override.allowlistSet = true
		}
		cfg.Tools[id] = override
	}
}

// validateAllowlistEntries rejects blank or whitespace-only allowlist
// entries. Silently dropping them (the old expandPaths behavior) can turn a
// restrictive, user-authored allowlist into an empty one, which
// DirectoryAllowed treats as allow-everything. See #449.
func validateAllowlistEntries(context string, entries []string) error {
	for i, entry := range entries {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%s.directory_allowlist[%d]: entry must not be blank", context, i)
		}
	}
	return nil
}

func expandHome(path string) string {
	return expandHomeOn(runtime.GOOS, path)
}

// expandHomeOn is expandHome with the build platform injected. Only Windows
// reads `~\` as `~/`: elsewhere a backslash is an ordinary file-name character.
func expandHomeOn(goos, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if goos == "windows" && strings.HasPrefix(path, `~\`) {
		path = "~/" + path[2:]
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

// pathCaseFoldsOn reports whether goos's default filesystems are
// case-insensitive, and is the ONE place that decision is spelled out. Both
// halves of an allowlist comparison -- canonicalPrivacyPathOn, which folds the
// operands, and pathHasPrefixOn, which compares them -- read it, so the seam
// cannot fold in one half and not the other. Splitting this predicate in two
// is exactly what caused #630.
//
// darwin/APFS+HFS+ and windows/NTFS fold by default. Linux and the BSDs
// (ext4, XFS, btrfs, ZFS, UFS) do not, and folding there would let one user's
// allowlist entry authorize another user's directory. The per-volume
// limitation canonicalPrivacyPathOn documents applies here too.
func pathCaseFoldsOn(goos string) bool {
	return goos == "darwin" || goos == "windows"
}

// pathHasPrefixOn reports whether path lies at or under prefix, using goos's
// case rules rather than the host's.
//
// Injected from goos: case sensitivity, and nothing else.
//
// Still the host's: the separator, volume-name parsing, absolute-path rules,
// and every structural behavior of filepath.Rel -- "." and ".." handling, and
// the cross-volume error Rel returns on a Windows host for two different
// drives. Callers must pass host-shaped paths.
//
// The subtlety this exists for: filepath.Rel compares path elements with the
// HOST's case rules (strings.EqualFold in the windows build, == everywhere
// else). Injecting goos into canonicalization alone was therefore not enough
// -- on a Windows runner, a comparison asked to behave like Linux still folded
// case and reported a match Linux would never make -- the windows-latest
// failure that #630 fixes. Two steps close that:
//
//   - Folding platforms: both operands are lowercased up front, so a
//     case-sensitive host reaches the same answer a Windows host does. At the
//     allowlist call site the operands arrive already lowercased by
//     canonicalPrivacyPathOn, so this is a no-op there and behavior on darwin
//     and windows is byte-for-byte what it was before.
//   - Non-folding platforms: after Rel accepts, the prefix it actually
//     consumed is re-derived and required to equal prefix exactly. Rel returns
//     a verbatim tail of path in the descendant case, so rejoining it onto
//     prefix reinstates prefix's own spelling; any case divergence the host
//     folded away then shows up as an inequality. On a case-sensitive host
//     this check can never reject a match Rel accepted, because Rel accepted
//     it byte-for-byte.
//
// Fail-closed is preserved: every branch here can only turn a match into a
// non-match. Nothing in it can create a match that Rel did not already make.
func pathHasPrefixOn(goos, path, prefix string) bool {
	path = filepath.Clean(path)
	prefix = filepath.Clean(prefix)
	if pathCaseFoldsOn(goos) {
		path = strings.ToLower(path)
		prefix = strings.ToLower(prefix)
	}
	if path == prefix {
		return true
	}
	rel, err := filepath.Rel(prefix, path)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	// Rel accepted, but on a Windows host it may have folded case to get
	// there. Demand that the prefix it consumed matched exactly.
	return relMatchedExactly(path, prefix, rel)
}

// relMatchedExactly reports whether rel -- as returned by
// filepath.Rel(prefix, path) for a strict descendant -- was reached without
// folding case, i.e. whether prefix appears in path byte for byte.
//
// filepath.Rel returns a verbatim tail of path in the descendant case, never a
// re-spelling of it, so rejoining rel onto prefix reinstates prefix's own
// spelling. If the host folded case to accept the match, the two spellings
// differ and the rejoin does not reproduce path.
//
// This is split out because it is the only part of pathHasPrefixOn a
// case-sensitive host cannot exercise through filepath.Rel: on darwin or Linux
// Rel never folds, so it never hands this function a folded triple. Calling it
// directly with the triple a Windows host would produce is the one way to test
// #630's fix anywhere but windows-latest. See
// TestRelMatchedExactlyRejectsFoldedTriples.
func relMatchedExactly(path, prefix, rel string) bool {
	return filepath.Join(prefix, rel) == path
}

// canonicalPrivacyPath normalizes one path so the directory allowlist's
// prefix comparisons behave the way the underlying filesystem does. See
// canonicalPrivacyPathOn for the per-platform decision and its limits.
func canonicalPrivacyPath(path string) string {
	return canonicalPrivacyPathOn(runtime.GOOS, path)
}

// canonicalPrivacyPathOn is canonicalPrivacyPath with the build platform
// injected so every platform's decision can be unit-tested on one host (the
// same shape as update.isDirectChildOf and presence.homePathsEqualOn).
//
// On darwin and windows the returned path is symlink-resolved (best effort)
// and lowercased, because the default filesystems there (APFS, HFS+, NTFS)
// are case-insensitive: "~/Projects" and "/Users/alice/projects" name the same
// directory, and an allowlist entry whose spelling differs from the detected
// cwd only by case must still match. Without the fold the entry silently does
// not match and the directory is dropped from the published activity with
// nothing explaining why (#624). darwin was previously treated like Linux
// here, which is the same per-platform case-sensitivity assumption that caused
// the home-directory miss in #620.
//
// Everywhere else (Linux and the BSDs) the path is only cleaned. Folding case
// there would be a privacy defect rather than a fix: "/home/Alice" and
// "/home/alice" genuinely are different directories on ext4, XFS, btrfs, ZFS,
// and UFS, so folding would let one user's allowlist entry authorize another
// user's directory. Symlink resolution is likewise left off on those
// platforms; nothing reported a miss there, and it would add filesystem
// access to a comparison that does none today.
//
// Symlink resolution is applied on darwin for the same reason it was already
// applied on windows: macOS keeps /tmp, /var, and /etc as symlinks into
// /private, so a cwd reported as "/private/var/…" and an allowlist entry
// written as "/var/…" are the same directory spelled two ways. EvalSymlinks
// touches the filesystem and fails for a path that does not exist (a typo, an
// unmounted volume, a directory deleted out from under a still-running
// process); on failure the cleaned literal path is kept, which can only lose a
// match, never create one, so the failure mode stays fail-closed — the
// directory is hidden — which is the safe direction for a privacy gate.
//
// Deliberate limitation, the same one presence.homePathsEqualOn documents:
// case sensitivity is really a per-volume property. A case-sensitive APFS
// volume on macOS is not detected, and detecting it would need an os.SameFile
// identity check per candidate prefix. The cost of the platform default here
// is that on such a volume a differently-cased sibling directory could satisfy
// an allowlist entry; on the default case-insensitive volume it closes a real
// miss.
func canonicalPrivacyPathOn(goos, path string) string {
	path = filepath.Clean(path)
	if !pathCaseFoldsOn(goos) {
		return path
	}
	if resolved, err := ResolveLinks(path); err == nil {
		path = resolved
	}
	return strings.ToLower(path)
}

// ResolveLinks returns the physical spelling of path. The allowlist and the
// "~" shown for home both use it, so they resolve a linked home alike (#734).
func ResolveLinks(path string) (string, error) {
	return filepath.EvalSymlinks(filepath.Clean(path))
}

func cloneConfig(cfg Config) Config {
	cfg.FallbackMessages = append([]string(nil), cfg.FallbackMessages...)
	cfg.Privacy.DirectoryAllowlist = append([]string(nil), cfg.Privacy.DirectoryAllowlist...)
	cfg.Warnings = append([]string(nil), cfg.Warnings...)
	if cfg.Tools != nil {
		tools := make(map[string]ToolOverride, len(cfg.Tools))
		for id, override := range cfg.Tools {
			override.DirectoryAllowlist = append([]string(nil), override.DirectoryAllowlist...)
			override.Buttons = append([]registry.Button(nil), override.Buttons...)
			tools[id] = override
		}
		cfg.Tools = tools
	}
	cfg.CustomTools = append([]registry.CustomTool(nil), cfg.CustomTools...)
	for i := range cfg.CustomTools {
		cfg.CustomTools[i].Buttons = append([]registry.Button(nil), cfg.CustomTools[i].Buttons...)
	}
	return cfg
}
