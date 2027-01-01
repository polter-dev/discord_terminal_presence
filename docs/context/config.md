# config (package `internal/config`)

**Purpose:** Defines termp's user configuration, defaults, validation, path migration,
serialization, and hot-reload manager.

**Public surface:** `Config` and its nested UI/display/privacy/CTA/tool types are the
runtime schema. `Default`, `DefaultPath`, horizon-protected settled `Load`/`LoadPath`,
settled `LoadReadOnly`/`LoadPathReadOnly` (which return `(Config, settled bool, error)`
since #552, so a caller can tell the saved config from a best guess), explicitly
unprotected
`LoadUnsettled`/`LoadPathUnsettled`, and `Save` resolve and persist it.
`AnnotatedSample` and `InitFile(path, force)` support `termp config init`. `Manager`
watches a path and publishes validated changes, with `Manager.Close` ending its lifecycle
by stopping the pending loosening retry without resolving it (#553). `ValidateFeedbackURL` and
`ValidateDurationField(field, value)` expose individual field validators so callers
(the settings TUI) can reject a bad value at the point of entry using the exact rules
`Load`/`Save` enforce, rather than re-implementing parsing.

**Key files:** `internal/config/config.go` contains the schema, validation, platform-aware
paths, annotated sample, initialization, load, and atomic save. `internal/config/manager.go`
contains event-driven reload with a one-second file check (#770) and config-directory setup.

**Invariants / gotchas:** A missing config loads defaults; invalid values return errors
or documented warnings rather than silently changing privacy behavior. An existing
config that cannot be read, decoded, or validated returns an in-memory default config
with global presence disabled; a missing file still returns enabled first-run defaults
from the standalone load entry points (manager construction reaches that same default
through the loosening guard instead, see #548 below).
The manager keeps that fail-closed startup config until a valid hot reload replaces it,
without persisting a last-good copy. Its buffered reload-result stream coalesces bursts
to the newest ordered success or failure, so consumers cannot clear a newer failure with
an older queued success. Watcher-backend errors use a separate coalescing channel, so
they cannot replace an unread config reload, change `LastError`, or invalidate the
last-good config; daemon/watch rendering labels them as watcher errors instead of reload
failures. Windows migrates legacy state to the native config directory on a best-effort
basis.

All default config entry points defend against non-atomic saves, including
truncate-then-write and unlink-then-recreate. Those saves can expose a transient missing,
empty, or partial file; an empty or partial file is often still syntactically valid TOML
on its own. Before accepting a read, `settledConfigSnapshot` normally waits for two
consecutive reads of the file to agree, reading every ~15ms, up to 20 attempts (~300ms
budget). A candidate is instead provisional when a previously accepted file is now
missing, when it is an existing empty file, when its bytes are a strict prefix of the
manager's last successfully accepted, error-free file snapshot, or (since #462) when its
bytes do not parse as TOML at all. Provisional candidates must remain unchanged across
the full settle budget before acceptance.

The undecodable-bytes rule closes #462. The prefix rule only recognises a writer that
re-emits the accepted bytes verbatim before appending. A writer that also edits an
earlier line — the ordinary case, an editor saving a changed document — diverges from the
accepted content on its first chunk, so every later mid-write read is a non-prefix and was
accepted as settled the moment two 15ms polls happened to straddle one inter-chunk pause.
`Manager.Reload` then handed a file truncated mid-string-value to the decoder and returned
`toml: line 2 (last key "idle_clear_timeout"): unexpected EOF; expected '"'` to the
caller, which the settled-read model forbids. This was **reproduced deterministically**
(accept `scan_interval = "9s"\nenabled = false\n`, truncate, write
`scan_interval = "5s"\nidle_clear_timeout = "`, stall 60ms, then finish): 5/5 failures
before the fix, and the mutation check — forcing the new branch to `false` — fails the
suite. It is a real defect, not a flaky assertion; the randomized schedule test was merely
the (rare, timing-dependent) way CI noticed.

The probe is `parsesAsTOML`, decoding into a generic `map[string]any` so only *syntax*
counts as evidence of a write in flight. Unknown keys, wrong-typed values, and failed
semantic validation are real config errors and still surface normally. A config a user
genuinely saved unparseable is therefore stable, holds for the full ~300ms budget, and
then surfaces its parse error — inside the settle budget, never the 3s horizon, and never
an unbounded wait. `settledConfigSnapshotUntilWith` memoises the provisional verdict per
distinct candidate so the probe runs once per candidate, not once per poll.

Both `parsesAsTOML` and the real decode in `loadSnapshotWithMetadata` run
`checkTOMLCost` first and never call `toml.Decode` on bytes that fail it. This closes
#497: BurntSushi/toml v1.6.0 decodes deeply-nested inline tables/arrays in O(n^2), so a
syntactically valid `x = {a={a=...N...}}` document nested ~15000 levels deep (~58KB, well
under the 1 MiB `maxConfigFileSize` cap) took ~18s to decode with no deadline — hanging the
`parsesAsTOML` probe, `LoadPath`/`LoadPathReadOnly`, and the live daemon's `Manager.Reload`
alike. `checkTOMLCost` is an O(n) byte scan of the raw config bytes that tracks the
current bracket-nesting depth of `{`/`[` while a small state machine skips brackets found
inside basic (`"..."`, with backslash escapes), literal (`'...'`), multiline-basic
(`"""..."""`), and multiline-literal (`'''...'''`) strings, and inside `#` comments. Any
document whose depth exceeds `maxTOMLNestingDepth` (100 — real configs nest 1-2 levels)
fails closed with `errConfigNestingTooDeep` ("config nesting too deep") the same way any
other invalid config does (consistent with #462's fail-closed handling), without the byte
scan itself ever taking more than linear time regardless of how deep the (rejected) nesting
claims to be.

Dots nest tables too, so the same scan also counts the dots in dotted keys and table headers
and rejects more than `maxTOMLNestingDepth` of them on one path (#737). Until then a 30 KB
`a.a.a... = 1` or `[a.a.a...]` had bracket depth 0 or 1, passed the guard, and took seconds
and gigabytes to decode. The count carries into nested brackets, because
`{a.a...={a.a...=` is deep even when each key is short, and a comma or newline returns it to
its value at the enclosing bracket, so sibling keys and floats do not add up. Dots and
brackets are counted separately so that a float inside arrays nested to the limit still
loads.

Since #751 the same scan also bounds the key text the decoder has to build, because
BurntSushi/toml stores the full key path again for every key, `{` and `[` under a table, and
walks it once per segment of a dotted key. A 20 KB table name above 4000 `1=1` lines (47 KB)
allocated 316 MB, and 200 KB passed 1.5 GB. Each key or header adds (its segments) x (its
full path: header, enclosing keys and itself, plus 40 bytes of decoder overhead per segment),
and each bracket adds its path once. A total above `maxTOMLKeyBytes` (32 MiB) fails with
`errConfigKeysTooLong`. This is a budget rather than a maximum key length on purpose: a length
limit high enough for any real quoted id still costs hundreds of megabytes times 170,000
keys, while a budget lets a single very long key load when little sits under it. String
values never count. Whitespace around a key does. Configs of documented settings alone fit
at the full 1 MiB (`TestRealisticConfigsStayWithinKeyLimit`). Cost is still a product below
the limit, but capped: the worst document found (a name of backslashes, which the decoder
escapes for every key) takes about 0.3 s, 800 MB of total allocation and a 320 MB peak on
macOS arm64. Before it, 99 dots in one header with 1 MiB of short keys, allowed by the
nesting limit, allocated 2.1 GB. To fuzz this part usefully, lower `maxTOMLKeyBytes` to
about 900 locally, since random inputs never reach 32 MiB.

Until #574, the two multiline-string exits assumed the closing delimiter was always the
literal three bytes at the position of the first `"` or `'` found, advancing the scan by
exactly two bytes on a match. TOML 1.0 allows up to two extra quote characters as literal
content immediately before the closing delimiter (`"""x""""` is the valid string `x"`), so
a four- or five-quote run left the scan pointing at a leftover quote back in the default
state, which opened a phantom basic or literal string that swallowed the rest of the
document. Every bracket after that point went uncounted and the guard returned false,
restoring the #497 quadratic decode with a thirteen-byte prefix. Both exits now find the
full run of consecutive quote characters at the closing position; a run of three or more
closes the string on its last three quotes (any leading quotes in the run are literal
content, matching the spec), and a run of fewer than three cannot close and is skipped as
content. `FuzzTomlNestingTooDeep` (`internal/config/toml_nesting_quote_test.go`) checks
`checkTOMLCost` against an independently written reference scanner; a 30s run found
no divergence beyond the known bypass the fix and its regression tests already cover.

If a provisional candidate changes during that budget, `Manager.Reload` leaves last-good
and `LastError` untouched and relies on the save's completion to fire another fsnotify
event. Standalone loads and manager construction have no last-good value to retain, so
they retry only within a named 500ms standalone settle bound.

Since #815 that bound applies only once the file has been seen to change: **a standalone load
is unsettled only if two of its reads differed and the file then did not hold still for its
required reads before the 500ms limit; a file that never differed is read until it has them
all, however long termp was paused.** Until then the limit also ended loads of unchanged files, so
about 0.2s of delay (a busy machine, a slow disk) made an empty or broken config "being
written" and hid the TOML error. Neither number changed. Time spent paused is deliberately
not counted as quiet, because a pause of the whole machine also stops the writer, so all 20
equal reads 15ms apart are still needed. The cost is that such a load takes the usual 300ms
plus the delay instead of stopping at 500ms. In the whole-document loader the first settle
counts for at most 500ms of the three-second blank horizon, so a pause cannot use it up, and
a settle that starts after the horizon loop saw a change has the bound from its start.
`TestLoadPathUnchangedConfigSettlesDespitePause` and
`TestLoadPathChangingConfigStaysUnsettledDespitePause` cover both sides with a virtual clock.

At the bound,
`LoadReadOnly`/`LoadPathReadOnly` carry on with the newest snapshot and say so through
their `settled` result (#552), manager construction carries on but fails closed on the
same verdict (#548), while destructive `Load`/`LoadPath` return the distinguishable
`ErrConfigBeingWritten` ("config is being written right now; try again") so a
whole-document editor cannot overwrite the file from an unsettled guess. A deliberate
deletion, blanking, or trailing-line deletion still loads after remaining stable for the
full ordinary settle budget, preserving reset and shortening paths. A missing file is
not provisional when there is no previously accepted file and returns immediately,
keeping first run fast. That intentional first-run exception means a standalone load
cannot distinguish a genuinely absent file from an unlink/recreate window without prior
state.

`LoadUnsettled` and `LoadPathUnsettled` are the only exported single-read exceptions. The
name makes the protection opt-out visible in review; no production caller currently uses
either. The unexported `snapshotConfigFile` is the raw primitive used by the settle
algorithm and those explicit exceptions.

Every successfully decoded reload reaches one state-commit choke point,
`Manager.acceptReloadLocked`. Until #447, the horizon guard there covered only the global
top-level `enabled` key, so a truncating writer that stalled could silently revert a
directory allowlist, a per-tool `show_directory`/`directory_basename_only` override, or a
per-tool opt-out after only the ordinary ~300ms settle budget rather than the three-second
horizon. The choke point now also gates on `permissivenessLoosened`, which resolves both
the current and candidate `Config` through `Config.Resolve` (the same path presence
mapping uses) for every tool ID present in either config plus the tool-agnostic global
posture, and compares a small `privacyPosture` (enabled, show-directory, basename-only,
whether the allowlist restricts anything) rather than a hand-written list of field names.
Two tests (`TestPrivacyPostureCoversAllPrivacyFields`,
`TestPrivacyPostureCoversToolOverridePrivacyFields` in `config_test.go`) use reflection
over `Privacy` and `ToolOverride` to fail the day a new field is added without a conscious
decision about whether the posture snapshot needs to grow — the actual defect this bug
family (#410 → #425 → #434 → #435 → #438 → #440 → #447) kept regenerating.

An `enabled` transition from `false` to `true` still applies immediately when TOML
metadata says the file explicitly defined the top-level key (`enabledDefined`); when the
global `enabled` flag itself changes, `permissivenessLoosened` skips its own enabled-only
dimension, but **only for the tool-agnostic global posture** (tool ID `""`), so it cannot
re-gate that already-vetted, explicit transition merely because the global posture's own
resolved-enabled state flips. This neutralization is deliberately *not* applied to any
real per-tool ID's enabled dimension.

That distinction matters because of a second, independent subtlety in `Config.Resolve`:
it returns early when the global flag is off, *before applying any per-tool override at
all*. If prev were resolved at its real, disabled value, a per-tool tightening (e.g. an
explicit `[tools.vim] enabled = false`) would never show up in prev's posture in the first
place — and neutralizing the enabled dimension on top of that would have blinded the guard
completely for the disabled→enabled transition specifically, which is exactly the shape of
a top-down non-atomic writer stalling after line 1 of a file that starts with `enabled =
true`. An independent reviewer found and reproduced this in round 3, at 16ms instead of the
3s horizon. `permissivenessLoosened` now resolves **prev** with `Enabled` forced to `true`
before computing its posture (a local copy used only for this comparison, not the real
`prev.Enabled` used anywhere else), so per-tool overrides are actually applied and can be
compared against next's resolved state; only the global (`""`) posture's own enabled
dimension is then neutralized.

A `[tools]` override key must be non-blank. `""` is the sentinel that posture comparison
uses for the tool-agnostic global row, and `""` is also a legal TOML map key, so a
`[tools.""]` section occupies the same slot as the sentinel. That was **a demonstrated
guard bypass, not a theoretical one**: with a `[tools.""]` override that itself equalizes
the dimension being dropped (`directory_allowlist = []`, the documented per-tool opt-out
form), the `""` row reads unrestricted in both the previous and the next config, so the
global allowlist can be truncated away with nothing left to proxy for the unoverridden
real tools. Reproduced against the pre-fix code through the real manager, with the
`[tools.""]` section ordered before `[privacy]` so a top-down truncation keeps it:

    WITH [tools.""]        AFTER (321ms) DirectoryAllowed(/home/secret)=true   <- leaked
    CONTROL (no tools."")  AFTER (324ms) DirectoryAllowed(/home/secret)=false  <- gated

An earlier attempt to reproduce this used a `[tools.""]` override that left the allowlist
dimension untouched; that keeps prev's `""` row restricted, so the gate fires and the leak
is hidden. The equalizing override is the necessary ingredient — worth knowing before
concluding a sentinel collision is unreachable.

`validate` now rejects blank/whitespace override IDs, which closes it by construction
rather than asking the guard to tolerate the collision, and matches the blank-ID rejection
custom tools already have. Verified on the fixed code: the same config fails closed at load
(`tools: override id must not be blank`) and the truncation is gated. `AnnotatedSample`
emits no `[tools]` sections at all, so unlike the `directory_allowlist = []` case there is
no upgrade exposure.
`TestManagerReloadPreservesPerToolOptOutWhileGlobalEnabledAlsoLoosens` is the regression:
a config with the global flag off and `[tools.vim] enabled = false` moves to a stalled
partial containing only `enabled = true` (the per-tool override not yet rewritten), and
vim must stay resolved-disabled until the horizon elapses even though the global flag
itself is allowed to flip immediately.

With that fixed, every *other* privacy dimension — including a per-tool ID's own enabled
dimension — is genuinely compared normally even when the global `enabled` changes at the
same time, so a simultaneous, unrelated loosening (e.g. an explicit `enabled = true`
arriving in the same edit that also happens to truncate away an allowlist, or drops a
per-tool opt-out) still pays the horizon. Beyond the one global-posture exemption above,
this fix does **not** implement a full explicit-vs-defaulted distinction for every field:
unlike `enabled`, an explicit, deliberate loosening of `show_directory`,
`directory_basename_only`, the global allowlist, or a per-tool override still pays the same
three-second horizon as an ambiguous one. This is a disclosed, conservative trade-off
(latency, not a privacy leak) rather than a silent gap; for `show_directory`/
`directory_basename_only`, it is actually unreachable in practice, since their permissive
values can only ever come from bytes explicitly present in the file (see below), never
from an absent key.

The candidate snapshot is recorded at the first sampled reload and must match the
snapshot seen at later reload samples, including the retry fired for the separate
three-second loosening horizon (#434). While a loosening is pending, the manager retains
its current and accepted snapshots, leaves `LastError` unchanged, and publishes no reload
result; daemon behavior and status therefore continue to reflect the active last-good
config. A retry makes a deliberate blank, deletion, or trailing-line deletion take effect
after the horizon even if no further filesystem event arrives. If a retry observes a
different loosening snapshot, it starts a fresh horizon and arms another retry without
relying on an fsnotify event. Transitions to `false`, non-loosening changes, and explicit
`enabled = true` (absent any other simultaneous loosening) keep the normal settle latency.
Reload attempts are serialized so concurrent fsnotify events cannot commit stale
candidates around the guard.

Because `Default().Privacy.ShowDirectory` is `false` and `Default().Privacy.DirectoryBasenameOnly`
is `true` — both already the most restrictive value — a *global* loosening on either field
(`false`→`true` or `true`→`false` respectively) can only be produced by bytes explicitly
present in the surviving read; an absent key always resolves to the restrictive default.
The ambiguous, truncation-vulnerable case for these two fields is therefore specifically a
*per-tool* override (a `*bool` pointer) going from explicit-and-restrictive to nil/absent,
falling back to a more permissive global or built-in value — exactly what
`permissivenessLoosened`'s per-tool resolution catches. The global directory allowlist
reaches an empty, unrestricted resolved value from either an absent key or an explicit,
present-but-empty `directory_allowlist = []` (#449 warns on the latter rather than
rejecting it — see below); either way `permissivenessLoosened` sees the same resolved
`allowlistRestricted: false` and gates the transition the same way, since it operates on
the resolved posture from `Config.Resolve`, entirely independent of which source form
`validate` accepted. `TestManagerReloadStillGatesGlobalAllowlistBecomingPresentButEmpty`
is a regression for this: it confirms the #449 warning downgrade (below) did not
accidentally let a global allowlist loosening skip the horizon. A per-tool allowlist
override carries its own explicit-vs-absent tracking already (`allowlistSet`, set from
`meta.IsDefined("tools", id, "directory_allowlist")`), and an explicit, present-but-empty
per-tool override remains a valid, deliberate way to opt that tool out of a restrictive
global allowlist (see the `directory_allowlist` section below).

Since #518, `privacyPosture` retains the resolved allowlist entries and compares their
effective path coverage instead of recording only empty versus non-empty. A next entry is
non-loosening only when its entire subtree is already covered by a previous entry. This
gates widening to a parent, adding a disjoint entry, or swapping to a disjoint allowlist,
including the demonstrated partial rewrite where a new global allowlist is complete before
a restrictive per-tool override is restored. Reordering entries, removing entries,
canonical-equivalent changes, and moving an entry deeper under an already allowed path do
not pay a new horizon because they authorize no path the previous config denied. Empty
allowlists keep their established allow-everything meaning. The comparison uses the same
home expansion, path canonicalization, and component-aware prefix logic as
`ResolvedTool.DirectoryAllowed`. Since #528, an identical allowlist returns before path
work, and other comparisons expand and canonicalize every entry once before applying the
same coverage predicate. This avoids repeated Windows symlink evaluation without changing
which path transitions count as loosening.

`Manager.Close` is the manager's lifecycle end (#553), and it resolves the note that used
to live here warning that any future manager lifecycle must stop the pending retry. Before
it existed, the `time.AfterFunc` retry retained the manager until it fired and could read
the config path after the daemon had otherwise shut down or an isolated path had been
removed. That was harmless while only the daemon and `watch` built managers and both lived
for the process's lifetime, but #551 armed the retry on every construction that cannot
certify `enabled` (first run included), so the constraint became far broader than the one
rare ambiguous-blank path it started on.

`Close` is idempotent and safe from any goroutine. Two properties are deliberate:

- **It does not race the retry it stops.** `time.Timer.Stop` returning false means the
  retry may already be running, so stopping the timer alone is not enough. `Close` first
  marks the manager closed under the same `mu` write lock every commit takes, then stops
  the timer, then waits on a `sync.WaitGroup` that tracks armed retries. `reload` checks
  the closed flag once before reading the file and again under the write lock before
  committing, so a retry that fired before `Close` but reaches the commit after it returns
  without touching state. Ownership of the WaitGroup entry follows `Stop`'s own contract:
  the clearing call releases the entry only when `Stop` reports true (the func provably
  never runs), otherwise the func's deferred `Done` covers it, including when the clearing
  call is on the retry's own stack.
- **It never resolves a pending loosening decision.** A manager closed mid-horizon simply
  stops. It does not commit the pending candidate, does not revert an accepted config, and
  does not publish a `ReloadResult`. Presence therefore cannot turn on, or off, as a side
  effect of shutdown. `acceptReloadLocked` also refuses to arm a new retry on a closed
  manager, so a closed manager cannot re-arm what `Close` just stopped.

The daemon and `watch` entry points both `defer manager.Close()`. Neither behaves
differently today, because both still exit with the process; the point is that the next
lifecycle change (a manager per command, a test building many managers, teardown and
rebuild of config state without exiting) no longer inherits a timer nobody can stop.

Fixed alongside `Close`, because the lifecycle tests are what exposed it: construction now
holds `mu` while it calls `acceptReloadLocked`. That call stores the timer it has just
armed, and the timer's func reads the same field through `reload`, so the constructor was
already sharing the manager with another goroutine when it performed an unsynchronized
write. The three-second horizon made the window unreachable in practice, which is why it
survived #551, but `-race` reports it immediately once a caller shortens the horizon.

Construction takes the horizon through `newManagerPathWithHorizon`, a seam beside the
existing snapshot/clock/sleep seam, so the lifecycle tests in
`internal/config/manager_close_test.go` can arm and wait out a real retry in milliseconds
instead of a three-second wall-clock wait. Every production path passes
`enabledLooseningHorizon`. The stop test carries its own positive control: the same
first-run manager left open must flip presence on by itself within the wait budget, so a
closed manager staying off is evidence the timer stopped rather than a test that cannot
fail.

The guard is deliberately time-bounded, not an absolute guarantee. A writer that stalls
longer than the three-second horizon while the file is a valid partial omitting
`enabled` can still revert the opt-out. That residual is inherent because the stalled
snapshot is byte-and-time indistinguishable from a deliberate blank, which must
eventually restore defaults.

The **daemon and interactive-watch** entry points close the formerly eventless startup
gap (#435) by installing the watcher before an explicit settled `Manager.Reload`, then
using only the post-reload `Current` config; a completion event during that sequence is
therefore queued instead of missed. `NewManagerPath` now also starts from a settled
snapshot.

Construction is the one place with **no** previously accepted snapshot, which makes the
prefix rule in `provisionalConfigSnapshot` inert there: only "empty" and "does not parse"
can classify a candidate as provisional, so a non-atomic writer's first chunk that is
non-blank, parses, and omits `enabled` settles on two agreeing reads and used to be
accepted verbatim. That seeded `enabled = true` for a user whose saved file said
`enabled = false`, and because `acceptReloadLocked` ran from the constructor only on the
blank branch, it also left the false-to-true loosening guard unarmed for that manager's
entire life. Reproduced deterministically, 3/3 (#548).

Since #548, the only bytes that can start presence on are bytes that **settled** and
**explicitly** said `enabled = true`. `newManagerPathWith` keeps the `ok` flag from the
bounded settle (it used to discard it) and the `enabledDefined` metadata, and names three
ambiguous shapes separately so any one of them can be reasoned about or reverted on its
own:

- `unsettledSnapshot`: the bounded settle admitted it could not certify these bytes, so
  they are not the user's configuration even when they do define `enabled`.
- `defaultedEnabled`: an existing file whose `enabled` key is absent. This covers the
  empty file (#440) and the divergent partial (#548) alike; the empty-file branch is no
  longer special-cased.
- `missingFile`: a genuine first run or an unlink/recreate window mid-save (#448
  route A), which are indistinguishable at construction.

In each case construction seeds the decoded config with presence off and with the
inputs of the loosening guard's privacy posture (`Enabled`, `Display`, `Privacy`,
`Tools`, everything `Resolve` reads) held at `invalidFallbackWithPath` defaults, retains the
snapshot as the accepted baseline, and routes the defaulted candidate through the same
`enabled`-loosening choke point every reload uses, passing `enabledDefined = false`
because it cannot vouch for the bytes. The guard is therefore armed on every construction
path, not only the blank one. A completed explicit opt-out then applies immediately; a
config that really is a plain default (including a blank file and a first-run absent file)
still reaches enabled defaults on its own, one loosening horizon later, driven by the
guard's own `time.AfterFunc` retry rather than by any filesystem event. Startup itself is
never blocked: the first-run path still returns in well under 100ms, it just returns with
presence off.

Until #635 the seed replaced the *whole* decoded config with defaults, so during the
horizon `update_check = false` was ignored by the daemon's immediate startup update refresh
(a real release lookup when the cache was stale) and `run()`/`watch` picked their one-time
fallback message from the built-in list, never re-picked on reload. Only presence is
uncertain, so every other decoded setting now applies from construction. The posture
inputs stay held on purpose: seeding them from uncertified bytes would make those bytes
the guard's comparison baseline, and a settled reload of the same looser posture (e.g.
`show_directory = true` with explicit `enabled = true`) would then commit presence-on
immediately instead of after the horizon. `TestManagerStartupUncertifiedSeedWithholdsOnlyPresenceAndPosture`
covers both halves (mutation-checked: withholding only `Enabled` fails it); the
cmd/termp wiring is covered by `startup_config_horizon_test.go`. A new top-level
`Config` field that `Resolve` reads must be added to that held list.

The cost is a documented, deliberate trade: **presence starts up to three seconds late**
on first run and on any config that omits the `enabled` key. Configs written by termp
(`Save`, `config init`/`AnnotatedSample`, the settings TUI) always emit `enabled`
explicitly, so they keep the previous immediate start. Manager construction delegates its
bounded settled read through an unexported snapshot/clock/sleep seam so the #549
stable-blank regression, the #548 divergent-partial regression
(`TestManagerStartupDivergentPartialFailsClosedAndKeepsGuardArmed`) and the #548
unsettled-snapshot regression (`TestManagerStartupUnsettledSnapshotFailsClosed`) establish
their ambiguous preconditions and the armed guard with a virtual clock instead of racing
asymmetric wall-clock sleeps. Both new tests assert the precondition explicitly (the
candidate is neither blank nor provisional; the settle really did or did not certify it)
so a lost race fails as "precondition not established" rather than as the bug. Tests whose
subject is reload behavior rather than construction now state `enabled = true` in their
starting fixture, so they still begin from a certified, presence-on manager.

`Load`/`LoadPath` are safe by default for callers that may save the loaded whole document
back over the user's file (#438). If an existing file is still empty or whitespace-only
after the normal settle budget, these entry points treat it as ambiguous for the same
three-second loosening horizon used by `Manager`: content that appears within the
horizon is settled and returned, while a blank that persists for the entire horizon is
accepted as a deliberate reset. Normal nonblank loads still take only the ordinary
settle interval. A file that changes continuously instead returns
`ErrConfigBeingWritten` after the separate 500ms standalone bound. Setup and settings
propagate that error before installing any save callback or entering their TUI, leaving
the on-disk bytes untouched. Explicitly read-only CLI paths use
`LoadReadOnly`/`LoadPathReadOnly`, so they inherit the normal settle protection without
paying the update horizon and render from the newest observed snapshot after the bound.

Those two entry points used to discard the settle verdict, exactly as manager
construction did before #548, so a torn or in-flight write could make `termp version`,
`termp status`, the pre-spawn startup check, and `watch` describe a configuration the
user never saved (#552). They now return `(Config, settled bool, error)`. The answer to
"what should an uncertified snapshot do" is deliberately **different at the two call
sites, and the difference is a property of the caller, not of the flag**: construction
decides whether to publish presence, so uncertified bytes saying `enabled = true` are a
privacy harm and it fails closed; a read-only load publishes nothing and its only
consumers report state back to the user, so refusing would replace an unlabeled report
with no report at all. Read-only loads therefore keep returning the newest snapshot and
oblige the caller to label it.

Every read-only caller now handles `settled = false` explicitly, and none of them treats
it as a load error (a fail-closed default config would be a worse answer than the newest
real bytes). `cmd/termp` carries one shared sentence, `unsettledConfigNotice`, printed on
stderr by `termp version`, `termp status`, and the pre-dispatch update alert;
`startupUnsettledConfigNotice(path)` is the `start` wording, which names the file and
points at `termp status` because the daemon is being spawned either way and does its own
settled read (#548); and `watchSnapshot` prepends `unsettledConfigWarning` to the card's
warning list rather than writing to stderr, which a full-screen card would scroll away.
All three also skip the config-gated update check, on the rule
`printAvailableUpdateContext` already applied to an unreadable config: an opt-out that
cannot be read is not an opt-in. Nothing about presence publishing changed.
`internal/config/readonly_settle_test.go` covers the verdict in both directions (a
never-settling writer is uncertified; a stable saved file is certified) and asserts the
harm's precondition, that the uncertified snapshot really can contradict the saved file.
`cmd/termp/readonly_settle_test.go` covers the notice firing on the uncertified case only
and the wording staying actionable (#472).

Until #448, `settledConfigSnapshotForLoadWith`'s horizon loop could exit early in two
ways: `boundedSettledConfigSnapshotWith` always passed an empty `accepted` snapshot, so a
file that disappeared mid-horizon hit the same missing-and-no-history fast path used for a
genuine first run and returned defaults immediately (route A); and the loop left as soon
as it saw one non-blank read and returned whatever re-settled, without re-checking whether
that re-settled result was itself still ambiguous (route B, a single-poll content flicker
during a stalled truncation). Both routes reproduced the exact #438 harm the horizon
exists to prevent, ~2.3s early. `boundedSettledConfigSnapshotWith` now takes an explicit
`knownAccepted fileSnapshot` parameter: the horizon loop's first read still passes an
empty snapshot (preserving the fast, first-run-safe path), but every re-settle attempt
after an ambiguous-blank read has been observed passes `fileSnapshot{exists: true}`, so a
subsequent disappearance is treated as provisional and must hold missing for a full settle
budget, not just look missing once. On leaving the horizon loop, the result is also
re-checked: if it is still ambiguous-blank, or missing after the file was known to exist,
the loop continues instead of returning. `TestLoadPathHorizonSurvivesFileDeletionMidHorizon`
(route A) and `TestLoadPathHorizonSurvivesContentFlickerMidHorizon` (route B) exercise this
with an injected snapshot function and a virtual clock rather than real timing, per #441's
own lesson about clock-driven flicker tests being flaky in CI.

A candidate that becomes provisional-stable partway through the normal budget also
cannot reach acceptance in that call: reload is a no-op, while standalone loads retry
with the new content as their first snapshot. With no accepted baseline, a stable
non-empty partial cannot be recognized as a strict prefix; if it parses it receives the
normal two-read settle check, and if it does not it is provisional on the #462 rule.

#462's regression set is `TestManagerReloadWaitsOutTornMidStringWrite` (the deterministic
torn-write repro; the pre-existing `TestManagerReloadRandomWriterSchedules` only reaches
that window by timing luck and is kept as-is, not loosened),
`TestManagerReloadStillReportsGenuineSyntaxError` and
`TestLoadPathStillReportsGenuineSyntaxError` (a truly broken config must still error, and
`LoadPath` must return the parse error rather than `ErrConfigBeingWritten` — the ~300ms
settle fits inside the 500ms standalone bound), and `TestGeneratedConfigIsNotProvisional`,
which asserts against the document `Save(Default())` actually emits so a future bytes-level
rule cannot classify every shipped user's config as an in-flight write.

`ResolvedTool.DirectoryAllowed` applies the effective directory privacy policy but does
not format paths for display. Display reduction belongs to the presence mapping boundary,
so config does not expose a second directory formatter that could diverge from it.
Authored allowlist entries remain in their original form in the loaded `Config`; `~`
expansion and path cleaning happen lazily inside `DirectoryAllowed`. Consequently a
whole-document save preserves portable entries such as `~/projects` instead of baking
the current home directory into the user's config (#479). This applies to both global
and per-tool allowlists. Tests that redirect home while exercising this expansion set
both `HOME` and `USERPROFILE`, matching `os.UserHomeDir` on Unix and Windows respectively.
`permissivenessLoosened` compares the same resolved privacy posture dimensions through
`Config.Resolve`; for allowlist coverage it expands and canonicalizes entries using the
same helpers as the point where a candidate directory is checked.

Path canonicalization for both of those call sites lives in `canonicalPrivacyPath`, which
since #624 delegates to `canonicalPrivacyPathOn(goos, path)` — the injected-GOOS shape
already used by `update.isDirectChildOf` and `presence.homePathsEqualOn`.
`ResolvedTool.DirectoryAllowed` has the matching `directoryAllowedOn(goos, path)` seam.

**What the GOOS seam actually injects, and what it does not.** #624 claimed the seam let
"every platform's allowlist decision execute on one host". That was an overclaim, and
windows-latest proved it on PR #630: `goos` reached `canonicalPrivacyPathOn` but *not* the
prefix comparison, and `filepath.Rel` compares path elements with the **host's** case rules
(`strings.EqualFold` in the `windows` build, `==` everywhere else). So on the Windows
runner a comparison asked to behave like Linux folded case anyway, and all four non-folding
platforms reported a match Linux would never make. Production was never wrong — there the
injected `goos` is always `runtime.GOOS` — but the seam was dishonest, which made the
Linux/BSD assertions (the ones proving the fold is not over-broad) worthless on that host.

#630 completes the seam, and #883 adds the first item. Exactly three things now follow `goos`:

- whether an entry starting with `~\` is home-relative (`expandHomeOn`),
- whether operands are case-folded and symlink-resolved (`canonicalPrivacyPathOn`), and
- whether the prefix comparison is case-sensitive (`pathHasPrefixOn`).

The last two read one predicate, `pathCaseFoldsOn(goos)`, so the two halves cannot drift apart
about a platform — the split decision is what caused the bug, and
`TestPathCaseFoldsOnCoversEveryBuildPlatform` asserts the halves agree.

Everything else still follows the **host's** `path/filepath`: separator, volume-name
parsing, absolute-path rules, and every structural behaviour of `filepath.Rel` (`.`/`..`
handling, and the cross-volume error Windows returns for two different drives). Tests must
still build host-shaped paths — `t.TempDir()` does — because injecting `goos` selects that
platform's *`~\` and case rules only*; it does not turn the host into that platform.

**`~\` on Windows (#883).** `expandHomeOn` rewrites a leading `~\` to `~/` when `goos` is
`windows` and then does what it always did, so the two spellings cannot differ in what they
allow, including `~\..`, which reaches the parent of home exactly as `~/..` does. Before, the
entry stayed a literal relative path that matched nothing, so the opted-in folder was hidden,
and respelling `~/dev` as `~\dev` counted as loosening. On Unix a backslash is a file-name
character and the entry stays literal. A `\` later in the entry is a separator only on a
Windows host, so `~\dev\oss` is covered by `allowlist_home_windows_test.go`. TOML decodes
first: `"~\dev"` in double quotes is a parse error, and `"~\temp"` holds a tab and matches nothing.

`pathHasPrefixOn` reaches the injected platform's answer in two steps. For folding
platforms it lowercases both operands itself rather than trusting the caller to have done
it, so a case-sensitive host reaches the same answer a Windows host does; at the allowlist
call site the operands arrive already lowercased by `canonicalPrivacyPathOn`, so this is a
no-op and darwin/windows behaviour is byte-for-byte what it was before. For non-folding
platforms, after `filepath.Rel` accepts, `relMatchedExactly` re-derives the prefix Rel
actually consumed and requires it to equal `prefix` exactly: Rel returns a *verbatim tail*
of `path` in the descendant case, so rejoining it onto `prefix` reinstates `prefix`'s own
spelling, and any case divergence the host folded away surfaces as an inequality. Every
branch can only turn a match into a non-match, so the fail-closed property is preserved:
nothing here can create a match `filepath.Rel` did not already make.

`pathHasPrefix` (host-only, no seam) is gone; both callers now name their platform.
`directoryAllowedOn` passes its injected `goos`; `allowlistCoverageLoosened` passes
`runtime.GOOS`, which is what it always meant — it canonicalizes with host-GOOS
`canonicalPrivacyPath`, so host semantics are correct there and are now stated rather than
inherited. Behaviour at both call sites is unchanged in production.

**Testing limitation, stated plainly.** A case-sensitive host cannot observe the
non-folding fix through `pathHasPrefixOn`, because `filepath.Rel` never folds there and so
never produces the folded `(path, prefix, rel)` triple that failed on Windows — deleting
the check leaves this package green on darwin and red only on windows-latest. That is why
`relMatchedExactly` is a separate function: `TestRelMatchedExactlyRejectsFoldedTriples`
calls it directly with the triples a Windows host's `Rel` would hand it, which does fail on
darwin when the check is removed, and `TestRelMatchedExactlyAgreesWithRealRel` ties those
synthetic triples back to what `filepath.Rel` really returns on the running host so the
first test cannot drift into asserting something Rel never produces.
`TestPathHasPrefixOnNonFoldingMatchesAreExact` states the invariant as a property (a true
result on a non-folding platform implies a byte-for-byte prefix); it cannot fail on a
case-sensitive host and earns its keep on windows-latest.

**On darwin and windows** the path is symlink-resolved (best effort) and lowercased;
**on Linux and the BSDs** it is only cleaned. Before #624, darwin was treated like Linux.
Because macOS's default APFS and HFS+ volumes are case-insensitive exactly like NTFS, an
allowlist entry written `~/Projects` did not match a cwd reported as
`/Users/alice/projects`, and the directory was silently dropped from the published
activity with nothing explaining why. That direction is fail-closed — a usability defect,
not a leak — but it is the same per-platform case-sensitivity assumption that caused the
#620 home-directory miss. Linux and the BSDs must stay case-sensitive: `/home/Alice` and
`/home/alice` genuinely are different directories on ext4, XFS, btrfs, ZFS and UFS, so
folding there would let one user's allowlist entry authorize another user's directory,
which is the opposite (fail-open) defect.

Symlink resolution was extended to darwin alongside the fold, rather than left
windows-only, because macOS keeps `/tmp`, `/var` and `/etc` as symlinks into `/private`:
a cwd reported as `/private/var/…` and an entry written `/var/…` are the same directory
spelled two ways. `filepath.EvalSymlinks` touches the filesystem and fails for a path that
does not exist (a typo, an unmounted volume, a directory deleted out from under a still
running process); on failure the cleaned literal path is kept, which can only *lose* a
match, never create one, so the failure mode stays fail-closed. The visible cost is that a
cwd which can no longer be resolved while its allowlist entry still can is now hidden
where it previously matched — Windows has always behaved that way, and
`TestDirectoryAllowlistUnresolvableCwdFailsClosed` pins it deliberately. Resolution was
*not* extended to Linux/BSD: nothing reported a miss there, and it would add filesystem
access to a comparison that does none today. The resolution step is the exported
`ResolveLinks`, which `cmd/termp`'s home display shares to resolve home (#734).

Cost of the added filesystem access, by call site: `DirectoryAllowed` runs once per emitted
detection change or config reload in the daemon loop (`cmd/termp/main.go` `buildActivity` /
`debugDetectionDirectory`), holding no lock, so it pays `1 + len(allowlist)` `EvalSymlinks`
walks per change on darwin/windows. `allowlistCoverageLoosened` runs inside
`acceptReloadLocked` **while the manager's write lock is held**, but its `slices.Equal`
fast path returns before canonicalizing anything when the allowlist is unchanged, which is
the steady state on every reload poll — the syscalls are only paid on an edit that
actually changes an allowlist.

Deliberate limitation, identical to the one `presence.homePathsEqualOn` documents: case
sensitivity is really a per-volume property, not a per-platform one. A case-sensitive APFS
volume on macOS is not detected; detecting it would need an `os.SameFile` identity check
per candidate prefix. On such a volume a differently-cased sibling directory could satisfy
an allowlist entry, which is the accepted cost of closing the far more common miss on the
default volume.

The #624 coverage is `internal/config/allowlist_case_test.go`, which drives darwin,
windows, linux and three BSDs through the injected-GOOS seam on one host. Fail-before was
proven by keeping the seam and reverting only the predicate to `goos != "windows"`: the
darwin case-fold, darwin symlink and darwin fail-closed assertions all fail, while every
linux/BSD/windows assertion passes, so the tests discriminate the fix rather than
restating it. Note that the pre-existing allowlist assertions
(`TestPrivacyDirectoryRules` and the `canonicalTestPath(t, os.Getenv("HOME"))` round-trip
checks) never encoded the bug, but never exercised a case difference either — they pass
only because `withConfigHome` already stores a symlink-resolved `HOME`, which is why the
gap survived this long.

**Test hygiene: host-shaped paths are not optional (three red Windows runs).** The
"tests must still build host-shaped paths" rule above was recorded when the seam was
first built and then violated three times in a row on this branch, each time producing a
windows-latest-only failure with a green macOS and Ubuntu. The mechanism is always the
same: a hardcoded POSIX literal such as `"/a/Projects"` is a *rooted, volume-relative*
path on Windows that `filepath.Clean` rewrites to `\a\Projects` and `filepath.Join`
extends as `\a\Projects\termp`, so any assertion comparing a function's output against
the forward-slash literal it was handed compares two different things — and the test then
asserts something different on Windows than it does on Unix. Production is never affected,
because `relMatchedExactly` is only reachable through `pathHasPrefixOn`, which
`filepath.Clean`s both operands before it gets there and so never sees a raw POSIX literal
on a Windows host. `allowlist_case_test.go` now routes every path literal through a
`hostPath` helper (`filepath.FromSlash`) at the point of use, which keeps the tables
readable as `/a/Projects` while guaranteeing the value reaching the function under test is
separator-correct on every runner; the `rel` operands go through it too, because
`relMatchedExactly` rejoins `rel` onto `prefix` with `filepath.Join`. The `"/"`-prefix and
`"/foo"` rows are deliberately kept unscoped rather than restricted to Unix: `hostPath`
maps `/` to Windows' volume-relative root `\`, `filepath.Rel` accepts it (both operands
have an empty volume name and both are rooted), and Windows' `filepath.Join` strips leading
separators from the next element after a trailing one, so `Join(\, "foo")` is `\foo` and
not the UNC-looking `\\foo` — the rows therefore assert the same thing everywhere.

The same run exposed a **latent bug in the folding detector** inside
`TestPathCaseFoldsOnCoversEveryBuildPlatform`. It inferred "this platform folds" from
`canonicalPrivacyPathOn(goos, "/A/B") != "/A/B"` — that is, from whether the function
changed its input at all, which conflates the case fold with `filepath.Clean`'s own
rewriting and so never measured folding. On a Windows host `Clean` turns `/A/B` into
`\A\B` for *every* `goos`, so openbsd was reported as folding and the seam-agreement
assertion fired. It was wrong on Unix too, independent of the separator: any input `Clean`
normalizes — a trailing slash, a doubled separator, a `..`, a `.` — makes the old
expression report a fold that never happened (verified on a darwin host for all four
shapes). The detector now compares two spellings that differ *only* by case against each
other and asks whether they converge, which is the property the seam actually depends on
and has no coupling to `Clean`, `EvalSymlinks` or the separator, since all three act
identically on both operands and cancel out. Both spellings sit under a nonexistent
subdirectory of `t.TempDir()` so `EvalSymlinks` fails identically for each and cannot
introduce a difference of its own.

Non-vacuity of this file is re-proven four ways, all on a darwin host: stubbing
`relMatchedExactly` to `return true` fails all four folded-triple rows of
`TestRelMatchedExactlyRejectsFoldedTriples` (the guard that is otherwise unobservable on a
case-sensitive host); reverting `pathCaseFoldsOn` to `goos == "windows"` fails the darwin
rows of the case-fold, symlink, fail-closed, prefix and predicate tests; splitting the seam
so canonicalization folds only on windows while the predicate still claims darwin folds
fires the new agreement assertion; and the old detector expression demonstrably reports
"linux folds" for four normalizing inputs where the new one correctly reports it does not.
`DirectoryAllowed` treats a zero-length `DirectoryAllowlist` as "no restriction configured"
(allow every directory once `show_directory` is on) — this is intentional for a genuinely
absent key, but before #449, validation-time path expansion silently dropped
blank/whitespace-only entries, so a user-authored `directory_allowlist = [""]` (or any
list whose every entry expanded to nothing) silently collapsed to the same zero-length,
allow-everything slice, and `Save`
then cemented it on disk as `[]`. `validate` now rejects any blank/whitespace-only
allowlist entry, at both the top-level `[privacy]` allowlist and every per-tool override,
with a validation error (consistent with #419's reject-don't-silently-strip approach) —
the entry is never reached by `expandPaths`; no generated config has ever contained a
blank entry, so this is always a typo.

A **top-level** `directory_allowlist` that is present but has zero entries
(`directory_allowlist = []`, tracked via `meta.IsDefined("privacy", "directory_allowlist")`)
is a different case, and the first cut of this fix got it wrong: it initially rejected this
too, on the reasoning that there is no legitimate reason to write `[]` explicitly instead of
omitting the key. Lead review caught that `termp config init`'s `AnnotatedSample` had always
emitted exactly that key, so the hard rejection would have silently disabled presence (the
config fails to load, and per #395 the daemon starts with presence off) for every user who
had ever run `config init` — the exact silent-failure shape this whole issue family exists
to eliminate, just relocated. A present-but-empty top-level allowlist therefore now loads
successfully, still resolves to "no restriction configured" (identical to an absent key),
and appends a `Config.Warnings` entry noting it allows every directory and can be removed;
`Warnings` is already surfaced at startup and in `status`. `AnnotatedSample`'s
`directory_allowlist` line is commented out so a **new** `config init` does not generate a
config that immediately warns; existing on-disk configs keep the active line and now load
with a warning instead of failing.

An id under `[tools.<id>]`, or a `pin`, that matches no built-in or `custom_tools` id adds one
`Config.Warnings` entry (#786, `unknownToolWarnings`, called last in `validate`). `Tools` is a
map, so `meta.Undecoded()` never reports a wrong id. The comparison is exact and
case-sensitive because `Resolve` and the detector's pin lookup are. It must stay a warning: an
error turns presence off, and a section left over from a removed tool is harmless. The setting
is not applied to a guessed tool.

A **per-tool** override with zero entries is not warned on at all: `docs/product/config-schema.md`
already documents an explicit, present-but-empty per-tool `directory_allowlist` as the way
to opt that one tool out of a restrictive global allowlist, and `Config.Resolve` implements
exactly that via `allowlistSet` — there is nothing ambiguous to flag there. `Save` preserves
that explicit empty override as a non-nil empty slice, so the TOML encoder emits the key and
the opt-out survives a save/reload round trip; tools without an override continue to inherit
the global allowlist.

Discord-facing config is rejected during load when it cannot produce a valid activity.
Tool and custom-tool buttons allow at most two entries; labels are non-empty and at most
32 characters, and URLs are absolute HTTP(S) URLs. Details/fallback text and custom-tool
identity, display, and resolved image fields are bounded before registry construction;
custom-tool display names must contain 2–128 characters.
The feedback target is likewise bounded and restricted to an absolute HTTP(S) URL.
Config reads are capped at 1 MiB before TOML decoding.

`validate` passes every custom tool to one `registry.RegexBudget`, so the regexes of a config are
bounded together as well as one by one (#829). Until then a 94 KB file of `a{1,1000}` repeats passed
every guard above, took seconds and gigabytes of allocation, and left hundreds of MB in use. The
limits and their measurements are in `docs/context/registry.md`. Validation only parses a regex,
the registry compiles it. A config over a limit fails closed like any invalid one: standalone loads
return the defaults with presence off, and `Manager.Reload` keeps the last good config and reports
the error (`TestCostlyCustomRegexesFailClosed`). At the full 1 MiB the TOML decoder is
a large part of what is left: tools with no regex at all allocate about 110 MB per load and registry.

The three duration-typed fields (`scan_interval`, `idle_clear_timeout`,
`headliner_idle_timeout`) share one zero-value policy table, `durationFieldsAllowZero`
(only `idle_clear_timeout` permits zero). Both load/save `validate` and the exported
`ValidateDurationField` consult it, so the settings TUI cannot accept a value the next
load would reject (#475); a bad value like `"5"` (no unit), `"0"`, `"fast"`, or
`"2 minutes"` fails identically at entry and at load.

Most watch tests write config changes atomically so they exercise malformed content
rather than a truncation window. Dedicated regression tests use deliberately divergent,
chunked, shrinking, unlink/recreate, and rename/append writers. The destructive-load
regression sweeps truncate stalls of 50ms, 250ms, 400ms, and 1s across both sides of the
normal settle budget, then asserts the saved TOML still contains `enabled = false` and
the user's `pin`. A fixed-seed randomized writer-schedule property test asserts that a
save whose final content sets `enabled = false` never exposes `enabled = true` before
completion. Schedules stalled beyond the loosening horizon are intentionally excluded
as the documented residual. A deterministic snapshot-reader and virtual-clock seam
structurally supplies different valid bytes on every settle read; it asserts read-only
and destructive standalone loads return within the bound, with the read-only path
decoding the newest snapshot and the destructive path producing
`ErrConfigBeingWritten`. Command-level coverage asserts setup and settings leave the
file byte-identical when they receive that error.

Until #576, `snapshotConfigFile` (the unexported primitive every settled-read path funnels
through, including `Manager.Reload` on the fsnotify goroutine while holding `reloadMu`)
called `os.Open` on the config path with no `O_NONBLOCK` and no mode check, so a named pipe
with no writer at that path blocked the open forever, and every other config read (and the
watcher) stopped along with it. It now `Stat`s the path first and refuses to open any
destination whose target is not a regular file, an `errors.New`-free `fmt.Errorf` the same
shape `InitFile` already uses on the write side. Unix only in practice; a FIFO needs a
non-regular file at the config path, which a user would have to create themselves.

This deliberately uses `Stat`, not `Lstat`: the first cut of the fix used `Lstat` by direct
analogy to `InitFile` and broke every symlinked config, a common dotfiles-repo setup
(lead review caught it with a live-verified repro before merge). The analogy does not hold.
`InitFile`'s `Lstat` is write-side: following a symlink there would let an attacker-chosen
target receive the write, a genuinely new capability the refusal closes. On the read side,
reading through a symlink is equivalent to reading whatever the user could already open by
that path directly, so refusing it defends nothing and only breaks the legitimate setup.
`Stat` follows the link and reports the target's mode, so a FIFO is still refused whether
reached directly or through a symlink, while a symlink to a regular file keeps working. The
post-open `file.Stat()` result is also checked for `IsRegular`, closing the `Stat`-then-`Open`
TOCTOU window the initial existence check cannot. `TestSymlinkedConfigPathStillReadable` and
`TestSymlinkToFifoConfigPathDoesNotHang` (`internal/config/fifo_read_test.go`) cover both
directions.

`InitFile` uses `Lstat` and refuses symlinks and every other non-regular destination even
with `force`. It writes a temporary file in the destination directory and atomically
renames it. New files are created `0600`; forced replacement of an existing regular file
preserves that file's permission bits. Migration copies also preserve the source mode.
Without `force`, an existing regular file is not replaced.

`Save` (used by `termp settings` and `termp setup`, both on `DefaultPath()`) writes through
a symlinked config to its target: when `Lstat` reports a symlink it resolves the path with
`filepath.EvalSymlinks` and does the temp-file-and-rename in the target's directory, so the
link survives and the target receives the save. Until #638 the rename replaced the link
itself with a regular file, silently detaching a dotfiles setup. This is the owner's
decision (#640), chosen over refusing like `InitFile`: the config path is the user's own,
so following their link grants nothing they could not already write, and refusing would
stop every symlinked user from saving. A link that cannot be resolved (a loop) returns a
`resolve symlinked config` error instead of replacing it. Unix coverage:
`TestSaveWritesThroughSymlinkedConfig` (`internal/config/save_symlink_unix_test.go`).

Two follow-ups are the owner's decision on #652. A **dangling** link (for example GNU Stow
linking a dotfiles file not yet created) makes `EvalSymlinks` fail with not-exist, so
`danglingTarget` reads the link, resolves only the target's parent, and Save creates the target there and keeps the link. A chain of links
ending in a missing file is followed to its end, so no link in it is replaced. A relative
target is joined to the link's *resolved* directory (`EvalSymlinks(Dir(link))`), because the
kernel resolves `..` from where the link really lives: joining it textually to the unresolved
path picked a different file when the config directory was itself a symlink (e.g.
`~/.config -> ~/dotfiles/config` with a Stow-style `../../store/config.toml` link), so Save
wrote a stray file and the save was silently lost (caught in #652 review). The target
text itself is never cleaned either (#656): it is joined raw, split with `filepath.Split`,
and only the raw directory is passed to `EvalSymlinks`, which walks it component by
component, so `..` fails on a missing directory and follows a symlinked one as the kernel
does. `filepath.Join`/`Dir` used to cancel `missing/..` as text, which made a link to
`missing/../config.toml` resolve to itself and recurse forever (Save hung), made
`missing/../other.toml` report success while the link stayed dangling, and sent
`sublink/../store/config.toml` to a stray file. If the
target's directory does not exist, Save fails with
`config <link> links to <target>, whose directory does not exist` and creates no
directories. A **read-only** target (Nix Home Manager's `/nix/store`) makes the temp-file
create in the target's directory fail; for a symlinked path that error is wrapped as
`config <link> links to <target>, which is not writable: ...` rather than naming only the
temp file, and Save never falls back to replacing the link. A non-symlinked path's errors
are unchanged. Coverage, all Unix-only: `TestSaveCreatesTargetOfDanglingSymlinkedConfig`,
`TestSaveCreatesTargetOfRelativeDanglingSymlink`,
`TestSaveRelativeDanglingSymlinkThroughSymlinkedDir`, `TestSaveFollowsDanglingSymlinkChain`, `TestSaveDanglingSymlinkMissingTargetDirFailsClearly`,
`TestSaveReadOnlySymlinkTargetFailsClearly` (skipped as root, which ignores the `0555`
directory mode), and for #656 `TestSaveDanglingSymlinkDotDotPastMissingDirToItselfFails`
(3s deadline via `saveWithin`), `TestSaveDanglingSymlinkDotDotPastMissingDirFails`,
`TestSaveDanglingSymlinkDotDotAfterSymlinkedDir`.

`Manager.Watch` matches that. The daemon watches `DefaultPath()` unresolved, and on Linux
inotify on the link's directory never sees a rename in the target's directory. So when the
path resolves (`EvalSymlinks`) to a file elsewhere, Watch also adds the target's directory
and accepts events named after either the link or the resolved target. Without this, the
write-through save stopped hot reload on Linux. (On main, the rename over the link had
fired an event there.) It also fixes the older Linux gap where editing the dotfiles file
directly never reloaded. If adding the target directory fails, that failure is reported on
the watcher-error channel and the link's directory is still watched, as before. `TestWatchReloadsAfterSaveThroughSymlinkedConfig` fails on Linux
without this change. It passes either way on macOS, so only the ubuntu CI job proves it.

Since #689, when the link **dangles** at the start of Watch (`EvalSymlinks` returns
not-exist), the target comes from `danglingTarget`, the same helper `Save` uses, so the
Save or editor that first creates the target reloads, and so do later edits. Before, only
the link's directory was watched and the daemon ignored the config until restart. A plain
missing config is not a link, so `danglingTarget` errors and only its own directory is
watched, as before. A target whose directory does not exist yet cannot be watched
(`Save` refuses that case too); the check below (#770) sees it once it is created.
`TestWatchReloadsAfterSaveThroughDanglingSymlink` (Unix-only) fails without this on macOS.

Since #732, Watch also accepts events named `<link's directory>/<target's base name>`. When
the config directory is reached through a symlink (`~/.config/termp -> ~/dotfiles/termp`, or
a linked parent) and `config.toml` links to a sibling, the two watched paths are one
directory. inotify then reports every event under the path added first, and so does kqueue
when the directory link's text is already the resolved path. Those names matched neither the
link nor the resolved target, so saves were ignored. If the directories really differ, an
unrelated file in the link's directory with the target's base name causes events that do not
concern the config; since #983 they do nothing (below). `TestWatchReloadsForEveryConfigLayout` (Unix-only) runs save by
rename, edit in place, and delete and recreate for each layout. Its root is canonical on
purpose, since macOS's `/var` link hides the bug.

Since #770, Watch also `Stat`s the config path every `configCheckInterval` (1 s), because
events miss a change of *which file* the path resolves to. On macOS, fsnotify's kqueue
backend opens the link's old target and never reports a name it has already seen, so a
replaced `config.toml` link gave no event; and on every OS a moved folder link or middle
link lies outside the watched directories. When the file's identity, modification time or
size differs from what the last reload read, the check reloads once.

Since #805 "what the last reload read" is `Manager.seen`, the settled snapshot itself, whose
`info` comes from the open descriptor just before the read. It is recorded by every reload,
whoever started it. Before, Watch remembered its own earlier `Stat`, so a link that moved
between that `Stat` and the read, and moved back before the next check, counted as loaded.

- A failed read (no permission, a lock, a pipe, a folder, too large) keeps its error in
  `seen`. While the file looks the same, the check tries the read again and reloads only if
  the outcome differs, so a `chmod` is noticed and a file that stays unreadable is reported
  once. This extra open happens only in that state; otherwise the check only looks at paths. A file
  that was read but is invalid is not read again until it changes.
- A reload that never settled leaves `seen` without file info, so the next check tries again. The loosening
  retry fires only once; if its read did not settle, the held change used to be lost.
- Since #898, time and size count only for a regular file. For a device, pipe, socket or folder, only
  another file (device and inode number) or another kind is a change: any program that writes to
  `/dev/null` changes its time, so a config linked there was reported again at almost every check, and
  a folder was whenever a file in it was added. Events report such time changes as well: on macOS
  when the link was made while Watch runs, on Windows when a file is added to a folder at the config
  path. They do nothing (next point). An explicit `Manager.Reload` still reports. `TestWatchReportsRefusedTargetOnce` (Unix-only) and `TestWatchReportsFolderOnce` (all
  OSes) cover it.
- Since #983 an event applies and reports a reload only if the path then leads to something else than
  the last reload read (`reload(true)`: another file or kind, another time or size of a file, other
  content or error). The event may be about a file the config no longer leads to. On macOS the library
  opens a `config.toml` link's target and keeps that watch, under the name `config.toml`, after
  something else replaced the link; on Linux and Windows the folder of the target the link had at the
  start stays watched. So any write to the former target, a dotfiles file as well as `/dev/null`,
  reloaded the new config, or reported its error again, for as long as Watch ran. The name cannot tell
  such an event apart on macOS, and removing the watch has the race described below for `Close`, so
  what the path leads to decides. Several events for one change, or for a config that stays missing,
  now give one report.
- The read and its settle wait still happen for every event. Skipping before them missed changes: a
  second event for one edit often settles while the next one is made, such as a `chmod`, which gives
  no event of its own that Watch acts on. The wait is also what keeps a fast writer to such a target
  from keeping the loop busy; a config that stays missing settles without one, so `reload(true)` adds
  it. The library's channel holds no events on macOS and Linux and 50 on Windows; the rest wait in the
  system, where macOS merges those of one file and Linux equal ones in a row. A long queue delays
  little, because each event looks at the path as it is then, and the check runs in between. A full
  queue (Linux, Windows) arrives as a watcher error, not as a reload.
  `TestWatchIgnoresFormerTarget`, `TestWatchReadsFileWithSameSizeAndTime`,
  `TestWatchReportsNextRefusedTargetFromEvent` and `TestWatchBrakesFormerTargetEvents` run on all OSes,
  `TestWatchBrakesPipeEvents` on Unix (Linux gives no events for writing to a pipe, so it proves
  something on macOS only) and `TestWatchBrakesFolderEvents` on Windows.

The fsnotify watcher is never closed or reopened while the daemon runs, on purpose:
fsnotify v1.10.1's kqueue `Close` can close a descriptor twice when it overlaps the handling
of a delete, which in a daemon could hit an unrelated file. So after a repoint the check, not
events, finds edits of the new file (within about 1 s). An edit of the old file may still
give an event through the old watch. If the link was replaced, that event does nothing (#983,
above). If the link was removed and nothing took its place, macOS keeps the last config only until
that event: the reload then finds the config missing and goes to the missing-file defaults, after
the hold if they show more. What a removed link should mean is an open owner question (#999).

Known limit, macOS: when the config link itself is replaced through a fresh temporary name each
time (link made under a new name, then renamed over `config.toml`), the library keeps up to one
file open per replacement until Watch ends. Measured: 773 to 911 files open after 1,000
replacements, 59 after 60 slow ones. Saving a linked config does not do this (flat at 12 over 1,000
saves of the target by fresh temporary name and rename), nor does a plain config file, nor a link
replaced through the same temporary name each time. How many replacements reach the daemon's limit
was not measured.

Since #806, Watch adds each folder through `addDir`. On macOS the library opens every entry of a
watched folder, following links and without a non-blocking flag. One link to a named pipe in it
(`config.toml` itself or any other) blocked `Add`, and so `Watch` and a daemon's start and stop,
forever; a link to a socket made `Add` fail. `config.toml -> /dev/zero` would have had it open
everything in `/dev`. So on macOS a folder holding a link to anything but a file or folder, or
holding a device, is not added, and the one-second check alone finds changes there: edits and
deletions (#859, below) apply up to about 1 s later than with events. This
lasts until Watch starts again. Linux (inotify) and Windows open only the folder, so nothing
changes there. Remaining gap: a link to a pipe created in an already watched folder still blocks
the library's own event goroutine on macOS; the check keeps working and stopping is not affected.
`TestWatchStartsOnNonRegularTarget` (Unix-only) covers a pipe, device, folder, socket and an
unrelated link to a pipe; the pipe and socket cases fail without this on macOS only.

Since #984 and #1013 an entry of a watched folder that the library cannot open does not make `addDir`
fail either. On macOS the library skips an entry it may not open or that is missing (a dangling
link), but returns the error for a link loop (`ELOOP`), a link whose path runs through a file
(`ENOTDIR`), a link with too long a name (`ENAMETOOLONG`) and a file that vanishes between its listing
of the folder and its look at the file (measured: about one start in three while a program kept saving
by rename). So Watch did not start: the daemon tried again every 30 s without logging and `termp watch`
never, also when the entry was an unrelated link next to a good config. For an entry, the library
fails only after it has started to watch the folder itself, so on these four errors `addDir` adds the
folder once more: that does nothing if the folder is watched, and fails again if the error was about
the folder (a loop there or above it, a file above it, a missing folder). A repaired config is noticed
from its event (about 30 ms). Entries listed after a bad link give no events of their own while the
link is there; the one-second check finds changes of a config among them (measured: at most 1.0 s for
an edit, 1.2 s for a deletion whose defaults hide more; changes that show more still wait for the hold).

A config folder that termp may not read (mode 000, or 0311, which allows opening the config but not
listing) is still an error on purpose, because there the library cannot open the folder and
watches nothing. Watch returns "permission denied", the daemon logs it once and its 30 s retry picks
up the repaired folder. With mode 000 the config cannot be read either, so presence is off. Do not ignore
permission errors in `addDir`. `termp watch` retries in the same way since #1066 (`cli.md`); before, it
tried once and kept its old view until it was started again. After Watch starts, the retry must call
`Reload`: Watch never loads what is there, and nothing reports a config that stays missing (#1093).

Linux and Windows never open the entries. `TestWatchStartsBesideBadLink` (all OSes) fails without this
on macOS only (a config linked through a file is not run on Windows, which takes it for a missing one); `TestAddDirWhileFilesVanish` and `TestWatchFailsWhenFolderIsUnreadable` run on macOS only;
`TestWatchFailsWhenFolderIsLinkLoop` is not for Windows, where the library watches the folder above.

Since #859 the check also notices a deleted config, on macOS only: events miss it in a folder
`addDir` skipped, once a pipe link created later blocks the library, and (in every folder) once the
config's folder was deleted and made again. Until then the last config, for example
`show_directory = true`, stayed in force. The check only starts a reload, so the settle and hold
rules are those of an event: defaults that hide more apply within about 1.3 s of the deletion,
defaults that show more within about 4.6 s, and a file that is back before the 300 ms settle ends
never shows the defaults.

A config that is merely not found is not a deleted one, because defaults can turn presence on. All
of this must hold, or the last config stays:

- The path still leads to `Manager.home`, the place the config had when Watch started (or at the
  first load after that). So removing a link keeps the config after any sequence of relinks.
- The last file read was at `home`, not where a repointed link led.
- The folder of `home` is the same folder as when the config was last seen there. A folder that was
  deleted, moved, replaced or unmounted is not.

How the last rule is checked (`sameFolder`): the check holds that folder open, takes the device and
inode number of what is at the path now, and compares them with those of the folder it holds. Two
simpler ways do not work:

- *A folder exists there.* A volume mounted on a folder leaves that folder behind, empty.
- *Same device and inode number, or creation time.* That tells the folder left behind apart, but not
  another volume mounted at the same place: it gets the freed device number, and the root folder of
  a volume has a fixed inode number. The creation time of the root is always 0 on FAT and ExFAT, and
  it is equal for two copies of one disk image, like everything else on them.

Asking the open folder for its numbers fails once its volume is gone, even if a copy of the same
image is mounted there. While it is open, no other folder gets its numbers, except on FAT: there a
deleted folder's number goes to the next folder made on the same volume, although the old one is still
open (#969; measured 750 of 750 times, and never on APFS, HFS+ or ExFAT; network and FUSE volumes were
not tested). So on FAT a config whose folder is deleted and made again before the next check counts as
deleted, and the defaults apply, after the hold if they show more. If anything fails, the
answer is "not the same", so the last config stays. The folder is opened with `O_EVTONLY`, as the
file-watching library does, so it does not keep a volume from being ejected; it is opened again at
every check that finds a config at `home`, and closed when the path leads elsewhere and when Watch
ends. `TestWatchHoldsOneFolder` (macOS) covers the flag and the closing.

Since #969 a config that is deleted right after it was loaded counts too, because **what the check
knows about a loaded file is taken before its content is read, never by looking for the file again
after the load**. Two things are recorded that way:

- Every read of the file notes where the path led (`fileSnapshot.place`), and a reload keeps it in
  `Manager.from`. If the file was moved to `home` after it was read, the check corrects that.
- When the check sees a changed file, it opens the folder, and sets `home` if there was none yet, before
  it starts the reload.

Until then only a check that found the loaded file still there recorded it, by its identity. A file
that was deleted between the load and that look was unknown, so its deletion was never noticed. The same
held for a file loaded by anything but the check, for example the hold's retry, and deleted before the
next check. `TestWatchNoticesConfigDeletedRightAfterLoad` (macOS) deletes the file inside the load, through the
constructor's `snapshot` argument.

Deletions that still go unnoticed where there are no events: deleting the whole config folder,
deleting the target after the link was removed or repointed, deleting a config that a link replaced
after Watch started, deleting a regular file that replaced the link, and deleting a config before any
check has seen one in its folder, which takes up to a second after the folder was replaced, its volume
was mounted again, or the first config since Watch started was created.

On Linux and Windows a missing config is left to events: the condition in Watch is what keeps the
check out, and only a run on those systems can notice if it is lost. The `TestFileDeleted*` tests
run the rule step by step and `TestSameFolderNeedsMoreThanNumbers` the folder comparison, all on
Unix only, because Windows does not let go of a folder that is open.
`TestWatchNoticesDeletedConfig` and `TestWatchKeepsConfigWhenFolderDisappears` run through Watch
on all OSes (cases with a link to `/dev/null` not on Windows);
`TestWatchIgnoresShortDisappearance` runs on Unix, and
`TestWatchKeepsConfigWhenLinkIsRemovedNextToDevice` and
`TestWatchNoticesDeletedConfigInRecreatedFolder` on macOS.
Tests that remove or rename the config itself, a link's target or the folder holding it under a running
Watch do it through `removeInUse` or `renameInUse` (`file_in_use_test.go`, #1003): `os.Open` on Windows
does not share deletion, so there the system refuses while Watch reads the file, and they retry for up to 2 s.

When the file vanishes while a loosening change of it is held, the reload keeps the last
config and drops the hold but keeps its snapshot (`firstSeen` zero), so later events for the
same disappearance do the same (#805). When the file is back it is loaded, with a fresh horizon
if it is still loosening. This also covers the hold armed at construction, where the "last
config" has presence off: deleting such a config within the hold leaves presence off until a
file exists again or the daemon restarts. A deletion with no hold in progress still leads to
the defaults, as below.

Apart from that macOS case, a path that does not `Stat` (missing, dangling, a link loop) is not a
change for the check. A vanished config is event-driven: where an event arrives, the reload yields the
missing-file defaults through the loosening horizon; where none does, the last config stays
until the path resolves again. That is so when the link itself is removed on macOS, and,
accepted on purpose, when the new target of a repointed link (or its folder) is removed: it
keeps what the user last chose instead of defaults that turn presence back on. Known gaps: a
file replaced by one with the same inode, time and size is not noticed; and the removed new
target behaves this way on Linux and Windows only when it lies outside the originally watched
folders (inside them its removal gives an event). `TestWatchFollowsRepointedConfig`,
`TestWatchKeepsConfigWhenRepointedTargetDisappears` and `TestWatchSurvivesSelfLinkedConfig`
run on all OSes; `TestWatchSurvivesConfigRepointedToFifo` is Unix-only. For #805,
`TestWatchLoadsFileRelinkedDuringReload` and `TestWatchKeepsConfigWhenFileVanishesDuringHold`
run on all OSes and `TestWatchLoadsConfigOnceReadable` is Unix-only. The first two control the
reads through the constructor's `snapshot` argument, which reloads use too since #805.

Until #573, `privacyPosture` covered only `enabled`, `show_directory`,
`directory_basename_only`, and the directory allowlist. `display.collection` and
`display.small_image` both publish a second running tool's name and icon
(`internal/presence/activity.go`), so both are privacy-relevant, but `Collection` never
reached `ResolvedTool` at all and `SmallImage` reached `ResolvedTool` without ever
reaching `postureFor`. A non-atomic writer that truncated a config to a prefix omitting
the `[display]` lines resolved both permissively (their defaults are `true`), and the
guard saw an identical posture and committed inside the ordinary settle budget instead of
paying the three-second horizon, exactly the "enumeration of one" defect this bug family
keeps regenerating. `ResolvedTool` now carries `Collection` (set from
`Config.Display.Collection`; there is no per-tool override for it), and `privacyPosture`/
`postureFor`/`postureLoosened` cover both fields (`false -> true` is the loosening
direction for each, since privacy means the setting is off). `TestPrivacyPostureCoversToolOverridePrivacyFields`
had misclassified `SmallImage` as "display-only ... does not affect what is disclosed";
that assertion was itself part of the bug and now lists `SmallImage` as privacy-relevant.
A new `TestPrivacyPostureCoversDisplayPrivacyFields` (`posture_display_test.go`) is the
`Display` counterpart to the existing `Privacy`/`ToolOverride` reflection tests, so a
future `Display` field cannot silently join neither list.

#591 found that this classification was already stale after #583 changed
`display.tool_name` from a rendering preference into a privacy gate that suppresses tool
identity from the activity name, details/state, both images, and other-tools collection.
`ResolvedTool.ToolName` already carried both the global value and any per-tool override,
but `postureFor` omitted it and both reflection tests still called it display-only. A
stable-looking truncated prefix could therefore restore the permissive default inside the
ordinary settle budget. `privacyPosture`, `postureFor`, and `postureLoosened` now treat
`false -> true` as loosening, and both the `Display` and `ToolOverride` classifications
call `ToolName` privacy-relevant. `TestHuntToolNameSurvivesTruncationStall`
(`posture_tool_name_test.go`) is the byte-for-byte #573-style regression. The #583 audit
found no second setting miss: `SmallImage` only gained `ToolName` as an additional gate
and was already covered by #573, while `Collection` was not changed by #583 and remains
covered.

#607 explicitly considered `display.elapsed_timer` and `display.buttons`. They deliberately
remain display-only because they disclose session timing and static button links,
respectively, not tool identity, which the owner does not consider privacy-affecting for
termp's purposes.

**Depends on / used by:** Uses BurntSushi TOML and the standard library. The CLI,
detector, presence mapping, TUI, registry construction, and update policy consume it.

**Open questions / TODO:** None currently.
