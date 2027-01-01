export HOME="$(mktemp -d)" LC_ALL=C.UTF-8
cd "$HOME"
echo "VERSION $(fish --version)"
for lines in /w/table /scratch/extra; do
  for side in main branch; do
    fish /scratch/ask.fish /w/$side.fish $lines > $side.out 2> $side.err
    echo "$side: exit $?, $(wc -c < $side.err) bytes on stderr, $(grep -c 'help' $side.out) lines with offers"
    head -5 $side.err
  done
  cmp -s main.out branch.out && same=yes || same=no
  echo "RESULT $(fish --version) ${lines##*/}: $(wc -l < branch.out) lines asked, $(diff main.out branch.out | grep -c '^>') differ, identical=$same"
  diff main.out branch.out
done
for side in main branch main branch; do
  cat > time.fish <<EOF
source /w/$side.fish
for i in (seq 50)
    complete -C 'termp autostart install -' > out
end
EOF
  s=$(date +%s%N); fish time.fish; e=$(date +%s%N)
  echo "TIME $side: $(( (e - s) / 50000 )) us for one TAB (50 in one fish, start included)"
done
exit 0
