<#
.SYNOPSIS
Starts the loopback Streamable HTTP MCP server as a single instance.

.DESCRIPTION
Start script for the versioned mnemos HTTP service. It refuses to start
when a live PID file exists or the listen port is already taken, checks the
log cap before launch, then starts `mnemos --config <file> serve --mcp-http
<addr> --log-file <LogPath> --log-max-bytes <MaxLogBytes> --log-max-archives
<MaxLogArchives> --log-level <LogLevel>`. The Go server owns the log file and
continuously rotates both its slog output and Go-level stdout/stderr at
runtime (single active file cap 20 MiB, archives .1..N, default 5; LogLevel
defaults to info and accepts debug|info|warn|error). It records the PID and
waits for GET /healthz to return HTTP 200 with status "ok" and database "ok".
In dynamic routing mode (empty allowed_agents) loaded identities may still be
zero before the first request; allowlist mode additionally requires at least
one configured identity.

The defaults target the approved production paths. Isolated self-tests pass
explicit -BinaryPath/-ConfigPath/-ListenAddr/-WorkDir/-PidFile/-LogPath under
D:\work\274-mnemos-unify-20261218\check.
#>
[CmdletBinding()]
param(
    [string]$BinaryPath = 'D:\software\mnemos\versions\openmausbot-http\mnemos.exe',
    [string]$ConfigPath = 'D:\software\mnemos\bots\openmausbot-shared\config.toml',
    [string]$ListenAddr = '127.0.0.1:18765',
    [string]$WorkDir = 'D:\software\mnemos\bots\openmausbot-shared',
    [string]$PidFile = 'D:\software\mnemos\bots\openmausbot-shared\mnemos-http.pid',
    [string]$LogPath = 'D:\software\mnemos\bots\openmausbot-shared\logs\mnemos-http.log',
    [long]$MaxLogBytes = 20971520,
    [int]$MaxLogArchives = 5,
    [string]$LogLevel = 'info',
    [int]$HealthTimeoutSeconds = 15
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

function Rotate-LogIfNeeded {
    param([string]$Path, [long]$LimitBytes, [int]$Archives)
    if (-not (Test-Path -LiteralPath $Path)) { return }
    $item = Get-Item -LiteralPath $Path
    if ($item.Length -lt $LimitBytes) { return }
    if ($Archives -lt 1) {
        Remove-Item -LiteralPath $Path -Force
        return
    }
    $oldest = "$Path.$Archives"
    if (Test-Path -LiteralPath $oldest) { Remove-Item -LiteralPath $oldest -Force }
    for ($i = $Archives - 1; $i -ge 1; $i--) {
        $src = "$Path.$i"
        $dst = "$Path.$($i + 1)"
        if (Test-Path -LiteralPath $src) { Move-Item -LiteralPath $src -Destination $dst -Force }
    }
    Move-Item -LiteralPath $Path -Destination "$Path.1" -Force
}

function Test-PortListening {
    param([string]$Addr)
    $parts = $Addr -split ':', 2
    if ($parts.Count -ne 2) { throw "invalid listen address: $Addr" }
    $port = [int]$parts[1]
    $listeners = [System.Net.NetworkInformation.IPGlobalProperties]::GetIPGlobalProperties().GetActiveTcpListeners()
    foreach ($ep in $listeners) {
        if ($ep.Port -eq $port) { return $true }
    }
    return $false
}

function Test-Healthz {
    param([string]$Addr)
    try {
        $resp = Invoke-WebRequest -UseBasicParsing -Uri "http://$Addr/healthz" -TimeoutSec 2
        if ($resp.StatusCode -ne 200) { return $false }
        $body = $resp.Content | ConvertFrom-Json
        if ($body.status -ne 'ok' -or $body.database -ne 'ok') { return $false }
        if ($body.routing_mode -eq 'dynamic') { return $true }
        return ([int]$body.registered_identities -ge 1)
    } catch {
        return $false
    }
}

if (-not (Test-Path -LiteralPath $BinaryPath)) { throw "mnemos binary not found: $BinaryPath" }
if (-not (Test-Path -LiteralPath $ConfigPath)) { throw "config not found: $ConfigPath" }
if (-not (Test-Path -LiteralPath $WorkDir)) { throw "work directory not found: $WorkDir" }
if ($MaxLogBytes -le 0) { throw "MaxLogBytes must be positive" }
if ($MaxLogArchives -lt 1) { throw "MaxLogArchives must be at least 1" }

$logDir = Split-Path -Parent $LogPath
if ($logDir -and -not (Test-Path -LiteralPath $logDir)) {
    New-Item -ItemType Directory -Path $logDir -Force | Out-Null
}
$pidDir = Split-Path -Parent $PidFile
if ($pidDir -and -not (Test-Path -LiteralPath $pidDir)) {
    New-Item -ItemType Directory -Path $pidDir -Force | Out-Null
}

$sha = [System.Security.Cryptography.SHA256]::Create()
$hashBytes = $sha.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($PidFile.ToLowerInvariant()))
$mutexName = 'Local\MnemosHttpStart_' + ([System.BitConverter]::ToString($hashBytes)).Replace('-', '').Substring(0, 16)
$mutex = New-Object System.Threading.Mutex($false, $mutexName)
$locked = $false
try {
    try { $locked = $mutex.WaitOne(0) } catch [System.Threading.AbandonedMutexException] { $locked = $true }
    if (-not $locked) { throw "another mnemos-http start/stop is already in progress" }

    if (Test-Path -LiteralPath $PidFile) {
        $existingText = (Get-Content -LiteralPath $PidFile -ErrorAction SilentlyContinue | Select-Object -First 1)
        $existingPid = 0
        if ($existingText -and [int]::TryParse($existingText.Trim(), [ref]$existingPid)) {
            $existing = Get-Process -Id $existingPid -ErrorAction SilentlyContinue
            if ($null -ne $existing) {
                throw "mnemos-http already running (PID $existingPid); stop it first with stop-mnemos-http.ps1"
            }
        }
        Remove-Item -LiteralPath $PidFile -Force
    }

    if (Test-PortListening -Addr $ListenAddr) {
        throw "listen address $ListenAddr is already in use by another process"
    }

    Rotate-LogIfNeeded -Path $LogPath -LimitBytes $MaxLogBytes -Archives $MaxLogArchives

    $argsList = @('--config', $ConfigPath, 'serve', '--mcp-http', $ListenAddr,
        '--log-file', $LogPath, '--log-max-bytes', "$MaxLogBytes", '--log-max-archives', "$MaxLogArchives",
        '--log-level', $LogLevel)
    # The server captures Go-level stdout/stderr into the same rotating log;
    # leave inherited OS handles unredirected so no unrotated file grows.
    $proc = Start-Process -FilePath $BinaryPath -ArgumentList $argsList -WorkingDirectory $WorkDir `
        -WindowStyle Hidden -PassThru
    Set-Content -LiteralPath $PidFile -Value $proc.Id -NoNewline -Encoding Ascii

    $deadline = (Get-Date).AddSeconds($HealthTimeoutSeconds)
    $healthy = $false
    while ((Get-Date) -lt $deadline) {
        if ($proc.HasExited) {
            Remove-Item -LiteralPath $PidFile -Force -ErrorAction SilentlyContinue
            throw "mnemos-http exited with code $($proc.ExitCode); see $LogPath"
        }
        if (Test-Healthz -Addr $ListenAddr) {
            $healthy = $true
            break
        }
        Start-Sleep -Milliseconds 250
    }
    if (-not $healthy) {
        Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
        Remove-Item -LiteralPath $PidFile -Force -ErrorAction SilentlyContinue
        throw "mnemos-http did not become healthy on $ListenAddr within $HealthTimeoutSeconds seconds; see $LogPath"
    }

    Write-Output "mnemos-http started PID=$($proc.Id) addr=$ListenAddr log=$LogPath"
} finally {
    if ($locked) { try { $mutex.ReleaseMutex() } catch {} }
    $mutex.Dispose()
}
