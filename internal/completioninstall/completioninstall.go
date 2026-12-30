// Package completioninstall installs generated shell completion scripts.
package completioninstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// HomeDirFunc resolves the home directory used for an installation.
type HomeDirFunc func() (string, error)

// shellName matches the file name of a supported shell, including the forms a user of it
// may have: -bash, rbash, bash-5.2 and, in Git Bash, bash.exe.
var shellName = regexp.MustCompile(`(?i)^-?r?(bash|zsh|fish)(-?[0-9.]+)?(\.exe)?$`)

// DetectShell returns a supported shell name from a SHELL environment value, or ""
// when SHELL is empty or names no supported shell.
func DetectShell(shellEnv string) string {
	match := shellName.FindStringSubmatch(filepath.Base(shellEnv))
	if match == nil {
		return ""
	}
	return strings.ToLower(match[1])
}

// TargetPath returns the completion file that Install writes: the one the shell looks for.
func TargetPath(shell string, homeDir HomeDirFunc) (string, error) {
	path, _, err := completionPaths(shell, homeDir)
	return path, err
}

// completionPaths returns the shell's completion file and the fixed path that
// versions before #787 used. They differ only when an XDG variable moves the first.
func completionPaths(shell string, homeDir HomeDirFunc) (path, old string, err error) {
	if homeDir == nil {
		return "", "", errors.New("resolve home directory: resolver is nil")
	}
	home, err := homeDir()
	if err != nil {
		return "", "", fmt.Errorf("resolve home directory: %w", err)
	}
	if home == "" {
		return "", "", errors.New("resolve home directory: empty path")
	}

	switch shell {
	case "bash":
		base, file := filepath.Join(home, ".local", "share"), filepath.Join("bash-completion", "completions", "termp")
		return filepath.Join(xdgDir("XDG_DATA_HOME", base), file), filepath.Join(base, file), nil
	case "zsh":
		path = filepath.Join(home, ".zsh", "completions", "_termp")
		return path, path, nil
	case "fish":
		base, file := filepath.Join(home, ".config"), filepath.Join("fish", "completions", "termp.fish")
		return filepath.Join(xdgDir("XDG_CONFIG_HOME", base), file), filepath.Join(base, file), nil
	default:
		return "", "", fmt.Errorf("unsupported shell %q (expected bash, zsh, or fish)", shell)
	}
}

// xdgDir returns the folder an XDG variable names, or fallback when the value is
// empty or relative: the XDG specification makes both invalid.
func xdgDir(variable, fallback string) string {
	if dir := os.Getenv(variable); filepath.IsAbs(dir) {
		return dir
	}
	return fallback
}

// Install writes script to the shell's autoload location, replacing any
// previous termp completion file. It returns the exact path modified. A file at
// the path earlier versions used stays: a startup file may still source it.
func Install(shell, script string, homeDir HomeDirFunc) ([]string, error) {
	path, err := TargetPath(shell, homeDir)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create completion directory: %w", err)
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("refuse to replace non-regular completion file %s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect completion file %s: %w", path, err)
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary completion file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("set completion file permissions: %w", err)
	}
	if _, err := tmp.WriteString(script); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("write completion file %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("write completion file %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return nil, fmt.Errorf("replace completion file %s: %w", path, err)
	}
	return []string{path}, nil
}

// UninstallPaths returns every file Uninstall tries to remove: the shell's
// completion file and, when it differs, the path earlier versions used.
func UninstallPaths(shell string, homeDir HomeDirFunc) ([]string, error) {
	path, old, err := completionPaths(shell, homeDir)
	if err != nil {
		return nil, err
	}
	if old == path {
		return []string{path}, nil
	}
	return []string{path, old}, nil
}

// Uninstall removes the completion file managed by Install and one at the path
// earlier versions used. Absent files are ignored, and so is a path below something that
// is not a folder, which cannot hold one. It returns every path removed, also when it
// returns an error.
func Uninstall(shell string, homeDir HomeDirFunc) ([]string, error) {
	candidates, err := UninstallPaths(shell, homeDir)
	if err != nil {
		return nil, err
	}
	var removed []string
	var removeErrors []error
	for _, candidate := range candidates {
		var err error
		// os.Remove also deletes an empty folder, and Install never makes one here.
		if info, statErr := os.Lstat(candidate); statErr == nil && info.IsDir() {
			err = errors.New("it is a folder, not a file")
		} else {
			err = os.Remove(candidate)
		}
		if err == nil {
			removed = append(removed, candidate)
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			removeErrors = append(removeErrors, fmt.Errorf("remove completion file %s: %w", candidate, err))
		}
	}
	return removed, errors.Join(removeErrors...)
}

// UninstallAll removes the completion files managed by Install for every
// supported shell. Files that are already absent are ignored.
func UninstallAll(homeDir HomeDirFunc) ([]string, error) {
	var removed []string
	var uninstallErrors []error
	for _, shell := range [...]string{"bash", "zsh", "fish"} {
		paths, err := Uninstall(shell, homeDir)
		if err != nil {
			uninstallErrors = append(uninstallErrors, fmt.Errorf("%s: %w", shell, err))
		}
		removed = append(removed, paths...)
	}
	return removed, errors.Join(uninstallErrors...)
}

// Note returns shell-specific activation guidance. No shell rc file is edited.
func Note(shell string) string {
	switch shell {
	case "bash":
		// The line to add stands alone and fits 80 columns, so it can be copied whole.
		// Login bash reads only the first of the three macOS files, so creating an earlier one hides the user's own.
		// 2>/dev/null keeps new shells quiet after termp uninstall removes the file.
		return "Bash loads this file by itself only through the bash-completion 2 package.\n" +
			"macOS's built-in bash cannot use that package. Without it, add this line to\n" +
			"~/.bashrc on Linux, or on macOS to the first of ~/.bash_profile, ~/.bash_login\n" +
			"and ~/.profile that exists (~/.bash_profile if none), then open a new terminal:\n" +
			"source " + bashSourcePath() + " 2>/dev/null"
	case "zsh":
		return "If needed, add `fpath=(~/.zsh/completions $fpath)` to ~/.zshrc before compinit."
	}
	return ""
}

var needsQuoting = regexp.MustCompile(`[^\pL\pN/._:-]`)

// bashSourcePath returns the installed bash file as a shell word, shortened to ~/ under home.
func bashSourcePath() string {
	path, old, err := completionPaths("bash", os.UserHomeDir)
	if err != nil || path == old {
		return "~/.local/share/bash-completion/completions/termp"
	}
	prefix := ""
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && filepath.IsLocal(rel) {
			prefix, path = "~/", rel
		}
	}
	if needsQuoting.MatchString(path) {
		path = "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	}
	return prefix + path
}
