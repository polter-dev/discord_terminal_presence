# inside a golang image: the PR's tests against main's product code, the head and each mutation
set -eu
apt-get update -qq > /tmp/apt.log 2>&1
apt-get install -y -qq --no-install-recommends fish zsh > /tmp/apt.log 2>&1
cp -r /src /work
rm -rf /work/.git
cd /work
echo "==== $(fish --version), $(go version)"
cp cmd/termp/main.go /tmp/head.go
for v in head main m1-tail m2-after-cursor m3-one-old m4-no-fallback m5-only-o; do
  cp /tmp/head.go cmd/termp/main.go
  case $v in
    head) ;;
    main) cp /w/main_old.go cmd/termp/main.go ;;
    *) git apply --unidiff-zero "scratch/$v.patch" ;;
  esac
  echo "######## $v"
  diff /tmp/head.go cmd/termp/main.go > /tmp/d || [ "$v" = main ] || grep '^[<>]' /tmp/d
  timeout 240 go test ./cmd/termp -timeout 200s -count=1 -v \
    -run '^(TestCompletionOffersOnlyWordsTheCommandAccepts|TestFishCompletionOffersVerboseOnlyWhereAccepted|TestCompletionTableMatchesTheParser)$/^(fish|fish_conditions|fish_live)$' \
    > /tmp/t 2>&1 || :
  grep -E '^ *--- |_test.go:(987|1183|1213|[0-9]+: fish:)|unknown option|want |^ok|^FAIL|fish, version' /tmp/t | cut -c1-230 || :
done
