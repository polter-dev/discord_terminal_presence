# Throwaway review script: one line of counts for each log named.
for log in "$@"; do
  echo "SUM $log runs=$(grep -acE '^ *--- (PASS|FAIL): [^ /]+/' "$log") failed=$(grep -acE '^ *--- FAIL: [^ /]+/' "$log") removeall=$(grep -ac 'RemoveAll cleanup' "$log") alive=$(grep -ac 'REV return alive=true' "$log") returns=$(grep -ac 'REV return' "$log") history_at_return=$(grep -ac 'REV return.*history=true' "$log") recorded_failures=$(grep -ac ' recorded .* lines' "$log")"
  grep -aoE 'cleanup left=\[[^]]*\]' "$log" | sort | uniq -c | sort -rn | head -5
  grep -aoE 'ps="[^"]*"' "$log" | sed -E 's/[0-9]+/N/' | sort | uniq -c | sort -rn | head -6
  grep -aoE 'procs=\[[^]]*\]' "$log" | sort | uniq -c | sort -rn | head -6
  grep -aoE 'who="[^"]*"' "$log" | head -1
  grep -aoE 'took=[^ ]+' "$log" | sort | uniq -c | sort -k2 | tail -1
done
