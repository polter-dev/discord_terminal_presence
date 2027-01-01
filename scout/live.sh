#!/bin/sh
# Types at a real interactive fish prompt in tmux, presses TAB, and prints the screen.
export HOME="$(mktemp -d)"
export LC_ALL=C.UTF-8
mkdir -p "$HOME/.config/fish/completions"
termp completion fish > "$HOME/.config/fish/completions/termp.fish"
n=0
for line in 'termp autostart install --' 'termp autostart install -' 'termp --verbose start ' 'termp start '; do
  n=$((n + 1))
  tmux new-session -d -s "s$n" -x 110 -y 14 fish
  sleep 3
  tmux send-keys -t "s$n" -l "$line"
  sleep 1
  tmux send-keys -t "s$n" Tab
  sleep 2
  echo "==== typed '$line' then TAB"
  tmux capture-pane -p -t "s$n" | grep -v '^ *$'
  tmux kill-session -t "s$n"
done
for args in 'autostart install --all' 'autostart install --yes' '--verbose start enable' '--verbose start install'; do
  echo "==== termp $args"
  termp $args 2>&1 | head -3
  termp $args > "$HOME/out" 2>&1
  echo "exit $?"
done
