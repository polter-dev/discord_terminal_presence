$ErrorActionPreference = 'Continue'
git worktree add --detach ../basetree f8055ebb7063e83caf243732c756506457599cdf
$repo = (Get-Location).Path
$builds = @{ base = (Resolve-Path ../basetree).Path; head = $repo }
foreach ($name in 'base', 'head') {
    Push-Location $builds[$name]
    go build -o "$env:RUNNER_TEMP/$name/termp.exe" ./cmd/termp
    go build -ldflags=-H=windowsgui -o "$env:RUNNER_TEMP/$name/termpw.exe" ./cmd/termpw
    Pop-Location
}
$dir = "$env:LOCALAPPDATA\Programs\termp"
$null = New-Item -ItemType Directory $dir -Force
Copy-Item "$env:RUNNER_TEMP/head/*" $dir -Force
& "$dir\termp.exe" autostart install
Start-Sleep 3
schtasks /End /TN '\Terminal Presence\termp'
& "$dir\termp.exe" stop
Start-Sleep 5
foreach ($round in 1, 2) {
    foreach ($name in 'base', 'head') {
        Copy-Item "$env:RUNNER_TEMP/$name/termp.exe" "$dir\termp.exe" -Force
        foreach ($cmd in @('status'), @('autostart', 'status'), @('autostart', 'disable'), @('autostart', 'install')) {
            $times = foreach ($i in 1..11) {
                $sw = [Diagnostics.Stopwatch]::StartNew()
                $null = & "$dir\termp.exe" @cmd 2>&1
                $sw.Stop()
                if ("$cmd" -eq 'autostart install') { $null = schtasks /End /TN '\Terminal Presence\termp' 2>&1; $null = & "$dir\termp.exe" stop 2>&1 }
                [int]$sw.ElapsedMilliseconds
            }
            $sorted = @($times | Sort-Object)
            Write-Host "TIME round $round $name '$cmd' exit $LASTEXITCODE median $($sorted[5]) ms min $($sorted[0]) max $($sorted[10])"
        }
        Start-Sleep 3
    }
}
& "$dir\termp.exe" autostart uninstall --force
exit 0
