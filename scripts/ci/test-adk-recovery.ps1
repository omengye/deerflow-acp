#requires -Version 7.0
# Keep the checkpoint/approval assertions as a named gate. Successful
# compilation or "no tests to run" cannot replace the behavior inventory.
[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$checks = @(
    'TestADKCheckpointApprovalAndCompletion'
    'TestADKCheckpointRejectsUnboundResume'
    'TestOnlyExactPendingReceiptCanResume'
    'TestFailedReceiptClaimStopsModelLoop'
    'TestADKCompactionSQLite'
    'TestADKCompactionSkipsPending'
    'TestInspectEngineMigrationGate'
    'TestInspectEngineMigrationADKManagerTasks'
    'TestInspectEngineMigrationAutomaticContinuations'
    'TestSDKADKSiblingApprovalReopen'
    'TestSDKADKNestedApprovalReopen'
    'TestSDKOpenADKUpgrade'
    'TestSDKExecutionCheckpointReopenApproveDenyCancel'
    'TestBehaviorEval'
)
Push-Location -LiteralPath (Join-Path $PSScriptRoot '../../go-harness')
try {
    $scenarios = @(Get-ChildItem -LiteralPath ./testdata/behavior-evals -Filter '*.json' -File |
        ForEach-Object { 'TestBehaviorEval/' + (Get-Content -LiteralPath $_.FullName -Raw | ConvertFrom-Json).name })
    if ($scenarios.Count -lt 32) { throw "Behavior inventory reduced to $($scenarios.Count) cases" }
    $pattern = '^(' + ($checks -join '|') + ')$'
    $targets = @('./internal/background', './internal/engine/googleadk/guard', './internal/engine/host', './internal/runtime', '.')
    $results = go test -mod=readonly -count=1 -p=1 -timeout=15m -json -run $pattern @targets
    if ($LASTEXITCODE) {
        $results | Write-Output
        throw 'ADK recovery regression failed.'
    }
    $events = $results | ForEach-Object { $_ | ConvertFrom-Json }
    $passed = @($events | Where-Object Action -eq 'pass' | ForEach-Object Test)
    $skipped = @($events | Where-Object Action -eq 'skip' | ForEach-Object Test)
    if ($skipped.Count) { throw "Skipped ADK recovery checks: $skipped" }
    foreach ($check in ($checks + $scenarios)) {
        if ($check -cnotin $passed) { throw "Required ADK regression did not pass: $check" }
    }
    Write-Host "ADK recovery checks passed ($($checks.Count) groups and $($scenarios.Count) behavior scenarios)."
} finally {
    Pop-Location
}
