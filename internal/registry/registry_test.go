package registry

import (
	"math"
	"net/url"
	"strings"
	"testing"
)

func TestRegistryMatchBuiltInByName(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.Match("/usr/local/bin/claude")
	if !ok {
		t.Fatal("expected claude to match")
	}
	if tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", tool.ID)
	}
}

func TestRegistryMatchByRegex(t *testing.T) {
	reg, err := New(Tool{
		ID:          "vim-family",
		DisplayName: "Vim",
		Match:       MatchSpec{Regex: `^vimx?$`},
		ImageKey:    "vim-family",
	})
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.Match("vimx")
	if !ok {
		t.Fatal("expected regex tool to match")
	}
	if tool.ID != "vim-family" {
		t.Fatalf("tool ID = %q, want vim-family", tool.ID)
	}
}

func TestRegistryMatchProcessClaudeVersionBinaryByArgv0(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.MatchProcess(ProcessInfo{
		Name:    "2.1.201",
		Exe:     "/home/u/.local/share/claude/versions/2.1.201",
		Cmdline: "claude --dangerously-skip-permissions",
	})
	if !ok {
		t.Fatal("expected claude version binary to match")
	}
	if tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", tool.ID)
	}
}

func TestRegistryMatchProcessClaudeVersionBinaryByExeRegex(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.MatchProcess(ProcessInfo{
		Name:    "2.1.201",
		Exe:     "/home/u/.local/share/claude/versions/2.1.201",
		Cmdline: "2.1.201 --worker",
	})
	if !ok {
		t.Fatal("expected claude version binary exe path to match")
	}
	if tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", tool.ID)
	}
}

func TestRegistryMatchProcessClaudeExcludesHelpers(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	for _, cmdline := range []string{
		"claude bg-spare --bg-spare /tmp/cc-daemon-501/spare.sock",
		"claude bg-pty-host --bg-pty-host /tmp/cc-daemon-501/pty.sock",
		"claude daemon run --json-path /tmp/cc-daemon-501/daemon.json",
	} {
		t.Run(cmdline, func(t *testing.T) {
			if tool, ok := reg.MatchProcess(ProcessInfo{Name: "2.1.211", Cmdline: cmdline}); ok {
				t.Fatalf("MatchProcess(%q) = %q, want no match", cmdline, tool.ID)
			}
		})
	}
}

func TestRegistryMatchProcessClaudeInteractiveSessionIsNotExcluded(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.MatchProcess(ProcessInfo{
		Name:    "2.1.211",
		Exe:     "/Users/test/.local/share/claude/versions/2.1.211",
		Cmdline: "claude -c --dangerously-skip-permissions",
	})
	if !ok {
		t.Fatal("expected interactive Claude session to match")
	}
	if tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", tool.ID)
	}
}

func TestRegistryMatchProcessDoesNotMatchIncidentalArguments(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
	}{
		{
			name: "package path passed to less",
			process: ProcessInfo{
				Name:    "less",
				Exe:     "/usr/bin/less",
				Cmdline: "less /project/node_modules/@openai/codex/README.md",
			},
		},
		{
			name: "bare codex word passed to grep",
			process: ProcessInfo{
				Name:    "grep",
				Exe:     "/usr/bin/grep",
				Cmdline: "grep codex notes.txt",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tool, ok := reg.MatchProcess(tt.process); ok {
				t.Fatalf("MatchProcess(%#v) = %q, want no match", tt.process, tool.ID)
			}
		})
	}
}

func TestRegistryExcludeDoesNotMatchIncidentalArguments(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.MatchProcess(ProcessInfo{
		Name:    "2.1.211",
		Exe:     "/Users/test/.local/share/claude/versions/2.1.211",
		Cmdline: "claude --config /tmp/bg-spare",
	})
	if !ok {
		t.Fatal("incidental excluded text suppressed a genuine Claude process")
	}
	if tool.ID != "claude-code" {
		t.Fatalf("tool ID = %q, want claude-code", tool.ID)
	}
}

func TestRegistryPriorityBreaksMatchTie(t *testing.T) {
	reg, err := New(
		Tool{
			ID:          "low",
			DisplayName: "Low",
			Match:       MatchSpec{Name: "same"},
			Priority:    1,
		},
		Tool{
			ID:          "high",
			DisplayName: "High",
			Match:       MatchSpec{Name: "same"},
			Priority:    10,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.Match("same")
	if !ok {
		t.Fatal("expected same to match")
	}
	if tool.ID != "high" {
		t.Fatalf("tool ID = %q, want high", tool.ID)
	}
}

func TestNewWithCustomValidatesDiscordFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*CustomTool)
		want   string
	}{
		{
			name: "id",
			mutate: func(tool *CustomTool) {
				tool.ID = strings.Repeat("i", MaxToolIDLength+1)
			},
			want: "id must be at most 64 characters",
		},
		{
			name: "display name",
			mutate: func(tool *CustomTool) {
				tool.DisplayName = strings.Repeat("n", MaxDisplayNameLength+1)
			},
			want: "display_name must be at most 128 characters",
		},
		{
			name: "image URL",
			mutate: func(tool *CustomTool) {
				tool.ImageURL = "not-a-url"
			},
			want: "image_url must be a valid absolute http/https URL",
		},
		{
			name: "image key length",
			mutate: func(tool *CustomTool) {
				tool.ImageURL = ""
				tool.ImageKey = strings.Repeat("k", MaxImageValueLength+1)
			},
			want: "image_key must be at most 256 characters",
		},
		{
			// image_url and icon_slug/URL are incidentally covered by
			// ValidateHTTPURL (url.ParseRequestURI rejects raw control bytes),
			// but image_key is free text with no such built-in guard — this
			// was the field #422 review found reaching the wire unsanitized.
			name: "image key control characters",
			mutate: func(tool *CustomTool) {
				tool.ImageURL = ""
				tool.ImageKey = "ev\x1b[31mil\x07key"
			},
			want: "image_key must not contain control characters",
		},
		{
			name: "resolved URL shape",
			mutate: func(tool *CustomTool) {
				tool.ImageURL = ""
				tool.IconSlug = "file:///tmp/icon.png"
				tool.IconSource = IconSourceURL
			},
			want: "resolved image_url must be a valid absolute http/https URL",
		},
		{
			name: "resolved key length",
			mutate: func(tool *CustomTool) {
				tool.ImageURL = ""
				tool.IconSlug = strings.Repeat("k", MaxImageValueLength+1)
				tool.IconSource = IconSourceKey
			},
			want: "resolved image_key must be at most 256 characters",
		},
		{
			name: "buttons",
			mutate: func(tool *CustomTool) {
				tool.Buttons = []Button{{Label: "", URL: "https://example.test"}}
			},
			want: "buttons[0].label must not be empty",
		},
		{
			name: "display name control characters",
			mutate: func(tool *CustomTool) {
				tool.DisplayName = "\x1b[31mEvil\x07Tool"
			},
			want: "display_name must not contain control characters",
		},
		{
			name: "button label control characters",
			mutate: func(tool *CustomTool) {
				tool.Buttons = []Button{{Label: "Go\x07od", URL: "https://example.test"}}
			},
			want: "buttons[0].label must not contain control characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := CustomTool{
				ID:          "custom",
				DisplayName: "Custom",
				Match:       CustomMatch{Name: "custom"},
				ImageURL:    "https://example.test/custom.png",
			}
			tt.mutate(&tool)
			if _, err := NewWithCustom(tool); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NewWithCustom() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidateCustomToolRejectsTooShortDisplayName(t *testing.T) {
	err := ValidateCustomTool(CustomTool{DisplayName: "界"})
	if err == nil || !strings.Contains(err.Error(), "display_name must be at least 2 characters") {
		t.Fatalf("ValidateCustomTool() error = %v, want minimum-length error", err)
	}
}

func TestValidateCustomToolRejectsInvalidRegexes(t *testing.T) {
	tests := []struct {
		name string
		tool CustomTool
		want string
	}{
		{
			name: "match regex",
			tool: CustomTool{
				DisplayName: "Custom",
				Match:       CustomMatch{Regex: "([a-z"},
			},
			want: "match.regex: error parsing regexp",
		},
		{
			name: "exclude regex",
			tool: CustomTool{
				DisplayName: "Custom",
				Exclude:     "(*bad",
			},
			want: "exclude: error parsing regexp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCustomTool(tt.tool)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateCustomTool() error = %v, want %q", err, tt.want)
			}
		})
	}
}

// TestValidateHTTPURLRejectsControlC1AndBidiRunes guards #444:
// url.ParseRequestURI only rejects ASCII control characters, so a bidi
// override or a C1 control could otherwise reach an image or button URL and
// make the visible link text read differently from the address it resolves
// to. ValidateHTTPURL must reject these outright rather than accept a URL
// that "parses" but still carries a spoofing-capable rune.
func TestValidateHTTPURLRejectsControlC1AndBidiRunes(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{"bidi RLO", "https://example.test/a\u202ebcd"},
		{"C1 NEL", "https://example.test/a\u0085bcd"},
		{"ASCII control", "https://example.test/a\x01bcd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateHTTPURL(tt.url); err == nil {
				t.Fatalf("ValidateHTTPURL(%q) = nil, want rejection", tt.url)
			}
		})
	}
}

// TestValidateHTTPURLHostname guards #740: url.URL.Host includes the port, so
// ":443" is not empty although the URL names no host. The accepted list is the
// other half: a rejected URL turns presence off, so shapes that browsers and
// macOS repair themselves (raw spaces, quotes, backticks) stay valid.
func TestValidateHTTPURLHostname(t *testing.T) {
	for _, value := range []string{
		"https://:443",
		"http://:8080/logo.png",
		"https://:/logo.png",
		"https://user@:443/logo.png",
	} {
		if err := ValidateHTTPURL(value); err == nil {
			t.Errorf("ValidateHTTPURL(%q) = nil, want rejection", value)
		}
	}

	accepted := []string{
		"https://termp.polter.sh/",
		"https://termp.polter.sh/#feedback-turnstile",
		"https://example.com/lazygit.png",
		"https://cdn.discordapp.com/attachments/1/2/logo.png?ex=66a&is=66b&hm=abc&",
		"https://wsrv.nl/?url=cdn.simpleicons.org/git&output=png&w=256&h=256",
		"https://example.com/my%20logo%22%60.png",
		"https://example.com:8443/logo.png",
		"http://localhost:8080",
		"http://192.0.2.1/logo.png",
		"https://[2001:db8::1]/logo.png",
		"https://[2001:db8::1]:8443/logo.png",
		"https://user:pass@example.com/logo.png",
		"https://bücher.example/logo.png",
		"https://xn--bcher-kva.example/logo.png",
		"https://example.com/ロゴ.png",
		"HTTPS://EXAMPLE.COM/LOGO.PNG",
		"https://example.com/" + strings.Repeat("a", MaxButtonURLLength-len("https://example.com/")),
		"https://example.com/my logo.png",
		"https://example.com/a.png?title=my logo",
		"https://example.com/\"logo\".png",
		"https://example.com/`logo`.png",
	}
	builtins, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range builtins.Tools() {
		if tool.ImageURL != "" {
			accepted = append(accepted, tool.ImageURL)
		}
	}
	for _, value := range accepted {
		if err := ValidateHTTPURL(value); err != nil {
			t.Errorf("ValidateHTTPURL(%q) = %v, want nil", value, err)
		}
	}
}

// TestValidateHTTPURLHostRunesAndPort guards #833. Only the host and the port
// are restricted: the same characters stay valid in a path, where a joiner is
// part of an emoji. An empty want means the URL is accepted.
func TestValidateHTTPURLHostRunesAndPort(t *testing.T) {
	const badPort = "port must be from 1 to 65535"
	badHost := func(codepoint string) string {
		return "host must not contain whitespace or invisible characters (found " + codepoint + ")"
	}
	for _, tt := range []struct{ url, want string }{
		{"https://\u00a0/logo.png", badHost("U+00A0")},
		{"https://\u3000/logo.png", badHost("U+3000")},
		{"https://\u200d/logo.png", badHost("U+200D")},
		{"https://\u200c/logo.png", badHost("U+200C")},
		{"https://exa\u00a0mple.com/logo.png", badHost("U+00A0")},
		{"https://example.com:0/logo.png", badPort},
		{"https://example.com:99999/logo.png", badPort},

		{"https://user@example.com\u2003:443/logo.png", badHost("U+2003")},
		// url.Parse decodes non-ASCII escapes in a host.
		{"https://exa%C2%A0mple.com/logo.png", badHost("U+00A0")},
		{"https://exa%E2%80%AEmple.com/logo.png", badHost("U+202E")},
		{"https://exa%C2%80mple.com/logo.png", badHost("U+0080")},
		{"https://exa%E3%85%A4mple.com/logo.png", badHost("U+3164")},
		{"https://[fe80::1%25en\u00a00]/logo.png", badHost("U+00A0")},
		{"https://example.com:65536/logo.png", badPort},
		{"https://example.com:000/logo.png", badPort},
		{"https://example.com:99999999999999999999999/logo.png", badPort},
		{"https://[2001:db8::1]:0/logo.png", badPort},

		{"https://example.com:/logo.png", ""},
		{"https://example.com:1/logo.png", ""},
		{"https://example.com:65535/logo.png", ""},
		{"https://example.com:080/logo.png", ""},
		{"https://example.com/a\u00a0b\u3000c\u200cd.png?q=\u00a0#\u200d", ""},
		{"https://example.com/\U0001f468\u200d\U0001f469\u200d\U0001f467.png", ""},
		{"https://my_host/logo.png", ""},
		{"https://.../logo.png", ""},
		{"https://[fe80::1%25en0]:8080/logo.png", ""},
		{"https://[fe80::1%25Local%20Area]/logo.png", ""},
	} {
		err := ValidateHTTPURL(tt.url)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("ValidateHTTPURL(%+q) = %v, want %q", tt.url, err, tt.want)
		}
	}
}

// TestValidateButtonsRejectsDisallowedRunesInURL and
// TestNewWithCustomRejectsDisallowedRunesInImageURL exercise the same #444
// hole at the two call sites that reach ValidateHTTPURL for Discord-facing
// URLs: button URLs and image URLs.
func TestValidateButtonsRejectsDisallowedRunesInURL(t *testing.T) {
	err := ValidateButtons([]Button{{Label: "Hi", URL: "https://example.test/a\u202ebcd"}})
	if err == nil || !strings.Contains(err.Error(), "buttons[0].url must be a valid absolute http/https URL") {
		t.Fatalf("ValidateButtons() error = %v, want URL rejection", err)
	}
}

func TestURLFieldErrorsNameHostAndPortProblems(t *testing.T) {
	err := ValidateButtons([]Button{{Label: "Hi", URL: "https://example.test:0/"}})
	if err == nil || err.Error() != "buttons[0].url port must be from 1 to 65535" {
		t.Errorf("ValidateButtons() error = %v", err)
	}
	err = ValidateCustomTool(CustomTool{ID: "x", DisplayName: "Tool", ImageURL: "https://\u200d/logo.png"})
	if err == nil || err.Error() != "image_url host must not contain whitespace or invisible characters (found U+200D)" {
		t.Errorf("ValidateCustomTool() error = %v", err)
	}
}

func TestNewWithCustomRejectsDisallowedRunesInImageURL(t *testing.T) {
	tool := CustomTool{
		ID:          "bidi-image",
		DisplayName: "Bidi Image Tool",
		Match:       CustomMatch{Name: "bidi-image"},
		ImageURL:    "https://example.test/a\u202ebcd",
	}
	if _, err := NewWithCustom(tool); err == nil || !strings.Contains(err.Error(), "image_url must be a valid absolute http/https URL") {
		t.Fatalf("NewWithCustom() error = %v, want URL rejection", err)
	}
}

// TestValidateCustomToolAllowsLegitimateUnicodeDisplayNames guards against
// the #422 review's concern that rejecting bidi formatting controls could
// collaterally reject legitimate non-Latin or emoji display names: none of
// these contain U+061C/U+200E/U+200F/U+202A-E/U+2066-9 (the rejected set),
// only ordinary script characters, combining marks, joiners (ZWJ U+200D,
// Persian ZWNJ U+200C — distinct from the rejected bidi marks), variation
// selectors, and multi-codepoint emoji sequences.
func TestValidateCustomToolAllowsLegitimateUnicodeDisplayNames(t *testing.T) {
	names := []string{
		"🚀 Rocket",
		"👨‍👩‍👧‍👦 Family",
		"🇺🇸 USA Tool",
		"🇯🇵 Japan Tool",
		"café Tool",   // combining acute accent
		"Zürich Tool", // combining diaeresis
		"日本語ツール",
		"한글도구",
		"כלי עברי",
		"أداة عربية",
		"ابزار\u200cفارسی", // Persian ZWNJ (U+200C), not a rejected bidi mark
		"Ω Omega Tool",
		"Кириллица Tool",
		"ไทยเครื่องมือ",
		"கருவி தமிழ்",
		"🏳️‍🌈 Pride Tool",
		"👍🏽 ThumbsUp Tool",
		"naïve Tool",
		"Björk Tool",
		"🎉🎊 Party Tool",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			if err := ValidateCustomTool(CustomTool{DisplayName: name}); err != nil {
				t.Fatalf("ValidateCustomTool(%q) error = %v, want no error", name, err)
			}
		})
	}
}

func TestRegistryPriorityExtremesDoNotOverflow(t *testing.T) {
	high := Tool{
		ID:          "priority-max",
		DisplayName: "Maximum Priority",
		Match:       MatchSpec{Name: "priority-overflow-test"},
		Priority:    math.MaxInt64,
	}
	low := Tool{
		ID:          "priority-min",
		DisplayName: "Minimum Priority",
		Match:       MatchSpec{Name: "priority-overflow-test"},
		Priority:    math.MinInt64,
	}

	for _, tools := range [][]Tool{{high, low}, {low, high}} {
		reg, err := New(tools...)
		if err != nil {
			t.Fatal(err)
		}

		tool, ok := reg.Match("priority-overflow-test")
		if !ok {
			t.Fatal("expected priority-overflow-test to match")
		}
		if tool.ID != high.ID {
			t.Fatalf("tool ID = %q, want %q", tool.ID, high.ID)
		}
	}
}

func TestCustomToolOverridesBuiltInByID(t *testing.T) {
	reg, err := NewWithCustom(CustomTool{
		ID:          "codex-cli",
		DisplayName: "Custom Codex",
		Match:       CustomMatch{Name: "codex-custom"},
		ImageURL:    "https://example.test/codex.png",
		Priority:    200,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := reg.Match("codex"); ok {
		t.Fatal("did not expect original codex match after override")
	}

	tool, ok := reg.Match("codex-custom")
	if !ok {
		t.Fatal("expected custom codex to match")
	}
	if tool.DisplayName != "Custom Codex" || tool.ImageURL == "" {
		t.Fatalf("unexpected override: %#v", tool)
	}
}

func TestToolsReturnsDeepPublicCopies(t *testing.T) {
	reg, err := New(Tool{
		ID:          "copy-test",
		DisplayName: "Copy Test",
		Match:       MatchSpec{Regex: `copy-test`},
		Exclude:     `--helper`,
		ImageKey:    "copy-test",
		Buttons:     []Button{{Label: "Original", URL: "https://example.test/original"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var returned *Tool
	tools := reg.Tools()
	for i := range tools {
		if tools[i].ID == "copy-test" {
			returned = &tools[i]
			break
		}
	}
	if returned == nil {
		t.Fatal("copy-test tool not returned")
	}
	if returned.Match.compiled != nil || returned.compiledExclude != nil || returned.order != 0 {
		t.Fatalf("Tools returned private fields: %#v", *returned)
	}
	returned.Buttons[0].Label = "Mutated"
	returned.Buttons[0].URL = "https://example.test/mutated"

	matched, ok := reg.Match("copy-test")
	if !ok {
		t.Fatal("copy-test did not match")
	}
	if got := matched.Buttons[0]; got.Label != "Original" || got.URL != "https://example.test/original" {
		t.Fatalf("registry button mutated through Tools result: %#v", got)
	}
}

func TestResolverBuildsIconURLs(t *testing.T) {
	tests := []struct {
		name     string
		tool     Tool
		imageURL string
		imageKey string
	}{
		{
			name:     "simpleicons",
			tool:     Tool{ID: "vim", DisplayName: "Vim", Match: MatchSpec{Name: "vim"}, IconSlug: "vim", IconSource: IconSourceSimpleIcons},
			imageURL: "https://wsrv.nl/?url=cdn.simpleicons.org/vim&output=png&w=256&h=256",
		},
		{
			name:     "lobehub",
			tool:     Tool{ID: "claude", DisplayName: "Claude", Match: MatchSpec{Name: "claude"}, IconSlug: "claude-color", IconSource: IconSourceLobeHub},
			imageURL: "https://unpkg.com/@lobehub/icons-static-png@1.91.0/dark/claude-color.png",
		},
		{
			name:     "url source",
			tool:     Tool{ID: "url", DisplayName: "URL", Match: MatchSpec{Name: "url"}, IconSlug: "https://example.test/icon.png", IconSource: IconSourceURL},
			imageURL: "https://example.test/icon.png",
		},
		{
			name:     "key source",
			tool:     Tool{ID: "key", DisplayName: "Key", Match: MatchSpec{Name: "key"}, IconSlug: "uploaded-key", IconSource: IconSourceKey},
			imageKey: "uploaded-key",
		},
		{
			name:     "auto simpleicons",
			tool:     Tool{ID: "auto", DisplayName: "Auto", Match: MatchSpec{Name: "auto"}, IconSlug: "neovim"},
			imageURL: "https://wsrv.nl/?url=cdn.simpleicons.org/neovim&output=png&w=256&h=256",
		},
		{
			name:     "empty fallback",
			tool:     Tool{ID: "fallback", DisplayName: "Fallback", Match: MatchSpec{Name: "fallback"}},
			imageURL: GenericLogoURL,
		},
		{
			name:     "unknown source fallback",
			tool:     Tool{ID: "unknown", DisplayName: "Unknown", Match: MatchSpec{Name: "unknown"}, IconSlug: "thing", IconSource: "unknown"},
			imageURL: GenericLogoURL,
		},
		{
			name:     "explicit image url wins",
			tool:     Tool{ID: "explicit-url", DisplayName: "Explicit URL", Match: MatchSpec{Name: "explicit-url"}, ImageURL: "https://example.test/explicit.png", IconSlug: "vim", IconSource: IconSourceSimpleIcons},
			imageURL: "https://example.test/explicit.png",
		},
		{
			name:     "explicit image key wins",
			tool:     Tool{ID: "explicit-key", DisplayName: "Explicit Key", Match: MatchSpec{Name: "explicit-key"}, ImageKey: "asset-key", IconSlug: "vim", IconSource: IconSourceSimpleIcons},
			imageKey: "asset-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg, err := newFromTools([]Tool{tt.tool})
			if err != nil {
				t.Fatal(err)
			}
			tools := reg.Tools()
			if len(tools) != 1 {
				t.Fatalf("len(tools) = %d, want 1", len(tools))
			}
			if tools[0].ImageURL != tt.imageURL {
				t.Fatalf("ImageURL = %q, want %q", tools[0].ImageURL, tt.imageURL)
			}
			if tools[0].ImageKey != tt.imageKey {
				t.Fatalf("ImageKey = %q, want %q", tools[0].ImageKey, tt.imageKey)
			}
		})
	}
}

func TestCustomToolIconSlugResolves(t *testing.T) {
	reg, err := NewWithCustom(CustomTool{
		ID:          "mine",
		DisplayName: "Mine",
		Match:       CustomMatch{Name: "mine"},
		IconSlug:    "neovim",
		IconSource:  IconSourceSimpleIcons,
	})
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.Match("mine")
	if !ok {
		t.Fatal("expected custom tool to match")
	}
	want := "https://wsrv.nl/?url=cdn.simpleicons.org/neovim&output=png&w=256&h=256"
	if tool.ImageURL != want {
		t.Fatalf("ImageURL = %q, want %q", tool.ImageURL, want)
	}
}

// TestCustomToolIconSlugEscapesQueryInjection is the #489 regression test: a
// slug containing "&url=" must not be able to smuggle a second "url" query
// parameter into the wsrv.nl proxy request, which would let it fetch and
// serve an attacker-controlled image instead of the intended Simple Icons
// asset. DisplayName must be a valid (2+ char) value here, or
// ValidateCustomTool rejects the tool before resolveIcon ever sees the slug.
func TestCustomToolIconSlugEscapesQueryInjection(t *testing.T) {
	const maliciousSlug = "git&url=http://evil.example/x.png"

	reg, err := NewWithCustom(CustomTool{
		ID:          "mine",
		DisplayName: "Mine",
		Match:       CustomMatch{Name: "mine"},
		IconSlug:    maliciousSlug,
		IconSource:  IconSourceSimpleIcons,
	})
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.Match("mine")
	if !ok {
		t.Fatal("expected custom tool to match")
	}

	want := "https://wsrv.nl/?url=cdn.simpleicons.org/git%26url%3Dhttp%3A%2F%2Fevil.example%2Fx.png&output=png&w=256&h=256"
	if tool.ImageURL != want {
		t.Fatalf("ImageURL = %q, want %q", tool.ImageURL, want)
	}

	parsed, err := url.Parse(tool.ImageURL)
	if err != nil {
		t.Fatalf("resolved ImageURL does not parse as a URL: %v", err)
	}
	values := parsed.Query()
	if got := len(values["url"]); got != 1 {
		t.Fatalf("query has %d \"url\" params, want exactly 1 (values=%v)", got, values["url"])
	}
	if got := values.Get("url"); got != "cdn.simpleicons.org/git&url=http://evil.example/x.png" {
		t.Fatalf("url param = %q, want the slug embedded verbatim (undecoded) as one value", got)
	}
}

func TestEmbeddedCatalogLoadsBroadCoverage(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tools := reg.Tools()
	if len(tools) <= 30 {
		t.Fatalf("len(tools) = %d, want > 30", len(tools))
	}

	for _, tool := range tools {
		if tool.ImageURL == "" && tool.ImageKey == "" {
			t.Fatalf("tool %q has no resolved image", tool.ID)
		}
	}
}

func TestEmbeddedCatalogFlagshipLogosAreSelfHosted(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	wantURLs := map[string]string{
		"claude-code": "https://termp.polter.sh/logos/claude-code.png",
		"gemini-cli":  "https://termp.polter.sh/logos/gemini-cli.png",
		"codex-cli":   "https://termp.polter.sh/logos/codex-cli.png",
		"aider":       "https://termp.polter.sh/logos/aider.png",
		"ollama":      "https://termp.polter.sh/logos/ollama.png",
	}

	for _, tool := range reg.Tools() {
		want, ok := wantURLs[tool.ID]
		if !ok {
			continue
		}
		if tool.ImageURL != want {
			t.Errorf("tool %q ImageURL = %q, want %q", tool.ID, tool.ImageURL, want)
		}
		delete(wantURLs, tool.ID)
	}

	for id := range wantURLs {
		t.Errorf("flagship tool %q not found in embedded catalog", id)
	}
}

func TestEmbeddedCatalogSampleMatches(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		id   string
	}{
		{name: "agy", id: "antigravity-cli"},
		{name: "nvim", id: "nvim"},
		{name: "vim", id: "vim"},
		{name: "lazygit", id: "lazygit"},
		{name: "k9s", id: "k9s"},
		{name: "tmux", id: "tmux"},
		{name: "zellij", id: "zellij"},
		{name: "yazi", id: "yazi"},
		{name: "htop", id: "htop"},
		{name: "btop", id: "btop"},
		{name: "btm", id: "bottom"},
		{name: "lazydocker", id: "lazydocker"},
		{name: "ncdu", id: "ncdu"},
		{name: "neomutt", id: "neomutt"},
		// These short names are intentionally exact-name only. They are useful tools
		// but remain ambiguous outside process identity matching.
		{name: "lf", id: "lf"},
		{name: "mc", id: "mc"},
		{name: "task", id: "taskwarrior"},
		{name: "spt", id: "spotify-tui"},
		{name: "dust", id: "dust"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, ok := reg.Match(tt.name)
			if !ok {
				t.Fatalf("expected %q to match", tt.name)
			}
			if tool.ID != tt.id {
				t.Fatalf("Match(%q) ID = %q, want %q", tt.name, tool.ID, tt.id)
			}
		})
	}
}

func TestEmbeddedCatalogEveryBuiltInMatchesGenuineInvocation(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		exe  string // defaults to /usr/local/bin/<name>
		id   string
	}{
		{name: "claude", id: "claude-code"},
		{name: "gemini", id: "gemini-cli"},
		{name: "agy", id: "antigravity-cli"},
		{name: "codex", id: "codex-cli"},
		{name: "aider", id: "aider"},
		{name: "ollama", id: "ollama"},
		{name: "nvim", id: "nvim"},
		{name: "vim", id: "vim"},
		{name: "emacs", id: "emacs"},
		{name: "hx", id: "helix"},
		{name: "nano", id: "nano"},
		{name: "micro", id: "micro"},
		{name: "kak", id: "kakoune"},
		{name: "tmux", id: "tmux"},
		{name: "zellij", id: "zellij"},
		{name: "screen", id: "screen"},
		{name: "lazygit", id: "lazygit"},
		{name: "gitui", id: "gitui"},
		{name: "tig", id: "tig"},
		{name: "yazi", id: "yazi"},
		{name: "ranger", id: "ranger"},
		{name: "nnn", id: "nnn"},
		{name: "lf", id: "lf"},
		{name: "mc", id: "mc"},
		{name: "broot", id: "broot"},
		{name: "htop", id: "htop"},
		{name: "btop", id: "btop"},
		{name: "glances", id: "glances"},
		{name: "btm", id: "bottom"},
		{name: "gtop", id: "gtop"},
		{name: "bpytop", id: "bpytop"},
		{name: "k9s", id: "k9s"},
		{name: "lazydocker", id: "lazydocker"},
		{name: "ctop", id: "ctop"},
		{name: "kubectl-tui", id: "kubectl-tui"},
		{name: "ncdu", id: "ncdu"},
		{name: "gdu", id: "gdu"},
		{name: "task", id: "taskwarrior"},
		{name: "calcurse", id: "calcurse"},
		{name: "neomutt", id: "neomutt"},
		{name: "weechat", id: "weechat"},
		{name: "irssi", id: "irssi"},
		{name: "cmus", id: "cmus"},
		{name: "ncmpcpp", id: "ncmpcpp"},
		{name: "spt", id: "spotify-tui"},
		{name: "spotify_player", id: "spotify-player"},
		{name: "gping", id: "gping"},
		{name: "bandwhich", id: "bandwhich"},
		{name: "dust", id: "dust"},
		{name: "opencode", id: "opencode"},
		{name: "pi", id: "pi"},
		{name: "omp", id: "oh-my-pi"},
		{name: "qwen", id: "qwen-code"},
		{name: "droid", id: "droid"},
		{name: "cline", id: "cline"},
		{name: "spf", id: "superfile"},
		{name: "gh-dash", id: "gh-dash"},
		{name: "dive", id: "dive"},
		{name: "dua", id: "dua"},
		{name: "nvtop", id: "nvtop"},
		{name: "macmon", id: "macmon"},
		{name: "lnav", id: "lnav"},
		{name: "pgcli", id: "pgcli"},
		{name: "mycli", id: "mycli"},
		{name: "copilot", id: "github-copilot-cli"},
		{name: "grok", exe: "/home/me/.grok/downloads/grok-linux-x86_64", id: "grok-build"},
		{name: "goose", id: "goose"},
		{name: "amp", exe: "/home/me/.amp/bin/amp", id: "amp"},
		{name: "kilocode", id: "kilo-cli"},
		{name: "crush", id: "crush"},
		{name: "fresh", id: "fresh"},
		{name: "hermes", exe: "/home/me/.hermes/tools/python-3.14.9+20261021-linux-arm64/bin/python3.14", id: "hermes-agent"},
	}

	if got, want := len(tests), len(reg.Tools()); got != want {
		t.Fatalf("genuine invocation cases = %d, built-ins = %d", got, want)
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			exe := tt.exe
			if exe == "" {
				exe = "/usr/local/bin/" + tt.name
			}
			tool, ok := reg.MatchProcess(ProcessInfo{
				Name:    tt.name,
				Exe:     exe,
				Cmdline: tt.name,
				Argv0:   tt.name,
			})
			if !ok {
				t.Fatalf("expected %q to match", tt.name)
			}
			if tool.ID != tt.id {
				t.Fatalf("MatchProcess(%q) ID = %q, want %q", tt.name, tool.ID, tt.id)
			}
		})
	}
}

// TestEmbeddedCatalogApprovedToolLaunchShapes covers #679 with the argv each
// tool's published launcher produces.
func TestEmbeddedCatalogApprovedToolLaunchShapes(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		argv []string
		want string
	}{
		{[]string{"opencode"}, "opencode"},
		{[]string{`C:\npm\node_modules\opencode-ai\bin\opencode.exe`}, "opencode"},
		{[]string{"node", "/opt/homebrew/bin/pi"}, "pi"},
		{[]string{"pi"}, "pi"}, // process.title replaces argv on Unix
		{[]string{"node", `C:\npm\node_modules\@earendil-works\pi-coding-agent\dist\bundle\cli.js`}, "pi"},
		{[]string{"node", `C:\npm\node_modules\@mariozechner\pi-coding-agent\dist\cli.js`}, "pi"},
		{[]string{"bun", "/home/me/.bun/bin/omp"}, "oh-my-pi"},
		{[]string{"bun", `C:\npm\node_modules\@oh-my-pi\pi-coding-agent\dist\cli.js`}, "oh-my-pi"},
		{[]string{"node", "/opt/homebrew/bin/qwen"}, "qwen-code"},
		{[]string{`C:\Program Files\nodejs\node.exe`, "--expose-gc", `C:\npm\node_modules\@qwen-code\qwen-code\cli.js`}, "qwen-code"},
		{[]string{"/home/me/.local/lib/qwen-code/node/bin/node", "/home/me/.local/lib/qwen-code/lib/cli-entry.js"}, "qwen-code"},
		{[]string{`C:\qwen-code\node\node.exe`, "--expose-gc", `C:\qwen-code\lib\cli.js`}, "qwen-code"},
		{[]string{"droid"}, "droid"},
		{[]string{"node", `C:\npm\node_modules\@factory\cli\bin\droid`}, "droid"},
		{[]string{"node", "/opt/homebrew/bin/cline"}, "cline"},
		{[]string{"/usr/local/lib/node_modules/cline/bin/.cline"}, "cline"}, // postinstall's cached binary
		{[]string{`C:\npm\node_modules\@cline\cli-windows-x64\bin\cline.exe`}, "cline"},
		{[]string{"spf"}, "superfile"},
		{[]string{"/home/me/.local/share/gh/extensions/gh-dash/gh-dash"}, "gh-dash"},
		{[]string{"dive", "alpine:latest"}, "dive"},
		{[]string{"dua", "i"}, "dua"},
		{[]string{"nvtop"}, "nvtop"},
		{[]string{"macmon"}, "macmon"},
		{[]string{"lnav", "/var/log/syslog"}, "lnav"},
		{[]string{"/usr/bin/python3", "/usr/bin/pgcli", "mydb"}, "pgcli"},
		{[]string{"/usr/bin/python3 /usr/bin/pgcli postgres://me@db.example/app"}, "pgcli"}, // setproctitle joins argv
		{[]string{"/usr/bin/python3", "/usr/bin/mycli", "mydb"}, "mycli"},

		{[]string{"pip"}, ""},
		{[]string{"/home/pi/bin/server"}, ""},
		{[]string{"python3", "/home/pi/app.py"}, ""},
		{[]string{"node", "/srv/pi/dist/cli.js"}, ""},
		{[]string{"node", "/srv/pi-coding-agent/dist/cli.js"}, ""},
		{[]string{"gh", "dash"}, ""},
		{[]string{"spfquery"}, ""},
		{[]string{"dual"}, ""},
		{[]string{"divergence"}, ""},
		{[]string{"droidcam"}, ""},
		{[]string{"node", "/srv/droid/server.js"}, ""},
		{[]string{"node", "/home/me/.cline/mcp/server.js"}, ""},
		{[]string{"node", "/src/qwen-code/scripts/build.js"}, ""},
		{[]string{"nvtop-aggregate"}, ""},
		{[]string{"python3", "/src/pgcli/setup.py"}, ""},
		{[]string{"/venvs/pgcli/bin/python", "/srv/app.py"}, ""},
		{[]string{"less", "/usr/bin/pgcli"}, ""},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{Name: tt.argv[0], Argv0: tt.argv[0], Argv: tt.argv, Cmdline: strings.Join(tt.argv, " ")})
		if tool.ID != tt.want {
			t.Errorf("argv %q: got (%q, %v), want %q", tt.argv, tool.ID, ok, tt.want)
		}
	}
}

// TestMatchProcessIgnoresArgumentsInJoinedTitle covers #690: setproctitle leaves
// the whole command line in argv0, where an argument must not name the program.
func TestMatchProcessIgnoresArgumentsInJoinedTitle(t *testing.T) {
	const python = "/usr/bin/python3.12"
	const pgcli = "/usr/bin/python3 /usr/bin/pgcli "
	reg, err := NewWithCustom(CustomTool{
		ID: "dbtool", DisplayName: "DB tool", Match: CustomMatch{Name: "dbtool"}, Exclude: "^daemon$", Priority: 99,
	})
	if err != nil {
		t.Fatal(err)
	}

	type testCase struct{ name, exe, title, want string }
	tests := []testCase{
		{"", python, pgcli + "postgres://me@db.example/sh", "pgcli"},
		// macOS takes a long name from the end of argv0.
		{"sh", "/opt/python3.14-custom", pgcli + "postgres://me@db.example/sh", "pgcli"},
		{"task", "/opt/python3.14-custom", pgcli + "postgres://me@db.example/task", "pgcli"},
		{"python3.12", python, pgcli + "claude", "pgcli"},
		{"python3.12", python, pgcli + "mydb claude", "pgcli"},
		{"python3.12", python, pgcli + "-h /run/task claude", "pgcli"},
		{"python3.12", python, pgcli + "host=/run/task dbname=claude", "pgcli"},
		{"python3.12", python, "/usr/bin/python3 -m pgcli -d claude", "pgcli"},
		{"python3.12", python, "/usr/bin/python3 venv/bin/pgcli postgres://db.example/claude", "pgcli"},
		{"python3.12", python, "/Users/me/agy demo/bin/python /Users/me/agy demo/bin/pgcli postgres://db.example/task", "pgcli"},
		{"python3.12", python, "/Users/me/python demo/bin/python /Users/me/.local/bin/pgcli mydb", "pgcli"},

		{"python3.12", python, pgcli + "-h/run/claude", "pgcli"},
		{"python3.12", python, pgcli + "--pgclirc conf/claude", "pgcli"},
		{"python3.12", python, "/Users/me/bin/Code -old/bin/python /Users/me/bin/Code -old/bin/pgcli postgres://db.example/task", "pgcli"},
		{"python3.12", python, "/w/py -old/bin/python /w/py -old/bin/pgcli mydb", "pgcli"},

		// Any other program that joins its arguments into its title.
		{"python3.12", python, "/usr/bin/python3 /srv/app.py /srv/task", ""},
		{"python3.12", python, "/usr/bin/python3 /usr/bin/dbtool /srv/task", "dbtool"},
		{"python3.12", python, "/usr/bin/python3 /usr/bin/dbtool daemon", ""},
		{"nginx", "/usr/sbin/nginx", "nginx: master process /usr/sbin/nginx -c /srv/task", ""},

		// A path with spaces is not a title.
		{"", "", "/Users/me/My Tools/task", "taskwarrior"},
		{"", "", "/Users/me/node - old/task", "taskwarrior"},
		{"", "", `C:\Program Files\Tools\task.exe`, "taskwarrior"},
	}
	for _, tool := range reg.Tools() {
		if tool.Match.Name != "" {
			tests = append(tests, testCase{"python3.12", python, pgcli + "postgres://me@db.example/" + tool.Match.Name, "pgcli"})
		}
	}

	// A folder in the script's path can look like an argument.
	for _, folder := range []string{"Code -old", "Code (v=2)", "Code v=2", "Work -2024", "Code - old", "pi -old", "Code -old stuff", "bin/Code -old", "bin/Code -old stuff"} {
		for _, args := range []string{"mydb", "-h /run/task claude", "postgres://db.example/task"} {
			tests = append(tests, testCase{"python3.12", python, "/usr/bin/python3 /w/" + folder + "/venv/bin/pgcli " + args, "pgcli"})
		}
	}

	for _, tt := range tests {
		tool, ok := reg.MatchProcess(ProcessInfo{
			Name: tt.name, Exe: tt.exe, Argv0: tt.title, Argv: []string{tt.title, "", ""}, Cmdline: tt.title,
		})
		if tool.ID != tt.want {
			t.Errorf("name %q title %q: got (%q, %v), want %q", tt.name, tt.title, tool.ID, ok, tt.want)
		}
	}
}

// TestMatchProcessKeepsUntouchedArgvWithTitleLikePath covers paths that look
// like a joined title but belong to a process that never changed its title (#690).
func TestMatchProcessKeepsUntouchedArgvWithTitleLikePath(t *testing.T) {
	const python = "/opt/python/bin/python3.12"
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name, exe string
		argv      []string
		want      string
	}{
		{"python3.12", python, []string{"/w/Code -old/venv/bin/python", "/w/Code -old/venv/bin/aider"}, "aider"},
		{"python3.12", python, []string{"/w/Code (v=2)/venv/bin/python", "/w/Code (v=2)/venv/bin/aider"}, "aider"},
		{"python3.12", python, []string{"/w/python -old/venv/bin/python", "/w/python -old/venv/bin/aider"}, "aider"},
		{"python3.12", python, []string{"/w/task -old/venv/bin/python", "app.py"}, ""},

		// Without arguments, only the executable tells a path from a title.
		{"python3.12", python, []string{"/w/task -old/venv/bin/python"}, ""},
		{"server", "/w/task -old/bin/server", []string{"/w/task -old/bin/server"}, ""},
		{"vim.basic", "/usr/bin/vim.basic", []string{"/w/task -old/bin/vim"}, "vim"},
		{"vim.basic", "/usr/bin/vim.basic", []string{"/w/node -old/bin/vim"}, "vim"},
		{"codex.basic", "/usr/bin/codex.basic", []string{"/w/Code -old/bin/codex"}, "codex-cli"},
		{"t", "/w/task -old/bin/t", []string{"/w/task -old/bin/t"}, ""},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{
			Name: tt.name, Exe: tt.exe, Argv0: tt.argv[0], Argv: tt.argv, Cmdline: strings.Join(tt.argv, " "),
		})
		if tool.ID != tt.want {
			t.Errorf("exe %q argv %q: got (%q, %v), want %q", tt.exe, tt.argv, tool.ID, ok, tt.want)
		}
	}
}

// TestMatchProcessKeepsSpacedArgv0Whole covers #687: the detector joins argv
// into Cmdline without quotes, so its first word can be part of a directory name.
func TestMatchProcessKeepsSpacedArgv0Whole(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		argv []string
		want string
	}{
		{"server", []string{"/Users/me/agy demo/server", "30"}, ""},
		{"worker", []string{"/Users/me/task runner/worker"}, ""},
		{"node.exe", []string{`C:\Users\Pi Smith\AppData\Local\nvm\v22\node.exe`, `C:\srv\app.js`}, ""},
		{"nvim", []string{"/Users/me/agy workspace/bin/nvim", "30"}, "nvim"},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{
			Name:    tt.name,
			Exe:     tt.argv[0],
			Argv0:   tt.argv[0],
			Argv:    tt.argv,
			Cmdline: strings.Join(tt.argv, " "),
		})
		if tool.ID != tt.want {
			t.Errorf("argv %q: got (%q, %v), want %q", tt.argv, tool.ID, ok, tt.want)
		}
	}
}

// TestEmbeddedCatalogSpacedDirectoryNames covers #691: a tool name followed or
// preceded by a space is part of a longer name, not the tool.
func TestEmbeddedCatalogSpacedDirectoryNames(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}
	check := func(argv []string, want string) {
		t.Helper()
		tool, ok := reg.MatchProcess(ProcessInfo{
			Name:    normalizeName(argv[0]),
			Exe:     argv[0],
			Argv0:   argv[0],
			Argv:    argv,
			Cmdline: strings.Join(argv, " "),
		})
		if tool.ID != want {
			t.Errorf("argv %q: got (%q, %v), want %q", argv, tool.ID, ok, want)
		}
	}

	for _, tt := range []struct {
		command string
		runtime string // empty for tools that are only ever native binaries
		script  string
		want    string
	}{
		{"claude", "node", "claude.js", "claude-code"},
		{"gemini", "node", "gemini.js", "gemini-cli"},
		{"codex", "node", "codex.js", "codex-cli"},
		{"aider", "python3", "aider.py", "aider"},
		{"ranger", "python3", "ranger.py", "ranger"},
		{"glances", "python3", "glances.py", "glances"},
		{"gtop", "node", "gtop.js", "gtop"},
		{"bpytop", "python3", "bpytop.py", "bpytop"},
		{"neomutt", "", "", "neomutt"},
		{"mutt", "", "", "neomutt"},
	} {
		check([]string{"/Users/me/" + tt.command + " notes/my-server"}, "")
		check([]string{"/Users/me/my " + tt.command}, "")
		check([]string{`C:\Users\me\` + tt.command + ` notes\my-server.exe`}, "")
		check([]string{"node", "/Users/me/" + tt.command + " notes/server.js"}, "")
		check([]string{"python3", "/Users/me/" + tt.command + " notes/helper.py"}, "")
		check([]string{"/Users/me/" + tt.command + " workspace/bin/nvim"}, "nvim")
		check([]string{"postgres: me " + tt.command + " [local] idle"}, "")

		// The shapes each tool really launches in still match.
		check([]string{tt.command}, tt.want)
		check([]string{"/opt/my tools/bin/" + tt.command, "--flag", "value"}, tt.want)
		check([]string{`C:\Program Files\bin\` + tt.command + ".exe", "--flag"}, tt.want)
		if tt.runtime == "" {
			continue
		}
		check([]string{tt.runtime, "/opt/my tools/bin/" + tt.command, "--flag", "value"}, tt.want)
		check([]string{tt.runtime, "/opt/my tools/lib/" + tt.script}, tt.want)
		check([]string{`C:\Program Files\bin\` + tt.runtime + ".exe", `C:\my tools\` + tt.script, "--flag"}, tt.want)
		check([]string{`C:\Program Files\bin\` + tt.runtime + ".exe", `C:\my tools\` + tt.command + ".exe"}, tt.want)
	}
}

// TestEmbeddedCatalogSharedNameTools covers #681: tools whose command name
// another program also uses. exe is the resolved path the OS reports, which is
// the link target when the command is a symlink.
func TestEmbeddedCatalogSharedNameTools(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	const (
		node    = "/usr/bin/node"
		winNode = `C:\Program Files\nodejs\node.exe`
	)
	for _, tt := range []struct {
		exe  string
		argv []string
		want string
	}{
		// GitHub Copilot CLI: install script, Homebrew cask, Windows, npm loader and its child.
		{"/home/me/.local/bin/copilot", []string{"copilot"}, "github-copilot-cli"},
		{"/usr/local/bin/copilot", []string{"copilot", "--resume"}, "github-copilot-cli"},
		{"/opt/homebrew/Caskroom/copilot-cli/1.0.129/copilot", []string{"copilot", "-p", "explain"}, "github-copilot-cli"},
		{`C:\Users\me\copilot.exe`, []string{"copilot.exe"}, "github-copilot-cli"},
		{node, []string{"node", "/usr/local/bin/copilot"}, "github-copilot-cli"},
		{winNode, []string{"node", `C:\npm\node_modules\@github\copilot\npm-loader.js`}, "github-copilot-cli"},
		{"/usr/lib/node_modules/@github/copilot/node_modules/@github/copilot-linux-x64/copilot", []string{"/usr/lib/node_modules/@github/copilot/node_modules/@github/copilot-linux-x64/copilot"}, "github-copilot-cli"},
		// AWS Copilot shares /usr/local/bin/copilot, so only its commands tell it apart.
		{"/usr/local/bin/copilot", []string{"copilot", "svc", "logs", "--follow"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "svc", "exec"}, ""},
		{"/opt/homebrew/Cellar/copilot/1.34.1/bin/copilot", []string{"copilot", "deploy"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "docs"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "env", "ls"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "job", "logs"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "task", "run"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "run", "local"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "storage", "init"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "secret", "init"}, ""},
		{"/usr/local/bin/copilot", []string{"copilot", "pipeline", "status"}, ""},
		// Deliberate: GitHub's own init, app, version and completion are hidden, because AWS uses the same words.
		{"/home/me/.local/bin/copilot", []string{"copilot", "init"}, ""},
		{"/home/me/.local/bin/copilot", []string{"copilot", "app"}, ""},
		{"/home/me/.local/bin/copilot", []string{"copilot", "version"}, ""},
		{"/home/me/.local/bin/copilot", []string{"copilot", "completion", "zsh"}, ""},
		{winNode, []string{"node", `C:\npm\node_modules\@github\copilot\npm-loader.js`, "init"}, ""},
		// Deliberate: AWS Copilot without a command prints help and exits, so it is left matching.
		{"/opt/homebrew/Cellar/copilot/1.34.1/bin/copilot", []string{"copilot"}, "github-copilot-cli"},

		// Grok Build: stock and unified installers, Windows copies, npm global and local installs.
		{"/home/me/.grok/downloads/grok-linux-x86_64", []string{"grok"}, "grok-build"},
		{"/Users/me/.grok/downloads/grok-macos-aarch64", []string{"agent"}, "grok-build"},
		{"/home/me/.grok/downloads/agent-host-0.1.7567-linux-x86_64", []string{"gork"}, "grok-build"},
		{`C:\Users\me\.grok\bin\grok.exe`, []string{"grok"}, "grok-build"},
		{`C:\Users\me\.grok\bin\agent.exe`, []string{"agent"}, "grok-build"},
		{`C:\Users\me\.grok\bin\gork.exe`, []string{"gork"}, "grok-build"},
		{"/home/me/.grok/bin/grok-1.0.122", []string{"/home/me/.grok/bin/grok"}, "grok-build"},
		{"/srv/app/node_modules/@xai-official/grok/bin/grok-native", []string{"grok"}, "grok-build"},
		{"/srv/app/node_modules/@xai-official/grok-linux-x64/bin/grok", []string{"grok"}, "grok-build"},
		{winNode, []string{"node", `C:\npm\node_modules\@xai-official\grok\bin\grok`}, "grok-build"},
		{"/opt/homebrew/Cellar/grok/0.9.2_2/bin/grok", []string{"grok", "-f", "grok.conf"}, ""},
		{"/usr/bin/grok", []string{"grok"}, ""},
		{node, []string{"node", "/usr/local/bin/grok"}, ""}, // community @vibe-kit/grok-cli
		{winNode, []string{"node", `C:\npm\node_modules\@vibe-kit\grok-cli\dist\index.js`}, ""},
		{"/usr/local/bin/agent", []string{"agent"}, ""},
		// Deliberate: a custom GROK_HOME or, on Windows, GROK_BIN_DIR is missed.
		{"/opt/xai/bin/grok-1.0.122", []string{"grok"}, ""},
		{`D:\tools\grok.exe`, []string{"grok"}, ""},

		// Goose: install script, Homebrew, Windows.
		{"/home/me/.local/bin/goose", []string{"goose"}, "goose"},
		{"/home/me/.local/bin/goose", []string{"goose", "session"}, "goose"},
		{"/opt/homebrew/Cellar/block-goose-cli/1.64.0/bin/goose", []string{"goose", "run", "-t", "hi"}, "goose"},
		{`C:\Users\me\.local\bin\goose.exe`, []string{"goose", "configure"}, "goose"},
		// pressly/goose always starts with a command, a flag or a driver.
		{"/opt/homebrew/Cellar/goose/3.30.2/bin/goose", []string{"goose", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "up-by-one"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "up-to", "20240101000000"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "down"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "down-to", "0"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "redo"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "reset"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "status"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "validate"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "-dir", "migrations", "postgres", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "--dir=migrations", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "postgres", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "mysql", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "mssql", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "azuresql", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "sqlite3", "foo.db", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "clickhouse", "dsn", "up"}, ""},
		// Accepted by pressly/goose but missing from its usage text.
		{"/home/me/go/bin/goose", []string{"goose", "pgx", "dsn", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "sqlite", "foo.db", "up"}, ""},
		{"/home/me/go/bin/goose", []string{"goose", "sqlserver", "dsn", "up"}, ""},
		// Deliberate: without arguments it prints usage and exits, so it is left matching.
		{"/home/me/go/bin/goose", []string{"goose"}, "goose"},

		// Amp: install scripts, npm, Homebrew tap.
		{"/home/me/.amp/bin/amp", []string{"amp"}, "amp"},
		{`C:\Users\me\.amp\bin\amp.exe`, []string{"amp"}, "amp"},
		{"/usr/lib/node_modules/@ampcode/cli/bin/amp", []string{"amp"}, "amp"},
		{`C:\npm\node_modules\@ampcode\cli\bin\amp.exe`, []string{`C:\npm\node_modules\@ampcode\cli\bin\amp.exe`}, "amp"},
		{"/usr/lib/node_modules/@sourcegraph/amp/node_modules/@ampcode/cli/bin/amp", []string{"amp"}, "amp"},
		{"/usr/lib/node_modules/@ampcode/cli/node_modules/@ampcode/cli-linux-x64/amp", []string{"amp"}, "amp"},
		{"/opt/homebrew/Cellar/ampcode/0.0.1798574443-g31ef3f/bin/amp", []string{"amp"}, "amp"},
		// The amp text editor.
		{"/opt/homebrew/Cellar/amp/0.7.1/bin/amp", []string{"amp", "notes.txt"}, ""},
		{"/home/me/.cargo/bin/amp", []string{"amp"}, ""},
		{"/usr/bin/amp", []string{"amp"}, ""},
		// Deliberate: a custom AMP_HOME is missed.
		{"/opt/amp-home/bin/amp", []string{"amp"}, ""},

		// Kilo CLI: npm launcher and native child, install script, Homebrew tap, AUR.
		{node, []string{"node", "/usr/local/bin/kilocode"}, "kilo-cli"},
		{winNode, []string{"node", `C:\npm\node_modules\@kilocode\cli\bin\kilo`}, "kilo-cli"},
		{"/usr/lib/node_modules/@kilocode/cli/bin/.kilo", []string{"/usr/lib/node_modules/@kilocode/cli/bin/.kilo"}, "kilo-cli"},
		{"/usr/lib/node_modules/@kilocode/cli-linux-x64-baseline-musl/bin/kilo", []string{"kilo"}, "kilo-cli"},
		{`C:\npm\node_modules\@kilocode\cli-windows-x64\bin\kilo.exe`, []string{"kilo.exe"}, "kilo-cli"},
		{"/home/me/.kilo/bin/kilo", []string{"kilo"}, "kilo-cli"},
		{`C:\Users\me\.kilo\bin\kilo.exe`, []string{"kilo"}, "kilo-cli"},
		{"/opt/homebrew/Cellar/kilo/7.11.3/libexec/kilo", []string{"/opt/homebrew/Cellar/kilo/7.11.3/libexec/kilo"}, "kilo-cli"},
		{"/usr/lib/kilo/kilo", []string{"/usr/lib/kilo/kilo"}, "kilo-cli"},
		// antirez/kilo, the tutorial editor.
		{"/usr/bin/kilo", []string{"kilo", "main.c"}, ""},
		{"/home/me/src/kilo/kilo", []string{"./kilo", "main.c"}, ""},
		// Deliberate: a Kilo CLI binary placed by hand looks like the editor and is missed.
		{"/usr/local/bin/kilo", []string{"kilo"}, ""},

		// Crush: Homebrew, distro package, go install, npm launcher and its child.
		{"/opt/homebrew/Caskroom/crush/1.2.1/crush", []string{"crush"}, "crush"},
		{"/usr/bin/crush", []string{"crush", "run", "hi"}, "crush"},
		{"/home/me/go/bin/crush", []string{"crush"}, "crush"},
		{`C:\Users\me\crush.exe`, []string{"crush"}, "crush"},
		{node, []string{"node", "/usr/local/bin/crush"}, "crush"},
		{"/usr/lib/node_modules/@charmland/crush/bin/crush", []string{"/usr/lib/node_modules/@charmland/crush/bin/crush"}, "crush"},
		{`C:\npm\node_modules\@charmland\crush\bin\crush.exe`, []string{`C:\npm\node_modules\@charmland\crush\bin\crush.exe`}, "crush"},
		// The crush shell, installed only with cargo, and any copy used as a login shell.
		{"/home/me/.cargo/bin/crush", []string{"crush"}, ""},
		{`C:\Users\me\.cargo\bin\crush.exe`, []string{"crush"}, ""},
		{"/opt/cargo/bin/crush", []string{"crush"}, ""}, // custom CARGO_HOME
		{"/home/me/src/crush/target/release/crush", []string{"./target/release/crush"}, ""},
		{"/home/me/src/crush/target/debug/crush", []string{"target/debug/crush"}, ""},
		{"/usr/local/bin/crush", []string{"-crush"}, ""},
		// Deliberate gap: a copy outside a cargo directory that is not a login shell still matches.
		{"/usr/local/bin/crush", []string{"crush"}, "crush"},
		{"/opt/rust/bin/crush", []string{"crush"}, "crush"},

		// Fresh editor: install script, Homebrew, cargo, distro package, npm launcher and its child.
		{"/home/me/.local/share/fresh-editor/fresh", []string{"fresh", "main.go"}, "fresh"},
		{"/opt/homebrew/Cellar/fresh-editor/0.5.13/bin/fresh", []string{"fresh"}, "fresh"},
		{"/home/me/.cargo/bin/fresh", []string{"fresh"}, "fresh"},
		{"/usr/bin/fresh", []string{"fresh"}, "fresh"},
		{`C:\Users\me\fresh.exe`, []string{"fresh"}, "fresh"},
		{node, []string{"node", "/usr/local/bin/fresh"}, "fresh"},
		{"/usr/lib/node_modules/@fresh-editor/fresh-editor/bin/fresh", []string{"/usr/lib/node_modules/@fresh-editor/fresh-editor/bin/fresh"}, "fresh"},
		{`C:\npm\node_modules\@fresh-editor\fresh-editor\bin\fresh.exe`, []string{`C:\npm\node_modules\@fresh-editor\fresh-editor\bin\fresh.exe`}, "fresh"},
		{"/usr/bin/fresh", []string{"fresh", "/home/me/go/src/app/main.go"}, "fresh"},
		// gravityblast/fresh, a Go live-reload runner: go install layouts and go run.
		{"/home/me/go/bin/fresh", []string{"fresh"}, ""},
		{`C:\Users\me\go\bin\fresh.exe`, []string{"fresh"}, ""},
		{"/go/bin/fresh", []string{"fresh", "-c", "runner.conf"}, ""}, // golang Docker image
		{"/home/me/.go/bin/fresh", []string{"fresh"}, ""},
		{"/home/me/gopath/bin/fresh", []string{"fresh"}, ""},
		{"/home/me/.asdf/installs/golang/1.24.0/packages/bin/fresh", []string{"fresh"}, ""},
		{"/home/me/.local/share/mise/installs/go/1.24.0/bin/fresh", []string{"fresh"}, ""},
		{"/tmp/go-build123/b001/exe/fresh", []string{"/tmp/go-build123/b001/exe/fresh"}, ""},
		{"/Users/me/Library/Caches/go-build/81/81b38e-d/fresh", []string{"/Users/me/Library/Caches/go-build/81/81b38e-d/fresh"}, ""},
		// Deliberate gap: a GOBIN with no Go directory in its path still matches.
		{"/home/me/bin/fresh", []string{"fresh"}, "fresh"},
		{"/home/me/.local/bin/fresh", []string{"fresh"}, "fresh"},

		// CLN's pi prints digits. Deliberate: a Pi prompt made only of digits is hidden with it.
		{"/opt/homebrew/Cellar/cln/1.3.7/bin/pi", []string{"pi", "100000000"}, ""},
		{"/usr/bin/pi", []string{"pi", "100000000"}, ""},
		{"/usr/local/bin/pi", []string{"pi", "fix 3 bugs"}, "pi"},
		{node, []string{"node", "/usr/local/bin/pi", "-p", "42"}, "pi"},
	} {
		tool, ok := reg.MatchProcess(ProcessInfo{
			Name:    normalizeName(tt.exe),
			Exe:     tt.exe,
			Argv0:   tt.argv[0],
			Argv:    tt.argv,
			Cmdline: strings.Join(tt.argv, " "),
		})
		if tool.ID != tt.want {
			t.Errorf("exe %q argv %q: got (%q, %v), want %q", tt.exe, tt.argv, tool.ID, ok, tt.want)
		}
	}
}

// TestEmbeddedCatalogHermesAgent covers #683. On Linux, Hermes Agent renames its
// process to "hermes", the name of two other programs, so name is given apart
// from exe. The Linux rows were captured from live processes.
func TestEmbeddedCatalogHermesAgent(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	const (
		storePy    = "/home/me/.hermes/tools/python-3.14.9+20261021-linux-arm64/bin/python3"
		macStorePy = "/Users/me/.hermes/tools/python-3.14.9+20261021-darwin-arm64/bin/python3"
		winStorePy = `C:\Users\me\AppData\Local\hermes\tools\python-3.14.9+20261021-windows-x64\python.exe`
		brew       = "/home/linuxbrew/.linuxbrew/Cellar/"
		macPy      = "/opt/homebrew/Cellar/python@3.14/3.14.7/Frameworks/Python.framework/Versions/3.14/Resources/Python.app/Contents/MacOS/Python"
		macBrew    = "/opt/homebrew/Cellar/hermes-agent/1.1.2/libexec/bin/hermes"
		clone      = "/home/me/src/hermes-agent/"
		bootstrap  = "import os, sys, runpy; import hermes_bootstrap"
	)
	for _, tt := range []struct {
		label, name, exe string
		argv             []string
		want             string
	}{
		{"install script, classic", "hermes", storePy + ".14", []string{storePy, "-I", "-c", bootstrap}, "hermes-agent"},
		{"install script, TUI parent", "hermes", storePy + ".14", []string{storePy, "-I", "-c", bootstrap, "--tui"}, "hermes-agent"},
		{"Homebrew, classic", "hermes", brew + "python@3.14/3.14.7/bin/python3.14", []string{brew + "hermes-agent/1.1.2/libexec/bin/python", brew + "hermes-agent/1.1.2/libexec/bin/hermes"}, "hermes-agent"},
		{"Homebrew, TUI parent", "hermes", brew + "python@3.14/3.14.7/bin/python3.14", []string{brew + "hermes-agent/1.1.2/libexec/bin/python", brew + "hermes-agent/1.1.2/libexec/bin/hermes", "--tui"}, "hermes-agent"},
		{"PyPI via uv", "hermes", "/usr/bin/python3.11", []string{"/home/me/.local/share/uv/tools/hermes-agent/bin/python", "/home/me/.local/bin/hermes"}, "hermes-agent"},
		// Not captured from Hermes Agent: macOS from stand-ins at the same paths, Windows from the installer source.
		{"macOS install script", "python3.14", macStorePy + ".14", []string{macStorePy, "-I", "-c", bootstrap}, "hermes-agent"},
		{"macOS Homebrew", "Python", macPy, []string{macPy, macBrew}, "hermes-agent"},
		{"Windows install script", "python.exe", winStorePy, []string{winStorePy, "-I", "-c", bootstrap}, "hermes-agent"},

		// The IBC relayer's guide installs it inside ~/.hermes.
		{"relayer, guide path", "hermes", "/home/me/.hermes/bin/hermes", []string{"/home/me/.hermes/bin/hermes", "start"}, ""},
		{"relayer, cargo", "hermes", "/home/me/.cargo/bin/hermes", []string{"hermes", "start"}, ""},
		{"JavaScript engine REPL", "hermes", "/home/me/build/bin/hermes", []string{"./bin/hermes"}, ""},
		{"unrelated inline Python", "python3", "/usr/bin/python3.14", []string{"python3", "-I", "-c", "print(1)"}, ""},
		// A clone's .venv is built from the store Python, which is then the resolved exe.
		{"clone, pytest", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "-m", "pytest", "tests"}, ""},
		{"clone, pytest script", "pytest", storePy + ".14", []string{clone + ".venv/bin/python", clone + ".venv/bin/pytest"}, ""},
		{"clone, test runner", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", clone + "scripts/run_tests_parallel.py", "tests"}, ""},
		{"clone, other Python", "python3.14", "/usr/bin/python3.14", []string{clone + "venv/bin/python", "-m", "pytest"}, ""},
		{"installed checkout, pytest", "python3.14", "/usr/bin/python3.14", []string{"/home/me/.hermes/hermes-agent/venv/bin/python", "-m", "pytest"}, ""},

		// #693: Python runs one store file for the install and for a clone's .venv, so only argv0 tells them apart.
		{"clone, attached pytest", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "-mpytest", "tests"}, ""},
		{"clone, unittest", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "-m", "unittest"}, ""},
		{"clone, aider module", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "-m", "aider"}, "aider"},
		{"clone, aider script", "aider", storePy + ".14", []string{clone + ".venv/bin/python", clone + ".venv/bin/aider"}, "aider"},
		{"clone, REPL", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python"}, ""},
		{"clone, inline code", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "-c", "print(1)"}, ""},
		{"clone, script", "python3.14", storePy + ".14", []string{clone + ".venv/bin/python", "script.py"}, ""},
		{"clone, activated REPL", "python3.14", storePy + ".14", []string{"python"}, ""},
		{"clone, activated aider", "python3.14", storePy + ".14", []string{"python", "-m", "aider"}, "aider"},
		{"clone, its own hermes", "hermes", storePy + ".14", []string{clone + ".venv/bin/python", clone + ".venv/bin/hermes"}, "hermes-agent"},
		// Upstream's activate script defines hermes as a function that runs ".venv/bin/python hermes" in the clone.
		{"clone, activate's hermes", "hermes", storePy + ".14", []string{".venv/bin/python", "hermes"}, "hermes-agent"},
		{"clone, activate's hermes with a .py flag", "hermes", storePy + ".14", []string{".venv/bin/python", "hermes", "--query=fix main.py"}, "hermes-agent"},
		{"clone, ./hermes", "hermes", storePy + ".14", []string{"python3", "./hermes"}, "hermes-agent"},
		{"clone, hermes module", "hermes", storePy + ".14", []string{".venv/bin/python", "-m", "hermes_cli.main"}, "hermes-agent"},
		{"renamed clone, its own hermes", "hermes", storePy + ".14", []string{"/home/me/src/hermes-fork/.venv/bin/python", ".venv/bin/hermes"}, "hermes-agent"},
		{"Windows clone, activate's hermes", "python.exe", winStorePy, []string{".venv/Scripts/python.exe", "hermes"}, "hermes-agent"},
		{"clone, relative REPL", "python3.14", storePy + ".14", []string{".venv/bin/python"}, ""},
		{"clone, script given hermes", "python3.14", storePy + ".14", []string{".venv/bin/python", "script.sh", "hermes"}, ""},
		{"clone, module that only starts with hermes", "python3.14", storePy + ".14", []string{".venv/bin/python", "-m", "hermes_tools"}, ""},
		{"other Python, script named hermes", "python3.14", "/usr/bin/python3.14", []string{"python3", "./hermes"}, ""},
		{"Windows clone, aider module", "python.exe", winStorePy, []string{`C:\src\hermes-agent\.venv\Scripts\python.exe`, "-m", "aider"}, "aider"},
		{"installed checkout, unittest", "python3.14", "/usr/bin/python3.14", []string{"/home/me/.hermes/hermes-agent/venv/bin/python", "-m", "unittest"}, ""},
		{"installed checkout, aider module", "python3.14", "/usr/bin/python3.14", []string{"/home/me/.hermes/hermes-agent/venv/bin/python", "-m", "aider"}, "aider"},
		{"installed checkout, script", "python3.14", "/usr/bin/python3.14", []string{"/home/me/.hermes/hermes-agent/venv/bin/python", "/home/me/my code/script.py"}, ""},

		// #693: a flag that ends in .py, or names a hidden tool, is not a script.
		{"Homebrew, --continue=app.py", "hermes", brew + "python@3.14/3.14.7/bin/python3.14", []string{brew + "hermes-agent/1.1.2/libexec/bin/python", brew + "hermes-agent/1.1.2/libexec/bin/hermes", "--continue=app.py"}, "hermes-agent"},
		{"macOS Homebrew, --query=fix main.py", "Python", macPy, []string{macPy, macBrew, "--query=fix main.py"}, "hermes-agent"},
		{"uv, -qfix main.py", "hermes", "/usr/bin/python3.11", []string{"/home/me/.local/share/uv/tools/hermes-agent/bin/python", "/home/me/.local/bin/hermes", "-qfix main.py"}, "hermes-agent"},
		{"uv, --query=fix tests/pytest", "hermes", "/usr/bin/python3.11", []string{"/home/me/.local/share/uv/tools/hermes-agent/bin/python", "/home/me/.local/bin/hermes", "--query=fix tests/pytest"}, "hermes-agent"},
		{"Homebrew, chat -q", "hermes", brew + "python@3.14/3.14.7/bin/python3.14", []string{brew + "hermes-agent/1.1.2/libexec/bin/python", brew + "hermes-agent/1.1.2/libexec/bin/hermes", "chat", "-q", "fix main.py"}, "hermes-agent"},

		// Deliberate misses: these paths do not name Hermes Agent, and "hermes" alone is not enough.
		{"custom HERMES_HOME", "hermes", "/opt/agent/tools/python-3.14.9+20261021-linux-arm64/bin/python3.14", []string{"/opt/agent/tools/python-3.14.9+20261021-linux-arm64/bin/python3", "-I", "-c", bootstrap}, ""},
		// Homebrew's Python replaces argv[0] with its own path, which drops the pipx or uv directory.
		{"macOS pipx, Homebrew Python", "Python", macPy, []string{macPy, "/Users/me/.local/bin/hermes"}, ""},
		{"pip install in a virtualenv", "hermes", "/usr/bin/python3.14", []string{"/home/me/venv/bin/python", "/home/me/venv/bin/hermes"}, ""},
		// Deliberate: the rule knows no Windows virtualenv layout, because none was captured.
		{"Windows uv", "python.exe", `C:\Python314\python.exe`, []string{`C:\Users\me\AppData\Roaming\uv\tools\hermes-agent\Scripts\python.exe`, `C:\Users\me\.local\bin\hermes.exe`}, ""},
		// Deliberate: a one-off command looks like a session while it runs.
		{"hermes update", "hermes", storePy + ".14", []string{storePy, "-I", "-c", bootstrap, "update"}, "hermes-agent"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			tool, ok := reg.MatchProcess(ProcessInfo{
				Name:    tt.name,
				Exe:     tt.exe,
				Argv0:   tt.argv[0],
				Argv:    tt.argv,
				Cmdline: strings.Join(tt.argv, " "),
			})
			if tool.ID != tt.want {
				t.Errorf("exe %q argv %q: got (%q, %v), want %q", tt.exe, tt.argv, tool.ID, ok, tt.want)
			}
		})
	}
}

func TestEmbeddedCatalogWindowsExactNameMatches(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
		id      string
	}{
		{
			name: "nvim exe",
			process: ProcessInfo{
				Name: "nvim.exe",
				Exe:  `C:\Program Files\Neovim\bin\nvim.exe`,
			},
			id: "nvim",
		},
		{
			name: "lazygit exe",
			process: ProcessInfo{
				Name: "lazygit.exe",
				Exe:  `C:\Users\me\scoop\apps\lazygit\current\lazygit.exe`,
			},
			id: "lazygit",
		},
		{
			name: "btop exe",
			process: ProcessInfo{
				Name: "btop.exe",
				Exe:  `C:\tools\btop\btop.exe`,
			},
			id: "btop",
		},
		{
			name: "tmux exe",
			process: ProcessInfo{
				Name: "tmux.exe",
				Exe:  `C:\msys64\usr\bin\tmux.exe`,
			},
			id: "tmux",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, ok := reg.MatchProcess(tt.process)
			if !ok {
				t.Fatalf("expected process to match %q", tt.id)
			}
			if tool.ID != tt.id {
				t.Fatalf("MatchProcess(%#v) ID = %q, want %q", tt.process, tool.ID, tt.id)
			}
		})
	}
}

func TestEmbeddedCatalogWindowsRegexMatches(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
		id      string
	}{
		{
			name: "codex exe",
			process: ProcessInfo{
				Name:    "codex.exe",
				Exe:     `C:\Users\me\AppData\Local\codex\codex.exe`,
				Cmdline: `C:\Users\me\AppData\Local\codex\codex.exe exec`,
			},
			id: "codex-cli",
		},
		{
			name: "claude exe",
			process: ProcessInfo{
				Name:    "claude.exe",
				Exe:     `C:\Users\me\AppData\Local\claude\claude.exe`,
				Cmdline: `C:\Users\me\AppData\Local\claude\claude.exe --dangerously-skip-permissions`,
			},
			id: "claude-code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, ok := reg.MatchProcess(tt.process)
			if !ok {
				t.Fatalf("expected process to match %q", tt.id)
			}
			if tool.ID != tt.id {
				t.Fatalf("MatchProcess(%#v) ID = %q, want %q", tt.process, tool.ID, tt.id)
			}
		})
	}
}

func TestEmbeddedCatalogWindowsDoesNotMatchPrefixExecutable(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	if tool, ok := reg.MatchProcess(ProcessInfo{
		Name: "notnvim.exe",
		Exe:  `C:\tools\notnvim.exe`,
	}); ok {
		t.Fatalf("MatchProcess(notnvim.exe) = %q, want no match", tool.ID)
	}
}

func TestRegistryWindowsRegexExcludeIgnoresIncidentalArgumentPath(t *testing.T) {
	reg, err := New(Tool{
		ID:          "windows-regex-tool",
		DisplayName: "Windows Regex Tool",
		Match:       MatchSpec{Regex: `(^|\s|/)tool(\.exe)?(\s|$)`},
		Exclude:     `(^|/)helpers/`,
		ImageKey:    "windows-regex-tool",
	})
	if err != nil {
		t.Fatal(err)
	}

	tool, ok := reg.MatchProcess(ProcessInfo{
		Name:    "tool.exe",
		Exe:     `C:\tools\tool.exe`,
		Cmdline: `C:\tools\tool.exe --config C:\Users\me\helpers\config.json`,
	})
	if !ok {
		t.Fatal("incidental Windows helper path suppressed a genuine tool process")
	}
	if tool.ID != "windows-regex-tool" {
		t.Fatalf("tool ID = %q, want windows-regex-tool", tool.ID)
	}
}

func TestEmbeddedCatalogDoesNotMatchShellInterpreterProcesses(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
	}{
		{
			name: "bash launches codex",
			process: ProcessInfo{
				Name:    "bash.exe",
				Exe:     `C:\Program Files\Git\usr\bin\bash.exe`,
				Cmdline: `bash -c "codex exec --ask-for-approval never"`,
			},
		},
		{
			name: "powershell references codex",
			process: ProcessInfo{
				Name:    "powershell.exe",
				Exe:     `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
				Cmdline: `powershell -NoProfile -Command "Get-Process -Name codex"`,
			},
		},
		{
			name: "cmd launches claude",
			process: ProcessInfo{
				Name:    "cmd.exe",
				Exe:     `C:\Windows\System32\cmd.exe`,
				Cmdline: `cmd.exe /C claude --print`,
			},
		},
		{
			name: "sh launches gemini",
			process: ProcessInfo{
				Name:    "sh",
				Exe:     "/bin/sh",
				Cmdline: `sh -lc "gemini --model gemini-pro"`,
			},
		},
		{
			name: "zsh launches aider",
			process: ProcessInfo{
				Name:    "zsh",
				Exe:     "/bin/zsh",
				Cmdline: `zsh -lc "aider --model sonnet"`,
			},
		},
		{
			name: "pwsh launches ranger",
			process: ProcessInfo{
				Name:    "pwsh",
				Exe:     "/usr/local/bin/pwsh",
				Cmdline: `pwsh -NoProfile -Command "ranger"`,
			},
		},
		{
			name: "uppercase bash launches codex",
			process: ProcessInfo{
				Name:    "BASH.EXE",
				Exe:     `C:\Program Files\Git\usr\bin\bash.exe`,
				Cmdline: `BASH.EXE -c "codex exec"`,
			},
		},
		{
			name: "mixed case powershell references codex",
			process: ProcessInfo{
				Name:    "PowerShell.exe",
				Exe:     `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
				Cmdline: `PowerShell.exe -Command "Get-Command codex"`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tool, ok := reg.MatchProcess(tt.process); ok {
				t.Fatalf("MatchProcess(%#v) = %q, want no match", tt.process, tool.ID)
			}
		})
	}
}

func TestEmbeddedCatalogWrapperMatches(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
		id      string
	}{
		{
			name: "claude npm node wrapper",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/local/bin/node",
				Cmdline: "node /usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js",
			},
			id: "claude-code",
		},
		{
			name: "claude published bin target",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/local/bin/node",
				Cmdline: "node /usr/local/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe",
			},
			id: "claude-code",
		},
		{
			name: "gemini npm node wrapper",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/opt/homebrew/bin/node",
				Cmdline: "node /opt/homebrew/bin/gemini --model gemini-pro",
			},
			id: "gemini-cli",
		},
		{
			name: "gemini package path",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/bin/node",
				Cmdline: "node /usr/local/lib/node_modules/@google/gemini-cli/dist/index.js",
			},
			id: "gemini-cli",
		},
		{
			name: "codex npm node wrapper",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/opt/homebrew/bin/node",
				Cmdline: "node /opt/homebrew/bin/codex exec",
			},
			id: "codex-cli",
		},
		{
			name: "codex package path",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/bin/node",
				Cmdline: "node /usr/local/lib/node_modules/@openai/codex/bin/codex.js",
			},
			id: "codex-cli",
		},
		{
			name: "codex package path with spaces",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/bin/node",
				Cmdline: `node "/opt/CLI Tools/node_modules/@openai/codex/bin/codex.js"`,
			},
			id: "codex-cli",
		},
		{
			name: "codex structured argv",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/bin/node",
				Cmdline: "node /opt/CLI Tools/node_modules/@openai/codex/bin/codex.js",
				Argv0:   "node",
				Argv:    []string{"node", "/opt/CLI Tools/node_modules/@openai/codex/bin/codex.js"},
			},
			id: "codex-cli",
		},
		{
			name: "aider python module",
			process: ProcessInfo{
				Name:    "python3",
				Exe:     "/usr/bin/python3",
				Cmdline: "python3 -m aider --model sonnet",
			},
			id: "aider",
		},
		{
			name: "aider versioned python module",
			process: ProcessInfo{
				Name:    "python3.12",
				Exe:     "/usr/bin/python3.12",
				Cmdline: "python3.12 -m aider --model sonnet",
			},
			id: "aider",
		},
		{
			name: "ranger python script",
			process: ProcessInfo{
				Name:    "python",
				Exe:     "/usr/bin/python",
				Cmdline: "python /usr/local/bin/ranger",
			},
			id: "ranger",
		},
		{
			name: "glances python script",
			process: ProcessInfo{
				Name:    "python3",
				Exe:     "/usr/bin/python3",
				Cmdline: "python3 /usr/local/bin/glances",
			},
			id: "glances",
		},
		{
			name: "glances versioned python script",
			process: ProcessInfo{
				Name:    "python3.13",
				Exe:     "/usr/bin/python3.13",
				Cmdline: "python3.13 /usr/local/bin/glances",
			},
			id: "glances",
		},
		{
			name: "gtop node script",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/local/bin/node",
				Cmdline: "node /usr/local/bin/gtop",
			},
			id: "gtop",
		},
		{
			name: "bpytop python script",
			process: ProcessInfo{
				Name:    "python3",
				Exe:     "/usr/bin/python3",
				Cmdline: "python3 /usr/local/bin/bpytop",
			},
			id: "bpytop",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, ok := reg.MatchProcess(tt.process)
			if !ok {
				t.Fatalf("expected process to match %q", tt.id)
			}
			if tool.ID != tt.id {
				t.Fatalf("MatchProcess(%#v) ID = %q, want %q", tt.process, tool.ID, tt.id)
			}
		})
	}
}

func TestEmbeddedCatalogShellExclusionKeepsRealToolsAndInterpreters(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		process ProcessInfo
		id      string
	}{
		{
			name: "real codex exe",
			process: ProcessInfo{
				Name:    "codex.exe",
				Exe:     `C:\Users\me\AppData\Local\codex\codex.exe`,
				Cmdline: `C:\Users\me\AppData\Local\codex\codex.exe exec`,
			},
			id: "codex-cli",
		},
		{
			name: "node codex package cli",
			process: ProcessInfo{
				Name:    "node",
				Exe:     "/usr/local/bin/node",
				Cmdline: "node /usr/local/lib/node_modules/@openai/codex/cli.js exec",
			},
			id: "codex-cli",
		},
		{
			name: "nvim exe",
			process: ProcessInfo{
				Name: "nvim.exe",
				Exe:  `C:\Program Files\Neovim\bin\nvim.exe`,
			},
			id: "nvim",
		},
		{
			name: "tig exe",
			process: ProcessInfo{
				Name: "tig.exe",
				Exe:  `C:\msys64\usr\bin\tig.exe`,
			},
			id: "tig",
		},
		{
			name: "tmux",
			process: ProcessInfo{
				Name: "tmux",
				Exe:  "/usr/bin/tmux",
			},
			id: "tmux",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, ok := reg.MatchProcess(tt.process)
			if !ok {
				t.Fatalf("expected process to match %q", tt.id)
			}
			if tool.ID != tt.id {
				t.Fatalf("MatchProcess(%#v) ID = %q, want %q", tt.process, tool.ID, tt.id)
			}
		})
	}
}

func TestEmbeddedCatalogDoesNotMatchUbiquitousProcesses(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"bash", "zsh", "fish", "sh", "dash",
		"ssh", "sshd", "node", "python", "python3", "ruby", "perl",
		"git", "code", "vi", "view", "less", "cat", "man", "top",
		"go", "cc", "ld",
	} {
		t.Run(name, func(t *testing.T) {
			if tool, ok := reg.Match(name); ok {
				t.Fatalf("Match(%q) = %q, want no match", name, tool.ID)
			}

			tool, ok := reg.MatchProcess(ProcessInfo{
				Name:    name,
				Exe:     "/usr/bin/" + name,
				Cmdline: name + " --version",
			})
			if ok {
				t.Fatalf("MatchProcess(%q) = %q, want no match", name, tool.ID)
			}
		})
	}
}

func TestEmbeddedCatalogWrapperRegexesDoNotMatchGenericInterpreters(t *testing.T) {
	reg, err := New()
	if err != nil {
		t.Fatal(err)
	}

	tests := []ProcessInfo{
		{
			Name:    "node",
			Exe:     "/usr/local/bin/node",
			Cmdline: "node /srv/app/server.js",
		},
		{
			Name:    "node",
			Exe:     "/usr/local/bin/node",
			Cmdline: "node /srv/app/my-codex-helper.js",
		},
		{
			Name:    "python3",
			Exe:     "/usr/bin/python3",
			Cmdline: "python3 /srv/app/manage.py",
		},
		{
			Name:    "python",
			Exe:     "/usr/bin/python",
			Cmdline: "python /srv/app/ranger_plugin.py",
		},
		{
			Name:    "pythonish-tool",
			Exe:     "/usr/local/bin/pythonish-tool",
			Cmdline: "pythonish-tool -m aider",
		},
	}

	for _, process := range tests {
		if tool, ok := reg.MatchProcess(process); ok {
			t.Fatalf("MatchProcess(%#v) = %q, want no match", process, tool.ID)
		}
	}
}
