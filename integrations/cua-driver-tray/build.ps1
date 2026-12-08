param([string]$OutputDirectory = (Join-Path $PSScriptRoot '..\..\dist\cua-driver-tray'))
$ErrorActionPreference = 'Stop'
$output = [IO.Directory]::CreateDirectory($OutputDirectory).FullName
$compiler = Join-Path ([Runtime.InteropServices.RuntimeEnvironment]::GetRuntimeDirectory()) 'csc.exe'
if (-not (Test-Path -LiteralPath $compiler)) {
    $compiler = Join-Path $env:SystemRoot 'Microsoft.NET\Framework\v4.0.30319\csc.exe'
}
# Port of Cua Driver's own icon, including the native 16px and 32px frames.
# https://github.com/trycua/cua/blob/cua-driver-rs-v0.73.1/libs/cua-driver/rust/scripts/CuaDriverBundle/Contents/Resources/AppIcon.icns
$icon = Join-Path $PSScriptRoot 'CuaDriver.ico'
$iconLicense = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..\..\desktop-app\resources\computer-use\CUA-LICENSE')).Path
$exe = Join-Path $output 'CuaDriverTray.exe'
& $compiler /nologo /target:winexe /platform:anycpu /optimize+ /warnaserror+ /codepage:65001 "/win32icon:$icon" "/resource:$iconLicense,CuaDriver.Icon.LICENSE.txt" "/out:$exe" /reference:System.Windows.Forms.dll /reference:System.Drawing.dll (Join-Path $PSScriptRoot 'CuaDriverTray.cs')
if ($LASTEXITCODE -ne 0) { throw 'CuaDriverTray compilation failed.' }
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'Set-TrayTask.ps1') -Destination $output -Force
Write-Output $exe
