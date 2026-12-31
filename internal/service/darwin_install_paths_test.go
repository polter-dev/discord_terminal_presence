package service

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// plistHolds says whether XML 1.0 has every character of exe, so a plist can hold it.
func plistHolds(exe string) bool {
	return utf8.ValidString(exe) && !strings.ContainsFunc(exe, func(r rune) bool {
		return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff
	})
}

// #968: the plist writer puts U+FFFD where XML has no such character, and install reported
// success for a plist that names another program.
func TestDarwinInstallRefusesPathPlistCannotHold(t *testing.T) {
	parts := []string{
		"\x80", "\xbf", "\xff", "\xc3", "\xe6\x97", "\xf0\x9f\x99", // lone or cut short
		"\xc0\xaf", "\xe0\x80\xaf", // overlong
		"\xed\xa0\x80", "\xed\xbf\xbf", // surrogates
		"\xf4\x90\x80\x80", // beyond Unicode
		"\ufffd", "\ufffe", "\uffff", "\ufdd0", "\U0001fffe", "'", `"`, `\`, "&<>", " ", "é", "日本", "🙂",
	}
	for r := rune(0); r < 0xa0; r++ { // C0, ASCII, DEL and C1
		parts = append(parts, string(r))
	}
	refused := 0
	for _, part := range parts {
		for _, exe := range []string{"/opt/a" + part + "b/termp", "/opt/termp" + part} {
			for action, install := range map[string]func(Manager, string, bool) (State, error){
				"install": Manager.Install, "install definition": Manager.InstallDefinition,
			} {
				for _, force := range []bool{false, true} {
					home := fakeHome(t)
					runner := &launchdRunner{}
					state, err := install(Manager{GOOS: "darwin", Runner: runner, Executable: exe}, exe, force)
					path, _ := launchAgentPath()
					plist, readErr := os.ReadFile(path)
					if plistHolds(exe) {
						want, _ := BuildLaunchAgentPlist(exe)
						if err != nil || !state.Installed || state.ForeignTask || readErr != nil || string(plist) != string(want) {
							t.Errorf("%s of %q, force=%t: state = %+v, error = %v, plist = %q; want termp's own plist %q", action, exe, force, state, err, plist, want)
						}
						continue
					}
					refused++
					if err == nil {
						target, _ := launchAgentExecutable(plist)
						t.Errorf("%s of %q, force=%t: no error, and the plist names %q", action, exe, force, target)
						continue
					}
					if !strings.Contains(err.Error(), fmt.Sprintf("cannot install autostart from %q: ", exe)) || !plistHolds(err.Error()) || strings.Contains(err.Error(), "\n") {
						t.Errorf("%s of %q: error = %q, want a printable refusal that names the path", action, exe, err)
					}
					if entries, _ := os.ReadDir(home); len(entries) != 0 || len(runner.calls) != 0 || state.Installed {
						t.Errorf("%s of %q: wrote %v, launchctl calls = %q, state = %+v; want nothing done", action, exe, entries, runner.calls, state)
					}
				}
			}
		}
	}
	if want := (29 + 10 + 1 + 2) * 2 * 4; refused != want {
		t.Errorf("%d installs refused, want %d", refused, want)
	}
}

// Every other path is taken, and read back unchanged by the ownership check.
func TestDarwinInstallTakesWhatPlistHolds(t *testing.T) {
	fakeHome(t)
	path, err := launchAgentPath()
	if err != nil {
		t.Fatal(err)
	}
	// An install stops at a folder here, after it took the path, so nothing is written.
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	random := rand.New(rand.NewSource(968))
	taken, refused := 0, 0
	for i := 0; i < 40000; i++ {
		exe := generatedInstallPath(random)
		if i%1000 == 0 {
			exe = strings.Repeat("/very long 日本 🙂 & <name>", 200) + exe
		}
		manager := Manager{GOOS: "darwin", Runner: &launchdRunner{}, Executable: exe}
		_, err := manager.InstallDefinition(exe, true)
		if !plistHolds(exe) {
			refused++
			if !errors.Is(err, ErrRefusedPath) {
				t.Fatalf("%q: error = %v, but a plist cannot hold it", exe, err)
			}
			continue
		}
		taken++
		if err == nil || errors.Is(err, ErrRefusedPath) || !strings.Contains(err.Error(), "it is a folder") {
			t.Fatalf("%q: error = %v, want the path taken", exe, err)
		}
		// The reader trims the ends, so a last character keeps white space before it.
		plist, _ := BuildLaunchAgentPlist(exe + "|")
		if got, err := launchAgentExecutable(plist); err != nil || got != exe+"|" {
			t.Fatalf("%q reads back as %q, %v", exe+"|", got, err)
		}
	}
	t.Logf("%d paths taken, %d refused", taken, refused)
	if taken < 20000 || refused < 3000 {
		t.Errorf("%d paths taken and %d refused, want more of both", taken, refused)
	}
}

// What is on disk and loaded stays as it is when a path is refused. A plist that an earlier
// termp wrote for such a path names another program, so it is foreign and takes --force to
// remove, as before.
func TestDarwinRefusedPathLeavesDefinitionAlone(t *testing.T) {
	const exe = "/opt/a\x01b/termp"
	for name, target := range map[string]string{"written for this path": exe, "of another termp": "/opt/other/termp"} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/force=%t", name, force), func(t *testing.T) {
				fakeHome(t)
				content, err := BuildLaunchAgentPlist(target)
				if err != nil {
					t.Fatal(err)
				}
				path := writeDefinition(t, "darwin", string(content))
				runner := &launchdRunner{loaded: true}
				manager := Manager{GOOS: "darwin", Runner: runner, Executable: exe}
				for _, install := range []func(string, bool) (State, error){manager.Install, manager.InstallDefinition} {
					if _, err := install(exe, force); err == nil || !strings.Contains(err.Error(), "cannot install autostart from") {
						t.Errorf("error = %v, want the path refused", err)
					}
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != string(content) || len(runner.calls) != 0 {
					t.Errorf("plist = %q, %v, launchctl calls = %q; want all as it was", got, err, runner.calls)
				}
				for action, act := range map[string]func() (State, error){
					"enable": manager.Enable, "disable": manager.Disable,
					"uninstall": func() (State, error) { return manager.Uninstall(false) },
				} {
					if state, err := act(); err == nil || !state.ForeignTask || !strings.Contains(err.Error(), "--force") || !plistHolds(err.Error()) {
						t.Errorf("%s: state = %+v, error = %v; want a printable refusal that names --force", action, state, err)
					}
				}
				if state := manager.StatusContext(t.Context()); !state.ForeignTask || state.Loaded != "true" || !plistHolds(state.Message) {
					t.Errorf("StatusContext() = %+v, want a loaded foreign job", state)
				}
				if _, err := manager.Uninstall(true); err != nil || runner.loaded {
					t.Errorf("forced uninstall: %v, job loaded = %t", err, runner.loaded)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("plist still there: %v", err)
				}
			})
		}
	}
}

// The plist that only tells launchctl the label may name any program, so a termp in such a
// folder can still turn off the job of a deleted plist (#1012).
func TestDarwinRefusedPathStillTurnsTheJobOff(t *testing.T) {
	runner := &launchdRunner{loaded: true}
	manager, _, _ := deletedPlist(t, runner)
	manager.Executable = "/opt/a\x01b/termp"
	if state, err := manager.Uninstall(false); err != nil || runner.loaded || !state.Orphaned {
		t.Errorf("state = %+v, error = %v, job loaded = %t; want it gone", state, err, runner.loaded)
	}
}
