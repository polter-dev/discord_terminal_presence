package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
)

// cursorLine is a command line with the cursor between before and after.
type cursorLine struct{ before, after string }

// tabResult is what TAB offers and the line it leaves.
type tabResult struct {
	options []string
	line    string
}

// The prompt counts the lines, so the driver knows when the shell is ready for the next one.
// Enter records the last TAB but never runs the line: bash gets it as a comment.
const (
	bashRecord = `
HISTCONTROL= HISTTIMEFORMAT= N=-1 PS1='@$N@ '
offers() { _termp_complete "$@"; OFFERED="${COMPREPLY[*]-}"; }
complete -F offers termp
record() {
  if ((++N)); then { echo "$OFFERED"; history 1; } >> ~/tabs; fi; OFFERED=
  { echo @; set +o; shopt -p; trap -p; declare -p IFS; } >> ~/state
}
PROMPT_COMMAND=record
`
	zshRecord = `
bindkey -e; setopt promptsubst; N=0 PS1='@$N@ '
compadd() { local -a hits; builtin compadd -O hits "$@"; OFFERED+=($hits); builtin compadd "$@" }
report() { print -r -- "$OFFERED" >> ~/tabs; print -r -- "$BUFFER" >> ~/tabs; OFFERED=(); BUFFER=; (( ++N )); zle accept-line }
zle -N report; bindkey '^M' report
`
	fishRecord = `
set -g N 0
function fish_greeting; end
function fish_prompt; echo -n "@$N@ "; end
function report; echo >> ~/tabs; commandline >> ~/tabs; set N (math $N + 1); commandline -r ''; commandline -f execute; end
bind \r report
`
	driveTerminal = `
# exec makes the shell a child of this zsh, which reaps it. Process 1 of a container may not.
zmodload zsh/zpty && zpty tab "echo \$\$ > ~/pid; exec $1" || exit 1
N=0
while IFS= read -r keys; do
  zpty -r tab out "*@$((N++))@" || exit 1
  zpty -w -n tab "$keys"
done < ~/keys
zpty -r tab out "*@$N@" || exit 1
pid=$(<~/pid); [[ $pid = <1-> ]] || { echo "no process id of the shell: $pid"; exit 1; }
# Hang up and wait for the shell: bash writes ~/.bash_history as it ends (#1092).
zpty -d tab
while kill -0 $pid 2>&-; do sleep 0.01; done
`
)

var historyNumber = regexp.MustCompile(`^ *\d+  #`)

// pressTabs starts one interactive shell on a terminal, loads the script the way name says,
// and presses TAB once on each line. For fish it does not record the options. The shell runs
// options before it loads the script. A TAB that closes the shell fails the test, and so does
// one that changes bash's options, traps or IFS, or fires the trap in strictBash.
func pressTabs(t *testing.T, name string, lines []cursorLine, options ...string) map[cursorLine]tabResult {
	t.Helper()
	shell, _, _ := strings.Cut(name, " ")
	path, zsh := findShell(t, shell), findShell(t, "zsh") // zsh also gives the others a terminal
	bin, home := buildTermp(t), t.TempDir()
	script, err := completionScript("zsh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := completioninstall.Install("zsh", script, func() (string, error) { return home, nil }); err != nil {
		t.Fatal(err)
	}
	startup := map[string]string{
		"bash live":  "eval \"$(termp completion bash)\"\n" + bashRecord,
		"bash file":  "termp completion bash > ~/termp.bash; source ~/termp.bash\n" + bashRecord,
		"fish live":  "termp completion fish | source\n" + fishRecord,
		"zsh fpath":  zshFromFpath + zshRecord,
		"zsh source": zshFromSource + zshRecord,
	}[name]
	arguments := map[string]string{
		"bash": " --noprofile --rcfile ~/.zshrc -i",
		"fish": " --init-command 'source ~/.zshrc' -i",
		"zsh":  " -d -i",
	}[shell]
	version, _ := exec.Command(path, "--version").Output()
	t.Logf("%s", strings.SplitN(string(version), "\n", 2)[0])
	enter := "\r"
	if shell == "bash" {
		enter = "\x01#\r"
	}
	var keys strings.Builder
	for _, l := range lines {
		// Ctrl-B moves the cursor back over the text after it.
		keys.WriteString(l.before + l.after + strings.Repeat("\x02", len(l.after)) + "\t" + enter + "\n")
	}
	for file, content := range map[string]string{".zshrc": strings.Join(options, "\n") + "\n" + startup, "keys": keys.String()} {
		if err := os.WriteFile(filepath.Join(home, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, zsh, "-f", "-c", driveTerminal, "zsh", path+arguments)
	command.WaitDelay = time.Second
	command.Dir = home
	command.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + home, "ZDOTDIR=" + home, "TERM=dumb", "LC_ALL=C.UTF-8"}
	out, runErr := command.CombinedOutput()
	recorded, err := os.ReadFile(filepath.Join(home, "tabs"))
	records := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
	if runErr != nil || err != nil || len(records) != 2*len(lines) {
		if n := len(records) / 2; n < len(lines) {
			t.Errorf("no prompt after TAB in %q", lines[n].before+"[TAB]"+lines[n].after)
		}
		t.Fatalf("%s recorded %d of %d lines: %v, %v\n%q", name, len(records)/2, len(lines), runErr, err, out)
	}
	if fired, err := os.ReadFile(filepath.Join(home, "err")); err == nil {
		t.Errorf("%s: the user's ERR trap fired:\n%s", name, fired)
	}
	if shell == "bash" {
		state, err := os.ReadFile(filepath.Join(home, "state"))
		if err != nil {
			t.Fatal(err)
		}
		prompts := strings.Split(string(state), "@\n")[1:]
		if len(prompts) != len(lines)+1 || len(slices.Compact(prompts)) != 1 {
			t.Errorf("%s: shell options, traps or IFS changed over %d prompts", name, len(prompts))
		}
	}
	results := make(map[cursorLine]tabResult)
	for i, l := range lines {
		options := strings.Fields(records[2*i])
		slices.Sort(options)
		line := records[2*i+1]
		if shell == "bash" {
			line = historyNumber.ReplaceAllString(line, "")
		}
		results[l] = tabResult{slices.Compact(options), line}
	}
	return results
}

// everyCursor returns every position of every table line, and maps each to the same line
// without the text after the cursor.
func everyCursor(name string) (lines []cursorLine, expected map[cursorLine]cursorLine) {
	word := regexp.MustCompile(`\S+`)
	expected = make(map[cursorLine]cursorLine)
	add := func(l, alone cursorLine) {
		if _, ok := expected[l]; !ok {
			expected[l] = alone
			lines = append(lines, l)
		}
	}
	for _, tt := range completionTable {
		line := strings.Join(strings.Fields("termp "+tt.before+" "+tt.after), " ")
		for _, span := range word.FindAllStringIndex(line, -1)[1:] {
			start, end := span[0], span[1]
			gap := cursorLine{line[:start], " " + line[start:]}
			add(gap, cursorLine{gap.before, ""})
			for i := start; i <= end; i++ {
				alone := cursorLine{line[:i], ""}
				if name != "bash live" {
					alone.before = line[:end] // zsh completes a word from its end, wherever the cursor is in it
				}
				add(cursorLine{line[:i], line[i:]}, alone)
			}
		}
	}
	return lines, expected
}

// checkEveryCursor presses TAB at every position of every table line. The text after the
// cursor must not change what is offered, and must follow the completed word unchanged.
func checkEveryCursor(t *testing.T, name string) {
	lines, expected := everyCursor(name)
	positions := len(lines)
	for _, l := range slices.Clone(lines) {
		alone := expected[l]
		if _, ok := expected[alone]; !ok {
			expected[alone] = alone
			lines = append(lines, alone)
		}
	}

	results := pressTabs(t, name, lines)
	differ := 0
	for _, l := range lines {
		got, alone := results[l], results[expected[l]]
		after := (l.before + l.after)[len(expected[l].before):]
		want := alone.line + after
		if name == "bash live" && alone.line != l.before && after != "" {
			want = strings.TrimSuffix(alone.line, " ") + after // bash adds the space only at the end of the line
		}
		if !slices.Equal(got.options, alone.options) || got.line != want {
			differ++
			t.Errorf("%s[TAB]%s: offers %q and leaves %q, want %q and %q", l.before, l.after,
				got.options, got.line, alone.options, want)
		}
	}
	t.Logf("%s: %d of %d cursor positions differ", name, differ, positions)
}

// Words at or after the cursor must not decide what is offered (#834), and bash must not
// insert the word after the cursor a second time (#821).
var cursorTable = []struct{ before, after, bash, zsh string }{
	{"termp --f", " install", "termp --f install", "termp --f install"},
	{"termp start", "", "termp start ", "termp start "},
	{"termp ", "install", "termp install", "termp install "},
	{"termp ", " install", "termp  install", "termp  install"},
	{"termp config --f", " init", "termp config --f init", "termp config --f init"},
	{"termp config init", "", "termp config init ", "termp config init "},
	{"termp config ini", "", "termp config init ", "termp config init "},
	{"termp config ", " init", "termp config  init", "termp config  init"},
	{"termp config ", "init", "termp config init", "termp config init "},
	{"termp config init --f", "=true", "termp config init --force=true", "termp config init --f=true"},
	{"termp config init --force=", "", "termp config init --force=", "termp config init --force="},
	{"termp config init --force=", "true", "termp config init --force=true", "termp config init --force=true"},
	{"termp config:in", "", "termp config:in", "termp config:in"},
	{"termp completion ", "bash", "termp completion bash", "termp completion bash "},
	{"termp completion ", " bash", "termp completion  bash", "termp completion  bash"},
	{"termp autostart ", "status", "termp autostart status", "termp autostart status "},
	{"termp autostart sta", "tus", "termp autostart statustus", "termp autostart status "},

	// A word with a quoted space, and a file name after a redirection, stay as typed.
	{`termp foo\ sta`, "", `termp foo\ sta`, `termp foo\ sta`},
	{`termp start notes\ --ver`, "", `termp start notes\ --ver`, `termp start notes\ --ver`},
	{`termp "a b"st`, "", `termp "a b"st`, `termp "a b"st`},
	{`termp "a "`, "", `termp "a "`, `termp "a "`},
	{`termp completion zsh > ~/My\ `, "", `termp completion zsh > ~/My\ `, `termp completion zsh > ~/My\ `},
	{`termp status > "~/My `, "", `termp status > "~/My `, `termp status > "~/My `},
	{`termp status > '~/My `, "", `termp status > '~/My `, `termp status > '~/My `},
	{`termp status > "~/My `, `"`, `termp status > "~/My "`, `termp status > "~/My "`},
	{"termp completion zsh > ", "", "termp completion zsh > ", "termp completion zsh > "},
	{"termp completion >ba", "", "termp completion >ba", "termp completion >ba"},
	{"termp status 2> --v", "", "termp status 2> --v", "termp status 2> --v"},
	{`termp "setu`, "", `termp "setup" `, `termp "setup" `},
	{"termp completion ééé ", "bash", "termp completion ééé bash", "termp completion ééé bash "},
	{"termp ééé --h", "", "termp ééé --help ", "termp ééé --h"},
}

func checkCursorTable(t *testing.T, name string) {
	var lines []cursorLine
	for _, tt := range cursorTable {
		lines = append(lines, cursorLine{tt.before, tt.after})
	}
	results := pressTabs(t, name, lines)
	for _, tt := range cursorTable {
		want := tt.zsh
		if name == "bash live" {
			want = tt.bash
		}
		got := results[cursorLine{tt.before, tt.after}]
		t.Logf("%s[TAB]%s: offers %q, leaves %q", tt.before, tt.after, got.options, got.line)
		if got.line != want {
			t.Errorf("%s[TAB]%s: leaves %q, want %q", tt.before, tt.after, got.line, want)
		}
	}
}

// strictBash is every option that turns a failed command into more than a status.
const strictBash = `
set -Eeuo pipefail
shopt -s inherit_errexit 2> /dev/null || :
trap 'echo "$BASH_COMMAND" >> ~/err' ERR
`

// A failed command in the bash script closes a session that has set -e (#821). One session
// takes every line: a line is recorded only at the prompt after its TAB, so none can hide another.
func checkBashErrexit(t *testing.T) {
	lines := []cursorLine{{"termp completion zz", ""}, {"termp zz", ""}, {"termp zz zz", ""}, {"termp ", ""}, {"termp start ", "  "}}
	for _, command := range commandNames() {
		lines = append(lines, cursorLine{"termp " + command + " zz", ""})
	}
	for _, tt := range completionTable {
		lines = append(lines, cursorLine{strings.TrimSpace("termp "+tt.before) + " zz", tt.after})
	}
	for _, tt := range cursorTable {
		lines = append(lines, cursorLine{tt.before, tt.after})
	}
	positions, _ := everyCursor("bash live")
	lines = append(lines, positions...)

	want := pressTabs(t, "bash live", lines)
	for _, tt := range []struct{ name, options string }{{"bash live", "set -e"}, {"bash file", strictBash}} {
		t.Run(tt.name, func(t *testing.T) {
			for l, got := range pressTabs(t, tt.name, lines, tt.options) {
				if !slices.Equal(got.options, want[l].options) || got.line != want[l].line {
					t.Errorf("%s[TAB]%s: got %q, want %q as without the options", l.before, l.after, got, want[l])
				}
			}
			t.Logf("the shell survived TAB on %d lines", len(lines))
		})
	}
}

// checkFishCursor shows that fish itself hides the words after the cursor from the script.
func checkFishCursor(t *testing.T) {
	want := map[cursorLine]string{
		{"termp --f", " install"}:                "termp --f install",
		{"termp config --f", " init"}:            "termp config --f init",
		{"termp config ini", " --force"}:         "termp config init --force",
		{"termp config init --fo", " --verbose"}: "termp config init --force --verbose",
	}
	for l, got := range pressTabs(t, "fish live", slices.Collect(maps.Keys(want))) {
		t.Logf("%s[TAB]%s: leaves %q", l.before, l.after, got.line)
		if strings.Join(strings.Fields(got.line), " ") != want[l] {
			t.Errorf("%s[TAB]%s: leaves %q, want %q", l.before, l.after, got.line, want[l])
		}
	}
}

// Every word the table expects after a command must get past the command's own parser.
func TestCompletionTableMatchesTheParser(t *testing.T) {
	previous := verbose
	t.Cleanup(func() { verbose = previous })
	for _, tt := range completionTable {
		if tt.before == "" {
			continue
		}
		command, before, _, err := parseRoot(strings.Fields(tt.before))
		if err != nil {
			t.Fatalf("termp %s: %v", tt.before, err)
		}
		for _, word := range strings.Fields(tt.want) {
			// -h stops every command during flag parsing, so nothing runs.
			args := append(slices.Clone(before), word, "-h")
			if err := dispatchCommand(command, args); err != nil {
				t.Errorf("termp %s: %v", fmt.Sprint(command, args), err)
			}
		}
	}
}
