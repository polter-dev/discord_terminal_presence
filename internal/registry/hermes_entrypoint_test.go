package registry

import "testing"

// TestHermesEntrypointIgnoresCase covers #743: on a case-insensitive file system
// "Hermes" starts the hermes script in a clone's virtualenv, and argv keeps the
// name as typed. Other Python runs there must still not match (#693).
func TestHermesEntrypointIgnoresCase(t *testing.T) {
	registry, err := New()
	if err != nil {
		t.Fatal(err)
	}
	const (
		macExe = "/Users/me/.hermes/tools/python-3.14.9+20261021-darwin-arm64/bin/python3.14"
		macBin = "/Users/me/src/hermes-fork/.venv/bin/"
		winExe = `C:\Users\me\AppData\Local\hermes\tools\python-3.14.9+20261021-windows-x64\python.exe`
		winBin = `C:\src\hermes-agent\.venv\Scripts\`
	)
	tests := []struct {
		name, exe string
		argv      []string
		want      bool
	}{
		// The macOS shapes were captured from a stand-in clone, the Windows ones were not.
		{"macOS Hermes", macExe, []string{macBin + "python", macBin + "Hermes"}, true},
		{"macOS HERMES", macExe, []string{macBin + "python", macBin + "HERMES"}, true},
		{"Windows HERMES.EXE", winExe, []string{winBin + "python.exe", winBin + "HERMES.EXE"}, true},

		{"REPL", macExe, []string{macBin + "python"}, false},
		{"inline code", macExe, []string{macBin + "python", "-c", "print(1)"}, false},
		{"other script", macExe, []string{macBin + "python", macBin + "Ruff"}, false},
		{"longer name", macExe, []string{macBin + "python", macBin + "Hermes-Tools"}, false},
		{"Hermes as an argument", macExe, []string{macBin + "python", "script.sh", "Hermes"}, false},
		{"Windows other script", winExe, []string{winBin + "python.exe", winBin + "RUFF.EXE"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, _ := registry.MatchProcess(ProcessInfo{Name: "python3.14", Exe: tt.exe, Argv0: tt.argv[0], Argv: tt.argv})
			if got := tool.ID == "hermes-agent"; got != tt.want {
				t.Fatalf("argv %q: got %q, want Hermes Agent: %v", tt.argv, tool.ID, tt.want)
			}
		})
	}
}
