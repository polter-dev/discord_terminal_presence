//go:build !windows

package main

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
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

// #1031: systemd opens the unit path, and an open pipe holds the user's whole service manager, so
// no command may make it look there. Each reports what is there, and only the forced removal, which
// takes it away first, asks systemd anything.
func TestSystemdIsNotAskedAboutPipeAtUnitPath(t *testing.T) {
	pipe := func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0o600) }
	socket := func(t *testing.T, path string) error {
		t.Chdir(filepath.Dir(path)) // a socket's path may have about 100 bytes
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Base(path), Net: "unix"})
		if err != nil {
			return err
		}
		listener.SetUnlinkOnClose(false)
		return listener.Close()
	}
	for name, kind := range map[string]struct {
		is     string
		create func(t *testing.T, path string) error
	}{
		"pipe":             {"a pipe", pipe},
		"link to a pipe":   {"a pipe", linkTo(pipe)},
		"socket":           {"a socket", socket},
		"link to a socket": {"a socket", linkTo(socket)},
		"link to a device": {"a device", func(t *testing.T, path string) error {
			if runtime.GOOS != "linux" {
				t.Skip("runs on Linux only")
			}
			return os.Symlink("/dev/zero", path)
		}},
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
