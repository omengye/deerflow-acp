#requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidateSet('skills', 'schedules', 'memory')][string]$Scope,
    [switch]$Race
)
$ErrorActionPreference = 'Stop'
$runner = Join-Path $PSScriptRoot '../test-go-harness.ps1'
$options = @{ Race = $Race }
if ($Race) { $options.TestTimeoutMinutes = 40 }

# Run whole implementation packages. Only the large SDK and runtime suites
# use a name filter, with the same inventory and failure checks as full CI.
$consumers = @('./', './internal/runtime')
switch ($Scope) {
    skills {
        $packages = @('./internal/learning', './internal/skillmaintenance', './internal/skilllearningtest', './internal/skills/evolution')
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
& $runner @options -Packages $packages
& $runner @options -Packages $consumers -TestNamePattern $pattern
