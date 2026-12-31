package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/polter-dev/discord_terminal_presence/internal/usage"
)

type darwinService struct {
	runner     Runner
	executable string
}

func (s darwinService) Install(exe string, force bool) (State, error) {
	return s.install(exe, true, force)
}

func (s darwinService) install(exe string, launch, force bool) (State, error) {
	status := s.Status()
	if status.ForeignTask && (!force || definitionAdvice(status.Path) != "") {
		return status, unixRefusal(status)
	}
	if launch && status.ForeignTask {
		// Status reports a foreign job as not loaded; rollback needs the live state.
		status.Loaded = s.loadedState(context.Background())
	}
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return State{Supported: true, Path: path}, err
	}
	// Build before unloading so a build failure leaves the running job alone.
	content, err := BuildLaunchAgentPlist(exe)
	if err != nil {
		return State{Supported: true, Path: path}, err
	}
	previous, err := snapshotDefinition(path)
	if err != nil {
		return State{Supported: true, Path: path}, fmt.Errorf("snapshot launch agent definition: %w", err)
	}
	if launch {
		if err := s.unload(path); err != nil {
			return State{Supported: true, Path: path}, fmt.Errorf("cannot replace launch agent before unloading the existing job: %w", err)
		}
	}
	if err := replaceDefinition(path, content, previous); err != nil {
		if !launch {
			return State{Supported: true, Path: path}, err
		}
		// The previous job is already booted out, so roll back and reload it.
		return s.installFailure(path, previous, status.Loaded, fmt.Errorf("write launch agent definition: %w", err), true)
	}
	if launch {
		if err := s.load(path); err != nil {
			return s.installFailure(path, previous, status.Loaded, err, false)
		}
	}
	return s.Status(), nil
}

// installFailure rolls back a failed install and says in the error whether
// autostart was left in its previous working state.
func (s darwinService) installFailure(path string, previous definitionSnapshot, priorLoaded string, cause error, alreadyUnloaded bool) (State, error) {
	rollbackErr := s.rollbackInstall(path, previous, priorLoaded, alreadyUnloaded)
	var verdict string
	switch {
	case rollbackErr != nil:
		verdict = "autostart rollback did not fully complete, presence may still be off"
	case previous.exists && priorLoaded == "true":
		verdict = "the previous autostart definition was restored and reloaded, presence is unaffected"
	case previous.exists:
		verdict = "the previous autostart definition was restored (it was not running before this attempt)"
	default:
		verdict = "no autostart definition is registered (there was none before this attempt)"
	}
	return State{Supported: true, Installed: previous.exists, Path: path},
		errors.Join(fmt.Errorf("install launch agent failed, %s: %w", verdict, cause), rollbackErr)
}

func (s darwinService) rollbackInstall(path string, previous definitionSnapshot, priorLoaded string, alreadyUnloaded bool) error {
	var rollbackErrs []error
	stopped := true
	// Skip a second unload when install already stopped the job: it would re-read a
	// plist the failed write may have truncated, and a parse failure there would
	// be mistaken for the job still running.
	if !alreadyUnloaded {
		if err := s.unload(path); err != nil {
			stopped = false
			rollbackErrs = append(rollbackErrs, fmt.Errorf("stop failed launch agent during rollback: %w", err))
		}
	}
	restored := true
	if !stopped && !previous.exists {
		// Mirror Uninstall: a job that could not be stopped keeps its definition so
		// the user still has something to boot out on a retry.
		restored = false
		rollbackErrs = append(rollbackErrs, fmt.Errorf("service definition kept at %s so uninstall can be retried", path))
	} else if err := restoreDefinition(path, previous); err != nil {
		restored = false
		rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous launch agent definition: %w", err))
	}
	if previous.exists && priorLoaded == "unknown" {
		rollbackErrs = append(rollbackErrs, fmt.Errorf(
			"the previous autostart activation state for %s could not be determined and may need checking; run `launchctl print gui/%s/%s` to check it",
			Label,
			currentUID(),
			Label,
		))
	}
	// Do not reload the previous job while the failed replacement may still be running.
	if stopped && restored && previous.exists && priorLoaded == "true" {
		if err := s.load(path); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous launch agent activation: %w", err))
		}
	}
	return errors.Join(rollbackErrs...)
}

func (s darwinService) Uninstall(force bool) (State, error) {
	status := s.Status()
	if status.ForeignTask && !force {
		return status, unixRefusal(status)
	}
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, err
	}
	unload := s.unload
	if definitionAdvice(path) != "" {
		unload = s.unloadUnreadable
	}
	if err := unload(path); err != nil {
		return State{Supported: true, Installed: true, Path: path}, fmt.Errorf("%w; service definition kept at %s so uninstall can be retried", err, path)
	}
	if err := os.Remove(path); err != nil && isFolder(path) {
		return folderLeftBehind(path, err), nil
	} else if err != nil && !os.IsNotExist(err) {
		return State{Supported: true, Path: path}, err
	}
	return s.Status(), nil
}

func (s darwinService) Disable() (State, error) {
	status := s.Status()
	if status.ForeignTask {
		return status, unixRefusal(status)
	}
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, err
	}
	if err := s.unload(path); err != nil {
		return State{Supported: true, Installed: true, Path: path}, err
	}
	return s.Status(), nil
}

func (s darwinService) Enable() (State, error) {
	status := s.Status()
	if status.ForeignTask {
		return status, unixRefusal(status)
	}
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, err
	}
	if err := s.load(path); err != nil {
		return State{Supported: true, Installed: true, Path: path}, err
	}
	return s.Status(), nil
}

func (s darwinService) Status() State {
	return s.status(context.Background(), false)
}

// definition is what the plist says; launchd is not asked. Without a plist there
// is nothing to ask about, so Loaded is "false" then.
func (s darwinService) definition() State {
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true, Loaded: "unknown", Enabled: "unknown"}
	}
	state := State{Supported: true, Path: path, Loaded: "unknown", Enabled: "n/a"}
	if _, err := os.Stat(path); err == nil {
		state.Message = s.unverified(path)
		state.ForeignTask = state.Message != ""
		state.Installed = !state.ForeignTask
	} else if os.IsNotExist(err) {
		state.Loaded = "false"
	}
	return state
}

// status asks launchd about a plist that is not provably termp's own only when live is set.
func (s darwinService) status(ctx context.Context, live bool) State {
	state := s.definition()
	switch {
	case state.Path == "" || state.Loaded == "false":
	case state.ForeignTask && !live:
		state.Loaded, state.Enabled = "false", "false"
	default:
		state.Loaded = s.loadedState(ctx)
	}
	return state
}

// unverified says why the plist at path is not provably termp's own, or "" when it is.
func (s darwinService) unverified(path string) string {
	definition, err := usage.ReadStateFile(path) // never waits on a pipe: status reads this before its time limit
	if err != nil {
		return fmt.Sprintf("launchd plist %s ownership could not be verified because the definition could not be read: %v", path, err)
	}
	target, err := launchAgentExecutable(definition)
	switch {
	case err != nil:
		return fmt.Sprintf("launchd plist %s ownership could not be verified because it could not be parsed: %v", path, err)
	case s.executable == "":
		return fmt.Sprintf("launchd plist %s ownership could not be verified because the running termp executable could not be resolved", path)
	case isForeignUnixExecutable(target, strings.TrimSpace(s.executable)): // launchAgentExecutable trims too
		return fmt.Sprintf("launchd plist %s belongs to a different installation: targets %q, running executable is %q", path, target, s.executable)
	}
	return ""
}

func (s darwinService) loadedState(ctx context.Context) string {
	out, err := runStatusCommand(ctx, s.runner, "launchctl", "print", "gui/"+currentUID()+"/"+Label)
	switch {
	case err == nil:
		return "true"
	case isLaunchctlServiceNotFoundError(out):
		return "false"
	default:
		return "unknown"
	}
}

func (s darwinService) load(path string) error {
	domain := "gui/" + currentUID()
	if out, err := s.runner.Run("launchctl", "bootstrap", domain, path); err == nil {
		_ = out
		return nil
	}
	out, err := s.runner.Run("launchctl", "load", "-w", path)
	if err != nil {
		if isBenignLaunchctlLoadError(out) {
			return nil
		}
		return fmt.Errorf("launchctl load failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s darwinService) unload(path string) error {
	domain := "gui/" + currentUID()
	bootoutOut, bootoutErr := s.runner.Run("launchctl", "bootout", domain, path)
	if bootoutErr == nil || isBenignLaunchctlUnloadError(bootoutOut) {
		return nil
	}
	out, err := s.runner.Run("launchctl", "unload", "-w", path)
	if err != nil {
		if isBenignLaunchctlUnloadError(out) {
			return nil
		}
		return fmt.Errorf(
			"launchctl bootout failed: %v: %s; launchctl unload failed: %w: %s",
			bootoutErr,
			strings.TrimSpace(string(bootoutOut)),
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

// unloadUnreadable unloads the job when launchctl cannot be given the plist at its path: it
// waits on a pipe forever (#939). launchctl finds the job by the label, so any plist with it
// will do. `bootout <domain>/<label>` needs none, but returns before the daemon has ended.
func (s darwinService) unloadUnreadable(string) error {
	content, err := BuildLaunchAgentPlist(s.executable)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", Label+"-*.plist")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(content)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return s.unload(file.Name())
}

func isBenignLaunchctlLoadError(out []byte) bool {
	return containsAnyFold(string(out),
		"already loaded",
		"service already exists",
	)
}

func isBenignLaunchctlUnloadError(out []byte) bool {
	return containsAnyFold(string(out),
		"could not find specified service",
		"no such process",
		"not found",
		"not loaded",
		"service is not loaded",
	)
}

func isLaunchctlServiceNotFoundError(out []byte) bool {
	return containsAnyFold(string(out),
		"could not find service",
		"could not find specified service",
		"no such service",
		"service not found",
	)
}

func containsAnyFold(text string, needles ...string) bool {
	text = strings.ToLower(text)
	for _, needle := range needles {
		if strings.Contains(text, strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

// launchAgentExecutable returns what launchd runs: the job's own Program key, or
// the first ProgramArguments entry without one (launchd.plist(5)). Nested values
// are skipped, because an environment variable may also be called Program.
func launchAgentExecutable(plist []byte) (string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(plist))
	var key, program, argument string
	inJob := false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse launchd plist: %w", err)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch {
		case start.Name.Local == "plist":
		case start.Name.Local == "dict" && !inJob:
			inJob = true
		case start.Name.Local == "key":
			if err := decoder.DecodeElement(&key, &start); err != nil {
				return "", fmt.Errorf("parse launchd plist key: %w", err)
			}
			key = strings.TrimSpace(key)
			if key == "ProgramArguments" {
				if argument, err = launchAgentFirstProgramArgument(decoder); err != nil {
					return "", err
				}
			}
		case key == "Program":
			if err := decoder.DecodeElement(&program, &start); err != nil {
				return "", fmt.Errorf("parse launchd Program: %w", err)
			}
			program = strings.TrimSpace(program)
			if program == "" {
				return "", fmt.Errorf("launchd Program is empty")
			}
		default:
			if err := decoder.Skip(); err != nil {
				return "", fmt.Errorf("parse launchd plist: %w", err)
			}
		}
	}
	if program != "" {
		return program, nil
	}
	if argument == "" {
		return "", fmt.Errorf("launchd plist has no Program or ProgramArguments executable")
	}
	return argument, nil
}

func launchAgentFirstProgramArgument(decoder *xml.Decoder) (string, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", fmt.Errorf("parse launchd ProgramArguments: %w", err)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != "array" {
			return "", fmt.Errorf("launchd ProgramArguments is not an array")
		}
		for {
			token, err := decoder.Token()
			if err != nil {
				return "", fmt.Errorf("parse launchd ProgramArguments array: %w", err)
			}
			switch element := token.(type) {
			case xml.StartElement:
				if element.Name.Local != "string" {
					return "", fmt.Errorf("launchd ProgramArguments first value is not a string")
				}
				var executable string
				if err := decoder.DecodeElement(&executable, &element); err != nil {
					return "", fmt.Errorf("parse launchd executable: %w", err)
				}
				executable = strings.TrimSpace(executable)
				if executable == "" {
					return "", fmt.Errorf("launchd ProgramArguments executable is empty")
				}
				return executable, nil
			case xml.EndElement:
				if element.Name.Local == "array" {
					return "", fmt.Errorf("launchd ProgramArguments is empty")
				}
			}
		}
	}
}
