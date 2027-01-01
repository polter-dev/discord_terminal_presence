package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
	updatepkg "github.com/polter-dev/discord_terminal_presence/internal/update"
	usagepkg "github.com/polter-dev/discord_terminal_presence/internal/usage"
)

type uninstallRemovalTarget struct {
	label     string
	path      string
	directory bool
}

type uninstallAllDeps struct {
	autostartRefusal func(force bool) error // optional
	blockedService   func() bool            // optional
	stopDaemon       func(autostartWillRelaunch bool) (int, bool, error)
	removeAutostart  func(bool, bool) error
	removeCompletion func(completioninstall.HomeDirFunc) ([]string, error)
	homeDir          completioninstall.HomeDirFunc
	targets          func() ([]uninstallRemovalTarget, error)
	confirm          func(string) (bool, error)
	detectInstall    func() updatepkg.InstallMethod
	rpmManager       func() string
	genericBinDir    func() (string, error)
	goos             string
	stdout           io.Writer
	removeFile       func(string) error
	removeAll        func(string) error
}

func uninstallAll(force, yes bool) error {
	deps := uninstallAllDeps{
		autostartRefusal: autostartRemovalRefusal,
		blockedService:   blockedServiceRuns,
		stopDaemon:       stopRunningDaemon,
		removeAutostart:  uninstallAutostart,
		removeCompletion: completioninstall.UninstallAll,
		homeDir:          os.UserHomeDir,
		targets:          defaultUninstallTargets,
		confirm:          confirmCompleteUninstall,
		detectInstall:    updatepkg.DetectInstallMethod,
		rpmManager:       updatepkg.DetectRPMManager,
		genericBinDir:    updatepkg.GenericInstallDir,
		goos:             runtime.GOOS,
		stdout:           os.Stdout,
		removeFile:       os.Remove,
		removeAll:        os.RemoveAll,
	}
	return uninstallAllWithDeps(force, yes, deps)
}

func uninstallAllWithDeps(force, yes bool, deps uninstallAllDeps) error {
	targets, err := deps.targets()
	if err != nil {
		return err
	}
	completionPaths, err := uninstallCompletionPaths(deps.homeDir)
	if err != nil {
		return err
	}
	method := deps.detectInstall()
	rpmManager := ""
	if deps.rpmManager != nil {
		rpmManager = deps.rpmManager()
	}
	binaryCommand, err := uninstallBinaryCommand(method, deps.goos, rpmManager, deps.genericBinDir)
	if err != nil {
		return err
	}

	plan := formatUninstallPlan(completionPaths, targets, binaryCommand)
	fmt.Fprint(deps.stdout, plan)
	if !yes {
		confirmed, err := deps.confirm("Remove all termp data?")
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(deps.stdout, "Uninstall cancelled.")
			return nil
		}
	}

	// A removal that would be refused is refused here, before anything is stopped (#830).
	if deps.autostartRefusal != nil {
		if err := deps.autostartRefusal(force); err != nil {
			return err
		}
	}
	// Such a service ends with its daemon, and its removal would then find nothing to turn off (#1118).
	// A leftover link that cannot be removed is refused here, before the daemon is stopped (#1133).
	serviceFirst := deps.blockedService != nil && deps.blockedService()
	if serviceFirst {
		if err := deps.removeAutostart(force, false); err != nil {
			return err
		}
	}
	// Autostart may bring the daemon back before it is removed; the second stop ends that one (#736).
	stoppedPID, stopped, err := deps.stopDaemon(true)
	if err != nil {
		return fmt.Errorf("stop daemon before uninstalling: %w", err)
	}
	if stopped {
		fmt.Fprintf(deps.stdout, "Stopped daemon (pid %d).\n", stoppedPID)
	}

	if !serviceFirst {
		if err := deps.removeAutostart(force, false); err != nil {
			return err
		}
	}
	restartedPID, restarted, err := deps.stopDaemon(false)
	if err != nil {
		return fmt.Errorf("confirm daemon remained stopped after removing autostart: %w", err)
	}
	if restarted {
		fmt.Fprintf(deps.stdout, "Stopped relaunched daemon (pid %d).\n", restartedPID)
	}
	removedCompletions, completionErr := deps.removeCompletion(deps.homeDir)
	for _, path := range removedCompletions {
		fmt.Fprintf(deps.stdout, "Removed shell completion: %s\n", terminaltext.SanitizeSingleLine(path))
	}

	// A completion file that stays does not keep the rest of the data (#794).
	removalErrors := []error{completionErr}
	for _, target := range targets {
		kept, err := removeUninstallTarget(target, deps.removeFile, deps.removeAll)
		if err != nil {
			removalErrors = append(removalErrors, err)
			continue
		}
		if kept {
			fmt.Fprintf(deps.stdout, "Kept %s: %s (it holds files termp did not create)\n", target.label, terminaltext.SanitizeSingleLine(target.path))
			continue
		}
		if notATermpFolder(target) {
			fmt.Fprintf(deps.stdout, "Kept %s: %s (it is not a termp folder)\n", target.label, terminaltext.SanitizeSingleLine(target.path))
			continue
		}
		fmt.Fprintf(deps.stdout, "Removed %s: %s\n", target.label, terminaltext.SanitizeSingleLine(target.path))
	}
	if err := errors.Join(removalErrors...); err != nil {
		return err
	}

	fmt.Fprintln(deps.stdout, "All termp-created data was removed. The binary is still installed.")
	fmt.Fprintf(deps.stdout, "To remove the binary, run: %s\n", terminaltext.SanitizeSingleLine(binaryCommand))
	return nil
}

func uninstallCompletionPaths(homeDir completioninstall.HomeDirFunc) ([]string, error) {
	var paths []string
	for _, shell := range []string{"bash", "zsh", "fish"} {
		shellPaths, err := completioninstall.UninstallPaths(shell, homeDir)
		if err != nil {
			return nil, err
		}
		paths = append(paths, shellPaths...)
	}
	return paths, nil
}

func defaultUninstallTargets() ([]uninstallRemovalTarget, error) {
	logPath, err := detachedLogPath()
	if err != nil {
		return nil, err
	}
	candidates := []uninstallRemovalTarget{
		{label: "config", path: parentPath(config.DefaultPath()), directory: true},
		{label: "state", path: parentPath(usagepkg.StatePath()), directory: true},
		{label: "presence state", path: parentPath(detector.EpisodeStatePath()), directory: true},
		{label: "update cache", path: parentPath(updatepkg.DefaultCachePath()), directory: true},
		{label: "log", path: logPath},
		{label: "log rotation lock", path: logPath + ".lock"},
		{label: "rotated log", path: logPath + ".1"},
		{label: "rotated log", path: logPath + ".2"},
		{label: "rotated log", path: logPath + ".3"},
		{label: "runtime state", path: pidFilePath()},
	}
	// Without XDG_RUNTIME_DIR the PID file lives in <cache>/termp/run, a
	// directory nothing else lists on macOS (#636).
	if runDir := filepath.Dir(pidFilePath()); filepath.Base(runDir) == "run" && filepath.Base(filepath.Dir(runDir)) == "termp" {
		candidates = append(candidates, uninstallRemovalTarget{label: "runtime directory", path: filepath.Dir(runDir), directory: true})
	}
	targets := make([]uninstallRemovalTarget, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, target := range candidates {
		if target.path == "" {
			continue
		}
		target.path = filepath.Clean(target.path)
		if _, ok := seen[target.path]; ok {
			continue
		}
		seen[target.path] = struct{}{}
		targets = append(targets, target)
	}
	return targets, nil
}

func parentPath(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}

func formatUninstallPlan(completionPaths []string, targets []uninstallRemovalTarget, binaryCommand string) string {
	var b strings.Builder
	b.WriteString("This will stop the termp daemon and remove:\n")
	b.WriteString("  start-at-login\n")
	for _, path := range completionPaths {
		fmt.Fprintf(&b, "  shell completion: %s\n", terminaltext.SanitizeSingleLine(path))
	}
	var kept strings.Builder
	for _, target := range targets {
		if notATermpFolder(target) {
			fmt.Fprintf(&kept, "Will keep %s: %s (it is not a termp folder)\n", target.label, terminaltext.SanitizeSingleLine(target.path))
			continue
		}
		fmt.Fprintf(&b, "  %s: %s\n", target.label, terminaltext.SanitizeSingleLine(target.path))
	}
	b.WriteString(kept.String())
	b.WriteString("The binary will not be deleted by this command.\n")
	fmt.Fprintf(&b, "Afterward, remove it with: %s\n", terminaltext.SanitizeSingleLine(binaryCommand))
	return b.String()
}

// notATermpFolder reports a directory target full uninstall leaves in place: something is at
// the path, but it is neither a folder nor a link to one (#912).
func notATermpFolder(target uninstallRemovalTarget) bool {
	if !target.directory {
		return false
	}
	if _, err := os.Lstat(target.path); err != nil {
		return false
	}
	info, err := os.Stat(target.path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	return !info.IsDir()
}

// removeUninstallTarget reports kept=true when a directory target survives
// because it holds files termp did not create.
func removeUninstallTarget(target uninstallRemovalTarget, removeFile, removeAll func(string) error) (bool, error) {
	if err := validateUninstallTarget(target); err != nil {
		return false, err
	}
	if target.directory {
		return removeKnownFilesFromDirectory(target, removeFile, removeAll)
	}
	err := removeFile(target.path)
	if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	return false, fmt.Errorf("remove %s %s: %w", target.label, target.path, err)
}

// knownUninstallFiles lists the exact basenames full uninstall may remove
// from a termp-owned directory target, plus the atomic-write temp-file
// prefix config/usage/episode/update all share (`<name>.tmp-<random>`,
// cleaned up before the final rename). A directory target's log-owned files
// are also included here because on Linux the update-cache directory and the
// detached daemon log directory are the same XDG cache directory. Anything
// else in one of these directories is left alone: it is the user's, not
// termp's (issue #562). "run" is the PID directory pidFilePath nests under
// <cache>/termp; it is a directory, so it is cleaned the same way (#636).
var knownUninstallFiles = []string{
	"config.toml",
	"usage.json",
	"presence.json",
	"discord.json",
	"update-check.json",
	"update-check.json.lock",
	"run",
	"termp.pid",
	"termp.log",
	"termp.log.lock",
	"termp.log.1",
	"termp.log.2",
	"termp.log.3",
}

func isKnownUninstallFile(name string) bool {
	for _, known := range knownUninstallFiles {
		if name == known || strings.HasPrefix(name, known+".tmp-") {
			return true
		}
	}
	return false
}

// removeKnownFilesFromDirectory removes only the termp-owned files it
// recognizes inside target's directory, then removes the directory itself
// only once nothing else is left in it. Full uninstall's directory targets
// are termp's own namespace directories (~/.config/termp and similar), but
// os.RemoveAll used to delete everything inside them regardless of whether
// termp created it, including a user's own file placed there (issue #562).
// A directory holding only recognized files still ends up fully removed, so
// this preserves the "everything termp created is gone" promise without the
// blast radius of a full recursive delete.
func removeKnownFilesFromDirectory(target uninstallRemovalTarget, removeFile, removeAll func(string) error) (bool, error) {
	entries, err := os.ReadDir(target.path)
	if err != nil {
		// Below something that is not a folder there is nothing of termp's (#886).
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, fmt.Errorf("read %s directory %s: %w", target.label, target.path, err)
	}
	var removalErrors []error
	unknownRemains := false
	for _, entry := range entries {
		name := entry.Name()
		if !isKnownUninstallFile(name) {
			unknownRemains = true
			continue
		}
		full := filepath.Join(target.path, name)
		if entry.IsDir() {
			kept, err := removeKnownFilesFromDirectory(uninstallRemovalTarget{label: target.label, path: full, directory: true}, removeFile, removeAll)
			if err != nil {
				removalErrors = append(removalErrors, err)
			}
			unknownRemains = unknownRemains || kept
			continue
		}
		if err := removeFile(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			removalErrors = append(removalErrors, fmt.Errorf("remove %s file %s: %w", target.label, full, err))
		}
	}
	if err := errors.Join(removalErrors...); err != nil {
		return false, err
	}
	if unknownRemains {
		return true, nil
	}
	if err := removeAll(target.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove %s %s: %w", target.label, target.path, err)
	}
	return false, nil
}

func validateUninstallTarget(target uninstallRemovalTarget) error {
	path := filepath.Clean(target.path)
	if target.path == "" || path == "." || path == filepath.VolumeName(path)+string(filepath.Separator) {
		return fmt.Errorf("refuse unsafe %s removal path %q", target.label, target.path)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("refuse relative %s removal path %q", target.label, target.path)
	}
	if target.directory && filepath.Base(path) != "termp" {
		return fmt.Errorf("refuse unsafe %s directory %q", target.label, target.path)
	}
	return nil
}

// uninstallBinaryCommand renders the command that removes the binary itself.
// rpmManager is the RPM front-end detected on this system ("" when none is
// installed), so RPM guidance never names a tool the user does not have.
func uninstallBinaryCommand(method updatepkg.InstallMethod, goos, rpmManager string, genericBinDir func() (string, error)) (string, error) {
	switch method {
	case updatepkg.InstallHomebrew:
		return "brew uninstall --cask termp", nil
	case updatepkg.InstallScoop:
		return "scoop uninstall termp", nil
	case updatepkg.InstallDebian:
		return "sudo apt remove termp", nil
	case updatepkg.InstallRPM:
		return updatepkg.RPMRemoveCommand(rpmManager), nil
	case updatepkg.InstallSystemPackage:
		return "sudo apt remove termp (Debian/Ubuntu) or " + updatepkg.RPMRemoveCommand(rpmManager) + " (RPM-based Linux)", nil
	}

	binDir, err := genericBinDir()
	if err != nil {
		return "", err
	}
	name := "termp"
	if goos == "windows" {
		name += ".exe"
	}
	path := filepath.Join(binDir, name)
	if goos == "windows" {
		// The Windows archive ships the daemon alongside the companion
		// autostart launcher (termpw.exe, issue #473); remove both so a generic
		// install does not leave the launcher orphaned.
		launcher := filepath.Join(binDir, "termpw.exe")
		return "del " + windowsCommandQuote(path) + " " + windowsCommandQuote(launcher), nil
	}
	if method == updatepkg.InstallGo {
		return "rm " + shellQuote(path), nil
	}
	return "sudo rm " + shellQuote(path), nil
}

func shellQuote(value string) string {
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-:", r) {
			continue
		}
		return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
	}
	return value
}

func windowsCommandQuote(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

type uninstallConfirmModel struct {
	dialog        tui.ConfirmDialog
	width, height int
	done          bool
	confirmed     bool
}

func (m uninstallConfirmModel) Init() tea.Cmd {
	return nil
}

func (m uninstallConfirmModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if size, ok := msg.(tea.WindowSizeMsg); ok {
		m.width, m.height = size.Width, size.Height
	}
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "ctrl+c", "esc":
		m.done = true
		return m, tea.Quit
	}
	if _, visible := m.dialog.Screen(m.width, m.height); !visible {
		return m, nil
	}
	var selected bool
	m.dialog, selected = m.dialog.Update(key)
	if selected {
		m.done = true
		m.confirmed = m.dialog.Highlighted() == tui.ConfirmYes
		return m, tea.Quit
	}
	return m, nil
}

func (m uninstallConfirmModel) View() string {
	if m.done {
		return ""
	}
	view, _ := m.dialog.Screen(m.width, m.height)
	return view
}

func confirmCompleteUninstall(prompt string) (bool, error) {
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return false, errors.New("confirmation requires an interactive terminal; re-run with --yes")
	}
	model := uninstallConfirmModel{dialog: tui.NewConfirmDialog(prompt, tui.ConfirmNo)}
	final, err := tea.NewProgram(model).Run()
	if err != nil {
		return false, fmt.Errorf("run uninstall confirmation: %w", err)
	}
	result, ok := final.(uninstallConfirmModel)
	if !ok {
		return false, errors.New("uninstall confirmation ended unexpectedly")
	}
	return result.confirmed, nil
}
