# Config schema

On macOS and Linux, the default location is `~/.config/termp/config.toml`, or
`$XDG_CONFIG_HOME/termp/config.toml` when `XDG_CONFIG_HOME` is set. Windows uses the
native user config directory, normally `%AppData%\termp\config.toml`.

The format is TOML. Valid changes hot-reload (except `fallback_messages`, which is
chosen once per daemon session; see its row below); an invalid edit leaves a running daemon's
last-good behavior in place. If an existing config is already invalid when the daemon
starts, the daemon stays running but disables presence, as `enabled = false` does, until a
valid change reloads.
Missing config files still use enabled first-run defaults. Startup load failures are
surfaced through stderr, daemon logs, `termp status`, and the watch warning banner.
Hot-reload failures are surfaced through the daemon log, status, and the live watch
banner; status reports that last-good behavior remains active instead of claiming
presence is off. Unknown keys and unknown tool IDs produce warnings instead
of aborting the load.

Generate the current fully commented schema with:

```sh
termp config init
```

Use `termp config init --force` only when intentionally replacing an existing regular
config file.

## Design principles

- **Privacy first:** working-directory display is off by default.
- **Layered controls:** global settings are followed by display/privacy defaults and
  per-tool overrides.
- **Extensible:** custom tools can supply exact or regex identity matching and an image
  URL, Discord asset key, or icon slug.

## Global options

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `enabled` | bool | `true` | Master switch; false clears presence, and the daemon stops looking for tools and records nothing about them |
| `start_at_login` | bool | `true` | Setup preference mirrored by login-service installation |
| `update_check` | bool | `true` | Permit anonymous GitHub release checks |
| `auto_update` | bool | `false` | Install newer releases in the background, best effort; on macOS and Linux the daemon then restarts itself onto the new version when no tool is detected or the featured tool changes (not a daemon started by hand on Linux from Homebrew) |
| `scan_interval` | duration | `"3s"` | Process-scan cadence; must be positive |
| `idle_clear_timeout` | duration | `"20m"` | Terminal-idle timeout; zero disables idle clearing |
| `pin` | string | `""` | Preferred featured tool ID while it is eligible |
| `headliner_idle_timeout` | duration | `"60s"` | Idle time before a busier tool may replace the current featured tool |
| `activity_switching` | bool | `true` | Allow activity-based featured-tool changes |
| `details_format` | string | `"Using {tool}"` | Custom details template supporting `{tool}` and `{dir}` |
| `fallback_messages` | string[] | built-in messages | Non-empty details choices when no directory or collection is rendered. One is chosen when the daemon starts (once per session, to avoid flicker), so edits apply after `termp stop` + `termp start` |
| `feedback_url` | URL | project feedback URL | Link opened by the settings feedback action |

`NO_UPDATE_CHECK` disables release checks whenever that environment variable is present,
regardless of `update_check`.

## UI options (`[ui]`)

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `accent_color` | string | `"purple"` | Named palette color or `#RGB`/`#RRGGBB` value |

Supported names are `purple`, `blue`, `green`, `orange`, `pink`, and `red`. An invalid
accent produces a warning and falls back to purple.

## Display options (`[display]`)

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `tool_name` | bool | `true` | Allow the tool's identity anywhere in the published activity: the activity name, the details/state text, and the large/small image key, URL, and tooltip text. When off, the activity header falls back to "Terminal Presence" and no per-tool image is sent (Discord falls back to the app icon). |
| `elapsed_timer` | bool | `true` | Send the episode start timestamp |
| `small_image` | bool | `true` | Show the highest-ranked other tool as the small image |
| `collection` | bool | `true` | Render other enabled tools in collection text |
| `buttons` | bool | `true` | Allow activity buttons |

## Privacy options (`[privacy]`)

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `show_directory` | bool | `false` | Opt in to directory display |
| `directory_allowlist` | string[] | unset | Allowed path prefixes; unset allows any path after opt-in |
| `directory_basename_only` | bool | `true` | Show only the final path component; false shows at most the last two components. Either way, the home directory itself normally renders as `~` rather than the account name (falls back on an unusual volume, or a redirected home on Windows). A home reached through a symbolic link is recognized on macOS and Linux; if home cannot be resolved there, no directory is shown |

Allowlist entries expand `~` and are compared by path components, not raw string prefix.
On Windows `~\dev` means the same as `~/dev`; write it in single quotes (`'~\dev'`), or double
the backslash in double quotes (`"~\\dev"`).
On a Linux system whose home is behind a link (`/home -> /var/home`), write the physical
path (`/var/home/alice`) instead of `~`: links are not resolved there, so `~` and `~/...`
entries match nothing. An absent `directory_allowlist` key means "no restriction configured" (any path is allowed once
`show_directory` is on). A blank entry anywhere in a top-level or per-tool allowlist (e.g.
`[""]`, `[" "]`) is always a validation error (#449): no generated config has ever contained
one, so it is always a typo, and silently dropping it (the old behavior) could turn a
restrictive allowlist into an unrestricted one. A present-but-empty **top-level**
`directory_allowlist = []` is different: `termp config init` emitted exactly this for every
config generated before #449, so treating it as a hard error would silently disable presence
on upgrade for every existing user. It instead loads successfully, still means "no
restriction configured" (identical to an absent key), and adds a `Config.Warnings` entry
(surfaced at startup and in `status`) noting the key allows every directory and can be
removed.

## CTA options (`[cta]`)

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `enabled` | bool | `true` | Add the project CTA if fewer than two tool buttons exist |
| `label` | string | `"What is this?"` | CTA button label |
| `url` | URL | `https://termp.polter.sh/` | CTA target |

## Per-tool overrides (`[tools.<id>]`)

Each tool may override:

- `enabled`
- `tool_name`
- `elapsed_timer`
- `small_image`
- `show_directory`
- `directory_allowlist`
- `directory_basename_only`
- `buttons`

An explicitly empty per-tool allowlist or button list replaces the corresponding global
or built-in value (unlike the top-level allowlist, a present-but-empty per-tool
`directory_allowlist = []` is valid: it deliberately opts that tool out of the global
allowlist). A blank entry within a per-tool allowlist (e.g. `[""]`) is still a validation
error, same as at the top level.

`<id>` must be the exact, case-sensitive ID of a built-in tool or a `custom_tools` entry, not
its command name: Claude Code is `claude-code`, not `claude`. `termp status` shows the ID of
the detected tool. A section whose ID matches no tool has no effect and produces one warning
that names it, as does an unknown `pin`; the rest of the config still applies.

## Custom tools (`[[custom_tools]]`)

| Key | Required | Meaning |
| --- | --- | --- |
| `id` | yes | Stable ID; reusing a built-in ID replaces it |
| `display_name` | yes | User-facing name, 2–128 characters |
| `match.name` or `match.regex` | one | Exact or regex match against process identity |
| `exclude` | no | Regex rejecting a process by the same identity or by an immediate helper subcommand |
| `image_url`, `image_key`, or `icon_slug` | one | Image source |
| `icon_source` | no | `simpleicons`, `lobehub`, `url`, or `key` |
| `priority` | no | Higher-priority match and selection tie-breaker |
| `buttons` | no | Up to two `{ label, url }` entries |

IDs, display names, images, and buttons have Discord-facing length and URL validation.
Regexes are compiled when the registry is built. Three limits keep a config from using a lot of
time or memory (#829): a regex has at most 200 characters, one regex may use at most 25,000
program steps, and all regexes in `[[custom_tools]]` together at most 150,000. Mostly repeat counts
matter, because a repeated part counts once for every repeat: `[a-z0-9_-]{1,64}` uses about 140 steps,
`a{1,1000}` about 2,000, and each `\p{..}` adds 200. Ordinary patterns stay far below this: 200 tools
that each list 20 program names use a third of the total. A config over a limit is invalid, and the
error names the tool and the limit. For one regex, use smaller repeat counts or fewer character
ranges; for the total, use fewer tools or simpler patterns.
Matching uses process identity and
recognized runtime entrypoints, not arbitrary later command arguments.

## Example

```toml
enabled = true
update_check = true
auto_update = false
scan_interval = "3s"
idle_clear_timeout = "20m"
pin = ""
headliner_idle_timeout = "60s"
activity_switching = true

[display]
tool_name = true
elapsed_timer = true
small_image = true
collection = true
buttons = true

[privacy]
show_directory = false
directory_allowlist = ["~/dev", "~/work/oss"]
directory_basename_only = true

[tools.claude-code]
show_directory = true
directory_allowlist = ["~/dev/oss"]

[[custom_tools]]
id = "lazygit"
display_name = "lazygit"
match = { name = "lazygit" }
icon_slug = "lazygit"
icon_source = "simpleicons"
priority = 10
```

## Resolution and validation

1. Global `enabled = false` suppresses every activity.
2. A per-tool `enabled = false` suppresses that tool.
3. Per-tool display/privacy values override their global section.
4. Per-tool buttons replace registry defaults; the CTA may fill a remaining slot.

The daemon does not look for tools while `enabled = false`, so when you turn presence on again:

- A tool that was open the whole time normally keeps its elapsed time. This is also so if you left
  it untouched past `idle_clear_timeout` and used it again before turning presence on.
- A tool you started in the meantime counts from the moment presence came back.
- If the daemon restarted in the meantime, elapsed times start again.
- The tool shown before can appear first, even if you now work in another one and only left it
  open. The other one takes over once `headliner_idle_timeout` (default 60 s) has passed.

`scan_interval` and `headliner_idle_timeout` must be positive Go durations.
`idle_clear_timeout` must be non-negative. Directory display stays disabled until
explicitly enabled, and at most two validated HTTP(S) buttons reach Discord.

Related references: [`detection.md`](detection.md) and [`assets.md`](assets.md).
