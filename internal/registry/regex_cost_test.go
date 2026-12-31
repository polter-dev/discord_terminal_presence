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
// case still runs in about a second and keeps under 100 MB, so a regression fails
// instead of exhausting memory.
func TestCostlyRegexesRejected(t *testing.T) {
	const tooLarge, tooLargeTogether = "exceeds the limit of 25000 program steps", "all custom tools together exceed the limit of 150000 program steps; use fewer tools or simpler patterns"
	repeats := strings.Repeat("a{1,1000}", 20)
	for name, test := range map[string]struct {
		tools []CustomTool
		want  string
	}{
		"match repeats":     {customRegexTools(1, repeats, ""), "custom_tools[0]: match.regex is too complex: it " + tooLarge},
		"exclude repeats":   {customRegexTools(1, "a", repeats), "custom_tools[0]: exclude is too complex: it " + tooLarge},
		"nested repeats":    {customRegexTools(1, "(?:(?:abcdefghij){30}){30}abc(?:(?:abcdefghij){30}){30}(?:(?:abcdefghij){30}){30}", ""), tooLarge},
		"many tools":        {customRegexTools(90, "^a{1,1000}$", ""), "custom_tools[74]: match.regex is too complex: the regexes of " + tooLargeTogether},
		"merged classes":    {customRegexTools(20, "["+strings.Repeat(`\pL`, 60)+"]", ""), tooLargeTogether},
		"wide ranges":       {customRegexTools(8, "(?i)["+strings.Repeat("B-\U0001e942", 6)+"]", ""), tooLargeTogether},
		"wide hex ranges":   {customRegexTools(8, "(?i)["+strings.Repeat(`B-\x{1e942}`, 6)+"]", ""), tooLargeTogether},
		"octal range ends":  {customRegexTools(300, "(?i)["+strings.Repeat(`!-\777`, 31)+"]", ""), tooLargeTogether},
		"case-paired range": {customRegexTools(2200, "[^œ-ձ]", ""), tooLargeTogether},
		"long simple regex": {customRegexTools(600, strings.Repeat("a", 200), ""), tooLargeTogether},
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

// TestWorstAcceptedRegexesAreCheap covers the accepted shapes that cost most to
// build or to keep. A class table copied into every step of a "onepass" program
// once made 33 of these keep 162 MB.
func TestWorstAcceptedRegexesAreCheap(t *testing.T) {
	for _, test := range []struct {
		count   int
		value   string
		exclude string
	}{
		{33, `^(?:\PL(((())))){90}$`, "x"},
		{29, `^(?:(?:^(?:(((?i:[\pL\pC30}pNC43}pN[!-ſ])\A)\b\z)(\A)){89}))`, "x"},
		{30, `^(?:(?:(?:(?:((?i))(\PL)){100})+?)??)??$`, "x"},
		{40, `^(?:(((?i:\pL)))){45}$`, "x"},
		{30, `^(?:\pL()){150}$`, "x"},
		{20, `^(?:(?:(\p{Lo})^){100,})?$`, "x"},
		{20, `^(?:([\pL\pN ._-])){330}$`, "x"},
		{1, `^\s{1,400}\b{90}\pL$`, "x"},
		{30, `^\PN{1,200}$`, "x"},
		{70, "^a{1,490}$", "x"},
		{30, "a{1,1000}", "x"},
		{4000, "^a$", "x"},
		// Ignoring case turns these few ranges into 50 to 122 characters. The last
		// one is just over the size at which onepass is turned off.
		{180, `^[¢-ƹᱵ-ᾄΨ-κ]{0,165}$`, `^[¢-ƹᱵ-ᾄΨ-κ]{0,165}$`},
		{120, `^[ǯ-Φᲀ-↗]{0,248}$`, `^[ǯ-Φᲀ-↗]{0,248}$`},
		{72, `^[!-\717]{1,490}$`, `^[!-\717]{1,490}$`},
		{500, `^[Ŝ-ǘΫ-σ]{0,20}$`, `^[Ŝ-ǘΫ-σ]{0,20}$`},
	} {
		tools := customRegexTools(test.count, test.value, test.exclude)
		var before, built, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		reg, err := NewWithCustom(tools...)
		runtime.ReadMemStats(&built)
		runtime.GC()
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Errorf("%s x %d: %v", test.value, test.count, err)
		}
		if allocated := (built.TotalAlloc - before.TotalAlloc) >> 20; allocated > 60 {
			t.Errorf("%s x %d allocated %d MB, want at most 60 MB", test.value, test.count, allocated)
		}
		if kept := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) >> 20; kept > 20 {
			t.Errorf("%s x %d keeps %d MB, want at most 20 MB", test.value, test.count, kept)
		}
		runtime.KeepAlive(reg)
	}
}

// TestUnicodeNamePatternsLoad covers repeated Unicode classes, which look
// expensive but are not.
func TestUnicodeNamePatternsLoad(t *testing.T) {
	for _, value := range []string{
		`^[\p{L}\p{N} ._-]{1,255}$`, `^\p{L}[\p{L}\p{N} ._-]{0,254}$`, `^acme-[\p{L}\p{N} ._-]{1,255}$`,
		`(?i)^\p{L}[\p{L}\p{N}_-]{1,255}$`, `[\p{L}\p{N}_-]{1,255}`, `^\p{L}[\p{L}\p{N}_-]{0,127}$`,
		`^/([\p{L}\p{N} ._-]{1,64}/){1,8}mytool$`, `(^|/)([^/]+/){0,64}[\p{L}_-]+$`, `^/([^/]+/){0,64}([\p{L}_-]+)$`,
		`(?i)(^|/)mytool-[\p{Lu}\p{Ll}\p{N}]{1,64}(\.exe)?$`, `[一-龥ぁ-んァ-ヶ가-힣]{1,64}`,
	} {
		if _, err := NewWithCustom(customRegexTools(50, value, value)...); err != nil {
			t.Errorf("50 tools with %q: %v", value, err)
		}
	}
}
