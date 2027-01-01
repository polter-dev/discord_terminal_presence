//go:build !windows

package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const ownDropIns = ".config/systemd/user/termp.service.d"

// otherDropIns are the user's other folders whose drop-ins systemd 259 applied to termp's unit (#1122).
var otherDropIns = []string{
	".config/systemd/user/service.d",
	".config/systemd/user.control/termp.service.d", ".config/systemd/user.control/service.d",
	".local/share/systemd/user/termp.service.d", ".local/share/systemd/user/service.d",
	"run/systemd/user.control/termp.service.d", "run/systemd/user.control/service.d",
	"run/systemd/transient/termp.service.d", "run/systemd/transient/service.d",
	"run/systemd/user/termp.service.d", "run/systemd/user/service.d",
}

// withDropIns has termp's own unit, or none, and these files below the home folder. A content that
// starts with "-> " is the target of a link, "/" is a folder.
func withDropIns(unit func(string) string, files map[string]string) matrixState {
	return matrixState{build: func(t *testing.T, env *matrixEnv) {
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("XDG_RUNTIME_DIR", filepath.Join(env.home, "run"))
		matrixLinux(unit, "", true)(t, env)
		for name, content := range files {
			path := filepath.Join(env.home, name)
			if target, link := strings.CutPrefix(content, "-> "); link {
				if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(strings.ReplaceAll(target, "HOME", env.home), path)); err != nil {
					t.Fatal(err)
				}
			} else if content == "/" {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				matrixFile(t, path, []byte(strings.ReplaceAll(content, "EXE", env.exe)))
			}
		}
	}}
}

const matrixOwnCommand = "[Service]\nExecStart=\nExecStart=EXE start --foreground\n"

// #1122: a drop-in that changes what the unit runs was read only in the unit's own termp.service.d. In
// every other folder systemd applies, each command must now do and say what it does for one there.
func TestDropInInOtherFolderIsReadLikeOneBesideTheUnit(t *testing.T) {
	for name, unit := range map[string]func(string) string{"unit": matrixUnit("", ""), "no unit": nil} {
		for _, command := range matrixCommands() {
			beside := matrixRun(t, "linux", withDropIns(unit, map[string]string{ownDropIns + "/x.conf": matrixOtherCommand}), command)
			without := matrixRun(t, "linux", withDropIns(unit, nil), command)
			if unit != nil && !command.forced && (beside.changes != "nothing" || beside.definition != "unchanged") {
				t.Fatalf("%s beside the unit: %+v, want no change", command.name, beside)
			}
			for _, folder := range otherDropIns {
				t.Run(name+"/"+folder+"/"+command.name, func(t *testing.T) {
					want := beside
					want.text = strings.ReplaceAll(want.text, ownDropIns, folder)
					state := withDropIns(unit, map[string]string{folder + "/x.conf": matrixOtherCommand})
					if got := matrixRun(t, "linux", state, command); got != want {
						t.Errorf("\n got: %+v\nwant: %+v", got, want)
					}
					if command.forced {
						return // it changed something, so it is not the first run again
					}

					// Refused: remove what the text names, no more, and run the same command again.
					env := newMatrixEnv(t, "linux", state)
					runCell(t, env, command.name)
					if err := os.Remove(filepath.Join(env.home, folder, "x.conf")); err != nil {
						t.Fatal(err)
					}
					if env.definition() == "" && unit != nil {
						t.Fatal("the refused command removed the unit")
					}
					got := strings.ReplaceAll(runCell(t, env, command.name), env.exe, "EXE")
					if got != without.text || env.runner.summary(true) != without.calls {
						t.Errorf("after following the advice:\n got: %s; calls: %s\nwant: %s; calls: %s", got, env.runner.summary(true), without.text, without.calls)
					}
				})
			}
		}
	}
}

// #1122: both things the refusal advises work (#939), and a drop-in left behind stays true to what was said.
func TestDropInInOtherFolderAdviceWorks(t *testing.T) {
	const unit = "HOME/.config/systemd/user/termp.service"
	const may = "because of drop-in files that may change what it runs: HOME/"
	for _, folder := range otherDropIns {
		t.Run(folder, func(t *testing.T) {
			dropIn := folder + "/x.conf"
			env := newMatrixEnv(t, "linux", withDropIns(matrixUnit("", ""), map[string]string{dropIn: matrixOtherCommand}))
			unverified := "systemd unit " + unit + " ownership could not be verified " + may + dropIn
			for _, step := range []struct{ command, want, changes string }{
				{"status", "Supported yes / Installed yes, but not verified as this installation's (termp leaves it alone without --force) / Loaded active / Enabled enabled / " +
					"Path ~/.config/systemd/user/termp.service / Message " + unverified, "nothing"},
				{"autostart uninstall", "error: " + unverified + "; remove them or run `termp autostart uninstall --force`", "nothing"},
				{"autostart uninstall --force", "removed autostart: " + unit + " (binary was not removed) / Warning: drop-in files were left in place and will apply again if autostart is reinstalled: HOME/" + dropIn,
					"disable --now, daemon-reload"},
				{"autostart install", "error: systemd unit " + unit + " would not be provably termp's own " + may + dropIn + "; remove them, or run `termp autostart install --force` to install it all the same", "nothing"},
				{"autostart install --force", "done / Warning: " + unverified, "daemon-reload, enable --now"},
			} {
				if got := runCell(t, env, step.command); got != step.want || env.runner.summary(false) != step.changes {
					t.Errorf("%s: changes: %s\n got: %s\nwant: %s", step.command, env.runner.summary(false), got, step.want)
				}
			}
			if content, err := os.ReadFile(filepath.Join(env.home, dropIn)); err != nil || string(content) != matrixOtherCommand {
				t.Errorf("the drop-in was changed: %q, %v", content, err)
			}
			if err := os.Remove(filepath.Join(env.home, dropIn)); err != nil {
				t.Fatal(err)
			}
			if got, want := runCell(t, env, "autostart uninstall"), "removed autostart: "+unit+" (binary was not removed)"; got != want {
				t.Errorf("after removing the drop-in: %s, want %s", got, want)
			}
		})
	}
}

// What the unit's own folder accepts is accepted in the others: nothing changes for the user.
func TestHarmlessDropInInOtherFolderChangesNothing(t *testing.T) {
	undone := map[string]string{"/a.conf": matrixOtherCommand, "/z.conf": matrixOwnCommand}
	harmless := map[string]map[string]string{
		"environment":  {"/x.conf": matrixHarmlessDropIn},
		"restart":      {"/x.conf": "[Service]\nRestart=always\n"},
		"other parts":  {"/x.conf": "[Unit]\nAfter=network.target\n[Install]\nWantedBy=x.target\n"},
		"empty file":   {"/x.conf": ""},
		"own command":  {"/x.conf": matrixOwnCommand},
		"undone later": undone,
		"masked":       {"/x.conf": "-> /dev/null"},
		"not read":     {"/.x.conf": matrixOtherCommand, "/x.txt": matrixOtherCommand, "/y.conf": "-> HOME/missing", "/z.conf": "/"},
	}
	files := map[string]map[string]string{}
	for name, contents := range harmless {
		for _, folder := range append([]string{ownDropIns}, otherDropIns...) {
			files[name+"/"+folder] = map[string]string{}
			for file, content := range contents {
				files[name+"/"+folder][folder+file] = content
			}
		}
	}
	const data = ".local/share/systemd/user/termp.service.d"
	files["undone later, other names elsewhere"] = map[string]string{ownDropIns + "/a.conf": matrixOtherCommand, ownDropIns + "/z.conf": matrixOwnCommand, data + "/m.conf": matrixHarmlessDropIn}
	files["undone later, folder linked"] = map[string]string{ownDropIns + "/a.conf": matrixOtherCommand, ownDropIns + "/z.conf": matrixOwnCommand, data: "-> HOME/" + ownDropIns}
	files["generator folder"] = map[string]string{"run/systemd/generator/termp.service.d/x.conf": matrixOtherCommand} // emptied by a daemon-reload
	for _, command := range matrixCommands() {
		want := matrixRun(t, "linux", withDropIns(matrixUnit("", ""), nil), command)
		for _, name := range slices.Sorted(maps.Keys(files)) {
			t.Run(name+"/"+command.name, func(t *testing.T) {
				if got := matrixRun(t, "linux", withDropIns(matrixUnit("", ""), files[name]), command); got != want {
					t.Errorf("\n got: %+v\nwant: %+v", got, want)
				}
			})
		}
	}
}

// systemd applies one of several drop-ins with the same name. Measured with a.conf and z.conf beside the unit
// and each of the first four as z.conf in user.control: it ran the command of a.conf. termp does not model which
// one wins, nor the order across folders, so there only a drop-in of the same folder undoes another.
func TestDropInUndoneFromAnotherFolderIsNotOwn(t *testing.T) {
	const control = ".config/systemd/user.control/termp.service.d"
	for name, test := range map[string]struct {
		a     string
		files map[string]string
	}{
		"hidden by a harmless file":    {ownDropIns, map[string]string{ownDropIns + "/z.conf": matrixOwnCommand, control + "/z.conf": matrixHarmlessDropIn}},
		"hidden by the null device":    {ownDropIns, map[string]string{ownDropIns + "/z.conf": matrixOwnCommand, control + "/z.conf": "-> /dev/null"}},
		"hidden by a dangling link":    {ownDropIns, map[string]string{ownDropIns + "/z.conf": matrixOwnCommand, control + "/z.conf": "-> HOME/missing"}},
		"hidden by a folder":           {ownDropIns, map[string]string{ownDropIns + "/z.conf": matrixOwnCommand, control + "/z.conf": "/"}},
		"undone from another folder":   {ownDropIns, map[string]string{control + "/z.conf": matrixOwnCommand}},
		"undone from the unit's own":   {control, map[string]string{ownDropIns + "/z.conf": matrixOwnCommand}},
		"hidden in a service.d":        {".config/systemd/user/service.d", map[string]string{".config/systemd/user/service.d/z.conf": matrixOwnCommand, control + "/z.conf": matrixHarmlessDropIn}},
		"hidden by the same elsewhere": {control, map[string]string{control + "/z.conf": matrixOwnCommand, ownDropIns + "/z.conf": matrixOwnCommand}},
	} {
		t.Run(name, func(t *testing.T) {
			test.files[test.a+"/a.conf"] = matrixOtherCommand
			env := newMatrixEnv(t, "linux", withDropIns(matrixUnit("", ""), test.files))
			want := "may change what it runs: HOME/" + test.a + "/a.conf"
			if got := runCell(t, env, "status"); !strings.Contains(got, "not verified as this installation's") || !strings.HasSuffix(got, want) {
				t.Errorf("status = %s; want it to end with %s", got, want)
			}
		})
	}
}
