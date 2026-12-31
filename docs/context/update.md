# update (package `internal/update`)

**Purpose:** Performs privacy-preserving release checks, records check and automatic
install outcomes, detects install ownership, and runs the matching updater without
replacing the running process in place.

**Public surface:** `ReleaseSource`, `GitHubReleaseSource`, `Checker`, and `Result` own
release lookup and caching. `Checker.Check` (memoized, one lookup per process),
`Checker.Refresh` (same lookup without that memoization, for long-lived callers), and
`Checker.CachedCheck` (cache-only, never networked) are its three entry points, and
`CacheLifetime` exposes how long a recorded check suppresses the next lookup.
`DisabledByEnv` reports the `NO_UPDATE_CHECK` opt-out for callers that must skip work
which is *not* a lookup. `DefaultCachePath` resolves update state. `InstallMethod`,
`DetectInstallMethod`, `IsSystemPackageInstall`, `GuidanceForMethod`,
`UpdateCommandForMethod`, `GenericInstallDir`, and `PerformUpdate` select/run an
install-aware exact-tag updater. A nil error from `PerformUpdate` means only that the
installer exited 0; `cmd/termp` confirms the release on disk before reporting it (#760, #761). `AutomaticUpdateAttempt`,
`ReadAutomaticUpdateAttempt`, `RecordAutomaticUpdateAttempt`, and
`ClearAutomaticUpdateAttempt` persist and retire automation status. Since #584 a
recorded **success** is also read back, by `cmd/termp`, as the evidence that an
unattended install landed while the daemon that performed it is still running the old
code; the record is what carries that notice to `termp status`, so nothing in this
package may treat a success record as write-only bookkeeping. `Unapplied` marks an error
raised after the installer succeeded. `Confirmed` is set with it only when the release was
seen on disk, which must not cause a reinstall; without it the attempt is retried by the
next daemon start, like a failed install (#760). Every automatic install starts out in that
second state and becomes a success once it is confirmed (#828). `RestartPending`, set by
`MarkAutomaticUpdateRestartPending`, says the running daemon will move onto the release by
itself; the next recorded attempt replaces it (#763). `LastUpdate`,
`ReadLastUpdate` and `RecordLastUpdate` keep the last update that landed, automatic or
manual; unlike an attempt it is never retired, and check-cache writes preserve it (#686).

**Key files:** `internal/update/update.go` contains anonymous GitHub lookup, semver,
cache/lock handling, attempt persistence, updater commands, install detection, and generic
installer download. `internal/update/exec_*.go` run platform commands.

**Invariants / gotchas:** `NO_UPDATE_CHECK` is presence-based; invalid/`dev` versions,
opt-out, unusable cache paths, and passive lookup errors fail closed to no result. That
gate lives in one place (`Checker.lookupPermitted`) and every passive entry point —
`Check`, `Refresh`, `CachedCheck` — runs it, so an opt-out cannot be honoured by one and
missed by another. `lookupPermitted` governs **lookups only**, which is why the exported
`DisabledByEnv` exists: a caller that also has non-lookup work to skip when the user has
opted out cannot infer that from a `false` result (dev builds and unparseable versions
produce the same answer). `cmd/termp`'s automatic-update path uses it so both opt-outs
are inert rather than merely offline — see [`cli.md`](cli.md) (#463). `Refresh` differs from `Check` in exactly one respect: it skips the
`sync.Once`, so a process that outlives `CacheLifetime` (the daemon, issue #460) can keep
the shared cache fresh instead of sitting on a fired `Once` while the cache-only command
alert goes silent. It is not a cache bypass — a still-fresh entry from any process
short-circuits the lookup — and it deliberately does not publish into `Check`'s memoized
result, so a concurrent `Refresh` cannot change the single stable answer a short-lived CLI
run gets. Failed
checks are cached for 24 hours and a short-lived lock prevents concurrent checks. Caching
failures is what stops a repeating caller from becoming a retry loop against an
unreachable source. Lock
files older than 30 seconds are reclaimed so a crashed process cannot suppress checks for
the cache lifetime. The lock relies on `O_EXCL` never following a link. On Windows that holds
only from Go 1.24.4 (CVE-2025-0913): before it, a dangling link at the lock path had its target
created and the lock was granted. `go.mod` requires 1.24.13 for this, so do not lower it (#925).
Anything at the lock path ages by its own timestamp (`Lstat`), so a link, dangling or not, is held
for 30 seconds and then removed like an old lock file. Its target is never read or touched. Before
#929 the age was the target's, so a dangling link blocked every transaction for 2 seconds, for good.
Removing a stale entry never grants the lock in the same try: `acquireCacheLock` returns without it
and the caller's next try (10 ms later) creates it. The removal itself happens only while holding a
second lock, `<cache>.lock.tmp-takeover.lock`, taken by the same function, and only if a second look
still finds the entry stale. Without that, a process that had seen the stale entry could remove the
lock another one created since, both ran the transaction, and one record was lost (#978). This
covers every kind of entry, a Windows junction included (Go does not report one as a link; read
only, not run). If a process dies during a takeover, its one leftover file has a fixed name, ages
like any lock and is removed by the next takeover; until it is 30 seconds old an old lock beside it
stays blocked. Full uninstall removes it, because its name starts with `update-check.json.lock.tmp-`.
Like any lock that ages, neither one protects a holder that is suspended for over 30 seconds.
Windows reports a folder, or a link to one, at the lock path as `EISDIR` instead of "exists"; both
go through the same rule. A non-empty folder is never removed and still blocks.
Release requests send only `termp/<version>` as User-Agent.

`IsReleaseModuleVersion` decides which build-info module versions `cmd/termp` treats as a
release (#762): a tag `vX.Y.Z`, with or without a pre-release part. `(devel)`, an empty
version, pseudo-versions and anything with a `+` suffix (`+dirty`, `+incompatible`) are not.

A stamped version that `git describe` marks as past a tag is a development build too (#798).
`make build` stamps `git describe --tags --always --dirty`, so `isDevVersion` also matches a
version ending in `-<count>-g<4 or more lowercase hex digits>`, in `-dirty`, or in both. Such
a build is refused before the install method is looked at, so Homebrew and Go copies are left
alone as well: like `dev`, it does no passive lookup, gets no notice or alert and leaves no
attempt record. `Latest`, and so `termp update`, fails with `cannot update development build`.
Semver would sort `v0.1.4-3-gabc1234` before `v0.1.4`, so without this rule even the release a
build is based on would replace it. A clean build exactly at a tag is stamped with the plain
tag and counts as that release; a bare hash (no tag to describe) never parsed as a version.
*Limit:* a release whose tag ends like that (`v1.0.0-3-gbeef`, `v1.0.0-dirty`) would never
update. No published tag does, and neither does the documented `vX.Y.Z-rc.N`; never publish one.

A GoReleaser snapshot (`make snapshot`) is a development build in the same way (#933).
`.goreleaser.yaml` sets no snapshot template, so GoReleaser v2.17.0 stamps
`{{ .Version }}-SNAPSHOT-{{ .ShortCommit }}`: the nearest tag without its `v` and without
incrementing it, at the tag or past it (`0.1.4-SNAPSHOT-30f8a53`), or `0.0.0` when there is no
tag. The commit is git's abbreviated hash, or `none` outside a git repository. `isDevVersion`
matches `-SNAPSHOT-` followed by 4 or more lowercase hex digits or `none` at the end, upper case
only, as GoReleaser writes it. Setting a snapshot template there means changing this rule.
*Limit:* a release tag ending like that (`v1.0.0-SNAPSHOT-20261231`) would never update either.
None is published or documented; never publish one.

`IsDevelopmentVersion` tells `cmd/termp` whether a version is any of these or does not parse (#934).

Install detection resolves executable symlinks, then recognizes Homebrew, Scoop, Linux
system packages, Go, or generic ownership. Scoop detection accepts the exact user or
global `shims/termp.exe` layout and `apps/termp/<one segment>/termp.exe`, including
`current`, resolved version directories, and roots relocated by `SCOOP` or
`SCOOP_GLOBAL`. If Windows cannot resolve Scoop's `current` junction, detection checks
the unresolved path against those same anchored roots; other Scoop-like paths and
resolution failures remain generic.
A resolved `/usr/bin/termp` on Linux is package-managed. Bounded `dpkg-query --search`
and `rpm --query --file` checks identify
Debian versus RPM ownership; tool presence is the fallback, and ambiguous hosts retain a
distinct system-package method whose guidance names both release-asset installation paths. Homebrew detection
reads the resolved executable's path and nothing else: it must end in exactly
`Cellar/termp/<version>/bin/termp` or `Caskroom/termp/<version>/termp`, and whatever comes
before that is the prefix (`homebrewPrefix`). It does not run `brew --prefix`, because a
service `PATH` has no `brew`: an install in a non-standard prefix was then taken for a
generic one, and `install.sh` overwrote the binary inside Homebrew's folder (#759). A folder
that is only named `Cellar` or `Caskroom` does not match; a hand-made copy of the whole
layout does, and is then left to `brew` rather than overwritten. Go locations include
a once-cached, 500ms-bounded `go env GOBIN GOPATH`, the `GOPATH` environment variable,
and `~/go/bin`. A Go-owned executable must be an immediate child of one of those bin
directories; nested descendants are generic so `go install` cannot update a different
file (#520). Candidate bin symlinks are resolved when possible, trailing separators are
cleaned, and path equality is case-insensitive on Windows and macOS. Case sensitivity is
a per-volume property rather than a platform one, so when two spellings differ only by
case the two directories are stat'ed and compared by identity (`os.SameFile`). `isDirectChildOf`
treats an unstattable directory as **not** the same directory (issue #559): a
configured-but-not-yet-created `GOBIN` or `$GOPATH/bin` whose spelling differs from the
executable's real parent only by case is unknown, not a match, so it does not silently fall
back to the case-insensitive spelling comparison the way it did before the fix (which
returned "same directory" whenever either spelling could not be stat'ed, reopening the
#520 shape: `go install` would write the configured directory while the running binary,
sitting in the differently-cased directory that failed to stat, stayed unresolved as
"same"). Without the `os.SameFile` identity check at all, a case-sensitive APFS or HFS+
volume holding both `gobin` and `GOBIN` would misclassify the binary in one as a Go
install of the other and reintroduce #520 (#530). Other resolution uncertainty is
generic.

The cache is read with `usage.ReadStateFile`: a named pipe, a folder or a file over 1 MiB is
"no cache", like malformed data (#733).

Automatic attempt state shares the update cache and records time, target, error, and a
distinct skipped flag. All cache read-modify-write transactions share a cross-process lock,
so check-cache writes preserve concurrent automatic-attempt records. Status reports
failed/skipped attempts; recording a later success leaves no reportable error and clears that warning.
`LastKnownLatest` exposes the release version the last *successful* check wrote to that
cache (a failed check stores an empty version, so `""` means "no successful check on
file", never "no release exists"); it only reads what is already cached and never calls
out. `SameVersion` compares two versions by semver precedence, so a `v` prefix or build
metadata on one side only does not make them differ; an unparseable version is never the
same as anything, including itself. `cmd/termp` uses both to decide which recorded
attempts are stale — see [`cli.md`](cli.md).
All updater commands validate and pin the exact semver tag. Generic updates download the
tagged installer, pass a tagged archive URL, and explicitly set `BINDIR` to the resolved
running executable's directory so a vanished custom environment does not create a
second binary. The stored generic installer pipeline remains exact-tagged and
injection-free, but user-facing notices deliberately print `termp update` instead of
that pipeline so the resolved install directory is preserved. Windows generic self-update
is unsupported: it is a permanent platform limitation (Windows locks a running
executable), not a transient failure, so `runUpdate` detects a Windows generic install
before calling `PerformUpdate` and prints non-runnable `go install`/release-archive
guidance (`WindowsArchiveGuidance`) instead of attempting and then telling the user to
retry. Scoop exposes `scoop update termp` guidance but is rejected by
`PerformUpdate`, preserving package-manager ownership. Command-construction errors use
composable Go error phrasing while retaining proper-noun capitalization before callers
add user-facing context. Interactive Linux system-package updates download the matching
exact-tag,
architecture-specific GitHub release `.deb` or `.rpm` and `checksums.txt` into private
temporary files, require exactly one valid matching SHA-256 entry, and only then invoke
`sudo apt install -y <file>` (deb) or the detected RPM front-end (rpm) as discrete argv.
The RPM front-end is probed with `exec.LookPath` in preference order `dnf`, `zypper`,
`yum`, `rpm` (cached once per process, injectable for tests) and produces
`sudo dnf install -y <file>`, a version-adaptive zypper invocation (below),
`sudo yum install -y <file>`, or `sudo rpm -U <file>`; plain `rpm` is last because it does
not resolve dependencies. The zypper execution additionally probes `zypper --version`
once (cached the same way as front-end detection, injectable for tests) and uses the
newer, semantically scoped install-command option `--allow-unsigned-rpm` on zypper
>= 1.14; on 1.13, or any version that fails to parse, it falls back to the long-standing
global `--no-gpg-checks` option chosen in #394. Both flags exist because plain
`--non-interactive` alone aborts at the safe default when the unsigned release RPM
reaches signature verification; `--allow-unsigned-rpm` is not proposed as a replacement
for 1.13 because it is an unknown option there. CI's openSUSE leg runs zypper >= 1.14, so
the `--allow-unsigned-rpm` branch is now observed against the real unsigned package, but
the `--no-gpg-checks` fallback branch has no zypper-1.13 CI leg and remains reasoned,
not observed. Printed zypper guidance remains
interactive and omits both flags so the user can decide at the prompt. This keeps
openSUSE/SLES and RHEL/CentOS 7 working instead of assuming `dnf`. When no front-end is
present the update fails before any download and
the printed guidance names no specific tool. Guidance, `termp uninstall --all`
binary-removal text (`sudo <manager> remove termp`, `sudo rpm -e termp`), and the
executed argv all use the same detected manager, so printed instructions are always
runnable. Temporary files are removed on every return path. Before an executed Linux
package update touches the network, stdin must be an actual terminal according to the
operating system's fd-level TTY query; merely being a character device (for example
`/dev/null`) is not enough. A missing tool or TTY, ambiguous package type, download error,
empty artifact, missing/invalid checksum, checksum mismatch, or install error fails closed
and leaves the existing exact-tag manual package instructions as the interactive fallback.
Scoop and Linux package updates never use the generic installer or write a shadow binary
under `/usr/local/bin`.

Update downloads never leave HTTPS (#731). The release check refuses a redirect to any
other scheme, and every curl command built here or in `install.sh` passes
`--proto '=https'`, which curl applies to redirects too. Quote `'=https'` in shell text:
zsh expands a bare `=word`. This matters most for the generic `install.sh` download, which
has no checksum, and for `checksums.txt`, which every other download is checked against.
*Limits:* `install.sh`'s wget fallback still follows a downgrade, because GNU wget's
`--https-only` covers recursive downloads only; termp's own updater always uses curl. The
printed manual `curl -fLO` package guidance has no such flag either.

`install.sh` treats `VERSION`, `latest.json` and `checksums.txt` as hostile (#825). `awk -v`
decodes backslash escapes, and `\0` cuts the value short on macOS awk and mawk, so awk once
approved a different string than the one used in the URL. A tag may hold only
`0-9A-Za-z.+-` before awk sees it; the archive name reaches awk through `ENVIRON`. Do not
swap that character check for `ENVIRON`: macOS awk's `split` also breaks on newlines. One
malformed or empty line anywhere in `checksums.txt` refuses the whole file. The script runs
under `LC_ALL=C`, so ranges and quoting work on bytes. `install_test.go` runs these
functions under every installed sh and awk; CI installs mawk, gawk and busybox on Ubuntu.

`install.sh` prints an untrusted value only through `display`, which turns every byte outside
printable ASCII into `?` (#849). Bytes from 0x80 up are included because the script cannot
tell a UTF-8 letter from an 8-bit control such as 0x9B, so an accented folder name shows as
`?` in messages; the install itself uses the raw value. `err` applies it to every error.
Tools repeat folder names and server text in their own errors, so each one runs through
`run`, which cleans its stderr the same way but keeps newlines, and prints it when the tool
ends. Do not call `run` on `download` or `install_binary`: it uses a subshell, where `err`
cannot stop the script and a signal would skip the staging-file cleanup. The retry line is
printed only when `VERSION`, `BINDIR` and `TERMP_DOWNLOAD_CHANNEL` are all printable ASCII;
otherwise a note replaces it, because a command with a changed or missing value would do
something else when pasted.
The website serves its own copy of the script, which needs every change made here.

`install.sh` puts `./` in front of a `TMPDIR` or `BINDIR` that begins with `-`, once, where it
first reads each one, so no command (with or without `sudo`) reads the folder name as an
option (#877). Build any new path from `$tmpdir` or `$bindir`, not from the raw variables. The
retry line keeps the user's own spelling. The script refuses when `BINDIR/termp` is a folder
or a link to one: `mv` would put the binary inside it and succeed. When the user cannot search
`BINDIR`, only `sudo test -d` can see that folder. A dangling link or a FIFO there is
replaced, like an old binary.

Every updater-owned curl transfer, including the generic installer and both Linux package
downloads, allows 10 seconds to connect and 300 seconds total. For release metadata,
archives, and checksums, `install.sh` gives curl the same connection and transfer bounds
and gives wget a 10-second timeout with one attempt. Interactive update still uses an
intentionally unbounded context so a human can remain at a `sudo` password prompt without
reintroducing issue #382; the downloader flags bound network work independently.

Automatic updates remain non-interactive: all system-package methods short-circuit before
`PerformUpdate`, record a managed-package skip, and invoke no download, `sudo`, apt, or
RPM front-end command. On Unix, interactive update commands remain in the caller's foreground process
group so `sudo` and the generic installer can read a password from the controlling
terminal. Non-interactive automatic update commands run in a separate process group so
context cancellation kills the complete command tree; their existing preflights prevent
any path that could prompt. For the generic (non-package-manager) install path, the
no-`sudo`-on-automatic-update guarantee depends on `cmd/termp`'s
`genericAutomaticUpdatePreflight` (`cmd/termp/update_elevation_unix.go`, see
[`cli.md`](cli.md), issue #495) skipping the run whenever the resolved install directory
is not confirmed writable — this package's own `install.sh` decides whether to `sudo`
purely from `[ -w "$bindir" ]`, sharing `access(2)` semantics with that preflight, so
`termp` must skip on anything but a successful write check or a nonexistent directory
(which `install.sh` itself fails closed on before reaching its `sudo` branch). Failed interactive Homebrew and Go updates display the retry command produced
by `UpdateCommandForMethod`; non-Windows generic failures tell users to resolve the
reported error and retry `termp update`, avoiding a fallback installer invocation that
could drift `BINDIR`. A Windows generic install never reaches that retry path at all —
see above.

Homebrew-owned installs delegate to `brew upgrade polter-dev/tap/termp` without `--cask`;
Homebrew resolves that fully qualified token to the Cask published by GoReleaser.
`ExecRunner` runs `<prefix>/bin/brew`, the one that owns the running executable, and the
`brew` on `PATH` only when that file does not exist. launchd starts the daemon with
`PATH=/usr/bin:/bin:/usr/sbin:/sbin`, and a systemd user unit usually has no Homebrew folder
either, so the bare name made every automatic update fail (#708); a `brew` on `PATH` can also
belong to another Homebrew. With neither, the update fails with the missing path in the
recorded error and nothing is written. Printed commands keep the bare name.
`BrewRefreshCommand` (`brew update && brew upgrade ...`) is only ever printed, never run: it
is the advice when Homebrew's copy of the tap may be stale (#789, see [`cli.md`](cli.md)).

**Depends on / used by:** Standard library only. `cmd/termp` uses it for status, version,
interactive updates, notices, and opt-in daemon-start automation.

**Open questions / TODO:** None.
