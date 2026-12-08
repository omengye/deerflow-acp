# Run the packaged copy next to CuaDriverTray.exe in an administrator PowerShell.
# -Restart switches this session, otherwise the change applies on the next task start.
# -Restore reinstates the original direct "cua-driver.exe serve" action.
#Requires -RunAsAdministrator
[CmdletBinding()]
param([switch]$Restart, [switch]$Restore)
$ErrorActionPreference = 'Stop'
$taskId = @{ TaskName = 'cua-driver-serve'; TaskPath = '\' }
$task = Get-ScheduledTask @taskId
$actions = @($task.Actions)
if ($actions.Count -ne 1 -or $actions[0].CimClass.CimClassName -ne 'MSFT_TaskExecAction') {
    throw 'Expected one executable action in cua-driver-serve.'
}
$original = $actions[0]
$installRoot = Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'DeerFlow\CuaDriverTray'
$isTray = $original.Execute -like "$installRoot\*\CuaDriverTray.exe"
if ($isTray -and $original.Arguments -match '^"([^"]+\\cua-driver\.exe)"$') {
    $driver = $Matches[1]
} elseif ([IO.Path]::GetFileName($original.Execute) -ieq 'cua-driver.exe' -and $original.Arguments.Trim() -eq 'serve') {
    $driver = $original.Execute
} else {
    throw 'The task has a custom action. Its executable and arguments were left intact.'
}
if (-not [IO.Path]::IsPathRooted($driver) -or -not (Test-Path -LiteralPath $driver -PathType Leaf)) {
    throw "CUA executable missing: $driver"
}

if ($Restore) {
    $target = $driver
    $arguments = 'serve'
} else {
    $source = Join-Path $PSScriptRoot 'CuaDriverTray.exe'
    $hash = (Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash
    # An old tray may still be running when configuring the next logon.
    $directory = [IO.Directory]::CreateDirectory((Join-Path $installRoot $hash)).FullName
    $target = Join-Path $directory 'CuaDriverTray.exe'
    if (-not (Test-Path -LiteralPath $target)) {
        [IO.File]::Copy($source, $target)
    }
    if ((Get-FileHash -LiteralPath $target -Algorithm SHA256).Hash -ne $hash) {
        throw 'Installed tray executable failed verification.'
    }
    $arguments = '"' + $driver + '"'
}
$settings = @{ Execute = $target; Argument = $arguments }
if ($original.WorkingDirectory) { $settings.WorkingDirectory = $original.WorkingDirectory }
if ($original.Id) { $settings.Id = $original.Id }
$replacement = New-ScheduledTaskAction @settings
$changed = $target -ine $original.Execute -or $arguments -cne $original.Arguments
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$registration = $scheduler.GetFolder('\').GetTask($taskId.TaskName)

function Get-ServerPid {
    $lines = & $driver status
    if ($LASTEXITCODE -eq 0 -and ($lines -join "`n") -match '(?m)^\s*pid:\s*(\d+)\s*$') {
        return [int]$Matches[1]
    }
    return 0
}

function Test-TaskOwnsServer([int]$serverPid, [bool]$trayAction) {
    $ownerPid = $serverPid
    if ($trayAction) {
        $server = Get-CimInstance -ClassName Win32_Process -Filter "ProcessId=$serverPid"
        if (-not $server) { return $false }
        $ownerPid = $server.ParentProcessId
    }
    $engines = @($registration.GetInstances(0) | ForEach-Object { [int]$_.EnginePID })
    return $engines -contains $ownerPid
}

function Wait-TaskStopped {
    $deadline = [DateTime]::UtcNow.AddSeconds(15)
    while ((Get-ScheduledTask @taskId).State -in 'Running','Queued') {
        if ([DateTime]::UtcNow -ge $deadline) { throw 'The previous task is still running.' }
        Start-Sleep -Milliseconds 250
    }
}

function Stop-DriverTask([bool]$trayAction) {
    $serverPid = Get-ServerPid
    if ($serverPid) {
        if (-not (Test-TaskOwnsServer $serverPid $trayAction)) {
            throw 'A CUA server is already running outside this task.'
        }
        & $driver stop | Out-Host
        if ($LASTEXITCODE -ne 0) { throw 'The CUA server declined shutdown.' }
    }
    Wait-TaskStopped
}

function Start-DriverTask([bool]$trayAction) {
    & $driver autostart kick | Out-Host
    if ($LASTEXITCODE -ne 0) { throw 'CUA could not start its logon task.' }
    $deadline = [DateTime]::UtcNow.AddSeconds(20)
    do {
        $serverPid = Get-ServerPid
        if ($serverPid -and (Get-ScheduledTask @taskId).State -eq 'Running') {
            if (Test-TaskOwnsServer $serverPid $trayAction) {
                Write-Output "CUA is ready (PID $serverPid)."
                return
            }
        }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $deadline)
    throw 'CUA did not become ready after starting the task.'
}

$wasRunning = $task.State -eq 'Running'
$applied = $false
try {
    if ($Restart) { Stop-DriverTask $isTray }
    if ($changed) {
        Set-ScheduledTask @taskId -Action $replacement | Out-Null
        $applied = $true
    }
    if ($Restart) {
        Start-DriverTask (-not $Restore)
    }
} catch {
    $failure = $_
    if ($applied) {
        if ($Restart) {
            try { Stop-DriverTask (-not $Restore) }
            catch {
                Stop-ScheduledTask @taskId
                Wait-TaskStopped
            }
        }
        Set-ScheduledTask @taskId -Action $original | Out-Null
    }
    if ($Restart -and $wasRunning -and (Get-ScheduledTask @taskId).State -ne 'Running') {
        Start-ScheduledTask @taskId
    }
    throw $failure
}
Write-Output "cua-driver-serve action: $target $arguments"
