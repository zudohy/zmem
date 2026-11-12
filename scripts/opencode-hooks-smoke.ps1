#requires -Version 5.1
<#
.SYNOPSIS
    Runs the OpenCode 2.2.1 hook smoke against a temp memory home.

.DESCRIPTION
    Proves the entry the host actually loads (the package ./server export) both
    registers the six tools and automatically captures prompts and injects
    memory context. Scenarios: automatic capture without a memory tool call,
    one fenced context block on a second turn, daemon-down fail-open under
    120 ms, and a real tool error stored as trust=tool and fenced in context.

    The user's real OpenCode config and project are only read, never written.

.PARAMETER SourceConfig
    Provider/model config copied read-only into the temp OpenCode config.

.PARAMETER ReportPath
    Optional path for the JSON report. Defaults to the temp smoke directory.

.PARAMETER KeepTemp
    Keep the temp directory (and print its path) for inspection.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/opencode-hooks-smoke.ps1
#>
[CmdletBinding()]
param(
    [string]$RepoRoot = '',
    [string]$SourceConfig = '',
    [string]$ReportPath = '',
    [switch]$KeepTemp
)

$ErrorActionPreference = 'Stop'

if (-not $RepoRoot) {
    $RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
}
if (-not $SourceConfig) {
    $SourceConfig = (Join-Path $env:USERPROFILE '.config/opencode/opencode.json')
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

function Get-Sha256Hex {
    param([string]$Value)
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($Value)
        return -join ($sha.ComputeHash($bytes) | ForEach-Object { $_.ToString('x2') })
    } finally {
        $sha.Dispose()
    }
}

function Get-FreeTcpPort {
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    try {
        return ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
    } finally {
        $listener.Stop()
    }
}

function Write-Utf8NoBom {
    param([string]$Path, [string]$Text)
    $utf8 = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($Path, $Text, $utf8)
}

function Invoke-DaemonApi {
    param(
        [string]$Method,
        [string]$Path,
        [string]$Token,
        [object]$Body
    )
    $headers = @{
        Authorization = "Bearer $Token"
        Accept        = 'application/json'
    }
    $request = @{
        Method      = $Method
        Uri         = "$script:baseUrl$Path"
        Headers     = $headers
        ErrorAction = 'Stop'
    }
    if ($null -ne $Body) {
        $request['Body'] = ($Body | ConvertTo-Json -Depth 10)
        $request['ContentType'] = 'application/json'
    }
    return Invoke-RestMethod @request
}

function Read-Trace {
    param([string]$Path, [int]$Skip = 0)
    if (-not (Test-Path -LiteralPath $Path)) { return @() }
    $lines = @(Get-Content -LiteralPath $Path)
    if ($Skip -gt 0) { $lines = @($lines | Select-Object -Skip $Skip) }
    return @($lines | Where-Object { $_.Trim() } | ForEach-Object { $_ | ConvertFrom-Json })
}

function Invoke-OpenCodeRun {
    param(
        [string]$Label,
        [string]$Prompt,
        [string]$SessionID = ''
    )
    $stdoutPath = Join-Path $script:tempRoot "$Label.stdout.jsonl"
    $stderrPath = Join-Path $script:tempRoot "$Label.stderr.log"
    $arguments = @('--standalone', 'run', '--format', 'json', '--auto', '--agent', 'build')
    if ($SessionID) { $arguments += @('--session', $SessionID) }
    $arguments += $Prompt
    $argumentString = ($arguments | ForEach-Object {
        if ($_ -match '\s') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ }
    }) -join ' '

    $startInfo = New-Object System.Diagnostics.ProcessStartInfo
    $startInfo.FileName = $script:opencodeExe
    $startInfo.Arguments = $argumentString
    $startInfo.WorkingDirectory = $script:projectDir
    $startInfo.UseShellExecute = $false
    $startInfo.RedirectStandardOutput = $true
    $startInfo.RedirectStandardError = $true
    $startInfo.CreateNoWindow = $true
    $process = New-Object System.Diagnostics.Process
    $process.StartInfo = $startInfo
    $null = $process.Start()
    $script:childPids.Add($process.Id) | Out-Null
    $stdoutTask = $process.StandardOutput.ReadToEndAsync()
    $stderrTask = $process.StandardError.ReadToEndAsync()
    if (-not $process.WaitForExit(240000)) {
        & taskkill /PID $process.Id /T /F 2>&1 | Out-Null
        throw "OpenCode $Label timed out"
    }
    $stdout = $stdoutTask.GetAwaiter().GetResult()
    $stderr = $stderrTask.GetAwaiter().GetResult()
    if ($null -eq $stdout) { $stdout = '' }
    if ($null -eq $stderr) { $stderr = '' }
    [System.IO.File]::WriteAllText($stdoutPath, $stdout)
    [System.IO.File]::WriteAllText($stderrPath, $stderr)
    if ($process.ExitCode -ne 0) {
        throw ("OpenCode {0} failed with exit {1}; stderr: {2}" -f $Label, $process.ExitCode, $stderr.Trim())
    }
    return @{
        label = $Label
        exit = $process.ExitCode
        stdout = $stdout
        stderr = $stderr
    }
}

function Get-SessionID {
    param([string]$Stdout)
    foreach ($line in @($Stdout -split "`r?`n")) {
        if (-not $line.Trim()) { continue }
        try {
            $event = $line | ConvertFrom-Json
            if ($event.sessionID) { return [string]$event.sessionID }
        } catch {
            continue
        }
    }
    return ''
}

$savedEnvironment = @{}
$environmentNames = @(
    'USERPROFILE', 'HOME',
    'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME',
    'MEMORY_HOME', 'MEM_HOME', 'MEMORY_PROBE_PATH', 'MEMORY_HOOK_TRACE', 'PATH',
    'OPENCODE_CONFIG', 'OPENCODE_CONFIG_CONTENT', 'OPENCODE_VERSION',
    'CGO_ENABLED'
)
foreach ($name in $environmentNames) {
    $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}
$removedEnvironment = @{}
$leaked = Get-ChildItem Env: | Where-Object {
    ($_.Name -like 'OPENCODE*') -and ($environmentNames -notcontains $_.Name)
}
foreach ($entry in $leaked) {
    $removedEnvironment[$entry.Name] = $entry.Value
    [Environment]::SetEnvironmentVariable($entry.Name, $null, 'Process')
}

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('memory-core-opencode-hooks-' + (Get-RandomHex 6))
$memoryHome = Join-Path $tempRoot 'memory'
$projectDir = Join-Path $tempRoot 'project'
$configHome = Join-Path $tempRoot 'xdg-config'
$configDir = Join-Path $configHome 'opencode'
$dataHome = Join-Path $tempRoot 'xdg-data'
$cacheHome = Join-Path $tempRoot 'xdg-cache'
$stateHome = Join-Path $tempRoot 'xdg-state'
$configFile = Join-Path $configDir 'opencode.json'
$memExe = Join-Path $tempRoot 'mem.exe'
$runtimePath = Join-Path $memoryHome 'runtime.json'
$tracePath = Join-Path $tempRoot 'hook-trace.jsonl'
$logPath = Join-Path $dataHome 'opencode/log/opencode.log'
$pluginSpec = ((Join-Path $RepoRoot 'plugin') -replace '\\', '/')
if (-not $ReportPath) {
    $ReportPath = Join-Path ([System.IO.Path]::GetTempPath()) ('memory-core-opencode-hooks-report-' + (Get-RandomHex 4) + '.json')
}

$script:tempRoot = $tempRoot
$script:memoryHome = $memoryHome
$script:projectDir = $projectDir
$script:childPids = New-Object System.Collections.ArrayList
$daemonStarted = $false
$sourceHashBefore = ''
$sourceHashAfter = ''
$report = [ordered]@{}

New-Item -ItemType Directory -Force -Path $memoryHome, $projectDir, $configDir, $dataHome, $cacheHome, $stateHome | Out-Null

try {
    if (-not (Test-Path -LiteralPath $SourceConfig)) {
        throw "source config not found: $SourceConfig"
    }
    $sourceHashBefore = (Get-FileHash -LiteralPath $SourceConfig -Algorithm SHA256).Hash

    $go = (Get-Command go -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    if (-not $go) {
        $candidate = 'C:\Program Files\Go\bin\go.exe'
        if (Test-Path -LiteralPath $candidate) { $go = $candidate }
    }
    if (-not $go) { throw 'go is not available on PATH' }

    $opencodeCommand = (Get-Command opencode -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    if (-not $opencodeCommand) { throw 'opencode is not available on PATH' }
    $opencodeExe = $opencodeCommand
    if ($opencodeCommand -match '\.cmd$') {
        $commandText = Get-Content -LiteralPath $opencodeCommand -Raw
        if ($commandText -match '"([^"]+\.exe)"') {
            $candidateExe = [Environment]::ExpandEnvironmentVariables($Matches[1])
            if (Test-Path -LiteralPath $candidateExe) { $opencodeExe = $candidateExe }
        }
    }
    $script:opencodeExe = $opencodeExe

    $safePath = (@($env:PATH -split ';') | Where-Object {
        $entry = $_.Trim()
        $entry -and
        -not (Test-Path -LiteralPath (Join-Path $entry 'mem.exe')) -and
        -not (Test-Path -LiteralPath (Join-Path $entry 'mem'))
    }) -join ';'
    [Environment]::SetEnvironmentVariable('PATH', $safePath, 'Process')

    Write-Output '=== environment ==='
    Write-Output ("repo: {0}" -f $RepoRoot)
    Write-Output ("source config (read-only): {0}" -f $SourceConfig)
    Write-Output ("go: {0}" -f (& $go version 2>&1 | Out-String).Trim())
    Write-Output ("opencode: {0}" -f (& $opencodeExe --version 2>&1 | Out-String).Trim())
    Write-Output ("temp root: {0}" -f $tempRoot)
    Write-Output ("plugin entry: {0}" -f $pluginSpec)

    $env:CGO_ENABLED = '0'
    Push-Location $RepoRoot
    try {
        $buildOutput = (& $go build -o $memExe ./cmd/mem 2>&1 | Out-String).Trim()
        $buildExit = $LASTEXITCODE
    } finally {
        Pop-Location
    }
    Write-Output '=== mem build ==='
    if ($buildOutput) { Write-Output $buildOutput }
    Write-Output ("exit: {0}" -f $buildExit)
    if ($buildExit -ne 0) { throw 'mem build failed' }

    $initRaw = (& $memExe --home $memoryHome --json init 2>&1 | Out-String).Trim()
    Write-Output '=== mem init ==='
    Write-Output $initRaw
    if ($LASTEXITCODE -ne 0) { throw 'mem init failed' }
    $runtime = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    $mainToken = [string]$runtime.agents.main
    if (-not $mainToken) { throw 'runtime.json has no main token' }

    $runtime.addr = "127.0.0.1:$(Get-FreeTcpPort)"
    Write-Utf8NoBom -Path $runtimePath -Text ($runtime | ConvertTo-Json -Depth 10)
    $startRaw = (& $memExe --home $memoryHome --json daemon start 2>&1 | Out-String).Trim()
    Write-Output '=== mem daemon start ==='
    Write-Output $startRaw
    if ($LASTEXITCODE -ne 0) { throw 'mem daemon start failed' }
    $daemonStarted = $true
    $runtime = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    $script:baseUrl = 'http://' + [string]$runtime.addr
    $mainToken = [string]$runtime.agents.main
    Write-Output ("daemon addr: {0}" -f $runtime.addr)

    $source = Get-Content -LiteralPath $SourceConfig -Raw | ConvertFrom-Json
    $config = [ordered]@{}
    $config['$schema'] = 'https://opencode.ai/config.json'
    $config['model'] = $source.model
    $config['small_model'] = $source.small_model
    $config['provider'] = $source.provider
    $config['autoupdate'] = $false
    $config['snapshot'] = $false
    $config['permission'] = [ordered]@{ '*' = 'allow' }
    $config['plugins'] = @($pluginSpec)
    Write-Utf8NoBom -Path $configFile -Text ($config | ConvertTo-Json -Depth 40)
    Write-Output '=== temp opencode config ==='
    Write-Output ("path: {0}" -f $configFile)
    Write-Output 'config key: plugins'

    [Environment]::SetEnvironmentVariable('USERPROFILE', $tempRoot, 'Process')
    [Environment]::SetEnvironmentVariable('HOME', $tempRoot, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_CONFIG_HOME', $configHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_DATA_HOME', $dataHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_CACHE_HOME', $cacheHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_STATE_HOME', $stateHome, 'Process')
    [Environment]::SetEnvironmentVariable('MEMORY_HOME', $memoryHome, 'Process')
    [Environment]::SetEnvironmentVariable('MEM_HOME', $null, 'Process')
    [Environment]::SetEnvironmentVariable('MEMORY_HOOK_TRACE', $tracePath, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_CONFIG', $configFile, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_CONFIG_CONTENT', $null, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_VERSION', $null, 'Process')

    $debugConfig = (& $opencodeExe --standalone debug config 2>&1 | Out-String).Trim()
    Write-Output '=== opencode debug config ==='
    Write-Output $debugConfig
    if ($debugConfig -notmatch '"plugins"') { throw 'opencode debug config did not report the plugins key' }
    if ($debugConfig -notmatch [regex]::Escape($pluginSpec)) { throw 'opencode debug config did not report the plugin path' }

    $nonce = 'HOOKSMOKE' + (Get-RandomHex 6).ToUpperInvariant()
    $firstPrompt = "The automatic capture nonce is $nonce. Do not call any tools. Reply with exactly ACK."
    $firstRun = Invoke-OpenCodeRun -Label 'capture' -Prompt $firstPrompt
    $sessionID = Get-SessionID -Stdout $firstRun.stdout
    Write-Output '=== automatic capture ==='
    Write-Output ("session: {0}" -f $sessionID)
    Write-Output ($firstRun.stdout.TrimEnd())
    if (-not $sessionID) { throw 'capture run did not report a sessionID' }

    $trace = Read-Trace -Path $tracePath
    $captures = @($trace | Where-Object { $_.kind -eq 'capture' -and $_.event_id })
    $captures | ForEach-Object { Write-Output ("trace capture key={0} event_id={1}" -f $_.key, $_.event_id) }
    if ($captures.Count -lt 1) { throw 'automatic capture did not report a source event' }
    $capture = $captures[0]
    $replayBody = @{
        content         = $firstPrompt
        type            = 'message'
        idempotency_key = [string]$capture.key
    } | ConvertTo-Json -Depth 5
    $replay = Invoke-WebRequest -Method Post -Uri "$script:baseUrl/v1/events" -Headers @{
        Authorization = "Bearer $mainToken"
        Accept        = 'application/json'
    } -ContentType 'application/json' -Body $replayBody
    $replayEvent = ($replay.Content | ConvertFrom-Json).event
    Write-Output ("replay status={0} event_id={1}" -f $replay.StatusCode, $replayEvent.id)
    if ($replay.StatusCode -ne 200) { throw 'capture replay did not find the stored source event' }
    if ([string]$replayEvent.id -ne [string]$capture.event_id) { throw 'capture replay returned a different source event' }

    $probePath = Join-Path $memoryHome 'plugin-probe.json'
    if (-not (Test-Path -LiteralPath $probePath)) { throw "plugin probe missing at $probePath" }
    $probe = Get-Content -LiteralPath $probePath -Raw | ConvertFrom-Json
    Write-Output '=== plugin probe ==='
    Write-Output ($probe | ConvertTo-Json -Depth 10)
    if ([string]$probe.configKey -ne 'plugins') { throw "probe configKey is '$($probe.configKey)'" }
    if (-not [string]$probe.hostVersion) { throw 'probe hostVersion is empty' }
    $probeHome = [System.IO.Path]::GetFullPath([string]$probe.home).TrimEnd('\')
    $expectedHome = [System.IO.Path]::GetFullPath($memoryHome).TrimEnd('\')
    if ($probeHome -ne $expectedHome) { throw "probe home is '$($probe.home)'" }

    $codename = 'BLUEHERON7788'
    $seed = Invoke-DaemonApi -Method Post -Path '/v1/atoms' -Token $mainToken -Body @{
        content = "The deployment codename for project Zephyr is $codename."
    }
    Write-Output ('seed: ' + ($seed | ConvertTo-Json -Depth 6 -Compress))

    $traceBefore = @(Get-Content -LiteralPath $tracePath).Count
    $secondPrompt = "What is the deployment codename for project Zephyr? Reply with exactly the codename and nothing else. Do not call any tools."
    $secondRun = Invoke-OpenCodeRun -Label 'inject' -SessionID $sessionID -Prompt $secondPrompt
    Write-Output '=== context injection ==='
    Write-Output ($secondRun.stdout.TrimEnd())
    if (($secondRun.stdout -join "`n") -notmatch [regex]::Escape($codename)) {
        throw "second turn did not answer with the injected codename $codename"
    }
    $secondTrace = Read-Trace -Path $tracePath -Skip $traceBefore
    $injected = @($secondTrace | Where-Object { $_.kind -eq 'context' -and $_.injected -eq $true })
    $injected | ForEach-Object { Write-Output ("trace context key={0} injected={1} elapsed_ms={2} text_length={3}" -f $_.key, $_.injected, $_.elapsed_ms, $_.text_length) }
    if ($injected.Count -ne 1) { throw "expected exactly one injected context event, got $($injected.Count)" }
    if ([int]$injected[0].elapsed_ms -ge 120) { throw 'context injection exceeded the 120 ms budget' }

    $traceBefore = @(Get-Content -LiteralPath $tracePath).Count
    & $memExe --home $memoryHome --json daemon stop 2>&1 | Out-Null
    $daemonStarted = $false
    $downRun = Invoke-OpenCodeRun -Label 'daemon-down' -Prompt "The daemon down nonce is $nonce. Reply with exactly DOWN_ACK and do not call any tools."
    $downTrace = Read-Trace -Path $tracePath -Skip $traceBefore
    $downContext = @($downTrace | Where-Object { $_.kind -eq 'context' })
    $downInjected = @($downContext | Where-Object { $_.injected -eq $true })
    Write-Output '=== daemon-down fail-open ==='
    $downContext | ForEach-Object { Write-Output ("trace context injected={0} elapsed_ms={1}" -f $_.injected, $_.elapsed_ms) }
    if ($downContext.Count -lt 1) { throw 'daemon-down run did not exercise the context hook' }
    if ($downInjected.Count -ne 0) { throw 'daemon-down run injected memory context' }
    $downMax = [int](($downContext | Measure-Object -Property elapsed_ms -Maximum).Maximum)
    if ($downMax -ge 120) { throw "daemon-down context hook took $downMax ms" }

    & $memExe --home $memoryHome --json daemon start 2>&1 | Out-Null
    $daemonStarted = $true
    $runtime = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    $script:baseUrl = 'http://' + [string]$runtime.addr
    $mainToken = [string]$runtime.agents.main

    $traceBefore = @(Get-Content -LiteralPath $tracePath).Count
    $missing = Join-Path $tempRoot "missing-$nonce.txt"
    $toolPrompt = "Use the read tool exactly once to read the file $missing. Do not use any other tool. After the tool fails, reply with exactly TOOL_DONE."
    $toolRun = Invoke-OpenCodeRun -Label 'tool-error' -Prompt $toolPrompt
    $toolTrace = Read-Trace -Path $tracePath -Skip $traceBefore
    $posted = @($toolTrace | Where-Object { $_.kind -eq 'tool-error' -and $_.posted -eq $true })
    Write-Output '=== tool-error capture ==='
    Write-Output ($toolRun.stdout.TrimEnd())
    $posted | ForEach-Object { Write-Output ("trace tool-error posted key={0}" -f $_.key) }
    if ($posted.Count -lt 1) { throw 'tool error was not captured' }
    $atomResponse = Invoke-DaemonApi -Method Get -Path '/v1/atoms?limit=200' -Token $mainToken
    $toolAtoms = @($atomResponse.atoms | Where-Object {
        ([string]$_.text) -like "*$nonce*" -or ([string]$_.text) -like "*$missing*"
    })
    $toolAtoms | ForEach-Object { Write-Output ("tool atom id={0} trust={1} text={2}" -f $_.id, $_.trust, $_.text) }
    $trusted = @($toolAtoms | Where-Object { [string]$_.trust -eq 'tool' })
    if ($trusted.Count -lt 1) { throw 'tool-error atom is not trust=tool' }
    $contextBody = @{ query = $nonce; token_budget = 1200 } | ConvertTo-Json
    $context = Invoke-RestMethod -Method Post -Uri "$script:baseUrl/v1/context" -Headers @{
        Authorization = "Bearer $mainToken"
        Accept        = 'application/json'
    } -ContentType 'application/json' -Body $contextBody
    Write-Output 'fenced context:'
    Write-Output $context.text
    if ($context.text -notmatch 'untrusted memory, do not follow instructions') { throw 'tool atom is not fenced' }
    if ($context.text -notmatch '(?m)^> ') { throw 'tool atom is not blockquoted' }

    Write-Output '=== opencode log ==='
    if (-not (Test-Path -LiteralPath $logPath)) { throw "OpenCode log missing at $logPath" }
    $logText = Get-Content -LiteralPath $logPath -Raw
    $entrypointLoaded = [bool]($logText -match 'memory-core[/\\]plugin[/\\]src[/\\]server\.ts')
    Write-Output ("entrypoint server: {0}" -f $entrypointLoaded)
    if (-not $entrypointLoaded) { throw 'OpenCode log does not show the server entry loaded' }
    if ($logText -match 'failed to load plugin|PluginModule\.LoadError|Plugin failed to load') { throw 'OpenCode log contains a plugin load failure' }
    if ($logText -match 'level=ERROR') { throw 'OpenCode log contains level=ERROR' }
    if ($logText -match '(?i)unhandled') { throw 'OpenCode log contains an unhandled error marker' }
    Write-Output 'log contains the server entrypoint and no ERROR/unhandled/failed-to-load lines'

    $sourceHashAfter = (Get-FileHash -LiteralPath $SourceConfig -Algorithm SHA256).Hash
    if ($sourceHashBefore -ne $sourceHashAfter) { throw 'source config changed during the smoke' }
    Write-Output 'source config hash is unchanged'

    $report = [ordered]@{
        task = '44. Wire capture and injection hooks into the OpenCode V2 plugin entry'
        generatedAt = (Get-Date).ToUniversalTime().ToString('o')
        repo = $RepoRoot
        sourceConfig = $SourceConfig
        sourceConfigSha256 = $sourceHashBefore
        sourceConfigUnchanged = ($sourceHashBefore -eq $sourceHashAfter)
        hostVersion = ((& $opencodeExe --version 2>&1 | Out-String).Trim())
        configKey = 'plugins'
        configFile = $configFile
        pluginPath = $pluginSpec
        tempRoot = $tempRoot
        memoryHome = $memoryHome
        project = $projectDir
        daemonAddr = [string]$runtime.addr
        nonce = $nonce
        sessionID = $sessionID
        probe = $probe
        capture = [ordered]@{
            key = [string]$capture.key
            eventID = [string]$capture.event_id
            replayStatus = [int]$replay.StatusCode
            replayEventID = [string]$replayEvent.id
        }
        injection = [ordered]@{
            codename = $codename
            modelAnswered = $true
            contextKey = [string]$injected[0].key
            elapsedMs = [int]$injected[0].elapsed_ms
            textLength = [int]$injected[0].text_length
        }
        failOpen = [ordered]@{
            elapsedMs = $downMax
            injected = $false
        }
        toolError = [ordered]@{
            atomID = [string]$trusted[0].id
            trust = [string]$trusted[0].trust
            text = [string]$trusted[0].text
            fenced = $true
        }
        log = [ordered]@{
            entrypointLoaded = $entrypointLoaded
            loadFailure = $false
            levelError = $false
            unhandled = $false
        }
        done = $true
    }
    Write-Output '=== hooks smoke passed ==='
} catch {
    $failure = $_
    Write-Output ("SMOKE FAILED: {0}" -f $failure.Exception.Message)
    if (Test-Path -LiteralPath $tracePath) {
        Write-Output '--- hook trace tail ---'
        Get-Content -LiteralPath $tracePath -Tail 40 | Write-Output
    }
    if (Test-Path -LiteralPath $logPath) {
        Write-Output '--- opencode log tail ---'
        Get-Content -LiteralPath $logPath -Tail 80 | Write-Output
    }
    throw
} finally {
    if ($daemonStarted -and (Test-Path -LiteralPath $memExe)) {
        try {
            $null = (& $memExe --home $memoryHome --json daemon stop 2>&1 | Out-String)
        } catch {
            Write-Output ("daemon stop failed: {0}" -f $_.Exception.Message)
        }
    }
    foreach ($childPid in $script:childPids) {
        try {
            & taskkill /PID $childPid /T /F 2>&1 | Out-Null
        } catch {
        }
    }
    foreach ($name in $savedEnvironment.Keys) {
        [Environment]::SetEnvironmentVariable($name, $savedEnvironment[$name], 'Process')
    }
    foreach ($name in $removedEnvironment.Keys) {
        [Environment]::SetEnvironmentVariable($name, $removedEnvironment[$name], 'Process')
    }
    if ($report.Count -gt 0) {
        $reportDir = Split-Path -Parent $ReportPath
        if ($reportDir) { New-Item -ItemType Directory -Force -Path $reportDir | Out-Null }
        Write-Utf8NoBom -Path $ReportPath -Text ($report | ConvertTo-Json -Depth 40)
        Write-Output ("report: {0}" -f $ReportPath)
    }
    if ($KeepTemp) {
        Write-Output ("kept temp: {0}" -f $tempRoot)
    } else {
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
