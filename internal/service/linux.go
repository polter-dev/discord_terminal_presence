package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/polter-dev/discord_terminal_presence/internal/usage"
)

type linuxService struct {
	runner     Runner
	executable string
}

func (s linuxService) Install(exe string, force bool) (State, error) {
	return s.install(exe, true, force)
}

func (s linuxService) install(exe string, launch, force bool) (State, error) {
	unit, err := systemdInstallUnit(exe)
	if err != nil {
		return State{Supported: true}, err
	}
	status := s.Status()
	if status.ForeignTask && (!force || status.Unreadable || definitionAdvice(status.Path) != "") {
		return status, linuxRefusal(status)
	}
	if status.ForeignTask {
		// Status reports a foreign unit as disabled and inactive; rollback needs the live state.
		status.Enabled, status.Loaded, _ = s.activationState(context.Background())
	}
	path, err := systemdUnitPath()
	if err != nil {
		return State{Supported: true}, err
	}
	// Only for a unit known to be absent: where the unit cannot be looked at, the steps
	// below fail with the true reason.
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) && !force {
		// Drop-ins left beside a missing unit apply to the one written here, and it
		// would be enabled without being provably termp's own (#830).
		if dropIns := (linuxService{executable: exe}).unverifiedDropIns(path, unit); len(dropIns) > 0 {
			status.ForeignTask = true
			status.Message = fmt.Sprintf("systemd unit %s would not be provably termp's own %s: %s", path, dropInReason, strings.Join(dropIns, ", "))
			return status, fmt.Errorf("%s; remove them, or run `termp autostart install --force` to install it all the same", status.Message)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return State{Supported: true, Path: path}, nameBlocker(path, err)
	}
	previous, err := snapshotDefinition(path)
	if err != nil {
		return State{Supported: true, Path: path}, nameBlocker(path, fmt.Errorf("snapshot systemd unit definition: %w", err))
	}
	if err := replaceDefinition(path, unit, previous); err != nil {
		return State{Supported: true, Path: path}, err
	}
	if out, err := s.runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		activationErr := fmt.Errorf("systemctl daemon-reload failed: %w: %s", err, strings.TrimSpace(string(out)))
		rollbackErr := s.rollbackInstall(path, previous, status, false)
		return State{Supported: true, Installed: previous.exists, Path: path}, errors.Join(activationErr, rollbackErr)
	}
	enableArgs := []string{"--user", "enable"}
	if launch {
		enableArgs = append(enableArgs, "--now")
	}
	enableArgs = append(enableArgs, ServiceName)
	if out, err := s.runner.Run("systemctl", enableArgs...); err != nil {
		activationErr := fmt.Errorf("systemctl enable failed: %w: %s", err, strings.TrimSpace(string(out)))
		rollbackErr := s.rollbackInstall(path, previous, status, true)
		return State{Supported: true, Installed: previous.exists, Path: path}, errors.Join(activationErr, rollbackErr)
	}
	return s.Status(), nil
}

// ErrRefusedPath starts the error for an executable path that systemdInstallUnit refuses.
var ErrRefusedPath = errors.New("cannot install autostart from")

// systemdInstallUnit builds the unit that runs exe, or refuses the path:
// systemd checks the path after it has removed quotes and escapes (config_parse_exec, v249
// to v257), so no way of writing a quote, a backslash or a control character helps (#941).
// systemd drops a line with a Unicode noncharacter. "$$" and "${" are termp's own choice:
// systemd runs the right file but may change argv[0], by which termp finds itself. termp
// must also read the unit back as its own.
func systemdInstallUnit(exe string) ([]byte, error) {
	_, pathErr := systemdCommandExecutable(systemdEscapeExecArg(exe), true)
	unit, unitErr := BuildSystemdUnit(exe)
	target, readErr := systemdUnitExecutable(unit)
	if pathErr != nil || unitErr != nil || readErr != nil || isForeignUnixExecutable(target, exe) ||
		strings.Contains(exe, "$$") || strings.Contains(exe, "${") ||
		strings.ContainsFunc(exe, func(r rune) bool { return unicode.Is(unicode.Noncharacter_Code_Point, r) }) {
		return nil, fmt.Errorf("%w %q: systemd refuses or misreads a path that contains a quote, a backslash, a control character, \"$$\" or \"${\", is not plain UTF-8 text, or is too long; move termp to another folder and install autostart from there", ErrRefusedPath, exe)
	}
	return unit, nil
}

func (s linuxService) rollbackInstall(path string, previous definitionSnapshot, prior State, activationAttempted bool) error {
	var rollbackErrs []error
	stopped := true
	if activationAttempted {
		if out, err := s.runner.Run("systemctl", "--user", "disable", "--now", ServiceName); err != nil {
			stopped = false
			rollbackErrs = append(rollbackErrs, fmt.Errorf("stop failed systemd service during rollback: %w: %s", err, strings.TrimSpace(string(out))))
		}
	}
	restored := true
	if err := restoreDefinition(path, previous); err != nil {
		restored = false
		rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous systemd unit definition: %w", err))
	}
	if restored {
		if out, err := s.runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("reload restored systemd unit: %w: %s", err, strings.TrimSpace(string(out))))
			restored = false
		}
	}
	if !activationAttempted || !previous.exists {
		return errors.Join(rollbackErrs...)
	}
	// Enablement and activation are independent dimensions. An unknown reading of
	// one of them is reported and left alone (fail closed), but it must not discard
	// the other one when that one is positively known.
	if prior.Enabled == "unknown" || prior.Loaded == "unknown" {
		rollbackErrs = append(rollbackErrs, fmt.Errorf(
			"the previous autostart activation state for %s could not be determined and may need checking; run `systemctl --user status %s` to check it",
			ServiceName,
			ServiceName,
		))
	}
	// Do not restore prior activation while the failed replacement may still be
	// running or while the previous definition is not back on disk.
	if !restored || !stopped {
		return errors.Join(rollbackErrs...)
	}
	if prior.Enabled == "enabled" {
		if out, err := s.runner.Run("systemctl", "--user", "enable", ServiceName); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous systemd enablement: %w: %s", err, strings.TrimSpace(string(out))))
		}
	}
	if prior.Loaded == "active" {
		if out, err := s.runner.Run("systemctl", "--user", "start", ServiceName); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore previous systemd activation: %w: %s", err, strings.TrimSpace(string(out))))
		}
	}
	return errors.Join(rollbackErrs...)
}

func (s linuxService) Uninstall(force bool) (State, error) {
	status := s.Status()
	if status.ForeignTask && (!force || status.Unreadable) {
		return status, linuxRefusal(status)
	}
	if status.Orphaned {
		return s.stopOrphan(status)
	}
	path, err := systemdUnitPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); noDefinition(err) {
		// A link loop in the unit's own place leaves the links that enabled the unit within reach (#1127).
		besideLoop := errors.Is(err, syscall.ELOOP) && status.Enabled == "unknown" && len(enablementLinks(path)) > 0
		if !besideLoop && !status.LinkLeft {
			return status, nil
		}
		if reason := cannotDisable(path, true); reason != "" {
			return status, errors.New("autostart was not turned off; " + reason)
		}
		if err := removeEnablementLinks(path); err != nil {
			return status, fmt.Errorf("autostart could not be turned off: %w", err)
		}
		status.FolderLeft, status.Message = true, status.Blocked
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, err
	}
	if err := removalRefusal(status, path); err != nil {
		return status, err
	}
	kind := notAFile(path)
	outcome := fmt.Sprintf("service definition kept at %s so uninstall can be retried", path)
	if kind != "" {
		if err := os.Remove(path); err != nil {
			return State{Supported: true, Path: path}, err
		}
		outcome = fmt.Sprintf("%s was %s, not a file, and was removed first; run `termp stop` if the daemon still runs", path, kind)
	}
	out, err := s.runner.Run("systemctl", "--user", "disable", "--now", ServiceName)
	if err != nil {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	// A systemd that gave no answer gets no further questions: each may take as long again.
	noAnswer := err != nil && containsAnyFold(string(out), "failed to connect to bus", "connection timed out")
	if status.ForeignTask && !noAnswer {
		if err := s.forceOff(path, err); err != nil {
			return State{Supported: true, Installed: kind == "", Path: path}, fmt.Errorf("autostart could not be turned off; %s: %w", outcome, err)
		}
	} else if err != nil && !isBenignSystemctlDisableError(out) {
		return State{Supported: true, Installed: kind == "", Path: path}, fmt.Errorf("systemctl disable failed; %s: %w", outcome, err)
	}
	if err := os.Remove(path); err != nil && isFolder(path) {
		_, _ = s.runner.Run("systemctl", "--user", "daemon-reload") // systemd forgets the unit it had loaded
		state := folderLeftBehind(path, err)
		if warning := s.dropInsLeftBehind(path); warning != "" {
			state.Message += "; " + warning
		}
		return state, nil
	} else if err != nil && !os.IsNotExist(err) {
		return State{Supported: true, Path: path}, removedTooLate(err)
	}
	if out, err := s.runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return State{Supported: true, Path: path}, fmt.Errorf("systemctl daemon-reload failed after removing %s; retry `systemctl --user daemon-reload`: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	state := s.Status()
	// Only after a forced removal: the drop-ins may be why it needed --force.
	if warning := s.dropInsLeftBehind(path); status.ForeignTask && warning != "" {
		state.Message = warning
	}
	return state, nil
}

// dropInsLeftBehind warns about the drop-ins that a forced uninstall leaves, "" for none: all of those beside
// the unit, and those in the user's other folders that would keep a new unit from being provably termp's own.
func (s linuxService) dropInsLeftBehind(path string) string {
	var warnings []string
	dropIns, err := systemdDropIns(path)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("the drop-in folder could not be read, so any drop-in files in it were left in place and will apply again if autostart is reinstalled: %v", err))
	}
	unit, _ := BuildSystemdUnit(s.executable)
	for _, dropIn := range s.unverifiedDropIns(path, unit) {
		if dropIn != path+".d" && filepath.Dir(dropIn) != path+".d" {
			dropIns = append(dropIns, dropIn)
		}
	}
	if len(dropIns) > 0 {
		warnings = append(warnings, fmt.Sprintf("drop-in files were left in place and will apply again if autostart is reinstalled: %s", strings.Join(dropIns, ", ")))
	}
	return strings.Join(warnings, "; ")
}

// forceOff finishes what `systemctl disable --now` may leave undone, with or without an
// error, for a unit that systemd cannot read (#1030): the daemon runs on, and the enablement
// link stays. `stop` needs only the loaded unit. No systemctl command removes the link on
// every version, and is-enabled does not see it without a readable unit.
func (s linuxService) forceOff(path string, disableErr error) error {
	off := func() (string, bool) {
		out, _ := s.runner.Run("systemctl", "--user", "is-active", ServiceName)
		return strings.TrimSpace(string(out)), systemctlState(out, "inactive", "failed") != "unknown"
	}
	if _, stopped := off(); !stopped {
		stopOut, stopErr := s.runner.Run("systemctl", "--user", "stop", ServiceName)
		if active, stopped := off(); !stopped {
			reason := ""
			if disableErr != nil {
				reason = fmt.Sprintf("; systemctl disable failed: %v", disableErr)
			}
			if stopErr != nil {
				reason += fmt.Sprintf("; systemctl stop failed: %v: %s", stopErr, strings.TrimSpace(string(stopOut)))
			}
			return fmt.Errorf("the daemon may still be running (systemctl is-active says %q); run `systemctl --user stop %s` and try again%s", active, ServiceName, reason)
		}
	}
	if err := removeEnablementLinks(path); err != nil {
		return fmt.Errorf("the daemon is stopped, but would start again at login: %w; remove that link and try again", err)
	}
	return nil
}

func removeEnablementLinks(path string) error {
	for _, link := range enablementLinks(path) {
		if err := os.Remove(link); err != nil {
			return err
		}
	}
	return nil
}

// stopOrphan turns off the service of a unit whose path is blocked (#1118) or that is gone (#1127). systemd
// refuses to disable the first, but stops it. As on macOS it needs no --force, and what is in the way is
// the user's own and stays.
func (s linuxService) stopOrphan(status State) (State, error) {
	if reason := cannotDisable(status.Path, true); reason != "" {
		return status, errors.New("autostart was not turned off; " + reason)
	}
	var disableErr error
	if status.Blocked == "" { // systemd 259 then also forgets the unit; where it refuses, forceOff does the rest
		if out, err := s.runner.Run("systemctl", "--user", "disable", "--now", ServiceName); err != nil {
			disableErr = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := s.forceOff(status.Path, disableErr); err != nil {
		return status, fmt.Errorf("autostart could not be turned off: %w", err)
	}
	status.Loaded, status.Message = "inactive", status.Blocked
	if status.Blocked != "" && !exists(status.Path) { // a folder is blocked, and the enablement link is out of reach as well
		status.Message += "; if the folder that was there is put back, the daemon starts again at login: run this command again then"
	}
	return status, nil
}

// enablementLinks lists the links beside the unit at path by which systemd starts it at login.
func enablementLinks(path string) []string {
	folder := filepath.Dir(path)
	var links []string
	for _, pattern := range []string{"*.wants/", "*.requires/"} {
		found, _ := fs.Glob(os.DirFS(folder), pattern+ServiceName)
		for _, link := range found {
			link = filepath.Join(folder, link)
			if _, err := os.Readlink(link); err == nil { // systemd ignores anything but a link here
				links = append(links, link)
			}
		}
	}
	return links
}

// cannotDisable says why an uninstall or `disable` would fail to remove an enablement link, and what to
// change first, "" when termp sees no such link (#1094, #1120). For termp's own unit systemd removes them:
// it fails at a folder it cannot write to, but leaves the links in a folder that is itself a link, and succeeds.
func cannotDisable(path string, foreign bool) string {
	for _, link := range enablementLinks(path) {
		if folder := filepath.Dir(link); (foreign || isFolder(folder)) && isUnwritable(folder) {
			return fmt.Sprintf("termp cannot remove the link that starts it at login (%s): it is in a folder you cannot write to (%s); make that folder writable first", link, folder)
		}
	}
	return ""
}

func isBenignSystemctlDisableError(out []byte) bool {
	text := string(out)
	if containsAnyFold(text, "failed to connect to bus") {
		return false
	}
	return containsAnyFold(text,
		"unit "+ServiceName+" not loaded",
		"unit "+ServiceName+" not found",
		"unit "+ServiceName+" could not be found",
		"unit "+ServiceName+" does not exist",
		"unit file "+ServiceName+" does not exist",
		"no such process",
	)
}

func (s linuxService) Disable() (State, error) {
	status := s.Status()
	if status.ForeignTask {
		return status, linuxRefusal(status)
	}
	if status.Orphaned {
		return s.stopOrphan(status)
	}
	path, err := systemdUnitPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		status.Message = blockedBy(path)
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, nameBlocker(path, err)
	}
	if reason := cannotDisable(path, false); reason != "" {
		return status, errors.New("autostart was not turned off; " + reason)
	}
	if out, err := s.runner.Run("systemctl", "--user", "disable", "--now", ServiceName); err != nil {
		return State{Supported: true, Installed: true, Path: path}, fmt.Errorf("systemctl disable failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return s.Status(), nil
}

func (s linuxService) Enable() (State, error) {
	status := s.Status()
	if status.ForeignTask {
		return status, linuxRefusal(status)
	}
	path, err := systemdUnitPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		status.Message, status.Orphaned = blockedBy(path), false // it changes nothing and says only what is in the way
		return status, nil
	} else if err != nil {
		return State{Supported: true, Path: path}, nameBlocker(path, err)
	}
	if out, err := s.runner.Run("systemctl", "--user", "enable", "--now", ServiceName); err != nil {
		return State{Supported: true, Installed: true, Path: path}, fmt.Errorf("systemctl enable failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return s.Status(), nil
}

func (s linuxService) Status() State {
	return s.status(context.Background(), false)
}

// definition is what the unit file and its drop-ins say; systemd is not asked.
func (s linuxService) definition() State {
	path, err := systemdUnitPath()
	if err != nil {
		return State{Supported: true, Loaded: "unknown", Enabled: "unknown"}
	}
	state := State{Supported: true, Path: path, Loaded: "unknown", Enabled: "unknown"}
	if inTheWay := dropInsNotFiles(path); inTheWay != "" {
		state.ForeignTask, state.Unchecked, state.Unreadable = true, true, true
		state.Message = inTheWay
	} else if _, err := os.Stat(path); err == nil {
		state.Message = s.unverified(path)
		state.ForeignTask = state.Message != ""
		state.Installed = !state.ForeignTask
		state.Unremovable = cannotRemove(path, state.ForeignTask) != ""
	} else if errors.Is(err, os.ErrPermission) {
		return unreadableDefinition(state, "systemd unit", err)
	} else if noDefinition(err) {
		state.Blocked = blockedBy(path)
		state.Unremovable = errors.Is(err, syscall.ELOOP) && cannotDisable(path, true) != ""
	}
	return state
}

// status asks systemd about a unit that is not provably termp's own only when live is set.
func (s linuxService) status(ctx context.Context, live bool) State {
	state := s.definition()
	elsewhere := false
	switch {
	case state.Path == "":
	case state.ForeignTask && !live:
		state.Loaded, state.Enabled = "false", "false"
	case notAFile(state.Path) != "", dropInsNotFiles(state.Path) != "":
	default:
		state.Enabled, state.Loaded, elsewhere = s.activationState(ctx)
	}
	if state.Loaded != "active" && state.Loaded != "activating" {
		_, err := os.Stat(state.Path)
		gone := errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) // Uninstall looks for a loop itself
		state.LinkLeft = gone && !elsewhere && len(enablementLinks(state.Path)) > 0
		return state
	}
	// is-enabled has an answer for a unit that systemd finds in another folder; that one is not touched.
	if state.Blocked != "" && state.Enabled == "unknown" {
		state.Orphaned = true
		state.Message = "the systemd unit cannot be reached, but systemd still runs its service; run `termp autostart uninstall` to turn it off; " + state.Blocked
	} else if _, err := os.Stat(state.Path); state.Blocked == "" && errors.Is(err, os.ErrNotExist) && !elsewhere {
		state.Orphaned = true
		state.Message = "the systemd unit is gone, but systemd still runs its service; run `termp autostart uninstall` to turn it off"
	}
	return state
}

// notAFile names what is at the unit path when termp must not make systemd look there (#1031), ""
// otherwise. systemd opens the path, and with a pipe there it waits and serves nobody, so every
// `systemctl --user` call of the user hangs. It has an answer for a folder and for the null device,
// which masks a unit.
func notAFile(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	null, _ := os.Stat(os.DevNull)
	switch mode := info.Mode(); {
	case mode&os.ModeNamedPipe != 0:
		return "a pipe"
	case mode&os.ModeSocket != 0:
		return "a socket"
	case mode&os.ModeDevice != 0 && !os.SameFile(info, null):
		return "a device"
	}
	return ""
}

// dropInsNotFiles names the drop-ins that make systemd wait as a pipe at the unit path does (#1081),
// "" for none. systemd opens the .conf files in termp.service.d, and those in service.d, which apply to
// every service. termp removes no drop-in, so the message says what helps, for a forced command too.
func dropInsNotFiles(unitPath string) string {
	applied, generated := dropInPlaces(unitPath)
	var found []string
	for _, place := range append(applied, generated...) {
		dropIns, _ := systemdDropIns(place) // systemd cannot list it then either
		for _, path := range dropIns {
			if kind := notAFile(path); kind != "" {
				found = append(found, fmt.Sprintf("systemd drop-in %s is %s, not a file", path, kind))
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	them := "it"
	if len(found) > 1 {
		them = "them"
	}
	return fmt.Sprintf("%s, so systemd was not asked about %s; remove %s", strings.Join(found, ", and "), ServiceName, them)
}

// dropInPlaces lists the paths whose ".d" folders hold drop-ins for the unit, its own first: for termp.service
// and for every service, in the folders of systemd's UnitPath that belong to the user (#1108), derived as
// systemd does. Apart are those in the generators' folders, which a daemon-reload empties.
// shortcut: from termp's environment, as the unit path; the manager's may differ, `systemctl --user show -p UnitPath` tells
func dropInPlaces(unitPath string) (applied, generated []string) {
	own, data := filepath.Dir(unitPath), os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		home, _ := os.UserHomeDir()
		data = filepath.Join(home, ".local", "share")
	}
	in := func(folders ...string) (places []string) {
		for _, folder := range folders {
			places = append(places, filepath.Join(folder, ServiceName), filepath.Join(folder, "service"))
		}
		return places
	}
	applied = in(own, own+".control", filepath.Join(data, "systemd", "user"))
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(runtimeDir) {
		run := filepath.Join(runtimeDir, "systemd")
		applied = append(applied, in(filepath.Join(run, "user.control"), filepath.Join(run, "transient"), filepath.Join(run, "user"))...)
		generated = in(filepath.Join(run, "generator.early"), filepath.Join(run, "generator"), filepath.Join(run, "generator.late"))
	}
	return applied, generated
}

// unverified says why the unit at path is not provably termp's own, or "" when it is.
func (s linuxService) unverified(path string) string {
	if kind := notAFile(path); kind != "" {
		return fmt.Sprintf("systemd unit %s is %s, not a file, so systemd was not asked about it", path, kind)
	}
	definition, err := usage.ReadStateFile(path) // never waits on a pipe: status reads this before its time limit
	if err != nil {
		return fmt.Sprintf("systemd unit %s ownership could not be verified because the definition could not be read: %v", path, err)
	}
	target, err := systemdUnitExecutable(definition)
	switch {
	case err != nil:
		return fmt.Sprintf("systemd unit %s ownership could not be verified: %v", path, err)
	case s.executable == "":
		return fmt.Sprintf("systemd unit %s ownership could not be verified because the running termp executable could not be resolved", path)
	case isForeignUnixExecutable(target, s.executable):
		return fmt.Sprintf("systemd unit %s belongs to a different installation: targets %q, running executable is %q", path, target, s.executable)
	}
	if dropIns := s.unverifiedDropIns(path, definition); len(dropIns) > 0 {
		return fmt.Sprintf("systemd unit %s ownership could not be verified %s: %s", path, dropInReason, strings.Join(dropIns, ", "))
	}
	return ""
}

// activationState asks systemd. found: it has a unit of this name, whose state may be a word that reads as
// "unknown" here ("transient", "enabled-runtime"). For none the answer is "not-found", or a sentence in older versions.
func (s linuxService) activationState(ctx context.Context) (enabled, active string, found bool) {
	out, _ := runStatusCommand(ctx, s.runner, "systemctl", "--user", "is-enabled", ServiceName)
	enabled = systemctlState(out, "enabled", "disabled", "static", "masked", "linked")
	words := strings.Fields(string(out))
	found = len(words) == 1 && words[0] != "not-found"
	out, _ = runStatusCommand(ctx, s.runner, "systemctl", "--user", "is-active", ServiceName)
	active = systemctlState(out, "active", "inactive", "failed", "activating", "deactivating")
	return enabled, active, found
}

func systemctlState(out []byte, documented ...string) string {
	state := strings.TrimSpace(string(out))
	for _, candidate := range documented {
		if state == candidate {
			return state
		}
	}
	return "unknown"
}

const dropInReason = "because of drop-in files that may change what it runs"

// linuxRefusal explains a refused action. For drop-ins it names what works, because
// taking the unit over would leave them in place. The advice is not part of the status
// message, which is also shown when systemd cannot be reached.
func linuxRefusal(status State) error {
	if strings.Contains(status.Message, dropInReason) {
		if status.Unremovable {
			return errors.New(status.Message + "; remove them")
		}
		return errors.New(status.Message + "; remove them or run `termp autostart uninstall --force`")
	}
	return unixRefusal(status)
}

// systemdDropIns lists the .conf files beside the unit that systemd loads, in the
// order it applies them, by file name. It leaves out what systemd ignores (v255):
// conf_files_list never lists a hidden name, and unit_load_dropin gets nothing from
// a folder, a dangling link or a link to /dev/null, which masks a drop-in.
// shortcut: dropInPlaces has only the user's own folders, read `systemctl --user cat` if the others matter
func systemdDropIns(unitPath string) ([]string, error) {
	folder := unitPath + ".d"
	entries, err := os.ReadDir(folder)
	// A file in the folder's place, or above it, holds no drop-ins; systemd cannot open it either.
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return nil, err
	}
	null, _ := os.Stat(os.DevNull)
	var paths []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".conf") || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(folder, entry.Name())
		info, err := os.Stat(path)
		if os.IsNotExist(err) || err == nil && (info.IsDir() || os.SameFile(info, null)) {
			continue
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// unverifiedDropIns returns the drop-ins that keep a unit of termp's own from
// provably running only termp, or nothing when the unit stays termp's own.
func (s linuxService) unverifiedDropIns(unitPath string, unit []byte) []string {
	runsTermp := func(files ...[]byte) bool {
		target, err := systemdExecutable(files...)
		return err == nil && !isForeignUnixExecutable(target, s.executable)
	}
	var found []string
	places, _ := dropInPlaces(unitPath)
	for _, place := range places { // each folder must leave termp as the only command by itself (#1122)
		paths, err := systemdDropIns(place)
		if err != nil && place == unitPath { // elsewhere systemd cannot list it either
			found = append(found, place+".d")
		}
		files := [][]byte{unit}
		var suspects []string
		unread := false
		for _, path := range paths {
			content, err := readSystemdDropIn(path)
			if err != nil {
				unread = true
				suspects = append(suspects, path)
				continue
			}
			files = append(files, content)
			if !runsTermp(unit, content) {
				suspects = append(suspects, path)
			}
		}
		// A later drop-in may undo an earlier one.
		if len(suspects) > 0 && (unread || !runsTermp(files...) || sameNameTwice(paths, places)) {
			found = append(found, suspects...)
		}
	}
	return found
}

// sameNameTwice reports whether the name of one of the drop-ins is in two of the folders. systemd then
// applies one of them at most, perhaps not the one that undoes an earlier drop-in (#1122).
func sameNameTwice(paths, places []string) bool {
	for _, path := range paths {
		own, _ := os.Stat(path)
		for _, place := range places {
			other := filepath.Join(place+".d", filepath.Base(path))
			if _, err := os.Lstat(other); err != nil { // a link to the null device counts
				continue
			}
			if info, _ := os.Stat(other); !os.SameFile(own, info) {
				return true
			}
		}
	}
	return false
}

func readSystemdDropIn(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	// Reading a device or pipe could block.
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("unsupported drop-in %s", path)
	}
	return os.ReadFile(path)
}

func systemdUnitExecutable(unit []byte) (string, error) {
	return systemdExecutable(unit)
}

// systemdExecutable returns the executable of the only command systemd would run
// for a unit file followed by its drop-ins. It fails on anything it does not model,
// so that a unit is never taken for termp's own by guesswork (#830).
func systemdExecutable(files ...[]byte) (string, error) {
	if len(files[0]) == 0 {
		return "", fmt.Errorf("the empty file masks the unit")
	}
	var commands []string
	for i, file := range files {
		var err error
		if commands, err = systemdCommands(file, commands, i > 0); err != nil {
			return "", err
		}
	}
	if len(commands) == 0 {
		return "", fmt.Errorf("systemd unit has no ExecStart executable")
	}
	if len(commands) > 1 {
		return "", fmt.Errorf("it runs %d ExecStart commands", len(commands))
	}
	return commands[0], nil
}

// systemdCommands applies one file's ExecStart lines to the executables of the commands
// so far. systemd stops reading a file at a line it refuses (config_parse, v255). For
// the unit file that refuses the whole unit. For a drop-in the lines above stay in
// force and the lines below never apply, so there no ExecStart= is read below a line
// systemd may refuse.
func systemdCommands(file []byte, commands []string, dropIn bool) ([]string, error) {
	lines, err := systemdLogicalLines(string(file))
	if err != nil {
		return nil, err
	}
	section := ""
	mayHaveStopped := false // at a setting above, whose value systemd may refuse
	for _, line := range lines {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// parse_line refuses a header without its "]" or with a character that fails string_is_safe.
			if !strings.HasSuffix(line, "]") || strings.ContainsFunc(line, systemdUnsafe) {
				return nil, fmt.Errorf("invalid section header %q", line)
			}
			section = line[1 : len(line)-1]
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || strings.HasPrefix(line, ".include") {
			return nil, fmt.Errorf("unsupported line %q", line)
		}
		key, value = strings.Trim(key, " \t"), strings.Trim(value, " \t")
		switch {
		case key == "", section != "Unit" && section != "Service" && section != "Install":
			// systemd ignores a line without a key, before any section, or in a section a service does not have.
		case section == "Service" && key == "ExecStart":
			if dropIn && mayHaveStopped {
				return nil, fmt.Errorf("it sets ExecStart= below a setting at which systemd may stop reading the file")
			}
			if value == "" {
				commands = nil
				continue
			}
			executable, err := systemdCommandExecutable(value, dropIn)
			if err != nil {
				return nil, fmt.Errorf("parse systemd ExecStart: %w", err)
			}
			commands = append(commands, executable)
		case section == "Service" && strings.HasPrefix(key, "Exec") && value != "":
			return nil, fmt.Errorf("it sets %s=, which termp does not write", key)
		default:
			mayHaveStopped = true
		}
	}
	return commands, nil
}

// systemdUnsafe reports a character that systemd's string_is_safe refuses.
func systemdUnsafe(r rune) bool {
	return r < ' ' || r == 0x7f || strings.ContainsRune("\"'\\", r)
}

// systemdCommandExecutable reads one ExecStart= value to its end and returns its
// executable. A command line it cannot follow is one systemd may refuse, as is a path
// that can only name a folder. For a drop-in (sure) it must also be one
// config_parse_exec is certain to take: no prefix, and an absolute path that passes
// its other checks. The unit file is spared that, because termp has released units
// whose quoted path systemd refuses; such a unit never starts.
func systemdCommandExecutable(value string, sure bool) (string, error) {
	first, rest, err := systemdFirstWord(value)
	if err != nil {
		return "", err
	}
	path := strings.TrimLeft(first, "-@:+!")
	executable, err := decodeSystemdPercentEscapes(path)
	if err != nil {
		return "", err
	}
	// Every version refuses a path ending in "/"; v256 and later also one whose last name is "." or "..".
	last := executable[strings.LastIndex(executable, "/")+1:]
	if last == "" || last == "." || last == ".." || sure && (path != first || !strings.HasPrefix(executable, "/") ||
		len(executable) >= 4096 || strings.ContainsFunc(executable, systemdUnsafe) ||
		slices.ContainsFunc(strings.Split(executable, "/"), func(name string) bool { return len(name) > 255 })) {
		return "", fmt.Errorf("systemd may refuse the command %q", first)
	}
	for rest = strings.TrimLeft(rest, " \t"); rest != ""; rest = strings.TrimLeft(rest, " \t") {
		if rest[0] == ';' && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
			return "", fmt.Errorf("it runs several commands on one ExecStart line")
		}
		var word string
		if word, rest, err = systemdFirstWord(rest); err != nil {
			return "", err
		}
		if _, err := decodeSystemdPercentEscapes(word); err != nil {
			return "", err
		}
	}
	return executable, nil
}

const systemdLineLimit = 1 << 20 // LONG_LINE_MAX

// systemdLogicalLines drops comments and joins continued lines the way systemd's
// config_parse does: a comment inside a continuation is skipped, and a comment is
// never continued itself.
func systemdLogicalLines(unit string) ([]string, error) {
	unit = strings.ReplaceAll(unit, "\r\n", "\n")
	if strings.ContainsAny(unit, "\r\x00\ufeff") || !utf8.ValidString(unit) {
		return nil, fmt.Errorf("unsupported characters")
	}
	var lines []string
	pending := ""
	for _, raw := range strings.Split(unit, "\n") {
		if len(pending)+len(raw) >= systemdLineLimit {
			return nil, fmt.Errorf("line too long")
		}
		if text := strings.TrimLeft(raw, " \t"); strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";") {
			continue
		}
		line := pending + raw
		if backslashes := len(line) - len(strings.TrimRight(line, `\`)); backslashes%2 == 1 {
			pending = line[:len(line)-1] + " "
			continue
		}
		pending = ""
		lines = append(lines, strings.Trim(line, " \t"))
	}
	return append(lines, strings.Trim(pending, " \t")), nil
}

// systemdFirstWord splits value, which has no surrounding whitespace, after its first word.
func systemdFirstWord(value string) (first, rest string, err error) {
	var word strings.Builder
	var quote byte
	index := 0
	for ; index < len(value); index++ {
		character := value[index]
		if quote == 0 && (character == ' ' || character == '\t') {
			break
		}
		if character == '\'' || character == '"' {
			if quote == 0 {
				quote = character
				continue
			}
			if quote == character {
				quote = 0
				continue
			}
		}
		if character == '\\' {
			index++
			if index >= len(value) {
				return "", "", fmt.Errorf("trailing backslash")
			}
			if !strings.ContainsRune(`\'"`, rune(value[index])) {
				return "", "", fmt.Errorf("unsupported escape sequence \\%c", value[index])
			}
			word.WriteByte(value[index])
			continue
		}
		word.WriteByte(character)
	}
	if quote != 0 {
		return "", "", fmt.Errorf("unterminated quote")
	}
	if word.Len() == 0 {
		return "", "", fmt.Errorf("empty command")
	}
	return word.String(), value[index:], nil
}

func decodeSystemdPercentEscapes(value string) (string, error) {
	var decoded strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] != '%' {
			decoded.WriteByte(value[index])
			continue
		}
		if index+1 >= len(value) || value[index+1] != '%' {
			return "", fmt.Errorf("systemd executable uses a dynamic specifier")
		}
		decoded.WriteByte('%')
		index++
	}
	return decoded.String(), nil
}
