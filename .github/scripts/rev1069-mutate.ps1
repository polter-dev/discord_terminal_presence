param([string]$Mutation)
$ErrorActionPreference = 'Stop'
$file, $old, $new = switch ($Mutation) {
    'none' { return }
    'plain-query' { 'internal/service/runner_windows.go', 'if name == "schtasks" &&', 'if name == "never" &&' }
    'snapshot-as-queried' { 'internal/service/windows.go', 'previousTaskXML = encodeTaskXML(string(snapshot))', 'previousTaskXML = snapshotXML' }
    'cmd-only-kill' { 'internal/service/runner_windows.go', '_ = child.Kill()', '_ = child' }
    default { throw "unknown mutation $Mutation" }
}
$text = Get-Content $file -Raw
if (-not $text.Contains($old)) { throw "text to mutate not found: $old" }
Set-Content $file $text.Replace($old, $new) -NoNewline
git diff --stat
git diff -U0 -- internal/service | Select-Object -Last 3
