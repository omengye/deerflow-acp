#requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateSet('daily', 'skills', 'schedules', 'memory')][string]$Scope,
    [ValidateSet('all', 'sdk', 'runtime', 'packages', 'rest')][string]$Shard = 'all',
    [switch]$Race
)
$ErrorActionPreference = 'Stop'
$runner = Join-Path $PSScriptRoot '../test-go-harness.ps1'
$options = @{ Daily = $true; Race = $Race }
if ($Race) { $options.TestTimeoutMinutes = 40 }
if ($Race -and $Shard -ne 'all') { throw 'Daily race runs one selection per platform' }

if ($Scope -eq 'daily') {
    if ($Race) {
        & $runner @options -Packages @('./', './internal/...')
    } else {
        & $runner @options -Shard $Shard
    }
    return
}
if ($Shard -ne 'all' -and ($Scope -ne 'skills' -or $Shard -notin 'runtime', 'rest')) {
    throw "Unexpected $Scope shard: $Shard"
}

# Narrow SDK and runtime consumers before applying the daily policy.
$consumers = @('./', './internal/runtime')
switch ($Scope) {
    skills {
        $packages = @('./internal/learning', './internal/skillmaintenance', './internal/skilllearningtest', './internal/skills/evolution', './internal/skills', './internal/skillbehavior', './internal/engine/host')
        $files = '^skill_'
        $pattern = 'Skill|Learn|Experience|Consolidat|Reassess'
    }
    schedules {
        $packages = @('./internal/automation', './internal/channels', './internal/wechat', './internal/feishu')
        $consumers = @('./')
        $files = '^(automation|schedule|channel)_'
        $pattern = 'Schedule|Automation|Channel|WeChat|Feishu|Buzz'
    }
    memory {
        $packages = @('./internal/memory', './cmd/deerflow-memory-migrate', './cmd/deerflow-personal-migrate')
        $files = '^memory_'
        $pattern = 'Memory|Memories|Recall'
    }
}
if ($Shard -eq 'runtime') {
    $packages = @()
    $consumers = @('./internal/runtime')
} elseif ($Shard -eq 'rest') {
    $consumers = @('./')
}
# Include tests in the area's files even if their names lack a keyword.
# Intersecting with go test -list in the runner respects platform/build tags.
$extra = foreach ($package in $consumers) {
    Get-ChildItem -LiteralPath "$PSScriptRoot/../../go-harness/$package" -Filter '*_test.go' -File |
        Where-Object Name -Match $files |
        Select-String -Pattern '^func\s+((?:Test|Example|Fuzz)\w*)\s*\(' |
        ForEach-Object { $_.Matches[0].Groups[1].Value } |
        Where-Object { $_ -notmatch $pattern }
}
if ($extra) { $pattern += '|^(' + ($extra -join '|') + ')$' }
if ($packages.Count) { & $runner @options -Packages $packages }
& $runner @options -Packages $consumers -TestNamePattern $pattern
