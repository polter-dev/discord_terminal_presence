package registry

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func customRegexTools(count int, match, exclude string) []CustomTool {
	tools := make([]CustomTool, count)
	for i := range tools {
		tools[i] = CustomTool{
			ID: fmt.Sprintf("tool-%d", i), DisplayName: "My Tool", IconSlug: "tool",
			Match: CustomMatch{Regex: match}, Exclude: exclude,
		}
	}
	return tools
}

// TestCostlyRegexesRejected is the #829 regression. Without the limits every
// case still runs in under half a second and 100 MB, so a regression fails
// instead of exhausting memory.
func TestCostlyRegexesRejected(t *testing.T) {
	const tooLarge, tooLargeTogether = "exceeds the limit of 25000 program steps", "all custom tools together exceed the limit of 100000"
	repeats := strings.Repeat("a{1,1000}", 20)
	for name, test := range map[string]struct {
		tools []CustomTool
		want  string
	}{
		"match repeats":            {customRegexTools(1, repeats, ""), "custom_tools[0]: match.regex is too complex: it " + tooLarge},
		"exclude repeats":          {customRegexTools(1, "a", repeats), "custom_tools[0]: exclude is too complex: it " + tooLarge},
		"nested repeats":           {customRegexTools(1, "(?:(?:abcdefghij){30}){30}abc(?:(?:abcdefghij){30}){30}(?:(?:abcdefghij){30}){30}", ""), tooLarge},
		"class after many choices": {customRegexTools(1, `^\s{1,400}\b{30}\pL$`, ""), tooLarge},
		"large class":              {customRegexTools(1, `^\pL{1,450}$`, ""), tooLarge},
		"many tools":               {customRegexTools(60, "^a{1,1000}$", ""), "custom_tools[48]: match.regex is too complex: the regexes of " + tooLargeTogether},
		"merged classes":           {customRegexTools(20, "["+strings.Repeat(`\pL`, 60)+"]", ""), tooLargeTogether},
		"wide ranges":              {customRegexTools(6, "(?i)["+strings.Repeat("B-\U0001e942", 6)+"]", ""), tooLargeTogether},
		"wide hex ranges":          {customRegexTools(6, "(?i)["+strings.Repeat(`B-\x{1e942}`, 6)+"]", ""), tooLargeTogether},
		"octal range ends":         {customRegexTools(200, "(?i)["+strings.Repeat(`!-\777`, 31)+"]", ""), tooLargeTogether},
		"long simple regex":        {customRegexTools(600, strings.Repeat("a", 200), ""), tooLargeTogether},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewWithCustom(test.tools...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("NewWithCustom() error = %v, want it to contain %q", err, test.want)
			}
		})
	}

	// Older errors still win over the size of the program.
	for value, want := range map[string]string{
		strings.Repeat("a{1,1000}", 23): "match.regex must be at most 200 characters",
		repeats + "(":                   "match.regex: error parsing regexp: missing closing ): `" + repeats + "(`",
		`a\Qb`:                          "match.regex: error parsing regexp: missing closing ): `(?i:a\\Qb)`",
	} {
		if err := ValidateCustomTool(customRegexTools(1, value, "")[0]); err == nil || err.Error() != want {
			t.Errorf("ValidateCustomTool(%.20q) error = %v, want %q", value, err, want)
		}
	}
}

// TestWorstAcceptedRegexesAreCheap fills the whole budget with the shapes that
// cost most per step, found by a search over patterns.
func TestWorstAcceptedRegexesAreCheap(t *testing.T) {
	for _, tools := range [][]CustomTool{
		customRegexTools(15, `^\PN{1,200}$`, `^\PN{1,200}$`),
		customRegexTools(45, "^a{1,490}$", "^a{1,490}$"),
		customRegexTools(24, "a{1,1000}", "a{1,1000}"),
		customRegexTools(4000, "^a$", "^a$"),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := NewWithCustom(tools...)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Errorf("%s x %d: %v", tools[0].Match.Regex, len(tools), err)
		}
		if allocated := (after.TotalAlloc - before.TotalAlloc) >> 20; allocated > 120 {
			t.Errorf("%s x %d allocated %d MB, want at most 120 MB", tools[0].Match.Regex, len(tools), allocated)
		}
	}
}
