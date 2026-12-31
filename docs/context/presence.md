# presence (package `internal/presence`)

**Purpose:** Maps detector snapshots into Discord Rich Presence and pushes throttled
updates through one client-owning writer goroutine.

**Public surface:** `Client` abstracts login/activity/logout and `RichClient` implements
validated Discord IPC. `Probe(appID)` performs a login/logout reachability check.
`StatusProbe(ctx, appID)` adds status-specific cancellation and I/O bounds. `Activity`,
`Image`, `Button`, `DisplayOptions`, `ActivityFromDetection`, and `CollectionState` form
the mapping boundary. `Writer` owns reconnect, throttling, coalescing, clear, and replay,
and reports connection (`WithConnectionState`) and publication (`WithPublicationState`)
health through separate hooks. `Writer.Shown()` reports the activity Discord shows (#981, below).

**Key files:** `internal/presence/activity.go` defines payload mapping and privacy-aware
display options. `internal/presence/client.go` owns framing, handshake, deadlines, and
probes. `internal/presence/conn_unix.go` and `conn_windows.go` discover, validate, and
dial IPC endpoints. `internal/presence/writer.go` owns client lifecycle.

**Invariants / gotchas:** Directory display is off by default and callers pass only an
allowlisted display directory. Buttons are capped at two. One writer loop owns all
client calls and makes them one at a time; the default activity write throttle remains 15
seconds. Final rendered
details, state, and large/small image tooltip text are capped at 128 runes with an
ellipsis. One-rune optional values are omitted, and the mapper returns omission diagnostics
for callers to route through their verbose-gated debug logger, so mapped output is either
empty or 2–128 runes without writing to the global logger. The activity name has no
minimum. Opted-in directory or collection placement does not depend on tool-name display.

`options.ToolName = false` suppresses the tool's identity everywhere it leaves the
process, not only from `Details`/`State` (#564). `ActivityFromDetectionWithOmissions`
(`internal/presence/activity.go`) sets `activity.Name` to `AppName` ("Terminal Presence",
the product's own name) instead of `tool.DisplayName`, and leaves `LargeImage` fully zero
(`Key`, `URL`, `Text` all empty) instead of the tool's image and tooltip. `newSetActivityPayload`
omits the `assets` object entirely when both image values are empty, so Discord falls back
to the application's own registered icon; no new asset was needed. `SmallImage` is now
gated on `options.ToolName && options.SmallImage` (previously `SmallImage` alone), because
`detection.Others[0].DisplayName` is still another tool's name. Before this fix, only
`Details`/`State` were gated (#321) while `Name`, `LargeImage`, and `SmallImage` shipped
the tool's identity unconditionally or on a narrower gate; the guarding test asserted only
`Details`/`State` and so never caught it. Known residual, not fixed here: a user-authored
`details_format` or custom per-tool registry text can still spell out a tool name even with
`tool_name = false`; only the built-in identity fields (`Name`, image key/URL/text) are
covered by this gate.

The IPC boundary converts validated activity buttons directly to the wire payload's
field-compatible named type. It validates a per-field minimum for non-empty details,
state, and image tooltip text, along with the other bounded activity text, image values,
button labels/count, and absolute HTTP(S) URLs before encoding. The 2–128-character constraints
come from Discord's Social SDK references for
[`discordpp::Activity`](https://discord.com/developers/docs/social-sdk/classdiscordpp_1_1Activity.html)
and
[`discordpp::ActivityAssets`](https://discord.com/developers/docs/social-sdk/classdiscordpp_1_1ActivityAssets.html).
termp's IPC client is first-party (`client.go`, `conn_unix.go`, `conn_windows.go`,
`writer.go` — no third-party client dependency); a whole-payload rejection for violating
these constraints on classic IPC is inferred rather than observed. If classic IPC
returns code 4000, the writer currently classifies it as a permanent rejection for that
payload: it keeps the connection, does not schedule transport backoff or reapply the
payload, and attempts normally again when the desired activity changes. Transport,
timeout, and connection failures retain the existing reconnect backoff.

`SetActivity` accepts only the reply that echoes its own `nonce` (#836). Discord's
[RPC documentation](https://docs.discord.com/developers/topics/rpc) puts a nonce "in
responses to commands (not subscribed events)", including `ERROR` responses. `readReply`
(`client.go`) skips every other frame, for at most `maxReplyFrames` (16) frames and within
one `ioTimeout` deadline for the whole call; `maxPayload` still applies to each frame. If
our reply does not arrive (deadline, frame limit, malformed frame, other opcode), the
connection is dropped and the error is not permanent, so the writer reconnects through its
normal backoff and never blames the activity. Before this, one stray frame counted as the
reply, every later reply was off by one, and a late 4000 was pinned on the next, valid
activity. A fake peer in a test must therefore echo the nonce (`echoNonce`). `Login` still
reads exactly one frame: `READY` is sent immediately after connecting, and anything else
closes that connection, so a stray frame there cannot shift a later reply. Clear and logout
only close the connection and read no reply.

`Writer` reports the outcome of that permanent-rejection handling through
`WithPublicationState(func(error))`, separate from `WithConnectionState`: connection
health and "did the last publish actually land" are different facts, and a healthy
connection can coexist with a permanently rejected payload (issue #404 — Discord IPC can
accept the connection while rejecting every SET_ACTIVITY for it). The hook fires with the
rejection error on a permanent rejection, and with `nil` the moment either a later publish
succeeds or presence is cleared (nothing left to reject) — those are the only two things
that clear a reported rejection; it does not fire on every successful write (each periodic
reapply included), only on that rejected/not-rejected transition, so a caller persisting it
is not writing on every tick. `cmd/termp` persists this into the daemon state file and
`termp status` renders it as a `Published` line distinct from `Discord` (connection).

`SetActivity` calls `normalizeActivity` (in `activity.go`) before validating or building
the wire payload. It is the single choke point for Discord-facing text: it iterates
`activityTextFields`, the one enumeration of those fields (name, details, state, both
image keys, both image tooltip texts, and one entry per button label), and for each one
**sanitizes first and bounds second**. It copies the `Buttons` slice before touching
anything: `Activity` is passed by value but that slice shares its backing array with the
caller, and `Writer` holds a `desired` activity across ticks, so normalizing must not write
back into caller state. `validateActivity` iterates the same slice, so the
sanitize/bound rules and the validation rules cannot drift apart per field — that drift is
exactly what let #402 fix details/state while missing both image tooltips, and #422 fix
7 of 9 outbound fields while missing both image keys.

Sanitizing before validating means `validateActivity`'s length checks run against the same
bytes that reach Discord (#419, #422). Bounding *after* sanitizing is what makes those
checks hold by construction (#436): sanitization is not monotonically shortening in either
direction — `SanitizeSingleLine` expands each line break into the 3-rune `" ; "` separator
(a value bounded to exactly 128 runes measured 212 after sanitizing), and since #427
`Sanitize` can also return more text than it used to. A bound applied before sanitization
is therefore unreliable, so `normalizeActivity` (called from `SetActivity`) is the *only*
place bounding happens (#445). Consequences of bounding last: an over-long field is
truncated with an ellipsis and a field that sanitizes below the 2-rune minimum (or a
button label that sanitizes to nothing, which is dropped along with its button) is omitted
— instead of `validateActivity` rejecting the payload and publishing *nothing at all* for
that update, which was the user-visible defect. Structural errors the caller must fix, such
as more than two buttons or a non-HTTP(S) URL, are still hard validation failures.

`ActivityFromDetectionWithOmissions` (the detection→activity mapping in `activity.go`,
not the choke point) used to apply its own pre-sanitize bound with the same helper,
purely to produce `ActivityTextOmission` diagnostics before #443 existed. That bound ran
on the *raw* value, so it could truncate content the choke point would have kept whole
once sanitized, or add a false trailing ellipsis to a value that fit after sanitizing —
measured with a 200-rune directory basename of `x`+BEL pairs, the pre-bound produced a
66-rune result with a stray ellipsis where the choke point alone produces the correct
102-rune result with none. Worse, because the pre-bound checked the *raw* length, a value
long enough to clear the raw minimum but short enough to sanitize below it (e.g. an
`"x"` padded with two BEL characters) triggered no omission at all, silently disagreeing
with the choke point actually dropping the field. Fixed in #445: the mapping helper now
only computes the **sanitized** length to decide whether to report an omission — it no
longer truncates, so bounding happens exactly once, at the choke point, and the two
layers can no longer disagree about what "omitted" means. `ActivityFromDetection` (and
`ActivityFromDetectionWithOmissions`) can therefore return a field longer than Discord's
bound; only after `normalizeActivity` runs (as `SetActivity` always does, and
`PublishedActivity` does for the `termp watch` preview, #889) is the result
guaranteed bounded — callers that inspect a mapped `Activity` directly without normalizing
it first (as several tests now do) see the raw, unbounded value.

The verbose `presence push:` record (`logPush` in `writer.go`, used by the normal push and
by the push after a requested reconnect) prints the `details` and `state` of
`PublishedActivity`, so it holds the text that was sent (#904). Before, it printed the raw
activity: it could show a one-rune value that was dropped, and it could hold more of a
folder name than Discord ever received. The writer normalizes for this record only when
`WithDebugf` was given. The values are printed with `%q`, so the record is always one line.

After any wait on Discord the writer acts on the newest state it was handed, not the one it
started with (#975). `wait` (`writer.go`) runs each `Login` and `SetActivity` in a goroutine
and keeps receiving activities until the call returns, because the daemon hands them over on
an unbuffered channel: without that, one unread change would hold back the next one, such as
presence going off. `refresh` runs before connecting and before every `SetActivity`: a clear or
a stop drops the update, a newer activity takes its place in the same write. A clear is never
skipped, even when another activity follows it. If the state changed while `SetActivity`
itself was open, the payload has left and stays until the clear lands (at once after the call
returns) or the next allowed write; the writer then leaves out the `presence push:` or
`presence push failed:` record, which would name what the user just hid. A test that sends two
activities in a row must wait for the first publish, or the second one replaces it.

`Writer.Shown()` returns the activity Discord shows or is being sent, as the same pointer that was
handed to `RunActivities`, or nil (#981). It is an atomic pointer, because the daemon loop reads it
from another goroutine to decide whether a reload must clear presence (see [`cli.md`](cli.md)). The
writer sets it just before each `SetActivity` call, puts the previous value back when the call
fails, and empties it at every disconnect: a clear, a failed write that drops the connection, a
requested reconnect, and shutdown. So after a permanent rejection it is the activity before the
rejected one, which Discord still shows, and it can be older than the last activity handed over
while the write spacing holds that one back. It follows what the writer knows: when Discord closes
the connection, it stays set until the next write fails. `TestWriterShown` covers the put-back and
the emptying.

Residual, stated plainly: the two URL fields (`Image.URL`, `Button.URL`) are the one part
of the outbound payload `normalizeActivity` does not sanitize or bound. That is deliberate
— sanitizing a URL would corrupt it — so config-load validation is the *only* defence for
these two fields, and it must do two independent jobs: bound their length (`registry.
ValidateCustomTool` / `ValidateButtons`, 256 and 512 runes; safe because URLs are never
mutated outbound, so length cannot change after that check runs) and reject the same
control/C1/bidi rune classes the text fields reject. Until #444, `registry.ValidateHTTPURL`
only did the former: it was `url.ParseRequestURI` plus a host/scheme check, which rejects
raw ASCII control bytes as a side effect of URI parsing but accepts a C1 control (e.g.
U+0085 NEL) or a Unicode bidi override (e.g. U+202E RIGHT-TO-LEFT OVERRIDE) outright, and
those reached the wire unchanged in both an image URL and a button URL — link-target
spoofing on the user's Discord profile. `ValidateHTTPURL` now also calls the same
`firstDisallowedRune` (`terminaltext.IsControlOrBidi`) check `display_name`, `image_key`,
and button labels already used, and rejects rather than strips: silently rewriting a URL is
worse than refusing it. `validateActivity`'s own image-URL check (`internal/presence/
activity.go`) used to keep a second, independent `url.ParseRequestURI` copy that had the
identical hole; it now calls `registry.ValidateHTTPURL` directly instead of maintaining a
second copy that can drift. If a URL ever becomes runtime-derived, or anything starts
rewriting it, the length-safety half of this guarantee is gone and needs a bound of its
own — the rune-rejection half does not depend on that assumption.

`newSetActivityPayload` itself does no sanitizing or bounding — it is a plain copy of an
already-normalized `Activity`. Two generic walks of the marshaled JSON are the regression
backstops if a future field bypasses `normalizeActivity`:
`TestSetActivityWireHasNoRawControlOrBidiRunes` (no control/bidi runes on any string leaf)
and `TestSetActivityWireStringsAreBounded` (every string leaf is within a registered
bound, and an unregistered wire key is itself a failure, so a newly added field cannot pass
silently). `registry.ValidateCustomTool` and `ValidateButtons`
add a second, independent guard at config load for `display_name`, `image_key`, and
button labels, rejecting control characters outright so the user sees an actionable
error. `details` and `state` have **no** config-load guard — they are built at runtime
from directory names via `DirectoryDisplay`, not from static config — so `normalizeActivity`
is their only sanitization on any path; it is not merely defense-in-depth for those two
fields. Whether Discord itself rejects or mis-renders unsanitized bytes was never verified
before this fix (no live-Discord testing in this harness); the defect was that unsanitized
bytes left the process, not a confirmed Discord-side failure mode.

Directory path reduction is centralized in `DirectoryDisplay`: basename-only mode returns
one component and expanded mode returns at most the final two. Presence adds the folder
emoji separately so non-payload consumers can reuse the same privacy boundary.

`DirectoryDisplay(cwd, home string, basenameOnly bool)` takes the resolved home directory
as an explicit parameter and never calls `os.UserHomeDir()` itself, so it stays a pure,
directly-unit-testable function (`TestDirectoryDisplayHomeRedaction` in
`activity_test.go`; a Windows-backslash variant lives in the `//go:build windows`-gated
`activity_windows_test.go`, compiled/vetted only via `GOOS=windows` cross-compilation, not
run on real Windows hardware here). This closes a privacy leak: `filepath.Base($HOME)` is
normally the OS login name — on macOS that is usually the user's real name — so a cwd of
exactly `$HOME` (the default-posture leak) or any project directly under `$HOME` in
two-segment mode (`~/myproject` → `<account name>/myproject`) previously published that
name to Discord even though the user only opted into "show my folder name," not "show my
legal name," defeating a pseudonymous Discord handle. The fix compares cleaned, whole full paths through
`homePathsEqual` (never a basename-only or prefix comparison, which would wrongly match a
sibling like `/Users/alice2`), so a cwd equal to home renders as `~`, and in two-segment
mode a parent equal to home renders as `~/name`; a grandchild of home (`~/a/b`) is
unaffected because its parent is not home. An empty, unresolvable, or non-matching `home`
value falls back to the pre-existing basename behavior rather than panicking or emitting an
empty string, so callers must not ask for a directory when home is unknown.
`DisplayOptions.Home` carries this value into
`ActivityFromDetectionWithOmissions`/`directoryState`; `cmd/termp/main.go`'s
`displayPaths()` (used by both `buildActivity` and `debugDetectionDirectory`) is the one
production boundary that resolves home, see [`cli.md`](cli.md) (#734). No test asserted the leaking
behavior before this change: `DirectoryDisplay` had no direct unit test, and the existing
indirect coverage via `ActivityFromDetection` never used a cwd equal to a home directory.

**Case handling in the home comparison is per build platform.** The first cut of the fix
compared exactly (case-sensitively), and its Windows test *asserted* that
`C:\Users\Alice` with home `C:\Users\alice` should publish `Alice`. That assertion
encoded the leak: APFS/HFS+ (macOS) and NTFS (Windows) are case-insensitive, so those are
the same directory, and any casing difference between the detected cwd and
`os.UserHomeDir()` made the home check miss and published the account name after all.
`homePathsEqualOn(goos, a, b)` (in `activity.go`, the same GOOS-injected shape as
`update.isDirectChildOf`) now folds case with `strings.EqualFold` when `goos` is `darwin`
or `windows` and matches exactly everywhere else, because `/home/Alice` and `/home/alice`
really are different directories on Linux and folding them would render another user's
directory as `~`. Nothing but this one home comparison is folded. The decision is by
platform, not by probing the volume, because `DirectoryDisplay` must stay pure (no stat,
no `os.SameFile`); the accepted residual is that a case-sensitive volume on macOS, or a
case-insensitive mount on Linux, is not detected. On macOS/Windows that residual can only
over-hide (a differently-cased non-home directory renders as `~`), never reveal the
account name, so it is strictly better than the exact-only behavior it replaces. Known
`EqualFold`-vs-filesystem table disagreements are confined to exotic non-ASCII case pairs
(e.g. U+212A KELVIN SIGN) and NFC/NFD normalization is not handled; both are documented on
the helper. Tests: `TestHomePathsEqualOn` (`activity_test.go`) pins the decision for
`darwin`, `windows`, `linux`, `freebsd`, and an unknown GOOS on one host, including
sibling-prefix and drive-letter-case rows; the integrated `DirectoryDisplay` casing rows
live in `//go:build`-gated `activity_darwin_test.go` (runs here),
`activity_linux_test.go` and `activity_windows_test.go` (compiled/vetted via `GOOS=linux`
/ `GOOS=windows` cross-compilation only; executed for real only by the ubuntu and windows
CI jobs). The platform-independent rows stay in `TestDirectoryDisplayHomeRedaction`.

`StatusProbe` checks cancellation before work and threads its context through discovery
and dialing. A watcher goroutine forces a read/write deadline to `time.Now()` when the
context ends so frame I/O unblocks promptly. The status-only `statusIOTimeout` remains
2 seconds; the daemon/client default remains 5 seconds, and Unix discovery retains its
separate 2-second aggregate dial budget.

Unix discovery tries an absolute `DISCORD_IPC_PATH`, deterministic runtime locations,
known Snap/Flatpak locations, then a deduplicated one-level glob. Candidates must pass
directory, ownership, socket-type, replacement, and peer-credential checks. Windows
validates the named-pipe peer.

`validatePipePeerWithLookups` (`peer_credentials_windows.go`) opens the named-pipe server
process exactly once and passes that single handle to both the SID check and the
image-name check. Before #572, each check called `openNamedPipeServerProcess` (which
itself calls `GetNamedPipeServerProcessId` then `OpenProcess`) independently, so the two
checks could resolve to different processes if the server exited and Windows reused its
PID between the two opens: the image-name check could then validate a process the SID
check never approved. The SID check remains the actual trust boundary and the image-name
check remains deliberately fail-open on lookup failure (`peer_image_logic.go`,
`verifyDiscordServerImage`, pinned by `TestVerifyDiscordServerImage`); the fix only changes
handle lifetime, not either check's semantics, and halves the syscalls as a side effect.
Windows-only file; verified with `GOOS=windows go build`/`go vet` only, unverified on real
Windows hardware.

`DISCORD_IPC_PATH` is authoritative, on both Unix and Windows: when set, only its own
candidates are tried. A relative override is a hard error (`ErrDiscordIPCOverrideInvalid`),
and a set-but-unconnectable override returns `ErrDiscordIPCNotFound`/`ErrDiscordIPCUnreachable`
naming the override in the error text; the default candidate directories and glob search are
never consulted in either failure case, so a broken override cannot silently fall through to a
real running Discord instance.

On Unix, an override that names a directory expands to `<dir>/discord-ipc-0..9`. That check
uses `os.Stat`, so a symlink to a directory (including macOS `/tmp`) expands too (#699). It
only chooses which paths to try. An override that is itself a symlink to a socket stays a
single candidate and is refused by the validator below, and every expanded path goes through
the same directory, ownership, socket-type, replacement and peer checks
(`TestDialDiscordIPCOverrideSymlinkedDirectory`).

The Unix socket-candidate validator resolves the candidate's parent directory through
`filepath.EvalSymlinks` before inspecting it (macOS ships `/tmp` as a symlink to
`/private/tmp`, so a literal `lstat` of the parent would see a symlink, not a directory, and
reject every `/tmp` candidate as an error instead of treating it as merely absent — including
the sticky-global-`/tmp` carve-out, which is compared against the resolved path). The socket
path itself is still `lstat`-ed, never `stat`-ed, inside the resolved directory, so a symlinked
socket planted by another user is still refused.

Every failed Unix candidate is classified for whether it is *evidence a Discord IPC
endpoint exists*. That per-candidate boolean is OR-ed into `endpointFound`, which is the
only thing that selects `ErrDiscordIPCUnreachable` over `ErrDiscordIPCNotFound` — i.e. it
decides whether `termp status` says "connection failed (Discord is running but
unreachable)" or "not running". Before #468 every failure on a path that existed counted
as an endpoint, so a leftover socket file or a plain file named `discord-ipc-N` made
`status` claim Discord was running. The classification is now (`validationErrorProvesEndpoint`
and `dialErrorProvesEndpoint`, both in `conn_unix.go`):

**Not an endpoint → `ErrDiscordIPCNotFound` → "not running":**

- the path does not exist (`os.ErrNotExist`, including a parent directory that does not
  exist), or it vanished between the `lstat` and the `connect`;
- the path exists but is not a Unix socket (`errIPCCandidateNotSocket` — a regular file or
  a directory named `discord-ipc-N`): nothing at that path could be Discord;
- `connect(2)` returned `ECONNREFUSED`: on a Unix socket that positively establishes that
  the inode exists and no process holds a listening socket bound to it. This is the state a
  crashed or SIGKILLed Discord demonstrably leaves behind (reproduced in #468). Whether a
  *clean* Discord quit also leaves the socket behind is **not established** — it has never
  been observed on real Linux hardware here — so do not repeat that as fact.

**Still an endpoint → `ErrDiscordIPCUnreachable` → "running but unreachable":**

- the socket is owned by another UID (`errIPCCandidateForeignOwner`). Someone's Discord
  genuinely is running; this user just cannot use it, and downgrading it to "not running"
  would mask the effective-UID gate from #450;
- `connect(2)` failed for any other reason — deadline exceeded, `EACCES`/`EPERM`, an
  unrecognised errno — none of which rule out a live listener;
- the connect *succeeded* and `validateConnectedSocket` then rejected the peer. A completed
  connect proves a listener held the socket whatever the post-connect check found, so that
  branch claims an endpoint unconditionally;
- any other validation failure (parent-directory resolution, `lstat`, world-writable parent,
  undeterminable owner). These establish nothing either way; they are kept as endpoints
  because that is the conservative reading — it never asserts an absence the probe failed to
  observe — and the underlying failure is reproduced verbatim in the aggregated error text.
  It does overstate slightly in the other direction ("running but unreachable" when the probe
  only established "could not tell"); routing those to a third indeterminate sentinel is the
  known follow-up, deliberately out of scope for #468.

The two candidate-rejection sentinels exist so this classification uses `errors.Is` rather
than matching message bytes, which vary by platform and path. Windows is not affected by
#468: a named pipe cannot go stale (the name disappears when the server drops its last
handle), the pipe path cannot hold a non-pipe object, and `discordIPCPipeExists` maps
`ERROR_FILE_NOT_FOUND`/`ERROR_PATH_NOT_FOUND` to not-found while treating every other
result as an endpoint — the same conservative default Unix now uses. (Verified by reading
and cross-compiling only; no Windows execution was available.)

`discordIPCPipeExists` calls `WaitNamedPipeW` with `nTimeOut=1` (ms), not `0`: `0` is
`NMPWAIT_USE_DEFAULT_WAIT`, which waits up to the *server's* configured default timeout
(not an immediate poll) when the pipe is momentarily busy, so the probe could block instead
of returning quickly (#503). It also returns `false`, not `true`, when
`windows.UTF16PtrFromString(path)` fails to encode the path (e.g. an embedded NUL from an
untrusted `DISCORD_IPC_PATH` override): an unencodable string can never name a real pipe,
so it is definitively not an endpoint rather than the conservative "treat as present"
default used for genuinely indeterminate `WaitNamedPipeW` outcomes. Covered by
`TestDiscordIPCPipeExistsRejectsUnencodablePath` and
`TestDiscordIPCPipeExistsMissingPipe` in `conn_windows_test.go` (compiled and unit-tested
via `GOOS=windows go build`/`go vet` only; runtime behavior against a real Discord pipe is
unverified here — deferred to the Windows tester).

Unix IPC socket fixtures use `newIsolatedIPCSocket`, which binds a short
`/tmp/termp-ipc-*/s/discord-ipc-0` path, verifies the bound socket and path-length margin,
and cleans up the listener and directory. The extra `s` directory is required: production
discovery always globs `/tmp/*/discord-ipc-*`, so a fixture directly below its temporary
directory is visible to unrelated concurrent test processes. Tests that need to prove
fallback discovery point the fallback environment variables at the outer temporary
directory, whose one-level glob still reaches the nested socket without exposing it through
the global `/tmp` glob (#431).

The end-to-end scan table (`TestDialDiscordIPCScanClassification`) asserted only negative
outcomes, so it could have passed vacuously: a scan that stopped reaching its fixtures
entirely would still report not-found for all three rows. Mutating `dialDiscordIPC` to drop
`XDG_RUNTIME_DIR` from `envNames` left every row green. It now carries a live-socket
positive control, and `TestDialDiscordIPCScanEnvSources` pins live discovery through each
base-directory environment variable (`XDG_RUNTIME_DIR`, `TMPDIR`, `TMP`, `TEMP`)
*independently* — one set, the other three cleared — so dropping any single name from
`envNames` fails exactly one subtest. Earlier tests set all four to the same decoy and so
could not tell them apart. The fixture helpers assert the listener bound *and* accepted a
connection before anything is measured; a silently failed bind would make the positive
control as vacuous as the hole it closes.

Writer tests on `fakeWriteClock` must call `waitForTimerCount` before `Advance`: the fake
clock only fires timers that already exist. The writer arms its retry timer after `Logout`
and the connection hook, and its reapply timer after `SetActivity`, so seeing those calls
does not mean the timer is armed (#757). The real clock cannot miss either, because
`time.NewTimer` counts from when it is created.

**Depends on / used by:** Consumes `internal/detector` and `internal/registry`; used by
the daemon, status command, and TUI activity rendering.

**Open questions / TODO:** None currently.
