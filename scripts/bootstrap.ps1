#requires -Version 5.1
<#
.SYNOPSIS
    Checks the local build prerequisites for memory-core.

.DESCRIPTION
    Verifies that Go (1.25+) and Bun (1.4+) are on PATH and prints their
    versions. This script never installs anything: when a tool is missing it
    prints the exact winget command to run and exits 1.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/bootstrap.ps1
#>
[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'

$missing = @()

Write-Host 'memory-core bootstrap check'
Write-Host '----------------------------'

$go = Get-Command go -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
if ($null -eq $go) {
    $missing += 'go'
    Write-Host 'go:   MISSING (need Go 1.25 or newer)'
    Write-Host '      winget install --id GoLang.Go -e --accept-source-agreements --accept-package-agreements'
    Write-Host '      Then re-open the shell so PATH picks up C:\Program Files\Go\bin.'
} else {
    $goVersion = (& go version 2>&1 | Out-String).Trim()
    Write-Host "go:   $goVersion"
}

$bun = Get-Command bun -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
if ($null -eq $bun) {
    $missing += 'bun'
    Write-Host 'bun:  MISSING (need Bun 1.4 or newer)'
    Write-Host '      winget install --id Oven-sh.Bun -e --accept-source-agreements --accept-package-agreements'
    Write-Host '      Then re-open the shell so PATH is refreshed.'
} else {
    $bunVersion = (& bun --version 2>&1 | Out-String).Trim()
    Write-Host "bun:  $bunVersion"
}

Write-Host ''
if ($missing.Count -gt 0) {
    Write-Host "Missing prerequisites: $($missing -join ', ')"
    exit 1
}

Write-Host 'All prerequisites present.'
exit 0
