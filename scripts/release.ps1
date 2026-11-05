#requires -Version 5.1
<#
.SYNOPSIS
    Builds the single mem binary into dist/.

.DESCRIPTION
    Today this builds only the host target with CGO disabled. The targets
    array below is the extension point: a later milestone adds the remaining
    OS/arch pairs (win/linux/darwin x amd64/arm64) to the same loop.

    No make/gcc requirement: the binary is pure Go and CGO_ENABLED=0.

.PARAMETER Version
    Version stamped into the binary. Defaults to the git describe output,
    falling back to 0.0.0-dev.

.PARAMETER OutputDir
    Output directory relative to the repository root. Defaults to dist.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1
#>
[CmdletBinding()]
param(
    [string]$Version = '',
    [string]$OutputDir = 'dist'
)

$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
    if (-not (Get-Command go -CommandType Application -ErrorAction SilentlyContinue)) {
        Write-Error 'go was not found on PATH. Run scripts/bootstrap.ps1 for install instructions.'
        exit 1
    }

    if ([string]::IsNullOrWhiteSpace($Version)) {
        $Version = '0.0.0-dev'
        if (Get-Command git -CommandType Application -ErrorAction SilentlyContinue) {
            try {
                $described = (& git describe --tags --always --dirty 2>$null | Out-String).Trim()
                if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($described)) {
                    $Version = $described
                }
            }
            catch {
                # Not a git repository yet; keep the fallback version.
            }
        }
    }

    $hostOS = if ($env:OS -eq 'Windows_NT') { 'windows' } else { 'linux' }
    $hostArch = switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { 'amd64' }
        'ARM64' { 'arm64' }
        'x86'   { '386' }
        default { 'amd64' }
    }
    $exeSuffix = if ($hostOS -eq 'windows') { '.exe' } else { '' }

    # Extension point for the full cross-compile matrix (todo 33).
    $targets = @(
        [pscustomobject]@{
            GOOS   = $hostOS
            GOARCH = $hostArch
            Name   = 'mem'
            Ext    = $exeSuffix
        }
    )

    New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

    foreach ($target in $targets) {
        $outPath = Join-Path $OutputDir ($target.Name + $target.Ext)
        $env:CGO_ENABLED = '0'
        $env:GOOS = $target.GOOS
        $env:GOARCH = $target.GOARCH
        $ldflags = "-s -w -X main.version=$Version"

        Write-Host "building $outPath ($($target.GOOS)/$($target.GOARCH), version $Version)"
        & go build -trimpath -buildvcs=false -ldflags $ldflags -o $outPath ./cmd/mem
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed for $($target.GOOS)/$($target.GOARCH) with exit code $LASTEXITCODE"
        }
    }

    Write-Host "release build complete: $OutputDir"
}
finally {
    Pop-Location
}
