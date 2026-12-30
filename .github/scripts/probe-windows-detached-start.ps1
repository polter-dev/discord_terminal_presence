#Requires -Version 7
# Throwaway probe. Never merge. Reports what happens; it does not assert.
$ErrorActionPreference = 'Stop'
$root = Join-Path $env:RUNNER_TEMP 'probe'
$null = New-Item -ItemType Directory -Force $root

function Build([string]$Label, [string]$Ref, [string[]]$Extra = @()) {
    $source = $PWD.Path
    if ($Ref) {
        $source = Join-Path $root "src-$Label"
        git worktree add --detach $source $Ref 2>&1 | Out-Null
    }
    $exe = Join-Path $root "$Label\bin\termp.exe"
    go build -C $source @Extra -o $exe ./cmd/termp
    if ($LASTEXITCODE) { throw "build $Label failed" }
    Write-Host "built $Label from $(git -C $source rev-parse HEAD) $(git -C $source describe --tags --always)"
}

function Show-Daemons { 
    $all = @(Get-CimInstance Win32_Process -Filter "Name = 'termp.exe'")
    Write-Host "termp.exe processes: $($all.Count)"
    $all | ForEach-Object { Write-Host "  pid $($_.ProcessId): $($_.CommandLine)" }
}

function Run([string]$Exe, [string[]]$Arguments) {
    Write-Host "> termp $Arguments"
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $process = Start-Process $Exe -ArgumentList $Arguments -PassThru -NoNewWindow -RedirectStandardOutput "$root\out.txt" -RedirectStandardError "$root\err.txt"
    $null = $process.Handle
    if (-not $process.WaitForExit(30000)) { Write-Host '  STILL RUNNING after 30s'; return }
    Get-Content "$root\out.txt" | ForEach-Object { Write-Host "  stdout: $_" }
    Get-Content "$root\err.txt" | ForEach-Object { Write-Host "  stderr: $_" }
    Write-Host "  exit code: $($process.ExitCode) ($($watch.ElapsedMilliseconds) ms)"
}

# Every case gets fresh state folders. -Direct launches the daemon itself, with
# no log handle inherited; otherwise the case is the user's `termp start`.
function Case([string]$Title, [string]$Label, [string[]]$Start, [switch]$Direct) {
    Write-Host "`n==== $Title"
    $exe = Join-Path $root "$Label\bin\termp.exe"
    $state = Join-Path $root "state-$([guid]::NewGuid().ToString('N'))"
    foreach ($name in 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA') {
        $dir = Join-Path $state $name
        $null = New-Item -ItemType Directory -Force $dir
        Set-Item "env:$name" $dir
    }
    $log = Join-Path $env:LOCALAPPDATA 'termp\termp.log'
    if ($Direct) {
        Write-Host "> (launched directly, hidden) termp $Start"
        $daemon = Start-Process $exe -ArgumentList $Start -PassThru -WindowStyle Hidden
        $null = $daemon.Handle
    } else {
        Run $exe $Start
    }
    Start-Sleep -Seconds 5
    Show-Daemons
    if ($Direct) { Write-Host "  direct daemon exited: $($daemon.HasExited) $(if ($daemon.HasExited) { "code $($daemon.ExitCode)" })" }
    Run $exe @('status')
    Write-Host "termp.log (LOCALAPPDATA\termp\termp.log):"
    if (Test-Path $log) { Get-Content $log | ForEach-Object { Write-Host "  | $_" } } else { Write-Host '  (missing)' }
    Run $exe @('stop')
    Start-Sleep -Seconds 1
    Show-Daemons
    Get-Process termp -ErrorAction SilentlyContinue | Stop-Process -Force
}

# The same source with one more sharing flag, through a build overlay on the
# runner only: shows whether the sharing mode is the whole cause.
$original = Join-Path $PWD 'cmd\termp\log_rotation_windows.go'
$patched = Join-Path $root 'log_rotation_windows.go'
$text = Get-Content $original -Raw
$changed = $text.Replace('windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,', 'windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,')
if ($changed -eq $text) { throw 'overlay changed nothing' }
Set-Content $patched $changed -NoNewline
$overlay = Join-Path $root 'overlay.json'
@{ Replace = @{ $original = $patched } } | ConvertTo-Json | Set-Content $overlay

Build 'main' ''
Build 'v0.1.4' 'v0.1.4'
Build 'v0.1.3' 'v0.1.3'
Build 'main-sharewrite' '' @('-overlay', $overlay)

Case 'CONTROL main: foreground, login-service marker' 'main' @('start', '--foreground', '--internal-daemon-log') -Direct
Case 'CONTROL main: same detached child, launched without an inherited log handle' 'main' @('start', '--internal-detached-child') -Direct
Case 'PROBE main: termp start' 'main' @('start')
Case 'PROBE main: termp start (second time)' 'main' @('start')
Case 'PROBE v0.1.4: termp start' 'v0.1.4' @('start')
Case 'PROBE v0.1.3: termp start' 'v0.1.3' @('start')
Case 'PROBE main plus FILE_SHARE_WRITE: termp start' 'main-sharewrite' @('start')
exit 0
