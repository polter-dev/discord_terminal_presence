# usage: box.sh <out name>, inside a container
set -eu
if command -v apt-get > /tmp/which; then
  apt-get update -qq > /tmp/apt.log 2>&1
  apt-get install -y -qq --no-install-recommends fish tmux > /tmp/apt.log 2>&1
elif command -v apk > /tmp/which; then
  apk add fish tmux > /tmp/apt.log 2>&1
else
  dnf install -y fish tmux > /tmp/apt.log 2>&1
fi
out=/out/$1
mkdir -p "$out" /usr/local/bin /tmp/files/autostart /tmp/files/status /tmp/files/start
echo "VERSION $1: $(fish --version)"
fish --version > "$out/version"
for n in termp sudo; do printf '#!/bin/sh\nexit 0\n' > /usr/local/bin/$n; chmod +x /usr/local/bin/$n; done
touch /tmp/files/install /tmp/files/uninstall /tmp/files/restart /tmp/files/init /tmp/files/termp
chmod +x /tmp/files/termp
cd /tmp/files
export LC_ALL=C.UTF-8 PATH="/usr/local/bin:$PATH"
home() { # home <script>: a fresh HOME with that script installed
  export HOME="/tmp/h-$1"
  mkdir -p "$HOME/.config/fish/completions"
  cp "/w/$1.fish" "$HOME/.config/fish/completions/termp.fish"
}
for side in main head onlyo nofb; do
  home $side
  code=0
  timeout 400 fish /scratch/ask.fish > "$out/$side" 2> "$out/$side.err" || code=$?
  echo "$side: exit $code, $(wc -l < "$out/$side") lines, $(wc -c < "$out/$side.err") bytes on stderr"
  head -3 "$out/$side.err"
done

echo "-- helper of fish unchanged, and the script sourced twice"
home head
fish -c 'functions --no-details __fish_seen_subcommand_from > /tmp/f1
  source /w/head.fish; functions --no-details __fish_seen_subcommand_from > /tmp/f2; cmp /tmp/f1 /tmp/f2; and echo "fish helper unchanged"
  functions -a | string match "*termp*"
  complete -C "termp autostart install -" > /tmp/o1
  source /w/head.fish; complete -C "termp autostart install -" > /tmp/o2; cmp /tmp/o1 /tmp/o2; and echo "same offers after a second source"
  functions --no-details __termp_seen | grep -c "^function"' 2>&1 || echo 'helper check exit code not 0'

if [ "${TIMES:-}" = 1 ]; then
  for round in 1 2 3 4; do for side in main head; do
    home $side
    a=$(date +%s%N)
    fish -c 'for i in (seq 200); complete -C "termp autostart install -"; end' > /tmp/o3
    b=$(date +%s%N)
    echo "TIME $side: $(( (b - a) / 200000 )) us a TAB"
  done; done
fi

if [ "${LIVE:-}" = 1 ]; then
  : > /tmp/tmux.conf
  live() { # live <side> <before> <after>
    home "$1"
    tmux -f /tmp/tmux.conf new-session -d -x 110 -y 20 -s t "exec fish" 2> /tmp/tmux.err
    sleep 1.5
    tmux send-keys -t t -l "$2$3"
    n=${#3}
    while [ $n -gt 0 ]; do tmux send-keys -t t Left; n=$((n - 1)); done
    sleep 0.3
    tmux send-keys -t t Tab
    sleep 0.9
    tmux capture-pane -p -t t | sed '/^ *$/d; /Welcome to fish/d; /^Type .*help/d'
    tmux kill-session -t t
    sleep 0.2
  }
  one() {
    for side in ${SIDES:-main head}; do live $side "$1" "$2" > /tmp/live-$side; done
    echo "LIVE [$1|$2]"
    if cmp -s /tmp/live-main /tmp/live-head; then echo "  main and head: same screen"; else echo "  DIFFERENT, main:"; cat /tmp/live-main; echo "  head:"; fi
    cat /tmp/live-head
    if [ -f /tmp/live-nofb ]; then echo "  without the fallback:"; cat /tmp/live-nofb; fi
  }
  one "termp autostart install --" ""
  one "termp --verbose start " ""
  one "termp autostart " " uninstall"
  one "termp start --" " autostart"
  one "termp ins" " restart"
  one "termp config " " init --force"
  one "termp autostart install --" " status"
  one "termp " " start"
fi
