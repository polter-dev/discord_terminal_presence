package tui

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// CardState is everything the mock Discord card needs to render one frame.
type CardState struct {
	Activity  *presence.Activity // from presence.PublishedActivity, so the card shows what is sent
	Connected bool
	Now       time.Time
	Recent    []RecentDetection
}

// RecentDetection is one recently featured tool.
type RecentDetection struct {
	Name string
	At   time.Time
}

// CardStyles contains the small style surface used by RenderCard.
type CardStyles struct {
	Title   lipgloss.Style
	Muted   lipgloss.Style
	Accent  lipgloss.Style
	Success lipgloss.Style
	Card    lipgloss.Style
}

// DefaultCardStyles returns the shared preview styles.
func DefaultCardStyles(accentColor ...string) CardStyles {
	color := defaultAccentColor()
	if len(accentColor) > 0 {
		color = accentColor[0]
	}
	p := paletteForAccent(color)
	return CardStyles{
		Title:   lipgloss.NewStyle().Bold(true).Foreground(p.accent),
		Muted:   lipgloss.NewStyle().Foreground(p.muted),
		Accent:  lipgloss.NewStyle().Bold(true).Foreground(p.accent),
		Success: lipgloss.NewStyle().Foreground(p.success),
		Card: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.accent).
			Padding(1, 2),
	}
}

// RenderCard returns the full styled multi-line card string. It performs no I/O
// and reads no clock; callers inject Now for deterministic rendering.
func RenderCard(s CardState, st CardStyles) string {
	if s.Now.IsZero() {
		s.Now = time.Unix(0, 0)
	}

	var body strings.Builder
	status := st.Muted.Render("○ discord: not running")
	if s.Connected {
		status = st.Success.Render("● discord: connected")
	}
	body.WriteString(status)
	body.WriteByte('\n')
	body.WriteByte('\n')

	if s.Activity == nil {
		body.WriteString(st.Title.Render("idle - no tool detected"))
	} else {
		writeActivity(&body, s.Activity, s.Now, st)
	}

	if len(s.Recent) > 0 {
		body.WriteString("\n\n")
		body.WriteString(st.Accent.Render("recent detections"))
		for _, recent := range s.Recent {
			name := terminaltext.Sanitize(recent.Name)
			if name == "" {
				continue
			}
			body.WriteByte('\n')
			body.WriteString(fmt.Sprintf("%s  %s", name, relativeTime(s.Now, recent.At)))
		}
	}

	text := body.String()
	if width := st.Card.GetWidth(); width > 0 {
		text = wrapCardText(text, width-st.Card.GetHorizontalPadding())
		st.Card = st.Card.UnsetWidth()
	}
	return st.Card.Render(text)
}

// wrapCardText wraps before the frame is drawn, because one row that is too wide widens the
// whole card. Lip Gloss drops the spaces at a line break, but writes them past the width when
// a hyphen or a lone zero-width character follows them (#932). Only such spaces are removed.
func wrapCardText(text string, width int) string {
	rows := strings.Split(lipgloss.NewStyle().Width(width).Render(text), "\n")
	for i, row := range rows {
		for lipgloss.Width(row) > width {
			space := strings.LastIndexByte(row, ' ')
			if space < 0 || lipgloss.Width(row[space:]) > 1 {
				break // no space left, or a stray U+FE0F widened the last word: keep the spaces inside the row
			}
			row = row[:space] + row[space+1:]
		}
		rows[i] = row
	}
	return strings.Join(rows, "\n")
}

func writeActivity(b *strings.Builder, activity *presence.Activity, now time.Time, st CardStyles) {
	name := terminaltext.Sanitize(activity.LargeImage.Text)
	if name == "" {
		// display.tool_name = false clears the image but still publishes Name.
		name = terminaltext.Sanitize(activity.Name)
	}
	if name == "" {
		name = "unknown tool"
	}
	b.WriteString(st.Title.Render(name))
	image := imageLabel(activity.LargeImage, name)
	if image != "" {
		b.WriteByte('\n')
		b.WriteString(st.Muted.Render(image))
	}
	// Discord shows details on line 2 and state on line 3.
	if details := terminaltext.Sanitize(activity.Details); details != "" {
		b.WriteByte('\n')
		b.WriteString(details)
	}
	if state := terminaltext.Sanitize(activity.State); state != "" {
		b.WriteByte('\n')
		b.WriteString(state)
	}
	if activity.StartTimestamp != nil {
		if elapsed := elapsedString(now, *activity.StartTimestamp); elapsed != "" {
			b.WriteByte('\n')
			b.WriteString(st.Success.Render("elapsed: " + elapsed))
		}
	}
	if image := imageLabel(activity.SmallImage, ""); image != "" {
		b.WriteByte('\n')
		b.WriteString("small image: " + image)
	}
	if len(activity.Buttons) > 0 {
		labels := make([]string, 0, len(activity.Buttons))
		for _, button := range activity.Buttons {
			if label := terminaltext.Sanitize(button.Label); label != "" {
				labels = append(labels, label)
			}
		}
		if len(labels) > 0 {
			b.WriteByte('\n')
			b.WriteString("buttons: " + strings.Join(labels, " | "))
		}
	}
}

func imageLabel(image presence.Image, cardTitle string) string {
	key := terminaltext.Sanitize(image.Key)
	rawURL := terminaltext.Sanitize(image.URL)
	text := terminaltext.Sanitize(image.Text)
	cardTitle = terminaltext.Sanitize(cardTitle)
	if strings.TrimSpace(key) == "" && strings.TrimSpace(rawURL) == "" {
		return ""
	}

	names := []string{text, key, imageNameFromURL(rawURL)}
	if cardTitle != "" {
		names = []string{key, imageNameFromURL(rawURL), text}
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && name != strings.TrimSpace(cardTitle) {
			return "[image: " + name + "]"
		}
	}
	return "[image]"
}

func imageNameFromURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	name := path.Base(parsed.Path)
	if name == "" || name == "." || name == "/" {
		return ""
	}
	// url.Parse percent-decodes the path, which can create control characters.
	return terminaltext.Sanitize(strings.TrimSuffix(name, path.Ext(name)))
}

func terminalTextStyle(style lipgloss.Style) lipgloss.Style {
	return style.Transform(terminaltext.Sanitize)
}

func renderTerminalText(style lipgloss.Style, value string) string {
	return terminalTextStyle(style).Render(value)
}

// renderTerminalLines keeps the line breaks in value, which renderTerminalText
// strips, by sanitizing and rendering each line on its own.
func renderTerminalLines(style lipgloss.Style, value string) string {
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		lines[i] = renderTerminalText(style, line)
	}
	return strings.Join(lines, "\n")
}

func elapsedString(now, started time.Time) string {
	if started.IsZero() {
		return ""
	}
	// A new tool starts at its scan, after the caller read now; the line must still show (#906).
	d := max(now.Sub(started), 0).Truncate(time.Second)
	hours := int(d / time.Hour)
	minutes := int(d/time.Minute) % 60
	seconds := int(d/time.Second) % 60
	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, minutes, seconds)
	}
	return fmt.Sprintf("%d:%02d", minutes, seconds)
}

func relativeTime(now, at time.Time) string {
	if at.IsZero() || now.Before(at) {
		return "just now"
	}
	d := now.Sub(at).Truncate(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	default:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	}
}
