package service

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// systemdWouldRun is a small model of systemd, written from its source (v249, v255 and
// v257) and not from linux.go: what it runs for the ExecStart= line of a unit termp wrote.
func systemdWouldRun(unit string) (path string, argv []string, err error) {
	_, line, found := strings.Cut(unit, "\nExecStart=")
	line, _, _ = strings.Cut(line, "\n") // read_line also ends a line at a NUL and a carriage return
	if !found || strings.ContainsAny(line, "\r\x00") || strings.HasSuffix(line, `\`) {
		return "", nil, errors.New("the line does not end where termp ended it")
	}
	// parse_line: utf8_is_valid, which goes through unichar_is_valid.
	for _, r := range line {
		if r&0xfffe == 0xfffe || r >= 0xfdd0 && r <= 0xfdef {
			return "", nil, errors.New("noncharacter")
		}
	}
	if !utf8.ValidString(line) {
		return "", nil, errors.New("not UTF-8")
	}

	// extract_first_word with EXTRACT_UNQUOTE|EXTRACT_CUNESCAPE, separators WHITESPACE.
	const whitespace = " \t\n\r"
	var words []string
	for line = strings.Trim(line, whitespace); line != ""; line = strings.TrimLeft(line, whitespace) {
		if len(words) > 0 && (line == ";" || line[0] == ';' && strings.ContainsRune(whitespace, rune(line[1]))) {
			return "", nil, errors.New("a second command")
		}
		word, quote, i := []byte(nil), byte(0), 0
		for ; i < len(line); i++ {
			c := line[i]
			switch {
			case c == '\\':
				i++
				if i == len(line) || !strings.ContainsRune(`\"'`, rune(line[i])) {
					return "", nil, errors.New("an escape termp has no reason to write")
				}
				word = append(word, line[i])
			case quote != 0 && c == quote:
				quote = 0
			case quote == 0 && (c == '"' || c == '\''):
				quote = c
			case quote == 0 && strings.ContainsRune(whitespace, rune(c)):
				goto done
			default:
				word = append(word, c)
			}
		}
	done:
		if quote != 0 {
			return "", nil, errors.New("unbalanced quoting")
		}
		words, line = append(words, string(word)), line[i:]
	}

	// config_parse_exec: prefixes, specifiers, then the checks on the resolved path.
	for i, word := range words {
		if strings.Contains(strings.ReplaceAll(word, "%%", ""), "%") {
			return "", nil, errors.New("a specifier")
		}
		words[i] = strings.ReplaceAll(word, "%%", "%")
	}
	if len(words) == 0 || words[0] == "" {
		return "", nil, errors.New("no command")
	}
	path = words[0]
	for _, c := range []byte(path) { // string_is_safe
		if c < ' ' || strings.ContainsRune("\"'\\\x7f", rune(c)) {
			return "", nil, errors.New("Executable path contains special characters")
		}
	}
	names := strings.Split(path, "/")
	last := names[len(names)-1]
	if path[0] != '/' || last == "" || last == "." || last == ".." || len(path) >= 4096 ||
		slices.ContainsFunc(names, func(name string) bool { return len(name) > 255 }) {
		return "", nil, errors.New("not a valid absolute path of a file")
	}

	// replace_env_argv expands every argument, argv[0] too, but not the path.
	for _, word := range words {
		argv = append(argv, regexp.MustCompile(`\$\$|\$\{[^}:]*\}`).ReplaceAllStringFunc(word, func(match string) string {
			if match == "$$" {
				return "$"
			}
			return "expanded"
		}))
	}
	return path, argv, nil
}

// refusedPaths holds one path of each kind that an install refuses.
var refusedPaths = map[string]string{
	"single quote":           "/opt/it's/termp",
	"double quote":           `/opt/a"b/termp`,
	"backslash":              `/opt/a\b/termp`,
	"trailing backslash":     `/opt/termp\`,
	"tab":                    "/opt/a\tb/termp",
	"newline":                "/opt/a\nExecStart=/bin/false/termp",
	"carriage return":        "/opt/a\rb/termp",
	"escape character":       "/opt/a\x1b[31mb/termp",
	"delete character":       "/opt/a\x7fb/termp",
	"NUL":                    "/opt/a\x00b/termp",
	"not UTF-8":              "/opt/a\xffb/termp",
	"noncharacter":           "/opt/a\uffffb/termp",
	"byte-order mark":        "/opt/a\ufeffb/termp", // systemd takes it, termp cannot read it back
	"escaped dollar":         "/opt/a$$b/termp",
	"variable":               "/opt/${HOME}/termp",
	"name over 255 bytes":    "/opt/" + strings.Repeat("a", 256) + "/termp",
	"path over 4095 bytes":   strings.Repeat("/aaaaaaa", 512),
	"folder":                 "/opt/termp/",
	"relative, with prefix":  "-termp",
	"parent folder by name":  "/opt/termp/..",
	"empty":                  "",
	"quoted and white space": `/opt/a "b" c/termp`,
}

// #941: install reported success for these and enabled a unit that systemd refuses.
func TestSystemdInstallRefusesPathSystemdDoesNotRun(t *testing.T) {
	for name, exe := range refusedPaths {
		for action, run := range map[string]func(Manager, bool) (State, error){
			"install":            func(m Manager, force bool) (State, error) { return m.Install(exe, force) },
			"install definition": func(m Manager, force bool) (State, error) { return m.InstallDefinition(exe, force) },
		} {
			for _, force := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/force=%t", name, action, force), func(t *testing.T) {
					home := fakeHome(t)
					runner := activeSystemdRunner()
					state, err := run(Manager{GOOS: "linux", Runner: runner, Executable: exe}, force)
					if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("cannot install autostart from %q", exe)) ||
						strings.ContainsFunc(err.Error(), func(r rune) bool { return r < ' ' || r == 0x7f }) {
						t.Errorf("error = %v, want a printable refusal that names the path", err)
					}
					if state.Installed || state.ForeignTask {
						t.Errorf("state = %+v, want nothing installed", state)
					}
					if len(runner.calls) != 0 {
						t.Errorf("systemctl calls = %q, want none", runner.calls)
					}
					if entries, _ := os.ReadDir(home); len(entries) != 0 {
						path, _ := systemdUnitPath()
						unit, _ := os.ReadFile(path)
						_, _, runErr := systemdWouldRun(string(unit))
						t.Errorf("wrote %s, for which systemd says: %v\n%s", entries[0].Name(), runErr, unit)
					}
				})
			}
		}
	}
}

// What a termp without #941 left behind for such a path is still termp's own, so it can be
// removed without --force. Installing again says why it does not start and leaves it alone.
func TestSystemdUnitForRefusedPathCanBeRemoved(t *testing.T) {
	const exe = "/opt/it's/termp"
	content := releasedUnit(`"/opt/it's/termp" start --foreground`)
	path := writeDefinition(t, "linux", content)
	manager := Manager{GOOS: "linux", Runner: activeSystemdRunner(), Executable: exe}
	if state := manager.Status(); !state.Installed || state.ForeignTask {
		t.Errorf("Status() = %+v, want termp's own unit", state)
	}
	if _, err := manager.Install(exe, false); err == nil || !strings.Contains(err.Error(), "cannot install autostart from") {
		t.Errorf("Install() error = %v, want the refusal", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != content {
		t.Errorf("unit after the refusal = %q, %v; want it unchanged", got, err)
	}
	if _, err := manager.Uninstall(false); err != nil {
		t.Errorf("Uninstall() error = %v, want no --force needed", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("unit still there: %v", err)
	}
}
