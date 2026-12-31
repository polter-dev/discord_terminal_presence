package main

import (
	"fmt"
	"io"
	"log"
	"strings"

	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

type outputField struct {
	label string
	value string
}

type outputSection struct {
	header string
	fields []outputField
}

// formatSections renders plain, copy-friendly key/value groups. Labels are
// aligned within each group so an unusually long label in one section does not
// waste space in every other section.
func formatSections(title string, sections ...outputSection) string {
	var b strings.Builder
	b.WriteString(terminaltext.Sanitize(title))
	b.WriteByte('\n')

	for _, section := range sections {
		if section.header != "" {
			b.WriteByte('\n')
			b.WriteString(terminaltext.Sanitize(section.header))
			b.WriteByte('\n')
		}

		width := 0
		for _, field := range section.fields {
			width = max(width, len(terminaltext.Sanitize(field.label)))
		}
		for _, field := range section.fields {
			fmt.Fprintf(&b, "  %-*s  %s\n", width, terminaltext.Sanitize(field.label), displayValue(field.value))
		}
	}

	return b.String()
}

func displayValue(value string) string {
	value = strings.TrimSpace(terminaltext.SanitizeSingleLine(value))
	if value == "" || strings.EqualFold(value, "n/a") {
		return "—"
	}
	return value
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func humanizeState(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return "yes"
	case "false":
		return "no"
	default:
		return displayValue(value)
	}
}

// terminalLog wraps the standard logger's output, stderr or the daemon's log file: it keeps
// every record, whichever package logs it, on one line and free of control characters.
type terminalLog struct{ io.Writer }

func (l terminalLog) Write(record []byte) (int, error) {
	line := terminaltext.SanitizeSingleLine(strings.TrimSuffix(string(record), "\n"))
	if _, err := fmt.Fprintln(l.Writer, line); err != nil {
		return 0, err
	}
	return len(record), nil
}

// logExitError logs the error a command ends with.
func logExitError(err error) {
	if l, ok := log.Writer().(terminalLog); ok {
		log.SetOutput(l.Writer) // it would fold the line breaks terminalError keeps
	}
	log.Print(terminalError(err))
}

// terminalError returns err's message made safe for a terminal. Only the line breaks
// errors.Join puts between errors stay: one inside a message comes from the text it
// quotes, and could forge a line of output.
func terminalError(err error) string {
	text := err.Error()
	switch err := err.(type) {
	case interface{ Unwrap() []error }:
		var raw, safe []string
		for _, joined := range err.Unwrap() {
			raw = append(raw, joined.Error())
			safe = append(safe, terminalError(joined))
		}
		if text == strings.Join(raw, "\n") {
			return strings.Join(safe, "\n")
		}
	case interface{ Unwrap() error }:
		if inner := err.Unwrap(); inner != nil {
			if before, after, ok := strings.Cut(text, inner.Error()); ok {
				return terminaltext.SanitizeSingleLine(before) + terminalError(inner) + terminaltext.SanitizeSingleLine(after)
			}
		}
	}
	return terminaltext.SanitizeSingleLine(text)
}
