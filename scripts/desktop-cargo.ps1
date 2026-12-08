# Select the build tool without replacing the user's rustup proxy.
function Get-DesktopCargo {
    param([string]$RepositoryRoot, [string]$DesktopTargetDirectory)

    $target = [IO.Path]::GetFullPath([IO.Path]::Combine($RepositoryRoot, $DesktopTargetDirectory)).TrimEnd('\', '/')
    $defaultTarget = [IO.Path]::GetFullPath((Join-Path $RepositoryRoot 'desktop-app\target'))
    if ($env:GITHUB_ACTIONS -eq 'true' -or $target -ine $defaultTarget) {
        # The fork ignores --target-dir. Honor a caller's custom build directory.
        $command = 'cargo'
        if ($target -ine $defaultTarget -and ((& cargo --version) -match 'huacnlee/cargo')) {
            $command = & rustup which cargo
            if ($LASTEXITCODE -ne 0 -or -not $command) { throw 'Cannot locate the toolchain Cargo for the custom target directory.' }
        }
        Write-Host "Desktop build uses the toolchain Cargo with target directory $target"
        return [pscustomobject]@{ Command = $command; Fork = $false }
    }

    $version = '0.103.0-2'
    $archiveHash = '08a4ee20632364c124eba82358d3cc22d5ebe8c107050f40687987615e3f4fdf'
    $binaryHash = '809ace88b4360af87a94b3e9c9cc0f45ebda715aca0b814fbfd3033879197aa2'
    $toolDir = Join-Path $RepositoryRoot ".build-cache\tools\huacnlee-cargo-$version"
    $cargo = Join-Path $toolDir 'cargo.exe'
    if (-not [IO.File]::Exists($cargo)) {
        [void][IO.Directory]::CreateDirectory($toolDir)
        $stage = Join-Path $toolDir ([Guid]::NewGuid().ToString('N'))
        $url = "https://github.com/huacnlee/cargo/releases/download/v$version/cargo-$version-x86_64-pc-windows-msvc.zip"
        try {
            Write-Host "Downloading huacnlee/cargo v$version for Windows x64"
            Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile "$stage.zip" -ErrorAction Stop
            if ((Get-FileHash -LiteralPath "$stage.zip" -Algorithm SHA256).Hash -ine $archiveHash) { throw 'Desktop Cargo ZIP checksum mismatch.' }
            Add-Type -AssemblyName System.IO.Compression.FileSystem
            $archive = [IO.Compression.ZipFile]::OpenRead("$stage.zip")
            try {
                $entry = $archive.GetEntry('cargo.exe')
                if (-not $entry) { throw 'Desktop Cargo ZIP is missing cargo.exe.' }
                [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, "$stage.exe", $false)
            } finally { $archive.Dispose() }
            try { [IO.File]::Move("$stage.exe", $cargo) } catch [IO.IOException] {
                # Another build may have installed the same version. Verify the winner below.
                if (-not [IO.File]::Exists($cargo)) { throw }
            }
        } finally {
            [IO.File]::Delete("$stage.zip")
            [IO.File]::Delete("$stage.exe")
        }
    }
    if ((Get-FileHash -LiteralPath $cargo -Algorithm SHA256).Hash -ine $binaryHash) {
        throw "Desktop Cargo executable checksum mismatch at $cargo"
    }
    Write-Host "Desktop build uses huacnlee/cargo v$version"
    return [pscustomobject]@{ Command = $cargo; Fork = $true }
}

function Invoke-DesktopCargoBuild {
    param([string]$Cargo, [string[]]$Arguments, [string[]]$Binaries)

    $artifacts = @{}
    $previousUpdate = $env:CARGO_FORK_AUTO_UPDATE
    try {
        $env:CARGO_FORK_AUTO_UPDATE = '0'
        & $Cargo @Arguments --message-format=json-render-diagnostics | ForEach-Object {
            if ($_.StartsWith('{')) {
                $message = ConvertFrom-Json -InputObject $_
                if ($message.reason -eq 'compiler-artifact' -and $message.target.kind -contains 'bin' -and
                    $Binaries -ccontains $message.target.name -and $message.executable) {
                    $artifacts[$message.target.name] = $message.executable
                }
            } else { Write-Host $_ }
        }
        if ($LASTEXITCODE -ne 0) { throw "Cargo build failed for $($Binaries -join ', ') (exit $LASTEXITCODE)." }
    } finally { $env:CARGO_FORK_AUTO_UPDATE = $previousUpdate }

    foreach ($name in $Binaries) {
        if (-not $artifacts[$name] -or -not [IO.File]::Exists($artifacts[$name])) {
            throw "Cargo did not report an executable on disk for $name."
        }
    }
    return $artifacts
}
