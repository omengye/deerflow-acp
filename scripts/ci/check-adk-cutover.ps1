# Strict P5 preflight. This check is intentionally red on dual-engine builds.
# Use -Database only with a consistent, offline copy of the target database.
[CmdletBinding()]
param([string] $Database)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
if ($Database) {
    $Database = (Resolve-Path -LiteralPath $Database).ProviderPath
}
$oldWorkspace = $env:GOWORK
Push-Location -LiteralPath (Join-Path $PSScriptRoot '../../go-harness')
try {
    $env:GOWORK = 'off'
    $pattern = '^github\.com/cloudwego/eino(-ext)?(/|$)'
    $dependencies = @(go list -mod=readonly -deps -test ./...)
    if ($LASTEXITCODE -ne 0 -or !$dependencies.Count) {
        throw 'Could not inspect the Go package graph.'
    }
    $packages = @($dependencies | Where-Object { $_ -match $pattern } | Sort-Object -Unique)
    $manifest = go mod edit -json | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0 -or !$manifest.Module.Path) {
        throw 'Could not inspect go.mod.'
    }
    $modules = @($manifest.Require | Where-Object { $_.Path -match $pattern })
    $overrides = @($manifest.Replace | Where-Object { $_.Old.Path -match $pattern -or $_.New.Path -match $pattern })
    $vendored = Test-Path -LiteralPath './third_party/eino'
    $legacy = $packages.Count + $modules.Count + $overrides.Count
    Write-Host "Eino packages=$($packages.Count) required_modules=$($modules.Count) replacements=$($overrides.Count) vendored=$vendored"
    foreach ($name in $packages) { Write-Verbose $name }
    if ($Database) {
        go run -mod=readonly ./cmd/deerflow-engine-inspect -db $Database -require adk-only
        if ($LASTEXITCODE -ne 0) { throw 'The database did not pass the ADK retirement preflight.' }
    }
    if ($legacy -gt 0 -or $vendored) {
        throw 'Eino dependencies remain. Retain the compatible deployment.'
    }
    if (!$Database) {
        Write-Host 'Code preflight only. No database was inspected.'
    }
}
finally {
    $env:GOWORK = $oldWorkspace
    Pop-Location
}
