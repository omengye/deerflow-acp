[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$repository = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$cache = Join-Path $repository '.build-cache'
$fixture = Join-Path $cache ('go-entrypoints-' + [Guid]::NewGuid().ToString('N'))
$resolvedFixture = [IO.Path]::GetFullPath($fixture)
if (-not $resolvedFixture.StartsWith([IO.Path]::GetFullPath($cache) + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
    throw 'Fixture escaped build cache'
}
New-Item -ItemType Directory -Path $fixture -Force | Out-Null
function Assert-Fixture([bool]$Condition, [string]$Message) { if (-not $Condition) { throw $Message } }
try {
    foreach ($path in Get-ChildItem -LiteralPath $PSScriptRoot -Filter '*.ps1') {
        $tokens = $null
        $errors = $null
        [void][Management.Automation.Language.Parser]::ParseFile($path.FullName, [ref]$tokens, [ref]$errors)
        Assert-Fixture ($errors.Count -eq 0) "PowerShell syntax: $($path.Name): $errors"
    }
    foreach ($entry in @('desktop', 'portable')) {
        $wrapper = Join-Path $fixture "build-deerflow-$entry.ps1"
        Copy-Item -LiteralPath (Join-Path $PSScriptRoot "build-deerflow-$entry.ps1") -Destination $wrapper
        $target = if ($entry -eq 'desktop') { 'build-deerflow-desktop-go.ps1' } else { 'build-go-acp-portable.ps1' }
        @'
param([string]$Configuration,[string]$OutputDirectory,[string]$DesktopTargetDirectory,[switch]$SkipBuild,[switch]$CreateZip)
[pscustomobject]@{ Configuration=$Configuration; OutputDirectory=$OutputDirectory; DesktopTargetDirectory=$DesktopTargetDirectory; SkipBuild=[bool]$SkipBuild; CreateZip=[bool]$CreateZip }
'@ | Set-Content -LiteralPath (Join-Path $fixture $target) -Encoding utf8
        $default = & $wrapper -WarningAction SilentlyContinue
        Assert-Fixture ($default.Configuration -eq 'Release' -and $default.CreateZip) "$entry default delegation failed"
        $custom = & $wrapper -Configuration Debug -OutputDirectory 'fixture-output' -SkipZip -WarningAction SilentlyContinue
        Assert-Fixture ($custom.Configuration -eq 'Debug' -and $custom.OutputDirectory -eq 'fixture-output' -and -not $custom.CreateZip) "$entry explicit delegation failed"
        if ($entry -eq 'desktop') {
            $skip = & $wrapper -SkipBuild -SkipZip -DesktopTargetDirectory 'fixture-target' -WarningAction SilentlyContinue
            Assert-Fixture ($skip.SkipBuild -and -not $skip.CreateZip -and $skip.DesktopTargetDirectory -eq 'fixture-target') 'desktop skip delegation failed'
        }
    }
    . (Join-Path $PSScriptRoot 'desktop-cargo.ps1')
    $reportedExe = Join-Path $fixture 'reported by cargo.exe'
    [IO.File]::WriteAllText($reportedExe, 'reported executable')
    function Invoke-FixtureCargo {
        if ($args -notcontains '--message-format=json-render-diagnostics' -or $env:CARGO_FORK_AUTO_UPDATE -ne '0') {
            throw 'Expected a pinned Cargo invocation with JSON artifact messages.'
        }
        @{ reason = 'compiler-artifact'; target = @{ kind = @('bin'); name = 'waku' }; executable = $reportedExe; fresh = $true } | ConvertTo-Json -Compress
        $global:LASTEXITCODE = if ($args -contains '--fail') { 37 } else { 0 }
    }
    $updateBefore = $env:CARGO_FORK_AUTO_UPDATE
    $artifacts = Invoke-DesktopCargoBuild -Cargo 'Invoke-FixtureCargo' -Arguments @('build') -Binaries @('waku')
    Assert-Fixture ($artifacts['waku'] -ceq $reportedExe) 'fresh executable path from Cargo was lost'
    foreach ($case in @(
        @{ Args = @('build'); Names = @('waku', 'waku-daemon'); Error = 'did not report an executable on disk for waku-daemon' },
        @{ Args = @('build', '--fail'); Names = @('waku'); Error = 'exit 37' }
    )) {
        $caught = ''
        try { Invoke-DesktopCargoBuild -Cargo 'Invoke-FixtureCargo' -Arguments $case.Args -Binaries $case.Names | Out-Null }
        catch { $caught = $_.Exception.Message }
        Assert-Fixture ($caught.Contains($case.Error)) "incomplete Cargo build accepted: $($case.Error)"
    }
    Assert-Fixture ($env:CARGO_FORK_AUTO_UPDATE -ceq $updateBefore) 'Cargo build changed caller update settings'

    . (Join-Path $PSScriptRoot 'go-package-inputs.ps1')
    Assert-GoRepositorySources -RepositoryRoot $repository
    $inputRepo = Join-Path $fixture 'source-inputs'
    New-Item -ItemType Directory -Path $inputRepo | Out-Null
    & git -C $inputRepo init --quiet
    Assert-Fixture ($LASTEXITCODE -eq 0) 'Cannot initialize source-input fixture'
    foreach ($name in @('deploy/docker/example/deploy.py', 'deploy/docker/example/requirements.txt', 'tests/test_weather_cma_forecast.py', 'tests/requirements.txt', 'skills/example/scripts/helper.py')) {
        $file = Join-Path $inputRepo $name
        New-Item -ItemType Directory -Path ([IO.Path]::GetDirectoryName($file)) -Force | Out-Null
        Set-Content -LiteralPath $file -Value '# Standalone source; not a desktop host input' -Encoding utf8
    }
    # Check both tracked and untracked standalone sources with the real Git
    # enumeration, while preserving all host/dependency/runtime exclusions.
    & git -C $inputRepo add -- deploy/docker/example/deploy.py
    Assert-Fixture ($LASTEXITCODE -eq 0) 'Cannot stage source-input fixture'
    Assert-GoRepositorySources -RepositoryRoot $inputRepo
    foreach ($name in @(
        'main.py', 'go-harness/cmd/legacy.py', 'bridge/build.py',
        'desktop-app/scripts/prepare.py', 'scripts/legacy.py', 'resources/runtime/server.py',
        'pyproject.toml', 'requirements-dev.txt', 'go-harness/poetry.lock',
        'scripts/setup.py', 'desktop-app/uv.lock', 'resources/requirements.txt',
        'resources/.venv/runtime.py', 'go-harness/__pycache__/test.pyc',
        'resources/runtime.whl', 'tests-extra/test_fake.py', 'deploy/docker-extra/deploy.py'
    )) {
        $file = Join-Path $inputRepo $name
        New-Item -ItemType Directory -Path ([IO.Path]::GetDirectoryName($file)) -Force | Out-Null
        Set-Content -LiteralPath $file -Value 'fixture' -Encoding utf8
        $rejected = $false
        try { Assert-GoRepositorySources -RepositoryRoot $inputRepo } catch { $rejected = $_.Exception.Message.Contains($name) }
        Assert-Fixture $rejected "Python host/dependency/runtime input accepted: $name"
        Remove-Item -LiteralPath $file
    }
    Assert-GoRepositorySources -RepositoryRoot $inputRepo
    $skills = Join-Path $fixture 'skills'
    New-Item -ItemType Directory -Path $skills | Out-Null
    Set-Content -LiteralPath (Join-Path $skills 'SKILL.md') -Value '# Native skill' -Encoding utf8
    Assert-GoBundledSkills -Source $skills
    foreach ($content in @('python scripts/run.py', '`python3 scripts/run.py`', 'pip install package', './scripts/run.py')) {
        Set-Content -LiteralPath (Join-Path $skills 'SKILL.md') -Value $content -Encoding utf8
        Assert-GoBundledSkills -Source $skills
    }
    Set-Content -LiteralPath (Join-Path $skills 'SKILL.md') -Value 'Document Python projects with `grep --include="*.py"`.' -Encoding utf8
    Assert-GoBundledSkills -Source $skills
    Set-Content -LiteralPath (Join-Path $skills 'SKILL.md') -Value "``````python`n# Documentation language example`n``````" -Encoding utf8
    Assert-GoBundledSkills -Source $skills
    Set-Content -LiteralPath (Join-Path $skills 'run.py') -Value 'fixture' -Encoding utf8
    Set-Content -LiteralPath (Join-Path $skills 'requirements.txt') -Value 'paramiko>=3' -Encoding utf8
    Assert-GoBundledSkills -Source $skills
    foreach ($name in @('run.pyc', 'run.pyd', 'package.whl', 'python.exe', 'pyvenv.cfg')) {
        $file = Join-Path $skills $name
        Set-Content -LiteralPath $file -Value 'fixture' -Encoding utf8
        $rejected = $false
        try { Assert-GoBundledSkills -Source $skills } catch { $rejected = $true }
        Assert-Fixture $rejected "Compiled runtime accepted: $name"
        Remove-Item -LiteralPath $file
    }
    New-Item -ItemType Directory -Path (Join-Path $skills '.venv') | Out-Null
    $rejected = $false
    try { Assert-GoBundledSkills -Source $skills } catch { $rejected = $true }
    Assert-Fixture $rejected 'Runtime environment accepted'
    Write-Host 'Go build entry points: syntax, delegation, standalone source scope, Python skill source acceptance and runtime exclusion passed.'
} finally {
    $resolvedFixture = [IO.Path]::GetFullPath($fixture)
    if ($resolvedFixture.StartsWith([IO.Path]::GetFullPath($cache) + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
        Remove-Item -LiteralPath $resolvedFixture -Recurse -Force
    }
}
