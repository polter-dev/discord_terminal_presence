package tui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
)

// A save-and-quit confirmed while a save is running still saves every edit and quits (#990).
func TestSettingsQuitConfirmedDuringSave(t *testing.T) {
	// Words that are not plain keys. "a" and "b" each flip one setting in the open Global column.
	words := map[string][]string{
		"a":       {" "},
		"b":       {"down", "down", " ", "up", "up"},
		"top-esc": {"esc", "esc"},
		"yes":     {"enter"},
		"no":      {"right", "enter"},
		"discard": {"right", "enter", "left", "enter"},
	}
	type test struct {
		steps  string // "land" and "fail" end the running save; nothing else does
		quit   bool   // at the last step, never earlier
		writes string // the settings that differ from the defaults in each write, in order
	}
	tests := []test{
		// Answers that leave the running save as it was: only its own quit counts.
		{"a s b q esc land", false, "a"},
		{"a s b q no enter land", false, "a"},
		{"a q yes b q esc land land", true, "a ab"},
		{"a q yes b q no enter land land", true, "a ab"},
	}
	for _, running := range []string{"s", "q yes"} { // how the running save was started
		for _, tt := range []test{
			{"q yes land", true, "a"},
			{"top-esc yes land", true, "a"},
			{"b q yes land land", true, "a ab"},
			{"b top-esc yes land land", true, "a ab"},
			{"b b q yes land", true, "a"},
			{"q yes b b land", true, "a"},
			{"q yes b land land", true, "a ab"},
			{"q yes b land a land b land land", true, "a ab b -"},
			{"b q yes land a q yes land land", true, "a ab b"},
			{"b q yes q yes land land", true, "a ab"},
			{"b q yes q esc land land", true, "a ab"},
			{"b q yes s land land", true, "a ab"},
			{"b q yes fail", false, ""},
			{"b q yes fail s land", false, "ab"},
			{"b q yes land fail", false, "a"},
			{"b q yes land q yes fail s land", false, "a ab"},
			// These leave at once; the write that was running is not changed by it.
			{"b q discard", true, "a"},
			{"b q yes q discard", true, "a"},
			{"b q yes ctrl+c", true, "a"},
			{"b q yes q ctrl+c", true, "a"},
		} {
			tests = append(tests, test{"a " + running + " " + tt.steps, tt.quit, tt.writes})
		}
	}

	for _, tt := range tests {
		t.Run(tt.steps, func(t *testing.T) {
			var writes []string
			var saveErr error
			base := config.Default()
			model := NewSettingsModel(base, nil, nil, func(cfg config.Config) error {
				if saveErr != nil {
					return saveErr
				}
				changed := ""
				if cfg.Enabled != base.Enabled {
					changed += "a"
				}
				if cfg.AutoUpdate != base.AutoUpdate {
					changed += "b"
				}
				if changed == "" {
					changed = "-"
				}
				writes = append(writes, changed)
				return nil
			}, nil)
			var running tea.Cmd
			send := func(step string, msg tea.Msg) {
				t.Helper()
				if model.quitting {
					t.Fatalf("quit before %q, writes %q", step, writes)
				}
				updated, cmd := model.Update(msg)
				model = updated.(Model)
				switch {
				case model.quitting:
					if cmd == nil || !reflect.DeepEqual(cmd(), tea.Quit()) {
						t.Fatalf("%q: quitting without tea.Quit", step)
					}
				case cmd != nil:
					if running != nil {
						t.Fatalf("%q started a second save next to a running one", step)
					}
					running = cmd
				}
				if running != nil && !model.quitting && model.confirm == nil && !strings.Contains(ansi.Strip(model.View()), "Saving…") {
					t.Errorf("after %q the screen does not say that it is saving:\n%s", step, ansi.Strip(model.View()))
				}
			}
			send("size", tea.WindowSizeMsg{Width: 80, Height: 24})
			model = openCategory(t, model, "Global")
			for _, step := range strings.Fields(tt.steps) {
				if step == "land" || step == "fail" {
					if running == nil {
						t.Fatalf("no save is running at %q, quitting=%t writes=%q", step, model.quitting, writes)
					}
					saveErr = nil
					if step == "fail" {
						saveErr = errors.New("disk full")
					}
					result := running()
					running = nil
					send(step, result)
					if shown := strings.Contains(ansi.Strip(model.View()), "save failed: disk full"); shown != (step == "fail") {
						t.Errorf("after %q: save error shown = %t", step, shown)
					}
					continue
				}
				keys := words[step]
				if keys == nil {
					keys = []string{step}
				}
				for _, k := range keys {
					send(step, key(k))
				}
			}
			if model.quitting && running != nil {
				running() // the write that was running when the user left
			} else if running != nil {
				t.Error("a save is still running at the end")
			}
			if got := strings.Join(writes, " "); model.quitting != tt.quit || got != tt.writes {
				t.Errorf("quitting=%t writes=%q, want %t %q", model.quitting, got, tt.quit, tt.writes)
			}
		})
	}
}
