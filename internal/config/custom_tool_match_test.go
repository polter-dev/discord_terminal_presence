package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

// TestCustomToolPatternsMatchWhatTheDocsSay pins the rules that the README and
// the sample config describe: each name or path is tested alone, and arguments
// are not tested, except the first one by exclude (#892).
func TestCustomToolPatternsMatchWhatTheDocsSay(t *testing.T) {
	const documented = `{ regex = '(^|/)mytool(\.py|\.exe)?$' }`
	run := func(exe string, argv ...string) registry.ProcessInfo {
		return registry.ProcessInfo{
			Name: filepath.Base(exe), Exe: exe, Argv0: argv[0], Argv: argv, Cmdline: strings.Join(argv, " "),
		}
	}
	native := func(args ...string) registry.ProcessInfo {
		return run("/opt/bin/mytool", append([]string{"mytool"}, args...)...)
	}
	python := func(args ...string) registry.ProcessInfo {
		return run("/usr/bin/python3", append([]string{"python3"}, args...)...)
	}
	windows := registry.ProcessInfo{
		Name: "mytool.exe", Exe: `C:\Tools\mytool.exe`, Argv0: `C:\Tools\mytool.exe`, Argv: []string{`C:\Tools\mytool.exe`},
	}

	for _, test := range []struct {
		name, match, exclude string
		process              registry.ProcessInfo
		want                 bool
	}{
		// Rules a reader wrote from the old text, "matched against the program path and command line".
		{"program and argument", `{ regex = 'mytool --serve' }`, "", native("--serve"), false},
		{"path and argument", `{ regex = '/opt/bin/mytool --serve' }`, "", native("--serve"), false},
		{"runtime and script", `{ regex = 'python3 .*mytool\.py' }`, "", python("/x/mytool.py"), false},
		{"exclude program and argument", `{ regex = 'mytool' }`, "mytool --helper", native("--helper"), true},

		{"documented regex, program", documented, "", native("--serve"), true},
		{"documented regex, Windows path", documented, "", windows, true},
		{"documented regex, script path", documented, "", python("-u", "/x/mytool.py", "--serve"), true},
		{"documented regex, script path as typed", documented, "", python("mytool.py"), true},
		{"documented regex, node script", documented, "", run("/usr/bin/node", "node", "/x/bin/mytool"), true},
		{"documented regex, module", documented, "", python("-m", "mytool"), true},
		{"documented regex, deno run", documented, "", run("/opt/bin/deno", "deno", "run", "/x/mytool"), false},
		{"documented regex, bun run", documented, "", run("/opt/bin/bun", "bun", "run", "/x/mytool"), false},
		{"deno run is seen as run", `{ regex = '^run$' }`, "", run("/opt/bin/deno", "deno", "run", "/x/mytool"), true},
		{"bun run is seen as run", `{ regex = '^run$' }`, "", run("/opt/bin/bun", "bun", "run", "/x/mytool"), true},
		{"documented regex, longer name", documented, "", run("/opt/bin/mytool2", "mytool2"), false},

		{"process name", `{ regex = '^renamed$' }`, "", registry.ProcessInfo{Name: "renamed", Exe: "/opt/bin/mytool"}, true},
		{"command as typed", `{ regex = '^mytool$' }`, "", run("/opt/versions/1.2", "mytool"), true},
		{"executable path", `{ regex = '^/opt/versions/' }`, "", run("/opt/versions/1.2", "mytool"), true},
		{"first argument", `{ regex = 'serve' }`, "", native("serve"), false},
		{"argument after the script", `{ regex = 'serve' }`, "", python("/x/mytool.py", "serve"), false},
		{"unanchored", `{ regex = 'ytoo' }`, "", native(), true},
		{"case is ignored", `{ regex = '^MYTOOL$' }`, "", native(), true},
		{"Windows separator is a slash", `{ regex = '^C:/Tools/' }`, "", windows, true},
		{"shell script", `{ regex = 'mytool' }`, "", run("/bin/bash", "bash", "/x/mytool"), false},

		{"name, program", `{ name = "MyTool" }`, "", native(), true},
		{"name, script", `{ name = "mytool.py" }`, "", python("/x/mytool.py"), true},
		{"name is exact", `{ name = "mytoo" }`, "", native(), false},
		{"name, argument", `{ name = "serve" }`, "", native("serve"), false},

		{"exclude first argument", documented, "^--helper$", native("--helper"), false},
		{"exclude first argument after the script", documented, "^--helper$", python("/x/mytool.py", "--helper"), false},
		{"exclude later argument", documented, "--helper", native("--quiet", "--helper"), true},
		{"exclude path", documented, "^/opt/", native(), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, fmt.Sprintf(
				"[[custom_tools]]\nid = \"mytool\"\ndisplay_name = \"My Tool\"\nicon_slug = \"mytool\"\nmatch = %s\nexclude = '%s'\n",
				test.match, test.exclude))
			if got := matchesCustomTool(t, path, "mytool", test.process); got != test.want {
				t.Errorf("match = %s, exclude = %q, argv = %q: matched = %v, want %v", test.match, test.exclude, test.process.Argv, got, test.want)
			}
		})
	}
}

// TestAnnotatedSampleCustomToolWorksWhenUncommented checks both match forms
// that the sample config shows, with the first # of every line removed, as an
// editor's toggle-comment command does.
func TestAnnotatedSampleCustomToolWorksWhenUncommented(t *testing.T) {
	sample := AnnotatedSample()
	start := strings.Index(sample, "# [[custom_tools]]\n")
	if start < 0 {
		t.Fatal("the sample has no custom tool block")
	}
	head, block := sample[:start], regexp.MustCompile(`(?m)^# ?`).ReplaceAllString(sample[start:], "")
	regexForm := regexp.MustCompile(`\{ regex = '[^']*' \}`).FindString(block)
	for name, doc := range map[string]string{
		"name":  head + block,
		"regex": head + strings.Replace(block, `{ name = "lazygit" }`, regexForm, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "regex" && regexForm == "" {
				t.Fatal("the sample shows no regex match")
			}
			path := filepath.Join(t.TempDir(), "config.toml")
			writeConfig(t, path, doc)
			for arg, want := range map[string]bool{"--debug": true, "--helper": false} {
				process := registry.ProcessInfo{Exe: "/opt/bin/lazygit", Argv0: "lazygit", Argv: []string{"lazygit", arg}}
				if got := matchesCustomTool(t, path, "lazygit", process); got != want {
					t.Errorf("lazygit %s: matched = %v, want %v", arg, got, want)
				}
			}
		})
	}
}

func matchesCustomTool(t *testing.T, path, id string, process registry.ProcessInfo) bool {
	t.Helper()
	cfg, err := LoadPath(path)
	if err != nil || len(cfg.Warnings) != 0 {
		t.Fatalf("LoadPath() = %v, warnings %q, want a clean load", err, cfg.Warnings)
	}
	reg, err := registry.NewWithCustom(cfg.CustomTools...)
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := reg.MatchProcess(process)
	return ok && tool.ID == id
}
