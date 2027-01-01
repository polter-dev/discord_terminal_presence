# The termp script is loaded by fish itself from the completions folder, as a user's is.
set -g c autostart
set -g s start
set -g both autostart install
for line in (cat /w/lines)
    set -l offers (complete -C "$line" | string replace \t =)
    printf '%s\x01' "$line"
    test (count $offers) -gt 0; and printf '%s\x02' $offers
    printf '\n'
end
