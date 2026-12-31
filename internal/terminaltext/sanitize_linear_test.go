package terminaltext

import (
	"strings"
	"testing"
	"time"
)

// TestSanitizeCostIsLinear pins #989: 16 times the input costs about 16 times the time, not
// the 256 times it costs when every introducer rescans the tail. The limit of 80 leaves a
// factor of 5 for a loaded machine, and no time is compared with the clock.
func TestSanitizeCostIsLinear(t *testing.T) {
	const pieces = 16
	perCall := func(sanitize func(string) string, value string) time.Duration {
		calls, start := 0, time.Now()
		for time.Since(start) < 20*time.Millisecond { // longer than a coarse clock's tick
			sanitize(value)
			calls++
		}
		return time.Since(start) / time.Duration(calls)
	}

	for _, unit := range []string{
		// The first pass sees these introducers.
		"\x9d", "\x90", "\x9f", "\x9e", "\x98", "\x9d\x90", "\x9dordinary text",
		// The second pass sees the C1 byte that the truncated rune exposes.
		"\xc3\u2764", "\xc3\u2424", "\xc3\u27e4", "\xc3\u27a4", "\xc3\u2624", "\xc3\u2764\xc3\u2424",
	} {
		for name, sanitize := range map[string]func(string) string{"Sanitize": Sanitize, "SanitizeSingleLine": SanitizeSingleLine} {
			piece := strings.Repeat(unit, 2048/len(unit))
			var short, long time.Duration
			for range 3 { // one quiet attempt is enough
				short, long = perCall(sanitize, piece), perCall(sanitize, strings.Repeat(piece, pieces))
				if long < 5*pieces*short {
					break
				}
			}
			t.Logf("%s(%q...): %d bytes %v, %d times that %v", name, unit, len(piece), short, pieces, long)
			if long >= 5*pieces*short {
				t.Errorf("%s(%q...): 16 times the input costs %d times the time", name, unit, long/short)
			}
		}
	}
}

// TestSanitizeRemembersOnlyWhatAnAbortProves holds inputs where a string sequence is
// terminated although an earlier one, open over the same bytes, was not.
func TestSanitizeRemembersOnlyWhatAnAbortProves(t *testing.T) {
	for _, tt := range []struct{ name, input, want string }{
		{"BEL does not end the DCS but ends the OSC after it", "\xc3\u2424a\xc3\u2764b\x07c", "\ufffd\ufffda\ufffd\ufffdc"},
		{"the ST byte is inside a rune for the first OSC only", "\xc3\u2764a\xc3\u275cb", "\ufffd\ufffda\ufffd\ufffdb"},
		{"0x9c inside the rune after the exposed introducer is not ST", "\xc3\u2764a\xc3\u2764\u2713b", "\ufffd\ufffda\ufffd\ufffd\u2713b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sanitize(tt.input); got != tt.want {
				t.Errorf("Sanitize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}
