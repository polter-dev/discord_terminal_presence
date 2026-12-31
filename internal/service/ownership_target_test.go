package service

import (
	"os"
	"path/filepath"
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
	current := unixPath(filepath.Join(t.TempDir(), "termp"))
	ownArguments := `<key>ProgramArguments</key><array><string>` + current + `</string><string>start</string></array>`
	definitions := []struct {
		name, goos, content string
	}{
		{"linux relative ExecStart", "linux", "[Service]\nExecStart=my-presence --quiet\n"},
		{"linux ExecStart with only a prefix", "linux", "[Service]\nExecStart=-\n"},
		{"darwin relative ProgramArguments", "darwin", plistWith(`<key>ProgramArguments</key><array><string>my-presence</string></array>`)},
		{"darwin Program before ProgramArguments", "darwin", plistWith(`<key>Program</key><string>/opt/other/wrapper</string>` + ownArguments)},
		{"darwin Program after ProgramArguments", "darwin", plistWith(ownArguments + `<key>Program</key><string>/opt/other/wrapper</string>`)},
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
				path := writeDefinition(t, definition.goos, definition.content)
				runner := &recordingRunner{}
				state, err := run(Manager{GOOS: definition.goos, Runner: runner, Executable: current})
				if err == nil || !strings.Contains(err.Error(), "--force") || !state.ForeignTask || state.Installed {
					t.Errorf("state = %+v, error = %v, want a refusal naming --force", state, err)
				}
				if len(runner.calls) != 0 {
					t.Errorf("service manager calls = %q, want none", runner.calls)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != definition.content {
					t.Errorf("definition changed without --force: %q, %v", got, err)
				}
			})
		}
	}
}

// The release fixtures are the definitions v0.1.0 to v0.1.4 wrote, spelled out
// so that a template change cannot hide a break in recognising them.
func TestUnixOwnDefinitionsStayOwned(t *testing.T) {
	current := filepath.Join(t.TempDir(), "termp")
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
		name, goos, executable, content string
	}{
		{"darwin v0.1.0", "darwin", current, release("", "/Users/someone/Library/Logs/termp.log")},
		{"darwin v0.1.1 to v0.1.4", "darwin", current, release("\n\t\t<string>--internal-daemon-log</string>", "/dev/null")},
		{"linux v0.1.0 to v0.1.4", "linux", current, `[Unit]
Description=termp Discord Rich Presence daemon

[Service]
ExecStart=` + systemdEscapeExecArg(current) + ` start --foreground
Restart=on-failure

[Install]
WantedBy=default.target
`},
		{"darwin Program with a bare argv[0]", "darwin", current, plistWith(`<key>Program</key><string>` + current + `</string><key>ProgramArguments</key><array><string>termp</string><string>start</string></array>`)},
		{"darwin environment variable called Program", "darwin", current, plistWith(`<key>ProgramArguments</key><array><string>` + current + `</string></array><key>EnvironmentVariables</key><dict><key>Program</key><string>/opt/other/tool</string></dict>`)},
		// The plist reader trims its target, so termp's own path has to be trimmed too (#962).
		{"darwin file name ending in white space", "darwin", current + " ", plistWith(`<key>ProgramArguments</key><array><string>` + current + ` </string><string>start</string></array>`)},
	} {
		t.Run(definition.name, func(t *testing.T) {
			path := writeDefinition(t, definition.goos, definition.content)
			manager := Manager{GOOS: definition.goos, Runner: &recordingRunner{}, Executable: definition.executable}
			if state := manager.Status(); !state.Installed || state.ForeignTask {
				t.Fatalf("Status() = %+v, want an owned definition", state)
			}
			if _, err := manager.Uninstall(false); err != nil {
				t.Fatalf("Uninstall() error = %v, want no --force needed", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("Uninstall() left the definition: %v", err)
			}
		})
	}
}
