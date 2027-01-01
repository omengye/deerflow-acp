# Production-adapter acceptance is the default. -Native is a separate,
# strict upstream diagnostic and never changes a failure into a pass.
[CmdletBinding()]
param([switch] $Native, [switch] $Race)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$previousMode = $env:ADK_P0_NATIVE_ONLY
$required = @(
    'TestCrashConfirmation/success'
    'TestCrashConfirmation/missing_receipt'
    'TestMCPReopen/replace_endpoint'
    'TestMCPReopen/new_client_generation'
    'TestMCPReopen/changed_schema'
    'TestProviderResponsesOpaqueHistorySQLite/round_trip'
    foreach ($case in 'combined', 'partial', 'repeat') {
        "TestMixed/$case/pending"
        "TestMixed/$case/no_result"
    }
    foreach ($api in 'chat_completions', 'responses') {
        "TestProviderSSE/$api/missing_terminal"
        "TestProviderSSE/$api/duplicate_key"
        "TestProviderSSEBatch/$api/duplicate_key"
    }
)
$groups = @('TestAppendEventFailure', 'TestSQLiteSessionConformance',
    'TestCrashConfirmation', 'TestMCPReopen', 'TestMixed',
    'TestProviderResponsesOpaqueHistorySQLite', 'TestProviderSSE', 'TestProviderSSEBatch')
Push-Location -LiteralPath $PSScriptRoot
try {
    $mode = if ($Native) { 'native' } else { 'adapted' }
    $env:ADK_P0_NATIVE_ONLY = if ($Native) { '1' } else { '0' }
    $flags = @('-mod=readonly', '-count=1', '-timeout=10m', '-json')
    if ($Race) { $flags += '-race' }
    $events = go test @flags . | ForEach-Object { $_ | ConvertFrom-Json }
    $status = $LASTEXITCODE
    $passed = @($events | Where-Object Action -eq 'pass' | ForEach-Object Test)
    $skipped = @($events | Where-Object Action -eq 'skip' | ForEach-Object Test)
    $missing = @($required | Where-Object { $_ -cnotin $passed })
    $missingGroups = @($groups | Where-Object { $_ -cnotin $passed })
    Write-Host "[$mode] cases=$($required.Count - $missing.Count)/$($required.Count) groups=$($groups.Count - $missingGroups.Count)/$($groups.Count) skips=$($skipped.Count) exit=$status"
    if ($status -or $missing.Count -or $missingGroups.Count -or $skipped.Count) {
        $missing | ForEach-Object { Write-Host "  NOT PASSED $_" }
        $events | Where-Object { $_.Output -and ($_.Output -match 'GAP:|external effects=|--- FAIL:|panic:' -or -not $Native) } |
            ForEach-Object { Write-Host $_.Output -NoNewline }
        exit 1
    }
} finally {
    $env:ADK_P0_NATIVE_ONLY = $previousMode
    Pop-Location
}
