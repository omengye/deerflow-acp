# Run both suites even when the native path fails. Neither a skipped test nor a
# passing host fixture can make a failed native gate green.
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$previousMode = $env:ADK_P0_NATIVE_ONLY
$previousWork = $env:GOWORK
$bad = $false
Push-Location -LiteralPath $PSScriptRoot
try {
    $env:GOWORK = 'off'
    foreach ($mode in 'native', 'comparison') {
        $env:ADK_P0_NATIVE_ONLY = if ($mode -eq 'native') { '1' } else { '0' }
        $events = go test -mod=readonly -count=1 -timeout=5m -json ./... |
            ForEach-Object { $_ | ConvertFrom-Json }
        $status = $LASTEXITCODE
        $passed = @($events | Where-Object { $_.Action -eq 'pass' -and $_.Test -and $_.Test -notlike '*/*' })
        $failed = @($events | Where-Object { $_.Action -eq 'fail' -and $_.Test } | ForEach-Object Test)
        $skipped = @($events | Where-Object { $_.Action -eq 'skip' -and $_.Test })
        $gaps = foreach ($test in $failed) {
            if (-not ($failed -like "$test/*")) { $test }
        }
        Write-Host "[$mode] passed groups=$($passed.Count) failed cases=$(@($gaps).Count) skips=$($skipped.Count) exit=$status"
        foreach ($test in $gaps) {
            Write-Host "  FAIL $test"
            $events | Where-Object { $_.Test -eq $test -and $_.Output -match 'GAP:|external effects=' } |
                ForEach-Object { Write-Host "    $($_.Output.Trim())" }
        }
        if ($status -or $failed.Count -or $skipped.Count -or $passed.Count -lt 8) {
            $bad = $true
            if (-not $failed.Count -or $mode -eq 'comparison') {
                $events | Where-Object Output | ForEach-Object { Write-Host $_.Output -NoNewline }
            }
        }
    }
} finally {
    $env:ADK_P0_NATIVE_ONLY = $previousMode
    $env:GOWORK = $previousWork
    Pop-Location
}
if ($bad) { exit 1 }
