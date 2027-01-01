# ask.fish SCRIPT LINES: what fish offers, with descriptions, one output line for each line.
source $argv[1]; or exit 1
set -g c start
while read -l line
    printf '%s |' "$line"
    for suffix in '' - -- s
        printf ' %s[%s]' "$suffix" (complete -C "$line $suffix" | string replace \t '=' | string join ';'; or echo none)
    end
    echo
end < $argv[2]
