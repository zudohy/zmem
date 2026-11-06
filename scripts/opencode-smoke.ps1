#requires -Version 5.1
<#
.SYNOPSIS
    Runs the OpenCode end-to-end smoke against a temp memory home.

.DESCRIPTION
    Builds the current mem binary, creates a temp MEMORY_HOME and temp OpenCode
    config home, provisions distinct build/general daemon tokens, runs the real
    OpenCode CLI as both agents, and verifies the probe marker, atom ownership,
    and a single search recalling both atoms. The user's real OpenCode config
    and project are only read, never written.

.PARAMETER SourceConfig
    Provider/model config copied read-only into the temp OpenCode config.

.PARAMETER ReportPath
    Optional path for the JSON report. Defaults to the temp smoke directory.

.PARAMETER KeepTemp
    Keep the temp directory (and print its path) for inspection.

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File scripts/opencode-smoke.ps1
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
    try {
        return Invoke-RestMethod @request
    } catch {
        $detail = $_.ErrorDetails.Message
        if (-not $detail) { $detail = $_.Exception.Message }
        throw "daemon $Method $Path failed: $detail"
    }
}

function Invoke-OpenCodeRun {
    param(
        [string]$Label,
        [string]$Agent,
        [string]$Prompt
    )
    $stdoutPath = Join-Path $script:tempRoot "$Label.stdout.jsonl"
    $stderrPath = Join-Path $script:tempRoot "$Label.stderr.log"
    $argumentString = "run --standalone --format json --auto --agent $Agent $Prompt"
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
    $timeoutMs = 240000
    if (-not $process.WaitForExit($timeoutMs)) {
        & taskkill /PID $process.Id /T /F 2>&1 | Out-Null
        throw "OpenCode $Label timed out after ${timeoutMs}ms"
    }
    $exitCode = $process.ExitCode
    $stdout = $stdoutTask.GetAwaiter().GetResult()
    $stderr = $stderrTask.GetAwaiter().GetResult()
    if ($null -eq $stdout) { $stdout = '' }
    if ($null -eq $stderr) { $stderr = '' }
    [System.IO.File]::WriteAllText($stdoutPath, $stdout)
    [System.IO.File]::WriteAllText($stderrPath, $stderr)

    if ($exitCode -ne 0) {
        throw ("OpenCode {0} failed with exit {1}; stderr: {2}" -f $Label, $exitCode, $stderr.Trim())
    }
    if ($stdout -notmatch 'memory_add') {
        throw "OpenCode $Label did not emit a memory_add event"
    }
    return [ordered]@{
        label = $Label
        agent = $Agent
        command = "opencode run --standalone --format json --auto --agent $Agent <prompt>"
        prompt = $Prompt
        exit = $exitCode
        stdout = $stdout
        stderr = $stderr
    }
}

function Write-OpenCodeRun {
    param([object]$Run)
    Write-Output ("--- opencode {0} ---" -f $Run.label)
    Write-Output ("agent: {0}" -f $Run.agent)
    Write-Output ("command: {0}" -f $Run.command)
    Write-Output ("prompt: {0}" -f $Run.prompt)
    Write-Output ("exit: {0}" -f $Run.exit)
    Write-Output 'stdout:'
    Write-Output ([string]$Run.stdout).TrimEnd()
    Write-Output 'stderr:'
    Write-Output ([string]$Run.stderr).TrimEnd()
}

$savedEnvironment = @{}
$removedEnvironment = @{}
$environmentNames = @(
    'USERPROFILE', 'HOME',
    'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME',
    'MEMORY_HOME', 'MEMORY_PROBE_PATH',
    'OPENCODE_CONFIG', 'OPENCODE_CONFIG_CONTENT', 'OPENCODE_VERSION',
    'CGO_ENABLED'
)
foreach ($name in $environmentNames) {
    $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}
$leaked = Get-ChildItem Env: | Where-Object {
    ($_.Name -like 'OPENCODE*') -and ($environmentNames -notcontains $_.Name)
}
foreach ($entry in $leaked) {
    $removedEnvironment[$entry.Name] = $entry.Value
    [Environment]::SetEnvironmentVariable($entry.Name, $null, 'Process')
}

$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ('memory-core-opencode-smoke-' + (Get-RandomHex 6))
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
$probePath = Join-Path $memoryHome 'plugin-probe.json'
$pluginDir = Join-Path $RepoRoot 'plugin'
$pluginSpec = ($pluginDir -replace '\\', '/')
$logPath = Join-Path $dataHome 'opencode/log/opencode.log'
if (-not $ReportPath) {
    $ReportPath = Join-Path ([System.IO.Path]::GetTempPath()) ('memory-core-opencode-smoke-report-' + (Get-RandomHex 4) + '.json')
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

    $bun = (Get-Command bun -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    if (-not $bun) { throw 'bun is not available on PATH' }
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

    Write-Output '=== environment ==='
    Write-Output ("repo: {0}" -f $RepoRoot)
    Write-Output ("source config (read-only): {0}" -f $SourceConfig)
    Write-Output ("go: {0}" -f (& $go version 2>&1 | Out-String).Trim())
    Write-Output ("bun: {0}" -f (& $bun --version 2>&1 | Out-String).Trim())
    Write-Output ("opencode: {0}" -f (& $opencodeExe --version 2>&1 | Out-String).Trim())
    Write-Output ("temp root: {0}" -f $tempRoot)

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
    $init = $initRaw | ConvertFrom-Json
    $runtime = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    $mainToken = [string]$runtime.agents.main
    if (-not $mainToken) { throw 'runtime.json has no main token' }

    $port = Get-FreeTcpPort
    $runtime.addr = "127.0.0.1:$port"
    Write-Utf8NoBom -Path $runtimePath -Text ($runtime | ConvertTo-Json -Depth 10)
    Write-Output ("reserved daemon addr: {0}" -f $runtime.addr)

    $startRaw = (& $memExe --home $memoryHome --json daemon start 2>&1 | Out-String).Trim()
    Write-Output '=== mem daemon start ==='
    Write-Output $startRaw
    if ($LASTEXITCODE -ne 0) { throw 'mem daemon start failed' }
    $daemonStarted = $true
    $runtime = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    $script:baseUrl = 'http://' + [string]$runtime.addr
    $mainToken = [string]$runtime.agents.main
    Write-Output ("daemon addr: {0}" -f $runtime.addr)

    $buildToken = Get-RandomHex 32
    $generalToken = Get-RandomHex 32
    $buildAgent = Invoke-DaemonApi -Method Post -Path '/v1/agents' -Token $mainToken -Body @{
        id = 'build'; name = 'build'; token = $buildToken
    }
    $generalAgent = Invoke-DaemonApi -Method Post -Path '/v1/agents' -Token $mainToken -Body @{
        id = 'general'; name = 'general'; token = $generalToken
    }
    Write-Output '=== daemon agents ==='
    Write-Output ("build id: {0}" -f $buildAgent.agent.id)
    Write-Output ("general id: {0}" -f $generalAgent.agent.id)
    Write-Output ("build token sha256: {0}" -f (Get-Sha256Hex $buildToken))
    Write-Output ("general token sha256: {0}" -f (Get-Sha256Hex $generalToken))

    $null = Invoke-DaemonApi -Method Get -Path '/v1/agents' -Token $buildToken
    $null = Invoke-DaemonApi -Method Get -Path '/v1/agents' -Token $generalToken
    Write-Output 'build and general tokens authenticate against the daemon'

    $agentMap = [ordered]@{}
    foreach ($property in $runtime.agents.PSObject.Properties) {
        $agentMap[$property.Name] = [string]$property.Value
    }
    $agentMap['build'] = $buildToken
    $agentMap['general'] = $generalToken
    $runtime.agents = [pscustomobject]$agentMap
    Write-Utf8NoBom -Path $runtimePath -Text ($runtime | ConvertTo-Json -Depth 10)
    $merged = Get-Content -LiteralPath $runtimePath -Raw | ConvertFrom-Json
    if (-not $merged.agents.main) { throw 'runtime.json lost the main token' }
    if ($merged.agents.build -ne $buildToken) { throw 'runtime.json lost the build token' }
    if ($merged.agents.general -ne $generalToken) { throw 'runtime.json lost the general token' }
    Write-Output 'runtime.json agents: main, build, general'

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
    Write-Output ("config key: plugins")
    Write-Output ("plugin path: {0}" -f $pluginSpec)

    [Environment]::SetEnvironmentVariable('USERPROFILE', $tempRoot, 'Process')
    [Environment]::SetEnvironmentVariable('HOME', $tempRoot, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_CONFIG_HOME', $configHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_DATA_HOME', $dataHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_CACHE_HOME', $cacheHome, 'Process')
    [Environment]::SetEnvironmentVariable('XDG_STATE_HOME', $stateHome, 'Process')
    [Environment]::SetEnvironmentVariable('MEMORY_HOME', $memoryHome, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_CONFIG', $configFile, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_CONFIG_CONTENT', $null, 'Process')
    [Environment]::SetEnvironmentVariable('OPENCODE_VERSION', $null, 'Process')

    $debugConfig = (& $opencodeExe --standalone debug config 2>&1 | Out-String).Trim()
    Write-Output '=== opencode debug config ==='
    Write-Output $debugConfig
    if ($debugConfig -notmatch '"plugins"') {
        throw 'opencode debug config did not report the plugins key'
    }
    if ($debugConfig -notmatch [regex]::Escape($pluginSpec)) {
        throw 'opencode debug config did not report the plugin path'
    }

    $nonce = 'OCSMOKE' + (Get-RandomHex 6).ToUpperInvariant()
    $mainContent = "The build agent records the OpenCode smoke marker $nonce for the main identity."
    $generalContent = "The general agent records the OpenCode smoke marker $nonce for the subagent identity."
    $mainPrompt = "Call the memory_add tool exactly once with content '$mainContent' and type 'tool'. Do not call any other tool. After the tool returns, reply with exactly MAIN_DONE."
    $generalPrompt = "Call the memory_add tool exactly once with content '$generalContent' and type 'tool'. Do not call any other tool. After the tool returns, reply with exactly GENERAL_DONE."

    $mainRun = Invoke-OpenCodeRun -Label 'main' -Agent 'build' -Prompt $mainPrompt
    Write-OpenCodeRun -Run $mainRun
    $generalRun = Invoke-OpenCodeRun -Label 'general' -Agent 'general' -Prompt $generalPrompt
    Write-OpenCodeRun -Run $generalRun

    Write-Output '=== probe ==='
    if (-not (Test-Path -LiteralPath $probePath)) {
        throw "probe marker missing at $probePath"
    }
    $probe = Get-Content -LiteralPath $probePath -Raw | ConvertFrom-Json
    Write-Output ($probe | ConvertTo-Json -Depth 10)
    if ([string]$probe.configKey -ne 'plugins') {
        throw ("probe configKey is '{0}', expected 'plugins'" -f $probe.configKey)
    }
    if (-not [string]$probe.hostVersion) { throw 'probe hostVersion is empty' }
    if (-not [string]$probe.pluginApiVersion) { throw 'probe pluginApiVersion is empty' }
    if ($probe.contextAgent -ne $true) { throw 'probe contextAgent is not true' }
    if ($probe.chatMessageAgent -ne $true) { throw 'probe chatMessageAgent is not true' }
    $probeHome = [System.IO.Path]::GetFullPath([string]$probe.home).TrimEnd('\')
    $expectedHome = [System.IO.Path]::GetFullPath($memoryHome).TrimEnd('\')
    if ($probeHome -ne $expectedHome) {
        throw ("probe home is '{0}', expected '{1}'" -f $probe.home, $memoryHome)
    }

    Write-Output '=== atoms ==='
    $atomResponse = Invoke-DaemonApi -Method Get -Path '/v1/atoms?limit=200' -Token $mainToken
    $allAtoms = @($atomResponse.atoms)
    $matchedAtoms = @($allAtoms | Where-Object { ([string]$_.text) -like "*$nonce*" })
    foreach ($atom in $matchedAtoms) {
        Write-Output ("id={0} owner={1} status={2} text={3}" -f $atom.id, $atom.owner_agent, $atom.status, $atom.text)
    }
    if ($matchedAtoms.Count -ne 2) {
        throw ("expected exactly two atoms containing {0}, found {1}" -f $nonce, $matchedAtoms.Count)
    }
    $owners = @($matchedAtoms | ForEach-Object { [string]$_.owner_agent } | Sort-Object -Unique)
    if (($owners -join ',') -ne 'build,general') {
        throw ("expected owners build,general; got {0}" -f ($owners -join ','))
    }
    $mainAtom = @($matchedAtoms | Where-Object { [string]$_.owner_agent -eq 'build' })[0]
    $generalAtom = @($matchedAtoms | Where-Object { [string]$_.owner_agent -eq 'general' })[0]

    Write-Output '=== search ==='
    $searchResponse = Invoke-DaemonApi -Method Post -Path '/v1/search' -Token $mainToken -Body @{
        query = $nonce; limit = 20
    }
    $hits = @($searchResponse.hits)
    foreach ($hit in $hits) {
        Write-Output ("id={0} score={1} text={2}" -f $hit.id, $hit.score, $hit.text)
    }
    $hitIds = @($hits | ForEach-Object { [string]$_.id })
    if (-not ($hitIds -contains [string]$mainAtom.id)) {
        throw ("search did not return the build atom {0}" -f $mainAtom.id)
    }
    if (-not ($hitIds -contains [string]$generalAtom.id)) {
        throw ("search did not return the general atom {0}" -f $generalAtom.id)
    }

    Write-Output '=== opencode log ==='
    if (-not (Test-Path -LiteralPath $logPath)) {
        throw "OpenCode log missing at $logPath"
    }
    $logText = Get-Content -LiteralPath $logPath -Raw
    if ($logText -match 'level=ERROR') {
        throw 'OpenCode log contains level=ERROR'
    }
    if ($logText -match 'failed to load plugin|PluginModule\.LoadError|Plugin failed to load') {
        throw 'OpenCode log contains a plugin load failure'
    }
    if ($logText -match '(?i)unhandled') {
        throw 'OpenCode log contains an unhandled error marker'
    }
    if ($logText -notmatch 'loading plugin') {
        throw 'OpenCode log does not show a plugin load'
    }
    Write-Output 'log contains load and no ERROR/unhandled/failed-to-load lines'

    $sourceHashAfter = (Get-FileHash -LiteralPath $SourceConfig -Algorithm SHA256).Hash
    if ($sourceHashBefore -ne $sourceHashAfter) {
        throw 'source config changed during the smoke'
    }
    Write-Output 'source config hash is unchanged'

    $report = [ordered]@{
        task = '32. Run the OpenCode end-to-end smoke with a main agent and a subagent'
        generatedAt = (Get-Date).ToUniversalTime().ToString('o')
        repo = $RepoRoot
        sourceConfig = $SourceConfig
        sourceConfigSha256 = $sourceHashBefore
        sourceConfigUnchanged = ($sourceHashBefore -eq $sourceHashAfter)
        configKey = 'plugins'
        configFile = $configFile
        pluginPath = $pluginSpec
        hostVersion = [string]$probe.hostVersion
        pluginApiVersion = [string]$probe.pluginApiVersion
        opencodeVersion = ((& $opencodeExe --version 2>&1 | Out-String).Trim())
        tempRoot = $tempRoot
        memoryHome = $memoryHome
        project = $projectDir
        daemonAddr = [string]$runtime.addr
        daemonAgents = @(
            [ordered]@{
                id = 'build'
                tokenSha256 = (Get-Sha256Hex $buildToken)
            },
            [ordered]@{
                id = 'general'
                tokenSha256 = (Get-Sha256Hex $generalToken)
            }
        )
        probe = $probe
        atoms = @($matchedAtoms | ForEach-Object {
            [ordered]@{
                id = [string]$_.id
                ownerAgent = [string]$_.owner_agent
                text = [string]$_.text
            }
        })
        searchHits = @($hits | ForEach-Object {
            [ordered]@{
                id = [string]$_.id
                text = [string]$_.text
            }
        })
        opencode = @($mainRun, $generalRun)
        logCheck = 'no ERROR, unhandled, or plugin-load-failure lines'
        done = $true
    }
    Write-Output '=== smoke passed ==='
} catch {
    $failure = $_
    Write-Output ("SMOKE FAILED: {0}" -f $failure.Exception.Message)
    Write-Output '--- attempted config key ---'
    Write-Output 'plugins'
    if (Test-Path -LiteralPath $configFile) {
        $attempted = Get-Content -LiteralPath $configFile -Raw | ConvertFrom-Json
        Write-Output ("attempted config file: {0}" -f $configFile)
        Write-Output ("top-level keys: {0}" -f (($attempted.PSObject.Properties | ForEach-Object { $_.Name }) -join ', '))
        Write-Output ("configured plugins: {0}" -f (($attempted.plugins) -join ', '))
    }
    if (Test-Path -LiteralPath $logPath) {
        Write-Output '--- opencode log tail ---'
        Get-Content -LiteralPath $logPath -Tail 80 | Write-Output
    }
    if (Test-Path -LiteralPath $probePath) {
        Write-Output '--- probe ---'
        Get-Content -LiteralPath $probePath -Raw | Write-Output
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

