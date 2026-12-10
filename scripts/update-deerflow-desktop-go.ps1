#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$PackageDirectory,
    [Parameter(Mandatory)][string]$TargetDirectory,
    [Parameter(Mandatory)][string]$BackupDirectory,
    [string]$SkillCreatorExpectedHash = '',
    [string]$SkillCreatorExpectedManifest = '',
    [switch]$Restart,
    [switch]$RefreshBundledWeChat,
    [switch]$RefreshBundledFeishu
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
. (Join-Path $PSScriptRoot 'deerflow-data-directory.ps1')
$refreshChannels = @(
    if ($RefreshBundledWeChat) { 'wechat' }
    if ($RefreshBundledFeishu) { 'feishu' }
)
if ($refreshChannels.Count -and -not $Restart) { throw 'Refreshing a bundled channel requires -Restart' }
$channelUpdater = Join-Path $PSScriptRoot 'update-deerflow-bundled-channel.ps1'
if ($refreshChannels.Count -and -not (Test-Path -LiteralPath $channelUpdater -PathType Leaf)) { throw 'Bundled channel updater is missing' }
$source = (Resolve-Path -LiteralPath $PackageDirectory).Path.TrimEnd('\')
$target = (Resolve-Path -LiteralPath $TargetDirectory).Path.TrimEnd('\')
$backup = [IO.Path]::GetFullPath($BackupDirectory).TrimEnd('\')
if ($source -eq $target -or $source.StartsWith($target + '\', [StringComparison]::OrdinalIgnoreCase) -or $target.StartsWith($source + '\', [StringComparison]::OrdinalIgnoreCase)) { throw 'Build and installed package must be separate directories' }
if (Test-Path -LiteralPath $backup) { throw 'Backup directory must not exist' }
foreach ($root in @($source, $target)) {
    if ($backup -eq $root -or $backup.StartsWith($root + '\', [StringComparison]::OrdinalIgnoreCase)) { throw 'Backup must be outside both packages' }
    $entries = @(Get-Item -LiteralPath $root) + @(Get-ChildItem -LiteralPath $root -Force -Recurse)
    if ($entries | Where-Object {($_.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0}) { throw "Refusing a package containing reparse points: $root" }
}
if (Test-Path -LiteralPath (Join-Path $source 'user-data')) { throw 'New build must not contain user-data' }
$names = @('deerflow-desktop.exe', 'waku-daemon.exe', 'deerflow-acp.exe', 'deerflow-acpd.exe', 'deerflow-config-go.exe', 'deerflow-acp-go.exe', 'deerflow-skill-go.exe', 'deerflow-control-go.exe', 'deerflow-channel-wechat.exe', 'deerflow-channel-feishu.exe')
foreach ($name in $names) {
    $file = Get-Item -LiteralPath (Join-Path $source $name)
    if ($file.Length -eq 0) { throw "Empty executable: $name" }
}
$userData = Join-Path $target 'user-data'
if (-not (Test-Path -LiteralPath $userData -PathType Container)) { throw 'Existing user-data is required' }
$expectedDataDirectory = Get-DeerFlowDataDirectory $userData
# A downgrade or stale package must fail before stopping the working service.
# This probe reads only the binding; it does not initialize SQLite or run tools.
if (Test-Path -LiteralPath (Join-Path $userData 'config\runtime-data.json') -PathType Leaf) {
    $probe = [Diagnostics.ProcessStartInfo]::new((Join-Path $source 'deerflow-acpd.exe'))
    $probe.UseShellExecute = $false
    $probe.CreateNoWindow = $true
    $probe.RedirectStandardOutput = $true
    $probe.RedirectStandardError = $true
    $probe.Environment['DEER_FLOW_PORTABLE_ROOT'] = $target
    foreach ($argument in @('--check-paths', '--config', (Join-Path $userData 'config\config.yaml'), '--data-dir', $expectedDataDirectory, '--runtime-dir', (Join-Path $userData 'runtime\acp-go'))) { $probe.ArgumentList.Add($argument) }
    $child = [Diagnostics.Process]::Start($probe)
    $stdout = $child.StandardOutput.ReadToEndAsync()
    $stderr = $child.StandardError.ReadToEndAsync()
    if (-not $child.WaitForExit(15000)) { $child.Kill(); throw 'Package storage preflight timed out; installed programs were not changed' }
    if ($child.ExitCode -ne 0) { throw 'Package does not support the selected database binding; installed programs were not changed' }
    $paths = $stdout.GetAwaiter().GetResult() | ConvertFrom-Json
    if ($paths.data_dir -ine $expectedDataDirectory) { throw 'Package selected another database; installed programs were not changed' }
}
$creatorRelative = 'skills\public\skill-creator\SKILL.md'
$creator = Join-Path $userData $creatorRelative
if ($SkillCreatorExpectedHash -and $SkillCreatorExpectedManifest) { throw 'Choose a file hash or a complete skill manifest, not both' }
if ($SkillCreatorExpectedHash) {
    if ((Get-FileHash -LiteralPath $creator).Hash -ine $SkillCreatorExpectedHash) { throw 'Skill creator changed since review; refusing to overwrite it' }
    if (-not (Test-Path -LiteralPath (Join-Path $source 'resources\skills\public\skill-creator\SKILL.md'))) { throw 'Build lacks skill creator' }
}

function Get-InstalledProcesses {
    @(Get-CimInstance Win32_Process | Where-Object {
        $_.ExecutablePath -and [IO.Path]::GetDirectoryName($_.ExecutablePath).TrimEnd('\') -ieq $target
    })
}
function Get-FileManifest([string]$Root) {
    $manifest = @{}
    foreach ($file in Get-ChildItem -LiteralPath $Root -File -Force -Recurse) {
        $relative = [IO.Path]::GetRelativePath($Root, $file.FullName)
        $manifest[$relative] = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash
    }
    return $manifest
}
function Assert-Manifest([string]$Root, [hashtable]$Expected) {
    $actual = Get-FileManifest $Root
    if ($actual.Count -ne $Expected.Count) { throw "File count changed: $Root" }
    foreach ($relative in $Expected.Keys) {
        if ($actual[$relative] -cne $Expected[$relative]) { throw "File verification failed: $relative" }
    }
}

$creatorRoot = Join-Path $userData 'skills\public\skill-creator'
$newCreatorRoot = Join-Path $source 'resources\skills\public\skill-creator'
$creatorExpected = $null
if ($SkillCreatorExpectedManifest) {
    $creatorExpected = Get-Content -LiteralPath $SkillCreatorExpectedManifest -Raw | ConvertFrom-Json -AsHashtable
    if ($creatorExpected.Count -lt 1 -or -not $creatorExpected.ContainsKey('SKILL.md')) { throw 'Invalid reviewed skill creator manifest' }
    Assert-Manifest $creatorRoot $creatorExpected
    if (-not (Test-Path -LiteralPath (Join-Path $newCreatorRoot 'SKILL.md'))) { throw 'Build lacks skill creator' }
}
function Replace-CreatorTree([string]$From) {
    $checked = [IO.Path]::GetFullPath($creatorRoot)
    $intended = [IO.Path]::GetFullPath((Join-Path $userData 'skills\public\skill-creator'))
    if ($checked -ine $intended -or -not $checked.StartsWith([IO.Path]::GetFullPath($userData) + '\', [StringComparison]::OrdinalIgnoreCase)) { throw 'Skill creator target escaped user data' }
    if (Test-Path -LiteralPath $checked) { Remove-Item -LiteralPath $checked -Recurse -Force }
    Copy-Item -LiteralPath $From -Destination $checked -Recurse
    Assert-Manifest $checked (Get-FileManifest $From)
}

$processes = Get-InstalledProcesses
$preservedChannels = @{}
foreach ($channel in @('WeChat', 'Feishu')) {
    if (($processes | Where-Object {$_.Name -eq "deerflow-channel-$channel.exe"}) -and $refreshChannels -notcontains $channel) {
        $name = "deerflow-channel-$channel.exe"
        $installedHash = (Get-FileHash -LiteralPath (Join-Path $target $name) -Algorithm SHA256).Hash
        if ($installedHash -ceq (Get-FileHash -LiteralPath (Join-Path $source $name) -Algorithm SHA256).Hash) {
            # A component-only update can keep the installed executable and its registration.
            $preservedChannels[$name] = $installedHash
            continue
        }
        throw "The bundled $channel plugin is running and pins its executable hash. Review its registration, then use -Restart -RefreshBundled$channel to update the pin through the host."
    }
}
$runtime = Join-Path $userData 'runtime\acp-go'
$control = Join-Path $target 'deerflow-control-go.exe'
$drained = $false
try {
    if ($processes | Where-Object {$_.Name -eq 'deerflow-acpd.exe'}) {
        $status = '{"operation":"daemon.status"}' | & $control --runtime-dir $runtime | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0 -or -not $status.ok) { throw 'Cannot confirm daemon activity' }
        Assert-DeerFlowDataDirectory $status $expectedDataDirectory
        if ($status.data.active_operations -ne 0 -or $status.data.active_runs -ne 0 -or $status.data.queued_runs -ne 0) { throw 'Active or queued work exists; wait for it to finish before updating' }
        $status = '{"operation":"daemon.drain"}' | & $control --runtime-dir $runtime | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0 -or -not $status.ok) { throw 'Cannot drain daemon' }
        $drained = $true
        if ($status.data.active_operations -ne 0 -or $status.data.active_runs -ne 0 -or $status.data.queued_runs -ne 0) { throw 'Work started before drain; update cancelled' }
    }
    foreach ($process in $processes | Where-Object {$_.Name -eq 'deerflow-desktop.exe'}) {
        $ui = Get-Process -Id $process.ProcessId -ErrorAction SilentlyContinue
        if ($ui) { [void]$ui.CloseMainWindow() }
    }
    Start-Sleep -Seconds 3
    foreach ($process in Get-InstalledProcesses | Where-Object {$_.Name -eq 'deerflow-desktop.exe'}) { Stop-Process -Id $process.ProcessId -ErrorAction Stop }
    if (Get-InstalledProcesses | Where-Object {$_.Name -eq 'deerflow-acpd.exe'}) {
        & (Join-Path $target 'deerflow-acp.exe') --stop-daemon --runtime-dir $runtime --config (Join-Path $userData 'config\config.yaml')
        if ($LASTEXITCODE -ne 0) { throw 'Daemon did not stop cleanly' }
    }
    Start-Sleep -Seconds 2
    foreach ($process in Get-InstalledProcesses) { Stop-Process -Id $process.ProcessId -ErrorAction Stop }
    Start-Sleep -Seconds 1
    if (@(Get-InstalledProcesses).Count -ne 0) { throw 'An installed process restarted; no files replaced' }
} catch {
    if ($drained -and (Get-InstalledProcesses | Where-Object {$_.Name -eq 'deerflow-acpd.exe'})) { '{"operation":"daemon.resume"}' | & $control --runtime-dir $runtime | Out-Null }
    throw
}

New-Item -ItemType Directory -Path $backup | Out-Null
$acl = [Security.AccessControl.DirectorySecurity]::new()
$acl.SetAccessRuleProtection($true, $false)
foreach ($sid in @([Security.Principal.WindowsIdentity]::GetCurrent().User, [Security.Principal.SecurityIdentifier]::new('S-1-5-18'), [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544'))) {
    $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($sid, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
}
Set-Acl -LiteralPath $backup -AclObject $acl
$before = Get-FileManifest $userData
if ($creatorExpected) { Assert-Manifest $creatorRoot $creatorExpected }
Copy-Item -LiteralPath $userData -Destination (Join-Path $backup 'user-data') -Recurse
Assert-Manifest (Join-Path $backup 'user-data') $before
$before | ConvertTo-Json -Depth 3 | Set-Content -LiteralPath (Join-Path $backup 'user-data-sha256.json') -Encoding utf8NoBOM
$programBackup = Join-Path $backup 'program'
New-Item -ItemType Directory -Path $programBackup | Out-Null
foreach ($entry in Get-ChildItem -LiteralPath $target -Force | Where-Object {$_.Name -ne 'user-data'}) {
    Copy-Item -LiteralPath $entry.FullName -Destination (Join-Path $programBackup $entry.Name) -Recurse
}
$oldPrograms = Get-FileManifest $programBackup
if (@(Get-InstalledProcesses).Count -ne 0) { throw 'An installed process restarted during backup; no files replaced' }
try {
foreach ($entry in Get-ChildItem -LiteralPath $source -Force) {
    if ($preservedChannels.ContainsKey($entry.Name)) {
        if ((Get-FileHash -LiteralPath (Join-Path $target $entry.Name)).Hash -cne $preservedChannels[$entry.Name]) { throw "Installed channel changed during update: $($entry.Name)" }
        continue
    }
    if ($entry.PSIsContainer) {
        $destination = Join-Path $target $entry.Name
        New-Item -ItemType Directory -Path $destination -Force | Out-Null
        foreach ($child in Get-ChildItem -LiteralPath $entry.FullName -Force) { Copy-Item -LiteralPath $child.FullName -Destination $destination -Recurse -Force }
    } else { Copy-Item -LiteralPath $entry.FullName -Destination (Join-Path $target $entry.Name) -Force }
}
foreach ($relative in (Get-FileManifest $source).Keys) {
    if ((Get-FileHash -LiteralPath (Join-Path $source $relative)).Hash -cne (Get-FileHash -LiteralPath (Join-Path $target $relative)).Hash) { throw "Program hash mismatch: $relative" }
}
Assert-Manifest $userData $before
if ($SkillCreatorExpectedHash) {
    Copy-Item -LiteralPath (Join-Path $source 'resources\skills\public\skill-creator\SKILL.md') -Destination $creator -Force
    $before[$creatorRelative] = (Get-FileHash -LiteralPath $creator).Hash
}
if ($creatorExpected) {
    Replace-CreatorTree $newCreatorRoot
    foreach ($relative in @($before.Keys)) {
        if ($relative.StartsWith('skills\public\skill-creator\', [StringComparison]::OrdinalIgnoreCase)) { $before.Remove($relative) }
    }
    foreach ($relative in (Get-FileManifest $creatorRoot).Keys) {
        $before['skills\public\skill-creator\' + $relative] = (Get-FileHash -LiteralPath (Join-Path $creatorRoot $relative)).Hash
    }
}
Assert-Manifest $userData $before
} catch {
    $failure = $_
    foreach ($entry in Get-ChildItem -LiteralPath $programBackup -Force) {
        if ($entry.PSIsContainer) {
            $destination = Join-Path $target $entry.Name
            New-Item -ItemType Directory -Path $destination -Force | Out-Null
            foreach ($child in Get-ChildItem -LiteralPath $entry.FullName -Force) { Copy-Item -LiteralPath $child.FullName -Destination $destination -Recurse -Force }
        } else { Copy-Item -LiteralPath $entry.FullName -Destination (Join-Path $target $entry.Name) -Force }
    }
    if ($SkillCreatorExpectedHash) { Copy-Item -LiteralPath (Join-Path $backup "user-data\$creatorRelative") -Destination $creator -Force }
    if ($creatorExpected) { Replace-CreatorTree (Join-Path $backup 'user-data\skills\public\skill-creator') }
    throw "Replacement failed; original programs and skill creator restored. User data was not rolled back. Backup: $backup. Cause: $failure"
}
$result = [ordered]@{source=$source; target=$target; backup=$backup; data_directory=$expectedDataDirectory; exe_count=$names.Count; user_data_files=$before.Count; user_data_verified=$true; skill_creator_updated=[bool]($SkillCreatorExpectedHash -or $creatorExpected); programs_before=$oldPrograms}
$result | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath (Join-Path $backup 'deployment.json') -Encoding utf8NoBOM
if ($Restart) {
    # -Restart reopens the interactive desktop. A hidden startup suppresses
    # its main window even though the backend starts successfully.
    # Start-Process detaches the GUI from maintenance stdio. A raw Process.Start
    # leaves redirected updater callers waiting on handles inherited by the GUI.
    $launchEnvironment = @{
        DEER_FLOW_PORTABLE_ROOT = $target
        DEER_FLOW_CONFIG_PATH = Join-Path $userData 'config\config.yaml'
        DEER_FLOW_ACP_RUNTIME_DIR = $runtime
        DEERFLOW_GO_DATA_DIR = $expectedDataDirectory
    }
    $previousEnvironment = @{}
    foreach ($key in $launchEnvironment.Keys) { $previousEnvironment[$key] = [Environment]::GetEnvironmentVariable($key, 'Process') }
    try {
        foreach ($key in $launchEnvironment.Keys) { [Environment]::SetEnvironmentVariable($key, $launchEnvironment[$key], 'Process') }
        $desktop = Start-Process -FilePath (Join-Path $target 'deerflow-desktop.exe') -WorkingDirectory $target -WindowStyle Normal -PassThru
    } finally {
        foreach ($key in $launchEnvironment.Keys) { [Environment]::SetEnvironmentVariable($key, $previousEnvironment[$key], 'Process') }
    }
    Write-Output "Desktop started: PID $($desktop.Id)"
    $restartedStatus = $null
    for ($attempt = 0; $attempt -lt 60; $attempt++) {
        try {
            $restartedStatus = '{"operation":"daemon.status"}' | & $control --runtime-dir $runtime 2>$null | ConvertFrom-Json
            if ($LASTEXITCODE -eq 0 -and $restartedStatus.ok) { break }
        } catch { $restartedStatus = $null }
        Start-Sleep -Seconds 1
    }
    if (-not $restartedStatus -or -not $restartedStatus.ok) { throw "Updated desktop did not start its backend. Backup: $backup" }
    Assert-DeerFlowDataDirectory $restartedStatus $expectedDataDirectory
    foreach ($channel in $refreshChannels) {
        $pluginHash = (Get-FileHash -LiteralPath (Join-Path $source "deerflow-channel-$channel.exe") -Algorithm SHA256).Hash
        $channelUpdate = & $channelUpdater -Channel $channel -TargetDirectory $target -ExpectedSha256 $pluginHash | ConvertFrom-Json
        $recordName = if ($channel -eq 'wechat') { 'channel-update.json' } else { "channel-update-$channel.json" }
        $channelUpdate | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath (Join-Path $backup $recordName) -Encoding utf8NoBOM
    }
}
Write-Output "Replaced and verified $($names.Count) EXEs. User data preserved. Backup: $backup"
