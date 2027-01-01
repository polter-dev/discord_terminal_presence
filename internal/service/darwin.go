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
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/usage"
)

// How long launchd may take to end a job without a plist.
var (
	orphanUnloadPolls = 25
	orphanUnloadPoll  = 200 * time.Millisecond
)

const orphanMessage = "the launchd plist is gone, but launchd still has its job loaded and restarts the daemon; run `termp autostart uninstall` to remove the job"

type darwinService struct {
	runner     Runner
	executable string
	uid        string
}

func (s darwinService) Install(exe string, force bool) (State, error) {
	return s.install(exe, true, force)
}

func (s darwinService) install(exe string, launch, force bool) (State, error) {
	content, err := launchAgentInstallPlist(exe)
	if err != nil {
		return State{Supported: true}, err
	}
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
		return State{Supported: true, Path: path}, nameBlocker(path, err)
	}
	previous, err := snapshotDefinition(path)
	if err != nil {
		return State{Supported: true, Path: path}, nameBlocker(path, fmt.Errorf("snapshot launch agent definition: %w", err))
	}
	replacesOrphan := launch && !previous.exists && s.orphanState(context.Background()) == "true"
	if replacesOrphan {
		if err := s.unloadOrphan(); err != nil {
			return State{Supported: true, Path: path}, fmt.Errorf("cannot install launch agent before unloading the existing job: %w", err)
		}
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
	state := s.Status()
	if replacesOrphan && state.Loaded != "true" {
		return s.installFailure(path, previous, status.Loaded, errors.New("launchd did not load the new job"), false)
	}
	return state, nil
}

// launchAgentInstallPlist builds the plist that runs exe, or refuses a path that does not read
// back unchanged: the writer puts U+FFFD where XML 1.0 has no such character (#968).
func launchAgentInstallPlist(exe string) ([]byte, error) {
	plist, err := BuildLaunchAgentPlist(exe)
	if err != nil {
		return nil, err
	}
	if target, err := launchAgentExecutable(plist); err != nil || target != exe {
		return nil, fmt.Errorf("%w %q: a launchd plist cannot hold a path that contains a control character or is not plain UTF-8 text; move termp to another folder and install autostart from there", ErrRefusedPath, exe)
	}
	return plist, nil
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
			s.domainUID(),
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
	if status.ForeignTask && (!force || status.Unreadable) {
		return status, unixRefusal(status)
	}
	path, err := launchAgentPath()
	if err != nil {
		return State{Supported: true}, err
	}
	if _, err := os.Stat(path); noDefinition(err) {
		status.Message = ""
		if errors.Is(err, syscall.ELOOP) {
			status.Message = blockedBy(path) // the link is the user's own and stays (#1084)
		}
		return s.removeOrphan(status)
	} else if err != nil {
		return State{Supported: true, Path: path}, err
	}
	if err := removalRefusal(status, path); err != nil {
		return status, err
	}
	unload := s.unload
	if !opens(path, os.O_RDONLY) {
		unload = s.unloadUnreadable
	}
	if err := unload(path); err != nil {
		return State{Supported: true, Installed: true, Path: path}, fmt.Errorf("%w; service definition kept at %s so uninstall can be retried", err, path)
	}
	if err := os.Remove(path); err != nil && isFolder(path) {
		return folderLeftBehind(path, err), nil
	} else if err != nil && !os.IsNotExist(err) {
		return State{Supported: true, Path: path}, removedTooLate(err)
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
	if _, err := os.Stat(path); noDefinition(err) {
		status.Message = blockedBy(path)
		return s.removeOrphan(status)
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
	if _, err := os.Stat(path); noDefinition(err) {
		if errors.Is(err, os.ErrNotExist) {
			status = s.status(context.Background(), true) // Status has asked launchd only for a blocked path
		}
		if !status.Orphaned {
			status.Message = blockedBy(path)
		}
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

// definition is what the plist says; launchd is not asked. It may still run the job of a
// plist that is gone, so Loaded is "unknown" without one too (#1012).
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
		state.Unremovable = cannotRemove(path, state.ForeignTask) != ""
	} else if errors.Is(err, os.ErrPermission) {
		return unreadableDefinition(state, "launchd plist", err)
	}
	return state
}

// status asks launchd about a plist that is gone or not provably termp's own only when live is set.
func (s darwinService) status(ctx context.Context, live bool) State {
	state := s.definition()
	_, err := os.Stat(state.Path)
	missing := os.IsNotExist(err)
	switch {
	case state.Path == "":
	case missing && !live:
		state.Loaded = "false"
	case state.ForeignTask && !live:
		state.Loaded, state.Enabled = "false", "false"
	case missing:
		state.Loaded = s.orphanState(ctx)
	default:
		state.Loaded = s.loadedState(ctx)
	}
	if noDefinition(err) && state.Loaded == "true" {
		state.Orphaned = true
		state.Message = orphanMessage + ", or `termp autostart install` to set autostart up again"
		if blocked := blockedBy(state.Path); blocked != "" { // an install cannot work there (#1055)
			state.Message = orphanMessage + "; " + blocked
		}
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
	case isForeignUnixExecutable(target, s.executable):
		return fmt.Sprintf("launchd plist %s belongs to a different installation: targets %q, running executable is %q", path, strings.ReplaceAll(target, "\x00", ""), s.executable) // without the mark of launchAgentText
	}
	return ""
}

// domainUID is the uid in launchd's gui/<uid>.
func (s darwinService) domainUID() string {
	if s.uid != "" {
		return s.uid
	}
	return currentUID()
}

func (s darwinService) loadedState(ctx context.Context) string {
	state, _ := s.askLaunchd(ctx)
	return state
}

// orphanState is loadedState without a plist. Over ssh with nobody logged in there is no gui
// domain, and so no job in it either; any other failure stays "unknown" (#1012).
func (s darwinService) orphanState(ctx context.Context) string {
	state, out := s.askLaunchd(ctx)
	if state == "unknown" && containsAnyFold(string(out), "could not find domain") {
		return "false"
	}
	// Only for root: gui/0 cannot hold the job (exit 125), so sudo acts as if no job is loaded (#1027).
	if state == "unknown" && s.domainUID() == "0" && containsAnyFold(string(out), "125: domain does not support specified action") {
		return "false"
	}
	return state
}

func (s darwinService) askLaunchd(ctx context.Context) (string, []byte) {
	out, err := runStatusCommand(ctx, s.runner, "launchctl", "print", "gui/"+s.domainUID()+"/"+Label)
	switch {
	case err == nil:
		return "true", out
	case isLaunchctlServiceNotFoundError(out):
		return "false", out
	default:
		return "unknown", out
	}
}

func (s darwinService) load(path string) error {
	domain := "gui/" + s.domainUID()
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
	domain := "gui/" + s.domainUID()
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

// removeOrphan turns off a job that launchd still has although its plist is gone (#1012). It
// needs no --force: the label is termp's own, and no definition is lost.
func (s darwinService) removeOrphan(status State) (State, error) {
	status.Loaded = s.orphanState(context.Background())
	if status.Loaded == "false" {
		return status, nil
	}
	if err := s.unloadOrphan(); err != nil {
		return status, err
	}
	status.Loaded, status.Orphaned = "false", true
	return status, nil
}

// unloadOrphan believes only launchd: `launchctl unload` exits 0 with the job still loaded.
func (s darwinService) unloadOrphan() error {
	cause := s.unloadUnreadable("")
	loaded := s.orphanState(context.Background())
	for try := 0; loaded == "true" && try < orphanUnloadPolls; try++ {
		time.Sleep(orphanUnloadPoll) // a job may take a moment to end
		loaded = s.orphanState(context.Background())
	}
	if loaded == "false" {
		return nil
	}
	state := "is still loaded"
	if loaded != "true" {
		state = "may still be loaded (launchd did not say)"
	}
	advice := fmt.Sprintf("run `launchctl bootout gui/%s/%s`, then run this command again", s.domainUID(), Label)
	if s.domainUID() == "0" {
		advice = "run this command again" // under sudo the job is not in gui/0
	}
	err := fmt.Errorf("the launchd job %s %s although its plist is gone, so the daemon may start again; %s", Label, state, advice)
	if cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// unloadUnreadable unloads the job when launchctl cannot be given the plist at its path: it
// waits on a pipe forever (#939), and fails without the file (#1012). launchctl finds the job by
// the label, so any plist with it will do. `bootout <domain>/<label>` needs none, but the stop
// after it failed in 12 of 80 runs; the cause is not confirmed.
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
// are skipped, because an environment variable may also be called Program. White space
// in keys and values stays, as in Apple's parser: it is part of the name (#1044). Like that
// parser it reads one plist, or one bare dict. That parser ignores what follows; here anything but
// white space and comments is an error, because launchd refuses such a file (#1053). So is
// what mayPrecedePlist refuses before the plist.
func launchAgentExecutable(plist []byte) (string, error) {
	plist = bytes.TrimPrefix(plist, []byte("\ufeff"))
	decoder := xml.NewDecoder(bytes.NewReader(plist))
	var root, key, program, argument string
	otherBefore, inJob, afterJob, ended, valueDue := false, false, false, false, false
	for {
		from := decoder.InputOffset()
		token, err := launchAgentToken(plist, decoder, root == "" || ended) // the checks below say more there
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse launchd plist: %w", err)
		}
		if root == "" && !mayPrecedePlist(token, plist[from:decoder.InputOffset()]) {
			otherBefore = true
		}
		text, _ := token.(xml.CharData)
		if ended {
			if _, isComment := token.(xml.Comment); !isComment && (text == nil || len(bytes.Trim(text, " \t\r\n")) != 0) {
				return "", fmt.Errorf("launchd plist is followed by something else")
			}
			continue
		}
		start, isStart := token.(xml.StartElement)
		end, isEnd := token.(xml.EndElement)
		if valueDue && (isEnd || start.Name.Local == "key") {
			return "", fmt.Errorf("launchd plist has a key without a value")
		}
		if isEnd {
			ended = end.Name.Local == root
			if end.Name.Local == "dict" {
				afterJob = true
			}
		}
		if !isStart {
			continue
		}
		name := start.Name.Local
		switch {
		case otherBefore:
			return "", fmt.Errorf("launchd plist is preceded by something else")
		case root == "" && (name == "plist" || name == "dict"):
			root, inJob = name, name == "dict"
		case name == "dict" && !inJob:
			inJob = true
		case !inJob || afterJob || name == "plist":
			return "", fmt.Errorf("launchd plist is not a single dict")
		case name == "key":
			if key, err = launchAgentText(plist, decoder, start); err != nil {
				return "", fmt.Errorf("parse launchd plist key: %w", err)
			}
			if key == "ProgramArguments" {
				if argument, err = launchAgentFirstProgramArgument(plist, decoder); err != nil {
					return "", err
				}
			}
		case key == "Program" && name != "string":
			return "", fmt.Errorf("launchd Program is not a string")
		case key == "Program":
			if program, err = launchAgentText(plist, decoder, start); err != nil {
				return "", fmt.Errorf("parse launchd Program: %w", err)
			}
			if program == "" {
				return "", fmt.Errorf("launchd Program is empty")
			}
		default:
			if _, err := launchAgentText(plist, decoder, start); err != nil {
				return "", fmt.Errorf("parse launchd plist: %w", err)
			}
		}
		valueDue = name == "key" && key != "ProgramArguments" // whose value is read with the key
	}
	if program != "" {
		return program, nil
	}
	if argument == "" {
		return "", fmt.Errorf("launchd plist has no Program or ProgramArguments executable")
	}
	return argument, nil
}

// mayPrecedePlist reports whether token, written as raw in the file, may stand before the plist.
// Apple's parser takes a file with other text there as an old-style plist, or rejects it (#1079). It ends
// an empty comment at the next "-->" and a DOCTYPE at the first ">", rejects a DOCTYPE with a "[", and
// decodes the file as the first encoding="..." says, also where Go's decoder ignores it (#1090).
func mayPrecedePlist(token xml.Token, raw []byte) bool {
	switch token := token.(type) {
	case xml.CharData:
		return len(bytes.Trim(raw, " \t\r\n")) == 0
	case xml.Comment:
		return len(token) != 0
	case xml.Directive:
		return bytes.HasPrefix(raw, []byte("<!DOCTYPE")) && !bytes.ContainsAny(raw[1:len(raw)-1], "<>[")
	case xml.ProcInst:
		_, encoding, found := bytes.Cut(raw, []byte("encoding="))
		encoding = bytes.ToLower(encoding)
		return !found || bytes.HasPrefix(encoding, []byte(`"utf-8"`)) || bytes.HasPrefix(encoding, []byte(`'utf-8'`))
	}
	return true
}

// launchAgentToken returns the next token. Apple's parser ends a tag at the first ">", also in an
// attribute's quotes, so it reads on elsewhere than Go's decoder after a tag that holds another (#1102).
// It rejects a file with an element that no plist has or, where textAllowed is false, with text or a
// declaration (#1115).
func launchAgentToken(plist []byte, decoder *xml.Decoder, textAllowed bool) (xml.Token, error) {
	from := decoder.InputOffset()
	token, err := decoder.Token()
	raw := plist[from:decoder.InputOffset()]
	switch token.(type) {
	case xml.StartElement:
		if bytes.IndexByte(raw[:len(raw)-1], '>') >= 0 {
			return nil, fmt.Errorf("a tag holds a > in an attribute")
		}
		switch string(raw[1 : 1+bytes.IndexAny(raw[1:], " \t\r\n/>")]) { // with its prefix
		case "plist", "dict", "array", "key", "string", "data", "date", "integer", "real", "true", "false":
		default:
			return nil, fmt.Errorf("an unknown element")
		}
	case xml.CharData, xml.Directive:
		if !textAllowed && len(bytes.Trim(raw, " \t\r\n")) != 0 {
			return nil, fmt.Errorf("text or a declaration between elements")
		}
	}
	return token, err
}

// launchAgentText reads the element that start opened to its end and returns its own text. As in
// Apple's parser, only an array or a dict may hold a comment or another element (#1053).
func launchAgentText(plist []byte, decoder *xml.Decoder, start xml.StartElement) (string, error) {
	var text []byte
	isContainer := func(e xml.StartElement) bool { return e.Name.Local == "array" || e.Name.Local == "dict" }
	container := isContainer(start) // whether the innermost open element is one
	for depth := 1; ; {
		from := decoder.InputOffset()
		token, err := launchAgentToken(plist, decoder, !container)
		if err != nil {
			return "", err
		}
		switch element := token.(type) {
		case xml.CharData:
			if depth == 1 {
				raw := plist[from:decoder.InputOffset()]
				if bytes.ContainsRune(raw, '\r') {
					// The decoder turns a raw carriage return into a line feed; Apple's parser keeps it.
					// A NUL is in no path, so such a value is never taken for termp's own.
					text = append(text, 0)
					if cdata, ok := bytes.CutPrefix(raw, []byte("<![CDATA[")); ok {
						element = bytes.TrimSuffix(cdata, []byte("]]>"))
					} else if token, err := xml.NewDecoder(bytes.NewReader(bytes.ReplaceAll(raw, []byte("\r"), []byte("&#13;")))).Token(); err == nil {
						element = token.(xml.CharData)
					}
				}
				text = append(text, element...)
			}
		case xml.EndElement:
			if depth--; depth == 0 {
				return string(text), nil
			}
			container = true // or it could not have held the child that ends here
		default:
			if !container {
				return "", fmt.Errorf("a value holds a comment or an element")
			}
			if child, ok := element.(xml.StartElement); ok {
				depth++
				container = isContainer(child)
			}
		}
	}
}

func launchAgentFirstProgramArgument(plist []byte, decoder *xml.Decoder) (string, error) {
	for {
		token, err := launchAgentToken(plist, decoder, false)
		if err != nil {
			return "", fmt.Errorf("parse launchd ProgramArguments: %w", err)
		}
		if _, ok := token.(xml.EndElement); ok {
			return "", fmt.Errorf("launchd ProgramArguments has no value")
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != "array" {
			return "", fmt.Errorf("launchd ProgramArguments is not an array")
		}
		for executable := ""; ; {
			token, err := launchAgentToken(plist, decoder, false)
			if err != nil {
				return "", fmt.Errorf("parse launchd ProgramArguments array: %w", err)
			}
			switch element := token.(type) {
			case xml.StartElement:
				value, err := launchAgentText(plist, decoder, element)
				switch {
				case err != nil:
					return "", fmt.Errorf("parse launchd ProgramArguments array: %w", err)
				case element.Name.Local != "string":
					return "", fmt.Errorf("launchd ProgramArguments holds something other than a string")
				case executable != "": // only the first value counts
				case value == "":
					return "", fmt.Errorf("launchd ProgramArguments executable is empty")
				default:
					executable = value
				}
			case xml.EndElement:
				if executable == "" {
					return "", fmt.Errorf("launchd ProgramArguments is empty")
				}
				return executable, nil
			}
		}
	}
}
