#requires -Version 5.1
<#
.SYNOPSIS
    Runs every documented command marked with ```powershell verify.

.DESCRIPTION
    Builds cmd/zmem with CGO_ENABLED=0 into a temporary directory, prepends it to
    PATH, creates a temporary working directory, and sets ZMEM_HOME to a fresh
    temporary home. Every fenced block opened with ```powershell verify in
    README.md and docs/*.md is executed line by line in that isolated
    environment. Blank lines and lines starting with # are skipped. The first
    non-zero native exit or PowerShell error stops the run and reports the
    failing block, line, command, and output.

    Cleanup stops every temporary-home daemon, restores the environment and
    working directory, and removes the temporary trees. Exit 0 means every
    documented command passed.

.PARAMETER RepoRoot
    Repository root. Defaults to the parent of this script's directory.

.PARAMETER KeepTemp
    Keep the temporary build and work directories for inspection.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-docs.ps1
#>
[CmdletBinding()]
param(
    [string]$RepoRoot = '',
    [switch]$KeepTemp
)

$ErrorActionPreference = 'Stop'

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

if (-not $RepoRoot) {
    $RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
} else {
    $RepoRoot = (Resolve-Path -LiteralPath $RepoRoot).Path
}

function Get-RandomHex {
    param([int]$Bytes)
    $buffer = New-Object byte[] $Bytes
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $rng.GetBytes($buffer)
    } finally {
        $rng.Dispose()
    }
    return -join ($buffer | ForEach-Object { $_.ToString('x2') })
}

function Restore-EnvVar {
    param([string]$Name, [string]$Value)
    if ($null -eq $Value) {
        Remove-Item "Env:$Name" -ErrorAction SilentlyContinue
    } else {
        Set-Item "Env:$Name" $Value
    }
}

function Test-LoopbackHealth {
    param([string]$Addr)
    try {
        $response = Invoke-WebRequest -Uri ("http://" + $Addr + "/health") -UseBasicParsing -TimeoutSec 1
        return ($response.StatusCode -eq 200 -and $response.Content -match '"status"\s*:\s*"ok"')
    } catch {
        return $false
    }
}

$savedPath = $env:PATH
$savedZmemHome = $env:ZMEM_HOME
$savedMemoryHome = $env:MEMORY_HOME
$savedCgo = $env:CGO_ENABLED
$savedLocation = (Get-Location).Path

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('zmem-verify-docs-' + (Get-RandomHex 6))
$binDir = Join-Path $tempRoot 'bin'
$workDir = Join-Path $tempRoot 'work'
$zmemHome = Join-Path $tempRoot 'home'
$zmemExe = Join-Path $binDir 'zmem.exe'
New-Item -ItemType Directory -Force -Path $binDir, $workDir, $zmemHome | Out-Null

$blocks = New-Object System.Collections.ArrayList
$executedCommands = 0
$exitCode = 1

try {
    Push-Location $RepoRoot
    try {
        $env:CGO_ENABLED = '0'
        $buildOutput = (& go build -o $zmemExe ./cmd/zmem 2>&1 | Out-String).Trim()
        $buildExit = $LASTEXITCODE
    } finally {
        Pop-Location
    }
    if ($buildExit -ne 0 -or -not (Test-Path -LiteralPath $zmemExe)) {
        throw "go build ./cmd/zmem failed with exit $buildExit`: $buildOutput"
    }

    if (Test-LoopbackHealth '127.0.0.1:7717') {
        throw 'a memory daemon is already listening on 127.0.0.1:7717; stop it before running the docs verifier'
    }

    $env:PATH = "$binDir;$savedPath"
    $env:ZMEM_HOME = $zmemHome
    $env:MEMORY_HOME = $zmemHome
    Set-Location -LiteralPath $workDir

    $docsDir = Join-Path $RepoRoot 'docs'
    if (-not (Test-Path -LiteralPath $docsDir)) {
        throw "docs directory not found: $docsDir"
    }
    $docFiles = @((Join-Path $RepoRoot 'README.md'))
    $docFiles += @(Get-ChildItem -LiteralPath $docsDir -Filter '*.md' -File | Sort-Object Name | ForEach-Object { $_.FullName })

    foreach ($file in $docFiles) {
        if (-not (Test-Path -LiteralPath $file)) {
            throw "documented file not found: $file"
        }
        $relative = $file.Substring($RepoRoot.Length).TrimStart('\', '/') -replace '\\', '/'
        $lines = @(Get-Content -LiteralPath $file)
        $open = $false
        $commands = New-Object System.Collections.ArrayList
        $startLine = 0
        $blockNumber = 0
        for ($i = 0; $i -lt $lines.Count; $i++) {
            $line = $lines[$i]
            if (-not $open -and $line -match '^```powershell verify\s*$') {
                $open = $true
                $commands.Clear()
                $startLine = $i + 1
                continue
            }
            if ($open -and $line -match '^```\s*$') {
                $open = $false
                $blockNumber++
                $blocks.Add([pscustomobject]@{
                    Name      = "$relative block $blockNumber"
                    Commands  = @($commands)
                    StartLine = $startLine
                }) | Out-Null
                continue
            }
            if ($open) {
                $commands.Add($line) | Out-Null
            }
        }
        if ($open) {
            throw "unclosed ```powershell verify block in $relative starting at line $startLine"
        }
    }

    if ($blocks.Count -eq 0) {
        throw 'no ```powershell verify blocks found in README.md or docs/*.md'
    }

    $allCommands = ($blocks | ForEach-Object { $_.Commands -join "`n" }) -join "`n"
    $required = @(
        'init',
        'daemon start',
        'daemon status',
        'add',
        'search',
        'get',
        'list',
        'update',
        'delete',
        'export',
        'import',
        'reextract',
        'doctor',
        'prune',
        'mcp --stdio',
        'daemon stop'
    )
    foreach ($token in $required) {
        $pattern = '(?m)(^|\s)' + [regex]::Escape($token) + '(\s|$)'
        if ($allCommands -notmatch $pattern) {
            throw "verified blocks do not cover documented command: $token"
        }
    }

    Write-Host ("verified blocks: {0}" -f $blocks.Count)
    $listed = 0
    foreach ($block in $blocks) {
        $listed++
        $runnable = @($block.Commands | Where-Object {
            $trimmed = $_.Trim()
            $trimmed -and -not $trimmed.StartsWith('#')
        }).Count
        Write-Host ("  [{0}] {1} line {2}, {3} command(s)" -f $listed, $block.Name, $block.StartLine, $runnable)
    }

    $blockIndex = 0
    foreach ($block in $blocks) {
        $blockIndex++
        Write-Host ''
        Write-Host ("=== {0} ({1}/{2}) ===" -f $block.Name, $blockIndex, $blocks.Count)
        $lineNumber = $block.StartLine
        foreach ($commandLine in $block.Commands) {
            $lineNumber++
            $trimmed = $commandLine.Trim()
            if (-not $trimmed -or $trimmed.StartsWith('#')) {
                continue
            }

            Write-Host ("  > {0}" -f $trimmed)
            $global:LASTEXITCODE = 0
            $docOutput = $null
            try {
                $docOutput = Invoke-Expression $commandLine 2>&1
                $nativeCode = $LASTEXITCODE
            } catch {
                if ($null -ne $docOutput) {
                    foreach ($entry in @($docOutput)) {
                        $text = ($entry | Out-String).TrimEnd()
                        if ($text) { Write-Host ("    {0}" -f $text) }
                    }
                }
                Write-Host ("    FAILED: {0}" -f $_.Exception.Message) -ForegroundColor Red
                Write-Host ("failing command ({0} line {1}): {2}" -f $block.Name, $lineNumber, $trimmed) -ForegroundColor Red
                throw
            }

            if ($null -ne $docOutput) {
                foreach ($entry in @($docOutput)) {
                    $text = ($entry | Out-String).TrimEnd()
                    if ($text) { Write-Host ("    {0}" -f $text) }
                }
            }
            if ($nativeCode -ne 0) {
                Write-Host ("    FAILED: exit code {0}" -f $nativeCode) -ForegroundColor Red
                Write-Host ("failing command ({0} line {1}): {2}" -f $block.Name, $lineNumber, $trimmed) -ForegroundColor Red
                throw ("verified command failed with exit code {0}" -f $nativeCode)
            }
            $executedCommands++
        }
        Write-Host ("  PASS {0}" -f $block.Name) -ForegroundColor Green
    }

    Write-Host ''
    Write-Host ("all {0} verified blocks and {1} commands passed" -f $blocks.Count, $executedCommands) -ForegroundColor Green
    $exitCode = 0
} catch {
    Write-Host ''
    Write-Host ("verify-docs failed: {0}" -f $_.Exception.Message) -ForegroundColor Red
    $exitCode = 1
} finally {
    if (Test-Path -LiteralPath $workDir) {
        $homesToStop = @($zmemHome)
        $homesToStop += @(Get-ChildItem -LiteralPath $workDir -Directory -ErrorAction SilentlyContinue |
            Where-Object { Test-Path -LiteralPath (Join-Path $_.FullName 'runtime.json') } |
            ForEach-Object { $_.FullName })
        foreach ($homePath in ($homesToStop | Select-Object -Unique)) {
            if (Test-Path -LiteralPath $zmemExe) {
                try {
                    $null = (& $zmemExe --home $homePath daemon stop 2>&1 | Out-String)
                } catch {
                }
            }
        }
    }

    Set-Location -LiteralPath $savedLocation
    Restore-EnvVar -Name 'PATH' -Value $savedPath
    Restore-EnvVar -Name 'ZMEM_HOME' -Value $savedZmemHome
    Restore-EnvVar -Name 'MEMORY_HOME' -Value $savedMemoryHome
    Restore-EnvVar -Name 'CGO_ENABLED' -Value $savedCgo

    if ($KeepTemp) {
        Write-Host ("kept temp: {0}" -f $tempRoot)
    } elseif (Test-Path -LiteralPath $tempRoot) {
        for ($attempt = 0; $attempt -lt 20; $attempt++) {
            try {
                Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction Stop
                break
            } catch {
                Start-Sleep -Milliseconds 200
            }
        }
    }
}

exit $exitCode
