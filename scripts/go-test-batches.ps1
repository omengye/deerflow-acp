Set-StrictMode -Version Latest

function Get-GoTestInventory {
    param([string[]]$Lines)
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    foreach ($line in $Lines) {
        if ($line -cmatch '^(Test|Example|Fuzz)\S*$') {
            if (-not $seen.Add($line)) { throw "Duplicate Go test in inventory: $line" }
            $line
        } elseif ($line -and $line -notmatch '^(ok\s|\?\s)') {
            throw "Unexpected Go test inventory output: $line"
        }
    }
}

function Get-SdkRacePattern {
    param([Parameter(Mandatory)][ValidateSet('sdk-a-m', 'sdk-rest')][string]$Suite)
    # Filter the inventory in PowerShell, before generating Go's -run pattern.
    # The complement also includes examples, fuzz seeds and new naming schemes.
    $prefix = 'Test[A-M]'
    if ($Suite -eq 'sdk-a-m') { return "^$prefix" }
    return "^(?!$prefix)"
}

function Get-GoTestBatches {
    param([string[]]$Names, [ValidateRange(1, 256)][int]$BatchSize = 32)
    for ($start = 0; $start -lt $Names.Count; $start += $BatchSize) {
        $end = [Math]::Min($start + $BatchSize, $Names.Count) - 1
        [pscustomobject]@{ Names = @($Names[$start..$end]) }
    }
}

function Get-GoTestPattern {
    param([string[]]$Names, [Collections.IDictionary]$Samples = @{})
    if ($Names.Count -eq 0) { return '^$' }
    # Go treats top-level | as alternatives of slash-separated matchers.
    # Group ordinary tests separately so no subtest filter leaks to a sibling.
    $whole = @($Names | Where-Object { -not $Samples.Contains($_) })
    $patterns = @(
        if ($whole.Count) { '^(' + (($whole | ForEach-Object { [regex]::Escape($_) }) -join '|') + ')$' }
        foreach ($name in $Names) {
            if (-not $Samples.Contains($name)) { continue }
            $cases = $Samples[$name]
            if (-not $cases.Count -or ($cases -cmatch '[^A-Za-z0-9_=-]|^$')) { throw "Invalid subtest selection: $name" }
            '^' + [regex]::Escape($name) + '$/^(' + ($cases -join '|') + ')$'
        }
    )
    return $patterns -join '|'
}

function Select-GoPackageShard {
    param([string[]]$Packages, [ValidateSet('sdk', 'runtime', 'packages')][string]$Shard)
    $module = 'github.com/omengye/deerflow-acp/go-harness'
    foreach ($package in $Packages) {
        $part = if ($package -ceq $module) { 'sdk' } elseif ($package -ceq "$module/internal/runtime") { 'runtime' } else { 'packages' }
        if ($part -eq $Shard) { $package }
    }
}

function Get-DailyGoSelection {
    param([string]$Package, [string[]]$Names, [Collections.IDictionary]$Policy, [switch]$Race)
    $key = $Package -creplace '^github\.com/omengye/deerflow-acp/go-harness(?=/|$)', '.'
    $rules = $Policy[$key]
    $fullOnly = if ($rules) { $rules['fullOnly'] }
    $samples = if ($rules) { $rules['samples'] }
    # Normal regression defaults to all new top-level tests. Race targets
    # concurrency and selected long-lived workflows on the same platforms.
    $racePattern = 'Concurrent|Concurrency|Race|Deadlock|Coalesc|Parallel|SingleFlight|Cancel|Heartbeat|Drain|MCPDisconnect|Atomic|Lease|Serializ|CAS|Shutdown|' +
        '^Test(SDKMixedRoleAncestry|SkillLearningAutoPatchAdmission|SkillLearningMatchingSDKLifecycle|MemoryStage4FixedFlushWait|' +
        'ScheduleDeferredManual|ScheduledImagesResume|Plugin(InboxCapacity|PermissionsIgnore|HistoryKeeps|NotificationSkips))'
    $selected = [Collections.Generic.List[string]]::new()
    $deferred = [Collections.Generic.List[string]]::new()
    $cases = [Collections.Specialized.OrderedDictionary]::new([StringComparer]::Ordinal)
    foreach ($name in $Names) {
        if ($fullOnly -ccontains $name -or ($Race -and $name -cnotmatch $racePattern)) {
            $deferred.Add($name)
            continue
        }
        $selected.Add($name)
        if ($samples -and $samples.Contains($name)) { $cases.Add($name, $samples[$name]) }
    }
    return [pscustomobject]@{ Names = $selected.ToArray(); Deferred = $deferred.ToArray(); Samples = $cases }
}

function Assert-GoTestCoverage {
    param([string[]]$Names, [Collections.IDictionary]$Results)
    foreach ($name in $Names) {
        if (-not $Results.Contains($name)) { throw "Missing Go test result: $name" }
        if ($Results[$name] -notin @('pass', 'skip')) { throw "Go test failed: $name" }
    }
    foreach ($name in $Results.Keys) {
        if ($Names -cnotcontains $name) { throw "Unexpected Go test result: $name" }
    }
}
