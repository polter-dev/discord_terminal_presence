mods=$(go env GOMODCACHE)
variant() { # NAME SED-EXPRESSION
  rm -rf "/tmp/v/$1"
  cp -r "$PWD" "/tmp/v/$1"
  f="/tmp/v/$1/cmd/termp/main.go"
  if [ "$1" = main ]; then cp /tmp/main/cmd/termp/main.go "$f"; else sed -i "$2" "$f"; fi
  echo "######## $1"
  [ "$1" = main ] || diff cmd/termp/main.go "$f"
  docker run --rm -v "/tmp/v/$1:/src:ro" -v "$mods:/go/pkg/mod:ro" -w /src -e TERMP_REQUIRE_SHELL=fish fish402 sh -c '
    fish --version
    go test ./cmd/termp -run "^TestCompletionOffersOnlyWordsTheCommandAccepts$/^fish( conditions)?$|^TestFishCompletionOffersVerboseOnlyWhereAccepted$" -v -count=1 2>&1 |
      grep -E "^ *--- |unexpected|does not use|^ok|^FAIL|offers \[.*autostart install|panic"'
}
variant branch ''
variant main ''
variant suffix 's/^        contains -- \$word \$argv; and return$/        string match -q -- "*$word" $argv; and return/'
variant firstword 's/^    for word in \$words$/    for word in $words[1]/'
variant oldhelper "s/-n '__termp_seen start' -s f/-n '__fish_seen_subcommand_from start' -s f/"
echo "######## the version check of the permanent step"
for v in 3.7.0 4.0.0 4.0.1 4.0.2 4.0.6 4.0.20 4.1.0; do
  case "fish, version $v" in *" 4.0."[0-2]) echo "$v accepted" ;; *) echo "$v refused" ;; esac
done
