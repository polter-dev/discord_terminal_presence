# tui (package `internal/tui`)

**Purpose:** Owns terminal UI models and shared renderers for setup, settings, watch, and
the Discord-card preview.

**Public surface:** `NewSettingsModel` creates the progressive settings editor;
`Model.WithNotice` attaches a persistent banner used when the command opened the editor
against a config that could not be loaded.
`NewSetupModel` creates onboarding and `WithCompletion` adds its default-off completion
choice. `ConfirmDialog` provides reusable Yes/No confirmation. `RenderCard` is the pure
preview renderer. `NewWatchModelWithClock`, `NewWatchModelWithConfig`, `ActivityMsg`, and
`ConnMsg` form the live-watch boundary.

**Key files:** `internal/tui/settings.go` contains Miller-style columns, fuzzy pin search,
usage-ranked results, save, and feedback. `setup.go` applies config/autostart/completion.
`styles.go` owns the adaptive palette. `card.go` owns card rendering and uses the shared
`internal/terminaltext` sanitizer. `confirm.go` and `watch.go` contain their respective
models.

**Invariants / gotchas:** Settings and setup sanitize externally derived values at shared
rendering boundaries, not at individual call sites. Table cells inherit a Lip Gloss
`Transform` that strips unsafe terminal text; status, error, path, and setup-summary
strings use the shared render helper. ANSI escapes, C0/C1 controls, and bidirectional
controls from config, paths, metadata, or errors must not reach the terminal.

Setup persists config before reconciling autostart and rolls config back if autostart
fails. When its preflight proved autostart was previously absent, a failed install also
invokes uninstall as a compensating cleanup before restoring config (#519). That cleanup
covers the one gap the service-layer rollback leaves open, a definition write that fails
partway and leaves debris behind, so it must only run when a definition actually appeared.
It re-reads installed state after the failure and stays out when nothing was written:
an install refused before it touches the disk, such as a definition owned by another
installation, would otherwise be refused again by the compensating uninstall and print
the same refusal a second time as a failed restore of state termp never changed (#540).
Unknown state after a failure still cleans up, because uninstall over an absent
definition is a no-op on every platform. A `SetupExeFunc` error wrapped in
`SetupSkipAutostartError` is not a failure: setup skips autostart (no install, uninstall
or rollback), still saves the config, reports `Autostart: skipped` in the summary, and
exposes the reason through `AutostartWarning` for the command to print after the
alt-screen TUI exits (#664). Any other executable-resolution error still fails setup
before config is saved. Completion
installation runs afterward as an optional outcome. If only completion installation fails,
setup is still applied: config and autostart remain in effect, the model adopts the
persisted config, and the summary reports completion failure as partial success.

The settings view clips the whole output to terminal width, drops leftmost columns when
necessary, never wraps/truncates mid-glyph, and keeps focused ancestry when it fits.
Section-label rows are not selectable. Pin search returns at most six results and ranks
exact, prefix, substring, subsequence, then bounded Levenshtein matches; no match renders
an explicit row. `fuzzyScore` keeps those tiers 1000 apart so a detail within one tier
(length, index, gaps, distance) never outranks a better tier; equal scores keep the
empty-search order. A query with no letters or digits, such as `---`, matches nothing
(#697). The typo limit (1, 2 or 3 edits) depends on the query length in runes, not bytes,
because the edit distance is in runes (#739).
Settings compares the working config with the running save or, when none runs, with its last
successfully saved snapshot: `q` and top-level Esc on a dirty model offer save, discard, or
cancel, while a clean model quits, after the running save if there is one; Esc still closes an
open sub-column first, and Ctrl+C
remains an unconditional terminal escape hatch in every mode. The text-edit, pin-search,
and confirm branches of `Model.Update` each capture keys before the normal bindings, so
each must handle Ctrl+C itself; from an open text field it drops the half-typed value and
any unsaved changes without saving or asking (#694). The settings footer distinguishes that
forced Ctrl+C exit from the guarded `q` and top-level Esc paths, including in compact
layouts. Its hints go through `fitHint`, which picks the first wording whose measured
width fits the terminal, because a cut hint loses its end, and that is where the way back is
(#775). At 60 columns or less the navigation hints always use their shortest wording. Below 39
columns even the shortest is cut in some modes; it never wraps. The feedback action
revalidates its target as a bounded absolute HTTP(S) URL immediately before calling the
platform opener.

Only one save runs at a time. A save-and-quit confirmed while one is running is remembered in
`quitAfterSave` (#990): when that save lands, the screen is saved once more if it differs from what
was written, and termp quits once they match. A failed save forgets the wish, so a later `s` does not
quit. Cancelling a second dialog does not take back a quit that was already confirmed.

No quit but Ctrl+C abandons a running save (#995); Bubble Tea does not wait for commands, so the
model must. `q`, top-level Esc and Discard go through `quit()`, which sets `quitWaiting` while a save
runs: termp quits when it lands and starts no other save, not even one that an earlier Yes asked for.
What the user saved with `s` therefore survives a Discard. If the save fails, termp shows the error
and stays. While `quitWaiting`, every key but Ctrl+C is ignored, so the screen cannot drift from the
file, and the footer says "Saving, then quitting…" (whole from 22 columns and 3 rows). There is no
timeout: Ctrl+C is the way out of a save that hangs. It can leave the file old or new, and a `config.toml.tmp-*` file behind.
A quit question that is open when the first save lands holds back the save that Yes asked for
(`resumeSaveAndQuit`), because the answer may be Discard; cancelling the question starts it.
After a plain `s` or a confirmed save-and-quit the keys still work, and the only sign is "Saving…" on the
"Save & quit" row; it is out of view inside a category below 63 to 70 columns, or in a very short
terminal.

`Saved()` and the green "saved" banner mean "the screen matches the last save": both are gated on
`!m.dirty()` in `Saved()`, so no code that changes `m.cfg` has to clear a flag, and "saved" never
shows while `q` would ask to save (#880). An edit that returns to the saved value shows the
banner again, except when the save landed while the screen differed from what it wrote: that save
never shows "saved", even if the edit is undone later. An edit undone before the save lands does
show it (#946). Hiding the banner gives its two rows back to the table. In a terminal so short that
the table scrolls (60x14), a move made under the banner can therefore leave the table at a different
scroll position than without the save; the selected row stays visible. `termp settings` ignores the
final model, so nothing depends on `Saved()` after exit; a caller that needs "a save happened in
this session" must add its own flag.

A text row may carry a `validate` hook; the duration fields (Scan interval, Spotlight
idle timeout) wire it to `config.ValidateDurationField` so parsing is never
re-implemented in the TUI. On commit, an invalid value is rejected in place: the value
is not applied, the editor stays open with the offending text, and the error is shown
below the table, so a value like `5` (no unit) can never be saved and lock the user out
of settings on the next load (#475). Esc cancels and clears the error; starting a new
edit clears it. Separately, `WithNotice` renders a persistent warning banner (used when
the command recovered from an unloadable config and opened against fail-closed defaults).
The notice and the save/edit errors wrap to the terminal width, after sanitizing, so the
overwrite warning is never clipped (#695). `visibleRowBudget` measures the rendered
`belowColumnsView` (banners plus footer) instead of assuming line counts, so anything added
below the table must go through that function. When even one row does not fit, the view is
taller than the terminal and Bubble Tea drops its top lines, keeping the notice and footer.
The `Feedback: <url>` fallback status is not word-wrapped: that would break the URL at
hyphens and pad the gap with spaces. When it is too long the URL moves to its own line and
breaks only at the terminal edge, so it can still be copied (#738).

The setup error banner and the applied summary wrap to the terminal width too (#738). The
summary skips setup's `MaxHeight` clip, because its last lines say what to do next
(`termp start`); in a terminal too short for it, Bubble Tea drops the top lines. The error
must never do that: the keys still act on the choices, so a pushed-off row could be changed
unseen (#776). Whenever the choices screen is taller than the terminal, with or without an
error, `tightView` drops the title, blank lines and button border, keeps the choices, key hint
and Apply, and shows the first error lines plus a notice that the full error is printed on exit
(`termp setup` returns `Err`). With no row to spare, one error line replaces the key hint.
When the framed table does not fit either, `choicesWindow` drops the frame and header. Below one
row more than the choices and Apply need, it shows the rows around the cursor and counts the
rest (`↑ 1 more · ↓ 2 more`), so Up/Down bring every row into view. The error replaces the key
hint before any row goes, so an error never hides a row that shows without it. Below 3 rows (key
hint or error, one row, the count) the screen says the terminal is too short and every key but
quit is ignored (`tooSmall`). The row under the cursor must be visible at every other height
(#813). The key hint goes through `fitHint` (#807) and is whole at every width that shows the
choices (#887).

A `ConfirmDialog` is never too short, only too narrow: `ConfirmDialog.fit` keeps the question and both answers
on screen at every height, because Enter acts on them (#850). When the whole screen is taller than
the terminal it drops the title and the blank rows around the dialog, then the button borders
(answers on one line, `› ` on the selected one), then the key hint at 2 rows; at 1 row question
and answers share the line. That line is exactly 40 columns for the longest question, "Are you
sure you want to exit?", so a longer one needs another layout. The completion path comes last: it
takes only the rows left, ends in `…` when cut, and is gone at 3 rows or less. `screen` calls `fit`
and adds the width: buttons that are too wide lose their borders and the key hint, and when the
question or an answer still does not fit it returns "terminal too small" and false. Every screen that
shows a dialog must show the view from `screen` (setup and settings, with their title and the
completion path) or from `Screen` (a dialog that is the whole screen, `termp uninstall --all`), and
must ignore every key but its cancel keys while `Screen` returns false (#861, #887). Setup and
settings go through `viewIn`, which adds `ctrl+c quit` under the notice from 2 rows and 11 columns
up; uninstall keeps the bare notice. The question is
not wrapped, so a dialog needs the width of its question, and 10 columns more in a one-row terminal:
21 for "Apply these settings?", 30 for "Are you sure you want to exit?". The dialog's own key hint is
whole from 31 columns and may be cut below that.

The summary's completion result and the setup error go through `renderTerminalLines`, which
sanitizes and renders each line on its own, because `renderTerminalText` strips newlines and
would join the activation note to the installed path (#772) and one joined error to the next
(#778). Use it only where the program puts line breaks between messages; single values such as
paths stay on `renderTerminalText`.
Without `WithCompletion` the summary has no completion line at all (#788).
The command in the completion note is there to be copied. When word wrapping would break it, the
summary gives it its own rows. Bubble Tea ends every row with a line break, so rows copied from
the full-screen view paste as several lines. The command is therefore broken at its last space
(before `2>/dev/null` or `$fpath)`), where a line break is harmless to the shell; only when that
is beyond the terminal edge is it cut at the edge, and then the pasted rows do not work.
Whenever the command is wider than the terminal the summary says "(printed whole on exit)", in
place of a blank row, and `termp setup` prints `WideCompletionNote` after the program ends, for
the terminal itself to wrap. That holds for the harmless break too: with `2>/dev/null` on its own
row, new shells complain once `termp uninstall` has removed the file (#783).
`completionCommand` finds the command by the shape of `completioninstall.Note`: its last line,
or the backticked text of a single-line note. Its last space must stay a harmless one.

The State column of the setup table is never cut (#851): Space must not change a setting whose
On/Off is off the screen. Each choice has a `short` label, used for that row alone when
`labelFits` says the full one leaves no room for State. When the short one does not fit either,
its end becomes `…`; only the table's right border may go off the edge. Below 29 columns
(`stateColumns` plus "Show working dir…") that privacy choice would no longer be recognisable, so
the screen says the terminal is too narrow, then `ctrl+c quit` (the question that `q` asks does not
fit there), with any error under it, and every key but quit is ignored, as when it is too short
(`tooSmall`). A new choice needs a short label that differs from
the others in its first 16 columns. The short completion label omits the target path, so the
"Apply these settings?" screen then shows it above the question when that choice is On, as far
as the height allows.
Rows stay one line high, so a narrow terminal costs no table height (#774).

The card shows the text that is sent, not the text the mapper built (#889):
`presence.PublishedActivity` runs the client's own normalization once when `ActivityMsg`
arrives, not on the one-second redraw, and `watch --once` runs it before `RenderCard`.
`RenderCard` does not apply Discord's limits, so any other caller must do the same. A
one-character line is therefore missing, and a `…` at the end of a line is Discord's limit
(or the user's own text): the card never shortens a line to the terminal's width, it wraps.
`cmd/termp/watch_payload_unix_test.go` compares the card with what a fake Discord receives.
The card lists `details` above `state`, as Discord's documentation does (line 2 and line 3 in
[Setting Rich Presence](https://docs.discord.com/developers/discord-social-sdk/development-guides/setting-rich-presence));
the order was not checked against a live client (#903).
The card has an elapsed line whenever the payload has a start timestamp (#906). The start can be
after the card's clock: both watch modes read the clock before the scan that starts a new tool's
timer, and a saved start can be in the future. `elapsedString` then shows `0:00`, on purpose for a
future start too, because Discord is sent that timestamp.

`RenderCard` does no I/O and never renders a raw asset URL. `imageNameFromURL` sanitizes the
name it returns, because `url.Parse` percent-decodes the path and so can create control
characters in a string that was already sanitized (#728). Any later decoding step needs the same. The card title is the large
image text, then `activity.Name`, then "unknown tool". The middle step matters with
`display.tool_name = false`: presence clears the large image and publishes `AppName`
("Terminal Presence") as the name, so the preview shows that same header (#698). The
"recent detections" list is local to the terminal, is not part of the Discord payload, and
is filled by `cmd/termp` from the detection, so it still names the tool with that setting
off.

Watch stores already-resolved
activities, caps recent featured-tool changes at five, and renders a persistent warning
banner when its caller supplies one, sanitized through `terminaltext.SanitizeSingleLine`
so an embedded line break renders as a visible separator instead of a raw newline.
Watch wraps the banner, and the text inside the card, only when they are wider than the
terminal; anything that fits is unchanged, and so is every view before the first size message
(#777). The card wraps instead of shortening because the preview must show all that is
published. `RenderCard` takes no width of its own: watch sets it on the card style, so
`watch --once` always prints the natural width. When the view is taller than the terminal,
`tightView` gives up the title and blank rows, the oldest recent detections, the end of the
banner (marked `… run termp status`) and last the end of the card (also marked), because Bubble
Tea would drop the top lines, banner first. That end is not cut strictly from the bottom:
`cutCard` gives up the rows of `details` before those of `state` below them, because `state` can
hold the folder (#903). It finds those rows by rendering parts of the card, so it must be given the
same connection state: the two status lines wrap at different widths. `termp status` does not repeat a
`config watcher error`; a taller terminal shows it whole.

The watch view is never wider or taller than the terminal, from 1x1 up; 0 means the size is not
known and sets no limit (#878). Rows run out in this order: title and blank rows, oldest recent
detections, card padding, all but one row of the banner, the card (its marker is the last row to
go), the quit hint. So with a warning, 2 rows hold the banner and the quit hint, and 1 row holds
only the banner; without one, 1 row holds the quit hint. `q` works at every size. termp's own lines
are chosen by width with `fitHint`: the title is shorter below 34 and 11 columns, the card marker
below 39, 20 and 11, the quit hint below 15 (`q quit`) and 6 (`q`). A cut banner ends in a plain
`…` instead of the pointer below 19 columns, and below 30 when the card is cut too, so that the
row still names the warning. At exactly 19 columns with one spare row it is still the pointer alone.
Below 8 columns the card has no frame, because one would leave no room for a wide character.

Every card row is as wide as the card and ends in its border, at every width from 8 columns (#932),
except with a stray U+FE0F (below).
At a line break Lip Gloss drops all spaces, except before a hyphen that starts the new line
(`prod - staging`) or a lone zero-width character (a joiner or combining mark after a space). There
it writes them at the end of the old row, even past the width, and one such row widened the whole
card. `wrapCardText` therefore wraps before the frame is drawn and removes those spaces from a row
that is too wide. It must not cut the row at the width instead: that loses the zero-width character.
The hyphen is the only break point besides whitespace. When no space is left, a combining mark that
sat on a space at the end of the row is on the previous letter.

Known limit (#946): a U+FE0F after a space is stray, because it follows no emoji. At the end of a
full row that space is dropped, and U+FE0F joins the character before it. After a one-column
character outside ASCII (`é`, `·`), a letter with a combining mark, a joiner or another U+FE0F, the
width library measures the result one or two columns wider than its parts. That row is still too
wide and the card loses its right border. `wrapCardText` then leaves the spaces inside the row alone,
because removing them would join words.

`truncateBlock` cuts what is still too wide: the title below 5 columns, a wide character at
1 column, and those same spaces in the banner, which has no frame.

Setup confirmation/navigation semantics and Ctrl+C's immediate exit must remain stable.

**Depends on / used by:** Depends on Bubble Tea, Lip Gloss, `internal/config`,
`internal/registry`, and `internal/presence`; used by `cmd/termp`.

**Open questions / TODO:** Embed `RenderCard` in settings when preview work is scheduled.
