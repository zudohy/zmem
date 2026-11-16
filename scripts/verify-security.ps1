#requires -Version 5.1
<#
.SYNOPSIS
    Runs the zmem security audit gates.

.DESCRIPTION
    Verifies the exact dependency allowlist (read-only), the security test
    package, token binding, redaction, context fencing, an offline CLI flow in a
    temporary ZMEM_HOME, a .mem secret scan, and the repository Go gates.

    deps.allow is only read. The script never regenerates or rewrites it. A
    mismatch fails with a line diff. Temporary homes, exports, and any daemon
    started against them are cleaned up before the script exits.

.PARAMETER RepoRoot
    Repository root. Defaults to the parent of this script's directory.

.PARAMETER KeepTemp
    Keep the temporary build, home, and export directories for inspection.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-security.ps1
#>
[CmdletBinding()]
param(
    [string]$RepoRoot = '',
    [switch]$KeepTemp
)

$ErrorActionPreference = 'Stop'

$pathCandidates = @(
    'C:\Program Files\Go\bin',
    (Join-Path $env:LOCALAPPDATA 'Programs\Go\bin')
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

$go = Get-Command go -ErrorAction SilentlyContinue
if ($null -eq $go) {
    throw 'go executable not found; install Go 1.25+ and put it on PATH'
}
$script:GoExe = $go.Source
$script:GofmtExe = Join-Path (Split-Path $script:GoExe) 'gofmt.exe'
if (-not (Test-Path -LiteralPath $script:GofmtExe)) {
    throw "gofmt executable not found beside $script:GoExe"
}

$script:TempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('zmem-security-' + [guid]::NewGuid().ToString('N'))
$script:MemoryHome = Join-Path $script:TempRoot 'home'
$script:ExportPath = Join-Path $script:TempRoot 'audit.mem'
$script:ZmemExe = Join-Path $script:TempRoot 'zmem.exe'
$script:Checks = New-Object System.Collections.Generic.List[string]
$script:SavedEnv = @{}

function Save-EnvVar {
    param([string]$Name)
    $script:SavedEnv[$Name] = [Environment]::GetEnvironmentVariable($Name, 'Process')
}

function Restore-EnvVar {
    param([string]$Name)
    $value = $script:SavedEnv[$Name]
    if ($null -eq $value) {
        Remove-Item "Env:$Name" -ErrorAction SilentlyContinue
    } else {
        Set-Item "Env:$Name" $value
    }
}

function Invoke-Go {
    param([string[]]$GoArgs, [string]$Label)
    Write-Host "==> go $($GoArgs -join ' ')"
    & $script:GoExe @GoArgs
    if ($LASTEXITCODE -ne 0) {
        throw "$Label failed (exit $LASTEXITCODE)"
    }
    $script:Checks.Add($Label)
}

function Invoke-Mem {
    param([string[]]$MemArgs)
    $output = & $script:ZmemExe @MemArgs 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "zmem $($MemArgs -join ' ') failed (exit $LASTEXITCODE): $($output -join ' ')"
    }
    return $output
}

function Get-NormalizedModuleGraph {
    $raw = & $script:GoExe list -m all 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "go list -m all failed (exit $LASTEXITCODE): $($raw -join ' ')"
    }
    $lines = New-Object System.Collections.Generic.List[string]
    foreach ($line in $raw) {
        $trimmed = ([string]$line).Trim()
        if (-not $trimmed) { continue }
        $fields = $trimmed -split '\s+'
        if ($fields.Count -ge 2) {
            $lines.Add($fields[0] + '@' + $fields[1])
        } else {
            $lines.Add($fields[0])
        }
    }
    return ,$lines.ToArray()
}

function Compare-Allowlist {
    Write-Host '==> deps.allow vs go list -m all'
    $allowPath = Join-Path $RepoRoot 'deps.allow'
    if (-not (Test-Path -LiteralPath $allowPath)) {
        throw "missing $allowPath"
    }
    $allowBytes = [System.IO.File]::ReadAllBytes($allowPath)
    foreach ($byte in $allowBytes) {
        if ($byte -eq 13) { throw 'deps.allow contains CR bytes; it must use LF endings' }
    }
    $allowText = [System.Text.Encoding]::UTF8.GetString($allowBytes)
    if (-not $allowText.EndsWith("`n")) {
        throw 'deps.allow must end with a newline'
    }
    $expected = $allowText.Substring(0, $allowText.Length - 1) -split "`n"
    $actual = Get-NormalizedModuleGraph

    if (($expected -join "`n") -ne ($actual -join "`n")) {
        $limit = [Math]::Max($expected.Count, $actual.Count)
        $differences = 0
        $report = New-Object System.Collections.Generic.List[string]
        for ($i = 0; $i -lt $limit; $i++) {
            $want = ''
            $got = ''
            if ($i -lt $expected.Count) { $want = $expected[$i] }
            if ($i -lt $actual.Count) { $got = $actual[$i] }
            if ($want -eq $got) { continue }
            $report.Add("line $($i + 1): deps.allow=$want go list=$got")
            $differences++
            if ($differences -ge 10) {
                $report.Add('... more differences omitted')
                break
            }
        }
        throw ("deps.allow does not match go list -m all`n" + ($report -join "`n"))
    }
    $script:Checks.Add("deps.allow exact ($($expected.Count) lines)")
}

function Test-ArchiveSecretScan {
    Write-Host '==> scan exported .mem for raw secrets'
    if (-not (Test-Path -LiteralPath $script:ExportPath)) {
        throw "export not found: $($script:ExportPath)"
    }
    $bytes = [System.IO.File]::ReadAllBytes($script:ExportPath)
    $latin = [System.Text.Encoding]::GetEncoding(28591).GetString($bytes)
    $rawSecrets = @(
        'AKIAIOSFODNN7EXAMPLE',
        'sk-proj-AbCdEf0123456789GhIjKlMnOpQrStUv',
        'ghp_1234567890abcdefghijklmnopqrstuvwxyz'
    )
    foreach ($secret in $rawSecrets) {
        if ($latin.Contains($secret)) {
            throw "exported .mem contains a raw secret (length $($secret.Length))"
        }
    }
    if (-not $latin.Contains('[REDACTED:aws_access_key]')) {
        throw 'exported .mem does not contain the expected redaction marker'
    }
    $script:Checks.Add('exported .mem secret scan clean')
}

function Invoke-OfflineCLIFlow {
    Write-Host '==> offline CLI flow in a temporary ZMEM_HOME'
    Save-EnvVar 'HTTP_PROXY'
    Save-EnvVar 'HTTPS_PROXY'
    Save-EnvVar 'ALL_PROXY'
    Save-EnvVar 'NO_PROXY'
    Save-EnvVar 'no_proxy'
    Save-EnvVar 'ZMEM_HOME'

    $env:HTTP_PROXY = 'http://127.0.0.1:1'
    $env:HTTPS_PROXY = 'http://127.0.0.1:1'
    $env:ALL_PROXY = 'http://127.0.0.1:1'
    $env:NO_PROXY = '127.0.0.1,localhost'
    $env:no_proxy = '127.0.0.1,localhost'
    $env:ZMEM_HOME = $script:MemoryHome

    try {
        $init = Invoke-Mem @('--home', $script:MemoryHome, 'init')
        Write-Host ($init -join "`n")

        $add = Invoke-Mem @('--home', $script:MemoryHome, 'add', 'Alice prefers the cobalt lantern for offline work', '--json')
        $created = ($add -join "`n") | ConvertFrom-Json
        if (-not $created.atoms -or $created.atoms.Count -lt 1) {
            throw "zmem add did not create an atom: $($add -join ' ')"
        }

        $secretAdd = Invoke-Mem @('--home', $script:MemoryHome, 'add', 'Deploy key AKIAIOSFODNN7EXAMPLE for the audit fixture', '--json')
        $secretDoc = ($secretAdd -join "`n") | ConvertFrom-Json
        if (-not $secretDoc.source_event_id) {
            throw "zmem add did not create a source event: $($secretAdd -join ' ')"
        }

        $search = Invoke-Mem @('--home', $script:MemoryHome, 'search', 'cobalt', '--json')
        $searchDoc = ($search -join "`n") | ConvertFrom-Json
        if (-not $searchDoc.hits -or $searchDoc.hits.Count -lt 1) {
            throw "zmem search returned no hits: $($search -join ' ')"
        }

        $export = Invoke-Mem @('--home', $script:MemoryHome, 'export', $script:ExportPath, '--json')
        Write-Host ($export -join "`n")

        $doctorHuman = (Invoke-Mem @('--home', $script:MemoryHome, 'doctor')) -join "`n"
        Write-Host $doctorHuman
        if ($doctorHuman -notmatch 'plaintext') {
            throw 'zmem doctor human output does not mention plaintext'
        }
        $doctorJSONRaw = Invoke-Mem @('--home', $script:MemoryHome, 'doctor', '--json')
        $doctorJSON = ($doctorJSONRaw -join "`n") | ConvertFrom-Json
        if ($doctorJSON.warning -notmatch 'plaintext') {
            throw 'zmem doctor --json warning is missing plaintext'
        }
        if ($doctorJSON.encryption_at_rest -ne $false) {
            throw 'zmem doctor --json encryption_at_rest is not false'
        }
        $script:Checks.Add('offline init/add/search/export/doctor')
    } finally {
        Restore-EnvVar 'HTTP_PROXY'
        Restore-EnvVar 'HTTPS_PROXY'
        Restore-EnvVar 'ALL_PROXY'
        Restore-EnvVar 'NO_PROXY'
        Restore-EnvVar 'no_proxy'
        Restore-EnvVar 'ZMEM_HOME'
    }
}

try {
    Push-Location -LiteralPath $RepoRoot
    try {
        New-Item -ItemType Directory -Path $script:TempRoot -Force | Out-Null

        Compare-Allowlist

        Invoke-Go @('test', './internal/security', '-count=1') 'security tests'
        Invoke-Go @('test', './internal/daemon', '-run', 'TestSharingAttribution', '-count=1') 'agent token binding'
        Invoke-Go @('test', './internal/pipeline', '-run', 'TestAdmissionRedactionIdempotency', '-count=1') 'redaction pipeline'
        Invoke-Go @('test', './internal/retrieval', '-run', 'TestContextAssembly', '-count=1') 'context fencing'

        Write-Host '==> build mem'
        & $script:GoExe build -o $script:ZmemExe ./cmd/zmem
        if ($LASTEXITCODE -ne 0) {
            throw "build zmem failed (exit $LASTEXITCODE)"
        }
        $env:PATH = "$($script:TempRoot);$env:PATH"
        $script:Checks.Add('build zmem')

        Invoke-OfflineCLIFlow
        Test-ArchiveSecretScan

        Invoke-Go @('build', './...') 'go build ./...'
        Invoke-Go @('vet', './...') 'go vet ./...'

        Write-Host '==> gofmt -l .'
        $unformatted = & $script:GofmtExe -l . 2>&1
        if ($LASTEXITCODE -ne 0) {
            throw "gofmt -l . failed (exit $LASTEXITCODE)"
        }
        if ($unformatted) {
            throw "gofmt -l . reported unformatted files: $($unformatted -join ', ')"
        }
        $script:Checks.Add('gofmt -l . clean')

        Write-Host ''
        Write-Host 'PASS security audit'
        foreach ($check in $script:Checks) {
            Write-Host "  - $check"
        }
    } finally {
        Pop-Location
    }
} finally {
    if (Test-Path -LiteralPath $script:MemoryHome) {
        try {
            & $script:ZmemExe --home $script:MemoryHome daemon stop *> $null
        } catch {
        }
    }
    if (-not $KeepTemp -and (Test-Path -LiteralPath $script:TempRoot)) {
        try {
            Remove-Item -LiteralPath $script:TempRoot -Recurse -Force -ErrorAction SilentlyContinue
        } catch {
        }
    } elseif (Test-Path -LiteralPath $script:TempRoot) {
        Write-Host "kept temp tree: $($script:TempRoot)"
    }
}
