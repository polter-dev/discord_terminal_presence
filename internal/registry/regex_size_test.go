package registry

import (
	"regexp/syntax"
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
			if err := budget.check("regex", value); err != nil || budget.spent > MaxCustomRegexCost/40 {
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
	for _, value := range []string{
		`^[\p{L}\p{N} ._-]{1,255}$`, `(^|/)([^/]+/){0,64}[\p{L}_-]+$`, `^/([^/]+/){0,64}([\p{L}_-]+)$`, `[一-龥ぁ-んァ-ヶ가-힣]+`,
	} {
		if err := ValidateCustomTool(customRegexTools(1, value, "")[0]); err != nil {
			t.Errorf("%q: %v", value, err)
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
		size := regexSize(parsed)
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
