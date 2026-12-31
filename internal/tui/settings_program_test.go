package tui

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
)

// keyProbe is the settings model with a report after every handled key.
type keyProbe struct {
	Model
	handled chan Model
}

func (p keyProbe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	updated, cmd := p.Model.Update(msg)
	p.Model = updated.(Model)
	if _, ok := msg.(tea.KeyMsg); ok {
		p.handled <- p.Model
	}
	return p, cmd
}

// A real program with a real config file returns from a normal quit only when the running save has
// landed, and the file then holds what the screen showed or what the user answered (#995).
func TestSettingsProgramWaitsForRunningSave(t *testing.T) {
	const yes, no = "\r", "\x1b[C"
	tests := []struct {
		name    string
		keys    []string
		leaves  bool // the last key ends the program although the save is still held
		enabled bool // in the file at the end; the default is true
	}{
		{"undone edit, save", []string{" ", "s", " ", "q", yes}, false, true},
		{"undone edit, discard", []string{" ", "s", " ", "q", no, "\r", "\x1b[D", "\r"}, false, false},
		{"saved edit", []string{" ", "s", "q"}, false, false},
		{"ctrl+c", []string{" ", "s", " ", "\x03"}, true, false},
		{"ctrl+c while waiting", []string{" ", "s", "q", "\x03"}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			t.Log("config file:", path)
			started, release, written := make(chan struct{}, 2), make(chan struct{}), make(chan struct{}, 2)
			model := NewSettingsModel(config.Default(), nil, nil, func(cfg config.Config) error {
				started <- struct{}{}
				<-release
				err := config.Save(cfg, path)
				written <- struct{}{}
				return err
			}, nil)
			probe := keyProbe{openCategory(t, model, "Global"), make(chan Model)}
			input, keys := io.Pipe()
			defer keys.Close()
			done := make(chan error, 1)
			go func() {
				_, err := tea.NewProgram(probe, tea.WithAltScreen(), tea.WithInput(input), tea.WithOutput(io.Discard)).Run()
				done <- err
			}()
			// file names the state of the saved setting, or "" when there is no file.
			file := func() string {
				data, _ := os.ReadFile(path)
				for _, line := range strings.Split(string(data), "\n") {
					if strings.HasPrefix(line, "enabled = ") {
						return line
					}
				}
				return ""
			}
			for i, k := range tt.keys {
				if _, err := io.WriteString(keys, k); err != nil {
					t.Fatal(err)
				}
				after := <-probe.handled
				if k == "s" {
					<-started
				}
				if leaves := tt.leaves && i == len(tt.keys)-1; after.quitting != leaves {
					if after.quitting {
						<-done
						close(release)
						<-written
					}
					t.Fatalf("key %d (%q): program ended while the save was held = %t, want %t; the file then gets %q", i, k, after.quitting, leaves, file())
				}
			}
			if tt.leaves {
				<-done
				if got := file(); got != "" {
					t.Errorf("the held save already wrote %q", got)
				}
				close(release)
				<-written
			} else {
				close(release)
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the program did not end after the save landed")
				}
			}

			if got, want := file(), fmt.Sprintf("enabled = %t", tt.enabled); got != want {
				t.Errorf("file has %q, want %q", got, want)
			}
			if left, _ := filepath.Glob(path + ".tmp-*"); len(left) > 0 {
				t.Errorf("left behind: %q", left)
			}
		})
	}
}
