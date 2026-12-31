package tui

import (
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

const maxRecentDetections = 5

// ActivityMsg carries a config-resolved activity into the watch TUI.
type ActivityMsg struct {
	Activity     *presence.Activity
	FeaturedName string
}

// ConnMsg reports whether Discord IPC is reachable.
type ConnMsg bool

// WarningMsg replaces the persistent warning banner in the live watch view.
type WarningMsg string

type tickMsg time.Time

// WatchModel is the testable Bubble Tea model for termp watch.
type WatchModel struct {
	activity     *presence.Activity
	connected    bool
	recent       []RecentDetection
	lastFeatured string
	now          time.Time
	nowFunc      func() time.Time
	quitting     bool
	styles       CardStyles
	warningStyle lipgloss.Style
	warningText  string
	width        int
	height       int
}

// NewWatchModelWithClock creates a watch model with an injected clock.
func NewWatchModelWithClock(nowFunc func() time.Time) WatchModel {
	return newWatchModel(defaultAccentColor(), nowFunc)
}

// NewWatchModelWithConfig creates a watch model styled from cfg.
func NewWatchModelWithConfig(cfg config.Config, nowFunc func() time.Time) WatchModel {
	return newWatchModel(cfg.UI.AccentColor, nowFunc)
}

func newWatchModel(accentColor string, nowFunc func() time.Time) WatchModel {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return WatchModel{
		now:          nowFunc(),
		nowFunc:      nowFunc,
		styles:       DefaultCardStyles(accentColor),
		warningStyle: defaultStyles(accentColor).warning,
	}
}

// CurrentActivity returns the currently displayed activity, as Discord receives it.
func (m WatchModel) CurrentActivity() *presence.Activity {
	return m.activity
}

// Connected reports the latest Discord connection state.
func (m WatchModel) Connected() bool {
	return m.connected
}

// Recent returns a copy of the recent detections list.
func (m WatchModel) Recent() []RecentDetection {
	return append([]RecentDetection(nil), m.recent...)
}

// Quitting reports whether the model handled a quit key.
func (m WatchModel) Quitting() bool {
	return m.quitting
}

// SetWarning adds a persistent warning banner to the live watch view.
func (m *WatchModel) SetWarning(warning string) {
	m.warningText = warning
}

func (m WatchModel) Init() tea.Cmd {
	return tickCmd()
}

func (m WatchModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case ActivityMsg:
		m.activity = presence.PublishedActivity(msg.Activity)
		name := msg.FeaturedName
		if name == "" && msg.Activity != nil {
			name = msg.Activity.LargeImage.Text
		}
		if name != "" && name != m.lastFeatured {
			m.pushRecent(name)
			m.lastFeatured = name
		}
		if msg.Activity == nil {
			m.lastFeatured = ""
		}
	case ConnMsg:
		m.connected = bool(msg)
	case WarningMsg:
		m.warningText = string(msg)
	case tickMsg:
		m.now = time.Time(msg)
		return m, tickCmd()
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c", "q", "esc":
			m.quitting = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m WatchModel) View() string {
	card := CardState{
		Activity:  m.activity,
		Connected: m.connected,
		Now:       m.now,
		Recent:    m.recent,
	}
	if m.width > 0 && m.width < 8 {
		m.styles.Card = lipgloss.NewStyle() // the frame would leave no room for a wide character
	}
	banner := m.banner()
	quit := m.styles.Muted.Render(fitHint(m.width, "press q to quit", "q quit", "q"))

	parts := []string{m.styles.Title.Render(fitHint(m.width, "termp watch - live Discord preview", "termp watch", "termp"))}
	if banner != "" {
		parts = append(parts, banner)
	}
	parts = append(parts, m.fitCard(card, m.styles), quit)
	view := strings.Join(parts, "\n\n")
	if m.height > 0 && lipgloss.Height(view) > m.height {
		view = m.tightView(card, banner, quit)
	}
	if m.width > 0 && lipgloss.Width(view) > m.width {
		view = truncateBlock(view, m.width) // what no wording or wrapping makes narrow enough
	}
	return view
}

// banner wraps only when it has to, because Style.Width also pads.
func (m WatchModel) banner() string {
	if m.warningText == "" {
		return ""
	}
	text, style := terminaltext.SanitizeSingleLine(m.warningText), m.warningStyle
	if m.width > 0 && lipgloss.Width(text) > m.width {
		style = style.Width(m.width)
	}
	return style.Render(text)
}

// fitCard wraps the card's text when the card is wider than the terminal.
func (m WatchModel) fitCard(state CardState, styles CardStyles) string {
	card := RenderCard(state, styles)
	if m.width > 0 && lipgloss.Width(card) > m.width {
		styles.Card = styles.Card.Width(m.width - styles.Card.GetHorizontalBorderSize())
		card = RenderCard(state, styles)
	}
	return card
}

// tightView is the view when the whole one is taller than the terminal, where Bubble Tea
// would drop its top lines: the banner first. It gives up the least useful rows first: the
// title and blank rows, the oldest recent detections, the end of the banner, then the end
// of the card. The last row is the quit hint's, or the banner's if there is only one (#878).
func (m WatchModel) tightView(state CardState, banner, quit string) string {
	var lines []string
	if banner != "" {
		lines = strings.Split(banner, "\n")
	}
	room := m.height - 1 // the quit hint
	card := m.fitCard(state, m.styles)
	for len(state.Recent) > 0 && lipgloss.Height(card)+len(lines) > room {
		state.Recent = state.Recent[:len(state.Recent)-1]
		card = m.fitCard(state, m.styles)
	}
	styles := m.styles
	if lipgloss.Height(card)+len(lines) > room {
		styles.Card = styles.Card.PaddingTop(0).PaddingBottom(0)
		card = m.fitCard(state, styles)
	}
	spare := room - lipgloss.Height(card)
	if keep := max(spare, 1); len(lines) > keep {
		marker := " … run termp status"
		if m.width < lipgloss.Width(marker) || spare < 1 && m.width < 30 {
			marker = "…" // the pointer would leave no room for the warning
		}
		last := strings.TrimRight(ansi.Truncate(ansi.Strip(lines[keep-1]), max(m.width-lipgloss.Width(marker), 0), ""), " ")
		lines = append(lines[:keep-1], m.warningStyle.Render(last+marker))
	}
	cardLines := strings.Split(card, "\n")
	if keep := room - len(lines); keep < 1 {
		cardLines = nil
	} else if len(cardLines) > keep {
		cardLines = append(m.cutCard(cardLines, keep-1, state, styles), m.styles.Muted.Render(fitHint(m.width,
			"… terminal too short for the whole card", "… terminal too short", "… too short", "…")))
	}
	rows := append(append(lines, cardLines...), quit)
	return strings.Join(rows[:min(len(rows), m.height)], "\n")
}

// cutCard keeps the first rows of the card, but gives up details before the state line
// below it, which can hold the folder.
func (m WatchModel) cutCard(lines []string, keep int, state CardState, styles CardStyles) []string {
	activity := state.Activity
	if activity == nil {
		return lines[:keep]
	}
	part := presence.Activity{Name: activity.Name, LargeImage: activity.LargeImage}
	state.Activity, state.Recent = &part, nil
	end := func() int { return lipgloss.Height(m.fitCard(state, styles)) - styles.Card.GetBorderBottomSize() }
	detailsRow := end()
	part.Details = activity.Details
	stateRow := end()
	part.State = activity.State
	stateEnd := end()
	if keep <= detailsRow || keep >= stateEnd {
		return lines[:keep]
	}
	stateRows := min(stateEnd-stateRow, keep-detailsRow)
	return slices.Concat(lines[:keep-stateRows], lines[stateRow:stateRow+stateRows])
}

func (m *WatchModel) pushRecent(name string) {
	m.recent = append([]RecentDetection{{Name: name, At: m.now}}, m.recent...)
	if len(m.recent) > maxRecentDetections {
		m.recent = m.recent[:maxRecentDetections]
	}
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}
