package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/completioninstall"
)

const (
	zshCompinit = "autoload -Uz compinit && compinit -u -d ~/.zcompdump\n"
	// The two ways termp tells users to load the script, as they stand in a .zshrc.
	zshFromFpath  = "fpath=(~/.zsh/completions $fpath)\n" + zshCompinit
	zshFromSource = zshCompinit + "source <(termp completion zsh)\n"
)

// zshReport records what the first TAB offers and the line it leaves. The keys come from
// zle itself, so nothing waits for a prompt.
const zshReport = `
: >| ~/offered
compadd() {
  local -a hits
  builtin compadd -O hits "$@"
  print -rl -- $hits >> ~/offered
  builtin compadd "$@"
}
report() { print -r -- "$BUFFER" >| ~/line; exit }
zle -N report
bindkey '^O' report
zle-line-init() { LBUFFER=$BEFORE; RBUFFER=$AFTER; zle -U $'\t\x0f' }
zle -N zle-line-init
`

// zshFirstTab installs the script the way termp setup does and returns a function that
// starts a new interactive zsh on a terminal, with startup as its .zshrc, and presses TAB
// once between before and after. _arguments lists a word several times; options has it once.
func zshFirstTab(t *testing.T, startup string) func(before, after string) (options []string, line string) {
	t.Helper()
	zsh := findShell(t, "zsh")
	diagnostic := startDiag1092(t)
	bin, home := buildTermp(t), t.TempDir()
	diagnostic.home = home
	startup = "echo $$ >| ~/pid\n" + startup
	script, err := completionScript("zsh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := completioninstall.Install("zsh", script, func() (string, error) { return home, nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte(startup+zshReport), 0o600); err != nil {
		t.Fatal(err)
	}
	return func(before, after string) ([]string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// zpty gives the inner shell a terminal; -d keeps the machine's own startup files out.
		command := exec.CommandContext(ctx, zsh, "-f", "-c",
			`zmodload zsh/zpty && zpty tab "$1 -d -i" && while zpty -r tab out; do print -rn -- $out; done`, "zsh", zsh)
		command.WaitDelay = time.Second
		command.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + home,
			"ZDOTDIR=" + home, "TERM=dumb", "BEFORE=" + before, "AFTER=" + after}
		out, runErr := command.CombinedOutput()
		diagnostic.returned()
		line, err := os.ReadFile(filepath.Join(home, "line"))
		if err != nil {
			t.Fatalf("zsh did not get past the first TAB: %v, %v\n%s", runErr, err, out)
		}
		if err := os.Remove(filepath.Join(home, "line")); err != nil {
			t.Fatal(err)
		}
		offered, err := os.ReadFile(filepath.Join(home, "offered"))
		if err != nil {
			t.Fatal(err)
		}
		options := strings.Fields(string(offered))
		slices.Sort(options)
		return slices.Compact(options), strings.TrimSuffix(string(line), "\n")
	}
}

// The first TAB of a new zsh session must complete, however the script was loaded (#831).
func TestZshCompletesOnFirstTab(t *testing.T) {
	for _, tt := range []struct{ name, startup string }{
		{"fpath", zshFromFpath},
		{"source", zshFromSource},
		{"source _termp by name", zshCompinit + "cd ~/.zsh/completions; source _termp\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, line := zshFirstTab(t, tt.startup)("termp setu", ""); line != "termp setup " {
				t.Errorf("first TAB after %q leaves %q, want %q", "termp setu", line, "termp setup ")
			}
		})
	}
}
