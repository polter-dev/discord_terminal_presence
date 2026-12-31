package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
)

func TestConfirmDialogDefaultHighlightAndSelection(t *testing.T) {
	for _, tt := range []struct {
		name       string
		defaultOpt ConfirmOption
		wantMarker string
	}{
		{name: "yes", defaultOpt: ConfirmYes, wantMarker: "› YES"},
		{name: "no", defaultOpt: ConfirmNo, wantMarker: "› NO"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dialog := NewConfirmDialog("Continue?", tt.defaultOpt)
			if got := dialog.Highlighted(); got != tt.defaultOpt {
				t.Fatalf("Highlighted() = %v, want %v", got, tt.defaultOpt)
			}
			if !strings.Contains(dialog.View(), tt.wantMarker) {
				t.Fatalf("View() does not mark default option %q:\n%s", tt.wantMarker, dialog.View())
			}
		})
	}
}

func TestConfirmDialogLeftRightAndEnter(t *testing.T) {
	dialog := NewConfirmDialog("Continue?", ConfirmYes)
	dialog, selected := dialog.Update(key("right"))
	if selected || dialog.Highlighted() != ConfirmNo {
		t.Fatalf("right = (%v, %t), want (ConfirmNo, false)", dialog.Highlighted(), selected)
	}
	dialog, selected = dialog.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("h")})
	if selected || dialog.Highlighted() != ConfirmYes {
		t.Fatalf("h = (%v, %t), want (ConfirmYes, false)", dialog.Highlighted(), selected)
	}
	dialog, selected = dialog.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	if selected || dialog.Highlighted() != ConfirmNo {
		t.Fatalf("l = (%v, %t), want (ConfirmNo, false)", dialog.Highlighted(), selected)
	}
	dialog, selected = dialog.Update(key("left"))
	if selected || dialog.Highlighted() != ConfirmYes {
		t.Fatalf("left = (%v, %t), want (ConfirmYes, false)", dialog.Highlighted(), selected)
	}
	dialog, selected = dialog.Update(key("enter"))
	if !selected || dialog.Highlighted() != ConfirmYes {
		t.Fatalf("enter = (%v, %t), want (ConfirmYes, true)", dialog.Highlighted(), selected)
	}
}

func TestSetupLeftAndBackspaceDoNotNavigateBack(t *testing.T) {
	for _, backKey := range []tea.KeyMsg{key("left"), {Type: tea.KeyBackspace}} {
		t.Run(backKey.String(), func(t *testing.T) {
			model := NewSetupModel(config.Default(), nil, nil, nil, nil)
			updated, _ := model.Update(backKey)
			model = updated.(SetupModel)
			if model.step != 0 {
				t.Fatalf("%s at first step moved to %d", backKey.String(), model.step)
			}

			updated, _ = model.Update(key("enter"))
			model = updated.(SetupModel)
			updated, _ = model.Update(backKey)
			model = updated.(SetupModel)
			if model.step != 1 {
				t.Fatalf("%s navigated away from confirmation to step %d", backKey.String(), model.step)
			}
		})
	}
}

func TestSetupContinueConfirmApplyHappyPath(t *testing.T) {
	saveCalls := 0
	model := NewSetupModel(config.Default(), func(config.Config) (string, error) {
		saveCalls++
		return "/tmp/config.toml", nil
	}, func(string) error { return nil }, nil, func() (string, error) { return "/usr/local/bin/termp", nil })

	updated, _ := model.Update(key("enter"))
	model = updated.(SetupModel)
	if model.step != 1 || saveCalls != 0 || !strings.Contains(model.View(), "Apply these settings?") {
		t.Fatalf("Apply should open confirmation without saving: step=%d saves=%d\n%s", model.step, saveCalls, model.View())
	}
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil {
		t.Fatal("confirmed Apply should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)
	if model.step != 2 || !model.Applied() || saveCalls != 1 {
		t.Fatalf("confirmed Apply = step:%d applied:%t saves:%d, want 2/true/1", model.step, model.Applied(), saveCalls)
	}
}

func TestSetupApplyConfirmationNoReturnsToChoices(t *testing.T) {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil)
	for _, press := range []string{"enter", "right", "enter"} {
		updated, _ := model.Update(key(press))
		model = updated.(SetupModel)
	}
	if model.step != 0 {
		t.Fatalf("choosing NO moved to step %d, want choices step 0", model.step)
	}
}

func TestSetupEscapeRequiresYesToQuit(t *testing.T) {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil)
	updated, cmd := model.Update(key("esc"))
	model = updated.(SetupModel)
	if cmd != nil || model.exitConfirm == nil || model.exitConfirm.Highlighted() != ConfirmYes {
		t.Fatal("Esc should open a Yes-defaulted exit dialog without quitting")
	}

	updated, _ = model.Update(key("right"))
	model = updated.(SetupModel)
	updated, cmd = model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd != nil || model.exitConfirm != nil {
		t.Fatal("selecting NO should close the exit dialog without quitting")
	}

	updated, _ = model.Update(key("esc"))
	model = updated.(SetupModel)
	_, cmd = model.Update(key("enter"))
	assertQuitCmd(t, cmd)

	_, cmd = NewSetupModel(config.Default(), nil, nil, nil, nil).Update(key("ctrl+c"))
	assertQuitCmd(t, cmd)
}

func assertQuitCmd(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected tea.Quit command, got nil")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("command returned %T, want tea.QuitMsg", cmd())
	}
}

// Enter acts on the answer, so at every size the question and both answers are on screen with
// the selected one marked, whatever else the screen has to give up (#850); or the screen says
// that the terminal is too small and only the cancel keys work (#887).
func TestConfirmDialogNeverActsOnAnUnseenAnswer(t *testing.T) {
	setup := func(path string, completion bool, keys ...string) tea.Model {
		var model tea.Model = NewSetupModel(config.Default(), nil, nil, nil, nil)
		if path != "" {
			model = model.(SetupModel).WithCompletion("zsh", path, "", func() ([]string, error) { return nil, nil })
		}
		if completion {
			keys = append([]string{"k", "k", "right"}, keys...) // Apply, then the completion choice
		}
		return pressKeys(model, keys...)
	}
	settings := func(keys ...string) tea.Model {
		model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
		model.cfg.Enabled = !model.cfg.Enabled // unsaved change
		return pressKeys(model, keys...)
	}
	const shortPath = "/Users/someone/.zsh/completions/_termp"
	longPath := "/Users/someone" + strings.Repeat("/a-long-folder-name", 12) + "/_termp"
	defer lipgloss.SetColorProfile(lipgloss.ColorProfile())
	for _, tt := range []struct {
		name, title, question, path string // path when the dialog's screen may show it
		start                       tea.Model
		cancel                      string
	}{
		{"three choices", "termp setup", "Apply these settings?", "", setup("", false, "enter"), "esc"},
		{"completion off", "termp setup", "Apply these settings?", "", setup(longPath, false, "enter"), "esc"},
		{"completion on", "termp setup", "Apply these settings?", shortPath, setup(shortPath, true, "enter"), "esc"},
		{"long completion path", "termp setup", "Apply these settings?", longPath, setup(longPath, true, "enter"), "esc"},
		{"exit setup", "termp setup", "Are you sure you want to exit?", "", setup("", false, "esc"), "backspace"},
		{"exit setup from the confirmation", "termp setup", "Are you sure you want to exit?", "", setup(longPath, true, "enter", "esc"), "backspace"},
		{"dirty quit", "termp settings", "Save changes before quitting?", "", settings("q"), "esc"},
		{"save settings", "termp settings", "Save changes and quit?", "", settings("k", "k", "enter"), "esc"},
		{"discard settings", "termp settings", "Discard changes and quit?", "", settings("k", "enter"), "esc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resize := func(model tea.Model, width, height int) tea.Model {
				model, _ = model.Update(tea.WindowSizeMsg{Width: width, Height: height})
				return model
			}
			// press returns what key does, seen in a terminal with room for everything.
			press := func(model tea.Model, name string) (string, bool) {
				model, cmd := model.Update(key(name))
				return resize(model, 120, 40).View(), cmd != nil
			}
			for _, answer := range []struct {
				key, marked, other string
				others             [2]string // the keys that select the other answer
				colors             termenv.Profile
			}{{"left", "› YES", "NO", [2]string{"right", "l"}, termenv.Ascii}, {"right", "› NO", "YES", [2]string{"left", "h"}, termenv.ANSI256}} {
				lipgloss.SetColorProfile(answer.colors)
				large := pressKeys(resize(tt.start, 120, 40), answer.key)
				before := large.View()
				entered, enteredCmd := press(large, "enter")
				canceled, _ := press(large, tt.cancel)
				// Every size takes half a minute, and above 40 columns no width cuts anything.
				for width := 1; width <= 120; width += 1 + width/42*12 {
					for height := 1; height <= 40; height += 1 + height/14*12 {
						model := resize(large, width, height)
						view := ansi.Strip(model.View())
						where := fmt.Sprintf("%dx%d, %s", width, height, answer.marked)
						if lipgloss.Height(view) > height || lipgloss.Width(view) > width {
							t.Fatalf("%s: view is %dx%d:\n%s", where, lipgloss.Width(view), lipgloss.Height(view), view)
						}
						// The answers on one line are 10 columns wide.
						fits := width >= len(tt.question) && (height > 1 || width >= len(tt.question)+10)
						if !fits {
							want := fitHint(width, "terminal too small", "too small")
							want = strings.TrimSpace(want[:min(len(want), width)])
							if height > 1 && width >= len("ctrl+c quit") {
								want += " ctrl+c quit"
							}
							if shown := strings.Join(strings.Fields(view), " "); shown != want {
								t.Fatalf("%s: the screen says %q, want %q:\n%s", where, shown, want, view)
							}
							// No key in this order undoes the others, so one look at the end is enough.
							behind := model
							for _, name := range []string{" ", "y", "n", "s", "up", "down", answer.others[0], answer.others[1], "enter"} {
								var cmd tea.Cmd
								if behind, cmd = behind.Update(key(name)); cmd != nil {
									t.Fatalf("%s: %q acted on a dialog that is not on screen", where, name)
								}
							}
							if resize(behind, 120, 40).View() != before {
								t.Fatalf("%s: a key changed the dialog that is not on screen", where)
							}
							if after, _ := press(model, tt.cancel); after != canceled {
								t.Fatalf("%s: %q did not cancel", where, tt.cancel)
							}
							_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
							assertQuitCmd(t, cmd)
							continue
						}
						if !strings.Contains(view, tt.question) || !strings.Contains(view, answer.marked) ||
							!strings.Contains(view, answer.other) || strings.Count(view, "›") != 1 {
							t.Fatalf("%s: the question or an answer is not visible:\n%s", where, view)
						}
						if boxes := strings.Count(view, "╭") + strings.Count(view, "╮") + strings.Count(view, "╰") + strings.Count(view, "╯"); boxes != 0 && boxes != 8 ||
							width >= 23 && height >= 7 && tt.path == "" && boxes != 8 {
							t.Fatalf("%s: the buttons are cut, or not framed where there is room:\n%s", where, view)
						}
						if after, cmd := press(model, "enter"); after != entered || cmd != enteredCmd {
							t.Fatalf("%s: enter does not do what it does in a large terminal", where)
						}
						// Only the height may drop the title.
						if tt.path == "" && height >= 9 && !strings.Contains(view, tt.title) {
							t.Fatalf("%s: the title is not visible:\n%s", where, view)
						}
						// Above 3 rows the path is there, whole or marked as cut. A wide terminal
						// shows it in the choice instead.
						if tt.path == "" || height <= 3 || model.(SetupModel).labelFits(model.(SetupModel).choices[3].label) {
							continue
						}
						detail := "Completion file: " + tt.path
						whole := strings.Contains(strings.ReplaceAll(view, "\n", ""), detail)
						if !whole && (!strings.Contains(view, "…") || height >= len(detail)/width+11) {
							t.Fatalf("%s: the path is cut without a marker or a need:\n%s", where, view)
						}
					}
				}
			}
		})
	}
}

// 20 columns cut the question to "Save changes before", and Enter still saved (#887).
func TestSettingsNarrowTerminalDoesNotSaveOnACutQuestion(t *testing.T) {
	saves := 0
	model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error { saves++; return nil }, nil)
	model.cfg.Privacy.ShowDirectory = true
	sized, _ := model.Update(tea.WindowSizeMsg{Width: 20, Height: 24})
	asked := pressKeys(sized, "q")
	view := asked.View()
	_, cmd := asked.Update(key("enter"))
	if cmd != nil {
		cmd()
	}
	if !strings.Contains(view, "Save changes before quitting?") && saves != 0 {
		t.Fatalf("Enter saved on this screen:\n%s", view)
	}
}

func TestConfirmDialogResizeKeepsTheAnswer(t *testing.T) {
	model := pressKeys(NewSetupModel(config.Default(), nil, nil, nil, nil), "enter", "right")
	model, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	before := model.View()
	for _, size := range [][2]int{{80, 7}, {80, 4}, {80, 1}, {40, 1}, {40, 3}, {120, 2}, {120, 30}, {80, 24}} {
		model, _ = model.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		if view := model.View(); !strings.Contains(view, "› NO") || lipgloss.Height(view) > size[1] {
			t.Fatalf("at %v the answer changed or the view does not fit:\n%s", size, view)
		}
	}
	if model.View() != before {
		t.Fatalf("the view differs after resizing back:\n%s", model.View())
	}
}

func pressKeys(model tea.Model, keys ...string) tea.Model {
	for _, press := range keys {
		model, _ = model.Update(key(press))
	}
	return model
}
