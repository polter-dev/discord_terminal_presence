//go:build unix

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
)

var removingCommands = []string{
	"autostart uninstall", "autostart uninstall --force", "uninstall --all", "uninstall --all --force",
	"setup, start at login on -> off", "setup, start at login off -> off",
}

// enabledIn is build with the unit linked in each of these folders beside it. In `disable`, systemd
// removes the links as measured on 249, 255 and 259 (#1094): with a folder it cannot write to it still
// removes the links in the others, then fails before it stops the daemon. It does not look into a
// folder that is itself a link.
func enabledIn(build func(*testing.T, *matrixEnv), folders ...string) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		unit := service.Manager{GOOS: "linux"}.DefinitionState().Path
		for _, folder := range folders {
			folder = filepath.Join(filepath.Dir(unit), folder)
			if err := errors.Join(os.MkdirAll(folder, 0o755), os.Symlink(unit, filepath.Join(folder, service.ServiceName))); err != nil {
				t.Fatal(err)
			}
		}
		answer, stopped := env.runner.answer, false
		env.runner.answer = func(call string) (string, error) {
			stopped = stopped || strings.Contains(call, " stop ")
			if stopped && strings.Contains(call, " is-active ") {
				return "inactive\n", matrixExit(3)
			}
			if strings.Contains(call, " disable ") {
				denied := false
				for _, link := range unitLinks(t, env) {
					if info, err := os.Lstat(filepath.Dir(link)); err != nil || !info.IsDir() {
						continue
					}
					denied = errors.Is(os.Remove(link), os.ErrPermission) || denied
				}
				if denied {
					return "Failed to disable unit: Access denied\n", matrixExit(1)
				}
			}
			return answer(call)
		}
	}
}

// outside is build with the folder default.target.wants moved elsewhere and linked from its place.
func outside(build func(*testing.T, *matrixEnv)) func(*testing.T, *matrixEnv) {
	return func(t *testing.T, env *matrixEnv) {
		build(t, env)
		wants, real := wantsFolder("default.target.wants"), filepath.Join(env.home, "dotfiles")
		if err := errors.Join(os.Rename(wants, real), os.Symlink(real, wants)); err != nil {
			t.Fatal(err)
		}
	}
}

func wantsFolder(name string) string {
	return filepath.Join(filepath.Dir(service.Manager{GOOS: "linux"}.DefinitionState().Path), name)
}

func unitLinks(t *testing.T, env *matrixEnv) []string {
	t.Helper()
	links, err := fs.Glob(os.DirFS(wantsFolder("")), "*.*/"+service.ServiceName) // the home folder may hold a "["
	if err != nil {
		t.Fatal(err)
	}
	for i := range links {
		links[i] = wantsFolder(links[i])
	}
	return links
}

// #1094: with an enablement link in a folder the user cannot write to, a removal stopped the daemon
// and only then failed. Now it changes nothing and names the folder, and once that is open it works.
func TestUninstallRefusesWhileEnablementLinkCannotBeRemoved(t *testing.T) {
	const unit = "systemd unit HOME/.config/systemd/user/termp.service "
	for name, definition := range map[string]struct {
		build  func(*testing.T, *matrixEnv)
		own    bool
		reason string
		advice bool // without --force the refusal names what to do as well, not only that command
	}{
		"termp's own": {matrixLinux(matrixUnit("", ""), "", true), true,
			"autostart definition HOME/.config/systemd/user/termp.service was not removed", false},
		"foreign": {matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true), false,
			unit + `belongs to a different installation: targets "/opt/other/bin/termp", running executable is "/bin/sh"`, false},
		"drop-in": {matrixLinux(matrixUnit("", ""), matrixHook, true), false,
			unit + "ownership could not be verified because of drop-in files that may change what it runs: HOME/.config/systemd/user/termp.service.d/override.conf", false},
		"unreadable": {atUnitPath(func(_ *testing.T, path string) error { return os.WriteFile(path, nil, 0) }).build, false,
			unit + "ownership could not be verified because the definition could not be read: open HOME/.config/systemd/user/termp.service: permission denied", true},
		"folder": {atUnitPath(func(_ *testing.T, path string) error { return os.Mkdir(path, 0o755) }).build, false,
			unit + "ownership could not be verified because the definition could not be read: HOME/.config/systemd/user/termp.service is not a regular file", true},
		// atUnitPath fails the test on any systemctl call while the pipe is there (#1031).
		"pipe": {atUnitPath(makePipe).build, false, unit + "is a pipe, not a file, so systemd was not asked about it", true},
	} {
		for place, test := range map[string]struct {
			build  func(*testing.T, *matrixEnv)
			closed string
		}{
			"wants":           {enabledIn(definition.build, "default.target.wants"), "default.target.wants"},
			"requires":        {enabledIn(definition.build, "x.requires"), "x.requires"},
			"first of two":    {enabledIn(definition.build, "a.wants", "default.target.wants"), "a.wants"},
			"second of two":   {enabledIn(definition.build, "default.target.wants", "z.wants"), "z.wants"},
			"requires of two": {enabledIn(definition.build, "default.target.wants", "a.requires"), "a.requires"},
			"wants is a link": {outside(enabledIn(definition.build, "default.target.wants")), "default.target.wants"},
		} {
			if definition.own && place == "wants is a link" {
				continue // systemd leaves that link, and the removal succeeds: below
			}
			for _, command := range removingCommands {
				if !definition.own && !commandNamed(t, command).forced {
					continue // refused before #1094 already
				}
				t.Run(name+"/"+place+"/"+command, func(t *testing.T) {
					env := newMatrixEnv(t, "linux", matrixState{build: test.build})
					closeFolder(t, wantsFolder(test.closed))
					stops := 0
					stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 4242, true, nil }
					before, links := env.definition(), unitLinks(t, env)

					folder := "HOME/.config/systemd/user/" + test.closed
					refusal := definition.reason + "; termp cannot remove the link that starts it at login (" + folder +
						"/termp.service): it is in a folder you cannot write to (" + folder + "); make that folder writable first"
					if text := runCell(t, env, "stop"); !definition.own && strings.Contains(text, "--force") {
						t.Errorf("stop names a command that would be refused: %s", text)
					}
					if text := runCell(t, env, "autostart uninstall"); definition.advice && text != "error: "+refusal {
						t.Errorf("without --force\n got: %s\nwant: error: %s", text, refusal)
					}

					text, want := runCell(t, env, command), "error: "+refusal
					switch {
					case strings.HasPrefix(command, "setup"):
						want = "setup failed: " + refusal + " / config: saved, then put back (the other choice is lost)"
					case strings.HasPrefix(command, "uninstall --all"):
						want = "(daemon left running) / (config kept) / " + want
					}
					if text != want {
						t.Errorf("\n got: %s\nwant: %s", text, want)
					}
					if changes := env.runner.summary(false); changes != "nothing" || stops != 0 {
						t.Errorf("service manager changes: %s; daemon stops: %d; want none", changes, stops)
					}
					if after := unitLinks(t, env); env.definition() != before || !slices.Equal(after, links) {
						t.Errorf("definition %q is now %q; links %q are now %q", before, env.definition(), links, after)
					}

					// Do what the text says, no more, and run the same command again.
					_, advice, _ := strings.Cut(text, "you cannot write to (HOME")
					named, _, _ := strings.Cut(advice, "); make that folder writable first")
					if out, err := exec.Command("/bin/chmod", "u+w", env.home+named).CombinedOutput(); err != nil {
						t.Fatalf("%v: %s", err, out)
					}
					text = runCell(t, env, command)
					if left := unitLinks(t, env); env.definition() != "" || len(left) != 0 || strings.Contains(text, "error: ") || strings.Contains(text, "failed") {
						t.Errorf("after following the advice: %s; definition: %q; links: %q", text, env.definition(), left)
					}
				})
			}
		}
	}
}

// #1094, #1120: a read-only folder that holds nothing a removal or `disable` would touch refuses nothing.
func TestReadOnlyWantsFolderThatIsNoObstacle(t *testing.T) {
	own, foreign := matrixLinux(matrixUnit("", ""), "", true), matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true)
	with := func(build func(*testing.T, *matrixEnv), create func(path string) error) func(*testing.T, *matrixEnv) {
		return func(t *testing.T, env *matrixEnv) {
			build(t, env)
			folder := wantsFolder("default.target.wants")
			if err := errors.Join(os.Mkdir(folder, 0o755), create(filepath.Join(folder, service.ServiceName))); err != nil {
				t.Fatal(err)
			}
		}
	}
	nothing := func(string) error { return nil }
	file := func(path string) error { return os.WriteFile(path, nil, 0o644) }
	other := func(path string) error {
		return os.Symlink("../other.service", filepath.Join(filepath.Dir(path), "other.service"))
	}
	for name, build := range map[string]func(*testing.T, *matrixEnv){
		"own, empty":             with(own, nothing),
		"foreign, empty":         with(foreign, nothing),
		"own, another unit":      with(own, other),
		"foreign, another unit":  with(foreign, other),
		"own, a file":            with(own, file), // systemd ignores anything but a link
		"foreign, a file":        with(foreign, file),
		"own, folder is a link":  outside(enabledIn(own, "default.target.wants")), // systemd never removes that link
		"own, enabled elsewhere": with(enabledIn(own, "z.wants"), nothing),
	} {
		for _, command := range append([]string{"autostart disable"}, removingCommands...) {
			t.Run(name+"/"+command, func(t *testing.T) {
				closed := func(t *testing.T, env *matrixEnv) {
					build(t, env)
					closeFolder(t, wantsFolder("default.target.wants"))
				}
				got, want := matrixRun(t, "linux", matrixState{build: closed}, commandNamed(t, command)), matrixRun(t, "linux", matrixState{build: build}, commandNamed(t, command))
				if got != want {
					t.Errorf("\n got: %+v\nwant: %+v", got, want)
				}
				own := strings.HasPrefix(name, "own")
				if command == "autostart disable" {
					if disabled := want.changes == "disable --now"; disabled != own {
						t.Errorf("service manager changes: %s", want.changes)
					}
				} else if removed := want.definition == "removed"; removed != (own || commandNamed(t, command).forced) {
					t.Errorf("definition: %s", want.definition)
				}
			})
		}
	}
}

// #1120: with a link in a folder the user cannot write to, systemd removed the links in the other
// folders and then failed. Now nothing changes, and once each folder named is open it works.
func TestDisableRefusesWhileEnablementLinkCannotBeRemoved(t *testing.T) {
	for name, test := range map[string]struct{ folders, closed []string }{
		"only one":        {[]string{"default.target.wants"}, []string{"default.target.wants"}},
		"first of two":    {[]string{"a.wants", "default.target.wants"}, []string{"a.wants"}},
		"second of two":   {[]string{"default.target.wants", "z.wants"}, []string{"z.wants"}},
		"requires of two": {[]string{"default.target.wants", "a.requires"}, []string{"a.requires"}},
		"both of two":     {[]string{"default.target.wants", "z.wants"}, []string{"default.target.wants", "z.wants"}},
	} {
		t.Run(name, func(t *testing.T) {
			env := newMatrixEnv(t, "linux", matrixState{build: enabledIn(matrixLinux(matrixUnit("", ""), "", true), test.folders...)})
			stops := 0
			stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 4242, true, nil }
			for _, closed := range test.closed {
				closeFolder(t, wantsFolder(closed))
			}
			definition, links := env.definition(), unitLinks(t, env)
			for _, closed := range test.closed {
				folder := "HOME/.config/systemd/user/" + closed
				want := "error: autostart was not turned off; termp cannot remove the link that starts it at login (" + folder +
					"/termp.service): it is in a folder you cannot write to (" + folder + "); make that folder writable first"
				if text := runCell(t, env, "autostart disable"); text != want {
					t.Errorf("\n got: %s\nwant: %s", text, want)
				}
				if changes := env.runner.summary(false); changes != "nothing" || stops != 0 {
					t.Errorf("service manager changes: %s; daemon stops: %d; want none", changes, stops)
				}
				if after := unitLinks(t, env); env.definition() != definition || !slices.Equal(after, links) {
					t.Errorf("definition %q is now %q; links %q are now %q", definition, env.definition(), links, after)
				}
				if err := os.Chmod(wantsFolder(closed), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			text := runCell(t, env, "autostart disable")
			if left := unitLinks(t, env); strings.Contains(text, "error: ") || len(left) != 0 || env.definition() != definition || stops != 1 {
				t.Errorf("after following the advice: %s; links: %q; definition: %q; daemon stops: %d", text, left, env.definition(), stops)
			}
		})
	}
}

// #1120: another installation's unit is refused as foreign first, whatever folder its link is in.
func TestDisableRefusesForeignUnitBeforeItsClosedWantsFolder(t *testing.T) {
	env := newMatrixEnv(t, "linux", matrixState{build: enabledIn(matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true), "default.target.wants")})
	closeFolder(t, wantsFolder("default.target.wants"))
	want := `error: systemd unit HOME/.config/systemd/user/termp.service belongs to a different installation: targets "/opt/other/bin/termp", ` +
		`running executable is "/bin/sh"; re-run autostart install or uninstall with --force to take it over`
	if text := runCell(t, env, "autostart disable"); text != want {
		t.Errorf("\n got: %s\nwant: %s", text, want)
	}
}

// #1094: an ACL that denies only the deletion is not seen in advance, as for the definition (#1056).
func TestEnablementLinkThatStaysAfterTheCheck(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS can deny the deletion of one file")
	}
	env := newMatrixEnv(t, "linux", matrixState{build: atUnitPath(func(_ *testing.T, path string) error { return os.WriteFile(path, nil, 0) }).build})
	link := filepath.Join(wantsFolder("default.target.wants"), service.ServiceName)
	if err := errors.Join(os.Mkdir(filepath.Dir(link), 0o755), os.Symlink("../"+service.ServiceName, link)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-h", "-N", link).Run() })
	if out, err := exec.Command("/bin/chmod", "-h", "+a", "everyone deny delete", link).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := "error: autostart could not be turned off; service definition kept at HOME/.config/systemd/user/termp.service so uninstall can be retried: " +
		"the daemon is stopped, but would start again at login: remove HOME/.config/systemd/user/default.target.wants/termp.service: permission denied; remove that link and try again"
	if text := runCell(t, env, "autostart uninstall --force"); text != want || env.runner.summary(false) != "disable --now" {
		t.Errorf("calls: %s\n got: %s\nwant: %s", env.runner.summary(true), text, want)
	}
	if out, err := exec.Command("/bin/chmod", "-h", "-N", link).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if text := runCell(t, env, "autostart uninstall --force"); env.definition() != "" || len(unitLinks(t, env)) != 0 || strings.Contains(text, "error: ") {
		t.Errorf("run again: %s", text)
	}
}

// The refusal names a path, so no raw character of the home folder may be printed.
func TestReadOnlyWantsFolderIsNamedWithoutRawCharacters(t *testing.T) {
	for _, target := range []string{"", matrixOtherUnixExe} {
		for _, command := range matrixCommands() {
			t.Run(target+command.name, func(t *testing.T) {
				env := newMatrixEnv(t, "linux", matrixState{build: func(t *testing.T, env *matrixEnv) {
					env.home = filepath.Join(env.home, "a\x1b[31mb\nFORGED\u202ec")
					t.Setenv("HOME", env.home)
					enabledIn(matrixLinux(matrixUnit(target, ""), "", true), "default.target.wants")(t, env)
					closeFolder(t, wantsFolder("default.target.wants"))
				}})
				var cell matrixCell
				command.run(t, env, &cell)
				text := cell.text
				if before, refusal, failed := strings.Cut(text, "error: "); failed {
					text = before + terminalError(errors.New(refusal)) // as main prints it
				} else if refusal, failed := strings.CutPrefix(text, "setup failed: "); failed {
					text = terminalError(errors.New(refusal))
				}
				if strings.ContainsAny(text, "\x1b\u202e") || strings.Contains(text, "\nFORGED") {
					t.Errorf("output = %q, want the name without raw characters", text)
				}
			})
		}
	}
}
