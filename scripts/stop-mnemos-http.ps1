<#
.SYNOPSIS
Stops the loopback Streamable HTTP MCP server started by start-mnemos-http.ps1.

.DESCRIPTION
Draft stop script. It reads the PID file, refuses to touch a process whose
executable path does not match -BinaryPath, terminates the recorded server
process, waits for exit, removes the stale PID file, and confirms the listen
port is released.
#>
[CmdletBinding()]
param(
    [string]$BinaryPath = 'D:\software\mnemos\versions\openmausbot-http\mnemos.exe',
    [string]$ListenAddr = '127.0.0.1:18765',
    [string]$PidFile = 'D:\software\mnemos\bots\openmausbot-shared\mnemos-http.pid',
    [int]$TimeoutSeconds = 15
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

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

    if (-not (Test-Path -LiteralPath $PidFile)) {
        Write-Output "mnemos-http is not running (no PID file at $PidFile)"
        return
    }
    $text = (Get-Content -LiteralPath $PidFile -ErrorAction SilentlyContinue | Select-Object -First 1)
    $serverPid = 0
    if (-not $text -or -not [int]::TryParse($text.Trim(), [ref]$serverPid)) {
        Remove-Item -LiteralPath $PidFile -Force
        throw "invalid PID file $PidFile; removed"
    }
    $proc = Get-Process -Id $serverPid -ErrorAction SilentlyContinue
    if ($null -eq $proc) {
        Remove-Item -LiteralPath $PidFile -Force
        Write-Output "mnemos-http PID $serverPid was not running; removed stale PID file"
        return
    }
    $procPath = ''
    try { $procPath = [System.IO.Path]::GetFullPath($proc.Path) } catch { $procPath = '' }
    $expected = [System.IO.Path]::GetFullPath($BinaryPath)
    if ($procPath -and ($procPath -ne $expected)) {
        throw "refusing to stop PID $serverPid because its executable is $procPath, expected $expected"
    }
    Stop-Process -Id $serverPid -Force -ErrorAction Stop
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if ($null -eq (Get-Process -Id $serverPid -ErrorAction SilentlyContinue)) { break }
        Start-Sleep -Milliseconds 200
    }
    if ($null -ne (Get-Process -Id $serverPid -ErrorAction SilentlyContinue)) {
        throw "PID $serverPid did not exit within $TimeoutSeconds seconds"
    }
    Remove-Item -LiteralPath $PidFile -Force -ErrorAction SilentlyContinue
    if (Test-PortListening -Addr $ListenAddr) {
        throw "listen address $ListenAddr is still occupied after stopping PID $serverPid"
    }
    Write-Output "mnemos-http stopped PID=$serverPid addr=$ListenAddr"
} finally {
    if ($locked) { try { $mutex.ReleaseMutex() } catch {} }
    $mutex.Dispose()
}
