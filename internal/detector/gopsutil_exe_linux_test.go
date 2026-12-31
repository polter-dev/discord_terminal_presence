package detector

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestListerReadsReplacedExecutable runs the real lister over a fake /proc, before
// and after the kernel marks the executable of a running process as deleted (#1017).
func TestListerReadsReplacedExecutable(t *testing.T) {
	reg, err := registry.New(registry.Tool{ID: "acme", DisplayName: "Acme", Match: registry.MatchSpec{Regex: "^/opt/acme/bin/acme$"}})
	if err != nil {
		t.Fatal(err)
	}
	proc := t.TempDir()
	pid := os.Getpid() // gopsutil signals the pid to see that it exists
	dir := filepath.Join(proc, fmt.Sprint(pid))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_PROC", proc)

	present := filepath.Join(t.TempDir(), "amp (deleted)")
	if err := os.WriteFile(present, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, link, exe, tool string }{
		{"amp", "/home/me/.amp/bin/amp", "/home/me/.amp/bin/amp", "amp"},
		{"amp", "/home/me/.amp/bin/amp (deleted)", "/home/me/.amp/bin/amp", "amp"},
		{"kilo", "/home/me/.kilo/bin/kilo (deleted)", "/home/me/.kilo/bin/kilo", "kilo-cli"},
		{"acme", "/opt/acme/bin/acme (deleted)", "/opt/acme/bin/acme", "acme"},
		{"crush", "/home/me/.cargo/bin/crush (deleted)", "/home/me/.cargo/bin/crush", ""},
		{"fresh", "/home/me/go/bin/fresh (deleted)", "/home/me/go/bin/fresh", ""},
		{"probe", present, present, ""},
	} {
		t.Run(tt.link, func(t *testing.T) {
			for file, content := range map[string]string{
				"status":  "Name:\t" + tt.name + "\n",
				"cmdline": tt.name + "\x00",
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(dir, "exe")
			if err := os.Symlink(tt.link, link); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(link)

			lister := NewGopsutilLister()
			for method, list := range map[string]func() ([]Process, error){"List": lister.List, "ListIdentities": lister.ListIdentities} {
				processes, err := list()
				if err != nil || len(processes) != 1 {
					t.Fatalf("%s = %d processes, %v; want the fake one", method, len(processes), err)
				}
				if got := processes[0]; got.Exe != tt.exe || matchID(reg, got) != tt.tool {
					t.Errorf("%s: exe = %q, tool = %q; want %q, %q", method, got.Exe, matchID(reg, got), tt.exe, tt.tool)
				}
			}
		})
	}
}
