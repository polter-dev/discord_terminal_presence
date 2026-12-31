# terminaltext (package `internal/terminaltext`)

**Purpose:** Sanitizes externally derived strings before they cross a terminal or log
rendering boundary.

**Public surface:** `Sanitize` is a conservative terminal-safety filter: it removes
ANSI/OSC escapes, C0/C1 controls, Unicode bidirectional formatting controls, and invisible
formatting codepoints (see below), while preserving ordinary Unicode text. It may remove bytes adjacent to an escape introducer
when Charm recognizes them as part of a complete sequence; for example, `ESC` plus a
letter can be removed together. Its collateral damage is bounded, however: string
sequences (OSC, DCS, APC, PM, and SOS, including their 8-bit C1 forms) are removed whole
only when terminated by BEL or ST (`ESC \` or the 8-bit ST byte). If ESC is not followed
by `\`, or CAN, SUB, or end-of-input is reached first, the sequence is aborted.
`Sanitize` then removes only its introducer and passes the payload through the same
ordinary escape/control/bidi filtering instead of consuming the rest of the value.
`SanitizeSingleLine` additionally folds every recognized line/record-break character into
a single visible ` ; ` separator, collapsing runs and trimming leading/trailing
separators, before sanitizing. `IsControlOrBidi(r rune) bool` exports the exact per-rune
predicate `Sanitize` strips by, so a caller that needs to *reject* rather than silently
strip (e.g. `internal/registry` at config load) classifies a rune identically instead of
maintaining a second copy of the rule that can drift from this one.

**Invisible formatting rune class (#571):** Before #571, `IsControlOrBidi` covered only
C0/C1 controls, DEL, and the named bidi formatting controls, so a class of codepoints that
render as nothing (or as an innocuous-looking separator) while still being present in the
string passed both `Sanitize` and `registry.firstDisallowedRune` (the same predicate)
unrejected: ZWSP (U+200B), the word joiner and invisible math operators
(U+2060-U+2064), the BOM reused as ZWNBSP (U+FEFF), soft hyphen (U+00AD), the Mongolian
vowel separator (U+180E), the interlinear annotation controls (U+FFF9-U+FFFB), and the
entire Unicode Tags block (U+E0000-U+E007F), a known text-smuggling channel, since an
entire ASCII string can be encoded in Tags codepoints that render as nothing. This mattered
most for URLs: `registry.ValidateHTTPURL` never sanitizes, only validates, so it is the
*only* defence for `image_url` and button URLs, and this class reached the wire unchanged
in both.

The fix settles the class once in `IsControlOrBidi`, deliberately rather than by just
adding Unicode's Cf (Format) general category: Cf alone would have missed LINE SEPARATOR
and PARAGRAPH SEPARATOR (U+2028, U+2029, general category Zl/Zp, not Cf, but exactly as
invisible in practice and confirmed reaching a URL unrejected) and three characters whose
category is neither Cf nor Zl/Zp but that exist specifically to be invisible: U+034F
COMBINING GRAPHEME JOINER (Mn), and the Hangul filler characters U+115F and U+3164 (Lo).
The predicate rejects Cf, Zl, Zp, and those three explicit codepoints, with one deliberate
carve-out below.

The boundary the predicate draws is invisible-with-no-rendering-role versus
invisible-but-orthographically-meaningful. ZERO WIDTH JOINER (U+200D) and ZERO WIDTH
NON-JOINER (U+200C) are Cf codepoints, like the rest of this class, but are explicitly
excluded: ZWJ does real rendering work joining components of a multi-codepoint emoji
sequence (family and pride-flag emoji are not renderable as the intended glyph without
it), and ZWNJ is used in Persian and other Arabic-script orthographies to keep two letters
from visually joining. `TestValidateCustomToolAllowsLegitimateUnicodeDisplayNames` in
`internal/registry` already pinned this decision for the #422 review's bidi set; the #571
lead review caught an initial version of this fix that rejected ZWJ/ZWNJ too (breaking
that exact test) and required this carve-out, since #571 is LOW severity and neither
codepoint can encode arbitrary ASCII the way the Tags block can, so extending the
rejected class to cover them was a product trade a bug-fix PR should not make. Ordinary
combining marks, astral-plane emoji (including ZWJ sequences), and normal multibyte
script text (including Persian ZWNJ) are all unaffected; only the Cf/Zl/Zp categories
(minus U+200C/U+200D) and the three explicit exceptions are rejected.

**Separator coverage (exact):** `SanitizeSingleLine` normalizes CRLF, CR (`\r`), LF
(`\n`), vertical tab (`\v`, 0x0B), form feed (`\f`, 0x0C), NUL (0x00), RS (0x1E, RECORD
SEPARATOR — this is also the internal sentinel byte; it is folded deliberately, since
gluing the tokens on either side of it back together is the exact `.debsudo`-style bug
class this package exists to prevent), NEL (U+0085), LINE SEPARATOR (U+2028), and
PARAGRAPH SEPARATOR (U+2029) — every character a mainstream terminal or log pipeline
could treat as ending a line/record. CRLF is matched before the lone CR/LF entries so it
collapses to one separator, not two. US (0x1F, UNIT SEPARATOR, RS's sibling control code)
is deliberately **not** folded — it is simply stripped by the trailing `Sanitize` call
like any other C0/C1 control character, so `"a\x1fb"` becomes `"ab"` while `"a\x1eb"`
becomes `"a ; b"`. Other than that one documented asymmetry, anything not in the folded
list either isn't a line-break candidate or is already removed by `Sanitize`. Consecutive
separators (e.g. from a blank line) collapse to one, and leading/trailing separators are
trimmed, so substitution never leaves dangling or doubled punctuation at the edges.
Tests spell these separator controls with Unicode escapes so static analysis can inspect
the source without encountering literal control characters.

**Key files:** `internal/terminaltext/sanitize.go` contains the shared sanitizer.

**Invariants / gotchas:** CLI status output, verbose logging, daemon and interactive-watch
config warnings, and TUI rendering must pass externally derived text through this package.
Sanitization is a rendering-boundary defense and does not replace validation or directory
privacy resolution. Single-line status fields, log records, and the watch TUI's warning
banner use `SanitizeSingleLine`; multi-step values remain readable without joining tokens,
changing label-column alignment, or allowing a line break to inject another log record.
`Sanitize` itself continues to strip all control characters, including newlines. Complete,
properly terminated string sequences are removed whole. An aborted string sequence does
not swallow the remainder of the string: ESC (unless it begins ST), CAN, SUB, and
end-of-input abort it, its explicit 7-bit or 8-bit introducer is discarded, and its
payload is decoded again as ordinary input. Two passes enforce this, and both are needed.
The first uses Charm's decoder. The second, `stripANSI`, follows the transition table of
`ansi.Strip`, which sees introducers the decoder does not: with a control inside
(`ESC BEL P`), joined when the first pass removed what stood between the halves, or a C1
byte exposed by a truncated rune. Until #908 the second pass was `ansi.Strip` itself,
which dropped everything after such an introducer, including the reason in an error
message. Do not put a plain `ansi.Strip` back over text that is not bounded.
Both passes take linear time (#989). The search for a terminator remembers where the last
one was aborted, so an introducer before that point does not scan the tail again; until
then 100 KB of raw `0x9d` took about 13 seconds. Two details keep the output the same as
a full scan. A search that starts inside a rune first reads the rest of that rune (at most
three bytes), because an `0x9c` there is ST for this search and part of a rune for the
earlier one. In the second pass OSC has its own memory, because BEL ends only an OSC.
Two limits remain, because the sanitizer cannot see where untrusted text ends. A
non-string sequence left open at the end of a value takes the few bytes that complete it
(`ESC [` followed by `: b`). A string opened in one value and terminated in a later one is
a terminated sequence, so the text between them goes too. Non-string terminal sequences continue to be
recognized by Charm's decoder; an incomplete non-string sequence at end-of-input receives
the same bounded treatment. `SanitizeSingleLine` always calls `Sanitize` last —
substitution can only ever break an escape sequence apart, never assemble or preserve one.
Consequently, sanitization is no longer monotonically shortening: for the same input,
`Sanitize` can return materially more text than before because an aborted sequence's
payload is now preserved (for example, `"proj\x1b]"` followed by `"a"` and 200 combining
acute accents grows from 4 runes to 205); this is not a new character exposure—every such
character is equally reachable in a name without an escape prefix—but callers that reason
about output length must account for it. `internal/presence` does: since #436 its
`normalizeActivity` bounds each Discord-facing field *after* sanitizing it, so neither the
separator expansion above nor a preserved aborted-sequence payload can push a value past a
Discord limit.
(An escape sequence, or an OSC title, that already spanned what were two lines before
substitution is still stripped as a unit when properly terminated, exactly as a same-line
escape or OSC title is.)

**Depends on / used by:** Depends on Charm's ANSI parser; used by `cmd/termp` and
`internal/tui` at terminal/log rendering boundaries, `internal/presence` (`activity.go`'s
`normalizeActivity`) to sanitize every Discord-facing activity field before it is bounded,
validated, or leaves the process, and `internal/registry` (`ValidateCustomTool`,
`ValidateButtons`, via `IsControlOrBidi`) to reject control characters in `display_name`,
`image_key`, `icon_slug`, and button labels at config load (#419, #728).

**Open questions / TODO:** None currently.
