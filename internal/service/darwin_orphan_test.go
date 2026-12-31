package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// launchdRunner answers like the real launchctl, as measured on a macOS runner (#1012).
type launchdRunner struct {
	calls     []string
	loaded    bool
	stuck     bool // no command unloads the job
	slow      int  // queries that still find the job after it was unloaded
	silent    bool // print does not say whether the job is loaded
	noDomain  bool // nobody is logged in at the screen
	gui0      bool // print answers as it does for gui/0
	root      bool // termp runs as root
	loadFails bool // bootstrap fails and load does nothing, exit 0
}

func (r *launchdRunner) Run(_ string, args ...string) ([]byte, error) {
	last := args[len(args)-1]
	call := args[0]
	if strings.HasSuffix(last, ".plist") && filepath.Base(last) != Label+".plist" {
		call += " temporary plist"
	}
	r.calls = append(r.calls, call)
	_, statErr := os.Stat(last)
	switch args[0] {
	case "print":
		switch {
		case r.noDomain:
			return []byte("Bad request.\nCould not find domain for user gui: 501"), errors.New("exit status 112")
		case r.gui0:
			return []byte("Could not print domain: 125: Domain does not support specified action"), errors.New("exit status 125")
		case r.silent:
			return []byte("Operation not permitted"), errors.New("exit status 1")
		case r.loaded:
			return []byte("state = running"), nil
		case r.slow > 0:
			r.slow--
			return []byte("state = SIGTERMed"), nil
		}
		return []byte(`Could not find service "` + Label + `" in domain for user gui: 501`), errors.New("exit status 113")
	case "bootout":
		if r.stuck || statErr != nil {
			return []byte("Boot-out failed: 5: Input/output error"), errors.New("exit status 5")
		}
		r.loaded = false
	case "unload":
		if r.stuck || statErr != nil {
			return []byte("Unload failed: 5: Input/output error"), nil
		}
		r.loaded = false
	case "bootstrap":
		if r.loadFails || r.loaded || statErr != nil {
			return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
		}
		r.loaded = true
	case "load":
		return []byte("Load failed: 5: Input/output error"), nil
	}
	return nil, nil
}

// deletedPlist is a home without a plist and with an empty temporary folder.
func deletedPlist(t *testing.T, runner *launchdRunner) (manager Manager, path, temp string) {
	t.Helper()
	temp = t.TempDir()
	path = filepath.Join(fakeHome(t), "Library", "LaunchAgents", Label+".plist")
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	uid := CurrentUID
	CurrentUID = func() string {
		if runner.root {
			return "0"
		}
		return "501"
	}
	t.Cleanup(func() { CurrentUID = uid })
	oldPolls, oldPoll := orphanUnloadPolls, orphanUnloadPoll
	orphanUnloadPolls, orphanUnloadPoll = 3, time.Millisecond
	t.Cleanup(func() { orphanUnloadPolls, orphanUnloadPoll = oldPolls, oldPoll })
	return Manager{GOOS: "darwin", Runner: runner, Executable: "/opt/termp/bin/termp"}, path, temp
}

// #1012: with the plist deleted by hand, these returned success without a launchctl call.
func TestDarwinDeletedPlistTurnsTheJobOff(t *testing.T) {
	unloaded := []string{"print", "bootout temporary plist", "print"}
	failed := []string{"print", "bootout temporary plist", "unload temporary plist", "print"}
	for name, launchd := range map[string]struct {
		runner launchdRunner
		calls  []string
		err    string
	}{
		"loaded":                {launchdRunner{loaded: true}, unloaded, ""},
		"loaded, slow to end":   {launchdRunner{loaded: true, slow: 2}, append(slices.Clone(unloaded), "print", "print"), ""},
		"loaded, never unloads": {launchdRunner{loaded: true, stuck: true}, append(slices.Clone(failed), "print", "print", "print"), "is still loaded although its plist is gone"},
		"launchd does not say":  {launchdRunner{loaded: true, stuck: true, silent: true}, failed, "may still be loaded (launchd did not say)"},
		"not loaded":            {launchdRunner{}, []string{"print"}, ""},
		"no login domain":       {launchdRunner{noDomain: true}, []string{"print"}, ""},
		"sudo, gui/0":           {launchdRunner{gui0: true, root: true}, []string{"print"}, ""},
		"gui/0 answer, no sudo": {launchdRunner{gui0: true, stuck: true}, failed, "may still be loaded (launchd did not say)"},
		"sudo, other failure":   {launchdRunner{silent: true, stuck: true, root: true}, failed, "may still be loaded (launchd did not say)"},
	} {
		for action, act := range map[string]func(Manager) (State, error){
			"uninstall":         func(m Manager) (State, error) { return m.Uninstall(false) },
			"uninstall --force": func(m Manager) (State, error) { return m.Uninstall(true) },
			"disable":           Manager.Disable,
		} {
			t.Run(name+"/"+action, func(t *testing.T) {
				runner := launchd.runner
				manager, _, temp := deletedPlist(t, &runner)
				state, err := act(manager)
				if launchd.err == "" && (err != nil || runner.loaded || state.Loaded != "false") {
					t.Errorf("state = %+v, error = %v, job loaded = %t; want it gone", state, err, runner.loaded)
				}
				advice := "; run `launchctl bootout gui/501/" + Label + "`, then run this command again"
				if runner.root {
					advice = "; run this command again"
				}
				if launchd.err != "" && (err == nil || !strings.Contains(err.Error(), launchd.err) || !strings.Contains(err.Error(), "may start again"+advice) || strings.Contains(err.Error(), "gui/0")) {
					t.Errorf("error = %v, want one with %q and %q", err, launchd.err, advice)
				}
				if want := launchd.runner.loaded && launchd.err == ""; state.Orphaned != want || state.Installed || state.ForeignTask {
					t.Errorf("state = %+v, want Orphaned = %t and no definition", state, want)
				}
				if !slices.Equal(runner.calls, launchd.calls) {
					t.Errorf("launchctl calls = %q, want %q", runner.calls, launchd.calls)
				}
				if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
					t.Errorf("temporary folder holds %v, %v; want nothing", left, err)
				}
			})
		}
	}
}

func TestDarwinDeletedPlistInstallReplacesTheJob(t *testing.T) {
	for name, launchd := range map[string]struct {
		runner launchdRunner
		calls  []string
		err    string
	}{
		"loaded": {launchdRunner{loaded: true},
			[]string{"print", "bootout temporary plist", "print", "bootout", "unload", "bootstrap", "print"}, ""},
		"never unloads": {launchdRunner{loaded: true, stuck: true},
			[]string{"print", "bootout temporary plist", "unload temporary plist", "print", "print", "print", "print"}, "is still loaded although its plist is gone"},
		"new job does not load": {launchdRunner{loaded: true, loadFails: true},
			[]string{"print", "bootout temporary plist", "print", "bootout", "unload", "bootstrap", "load", "print", "bootout"}, "launchd did not load the new job"},
		"not loaded": {launchdRunner{}, []string{"print", "bootout", "unload", "bootstrap", "print"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			runner := launchd.runner
			manager, path, _ := deletedPlist(t, &runner)
			state, err := manager.Install(manager.Executable, false)
			_, statErr := os.Stat(path)
			if launchd.err == "" && (err != nil || !state.Installed || state.Loaded != "true" || state.Orphaned || statErr != nil) {
				t.Errorf("state = %+v, error = %v, plist: %v; want it installed", state, err, statErr)
			}
			if launchd.err != "" && (err == nil || !strings.Contains(err.Error(), launchd.err) || !os.IsNotExist(statErr)) {
				t.Errorf("error = %v, plist: %v; want one with %q and no plist", err, statErr, launchd.err)
			}
			if !slices.Equal(runner.calls, launchd.calls) {
				t.Errorf("launchctl calls = %q, want %q", runner.calls, launchd.calls)
			}
		})
	}
}

func TestDarwinDeletedPlistStateAsksLaunchd(t *testing.T) {
	for name, launchd := range map[string]struct {
		runner launchdRunner
		loaded string
	}{
		"loaded":               {launchdRunner{loaded: true}, "true"},
		"not loaded":           {launchdRunner{}, "false"},
		"no login domain":      {launchdRunner{noDomain: true}, "false"},
		"sudo, gui/0":          {launchdRunner{gui0: true, root: true}, "false"},
		"gui/0, no sudo":       {launchdRunner{gui0: true}, "unknown"},
		"launchd does not say": {launchdRunner{silent: true}, "unknown"},
	} {
		for query, ask := range map[string]func(Manager) (State, error){
			"status": func(m Manager) (State, error) { return m.StatusContext(context.Background()), nil },
			"enable": Manager.Enable,
		} {
			t.Run(name+"/"+query, func(t *testing.T) {
				runner := launchd.runner
				manager, _, _ := deletedPlist(t, &runner)
				state, err := ask(manager)
				orphaned := launchd.loaded == "true"
				if err != nil || state.Installed || state.Loaded != launchd.loaded || state.Orphaned != orphaned ||
					strings.Contains(state.Message, "`termp autostart uninstall`") != orphaned {
					t.Errorf("state = %+v, error = %v; want Loaded %q, Orphaned %t", state, err, launchd.loaded, orphaned)
				}
				if !slices.Equal(runner.calls, []string{"print"}) {
					t.Errorf("launchctl calls = %q, want one query", runner.calls)
				}
				if state := manager.DefinitionState(); state.Loaded != "unknown" {
					t.Errorf("DefinitionState() = %+v, want Loaded unknown: launchd was not asked", state)
				}
			})
		}
	}
}
