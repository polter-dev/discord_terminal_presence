// Package terminaltext sanitizes externally derived text before terminal output.
package terminaltext

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

// IsControlOrBidi reports whether r is a C0/C1 control character, DEL, a
// Unicode bidirectional formatting control, or an invisible formatting
// codepoint (see isInvisibleFormatting). This is the exact rune class
// Sanitize strips; it is exported so other packages (e.g. registry, which
// rejects these at config load rather than silently stripping them) can
// classify a rune the same way without duplicating or drifting from this
// definition.
func IsControlOrBidi(r rune) bool {
	return r <= 0x1f || r == 0x7f || r >= 0x80 && r <= 0x9f ||
		r == 0x061c || r == 0x200e || r == 0x200f ||
		r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
		isInvisibleFormatting(r)
}

// isInvisibleFormatting reports whether r is a codepoint that renders as
// nothing, or as an innocuous-looking separator, while still being present
// in the string (#571). The boundary this draws is invisible-with-no-
// rendering-role versus invisible-but-orthographically-meaningful: the
// former is rejected, the latter is not, even though both are invisible.
//
// The core of the rejected class is Unicode's own Cf (Format) general
// category: zero-width space (U+200B), the word joiner and invisible math
// operators (U+2060-U+2064), the byte-order mark reused as ZWNBSP (U+FEFF),
// soft hyphen (U+00AD), the Mongolian vowel separator (U+180E), the
// interlinear annotation controls (U+FFF9-U+FFFB), and the entire Unicode
// Tags block (U+E0000-U+E007F). The Tags block is the actual point of
// #571: it is a known text-smuggling channel, since an entire ASCII string
// can be encoded in Tags codepoints that render as nothing. None of these
// have any orthographic role; they exist purely as formatting/control
// signals, so rejecting them costs nothing real.
//
// Two categories are added deliberately rather than folded into "format":
// LINE SEPARATOR and PARAGRAPH SEPARATOR (U+2028, U+2029) are general
// category Zl/Zp, not Cf, but are exactly as invisible in practice and were
// confirmed to reach a Discord-facing URL unrejected. And three characters
// are listed by codepoint because their general category is neither Cf nor
// Zl/Zp yet they exist specifically to be invisible: U+034F COMBINING
// GRAPHEME JOINER (category Mn, a combining mark by classification but with
// no visible glyph of its own), and the Hangul filler characters U+115F
// HANGUL CHOSEONG FILLER and U+3164 HANGUL FILLER (category Lo), both
// designed to occupy a Hangul syllable position while displaying nothing.
//
// ZERO WIDTH NON-JOINER (U+200C) and ZERO WIDTH JOINER (U+200D) are
// deliberately excluded even though they are Cf and would otherwise match.
// Unlike everything above, they do real rendering work: ZWJ joins
// components into a single multi-codepoint emoji (family, pride flag, and
// other ZWJ sequences), and ZWNJ is used in Persian and other Arabic-script
// orthographies to keep two letters from visually joining. #422 already
// weighed this tradeoff for the bidi set and chose to keep them; #571
// extends that same decision to this invisible-formatting set rather than
// re-litigating it. Neither can encode arbitrary ASCII the way the Tags
// block can, so excluding them costs effectively nothing on the security
// side. Do not re-add U+200C/U+200D here without a product decision, not
// just a bug-fix PR.
//
// This is a narrow, deliberate boundary, not "reject anything unusual":
// ordinary combining marks (accents, diacritics), astral-plane emoji
// (including ZWJ sequences), and normal multibyte text (including Persian
// ZWNJ) are all unaffected.
func isInvisibleFormatting(r rune) bool {
	switch r {
	case 0x200c, 0x200d:
		return false
	case 0x034f, 0x115f, 0x3164:
		return true
	}
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// Sanitize removes terminal escape sequences, control characters, and Unicode
// bidirectional formatting controls from value. Complete escape sequences are
// removed conservatively. If a string sequence is aborted by ESC, CAN, SUB, or
// end-of-input, only its introducer is removed; its payload is sanitized as
// ordinary text.
func Sanitize(value string) string {
	value = stripANSIWithBoundedSequences(value)
	var cleaned strings.Builder
	cleaned.Grow(len(value))
	for _, r := range value {
		if IsControlOrBidi(r) {
			continue
		}
		cleaned.WriteRune(r)
	}
	return cleaned.String()
}

// stripANSIWithBoundedSequences removes properly terminated string sequences
// whole. An ESC, CAN, SUB, or end-of-input aborts one instead: only the
// introducer is removed, then its payload is processed again as ordinary
// input. Other terminal sequences are left to stripANSI, except that an
// incomplete sequence is bounded in the same way at end-of-input.
func stripANSIWithBoundedSequences(value string) string {
	var bounded strings.Builder
	bounded.Grow(len(value))
	aborted := len(value) + 1 // no scan aborted yet

	for len(value) > 0 {
		if introducerLen := stringSequenceIntroducerLen(value); introducerLen > 0 {
			payload := value[introducerLen:]
			terminator, terminated := stringSequenceTerminator(payload, true, &aborted)
			if terminated {
				value = payload[terminator:]
			} else {
				value = payload
			}
			continue
		}

		sequence, _, n, state := ansi.DecodeSequence(value, ansi.NormalState, nil)
		if n == 0 {
			// DecodeSequence can make no progress on an invalid UTF-8 byte.
			// Retain it here for stripANSI to handle.
			bounded.WriteByte(value[0])
			value = value[1:]
			continue
		}

		if state != ansi.NormalState {
			introducerLen := 1
			if sequence[0] == ansi.ESC && len(sequence) > 1 {
				// The introducer is ESC plus the following introducer byte.
				introducerLen = 2
			}
			value = value[introducerLen:]
			continue
		}

		bounded.WriteString(sequence)
		value = value[n:]
	}

	return stripANSI(bounded.String())
}

// stripANSI is ansi.Strip, except that an unterminated string sequence loses
// only its introducer. The loop above cannot find them all: an introducer may
// have controls inside it (ESC BEL P), and removing a sequence can join the
// two halves of one (#908).
func stripANSI(value string) string {
	var stripped strings.Builder
	stripped.Grow(len(value))

	// A BEL ends only an OSC, so an abort of another string says nothing about the next OSC.
	aborted := len(value) + 1 // no scan aborted yet
	oscAborted := aborted
	state := parser.GroundState
	for len(value) > 0 {
		next, action := parser.Table.Transition(state, value[0])
		size := 1
		switch next {
		case parser.DcsEntryState, parser.OscStringState, parser.SosStringState, parser.PmStringState, parser.ApcStringState:
			// Without a terminator only the introducer goes; the payload is read as text.
			bel, abort := false, &aborted
			if next == parser.OscStringState {
				bel, abort = true, &oscAborted
			}
			if n, terminated := stringSequenceTerminator(value[1:], bel, abort); terminated {
				size += n
				stripped.WriteString(ansi.Strip("\x1b" + value[:size]))
			}
			next = parser.GroundState
		case parser.Utf8State:
			// Like ansi.Strip, trust the lead byte for the length of the rune.
			size = 2
			if value[0] >= 0xe0 {
				size++
			}
			if value[0] >= 0xf0 {
				size++
			}
			size = min(size, len(value))
			stripped.WriteString(value[:size])
			next = parser.GroundState
		default:
			if action == parser.PrintAction || action == parser.ExecuteAction {
				stripped.WriteByte(value[0])
			}
		}
		state = next
		value = value[size:]
	}

	return stripped.String()
}

func stringSequenceIntroducerLen(value string) int {
	if len(value) >= 2 && value[0] == ansi.ESC {
		switch value[1] {
		case ']', 'P', '_', '^', 'X':
			return 2
		}
	}

	if len(value) > 0 {
		switch value[0] {
		case 0x9d, 0x90, 0x9f, 0x9e, 0x98:
			return 1
		}
	}

	return 0
}

// stringSequenceTerminator returns the number of payload bytes through a
// legitimate ST terminator, or BEL if bel is set. ESC not followed by '\', CAN,
// SUB, and end-of-input abort the sequence.
//
// aborted carries the last abort between calls on successive suffixes of one text with
// the same bel, as the number of bytes left there. Text before it is not scanned again,
// which keeps the total cost linear (#989).
func stringSequenceTerminator(payload string, bel bool, aborted *int) (n int, terminated bool) {
	if len(payload) >= *aborted {
		// The payload can start inside a rune the earlier scan stepped over. Only the rest
		// of that rune, at most three continuation bytes, reads differently now.
		for i := 0; i < min(len(payload), utf8.UTFMax-1) && !utf8.RuneStart(payload[i]); i++ {
			if payload[i] == ansi.ST {
				return i + 1, true
			}
		}
		return 0, false
	}

	// Advancing by utf8.DecodeRuneInString's size keeps the ansi.ST byte
	// comparison safe from UTF-8 continuation bytes that equal 0x9C.
	for offset := 0; offset < len(payload); {
		switch payload[offset] {
		case ansi.BEL:
			if bel {
				return offset + 1, true
			}
		case ansi.ST:
			return offset + 1, true
		case ansi.ESC:
			if offset+1 < len(payload) && payload[offset+1] == '\\' {
				return offset + 2, true
			}
			*aborted = len(payload) - offset
			return 0, false
		case ansi.CAN, ansi.SUB:
			*aborted = len(payload) - offset
			return 0, false
		}

		_, size := utf8.DecodeRuneInString(payload[offset:])
		offset += size
	}

	*aborted = 0
	return 0, false
}

// separatorSentinel is a stand-in control character (RS, 0x1E) used
// internally while collapsing and trimming line-break substitutions. RS is
// itself one of the characters lineBreakReplacer folds (deliberately: it is
// the record-separator control code, and gluing the tokens on either side of
// it back together is the exact `.debsudo`-style bug class this package
// exists to prevent), so mapping it to itself is intentional, not an
// accident of the sentinel mechanism. If it somehow survives to the final
// Sanitize call, it is a C0 control character and gets stripped like any
// other.
const separatorSentinel = "\x1e"

// visibleSeparator is what every recognized line-break character collapses
// down to in SanitizeSingleLine output.
const visibleSeparator = " ; "

// lineBreakReplacer maps every character or sequence that a terminal, log
// pipeline, or renderer could treat as a line/record break to the sentinel.
// CRLF must precede CR and LF so the two-byte sequence collapses to a single
// separator instead of two. Covered: CRLF, CR, LF, vertical tab (0x0B), form
// feed (0x0C), NUL (0x00), RS (0x1E, the sentinel itself, mapped to itself
// so the fold is explicit rather than an accident of sentinelRun also
// matching raw RS), NEL (U+0085), LINE SEPARATOR (U+2028), and PARAGRAPH
// SEPARATOR (U+2029). US (0x1F), RS's sibling separator code, is deliberately
// NOT folded here; it is simply stripped by Sanitize like any other control
// character. See docs/context/terminaltext.md for the authoritative coverage
// table.
var lineBreakReplacer = strings.NewReplacer(
	"\r\n", separatorSentinel,
	"\r", separatorSentinel,
	"\n", separatorSentinel,
	"\v", separatorSentinel,
	"\f", separatorSentinel,
	"\x00", separatorSentinel,
	"\x1e", separatorSentinel,
	"\u0085", separatorSentinel,
	"\u2028", separatorSentinel,
	"\u2029", separatorSentinel,
)

// sentinelRun matches any maximal stretch of spaces/tabs and sentinels that
// contains at least one sentinel, so adjacent line breaks (e.g. a blank
// line) and any padding around them collapse to one separator instead of
// leaving doubled or dangling punctuation.
var sentinelRun = regexp.MustCompile(`[ \t` + separatorSentinel + `]*` + separatorSentinel + `[ \t` + separatorSentinel + `]*`)

// SanitizeSingleLine sanitizes value while replacing line breaks with a
// visible separator so adjacent lines cannot be joined into a different
// token. Runs of separators (including ones produced by blank lines) collapse
// to a single separator, and leading/trailing separators are trimmed so
// substitution never leaves dangling punctuation at the edges. Sanitize runs
// last, so substitution can only ever break an escape sequence apart, never
// assemble one.
func SanitizeSingleLine(value string) string {
	value = lineBreakReplacer.Replace(value)
	value = sentinelRun.ReplaceAllString(value, separatorSentinel)
	value = strings.Trim(value, separatorSentinel)
	value = strings.ReplaceAll(value, separatorSentinel, visibleSeparator)
	return Sanitize(value)
}
