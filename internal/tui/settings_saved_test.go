package tui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// showsSaved looks for the banner's own line: the footer contains "unsaved".
func showsSaved(model Model) bool {
	for _, line := range strings.Split(ansi.Strip(model.View()), "\n") {
		if strings.TrimSpace(line) == "saved" {
			return true
		}
	}
	return false
}

func assertSaved(t *testing.T, step string, model Model, want bool) {
	t.Helper()
	if model.Saved() != want || showsSaved(model) != want {
		t.Errorf("%s: Saved()=%t banner=%t dirty=%t, want saved %t", step, model.Saved(), showsSaved(model), model.dirty(), want)
	}
}

// saveNow presses s and delivers the result of the save.
func saveNow(model Model) Model {
	updated, cmd := model.Update(key("s"))
	updated, _ = updated.Update(cmd())
	return updated.(Model)
}

// Walks the real menu, so a new settings row is covered without a new case (#880).
func TestSettingsEditAfterSaveClearsSaved(t *testing.T) {
	tools := []registry.Tool{{ID: "one", DisplayName: "One"}, {ID: "two", DisplayName: "Two"}}
	for _, category := range settingsRows(tools) {
		if category.kind != rowCategory {
			continue
		}
		for i, setting := range category.children {
			t.Run(category.label+"/"+setting.label, func(t *testing.T) {
				model := saveNow(NewSettingsModel(config.Default(), tools, nil, nil, nil))
				assertSaved(t, "after save", model, true)
				model = openCategory(t, model, category.label)
				model.columns[1].cursor = i

				edit, undo := []string{"enter"}, []string{"enter"}
				switch setting.kind {
				case rowToggle:
				case rowText:
					replace := func(value string) []string {
						keys := []string{"enter"}
						for range model.input.CharLimit {
							keys = append(keys, "backspace")
						}
						return append(keys, value, "enter")
					}
					edit, undo = replace("77s"), replace(setting.text(model.cfg))
				case rowDrill:
					model = pressKeys(model, "enter").(Model)
				default:
					t.Fatalf("no edit known for row kind %v", setting.kind)
				}

				model = pressKeys(model, edit...).(Model)
				if !model.dirty() {
					t.Fatal("the edit did not change the config")
				}
				assertSaved(t, "after edit", model, false)
				assertSaved(t, "after undo", pressKeys(model, undo...).(Model), true)

				for len(model.columns) > 1 {
					model = pressKeys(model, "esc").(Model)
				}
				if view := pressKeys(model, "q").View(); !strings.Contains(view, "Save changes before quitting?") {
					t.Fatalf("q did not ask to save:\n%s", view)
				}
			})
		}
	}
}

func TestSettingsSavedAcrossExitSequences(t *testing.T) {
	const toggle = " "
	for _, tt := range []struct {
		name   string
		steps  []string // keys, or "fail" (the next save fails), "hold" and "land" (a save in flight)
		saved  bool
		quit   bool
		writes int
		onDisk bool // Enabled as last written
	}{
		{"save, quit", []string{toggle, "s", "q"}, true, true, 1, false},
		{"save, edit, discard", []string{toggle, "s", toggle, "q", "right", "enter", "left", "enter"}, false, true, 1, false},
		{"save, edit, quit with save", []string{toggle, "s", toggle, "q", "enter"}, true, true, 2, true},
		{"save, edit, edit back, quit", []string{toggle, "s", toggle, toggle, "q"}, true, true, 1, false},
		{"failed save after a good one", []string{toggle, "s", toggle, "fail", "s"}, false, false, 1, false},
		{"failed save, edit back", []string{toggle, "s", toggle, "fail", "s", toggle}, false, false, 1, false},
		{"edit during a second save", []string{toggle, "s", toggle, "hold", "s", toggle, "land"}, false, false, 2, true},
		{"edit during a save, save again", []string{toggle, "hold", "s", toggle, "land", "s"}, true, false, 2, true},
		// A save that lands over a different screen never counts, so undoing the edit shows no banner (#946).
		{"edit during a save, edit back after it", []string{toggle, "hold", "s", toggle, "land", toggle}, false, false, 1, false},
		{"edit during a save, edit back before it lands", []string{toggle, "hold", "s", toggle, toggle, "land"}, true, false, 1, false},
		// The screen matches the first save here, but the second is about to replace it.
		{"edit back while a second save is in flight", []string{toggle, "s", toggle, "hold", "s", toggle}, false, false, 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes []config.Config
			fail, hold := false, false
			model := NewSettingsModel(config.Default(), nil, nil, func(cfg config.Config) error {
				if fail {
					return errors.New("disk full")
				}
				writes = append(writes, cfg)
				return nil
			}, nil)
			model = openCategory(t, model, "Global") // the cursor is on "Presence enabled"
			var land func()
			for _, step := range tt.steps {
				switch step {
				case "fail":
					fail = true
					continue
				case "hold":
					hold = true
					continue
				case "land":
					land()
					continue
				}
				updated, cmd := model.Update(key(step))
				wasSaving := model.saving
				model = updated.(Model)
				if model.saving && !wasSaving {
					land = func() {
						updated, _ := model.Update(cmd())
						model = updated.(Model)
					}
					if !hold {
						land()
					}
					hold = false
				}
				if showsSaved(model) && model.dirty() {
					t.Errorf("after %q the screen says saved while q would ask", step)
				}
			}
			if model.Saved() != tt.saved || model.quitting != tt.quit || len(writes) != tt.writes {
				t.Errorf("saved=%t quitting=%t writes=%d, want %t %t %d", model.Saved(), model.quitting, len(writes), tt.saved, tt.quit, tt.writes)
			}
			if !model.quitting { // a quit model draws nothing
				assertSaved(t, "at the end", model, tt.saved)
			}
			if last := writes[len(writes)-1]; last.Enabled != tt.onDisk || !reflect.DeepEqual(last, model.savedCfg) {
				t.Errorf("last write Enabled=%t, want %t and equal to the saved snapshot", last.Enabled, tt.onDisk)
			}
		})
	}
}
