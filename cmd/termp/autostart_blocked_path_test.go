package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/service"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// enableOrDisable runs the real command and reports what it printed, which service-manager
// calls changed something, and how often it went on to stop the daemon.
func enableOrDisable(t *testing.T, command string, env *matrixEnv) (text, changes string, stops int, err error) {
	t.Helper()
	stopDaemonAfterAutostart = func() (int, bool, error) { stops++; return 4242, true, nil }
	act := map[string]func([]string) error{"enable": enable, "disable": disable}[command]
	out, err := captureStdout(t, func() error { return act(nil) })
	return matrixOutcome(out, err), env.runner.summary(false), stops, err
}

type advice struct {
	command string
	run     func() error
}

// adviceIn returns the autostart commands that text tells the user to run.
func adviceIn(text string) (found []advice) {
	commands := map[string]func([]string) error{"install": install, "uninstall": uninstall, "enable": enable, "disable": disable}
	for _, match := range regexp.MustCompile(`termp autostart (\w+)`).FindAllStringSubmatch(text, -1) {
		args := []string(nil)
		if match[1] == "install" {
			args = []string{"--force"} // the test binary is in a temporary folder
		}
		found = append(found, advice{match[0], func() error { return commands[match[1]](args) }})
	}
	return found
}

// blockedShape is what the user has at a place on the definition's path: nothing at all for "".
// says is what an answer says about it, "" where an install works.
type blockedShape struct{ kind, at, says string }

// inCircle is what is said about every link that the system follows until it gives up (#1084).
const inCircle = " is a link that leads in a circle, or through too many links; remove it to set autostart up"

// blockedShapes lists every kind at every place it is tested at. A link to a folder is a folder,
// and an install replaces a dangling link in the definition's own place.
func blockedShapes(goos string) []blockedShape {
	const (
		notAFolder   = " is not a folder; move or remove it to set autostart up"
		leadsNowhere = " is a link that leads nowhere; remove it, or restore what it points to, to set autostart up"
	)
	folders, definition := []string{".config", ".config/systemd", ".config/systemd/user", "XDG_CONFIG_HOME"}, ".config/systemd/user/"+service.ServiceName
	if goos == "darwin" {
		folders, definition = []string{"Library", "Library/LaunchAgents"}, "Library/LaunchAgents/"+service.Label+".plist"
	}
	shapes := []blockedShape{{}, {"dangling link", definition, ""}, {"link through a file", definition, leadsNowhere},
		{"dangling link in a linked folder", folders[1], leadsNowhere}}
	for _, folder := range folders {
		shapes = append(shapes, blockedShape{"file", folder, notAFolder}, blockedShape{"link to a folder", folder, ""},
			blockedShape{"dangling link", folder, leadsNowhere}, blockedShape{"link through a file", folder, leadsNowhere},
			blockedShape{"link to a file", folder, notAFolder},
			blockedShape{"relative link to a folder", folder, ""}, blockedShape{"relative dangling link", folder, leadsNowhere})
	}
	for _, at := range append(folders, definition) {
		shapes = append(shapes, blockedShape{"link loop", at, inCircle}, blockedShape{"loop of two links", at, inCircle},
			blockedShape{"link into a loop", at, inCircle}, blockedShape{"chain of 60 links", at, inCircle})
	}
	return shapes
}

// build creates the shape below home and returns its path. A broken link points to target/sub, or
// relative to its own folder to testdata, which exists only in the folder the test runs in.
func (s blockedShape) build(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, s.at)
	if s.at == "XDG_CONFIG_HOME" { // named by the variable
		t.Setenv(s.at, path)
	}
	link := func(target, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	switch s.kind {
	case "file":
		matrixFile(t, path, []byte("mine"))
	case "link to a folder":
		link(filepath.Join(home, "real"), path)
		if err := os.Mkdir(filepath.Join(home, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
	case "relative link to a folder":
		link("real", path)
		if err := os.Mkdir(filepath.Join(filepath.Dir(path), "real"), 0o755); err != nil {
			t.Fatal(err)
		}
	case "relative dangling link":
		link("testdata", path)
	case "link to a file":
		matrixFile(t, filepath.Join(home, "file"), []byte("mine"))
		link(filepath.Join(home, "file"), path)
	case "dangling link in a linked folder":
		if err := os.MkdirAll(filepath.Join(home, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
		link(filepath.Join(home, "real"), filepath.Dir(path))
		link(filepath.Join(home, "target/sub"), path)
	case "link through a file":
		matrixFile(t, filepath.Join(home, "target"), []byte("mine"))
		link(filepath.Join(home, "target/sub"), path)
	case "link loop":
		link(path, path)
	case "loop of two links":
		link(filepath.Join(home, "other"), path)
		link(path, filepath.Join(home, "other"))
	case "link into a loop":
		link(filepath.Join(home, "other"), path)
		link("other", filepath.Join(home, "other"))
	case "chain of 60 links": // no circle, but macOS follows 32 links and Linux 40
		from := path
		for i := range 60 {
			next := filepath.Join(home, fmt.Sprintf("link%d", i))
			link(next, from)
			from = next
		}
		if err := os.Mkdir(from, 0o755); err != nil {
			t.Fatal(err)
		}
	case "dangling link":
		link(filepath.Join(home, "target/sub"), path)
	}
	return path
}

// runningService is a service that systemd runs, with the answers measured on systemd 259 for a unit
// whose path is blocked (#1118): `stop` works, `disable` is refused, and the service ends with its daemon.
// For a unit that is only gone `disable` works while the link that enables it is there (#1127).
func runningService(t *testing.T, env *matrixEnv) {
	matrixLinux(nil, "", true)(t, env)
	answer, running := env.runner.answer, true
	path := service.Manager{GOOS: "linux"}.DefinitionState().Path
	env.runner.answer = func(call string) (string, error) {
		_, statErr := os.Stat(path)
		out, err := answer(call)
		switch {
		case strings.Contains(call, " is-active "):
			if running {
				return "active\n", nil
			}
			return "inactive\n", matrixExit(4)
		case strings.Contains(call, " is-enabled ") && errors.Is(statErr, os.ErrNotExist):
			return "not-found\n", matrixExit(4)
		case strings.Contains(call, " disable ") && statErr != nil:
			link := filepath.Join(filepath.Dir(path), "default.target.wants", service.ServiceName)
			if errors.Is(statErr, os.ErrNotExist) && os.Remove(link) == nil {
				running = running && !strings.Contains(call, " --now ")
				return "Removed '" + link + "'.\n", nil
			}
			return "Failed to disable unit: Unit termp.service does not exist\n", matrixExit(1)
		case strings.Contains(call, " stop "), strings.Contains(call, " disable --now "):
			running = false
		case strings.Contains(call, " enable --now "):
			running = true
		}
		return out, err
	}
	env.daemonStopped = func() { running = false }
}

// Something else in the place of the definition's folder, or of one above it, leaves no
// definition, so enable and disable act as for a missing one. An install cannot work there, so
// the text names the file (#913) or the link (#1061, #1084) instead of advising one. On Linux a link
// loop is an error, and disable leaves the daemon alone, unless the service runs (#1118).
func TestEnableAndDisableBelowABlockedPathActAsForAMissingDefinition(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	const (
		stopped       = "stopped daemon (pid 4242) / "
		blocked       = "BLOCKED"
		noLoginDomain = "Could not find domain for user gui: 501\n"
	)
	type want struct {
		missing string // the output for a missing definition
		blocked string // the output for a blocked path; BLOCKED says what blocks it
		changes string
		stops   int
	}
	nothing := want{stopped + "autostart not installed (nothing to disable); run: termp autostart install",
		stopped + "autostart not installed (nothing to disable): " + blocked, "nothing", 1}
	notInstalled := want{"autostart not installed; run: termp autostart install", "autostart not installed: " + blocked, "nothing", 0}
	const putBack = "; if the folder that was there is put back, the daemon starts again at login: run this command again then"
	serviceStopped := want{stopped + "disabled: stopped the systemd service, whose unit was already gone (set autostart up again with: termp autostart install)",
		stopped + "disabled: stopped the systemd service, whose unit cannot be reached; " + blocked + putBack, "stop", 1}
	const (
		orphan = "autostart not enabled: the launchd plist is gone, but launchd still has its job loaded and restarts the daemon; run `termp autostart uninstall` to remove the job"
		silent = "error: the launchd job dev.termp.daemon may still be loaded (launchd did not say) although its plist is gone, so the daemon may start again; run `launchctl bootout gui/501/dev.termp.daemon`, then run this command again"
	)
	for _, test := range []struct {
		goos, state     string
		build           func(*testing.T, *matrixEnv)
		disable, enable want
	}{
		{"linux", "not running", matrixLinux(nil, "", true), nothing, notInstalled},
		{"linux", "still running", runningService, nothing, notInstalled},
		{"linux", "systemd cannot be reached", matrixLinux(nil, "", false), nothing, notInstalled},
		{"darwin", "job not loaded", matrixDarwin(nil, false, ""), nothing, notInstalled},
		{"darwin", "job loaded", matrixDarwin(nil, true, ""),
			want{stopped + "disabled: unloaded the launchd job, whose plist was already gone (set autostart up again with: termp autostart install)",
				stopped + "disabled: unloaded the launchd job, whose plist was already gone; " + blocked, "bootout", 1},
			want{orphan + ", or `termp autostart install` to set autostart up again", orphan + "; " + blocked, "nothing", 0}},
		{"darwin", "no login domain", matrixDarwin(nil, false, noLoginDomain), nothing, notInstalled},
		{"darwin", "with sudo", matrixSudo(matrixDarwin(nil, false, "")), nothing, notInstalled},
		{"darwin", "launchctl print fails", matrixDarwin(nil, true, "Operation not permitted\n"),
			want{silent, silent, "bootout", 0}, notInstalled},
	} {
		for command, wanted := range map[string]want{"disable": test.disable, "enable": test.enable} {
			for _, shape := range blockedShapes(test.goos) {
				want, fails := wanted, test.goos == "linux" && shape.says == inCircle
				if test.state == "still running" && command == "disable" {
					want, fails = serviceStopped, false
					if shape.says == "" { // no link enables it, so `disable` is refused here too (#1127)
						want.changes = "disable --now, stop"
					}
					if strings.HasSuffix(shape.at, service.ServiceName) {
						want.blocked = strings.TrimSuffix(want.blocked, putBack)
					}
				} else if fails {
					want.blocked, want.stops = blocked, 0
				}
				t.Run(test.goos+"/"+test.state+"/"+command+"/"+shape.kind+" at "+shape.at, func(t *testing.T) {
					env := newMatrixEnv(t, test.goos, matrixState{build: test.build})
					env.home = filepath.Join(env.home, "a\x1b[31m\u202eb") // must not be printed raw
					t.Setenv("HOME", env.home)
					path := shape.build(t, env.home)
					link, _ := os.Readlink(path)
					text, changes, stops, err := enableOrDisable(t, command, env)
					if test.goos == "linux" && (err != nil) != fails {
						t.Errorf("error: %v", err)
					} else if test.goos == "linux" && err != nil {
						text = terminalError(err) // as main prints it
					}
					wantText := want.missing
					if shape.says != "" {
						wantText = strings.ReplaceAll(want.blocked, blocked, terminaltext.SanitizeSingleLine(path)+shape.says)
					}
					if text != wantText {
						t.Errorf("printed %q\nwant    %q", text, wantText)
					}
					if changes != want.changes || stops != want.stops {
						t.Errorf("changing calls: %s, daemon stops: %d; want %s, %d", changes, stops, want.changes, want.stops)
					}
					if data, err := os.ReadFile(path); (shape.kind == "file" || shape.kind == "link to a file") && (err != nil || string(data) != "mine") {
						t.Errorf("the user's file changed: %q, %v", data, err)
					}
					if now, _ := os.Readlink(path); now != link {
						t.Errorf("the user's link changed: %q, was %q", now, link)
					}
					for _, advised := range adviceIn(text) {
						if shape.says == "" {
							break
						}
						if out, err := captureStdout(t, advised.run); err != nil {
							t.Errorf("advised `%s`, which fails: %q", advised.command, matrixOutcome(out, err))
						}
					}
				})
			}
		}
	}
}

// A loaded job whose plist path is blocked is the orphan of #1012 as well: status and stop say
// so, and setup removes it (#1055). Only an install is not advised, because it cannot work there.
func TestLoadedJobBelowABlockedPathIsAnOrphan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd definitions name Unix paths")
	}
	const (
		fields       = "Supported yes / Installed no / Loaded %s / Enabled — / Path ~/Library/LaunchAgents/dev.termp.daemon.plist"
		orphan       = " / Message the launchd plist is gone, but launchd still has its job loaded and restarts the daemon; run `termp autostart uninstall` to remove the job"
		removed      = "removed autostart: unloaded the launchd job, whose plist was already gone (binary was not removed)"
		setupRemoved = "Autostart: removed / config: saved with start_at_login = false"
		setupOff     = "Autostart: already disabled / config: saved with start_at_login = false"
		all          = "Stopped daemon (pid 4242). / %s / Removed config: CONFIG / All termp-created data was removed. The binary is still installed."
		nothing      = "autostart not installed (nothing to remove)"
	)
	// What each command says with the job loaded, and with it not loaded. Setup that ends with
	// start at login on is in TestSetupAutostartStepFailures: it skips the installation (#897).
	want := map[string][2]string{
		"status": {strings.Replace(fields, "%s", "yes", 1) + orphan, strings.Replace(fields, "%s", "no", 1)},
		"stop": {`stopped (pid 1234) / The daemon will start again: its launchd plist is gone, but launchd still has the job loaded; run "termp autostart uninstall" to remove the job. / (accepts a relaunch by autostart: true)`,
			"stopped (pid 1234) / (accepts a relaunch by autostart: false)"},
		"autostart uninstall":              {removed, nothing},
		"autostart uninstall --force":      {removed, nothing},
		"setup, start at login off -> off": {setupRemoved, setupOff},
		"setup, start at login on -> off":  {setupRemoved, setupOff},
		"uninstall --all":                  {strings.Replace(all, "%s", removed, 1), strings.Replace(all, "%s", nothing, 1)},
		"uninstall --all --force":          {strings.Replace(all, "%s", removed, 1), strings.Replace(all, "%s", nothing, 1)},
	}
	for _, shape := range blockedShapes("darwin") {
		for _, command := range matrixCommands() {
			texts, listed := want[command.name]
			if !listed {
				continue
			}
			for i, loaded := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s at %s/%s/job loaded %t", shape.kind, shape.at, command.name, loaded), func(t *testing.T) {
					var env *matrixEnv
					var path string
					cell := matrixRun(t, "darwin", matrixState{build: func(t *testing.T, e *matrixEnv) {
						env = e
						env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb") // must not be printed raw
						t.Setenv("HOME", env.home)
						matrixDarwin(nil, loaded, "")(t, env)
						path = shape.build(t, env.home)
					}}, command)
					wantText := strings.Replace(texts[i], "CONFIG", terminaltext.SanitizeSingleLine(filepath.Join(env.home, "config", "termp")), 1)
					if shape.says == inCircle { // the link is still there after the removal
						wantText = strings.Replace(wantText, removed, removed+" / Warning: "+terminaltext.SanitizeSingleLine(path)+shape.says, 1)
					}
					if command.name == "status" && loaded {
						if shape.says == "" {
							wantText += ", or `termp autostart install` to set autostart up again"
						} else {
							wantText += "; " + terminaltext.SanitizeSingleLine(path) + shape.says
						}
					}
					if cell.text != wantText {
						t.Errorf("printed %q\nwant    %q", cell.text, wantText)
					}
					wantChanges := "nothing"
					if loaded && command.name != "status" && command.name != "stop" {
						wantChanges = "bootout"
					}
					if cell.changes != wantChanges {
						t.Errorf("changing calls: %s, want %s", cell.changes, wantChanges)
					}
					if strings.ContainsAny(cell.text, "\x1b\u202e\n") {
						t.Errorf("raw control characters: %q", cell.text)
					}
					for _, advised := range adviceIn(cell.text) {
						if out, err := captureStdout(t, advised.run); err != nil {
							t.Errorf("advised `%s`, which fails: %q", advised.command, matrixOutcome(out, err))
						}
					}
					if shape.says == "" || !loaded {
						return
					}
					if _, err := env.runner.answer("launchctl print job"); err == nil {
						t.Error("the job is still loaded after what was advised or done")
					}
					// The other half of the advice: with the path clear again, an install works. termp left that to the user.
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if out, err := captureStdout(t, func() error { return install([]string{"--force"}) }); err != nil {
						t.Errorf("termp autostart install fails: %q", matrixOutcome(out, err))
					}
				})
			}
		}
	}
}

// Over ssh without a login domain, and under sudo, launchd does not say whether it has the job below a
// blocked path. Setup that ends with start at login off said "removed" there, but removed nothing (#1084).
func TestSetupRemovesNothingBelowABlockedPathWhenLaunchdDoesNotSay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd definitions name Unix paths")
	}
	const (
		off     = "Autostart: already disabled / config: saved with start_at_login = false"
		unknown = "Autostart: left unchanged and may still be on (the reason is printed when setup exits) / config: saved with start_at_login = false / on exit: Warning: setup saved your config but skipped autostart: " +
			"autostart could not be checked, so it was left as it is: launchd did not say whether its job is loaded"
	)
	for session, build := range map[string]func(*testing.T, *matrixEnv){
		"ssh":  matrixDarwin(nil, false, matrixNoDomain("launchctl print job")),
		"sudo": matrixSudo(matrixDarwin(nil, false, "")),
	} {
		for _, shape := range blockedShapes("darwin") {
			for name, from := range map[string]bool{"on -> off": true, "off -> off": false} {
				t.Run(session+"/"+name+"/"+shape.kind+" at "+shape.at, func(t *testing.T) {
					want := unknown
					cell := matrixRun(t, "darwin", matrixState{build: func(t *testing.T, env *matrixEnv) {
						build(t, env)
						shape.build(t, env.home)
						if _, err := os.Stat(service.Manager{GOOS: "darwin"}.DefinitionState().Path); errors.Is(err, os.ErrNotExist) {
							want = off // a missing plist, for which termp knows the answer of such a session
						}
					}}, matrixCommand{setup: true, run: matrixSetup(from, false)})
					if cell.text != want || cell.changes != "nothing" {
						t.Errorf("printed %q, changing calls: %s\nwant    %q, nothing", cell.text, cell.changes, want)
					}
				})
			}
		}
	}
}

// A job that is unloaded after launchd first gave no answer was removed, and setup says so (#1118).
func TestSetupSaysRemovedWhenTheJobIsUnloadedAfterNoAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd definitions name Unix paths")
	}
	for _, shape := range blockedShapes("darwin") {
		t.Run(shape.kind+" at "+shape.at, func(t *testing.T) {
			cell := matrixRun(t, "darwin", matrixState{build: func(t *testing.T, env *matrixEnv) {
				matrixDarwin(nil, true, "")(t, env)
				shape.build(t, env.home)
				answer := env.runner.answer
				env.runner.answer = func(call string) (string, error) {
					if matrixIsQuery(call) && env.runner.summary(false) == "nothing" {
						return "Operation not permitted\n", matrixExit(1)
					}
					return answer(call)
				}
			}}, matrixCommand{setup: true, run: matrixSetup(true, false)})
			if want := "Autostart: removed / config: saved with start_at_login = false"; cell.text != want || cell.changes != "bootout" {
				t.Errorf("printed %q, changing calls: %s\nwant    %q, bootout", cell.text, cell.changes, want)
			}
		})
	}
}

// An install below a blocked path says what blocks it, as enable and disable do, and setup that
// ends with start at login on still keeps the other choices and quotes the same sentence (#1089).
func TestInstallNamesWhatBlocksTheDefinition(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	const skipped = "Autostart: skipped (the reason is printed when setup exits) / config: saved with start_at_login = true / on exit: Warning: setup saved your config but skipped autostart: "
	for _, test := range []struct {
		goos, state, kept string // kept is what setup says about autostart
		build             func(*testing.T, *matrixEnv)
	}{
		{"linux", "no unit", "start at login was not set up: ", matrixLinux(nil, "", true)},
		{"darwin", "job not loaded", "start at login was not set up: ", matrixDarwin(nil, false, "")},
		{"darwin", "job loaded", "autostart was left as it is: ", matrixDarwin(nil, true, "")},
	} {
		for _, shape := range blockedShapes(test.goos) {
			for _, command := range matrixCommands() {
				says, listed := map[string]string{"autostart install": "", "autostart install --force": "", "setup, start at login off -> on": skipped + test.kept}[command.name]
				if !listed || shape.says == "" {
					continue
				}
				t.Run(test.goos+"/"+test.state+"/"+command.name+"/"+shape.kind+" at "+shape.at, func(t *testing.T) {
					var env *matrixEnv
					var path string
					cell := matrixRun(t, test.goos, matrixState{build: func(t *testing.T, e *matrixEnv) {
						env = e
						env.home = filepath.Join(env.home, "a\x1b[31m\n\u202eb") // must not be printed raw
						t.Setenv("HOME", env.home)
						test.build(t, env)
						path = shape.build(t, env.home)
					}}, command)
					_, err := env.manager.Install(env.exe, command.forced)
					var cause *os.PathError
					if !errors.As(err, &cause) {
						t.Fatalf("Install() = %q, without the file error that caused it", err)
					}
					text := cell.text
					if !command.setup {
						text = terminalError(err) // as main prints it
					}
					if want := says + terminaltext.SanitizeSingleLine(path) + shape.says; text != want {
						t.Errorf("printed %q\nwant    %q", text, want)
					}
					if cell.changes != "nothing" || cell.definition != "unchanged" {
						t.Errorf("changing calls: %s, definition: %s; want no change", cell.changes, cell.definition)
					}
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if _, err := env.manager.Install(env.exe, command.forced); err != nil {
						t.Errorf("the install still fails with the path clear: %q", err)
					}
				})
			}
		}
	}
}

// Doing what the text says about what is in the way is enough: an install then works (#1061). Where the text advises an install at once, that works as well.
func TestInstallWorksOnceABlockingLinkIsRemovedOrRestored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	builds := map[string]func(*testing.T, *matrixEnv){"linux": matrixLinux(nil, "", true), "darwin": matrixDarwin(nil, false, "")}
	for goos, build := range builds {
		for _, shape := range blockedShapes(goos) {
			remedies := []string{"remove", "restore"}
			if shape.says == "" {
				remedies = []string{"nothing"}
			} else if shape.kind == "file" || shape.kind == "link to a file" || shape.says == inCircle {
				remedies = []string{"remove"}
			}
			for _, remedy := range remedies {
				t.Run(goos+"/"+shape.kind+" at "+shape.at+"/"+remedy, func(t *testing.T) {
					env := newMatrixEnv(t, goos, matrixState{build: build})
					path := shape.build(t, env.home)
					definition := env.manager.DefinitionState().Path
					var err error
					switch remedy {
					case "remove":
						err = os.Remove(path)
					case "restore":
						target, _ := os.Readlink(path)
						if !filepath.IsAbs(target) {
							target = filepath.Join(filepath.Dir(path), target)
						}
						if err = os.RemoveAll(filepath.Join(env.home, "target")); err != nil {
							break
						}
						if path == definition {
							matrixFile(t, target, nil)
						} else {
							err = os.MkdirAll(target, 0o755)
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					if out, err := captureStdout(t, func() error { return install([]string{"--force"}) }); err != nil {
						t.Errorf("termp autostart install fails: %q", matrixOutcome(out, err))
					}
					if info, err := os.Stat(definition); err != nil || info.Size() == 0 {
						t.Errorf("no definition after the install: %v", err)
					}
				})
			}
		}
	}
}

// Only "not a folder" counts as missing: where termp cannot look, it still fails (#913).
func TestEnableAndDisableStillFailWhereTheDefinitionCannotBeLookedAt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launchd and systemd definitions name Unix paths")
	}
	builds := map[string]func(*testing.T, *matrixEnv){"linux": matrixLinux(nil, "", true), "darwin": matrixDarwin(nil, true, "")}
	for goos, folder := range map[string]string{"linux": ".config/systemd/user", "darwin": "Library/LaunchAgents"} {
		for _, command := range []string{"disable", "enable"} {
			t.Run(goos+"/"+command+"/unreadable folder", func(t *testing.T) {
				env := newMatrixEnv(t, goos, matrixState{build: builds[goos]})
				path := filepath.Join(env.home, folder)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if os.Geteuid() == 0 {
					t.Skip("root ignores folder permissions")
				}
				if err := os.Mkdir(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
				text, changes, stops, err := enableOrDisable(t, command, env)
				if err == nil || strings.Contains(text, "not installed") || changes != "nothing" || stops != 0 {
					t.Errorf("printed %q, changing calls: %s, daemon stops: %d; want only an error", text, changes, stops)
				}
			})
		}
	}
}
