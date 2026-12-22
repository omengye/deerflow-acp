#requires -Version 7.0
[CmdletBinding()]
param(
    [string[]]$Packages = @('./...'),
    [ValidateRange(1, 256)][int]$BatchSize = 32,
    [ValidateRange(1, 60)][int]$TestTimeoutMinutes = 30,
    [switch]$Race,
    [switch]$Daily,
    [ValidateSet('all', 'sdk', 'runtime', 'packages')][string]$Shard = 'all',
    [string]$TestNamePattern = ''
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
# Handle native exit codes explicitly so failed tests retain JSON diagnostics.
$PSNativeCommandUseErrorActionPreference = $false
$repoRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
. (Join-Path $PSScriptRoot 'go-test-batches.ps1')
$mode = if ($Race) { 'race' } else { 'normal' }
# Packaging, releases and local invocations always use the full inventory
# unless the daily CI entry point opts in explicitly.
if ($Daily) {
    $policy = Get-Content -LiteralPath "$PSScriptRoot/ci/go-tiers.json" -Raw | ConvertFrom-Json -AsHashtable
}
$logRoot = Join-Path $repoRoot ('.build-cache/go-tests/' + (Get-Date -Format 'yyyyMMdd-HHmmss-fff') + "-$mode-" + [Guid]::NewGuid().ToString('N').Substring(0, 8))
$null = New-Item -ItemType Directory -Path $logRoot -Force
$manifest = [ordered]@{
    schema_version = 1; mode = $mode; status = 'running'
    daily = [bool]$Daily; shard = $Shard
    started_at = [DateTimeOffset]::UtcNow.ToString('o')
    batch_size = $BatchSize; timeout_minutes = $TestTimeoutMinutes; test_name_pattern = $TestNamePattern
    packages = [Collections.Generic.List[object]]::new()
}
function Save-TestManifest {
    $manifest | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath (Join-Path $logRoot 'manifest.json') -Encoding utf8
}
$previousProcs = $env:GOMAXPROCS
Push-Location (Join-Path $repoRoot 'go-harness')
try {
    if (-not $env:GOMAXPROCS) { $env:GOMAXPROCS = '2' }
    $manifest['go_version'] = (& go version) -join ' '
    if ($LASTEXITCODE -ne 0) { throw 'Cannot read Go version' }
    $packageNames = @(& go list -mod=readonly @Packages)
    if ($LASTEXITCODE -ne 0 -or $packageNames.Count -eq 0) { throw 'Go package discovery failed or returned no packages' }
    if ($Shard -ne 'all') {
        if (-not $Daily) { throw 'Package partitioning is limited to daily checks' }
        $packageNames = @(Select-GoPackageShard -Packages $packageNames -Shard $Shard)
        if (-not $packageNames.Count) { throw "Empty Go shard: $Shard" }
    }
    $flags = @('-mod=readonly', '-count=1', '-p=1')
    if ($Race) { $flags += '-race' }
    $selectedCount = 0
    foreach ($packageName in $packageNames) {
        $index = $manifest.packages.Count
        $inventory = @(& go test @flags '-list=^(Test|Example|Fuzz)' $packageName)
        $inventory | Set-Content -LiteralPath (Join-Path $logRoot "$index-inventory.txt") -Encoding utf8
        if ($LASTEXITCODE -ne 0) { throw "Go test inventory failed: $packageName" }
        $names = @(Get-GoTestInventory -Lines $inventory)
        if ($TestNamePattern) {
            $names = @($names -match $TestNamePattern)
            if (-not $names.Count) { throw "No tests matched '$TestNamePattern' in $packageName" }
        }
        $samples = @{}
        $deferred = @()
        if ($Daily) {
            $selection = Get-DailyGoSelection -Package $packageName -Names $names -Policy $policy -Race:$Race
            $names = $selection.Names
            $samples = $selection.Samples
            $deferred = $selection.Deferred
        }
        $selectedCount += $names.Count
        $packageRecord = [ordered]@{
            package = $packageName; tests = $names; deferred = $deferred; samples = $samples
            batches = [Collections.Generic.List[object]]::new()
        }
        $manifest.packages.Add($packageRecord)
        if ($Daily -and ($deferred.Count -or $samples.Count)) {
            Write-Host "$packageName selected=$($names.Count) deferred=$($deferred.Count) sampled=$($samples.Count)"
        }
        # The inventory command has already built and vetted the package.
        # Keep its manifest entry, but do not launch a second empty test run.
        foreach ($batch in @(Get-GoTestBatches -Names $names -BatchSize $BatchSize)) {
            $batchIndex = $packageRecord.batches.Count
            $pattern = Get-GoTestPattern -Names $batch.Names -Samples $samples
            $required = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
            foreach ($name in $batch.Names) {
                if ($samples.Contains($name)) {
                    foreach ($case in $samples[$name]) { [void]$required.Add("$name/$case") }
                }
            }
            $logName = "$index-$batchIndex.jsonl"
            $record = [ordered]@{
                tests = $batch.Names; pattern = $pattern; log = $logName; status = 'running'
                results = [Collections.Specialized.OrderedDictionary]::new([StringComparer]::Ordinal)
            }
            $packageRecord.batches.Add($record)
            Save-TestManifest
            Write-Host "Go $mode $packageName batch $($batchIndex + 1) ($($batch.Names.Count) top-level tests)"
            $watch = [Diagnostics.Stopwatch]::StartNew()
            $writer = [IO.StreamWriter]::new((Join-Path $logRoot $logName), $false, [Text.UTF8Encoding]::new($false))
            $writer.AutoFlush = $true
            try {
                # Use go test itself (not a test binary) to preserve package cwd,
                # vet, helper subprocesses and normal fuzz seed/example semantics.
                & go test @flags -json '-parallel=2' "-timeout=$($TestTimeoutMinutes)m" "-run=$pattern" $packageName | ForEach-Object {
                    $writer.WriteLine($_)
                    $event = $_ | ConvertFrom-Json
                    if ($event.PSObject.Properties.Name -contains 'Output') { Write-Host -NoNewline $event.Output }
                    if ($event.PSObject.Properties.Name -contains 'Test' -and $event.Action -in @('pass', 'skip', 'fail')) {
                        if ($event.Test -like '*/*') {
                            if ($event.Action -eq 'pass') { [void]$required.Remove($event.Test) }
                            return
                        }
                        if ($record.results.Contains($event.Test)) { throw "Duplicate Go test result: $($event.Test)" }
                        $record.results[$event.Test] = $event.Action
                    }
                }
                $exitCode = $LASTEXITCODE
            } finally {
                $writer.Dispose()
                $record['elapsed_seconds'] = $watch.Elapsed.TotalSeconds
                Save-TestManifest
            }
            $record['exit_code'] = $exitCode
            if ($exitCode -ne 0) { $record.status = 'failed'; throw "Go regression failed (exit $exitCode): $packageName; log: $logName" }
            Assert-GoTestCoverage -Names $batch.Names -Results $record.results
            if ($required.Count) { throw "Missing or skipped daily subtests: $($required -join ', ')" }
            $record.status = 'passed'
            Write-Host "Passed $packageName batch $($batchIndex + 1) in $([Math]::Round($record.elapsed_seconds, 1))s"
            Save-TestManifest
        }
    }
    if ($Daily -and -not $selectedCount) { throw 'Daily selection matched no tests' }
    $manifest.status = 'passed'
} catch {
    $manifest.status = 'failed'
    $manifest['error'] = $_.Exception.Message
    foreach ($packageRecord in $manifest.packages) {
        foreach ($batchRecord in $packageRecord.batches) {
            if ($batchRecord.status -eq 'running') { $batchRecord.status = 'failed' }
        }
    }
    throw
} finally {
    $manifest['finished_at'] = [DateTimeOffset]::UtcNow.ToString('o')
    Save-TestManifest
    $env:GOMAXPROCS = $previousProcs
    Pop-Location
    Write-Host "Go test manifest: $logRoot/manifest.json"
}
