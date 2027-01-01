# service (package `internal/service`)

**Purpose:** Installs, reconciles, enables, disables, removes, and reports the per-OS
login service for the current termp executable.

**Public surface:** `Manager` exposes install/definition install, uninstall, enable,
disable, and context-bounded status. `State` describes support, ownership, loaded/enabled
state, paths, and conflicts. Builders render launchd, systemd, and Windows task payloads.

**Key files:** `internal/service/service.go` contains shared management and launchd/
systemd definitions. `windows.go` contains scheduled-task identity and XML. The
Windows autostart companion launcher lives in `cmd/termpw` (`-H=windowsgui`).

**Invariants / gotchas:** Platform status calls honor their context bound.
`ExecRunner.RunContext` sets `cmd.WaitDelay` (issue #558) so a service-manager command
that leaves a grandchild process holding its inherited stdout/stderr pipe cannot keep
`CombinedOutput` blocked past the context deadline the way it did before the fix (a 200ms
context returned after a real 3s hang). A killed or failed command after the context is
done now returns `ctx.Err()` instead of the child's `signal: killed`, so `StatusContext`
callers, including the Windows ownership check, can tell a timeout from a genuine command
failure. Installed definitions are owned by their executable command; foreign definitions,
and definitions whose ownership cannot be verified, are not modified without force.

A refusal on macOS and Linux names only what works for what is at the path (`unixRefusal`,
`definitionAdvice`, #939). For a regular file termp can read and write that is "re-run autostart
install or uninstall with --force". For one it can read but not write (mode 0444, or a link to such
a file) it is "it is read-only, so run `termp autostart uninstall --force` to remove it" (#1005):
`replaceDefinition` refuses a read-only definition on purpose and writes through a link, so replacing
it would override the user's lock or change a file elsewhere. `install --force` therefore refuses it
before any service-manager call; the uninstall unloads by path as for a writable file, and removes
the file or the link, never the linked file.
`opens` finds this out by opening the file for writing, without changing it. A read-only definition
that is termp's own gets no advice: a plain install still fails with "permission denied".
Where the removal would fail as well, a refusal names no command and says what to change first
(`cannotRemove`): "termp cannot change or remove it: it is locked; unlock <path> first" or "... it is
in a folder you cannot write to (<folder>); make that folder writable first", or, for a folder that is
itself locked, "... it is in a locked folder (<folder>); unlock that folder first". The folder is asked with
`access(2)`, which changes nothing (`isUnwritable`); the macOS lock (`chflags uchg` or `schg`, Finder's
"Locked") is a flag in the file's `lstat` (`isLocked`), so a link to a locked file, which can be
removed, still gets the uninstall advice. This holds for a file that cannot be read, too.
`State.Unremovable` carries it to `termp stop`, and the drop-in refusal then says only "remove them".
A folder at the definition's path does not set it, because a forced uninstall may leave that in place.
`Uninstall` asks the same question before its first changing call, with and without `--force` and for
termp's own definition too (`removalRefusal`, #1056): it refuses, leaves the service as it is, and
works once the text is followed. For a pipe this comes before the pipe is removed, so systemd is not
asked about it. Before #1056 it turned the service off and then failed.
On Linux the same question covers the links that enable the unit (`cannotDisable`, called from
`cannotRemove`, #1094): with one in a `*.wants` or `*.requires` folder the user can list but not write to,
every uninstall refuses before any change with "termp cannot remove the link that starts it at login (<link>):
it is in a folder you cannot write to (<folder>); make that folder writable first". It names the first
such folder; where two are closed, the next run names the second. A read-only folder without such a link
refuses nothing. Measured on systemd 249, 255 and 259 (run 53074458919), termp's own unit, `systemctl
--user disable --now` with a 0555 folder: "Failed to disable unit: Access denied", exit 1, the daemon runs
on and the link stays, but the links in other, writable folders are already gone. Before #1094 `uninstall
--all` had stopped the daemon by then. In a folder that is itself a LINK systemd does not remove the link,
exits 0 and stops the daemon, whether the folder is writable or not. So for termp's own unit such a folder
is not asked about, and the uninstall succeeds and leaves the dangling link, as before; for any other unit
termp removes that link itself, so it is. `Disable`, which acts only on termp's own unit (any other is
refused before) and on a running service whose unit path is blocked (#1118; there `stopOrphan` asks this
before any change), asks the same just before its `systemctl` call (#1120): "autostart was not turned off;
termp cannot remove the link ...", and nothing has changed. Before, systemd removed the links in the
writable folders and then failed. These refusals have run only against a scripted `systemctl`, never
against a real systemd. Setup ending off calls `Uninstall`, not `Disable`.
Limits: where the closed folder cannot be listed either (mode 0000 or 0311) termp does not see the link, so
nothing refuses in advance and every command acts as before #1094.
Linux's immutable attribute needs an ioctl and is not read, and an append-only flag, an ACL
that denies only deletion and a sticky folder are not seen, so the uninstall advice is wrong there.
The removal then fails after the service is off, and the error says that (`removedTooLate`, and for an
enablement link "the daemon is stopped, but would start again at login: ..."). A pipe,
a socket or a device at the Linux unit path is removed first, so there nothing was turned off: the
error is the plain one, and systemd is not asked. Only `TestPipeThatCannotBeRemovedKeepsSystemdOut`
holds that; it runs the Linux code, but only on a macOS host, whose ACLs can deny a single deletion.
Windows cannot know in advance either: when `schtasks /Delete` fails, the error adds that the task is
not running any more, but is still set up. A writable foreign file in a folder termp cannot write to keeps the advice "install or uninstall with
--force" in an unforced refusal: the install works at once, in place; the uninstall refuses, changes
nothing and names the folder to make writable first. Anything else (an unreadable file, a pipe, a socket, a link to a folder
or a device) cannot be read back for a rollback, so `install --force` refuses it too, before any
service-manager call and without opening a pipe; the advice is "run `termp autostart uninstall
--force` to remove it", which removes the file or the link, never what a link points at. Removing
the file by hand is not advised, because launchd keeps running a loaded job without its plist. For
a folder the advice adds to move or remove it yourself if it is still there: `uninstall --force`
turns the service off, removes an empty folder, and leaves one with contents in place and says so
(`folderLeftBehind`, exit 0), because they are not termp's. `State.FolderLeft` marks that, and on
Linux the same message names drop-ins left beside the folder (`dropInsLeftBehind`, #1005). On macOS a forced removal of any of
these gives `launchctl` a temporary plist with termp's label instead of the path
(`unloadUnreadable`), because `launchctl bootout gui/<uid> <path>` never returned for a pipe on a
real runner. `launchctl bootout gui/<uid>/<label>` needs no plist, but the stop that follows it
failed in 12 of 80 runs there, against 0 of 80 with a plist. The cause is not confirmed: that it
returns before the daemon has ended is inferred, and in a later CI run the daemon had already
exited after 39 of 39 unloads by label. For a job without a plist neither form failed in 85 runs
(#1012). A job without a plist is unloaded the same way (below);
every other unload still passes the path. "Check 5" in
`.github/workflows/macos-launchd.yml` runs all of this against the real `launchctl` with a loaded
job, each command under a time limit.

On Linux `systemctl disable --now` is not enough for these kinds (#1030). A throwaway run on GitHub's
Ubuntu runners measured systemd 249, 255 and 259. 255 and 259 refuse to disable a socket, a folder or
a link to a folder, and a link to an unreadable file that is not empty ("No such device or address",
"Is a directory", "Access denied"): the daemon runs on and the enablement link stays. The same
happens for an unreadable file in `termp.service.d`; when that folder itself is unreadable, on 249
too, only the enablement goes. 255 answers "Unit file termp.service does not exist." for an
unreadable unit file, also while its daemon runs. All three leave the link when the unit is a link
to `/dev/null`, and exit 0. So a forced uninstall of a unit that is not provably termp's own
(`forceOff`) does not go by that exit status. It asks `is-active`, runs `systemctl --user stop`
unless the answer is `inactive` or `failed` (that works on a loaded unit whatever became of its file),
asks again, and removes what is left as `termp.service` in the `*.wants` and `*.requires` folders
beside the unit. It does that by hand because no `systemctl` call removes those links on every version, and
`is-enabled` answers "not-found" or an error with the link still there. Only then does it remove what is at
the unit path. If the daemon is still not off, or a link cannot be removed, it exits 1, keeps the
definition and says what to do. The `is-active` call is the only addition for a readable foreign
unit; termp's own unit gets the same calls as before. When the first `disable` gets no answer ("Failed to
connect to bus", "Connection timed out") nothing more is asked. A
`termp.service` link is also removed when its `*.wants` or `*.requires` folder is itself a link to a
folder elsewhere (a dotfiles manager may set it up so): it is termp's own enablement, reached through
the user's own systemd path, and leaving it would leave autostart enabled after "removed autostart".
Nothing else in that folder is touched. In the unit tests `systemdRunner` answers as systemd 255 and
259 did for each unit path the tests create, and for an unreadable `termp.service.d`; for a pipe it
answers nothing more from the first call on, whichever that is. It does not
model an unreadable file inside `termp.service.d`: there the real ones answer "Access denied" and leave
the daemon and the link, while `systemdRunner` lets `disable` succeed. For that kind only the `systemctl`
calls were measured, not termp itself, and no CI check covers it.

A PIPE at the unit path (#1031), or a link to one, is the one kind that harms more than termp:
systemd opens it, waits for a writer and serves nobody, so every `systemctl --user` call of the user
hangs. Measured on systemd 259 for a running and for a stopped service: `is-enabled`, `enable` and
`disable` block the manager; `is-active`, `start`, `stop` and `daemon-reload` get an answer (on 249 and
255 only `is-enabled` and `disable` were tried, and block, and `is-active` of a running service, which
answers). With a LINK to a pipe `stop` of a service that is off blocks it as well. So termp makes no
`systemctl` call at all, also none of those that answer, while a pipe, a socket or a device other than
the null device is there (`notAFile`, a `stat`, which opens nothing).
`definition()` reports a unit that is not verified: "systemd unit <path> is a pipe, not a file, so
systemd was not asked about it". `status`, `stop` and setup then show or count Loaded and Enabled as
"unknown"; every other command refuses as above; `uninstall --force` removes the pipe FIRST (an unlink
opens nothing) and only then runs the calls above (`disable --now`, `is-active`, and so on). When those
fail, the error does not call the definition kept, but says what was removed and to run `termp stop`.
A socket ("No such device or address") and a device (`/dev/zero` read as "masked") did not block
systemd; they are refused because only a regular file is a unit and opening some devices waits.
Unchanged, because systemd answers for them: a folder or a link to one, a missing unit, a dangling
link (no definition), a link loop, and a link to `/dev/null`, by which `systemctl mask` turns a unit off.
Limits: termp's check and systemd's own look are two moments, so something that puts a pipe there in
between still blocks the manager, and termp cannot close that gap. Another program that runs
`systemctl --user is-enabled`, `enable` or `disable` for the unit blocks it too; a login was not
measured. Once the manager is blocked, removing the pipe does not free it (measured): only a writer
that opens the pipe, or a new user manager, does. So `uninstall --force` cannot help a manager that
something else blocked before: it removes the pipe, gets no answer and exits 1.

A PIPE AMONG THE DROP-INS (#1081) blocks the manager the same way, because systemd opens each drop-in
when it loads the unit. termp never removes a drop-in, so here no command, forced or not, makes a
`systemctl` call or changes anything (`stop` still stops the daemon): `definition()` asks
`dropInsNotFiles` before it looks at the unit, and reports `Unreadable`, as for a folder it may not
look into (#923), with "systemd drop-in <path> is a pipe, not a file, so systemd was not asked about
termp.service; remove it", every such file named. Once they are removed the same command works. It
holds without a unit too, and comes before the removal of a pipe at the unit path. Checked are the
entries `systemdDropIns` lists (`.conf`, not hidden, no folder, dangling link or link to the null
device) in `termp.service.d` and in `service.d`, which applies to every service, of the nine unit
folders in the table below, with `notAFile` (a `stat`): a pipe, a socket, a device, and a link to
one. The cost is one listing (one failed open when the folder is missing) and one `stat` for each of
the 18 drop-in folders and three `stat` calls per `.conf` entry each time. `StatusContext` does it
twice, `termp status` three times (it asks `DefinitionState` first), and no context ends it early (nor
did one before #1108). It is linear. Since #1122 the files are also read for ownership; the measured times
are with that rule, below.
Measured on systemd 259 (run 53070189372), with a unit that exists, in the unit's own folder:
- `termp.service.d/x.conf` as a pipe, a link to one, or a pipe in a folder that `termp.service.d`
  links to: `is-enabled` blocks the manager; for a service that is off `is-active` does already.
- `service.d/x.conf`: `is-enabled` answers, `daemon-reload` blocks.
- A link to `/dev/zero`: `is-enabled` answers, `daemon-reload` did not return within its 10 s limit.
  A socket: every call answers, some with "No such device or address"; it is refused by the rule of
  #1031.
- Not opened: `x.txt`, `.x.conf`, `x.conf~`, `x.conf.bak`, and a pipe in the folder's own place. A
  link to the null device and a link loop do no harm; a folder `x.conf` gives "Is a directory".
- Without a unit file no call opens `termp.service.d`, but `daemon-reload` still opens `service.d`.

systemd opens the drop-ins of both names in its other unit folders too (#1108). Every folder of the
user manager's `UnitPath` that belongs to the user was measured with a pipe there and termp as it was
before #1108 (systemd 259, runs 53074485041, 53074872479 and 53075082379, a fresh runner per cell):

| Folder | pipe in `termp.service.d` | pipe in `service.d` |
|---|---|---|
| `~/.config/systemd/user.control`, `~/.local/share/systemd/user`, and `user.control`, `transient` and `user` in `$XDG_RUNTIME_DIR/systemd` | `status` blocks the manager; without a unit `autostart install` does | `status` of a running service answers; `uninstall --force`, and `install` without a unit, block it |
| `generator.early`, `generator` and `generator.late` in `$XDG_RUNTIME_DIR/systemd` | `status` blocks it; without a unit nothing does | blocks only as in the next paragraph: a `daemon-reload` empties these folders, the pipe included |

With the service off, `status` blocks on a pipe in `service.d` too, once systemd has looked at its
folders again (measured after starting a new unit, in `user.control`, `transient` and the three
generator folders under `$XDG_RUNTIME_DIR/systemd`; in `user` there at once). In a folder with mode 0
systemd sees nothing and answers everything; termp cannot list it either, and neither refuses nor says
anything about it.

The folders come from termp's own `XDG_CONFIG_HOME` (through the unit path), `XDG_DATA_HOME` and
`XDG_RUNTIME_DIR`, by systemd's rules: an empty or relative `XDG_DATA_HOME` means `~/.local/share`,
and without `XDG_RUNTIME_DIR` its folders are left out. The manager has an environment of its own:
where it differs from the shell's (`XDG_DATA_HOME` set in a shell's startup file), termp looks in
another folder than systemd, as it always has for the unit. `systemctl --user show -p UnitPath` names
the real ones, and is not called. NOT checked: the folders that need root (`/etc/systemd/user`,
`/run/systemd/user`, `/usr/...`), folders added by `XDG_CONFIG_DIRS` or `XDG_DATA_DIRS`, and the
drop-in folders of other units, for which a `daemon-reload` may block too (not measured). No systemd
but 259 was measured.

macOS has no such state: termp gives `launchctl` the label or a temporary plist, never such a path.

Before #939, a forced install failed, wrote into the
device, or waited on the pipe forever. A dangling link reads as no definition (an install replaces
it), and a link loop is a blocked path (#1084, below); neither gets this advice. Windows keeps its definition in Task
Scheduler, so it has no such states: a denied query keeps the `--force` advice.

Install snapshots the prior platform definition and activation state before replacing it.
If post-write activation fails, macOS and Linux restore the prior file or remove a new one,
then restore the prior loaded/enabled state; Windows restores or deletes the scheduled task
and restarts it only when it was running before the attempt. Rollback failures are joined
with the original activation error so a reported failure does not hide incomplete cleanup
(#519).
An activating macOS or Linux install still replaces an existing definition when its prior
loaded or enabled state cannot be determined. If activation fails, rollback restores the
previous definition but leaves it inactive when the prior activation state is unknown, and
the install error names the affected service plus the native status command to check it.
Only states known to have been active or enabled are restored during rollback, and
reactivation failures are joined into the install error so incomplete rollback is visible
(#527).
On macOS and Linux `Status()` reports any foreign definition as not loaded and not enabled
without asking the service manager, and callers rely on that. (On Windows the definition
lives in Task Scheduler, so `Status()` always queries it; it reports a foreign task as not
loaded and not enabled all the same.) A forced takeover therefore probes the live state
itself (`loadedState` on macOS, `activationState` on Linux, the same helpers `StatusContext`
uses) before replacing the definition, as Windows already did, so rollback restores a foreign
service that was running or enabled, leaves one that was off alone, and warns when the state
is unknown (#700).
`Status()` is what the actions decide from; it is not what a person is shown. `StatusContext`
(used by `termp status`, `termp stop` and setup's warning) shares the code through
`status(ctx, live)` and, for a definition that is not provably termp's own, reports the live
`Loaded`/`Enabled` (`loadedState`, `activationState`, the task XML's `Enabled`; "unknown" when
that cannot be read) with `Installed` still false and `ForeignTask` set. Before #830 it showed
a running, enabled unit, job or task as not loaded and not enabled on all three systems.
When the user may not look into the definition's folder (`os.Stat` fails with a permission error,
`unreadableDefinition`), whether there is a definition is unknown, not "no": `definition()` sets
`ForeignTask`, `Unchecked` and `State.Unreadable`, with a message that names the folder to open
(#923): the definition's own, or, where a link on the way to it leads into a closed folder
elsewhere, that one (`folderToOpen`). A closed folder further along such a link shows only once
the first is open, and is then named in turn. Known limit: when a link's target text passes
through a closed folder and out again (`HOME/dot/scripts/../units/def` with only `scripts`
closed), the message names a folder that is already open, and repeats: resolving the link drops
`scripts/..` without looking inside `scripts`, while the system needs access to it. Every action,
a forced one included, then refuses with that message before any service-manager call (`unixRefusal`), because none could change a
definition there. A folder that is missing or is not a folder is still "not installed", an
unreadable file in a readable folder is still a definition that is not verified, and a link loop
(`ELOOP`) is never this state.
`State.Unchecked` also comes with `ForeignTask` when the service manager could not be asked at all
(the Windows task queries failing or running out of time), so not even the existence of a
definition is known; there `Loaded` and `Enabled` are "unknown". On macOS and Linux a refused
action still runs no service-manager command, because it reads `Status()`.
`DefinitionState()` is the part that needs no service manager. On macOS and Linux it is what
the definition file says (`definition()`, which `status` builds on): the path, whether a
definition exists, whether it is termp's own and the reason when it is not, with `Loaded` and
`Enabled` "unknown", also without a plist on macOS, whose job may still be loaded (#1012). On
Windows nothing can be known without Task Scheduler, so it returns `ForeignTask` with
`Unchecked`. `termp status` shows it when the service manager does not answer in time, and
`termp uninstall --all` decides from it whether a removal would be refused (#830).
macOS and Linux write a definition through `replaceDefinition` (`rollback.go`): a temporary
directory beside it, then a rename. An in-place write truncated the file first, so a full disk
left it empty, and the ownership check then refused a plain retry (#712 for the unit, #724 for
the plist and for `restoreDefinition`, which shares the helper). It keeps what the in-place
write did: a new definition's mode follows the umask, an existing one keeps its mode and its
owner (launchd refuses an agent its user does not own, so `sudo` must not take it over), a link
to an existing regular file is written through, and a read-only definition is refused. It still
writes in place, without the full-disk guarantee, when the path resolves to a non-regular file
(a masked unit links to `/dev/null`, and root's rename would replace the device; since #939 an
install refuses such a definition earlier, so this is only a second guard), when the
folder refuses the temporary directory with a permission error, when the owner cannot be kept,
and when the rename reports `EBUSY` (a bind-mounted unit) or a permission error (an ACL that
denies deletion). A full disk never takes that fallback. Rollback may find no file, because
`systemctl disable` removes a linked unit; it then creates one. Known limits of the rename: a
dangling link is replaced by a regular file, a hard link is broken, and a group, ACL or extended
attributes set on the old file are not carried over. If the disk fills between the new
definition and its rollback, the complete new definition stays in place, inactive, and the error
says the rollback did not finish; the previous one is lost, but a plain retry works.
`linux_write_test.go` and `darwin_write_test.go` stand in for the full disk with a zero
`RLIMIT_FSIZE`, so they run on macOS and Linux. They do it in a child process (`inSubprocess`),
because the limit also breaks the log `go test` writes for its result cache.
Linux enablement and activation are two independent dimensions, so an unknown reading of
one of them is reported and left alone without discarding the other one: a unit known to
have been active is still restarted, and a unit known to have been enabled is still
re-enabled. The unknown-state warning is raised only when rollback actually touched
activation, so the `daemon-reload` failure path stays silent about it. macOS and Linux
also skip reactivation when the failed replacement could not be stopped, matching the
Windows guard, because the OS may still be running it. When macOS rollback cannot unload
a replacement it installed over nothing, the definition is kept and the error says so,
matching `Uninstall`, so the job can still be booted out on a retry (#539).
macOS and Linux `Uninstall` treat a definition path below something that is not a folder
(`ENOTDIR`, for example `XDG_CONFIG_HOME` set to a regular file) as not installed, like a missing
one (#886), and so do `Disable` and `Enable` (#913): a loaded launchd job is unloaded or reported as
below, and `termp autostart disable` goes on to stop the daemon. Only their text differs: an install
cannot work there, so `State.Message` names what is in the way (`blockedBy`: "<path> is not a folder;
move or remove it to set autostart up") and the CLI prints that in place of its install advice, also
beside a loaded job. A link on the path that does not lead anywhere, because its target is missing or
runs through a regular file, reads as a missing definition too, but an install fails on it: there the
text is "<link> is a link that leads nowhere; remove it, or restore what it points to, to set
autostart up" (#1061). It names the link on the definition's path, the first broken one from the home
folder down, never its target; a link to a real folder is a folder. In the definition's own place only
a link through a regular file is named, because an install replaces a dangling one. For a missing
definition `Message` holds no such text. `Install`, forced or not, fails with the same sentence where
it used to print the raw `mkdir` or `snapshot ... definition` error (`nameBlocker`, #1089); the file
error stays in the chain (`blockedError`). A link that the system follows until it gives up (`ELOOP`:
a link to itself, a circle of links, or a chain of more than 32 links on macOS and 40 on Linux, which is
no circle but gives the same error) gets "<link> is a link that leads in a circle, or through too many
links; remove it to set autostart up" in `Install`, `Enable` and `Disable`, also in the definition's own
place (#1084). On macOS it is a blocked path like the others (`noDefinition`), and a successful
`Uninstall` of a loaded job repeats that sentence, because the link is the user's own and stays. On Linux
`Enable` still fails there and changes nothing, and so does `Disable` unless the service runs (#1118,
below). With no service running `Uninstall` finds nothing to remove there, as for the other blocked paths
(#1127). Only with the broken link in the unit's own place are the links that enable the unit within reach
(any but a loop: `LinkLeft`, below). Beside a loop it removes them without asking systemd, unless `is-enabled` answered `enabled`, `disabled`, `static`, `masked`
or `linked` (then they enable a unit of another folder; any other answer, `enabled-runtime` too, reads as
"unknown" in `Enabled` and does not count here), and returns `FolderLeft` and the sentence above. `definition()` marks such a link in a folder that
cannot be written as `Unremovable`, so `uninstall --all` refuses before it stops the daemon. Windows
has no such case: its install creates no folder, only a temporary file for the task XML. A permission error is refused
earlier (#923, above); every
other `os.Stat` error is still returned. The
macOS `status()` marks a loaded job below a blocked path as `Orphaned`, like one whose plist is
missing, so `termp status`, `termp stop` and setup treat both the same (#1055). Its message then names
what is in the way instead of advising an install. Real launchd was never tried with a blocked path,
neither the shapes of #1055 nor a link loop: every row runs a scripted `launchctl`. For an `ENOTDIR` or
`ELOOP` path the plain `Status()` still asks launchd, so each caller of it adds a `launchctl print` to
those for a missing plist (counted in the calls of the test rows): `disable` makes one more; `uninstall`
and `uninstall --all` two more, because the command reads `Status()` itself before `Uninstall` does; setup
that ends with start at login off one more, two when it goes on to remove the job, or three where launchd
does not say (over ssh and under `sudo`: four `print` calls, against one for a missing plist). `status`, `stop` and
`enable` make the same one. An answer that is neither "loaded" nor "not found" (ssh without a login,
`sudo`) reads as "unknown" there, not as "false", while `Uninstall` takes it for "no job"
(`orphanState`): setup then says that autostart could not be checked and was left as it is, not
"removed", because nothing was (#1084).
On Linux systemd keeps running a service whose unit path becomes blocked (#1118). Measured on the Ubuntu
runner (systemd 259) for a link loop at the unit, at `systemd/user` and at `systemd`, a file and a
dangling link at `systemd/user`, each before and after a `daemon-reload`:

| Call | Link loop | File or dangling link at a folder |
|---|---|---|
| `is-active` | active | active |
| `is-enabled` | "Too many levels of symbolic links", exit 1 | "not-found", exit 4 |
| `disable`, `disable --now` | "Refusing to operate on linked unit file", exit 1, service still active | "Unit termp.service does not exist", exit 1, service still active |
| `stop` | exit 0, inactive, no daemon | the same |
| `kill -9` of the daemon | restarted before a `daemon-reload`, not after one | the same |

A daemon that termp ends itself exits cleanly, which ends the service too. Nothing starts at login while the
path is blocked, but a folder put back still has the link in `default.target.wants`, and the daemon then
starts. So `definition()` sets `State.Blocked` (the `blockedBy` sentence), and `status()` marks a service
that is active or activating there as `Orphaned`, as macOS does a loaded job, when `is-enabled` gave no
answer: an answer means that systemd reads the unit from another folder, which is not termp's. `Uninstall`
(forced or not) and `Disable` then call `stopOrphan`: `forceOff` stops the service and removes the
enablement links it can reach, `cannotDisable` is asked before any change, what is in the way stays, and the
returned `Message` names it and, for a blocked folder, says to run the command again once the folder is back.
`Enable` and `Install` are unchanged, an unreadable folder stays the unknown state (#923), and with the
service not active every command does what it did.
A unit that is only gone (deleted by hand, or a dangling link in its place) while its service is active or
activating is `Orphaned` too, without `Blocked` (#1127). Measured on systemd 259, before and after a
`daemon-reload`: `is-enabled` says "not-found" (exit 4); `disable --now` exits 0, stops the service and
removes the link, and after it `default.target` no longer wants the unit, which after `stop` alone it still
did. So `stopOrphan` runs `disable --now` first, then `forceOff`, because without a link, and on
systemd 255 with one (above), `disable` is refused. `is-enabled` is the test for "another folder" here as
well, by any answer of one word (`found`): "transient" and "enabled-runtime" read as "unknown" in `Enabled`.
As for a launchd job without a plist no `--force` is needed (#1012): termp cannot prove whose service it is,
only that it has termp's unit name.
With the service off, a link left beside a missing unit starts nothing, but it would enable the next unit of
that name. `status()` marks it as `LinkLeft` when termp sees one and `is-enabled` names no state (`found` is
false; #1133), also when systemd gives no answer at all and where a link through a file is in the unit's place.
`Uninstall`, forced or not, then refuses as above when a folder cannot be written, or removes every link it sees
and returns `FolderLeft`. It does not reload systemd, which reads the links again on its next start or reload. `Disable`
and setup to off leave such a link, as setup does beside a loop: autostart is off then, as they say
(`TestLeftoverLinksOfAUnitThatIsGone`, `TestLeftoverLinkThatIsNotTermpsStays`).
`TestSystemdRunningServiceBelowABlockedPath` and, for the commands, `TestRunningServiceBelowABlockedUnitPath`
and `TestRunningServiceWhoseUnitIsGone` give the measured answers from a script.
On macOS launchd keeps running a loaded job whose plist was deleted by hand, and `KeepAlive`
restarts its daemon, so a missing plist does not mean that autostart is off (#1012). `Uninstall`
(forced or not) and `Disable` then ask `launchctl print` (`removeOrphan`). A job that is not loaded
is the old no-op. Otherwise `unloadOrphan` unloads it through `unloadUnreadable`'s temporary plist
and believes only `launchctl print` afterwards, for up to 5 seconds, because without the file
`bootout` by path fails and `unload -w <path>` prints an error but exits 0 with the job loaded.
When the job stays, or launchd does not say, the action fails and names `launchctl bootout
gui/<uid>/<label>`. "Could not find domain" (exit 112 on a real runner: nobody is logged in at the
screen, as over ssh) means that no job can be loaded, but only where there is no plist
(`orphanState`); any other failure is no answer. Under `sudo` termp asks `gui/0`, which can hold no
job: `launchctl print` exits 125, "Domain does not support specified action", wherever the job is
(measured on a macOS runner). For uid 0 only, that answer counts as not loaded without a plist, so
`sudo termp` acts as it did before #1012. It is therefore still wrong when the job is in the
user's `gui/<uid>`, or in `system`, where `sudo termp autostart install` puts it: `status` says not
loaded and `uninstall` reports nothing to remove. What termp should do under `sudo` is an open
question for the owner (#1027). For any other uid exit 125 is no answer, and a failure message for
uid 0 names no `bootout` target. No `--force` is needed: the label is termp's own, there is no definition to
lose, and leaving presence on is the harmful direction. `State.Orphaned` marks such a job, and
after a successful `Uninstall` or `Disable` that there was one. `StatusContext` and `Enable` ask
launchd too and explain the state in `Message`; `Enable` changes nothing. The plain `Status()` does
not ask and reports a missing plist as not loaded, as it does a foreign one. An activating install
over a missing plist asks first, unloads the old job the same way before it writes anything (an
unknown answer does not stop an install), and fails with a rollback when launchd does not have the
new job afterwards. `InstallDefinition` (setup beside a running daemon) only writes the plist.
"Check 6" in `.github/workflows/macos-launchd.yml` runs this against the real launchd.
Tests set the uid with `Manager.UID`, never through a package variable: the probe that `status`
leaves behind on a timeout still reads the uid after its test has moved on, which was a data race.
macOS is the only platform whose activating install unloads the running job before writing
the new definition (Linux writes the unit before touching systemd; Windows creates the task
before running it). The plist is now built before that unload, so a build failure leaves the
job alone, and a write failure after it goes through `installFailure`, the same path a load
failure takes: `rollbackInstall` restores the previous plist and reloads it if it was loaded,
and the error states whether autostart was left in its previous working state (#619). A write
failure passes `alreadyUnloaded`, so rollback skips a second unload that would re-read a plist
a failed in-place write may have truncated. `restoreDefinition` (shared with Linux) skips the rewrite
when the file already matches the snapshot, because a read-only or `uchg` file refuses the
install write before truncating and would refuse the restore the same way, which used to leave
the agent unloaded. Whether writing the plist before unloading would be safe on macOS is an
open question, so the order was not changed. What is known since #939: `launchctl bootout
gui/<uid> <path>` opens the path it is given (it never returned for a pipe), and a temporary plist
elsewhere with the same label unloads the job ("Check 5"), so the job is found by the label in the
plist, not by the path it was loaded from. The unit
tests reach it only through the `Runner` and filesystem seams. Real `launchd` coverage comes from
`.github/workflows/macos-launchd.yml` (#646): the `macos-latest` runner has a `gui/<uid>`
login domain. The job runs `termp autostart install` over a `chmod 444` plist and then a
`chflags uchg` plist. Each time it checks that the install fails, that `launchctl print`
still shows the job loaded, and that the error says "restored and reloaded". A normal
install after unlocking must then succeed. Against the pre-#643 code (`bfa369e^`) the
read-only check fails with the job gone from the domain. Presence and the error wording
still need a person and a Discord client.
Real systemd coverage comes from `.github/workflows/linux-systemd.yml` (#1020): the
`ubuntu-latest` runner has a working `systemd --user` without any setup. Every state is read from
`systemctl --user` and the process table. (1) install, `status`, disable, enable, stop and
uninstall, and no daemon in the 15 s after uninstall. (2) An install over a read-only unit changes
nothing, and one whose `systemctl enable` fails puts the previous unit back and starts it again. (3)
For each unit that cannot be read, a link loop and a dangling link: the refused commands change
nothing (not refused beside a loop: `uninstall`, which also with the service stopped removes the enablement
link, #1127, and `disable` with it running, see 8); the forced uninstall, with the service running and with it stopped but enabled, ends the
daemon, leaves no enablement link and clears the unit path (a folder with contents stays); and a new
install works afterwards. (4) The warning of #942, for a drop-in folder that is unreadable and for a
link to one. (5) With the
unit file deleted by hand, `autostart uninstall`, `autostart disable`, `stop` and `uninstall --all
--yes` each end the daemon for good, although systemd does restart a killed one. (6) With a pipe, or
a link to one, at the unit path and the service running or off, the user manager still answers after
every command, setup included, and the forced removals turn the service off (#1031). (7) With a pipe
in `termp.service.d` beside the unit the manager still answers after every command, setup included;
each leaves the files and the daemon as they were and names the file (`stop` ends the daemon and does
not name it), and each but `stop` and setup is run again once the file is removed, and works (#1081).
For a link to a pipe there, a pipe in `service.d` beside it, and a pipe in `termp.service.d` in each
of the eight other folders (#1108) only `status` and `autostart uninstall --force` are run. (8) With a
link loop at the unit or a file in the place of its folder and the service running, `status` says so,
setup to off, `autostart uninstall`, `autostart disable` and `uninstall --all` each end the service, and
after removing what is in the way an install works (#1118). The same with the unit deleted, and then
`default.target` does not want it (#1127), and once with `stop` before `autostart uninstall` (#1133). The job runs on `ubuntu-latest` only (systemd 259 in
December 2026); what this page says of 249 and 255 comes from throwaway runs. It cannot show a real
login, logout or reboot, a Discord client, or a distribution other than Ubuntu.
Windows snapshot queries are best effort so an export or verbose-state query failure does
not block an overwrite that Task Scheduler would accept. If activation then fails without
a complete snapshot, the replacement definition is left in place; a pre-existing task is
never deleted or otherwise rolled back when its prior definition could not be captured;
that outcome now returns a warning naming the task and the query that shows what is
installed, instead of reporting a silent success (#539).
When Windows rollback cannot end the replacement task, a valid verbose status showing the
task is stopped makes the failure benign. A running or indeterminate result is joined into
the install error, and prior activation is not restarted while the replacement process may
still be running (#527). Task Scheduler prints a result of `0x80000000` or more, which is every
failure HRESULT, as a negative signed 32-bit decimal (`-2147024894` for `0x80070002`).
`windowsTaskCSVRunningState` reads those as known and not running; until #885 they read as
indeterminate, so a replacement that had failed left the restored task stopped. Anything that is
not a 32-bit number stays indeterminate. So do two results that can also mean an earlier instance
is still running, in every spelling (#960): `0x8004131F` (`-2147216609`,
`SCHED_E_ALREADY_RUNNING`) and `0x800710E0` (`-2147020576`, `ERROR_REQUEST_REFUSED`). Their
meanings come from the Windows error constants; `schtasks` was not seen printing them here. The
scan goes on after a negative row and after these two, so a later running row still decides, but
a row with one of the two is never outvoted into "not running".
Tests isolate the home with `fakeHome`, which sets `HOME` and `USERPROFILE` because
`os.UserHomeDir` reads only `USERPROFILE` on Windows. Before #628 it set only `HOME`, so the
unguarded simulated launchd/systemd tests wrote definitions into the real Windows profile and
`TestDarwinDisableAndEnableAreIdempotent` passed there without hitting its injected failures;
`TestFakeHomeRedirectsUserHomeDir` guards the helper.
**Warning:** since #1012 the macOS autostart commands act on the launchd job by its label even when
the test's home has no plist, so a test that reached the real `launchctl` could turn off the
developer's own autostart. Tests must never use the real runner. Every service-manager program is
started through `ExecCommand` (`ExecRunner`'s only way to start one); the `TestMain` of this package
and of `cmd/termp`, the only two that use the service layer, replace it with one that panics and
names the call. A test gives a scripted `Runner` instead (`withoutAutostart` in `cmd/termp` for "not
installed"). `allowRealCommands` is only for the tests of `ExecRunner` itself (`sh`, `sleep`) and the
Windows integration test. The guard cannot reach a built termp binary: a test that runs one puts
stub service managers first on `PATH`.
Tests that drive the real `launchctl` or
`systemctl` paths, or rely on Unix permission semantics, still carry `requireGOOS`. Simulated
Windows rollback tests do not depend on a home directory and continue to run on every OS.

Executable resolution and install validation errors name both the failed operation and
the path being checked, so platform path errors retain actionable termp context.
Forced install still makes the supplied path absolute, but deliberately bypasses
symlink resolution and unstable-path rejection.

`ValidateInstallExecutable` resolves symlinks only to feed the unstable-path
heuristic, so it separates that resolution's two failure modes (#472). A path
that does not exist is still refused, but with a message that names the path and
the next command to run, because on Windows the underlying error is a bare
`syscall.Errno` that renders as `The system cannot find the path specified.` with
no path in it at all. `missingComponentDetail` then says *which* component is
absent: it walks the path's ancestors and either names the shallowest missing
directory or reports that only the file is missing. That distinction is the
actionable part - errno 3 (`ERROR_PATH_NOT_FOUND`, the one the reporter hit)
means a directory component, errno 2 (`ERROR_FILE_NOT_FOUND`) means the file -
but it is recovered by statting rather than by reading the errno, so the wording
is identical on every OS and never depends on the system locale.
`install_path_error_windows_test.go` carries the Windows-only half: it is
Windows-only by filename, so the `Test (windows-latest)` job executes it, and it
pins that both errnos classify as `fs.ErrNotExist` (the branch selection depends
on that), that a missing directory component yields the actionable message, and
that `--force` bypasses resolution there too. No test asserts on the operating
system's own error text, which is locale-dependent.

A not-exist error from `EvalSymlinks` alone is not trusted: the refusal fires only
when `os.Stat` on the path also reports it missing. Go's `EvalSymlinks` walks the
path itself and fails with `ERROR_PATH_NOT_FOUND` through any junction in the middle
of a path (Go 1.23+ `os.Lstat` reports a junction as neither symlink nor directory, so
the walk returns `ENOTDIR`; `mklink /J` junctions fail too, the print name is irrelevant).
Scoop's `current` junction hit this, so before this every plain Scoop install was
refused by `termp autostart install` while `termp setup` worked (#472). When the OS finds the file, the unresolved path
is judged instead. `install_path_junction_windows_test.go` builds that junction with
Scoop's own two commands and is run by the windows-latest job.

Any other resolution failure (an unreadable parent
directory, an unfollowable reparse point, a flaky share) no longer aborts the
install: validation falls back to judging the unresolved absolute path, which
still catches temp-directory and source-tree installs. Turning a working install
into a hard failure over a check that is only advisory was the actual defect.
`cmd/termp` covers the wiring directly, so deleting the validation call from
`install()` now fails the suite instead of passing it.

`--force` deliberately returns the absolute invocation path without resolving it
at all, even for a path that does not exist. Resolution here feeds only the
advisory unstable-path heuristic, so skipping it gives up no safety property -
it is exactly the "register this path unchecked" the refusal offers, and the
service manager still rejects a path it cannot use. That intent is pinned by
`TestValidateInstallExecutableForceSkipsPathResolutionEntirely` so it cannot be
narrowed by accident; the ordering bug in #472 was force being checked *after*
resolution, which made the message's own advice false.

`isUnstableExecutablePath` has two independent signals. The source-tree marker (a
`.git` entry beside a `go.mod` naming this module) is decided purely by file
contents and behaves identically everywhere. The temp-root check used to compare
the EvalSymlinks-resolved executable against the raw `os.TempDir()` string, so it
silently missed whenever those two spell the same directory differently: a
symlinked `TMPDIR` on Unix, or a `TMP` holding an 8.3 short path
(`C:\Users\RUNNER~1\...`) where EvalSymlinks returns the long form
(`C:\Users\runneradmin\...`). On such a machine no root matched and a
temp-directory binary was judged stable, which is why the guard never fired on
Windows. `unstableExecutableRoots` now compares both spellings, resolving
`os.TempDir()` through EvalSymlinks and checking the resolved form alongside the
raw one (#542). If resolving the root fails, the raw string alone is still
checked, which is the pre-fix behavior, so a temporarily unreadable temp
directory cannot abort anything. The three remaining roots are Unix-only literals
and stay matched as written.

That fix means `autostart install` now refuses temp-directory binaries on Windows
where it used to accept them, so the refusal names the offending path and offers
a stable destination the target OS actually has: `%LOCALAPPDATA%\Programs\termp`
on Windows, `~/.local/bin` or `/usr/local/bin` elsewhere. Both messages render the
path with `%q`, which escapes the backslashes of a Windows path, so tests must
assert against the quoted rendering rather than the raw path. A test needing a
genuinely unstable fixture on every platform should still prefer a fake source
tree; reproducing the temp-root mismatch instead requires a symlinked temp root
and a fixture outside the literal Unix roots, which is what
`TestValidateInstallExecutableRefusesTempRootSpelledDifferently` builds.

Note that `termp setup` still resolves the executable without calling
`ValidateInstallExecutable`, so it can register a path that `autostart install`
would refuse. That divergence is deliberate and unresolved: adding the check to
setup would introduce a new way for a working setup to fail, and dropping it from
install would remove the temp-directory guard.

Windows uses the stable scheduled-task name `\Terminal Presence\termp`. Keeping
one well-known task preserves existing autostart registrations during upgrades
and avoids leaving obsolete per-installation tasks behind.

The logon task runs the Windows-only companion launcher `termpw.exe`
(`cmd/termpw`, linked `-H=windowsgui`) rather than `termp.exe start
--foreground` (issue #473). The old console-subsystem daemon kept a console
window open for the daemon's whole life under `InteractiveToken`; the launcher
has no console of its own, spawns `termp.exe start --foreground
--internal-daemon-log` with `CREATE_NO_WINDOW`, waits for the daemon's lifetime so Task
Scheduler still owns the process (`RestartOnFailure` keeps working), and
propagates the daemon's exit status so a real crash still triggers restart.
Task Scheduler's End (`schtasks /End`, Stop-ScheduledTask, and therefore the `/End` in
`Disable`, `Uninstall` and rollback) terminates only `termpw.exe`, which used to orphan
the daemon, so `termp setup` with start-at-login turned off left presence running (#662).
The launcher now assigns itself to a `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` job before
spawning the daemon; the daemon inherits the job and Windows ends it when the launcher dies.
Job setup fails open (the daemon still starts). `TestTerminatingLauncherStopsDaemon`
(`cmd/termpw`, windows-latest only) kills a built launcher and asserts its child exits.
`windowsTaskExec` selects the launcher when it sits beside the daemon (the
shipped layout: goreleaser ships `termpw.exe` in the Windows `.zip` and Scoop
archives next to `termp.exe`). A Scoop invocation path under `shims` is special:
the sibling `shims\termpw.exe` is itself a console shim, so task generation bypasses it
and targets the real GUI launcher at `apps\termp\current\termpw.exe` (#510). It keeps
accepting the old shim launcher as owned so reinstall can reconcile it in place. The
launcher lookup fails closed when a Scoop shim has no real companion rather than
registering either console shim. Non-Scoop installs still fall back to `termp.exe start
--foreground --internal-autostart` when the launcher is absent (a hand-assembled install),
preserving a working autostart. The install succeeds but returns an actionable warning
that a console briefly appears at every logon, closing it before it hides stops presence,
and building or placing `termpw.exe` beside the daemon removes the fallback. The expected
launcher path is delimited with literal double quotes and rendered without Go escaping, so
Windows users see the same single backslashes they would type or see in Explorer. The real
Task Scheduler integration fixtures include a sibling launcher stub so their empty-message
assertion remains focused on junction, 8.3 short-path, and substituted-drive ownership; the
dedicated missing-launcher test owns the fallback warning contract. The internal
marker is written only by this fallback task action. It makes the daemon set the console
title, print a one-line explanation, open the rotating daemon log, and call `FreeConsole`
so the Windows Terminal or console window does not persist. This is still the same
task-owned daemon process, so `RestartOnFailure` and `schtasks /End` ownership are
unchanged. The normal launcher path now passes the existing daemon-log marker too,
without the fallback-only console marker, so shipped and hand-assembled autostart layouts
both record lifecycle events (#545, #546). `BuildWindowsTaskXML` takes an explicit command
and arguments and omits `<Arguments>` when empty (the launcher takes none).

The task definition's action list is its ownership check: termp's own task has
exactly one action, and it is an `<Exec>` with one `<Command>` that is termp's.
`query` reads every child of every `<Actions>` element, because `encoding/xml`
keeps only the last match in a single struct field and drops unknown elements:
before #884 a task a person had extended with another program, a COM handler, an
email or a message read as termp's own, and an unforced command deleted or replaced
all of it. Any other list, an empty one included, is unknown ownership
(`ForeignTask`, "ownership could not be verified") and needs `--force`; a single
`<Exec>` for another program is still reported as a different installation. The
integration test registers a two-action task with the real `schtasks`. Each of that test's
subtests uses the real task name, so its first step is an unforced `Uninstall`, which refuses a
real install's task, and no cleanup is registered before it (#960: the lifecycle subtest's cleanup
ended a developer's running task). A failed cleanup is reported with the task's name. The steps
are in the untagged `windows_integration_steps_test.go`, so that
`windows_integration_guard_test.go` can run them against a scripted scheduler on every OS. Because the
task now points at `termpw.exe` while the running binary is `termp.exe`,
`ownsWindowsTaskCommand` treats a task command as owned when it is either the
running executable itself (tasks written before the launcher existed, and the
fallback path — so upgrades reconcile in place rather than orphan/duplicate),
the sibling `termpw.exe` in the same install directory, or the mapped Scoop
`apps\termp\current\termpw.exe` launcher. A `termpw.exe` in any unrelated directory
is still foreign. Without this the Status ownership check would
report our own launcher task as foreign and lock install/uninstall/enable/
disable behind `--force`. Windows expands
percent-style environment variables and normalizes quotes, separators, dot
segments, and trailing separators, then compares paths case-insensitively. It
expands environment variables only in the raw task command, not in resolved
filesystem paths, and clamps parent traversal at a drive root. On Windows it
then opens both paths and compares volume/file identity, which recognizes 8.3
names, junctions, and drive-substituted aliases. Junction/symlink resolution
(`GetFinalPathNameByHandle`) is confined to this ownership-identity comparison.
New task definitions instead persist the stable invocation path exactly as it
was resolved for install (a Scoop `current` junction or shim, a Homebrew or
hand-placed path); the write path deliberately does **not** junction-follow,
because canonicalizing through Scoop's `apps\termp\current` junction would bake a
versioned `apps\termp\<version>` directory into the task that `scoop update`
later deletes, silently killing autostart (issue #502). The companion-launcher
probe (`windowsTaskExec`) likewise keeps the launcher command on the stable
`current` path. If the stable task targets another
executable, status reports that conflict explicitly and install, uninstall,
enable, and disable refuse to modify it by default.
`autostart install --force` deliberately replaces a foreign task, while
`autostart uninstall --force` deliberately removes one. Reinstalling from the
same executable still replaces the definition, preserving the reconciliation
behavior used to apply updated service settings.

`schtasks` prints a task's XML in its console's output code page, with no byte order mark and under
a header that says UTF-16. On a Western console (437, 1252) `é` came back as one byte and `李明` as
`??`, so a termp below such a folder, or a task of an account with such a name, read its own task as
unverified or foreign, and `disable` and `enable` had no way out (#1063). So `ExecRunner` starts that
one query through `serviceCommand` (`runner_windows.go`) as `cmd /d /c chcp 65001 >nul & schtasks ...`
with `CREATE_NO_WINDOW`: a hidden console of its own, switched to UTF-8, while the user's keeps its
code page and the exit status stays that of `schtasks`. A `Runner` still sees the plain `schtasks`
call. `cmd` runs in System32, because it looks for programs in its folder before `PATH` and prints a
complaint about a network folder into the output. When the time runs out, `schtasks` is ended together
with `cmd`: left alone it would hold the output open. Decoding with the console's code page instead
cannot work, since a letter printed as `?` is gone.
Rollback re-encodes the queried XML as UTF-16 with a byte order mark (`encodeTaskXML`), because
`/Create` reads a file without a mark in the ANSI code page and would store another path. XML that is
not UTF-8 counts as not captured. The other `schtasks` output is left in the console's code page:
the targeted CSV query is judged by its exit status, the other CSV queries by termp's own ASCII task
name and a number, and the error texts are only shown, so on a Windows in another language they can
be garbled. `windows-autostart-verify.ps1` (`Test-NonAsciiInstall`) runs every autostart command and a
failing install from four folders on consoles set to 437, 1252 and 932; the job's own console is UTF-8,
which hid the bug. Not seen on real hardware: a logon, a Windows in another language, a Scoop install
below such a profile, and termp running as an account with such a name.

Linux and macOS apply the same ownership contract to the executable parsed from
the systemd unit's `ExecStart` or the launchd plist. In a plist that is the job's
`Program` key, or the first `ProgramArguments` entry when there is no `Program`,
as launchd itself chooses; only the job's own keys are read, so an environment
variable called `Program` does not count. Two absolute Unix paths are the same when they are
byte-equal after dropping doubled or trailing slashes and `.` names, which name the same file,
or when following their symlinks on disk ends at the same path (`sameUnixExecutable`). Nothing
else is normalised (#938): white space is part of a file name, case counts, and a path with a
`..` name is only followed on disk, because after a symlink `..` leads somewhere else than the
text says. So a hard link to termp's file, and `TERMP` for `termp` on a disk that ignores case, are
foreign although they are the same file (#1040). `os.SameFile` decides only when
`filepath.EvalSymlinks` fails for a path the system itself can follow, such as a macOS symlink that
the user may not read; a hard link then reads as own. Three parts of the comparison cannot change
an answer: `EvalSymlinks` already returns clean paths, so the two `filepath.Clean` calls after it do
nothing; and `NewManager` stores what `filepath.Abs` returns, which is always absolute and clean,
so the `IsAbs` check and the `Clean` of termp's own path matter only to a caller that builds a
`Manager` by hand, as the install path tests do.
The plist reader takes keys, the `Program` value and the first `ProgramArguments` entry as Apple's
parser yields them, with their white space, and compares them with termp's own path as it is
(#1044; checked with `plutil`, and with real launchd on a macOS CI runner, except the two link
cases named below, which were not run there). A padded key is another
key, which launchd ignores, and a padded path is another file, so such a hand-written plist is
foreign when what launchd would run is not termp. Until #1044 the reader trimmed all of these. It
also refused some plists that launchd runs as termp, which are own now: a padded key naming another
program beside the real key, a link to termp when the link's name or termp's own file name ends in
white space, and a value of only white space before the `Program` that counts. Of two equal keys
the last one counts, for the reader as for launchd. The plists of every release still read as own,
also for a termp whose file name ends in white space.
Where a file is not simply one job, the reader now refuses more than Apple's parser does (#1053). It
reads one `plist` element, or a bare `dict`. After the end tag only white space and XML comments may
follow; anything else is an error. `plutil` ignores whatever follows, but real launchd refused both files
it was given with keys or a second `plist` there, so nothing runs from one. Before, keys after `</plist>`
that named termp made another program's plist read as own. Ignoring the rest, as `plutil` does, would
be worse than refusing it: files that Apple's parser rejects for something the reader does not check
would become own. The price is that termp's own plist needs `--force` when someone added text after the end.
Also errors: another element between the job's `</dict>` and `</plist>`, a key without a value, and a
comment, a processing instruction or an element inside a key or inside a value that is not an array or
a dict. Apple's parser rejects the whole file for these. Three shapes that it accepts are refused as
well, on the safe side: a `plist` inside a `plist` or inside the dict (it rejects only an empty one);
a `key` inside `ProgramArguments`, which it takes as one more argument (the reader used to take
`[/opt/other/tool, <key>Program</key>, termp]` for termp's own); and a `key` as the value of another key,
which it takes as a string. An error means that ownership
cannot be verified and `--force` is needed. A comment between elements is fine.
Before the plist only one byte order mark at the very start, white space, comments, an XML declaration or
other processing instruction, and a DOCTYPE may stand (#1079); every release writes a declaration and a
DOCTYPE. Any other text is an error, also white space written as CDATA or as `&#32;`, which Apple's parser
rejects. That parser rejects most such files. It reads some as an old-style (NeXT) plist, whose last line can
be a comment that holds termp's XML while it runs another program; until #1079 that read as termp's own. A
few it reads as XML all the same, such as text between `<!---->` and the next `-->`. The price is that an
old-style plist that runs termp and has termp's XML in a comment needs `--force`, as one without the comment
always did. Whether launchd loads an old-style plist at all was not tried.
`mayPrecedePlist` also refuses what the two parsers read differently there (#1090). Apple's parser ends an
empty comment (`<!---->`) only at the next `-->`, and a DOCTYPE at the first `>`, in quotes or not; both
could hide termp's plist and show another program. It also decodes the whole file as the first quoted
`encoding=` in a file that starts with `<?xml`, also in `<?xml-x encoding="UTF-7"?>` and up to an end
quote after the `?>`, where Go's decoder looks at neither; as UTF-7 a comment can end early and show another
plist. So a processing instruction that says `encoding=` must go on with `"UTF-8"` or `'UTF-8'`, in any case.
A DOCTYPE with a `[`, and a declaration that does not start with exactly `<!DOCTYPE`, are refused because that
parser rejects the file. The price is that some hand-written plists that run termp need `--force`: a DOCTYPE
with a quoted `<`, an empty comment that a later one ends, `encoding= "UTF-8"` or `encoding=UTF-8`, and an
encoding other than UTF-8 in such an instruction.
Apple's parser keeps a raw carriage return in a value; Go's decoder turns it into a line feed.
`launchAgentText` puts it back and marks such a value with a NUL, which no path holds, so it never proves
ownership, also not for a termp whose name really has a carriage return (foreign before #1053 too). The
refusal shows the value as it is in the file, escaped and without the mark (#1079). Three rules were
right before and now have tests: an empty `Program` does not fall through to `ProgramArguments`, the last
of two `ProgramArguments` counts, and `program` is not `Program`.
All of this was judged by `plutil`. Real launchd on a runner agreed on keys after `</dict>`, comments
inside keys and values and between elements, and the three rules (it refuses an empty `Program`). Not
run there: a bare `dict`, a comment after `</plist>`, a key without a value, a nested `plist`, a `key` in an
array, a processing instruction, a carriage return.
Apple's parser also ends every tag at the first `>`, in an attribute's quotes or not, so
`<key a=">">Program</key>` is another key for it, and a plist that runs another program read as termp's own.
`launchAgentToken` refuses a start tag with such a `>` in any of its attributes (rows for the first, second
and third, #1115), anywhere in the file (#1102); Go's decoder refuses
attributes in an end tag itself. Other attributes are read past, as Apple's parser does, and `&gt;` in one
is fine. No termp version, `plutil` or Python's `plistlib` writes an attribute but `version="1.0"`. The
price is that a hand-written plist that runs termp and has such a `>` in a place where it does no harm
needs `--force`.
`Program` must be a `string` and `ProgramArguments` an array of only `string` elements (#1102), as
launchd.plist(5) says. Before, a `Program` of type `data` with termp's path in it read as own, also beside
`ProgramArguments` that name another program; whether launchd runs those was not tried. Apple's parser
accepts other types there, so a hand-written plist that runs termp with an `integer` argument needs `--force`.
`launchAgentToken` also refuses two things for which Apple's parser rejects the whole file (#1115). Between
elements only white space, comments and processing instructions may stand, so text, CDATA, a character
reference (also for white space) and a declaration are errors; its `textAllowed` is true only inside a value
that is not an array or a dict, and before and after the plist, where the checks above apply. An element must
have one of the eleven names of a plist, as written in the file with its prefix; `xmlns="u"` is an attribute
and is read past. In a comparison of 180,000 generated files 29,350 went from own to foreign, `plutil` rejects
all of them, and none went the other way.
Remaining gaps, the same before #1053: the reader does not validate the file, so a plist that names termp
as its program reads as own although Apple's parser rejects it, when it has: CDATA
in a `data`; a second value for a key, or a value without a key; an integer,
date, `true` or other scalar with a wrong value or none; a nested key without a value; an empty or text-only `plist` deeper
in the file; or a character reference with many leading zeros (`&#x0000000074;`) or for a surrogate. No termp
version writes any of these. To reach one, a user must edit by hand a plist that names termp as the
program; a plain `uninstall` then removes it without `--force`. In the comparison for #1102 no plist read
as own for which `plutil` yields another program or none.
In a unit file systemd ignores the same white space as termp, around a line, a key and a
value (read in the v255 source, not run). A hand-written plist whose program path ends in `/` or `/.` reads as own only when the rest
of it is the running termp's own path: through a different link to the same file it read as own
before #938 and needs `--force` now, because such a path cannot be followed on disk. No release
has written one, and macOS cannot run one (#962). A relative target is found through the service
manager's search path, so it never proves
ownership and needs `--force`, even when it is a hand-edited `termp` (#729); no release has
written one. Status surfaces a definition targeting a different executable as foreign;
non-forced mutations refuse it, while forced install and uninstall may take it over or remove
it. `TestUnixOwnDefinitionsStayOwned` holds the definitions v0.1.0 to v0.1.4 wrote. An
unparseable definition, a definition
that cannot be read, or a running executable that could not itself be resolved
(`ResolveExecutable` failing and `NewManager` storing `""`) are all the same
case: ownership cannot be verified. Each sets `ForeignTask` with an actionable
`--force` message, exactly like a definition proven foreign, so non-forced
mutations refuse it while forced uninstall, and for a readable file forced install, still
proceed. Before
issues #556/#557, unparseable definitions and an unresolved executable instead
skipped the ownership check silently, leaving `Installed` true and `ForeignTask`
false, which read as a healthy owned install and let `Uninstall`/`Enable`/
`Disable`/unforced `Install` mutate a definition nobody had verified. Windows
applies the identical rule to a failed `taskExists` query, a failed XML query, and
invalid task XML, and to an empty `s.executable` guarding the ownership
comparison; before the fix these Windows paths coerced `Installed = true` with
`ForeignTask` left false instead. `Disable` and `Enable` gate on `ForeignTask`
alone now, matching Uninstall/install and matching Unix, since a stray
non-ownership `Message` no longer exists once every `Message`-setting branch also
sets `ForeignTask`; the previous separate `status.Message != ""` check in
`Disable`/`Enable` was the source of the asymmetry where indeterminate state
blocked turning presence off while still permitting the task to be deleted or
rewritten unforced.
On Linux the target is the only command systemd would run, not the first `ExecStart=` line
(#830). `systemdExecutable` follows systemd's own parser for: trailing-backslash
continuation (an odd count), `#` and `;` comments including inside a continuation, exact
section names (only `[Service]` counts, and it may repeat), an empty `ExecStart=` that resets
the list, the `@ - : + !` prefixes, quotes, and the `\\`, `\'`, `\"` and `%%` escapes. Everything
else means unknown ownership and needs `--force`: no command or more than one left (including
` ; ` on one line), other escapes and `%` specifiers in any word, an unclosed quote, a line
without `=`, `.include`, a section header without its `]` or with a character systemd's
`string_is_safe` refuses (a quote, a backslash, a control character), a bare carriage return,
NUL, byte-order mark or invalid UTF-8, a line of 1 MiB or more, an empty unit file (it masks
the unit), and any other non-empty `Exec*=` setting (a user's `ExecStartPre=` hook would be
lost in a rewrite). Every non-empty `ExecStart=` is read to its end when it is met
(`systemdCommandExecutable`), also one that a later reset removes. In the unit and in drop-ins
alike, a command path whose last name is empty, `.` or `..` (`/opt/termp/termp/`, `/bin/.`,
`..`) means unknown ownership (#938): every version read (v247 to v258) refuses one ending in
`/`, and v256 and later refuse the others too (`path_implies_directory`; v255 and earlier check
only for a final `/`). The words are compared as systemd decodes them. The escapes systemd knows
and termp does not (`\x20`, `\040`, `\s`, `\t`) are not decoded but mean unknown ownership. The
systemd 258 `|` shell prefix is not stripped, so such a target is foreign. Other `[Service]`
settings, `RootDirectory=` included, do not affect ownership.
systemd stops reading a file at a line it refuses (`config_parse` returns at the first error;
checked against the v255 source). For the unit file that refuses the whole unit and nothing
runs. For a drop-in `unit_load_dropin` ignores the error, so the lines above stay in force and
the lines below never apply: a drop-in that restores termp's command below such a line restores
nothing. `systemdCommands` therefore reads past a line only when systemd is sure to ignore it,
or when stopping there could not change the command. What it still skips: blank lines and
comments (systemd drops them before parsing); a line with `=` and no key, and any line before
the first header or under a header other than exactly `[Unit]`, `[Service]` or `[Install]`
(systemd ignores those for a service); every other setting in the unit file; and a setting in
a drop-in with no `ExecStart=` below it in that file. In a drop-in, an `ExecStart=` line below
any `[Unit]`, `[Service]` or `[Install]` setting means unknown ownership, because systemd
refuses some values outright (`WorkingDirectory=`, `User=`, `Group=` and others return
`-ENOEXEC`) and termp does not model them; and a non-empty `ExecStart=` must be one
`config_parse_exec` is sure to take: no prefix, an absolute path of valid length that has no
character `string_is_safe` refuses. The unit file is spared that last check because termp up to
v0.1.4 wrote units whose quoted path holds a quote or backslash; systemd refuses such a unit, so
it never starts. It stays termp's own, so `uninstall` removes it without `--force`. Known limit: a prefix that systemd refuses in the unit file, such as `@@`, `+!` or
`--`, or an `@` without its argv[0], also still reads as termp's own; systemd then runs nothing
from that line. The costs: `ExecStart=-/bin/.` above a reset in the unit needs `--force`,
although systemd skips a refused line that starts with `-`; and a drop-in that sets something
above its own `ExecStart=` lines needs `--force` even when those lines only repeat termp's
command.
The writer puts a path with white space in double quotes and doubles every `%`; nothing else needs
escaping, and an ordinary path is written as it is, as in every release. `systemdInstallUnit`
refuses, before any `systemctl` call or write and also with `--force`, a path that systemd or
termp would not take from the unit unchanged (#941). systemd removes quotes and escapes first and then checks the result
(`string_is_safe` in `config_parse_exec`, the same in v249, v255 and v257), so no spelling of a
quote, a backslash or a control character (tab included) is accepted. Also refused: `$$` and
`${`. That is termp's choice, not something systemd forces: systemd runs the right file, because
the path itself is never expanded, but `replace_env_argv` expands both in argv[0], by which termp
finds itself. A unit could carry such a path with the `@` prefix and an escaped argv[0], which
termp does not write (a lone `$` or `$NAME` inside a word is not expanded; the `:` prefix that
turns this off is not known to systemd v239). Also refused: invalid UTF-8 and Unicode noncharacters
(`utf8_is_valid`); a path of 4096 bytes or a name over 255; and what termp's own reader does not
take (a byte-order mark). The error wraps `ErrRefusedPath`, by which setup follows #664: it prints
the refusal, skips autostart, saves the other choices and exits 0. The path is checked before
ownership, with or without a foreign unit, which is left alone either way.
`BuildSystemdUnit` itself still writes such paths; only `systemdInstallUnit` may be used to
install. `systemdWouldRun` in the tests is a separate model of systemd's reading, and
`TestSystemdInstallTakesWhatSystemdRuns` holds that every path taken is one it runs unchanged, and
that every generated path it runs unchanged is taken, except one with a U+FEFF. The generator does
not make the other exception: an unclosed `${`, or one with a `:` inside (`${a:b}`), is refused
although systemd would leave it as it is.
On macOS `launchAgentInstallPlist` does the same for the launchd plist (#968): it reads the finished
plist back with the ownership reader and refuses a path that comes back changed, before any
`launchctl` call or write, before ownership and also with `--force`, with an error that wraps
`ErrRefusedPath`. `xml.EscapeText` writes U+FFFD, without an error, for what XML 1.0 has no
character for. So refused are exactly: U+0000 to U+001F except tab, line feed and carriage return;
invalid UTF-8; and U+FFFE and U+FFFF. Everything else, quotes, backslashes, line breaks, DEL, the C1
range and other noncharacters included, is written as before. `BuildLaunchAgentPlist` itself still
writes such paths, because `unloadUnreadable` needs only the label from it: a termp in such a folder
can still turn off the job of a deleted plist. A plist that termp up to v0.1.4 wrote for such a path
names another path, so it is foreign, as before #968: `enable`, `disable` and `uninstall` refuse
it, and `uninstall --force` removes it.
The unit file must be termp's own by itself. Then the `.conf` files in `termp.service.d/`
beside it are applied through the same reading, in file-name order as systemd does, each with
its own sections and continuations. The unit stays owned, with no `--force` needed, when termp
is still the only command: `Environment=`, `Restart=`, a `[Unit]`-only, empty or comment-only
file is harmless. So is every entry systemd itself does not load (checked against the
systemd v255 source): a hidden name (`conf_files_list_strv` lists through `FOREACH_DIRENT`,
which skips `hidden_or_backup_file`), a folder and a dangling link (`unit_load_dropin` ignores
the failed `config_parse`, which returns 0 for `ENOENT`), and a link to `/dev/null`, the
documented way to mask a drop-in (`systemd.unit(5)`). `systemdDropIns` leaves those out. A
drop-in that changes the command or sets another `Exec*=`, and one that is unreadable, makes
ownership unknown; termp may be unable to read what the user's systemd can. One that is a pipe, a
socket or a device (links are followed) is refused earlier, also with `--force` (#1081, above). The
refusal names each such file and says to remove it or run `termp autostart uninstall --force`,
because `install --force` leaves drop-ins in place (`linuxRefusal`). Every other Linux refusal
has the wording macOS uses (`unixRefusal`), which is Windows' wording only for a definition that
is a readable regular file. That advice is added by `linuxRefusal` and is
not part of `State.Message`, which is also shown when systemd cannot be reached and no
`--force` command can work.
A `termp.service.d` that is a file, or lies below one, holds no drop-ins (`ENOTDIR` is read
like a missing folder, as #886 decided for definitions; systemd cannot open it either).
A drop-in also counts when there is no unit: it would apply to the unit an install writes.
An unforced `Install` or `InstallDefinition` therefore refuses, before it writes anything,
when the unit is known to be absent (`os.Stat` says it does not exist; where the unit path
cannot be looked at, the install fails as before with the real error, see
`TestSystemdInstallBlamesNoDropInsForABrokenFolder`) and
the drop-ins present would leave the new unit not provably termp's own; the error names
the files and says to remove them or run `termp autostart install --force`, and the returned
state has `ForeignTask` so setup skips with the same text. With `--force` the unit is written
and the state's message names the drop-ins. `Status()` still reports no autostart there,
because a drop-in without a unit starts nothing. No action changes a drop-in; a forced
uninstall that leaves any behind names them in `State.Message`, which the CLI prints. When the
folder is there but cannot be listed (its mode, a link to such a folder, a link loop) the message
says that instead, with the system's error, which names the folder (#942); the exit status stays 0,
because the unit is gone. A missing folder, a dangling link, and a file, pipe or socket in its place
hold no drop-ins and give no message.
`os.ReadDir` opens with `O_DIRECTORY`, so a pipe there is
refused at once instead of waited on. An unforced uninstall that succeeds stays silent, as it was
for an owned unit before #830; with a folder that cannot be listed it is refused.
The same reading covers the user's other drop-in folders (#1122): `service.d` beside the unit, and
`termp.service.d` and `service.d` in the folders of the first table row above, among them
`$XDG_RUNTIME_DIR/systemd/user` (`systemctl edit --runtime`) and the two `user.control` folders
(`systemctl set-property`). `dropInPlaces` is the one list of folders, for this and for the type check,
which still comes first. Measured on systemd 259 (run 53081783549), termp as it was before #1122, a regular
`x.conf` with `ExecStart=` and `ExecStart=/usr/bin/sleep 300`, after `daemon-reload` and a restart:

| Folder | `termp.service.d` | `service.d` |
|---|---|---|
| `~/.config/systemd/user` (the unit's own) | runs `sleep 300`, "not verified" | runs `sleep 300`, read as termp's own |
| `~/.config/systemd/user.control`, `~/.local/share/systemd/user`, and `user.control`, `transient` and `user` in `$XDG_RUNTIME_DIR/systemd` | runs `sleep 300`, read as termp's own | the same |

With either of them in `~/.local/share` a plain `autostart uninstall` removed the unit without `--force` or
a word about the drop-in. The three generator folders are not read, because a `daemon-reload` empties them
(run 53074485041). Also measured, between the unit's folder and one other: systemd orders the files by name
alone, whichever folder each is in. Of files with one name it takes one: `~/.config/systemd/user.control`
before the unit's folder, that before `$XDG_RUNTIME_DIR/systemd/user` and `~/.local/share`, and the one in
`~/.local/share/systemd/user/termp.service.d` before the one in `service.d` beside the unit. A link to the
null device, a dangling link or a folder hides the same name in a lower folder too. In a folder with mode 0
systemd sees nothing.

termp does not follow that order. THE RULE is conservative: each folder, read by itself, must leave termp
as the only command, as the unit's own `termp.service.d` always had to, and a later drop-in undoes an
earlier one only within one folder and only when no file name of that folder is also in another
(`sameNameTwice`). Without that last condition a harmless `user.control/termp.service.d/z.conf` hides the
`z.conf` that restores termp's command, and `sleep 300` runs (measured). What it costs: a `--force`, or the
removal of the named file, where a drop-in is undone from another folder, hidden by one in a higher folder,
or hidden by a null link, and where it is undone within its own folder but one of that folder's file names
also exists in another folder, whichever of the two systemd takes. What the
unit's own folder accepts is accepted in the others.
A folder that cannot be listed refuses only beside the unit, as before; systemd cannot list another one
either. A file that cannot be read refuses in each.
The texts are those for the unit's own folder, with the file's real path. An install refuses beside a
leftover drop-in of any of these folders as above, and the warning of a forced uninstall also names those
elsewhere that would make a new unit not provably termp's own (not the harmless ones, which it names only
beside the unit).
Cost for termp's own unit, `StatusContext` on a Mac: 0.15 ms with none of the folders (as before), 0.5 ms
with the 11 empty, 0.8 ms with one file in each, 27 ms with 100 in each (12 ms before). Neither the number
nor the size of drop-ins has a limit, as before #1122 for the unit's own folder.
NOT covered: the folders that need root (`/etc/systemd/user`, `/run/systemd/user`, `/usr/lib`), those of
`XDG_CONFIG_DIRS` and `XDG_DATA_DIRS`, a manager whose environment differs from termp's, and any systemd
but 259. `systemctl --user cat` would show those but needs a live user manager, and is not called.
NOT measured: where `user.control` and `transient` in `$XDG_RUNTIME_DIR/systemd` stand in systemd's order
(the rule does not depend on it). Unproven: termp's own command set twice, across two folders, reads as own,
although systemd would probably refuse to start a unit with two commands; no other program runs then, and it
was the same before #1122.
`TestSystemdReleasedUnitsStayOwned` holds every escaping the released template produced.
`definition()` reads the unit and the launchd plist through `usage.ReadStateFile` (a
non-blocking open, a regular file of at most 1 MiB), because `termp status` calls it before
its time limit starts: a named pipe in the definition's place reads as present and not
verified instead of holding `status` forever (#830), and an install refuses it, also with
`--force` (#939), so `snapshotDefinition` never opens one.
The macOS launch agent runs `start --foreground --internal-daemon-log` and sends
launchd-managed stdout/stderr to `/dev/null`; the daemon opens and rotates
`~/Library/Logs/termp.log` itself, preventing launchd from retaining a renamed inode.
Linux continues to leave output ownership to journald.

The Windows task retries a failed daemon up to three times at one-minute
intervals. Disable and uninstall treat `schtasks /End` as required: disable
surfaces an end failure, and uninstall refuses to delete the task definition
unless the running task was ended successfully.

Windows lifecycle decisions do not parse localized `schtasks` prose. Presence is
checked first with a fast targeted headerless CSV query, whose command exit
status distinguishes presence from absence. Full enumeration is reserved for
failures where the targeted command did not exit normally; tolerant CSV parsing
still accepts usable task rows when enumeration also exits nonzero. If `/Run`
fails, the fixed "Last Run Result" column (index 6) of the verbose CSV is read
for the numeric Task Scheduler result `0x41301` (`SCHED_S_TASK_RUNNING`) to
identify an already-running task; only that column is checked, so a coincidental
sentinel value in an unrelated numeric column cannot false-positive (issue #504).
A presence query identifies a concurrently removed task.
Synthetic Japanese and German CSV fixtures run on every OS. Separate realistic
fixtures cover variable-width/error rows and a 30-column verbose row containing
an embedded quoted executable command. The Windows integration test installs
through a real directory junction, an available 8.3 short name, and an
available substituted drive.

**Depends on / used by:** Uses OS service commands through an injectable runner; used by
CLI autostart, setup reconciliation, and status.

**Open questions / TODO:** Confirm the Windows lifecycle on non-English real
hardware and ownership through real 8.3, junction, and substituted-drive paths;
CI coverage is not a substitute for the hardware verification tracked with
Windows testing issue #275.
