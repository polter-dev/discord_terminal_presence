//go:build !windows

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// atUnitPath is a running, enabled unit of termp's own whose file was replaced by what create makes.
func atUnitPath(create func(t *testing.T, path string) error) matrixState {
	return matrixState{build: func(t *testing.T, env *matrixEnv) {
		matrixLinux(matrixUnit("", ""), "", true)(t, env)
		path := filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := create(t, path); err != nil {
			t.Fatal(err)
		}
		env.definition = func() string { // never opens it
			info, err := os.Lstat(path)
			if err != nil {
				return ""
			}
			return info.Mode().String()
		}
		answer := env.runner.answer
		env.runner.answer = func(call string) (string, error) {
			if info, err := os.Stat(path); err == nil && info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
				t.Errorf("%q was run with %s at the unit path", call, info.Mode())
			}
			return answer(call)
		}
	}}
}

func linkTo(create func(t *testing.T, path string) error) func(t *testing.T, path string) error {
	return func(t *testing.T, path string) error {
		if err := create(t, path+".target"); err != nil {
			return err
		}
		return os.Symlink(path+".target", path)
	}
}

func makePipe(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0o600) }

func makeSocket(t *testing.T, path string) error {
	t.Chdir(filepath.Dir(path)) // a socket's path may have about 100 bytes
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Base(path), Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	return listener.Close()
}

func linkToDevice(t *testing.T, path string) error {
	if runtime.GOOS != "linux" {
		t.Skip("runs on Linux only")
	}
	return os.Symlink("/dev/zero", path)
}

// #1031: systemd opens the unit path, and an open pipe holds the user's whole service manager, so
// no command may make it look there. Each reports what is there, and only the forced removal, which
// takes it away first, asks systemd anything.
func TestSystemdIsNotAskedAboutPipeAtUnitPath(t *testing.T) {
	for name, kind := range map[string]struct {
		is     string
		create func(t *testing.T, path string) error
	}{
		"pipe":             {"a pipe", makePipe},
		"link to a pipe":   {"a pipe", linkTo(makePipe)},
		"socket":           {"a socket", makeSocket},
		"link to a socket": {"a socket", linkTo(makeSocket)},
		"link to a device": {"a device", linkToDevice},
	} {
		reason := "systemd unit HOME/.config/systemd/user/termp.service is " + kind.is + ", not a file, so systemd was not asked about it"
		refused := "error: " + reason + "; run `termp autostart uninstall --force` to remove it"
		unchecked := " / on exit: Warning: setup saved your config but skipped autostart: autostart could not be checked, so it was left as it is: " + reason
		leftOn := "Autostart: left unchanged and may still be on (the reason is printed when setup exits) / config: saved with start_at_login = false" + unchecked
		skipped := "Autostart: skipped (the reason is printed when setup exits) / config: saved with start_at_login = true" + unchecked
		removed := "removed autostart: HOME/.config/systemd/user/termp.service (binary was not removed)"
		want := map[string]string{
			"status": "Supported yes / Installed yes, but not verified as this installation's (termp leaves it alone without --force) / " +
				"Loaded unknown / Enabled unknown / Path ~/.config/systemd/user/termp.service / Message " + reason,
			"stop":                             `stopped (pid 1234) / Autostart could not be checked, so the daemon may start again if autostart is on; run "termp autostart status" to see why. / (accepts a relaunch by autostart: true)`,
			"autostart install":                refused,
			"autostart install --force":        refused,
			"autostart uninstall":              refused,
			"autostart uninstall --force":      removed,
			"autostart enable":                 refused,
			"autostart disable":                refused,
			"setup, start at login off -> off": leftOn,
			"setup, start at login on -> off":  leftOn,
			"setup, start at login off -> on":  skipped,
			"setup, start at login on -> on":   skipped,
			"uninstall --all":                  "(daemon left running) / (config kept) / " + refused,
			"uninstall --all --force":          "Stopped daemon (pid 4242). / " + removed + " / Removed config: HOME/config/termp / All termp-created data was removed. The binary is still installed.",
		}
		for _, command := range matrixCommands() {
			t.Run(name+"/"+command.name, func(t *testing.T) {
				cell := matrixRun(t, "linux", atUnitPath(kind.create), command)
				calls, definition := "nothing", "unchanged"
				if strings.Contains(want[command.name], removed) {
					calls, definition = "disable --now, is-active, daemon-reload, is-enabled, is-active", "removed"
				}
				if cell.text != want[command.name] || cell.calls != calls || cell.definition != definition {
					t.Errorf("\n got: %s\n      calls: %s; definition: %s\nwant: %s\n      calls: %s; definition: %s",
						cell.text, cell.calls, cell.definition, want[command.name], calls, definition)
				}
			})
		}
	}
}

// systemd has an answer for each of these (#1030), so `termp status` still asks for it.
func TestSystemdIsAskedAboutWhatItAnswersFor(t *testing.T) {
	file := func(_ *testing.T, path string) error { return os.WriteFile(path, []byte("mine"), 0o644) }
	folder := func(_ *testing.T, path string) error { return os.Mkdir(path, 0o755) }
	for name, create := range map[string]func(t *testing.T, path string) error{
		"link to a file":   linkTo(file),
		"folder":           folder,
		"link to a folder": linkTo(folder),
		"masked unit":      func(_ *testing.T, path string) error { return os.Symlink(os.DevNull, path) },
		"dangling link":    linkTo(func(*testing.T, string) error { return nil }),
		"link loop":        func(_ *testing.T, path string) error { return os.Symlink(filepath.Base(path), path) },
	} {
		t.Run(name, func(t *testing.T) {
			cell := matrixRun(t, "linux", atUnitPath(create), matrixCommands()[0])
			if cell.calls != "is-enabled, is-active" || !strings.Contains(cell.text, "Loaded active") {
				t.Errorf("status = %s, calls: %s; want systemd's answer", cell.text, cell.calls)
			}
		})
	}
}

// inDropInFolder is state with what create makes at each name, a path beside the unit.
func inDropInFolder(build func(*testing.T, *matrixEnv), create func(t *testing.T, path string) error, names ...string) matrixState {
	return matrixState{build: func(t *testing.T, env *matrixEnv) {
		build(t, env)
		folder := filepath.Join(env.home, ".config", "systemd", "user")
		for _, name := range names {
			path := filepath.Join(folder, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := create(t, path); err != nil {
				t.Fatal(err)
			}
		}
		definition, answer := env.definition, env.runner.answer
		env.runner.answer = func(call string) (string, error) {
			for _, name := range names {
				if info, err := os.Stat(filepath.Join(folder, name)); err == nil && !info.Mode().IsRegular() {
					t.Errorf("%q was run with %s at %s", call, info.Mode(), name)
				}
			}
			return answer(call)
		}
		env.definition = func() string { // never opens an entry
			text := definition()
			for _, name := range names {
				if info, err := os.Lstat(filepath.Join(folder, name)); err != nil {
					text += "; no " + name
				} else {
					text += "; " + info.Mode().String()
				}
			}
			return text
		}
	}}
}

// #1081: systemd opens the drop-ins too when it loads the unit. termp never removes one, so every
// command, forced or not, asks systemd nothing, changes nothing and names the file, and works once
// the user has removed it.
func TestSystemdIsNotAskedAboutPipeInDropInFolder(t *testing.T) {
	const dropIn = "HOME/.config/systemd/user/termp.service.d/x.conf"
	own := matrixLinux(matrixUnit("", ""), "", true)
	atUnitPathToo := func(t *testing.T, env *matrixEnv) {
		own(t, env)
		path := filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := makePipe(t, path); err != nil {
			t.Fatal(err)
		}
		env.definition = func() string { return "" }
	}
	linkedFolder := func(t *testing.T, env *matrixEnv) {
		own(t, env)
		folder := filepath.Join(env.home, ".config", "systemd", "user", service.ServiceName+".d")
		if err := os.Mkdir(folder+".real", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(folder+".real", folder); err != nil {
			t.Fatal(err)
		}
	}
	// inOtherFolder has XDG_DATA_HOME as given, and its runtime folder in HOME/run.
	inOtherFolder := func(dataHome string) func(*testing.T, *matrixEnv) {
		return func(t *testing.T, env *matrixEnv) {
			own(t, env)
			t.Setenv("XDG_DATA_HOME", strings.ReplaceAll(dataHome, "HOME", env.home))
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(env.home, "run"))
		}
	}
	// otherConfigHome reaches the unit through HOME/cfg/systemd/user, a link to its folder.
	otherConfigHome := func(t *testing.T, env *matrixEnv) {
		own(t, env)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(env.home, "cfg"))
		if err := errors.Join(os.MkdirAll(filepath.Join(env.home, "cfg", "systemd"), 0o755),
			os.Symlink(filepath.Join(env.home, ".config", "systemd", "user"), filepath.Join(env.home, "cfg", "systemd", "user"))); err != nil {
			t.Fatal(err)
		}
	}
	type dropInCase struct {
		build  func(*testing.T, *matrixEnv)
		create func(t *testing.T, path string) error
		names  []string
		found  string
	}
	tests := map[string]dropInCase{
		"pipe":                    {own, makePipe, nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"link to a pipe":          {own, linkTo(makePipe), nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"socket":                  {own, makeSocket, nil, "systemd drop-in " + dropIn + " is a socket, not a file"},
		"link to a socket":        {own, linkTo(makeSocket), nil, "systemd drop-in " + dropIn + " is a socket, not a file"},
		"link to a device":        {own, linkToDevice, nil, "systemd drop-in " + dropIn + " is a device, not a file"},
		"folder is a link":        {linkedFolder, makePipe, nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"no unit":                 {matrixLinux(nil, "", true), makePipe, nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"unit of another install": {matrixLinux(matrixUnit(matrixOtherUnixExe, ""), "", true), makePipe, nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"pipe at the unit path":   {atUnitPathToo, makePipe, nil, "systemd drop-in " + dropIn + " is a pipe, not a file"},
		"folder of every service": {own, makePipe, []string{"service.d/x.conf"}, "systemd drop-in HOME/.config/systemd/user/service.d/x.conf is a pipe, not a file"},
		"two pipes": {own, makePipe, []string{"service.d/x.conf", "termp.service.d/x.conf"},
			"systemd drop-in " + dropIn + " is a pipe, not a file, and systemd drop-in HOME/.config/systemd/user/service.d/x.conf is a pipe, not a file"},
		"XDG_CONFIG_HOME": {otherConfigHome, makePipe, []string{"../../../cfg/systemd/user.control/termp.service.d/x.conf"},
			"systemd drop-in HOME/cfg/systemd/user.control/termp.service.d/x.conf is a pipe, not a file"},
		"XDG_DATA_HOME": {inOtherFolder("HOME/data"), makePipe, []string{"../../../data/systemd/user/termp.service.d/x.conf"},
			"systemd drop-in HOME/data/systemd/user/termp.service.d/x.conf is a pipe, not a file"},
		"relative XDG_DATA_HOME": {inOtherFolder("data"), makePipe, []string{"../../../.local/share/systemd/user/termp.service.d/x.conf"},
			"systemd drop-in HOME/.local/share/systemd/user/termp.service.d/x.conf is a pipe, not a file"},
	}
	// #1108: systemd reads the drop-ins in the user's other unit folders as well.
	for _, folder := range []string{".config/systemd/user.control", ".local/share/systemd/user", "run/systemd/user.control", "run/systemd/transient",
		"run/systemd/user", "run/systemd/generator.early", "run/systemd/generator", "run/systemd/generator.late"} {
		for _, name := range []string{"termp.service.d", "service.d"} {
			path := folder + "/" + name + "/x.conf"
			tests[path] = dropInCase{inOtherFolder(""), makePipe, []string{"../../../" + path}, "systemd drop-in HOME/" + path + " is a pipe, not a file"}
		}
	}
	for name, test := range tests {
		if test.names == nil {
			test.names = []string{"termp.service.d/x.conf"}
		}
		reason := test.found + ", so systemd was not asked about termp.service; remove it"
		if len(test.names) > 1 {
			reason = strings.TrimSuffix(reason, "it") + "them"
		}
		refused := "error: " + reason
		unchecked := " / on exit: Warning: setup saved your config but skipped autostart: autostart could not be checked, so it was left as it is: " + reason
		leftOn := "Autostart: left unchanged and may still be on (the reason is printed when setup exits) / config: saved with start_at_login = false" + unchecked
		skipped := "Autostart: skipped (the reason is printed when setup exits) / config: saved with start_at_login = true" + unchecked
		want := map[string]string{
			"status":                           "Supported yes / Installed unknown / Loaded unknown / Enabled unknown / Path ~/.config/systemd/user/termp.service / Message " + reason,
			"stop":                             `stopped (pid 1234) / Autostart could not be checked, so the daemon may start again if autostart is on; run "termp autostart status" to see why. / (accepts a relaunch by autostart: true)`,
			"setup, start at login off -> off": leftOn,
			"setup, start at login on -> off":  leftOn,
			"setup, start at login off -> on":  skipped,
			"setup, start at login on -> on":   skipped,
			"uninstall --all":                  "(daemon left running) / (config kept) / " + refused,
			"uninstall --all --force":          "(daemon left running) / (config kept) / " + refused,
		}
		if name == "XDG_CONFIG_HOME" {
			want["status"] = strings.Replace(want["status"], "~/.config", "~/cfg", 1)
		}
		for _, command := range matrixCommands() {
			t.Run(name+"/"+command.name, func(t *testing.T) {
				env := newMatrixEnv(t, "linux", inDropInFolder(test.build, test.create, test.names...))
				before := env.definition()
				text := want[command.name]
				if text == "" {
					text = refused
				}
				if got := runCell(t, env, command.name); got != text {
					t.Errorf("\n got: %s\nwant: %s", got, text)
				}
				if calls, after := env.runner.summary(true), env.definition(); calls != "nothing" || after != before {
					t.Errorf("calls: %s; %q is now %q; want no call and no change", calls, before, after)
				}

				// Remove what the text names, no more, and run the same command again.
				for _, name := range test.names {
					if err := os.Remove(filepath.Join(env.home, ".config", "systemd", "user", name)); err != nil {
						t.Fatal(err)
					}
				}
				configHome, dataHome, runtimeDir := os.Getenv("XDG_CONFIG_HOME"), os.Getenv("XDG_DATA_HOME"), os.Getenv("XDG_RUNTIME_DIR")
				without := matrixRun(t, "linux", matrixState{build: test.build}, command)
				t.Setenv("HOME", env.home)
				t.Setenv("XDG_CONFIG_HOME", configHome)
				t.Setenv("XDG_DATA_HOME", dataHome)
				t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
				newAutostartManager = func() autostartManager { return env.manager }
				if got := strings.ReplaceAll(runCell(t, env, command.name), env.exe, "EXE"); got != without.text || env.runner.summary(true) != without.calls {
					t.Errorf("after following the advice:\n got: %s; calls: %s\nwant: %s; calls: %s", got, env.runner.summary(true), without.text, without.calls)
				}
			})
		}
	}
}

// What systemd does not open, or reads like a file, keeps the answer it had.
func TestSystemdIsAskedBesideHarmlessDropInEntries(t *testing.T) {
	own := matrixLinux(matrixUnit("", ""), "", true)
	file := func(_ *testing.T, path string) error { return os.WriteFile(path, []byte(matrixHarmlessDropIn), 0o644) }
	// closed is a folder with mode 0 that holds a pipe at name: systemd cannot list it either.
	closed := func(name string) func(t *testing.T, path string) error {
		return func(t *testing.T, path string) error {
			if os.Getuid() == 0 {
				t.Skip("root can read a folder with mode 0")
			}
			pipe := filepath.Join(path, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(pipe), 0o755), makePipe(t, pipe)); err != nil {
				return err
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
			return os.Chmod(path, 0)
		}
	}
	for name, test := range map[string]struct {
		create func(t *testing.T, path string) error
		name   string
	}{
		"file":                         {file, "termp.service.d/x.conf"},
		"file for every service":       {file, "service.d/x.conf"},
		"link to a file":               {linkTo(file), "termp.service.d/x.conf"},
		"masked drop-in":               {func(_ *testing.T, path string) error { return os.Symlink(os.DevNull, path) }, "termp.service.d/x.conf"},
		"pipe, other name":             {makePipe, "termp.service.d/x.txt"},
		"pipe, hidden name":            {makePipe, "termp.service.d/.x.conf"},
		"pipe as folder":               {makePipe, "termp.service.d"},
		"file in another unit folder":  {file, "../../../.local/share/systemd/user/termp.service.d/x.conf"},
		"pipe in a closed folder":      {closed("x.conf"), "../../../.local/share/systemd/user/termp.service.d"},
		"pipe in a closed unit folder": {closed("termp.service.d/x.conf"), "../../../.local/share/systemd/user"},
	} {
		for _, command := range matrixCommands() {
			t.Run(name+"/"+command.name, func(t *testing.T) {
				t.Setenv("XDG_DATA_HOME", "") // the folder in the home
				with := matrixState{build: func(t *testing.T, env *matrixEnv) {
					own(t, env)
					path := filepath.Join(env.home, ".config", "systemd", "user", test.name)
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := test.create(t, path); err != nil {
						t.Fatal(err)
					}
				}}
				if got, want := matrixRun(t, "linux", with, command), matrixRun(t, "linux", matrixState{build: own}, command); got != want {
					t.Errorf("\n got: %+v\nwant: %+v", got, want)
				}
			})
		}
	}
}

// A drop-in may have any name, and the home folder too: no raw character of it may be printed.
func TestPipeInDropInFolderIsNamedWithoutRawCharacters(t *testing.T) {
	const hostile = "a\x1b[31mb\nFORGED\u202ec"
	for name, test := range map[string]struct {
		create func(t *testing.T, path string) error
		folder string
	}{
		"pipe": {makePipe, "termp.service.d/"},
		"file in another folder": {func(_ *testing.T, path string) error { return os.WriteFile(path, []byte(matrixOtherCommand), 0o644) },
			"../../../.local/share/systemd/user/termp.service.d/"}, // #1122
	} {
		for _, command := range matrixCommands() {
			t.Run(name+"/"+command.name, func(t *testing.T) {
				t.Setenv("XDG_DATA_HOME", "")
				env := newMatrixEnv(t, "linux", inDropInFolder(func(t *testing.T, env *matrixEnv) {
					env.home = filepath.Join(env.home, hostile)
					t.Setenv("HOME", env.home)
					matrixLinux(matrixUnit("", ""), "", true)(t, env)
				}, test.create, test.folder+hostile+".conf"))
				var cell matrixCell
				command.run(t, env, &cell)
				text := cell.text
				if before, refusal, failed := strings.Cut(text, "error: "); failed {
					text = before + terminalError(errors.New(refusal)) // as main prints it
				} else if message, warned := strings.CutPrefix(text, "done / Warning: "); warned {
					text = terminaltext.SanitizeSingleLine(message) // as install prints it
				}
				if strings.ContainsAny(text, "\x1b\u202e") || strings.Contains(text, "\nFORGED") || command.name != "stop" && !strings.Contains(text, "FORGED") {
					t.Errorf("output = %q, want the name without raw characters", text)
				}
			})
		}
	}
}
