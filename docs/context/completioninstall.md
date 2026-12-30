# completioninstall (package `internal/completioninstall`)

**Purpose:** Installs and removes generated termp shell-completion files without editing
shell startup files.

**Public surface:** `DetectShell` chooses bash, zsh, or fish with bash as the fallback.
`TargetPath` names the file `Install` writes; `Install` and `Uninstall` also remove a copy
at the fixed path earlier versions used.
`UninstallAll` removes all supported-shell paths. `Note` returns optional activation
guidance.

**Key files:** `internal/completioninstall/completioninstall.go` contains shell detection,
path resolution, atomic install, uninstall, and activation notes.

**Invariants / gotchas:** Install refuses to replace non-regular files and writes through
a temporary file plus rename. Missing files are successful no-ops on uninstall.
`UninstallAll` always attempts bash, zsh, and fish; it returns every successfully removed
path and an `errors.Join` aggregate labeled by shell for all failures.

bash follows `XDG_DATA_HOME` and fish `XDG_CONFIG_HOME`, because the shells look there; an
empty or relative value counts as unset, per the XDG specification (#787). Other packages
(`config`, `usage`, `service`, `update`) accept relative values. Versions before #787 always
used `~/.local/share` and `~/.config`: `Install` deletes a regular file left there after
writing the new one, unless both paths are the same file through a linked folder. A bash
user whose startup file sources the old path must replace that line with the one `Note`
prints. `Note` reads the process home and `XDG_DATA_HOME`, shortens home to `~/` and quotes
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
