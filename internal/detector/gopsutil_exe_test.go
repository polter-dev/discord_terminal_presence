package detector

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

func TestStartedExe(t *testing.T) {
	present := filepath.Join(t.TempDir(), "tool (deleted)")
	if err := os.WriteFile(present, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ goos, exe, want string }{
		{"linux", "/opt/a/tool", "/opt/a/tool"},
		{"linux", "/opt/a/tool (deleted)", "/opt/a/tool"},
		{"linux", "/opt/a/tool (deleted) (deleted)", "/opt/a/tool (deleted)"},
		{"linux", "/opt/a (deleted)/tool", "/opt/a (deleted)/tool"},
		{"linux", "", ""},
		{"linux", present, present},
		{"linux", present + " (deleted)", present},
		{"darwin", "/opt/a/tool (deleted)", "/opt/a/tool (deleted)"},
		{"windows", `C:\a\tool (deleted)`, `C:\a\tool (deleted)`},
	} {
		if got := startedExe(tt.goos, tt.exe); got != tt.want {
			t.Errorf("startedExe(%q, %q) = %q, want %q", tt.goos, tt.exe, got, tt.want)
		}
	}
}

// TestRunKeepsDetectionWhenExecutableIsReplaced marks the executable as deleted
// between two scans, as Linux does after a package upgrade (#1017).
func TestRunKeepsDetectionWhenExecutableIsReplaced(t *testing.T) {
	reg, err := registry.New(registry.Tool{ID: "acme", DisplayName: "Acme", Match: registry.MatchSpec{Regex: "^/opt/acme/bin/acme$"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, exe string
		argv      []string
		want      string
	}{
		{"amp", "/home/me/.amp/bin/amp", []string{"amp"}, "amp"},
		{"kilo", "/home/me/.kilo/bin/kilo", []string{"kilo"}, "kilo-cli"},
		{"acme", "/opt/acme/bin/acme", []string{"acme"}, "acme"},
		{"acme", "/opt/acme/bin/acme", []string{"bin/acme"}, "acme"},
		{"nvim", "/usr/bin/nvim", []string{"nvim"}, "nvim"},
		{"crush", "/home/me/.cargo/bin/crush", []string{"crush"}, ""},
		{"fresh", "/home/me/go/bin/fresh", []string{"fresh"}, ""},
		// A process title: the last word is an argument, not the program (#690).
		{"worker", "/usr/bin/worker", []string{"worker --dir /w/claude", ""}, ""},
	} {
		t.Run(tt.exe+" as "+tt.argv[0], func(t *testing.T) {
			scan := func(link string) []Process {
				proc := scannedProcess(tt.name, startedExe("linux", link), tt.argv...)
				proc.Pid = 4242
				proc.CreateTime = time.Unix(1_700_000_000, 0)
				proc.TTY = TTYInfo{State: TTYResolved, Path: "/dev/pts/1"}
				return []Process{proc}
			}
			marked := scan(tt.exe + " (deleted)")
			lister := newChannelLister(scan(tt.exe), marked, marked, marked)
			config := Config{ScanInterval: time.Millisecond, DebounceCycles: 1}
			det, err := New(reg, lister, config)
			if err != nil {
				t.Fatal(err)
			}
			det.presenceStatePath = filepath.Join(t.TempDir(), "presence.json")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			out := det.RunReadOnly(ctx)
			before := <-out
			for len(lister.snapshots) > 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			// A reload emits the current detection even if it did not change.
			if err := det.Reconfigure(ctx, reg, config); err != nil {
				t.Fatal(err)
			}
			after := <-out
			if before.Tool.ID != tt.want || after.Tool.ID != tt.want {
				t.Errorf("before = %q, after = %q, want %q", before.Tool.ID, after.Tool.ID, tt.want)
			}
			if !after.StartedAt.Equal(before.StartedAt) {
				t.Errorf("start time changed from %v to %v", before.StartedAt, after.StartedAt)
			}
		})
	}
}
