# Prints what fish offers for a wide set of command lines, one line each.
# FIXED=1 first defines the helper as fish 4.0.6 and later ship it.
if set -q FIXED
    function __fish_seen_subcommand_from
        set -l regex (string escape --style=regex -- (commandline -pxc)[2..] | string join '|')
        string match -rq -- "^($regex)\$" $argv
    end
end

set -l lines 'termp '
for pre in '' '-v ' '--verbose '
    for c in start stop status settings watch version update setup config completion autostart install uninstall enable disable help
        set -a lines "termp $pre$c "
    end
    for a in enable disable status install uninstall
        set -a lines "termp $pre""autostart $a "
    end
    set -a lines "termp $pre""config init " "termp $pre""completion uninstall " "termp $pre""completion bash "
end
set -a lines 'termp autostart install --force ' 'termp start -f ' 'termp start --verbose ' 'termp status -v ' 'termp completion -v uninstall ' 'termp uninstall --all ' 'termp config init --force '

for l in $lines
    set -l plain (complete -C "$l" | string split -f1 \t)
    set -l dash (complete -C "$l-" | string split -f1 \t)
    echo "$l| plain: $plain | dash: $dash"
end
