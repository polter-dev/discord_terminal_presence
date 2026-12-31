package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// ConfirmOption identifies one of the two choices in a ConfirmDialog.
type ConfirmOption int

const (
	ConfirmYes ConfirmOption = iota
	ConfirmNo
)

// ConfirmDialog is a reusable, presentational Yes/No prompt.
type ConfirmDialog struct {
	prompt      string
	highlighted ConfirmOption
	accent      lipgloss.Style
	muted       lipgloss.Style
	accentColor string
}

// NewConfirmDialog creates a dialog with the requested initial highlight.
func NewConfirmDialog(prompt string, defaultOption ConfirmOption, accentColor ...string) ConfirmDialog {
	if defaultOption != ConfirmNo {
		defaultOption = ConfirmYes
	}
	color := defaultAccentColor()
	if len(accentColor) > 0 {
		color = accentColor[0]
	}
	p := paletteForAccent(color)
	return ConfirmDialog{
		prompt:      prompt,
		highlighted: defaultOption,
		accent:      lipgloss.NewStyle().Bold(true).Foreground(p.accent),
		muted:       lipgloss.NewStyle().Foreground(p.muted),
		accentColor: color,
	}
}

// Highlighted returns the option currently selected by the cursor.
func (d ConfirmDialog) Highlighted() ConfirmOption {
	return d.highlighted
}

// Update handles horizontal navigation and reports whether Enter selected an option.
func (d ConfirmDialog) Update(msg tea.KeyMsg) (ConfirmDialog, bool) {
	switch msg.String() {
	case "left", "h":
		d.highlighted = ConfirmYes
	case "right", "l":
		d.highlighted = ConfirmNo
	case "enter":
		return d, true
	}
	return d, false
}

// View renders the prompt and horizontally arranged Yes/No choices.
func (d ConfirmDialog) View() string {
	return d.accent.Render(d.prompt) + "\n\n" + lipgloss.JoinHorizontal(
		lipgloss.Top,
		d.button("YES", ConfirmYes),
		"  ",
		d.button("NO", ConfirmNo),
	) + "\n\n" + d.hint()
}

func (d ConfirmDialog) hint() string {
	return d.muted.Render("←/h →/l choose  •  enter select")
}

// fit returns view, the screen that shows the dialog, or, when that is taller than the
// terminal, the dialog without what surrounds it. Enter acts on the answer, so the question and
// both answers are there at every height; the key hint and then detail (the screen's own text,
// or "") take the rows left (#850).
func (d ConfirmDialog) fit(view, detail string, height int) string {
	if height <= 0 || lipgloss.Height(view) <= height {
		return view
	}
	var details []string
	if detail != "" {
		details = strings.Split(detail, "\n")
	}
	rows := strings.Split(d.View(), "\n")
	if len(details)+len(rows) > height {
		question, answers := d.accent.Render(d.prompt), d.answers()
		if height == 1 {
			return question + " " + answers // the longest question makes this 40 columns
		}
		rows = []string{question, answers, d.hint()}[:min(height, 3)]
	}
	if room := height - len(rows); len(details) > room {
		details = details[:room]
		if room > 0 {
			// The added space makes the row too wide by one, so its end becomes the marker.
			details[room-1] = ansi.Truncate(details[room-1]+" ", lipgloss.Width(details[room-1]), "…")
		}
	}
	return strings.Join(append(details, rows...), "\n")
}

// Screen returns the dialog as a whole screen of its own, fitted to the terminal. When the
// question and both answers cannot be shown in full it returns a notice and false: no key may
// then act on the dialog (#861). A size of 0 is unknown and fits. What screen puts around the
// dialog never changes the bool, because it is never wider than the question.
func (d ConfirmDialog) Screen(width, height int) (string, bool) {
	return d.screen(d.View(), "", width, height)
}

// screen is Screen for a dialog inside view, with detail as in fit (#887).
func (d ConfirmDialog) screen(view, detail string, width, height int) (string, bool) {
	fits := func(view string) bool {
		body, _, _ := strings.Cut(view, d.hint()) // the hint may be cut at the edge
		return width <= 0 || lipgloss.Width(body) <= width
	}
	fitted := d.fit(view, detail, height)
	if !fits(fitted) && height != 1 {
		// The answers are narrower without their borders, and the rows that frees hold view.
		fitted = strings.Replace(view, d.View(), d.accent.Render(d.prompt)+"\n"+d.answers(), 1)
	}
	if !fits(fitted) {
		return fitHint(width, "terminal too small", "too small"), false
	}
	return fitted, true
}

// quitHint goes under a notice that the terminal is too small. It does not name q: the question
// that q asks may not fit either.
const quitHint = "\nctrl+c quit"

// viewIn is the view of screen for setup and settings, where Ctrl+C always quits: the notice
// says so when the terminal has room for it (#887).
func (d ConfirmDialog) viewIn(view, detail string, width, height int) string {
	view, visible := d.screen(view, detail, width, height)
	if !visible && height != 1 && width >= lipgloss.Width(quitHint) {
		view += quitHint
	}
	return view
}

// answers is the two buttons as plain text on one line.
func (d ConfirmDialog) answers() string {
	selected := accentButtonStyle(true, d.accentColor).UnsetBorderStyle().UnsetPadding()
	if d.highlighted == ConfirmYes {
		return selected.Render("› YES") + "  " + d.accent.Render("NO")
	}
	return d.accent.Render("YES") + "  " + selected.Render("› NO")
}

func (d ConfirmDialog) button(label string, option ConfirmOption) string {
	style := accentButtonStyle(false, d.accentColor).Inherit(d.accent)
	if d.highlighted == option {
		style = accentButtonStyle(true, d.accentColor)
		label = "› " + label
	} else {
		label = "  " + label
	}
	return style.Render(strings.TrimRight(label, " "))
}
