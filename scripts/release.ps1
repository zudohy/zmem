#requires -Version 5.1
<#
.SYNOPSIS
    Builds the release matrix, the plugin tarball, and dist/checksums.txt.

.DESCRIPTION
    Cross-compiles the single zmem binary for windows/linux/darwin on amd64 and
    arm64 with CGO_ENABLED=0, stamps version/commit/date through ldflags, packs
    the OpenCode plugin with bun, and writes SHA-256 checksums for every
    artifact. Any failed build or missing artifact aborts the script.

    No make/gcc requirement: the binary is pure Go and CGO_ENABLED=0.

.PARAMETER Version
    Version stamped into the binaries. Defaults to the git describe output,
    falling back to 0.0.0-dev.

.PARAMETER OutputDir
    Output directory relative to the repository root. Defaults to dist. The
    directory is recreated on every run.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/release.ps1
#>
[CmdletBinding()]
param(
    [string]$Version = '',
    [string]$OutputDir = 'dist'
)

$ErrorActionPreference = 'Stop'

# Common Windows install locations when the shell PATH is minimal.
$pathCandidates = @(
    'C:\Program Files\Go\bin',
    'C:\Program Files\Git\cmd',
    (Join-Path $env:LOCALAPPDATA 'Programs\bun\bin'),
    (Join-Path $env:USERPROFILE '.bun\bin')
)
foreach ($candidate in $pathCandidates) {
    if ((Test-Path -LiteralPath $candidate) -and (($env:PATH -split ';') -notcontains $candidate)) {
        $env:PATH = "$candidate;$env:PATH"
    }
}

$repoRoot = Split-Path -Parent $PSScriptRoot
$savedGoOS = $env:GOOS
$savedGoArch = $env:GOARCH
$savedCgo = $env:CGO_ENABLED

Push-Location $repoRoot
try {
    foreach ($tool in @('go', 'git', 'bun')) {
        if (-not (Get-Command $tool -CommandType Application -ErrorAction SilentlyContinue)) {
            throw "$tool was not found on PATH. Run scripts/bootstrap.ps1 for install instructions."
        }
    }

    if ([string]::IsNullOrWhiteSpace($Version)) {
        $Version = '0.0.0-dev'
        $described = (& git describe --tags --always --dirty 2>$null | Out-String).Trim()
        if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($described)) {
            $Version = $described
        }
    }

    $commit = 'unknown'
    $revision = (& git rev-parse --short HEAD 2>$null | Out-String).Trim()
    if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($revision)) {
        $commit = $revision
    }

    $buildDate = [DateTime]::UtcNow.ToString(
        "yyyy-MM-dd'T'HH:mm:ss'Z'",
        [System.Globalization.CultureInfo]::InvariantCulture)

    if ([System.IO.Path]::IsPathRooted($OutputDir)) {
        $outputRoot = $OutputDir
    }
    else {
        $outputRoot = Join-Path $repoRoot $OutputDir
    }
    if (Test-Path -LiteralPath $outputRoot) {
        Remove-Item -LiteralPath $outputRoot -Recurse -Force
    }
    New-Item -ItemType Directory -Force -Path $outputRoot | Out-Null

    $targets = @(
        [pscustomobject]@{ GOOS = 'windows'; GOARCH = 'amd64'; File = 'zmem-windows-amd64.exe' }
        [pscustomobject]@{ GOOS = 'windows'; GOARCH = 'arm64'; File = 'zmem-windows-arm64.exe' }
        [pscustomobject]@{ GOOS = 'linux';   GOARCH = 'amd64'; File = 'zmem-linux-amd64' }
        [pscustomobject]@{ GOOS = 'linux';   GOARCH = 'arm64'; File = 'zmem-linux-arm64' }
        [pscustomobject]@{ GOOS = 'darwin';  GOARCH = 'amd64'; File = 'zmem-darwin-amd64' }
        [pscustomobject]@{ GOOS = 'darwin';  GOARCH = 'arm64'; File = 'zmem-darwin-arm64' }
    )

    $ldflags = "-s -w -X main.version=$Version -X main.commit=$commit -X main.date=$buildDate"
    $artifacts = @()
    $firstCross = $null

    foreach ($target in $targets) {
        $outPath = Join-Path $outputRoot $target.File
        $env:CGO_ENABLED = '0'
        $env:GOOS = $target.GOOS
        $env:GOARCH = $target.GOARCH

        Write-Host "building $($target.File) ($($target.GOOS)/$($target.GOARCH), version $Version)"
        & go build -trimpath -buildvcs=true -ldflags $ldflags -o $outPath ./cmd/zmem
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed for $($target.GOOS)/$($target.GOARCH) with exit code $LASTEXITCODE"
        }

        $built = Get-Item -LiteralPath $outPath
        if ($built.Length -le 0) {
            throw "$($target.File) is empty"
        }

        $info = (& go version -m $outPath 2>&1 | Out-String)
        if ($LASTEXITCODE -ne 0) {
            throw "go version -m failed for $($target.File)"
        }
        if ($info -notmatch "(?m)^\s*build\s+GOOS=$($target.GOOS)\s*$") {
            throw "$($target.File) does not report GOOS=$($target.GOOS)"
        }
        if ($info -notmatch "(?m)^\s*build\s+GOARCH=$($target.GOARCH)\s*$") {
            throw "$($target.File) does not report GOARCH=$($target.GOARCH)"
        }
        if ($info -notmatch '(?m)^\s*build\s+CGO_ENABLED=0\s*$') {
            throw "$($target.File) was not built with CGO_ENABLED=0"
        }
        if ($info -notmatch '(?m)^\s*build\s+vcs=git\s*$') {
            throw "$($target.File) is missing VCS build metadata"
        }

        $artifacts += $target.File
        if ($null -eq $firstCross) {
            $hostOS = (& go env GOHOSTOS | Out-String).Trim()
            $hostArch = (& go env GOHOSTARCH | Out-String).Trim()
            if ($target.GOOS -ne $hostOS -or $target.GOARCH -ne $hostArch) {
                $firstCross = $outPath
            }
        }
    }

    Push-Location (Join-Path $repoRoot 'plugin')
    try {
        Write-Host 'packing plugin (bun pm pack)'
        & bun pm pack --destination $outputRoot --ignore-scripts
        if ($LASTEXITCODE -ne 0) {
            throw "bun pm pack failed with exit code $LASTEXITCODE"
        }
    }
    finally {
        Pop-Location
    }

    $pluginArchive = Get-ChildItem -LiteralPath $outputRoot -Filter '*.tgz' -File | Select-Object -First 1
    if ($null -eq $pluginArchive -or $pluginArchive.Length -le 0) {
        throw 'bun pm pack did not produce a plugin tarball in the output directory'
    }
    $artifacts += $pluginArchive.Name

    $checksumLines = foreach ($artifact in $artifacts) {
        $artifactPath = Join-Path $outputRoot $artifact
        $hash = (Get-FileHash -LiteralPath $artifactPath -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $artifact"
    }
    $checksumPath = Join-Path $outputRoot 'checksums.txt'
    [System.IO.File]::WriteAllText(
        $checksumPath,
        (($checksumLines -join "`n") + "`n"),
        (New-Object System.Text.UTF8Encoding($false)))

    $entries = @(Get-Content -LiteralPath $checksumPath)
    if ($entries.Count -ne $artifacts.Count) {
        throw "checksums.txt has $($entries.Count) entries but $($artifacts.Count) artifacts were built"
    }
    foreach ($entry in $entries) {
        if ($entry -notmatch '^([0-9a-f]{64})  (.+)$') {
            throw "malformed checksum line: $entry"
        }
        $expectedHash = $Matches[1]
        $fileName = $Matches[2]
        $filePath = Join-Path $outputRoot $fileName
        if (-not (Test-Path -LiteralPath $filePath)) {
            throw "checksums.txt references a missing file: $fileName"
        }
        $actualHash = (Get-FileHash -LiteralPath $filePath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actualHash -ne $expectedHash) {
            throw "checksum mismatch for $fileName"
        }
    }

    $binaryCount = @(Get-ChildItem -LiteralPath $outputRoot -Filter 'zmem-*' -File).Count
    if ($binaryCount -ne 6) {
        throw "expected 6 binaries, found $binaryCount"
    }

    $hostOS = (& go env GOHOSTOS | Out-String).Trim()
    $hostArch = (& go env GOHOSTARCH | Out-String).Trim()
    $hostExt = if ($hostOS -eq 'windows') { '.exe' } else { '' }
    $hostBinary = Join-Path $outputRoot "zmem-$hostOS-$hostArch$hostExt"
    if (Test-Path -LiteralPath $hostBinary) {
        $versionOutput = (& $hostBinary --version 2>&1 | Out-String).Trim()
        if ($LASTEXITCODE -ne 0) {
            throw "$hostBinary --version failed with exit code $LASTEXITCODE"
        }
        if ($versionOutput -notlike "*$Version*" -or
            $versionOutput -notlike "*commit $commit*" -or
            $versionOutput -notlike "*built $buildDate*") {
            throw "unexpected --version output: $versionOutput"
        }
        Write-Host "version check: $versionOutput"
    }

    Write-Host ''
    Write-Host "release artifacts in ${outputRoot}:"
    Get-ChildItem -LiteralPath $outputRoot -File |
        Sort-Object Name |
        ForEach-Object { Write-Host ("{0,10}  {1}" -f $_.Length, $_.Name) }
    Write-Host ''
    Write-Host 'checksums:'
    $entries | ForEach-Object { Write-Host $_ }

    if ($null -ne $firstCross) {
        Write-Host ''
        Write-Host "cross binary metadata ($([System.IO.Path]::GetFileName($firstCross))):"
        (& go version -m $firstCross | Out-String).Trim() | Write-Host
    }

    Write-Host ''
    Write-Host "release build complete: $Version ($commit, $buildDate)"
}
catch {
    Write-Host "release build failed: $($_.Exception.Message)" -ForegroundColor Red
    exit 1
}
finally {
    if ($null -eq $savedGoOS) { Remove-Item Env:GOOS -ErrorAction SilentlyContinue } else { $env:GOOS = $savedGoOS }
    if ($null -eq $savedGoArch) { Remove-Item Env:GOARCH -ErrorAction SilentlyContinue } else { $env:GOARCH = $savedGoArch }
    if ($null -eq $savedCgo) { Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue } else { $env:CGO_ENABLED = $savedCgo }
    Pop-Location
}
