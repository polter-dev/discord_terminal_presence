package registry

import (
	"strings"
	"testing"
)

// TestMatchProcessRuntimeFlagsBeforeEntrypoint covers #676: flags between a
// runtime and its script must not be taken as the script.
func TestMatchProcessRuntimeFlagsBeforeEntrypoint(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		argv []string
		want string
	}{
		{[]string{"node", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"/opt/homebrew/bin/node", "--max-old-space-size=8192", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--no-warnings=DEP0040", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--no-warnings=DEP0040", "--max-old-space-size=8192", "/usr/local/lib/node_modules/@google/gemini-cli/dist/index.js"}, "gemini-cli"},
		{[]string{`C:\Program Files\nodejs\node.exe`, "--max-old-space-size=8192", `C:\npm\node_modules\@google\gemini-cli\dist\index.js`}, "gemini-cli"},
		{[]string{"node", "--enable-source-maps", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"python3", "-sE", "/usr/bin/ranger"}, "ranger"},
		{[]string{"python3", "-u", "-m", "aider"}, "aider"},
		{[]string{"python3.12", "-Im", "aider"}, "aider"},
		{[]string{"bun", "--smol", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"deno", "-A", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"php", "-n", "-f", "/opt/homebrew/bin/gemini"}, "gemini-cli"},

		// A flag's separate value is not the script; the argument after it is.
		{[]string{"node", "-r", "dotenv/config", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--import", "tsx", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"python3", "-X", "dev", "-W", "ignore", "/usr/bin/ranger"}, "ranger"},
		{[]string{"node", "-r", "/x/gemini", "/srv/app.js"}, ""},
		{[]string{"node", "--import", "/x/gemini", "/srv/app.js"}, ""},
		{[]string{"node", "--title", "gemini", "/srv/app.js"}, ""},
		{[]string{"python3", "-W", "ranger", "/srv/app.py"}, ""},
		{[]string{"ruby", "-I", "/x/gemini", "/srv/app.rb"}, ""},
		{[]string{"perl", "-I", "/x/gemini", "/srv/app.pl"}, ""},

		// Inline code has no script, and its text and arguments are not one.
		{[]string{"node", "-e", "run gemini now", "gemini"}, ""},
		{[]string{"node", "--no-warnings", "--eval=1", "gemini"}, ""},
		{[]string{"node", "-pe", "gemini"}, ""},
		{[]string{"python3", "-uc", "run aider now", "aider"}, ""},
		{[]string{"perl", "-ne", "gemini"}, ""},
		{[]string{"ruby", "-we", "gemini"}, ""},
		{[]string{"php", "-r", "gemini"}, ""},
		{[]string{"php", "--file=/srv/app.php", "gemini"}, ""},
		{[]string{"deno", "-R=/etc", "/srv/app.ts", "gemini"}, ""},

		// Arguments after the script stay out of reach (#301).
		{[]string{"node", "--max-old-space-size=8192", "/srv/app.js", "/opt/homebrew/bin/gemini"}, ""},
		{[]string{"node", "/srv/app.js", "--max-old-space-size=8192", "/opt/homebrew/bin/gemini"}, ""},
		{[]string{"less", "-R", "/x/@google/gemini-cli/README.md"}, ""},

		// Exclusions still see the subcommand behind the flags.
		{[]string{"node", "--no-warnings", "/usr/local/bin/claude", "chat"}, "claude-code"},
		{[]string{"node", "--no-warnings", "/usr/local/bin/claude", "daemon"}, ""},

		// A flag with nothing after it.
		{[]string{"node", "--no-warnings"}, ""},
		{[]string{"node", "-r"}, ""},
		{[]string{"python3", "-m"}, ""},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{Name: tt.argv[0], Argv0: tt.argv[0], Argv: tt.argv, Cmdline: strings.Join(tt.argv, " ")})
		if tool.ID != tt.want {
			t.Errorf("argv %q: got (%q, %v), want %q", tt.argv, tool.ID, ok, tt.want)
		}
	}
}

// TestMatchProcessRuntimeFlagForms covers #692: spellings of runtime flags that
// the runtimes accept and the parser misread.
func TestMatchProcessRuntimeFlagForms(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		argv []string
		want string
	}{
		// Python takes a module attached to -m, alone or at the end of a bundle.
		{[]string{"python3", "-maider"}, "aider"},
		{[]string{"python3", "-Imaider", "--model", "x"}, "aider"},
		{[]string{"python3", "-mhttp.server", "aider"}, ""},
		{[]string{"python3", "-mclaude", "chat"}, "claude-code"},
		{[]string{"python3", "-mclaude", "daemon"}, ""},
		{[]string{"/home/me/.hermes/hermes-agent/venv/bin/python", "-mpytest", "tests"}, ""},
		{[]string{"php", "-f/opt/homebrew/bin/gemini"}, "gemini-cli"},

		// PHP takes the script attached to --file too (#741), but not an empty one.
		{[]string{"php", "--file=/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"php", "-n", "--file=/usr/local/bin/claude", "chat"}, "claude-code"},
		{[]string{"php", "--file=/usr/local/bin/claude", "daemon"}, ""},
		{[]string{"php", "--file=", "/opt/homebrew/bin/gemini"}, ""},

		// Free-threaded Python has a t after its version.
		{[]string{"python3.14t", "-m", "aider"}, "aider"},
		{[]string{"python3t", "/usr/local/bin/pgcli"}, "pgcli"},
		{[]string{`C:\Python314\python3.14t.exe`, "-maider"}, "aider"},
		{[]string{"pythont", "/usr/bin/ranger"}, ""},

		// An attached --config value leaves the script unambiguous; a separate one does not.
		{[]string{"bun", "--config=bunfig.toml", "/home/me/.bun/bin/omp"}, "oh-my-pi"},
		{[]string{"bun", "--config=/x/omp", "/srv/app.ts"}, ""},
		{[]string{"bun", "--config", "/home/me/.bun/bin/omp"}, ""},

		// So does its short form (#891), which -b can precede in a bundle.
		{[]string{"bun", "-c=bunfig.toml", "/home/me/.bun/bin/omp"}, "oh-my-pi"},
		{[]string{"bun", "-bc=bunfig.toml", "/home/me/.bun/bin/omp"}, "oh-my-pi"},
		{[]string{"bun", "-c=/x/omp", "/srv/app.ts"}, ""},
		{[]string{"bun", "-c=claude", "x", "other"}, ""},
		{[]string{"bun", "-c=bunfig.toml", "-e", "1", "/home/me/.bun/bin/omp"}, ""},
		{[]string{"bun", "-c", "bunfig.toml", "/home/me/.bun/bin/omp"}, ""},
		{[]string{"bun", "-c", "/home/me/.bun/bin/omp"}, ""},
		{[]string{"bun", "-e=1", "/home/me/.bun/bin/omp"}, ""},

		// Node only parses the script. Bun type checks it, then runs it.
		{[]string{"bun", "--check", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--check", "/opt/homebrew/bin/gemini"}, ""},
		{[]string{"node", "-c", "/opt/homebrew/bin/gemini"}, ""},

		// Node reads _ as - in a long flag's name.
		{[]string{"node", "--input_type", "module", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "--env_file", "/x/gemini", "/srv/app.js"}, ""},

		// Node has no short bundles but -pe: the rest are V8 flags. Bun has bundles.
		{[]string{"node", "-expose-gc", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"nodejs", "-prof", "/opt/homebrew/bin/gemini"}, "gemini-cli"},
		{[]string{"node", "-pe", "1", "/opt/homebrew/bin/gemini"}, ""},
		{[]string{"node", "-expose-gc", "-e", "1", "gemini"}, ""},
		{[]string{"bun", "-be", "1", "/opt/homebrew/bin/gemini"}, ""},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{Name: tt.argv[0], Argv0: tt.argv[0], Argv: tt.argv, Cmdline: strings.Join(tt.argv, " ")})
		if tool.ID != tt.want {
			t.Errorf("argv %q: got (%q, %v), want %q", tt.argv, tool.ID, ok, tt.want)
		}
	}
}
