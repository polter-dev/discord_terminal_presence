package main

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

const uninstallQuestion = "Remove all termp data?"

var (
	normalSize = tea.WindowSizeMsg{Width: 80, Height: 24}
	leftKey    = tea.KeyMsg{Type: tea.KeyLeft}
	rightKey   = tea.KeyMsg{Type: tea.KeyRight}
	enterKey   = tea.KeyMsg{Type: tea.KeyEnter}
)

func uninstallPrompt(msgs ...tea.Msg) tea.Model {
	return updateAll(uninstallConfirmModel{dialog: tui.NewConfirmDialog(uninstallQuestion, tui.ConfirmNo)}, msgs...)
}

func updateAll(model tea.Model, msgs ...tea.Msg) tea.Model {
	for _, msg := range msgs {
		model, _ = model.Update(msg)
	}
	return model
}

// promptScreen is what Bubble Tea leaves of a view: it drops the top rows and the row ends.
func promptScreen(model tea.Model, width, height int) string {
	rows := strings.Split(model.View(), "\n")
	rows = rows[max(len(rows)-height, 0):]
	for i := range rows {
		rows[i] = ansi.Strip(ansi.Truncate(rows[i], width, ""))
	}
	return strings.Join(rows, "\n")
}

// Enter deletes the user's data, so it may only act on a question and an answer that are on
// screen (#861).
func TestUninstallConfirmNeverActsOnAnUnseenAnswer(t *testing.T) {
	for width := 10; width <= 120; width++ {
		for height := 1; height <= 30; height++ {
			size := tea.WindowSizeMsg{Width: width, Height: height}
			for _, answer := range []struct {
				key           tea.KeyMsg
				marked, other string
				confirms      bool
			}{{leftKey, "› YES", "NO", true}, {rightKey, "› NO", "YES", false}} {
				where := fmt.Sprintf("%dx%d, %s", width, height, answer.marked)
				model := uninstallPrompt(answer.key, size)
				screen := promptScreen(model, width, height)
				decided := updateAll(model, enterKey).(uninstallConfirmModel)
				if strings.Contains(screen, uninstallQuestion) && strings.Contains(screen, answer.marked) &&
					strings.Contains(screen, answer.other) && strings.Count(screen, "›") == 1 {
					if !decided.done || decided.confirmed != answer.confirms {
						t.Fatalf("%s: Enter = done %t, confirmed %t", where, decided.done, decided.confirmed)
					}
					continue
				}
				if decided.done {
					t.Fatalf("%s: Enter decided (confirmed %t) on this screen:\n%s", where, decided.confirmed, screen)
				}
				if width >= 32 || height > 1 && width >= 22 {
					t.Fatalf("%s: there is room for the question and answers:\n%s", where, screen)
				}
				if !strings.Contains(screen, "too small") {
					t.Fatalf("%s: the screen does not say why Enter does nothing:\n%s", where, screen)
				}
				// No other key confirms, or moves the selection unseen.
				for _, press := range []tea.KeyMsg{leftKey, rightKey, {Type: tea.KeyTab}, {Type: tea.KeySpace},
					{Type: tea.KeyRunes, Runes: []rune("y")}, {Type: tea.KeyRunes, Runes: []rune("h")}, {Type: tea.KeyRunes, Runes: []rune("l")}} {
					if updateAll(model, press, enterKey, normalSize).View() != updateAll(model, normalSize).View() {
						t.Fatalf("%s: %q then Enter changed the hidden prompt", where, press)
					}
				}
				for _, press := range []tea.KeyMsg{{Type: tea.KeyEsc}, {Type: tea.KeyCtrlC}} {
					updated, cmd := model.Update(press)
					if got := updated.(uninstallConfirmModel); !got.done || got.confirmed || cmd == nil {
						t.Fatalf("%s: %q did not cancel", where, press)
					}
				}
			}
		}
	}
}

func TestUninstallConfirmResizeKeepsTheAnswer(t *testing.T) {
	for _, press := range []tea.KeyMsg{leftKey, rightKey} {
		before := uninstallPrompt(normalSize, press)
		for _, small := range []tea.WindowSizeMsg{{Width: 80, Height: 6}, {Width: 80, Height: 1}, {Width: 32, Height: 1}, {Width: 10, Height: 30}} {
			shrunk := updateAll(before, small)
			if shrunk.View() == before.View() {
				t.Fatalf("%v: the prompt ignores the size", small)
			}
			if after := updateAll(shrunk, normalSize); after.View() != before.View() {
				t.Fatalf("%v and back: got\n%s\nwant\n%s", small, after.View(), before.View())
			}
		}
	}
}
