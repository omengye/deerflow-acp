[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
. (Join-Path $PSScriptRoot 'go-test-batches.ps1')
$batchFixtureState = @{ checks = 0; mode = 'pass'; invocations = [Collections.Generic.List[string]]::new() }
function Assert-Batch([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
    $batchFixtureState.checks++
}
function Assert-BatchFailure([scriptblock]$Operation, [string]$Expected) {
    $message = ''
    try { & $Operation | Out-Null } catch { $message = $_.Exception.Message }
    Assert-Batch ($message -like "*$Expected*") "Expected '$Expected', got '$message'"
}
$sdkNames = @('TestA', 'TestMemory', 'TestNew', 'TestZ', 'Test_1', 'ExampleClient', 'FuzzInput')
$first = @($sdkNames -match (Get-SdkRacePattern sdk-a-m))
$rest = @($sdkNames -match (Get-SdkRacePattern sdk-rest))
Assert-Batch (($first -join ',') -ceq 'TestA,TestMemory') 'Incorrect SDK Race boundary'
Assert-Batch ((($first + $rest) -join ',') -ceq ($sdkNames -join ',')) 'SDK Race suites overlap or omit tests'
foreach ($size in @(0, 1, 32, 33, 266)) {
    $names = @(for ($i = 0; $i -lt $size; $i++) { "TestCase$i" })
    $batches = @(Get-GoTestBatches -Names $names)
    $flattened = @($batches | ForEach-Object { $_.Names })
    Assert-Batch (($flattened -join ',') -ceq ($names -join ',')) "Inventory changed at size $size"
    Assert-Batch ($batches.Count -eq [Math]::Ceiling($size / 32)) "Wrong batch count at $size"
    foreach ($batch in $batches) {
        Assert-Batch ($batch.Names.Count -le 32) 'Oversized batch'
        $pattern = Get-GoTestPattern -Names $batch.Names
        $results = [ordered]@{}
        foreach ($name in $batch.Names) {
            Assert-Batch ($name -cmatch $pattern -and "${name}Extra" -cnotmatch $pattern) 'Unanchored test pattern'
            $results[$name] = 'pass'
        }
        Assert-GoTestCoverage -Names $batch.Names -Results $results
    }
}
$inventory = @(Get-GoTestInventory @('TestHelperProcess', 'ExampleRun', 'FuzzParse', "ok`tfixture`t0.01s"))
Assert-Batch (($inventory -join ',') -ceq 'TestHelperProcess,ExampleRun,FuzzParse') 'Helper/example/fuzz inventory lost'
Assert-Batch (@(Get-GoTestInventory @('? fixture [no test files]')).Count -eq 0) 'No-test package inventory'
Assert-Batch ((Get-GoTestPattern @()) -ceq '^$') 'Empty inventory selected all tests'
Assert-BatchFailure { Get-GoTestInventory @('TestOne', 'TestOne') } 'Duplicate'
Assert-BatchFailure { Get-GoTestInventory @('unexpected output') } 'Unexpected'
Assert-BatchFailure { Assert-GoTestCoverage @('TestOne') ([ordered]@{}) } 'Missing'
Assert-BatchFailure { Assert-GoTestCoverage @('TestOne') ([ordered]@{ TestOne = 'fail' }) } 'failed'
Assert-BatchFailure { Assert-GoTestCoverage @() ([ordered]@{ TestExtra = 'pass' }) } 'Unexpected'
Assert-GoTestCoverage @('TestSkip') ([ordered]@{ TestSkip = 'skip' })

# Partition by exact import path. Nested runtime packages and new packages
# must stay in the third group and no test may be allocated twice.
$module = 'github.com/omengye/deerflow-acp/go-harness'
$packages = @($module, "$module/internal/runtime", "$module/internal/runtime/nested", "$module/cmd/new", "$module/tests")
$partition = @(foreach ($shard in 'sdk', 'runtime', 'packages') {
    Select-GoPackageShard -Packages $packages -Shard $shard
})
Assert-Batch (($partition -join ',') -ceq ($packages -join ',')) 'Package partitions lost or repeated a package'
$policy = Get-Content "$PSScriptRoot/ci/go-tiers.json" -Raw | ConvertFrom-Json -AsHashtable
$limit = 'TestSkillLearningCapacity129PatternsAndDurableInputs'
$selection = Get-DailyGoSelection "$module/internal/runtime" @($limit, 'TestNew', 'TestConcurrentNew') $policy
Assert-Batch (($selection.Names -join ',') -ceq 'TestNew,TestConcurrentNew' -and $selection.Deferred[0] -ceq $limit) 'Capacity deferral leaked to a new test'
$selection = Get-DailyGoSelection "$module/internal/runtime/nested" @($limit) $policy
Assert-Batch ($selection.Names.Count -eq 1) 'Capacity policy leaked to another package'
$selection = Get-DailyGoSelection $module @('TestConcurrentNew','TestNew','TestSDKMixedRoleAncestryAndSingleSlotWait','TestSDKMCPDisconnectPreservesUncertainExternalEffect') $policy -Race
Assert-Batch ($selection.Names.Count -eq 3 -and $selection.Deferred[0] -ceq 'TestNew') 'Wrong daily Race selection'
$mixedPattern = Get-GoTestPattern @('TestOne', 'TestTwo', 'TestMore') @{TestOne=@('a','b');TestTwo=@('c')}
Assert-Batch ($mixedPattern -ceq '^(TestMore)$|^TestOne$/^(a|b)$|^TestTwo$/^(c)$') 'Go subtests lost their parent boundary'
Assert-BatchFailure { Get-GoTestPattern @('TestX') @{TestX=@('.*')} } 'Invalid subtest'
foreach ($key in $policy.Keys) {
    $rule = $policy[$key]
    foreach ($test in $rule.samples.Keys) {
        Assert-Batch ($rule['fullOnly'] -cnotcontains $test) "Conflicting tiers for $test"
        $cases = @($rule.samples[$test])
        Assert-Batch (@($cases | Sort-Object -Unique -CaseSensitive).Count -eq $cases.Count) "Repeated subtest: $test"
        $null = Get-GoTestPattern @($test) $rule.samples
    }
}

# Exercise the real runner with a scoped native-command fixture. Coverage
# errors, nonzero exits and duplicate events must block release packaging.
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$cache = [IO.Path]::GetFullPath((Join-Path $root '.build-cache'))
$fixture = Join-Path $cache ('go-test-runner-' + [Guid]::NewGuid().ToString('N'))
$scripts = Join-Path $fixture 'scripts'
$null = New-Item -ItemType Directory -Path $scripts -Force
$null = New-Item -ItemType Directory -Path (Join-Path $fixture 'go-harness')
function go {
    $global:LASTEXITCODE = 0
    if ($args[0] -eq 'version') { 'go version fixture'; return }
    if ($args[0] -eq 'list') { 'fixture/pkg'; return }
    $fixtureTests = if ($batchFixtureState.mode -eq 'race') { 'TestSkillConcurrent'; 'TestTwo' } else { 'TestOne'; 'TestTwo' }
    if ($args -contains '-list=^(Test|Example|Fuzz)') {
        if ($batchFixtureState.mode -eq 'empty') { '? fixture/pkg [no test files]'; return }
        $fixtureTests; "ok`tfixture/pkg`t0.01s"; return
    }
    Assert-Batch ((Get-Location).Path -eq (Join-Path $fixture 'go-harness')) 'Runner used wrong module directory'
    Assert-Batch ($args -contains '-p=1' -and $args -contains '-count=1' -and $args -contains '-json') 'Runner lost serial uncached JSON flags'
    $pattern = (($args | Where-Object { $_ -like '-run=*' }) -replace '^-run=', '')
    $batchFixtureState.invocations.Add($pattern)
    if ($batchFixtureState.mode -eq 'race') { Assert-Batch ($args -contains '-race') 'Lost Race instrumentation' }
    foreach ($name in $fixtureTests) {
        # Go anchors each slash-separated path component independently.
        $fixturePattern = $pattern.Replace('$/^', '/')
        if ($name -cnotmatch $fixturePattern -and "$name/subtest" -cnotmatch $fixturePattern) { continue }
        if ($batchFixtureState.mode -eq 'missing') { continue }
        $action = if ($name -eq 'TestTwo') { 'skip' } else { 'pass' }
        if ($batchFixtureState.mode -eq 'failed_test') { $action = 'fail' }
        if ($batchFixtureState.mode -ne 'no_subtest') {
            $subAction = if ($batchFixtureState.mode -eq 'skipped_subtest') { 'skip' } else { 'pass' }
            @{ Action = $subAction; Test = "$name/subtest" } | ConvertTo-Json -Compress
        }
        $event = @{ Action = $action; Test = $name } | ConvertTo-Json -Compress
        $event
        if ($batchFixtureState.mode -eq 'duplicate') { $event }
    }
    if ($batchFixtureState.mode -eq 'exit') { $global:LASTEXITCODE = 42 }
}
$oldProcs = $env:GOMAXPROCS
$oldLocation = (Get-Location).Path
try {
    foreach ($file in @('test-go-harness.ps1', 'go-test-batches.ps1')) {
        Copy-Item -LiteralPath (Join-Path $PSScriptRoot $file) -Destination $scripts
    }
    $entry = Join-Path $scripts 'test-go-harness.ps1'
    $env:GOMAXPROCS = '7'
    & $entry -BatchSize 1
    Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^(TestOne)$,^(TestTwo)$') 'Runner omitted or repeated a batch'
    $manifestPath = @(Get-ChildItem (Join-Path $fixture '.build-cache/go-tests') -Filter manifest.json -Recurse)[0].FullName
    $manifest = Get-Content -LiteralPath $manifestPath -Raw | ConvertFrom-Json
    Assert-Batch ($manifest.status -eq 'passed' -and $manifest.packages[0].batches[1].results.TestTwo -eq 'skip') 'Manifest lost skip evidence'
    $batchFixtureState.mode = 'empty'
    $batchFixtureState.invocations.Clear()
    & $entry
    Assert-Batch ($batchFixtureState.invocations.Count -eq 0) 'Empty package triggered a second go test'
    foreach ($case in @(@('missing', 'Missing'), @('failed_test', 'Go test failed'), @('duplicate', 'Duplicate'), @('exit', 'failed (exit 42)'))) {
        $batchFixtureState.mode = $case[0]
        Assert-BatchFailure { & $entry -BatchSize 1 } $case[1]
        Assert-Batch ($env:GOMAXPROCS -eq '7' -and (Get-Location).Path -eq $oldLocation) 'Failure changed caller environment'
    }
    $failed = @(Get-ChildItem (Join-Path $fixture '.build-cache/go-tests') -Filter manifest.json -Recurse | ForEach-Object {
        Get-Content -LiteralPath $_.FullName -Raw | ConvertFrom-Json
    } | Where-Object status -eq 'failed')
    Assert-Batch ($failed.Count -eq 4) 'Failed runs did not retain manifests'
    Assert-Batch (@($failed | Where-Object { $_.packages[0].batches[0].status -ne 'failed' }).Count -eq 0) 'Failed batch retained running status'
    $batchFixtureState.mode = 'pass'
    $batchFixtureState.invocations.Clear()
    & $entry -TestNamePattern 'One'
    Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^(TestOne)$') 'Focused selection changed'
    Assert-BatchFailure { & $entry -TestNamePattern 'Absent' } 'No tests matched'
    Assert-BatchFailure { & $entry -Race -TestNamePattern (Get-SdkRacePattern sdk-a-m) } 'No tests matched'
    $batchFixtureState.invocations.Clear()
    & $entry -Race -TestNamePattern (Get-SdkRacePattern sdk-rest)
    Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^(TestOne|TestTwo)$') 'SDK filter leaked into Go -run'

    # A test declared in a relevant file need not have the area in its name.
    $null = New-Item -ItemType Directory -Path "$scripts/ci", "$fixture/go-harness/internal/runtime" -Force
    Copy-Item -LiteralPath "$PSScriptRoot/ci/test-focused.ps1" -Destination "$scripts/ci"
    Copy-Item -LiteralPath "$PSScriptRoot/ci/go-tiers.json" -Destination "$scripts/ci"
    foreach ($case in @(@('skills', 'skill'), @('memory', 'memory'), @('schedules', 'channel'))) {
        'func TestOne(t *testing.T) {}' | Set-Content "$fixture/go-harness/$($case[1])_sample_test.go"
        $batchFixtureState.invocations.Clear()
        & "$scripts/ci/test-focused.ps1" -Scope $case[0]
        Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^(TestOne|TestTwo)$,^(TestOne)$') "Wrong coverage for $($case[0])"
    }
    Assert-BatchFailure { & $entry -Daily -Race } 'Daily selection matched no tests'
    Assert-BatchFailure { & $entry -Shard sdk } 'limited to daily'
    Assert-BatchFailure { & $entry -Daily -Shard sdk } 'Empty Go shard'
    Assert-BatchFailure { & "$scripts/ci/test-focused.ps1" -Scope skills -Shard rest -Race } 'one selection'
    $batchFixtureState.mode = 'race'
    $batchFixtureState.invocations.Clear()
    & "$scripts/ci/test-focused.ps1" -Scope daily -Race
    Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^(TestSkillConcurrent)$') 'Daily Race selected the wrong inventory'
    $batchFixtureState.mode = 'pass'
    '{"fixture/pkg":{"fullOnly":["TestTwo"],"samples":{"TestOne":["subtest"]}}}' | Set-Content "$scripts/ci/go-tiers.json"
    $batchFixtureState.invocations.Clear()
    & $entry -Daily
    & $entry
    & $entry -Race
    Assert-Batch (($batchFixtureState.invocations -join ',') -ceq '^TestOne$/^(subtest)$,^(TestOne|TestTwo)$,^(TestOne|TestTwo)$') 'Full regression or Race inherited the daily filter'
    foreach ($mode in 'no_subtest', 'skipped_subtest') {
        $batchFixtureState.mode = $mode
        Assert-BatchFailure { & $entry -Daily } 'Missing or skipped daily subtests'
    }
} finally {
    $env:GOMAXPROCS = $oldProcs
    $global:LASTEXITCODE = 0
    $resolved = [IO.Path]::GetFullPath($fixture)
    if (-not $resolved.StartsWith($cache + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) { throw 'Runner fixture cleanup escaped cache' }
    Remove-Item -LiteralPath $resolved -Recurse -Force
}
Write-Host "Go test batching: $($batchFixtureState.checks) inventory, boundary, anchoring and fail-closed checks passed."
