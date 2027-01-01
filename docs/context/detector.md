# detector (package `internal/detector`)

**Purpose:** Scans processes, matches their identity through the registry, evaluates
terminal presence, and selects a featured tool plus other present tools.

**Public surface:** `Process`, `ProcessLister`, identity/enrichment interfaces, `Config`,
`Detector`, `Selector`, `FeaturedTool`, and `Detection` form the scan/selection boundary.
`NewGopsutilLister` is production process input. `ActiveDetectionWithPresence` provides a
one-shot snapshot with real presence eligibility and episode anchors; the plain
`ActiveDetection` free function and `(*Detector).ActiveDetection` method were deleted
(#568): both called `Select` with a nil enricher, so `Process.Owned` was never set from a
real scan and both always returned `Detection{None: true}` against real process data (0 of
1074 real processes came back `Owned=true`). Nothing outside tests referenced either
helper. `EpisodeStore` and its load/save helpers persist elapsed-session anchors.

**Key files:** `internal/detector/detector.go` owns scan/debounce/selection and debug
reporting. `gopsutil.go` preserves structured argv and enriches selected identities;
`gopsutil_identity_darwin.go` lists identities from one retained `kern.proc.all` snapshot,
while `gopsutil_identity_other.go` keeps the gopsutil listing path on Linux and Windows.
`tty_*.go` and `idle_cpu_*.go` own platform presence. `episode.go` owns persistence.
`known_exe.go` remembers executable paths between scans.

**Invariants / gotchas:** Registry matching is restricted to process identity:
name/executable/argv0 and recognized runtime entrypoints. Catalog regexes never inspect
later arguments; exclusions see identity plus only the immediate subcommand.

Every matched candidate must be affirmatively proven to belong to the current effective
user before it can be considered for either the featured tool or the `Others` collection
(#450: a shared-host process with a resolved controlling terminal previously had no
ownership check at all and could be featured on another user's Discord profile). `Process`
carries an `Owned bool` that defaults to `false`; `presenceProcessEnricher.enrich`
(`tty.go`) resolves it via an `OwnerResolver` (`unixOwnerResolver` compares gopsutil's
effective UID via `Uids()` to `os.Geteuid()`; `windowsOwnerResolver` compares process
token-owner SIDs via `OpenProcessToken`/`GetTokenUser`, since gopsutil does not implement
`Uids()` on Windows) independently of TTY resolution, so it still gates a process with no
terminal information at all. `SelectWithEnricher` checks `!proc.Owned` immediately after
enrichment and before either `presenceEligible` or `inactiveCollectionEligible` run — this
is the single choke point both selection paths pass through, so a future third selection
path inherits the filter by construction rather than needing its own check. Any resolver
error (permission denied, pid exited mid-scan, platform unsupported) fails closed: the
process stays excluded rather than defaulting to included. This is the opposite default
from `TTYState`'s documented "unknown fails open" — deliberate, since ownership is a
security boundary rather than a presence/UX signal, and losing a detection is preferable
to leaking a foreign user's tool identity and elapsed timer onto the caller's Discord.
Verified: Unix path (effective-UID comparison, fail-closed-on-lookup-failure, and the
Selector-level exclusion/inclusion contract) has real unit coverage exercised on this
machine (`owner_unix_test.go`, `detector_test.go`). The Windows token-SID path
cross-compiles and vets (`GOOS=windows go build|vet`) but has **not** been executed on
Windows hardware; treat it as implemented-but-unverified until a Windows run confirms it.
The original cross-user leak was reasoned from the code path, not reproduced with a real
second OS user account (no multi-user box was available); the reproduction that *was*
done is a direct unit-level demonstration that pre-fix `SelectWithEnricher` accepted and
even featured a `Process{Owned: false}` candidate over an owned one (see
`TestSelectorExcludesForeignOwnedProcess` / `TestSelectorExcludesProcessWhenOwnerLookupFails`,
confirmed failing against the pre-fix selector before the gate was added).

Darwin identity listing applies the same effective-UID rule early (#594), directly from
each `KinfoProc.Eproc.Ucred.Uid` returned by one
`unix.SysctlKinfoProcSlice("kern.proc.all")`, before any per-process argv or executable
lookup. This is only a prefilter: the authoritative `unixOwnerResolver.Owned` call above
remains in its original enrichment choke point and still fails closed. Processes retained
by the prefilter pay one `CmdlineSlice` and one `Exe` call; `p_comm`, pid, and millisecond
creation time come from the bulk record. Linux and Windows retain the prior gopsutil
listing implementation. The Darwin path deliberately replicates gopsutil v4.26.6's
`Name` rule (a `p_comm` of at least 15 bytes is extended with the basename of argv0), and
its call site flags that a future gopsutil upgrade can drift. Live-host tests re-check
every dropped process with the real owner resolver, compare all identity fields for pids
present in both listings, and hold adversarial long, exactly-15-byte, quoted-argv, and
Unicode/emoji-named helper processes alive across both snapshots. A process whose
effective UID changes from foreign to owned during one scan can be dropped one scan
earlier than under the old per-process reads; this follows the existing fail-closed
direction and self-heals on the next scan. launchd starts a user's agents this way, so the
owner re-check reads a process that became owned once more and fails only if the prefilter
would still drop it (#1077). The scan and that test share the condition,
`darwinUIDPrefilterDrops`. One test checks on a made-up record that it reads the effective uid,
not the real or saved one, and another that the listing leaves out pid 1 (#1086).

Ownership is resolved unconditionally in `enrich` (never skipped, never reordered after
TTY), but once it is known to be `false` the enricher now returns immediately (#566):
before this, TTY resolution, the tmux query, and the atime stat always ran for every
candidate even though the ownership gate discards the result. On Unix that meant stat-ing
another user's TTY device per foreign candidate per scan; on Windows
`windowsTTYResolver.Resolve` spawns a child `termp.exe` per foreign matched PID per scan.
`process.Name`, `Argv0`, and the flattened `Cmdline` are bounded to `maxIdentityFieldBytes`
(4 KiB, rune-safe) in `processIdentity` before they ever reach `registry.MatchProcess`
(#565): matching only ever inspects identity plus the immediate subcommand, so an
attacker-controlled multi-MiB `argv` (measured at ~360ns/byte in the matcher) can no longer
push a scan past the interval. The structured `Argv` slice remains intact for non-matching
consumers; for matching, the registry bounds argv0, the recognized interpreter entrypoint,
and the immediate subcommand with the same shared rune-safe helper before any normalization
or regex work (#603).

PID reuse between identity capture (`ListIdentities`), enrichment (`Enrich`), and ownership
(`OwnerResolver.Owned`) is mitigated, not eliminated (#569, plausible-not-confirmed): each
is an independent `psprocess.NewProcess(pid)` lookup, so a foreign process that exits and
whose pid is immediately recycled to one of the user's own tools could otherwise mix a
foreign identity (name/argv) with the new process's cwd and ownership. `processIdentity`
now also captures `CreateTime`; `OwnerResolver.Owned(pid, createTime)` takes that captured
value and fails closed on a mismatch, and `gopsutil.go`'s `enrichVerifyingInstance` discards
freshly read enrichment fields (keeping the original identity) rather than merging in data
read from a different process instance. A zero `createTime` skips the check rather than
failing (used when identity capture itself couldn't read it).

Linux appends ` (deleted)` to `/proc/<pid>/exe` once a running program's file is replaced or removed,
as a package upgrade does, and gopsutil returns that text. Path rules and excludes end in `$`, so
Amp or a path-matched custom tool left Discord and the crush shell appeared as Crush (#1017).
`startedExe` (`gopsutil.go`) removes one marker as `Exe` enters termp, on Linux only, and only if no
file has the marked name: a real `tool (deleted)` keeps its name. Only a marked path pays for that
`Lstat`, about 0.5 microseconds. Limit: if both `tool` was deleted and a file `tool (deleted)` exists,
the marker stays. `gopsutil_exe_linux_test.go` runs the real lister over a fake `/proc` (`HOST_PROC`).

Linux marks `/proc/<pid>/cwd` the same way when the working directory is deleted, also if a new folder
has since taken its name. termp then published `proj (deleted)`, and for a home folder that was made
again the account name instead of `~`; an allowlist entry for that folder stopped matching (#1023).
`enrichProcess`, the one place `Cwd` is read, passes it through `startedExe` too, so the directory is
still shown as before and nothing is sent to Discord. While the home folder is missing, no directory
is shown, as for any unresolvable home. Shared limit: the `Lstat` can block a scan if a marked path is
on a dead network mount. `gopsutil_cwd_linux_test.go` covers the lister, and `cmd/termp/deleted_cwd_linux_test.go`
follows the marker from a fake `/proc` to the Discord client.

An upgrade can also change the path itself (#1033). npm renames a package folder to a hidden one
(`cli` to `.cli-kGEO4K7y`), and macOS reports no path at all once the file is deleted. Amp, Grok Build and
custom tools matched only by a path left Discord, and a program excluded by its path (the crush shell,
gravityblast/fresh) appeared as the wrong tool. `knownExecutables` (`known_exe.go`), used by
`Detector.run` on every scan, puts the remembered path back before matching. It never skips a read. The rule:
- *Same program:* same pid, known creation time, name, argv0, command line and arguments. `exec` keeps the
  first two and changes the others, so the new program is seen in the same scan.
- *When:* only if the fresh path is empty, or is the remembered one with one or more folders under npm's
  hidden name. Any other path is taken and remembered, because a launcher can exec the real tool under the
  same name and arguments, as rustup's proxies do. "Always the first path" would hide that tool for good.
- *Kept:* a path and a hash per running process, about 50 to 100 bytes, rebuilt every scan. The match itself
  is not kept, so a reload that disables or excludes the tool applies at once.

Limits: a process first seen after the change is matched on what the system says then, so on macOS a daemon
started after the upgrade does not know Amp. `termp status` and `watch --once` scan once and have the same
limit even while the daemon still shows the tool. Another updater that renames the running file to some other
name is not covered, nor a program that rewrites its title after its path is lost. Windows is left out: it
does not delete the file of a running program, and no path change has been seen there.
`known_exe_test.go` covers the rule, and `cmd/termp/npm_upgrade_test.go` the daemon loop.

Presence and featured eligibility differ on Windows. Losing foreground starts
the terminal idle clock; the window's last foreground time is retained across
scans, and `idle_clear_timeout` controls the resulting grace period. While the
window is focused, recent process CPU activity is sufficient for featured
eligibility even without recent system input. While it is unfocused, CPU
activity only corroborates the retained focus clock and cannot extend the
grace period. A matched process that is still attached to a resolved terminal
remains eligible for `Others`, however, because an unfocused terminal window
is still a legitimate member of the running collection. Processes with a
definitive lack of a terminal and detached tmux processes are excluded from
both sets.

On macOS and Linux, collection membership continues to use the same terminal
activity eligibility as featured selection. When a resolved terminal has no
trustworthy atime (including Linux devpts mounted with the usual `relatime`),
recent per-process CPU activity is used as the idle signal. CPU observations
carry sampling availability separately from the sampled total; failed samples
fail open instead of treating a silent zero as inactivity. Aggregate recent
activity includes available per-process deltas and skips unavailable siblings
(#517, #526); when every sample is unavailable, aggregate activity is zero.
Recovery establishes a fresh per-process baseline. Process observations are keyed
by PID and creation time, so starts, exits, and PID reuse cannot mix unrelated
cumulative CPU totals.

Which mount decides that trust on Linux (#882): `coveringDevptsMount` picks the active
mount for the device path from `/proc/mounts` across all filesystem types, and only then
asks whether it is `devpts`. The longest mount point that covers the path (whole
components) wins; among mounts at the same point the last line wins, because a later mount
there hides the earlier one. When the active mount is not `devpts`, or its policy is not
trustworthy, `Atime` returns an error, `AtimeKnown` stays false and the CPU signal above
decides, failing open without a CPU sample. An unreadable or malformed table withholds
atime for every terminal in the same way.
Mount lines are split on the single ASCII space the kernel writes between fields (#948).
The kernel escapes space, tab, newline and backslash in names (and `#` in the source and
type), so any other whitespace, such as U+00A0, is part of a name and cannot forge a field.
An empty source is legal and leaves a leading space. An empty mount point, type or options
field, or a literal tab, is malformed. More than six fields is not: 9p options on WSL2 can
hold a raw space, and everything the check reads comes before them.
Known limit: a mount added later at a shorter path (`tmpfs` over `/dev` after `/dev/pts`)
hides `/dev/pts` in the kernel, but the hidden `devpts` is still returned. Line order
cannot settle it, since RHEL-style systems list the real `/` after `/dev/pts` and hide
nothing. `/proc/self/mountinfo` parent ids could. The limit fails towards trusting, but it
is close to unreachable: the resolver only reports devices it finds under `/dev` in its
own namespace, and a hidden `/dev/pts` has none unless someone creates nodes in the new
mount. Mounting `devpts` again after it adds a later line, which wins as it should.

The selector keeps a negative match memo (#670): identities that matched no tool on the
previous scan skip `registry.MatchProcess` on the next one. `noMatchKey` holds every input
the matcher reads: `Name`, `Exe`, `Argv0` and `Cmdline` as given, plus the first
`registry.MaxMatchArgs` (8) argv entries (each bounded with `registry.BoundIdentityField`,
as the matcher bounds them) and how many of those exist, because an empty argv switches
the matcher to `Cmdline` parsing and finding the entrypoint depends on the argv length.
The matcher steps over runtime flags to reach the script (#676), so the key uses its own
read limit. The later entries, and what bounding cuts from the first ones, change a match
only through `registry.HasArguments`: a title-rewriting process has no non-empty argument
(`splitProcessTitle`), so the key holds that fact too (#837). `Exe` is left unbounded on purpose:
`processIdentity` does not bound it, so the matcher sees all of it. The memo is rebuilt
every scan from the keys seen (never larger than the live process set) and dropped on
`Selector.Reconfigure`, so any registry or config reload rematches everything. Matched
processes, including disabled tools, still take the full path every scan. Tests count
matcher calls through the package-level `matchProcess` seam (`no_match_memo_test.go`); the
equivalence test clears `noMatch` before every scan of a second selector and compares
detections across an exclude flip and a reload. `no_match_key_test.go` pins the key itself
(#672): identities sharing a `noMatchKey` must get the same `MatchProcess` answer, and the
`python -m <tool> <subcommand>`, empty-argv `Cmdline` and argv-length forms that answer
differently must get different keys. `TestNoMatchKeyDecidesTheMatch` checks the same rule over
about 53,000 generated identities, including whitespace-only arguments and Bun flags with an attached
value, and fails if any input leaves the key. If the matcher starts to read something new, add it
to the key and to that generator.
The memo outlives the scan, so a field in a key must not share memory with the full command
line. `BoundIdentityField` copies a field it truncates (#730) but returns a short one as it is.
On macOS the `Name` of a process whose kernel name has 15 bytes or more is a slice of the whole
`argv[0]`, so `newNoMatchKey` copies `Name` (#832). No other field in the key is cut from a longer
string: `Argv0`, `Exe` and each `Argv` entry are separate strings. Copying in
`BoundIdentityField` instead would add about 4,000 allocations to a scan of 500 processes, not 500.
`identity_retention_test.go` measures both cases with real processes on macOS and Linux
(gopsutil already copies the name on Linux).

The published tools are the exception: a `Detection` keeps, in memory, what each of them was matched
from (name, executable path, `argv[0]`, the bounded command line and all arguments) and its working
folder, for `Under` (#981). The detector and the daemon loop keep a detection until the next one
replaces it. The loop also keeps the detection of the tool Discord still shows, for its reload check
(see [`cli.md`](cli.md)). When the last tool quits or presence goes off, an empty detection takes the
place of the last one, and the loop drops the kept ones with the clear it hands to the writer, also
if no detection or reload follows afterwards (`TestQuitToolIsReleased` in `cmd/termp` for a tool
that quits; presence going off was run by hand). Known limit: when the shown tool quits and another
tool takes its place, the loop keeps the old detection until the first detection or reload after
Discord shows the other tool, which may be much later. No code path logs, saves or sends any of it
to Discord, apart from the featured tool's folder as before. For every other process the full `Argv`
and the joined command line live only for the scan. Do not shorten `Argv` to save memory: the matcher
tests whether any later entry is non-empty (`splitProcessTitle`).

Tmux pane discovery is a lazy per-scan snapshot (#596): constructing an enricher does
not spawn `tmux`; the first `Detached` lookup queries once and all later lookups in that
scan reuse the result. Scans with no matched tools never query tmux, and a missing tmux
binary remains an unknown snapshot that fails open exactly as before. The query has a
250ms deadline plus an equal `WaitDelay` (#727), so it costs a scan at most about 500ms.
The deadline alone was not enough: the tmux client passes its stdout to the server, so a
server that has stopped responding keeps the pipe open after the client is killed, and the
scan blocked until the server recovered. A timed-out query is an unknown snapshot too.

The query must work with whatever environment started the daemon (#890). launchd gives it
`PATH=/usr/bin:/bin:/usr/sbin:/sbin` and no `LANG`, and each of the two made the snapshot unknown, so
a tool in a detached session stayed published. `tmuxExecutable` takes the tmux on `PATH`, the user's
own choice, and otherwise looks in `tmuxFolders`: `/opt/homebrew/bin`, `/usr/local/bin` and
`/opt/local/bin` (MacPorts) on macOS. Linux has no list: a distribution's tmux is on systemd's `PATH`.

The listed folders are not trusted by themselves, because Homebrew's prefix can belong to another
account that is not an administrator, whose `bin/tmux` this daemon would then run at login.
`trustedTmux` (`tmux_trust_unix.go`) accepts a tmux from the list only when the listed folder, the
file it resolves to, that file's folder and every folder above the two belong to root or to the
daemon's user, none is writable for everybody, and none is writable for a group other than `wheel`
(0) or `admin` (80), whose members are administrators: a stock `bin` is `<user>:admin` 775. A sticky
folder above may be writable. The file must be regular and executable, and the resolved path is what
runs. A refused tmux counts as absent, so a user whose Homebrew belongs to another account, even an
administrator's, still has an unknown snapshot at login. With every folder up to `/` checked, only
root, the user or an administrator can change the file between the check and the run. File ACLs are not read.
The check costs about 20 microseconds per query that falls through to the list.

The server's own executable path is not used: it would mean running a path read from the process
list, and Homebrew deletes that file when it upgrades tmux under a running server. For a client
without a UTF-8 locale tmux 2.2 and later prints `_` for everything except printable ASCII, so the
format is `#{session_attached} #{pane_tty}` with a space, not a tab, and the count first so that the
path may hold any character except a line break. `list-panes` never starts a server. Still not
found: a server on a custom socket (`-L`, `-S`) or under a `TMUX_TMPDIR` that is set only in the
shell. Tests that need tmux to be absent must also empty `tmuxFolders` (`setTmuxFolders`).

When one tool has multiple eligible processes, the selector keeps the current
representative unless the same challenger has a clear per-process CPU or recent
terminal-activity advantage for two consecutive scans. With no distinguishing
activity signal, the newer process remains the fallback. This instance-level
hysteresis prevents alternating sessions from changing the displayed directory
and elapsed-session anchor every scan.

Per-tool enablement is applied before matched processes are enriched or selected. A
disabled tool cannot become featured or appear in `Others`; changing enablement
reconfigures the running detector and immediately re-resolves the selection while
preserving eligible tools' directories and episode anchors. Selection helpers must have
live callers; the CI Staticcheck job treats orphaned helpers as errors.

`Config.Off` (global presence off, #879) stops `Run` and `RunReadOnly` from scanning: each
tick yields `None` without listing processes. Going from on to off empties `presence.json`, as
disabling every tool would, but keeps the anchors in memory, so a tool that runs the whole time
returns with the start time it had, and the first scan after presence returns saves the store
again. A tool first seen after that starts at that moment, not at its process start. A detector
that starts with `Off` leaves the file alone, also at shutdown: the startup seed is `Off` for
three seconds on every start without an `enabled` key, and emptying the file there would lose
the timers of a daemon stopped in that window. `ActiveDetectionWithPresence` ignores `Off`.

Because the selector sees nothing while presence is off, it returns with the state it had then.
Two more effects, both accepted (#953):

- *Featured tool:* use tool A, turn presence off, work in tool B with A still open, turn presence
  on. A can be featured first, until it has been idle for `headliner_idle_timeout` (default 60 s).
  CPU time A used while presence was off counts as activity on the first scan. If A was already
  idle and used none, B can take over sooner.
- *Idle expiry:* leave a tool untouched past `idle_clear_timeout` while presence is off, use it
  again, then turn presence on. No scan saw it expire, so its timer keeps the original start. With
  presence on, or before #879, the timer restarts when the tool is used again.

`Detection.Under(registry, config)` reduces a detection to what a newer registry and config
allow, without a scan (#981). It matches each tool's process again (`toolCandidate.process`, kept
in memory only). A tool that still matches under the same `id` and is not disabled takes its new
definition, so a renamed tool is renamed. Any other tool is dropped: one that is disabled, excluded,
removed or taken over by another entry, and one whose `id` changed. `Under` cannot add a tool: the
entry that took a process over, or the new `id`, appears with the next scan. A pinned tool that may
be featured is featured (on Windows an idle tool is listed but may not be). If the featured tool is
gone, the best remaining one by a scan's activity order is featured. The result is `None` if no
remaining tool may be featured, or if `config.Off` is set. `TestDetectionUnder` compares each result
with the next scan of the same processes, except where that scan adds a tool or the result is
`None`; one row uses the same registry and config.

Known limit, read from the code and not run: a detection holds one process per tool. Run a custom
tool in two terminals under two command names that its `match.regex` both accepts, then add an
`exclude` that rejects only the one being shown. `Under` reports the tool as gone, so presence is
cleared and the tool returns as after any clear (see [`cli.md`](cli.md)) once the next scan has
found the other process.

Process-list failures retain the last presence for one or two consecutive
scans. On the third consecutive failure, the detector emits `None` immediately
so the writer clears stale Discord presence. A successful scan resets the
failure counter, and normal detection debounce applies when presence recovers.
Blocked detection emissions continue to service reconfiguration requests. A
mid-emit reload invalidates the candidate derived from the old registry/config,
acknowledges the reload, and immediately re-scans before emitting.

The emission a reload owes is `run` loop state (`forceEmit`), set in `applyReconfigure`
and cleared only when a detection is sent (#688). It used to be an argument to one scan,
so a single failed scan right after a reload lost it: `sameDetection` compares IDs, not
metadata, and the `watch` reload handler leaves publishing co-saved privacy, display and `enabled`
changes to this emission (the daemon also applies them to the last detection itself, before the
detector gets the reload, #981). The first healthy scan now publishes it
without debounce. If failures reach the threshold first, the emitted `None` settles it and
recovery debounces normally. Covered by `TestRunReconfigureEmitsAfterFailedScans` and, in
`cmd/termp`, `TestWatchPublishesPrivacyChangeAfterFailedReloadScan`.

Gopsutil `CmdlineSlice` is preserved as structured argv; string cmdline remains a
fallback. Episode-store load and save failures reach the detector debug callback. The
detector continues with its in-memory store, preserving scan and elapsed-timer semantics.
`RunReadOnly` loads and consumes the episode store without incremental or shutdown saves;
live CLI watch uses it so only the daemon persists `presence.json`.

`LoadEpisodeStore` bounds the file the same way `internal/usage.Load` does (#567): it reads
through `usage.ReadStateFile` (1 MiB, never blocks on a named pipe, #733) and applies
`maxEpisodeEntries` (1024, dropping the least recently active episodes first by `LastAtime`/`PresentSince` on load only, since
runtime `Observe` growth is already bounded by the real running-process count). A missing
file returns an empty store with a nil error; a corrupt, oversize, or otherwise unreadable
file also returns an empty store but with a non-nil error now (previously nil, identical to
absent) so a caller can tell "nothing here yet" from "the real file is broken." `run()`
uses that distinction: a non-nil load error disables `saveEpisodes` for the entire run so
the empty in-memory store is never saved back over a corrupt file. `internal/usage.Load`
got the matching fix: a JSON-corrupt file now returns its unmarshal error instead of a nil
error, and `cmd/termp/main.go`'s daemon startup (`usagepkg.Load` call site, `saveUsage`)
disables `usage.Save` for the run when the load failed.

**Depends on / used by:** Depends on `internal/registry`, `usage.ReadStateFile` and
gopsutil; produces snapshots for the daemon, status, presence mapping, watch, and usage recording.

Windows classic-console inspection runs `AttachConsole` in a short-lived child so it
cannot disturb the daemon's console handlers. That probe uses `CREATE_NO_WINDOW` and the
absolute `termp.exe` sibling of the running process image; it must never invoke a Scoop
shim, because the shim can allocate a visible console for the real probe it launches
(#508). Config and state-file writes do not themselves spawn a child; their activity can
cause a rescan, which is why the probe window appeared correlated with saves.

Windows ConPTY fail-open covers hidden console windows too (#501). `inspectWindowsConsole`
(`tty_windows.go`) resolves a classic terminal only when `GetConsoleWindow` returns a real,
*visible* top-level window; the decision is factored into the pure, host-testable
`shouldConsoleFailOpen`/`windowsConsoleWindow` (`tty_windows_logic.go`, tested by
`TestShouldConsoleFailOpen`). Fail-open (`conPTY=true`, so `Resolve` stays `TTYUnknown` and the
tool is always featured) now fires for `hwnd == 0` (the original classic-ConPTY path), for a
non-existent handle, and for a non-visible handle. The last case is the bug: on some Windows
builds a headless ConPTY conhost (`OpenPseudoConsole`/`conhost.exe --headless`) returns a
non-null *hidden* HWND; resolving it froze the activity clock (the foreground
`WindowsTerminal.exe` window never shares that hidden window's `GA_ROOTOWNER`), so idle-clear
dropped actively-used sessions after `idle_clear_timeout`. A real terminal window carries
`WS_VISIBLE` even when minimized, so classic-console focus/idle detection is unaffected.
Runtime confirmation is deferred to the Windows tester (no Windows hardware here); the change
cross-compiles and vets under `GOOS=windows` and the host tests are green.

**Open questions / TODO:** Windows classic-console focus and idle detection is implemented
and covered by dedicated Windows tests. Windows Terminal/ConPTY cannot be attributed to an
active tab with generic Win32 APIs, so resolution deliberately fails open there. Five
generic selector tests remain skipped on Windows because their TTY-atime/tmux fixtures
model Unix semantics, not because Windows presence is unimplemented; neither #275 nor
#304 tracks a residual detector gap.

`selectConsolePeer` (`tty_windows_logic.go`) was deleted (#570): it had no production
caller, only its own `_test.go`, and staticcheck's `unused` check counts test usage as a
live reference, so the orphaned helper was never flagged despite the "selection helpers
must have live callers" rule above. Its apparent intent (picking a console-sharing peer
PID) could not be confidently established or safely wired into `inspectWindowsConsole`
without Windows hardware to verify against, so it was removed along with its test rather
than guessed into production.

`applyReconfigure` (`detector.go`, in `(*Detector).run`) no longer resets `hasEmitted` on
a hot reload. The scan-failure guard (`ScanFailureClearThreshold`) reads `hasEmitted` as
its proxy for "is something currently published," checked against the still-intact
`emitted` Detection; resetting only `hasEmitted` desynced the two so that after any
reload, every subsequent failed scan hit the guard's `!hasEmitted` term and returned
early forever; the daemon-published `None` clear on persistent scan failure never fired
again for the rest of that run, leaving stale presence on Discord indefinitely.
`applyReconfigure` already forces a re-render (`forceEmit = true`), so the reset was never needed for its stated purpose ("registry metadata
... can change the rendered activity even when the selected IDs stay the same"). The
sibling reset, `candidateSet = false`, has the same redundant relationship to that stated
purpose (streak/debug bookkeeping only, also bypassed by the forced re-render) but is not
independently buggy, since the scan-failure guard never reads it; left unchanged.
Regression coverage: `TestRunReconfigureDoesNotDisarmScanFailureClear`, which fails
(deterministically, not via timeout) against the pre-fix code and passes after; the
pre-existing `TestRunScanErrorsClearPresenceAtThresholdAndRecoverWithDebounce` is the
no-reload control proving the guard isn't just broken outright.

Episode resumption (`canResumeEpisode`, `episode.go`) is now keyed on process identity
alone, not on TTY atime freshness (owner decision, 2026-09-09). The episode key
(`EpisodeKey`: tool ID, pid, process create time) already proves the identical OS process
instance before `canResumeEpisode` is ever called — `Observe`'s `s.Episodes[key]` lookup
only reaches it on an exact key match — so that identity is now sufficient by itself:
resumption no longer requires `AtimeKnown`, a resolved TTY, or `idle_clear_timeout > 0`.
Previously all of those were hard preconditions, and on a stock Linux relatime/noatime
mount `linuxTTYAtimeSource.Atime` never reports `AtimeKnown = true`
(`tty_linux_logic.go`), so every anchor was silently discarded on every daemon restart,
autostart relaunch, and automatic-update restart — contradicting the "elapsed timers
survive daemon restarts" promise in `docs/product/architecture.md`. `canResumeEpisode`
now takes only the `Episode` and reduces to `!episode.PresentSince.IsZero()`; the old
atime-delta comparison was deleted rather than kept as a second path, since with the
single call site (gated on an exact key match) there is no scenario where it could
independently change the result — keeping it as a live-looking `||` branch would have
been dead logic disguised as one (a send-back caught an earlier draft doing exactly
this). If a future caller ever needs to resume without first proving key identity, the
atime-delta logic should be reintroduced deliberately at that call site rather than
revived here speculatively. **Trade-off, stated explicitly per owner request:** a session that went idle while the daemon was down (or across a reload) now
resumes its original start time rather than restarting the elapsed-session timer, since
there is no longer an atime-gap cutoff for a key-identical episode. `docs/product/architecture.md`'s
detector bullet was updated to describe this. Regression coverage:
`TestEpisodeResumesOnIdentityWithoutKnownAtime` (the core Linux-relatime scenario),
`TestEpisodeResumesOnIdentityWhenIdleClearTimeoutDisabled`, and
`TestEpisodeRestartWithSameKeyResumesDespiteAtimeGap` — the last of these **replaces**
`TestEpisodeRestartAfterAtimeGapStartsNewAnchor`, which asserted the pre-decision
behavior (a same-key episode discarded after an atime gap) and was inverted rather than
kept, since it encoded the now-superseded behavior as correct.

That identity now has to be **known**, not merely matching (#623). `processIdentity`
(`gopsutil.go`) leaves `Process.CreateTime` zero when `proc.CreateTime()` fails, and
`EpisodeKey` used to format that through `UnixNano`, which overflows the zero
`time.Time` to one constant — so every process sharing a tool and a pid produced the
same key and looked, to the resume path, like the same OS process instance. That was
survivable while `canResumeEpisode` also demanded TTY continuity and an atime delta as
an independent cross-check; with identity as the sole basis for resuming it would hand
an unrelated earlier session's start time to the elapsed timer. `EpisodeKey` now emits
`episodeUnknownCreateTime` (`"unknown"`) for a zero create time instead of a
timestamp-shaped constant, and `canResumeEpisode` takes the key as well as the
`Episode` and requires `episodeIdentityKnown` before resuming. This is deliberately not
a rollback of the 2026-09-09 decision: on Linux, where gopsutil reads creation time
from `/proc/[pid]/stat`, no key changes and nothing stops resuming, so the
relatime/noatime regression #617 fixed stays fixed — `TestEpisodeResumeRequiresKnownProcessIdentity`
runs both cases through the identical relatime scenario (`AtimeKnown = false`) and
differs only in the create time. **Upgrade path:** a `presence.json` written by an
older build can still hold the old zero-create-time keys, and `episodeIdentityKnown`
deliberately does *not* test for them — no key this build constructs can equal one
(`EpisodeKey` only formats a create time that passed gopsutil's `millis > 0` check, and
the overflow constant decodes to 1754), so a loaded legacy entry is unreachable for
resumption rather than gated, and the first `EndAbsent` sweep drops it from the store
and the next save from the file. Adding a second suffix test for it would be the same
dead-logic-disguised-as-live the atime `||` branch was sent back for above.
**Residual, deliberately not fixed here:** within a single daemon run, `Observe`'s
already-observed fast path still returns the stored anchor for an unknown-identity key,
so a pid recycled between two scans by the same tool would inherit the previous
instance's anchor. Closing that would mean re-anchoring on every scan (a permanently
restarting timer), which is worse than the bug; the same gap is documented on
`enrichVerifyingInstance`. Regression coverage:
`TestEpisodeResumeRequiresKnownProcessIdentity` (fails pre-fix on the unknown subtest
only), `TestEpisodeLegacyZeroCreateTimeKeyDoesNotResume` (also fails pre-fix),
`TestEpisodeUnknownCreateTimeAnchorIsStableWithinRun` (a guard against this fix's own
failure mode, so it passes both before and after by design), and
`TestEpisodeKeyIdentityKnown` (pins `EpisodeKey` and `episodeIdentityKnown` to the same
encoding), all in `internal/detector/episode_identity_test.go`.
