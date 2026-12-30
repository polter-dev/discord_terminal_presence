# completioninstall (package `internal/completioninstall`)

**Purpose:** Installs and removes generated termp shell-completion files without editing
shell startup files.

**Public surface:** `DetectShell` names bash, zsh, or fish from `SHELL`, or returns `""`.
`TargetPath` names the file `Install` writes. `UninstallPaths` names every file `Uninstall`
tries to remove: that one and, when it differs, the fixed path earlier versions used.
`UninstallAll` removes all supported-shell paths. `Note` returns optional activation
guidance.

**Key files:** `internal/completioninstall/completioninstall.go` contains shell detection,
path resolution, atomic install, uninstall, and activation notes.

**Invariants / gotchas:** Install refuses to replace non-regular files and writes through
a temporary file plus rename. Missing files are successful no-ops on uninstall.
`UninstallAll` always attempts bash, zsh, and fish; it returns every successfully removed
path and an `errors.Join` aggregate labeled by shell for all failures. Callers print the
removed paths before they handle the error, or those removals go unreported (#794). A path
below something that is not a folder (`ENOTDIR`, for example `XDG_DATA_HOME` set to a regular
file) cannot hold a file and counts as missing; every other error is a failure. A link at the
path is removed itself, never what it points to. A folder at the path is a failure, even an
empty one, which `os.Remove` alone would delete.

`DetectShell` must not fall back to a shell: `termp setup`, its only caller, leaves the
completion choice out when it returns `""`, and offered bash to nushell, tcsh and PowerShell
users before that (#788). It accepts `-bash`, `rbash`, `bash-5.2` and `bash.exe` (Git Bash
sets `SHELL` on Windows, PowerShell and cmd do not) because the old fallback covered them.

bash follows `XDG_DATA_HOME` and fish `XDG_CONFIG_HOME`, because the shells look there; an
empty or relative value counts as unset, per the XDG specification (#787). Other packages
(`config`, `usage`, `service`, `update`) accept relative values. Versions before #787 always
used `~/.local/share` and `~/.config`. `Install` leaves a file there alone: it may be the
user's own, a startup file may source it, and terminals without the variable still use it.
`Note` reads the process home and `XDG_DATA_HOME`, shortens home to `~/` and quotes
the rest when needed; with the variable unset it is the fixed line. A file written under one
XDG value is not found after the variable changes to another. `BASH_COMPLETION_USER_DIR`
is not read. The package's `TestMain` unsets both variables, since the tests remove files.

The bash path is loaded unaided only by bash-completion 2, which needs bash 4 or newer, so
never by macOS's built-in bash 3.2 and not on a Linux system without that package. `Note`
therefore gives bash users a line to add, on its own row and under 80 columns so it can be
copied whole. It sources the file rather than `<(termp completion bash)`, which defines
nothing in bash 3.2 (#771), and stays silent after uninstall removes the file (#772).
`TestBashNoteLineLoadsInstalledCompletion` runs that line in the host's `/bin/bash`.
For macOS it names the first of `~/.bash_profile`, `~/.bash_login` and `~/.profile` that
exists: login bash reads only that one, so creating an earlier file would hide the user's
settings (#782, `TestBashNoteKeepsExistingStartupFile`).

**Depends on / used by:** Standard library only. `cmd/termp` uses it for setup and
`termp completion uninstall`.

**Open questions / TODO:** None currently.
