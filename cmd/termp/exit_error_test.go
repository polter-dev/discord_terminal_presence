package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// flagHelpTab matches the tabs the flag package's own help text is laid out with.
var flagHelpTab = regexp.MustCompile(`(?m)^(  -\w+| {4})\t`)

// assertTerminalSafe fails if output holds anything a terminal would act on, other than
// termp's own line breaks, or a line the untrusted text forged with one of its own.
func assertTerminalSafe(t *testing.T, output string) {
	t.Helper()
	for i, r := range flagHelpTab.ReplaceAllString(output, "$1") {
		switch {
		case r < 0x20 && r != '\n', r >= 0x7f && r <= 0x9f,
			r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			t.Errorf("raw %U at byte %d of %q", r, i, output)
			return
		}
	}
	if !utf8.ValidString(output) {
		t.Errorf("raw invalid UTF-8 in %q", output)
	}
	if strings.HasPrefix(output, "FORGED") || strings.Contains(output, "\nFORGED") {
		t.Errorf("forged line in %q", output)
	}
}

// TestExitErrorsAreSanitized runs the real binary, because only main prints these errors
// (#799). Every command here fails before it does anything.
func TestExitErrorsAreSanitized(t *testing.T) {
	configHome := withTermpConfigHome(t)
	t.Setenv("DISCORD_IPC_PATH", filepath.Join(configHome, "no-such-socket"))
	termp := filepath.Join(buildTermp(t), "termp")
	if runtime.GOOS == "windows" {
		if err := os.Rename(termp, termp+".exe"); err != nil {
			t.Fatal(err)
		}
		termp += ".exe"
	}
	path := filepath.Join(configHome, "termp", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	// TOML escapes: an OSC title, a colour, a C1 CSI, DEL, a bidi override, line breaks.
	const hostile = `\u001b]0;x\u0007\u001b[31m\u009b2J\u007f\u202e\r\nFORGED`
	const hostileArg = "\x1b]0;x\x07\x1b[31m\u009b2J\x7f\u202e\r\nFORGED"
	const brokenRegex = "[[custom_tools]]\nid = \"t\"\ndisplay_name = \"Tool\"\nimage_key = \"t\"\nmatch = { name = \"t\" }\nexclude = \"(" + hostile + "\"\n"
	const badToolID = "[tools.\"t" + hostile + "\"]\nbuttons = [{ label = \"\", url = \"https://example.com\" }]\n"
	for _, tt := range []struct {
		name, config string
		args         []string
		exit         int
		want         string
	}{
		{"regex", brokenRegex, []string{"setup"}, 1, "exclude: error parsing regexp"},
		{"tool id", badToolID, []string{"setup"}, 1, "buttons[0].label must not be empty"},
		{"printable", "[tools.\"t é 漢字 🚀\"]\nbuttons = [{ label = \"\", url = \"https://example.com\" }]\n", []string{"setup"}, 1,
			"termp: tools.t é 漢字 🚀: buttons[0].label must not be empty\n"},
		{"unknown command", brokenRegex, []string{hostileArg}, 2, "unknown command"},
		{"root flag", brokenRegex, []string{"-" + hostileArg}, 2, "flag provided but not defined"},
		{"command flag", brokenRegex, []string{"setup", "-" + hostileArg}, 2, "flag provided but not defined"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tt.config), 0o600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(termp, tt.args...)
			var stdout, stderr bytes.Buffer
			command.Stdout, command.Stderr = &stdout, &stderr
			var exit *exec.ExitError
			if err := command.Run(); !errors.As(err, &exit) || exit.ExitCode() != tt.exit {
				t.Errorf("exit = %v, want status %d", err, tt.exit)
			}
			if stdout.Len() > 0 || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stdout = %q, stderr = %q, want only stderr, with %q", stdout.String(), stderr.String(), tt.want)
			}
			assertTerminalSafe(t, stderr.String())
		})
	}
}
