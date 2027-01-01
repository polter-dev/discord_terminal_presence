#!/bin/sh
# summary.sh LOG...: counts for each loop log.
for log in "$@"; do
  echo "== $(basename "$log") | subtests: PASS $(grep -acE '^ +--- PASS' "$log") FAIL $(grep -acE '^ +--- FAIL' "$log") SKIP $(grep -acE '^ +--- SKIP' "$log") | cleanup failures: $(grep -ac 'RemoveAll cleanup' "$log")"
  grep -aoE 'DIAG [a-z]+ .*' "$log" | sed 's/ | took.*//; s/ took=.*//' | sort | uniq -c
  grep -aoE 'recorded [0-9]+ of [0-9]+ lines: .*|no process id of the shell[^"]*|no prompt after TAB|^panic: .*' "$log" | cut -c1-160 | sort | uniq -c
done
exit 0
