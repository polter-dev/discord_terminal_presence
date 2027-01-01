export HOME="$(mktemp -d)" LC_ALL=C.UTF-8
mkdir -p "$HOME/.config/fish/completions"
termp completion fish > "$HOME/.config/fish/completions/termp.fish"
n=0
for line in 'termp autostart install --' 'termp --verbose start ' 'termp --verbose start --' 'termp autostart '; do
  n=$((n + 1))
  tmux new-session -d -s "s$n" -x 110 -y 14 fish
  sleep 3
  tmux send-keys -t "s$n" -l "$line"
  sleep 1
  tmux send-keys -t "s$n" Tab
  sleep 2
  echo "==== $1: typed '$line' then TAB"
  tmux capture-pane -p -t "s$n" | grep -v '^ *$'
  tmux kill-session -t "s$n"
done
