<#
.SYNOPSIS
  Builds dist\lca.exe (and optionally cross-compiled binaries). Needs only PowerShell and an internet connection
  the first time: if Go is not installed, a pinned portable Go is downloaded into .tools\go (no admin rights).
.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1
  powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Cross -Zip
#>
[CmdletBinding()]
param(
    [switch]$Cross,       # also build other OS/arch binaries
    [switch]$Zip,         # create dist\lca-windows-x64.zip
    [switch]$SkipTests,
    [string]$Version = ''
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$GoVersion = '1.27.5'
$GoZipSha256 = 'd32fac0b088b92c35df5c230fd5e8a71f3b68c5196c5c53dd349cbcb989e1847'
$MinGoMinor = 26

function Test-Go([string]$exe) {
    try {
        $out = & $exe version 2>$null
        if ($out -match 'go1\.(\d+)') { return [int]$Matches[1] -ge $MinGoMinor }
    } catch {}
    return $false
}

function Get-Go {
    $sys = Get-Command go -ErrorAction SilentlyContinue
    if ($sys -and (Test-Go $sys.Source)) { return $sys.Source }
    $local = Join-Path $root '.tools\go\bin\go.exe'
    if (Test-Path $local) { return $local }

    Write-Host "Go >= 1.$MinGoMinor not found; fetching portable Go $GoVersion into .tools\go ..."
    $tools = Join-Path $root '.tools'
    New-Item -ItemType Directory -Force $tools | Out-Null
    $zip = Join-Path $tools "go$GoVersion.zip"
    if (-not (Test-Path $zip)) {
        & curl.exe -L -sS --fail --retry 5 -o $zip "https://go.dev/dl/go$GoVersion.windows-amd64.zip"
        if ($LASTEXITCODE -ne 0) { throw 'Go download failed' }
    }
    $hash = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
    if ($hash -ne $GoZipSha256) { Remove-Item $zip; throw "Go zip checksum mismatch ($hash)" }
    Expand-Archive $zip -DestinationPath $tools -Force
    Remove-Item $zip
    return $local
}

$go = Get-Go
Write-Host ("Using " + (& $go version))

if (-not $Version) {
    $Version = (& git describe --tags --always --dirty 2>$null)
    if (-not $Version) { $Version = 'dev' }
}
$commit = (& git rev-parse --short HEAD 2>$null)
if (-not $commit) { $commit = 'unknown' }

$env:CGO_ENABLED = '0'
$ldflags = "-s -w -X main.version=$Version -X main.commit=$commit"

& $go vet ./...
if ($LASTEXITCODE -ne 0) { throw 'go vet failed' }
if (-not $SkipTests) {
    & $go test ./...
    if ($LASTEXITCODE -ne 0) { throw 'go test failed' }
}

$dist = Join-Path $root 'dist'
New-Item -ItemType Directory -Force $dist | Out-Null

function Build-One([string]$os, [string]$arch, [string]$name) {
    $env:GOOS = $os; $env:GOARCH = $arch
    $out = Join-Path $dist $name
    & $go build -trimpath -ldflags $ldflags -o $out ./cmd/lca
    if ($LASTEXITCODE -ne 0) { throw "build failed for $os/$arch" }
    $item = Get-Item $out
    $hash = (Get-FileHash $out -Algorithm SHA256).Hash.ToLower()
    Write-Host ("  {0,-26} {1,6:N1} MB  sha256 {2}" -f $name, ($item.Length / 1MB), $hash.Substring(0, 16))
    if ($item.Length -gt 20MB) { throw "$name is larger than 20 MB" }
}

try {
    Write-Host "Building $Version ($commit)"
    Build-One 'windows' 'amd64' 'lca.exe'
    if ($Cross) {
        Build-One 'windows' 'arm64' 'lca-windows-arm64.exe'
        Build-One 'linux' 'amd64' 'lca-linux-amd64'
        Build-One 'linux' 'arm64' 'lca-linux-arm64'
        Build-One 'darwin' 'amd64' 'lca-darwin-amd64'
        Build-One 'darwin' 'arm64' 'lca-darwin-arm64'
    }
} finally {
    Remove-Item Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
}

if ($Zip) {
    $stage = Join-Path $dist 'stage'
    Remove-Item $stage -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType Directory $stage | Out-Null
    Copy-Item (Join-Path $dist 'lca.exe') $stage
    Copy-Item (Join-Path $root 'scripts\install.ps1') $stage
    Copy-Item (Join-Path $root 'LICENSE') $stage
    Copy-Item (Join-Path $root 'THIRD_PARTY.md') $stage
    $zipPath = Join-Path $dist 'lca-windows-x64.zip'
    Remove-Item $zipPath -ErrorAction SilentlyContinue
    Compress-Archive -Path (Join-Path $stage '*') -DestinationPath $zipPath
    Remove-Item $stage -Recurse -Force
    Write-Host "  $zipPath"
}

Write-Host "Done. Run: .\dist\lca.exe version"
