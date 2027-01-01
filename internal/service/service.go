package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	Label       = "dev.termp.daemon"
	ServiceName = "termp.service"
	TaskName    = `\Terminal Presence\termp`
)

// runContextWaitDelay bounds how long RunContext waits for a canceled or
// exited command's stdout/stderr pipes to close before it forcibly closes
// them and kills the process. Without it, a service-manager command that
// leaves a grandchild process holding the inherited pipe can keep
// CombinedOutput blocked long past the context deadline (issue #558).
// internal/update sets the equivalent WaitDelay on every bounded probe it
// runs; this follows that pattern.
const runContextWaitDelay = 2 * time.Second

// Runner executes service-manager commands. Tests replace it so launchctl and
// systemctl are never invoked.
type Runner interface {
	Run(name string, args ...string) ([]byte, error)
}

type contextRunner interface {
	RunContext(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecCommand starts every service-manager program. Tests replace it, because a real
// launchctl acts on the developer's own job, which has the same label (#1012).
var ExecCommand = exec.CommandContext

type ExecRunner struct{}

func (ExecRunner) Run(name string, args ...string) ([]byte, error) {
	return serviceCommand(context.Background(), name, args...).CombinedOutput()
}

func (ExecRunner) RunContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := serviceCommand(ctx, name, args...)
	cmd.WaitDelay = runContextWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		// A killed or failed command after the context is done is a timeout,
		// not a genuine command failure; let callers tell them apart instead
		// of seeing the child's "signal: killed".
		return out, ctx.Err()
	}
	return out, err
}

type Manager struct {
	GOOS       string
	Runner     Runner
	Executable string
	UID        string // in launchd's gui/<uid>; "" is the current user's
}

type State struct {
	Supported   bool
	Installed   bool
	Loaded      string
	Enabled     string
	Path        string
	Message     string
	ForeignTask bool
	// Unchecked comes with ForeignTask when the service manager could not be asked, or the
	// definition could not be looked at, so that even whether one exists is unknown.
	Unchecked bool
	// Unreadable comes with Unchecked when the user may not look into the definition's folder
	// (macOS and Linux). No command can change a definition there, with --force either (#923).
	// The same holds while a pipe among the unit's drop-ins keeps termp from asking systemd (#1081).
	Unreadable bool
	// Orphaned: launchd has the job loaded although its plist is gone (macOS, #1012) or its path is blocked (#1055, #1084).
	// On Linux: systemd runs the service although the unit's path is blocked (#1118) or the unit is gone (#1127).
	// From Uninstall and Disable: it had, and they unloaded it, or stopped the service.
	Orphaned bool
	// Blocked says what is in the way of the systemd unit, so that there is no definition (Linux, #1118).
	Blocked string
	// FolderLeft: a forced Uninstall turned the service off, but left the folder at Path in place. On Linux also:
	// any Uninstall removed the links that enable the unit, with a link loop (#1127) or no unit at Path (#1133).
	FolderLeft bool
	// LinkLeft: the unit is gone and its service is off, but a link that enables it is still there (Linux, #1133).
	LinkLeft bool
	// Unremovable: termp can see that no Uninstall could remove the definition (#1005) or,
	// on Linux, a link that enables it (#1094), so each refuses (#1056).
	Unremovable bool
}

func NewManager() Manager {
	exe, _ := ResolveExecutable()
	return Manager{GOOS: runtime.GOOS, Runner: ExecRunner{}, Executable: exe}
}

func ResolveExecutable() (string, error) {
	if invocationPath, err := exec.LookPath(os.Args[0]); err == nil {
		absolutePath, err := filepath.Abs(invocationPath)
		if err != nil {
			return "", fmt.Errorf("resolve executable path %q: %w", invocationPath, err)
		}
		return absolutePath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate the running termp executable: %w", err)
	}
	absolutePath, err := filepath.Abs(exe)
	if err != nil {
		return "", fmt.Errorf("resolve executable path %q: %w", exe, err)
	}
	return absolutePath, nil
}

func ValidateInstallExecutable(exe string, force bool) (string, error) {
	invocationPath, err := filepath.Abs(exe)
	if err != nil {
		return "", fmt.Errorf("resolve executable path %q: %w", exe, err)
	}
	if force {
		return invocationPath, nil
	}
	// EvalSymlinks only feeds the unstable-path heuristic below. Treat its two
	// failure modes differently (issue #472):
	//
	//   - The path is genuinely absent. That is worth failing on, because the
	//     scheduled task or launch agent would point at nothing, but the raw
	//     error is useless to a user: on Windows a missing directory component
	//     surfaces as a bare syscall.Errno rendered as "The system cannot find
	//     the path specified." with no path attached at all. Name the path and
	//     the next command instead.
	//   - Resolution failed for any other reason (an unreadable parent
	//     directory, a reparse point that cannot be followed, a flaky network
	//     share). Those say nothing about whether the path is stable, so fall
	//     back to judging the unresolved absolute path rather than aborting an
	//     install that would otherwise have worked. /tmp and source-tree
	//     installs are still caught, because both are visible without
	//     resolution.
	candidate := invocationPath
	resolved, err := filepath.EvalSymlinks(invocationPath)
	switch {
	case err == nil:
		candidate = resolved
	case errors.Is(err, fs.ErrNotExist):
		// EvalSymlinks walks components itself and reports some reparse points
		// Windows follows fine as missing, such as Scoop's PowerShell-made
		// `current` junction (#472). Only refuse when the OS agrees.
		if _, statErr := os.Stat(invocationPath); !errors.Is(statErr, fs.ErrNotExist) {
			break
		}
		return "", fmt.Errorf(
			"cannot install autostart from %q: %s (%w). Run `where termp` on Windows (`which termp` elsewhere) to see the path your shell actually resolves, re-run `termp autostart install` from that path, or pass --force to register this path unchecked",
			invocationPath, missingComponentDetail(invocationPath), err,
		)
	}
	if !isUnstableExecutablePath(candidate) {
		return invocationPath, nil
	}
	// The temp-root half of this guard only started firing on Windows with
	// issue #542, so the suggested destination has to be one a Windows user can
	// actually use rather than a pair of Unix bin directories.
	stableLocation := "~/.local/bin or /usr/local/bin"
	if runtime.GOOS == "windows" {
		stableLocation = `%LOCALAPPDATA%\Programs\termp`
	}
	return "", fmt.Errorf(
		"refusing to install autostart from unstable executable path %q; move the binary to a stable location such as %s, then re-run `termp install` (or use --force to install this path anyway)",
		candidate, stableLocation,
	)
}

// missingComponentDetail names which part of exe is actually absent. That is
// the actionable half of the message and the OS error usually does not carry
// it: on Windows the failure is a bare syscall.Errno where errno 3
// (ERROR_PATH_NOT_FOUND, a missing DIRECTORY component) and errno 2
// (ERROR_FILE_NOT_FOUND, a missing file) both render as one sentence with no
// path in it, and both map to fs.ErrNotExist. The distinction is recovered by
// statting the path's ancestors rather than by reading the errno, so the
// wording is identical on every OS and independent of the system locale
// (issue #472).
func missingComponentDetail(exe string) string {
	missingDir := ""
	for dir := filepath.Dir(exe); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			// Something else (an unreadable ancestor, say) hides whether this
			// component exists. Do not guess which one is missing.
			return "that file, or one of its parent directories, does not exist"
		}
		missingDir = dir
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}
	if missingDir != "" {
		return fmt.Sprintf("the directory %q does not exist", missingDir)
	}
	return "that file does not exist"
}

func isUnstableExecutablePath(exe string) bool {
	for _, root := range unstableExecutableRoots() {
		if pathWithin(exe, root) {
			return true
		}
	}

	for dir := filepath.Dir(exe); ; dir = filepath.Dir(dir) {
		if isTermpSourceTree(dir) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}
}

// unstableExecutableRoots lists the directories a binary should not be
// installed from. The temp root is compared in both spellings on purpose
// (issue #542). os.TempDir() returns the TMPDIR/TMP value verbatim, while the
// path being judged has usually been through filepath.EvalSymlinks, and those
// two can name the same directory differently: a symlinked TMPDIR on Unix, or
// on Windows a TMP holding an 8.3 short path (C:\Users\RUNNER~1\...) where
// EvalSymlinks returns the long form (C:\Users\runneradmin\...). Comparing only
// the raw string made filepath.Rel walk out of the root, so the guard silently
// never fired on such a machine and a temp-directory binary was judged stable.
// Resolving the root can itself fail (the directory may be gone or unreadable);
// that is not worth failing an install over, so the raw string alone is checked
// in that case, which is exactly the behavior that shipped before this fix. The
// remaining roots are Unix-only literals and are matched as written.
func unstableExecutableRoots() []string {
	tempDir := os.TempDir()
	roots := []string{tempDir, "/tmp", "/private/tmp", "/private/var/folders"}
	if resolvedTempDir, err := filepath.EvalSymlinks(tempDir); err == nil && resolvedTempDir != tempDir {
		roots = append(roots, resolvedTempDir)
	}
	return roots
}

func isTermpSourceTree(dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(goMod), "\n") {
		if strings.TrimSpace(line) == "module github.com/polter-dev/discord_terminal_presence" {
			return true
		}
	}
	return false
}

func pathWithin(path, root string) bool {
	path, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (m Manager) Install(exe string, force bool) (State, error) {
	return m.install(exe, true, force)
}

// InstallDefinition reconciles the autostart definition without launching a
// second copy of an already-running daemon.
func (m Manager) InstallDefinition(exe string, force bool) (State, error) {
	return m.install(exe, false, force)
}

func (m Manager) install(exe string, launch, force bool) (State, error) {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: exe, uid: m.UID}.install(exe, launch, force)
	case "linux":
		return linuxService{runner: m.runner(), executable: exe}.install(exe, launch, force)
	case "windows":
		return windowsService{runner: m.runner(), executable: exe}.install(exe, launch, force)
	default:
		return State{Supported: false, Message: fmt.Sprintf("auto-start not supported on %s yet", m.GOOS)}, ErrUnsupported
	}
}

func (m Manager) Uninstall(force bool) (State, error) {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: m.Executable, uid: m.UID}.Uninstall(force)
	case "linux":
		return linuxService{runner: m.runner(), executable: m.Executable}.Uninstall(force)
	case "windows":
		return windowsService{runner: m.runner(), executable: m.Executable}.Uninstall(force)
	default:
		return State{Supported: false, Message: fmt.Sprintf("auto-start not supported on %s yet", m.GOOS)}, ErrUnsupported
	}
}

func (m Manager) Disable() (State, error) {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: m.Executable, uid: m.UID}.Disable()
	case "linux":
		return linuxService{runner: m.runner(), executable: m.Executable}.Disable()
	case "windows":
		return windowsService{runner: m.runner(), executable: m.Executable}.Disable()
	default:
		return State{Supported: false, Message: fmt.Sprintf("auto-start not supported on %s yet", m.GOOS)}, ErrUnsupported
	}
}

func (m Manager) Enable() (State, error) {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: m.Executable, uid: m.UID}.Enable()
	case "linux":
		return linuxService{runner: m.runner(), executable: m.Executable}.Enable()
	case "windows":
		return windowsService{runner: m.runner(), executable: m.Executable}.Enable()
	default:
		return State{Supported: false, Message: fmt.Sprintf("auto-start not supported on %s yet", m.GOOS)}, ErrUnsupported
	}
}

// Status is what every action decides from. A definition that is not provably
// termp's own reads as not loaded and not enabled here, without the service manager
// being asked, so that a refused action runs nothing; so does a missing one on macOS. StatusContext is the one to show.
func (m Manager) Status() State {
	return m.status(context.Background(), false)
}

// StatusContext reports service state while bounding service-manager queries
// to the supplied context. Install, enable, disable, and uninstall continue to
// use their existing unbounded command path. It reports the live state of a
// definition that is not termp's own too, so one that runs never reads as off (#830).
func (m Manager) StatusContext(ctx context.Context) State {
	return m.status(ctx, true)
}

// DefinitionState reports what can be read without asking the service manager, so
// that it stays known when the manager does not answer. On macOS and Linux that is
// the definition file: whether it exists, whether it is termp's own and why not,
// with Loaded and Enabled "unknown"; in a folder the user may not look into, not even
// whether it exists is known (Unreadable). On Windows only Task Scheduler holds the
// definition, so nothing is known (ForeignTask and Unchecked).
func (m Manager) DefinitionState() State {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: m.Executable, uid: m.UID}.definition()
	case "linux":
		return linuxService{runner: m.runner(), executable: m.Executable}.definition()
	case "windows":
		return State{Supported: true, Path: TaskName, Loaded: "unknown", Enabled: "unknown", ForeignTask: true, Unchecked: true}
	default:
		return m.Status()
	}
}

func (m Manager) status(ctx context.Context, live bool) State {
	switch m.GOOS {
	case "darwin":
		return darwinService{runner: m.runner(), executable: m.Executable, uid: m.UID}.status(ctx, live)
	case "linux":
		return linuxService{runner: m.runner(), executable: m.Executable}.status(ctx, live)
	case "windows":
		return windowsService{runner: m.runner(), executable: m.Executable}.status(ctx, live)
	default:
		return State{Supported: false, Message: fmt.Sprintf("auto-start not supported on %s yet", m.GOOS)}
	}
}

func runStatusCommand(ctx context.Context, runner Runner, name string, args ...string) ([]byte, error) {
	if runner, ok := runner.(contextRunner); ok {
		return runner.RunContext(ctx, name, args...)
	}

	type result struct {
		out []byte
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		out, err := runner.Run(name, args...)
		resultCh <- result{out: out, err: err}
	}()

	select {
	case result := <-resultCh:
		return result.out, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m Manager) runner() Runner {
	if m.Runner != nil {
		return m.Runner
	}
	return ExecRunner{}
}

var ErrUnsupported = errors.New("auto-start unsupported")

func launchAgentPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
}

func systemdUnitPath() (string, error) {
	if configHome := os.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return filepath.Join(configHome, "systemd", "user", ServiceName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", ServiceName), nil
}

// BuildLaunchAgentPlist writes U+FFFD for what XML cannot hold in exe, so an install goes
// through launchAgentInstallPlist.
func BuildLaunchAgentPlist(exe string) ([]byte, error) {
	var b bytes.Buffer
	esc := func(s string) string {
		var out bytes.Buffer
		_ = xml.EscapeText(&out, []byte(s))
		return out.String()
	}
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>start</string>
		<string>--foreground</string>
		<string>--internal-daemon-log</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>/dev/null</string>
	<key>StandardErrorPath</key>
	<string>/dev/null</string>
</dict>
</plist>
`, esc(Label), esc(exe))
	return b.Bytes(), nil
}

// BuildSystemdUnit writes exe the way systemd and termp decode it. systemd still refuses
// some decoded paths, so an install goes through systemdInstallUnit.
func BuildSystemdUnit(exe string) ([]byte, error) {
	if strings.ContainsAny(exe, "\r\n") {
		return nil, errors.New("systemd executable path contains a line break")
	}
	return []byte(fmt.Sprintf(`[Unit]
Description=termp Discord Rich Presence daemon

[Service]
ExecStart=%s start --foreground
Restart=on-failure

[Install]
WantedBy=default.target
`, systemdEscapeExecArg(exe))), nil
}

func systemdEscapeExecArg(arg string) string {
	arg = strings.ReplaceAll(arg, "%", "%%")
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\"'\\") {
		return arg
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(arg) + `"`
}

// sameUnixExecutable compares two absolute paths. As text it ignores only "." names and
// doubled or trailing slashes: a space is part of a file name, and ".." after a link
// leads elsewhere.
func sameUnixExecutable(definitionExecutable, currentExecutable string) bool {
	if !slices.Contains(strings.Split(definitionExecutable, "/"), "..") &&
		filepath.Clean(definitionExecutable) == filepath.Clean(currentExecutable) {
		return true
	}

	definitionResolved, definitionErr := filepath.EvalSymlinks(definitionExecutable)
	currentResolved, currentErr := filepath.EvalSymlinks(currentExecutable)
	if definitionErr == nil && currentErr == nil {
		return filepath.Clean(definitionResolved) == filepath.Clean(currentResolved)
	}

	definitionInfo, definitionStatErr := os.Stat(definitionExecutable)
	currentInfo, currentStatErr := os.Stat(currentExecutable)
	return definitionStatErr == nil && currentStatErr == nil &&
		os.SameFile(definitionInfo, currentInfo)
}

func isForeignUnixExecutable(definitionExecutable, currentExecutable string) bool {
	// A relative path names whatever the service manager's search path finds, so it cannot prove ownership.
	if !filepath.IsAbs(definitionExecutable) || !filepath.IsAbs(currentExecutable) {
		return definitionExecutable != currentExecutable
	}
	return !sameUnixExecutable(definitionExecutable, currentExecutable)
}
