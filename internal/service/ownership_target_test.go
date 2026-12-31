package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeDefinition(t *testing.T, goos, content string) string {
	t.Helper()
	fakeHome(t)
	path, err := systemdUnitPath()
	if goos == "darwin" {
		path, err = launchAgentPath()
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func plistWith(keys string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	` + keys + `
	<key>RunAtLoad</key>
	<true/>
</dict>
</plist>
`
}

// A definition that does not provably run this termp must not be changed
// without --force (#729).
func TestUnixUnprovenTargetsRequireForce(t *testing.T) {
	folder := t.TempDir()
	current := unixPath(filepath.Join(folder, "termp"))
	hardLink, otherCase := unixPath(filepath.Join(folder, "presence")), unixPath(filepath.Join(folder, "TERMP"))
	if runtime.GOOS != "windows" { // where unixPath names no real file
		if err := os.WriteFile(current, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(current, hardLink); err != nil {
			t.Fatal(err)
		}
		// The relative name leads to termp from here, but not from the service manager.
		t.Chdir(folder)
		if err := os.Symlink(current, "my-presence"); err != nil {
			t.Fatal(err)
		}
	}
	ownArguments := `<key>ProgramArguments</key><array><string>` + current + `</string><string>start</string></array>`
	definitions := []struct {
		name, goos, content string
		sameFile            string // another path of termp's file, which the row needs
	}{
		{"linux relative ExecStart", "linux", "[Service]\nExecStart=my-presence --quiet\n", ""},
		{"linux ExecStart with only a prefix", "linux", "[Service]\nExecStart=-\n", ""},
		{"darwin relative ProgramArguments", "darwin", plistWith(`<key>ProgramArguments</key><array><string>my-presence</string></array>`), ""},
		{"darwin Program before ProgramArguments", "darwin", plistWith(`<key>Program</key><string>/opt/other/wrapper</string>` + ownArguments), ""},
		{"darwin Program after ProgramArguments", "darwin", plistWith(ownArguments + `<key>Program</key><string>/opt/other/wrapper</string>`), ""},
		// Apple's parser keeps white space in keys and values, so launchd runs another file (#1044).
		{"darwin padded Program key", "darwin", plistWith(`<key> Program </key><string>` + current + `</string><key>ProgramArguments</key><array><string>/opt/other/tool</string></array>`), ""},
		{"darwin padded ProgramArguments key", "darwin", plistWith(strings.Replace(ownArguments, "<key>", "<key>\n", 1)), ""},
		{"darwin padded Program", "darwin", plistWith(`<key>Program</key><string>` + current + ` </string>`), ""},
		{"darwin padded first ProgramArguments entry", "darwin", plistWith(`<key>ProgramArguments</key><array><string>` + current + ` </string><string>start</string></array>`), ""},
		{"darwin white space as Program", "darwin", plistWith(`<key>Program</key><string>  </string>`), ""},
		{"darwin white space as first ProgramArguments entry", "darwin", plistWith(`<key>ProgramArguments</key><array><string> </string><string>start</string></array>`), ""},
		// The last of two equal keys wins, as in Apple's parser.
		{"darwin duplicate Program, white space last", "darwin", plistWith(`<key>Program</key><string>` + current + `</string><key>Program</key><string>  </string>`), ""},
		{"darwin duplicate Program, another program last", "darwin", plistWith(`<key>Program</key><string>` + current + `</string><key>Program</key><string>/opt/other/tool</string>`), ""},
		// Case counts, and only symlinks are followed, so another name of termp's own file
		// does not prove ownership (#1040).
		{"linux hard link to termp", "linux", "[Service]\nExecStart=" + hardLink + " start\n", hardLink},
		{"darwin termp in another case", "darwin", plistWith(`<key>Program</key><string>` + otherCase + `</string>`), otherCase},
	}
	actions := map[string]func(Manager) (State, error){
		"install":   func(m Manager) (State, error) { return m.Install(current, false) },
		"uninstall": func(m Manager) (State, error) { return m.Uninstall(false) },
		"enable":    Manager.Enable,
		"disable":   Manager.Disable,
	}
	for _, definition := range definitions {
		for name, run := range actions {
			t.Run(definition.name+"/"+name, func(t *testing.T) {
				if definition.sameFile != "" {
					own, ownErr := os.Stat(current)
					other, otherErr := os.Stat(definition.sameFile)
					if ownErr != nil || otherErr != nil || !os.SameFile(own, other) {
						t.Skipf("%q is not termp's file on this system", definition.sameFile)
					}
				}
				path := writeDefinition(t, definition.goos, definition.content)
				runner := &recordingRunner{}
				manager := Manager{GOOS: definition.goos, Runner: runner, Executable: current}
				if state := manager.Status(); !state.ForeignTask || state.Installed {
					t.Errorf("Status() = %+v, want a definition that is not termp's own", state)
				}
				state, err := run(manager)
				if err == nil || !strings.Contains(err.Error(), "--force") || !state.ForeignTask || state.Installed {
					t.Errorf("state = %+v, error = %v, want a refusal naming --force", state, err)
				}
				if len(runner.calls) != 0 {
					t.Errorf("service manager calls = %q, want none", runner.calls)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != definition.content {
					t.Errorf("definition changed without --force: %q, %v", got, err)
				}
				if name == "uninstall" {
					if _, err := manager.Uninstall(true); err != nil {
						t.Errorf("Uninstall with --force: %v", err)
					}
				} else if state, err := manager.Install(current, true); err != nil || !state.Installed || state.ForeignTask {
					t.Errorf("Install with --force: state = %+v, error = %v", state, err)
				}
			})
		}
	}
}

// The release fixtures are the definitions v0.1.0 to v0.1.4 wrote, spelled out
// so that a template change cannot hide a break in recognising them.
func TestUnixOwnDefinitionsStayOwned(t *testing.T) {
	current := filepath.Join(t.TempDir(), "termp")
	paddedLink := filepath.Join(filepath.Dir(current), "presence ")
	if runtime.GOOS != "windows" { // where a file name cannot end in a space
		if err := os.WriteFile(current, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(current, paddedLink); err != nil {
			t.Fatal(err)
		}
	}
	release := func(extraArgument, log string) string {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>dev.termp.daemon</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + current + `</string>
		<string>start</string>
		<string>--foreground</string>` + extraArgument + `
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>` + log + `</string>
	<key>StandardErrorPath</key>
	<string>` + log + `</string>
</dict>
</plist>
`
	}
	for _, definition := range []struct {
		name, goos, executable, content, dropIn string
	}{
		{"darwin v0.1.0", "darwin", current, release("", "/Users/someone/Library/Logs/termp.log"), ""},
		{"darwin v0.1.1 to v0.1.4", "darwin", current, release("\n\t\t<string>--internal-daemon-log</string>", "/dev/null"), ""},
		{"linux v0.1.0 to v0.1.4", "linux", current, `[Unit]
Description=termp Discord Rich Presence daemon

[Service]
ExecStart=` + systemdEscapeExecArg(current) + ` start --foreground
Restart=on-failure

[Install]
WantedBy=default.target
`, ""},
		{"darwin Program with a bare argv[0]", "darwin", current, plistWith(`<key>Program</key><string>` + current + `</string><key>ProgramArguments</key><array><string>termp</string><string>start</string></array>`), ""},
		{"darwin environment variable called Program", "darwin", current, plistWith(`<key>ProgramArguments</key><array><string>` + current + `</string></array><key>EnvironmentVariables</key><dict><key>Program</key><string>/opt/other/tool</string></dict>`), ""},
		// White space is part of the file name, in the plist and in termp's own path (#962, #1044).
		{"darwin file name ending in white space", "darwin", current + " ", plistWith(`<key>ProgramArguments</key><array><string>` + current + ` </string><string>start</string></array>`), ""},
		// Apple's parser yields the unpadded key as Program; the padded one is another key, unknown to launchd (#1044).
		{"darwin padded key after Program", "darwin", current, plistWith(`<key>Program</key><string>` + current + `</string><key> Program </key><string>/opt/other/tool</string>`), ""},
		// The name with the space is a real link, and it leads to termp, as any other link may (#938).
		{"darwin link whose name ends in white space", "darwin", current, plistWith(`<key>Program</key><string>` + paddedLink + `</string>`), ""},
		// The same, with the space in termp's own name.
		{"darwin link to a termp whose name ends in white space", "darwin", paddedLink, plistWith(`<key>Program</key><string>` + current + `</string>`), ""},
		// The last of two equal keys wins, as in Apple's parser, whatever the first one holds.
		{"darwin duplicate Program, termp last", "darwin", current, plistWith(`<key>Program</key><string>/opt/other/tool</string><key>Program</key><string>` + current + `</string>`), ""},
		{"darwin duplicate Program, white space first", "darwin", current, plistWith(`<key>Program</key><string>  </string><key>Program</key><string>` + current + `</string>`), ""},
		// systemd keeps the white space too, also when it applies a drop-in (#1040).
		{"linux file name ending in white space", "linux", current + " ", "[Service]\nExecStart=" + systemdEscapeExecArg(current+" ") + " start\n", "[Service]\nRestart=always\n"},
		// Hand-written (#1040). macOS runs nothing from the first; systemd ignores this white space.
		{"darwin trailing slash", "darwin", current, plistWith(`<key>Program</key><string>` + current + `/</string>`), ""},
		{"linux white space around lines and the key", "linux", current, " [Service] \n \n\tExecStart = " + systemdEscapeExecArg(current) + " start\n", ""},
		{"linux continued empty last line", "linux", current, "[Service]\nExecStart=" + systemdEscapeExecArg(current) + " start\n\\", ""},
	} {
		t.Run(definition.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(definition.content+definition.executable, paddedLink) {
				t.Skip("a file name cannot end in a space here")
			}
			path := writeDefinition(t, definition.goos, definition.content)
			if definition.dropIn != "" {
				if err := os.Mkdir(path+".d", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path+".d", "user.conf"), []byte(definition.dropIn), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			requireOwned(t, Manager{GOOS: definition.goos, Runner: &recordingRunner{}, Executable: definition.executable}, path)
		})
	}
}

func requireOwned(t *testing.T, manager Manager, path string) {
	t.Helper()
	if state := manager.Status(); !state.Installed || state.ForeignTask {
		t.Fatalf("Status() = %+v, want an owned definition", state)
	}
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("Uninstall() error = %v, want no --force needed", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Uninstall() left the definition: %v", err)
	}
}
