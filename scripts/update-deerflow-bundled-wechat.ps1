#Requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$TargetDirectory,
    [Parameter(Mandatory)][ValidatePattern('^[a-fA-F0-9]{64}$')][string]$ExpectedSha256
)

& (Join-Path $PSScriptRoot 'update-deerflow-bundled-channel.ps1') -Channel wechat @PSBoundParameters
