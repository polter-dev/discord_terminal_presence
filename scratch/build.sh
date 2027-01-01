set -eu
mkdir -p /tmp/w /tmp/v
main=264a54fa92775689099274fb7c7a4b36e4ace20a
git worktree add -q /tmp/main $main
echo "main script from $(git -C /tmp/main log -1 --format=%H)"
CGO_ENABLED=0 go build -buildvcs=false -o /tmp/w/termp-branch ./cmd/termp
(cd /tmp/main && CGO_ENABLED=0 go build -buildvcs=false -o /tmp/w/termp-main ./cmd/termp)
export HOME=/tmp/h
mkdir -p "$HOME"
for shell in bash zsh fish; do
  for side in main branch; do /tmp/w/termp-$side completion $shell > /tmp/w/$side.$shell; done
done
for shell in bash zsh; do cmp /tmp/w/main.$shell /tmp/w/branch.$shell && echo "$shell: byte-identical"; done
echo "fish: main with the helper renamed, against the branch"
sed 's/__fish_seen_subcommand_from/__termp_seen/g' /tmp/w/main.fish | diff - /tmp/w/branch.fish || :
echo "conditions on fish's helper in the branch: $(grep -c __fish_seen /tmp/w/branch.fish || :)"
HOME=/home/runner go test ./cmd/termp -run '^TestWriteTable$' -count=1
wc -l /tmp/w/table
printf 'FROM golang:1.24.13-trixie\nRUN apt-get update && apt-get install -y --no-install-recommends fish tmux\n' | docker build -q -t fish402 -
docker run --rm fish402 fish --version
