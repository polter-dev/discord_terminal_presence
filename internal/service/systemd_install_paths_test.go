package service

import (
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// generatedInstallPath is mostly an ordinary path, with one name in some from hostile.
func generatedInstallPath(random *rand.Rand) string {
	plain := strings.Split(`a b Z 0 7 . - _ + @ : ! | = , ~ # ; & ( ) [ ] * ? < > ^ $ $HOME % %h %% é ß ñ 日 🙂`, " ")
	plain = append(plain, " ", "  ", " ; ", " # ", "\u00a0", "\u3000", "\u0085", "\u2028", "termp", "Program Files")
	hostile := []string{"'", `"`, `\`, `\x20`, `\\`, "\t", "\n", "\r", "\v", "\x01", "\x1b", "\x7f", "\x00", "\xff", "\xc3",
		"\xc2", "\ufeff", "\ufdd0", "\uffff", "\U0001fffe", "$$", "${HOME}", strings.Repeat("n", 256)}
	path := ""
	for range 1 + random.Intn(4) {
		name := ""
		for range 1 + random.Intn(8) {
			name += plain[random.Intn(len(plain))]
		}
		if random.Intn(8) == 0 {
			at := random.Intn(len(name) + 1)
			name = name[:at] + hostile[random.Intn(len(hostile))] + name[at:]
		}
		if name == "." || name == ".." { // ResolveExecutable returns a clean path
			name = "termp"
		}
		path += "/" + name
	}
	return path
}

// #941: install takes exactly the paths that systemd runs unchanged and that termp reads
// back as its own, and refuses the rest.
func TestSystemdInstallTakesWhatSystemdRuns(t *testing.T) {
	random := rand.New(rand.NewSource(941))
	accepted, refused := 0, 0
	for i := 0; i < 30000; i++ {
		exe := generatedInstallPath(random)
		runs := false
		if written, err := BuildSystemdUnit(exe); err == nil {
			path, argv, err := systemdWouldRun(string(written))
			runs = err == nil && path == exe && slices.Equal(argv, []string{exe, "start", "--foreground"})
		}
		unit, err := systemdInstallUnit(exe)
		if err != nil {
			refused++
			if runs && !strings.Contains(exe, "\ufeff") {
				t.Fatalf("%q is refused, but systemd runs it", exe)
			}
			continue
		}
		accepted++
		if !runs {
			t.Fatalf("%q is taken, but systemd does not run it:\n%s", exe, unit)
		}
		if got, err := systemdUnitExecutable(unit); err != nil || got != exe {
			t.Fatalf("%q reads back as %q, %v", exe, got, err)
		}
		if accepted%100 != 0 {
			continue
		}
		// The same through the real actions, none of which needs --force.
		home := fakeHome(t)
		manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: exe}
		for _, action := range []func() (State, error){
			func() (State, error) { return manager.Install(exe, false) },
			func() (State, error) { return manager.Install(exe, false) },
			manager.Enable, manager.Disable,
		} {
			if state, err := action(); err != nil || !state.Installed || state.ForeignTask {
				t.Fatalf("%q: state = %+v, %v; want termp's own unit", exe, state, err)
			}
		}
		file := filepath.Join(home, ".config", "systemd", "user", ServiceName)
		if got, err := os.ReadFile(file); err != nil || string(got) != string(unit) {
			t.Fatalf("%q: unit = %q, %v; want %q", exe, got, err, unit)
		}
		if _, err := manager.Uninstall(false); err != nil {
			t.Fatalf("%q: Uninstall() error = %v", exe, err)
		}
	}
	t.Logf("%d paths taken, %d refused", accepted, refused)
	if accepted < 10000 || refused < 5000 {
		t.Errorf("%d paths taken and %d refused, want more of both", accepted, refused)
	}
}
