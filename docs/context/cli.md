# CLI (package `cmd/termp`)

**Purpose:** Owns command dispatch, daemon lifecycle, status/control output, setup
wiring, update policy, installation guidance, and TUI startup.

**Public surface:** The `termp` binary exposes start/stop/status, autostart,
settings/watch/setup, config, completion, version, update, and full-uninstall commands.
Windows also exposes `connect`. `install.sh` is the canonical generic release installer.

**Key files:** `cmd/termp/main.go` owns dispatch, daemon operation, status, setup, and
usage/config wiring. `cmd/termp/connect.go` and `control_*` own daemon control.
`cmd/termp/update.go` owns manual notices, the cached command alert, the daemon's
update-check cache refresh, and opt-in automatic updates.
`cmd/termp/configload.go` owns the slow-load stderr notice and the pre-dispatch
update-alert eligibility/dedup gate (#442). `spawn_*`,
`pidfile_*`, and `shutdown_*` contain platform lifecycle behavior. `install.sh` installs
tag-pinned archives. `.github/workflows/release.yml` and `.goreleaser.yaml` own releases,
including gated Homebrew Cask and Scoop manifest publication;
`.github/workflows/verify-release-secrets.yml` provides the manual publishing-token
pre-flight check. `.github/workflows/ci.yml` owns cross-platform tests and real
package-layout integration probes. `.github/workflows/soak.yml` is a manual
(`workflow_dispatch`) memory soak for #589: an isolated foreground daemon (temp HOME/XDG,
`NO_UPDATE_CHECK`, no Discord) runs under synthetic tool-named pty processes and churn
while RSS/VSZ/threads/fds are sampled every 30s; live heap comes from `GODEBUG=gctrace=1`
and goroutine counts from SIGQUIT dumps (a fresh baseline daemon, then the soak daemon at
the end), so the shipped binary needs no pprof hook. Runs are capped at 330 minutes by
the 6 hour hosted-job limit, shorter than the issue's 24 hour procedure.
`.github/workflows/macos-launchd.yml` runs the real-`launchctl` autostart rollback checks
for #619 on `macos-latest` (#646, described in `service.md`).
`.github/workflows/linux-systemd.yml` runs autostart against a real `systemctl --user` on
`ubuntu-latest` (#1020, described in `service.md`).
`.github/workflows/windows-autostart.yml` runs `.github/scripts/windows-autostart-verify.ps1`
on `windows-latest` against the GoReleaser snapshot. It installs the real Windows zip and
the generated Scoop manifest (served from `127.0.0.1`, hash unchanged), drives the
interactive `termp setup` through a real ConPTY (`drive-setup-tui.py`), runs `termp
autostart install`, and asserts the registered task action: `termpw.exe` beside the
daemon, Scoop's `apps\termp\current` launcher, or the `--internal-autostart` fallback with
its warning. It starts and ends the real task with `schtasks /Run` and `/End`, checking
the daemon process, its `termp.log` start record, that `/End` stops the daemon, and that
autostart survives a Scoop update and cleanup (#472, #545). Before that, with its own
`USERPROFILE`, `APPDATA` and `LOCALAPPDATA`, it runs the plain background `termp start` and
`termp stop`, a second start whose log is already over the cap, and a start whose child
fails before it owns the log (#871); no `go test` covers a real background start on
Windows. A last step runs the daemon log tests with `-v`. It first found the Scoop
install refusal (#472), the daemon orphaned by `/End` (#662), and the intermittently
missing fallback start record (#663). It cannot observe a real logon or whether a console
window is visible.

**Invariants / gotchas:** Start treats the validated PID file as final arbiter, also
recognizes a fresh same-user/same-executable `discord.json` publisher, and waits for
bounded child readiness. `waitForDetachedStart` (`cmd/termp/spawn.go`) does not report
success the instant it first observes the detached child owning the PID file: once
confirmed, it keeps re-checking (in `detachedStartPollInterval` steps, via the new
`confirmDetachedStartStability` helper) for a `detachedStartStabilityWindow` (400ms,
bounded by whatever of the overall 2s `detachedStartTimeout` budget remains) that the
child is still alive and still owns the PID file before returning nil. This closes issue
#490: the PID file is written before `run()`'s own initialization
(`newDetectionRuntime`, `detector.New`, `presence.NewWriter`, or a panic during setup),
and `start()`'s deferred `removePIDIfOwned` removes that PID file the moment `run()`
returns an error — so without the stability window, a child that died milliseconds after
publishing its PID file was already invisible to the parent, which had already printed
`termp started in the background (pid N)` and exited 0. `start` stays intentionally
lightweight: it still does not wait for the presence loop, first detector scan, or
steady state — only the short stability window, so a healthy start's added latency stays
in the hundreds-of-milliseconds range. Verified by instrumenting a temporary build of
`run()` to sleep 120ms past the PID write and then return an error: before the fix this
printed the success line and exited 0 with the PID file gone a moment later; after the
fix `termp start` exits non-zero, prints no "started" message, and the daemon log records
the injected failure — the instrumentation was reverted before committing (issue #490).
On Windows the detached child is launched from the absolute `termp.exe` path beside the
running process image, never from the invocation path or a Scoop shim, and combines
`CREATE_NO_WINDOW` with the existing new-process-group and detached flags (#508, #510).
The window suppression matters at both layers: a hidden Scoop shim can otherwise launch
its own console-subsystem child without preserving the flag.
New PID and Discord-state records capture the daemon's own
normalized executable path; process validation compares the live image against that
recorded path alongside same-user ownership and start time. This preserves PID-reuse and
foreign-process refusal after an upgrade moves the invoking binary. A new `start` from a
different path refuses to launch a duplicate, names the old path, and directs the user to
`termp stop`; `status` recognizes that daemon and `stop` can signal it through the same
record-bound validation (#476). Legacy records without an executable path retain the
current-binary comparison.
A Homebrew upgrade renames the recorded folder to `<version>.upgrading`, links the new
version, then deletes the old folder, so the recorded path stops being directly observable
(#717). On macOS `proc_pidpath` has no answer for a deleted image, and the only other
evidence, the path the process was started by (`kern.procargs2`), is a symlink that now
leads to the new version. `processIsUpgradedDaemon` accepts that process as the recorded one
only when its start time equals the recorded one, the recorded binary is gone and the
symlink resolves to the executable doing the check. A copy of termp installed elsewhere
therefore does not recognize such a daemon. On Linux `/proc/<pid>/exe` follows the rename,
so the recorded path with `.upgrading` on its folder is accepted under the same start-time
condition. This evidence is weaker than an exact path, so it never stands alone: a record
marked `start_time_unavailable` is refused after a Homebrew upgrade. That is a known limit;
on macOS a daemon started through its real versioned path is still matched exactly.
The flag is written only when the daemon could not read its own start time while writing
its PID file (a failed `kern.proc.pid` sysctl on macOS, a failed `/proc/<pid>/stat` read on
Linux). `TestDaemonSurvivesHomebrewUpgrade` runs real binaries through that upgrade order,
and `TestUpgradedRecordRejectsOtherProcesses` holds the refusals.
The started-by path is only consulted when it can add something (#726). If `proc_pidpath`
names an existing file that is not a build of termp (the main package path Go embeds in it
differs), the process is refused, whatever the symlink it was started by leads to now. A
build of termp at another path still goes through the fallback, because the kernel path
follows a renamed folder (`.upgrading`) or file, may name any hard link, and keeps the old
version's path while that version is installed. For a binary that was replaced in place the
kernel gives the same path, so it cannot tell the old file from the new one.
`TestDarwinProcessImageOnlyStricter` compares the decision with the one before #726.
Stop targets both a valid PID owner and a distinct valid
publisher. Windows publishes readiness only after shutdown primitives exist. Autostart
disable/uninstall stop the tracked daemon and report partial failure if it survives.
The top-level stop command bounds autostart state discovery with `StatusContext` and
charges that probe plus daemon shutdown against the same five-second deadline, so a hung
service manager cannot postpone daemon signaling indefinitely or extend the command past
its lifecycle budget. The shutdown wait shares its remaining budget across a distinct
publisher and PID-file owner instead of granting each target a fresh timeout (#529). A
prompt probe still drives relaunch-aware PID handling and the successful-stop autostart
hint (#515). A probe that fails or times out leaves the platform "unknown" sentinel, which
is neither "will relaunch" nor "will not": for an installed service that is not explicitly
disabled, stop tolerates a relaunched PID-file owner instead of reporting the
changed-ownership bookkeeping error, and then says so in one line rather than claiming a
clean stop (#534). Known loaded and disabled states are unchanged. A foreign or unverified
definition (`ForeignTask`, on any OS) that is on, or whose state is unknown, also counts as
able to relaunch; its hint names `termp autostart status` and `termp autostart uninstall
--force`, since disable refuses there. When the service manager gave no answer about such a
definition (`Loaded` is "unknown": the bus or launchd cannot be reached, a Windows task query
failed, ran out of time or returned XML that cannot be read), that command may fail too (it
does when the bus, launchd or `schtasks` cannot be reached; it can still work on Windows when
only the `/XML` query is refused or its XML cannot be read), so
the hint says autostart could not be checked and names only `termp autostart status` (#830).
`termp status` prints `Installed` as "unknown" for `Unchecked`, and as "yes, but not verified
as this installation's" for any other `ForeignTask`, beside the live `Loaded` and `Enabled`,
so a definition that runs is never shown as off. An owned or absent one prints as before.
`status` reads autostart through the `newAutostartManager` seam. When the service manager
does not answer within `statusTimeout`, `runStatusProbes` falls back to
`DefinitionState()`: on macOS and Linux `Installed`, the path, the ownership verdict and its
reason still come from the definition file, only `Loaded` and `Enabled` read "unknown", and
the message ends with "status probe timed out"; on Windows `Installed` reads "unknown". It
prints `Installed no` after a timeout when the definition is known to be absent, and also when it is a link that loops.
A definition folder the user cannot read (`State.Unreadable`, #923: made root's own by a command
run with `sudo`, for example) is not that: with or without a timeout `Installed` reads "unknown"
beside the live `Loaded` and `Enabled`, and the message names the folder. `stop` then counts
autostart as able to relaunch when the service manager runs it, so a relaunch is no
changed-ownership error, and says autostart could not be checked. Setup saves the choices and says
"left unchanged and may still be on" or "skipped". The `autostart` actions refuse with the
status message, with `--force` too, and no service-manager call.
`TestUnreadableDefinitionFolderIsUnknown` holds every command for this state; it is not in the
matrix files, because root can read every folder.
`DefinitionState()` runs before the time limit starts, so it must not block: a named pipe in
the definition's place prints as "yes, but not verified" (#830).
With the launchd plist deleted by hand and its job still loaded (`State.Orphaned`, #1012), `status`
prints `Installed no`, `Loaded yes` and what to run; `stop` counts it as able to relaunch and its
hint names the cause and `termp autostart uninstall`; `uninstall` and `disable` say that they
unloaded the job, or fail while launchd still has it. Without a plist `Loaded` is "unknown" when
launchd does not answer, never "no". A plist path that is blocked by a file, by a link that leads
nowhere (#1055) or by a link loop (#1084) is the same state while the job is loaded: `stop` and setup say
and do the same, and `status` names what is in the way in place of `termp autostart install`, which cannot
work there (`TestLoadedJobBelowABlockedPathIsAnOrphan`). For a loop `uninstall` adds the same sentence as a
"Warning:", because the link is still there. None of these shapes was tried with a real launchd, only with
a scripted `launchctl`. Setup that ends with
start at login on saves the choices there and leaves the job as it is (#897). Setup that ends with it off
says "left unchanged and may still be on" and that autostart could not be checked where launchd does not
say whether it has the job (ssh without a login, `sudo`) and nothing was removed (#1084); for a plist that
is only missing it says "already disabled" in such a session.
On Linux a service that runs while the path of its unit is blocked is `Orphaned` too (#1118): `status` says
that systemd still runs it, names `termp autostart uninstall` and what is in the way; `uninstall`, `disable`
and setup to off stop the service and leave what is in the way; `stop`, which ends the service with its
daemon, says that it may start again once the unit is put back. Setup that ends with start at login on says
"autostart was left as it is: " and the sentence, not "was not set up". `uninstall --all` turns such a
service off before it stops the daemon (`blockedServiceRuns`), because the service ends with the daemon and
nothing would then be found to turn off; when that fails the daemon and the config stay
(`TestRunningServiceBelowABlockedUnitPath`, `TestBlockedServiceThatStaysOnIsNotCalledRemoved`).
A service that runs although its unit is gone is treated the same (#1127, `TestRunningServiceWhoseUnitIsGone`):
the texts say "whose unit was already gone" (`orphanTurnedOff`), as for a launchd plist, and the
enablement link is removed. `enable` and setup to on are as before: the first advises an install, the second
installs. Setup to off prints only "Autostart: removed", also where `uninstall` and `disable` warn that the
daemon starts again once a folder is put back: it has no line for a warning after a removal that worked.
With that service off and a link that enables the missing unit left, the uninstall commands said "nothing to
remove" and left it. They now remove it and say "turned autostart off: <path>"; where its folder cannot be
written they refuse first, `uninstall --all` before it stops the daemon, for which `blockedServiceRuns` reports
such a link too (#1133, `TestLeftoverLinksOfAUnitThatIsGone`).
Before #830 a timeout printed `Installed no` for an installed service on every OS.

Connect never starts a daemon. It prefers the validated publisher, then the PID owner.
Windows uses a current-user PID-addressed named pipe and verifies the server process.
`--force` reconnects; ordinary already-connected calls are successful no-ops. Response
and readiness share a bound. Non-Windows transport remains explicitly unsupported, so
help and shell completions hide `connect` there and direct invocation reports that the
command is not yet supported on the platform.

The Windows control server closes its listener with `closeControlListener`, never with one
`Close` call (#1062). In go-winio before v0.6.3 a close is a single value on a channel. When it
meets a connection being set up, the listener takes the value, cancels the pending
`ConnectNamedPipe`, and recognizes only one form of the result: a cancel that lands while the
call is still being submitted returns `ERROR_OPERATION_ABORTED` directly, and a client that has
already left gives `ERROR_NO_DATA`. Either way the listener goes on, the close is lost and
`Close` waits forever. That hung `start()` in its cleanup, mostly after a start that failed
right after the pipe opened (a PID file that cannot be written, a second daemon that lost the
race for it): the process stayed, and its error was never printed. Another `Close` ends such a
listener and frees the lost one, so the helper sends one every 50 ms until one returns, at most
40 times. After those 2 s it gives up and `start()` returns: the accept goroutine, the blocked
closes and the pipe handle are left to process exit, which frees them. Requests in progress at
the stop still have their own limit (`controlRequestTimeout`). The upstream fix needs Go 1.26;
the helper can go when the dependency is upgraded. `TestWindowsControlServerStopReturns` stops
5,000 servers at varied moments; with the single `Close` it failed in every run on `windows-latest`.
It cancels each server's context after `stop()` returned and fails if a goroutine of `startControlServer` is left (#1091).

Status trusts a fresh connected publisher instead of probing Discord and exposes
concurrent PID/publisher faults. Internal command errors are phrased to compose after the
CLI adds its user-facing prefix while retaining proper-noun capitalization.
`watchSnapshot` (`watch --once`) passes `buildActivity`'s result through
`presence.PublishedActivity` before rendering; the live watch model does it itself (#889).
The live watch preview uses the same validated publisher fallback as status and daemon
lifecycle, including when the PID file is unavailable (#509). This matters on Windows:
probing Discord directly while the active-tool daemon already owns IPC can fail and used
to make settings-driven preview rerenders claim Discord was not running even though the
fresh daemon publisher reported an existing connection. A disconnected or stale publisher
still falls back to a direct probe, so an old positive is never cached indefinitely.
`formatDiscordStatus`'s unmatched-error fallback reports `unknown (<err>)` rather than
asserting the specific "Discord is running but unreachable" diagnosis it has not
established; only the sentinel errors that actually mean that (`ErrDiscordIPCUnreachable`)
render that text. A malformed `DISCORD_IPC_PATH` override (`ErrDiscordIPCOverrideInvalid`,
`internal/presence`) gets its own `misconfigured (DISCORD_IPC_PATH override is invalid)`
line rather than falling into either the unreachable or the generic unknown case.

`termp status` reports Discord *connection* health (`Discord: connected`) and the last
activity *publication* result (`Published:` — present only when the most recent publish
attempt was rejected) as two separate facts: classic Discord IPC can permanently reject a
payload (code 4000) while the connection stays healthy, so a rejection was previously
invisible — `status` said "connected" while nothing reached the user's profile (issue
#404). `presence.Writer` reports this through a new `WithPublicationState(func(error))`
option (`internal/presence/writer.go`), fired with the rejection error on a permanent
per-payload rejection and with `nil` once either a later publish succeeds or presence is
cleared entirely (nothing left to reject) — either is what clears a reported rejection,
never merely the passage of time. The daemon persists it in `daemon.json`'s
`publication_ok`/`publication_error`/`publication_at` fields (mirroring `config_ok`) via
`runDaemonDiscordStatePublisher`'s `publication` publisher, and `statusPublicationHealth`
(cmd/termp/main.go) only trusts a fresh record from the currently-running daemon's PID,
matching the existing `statusConfigHealth` pattern.

An unparseable PID file (garbage/non-JSON/non-numeric bytes, or a numeric-but-invalid
record such as a negative PID) is treated like a stale one rather than surfacing the raw
parser error: `readPIDIdentityFromFile` wraps the `parsePIDRecord` failure in the sentinel
`errPIDRecordUnparseable`, and `stopDaemon`/`stopDaemonAndPublisher` remove the file on a
best-effort basis via `removeUnreadablePIDFile` (ownership proven by holding the same
owner/regular-file-validated, locked handle and re-checking `os.SameFile` immediately
before removal, so a file that became parseable — a concurrent writer replaced it — is
left alone) and return `errUnreadablePIDFileRemoved`. `termp stop` prints "removed an
unreadable PID file; daemon is not running" and exits 0 instead of `log.Fatal`-ing the raw
JSON error and leaving the file wedged until a manual delete; `stopRunningDaemon` (used by
autostart disable and full uninstall) treats it the same as "wasn't running" (issue #491).

`openPIDFile` opens with `O_NONBLOCK` on Unix, so a named pipe reaches the regular-file check
and is refused like a folder instead of blocking `start`, `stop` and `status`. A PID file over
1 MiB is unparseable, whatever it holds, and an oversized or non-regular `discord.json` is no
state (#733). Both limits are `usage.MaxStateFileSize`; the longest Windows path takes about
192 KiB of JSON.

Plain legacy PID records remain readable for stale-file cleanup, but a true legacy
record without a process start time never authorizes signaling. New records explicitly
mark an unavailable start time and fall back to executable identity so a live daemon is
not orphaned when process metadata cannot be read; status and connect's PID-file fallback
honor that marker. Publisher/Discord-state records still require their recorded process
start time. Verified records use process start time to detect PID reuse during shutdown
polling.

Setup rewrites enabled service definitions but does not relaunch an already-running
daemon. Config/autostart success survives a completion-only failure and the summary
reports that partial outcome. Completion removal attempts every shell; details live in
[`completioninstall.md`](completioninstall.md). `newSetupModel` runs the resolved
executable through `service.ValidateInstallExecutable` (unforced; setup has no `--force`
equivalent) before autostart is registered; a refusal is wrapped as
`tui.SetupSkipAutostartError`, so setup saves the config, skips autostart, and after the
TUI exits prints the same refusal `termp autostart install` gives on stderr as a warning
without failing (#664). A path that an install refuses for the systemd unit or the launchd plist (`service.ErrRefusedPath`, #941, #968)
ends the same way: `setupLeavesAutostart` wraps the service layer's refusal in the same error.
A failure to resolve the executable at all still fails setup.
Its "is autostart installed" answer is `Installed || ForeignTask` on every OS (#830), so
setup never says "already disabled" for a definition it cannot verify. On macOS a loaded job whose
plist is gone counts too, so start-at-login off removes it (#1012); when there is no plist this
costs one bounded `launchctl print`. When launchd does not say, setup tries the removal and, if
that cannot be confirmed, saves the choices, says autostart "may still be on" and exits 0. When the service
layer refuses to install over or remove such a definition (the returned state has
`ForeignTask`, and the refusal comes before any change), `setupLeavesAutostart` wraps it as
the same `tui.SetupSkipAutostartError`: setup saves every choice, changes no definition, and
exits 0 with the #664 warning. With start-at-login on the summary says "skipped"; with it off
it says "left unchanged and may still be on", and the warning starts with what a live
`StatusContext` shows: start at login "is still on and was not removed" or "was not removed",
followed by the refusal. When that live read gets no answer (`Loaded` is "unknown"), in
either direction, the warning is "autostart could not be checked, so it was left as it is"
plus the state's reason, without the refusal's `--force` advice, which may not work then.
Setup and `termp autostart install` share the service layer's refusal for drop-ins left
without a unit, so setup skips there with the text the command fails with.
A step that fails for a reason that has nothing to do with the other choices ends the same way
(`setupLeavesFailedStep`, #897): the choices are saved, exit 0, and the warning names what is true
and then the error. That is the case when the live state is unknown after the failure (no systemd user
bus, no `systemctl`, `launchctl` refusing every call); when launchd refuses to unload before an install
and no job is loaded (no login session, as over ssh); when `schtasks` refuses `/Create`, `/End` or
`/Delete` (its texts are localized, so a denied call cannot be told from another refusal); and when an
install cannot use the definition's path: its folder is not there after the failure, as with a link that
leads nowhere or a file in the way. "autostart could not be checked, so it was left as it is" is
said only for an error that proves it: `disable` could not connect and printed nothing before that,
`daemon-reload` failed and the unit was put back, `launchctl` refused to unload, or the definition
cannot be removed, which is refused before any change (`State.Unremovable`, #1056). Except for the
last, the service layer has no typed answer for that, so its error text decides. An unknown text gives the careful
message while the live state is unknown; when it is known, an unknown text is a failed setup with
the config restored, on every OS. The careful message, for a change that began
(`SetupSkipAutostartError.Unfinished`, "not finished" on the screen), says that autostart may be on
or off and names `termp status`, which needs no service manager. What `systemctl --user` does to an
enabled unit without a user bus was measured on GitHub's runner and in containers. With systemd as
init (259) every call, `disable --now` included, prints "Failed to connect to user scope bus ..."
and changes nothing. Where systemd is not init, `disable --now` works on the files: 249 and 255
print "Removed .../default.target.wants/termp.service." and then "Failed to connect to bus", exit 1;
257 removes the link and exits 1 with "--now cannot be used when systemd is not running"; 262
removes it and exits 0. So start at login is off there although the step failed, and setup says "may
be on or off". `daemon-reload` failed and changed nothing in all of them, so an install stops there.
Without a definition an install that failed says "start at login was not set up", which does not say
that no job runs.
The saved `start_at_login` is always the user's choice, as in #664 and #830; where it differs from what
is installed, the warning says so. `start_at_login` is read by setup alone, so nothing later acts on the
saved value.
Any other install or removal failure still restores the saved config and fails setup: a definition that
cannot be written, removed or put back, systemd or launchd answering and refusing the unit or the job,
and a new Windows task that does not run. Setup has no time limit of its own for a service manager that
never answers.
`termp uninstall --all` asks `autostartRemovalRefusal` before it stops the daemon, so a refused
removal leaves the daemon running and prints only the refusal. The question is also asked with
`--force`, where only a definition folder that cannot be read (#923), a pipe among the systemd
drop-ins (#1081) or a definition, or on Linux an enablement link (#1094), that cannot be removed refuses
(#1056; termp's own definition refuses for that too, without `--force`). It is answered
from `DefinitionState()`, so on macOS and Linux it makes no service-manager call, except the
read-only status queries when termp's own definition cannot be removed; on Windows
only Task Scheduler knows whose task it is, so it costs one `Status()` there (two `schtasks
/Query` calls for an existing task, one for none).
The explicit commands' refusals are composed without asking the service manager, so they
keep their `--force` advice even when it cannot be reached.
`TestReadOnlyDefinitionAdviceWorks` runs every one of these commands against a read-only foreign
definition (a file, and a link to one), follows what it advises and runs it again (#1005). Where a
forced uninstall could not remove the file (locked on macOS, or in a folder the user cannot write
to), it holds that no command is advised; `termp stop` then names only `termp autostart status`.
`TestUninstallRefusesBeforeItChangesAnything` runs every removing command there, setup included, holds
that nothing was changed and no daemon stopped, does what the text says and runs it again (#1056).
`TestUninstallRefusesWhileEnablementLinkCannotBeRemoved` does the same for a unit linked in a read-only
`*.wants` or `*.requires` folder (#1094). Setup, with start at login off, fails there for termp's own unit
and puts the config back when systemd answers, and saves the other choices ("could not be checked, so it
was left as it is") when it does not; both say what to make writable. For a unit that is not provably
termp's own setup saves the choices and warns, as it does without such a folder.
`TestDisableRefusesWhileEnablementLinkCannotBeRemoved` holds that `autostart disable` of termp's own unit
refuses there too, before any change, and works once the folder is writable (#1120); another unit is
refused first, as foreign. All of this ran against a scripted `systemctl`, not a real systemd.
On Linux a pipe, a socket or a device among the unit's drop-ins, in any of the user's systemd folders
(#1108), makes every command refuse, forced or not, name the file and say to remove it, because termp
never removes a drop-in (#1081). `status` shows
Installed, Loaded and Enabled as "unknown" with that text; `stop` stops the daemon and says that
autostart could not be checked; setup, on or off, saves the choices, exits 0 and says "autostart could
not be checked, so it was left as it is" with the same text.
`TestSystemdIsNotAskedAboutPipeInDropInFolder` runs every command there, removes what the text names
and runs it again.
A regular drop-in that changes what the unit runs counts the same in each of the user's systemd folders
that systemd applies (#1122): every command does and says what it does for one beside the unit, with the
real path, and one that is harmless there is harmless everywhere.
`TestDropInInOtherFolderIsReadLikeOneBesideTheUnit` and `TestHarmlessDropInInOtherFolderChangesNothing`
hold that for every command and folder, and `TestDropInInOtherFolderAdviceWorks` that removing the file and
`autostart uninstall --force` both work. "Check 9" in `linux-systemd.yml` shows it with the real systemd.
After a forced uninstall that had to leave a folder at the definition's path (`State.FolderLeft`)
the first line is "turned autostart off: <path>" instead of "removed autostart: <path>".
`TestAutostartMatrix` runs every autostart-touching command against every definition state
per OS through the real command functions (`status` included) and holds the outcome and the
full list of service-manager calls in `testdata/autostart_matrix_<os>.txt`.
After the screen closes, setup also prints `SetupModel.WideCompletionNote` to stdout, so a
completion line wider than the terminal can be copied whole (#783).

`termp completion` parses its flags before looking for `uninstall`, so `-v`/`--verbose`
works on either side of it. The bash, zsh and fish scripts offer `-v`/`--verbose` only
after commands that accept it, each from its own hand-written list;
`TestFishCompletionOffersVerboseOnlyWhereAccepted` checks the fish list against what the
commands actually parse (#696). After `termp completion`, and `termp completion
uninstall`, all three scripts stop offering `-v`/`--verbose` once a shell name stands
before the cursor, because the command rejects flags there; `-h`/`--help` stays (#710).
The words follow the same rule: after a shell name nothing but `-h`/`--help` is offered,
and after `uninstall` the shell names but not `uninstall` again (#773). A `-h`/`--help`
already typed does not change the offers: the command then prints help and exits 0 whatever
else is on the line. The fish script offers `--all`, `--yes` and `--force` after `termp
uninstall` and `termp autostart uninstall`, which run the same action, but not after `termp
completion uninstall` (#711). After an `autostart` action, bash and zsh offer that action's
own flags and no action word (#816).

What a script offers depends only on the words before the cursor (#834): bash and zsh scan
`COMP_WORDS` and `words` up to the cursor, never the whole line, and fish hides the rest
itself. bash's `COMP_WORDS[COMP_CWORD]` is the whole word at the cursor, or in bash 3.2 the
next word when the cursor stands before it, so the bash script takes the prefix from
`COMP_LINE` and `COMP_POINT` instead; before, TAB before a word inserted that word again
(part of #821). Inside a word, bash's readline keeps the text after the cursor for every
command (`cat fi|le` becomes `cat filele`), so `termp config in|it` becomes `initit`. zsh
moves the cursor to the end of the word first and completes the whole word.

readline replaces the word it passes as `$2`, not the script's prefix. The bash script
therefore offers nothing unless the two are the same (apart from an opening quote): in a
word with a quoted or escaped space, `termp status > ~/My\ `, a match for the part after the
space would delete the rest. It also offers nothing for the file name after a redirection.
The script is registered without `-o default`, so bash does not complete file names there
either. Two limits in old bash: until 4.2 `COMP_POINT` counts bytes, so after a non-ASCII
word TAB may offer nothing when text follows the cursor; and bash 3.2 passes `COMP_CWORD=-2`
for an empty word followed only by spaces (`termp start | `), so the top-level commands are
offered there, as before #834.

`compgen` fails when nothing matches, so every call in the bash script ends in `|| :`, inside
the `$(...)`. Without it, a TAB with no match closed an interactive shell that has `set -e`
(#821). Outside the `$(...)` it would not be enough: with `set -E` the user's `ERR` trap also
runs in the substitution, and what it prints becomes a match. The script sets no shell option,
trap or `IFS`. The zsh script needs nothing: `err_exit` and `err_return` do not change it.

`TestCompletionOffersOnlyWordsTheCommandAccepts` holds one table of cursor positions
(the top level, `uninstall`, `start` and the `config`, `autostart` and `completion` forms)
and checks every script against it. Its `bash` and `zsh` subtests call the generated
function in the real shell; zsh skips the top level, whose `_arguments` needs a live
completion. `zsh fpath` and `zsh source` cover it too: for each position `zshFirstTab`
starts a new interactive zsh on a pseudo-terminal (`zsh/zpty`), loads the script and
presses TAB once. The `every cursor` subtests (`completion_cursor_test.go`) press TAB at
every cursor position of every table line, in one interactive session of each of bash and
zsh, and compare with the same line without the text after the cursor; `cursor table` and
`fish live` check the resulting line of chosen positions. `bash errexit` presses TAB at the
same positions, and on a word without a match after every command, with `set -e` and with
`set -Eeuo pipefail`, `inherit_errexit` and an `ERR` trap: the shell must survive, the trap
stay silent and the result be the same as without them. When the shell does close, the
subtest names the line and ends after two minutes. Every live bash run also fails if a TAB
changes a shell option, a trap or `IFS`. All use zsh's `zpty` as the
terminal. The driver (`driveTerminal`) hangs up at the end and waits until the shell, whose
process id is in `~/pid`, is gone: bash writes `~/.bash_history` as it ends, and did so while
`t.TempDir` was removing its HOME (#1092). Ctrl-D instead of the hang-up made a CI loop stall.
The shell is started with `exec`, so it is the driver's own child and the driver reaps it: as a
grandchild it stays a zombie, and the wait never ends, in a container whose process 1 does not
reap. The wait covers the shell itself, not a job a shell leaves in the background.
`TestCompletionTableMatchesTheParser` runs every expected word through the
command's own parser.
Its `fish` subtest builds termp, runs `termp completion fish | source` in a real fish
and asks `complete -C '<line>'` (#803); `fish_conditions` evaluates the same script in
Go, so it also runs without fish. A shell that is not installed is skipped, unless
`TERMP_REQUIRE_SHELL`, a space-separated list, names it: the Linux `Test` job in `ci.yml`
installs the distribution's fish and zsh and sets that to `fish zsh` (#811). Each OS's
`Test` job repeats this one test with `-v`, so the log shows which shells ran and what they
offered. Windows skips all three real shells. To run it locally with fish installed:
`TERMP_REQUIRE_SHELL=fish go test ./cmd/termp -run TestCompletionOffersOnlyWordsTheCommandAccepts -v`.

Every condition in the fish script calls `__termp_seen`, which the script defines itself: true
when a whole word before the cursor is one of its arguments. fish has a helper for this,
`__fish_seen_subcommand_from`, but in fish 4.0.0 to 4.0.2 (Debian 13, Alpine 3.22 and 3.23) it
also matches the end of a word, so `termp autostart install` offered the flags of `uninstall`
and `termp --verbose start` the actions of `autostart` (#1131). Do not use it, and do not
redefine it: completions of other programs call it. `__termp_seen` asks `commandline -x`, as
fish 4's helper does, and falls back to `-o` in fish 3, which has no `-x`. The Linux `Test` job
runs the `fish` subtest a second time in a Debian 13 container, because the runner's fish does
not have the bug, and a third time in a Debian 12 container, whose fish 3 needs the fallback;
the step fails if an image's fish is no longer 4.0.0 to 4.0.2, or 3. The offers
were also compared once with those of the old script, line by line, on fish 3.6.0, 3.7.0, 4.0.6,
4.2.0 and 4.2.1: none differ. fish 4.0.0 and 4.0.1 were not run. `termp update` does not write
completion files, so a `termp.fish` from before the fix keeps the bug until `termp setup` or
the redirect writes it again.

zsh runs an autoloaded file as the first call of its function, so the zsh script ends by
calling `_termp` when `$zsh_eval_context[-1]` is `loadautofunc`, and registers it with
`compdef` otherwise. Before, the first TAB of every session completed nothing (#831). The
usual `$funcstack[1]` guard is not used: it also matches `source _termp`, which must
register. `zsh_eval_context` exists since zsh 4.3.11. A file written before the fix keeps
the bug until `termp setup` or the redirect writes it again; `.zcompdump` needs no clearing.

For the current session, bash users are told to run `eval "$(termp completion bash)"`, not
`source <(termp completion bash)`: `source` silently loads nothing from a process
substitution in macOS's bash 3.2 (#771). The zsh `source <(...)` form works.
`TestDocumentedBashSessionCommandLoadsCompletion` takes the command from the usage text,
the script header and the README and runs each in the host's `/bin/bash`.

Plain `termp uninstall` remains the start-at-login removal alias and points users to
`termp uninstall --all`. Full uninstall confirms unless `--yes` is supplied, stops and
validates the daemon through the same process-image-aware stop path before deleting
anything, then removes autostart, completions, config, state/cache, and the platform log.
The parsed `all` result flows through command dispatch, so every true spelling accepted
by Go's flag parser, including single-dash and explicit truthy values, suppresses the
plain-uninstall guidance after a successful full uninstall (#516).
The confirmation requires stdin and stdout to pass the operating system's fd-level TTY
query, so character devices such as `/dev/null` cannot enter the Bubble Tea prompt and
stall on EOF. It never deletes the running executable. It reuses install ownership
detection and the resolved generic install directory to print exact Homebrew, Scoop, apt,
detected RPM front-end (`dnf`/`zypper`/`yum`, or `rpm -e`), Go, generic Unix, or Windows
binary-removal guidance. The generic Windows removal command deletes both
`termp.exe` and the companion autostart launcher `termpw.exe` (issue #473), which
the Windows archive ships side by side, so a generic install does not leave the
launcher orphaned; Scoop/apt/rpm removals already take the whole package.
Destructive tests inject paths beneath an asserted temporary
home. Full uninstall also removes the daemon log's rotation lock and three retained
generations. Autostart removal deletes the scheduled task regardless of whether it
targets the launcher or the daemon, so the task is never left behind.

The confirmation shows the question, both answers and the selection, or says the terminal is too
small (narrower than 22 columns, or than 32 in a single row) and ignores every key but Esc and
Ctrl+C (#861). It uses `ConfirmDialog.Screen`; the plan is printed before it, so in a short
terminal the plan is in the scrollback.

The plan shown before the confirmation takes its completion paths from
`completioninstall.UninstallPaths`, the same list the removal uses, so a copy at the fixed
path earlier versions used is named before it is removed (#787,
`TestUninstallAllPlanListsEveryRemovedCompletion`).

A completion file that cannot be removed does not stop full uninstall (#794): it prints each
removed file, goes on to config, state, cache and logs, and returns every failure joined,
each with its path, so the exit status is 1 and neither "All termp-created data was removed"
nor the binary command is printed after it. A second run finishes the job
(`TestUninstallAllContinuesAfterCompletionFailure`). A failure to stop the daemon or remove
autostart still ends the run before any file is deleted. `termp completion uninstall` also
prints what it removed before it returns an error.

Full uninstall stops the daemon twice, around the removal of autostart. launchd (`KeepAlive`)
relaunches the daemon as soon as the first stop ends it, so that stop accepts a changed PID file
when its new owner passes the usual daemon validation, without signalling or removing it (#736).
It does not ask the service manager first: before the removal any definition may relaunch, and
the second stop validates and ends whatever daemon is left. The second stop is strict, like the
one after `termp autostart uninstall` and `disable`, because nothing should relaunch by then: if
another daemon takes the PID file during it, the run ends with an error and keeps that file and
all data (#949). An
owner that does not validate still ends the run before autostart or any file is touched
(`TestUninstallAllSurvivesRelaunchBeforeAutostartRemoval`).

A location that is not a folder, or lies below something that is not one (`XDG_CONFIG_HOME` set
to a regular file, a pipe or a link to a file), holds nothing of termp's: full uninstall treats
it like a missing folder, never touches what is there, and exits 0 (#886,
`TestUninstallAllTreatsNotAFolderAsClean`). The check is `errors.Is(err, syscall.ENOTDIR)`; on
Windows that constant is "path not found", which `os.ErrNotExist` already matches. It is needed
in the file removal, in `stopDaemonAndPublisher` (the PID file is below `XDG_RUNTIME_DIR` or the
cache folder; a daemon found through `discord.json` is still stopped, and `termp stop` says "daemon
is not running") and in the service `Uninstall` (the systemd unit is below `XDG_CONFIG_HOME`).
`autostart disable` and `autostart enable` also act as for a missing definition there (exit status,
calls that change something, `disable` still stops the daemon; macOS `disable` makes one more
read-only `launchctl print`), but an install would fail, so they print "autostart not
installed: <path> is not a folder; move or remove it to set autostart up" instead of the advice to
run it; `disable` adds "(nothing to disable)" (#913, `autostart_blocked_path_test.go`). For a link on
the path that leads nowhere they say "<link> is a link that leads nowhere; remove it, or restore what
it points to, to set autostart up" (#1061; `service.md` says which link). `autostart install`, with
and without `--force`, fails with the same sentence alone, and setup quotes it after "start at login
was not set up: " or, with the job loaded, "autostart was left as it is: " (#1089). For a loaded
launchd job the same sentence replaces the install half of the advice, and `enable` still names
`termp autostart uninstall`, which works there.
For a link loop, or a chain of too many links, the sentence is "<link> is a link that leads in a circle,
or through too many links; remove it to set autostart up" (#1084). On macOS the commands act there as
above; on Linux `enable` fails with it, and with the service not running `disable` fails with it and leaves
the daemon alone (#1118 for a running one), while `uninstall` and `uninstall --all` find nothing to remove, as
below a file (#1127). Beside a loop in the unit's own place they remove the link that enables the unit and say
"turned autostart off: <path>" with the sentence as a "Warning:"; when its folder cannot be written they refuse
before the daemon is stopped (`TestUninstallBelowABlockedPathWithTheServiceOff`).
Permission errors and every other failure still end in exit 1.

When something is at a data folder's path but it is not a folder or a link to one (a file, a pipe,
a socket, a link to a file, a dangling link), `notATermpFolder` makes the plan list it as `Will keep
<label>: <path> (it is not a termp folder)` below what goes, and the result says `Kept ...` with the
same reason (#912, `TestUninstallAllReportsPathsThatAreNotTermpFolders`). A path with nothing there
keeps the `Removed` line. A link to a termp folder is removed, and the emptied folder it points to
stays. The log and PID file paths need no such check: whatever is at them is removed, or the run
fails.

Automatic updates are asynchronous and non-interactive; the no-sudo rule is absolute for
them (an unattended update must never invoke `sudo`), so the destination-writability
preflight below is narrowly fail-*closed*, not fail-open. Unix generic installs preflight
the resolved running executable's directory (`genericAutomaticUpdatePreflight`,
`cmd/termp/update_elevation_unix.go`) via `unix.Access(dest, W_OK)` and record a skipped
reason when it is not writable. Only two outcomes let the updater proceed: the access
check succeeding, or the destination not existing (`ENOENT`) — `install.sh`'s own
`[ ! -d "$bindir" ]` guard fails that case closed itself before ever reaching its `sudo`
branch, so it is safe to let the updater run and report the failure. Every other errno,
`EACCES` (unwritable permissions) and anything else including `EROFS` (a read-only
mount), skips with `automaticUpdateElevationError`. This closes issue #495: `unix.Access`
and `install.sh`'s `[ -w "$bindir" ]` write probe share `access(2)` semantics, so a
non-EACCES-unwritable directory (chiefly a read-only mount) that used to fail *open* here
would reach `install.sh`, fail the same write probe there, and hit its `sudo mktemp`/`cp`/
`mv` escalation branch for a non-interactive automatic update — exactly the sudo-on-
unattended-update the rule forbids. A read-only mount cannot be created in the sandbox
this was verified in, so the fix is pinned by an injected-errno unit test
(`TestAutomaticGenericUpdateSkipsOnNonEACCESUnwritableErrno`, `EROFS` via a stubbed
`genericInstallDirAccess`) alongside the existing `EACCES`-skips and `ENOENT`-proceeds
(`TestAutomaticGenericUpdatePreflightFailsOpen`) tests, not an end-to-end RO-mount repro.
An install-directory *resolution* failure (`genericUpdateInstallDir` erroring, e.g. the
running executable can no longer be resolved) is unrelated to writability and remains
fail-open via a separate `automaticUpdateInstallDirError` path — the installer reports and
persists that failure itself. Generic Windows installs record an unsupported-platform
skip; Go and Homebrew installs remain eligible. Scoop- and Debian/RPM-owned installs
record a managed-package skip without invoking an updater. Automatic Unix commands use
a separate process group so timeout cancellation terminates their full process tree.
Interactive `termp update` commands stay in the foreground process group, allowing
`sudo` in both generic and deb/rpm updates to read from the controlling terminal.
Attempts are visible in
`termp status` under `Updates > Automatic`, gated by `automaticUpdateStatus`/
`automaticUpdateFailure` (cmd/termp/main.go). The recorded failure/skip is retired the
moment it is no longer true, not only when some future automatic attempt happens to
succeed (issue #418): it is suppressed once the running version is no longer older than
the recorded target — covering a later automatic success, a manual `termp update`, a
package-manager upgrade, or any other way the user reached that version — and it renders
nothing at all while `auto_update` is disabled, since the section describes automatic-
update behavior that is not currently running. `runAutomaticUpdateWithStatePathForPlatform`
(cmd/termp/update.go) additionally erases the stale record outright rather than leaving
the stale JSON sitting in the cache indefinitely.

**Copies built by `go install` (#762).** `go install module@vX.Y.Z` stamps no version; the
release is only in the build info. `main` sets `version` from it once (`releaseVersion`), so
the checker, `termp update`, the daemon, its log line and `termp status` all see the release
`termp version` shows, and sets `builtFromSource`. A stamped version always wins. Which module
versions count is `updatepkg.IsReleaseModuleVersion`, see [`update.md`](update.md); any other
build stays `dev` and is refused. A clean `go build` at a release tag counts as that release.
On these copies `auto_update` runs `go install`, but only if the daemon finds `go`, which a
login service usually does not:

| Daemon with `auto_update` on | `Automatic` row |
|---|---|
| binary in a known Go bin directory, `go` found | as for any other method |
| the same, no `go` on `PATH` | `failed`: `exec: "go": executable file not found`, run `termp update` manually |
| Go bin directory set only in the shell (`GOBIN`, `GOPATH`), so detected as generic | `skipped` (`automaticSourceBuildError`), run `termp update` manually |

termp does not look for a Go toolchain elsewhere: unlike `brew` (#708), its path does not
follow from the executable's. The skip keeps `install.sh` from replacing a source build
unattended; `termp update` typed on a copy outside the Go bin directories does use it.
Pinned by `cmd/termp/go_install_version_test.go`.

**Update-check opt-outs (#463).** There are two, and since #463 they are *exactly*
equivalent in effect:

- `update_check = false` in config, and
- the `NO_UPDATE_CHECK` environment variable being **present**, whatever its value
  (`NO_UPDATE_CHECK=` counts — that is how shells usually spell "off").

Either one makes `runAutomaticUpdateWithStatePathForPlatform` (cmd/termp/update.go)
return immediately. Precisely: no release lookup, no cache write, **and no state-file
mutation** — `retireStaleAutomaticUpdateAttempt` does not run. The env opt-out is tested
at this call site with `updatepkg.DisabledByEnv()` even though `Checker` already enforces
it internally; that inner gate stops the network call but not the retirement that follows
it, which is the asymmetry #463 reported. "Made no network call" and "did nothing" are
different promises, and a user who sets `NO_UPDATE_CHECK` asked for the second.

The accepted cost: while either opt-out is in force a stale automatic-update record is
not retired, so `termp status` may keep showing a failure for a target that is no longer
on offer. This was already true of `update_check = false`, it is recoverable (unset the
opt-out and the next daemon start clears it), and nothing else in the system can act on
the record while checks are off anyway.

Pinned by `TestAutomaticUpdateOptOutsLeaveStateAlone` plus its control,
`TestAutomaticUpdateRetiresSeededStateWithoutAnOptOut`
(cmd/termp/update_optout_symmetry_test.go). The control is load-bearing: retirement draws
no conclusion from an empty cache, so the pre-#463 opt-out test — which seeded only an
attempt record and no cached latest — reported "not cleared" under either behaviour and
pinned neither. The opt-out cases therefore seed a **non-empty** cache and the control
proves that state really is retirable.

**Update completion and the stale daemon (#584).** On Unix, replacing the file a
process is executing leaves that process on the old inode, so `termp update` swaps the
binary while the running daemon keeps publishing with the old code. `termp version` and
`termp status` then both report the new version and the report is wrong about the thing
actually talking to Discord. Nothing on screen said so, and a successful update printed
only `Updating termp from X to Y...` and returned, which reads like an interrupted
command.

Two surfaces carry the fix, one per path:

- **Manual (`termp update`).** `printUpdateComplete` (cmd/termp/update.go) prints
  `Updated termp from X to Y.` after each path that actually performed an update: the
  generic/Homebrew branch and the system-package branch. The paths that only print
  guidance (Scoop, and the Windows generic/archive case, which cannot replace a running
  `termp.exe` at all) deliberately do not print it, because no update happened there.
  The second line, naming the running daemon and the commands to restart it, prints only
  when a daemon is running, so a user with none is not told to restart something that is
  not there. An installer that exits 0 is not enough for either line:
  `confirmManualUpdate` first asks the binary on disk for its version with the daemon's own
  `checkNextDaemon`. If the release is not there, or the new binary does not run, the
  command prints the same retry hint (package installs: the manual instructions) and error
  as a failed install and exits non-zero (#761). One hint differs: a Homebrew install whose
  binary did not change is told `brew update && brew upgrade ...` (see **Stale tap** below).
- **Automatic (daemon).** That path has no user attached: its stdout is a log file, and
  its notice went to `debugf` where nobody saw it. It cannot print to a person, so the
  recorded success is the carrier and `termp status` renders it until the daemon restarts.
  `automaticUpdatePendingRestart` (cmd/termp/main.go) shows the notice on the existing
  `Automatic` row when all four of these hold: a daemon is running, the last recorded
  attempt's installer succeeded (including `Unapplied`), this binary is no longer behind the attempted target, and the running
  daemon demonstrably started **before** the attempt (see **Start-generation evidence**
  below). A recorded **failure** still takes precedence on that row, being the more
  actionable of the two.
  A development build (`dev`, `git describe` or snapshot stamped, see [`update.md`](update.md))
  is never "behind", so its own version proves nothing. There `attemptSeenOnDisk` replaces the
  third condition: the record is a success or `Confirmed`, or a `LastUpdate` at least as new as
  the attempt names the target or newer (#934). Otherwise it prints no row, not the release
  build's "failed" one: the record cannot say whether a package manager has replaced the binary
  since. A plain failure or skip gives no row from a development build either. The same goes
  for a confirmed update whose later restart check timed out: that rewrites the record as
  unconfirmed with a time after `LastUpdate`, so a release build at the target says to restart
  and a development build prints no row.
  Where termp never updates itself (Scoop, a Windows archive, a system package) a release build
  prints a "skipped" row that points at a manual update; off Windows `status` does not detect
  the install method, so only from a recorded skip. A development build prints none, because
  `termp update` refuses it (#957).
  The row names `termp stop` and `termp start` unless the record carries `RestartPending`
  (#763). `runPeriodicAutomaticUpdate` sets that when it arms a non-nil `updateRestart`, so
  the row promises an automatic restart only when the daemon has one waiting:

  | State, with the release on disk and a daemon from before the install | `Automatic` row |
  |---|---|
  | armed, waiting for its moment | the daemon switches by itself when no tool is detected or the featured tool changes |
  | restart tried and refused (`Unapplied`), or restarts off in this process after a refusal | run `termp stop` then `termp start` |
  | Windows (nil `updateRestart`) | run `termp stop` then `termp start` |
  | installed, not confirmed yet (seconds; `Unapplied`, #828) | run `termp stop` then `termp start` |
  | not confirmed, status printed by a development build (#934) | no row |
  | Scoop, Windows archive or system package, status printed by a development build (#957) | no row |
  | `auto_update` off, config unreadable, no daemon, or a daemon started after the install | no row |

**Start-generation evidence for the pending-restart notice (#606).** As shipped for #584
the notice was inferred from two on-disk facts only -- a retained success record and a
binary at or above the recorded target -- and had no evidence about the running process at
all. Those two facts are identical in two different real states: the daemon still running
pre-update code (notice correct), and a daemon the user already restarted whose record was
never retired (notice wrong, and restarting does not clear it because restarting is not
what clears it). The design leaned on retirement at daemon start, but retirement is
skipped outright while either update-check opt-out is in force (#463, and reopening that
is an owner decision) and is best-effort otherwise, so a record can outlive the restart
indefinitely and the wrong notice repeats on every `termp status` forever.

The fix gives the check evidence about the daemon itself. The PID record now carries
`started_at`, the wall clock the daemon stamped when it claimed the PID file
(`daemonPIDRecord.StartedAt`, written in `writePIDOwnedWithHook`). The existing
`start_time` field cannot serve this: it is an opaque platform-specific value (Darwin
epoch microseconds, Linux jiffies since boot, a Windows FILETIME) comparable only to
itself, so ordering it against a recorded `AttemptedAt` is not portable.

`daemonPredatesAutomaticUpdate` (cmd/termp/main.go) prints only against affirmative
evidence and **fails toward silence** everywhere else, because the two failures are not
symmetric: a missed reminder costs one delayed restart, a wrong one is an unbounded loop of
advice that provably does nothing. Silent when the recorded daemon start is zero (an older
PID record, or a daemon located only through the Discord-state fallback, which carries
process identity but no wall clock); silent when `AttemptedAt` is zero; silent when
`AttemptedAt` is stamped after `now`, since a record from the future means a clock moved
and neither timestamp can order anything; and silent on equal timestamps, which are at
least as consistent with the post-update daemon. Only a strictly earlier daemon start
prints.

`status` therefore reads the whole record through `statusDaemonRecord` (a
`statusDaemonPID` that returns more than the PID) and passes a `runningDaemonEvidence`
value rather than a bare `daemonRunning` bool.

Pinned by cmd/termp/update_pending_restart_evidence_test.go. The #584 positive case is
still pinned by `TestStatusReportsAnAutomaticUpdateAwaitingRestart`
(cmd/termp/update_notice_test.go), which was not weakened: it now supplies a daemon start
before the attempt so the assertion still describes the state it is about.

**There is no `termp restart`.** The guidance names the two real subcommands,
`termp stop` then `termp start`. `TestUpdateRestartGuidanceNamesRealCommands`
(cmd/termp/update_notice_test.go) pins that, and fails loudly if a `restart` command is
ever added so the copy gets revisited rather than silently going stale.

`termp update` still never restarts the daemon. The daemon moves itself onto updates it
installed; see **Automatic restart after an update** below (#686, which replaced the #584
"out of scope" decision for the automatic path only).

**Automatic restart after an update (#686).** `cmd/termp/update_restart.go`. With
`auto_update` on, a daemon that has installed a release restarts onto it when no tool is
detected or the featured tool's ID changes, whichever comes first.

- *Mechanism:* `replaceDaemon` calls `syscall.Exec` on the stable invocation path
  (`daemonExecutable`) with the same arguments. One mechanism covers launchd,
  systemd and `termp start`: the PID never changes, so a supervisor sees no exit and there
  is never a second daemon. Exiting and being relaunched was rejected: `Restart=on-failure`
  ignores a clean exit and nothing relaunches a hand-started daemon. Windows has no exec
  and gets a nil `updateRestart`, which never restarts.
- *Path:* `start` resolves that path once (`pinDaemonExecutable`, calling
  `service.ResolveExecutable`), and both the version check and the exec use it. A `termp`
  that appears earlier on PATH after the start is never run (#827). The path is absolute
  but links in it are not followed, so a Homebrew link still leads to the new version. If
  the path is gone at update time, the check fails and the old daemon keeps running.
  Commands other than `start`, such as `termp update`, look the path up when they need it.
- *Moments:* `updateRestart.observe` is fed every detection by `run` and never blocks;
  `arm` covers "already idle", because detections arrive only on change. The first
  detection is a baseline, not a change. Moments are handled on the
  `runPeriodicAutomaticUpdate` goroutine, so a restart cannot interrupt an install.
- *Stale moments (#867):* a buffered moment only says to look. `approve` asks `safeNow`
  before and after the version check: no tool detected, or the featured tool changed less
  than `restartChangeWindow` (2 s) ago. A tool change seen during an update refresh, which
  can be a five-minute install, is stale when the refresh ends (`refreshDone`); being idle
  is not. A refused moment keeps the restart armed for the next idle or changed tool.
- *Presence off (#879):* the daemon does not scan then, so it reads as idle and a pending
  restart goes ahead even with a tool open. Nothing is shown on Discord at that time. The
  anchors kept in memory for that tool are lost with the old process, so its elapsed time
  starts again when presence comes back. What an off period changes without a restart is in
  [`detector.md`](detector.md).
- *Refused moments:* `approve` skips the restart while `auto_update` is off or the config
  is unreadable, also when that happens during the version check, but keeps it armed. `run`
  calls `configReloaded` after every reload it accepts, which is a new moment if the daemon
  is idle, so the restart follows the config fix with no tool opening or closing (#824).
  With a tool open, a reload is no moment. Each reload causes at most one attempt of its
  own, and the first approval ends the loop that could make another. While the file
  refuses, `termp status` prints no `Automatic` row.
- *Confirmation:* `checkNextDaemon` runs `<path> --version` after the install and again at
  the moment. It accepts the target or newer, because Homebrew can install a release
  published after the cached check. **Every future release must keep `termp --version`
  printing `termp <version>` first**, and must keep accepting the daemon's own `start`
  flags, or older daemons cannot move onto it.
- *Loop guard:* `installedReleases` seeds the per-process install dedupe from the recorded
  attempt, so a release confirmed on disk is never installed again by a later daemon. An
  installer that *failed*, or that exited 0 while the binary on disk stayed old or could not
  be checked (`Unapplied` without `Confirmed`, #760), is tried again at the next daemon
  start, once per start. A restart needs `checkNextDaemon` to have seen the release on disk,
  so such an install never causes one, and the success recorded before every restart is
  what the new process seeds its guard from. No record claims more than is known (#828): when
  the installer exits 0 the attempt is written as `errUnconfirmedUpdate` (`Unapplied`), and
  only `confirmAutomaticUpdate` turns it into a success, after writing `LastUpdate`. A daemon
  that ends in between, killed or stopped, therefore leaves an attempt the next start
  retries; the shutdown path writes nothing. A failed confirmation or exec is not retried
  in that process. The reason goes to the daemon log and `update-check.json`
  (`automatic_update.error`). `termp status` shows it only while the binary on disk is
  still older than the target; once the target is on disk (always so after a failed exec)
  it says only that the daemon is still on the previous version and to stop and start it.
- *PID handling:* the PID file stays in place through the exec, so there is no gap for a
  concurrent `termp start` or `stop`. `TERMP_REPLACED_PID` tells the new process that a file
  naming its own PID is its own; it drops the file and writes a new one with a new
  `started_at`. No executable path is compared. The variable replaces any inherited one
  (`replacementEnv`) and `dropReplacedPIDFile` unsets it on every start, so a stale value
  cannot make the restarted daemon refuse itself and children never see it (#826). The file
  must also name this process, so a stale value equal to a reused PID frees no live daemon's
  file. `discord.json` also survives and names the
  same PID, so `knownDaemonRecord` ignores a state that names the current process.
- *When it cannot go ahead* (exec fails, or another daemon owns the PID file): `start` calls
  `run` a second time on the old code, with restarts off for that process. Everything `run`
  creates is per call; what outlives it is the config manager and its watch, the control
  server, signal handling, the log and the PID file, which `start` sets up once. The control
  server's writer is swapped under a lock (`daemonControl.setReconnector`).
  `TestDaemonSurvivesARestartThatCannotGoAhead` covers both cases under `-race`.
- *Manual update under a running daemon:* if the release is already on disk, the daemon's
  next check skips the installer, keeps the recorded update time, and arms the restart.
  That holds only for a release this daemon has not tried yet: after a failed, skipped or
  `Unapplied` attempt the dedupe ignores it, so the user has to stop and start the daemon.
- *Limit:* a daemon started by hand on Linux from a Homebrew install has the versioned
  Caskroom path as argv[0] (`/proc/self/exe` is resolved), so confirmation fails and it
  keeps the manual-restart reminder.
  Likewise, `termp update` run by its full versioned Caskroom path reports "could not be
  confirmed" after a real upgrade, because that path is gone; plain `termp` is unaffected.
- *Last update:* automatic and manual updates that are confirmed on disk write
  `LastUpdate`; `termp update` prints it as `Last updated: v0.1.5 on 2026-12-29 18:40`.
  If the daemon ended before it could confirm, `settleUnconfirmedUpdate` writes it later with
  the install time, once exactly that version is seen: at the next daemon start or the next
  `termp update` (#828). That record has an empty `previous_version`, which nothing displays.

`TestInstalledUpdateRestartsTheRealDaemon` runs real binaries through all three start
modes, and a typed bare `termp` with another one landing earlier on PATH, with a stand-in downloader and the test process as supervisor. Real launchd and
systemd are not exercised.

Daemon detection here reuses `statusDaemonPID`, not `knownDaemonPID`. The two agree on
the PID file, which is the primary source, and differ only in the fallback: `statusDaemonPID`
additionally requires the daemon's Discord state file to be fresh. That bound is the
right one because the message is a claim about the machine that should match what the
user reads back from `termp status` a second later, and because it errs toward silence:
a stale state file cannot make the updater assert a daemon that status calls stopped.

**Stale automatic-attempt clearing (#418, #458).** `retireStaleAutomaticUpdateAttempt`
(cmd/termp/update.go) owns the rule and runs on every daemon startup where neither
update-check opt-out is in force (see **Update-check opt-outs** above),
*before* the `auto_update` branch — a record recorded while
automatic updates were enabled and then stranded by turning them off (often *because*
they failed) is exactly the case that has to clear (#458 cause 1, gate moved in #459).
A recorded **failure** is stale when either:

- the running version already satisfies the target (`!IsNewer(current, target)`), the
  original #418 rule; or
- the release source is not offering the target
  (`!SameVersion(target, latest) && latest != ""`), added for #458 cause 2.

A recorded **success** is now reached by this pass too (#584). It is stale under the
first rule only. `clearStaleAutomaticUpdateAttempt` used to skip every success before
consulting the predicate, on the reasoning that nothing rendered one; something does
now (see **Update completion and the stale daemon** below), so the skip moved out of
the helper and into the predicate. The second rule deliberately does not apply to a
success: a successful install superseded by a newer release is still an install the
running daemon has not picked up, and clearing it would silently drop the notice.

A daemon from a development build uses neither rule (#956). It is never behind a target, so
the first rule used to make it delete every record, a release daemon's true failure included.
It now clears only a record that `attemptSeenOnDisk` accepts (see **Automatic (daemon)**
above) and leaves the state file untouched otherwise, a superseded target included: the next
release daemon retires or replaces that record.

The second rule exists because the first alone cannot retire a target that is bogus:
the reporter's cache held `target_version: "1.1.0"`, which is not a real release and
sorts newer than every shipped version, so `!IsNewer` was never satisfied and the record
was immortal.

`latest` is the version this run's check reported, falling back to
`updatepkg.LastKnownLatest(statePath)` when the check produced no result. **That fallback
is load-bearing, not a nicety:** `Checker.Check` returns `ok == false` whenever the
running version is already current, so a rule written only against the check's own
result never executes in the exact state the reporter's machine was in (latest release
== running version). A `latest` of `""` means no successful check is on file — an
unreachable release source is not evidence a target is gone — and no clearing conclusion
is drawn from it.

Deliberate asymmetry: this errs toward **preserving**. A failure for the version still
being offered is kept, because that is a real failure `termp status` is the place to
learn about; only a target the source is demonstrably not offering is deleted. Nothing
is inferred from silence. A successful attempt record (`Error == ""`) is kept while the running
version is behind its target and cleared by the first refresh of a daemon that is not (#584),
a development build's included (#956).
Clearing stays best-effort throughout: read and write failures are logged via `debugf`
and never propagate, so nothing here can delay or fail daemon startup.

Interactive
`termp update` on a Scoop install prints the available-version header and
`To update: scoop update termp` guidance without a system-package preamble, an
`Updating...` line, stderr output, or an installer command. For a known Debian/RPM-owned
install it downloads the exact-tag, architecture-specific release package and
`checksums.txt` into private temporary files, verifies SHA-256 fail-closed,
and then runs `sudo apt install -y <file>` or the detected RPM front-end command
(`dnf`/`zypper`/`yum`/`rpm`, probed in that order). It never uses
the generic installer or writes to `/usr/local/bin`. The interactive package path requires
stdin to pass a real fd-level TTY query rather than accepting any character device. When
sudo, the package manager, or a TTY is unavailable, package ownership is ambiguous, or
download/checksum/install fails, the command reports the reason and prints the existing
exact-tag GitHub release download and local apt or detected-RPM-front-end instructions.
Automatic/background updates never enter this path and continue to record a
managed-package skip with zero commands. A failed executable update
prints the exact retry command for Homebrew and Go, while a non-Windows generic failure
says to resolve the reported error and retry `termp update`. A Windows generic (archive)
install is a permanent platform limitation rather than a transient failure — Windows locks
a running executable — so `runUpdate` never attempts `PerformUpdate` for it: it skips the
misleading `Updating termp from X to Y...` line and prints non-runnable `To update:`
guidance (tag-pinned `go install ...` plus the GitHub releases/latest URL) with no retry
line and exit code 0, matching the Scoop path's exit-0 convention (issue #389). Update
notices label multi-step system-package instructions `To update:` rather than `Run:`.
They print `termp update` for generic installs, preserving the resolved executable
directory; Homebrew and Go notices print direct package commands under `Run:`.

**Stale tap (#789).** With an old local copy of the tap (`HOMEBREW_NO_AUTO_UPDATE`, or a
long `HOMEBREW_AUTO_UPDATE_SECS`), `brew upgrade` exits 0 and changes nothing, so repeating
it never helps. termp prints `BrewRefreshCommand` (`brew update && brew upgrade ...`) for
Homebrew in three places: the `termp update` retry hint and the failed `Automatic` row, only
when the reason is that the binary on disk is unchanged (`installerChangedNothing`, which
matches the recorded text; `status` detects the install method only for that reason), and always in the "Update available" notice of `termp status`
and `termp version`, because a user who ran `brew upgrade` by hand leaves no record. Every
other failure keeps `brew upgrade ...` and "run `termp update` manually". termp itself never
runs `brew update`, which also refreshes the user's other taps.

Updater and installer curl downloads allow 10 seconds to connect and 300 seconds total;
the installer's wget fallback uses a 10-second timeout and one attempt. These per-transfer
bounds do not add a deadline to interactive `termp update`: its context remains
deliberately unbounded so `sudo` can wait indefinitely for a human password prompt,
preserving the issue #382 contract.

Homebrew updates run `brew upgrade polter-dev/tap/termp` without `--cask`. Homebrew
resolves the fully qualified token to the GoReleaser-published Cask; the orphaned
hand-written Formula draft was removed under #303.
Homebrew Cask installs, Scoop's post-install hook, and deb/rpm postinstall scripts use
the same prominent, fixed-width ASCII setup-box treatment; the generic installer uses
an adaptive-width counterpart. Homebrew prints Cask caveats unindented at column 0, so
the box renders intact, but `Cask::Installer#install` prints them before fetching,
staging, installing artifacts, and running the quarantine hook. The Homebrew box
therefore tells users to run setup after Homebrew finishes; the post-install surfaces
retain their installed/run-now wording. For a single-cask install, Homebrew's final
message collector does not reprint caveats, so the
binary's config-missing first-run card remains the Homebrew user's only setup reminder
at invocation time. GoReleaser's caveats templating trims authored padding blank lines;
Homebrew instead emits one trailing blank line through the installer's caveats heredoc.
The deb/rpm package script always exits successfully so guidance cannot break an
install.

CI runs Staticcheck 2025.1.1 in its own pinned job. It also snapshot-builds and installs
the real deb and rpm artifacts in digest-pinned
`debian:stable`, `fedora:latest`, and `opensuse/leap:latest` containers. Before the
detection probe runs, the job plants a disabled stub for the *other* package tool (`rpm`
on the debian job, `dpkg-query` on the fedora/openSUSE jobs) into `/usr/sbin`, never
`/usr/local/bin`. Without that
stub, `classifySystemPackage`'s tool-presence fallback alone reproduces the expected
`debian`/`rpm` answer in these images (each image ships exactly one of the two tools),
so the assertion could pass even if live ownership detection were completely broken.
With both tools appearing present, the fallback always resolves to `system-package`, so
a `debian`/`rpm` result from the package-owned `/usr/bin/termp` probe can only come from
a real, successful `dpkg-query`/`rpm` ownership query. `DetectInstallMethod` only calls
into ownership detection when the executable path is exactly `/usr/bin/termp`, so the
job's negative control has to run there too: it purges the package (removing both the
ownership record and the file), places the probe at `/usr/bin/termp` by hand, and asserts
detection now reports `system-package` for that same path once neither tool owns it. It
then reinstalls the real package and re-checks the positive `debian`/`rpm` result before
restoring the packaged binary, so ownership is genuinely back in place for the update
exercise below. That binary is a snapshot, so the job asserts `termp update` refuses it as a
development build without asking the release source (#933). A CLI stamped `0.1.4` then replaces
it at the same path, which the package still owns, and uses a local TLS release
stub with outbound networking disabled; the job asserts a redirected update refuses
before `curl` and leaves `/usr/local/bin` unchanged. Because the containers run as root,
this does not cover an interactive sudo password prompt (#382), which needs a pty and a
human. It also cannot cover #364 shadowing on a *successful* update: the update here is
always refused, so the `/usr/local/bin` before/after snapshot only proves a refused
update writes nothing — it compares empty to empty, not a real shadowing binary against
the package-managed one.

Every rpm-method leg sets a matrix `rpm_frontend` and asserts it is non-empty before
proceeding, so a typo'd or omitted matrix key fails loudly instead of silently skipping
the front-end exercise below and passing having installed nothing (#406). The fedora leg
(`rpm_frontend: dnf`) and the openSUSE leg (`rpm_frontend: zypper`) each remove the RPM
and install the real unsigned snapshot artifact with their claimed front-end, then
re-run the package-ownership assertion and additionally assert `DetectRPMManager()`
(printed by the probe binary's `rpm-manager` argument) equals the claimed front-end, so
the leg proves the manager termp would actually pick, not just the broader install
method (#405, #406). The fedora leg runs `dnf install -y`, matching the updater argv.
`opensuse/leap:latest` ships zypper >= 1.14, so the openSUSE leg's primary install runs
`zypper --non-interactive install --allow-unsigned-rpm`, the exact argv `rpmInstallArgs`
selects on that platform (#407) — this is now the observed path, not a reasoned one. It
then also reinstalls with the older global `zypper --non-interactive --no-gpg-checks`
flag as a secondary check, confirming a current zypper still accepts it; that is
regression coverage for the fallback flag's continued acceptance, not a substitute for
real zypper 1.13 coverage, which does not exist (see `update.md`'s open gap). A
`yum`/CentOS 7 leg was considered but skipped as lower priority; the `yum)` case arm in
the script is unreachable scaffolding until such a leg exists.

The installer labels `termp uninstall` as a login-only action rather than implying that
it removes the binary. It resolves one tag for archive/checksum, prefers
`https://termp.polter.sh/dl/curl/{os}/{arch}/{tag}`, and falls back to the tag-pinned
GitHub asset. Every fatal installer path prints the advertised fetch-and-pipe retry
command, with explicitly supplied `VERSION`, `BINDIR`, and `TERMP_DOWNLOAD_CHANNEL`
preserved immediately before `sh`; atomic staging prevents failed installs from leaving
a partial destination binary.
Tag runs create a draft release (`release.draft: true`) and attach the generated Cask and
Scoop manifest without writing the tap or bucket. Only `release.published` triggers jobs
that verify the release is public, download those exact generated files, and update the
tap and bucket with sha-comparison idempotency.
Before a tag is pushed, the manually dispatched **Verify release secrets** workflow
checks that each cross-repository publishing token is present, can see its configured
target, and has `permissions.push` access without writing to that repository. Its token
probes run in separate steps and report every invalid token in one run.

`run()`'s daemon loop has exactly two goroutines that touch usage state: the
detection-translation goroutine (throttled `saveUsage(false)` after each non-empty scan)
and `run()` itself (the forced `saveUsage(true)` once `writer.RunActivities` returns).
Those two share `lastUsageSave`, an unsynchronized `time.Time`. They are safe only
because `finalizeAfterTranslator` waits on the translation goroutine's `translatorDone`
channel before the forced save. That wait is load-bearing: `RunActivities` returns on
either a closed `activities` channel (the goroutine has already returned) *or* plain ctx
cancellation, and cancellation alone does not stop the goroutine, so without the wait the
forced save can run while a throttled save is in flight (#593). The wait cannot deadlock,
because every blocking point in that goroutine selects on `ctx.Done()`. The ordering is
pinned by `cmd/termp/usage_save_ordering_test.go`, whose `-race` case reports a data race
on a `lastUsageSave` stand-in if the wait is removed.

`run()` also awaits the detector goroutine itself (`det.Run(ctx)`'s returned channel,
`detections`) before returning, via `awaitDetectorShutdown`. Without it, `finalizeAfterTranslator`
only guarantees the translation goroutine has stopped — that goroutine's own `ctx.Done()`
case returns without draining `detections`, so on SIGTERM `run()` (and therefore `main()`)
could exit before the detector's deferred episode-store save
(`internal/detector.(*Detector).run`, which calls `saveEpisodes(episodes)` before its
`defer close(out)` runs, since defers execute LIFO and `close(out)` was registered first)
had actually happened. `awaitDetectorShutdown` drains `detections` until the detector
closes it — but unlike the translator's wait above, this one is bounded, not guaranteed to
return: `listProcesses` (`internal/detector/detector.go`, called at the top of every scan)
takes no context and is an ordinary blocking call rather than a `select`, so a scan stuck
there leaves the detector unable to observe `ctx.Done()` until it returns, which would hang
this drain — and daemon shutdown — indefinitely. An earlier version of this fix claimed the
wait "cannot deadlock" by analogy to `finalizeAfterTranslator`; that analogy does not hold,
because the translator only ever blocks on channel selects while the detector blocks on a
real syscall. `detectorShutdownTimeout` (`cmd/termp/main.go`, 3s) bounds the wait instead:
if it fires, `awaitDetectorShutdown` gives up, logs that the episode save may not have
completed, and lets `run()` return rather than hang the process on exit. Loss on the
ordinary path (the wait completes before the timeout) was already bounded (incremental
episode saves happen on every `episodesChanged` scan, so at most one scan interval of
`LastAtime`, plus a possible orphaned `presence.json.tmp-*` scavenged after an hour); a
timeout firing adds, at most, the loss of whatever the detector's deferred save would have
captured — this is a low-severity correctness fix, not a data-loss emergency, but it closes
the same "goroutine never awaited on shutdown" defect class as #593 for the detector side.
The ordering is pinned by `cmd/termp/detector_shutdown_ordering_test.go`, whose `-race`
case reports a data race on an episode-save stand-in if the wait is removed (#618).

Config initialization safety is documented in [`config.md`](config.md), terminal
rendering in [`tui.md`](tui.md), update cache/detection in [`update.md`](update.md), and
usage retention in [`usage.md`](usage.md).

The macOS process-image verifier calls `proc_pidpath` through `SYS_PROC_INFO` because
`x/sys` exposes no libSystem wrapper for it; that single call carries a narrow Staticcheck
SA1019 suppression rather than disabling the check repository-wide.

**Untrusted text on the terminal (#799).** Everything `cmd/termp` prints that quotes a
path, an argument, the config, a state file or another program's output goes through
`internal/terminaltext`, at the most shared point there is:

- The error a command ends with: `main` prints it with `logExitError`, and usage errors with
  `printDispatchUsageError`. Both use `terminalError` (`cmd/termp/output.go`), which keeps
  only the line breaks `errors.Join` puts between errors. A line break inside one message
  becomes ` ; `, so quoted text cannot forge a line of output.
- Log records, from every package: `main` points the standard logger at `terminalLog`, which
  keeps each record on one line. A daemon that owns its log file puts the same `terminalLog`
  in front of the rotating writer (#907), so the rule is one for stderr and for the file, and
  the rotating writer counts, caps and rotates on the sanitized bytes. A record without
  control characters, invisible formatting characters or invalid UTF-8 reaches the file
  unchanged. Only what goes straight to the redirected stderr descriptor (a Go panic) is
  raw; the daemon discards or captures its child processes' output. The wrapper costs about
  7 µs and 13 allocations for a record of 110 bytes (Apple M5 Pro); a scan logs only in
  verbose mode. `TestDaemonLogFileIsSanitized` logs through the writer `start` installs.
- The flag package's own error line, which quotes the argument: `parseCommandFlags`.
- A path or a message printed on success: at the print, with `SanitizeSingleLine`.

New output that quotes such text needs the last one; the first three cover new errors, log
calls and flags by themselves. `TestNoCommandPrintsRawUntrustedText` crosses the commands
with every kind of such text; `TestExitErrorsAreSanitized` runs the built binary.

Structured CLI output and verbose log messages sanitize
externally derived terminal text. Detection logs resolve the working directory through
the same effective privacy policy and path-reduction helper as presence output, cap
expanded paths at their final two components, and report `hidden` when directory display
is not allowed. Labelled status values, single-line log records, and the interactive
watch TUI's warning banner replace embedded line breaks with a visible ` ; ` separator
before sanitizing, preserving multi-step update commands without breaking status-column
alignment, gluing tokens, or permitting log-line injection. The substitution recognizes
every line/record-break character a terminal or log pipeline could honor (not just
CR/LF; see [`terminaltext.md`](terminaltext.md) for the exact list), collapses runs of
separators, and trims leading/trailing separators so a leading/trailing or blank-line
break in the source value never leaves dangling or doubled punctuation. Daemon,
interactive-watch, and `watch --once` config warnings share one logging helper that owns
both iteration and single-line sanitization. The
package-manager-unknown update guidance from `internal/update` is the concrete case that
motivated the collapsing: it joins Debian and RPM instructions with a blank line.
`TestBuildActivityDirectoryPrivacy` guards the final outgoing `presence.Activity.State`
boundary: the directory stays absent under the default `show_directory = false`, when
the cwd is outside the effective allowlist, and under a per-tool opt-out, while an
allowlisted cwd is present as a non-vacuous control (#478). The same table also
guards `directory_basename_only` at that boundary (#484): with the cwd allowlisted,
basename-only publishes only the final segment (`📁 project`) while `basename_only =
false` publishes the fuller two-segment form (`📁 private/project`), and a per-tool
`directory_basename_only` override reasserts basename-only over a global full-path
setting — mutating `presence.DirectoryDisplay` to ignore the flag fails these cases.
`buildActivity` also resolves every non-featured tool independently before passing the
other-tools list to presence: a tool whose own effective `tool_name` is false is removed
from both collection text (whether it lands in details or state) and the small image,
while tools without that explicit opt-out retain the default disclosure established by
#488. If the only other tool is opted out, the featured activity remains complete and
uses the normal fallback details with no partial collection or small image (#592).
Per-tool enablement is passed into detector selection, and hot reloads that change it
trigger an immediate rescan. The global switch is passed too, as `detector.Config.Off`: while
presence is off (`enabled = false`, the invalid-config fallback, the uncertified startup seed)
the daemon and live watch do not scan at all, so no running tool reaches `presence.json`,
`usage.json` or the verbose log (#879). `run` also drops a detection that was buffered just
before the reload that turned presence off. Usage recorded before that is kept, and is still
written at shutdown. `cmd/termp/presence_off_test.go` runs the real `run` loop through the
`newDaemonLister` and `newDiscordClient` seams, and covers the dropped detection, the skipped
shutdown save and the save after presence returns (#953).

A reload reaches the Discord writer before the detector gets it and before `config reloaded` is
logged (#981). `run` reduces the last detection to what the new config allows (`Detection.Under`,
see [`detector.md`](detector.md)), renders it with the new config and hands the result to the
writer. A detector reload that renders exactly what the writer was handed last hands over nothing
and leaves publishing to the scan it forces. Detections go through `Under` too, because one may
have been buffered before the reload. `last` keeps the whole detection, not the reduced one: `Under`
starts from it at every reload, so a tool that is switched off and on again before the scan of the
first reload ends is shown again without waiting for that scan (`TestToolAllowedAgainNeedsNoScan`).
Start times are kept.

Guarantee: once `config reloaded` is logged, the writer starts no write that carries a tool or a
detail the new config forbids, however slow Discord is, and the loop and the writer log no tool
that config forbids. The one exception is a shorter `idle_clear_timeout`: it hides an idle tool
only at the next scan, because only a scan reads terminal activity.
`TestReloadTightensBeforeItIsLogged` (`cmd/termp/reload_tighten_test.go`) has one row for each
display, privacy and tool option that can hide something; per-tool overrides and `details_format`
take the same path. For the log, `TestPresenceOffDropsDetectionInFlight` and
`TestToolRemovedDropsDetectionInFlight` read everything logged after that line. The log part is
about tools: the `scan result` debug line prints the `id` of an allowed tool also when `tool_name`
is off, as before #981.

What Discord already shows is a separate matter: a write cannot be recalled, and the writer spaces
writes 15 s apart. The reload path hands the writer a clear in two cases:

1. *Nothing is left to show.* The reduced last detection renders no activity, for example because
   presence is off, or because every tool that detection held is disabled, removed, excluded, taken
   over by another entry or has a new `id`. This case does not look at what Discord shows.
2. *The shown tool is forbidden.* The new activity is not empty, the loop holds the detection of the
   activity Discord shows (`Writer.Shown`; an activity that is being sent counts), and the new
   config no longer allows that tool, the pin aside. The clear goes first and the new activity of
   the reload follows it, so the next tool does not depend on a scan, and the clear does not land on
   that tool's write (#1048, `TestReloadShowsAllowedToolAfterRefusedWrite`,
   `TestReloadClearsBeforeItShowsAnotherTool`). The loop checks what Discord shows once more after the
   hand-over, because the writer may have started or lost an older write in between. If that check
   finds a forbidden tool, it clears and hands the same activity over again.
   The writer can start a write before the loop reads `Shown` in `send`. The loop then drops the
   detection of the older tool, so a later reload that forbids that tool sends no clear, and the new
   activity replaces it directly (proven with a pause at that point; seen in about 1 of 500 `-race`
   runs without one).

The writer carries out a clear when it is free: an open connect or write returns first. When
neither case applies, Discord keeps what it shows until the next allowed write, which carries the
activity handed over last. Examples are a pin change, a hidden or changed detail, and an edit to a
tool that is not shown yet while the last detection still holds another tool that may be shown. A
detail that Discord already shows stays until that write, as before #981 (before #981 a detection
buffered just before the reload could clear it earlier).

A clear closes the connection to Discord. Presence then stays empty until the next activity has
been handed over, the 15 s since the last accepted write have passed, and a new connect and the
write are done. Before #981 the forbidden tool stayed visible instead, and the next tool appeared
earlier by the time of that connect (measured with a 3 s connect: 15 s after the last write before,
18 s now).

For case 2 the loop holds the detection of the activity it handed over last and of the activity
Discord showed at that moment. It drops both when it hands over a clear, so a tool that quit is not
kept (`TestQuitToolIsReleased`). `TestReloadClearsOnlyWhatIsShown` has five rows that must clear and
five that must not.

Known limits, each run through the real loop with a fake client; the probes are not in the
repository. A is the tool Discord shows, B a newer one. "Refused" means that Discord rejects the
write for good (code 4000):

- *A new `id` counts as a removal.* Changing the `id` of the shown custom tool clears presence, and
  the tool returns under its new `id` as after any clear. Changing the `id` of the only tool the
  last detection holds clears presence too (case 1), also when that tool is not shown yet and
  Discord still shows another tool that has quit and is still allowed. Run: Codex CLI is shown and
  quits, a custom tool is pinned, and 2 s later its `id` changes. Presence is empty from then until
  the custom tool is written, 11 s later. Before #981 neither left a gap: the old tool stayed.
- *B is refused after something was handed over during its write.* While B is being sent, `Shown`
  is B, so a hand-over at that time (a detection, a display-only reload, or a detector reload that
  changes the activity) drops the detection of A. After the refusal Discord shows A again, but case
  2 cannot apply to it any more: a later reload that forbids A sends no clear, and A stays until
  the next accepted write, as before #981. Run: a reload that changes nothing arrives during the
  write, B is refused, a reload disables A 5 s later, and A is still shown 8 s after that. Without
  the hand-over during the write, that reload cleared A in the run; review four saw 2 of 50 such
  runs clear it one write later.
- *A reload forbids A during the write of B, and B is refused.* The check saw B, which is allowed,
  and sent no clear. A stays until the next accepted write, so for as long as the next activity
  equals the refused one, which is not sent again. The same as before #981.
- *The same, followed by another reload.* If nothing was handed over during the write of B, the loop
  still holds the detection of A. The next reload clears A (case 2) and hands B over again, also if
  it is display-only and scans nothing. Run with a 0.2 s connect: cleared at 20.0 s, B shown at
  20.2 s; before #981 B replaced A at 20.0 s. The clear also makes the writer forget the refusal, so
  it sends B once more; if Discord refuses that too, presence stays empty, where A stayed before #981.
- *Two reloads in a row.* If the write spacing has passed, the first reload clears A and B is written
  at once. If the second one then forbids B, presence is empty for the rest of the 15 s since that
  write (seen in random runs).
- *The second check of a reload.* If an older write starts or is refused in the short time between the
  first check and the hand-over, the clear of the second check can still land just after the new
  activity was written; that tool then returns 15 s later. It needs a write spacing that has already
  passed. Read from the code, not seen in a run.
- *Open question, not proven: a forbidden tool that stays.* In 2 of 100 runs of a review of #1048, on
  the code before that fix, a forbidden tool stayed for the whole run when its successor was refused
  twice. It was never seen after the fix, and the cause is not known.
- *A reload forbids B during its write, and B is refused.* The clear meant for B lands after the
  call returns and removes A, which is still allowed. A returns with the next write, which the
  write spacing does not delay: the gap is one connect and one write. Before #981 there was no gap.
- *A quits while B takes its place.* The loop keeps the detection of A until the first detection
  or reload after Discord shows B (see [`detector.md`](detector.md)).

`detectorConfig(cfg)` is the only builder of `detector.Config`: the daemon, live watch,
`status` and `watch --once` all use it, so a per-tool `enabled = false` tool is skipped
everywhere instead of the one-shot commands featuring it as idle or as the detected
tool (#637). The one-shot scans take their process source from `newOneShotLister`, a
test seam. They ignore `Off`: with a valid `enabled = false`, `status` still names the detected
tool. With an invalid config it says `unknown (config is invalid)`, because the fallback does
not know which tools are disabled (#879). `watch --once` names no tool in either case.
Live watch loads the daemon's episode anchors for matching elapsed-time display but runs
the detector read-only, leaving `presence.json` persistence exclusively to the daemon.
It shares the daemon's config-change transaction and hot-reconfigures detector settings;
display-only changes re-render the last detection without forcing another scan.
When initial config loading fails, `watch --once` warns on stderr that built-in defaults
are active with presence disabled and points to `termp status`; interactive watch shows
the same warning inside the alternate-screen view so it remains visible without
corrupting the terminal. At daemon startup an invalid existing config is reported to the
invoking stderr and daemon log, the daemon stays running with presence off, and a valid
hot reload restores normal operation (with an absent-key `enabled` loosening subject to
config's extended guard). A failed hot reload keeps last-good behavior,
writes a sanitized daemon log line, and updates the live watch warning banner without
writing through the global logger from the watch goroutine. The existing daemon state
record carries config health, so `termp status` distinguishes startup failure (`off`)
from reload failure (`using last-good config`) while showing the error. A successful
reload clears that health error and the watch banner. A reload-introduced config warning
(for example an unknown key added by an edit) is logged to the daemon log through the
same `logConfigWarnings` helper startup warnings use (issue #416 comment), not just
surfaced the next time something re-loads the file for `termp status`.
Daemon and interactive-watch startup share `newWatchedConfigManager`, which constructs
the manager from a settled snapshot, installs or attempts the watcher, performs one
settled `Manager.Reload`, and only then returns the config used by warnings, automatic
updates, detection, and startup error rendering. An existing empty snapshot at
construction is held fail-closed and keeps config's `enabled` loosening guard armed. Thus
a non-atomic save that completes during startup is either read by a settled load/reload
or leaves a queued watcher event instead of stranding transient defaults for the process
lifetime (#435, #440).

Every direct CLI config read inherits config's settled-read protection. Read-only paths
such as update notices, version, pre-spawn error rendering, status, and `watch --once`
use `LoadReadOnly`, so stable existing files add one ~15ms poll interval and a missing
first-run config remains immediate. If another process keeps rewriting the file,
read-only commands render from the newest snapshot after config's 500ms standalone
bound instead of hanging. Setup/settings use the safe-by-default `Load` because they can
save the loaded whole document: an existing blank must persist through the three-second
loosening horizon before it can seed defaults, preventing a truncate stall beyond the
ordinary settle budget from durably erasing the user's opt-out and unrelated settings
(#438). A continuously changing file instead returns `ErrConfigBeingWritten`; both
commands propagate it before any save or TUI work, leaving the file byte-identical.
Their normal nonblank path still adds only the ordinary settle interval.

An existing config that fails to load for any *other* reason — an invalid value
(e.g. `scan_interval = "5"` with no unit), undecodable TOML, or an unreadable
file — is not fatal for `settings` (#475). Exiting non-zero there left settings,
the only tool that can repair the file, unreachable while every load fails closed
with presence off. `settingsLoadRecovery` (`cmd/termp/main.go`) classifies the
load error: `ErrConfigBeingWritten` stays fatal (a partial read must not clobber
an in-flight whole-document write, #438), any other error is recovered. On
recovery `settings` opens the editor against the fail-closed fallback config
(safe defaults, presence off) and shows a persistent banner naming the problem;
`status` already surfaced the same failure. Saving from that recovered editor
writes a full valid document, so any other authored values in the unloadable file
are lost — the banner discloses this, because the invalid file could not be
decoded to preserve them. Duration edits inside the editor are validated at the
point of entry, so the editor cannot itself write back a value that would trip
this recovery on the next load.

A genuinely blank config is deliberately ambiguous and the resulting wait is correct
(#438/#434), but a silent multi-second pause with no output looked like a hang: `setup`
and `settings` sat for the full ~3s horizon, and `status`/the `version` subcommand paid
config's ~300ms settle bound, with **no indication why** (#442). `loadConfigWithNotice`
(`cmd/termp/configload.go`) wraps a config load in a goroutine and prints one `checking
config…` line to stderr only if the load has not returned within
`checkingConfigNoticeDelay` (150ms) — normal existing configs and missing first-run files
resolve well under that and print nothing new; a blank or continuously-rewritten file
does. `main()`'s pre-dispatch update-alert check previously called `config.LoadReadOnly`
unconditionally before evaluating `eligibleForUpdateAlert`, so a command that is not
alert-eligible (`status`, non-interactive `settings`) or that loads config again itself
(`setup`, `settings`) paid the settle/horizon cost twice for the same file with no benefit.
`maybePrintCommandUpdateAlert` now checks eligibility (and a `commandsLoadConfigForOwnAlert`
skip-list for setup/settings) before loading anything, and setup/settings print the same
alert from their own already-loaded config instead of main() loading a second time.
`status`'s own load goes through the package var `readOnlyConfigLoader` (defaults to
`config.LoadReadOnly`) so tests can substitute a counting stub and assert "loads config
exactly once" on an observable rather than on timing.

**Update alert reachability (#457).** The one-line stderr alert ("A new version (X) is
available — run termp update", `printCommandUpdateAlert` in `cmd/termp/update.go`)
now follows a deny-list, not an allow-list: `eligibleForUpdateAlert` returns true for
every known command except `update`, `version`, and `status` (which run their own live
check and print the richer `Update available: X -> Y` block, so alerting would
double-print) and `completion` (whose stdout is eval'd at shell startup). Unknown
commands are also excluded so a typo does not pay a config load and a nag on top of the
error. Three things changed together, because any one alone would have been nearly
invisible:

1. Bare `termp` runs the watch TUI from `main()`'s `flag.ErrHelp` branch and returned
   before ever reaching the pre-dispatch alert, so the most human invocation of all was
   the only one that never mentioned a new release. It now calls
   `maybePrintCommandUpdateAlert("watch", …)` immediately before entering the TUI (same
   single `readOnlyConfigLoader` load explicit `termp watch` already paid).
2. The gate is now "is `os.Stderr` a TTY", not "is the command interactive". The alert is
   written to stderr, so a TTY there means a human is watching, while a redirected or
   piped stderr means something is capturing `2>&1` that an extra line could corrupt.
   This shows the alert in more human situations (`config`, `watch --once` with a
   terminal stderr) and is deliberately *stricter* than before for `install`/`uninstall`/
   `start`/`stop`, which used to print it even with stderr redirected.
3. The load-bearing part: `printCommandUpdateAlert` reads `CachedCheck`, which never
   touches the network, and the daemon used to refresh that cache only when
   `auto_update` was on — i.e. never for the exact population the alert exists for.
   `runAutomaticUpdateWithStatePathForPlatform` is now gated on the update-check
   opt-outs alone (not `auto_update`); after the check it returns before any
   preflight/install when `auto_update` is off. Automatic *installing* is unchanged and
   still requires `auto_update`.

Scope of the refresh (issue #460 closed the freshness half): the daemon runs the refresh
at startup and then on a ticker for as long as it lives, so a machine whose daemon keeps
running past the cache lifetime no longer goes quiet. `runPeriodicAutomaticUpdate`
(cmd/termp/update.go) performs the startup refresh, then repeats it every
`daemonUpdateRefreshInterval` (`updatepkg.CacheLifetime / 4`, i.e. 6h) until the daemon's
context is cancelled, at which point the ticker is stopped and the goroutine returns. The
interval is deliberately *below* the cache lifetime rather than equal to it: a tick that
lands moments before the entry expires finds it still fresh, makes no lookup, and would
otherwise leave the cache stale for nearly another whole period. It is injectable so
tests drive the loop instead of sleeping.

What this promises and what it does not: while a daemon runs, the cache is refreshed
within one interval of expiring. It does not promise an alert the moment a release
publishes — `cacheLifetime` (24h) still bounds the real lookup rate, because a tick whose
cache entry is fresh short-circuits to a local file read with no network call — and it
promises nothing at all while no daemon is running, where `termp version`, `termp
status`, and `termp update` remain the refresh points.

The daemon calls `Checker.Refresh`, not `Checker.Check`: `Check`'s `sync.Once` gives a
short-lived CLI run one lookup and one stable answer, which is correct there and was
exactly what kept a long-lived daemon from ever looking again. See
[`update.md`](update.md). Failed lookups are cached like successful ones, so ticking
cannot become a retry loop on an offline machine.

Config is re-read on every refresh through `Manager.Current` rather than captured at
startup, so `update_check = false` takes effect at the next tick instead of the next
daemon restart. Both opt-outs suppress every network call, the alert itself, and the
whole automatic-update body (see **Update-check opt-outs** above), on the startup refresh
and on every tick alike. A config that cannot be read suppresses the refresh entirely
(it may hold an opt-out we cannot see — the same rule the alert paths already applied to
`loadErr`); previously the startup refresh ran anyway on the fallback config. Automatic
*installing* is unchanged and still requires `auto_update`: repetition must not turn into
a repeated unattended install for someone who declined it.

Only the refresh repeats — the install does not. `installOncePerTarget` wraps the
daemon's checker and reports "no update" for a target this process already acted on, so
a daemon with `auto_update` on does not re-run `brew upgrade` (or re-download and re-run
the generic installer) every 6h. It would, otherwise: the running process keeps reporting
its own old version until it restarts, so the same target looks new on every tick. The
dedupe is per target and seeded from disk with a release already confirmed there (#686), so
a release published mid-session is still installed, and a failed or unconfirmed (#760)
install is retried at the next daemon start. It suppresses only the install: the cache write already
happened inside `Refresh`, and stale-record retirement still sees the version through
`Result.Latest`.

Test isolation for the update cache (found while fixing #463): `runAutomaticUpdate`
reaches the state file through `updatepkg.DefaultCachePath()` rather than an injected
path, so every test that drives it — the periodic-loop tests included — used to read and
**write** whatever cache the ambient environment pointed at. Probed: a
`~/.cache/termp/update-check.json` holding a recorded attempt for `9.9.9` came out of
`go test ./cmd/termp` with the attempt deleted. `TestMain`
(cmd/termp/main_testmain_test.go) now redirects `XDG_CACHE_HOME` (and `LOCALAPPDATA`,
which `DefaultCachePath` uses on Windows) to a temporary directory for the whole package.
Tests needing a specific location still override with `t.Setenv`, which wins.

Test isolation for daemon lifecycle state (#590): `pidFilePath()` does not use
`updatepkg.DefaultCachePath`; after `XDG_RUNTIME_DIR`, it falls back to
`os.UserCacheDir`. On Darwin that API ignores `XDG_CACHE_HOME` and resolves beneath
`$HOME/Library/Caches`, so the package-wide cache redirect above still let command tests
read the developer's real PID file and signal the real daemon. `TestMain` now creates one
temporary tree, redirects `HOME`, `XDG_RUNTIME_DIR`, `XDG_CACHE_HOME`, and
`LOCALAPPDATA` into it, and creates `$HOME/Library/Caches` so every Darwin fallback is
writable. The tree is removed after `m.Run` as before. `TestPIDFilePathStaysInsideTestTree`
asserts the resolved default PID path remains inside that tree.

There is also a test-binary-only signal backstop. The production command binding
`commandSignalTermpProcessAtPath` still points directly to the platform
`signalTermpProcessAtPath`; `TestMain` replaces it with
`guardedTestSignalTermpProcessAtPath`, implemented only in `_test.go`. The guard resolves
the PID record's executable path and refuses it unless it lies beneath the immutable
package test tree. This protects `stop`, autostart disable/uninstall, and full uninstall
if a future test forgets to inject lifecycle state, while the shipped binary contains no
test-tree policy. Direct platform signal tests continue to call the real platform
function so they still verify OS signaling.

No test can start a daemon from the test binary (#744). Under `go test` the daemon
executable is the test binary, so when `start(nil)` got past the "already running" check it
launched a copy that reran the suite, without bound. `startDetachedProcess` (Unix and
Windows) and `execDaemon` are variables that `TestMain` replaces with a refusal, and
`TestMain` exits at once in a process that carries `--internal-detached-child`, before any
test runs. `spawn_guard_test.go` covers all three; its checks run in an order that starts
nothing if a refusal is missing. Keep that order, and never mutate these guards on a
development machine.
No test can reach the real service manager either (#1012): `TestMain` replaces
`service.ExecCommand` with `refuseServiceManager`, which panics and names the call, because an
autostart command would act on the developer's own job by its label. `stop` and `status` go through
`newAutostartManager`; a test gives it a scripted runner (`withoutAutostart`). The same rule holds
for mutating this guard. Details are in [`service.md`](service.md).

**No termp process a `cmd/termp` test starts outlives the test binary (#901).** A timeout panic,
SIGTERM or SIGKILL skips every `t.Cleanup`, so a test must not rely on it alone.
- A real daemon (`TestDaemonSurvivesHomebrewUpgrade`, `TestInstalledUpdateRestartsTheRealDaemon`)
  is built with `lifelineTag`, which adds `daemon_lifeline.go`: the process exits when the pipe
  on descriptor 3 closes. The test binary holds the only write end (`lifeline(t)`, passed as
  `ExtraFiles`), and the descriptor survives both the detached launch and the in-place exec. A
  tagged build without the pipe refuses to run. Releases are built without the tag, so the code
  is not in them, and no environment variable or config turns it on. A new test that starts a
  daemon must do the same.
- A helper that is the test binary itself exits when its parent id is no longer
  `TERMP_TEST_PARENT` (`TestMain`; checked every 100 ms). On Windows the parent id never
  changes, so this does nothing there.
- A stand-in program (`/bin/cat`, the built `unrelated`) reads a stdin pipe until it closes.

The interactive shells of the completion tests are not covered: they end when their script does.

`TestNoDaemonOutlivesAKilledTestBinary` kills a second test binary with SIGKILL while each kind
of daemon runs, the replaced one included. It is Unix only, like the tests it covers. The
`cmd/termpw` test's stand-in daemon on Windows is bounded by its own two-minute sleep instead.

**A child process a test waits for has a deadline (#972, #982, #988).** `TestDaemonLogFileIsSanitized` once
hung on Windows CI for the whole package timeout, with nothing to show where. Its child hung again in #1042,
and the goroutine dump showed the lost control pipe close of #1062 (whether #972 was the same is unproven). Start a copy
of the test binary, or a built termp, with `runChild` (`child_process_test.go`).
- What is bounded: a copy of the test binary gets a test timeout of its own, 2 minutes. Any child still
  running after 3 minutes is killed, and its pipes are closed 10 s later (`WaitDelay`). The kill may not
  end it, and Go's `Process.Wait` has no deadline (on Windows `WaitForSingleObject(INFINITE)`), so after
  3 minutes 20 s `runChild` stops waiting and returns. The same limit covers a process start that never
  returns.
- What is not: the process itself. When `runChild` gives up, the child and the goroutine waiting for it
  may stay behind; the error says so and names the PID (unknown if the start never returned). On Windows
  a process left behind can also make removing its temp folder, or the test binary, fail. The limits
  are per child: the six children of `TestExitErrorsAreSanitized` have no test timeout, and all of them
  hanging would still use up the package timeout.
- When `runChild` gives up, the error says what the kill returned: an error, success (so the kill had no
  effect in time), or nothing yet. On Windows "Access is denied" can also mean that the process had
  already ended or was ending. The result of the second kill, which `os/exec` sends when it closes the
  pipes, is not shown: only the `Wait` that did not return would report it.
- The error holds the last 64 KB each of the child's stdout, its stderr and every `termp.log` and
  `termp.log.1` under the folder it is given, quoted line by line, and says if a log is missing or
  empty, or if a log or a folder cannot be read. The log matters most: `start` points stderr there, so
  that is where the goroutine dump lands. A dump names the wait inside termp. A killed child
  without one was stuck where the test timeout does not run: process start or exit, or `TestMain` before
  or after the tests. A built termp never leaves one.
- A test that expects its child to fail checks it with `failedByItself`: a killed child may have printed
  the expected text too.
- Killing a process on Windows leaves its children, so `runChild` is only for children that start none.

The #590 call-site audit found three direct test references: the start test in
`command_more_test.go` injects `XDG_RUNTIME_DIR`, the PID-path test in `main_test.go`
injects the runtime/cache/home inputs, and `stop_darwin_test.go` injects both HOME and
the runtime directory. Indirect default-path coverage is broader: the full `status()`
test reaches it after `withTermpConfigHome`; three autostart disable/uninstall tests in
`command_more_test.go` reach `stopRunningDaemon` without their own PID-path injection and
were the live-signal exposure. Connect tests use injected `connectCommandDeps` (and the
non-Windows command returns before constructing defaults), spawn tests exercise
`waitForDetachedStart` with an injected path, full-uninstall tests inject
`uninstallAllDeps`, and update tests inject their `daemonRunning` callback, so those do
not reach the default PID path. The production `connect.go`, `spawn.go`, `uninstall.go`,
and `update.go` defaults still do, which is why package-wide isolation is required even
though their current focused tests inject dependencies.

**Test isolation for config/state paths (#590 follow-up).** The #590 fix above redirected
`HOME`, `XDG_RUNTIME_DIR`, `XDG_CACHE_HOME`, and `LOCALAPPDATA`, but left two more
XDG variables live: `XDG_CONFIG_HOME` (`config.DefaultPath`, `internal/config/config.go`)
and `XDG_STATE_HOME` (`usage.StatePath`, `internal/usage/usage.go`; `EpisodeStatePath`,
`internal/detector/episode.go`; and `daemonDiscordStatePath` in `cmd/termp/main.go`, which
derives from `usage.StatePath`'s directory). Whichever of these two an ambient shell or CI
runner happened to export flowed straight through untouched, so `go test ./cmd/termp/...`
could read and **write** the real `config.toml`, `usage.json`, `presence.json`, and
`discord.json` — dormant only on a machine that doesn't export either var, exactly like
#590 was dormant until it wasn't. (`internal/service.systemdUnitPath` also reads
`XDG_CONFIG_HOME`, but is reachable only through Linux-branch code paths this package's
tests never exercise on a non-Linux `runtime.GOOS`/injected `Manager.GOOS`; it inherits the
same safe redirect regardless, since it shares the variable.) `TestMain`
(`cmd/termp/main_testmain_test.go`) now also redirects `XDG_CONFIG_HOME` and
`XDG_STATE_HOME` into two subdirectories of the same temporary tree. `os.Setenv`
unconditionally overwrites whatever the ambient shell exported, so a hostile inherited
value is replaced rather than merely shadowed — the same reasoning already applied to the
other four variables. `TestPIDFilePathStaysInsideTestTree` (`testmain_isolation_test.go`)
was extended (not just the PID path) to assert `config.DefaultPath()`,
`usage.StatePath()`, `detector.EpisodeStatePath()`, and `daemonDiscordStatePath()` all
resolve inside that tree; verified to fail on the pre-fix `TestMain` when
`XDG_STATE_HOME`/`XDG_CONFIG_HOME` are exported to a directory outside it, and to pass
after the fix whether or not those two variables are exported — on Unix (`HOME`/XDG)
semantics. That claim does not extend to Windows: `config.defaultPathFor` and the
Windows-branch functions in `usage.go`/`episode.go` take an early
`goos == "windows"` return before ever consulting `XDG_CONFIG_HOME`/`XDG_STATE_HOME`
(`internal/config/config.go`, `internal/usage/usage.go`,
`internal/detector/episode.go`), so redirecting those two variables is a no-op on that
platform, and the four-path assertion in `TestPIDFilePathStaysInsideTestTree` never
actually exercises the Windows branch of any of them — it only runs whatever branch
`runtime.GOOS` selects for the host `go test` is built for, and that host is never
Windows here (see the doc comments on `TestMain` and `TestPIDFilePathStaysInsideTestTree`
for what those checks do and do not cover).

**Windows follow-up (#616).** With only the redirects above, `config.DefaultPath()` on
Windows still resolved through `os.UserConfigDir` (`%AppData%`) and, for the
legacy-migration fallback, `os.UserHomeDir` (`%USERPROFILE%`) — neither of which `TestMain`
touched, so `go test ./cmd/termp` could still read and write a developer's real
`config.toml` on that platform even after the XDG redirect landed; `usage.StatePath()` and
`detector.EpisodeStatePath()` were narrower gaps, since their native path already goes
through `os.UserCacheDir` (`%LocalAppData%`, already redirected via `LOCALAPPDATA`) and
only their legacy-fallback path reads `%USERPROFILE%` — live only when a legacy
`usage.json`/`presence.json` already exists at the real location. `TestMain` now also
redirects `APPDATA` and `USERPROFILE` into the same temporary tree (Windows environment
variable lookups are case-insensitive, so this is read correctly by `os.UserConfigDir`'s
and `os.UserHomeDir`'s internal `Getenv("AppData")`/`Getenv("USERPROFILE")` on a real
Windows host). Because this repository cannot execute a Windows test binary, the
containment property is instead proven through each package's injectable resolver seam —
`pathResolver` (`internal/config`), `statePathResolver` (`internal/usage`), and
`episodePathResolver` (`internal/detector`) — with a new test in each package
(`TestDefaultPathWindowsStaysWithinRedirectedTree`,
`TestStatePathWindowsStaysWithinRedirectedTree`,
`TestEpisodeStatePathWindowsStaysWithinRedirectedTree`) that drives the `goos: "windows"`
branch directly: one case redirects the resolver's `userConfigDir`/`userCacheDir` and
`userHomeDir` into a scratch tree and asserts containment, and a second case leaves them
pointing outside it (usage/detector's second case also plants a real legacy state file
outside the tree with a forced migration failure, reproducing "a legacy file exists at the
real `%USERPROFILE%` location") and asserts the same containment check fails — proving the
first case is not a tautology and that these tests would have caught the pre-#616-fix
`TestMain`.

**Child `go` commands (#742).** The redirect also moves Go's default module and build
caches, so a bare `exec.Command("go", "build", ...)` in this package downloads every module
again and fails offline. Build termp through `buildTermp`, or give the `go` command
`hostEnviron`, the environment `TestMain` saves before it redirects anything. Only the `go`
command gets it, and the read-only `git` commands `go build -buildvcs=true` starts itself: a
termp binary run with it would reach the developer's real state.
`TestChildGoCommandsUseHostEnviron` rejects a literal `go` command without it. Go's
cache variables are not exported from `TestMain`, because `GOPATH` also feeds install-method
detection. `TestPIDFilePathStaysInsideTestTree` compares against the root `TestMain`
recorded, not the environment, and now also covers the update cache, the daemon log, the
completion files and `LOCALAPPDATA`.

**Git, Discord and leftover folders (#875).** `TestGoInstalledCopyIsOfferedUpdates` runs its
own `git` with the redirected environment and drops every inherited `GIT_` variable, for
`git` and for `go`: inside a git hook, `GIT_DIR` sent its commit and its `v1.0.0` tag to the
developer's repository. `TestMain` sets `DISCORD_IPC_PATH` to a path in its tree that does
not exist, so no test can find a running client. With an override set the dialer tries
nothing else: not the temp folders and `/tmp` on Unix, not `\\.\pipe\discord-ipc-0` to `9` on
Windows. `TMPDIR` is left alone, because the override already covers the search. A test that
builds a child environment from scratch must set `DISCORD_IPC_PATH` itself if the child can
reach Discord. `TestMain` also exports its tree as `TERMP_TEST_ROOT`, and a test binary
started by a test creates its own tree inside it: helpers that are killed, panic or call
`os.Exit` skip their cleanup, and each full run on macOS used to leave five
`termp-test-cache*` folders. A top-level run that is killed or times out still leaves one.

Redirecting the home directory in a test takes two variables, not one.
`os.UserHomeDir()` reads `%USERPROFILE%` on windows, `$home` on plan9, and `$HOME`
everywhere else (`UserHomeDir` in `$GOROOT/src/os/file.go`), so a harness that sets only
`HOME` is a silent no-op on Windows: the code under test keeps resolving the runner's
real home. `TestHomeDirectoryWiringRendersTildeNotAccountName` hit exactly that — it
passed on macOS and Linux and failed all three subtests on `windows-latest`, because
the real home was used, the `homePathsEqual` check missed, and
`DirectoryDisplay` fell back to `filepath.Base`, publishing the fake account name the
test exists to catch (#620). Tests that redirect home now set `HOME` and `USERPROFILE`
together, matching `withTermpConfigHome` and the `config` package's helpers. Since #616,
`TestMain`'s package-wide redirect does set `USERPROFILE`, so the package has a floor;
per-test redirection is still what carries the guarantee for a test that substitutes
its own home. Same defect class as #616.

**Home reached through a link (#734).** The process scan reports the physical working
directory, so comparing it with a raw `$HOME` such as `/home/alice -> /var/home/alice`
missed and published the account name. `displayPaths` (`main.go`) is the single gate for
`buildActivity` (daemon, `watch`) and `debugDetectionDirectory`: it applies
`DirectoryAllowed`, then on Unix resolves home with `config.ResolveLinks`, the same
function the darwin allowlist uses. The raw `$HOME` is compared first, as before #734: no
known scan reports a cwd through home's own link, but if one did, the resolved home alone
would miss it and publish the link's name. The cwd is shown as the scan spelled it: the
kernel already reports it physically (macOS `proc_pidinfo`, Linux `/proc/<pid>/cwd`), and
following a link in it could show a location the allowlist check did not approve
(`TestDisplayKeepsWorkingDirectorySpelling`). When home is unset, missing, a dangling link
or a link loop, the directory is hidden, because any component could be the account name.
Windows returns early and compares the reported paths as before, because its cwd is not
physical. On Linux the allowlist itself still compares literally (see `config.md`), so `~`
does not match a physical cwd under a linked home and the directory stays hidden; the
README and config schema tell those users to write the physical path. Home is resolved only
when a directory is about to be published, i.e. once per detection change or config
reload, not per scan, and not at all while `show_directory` is off; nothing is cached.
Coverage: `symlinked_home_test.go`.

Cost note: broadening eligibility means commands that load config for their own work now
also pay `main()`'s pre-dispatch `LoadReadOnly` — one extra settled read, the same one
`start`/`install`/`stop` already paid. `setup`/`settings` remain on the
`commandsLoadConfigForOwnAlert` skip-list, so the expensive 3s-horizon load (#442) is
still paid only once.

If the daemon cannot start its config watcher at all — `config.EnsureConfigDir` or
`Manager.Watch` failing, for example because the config directory path is occupied by a
stray file — `startConfigWatchWithRetry` (cmd/termp/main.go) logs `config watch
disabled: ...` exactly like `termp watch` already did, then keeps retrying in the
background (`retryConfigWatch`, every `configWatchRetryInterval`, quietly after the first
failure) until the watch starts or the daemon exits. Previously this failure was silent
and permanent: the startup message promises presence recovers once the config is valid,
but with no watcher ever established, a user who fixed the problem stayed stuck at 0
reloads until they restarted the daemon (issue #416).

Since #1066 the live `termp watch` uses the same first attempt and the same retry
(`tryStartConfigWatch`, `retryConfigWatch`), so an open preview follows a repaired folder
within the same 30 s. Before, it tried once: the "until the config is valid" banner stayed,
or, with no banner, a tool that the config hides. The first failure is logged before the
full-screen view opens. The recovery is not logged there, because the line would be written
over the view: the banner goes away and the card changes instead. `watchLive` is `watch` after
the terminal check, so that `watch_recover_test.go` runs the real preview. The shapes that need
folder modes do not run on Windows; the others run on all OSes.

Since #1093 the view also says that the config is not followed when the config itself loads, or
is missing (folder mode 0300, no folder and a parent that is not writable, and on Windows a file
in place of the folder): `configWatchDisabledWarning` in the same banner. It gives way to any
other warning, for example "config load failed". A successful load normally removes the banner,
but one also happens without a watch: the loosening guard loads a missing config again after 3 s.
So `watchLive` keeps `watching`, which the retry sets before its reload, and puts the warning back
until then. If that reload is held by the loosening guard, the banner goes away up to 3 s later.
Measured limit: with the config folder unlistable, a looser edit, a repair and then a deleted config within
about 3 s leave the banner up until the file is written again.

The retry must reload also when the repaired folder holds no config: no event and no check finds
a missing file, so without it the daemon stays without presence and the preview keeps its banner.
`TestDaemonRecoversOnceConfigFolderIsRepaired` covers that and the `config watch recovered` line;
for that `startConfigWatchWithRetry` takes the interval. Remaining gap: no test runs `start` as
the daemon, or `watch` past its terminal check. `TestConfigWatchRetryInterval` reads in `main.go`
which interval the two pass (0 makes the ticker panic), but does not run the calls.

Detached daemons and the macOS launchd foreground daemon own their log file through the
same dependency-free rotating writer with a 1 MiB threshold and three retained
generations. The launch agent sends its inherited stdout/stderr to `/dev/null` and passes
an internal marker that makes the daemon open the log itself, so launchd never retains a
rotated inode. Linux autostart is not covered by file rotation because systemd sends its
output to journald. Rotation happens before a complete logger write, uses rename (copy
and truncate only for a live log that cannot be renamed, #881), and coordinates writers through a cross-process lock; a writer whose
open file was rotated reopens the current path before its next line. Daemon stderr is
rebound whenever the current generation changes so Go panic stacks remain captured in
the active log rather than following an orphaned inode. Direct writes to the duplicated
stderr descriptor bypass the managed writer and can therefore grow the active generation
past the cap temporarily; the next managed log write or the next writer startup rotates
that generation after the fact. This keeps managed records intact and capped immediately,
and bounds repeated verbose/crash-loop growth without risking lost panic output in a pipe
pump (#604).
The Windows no-`termpw.exe` Task Scheduler fallback now passes its own internal marker and
owns the same rotating log. Previously that action ran plain `start --foreground`, while
the log-owning gate covered only detached children and the login-service marker. The
rotating writer was therefore never opened, and every normal lifecycle line was gated by
verbose `debugf`, which explains the observed zero-byte `%LOCALAPPDATA%\termp\termp.log`.
Every daemon now records start at default verbosity with version, executable path, and
trigger, then records exit with its error, shutdown request, or completed-loop
reason. `termpw.exe` now passes the existing daemon-log marker, while the no-launcher
fallback marker also sets the Windows console title, prints the one-line
closing warning, and releases the console before daemon initialization (#545, #546).
Lifecycle records wrap the executable path in literal double quotes without Go-escaping
Windows backslashes, keeping the logged path readable while clearly delimiting its end.
Manual foreground starts do not open the file log; their lifecycle records go to the
attached terminal. Linux autostart continues to use journald.
On Windows, stderr rebinding closes the previous owning `*os.File` after replacing both
the process standard handle and `os.Stderr`, unless the old handle is invalid or identical
to the replacement. This prevents the old file finalizer from double-closing a reused
numeric handle. Windows coverage verifies the `*os.File` close state through a second
`Close` returning `os.ErrClosed`, which distinguishes an owning close from raw handle
closure underneath a still-open `*os.File` (#514).
In the no-launcher fallback, `FreeConsole` frees the console's standard handle numbers
while `os.Stdin`, `os.Stdout` and `os.Stderr` still hold them, and Windows hands the
numbers to the next opens (the log lock file often got the old stderr number, which
`redirectStderr` then closed, so every managed log write failed). After a successful
release, `releaseAutostartConsoleWith` calls `retireConsoleStdFiles`, which keeps the
three old files reachable in `retiredConsoleStdFiles` (so neither a close nor a finalizer
ever runs on them) and replaces them with null-device files; it is a no-op off Windows.
The process standard-handle table is left as it is except for stderr, which
`redirectStderr` rebinds to the log. `TestAutostartConsoleReleaseKeepsLogLockHandle`
reproduces the reuse by closing the raw stderr handle in place of `FreeConsole` (#663).
The banner, startup error, and reload error render through `SanitizeSingleLine`, matching
every other single-line render boundary in the CLI.

**Security hardening (2026-08-15 hunt, #560-#563).** Four related fixes to daemon
signaling and the daemon log, from the same hunt cycle as the config/detector/presence
fixes in the same window:

- **#560 (PID record start time bound to the signaled object).** The last
  start-time comparison used to happen inside `pidRecordIdentityMatches`, then the
  platform signal callback (`signalTermpProcessAtPath`) received only the PID and
  executable path, so it re-validated owner and image path against a fresh snapshot but
  never against the record's recorded start time, leaving a PID-reuse race window
  between that comparison and the actual signal. `stopDaemon`/`stopDaemonAndPublisher`'s
  `signal` parameter now carries `(pid, expectedPath, expectedStartTime,
  startTimeKnown)`, and every platform binds the check to the object it actually opens:
  Linux rereads `/proc/<pid>/stat` immediately after `pidfd_open` (the pidfd itself stays
  bound to the original task even if the PID number is later reused, but the identity
  re-check still goes by PID number, so this catches a reused PID before signaling);
  Windows calls `GetProcessTimes` on the exact handle `PROCESS_TERMINATE` will use, not a
  fresh `OpenProcess`; Darwin re-snapshots via `kern.proc.pid` immediately before `kill`
  (no pidfd equivalent exists); the `!linux && !darwin && !windows` fallback shells out to
  `ps -o lstart=` the same way `processStartTime` does. A record with
  `StartTimeUnavailable` (legacy records, or a platform where the lookup is not
  available) passes `startTimeKnown = false` and the platform functions skip the check,
  preserving the existing liveness+owner+path fallback.
  The separate question of `processIdentityMatches` returning `true` when
  `lookupProcessStartTime` itself errors was investigated and left as the existing
  deliberate fallback, not tightened to fail closed: `lookupProcessStartTime` is only
  ever called after `alive(pid)` already observed the process running, so its dominant
  real failure mode is the process exiting in that gap, an ordinary race during a stop
  poll loop rather than a rare condition; failing closed there would make `termp stop`
  spuriously refuse a daemon that happened to be exiting right as the check ran. The
  residual protection when the fallback triggers is unchanged: `looksLikeTermp` still
  requires same-user ownership and a matching executable path, so a wrongly authorized
  victim is bounded to another termp process at the recorded path. This reasoning is now
  a code comment on `processIdentityMatches` itself (`cmd/termp/main.go`).
- **#561 (daemon log symlink/permission hardening).** The daemon log and the detached
  parent's panic log now open through a shared `openLogFile(path, perm)`
  (`cmd/termp/log_rotation.go`, `log_rotation_unix.go`, `log_rotation_windows.go`) instead
  of a raw `os.OpenFile`. Unix opens with `syscall.O_NOFOLLOW` so a symlink planted at the
  log path is refused outright rather than transparently written through, then verifies
  the opened file is a regular file owned by the current user (reusing
  `requireCurrentUserOwner` from `pidfile_unix.go`) and `Chmod`s it to 0600 regardless of
  whatever mode it already had, since the creation-mode argument to `OpenFile` only
  applies when the file is newly created. Windows opens with
  `FILE_FLAG_OPEN_REPARSE_POINT` (mirroring the PID file's `openWindowsPIDFile`) so a
  reparse point is opened as itself rather than followed, and `FILE_APPEND_DATA` for the
  same atomic append-at-EOF semantics `os.O_APPEND` gives on the other platforms; it then
  rejects a reparse point and checks SID ownership by reusing the PID file's
  `pidFileAttributesSafe`/`windowsHandleOwnerSID`/`currentTokenOwnerSIDs` helpers, since
  Windows has no POSIX mode bits to tighten. `newRotatingLogWriter` also `Chmod`s the log
  directory to 0700 after `MkdirAll`, since `MkdirAll` no-ops (and does not tighten the
  mode) on an already-existing directory.
- **#868 (linked log directory).** That chmod used to follow a link. It now goes to a handle
  opened with `O_NOFOLLOW`, so only a real directory is tightened and swapping it for a link
  cannot redirect the chmod. A link to a directory the user owns still works and its target
  keeps its own mode; the log and lock inside are still 0600. A link to another user's
  directory is still refused (no test covers that check: it needs a second account). A
  linked parent is followed: the log directory below it is real, so it is tightened. A real
  directory its owner cannot read goes through `chmodUnreadableDirectory`, which never
  follows a link either: a no-follow `fchmodat`, except on Linux, which has that only since
  6.6, so there an `O_PATH` handle is changed through `/proc/self/fd` and `fchmodat` is left
  for a system without `/proc` (such a directory is refused there before 6.6).
  Windows is unchanged: the function does nothing there.
- **#735 (daemon log rotation lock hardening).** `termp.log.lock` opens through
  `openLogLockFile`, so it gets the log's own checks and a refusal does what a refused log
  does: `newRotatingLogWriter` returns the error, the daemon does not start, and the error
  names the path. On Unix it is `openLogFile` itself, which now opens `O_RDWR` because a
  write-only open of a named pipe blocked daemon start before the regular-file check ran.
  On Windows it shares only the handle checks (`secureLogFileHandle`): `LockFileEx` needs
  read or write data access and a second writer must be able to open the lock to wait on
  it, so it keeps the access and sharing `os.OpenFile` gave it. A hard link passes, as it
  does for the log: it is a regular file the user owns, so it is locked and set to 0600.
- **#881 (entries at the backup paths).** `rotateLocked` used to remove and rename whatever
  was at `termp.log.1` to `.3`. It deleted links, pipes, sockets and empty folders, and one
  entry it could not remove (a folder with files, an immutable file) made every rotation
  fail, so the live log grew without limit and a restart with a full log was refused. Now
  only termp's own regular file is moved or removed: `Lstat`, then `secureLogBackup`, which
  runs the live log's handle checks and so also sets an older backup to 0600. Any other
  entry, and a backup that cannot be moved, is left alone and the other generations go
  around it, so each blocked slot costs one retained generation. A backup path never stops
  the daemon, unlike the lock (#735), because the log works without it. A live log that
  cannot be renamed is copied to the free slot (`copyLogToSlot`: created exclusively, 0600,
  under the rotation lock, removed if incomplete) and then emptied in place, so nothing
  more is lost than in an ordinary rotation. With all slots blocked, or when the copy fails
  (full disk, read-only folder), it is emptied without a copy: everything in the live log,
  up to 1 MiB of the most recent records, is lost and only the record being written and
  later ones are kept. If emptying fails too that record is refused with an error. Managed
  writes therefore keep the live log within 1 MiB and all generations within 4 MiB; raw
  stderr can still pass that until the next managed write (#604). On Windows a program
  that holds a file open without delete sharing blocks it the same way.
- **#871 (Windows background start).** On Windows `openLogFile` must share write as well as
  read and delete. The parent of a detached start opens `termp.log` and the child inherits
  that handle as stderr, so the child's own open is a second append handle; #580 left write
  sharing out (without a stated reason; `os.OpenFile` had allowed it) and every plain
  `termp start` failed in v0.1.4. The sharing mode never ordered writers: the rotation lock
  does, and each handle has append-only data access. Delete sharing is what lets rotation
  rename the log under an open handle. The child keeps the inherited handle until `RedirectStderr`
  so an earlier failure still reaches `termp.log`. A raw stderr write through a handle opened
  before a rotation follows the renamed file, on every OS; managed writes reopen the current
  path first.
- **#562 (full uninstall no longer recursively deletes unknown files).** Full
  uninstall's directory targets (config, state, presence-state, update-cache) are termp's
  own namespace directories, but `removeUninstallTarget` used to hand each one whole to
  `os.RemoveAll`, deleting anything the user had placed there too (a hand-kept note, a
  backup config copy) while the completion message claimed only termp-created data was
  removed. `removeKnownFilesFromDirectory` (`cmd/termp/uninstall.go`) now removes only the
  basenames `isKnownUninstallFile` recognizes (`config.toml`, `usage.json`,
  `presence.json`, `update-check.json`, the daemon log and its lock/rotated generations
  (included because on Linux the update-cache directory and the detached log directory are
  the same XDG cache directory), plus each name's `.tmp-<random>` atomic-write prefix) and
  removes the directory itself only once nothing else remains in it. A directory holding
  only recognized files still ends up fully gone, preserving the "everything termp
  created is gone" promise; anything else, and therefore the directory around it,
  survives.
- **#636 (full uninstall removes daemon state and reports kept directories).** The
  #562 allowlist omitted `discord.json`, which every daemon start writes next to
  `usage.json`, so the state directory survived while the output said `Removed state:` and
  "All termp-created data was removed." The list now also has `discord.json`,
  `update-check.json.lock`, `termp.pid` and `run`; a recognized entry that is a real
  directory (`run`, never a symlink) is cleaned recursively with the same rules. When
  `pidFilePath` has the `.../termp/run/termp.pid` shape (its fallback when
  `XDG_RUNTIME_DIR` is unset), `defaultUninstallTargets` adds that `termp` directory as a
  "runtime directory" target, deduplicated where it equals the
  state or update-cache directory (Windows, Linux). `removeUninstallTarget` and
  `removeKnownFilesFromDirectory` return `kept`, and a directory kept for files termp did
  not create prints `Kept <label>: <path> (it holds files termp did not create)` instead
  of `Removed`. The `$TMPDIR/termp-<euid>` PID fallback (no user cache directory) is not
  a target.
- **#563 (single oversized log record bounded).** `rotatingLogWriter.Write` used to
  rotate only when the *existing* file was nonempty and the new record would push it over
  `maxBytes`, so one write larger than the cap went straight into an empty file whole,
  and the same record then filled the fresh file rotation just created, unboundedly. A
  new `boundLogRecord(line, maxBytes)` truncates any single record to at most `maxBytes`
  bytes (preserving a trailing newline if the original had one) before the existing
  rotate-then-write logic runs, so no single write can defeat the cap regardless of
  whether it lands in an empty or freshly rotated file.
- **#604 (redirected stderr bounded after the fact).** `RedirectStderr` intentionally
  keeps duplicating the raw log descriptor onto fd 2 so runtime panic output cannot be
  stranded in a pipe when the process dies. Those raw writes do not pass through
  `rotatingLogWriter.Write`, so they are not record-bounded. The writer now applies one
  shared rotation decision when it opens at daemon startup and before each managed log
  write: an active generation already at or above `maxBytes` is rotated, while the
  existing prospective check still rotates before a managed write would cross the cap.
  Raw stderr can therefore exceed the active-generation cap until the next managed write
  or daemon start, but repeated crash-loop output cannot append indefinitely to the same
  generation. Rotation continues to rebind stderr to the new current generation.
- **#605 (`io.Writer` count after deliberate truncation).** A successfully persisted
  bounded prefix now returns the caller's original input length, expressing that the
  omitted suffix was deliberately consumed and discarded. Any genuine Stat, rotation,
  reopen, or file-write error still returns that error and the actual underlying file
  write count; an error path never inflates the count to the original record length.

**Depends on / used by:** Composes every `internal/*` package and is the application
entry point. Release automation depends on GitHub Actions and GoReleaser.

**Open questions / TODO:** Implement and live-verify non-Windows daemon control transport.
