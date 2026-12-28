<#
.SYNOPSIS
  Installs LocalCoderAgent (lca) for the current user. No admin rights are needed.

.DESCRIPTION
  Gets lca.exe (from a local file, from the folder this script sits in, or from the latest GitHub release,
  checked against the release's SHA256SUMS) and runs `lca install`, which copies it to
  %LOCALAPPDATA%\Programs\LocalCoderAgent and adds that folder to your user PATH.
  Nothing else is downloaded here: the engine and the model are fetched the first time you run `lca`.

.EXAMPLE
  irm https://raw.githubusercontent.com/sonia4na/LocalCoderAgent/main/scripts/install.ps1 | iex

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\install.ps1 -From .\lca.exe   # install a build you made yourself

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\install.ps1 -Uninstall        # remove lca (add -Purge to delete downloaded models too)
#>
[CmdletBinding()]
param(
    [string]$From = '',          # a local lca.exe to install instead of downloading
    [string]$Version = 'latest', # a release tag such as v0.1.0
    [string]$Dir = '',           # install folder (default: %LOCALAPPDATA%\Programs\LocalCoderAgent)
    [string]$BaseUrl = '',       # download from this folder URL (a mirror) instead of GitHub releases
    [switch]$NoPath,             # do not touch the PATH
    [switch]$Uninstall,
    [switch]$Purge               # with -Uninstall: also delete downloaded engine, models and settings
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch {}

$Repo = 'sonia4na/LocalCoderAgent'

function Find-Installed {
    $cmd = Get-Command lca -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $base = if ($Dir) { $Dir } else { Join-Path $env:LOCALAPPDATA 'Programs\LocalCoderAgent' }
    $p = Join-Path $base 'lca.exe'
    if (Test-Path $p) { return $p }
    return $null
}

function Invoke-Lca([string]$exe, [string[]]$lcaArgs) {
    & $exe @lcaArgs
    if ($LASTEXITCODE -ne 0) { throw "lca exited with code $LASTEXITCODE" }
}

function Get-FromRelease([string]$work) {
    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    $asset = switch ($arch) {
        'AMD64' { 'lca-windows-x64.exe' }
        'ARM64' { 'lca-windows-arm64.exe' }
        default { throw "Unsupported processor: $arch" }
    }
    $base = if ($BaseUrl) { $BaseUrl.TrimEnd('/') } elseif ($Version -eq 'latest') { "https://github.com/$Repo/releases/latest/download" } else { "https://github.com/$Repo/releases/download/$Version" }

    Write-Host "Downloading $asset ..."
    try {
        Invoke-WebRequest -UseBasicParsing "$base/SHA256SUMS" -OutFile (Join-Path $work 'SHA256SUMS')
        Invoke-WebRequest -UseBasicParsing "$base/$asset" -OutFile (Join-Path $work $asset)
    } catch {
        throw "Could not download lca from $base ($($_.Exception.Message)). If there is no release yet, build one with scripts\build.ps1 and run: .\dist\lca.exe install"
    }

    $want = $null
    foreach ($line in Get-Content (Join-Path $work 'SHA256SUMS')) {
        if ($line -match '^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $asset) { $want = $Matches[1].ToLower() }
    }
    if (-not $want) { throw "$asset is not listed in SHA256SUMS" }
    $got = (Get-FileHash (Join-Path $work $asset) -Algorithm SHA256).Hash.ToLower()
    if ($got -ne $want) { throw "Checksum mismatch for $asset (expected $want, got $got). Nothing was installed." }
    Write-Host 'Checksum OK.'

    $exe = Join-Path $work 'lca.exe'
    Move-Item (Join-Path $work $asset) $exe
    return $exe
}

function Main {
    if ($Uninstall) {
        $exe = Find-Installed
        if (-not $exe) { Write-Host 'lca is not installed.'; return }
        $a = @('uninstall')
        if ($Dir) { $a += @('--dir', $Dir) }
        if ($Purge) { $a += '--purge' }
        Invoke-Lca $exe $a
        return
    }

    if ($env:OS -ne 'Windows_NT') {
        throw 'This script is for Windows. On Linux or macOS download the binary from the release page, make it executable and run: ./lca install'
    }

    $work = $null
    try {
        if ($From) {
            $src = (Resolve-Path -LiteralPath $From).Path
        } elseif ($PSScriptRoot -and (Test-Path (Join-Path $PSScriptRoot 'lca.exe'))) {
            $src = Join-Path $PSScriptRoot 'lca.exe'   # unpacked from the zip, next to lca.exe
        } else {
            $work = Join-Path ([IO.Path]::GetTempPath()) ('lca-install-' + [Guid]::NewGuid().ToString('N'))
            New-Item -ItemType Directory $work | Out-Null
            $src = Get-FromRelease $work
        }

        $a = @('install')
        if ($Dir) { $a += @('--dir', $Dir) }
        if ($NoPath) { $a += '--no-path' }
        Invoke-Lca $src $a
    } finally {
        if ($work) { Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue }
    }
}

try {
    Main
} catch {
    Write-Host "lca setup failed: $($_.Exception.Message)" -ForegroundColor Red
    if ($PSCommandPath) { exit 1 }   # not when piped into iex: that would close the user's terminal
}
