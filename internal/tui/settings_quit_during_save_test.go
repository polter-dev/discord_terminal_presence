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

// A save-and-quit confirmed while a save is running still saves every edit and quits (#990). Any
// other normal quit waits for the running save, and asks when the screen differs from it (#995).
func TestSettingsQuitConfirmedDuringSave(t *testing.T) {
	// Words that are not plain keys. "a" and "b" each flip one setting in the open Global column.
	words := map[string][]string{
		"a":       {" "},
		"b":       {"down", "down", " ", "up", "up"},
		"field":   {"down", "enter"}, // opens the "Scan interval" text field
		"top-esc": {"esc", "esc"},
		"yes":     {"enter"},
		"no":      {"right", "enter"},
		"confirm": {"left", "enter"},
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
		{"a s field 9 ctrl+c", true, "a"},
		// A save that fails behind either question closes it and shows the error (#1010).
		{"a s b q fail", false, ""},
		{"a s b q fail discard", false, ""},
		{"a s b q no fail", false, ""},
		{"a s b q no fail confirm", false, ""},
		{"a s b q fail s land", false, "ab"},
		{"a s b q no fail q yes land", true, "ab"},
	}
	// After Yes only Ctrl+C acts until every save has landed, so no edit, second question or text
	// typed into a field can be lost (#1010).
	for _, keys := range []string{"", "b", "a", "field 9", "s", "q", "top-esc", "q esc", "q yes", "q discard"} {
		tests = append(tests,
			test{"a q yes " + keys + " land", true, "a"},
			test{"a q yes " + keys + " fail", false, ""},
			test{"a q yes " + keys + " fail s land", false, "a"},
			test{"a q yes " + keys + " ctrl+c", true, "a"},
			test{"a s b q yes " + keys + " land " + keys + " land", true, "a ab"},
			test{"a s b q yes " + keys + " land " + keys + " fail", false, "a"},
			test{"a s b q yes " + keys + " land " + keys + " ctrl+c", true, "a ab"},
		)
	}
	for _, tt := range []test{
		{"q yes land", true, "a"},
		{"top-esc yes land", true, "a"},
		{"b q yes land land", true, "a ab"},
		{"b top-esc yes land land", true, "a ab"},
		{"b b q yes land", true, "a"},
		{"q yes b b land", true, "a"},
		// The screen equals the running save: q waits for it without a question, and only
		// Ctrl+C acts meanwhile.
		{"q land", true, "a"},
		{"top-esc land", true, "a"},
		{"b b q land", true, "a"},
		{"q b s q esc land", true, "a"},
		{"q fail", false, ""},
		{"q fail b q yes land", true, "ab"},
		{"q ctrl+c", true, "a"},
		// An edit undone while it is being saved.
		{"a q yes land land", true, "a -"},
		{"a top-esc yes land land", true, "a -"},
		{"a q discard land", true, "a"},
		{"a q yes fail", false, ""},
		{"a q ctrl+c", true, "a"},
		{"b q yes land a q yes land", true, "a ab"},
		{"b q yes q yes land land", true, "a ab"},
		{"b q yes q esc land land", true, "a ab"},
		{"b q yes s land land", true, "a ab"},
		{"b q yes fail", false, ""},
		{"b q yes fail s land", false, "ab"},
		{"b q yes land fail", false, "a"},
		{"b q yes land q yes fail s land", false, "a ab"},
		// Discard waits for the running save and starts no other.
		{"b q discard land", true, "a"},
		{"b q discard fail", false, ""},
		{"b q discard ctrl+c", true, "a"},
		// A question opened before the save lands stays open, and its answer counts.
		{"b q land discard", true, "a"},
		{"b q no land confirm", true, "a"},
		{"b q land yes land", true, "a ab"},
		{"b q land esc", false, "a"},
		// Ctrl+C leaves at once; the write that was running is not changed by it.
		{"b q yes ctrl+c", true, "a"},
	} {
		tests = append(tests, test{"a s " + tt.steps, tt.quit, tt.writes})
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
				_, isKey := msg.(tea.KeyMsg)
				updated, cmd := model.Update(msg)
				if strings.Contains(ansi.Strip(model.View()), "then quitting…") && !reflect.DeepEqual(updated.(Model).cfg, model.cfg) {
					t.Errorf("%q changed a setting while a quit is waiting", step)
				}
				model = updated.(Model)
				if model.quitting && model.editing >= 0 && step != "ctrl+c" {
					t.Errorf("%q: quit dropped the text typed into an open field: %q", step, model.input.Value())
				}
				switch {
				case model.quitting:
					if cmd == nil || !reflect.DeepEqual(cmd(), tea.Quit()) {
						t.Fatalf("%q: quitting without tea.Quit", step)
					}
				case cmd != nil && !(isKey && model.editing >= 0): // typing starts the cursor's blinking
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

// While a quit waits for the running save, the visible part of the screen says why it is still there
// and how to leave, at every size (#995, #1010).
func TestSettingsQuitWaitIsVisible(t *testing.T) {
	for _, category := range []string{"", "Global"} {
		for _, keys := range [][]string{{"s", "q"}, {"q", "enter"}} { // enter answers Yes
			for width := 22; width <= 130; width++ {
				for _, height := range []int{3, 12, 24} {
					model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error { return nil }, nil)
					model.cfg.Enabled = !model.cfg.Enabled
					if category != "" {
						model = openCategory(t, model, category)
					}
					model = pressKeys(model, keys...).(Model)
					updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
					model = updated.(Model)
					// Bubble Tea drops the top lines of a view that is too tall.
					lines := strings.Split(ansi.Strip(model.View()), "\n")
					view := strings.Join(lines[max(0, len(lines)-height):], "\n")
					if !strings.Contains(view, "Saving, then quitting…") || !strings.Contains(view, "ctrl+c force quit") {
						t.Fatalf("%q after %q at %dx%d:\n%s", category, keys, width, height, view)
					}
				}
			}
		}
	}
}
