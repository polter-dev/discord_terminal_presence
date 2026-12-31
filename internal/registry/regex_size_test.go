package registry

import (
	"math/rand"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strings"
	"testing"
)

// TestOrdinaryRegexesAreFarBelowTheLimits covers the built-ins and more custom
// tools than anyone would write.
func TestOrdinaryRegexesAreFarBelowTheLimits(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range reg.tools {
		for _, value := range []string{tool.Match.Regex, tool.Exclude} {
			var budget RegexBudget
			if _, err := budget.check("regex", value); err != nil || budget.spent > MaxCustomRegexCost/40 {
				t.Errorf("%s: cost of %q = %d, %v, want at most a fortieth of the limit", tool.ID, value, budget.spent, err)
			}
		}
	}

	words := "vim|nvim|emacs|nano|helix|kak|micro|zellij|tmux|screen|htop|btop|lazygit|tig|gitui|ranger|yazi|nnn|k9s|ncdu"
	for _, value := range []string{
		"^(?:" + words + ")$", `^[a-z0-9_-]{1,64}$`, `(^|/)mytool(\.py|\.exe)?$`, `C:\\Program Files\\Python\\python\.exe`,
	} {
		if _, err := NewWithCustom(customRegexTools(200, value, "^--?(?:daemon|helper|server|version|help)$")...); err != nil {
			t.Errorf("200 tools with %q: %v", value, err)
		}
	}
}

// TestRegexSizeCoversCompiledProgram keeps the estimate from falling below the
// program that is really built.
func TestRegexSizeCoversCompiledProgram(t *testing.T) {
	for _, value := range []string{
		"", "a", "^a$", "abc|abd|x", "(a)(b)", "((a))", "a*b+c?", "(?:a?b){3,}", "a{0}", "a{2,5}", "(?:a|b|cd){0,300}",
		`^[\w.]{1,64}$`, `\bx\B`, "(?s).{40}.*?", "(?:(?:a{1,10}){1,10}){10}", "()|(a|)", "[^a]", `(?i)k[k]`, `\b*`, "(?:$|x)*",
	} {
		parsed, err := syntax.Parse(value, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		size, _ := regexSize(parsed, 1)
		prog, err := syntax.Compile(parsed.Simplify())
		if err != nil {
			t.Fatal(err)
		}
		// Every program has a fail and a match instruction.
		if got := len(prog.Inst) - 2; size < got {
			t.Errorf("regexSize(%q) = %d, compiled program has %d instructions", value, size, got)
		}
	}
}

// TestRandomRegexesKeepLittlePerStep fills the total limit with random regexes
// one shape at a time, and checks that the returned expression matches the same
// as the plain one.
func TestRandomRegexesKeepLittlePerStep(t *testing.T) {
	tokens := []string{"a", "é", "(?:", "(", ")", ")", "|", "*", "?", "{30}", "{1,200}", "^", "$", "^", `\b`, "()", `\pL`, `[\pL\pN_-]`, `\PN`, `\w`, "[a-z]", "/"}
	inputs := []string{"", "a", "é", "aé", "a/a", "aaaa", "é-é", " a", strings.Repeat("a", 250)}
	const copies, mostRegexes = 5, 26_000 // about what fits in the largest config file
	rng := rand.New(rand.NewSource(829))
	for tried := 0; tried < 400; {
		value := "^"
		for range 1 + rng.Intn(9) {
			value += tokens[rng.Intn(len(tokens))]
		}
		var budget RegexBudget
		expr, err := budget.check("regex", value)
		if err != nil {
			continue
		}
		tried++

		var before, after runtime.MemStats
		var kept [copies]*regexp.Regexp
		runtime.GC()
		runtime.ReadMemStats(&before)
		for i := range kept {
			kept[i] = regexp.MustCompile(expr)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		each := max(0, int(after.HeapAlloc)-int(before.HeapAlloc)) / copies
		if total := each * min(mostRegexes, MaxCustomRegexTotal/budget.spent); total > 100<<20 {
			t.Errorf("%q costs %d steps and keeps %d bytes, so a full config would keep %d MB", value, budget.spent, each, total>>20)
		}

		plain := regexp.MustCompile("(?i:" + value + ")")
		for _, input := range inputs {
			if got, want := kept[0].MatchString(input), plain.MatchString(input); got != want {
				t.Errorf("%q on %.20q = %v, want %v", value, input, got, want)
			}
		}
	}
}
