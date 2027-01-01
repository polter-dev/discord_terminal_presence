#!/bin/sh
# Loads termp's completion file as the README says and asks fish what it offers.
export HOME="$(mktemp -d)"
export LC_ALL=C.UTF-8
echo "VERSION $(fish --version)"
fish -i -c true
ls -d "$HOME/.config/fish/completions" || echo "no completions folder after the first fish"
mkdir -p "$HOME/.config/fish/completions"
termp completion fish > "$HOME/.config/fish/completions/termp.fish"
fish -c 'functions __fish_seen_subcommand_from' | grep 'match\|contains'
fish /scout/ask.fish > "$HOME/as-is"
FIXED=1 fish /scout/ask.fish > "$HOME/fixed"
echo "-- key lines, fish as shipped"
grep -E '^termp (autostart install|autostart uninstall|uninstall|autostart|--verbose start|start|-v install)? ?\|' "$HOME/as-is"
echo "-- lines asked: $(wc -l < "$HOME/as-is")"
echo "-- differences: < as shipped, > with the grouped regex of fish 4.0.6"
diff "$HOME/as-is" "$HOME/fixed" && echo "none"
exit 0
