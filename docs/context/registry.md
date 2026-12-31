# registry (package `internal/registry`)

**Purpose:** Owns built-in and custom terminal-tool definitions, resolves Discord image
values, and matches a process identity to the highest-priority tool.

**Public surface:** `Tool`, `CustomTool`, `MatchSpec`, `CustomMatch`, `ProcessInfo`, and
`Button` define registry data. `New` loads embedded built-ins and merges runtime tools;
`NewWithCustom` converts config-facing tools. `Registry.Tools` returns safe copies.
`MatchProcess` performs identity matching; `Match` is the name-only compatibility wrapper.
`RegexBudget` bounds what the regexes of a config's custom tools cost together.
`MaxIdentityFieldBytes` and `BoundIdentityField` provide the shared process-identity cap.

**Key files:** `internal/registry/catalog.json` is the embedded built-in catalog.
`internal/registry/registry.go` constructs registries, compiles match/exclude regexes,
extracts process identity, resolves icons, and chooses by priority then catalog order.

**Invariants / gotchas:** Matching never scans arbitrary later arguments. Its identity
surface is process name, argv0, executable path, and—only for recognized language-runtime
wrappers—the script/package entrypoint, including `python -m <package>`. Catalog name and
regex rules run only on those surfaces. Exclusions run on the same identity surfaces plus
only the immediate subcommand. Every structured-argv value that reaches normalization or
regex work is bounded to the shared 4096-byte process-identity cap, including argv0
wrapper classification, the promoted interpreter entrypoint, and the subcommand (#603).
The bound retains the exact prefix without splitting a UTF-8 rune, and copies it, because a
plain slice would keep the whole argument in memory while the detector's no-match memo holds
the prefix (#730). A value within the bound is returned uncopied, so a caller that keeps a short
slice of a longer string must copy it itself (#832). The detector delegates
its eager field bounding to the same helper while preserving raw structured `Argv` for
other consumers. Python and PyPy wrappers accept tightly anchored numeric version suffixes
such as `python3.12`, with a trailing `t` for free-threaded builds (`python3.14t`, #692);
interpreter-like prefixes such as `pythonish-tool` are not wrappers.

The entrypoint is the first argument after the runtime's own leading flags (#676): Gemini
CLI relaunches itself as `node --max-old-space-size=N .../gemini`. `runtime_flags.go` lists,
per runtime, the flags that take a separate value (`-r module`, skipped with the value) and
the flags that mean there is no script (`-e code`, so nothing after them is a surface). An
unlisted flag is taken to stand alone, so a missing value-taking flag would promote its value
to entrypoint: add it to the table. Flags whose value is ambiguous end the search, because a
miss is better than a false presence. Bun's `-c`/`--config` is one, unless `=` attaches the value
(`-c=file` since #891, also at the end of a bundle, as in `-bc=file`).
A script or module can be attached to its flag (`python -maider`, `php -f/x/tool`, #692;
`php --file=/x/tool`, #741), so `entrypoint` returns the text as well as the argv index.
Node and Bun share a table with two
differences: Node's `--check` only parses the script while Bun's still runs it, and in Node a
single-dash word such as `-expose-gc` is one V8 flag, never bundled letters (`-pe` is the
exception). `_` in a long flag's name is read as `-`, as Node does. Subcommands such as `deno run` and `bun run` are not
flags and are still read as the entrypoint. The matcher reads at most `MaxMatchArgs` (8)
argv entries, subcommand included; the detector's no-match memo keys on that constant and on
`HasArguments`, the only fact `splitProcessTitle` takes from later entries (#837). Both call that
one function, so they cannot differ, and it only looks at the arguments: joining them copied the
whole argument list of any process whose argv0 looks like a title (#835).

Structured argv from the detector is authoritative. Only if it is unavailable does the registry
parse the command line into argv, and take argv0 from it, as a fallback. The detector joins argv
into `Cmdline` without quotes, so its first word can be a piece of a directory name, such as
`/Users/me/agy` from `/Users/me/agy demo/server` (#687). Generic shell interpreters are rejected, and
the catalog intentionally avoids ubiquitous names such as shells, `ssh`, `node`,
`python`, and plain `git`. Wrapper patterns must stay narrow enough to identify known
tool entrypoints without turning a runtime process into a false positive.

A program that calls `setproctitle` leaves its whole command line in argv0 and blanks the other
entries, so a database called `task` at the end of a pgcli URI named the process (#690).
`splitProcessTitle` runs first and turns such a title back into argv, for every program, so that
later words are not surfaces, for custom regexes either. It acts only if argv0 holds a word that
looks like an argument (an absolute path, a flag, a URI or `key=value`), every other argv entry is
blank, and the program is named like the executable, or like the process if that is unknown.

A folder such as `Code -old` or `Code (v=2)` looks like an argument too. `pathEnd` therefore lets a
path continue over a word that has a slash in it, until an option. After an option it continues only
to the first `/bin/`, where every installed script is. If nothing matches that way, `MatchProcess`
retries with the longest possible path, unless the process has arguments: argv0 is then never
split, so the second answer would be the same. Limits:
- `/w/pi -old stuff/tool` and `/w/tool -f conf/pi` have the same form. If a folder's first word is
  exactly a tool's name, the next word looks like an option, and the script is outside `bin` or the
  folder is itself inside one, the folder's tool is shown. Before #690 this was right for pgcli.
- For a program that is not a known tool, the retry can still read a relative path given to an
  option (`app.py --log=conf/claude`) as the program, as before #690.
- A title whose program is named unlike its executable, and one with no such word, such as
  `python3 venv/bin/pgcli claude`, are matched whole, as before #690.
- An untouched argv0 without arguments in a folder like `python -old` is split if the executable is
  that runtime but argv0 ends in another name.

`MatchProcess` derives shell-interpreter status, identity surfaces, and the immediate
subcommand once per process before walking the tool catalog (#588). This is per-call work,
not stored state or a cache. Identity values within the cap must remain raw at that
boundary: exact name matching receives the original surface, while only the regex and
exclude branches slash-normalize it. A full-catalog legacy-versus-hoisted equivalence test
covers both separator regimes, including drive-letter, UNC, mixed-separator,
trailing-separator, case, and shell-interpreter inputs.

A surface is one name or path, not a command line, so a built-in regex anchors a command name with
`(^|/)` and `$`, never `\s`. Nine older entries accepted a space on either side, so a folder such as
`claude notes` published Claude Code for anything run inside it (#691). `pgcli` is the only
exception, for the `setproctitle` reason given below, and keeps that false positive.

Built-ins are embedded and custom entries with an existing ID replace that built-in.
Regexes are compiled once and case-insensitively. Image resolution prefers explicit URL,
key, then configured icon source, with the self-hosted generic mark as fallback; flagship
tools use explicit self-hosted URLs. Antigravity CLI (`agy`, a native binary, so exact name
only) is a separate built-in from `gemini-cli` and uses the LobeHub `antigravity-color`
icon because no self-hosted logo exists for it (#674).

Match rules for the 15 tools added in #679 cover shapes their published launchers produce that
an exact name misses. npm shims on Windows run the package script itself, so Pi, Oh My Pi and
Qwen Code also match their package path; Qwen's standalone archive runs
`qwen-code/lib/cli-entry.js` under a bundled Node. Cline's npm postinstall caches the native
binary as `bin/.cline`, and only that process does the work, so the dotted name must match. On
Unix pgcli calls `setproctitle`, which joins its argv into one string (see `splitProcessTitle`
above). The rest, `mycli` included, need only the name.
Oh My Pi, Droid, superfile, dua, nvtop, macmon, lnav, Crush and Fresh have no icon in either
source. Simple Icons has `pi` (#000000), but dark marks on transparent disappear on Discord's dark
card, so it is not used (#511); its `fresh` is another project's brand. All ten use the generic
mark until a logo is hosted. gh-dash uses the LobeHub `github` icon, which is white, not the
near-black Simple Icons one (#681).

The seven tools added in #681 share a command name with another program, so each rule separates
the two. The shapes were read from npm packages, install scripts and Homebrew formulae, not from
running tools. A built-in needs no `match.name`; a rule with only a regex is valid.
- Grok Build and Amp have no name on purpose and match only their own install paths. Missed: a
  custom `GROK_HOME`, a custom `GROK_BIN_DIR` on Windows, a custom `AMP_HOME`, and any install
  channel the regex does not list. Whether Grok Build's embedded `agent-host` daemon, which runs
  from the same file, keeps a presence after the TUI exits has not been checked.
- Kilo CLI matches `kilocode` by name and `kilo` only by path, because antirez/kilo is an editor.
  npm's cached binary is `bin/.kilo`. Missed: a `kilo` binary placed by hand, for example in
  `/usr/local/bin`, or run through `KILO_BIN_PATH`.
- GitHub Copilot CLI excludes AWS Copilot's 14 top-level commands, since both can be
  `/usr/local/bin/copilot`. This hides GitHub's own `copilot init`, `app`, `version` and
  `completion`. AWS `copilot` without a command prints help and still matches for that moment.
- Goose excludes the commands, drivers and flags of pressly/goose, including the driver names
  `pgx`, `sqlite` and `sqlserver` that its usage text omits. Not excluded: bare `goose` from
  pressly, its deprecated `vertica` driver, anything it adds later, and the one-shot
  `goose-lang` translator. The pattern is close to the 200-character regex cap.
- Crush (Charm) excludes the cargo and build directories of the crush shell, and any login shell
  (`-crush`). A copy of the shell outside those directories, including under a `CARGO_HOME` not
  named `cargo`, still matches unless it is a login shell. This reverses the #511 decision to
  leave Crush out, on the owner's instruction of 2026-12-29.
- Fresh (the editor) excludes gravityblast/fresh by its Go bin directory and by the `go-build`
  directory that `go run` uses. A `GOBIN` with no Go directory in its path, such as `~/bin`,
  still matches.
- Pi excludes an argument made only of digits, because CLN installs a `pi <digits>` program. A
  Pi prompt made only of digits is hidden too.

Hermes Agent (#683) has no name on purpose. On Linux it renames its process to `hermes`, which is
also the name of the IBC relayer and of Meta's JavaScript engine, and the relayer's guide installs
to `~/.hermes/bin/hermes`. The rule therefore matches the bundled Python under `hermes/tools/`, the
`hermes` script inside a `hermes-agent` directory, and that directory's own Python. The Linux
shapes were captured from real installs; macOS was checked with stand-ins and Windows was
only read from source.
- A clone's `.venv` is built from the same bundled Python, so everything it runs resolves to the
  same executable as a session. When argv0 is another path to a runtime, the entry's
  `runtime_exe_entrypoints` counts that executable only if the runtime runs a script named `hermes`
  or the module `hermes_cli.main` (#693). The script name matters: upstream's `activate` runs
  `.venv/bin/python hermes`, which names Hermes nowhere else. Case is ignored, because on a
  case-insensitive file system `Hermes` runs the same script and argv keeps that spelling (#743). It is a
  catalog-only field, because custom tools may match a runtime's executable. If argv0 is missing or
  is not a runtime, the executable still counts.
- Its launcher runs inline code (`-I -c`), so a session has no script entrypoint. The exclude hides
  `.py` scripts, pytest, unittest and aider run by a Python the rule does match, such as the one in
  `~/.hermes/hermes-agent/venv`. It skips values that start with `-`, because the exclude also sees
  the first argument after the `hermes` script, as in `--query="fix main.py"` (#693).
- Still shown as Hermes Agent: a bare REPL, inline code or another module run by that `venv`'s Python
  or by the bundled Python's own path. They cannot be told from a session, and on Windows a
  virtualenv may report the bundled Python's path as argv0 (not checked).
- Missed: a clone run by a Python outside the bundled store, unless the script's own path contains
  `hermes-agent/` and ends in `bin/hermes`.
- Missed: a custom `HERMES_HOME` whose folder is not named `hermes` or `.hermes`, a custom
  `HERMES_RUNTIME_DIR`, pipx or uv on macOS with Homebrew's Python (it replaces argv0 with its
  own path), `pip install` into an arbitrary virtualenv, and pipx or uv on Windows.
- One-off commands such as `hermes update` look like a session while they run.

`NewWithCustom` validates custom-tool match and exclusion regex syntax plus Discord-facing
IDs, display names, resolved image keys/URLs, and buttons before converting entries into
runtime tools. Config loading calls the same validation boundary, so a malformed
`match.regex` or `exclude` is reported with its custom-tool index and the existing config
fail-closed behavior disables presence instead of allowing registry construction to fail
later (#477). Registry construction still compiles and retains the validated regexes once
for matching. Display names contain 2–128 runes so they can safely populate Discord image
tooltip text; this surfaces invalid custom configuration before publication. Resolved
images are bounded to Discord's limit and resolved URLs must be absolute HTTP(S). Button
labels are non-empty and at most 32 characters, each URL is absolute HTTP(S), and no
activity receives more than two buttons.
Display names, resolved `image_key`, and button labels are also rejected outright if they
contain a terminal escape sequence, C0/C1 control character, or Unicode bidi formatting
control (via `firstDisallowedRune`, built on the same rune class `terminaltext.Sanitize`
strips at terminal-rendering boundaries) — this gives the user an actionable config-load
error naming the offending codepoint and its rune position (e.g. "found U+200F at position
4") instead of letting raw control bytes reach the Discord IPC payload (#419). Rejecting
bidi formatting controls (not just C0/C1) is a deliberate anti-spoofing choice, and does
not reject legitimate non-Latin display names — combining marks, joiners (ZWJ, Persian
ZWNJ), and multi-codepoint emoji sequences are untouched; only the small set of explicit
bidi override/embedding/mark codepoints is rejected. `ValidateHTTPURL` is the shared
URL-scheme boundary, used for `image_url` and every button URL — it requires an absolute
HTTP(S) URL *and*, since #444, also runs `firstDisallowedRune` over the whole URL string.
Before #444 it was only `url.ParseRequestURI` plus a host/scheme check: that rejects raw
ASCII control bytes as an incidental side effect of URI parsing, but accepts a C1 control
(e.g. U+0085 NEL) or a Unicode bidi override (e.g. U+202E RIGHT-TO-LEFT OVERRIDE) outright,
and — because `normalizeActivity` in `internal/presence` deliberately never sanitizes
URLs, to avoid corrupting them — that rune reached the Discord wire unchanged in both an
image URL and a button URL, letting the visible link text read differently from the
address it actually resolves to. `ValidateHTTPURL` is the *only* defence for this class of
URL field, so it must reject the same rune classes the text fields reject, not merely
validate the URL's shape and length.

The host check uses `Hostname()`, because `Host` includes the port and is not empty for
`https://:443` (#740). Raw spaces, double quotes and backticks after the host are accepted on
purpose: WHATWG parsers and macOS's `NSURL` percent-encode them, while rejecting one makes the
whole config invalid, which turns presence off. How a live Discord client treats them is unknown.

The host may not contain whitespace or an invisible character, and a port must be 1 to 65535 (#833).
These rules cover the host and port only: a joiner in a path can be part of an emoji. The class is
`unicode.IsSpace`, category `Cf` and `terminaltext.IsControlOrBidi`, tested on `Hostname()`, which is
percent-decoded, so `%C2%A0` is caught too. An ASCII space gets that far only inside an IPv6 zone and
stays valid. An empty port and leading zeros (`:080`) stay valid. This is not a hostname validator:
Unicode names, underscores and hosts made only of dots pass. A Persian domain written with a raw
ZWNJ is rejected; its punycode form works. The error text follows the field name, so callers wrap it
as `"<field> %w"`.

`resolveIcon`'s `IconSourceSimpleIcons` branch `url.QueryEscape`s the (already-validated)
icon slug before templating it into `simpleIconsURLTemplate`'s `url=` query value. Before
this (#489) the raw slug was concatenated unescaped, so a slug such as
`git&url=http://evil.example/x.png` injected a second `url` query parameter into the
wsrv.nl proxy request — the proxy could honor the attacker's `url=` over the intended
`cdn.simpleicons.org/...` one, serving an attacker-controlled image while the request
still passed validation because the host stayed `wsrv.nl`. `ValidateCustomTool`
deliberately does not restrict the slug's charset for this: rejecting it there would also
reject previously-accepted configs on reload, so escaping at the templating boundary in
`resolveIcon` was chosen instead — it neutralizes the injection non-breakingly, and a
plain slug like `git` still resolves to the unchanged, working proxy URL.

The sibling `IconSourceLobeHub` branch had the same class of hole until #575: it
concatenated the slug raw into `lobehubURLTemplate`'s path segment instead of escaping it.
`ValidateHTTPURL` only checks scheme, host, and the control/bidi/invisible-formatting rune
class (#571), so the fixed `unpkg.com` host stayed intact while the slug could still leave
the intended package path with `../`, inject a query or fragment, or contain a raw space.
Fixed with `url.PathEscape` (not `url.QueryEscape`, since the value is templated into a
path segment, not a query value): it escapes `/` as `%2F`, so `../../../../@evil/pkg@1.0.0/payload`
can no longer leave the template's fixed path prefix, and a plain slug like `git` still
resolves unchanged.

That escaping also hid control characters from `ValidateHTTPURL`, so `ValidateCustomTool`
runs `firstDisallowedRune` on `icon_slug` before `resolveIcon` (#728). It checks the slug for
every `icon_source`, even when `image_url` or `image_key` makes it unused, but ignores
surrounding whitespace, which `resolveIcon` trims: a slug ending in a newline still loads.
Percent-encoded control characters in `image_url` stay accepted; the card renderer strips them.

Match and exclude regexes on custom tools are checked by the single shared
`RegexBudget.check` (used by `ValidateCustomTool` at config load and, through
`compileUserRegex`, by `newFromTools` at registry construction, so the rules cannot drift
between the two) rather than by calling `regexp.Compile` directly. Before #577, a user-supplied regex had
no length bound: RE2 rules out catastrophic backtracking, but match cost is still
`O(len(input) x len(program))`, and a compiled program's size scales with pattern length,
so a 240-byte value could expand into a roughly 4000-state program costing about 44ms per
process per scan. `MaxCustomRegexLength` (200 runes; built-in catalog regexes go through
the same cap) bounds the source. The raw value is also parsed
without the wrapper group before it is wrapped in `"(?i:" + value + ")"`: a value
that is not a valid regex on its own, such as `a)|(.*`, could otherwise compile
successfully by closing the wrapper group early. Harmless today, but rejected so the raw
string stays safe to reuse in a different context later. The reverse exists too: an unclosed `\Q`
is valid alone but quotes the wrapper's paren, so a value with `\Q` is parsed both ways. The parse
outside the group ignores case too, because its tree is also what the cost is estimated from.

The source length does not bound the program, because repeat counts multiply it: `a{1,1000}` twenty
times is 180 characters and 40,000 instructions (#829). `RegexBudget` therefore estimates what a
regex costs before it is compiled, and adds it up over the tools of a config.
`config.validate` and `NewWithCustom` each pass all tools to one budget; `compileUserRegex` applies
the limit for one regex to every regex it compiles, built-ins included. The numbers are choices the
owner may revise:
- `MaxCustomRegexCost` is 25,000 for one regex. The largest built-in (`goose`'s exclude) costs 309,
  and `^[\p{L}\p{N} ._-]{1,255}$` costs 926.
- `MaxCustomRegexTotal` is 150,000 for a config. 200 tools that each list 20 program names cost
  46,000. The full-size test config (`TestRealisticConfigsStayWithinKeyLimit/full_of_custom_tools`,
  1 MiB, 3,546 tools with two regexes each) costs 81,558, which is 54% of the limit.
- There is no cap on the number of tools. The file size bounds it.

A step is about one instruction of the compiled program. `regexSize` walks the parsed tree and
multiplies repeat counts, so nothing is expanded to measure it. `regexParseCost` adds what the parser
costs, which the tree does not show because equal ranges are merged in it: a table copied for each
`\p{..}`, and ranges, which `(?i)` folds one character at a time (about 2 ms for a range over most of
Unicode). It takes any hyphen after a bracket for a range, so it can be too high.

The instruction count alone bounds memory only because large patterns are kept off package `regexp`'s
"onepass" form. It uses that for a pattern that starts with `^` and compiles to fewer than 1,000
instructions, and stores the character table of a class again at every step before the class. 33 tools
with `^(?:\PL(((())))){90}$` (4 KB of config) kept 162 MB that way, and `^\s{1,400}\b{90}\pL$` allocated
290 MB. When steps x characters exceed `maxOnepassSize` (2,000), the compiled expression gets an
empty group `(?:)` in front, which rules that form out and changes no match. Charging for the tables
instead was tried first and cannot work: a bound that catches the shapes above also rejects
ordinary patterns such as the `{1,255}` one, which kept 5 MB as onepass and keeps under 50 KB now.
Smaller patterns, built-ins included unless they are over the same size, compile as before. If a Go
release stops honouring the empty group, `TestWorstAcceptedRegexesAreCheap` fails.

The characters are counted after case is ignored, as in the compiled expression. An earlier version
counted them as typed, and `^[¢-ƹᱵ-ᾄΨ-κ]{0,165}$` looked like 6 characters when it has 122: 196 tools
of it (26 KB) kept 113 MB. Folding is also slowest per character in Latin, Greek and Cyrillic, where
upper and lower case alternate, so `regexParseCost` counts the part of a range below U+0600 twice.

Measured with Go 1.24.13 on macOS arm64. "Start plus reload" is two loads and a registry for each:
- The issue's 200 tools: from 4.2 s, 15.4 GB allocated and 357 MB kept (one run, not repeated) to a
  rejection that allocates 1 MB per load.
- The 162 MB config above now keeps 1 MB, and allocates 14 MB over start plus reload (was 2.8 GB).
- The worst accepted configs a search found, which is not a proven maximum:

  | | Worst found | Config |
  |---|---|---|
  | kept by one registry, by two | 66 MB, 132 MB | 3,658 tools with `^[ω-ϸᲀ-᲏\w]{0,11}$`, just under `maxOnepassSize` |
  | allocated, start plus reload | 616 MB | 9,375 tools with `[Ϋ-Ϛ\w]` in both fields, 960 KB |
  | time, start plus reload | 1.05 to 1.16 s (0.55 s per load) | 1,785 tools with `[`, `\w\W` 20 times, `]` in both fields, the file filled up to 1 MiB with `tools.tN.enabled=false` lines |

  The search was a random hill climb for each of the three, 12 restarts of 6 s. It covered one
  character class of any number of ranges, plus `\w`, `\W`, `\S` or `\pL`, negated or not, anchored or
  not, plain or repeated with `+`, `?`, `{0,n}`, `{1,n}` or `{2,}`. Range ends came from ASCII, Latin, Greek, Cyrillic, Armenian, Georgian,
  Cherokee, Glagolitic, Coptic, Deseret, Osage and Adlam. Earlier searches covered nested groups,
  empty-width parts and `\p{..}`; six of the shapes they found were measured again and cost less.
  The search did not find the time in the table (its own worst was 0.74 s, 10,714 tools with `[Ύ-Ы]`);
  a review did (#969; 10 runs on a busy machine). There, `\w` or `\W` inside a class adds nothing to the
  estimate beyond its length, but folds about 52 letters on every parse. Without the filling the same tools take 0.88
  to 1.00 s. A full 1 MiB of the filling alone, with no regex, takes 0.32 to 0.37 s.
- The fewest tools a realistic pattern was found to allow: `[\x{1F300}-\x{1FAFF}]+` (emoji) in both
  fields is accepted for 18 tools, in one field for 37, because `regexParseCost` takes the start of a
  range written as `\x{..}` for 0 and so charges for everything below it.
- One rejected regex can take 0.17 s to parse (63 ranges over most of Unicode and a syntax error).

A custom regex is compiled once per load instead of six times (#829): validation only parses, which
reports the same errors, because compiling a parsed regex cannot fail.

Do not replace identity matching with `gopsutil.Terminal()` filtering: it is not
implemented on Darwin and would remove all macOS presence. Short exact catalog names
such as `lf`, `mc`, `task`, `spt`, `dust`, `pi`, `spf`, and `dua` remain product ambiguities.

**Depends on / used by:** Consumes config-facing custom tools. Used by `internal/detector`,
presence metadata, usage pruning, settings, status, and watch.

**Open questions / TODO:** Catalog priorities and ambiguous short names may need product
review as usage data accumulates.
