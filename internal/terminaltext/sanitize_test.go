package terminaltext

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain text", input: "Neovim 日本語", want: "Neovim 日本語"},
		{name: "OSC title", input: "safe\x1b]0;title\x07 text", want: "safe text"},
		{name: "CSI color", input: "\x1b[31mred\x1b[0m", want: "red"},
		{name: "bare control", input: "bad\x03value", want: "badvalue"},
		{
			name:  "bidi formatting controls",
			input: "safe\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069text",
			want:  "safetext",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sanitize(tt.input); got != tt.want {
				t.Fatalf("Sanitize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSanitizeEscapeSequenceBounds(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		// A conservative filter may remove a complete sequence or the
		// introducer of an incomplete one. It must not discard payload merely
		// because the sequence reached end-of-input without a terminator.
		{name: "plain text is unchanged", input: "alpha 日本語 omega", want: "alpha 日本語 omega"},
		{name: "lone ESC is removed", input: "a\x1b", want: "a"},
		{name: "complete ESC letter sequence is removed", input: "a\x1bZb", want: "ab"},
		{name: "screen ESC k remains conservatively bounded", input: "large\x1bkeyimg", want: "largeeyimg"},
		{name: "unterminated CSI loses its introducer but preserves parameters", input: "a\x1b[31", want: "a31"},
		{name: "unterminated OSC preserves payload", input: "a\x1b]title", want: "atitle"},
		{name: "unterminated OSC preserves UTF-8 containing an ST continuation byte", input: "a\x1b]\u00dc", want: "a\u00dc"},
		{name: "BEL terminated OSC is removed whole", input: "a\x1b]0;title\x07b", want: "ab"},
		{name: "ST terminated OSC is removed whole", input: "a\x1b]0;title\x1b\\b", want: "ab"},
		{name: "unterminated DCS preserves payload", input: "a\x1bPqdata", want: "aqdata"},
		{name: "unterminated APC preserves payload", input: "a\x1b_payload", want: "apayload"},
		{name: "unterminated PM preserves payload", input: "a\x1b^payload", want: "apayload"},
		{name: "unterminated SOS preserves payload", input: "a\x1bXpayload", want: "apayload"},
		{name: "complete CSI is removed whole", input: "a\x1b[31mred", want: "ared"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sanitize(tt.input); got != tt.want {
				t.Fatalf("Sanitize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSanitizeStringSequenceTermination(t *testing.T) {
	const name = "important-folder-name"

	tests := []struct {
		name       string
		introducer string
	}{
		{name: "OSC", introducer: "\x1b]"},
		{name: "DCS", introducer: "\x1bP"},
		{name: "APC", introducer: "\x1b_"},
		{name: "PM", introducer: "\x1b^"},
		{name: "SOS", introducer: "\x1bX"},
		{name: "8-bit OSC", introducer: "\x9d"},
		{name: "8-bit DCS", introducer: "\x90"},
		{name: "8-bit APC", introducer: "\x9f"},
		{name: "8-bit PM", introducer: "\x9e"},
		{name: "8-bit SOS", introducer: "\x98"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("ESC abort preserves payload", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x1b]x"
				if got := Sanitize(input); got != "start"+name+"x" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "start"+name+"x")
				}
			})
			t.Run("CAN abort preserves payload", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x18after"
				if got := Sanitize(input); got != "start"+name+"after" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "start"+name+"after")
				}
			})
			t.Run("SUB abort preserves payload", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x1aafter"
				if got := Sanitize(input); got != "start"+name+"after" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "start"+name+"after")
				}
			})
			t.Run("end-of-input preserves payload", func(t *testing.T) {
				input := "start" + tt.introducer + name
				if got := Sanitize(input); got != "start"+name {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "start"+name)
				}
			})
			t.Run("BEL terminator removes whole sequence", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x07after"
				if got := Sanitize(input); got != "startafter" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "startafter")
				}
			})
			t.Run("ST terminator removes whole sequence", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x1b\\after"
				if got := Sanitize(input); got != "startafter" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "startafter")
				}
			})
			t.Run("8-bit ST terminator removes whole sequence", func(t *testing.T) {
				input := "start" + tt.introducer + name + "\x9cafter"
				if got := Sanitize(input); got != "startafter" {
					t.Fatalf("Sanitize(%q) = %q, want %q", input, got, "startafter")
				}
			})
		})
	}
}

func TestSanitizeUnterminatedSequenceDoesNotPreserveControls(t *testing.T) {
	var payload strings.Builder
	payload.WriteString("visible")
	for r := rune(0); r <= utf8.MaxRune; r++ {
		// These bytes alter the outer OSC's syntax, so they are not payload
		// in an OSC that remains unterminated through end-of-input.
		if r == '\x07' || r == '\x18' || r == '\x1a' || r == '\x1b' {
			continue
		}
		if IsControlOrBidi(r) {
			payload.WriteRune(r)
		}
	}

	got := Sanitize("\x1b]" + payload.String())
	if got != "visible" {
		t.Fatalf("Sanitize(unterminated OSC with every non-syntax control/bidi rune) = %q, want %q", got, "visible")
	}
	for _, r := range got {
		if IsControlOrBidi(r) {
			t.Fatalf("Sanitize output %q retained control/bidi rune %U", got, r)
		}
	}
}

func FuzzSanitizeUnterminatedSequencePreservesPayload(f *testing.F) {
	f.Add("ordinary payload")
	f.Add("controls\x00\x03\x1f\u0085remain filtered")
	f.Add("bidi\u061c\u202e\u2069remain filtered")
	f.Add("unicode 日本語 🦊")

	f.Fuzz(func(t *testing.T, payload string) {
		// Keep the generated OSC unterminated. Valid UTF-8 makes "character"
		// precise; ESC, BEL, CAN, and SUB are excluded because they can
		// terminate or cancel the outer OSC rather than belong to its payload.
		payload = strings.ToValidUTF8(payload, "\ufffd")
		payload = strings.NewReplacer("\x1b", "", "\x07", "", "\x18", "", "\x1a", "").Replace(payload)

		var want strings.Builder
		for _, r := range payload {
			if !IsControlOrBidi(r) {
				want.WriteRune(r)
			}
		}

		if got := Sanitize("\x1b]" + payload); got != want.String() {
			t.Fatalf("Sanitize(unterminated OSC + %q) = %q, want payload filtered to %q", payload, got, want.String())
		}
	})
}

// TestSanitizeKeepsTextAfterUntrustedPart pins #908: whatever a quoted value holds, the
// words termp wrote after it survive.
func TestSanitizeKeepsTextAfterUntrustedPart(t *testing.T) {
	const reason = ": buttons[0].label must not be empty"
	for _, tt := range []struct{ name, key, want string }{
		{"the key from the issue", "\x1b\x1b\x07P", "tools." + reason},
		{"DCS", "\x1b\x07Pq", "tools.q" + reason},
		{"OSC", "\x1b\x07]0;x", "tools.0;x" + reason},
		{"SOS", "\x1b\x07Xq", "tools.q" + reason},
		{"PM", "\x1b\x07^q", "tools.q" + reason},
		{"APC", "\x1b\x07_q", "tools.q" + reason},
		{"DEL inside the introducer", "\x1b\x7f]q", "tools.q" + reason},
		{"introducer joined by a removed sequence", "\x1b\x1b]x\x07]q", "tools.q" + reason},
		{"C1 byte exposed by a truncated rune", "\xc3\u2764q", "tools.\ufffd\ufffdq" + reason},
		{"empty DCS with its terminator", "\x1b\x07P\x1b\\", "tools." + reason},
		{"DCS with BEL, which does not end it", "\x1b\x07Pq\x07r", "tools.qr" + reason},
		// Terminated sequences: the same before and after #908.
		{"OSC terminated by BEL", "\x1b\x07]0;x\x07", "tools." + reason},
		{"DCS terminated by ST, with BEL in it", "\x1b\x7fPq\x07r\x9c", "tools." + reason},
		{"APC terminated by ESC backslash", "\x1b\x07_q\x1b\\", "tools." + reason},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := "tools." + tt.key + reason
			if got := Sanitize(input); got != tt.want {
				t.Errorf("Sanitize(%q) = %q, want %q", input, got, tt.want)
			}
			if got := SanitizeSingleLine(input); got != tt.want {
				t.Errorf("SanitizeSingleLine(%q) = %q, want %q", input, got, tt.want)
			}
		})
	}
}

// TestSanitizeHostileInput checks both promises on generated input: nothing a terminal
// acts on is left, and only a non-string sequence's few bytes (at most ": b" here) can be
// lost from the text after the untrusted part.
func TestSanitizeHostileInput(t *testing.T) {
	atoms := []string{
		"\x1b", "\x1b", "\x1b[", "\x1b]", "\x1bP", "\x1bX", "\x1b^", "\x1b_", "\x1b\\", "\x1bc",
		"\x90", "\x98", "\x9b", "\x9c", "\x9d", "\x9e", "\x9f", "\u0090", "\u009b", "\u009c", "\u009d",
		"P", "]", "X", "^", "_", "[", "\\", "31m", "0;t", " ", "a",
		"\x00", "\x07", "\x18", "\x1a", "\x7f", "\r", "\n", "\x1e",
		"\xc3", "\xe2", "\xf0", "\xff", "\u202e", "\u200b", "\U000e0041", "\u00e9", "\u2764", "\U0001f680",
	}
	random := rand.New(rand.NewSource(908))
	for range 300_000 {
		var untrusted strings.Builder
		for range 1 + random.Intn(10) {
			if random.Intn(8) == 0 {
				untrusted.WriteByte(byte(random.Intn(256)))
			} else {
				untrusted.WriteString(atoms[random.Intn(len(atoms))])
			}
		}
		input := "tools." + untrusted.String() + ": buttons[0].label must not be empty"
		for _, got := range []string{Sanitize(input), SanitizeSingleLine(input)} {
			if !utf8.ValidString(got) || strings.ContainsFunc(got, IsControlOrBidi) {
				t.Fatalf("sanitized %q = %q, which is not plain text", input, got)
			}
			if !strings.HasPrefix(got, "tools.") || !strings.HasSuffix(got, "uttons[0].label must not be empty") {
				t.Fatalf("sanitized %q = %q, which lost the text around the untrusted part", input, got)
			}
		}
	}
}

func TestSanitizeSingleLine(t *testing.T) {
	nel := "\u0085"
	ls := "\u2028"
	ps := "\u2029"
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "CRLF, LF, and CR all separate",
			input: "first\x1b[31m\r\nsecond\nthird\rfourth",
			want:  "first ; second ; third ; fourth",
		},
		{
			name:  "trailing newline leaves no dangling separator",
			input: "some error\n",
			want:  "some error",
		},
		{
			name:  "leading newline leaves no dangling separator",
			input: "\nsome error",
			want:  "some error",
		},
		{
			name:  "blank line does not double the separator",
			input: "Debian/Ubuntu: foo\n\nRPM-based Linux: bar",
			want:  "Debian/Ubuntu: foo ; RPM-based Linux: bar",
		},
		{
			name:  "n/a with trailing newline collapses to bare n/a",
			input: "n/a\n",
			want:  "n/a",
		},
		{
			name:  "vertical tab separates tokens instead of gluing them",
			input: "a\x0bb",
			want:  "a ; b",
		},
		{
			name:  "form feed separates tokens instead of gluing them",
			input: "a\x0cb",
			want:  "a ; b",
		},
		{
			name:  "NUL separates tokens instead of gluing them",
			input: "a\x00b",
			want:  "a ; b",
		},
		{
			name:  "NEL separates tokens instead of gluing them",
			input: "a" + nel + "b",
			want:  "a ; b",
		},
		{
			// RS (0x1E) is also the internal sentinel byte. It is folded
			// deliberately (not by accident of the sentinel mechanism): see
			// lineBreakReplacer and docs/context/terminaltext.md.
			name:  "RS (record separator) separates tokens instead of gluing them",
			input: "a\x1eb",
			want:  "a ; b",
		},
		{
			// US (0x1F), RS's sibling separator code, is deliberately NOT
			// folded into a visible separator -- it is just stripped like any
			// other control character by the trailing Sanitize call. This
			// asymmetry with RS is intentional and documented.
			name:  "US (unit separator) is stripped, not folded, unlike RS",
			input: "a\x1fb",
			want:  "ab",
		},
		{
			name:  "line separator U+2028 is folded into the separator",
			input: "a" + ls + "b",
			want:  "a ; b",
		},
		{
			name:  "paragraph separator U+2029 is folded into the separator",
			input: "a" + ps + "b",
			want:  "a ; b",
		},
		{
			// A lone ESC immediately followed by our " ; " separator forms a
			// valid (if obscure) ECMA-48 escape sequence (ESC, intermediate
			// SP, final ";"), which ansi.Strip removes as a unit inside the
			// final Sanitize call. Because Sanitize runs last, the leftover
			// "[31m" is just inert literal text with no ESC byte in front of
			// it -- it can never execute as a color code. This matches the
			// pre-existing behavior of the shipped (#387) implementation
			// against the same input; substitution only ever breaks escape
			// sequences apart, it never assembles or preserves one.
			name:  "escape sequence split across a separator never reassembles",
			input: "safe\x1b\n[31mtext",
			want:  "safe [31mtext",
		},
		{
			// An OSC sequence that spans what were two lines has its
			// payload -- including our substituted separator -- swallowed
			// and removed by ansi.Strip up to the BEL terminator, identical
			// to how a same-line OSC title is already fully dropped (see
			// TestSanitize's "OSC title" case). No escape byte survives.
			// This is also unchanged from the pre-existing (#387)
			// implementation for the same input.
			name:  "OSC sequence split across a separator never reassembles",
			input: "safe\x1b]0;\nhijack\x07text",
			want:  "safetext",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeSingleLine(tt.input)
			if got != tt.want {
				t.Fatalf("SanitizeSingleLine(%q) = %q, want %q", tt.input, got, tt.want)
			}
			if strings.ContainsAny(got, "\r\n\v\f\x00") ||
				strings.Contains(got, nel) ||
				strings.Contains(got, ls) ||
				strings.Contains(got, ps) {
				t.Fatalf("SanitizeSingleLine(%q) = %q still contains a raw line-break rune", tt.input, got)
			}
			if strings.Contains(got, "\x1b") {
				t.Fatalf("SanitizeSingleLine(%q) = %q still contains an ESC byte", tt.input, got)
			}
		})
	}
}
