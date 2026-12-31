#Requires -Version 7
<#
Runs the Windows autostart checks that #472 and #545 left without a recorded
run, against the archive and Scoop manifest GoReleaser produced in -Dist.

It also runs the plain background `termp start` with its own state folders,
because only a real detached child inherits an open log handle (#871).

It registers and runs the real "\Terminal Presence\termp" scheduled task, so
it is only for a disposable CI runner. It cannot observe a real logon or
whether a console window is visible; the runner has no interactive desktop.
Every check prints PASS or FAIL and the script exits 1 if any failed.
#>
param([Parameter(Mandatory)][string]$Dist)

$ErrorActionPreference = 'Stop'
$TaskName = '\Terminal Presence\termp'
$Log = Join-Path $env:LOCALAPPDATA 'termp\termp.log'
$script:Failures = [System.Collections.Generic.List[string]]::new()

function Check([string]$Name, [bool]$Ok, [string]$Detail = '') {
    if ($Ok) { Write-Host "PASS  $Name" } else { Write-Host "FAIL  $Name"; $script:Failures.Add($Name) }
    if ($Detail.Trim()) { Write-Host ($Detail.TrimEnd() -replace '(?m)^', '        ') }
}

function Invoke-Native([string]$Exe, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    $output = & $Exe @Arguments 2>&1 | ForEach-Object { "$_" } | Out-String
    [pscustomobject]@{ Code = $LASTEXITCODE; Output = $output }
}

function Wait-Until([scriptblock]$Condition, [int]$Seconds = 30) {
    $deadline = (Get-Date).AddSeconds($Seconds)
    do {
        $value = & $Condition
        if ($value) { return $value }
        Start-Sleep -Milliseconds 500
    } while ((Get-Date) -lt $deadline)
    return $null
}

function Get-TaskAction {
    $query = Invoke-Native schtasks @('/Query', '/TN', $TaskName, '/XML')
    if ($query.Code -ne 0) { return $null }
    # The declaration says UTF-16 but this is already a decoded string.
    ([xml]($query.Output -replace '<\?xml[^>]*\?>', '')).Task.Actions.Exec
}

function Format-Action($Action) {
    if (-not $Action) { return 'no task registered' }
    "Command:   $($Action.Command)`nArguments: $($Action.Arguments)"
}

# termp.exe daemons whose image lives under $Dir.
function Get-Daemon([string]$Dir) {
    @(Get-CimInstance Win32_Process -Filter "Name = 'termp.exe'" |
        Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($Dir, 'OrdinalIgnoreCase') -and $_.CommandLine -match 'start --foreground' })
}

function Get-LogLines {
    if (Test-Path $Log) { @(Get-Content $Log) } else { @() }
}

# Leave no daemon behind between checks. `termp stop` also catches a daemon
# that schtasks /End left running, so one failed check cannot cascade.
function Reset-Daemon([string]$Dir, [string]$Termp) {
    $null = Invoke-Native schtasks @('/End', '/TN', $TaskName)
    $null = Invoke-Native $Termp @('stop')
    $null = Wait-Until { (Get-Daemon $Dir).Count -eq 0 } 20
}

# schtasks /Run, then confirm the daemon starts, logs its start, stays up, and
# that schtasks /End stops it.
function Test-TaskRun([string]$Label, [string]$Dir, [string]$Termp, [string]$WantArgument, [string]$WantParent, [string]$WantTrigger) {
    Reset-Daemon $Dir $Termp
    $logBefore = (Get-LogLines).Count
    $runStart = Get-Date
    $run = Invoke-Native schtasks @('/Run', '/TN', $TaskName)
    Check "${Label}: schtasks /Run exits 0" ($run.Code -eq 0) $run.Output

    $daemon = Wait-Until { Get-Daemon $Dir | Where-Object { $_.CreationDate -ge $runStart -and $_.CommandLine -like "*$WantArgument*" } }
    Check "${Label}: daemon process starts with $WantArgument" ([bool]$daemon) `
        ((@(Get-Daemon $Dir) | ForEach-Object { "pid $($_.ProcessId) started $($_.CreationDate): $($_.CommandLine)" }) -join "`n")
    if (-not $daemon) { Reset-Daemon $Dir $Termp; return }
    $daemon = @($daemon)[0]
    if ($WantParent) {
        $parent = Get-CimInstance Win32_Process -Filter "ProcessId = $($daemon.ParentProcessId)"
        Check "${Label}: daemon parent is $WantParent" ($parent.Name -eq $WantParent) "daemon pid $($daemon.ProcessId), parent: $($parent.ExecutablePath)"
    }

    $wantLine = "daemon started: *trigger=`"$WantTrigger`""
    $started = Wait-Until { Get-LogLines | Select-Object -Skip $logBefore | Where-Object { $_ -like "*$wantLine*" } } 15
    Check "${Label}: termp.log records '$wantLine'" ([bool]$started) `
        ("last lines of ${Log}:`n" + ((Get-LogLines | Select-Object -Last 8) -join "`n"))

    Start-Sleep -Seconds 15
    Check "${Label}: daemon is still running 15s later" ([bool](Get-Process -Id $daemon.ProcessId -ErrorAction SilentlyContinue)) `
        ("last lines of ${Log}:`n" + ((Get-LogLines | Select-Object -Last 8) -join "`n"))

    $end = Invoke-Native schtasks @('/End', '/TN', $TaskName)
    $stopped = Wait-Until { -not (Get-Process -Id $daemon.ProcessId -ErrorAction SilentlyContinue) } 20
    Check "${Label}: schtasks /End stops the daemon" ($end.Code -eq 0 -and $stopped) `
        ($end.Output + $(if (-not $stopped) { "daemon pid $($daemon.ProcessId) is still running" }))
    Reset-Daemon $Dir $Termp
}

function Test-Uninstall([string]$Label, [string]$Termp) {
    $uninstall = Invoke-Native $Termp @('autostart', 'uninstall')
    Check "${Label}: autostart uninstall (no --force) exits 0 and removes the task" ($uninstall.Code -eq 0 -and -not (Get-TaskAction)) $uninstall.Output
}

function Get-ShippedArchive {
    $zips = @(Get-ChildItem $Dist -Filter 'termp_*_windows_amd64.zip')
    if ($zips.Count -ne 1) { throw "want exactly one windows_amd64 archive in $Dist, found $($zips.Count)" }
    $zips[0]
}

# One background `termp start`, checked, then `termp stop`.
function Test-DetachedRun([string]$Label, [string]$Termp, [string]$StateLog) {
    $start = Invoke-Native $Termp @('start')
    $started = $start.Output -match 'started in the background \(pid (\d+)\)'
    Check "${Label}: termp start exits 0 and reports the background daemon" ($start.Code -eq 0 -and $started) `
        "exit code $($start.Code)`n$($start.Output)termp.log:`n$(Get-Content $StateLog -Tail 5 | Out-String)"
    if (-not $started) { return }
    $daemonPid = [int]$Matches[1]

    Start-Sleep -Seconds 5
    Check "${Label}: daemon is still running 5s later" ([bool](Get-Process -Id $daemonPid -ErrorAction SilentlyContinue)) "pid $daemonPid"
    $record = Get-Content $StateLog | Where-Object { $_ -like '*daemon started: *trigger="background start"*' }
    Check "${Label}: termp.log has the background start record" ([bool]$record) (Get-Content $StateLog -Tail 5 | Out-String)

    $stop = Invoke-Native $Termp @('stop')
    $gone = Wait-Until { -not (Get-Process -Id $daemonPid -ErrorAction SilentlyContinue) } 20
    Check "${Label}: termp stop exits 0 and the daemon is gone" ($stop.Code -eq 0 -and $gone) $stop.Output
}

function Test-DetachedStart {
    $state = Join-Path $env:RUNNER_TEMP 'detached-start'
    $dir = Join-Path $state 'app'
    Expand-Archive (Get-ShippedArchive).FullName -DestinationPath $dir
    $termp = Join-Path $dir 'termp.exe'
    $saved = @{}
    foreach ($name in 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA') {
        $saved[$name] = [Environment]::GetEnvironmentVariable($name)
        $folder = (New-Item -ItemType Directory (Join-Path $state $name)).FullName
        [Environment]::SetEnvironmentVariable($name, $folder)
    }
    $stateLog = Join-Path $env:LOCALAPPDATA 'termp\termp.log'
    try {
        Test-DetachedRun '#871 termp start' $termp $stateLog

        # The child rotates at startup, while its inherited stderr is still open.
        Add-Content $stateLog ("filler line`n" * 100000)
        $size = (Get-Item $stateLog).Length
        Test-DetachedRun '#871 termp start with a full log' $termp $stateLog
        $rotated = Get-Item "$stateLog.1" -ErrorAction SilentlyContinue
        Check '#871 full log: rotation moved the whole log to termp.log.1 and nothing wrote to it after' `
            ($rotated.Length -eq $size -and (Get-Item $stateLog).Length -lt 1MB) "want $size bytes, termp.log.1 has $($rotated.Length)"

        # A child that fails before it owns the log can only report through its inherited stderr.
        Remove-Item "$stateLog.lock"
        $null = New-Item -ItemType Directory "$stateLog.lock"
        $start = Invoke-Native $termp @('start')
        $reported = Get-Content $stateLog | Where-Object { $_ -like '*open daemon log rotation lock*' }
        Check '#871 early failure: termp start fails and termp.log holds the reason' ($start.Code -ne 0 -and $reported) "$($start.Output)$reported"
    } finally {
        $null = Invoke-Native $termp @('stop')
        foreach ($name in $saved.Keys) { [Environment]::SetEnvironmentVariable($name, $saved[$name]) }
    }
}

function Test-ShippedLayout {
    $zip = Get-ShippedArchive
    $dir = Join-Path $env:LOCALAPPDATA 'Programs\termp'
    Expand-Archive $zip.FullName -DestinationPath $dir -Force
    $termp = Join-Path $dir 'termp.exe'
    $launcher = Join-Path $dir 'termpw.exe'
    Check '#545: shipped archive puts termp.exe and termpw.exe side by side' ((Test-Path $termp) -and (Test-Path $launcher)) `
        "$($zip.Name): $((Get-ChildItem $dir).Name -join ', ')"

    $install = Invoke-Native $termp @('autostart', 'install')
    Check '#545 shipped layout: autostart install exits 0 with no missing-launcher warning' `
        ($install.Code -eq 0 -and $install.Output -notmatch 'termpw\.exe was not found') $install.Output
    $action = Get-TaskAction
    Check '#545 shipped layout: task action is termpw.exe with no arguments' `
        ($action -and $action.Command -ieq $launcher -and -not $action.Arguments) (Format-Action $action)
    Test-TaskRun '#545 shipped layout' $dir $termp '--internal-daemon-log' 'termpw.exe' 'login service'

    # termpw.exe can take a moment to exit after the daemon it waits on.
    $null = Wait-Until { Remove-Item $launcher -ErrorAction SilentlyContinue; -not (Test-Path $launcher) } 15
    $install = Invoke-Native $termp @('autostart', 'install')
    $warning = "Warning: termpw.exe was not found at `"$launcher`""
    Check '#545 fallback: autostart install exits 0 and warns that termpw.exe is missing' `
        ($install.Code -eq 0 -and $install.Output.Contains($warning)) "want: $warning`n$($install.Output)"
    $action = Get-TaskAction
    Check '#545 fallback: task action is termp.exe start --foreground --internal-autostart' `
        ($action -and $action.Command -ieq $termp -and $action.Arguments -eq 'start --foreground --internal-autostart') (Format-Action $action)
    # No parent check: Task Scheduler starts termp.exe directly here.
    Test-TaskRun '#545 fallback' $dir $termp '--internal-autostart' '' 'Windows Task Scheduler fallback'
    Test-Uninstall '#545' $termp
}

# Keeps the log ASCII: a letter outside it is printed as its UTF-16 number.
function Format-CodePoints([string]$Text) {
    -join ($Text.ToCharArray() | ForEach-Object { if ([int]$_ -gt 126) { '<U+{0:X4}>' -f [int]$_ } else { $_ } })
}

# The program Task Scheduler has stored, asked without schtasks.
function Get-StoredCommand {
    $task = Get-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp' -ErrorAction SilentlyContinue
    if ($task) { "$($task.Actions[0].Execute)" }
}

# Every autostart command, none with --force, on termp's own task.
function Test-OwnTask([string]$Label, [string]$Dir, [string[]]$Commands) {
    foreach ($command in $Commands) {
        $run = Invoke-Native "$Dir\termp.exe" @('autostart', $command)
        $ok = $run.Code -eq 0 -and $run.Output -notmatch 'Warning|verified|different installation'
        if ($command -eq 'status') { $ok = $ok -and $run.Output -match '(?m)^\s*Installed\s+yes\s*$' }
        $stored = Get-StoredCommand
        $ok = $ok -and $(if ($command -eq 'uninstall') { -not $stored } else { $stored -ceq "$Dir\termpw.exe" })
        Check "${Label}: autostart $command exits 0 and termp owns the task" $ok `
            (Format-CodePoints "exit $($run.Code), stored command: $stored`n$($run.Output)")
    }
}

function Reset-Task([string]$Dir) {
    Reset-Daemon $Dir "$Dir\termp.exe"
    $null = Invoke-Native "$Dir\termp.exe" @('autostart', 'uninstall', '--force')
}

# termp below a folder with a letter outside ASCII. This job's console starts as UTF-8,
# which hid #1063; a console window a person opens has a legacy code page.
function Test-NonAsciiInstall {
    [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false) # how Invoke-Native decodes termp, whatever chcp says later
    $dirs = [ordered]@{}
    foreach ($name in 'Jose', "Jos`u{E9}", "`u{674E}`u{660E}", "a`u{1F600}b") {
        $dirs[$name] = "$env:SystemDrive\Users\$name\AppData\Local\Programs\termp"
        Expand-Archive (Get-ShippedArchive).FullName -DestinationPath $dirs[$name] -Force
    }
    $plain, $accented = $dirs['Jose'], $dirs["Jos`u{E9}"]

    # Passes everything to the real schtasks except /Run, so that an install fails and rolls back.
    $stub = (New-Item -ItemType Directory (Join-Path $env:RUNNER_TEMP 'failing-run')).FullName
    Set-Content (Join-Path $stub 'schtasks.cmd') "@echo off`r`nif /i `"%~1`"==`"/Run`" exit 1`r`n`"%SystemRoot%\System32\schtasks.exe`" %*"
    $path = $env:PATH
    try {
        foreach ($codePage in 437, 1252, 932) {
            $null = & chcp.com $codePage
            foreach ($name in $dirs.Keys) {
                Test-OwnTask "#1063 $(Format-CodePoints $name), code page $codePage" $dirs[$name] `
                    @('install', 'status', 'install', 'disable', 'status', 'enable', 'uninstall')
                Reset-Task $dirs[$name]
            }
            $now = "$(& chcp.com)"
            Check "#1063 code page ${codePage}: termp leaves the user's console on it" ($now -match "\b$codePage\b") $now
        }

        $null = & chcp.com 437
        foreach ($pair in @($accented, $plain), @($plain, $accented)) {
            $null = Invoke-Native "$($pair[0])\termp.exe" @('autostart', 'install')
            $refused = Invoke-Native "$($pair[1])\termp.exe" @('autostart', 'disable')
            Check "#1063: the task of $(Format-CodePoints $pair[0]) is foreign to $(Format-CodePoints $pair[1])" `
                ($refused.Code -eq 1 -and $refused.Output -match 'different installation' -and (Get-StoredCommand) -ceq "$($pair[0])\termpw.exe") `
                (Format-CodePoints $refused.Output)
            Reset-Task $pair[0]
        }

        foreach ($dir in $dirs.Values) {
            $null = Invoke-Native "$dir\termp.exe" @('autostart', 'install', '--force')
            Reset-Daemon $dir "$dir\termp.exe"
            $before = Export-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp'
            # Another folder's termp, so that a task that was not restored shows.
            $other = if ($dir -eq $plain) { $accented } else { $plain }
            $env:PATH = "$stub;$path"
            $install = Invoke-Native "$other\termp.exe" @('autostart', 'install', '--force')
            $env:PATH = $path
            $after = Export-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp'
            Check "#1063: a failed install over the task of $(Format-CodePoints $dir) restores it as it was" `
                ($install.Code -eq 1 -and $install.Output -match 'schtasks run failed' -and $after -ceq $before -and (Get-StoredCommand) -ceq "$dir\termpw.exe") `
                (Format-CodePoints "exit $($install.Code), stored command: $(Get-StoredCommand)`n$($install.Output)")
            Reset-Task $dir
        }

        # The account name alone, in a task termp registered from a plain folder.
        $null = New-LocalUser -Name "Ren`u{E9}e" -NoPassword
        $null = Invoke-Native "$plain\termp.exe" @('autostart', 'install')
        $xml = (Export-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp') `
            -replace '(?s)(<LogonTrigger>.*?<UserId>).*?(</UserId>)', "`${1}$env:COMPUTERNAME\Ren`u{E9}e`${2}"
        $null = Register-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp' -Xml $xml -Force
        $trigger = "$((Get-ScheduledTask -TaskPath '\Terminal Presence\' -TaskName 'termp').Triggers[0].UserId)"
        Check '#1063 account name: the task starts at the logon of an account outside ASCII' ($trigger -like "*\Ren`u{E9}e") (Format-CodePoints $trigger)
        Test-OwnTask '#1063 account name, code page 437' $plain @('status', 'disable', 'enable', 'uninstall')
    } finally {
        $env:PATH = $path
        Reset-Task $plain
        Remove-LocalUser -Name "Ren`u{E9}e" -ErrorAction SilentlyContinue
        $null = & chcp.com 65001
    }
}

function Write-ScoopManifest([pscustomobject]$Manifest, [string]$Path) {
    $Manifest | ConvertTo-Json -Depth 10 | Set-Content -Path $Path -Encoding utf8
}

function Test-Scoop {
    # Pinned installer commit; the installer itself fetches Scoop's current release.
    $installer = Join-Path $env:RUNNER_TEMP 'install-scoop.ps1'
    Invoke-WebRequest 'https://raw.githubusercontent.com/ScoopInstaller/Install/1e2f334083d609986d8c8bc9e31ae8e87c39fab4/install.ps1' -OutFile $installer
    & $installer -RunAsAdmin
    $scoop = Join-Path $env:USERPROFILE 'scoop'
    $env:PATH = "$(Join-Path $scoop 'shims');$env:PATH"

    # The generated manifest points at a release that is not published, so
    # serve the snapshot archive locally. Its hash is GoReleaser's, unchanged.
    $port = 8731
    $server = Start-Process python -ArgumentList '-m', 'http.server', $port, '--bind', '127.0.0.1', '--directory', (Resolve-Path $Dist) -PassThru -WindowStyle Hidden
    try {
        $null = Wait-Until { try { (Invoke-WebRequest "http://127.0.0.1:$port/" -UseBasicParsing).StatusCode -eq 200 } catch { $false } } 20
        $manifestPath = Join-Path (New-Item -ItemType Directory -Force (Join-Path $env:RUNNER_TEMP 'scoop-manifest')) 'termp.json'
        $manifest = Get-Content (Join-Path $Dist 'scoop\termp.json') -Raw | ConvertFrom-Json
        $zip = Split-Path $manifest.architecture.'64bit'.url -Leaf
        $manifest.architecture.'64bit'.url = "http://127.0.0.1:$port/$zip"
        Write-ScoopManifest $manifest $manifestPath

        $null = Invoke-Native scoop @('install', $manifestPath)
        $appRoot = Join-Path $scoop 'apps\termp'
        $current = Join-Path $appRoot 'current'
        $launcher = Join-Path $current 'termpw.exe'
        Check '#472: scoop install from the generated manifest puts termp.exe and termpw.exe in apps\termp\current' `
            ((Test-Path (Join-Path $current 'termp.exe')) -and (Test-Path $launcher)) "manifest version $($manifest.version)"

        $termp = (Get-Command termp).Source
        Check '#472: termp on PATH is the Scoop shim' ($termp -ieq (Join-Path $scoop 'shims\termp.exe')) $termp

        $setup = Invoke-Native python @((Join-Path $PSScriptRoot 'drive-setup-tui.py'), $termp)
        Check '#472 Scoop: interactive termp setup (real ConPTY) applies with autostart on' ($setup.Code -eq 0) $setup.Output
        $action = Get-TaskAction
        Check '#472 Scoop: setup registered the task on apps\termp\current\termpw.exe' `
            ($action -and $action.Command -ieq $launcher -and -not $action.Arguments) (Format-Action $action)

        $install = Invoke-Native $termp @('autostart', 'install')
        $diagnostic = if ($install.Code -ne 0) { "`n" + (Invoke-Native fsutil @('reparsepoint', 'query', $current)).Output }
        Check '#472 Scoop: termp autostart install exits 0 with no missing-launcher warning' `
            ($install.Code -eq 0 -and $install.Output -notmatch 'termpw\.exe was not found') ($install.Output + $diagnostic)
        $action = Get-TaskAction
        Check '#472 Scoop: autostart install registered the task on apps\termp\current\termpw.exe' `
            ($action -and $action.Command -ieq $launcher -and -not $action.Arguments) (Format-Action $action)
        Test-TaskRun '#472 Scoop' $appRoot $termp '--internal-daemon-log' 'termpw.exe' 'login service'

        # A Scoop update installs a new version directory and cleanup deletes the
        # old one; the task must survive that and still be recognized as ours.
        $oldVersionDir = Join-Path $appRoot $manifest.version
        $manifest.version = "$($manifest.version)-update"
        Write-ScoopManifest $manifest $manifestPath
        $null = Invoke-Native scoop @('update', 'termp')
        $null = Invoke-Native scoop @('cleanup', 'termp')
        $newTarget = (Get-Item $current).Target
        Check '#472 Scoop: scoop update + cleanup replaced the old version directory' `
            (-not (Test-Path $oldVersionDir) -and "$newTarget" -like "*$($manifest.version)*") "current -> $newTarget"
        Test-TaskRun '#472 Scoop after update' $appRoot $termp '--internal-daemon-log' 'termpw.exe' 'login service'
        $install = Invoke-Native $termp @('autostart', 'install')
        Check '#472 Scoop after update: autostart install (no --force) still owns the task' ($install.Code -eq 0) $install.Output
        Reset-Daemon $appRoot $termp
        Test-Uninstall '#472 Scoop' $termp
    } finally {
        Stop-Process -Id $server.Id -ErrorAction SilentlyContinue
    }
}

foreach ($part in 'Test-DetachedStart', 'Test-ShippedLayout', 'Test-NonAsciiInstall', 'Test-Scoop') {
    Write-Host "`n== $part"
    try { & $part } catch { Check "$part completed without an unexpected error" $false ($_ | Out-String) }
}
$null = Invoke-Native schtasks @('/End', '/TN', $TaskName)

if ($script:Failures.Count) {
    Write-Host "`n$($script:Failures.Count) check(s) failed:"
    $script:Failures | ForEach-Object { Write-Host "  $_" }
    exit 1
}
Write-Host "`nAll checks passed."
exit 0
