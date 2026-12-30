# YuFu Probe Windows Agent Uninstaller (PowerShell, run as Administrator, via CF tunnel)
# Usage (one line, only AgentToken required):
#   $env:YUFU_API_BASE="https://probe.shenping120.de5.net"; $env:YUFU_TOKEN="<AgentToken>"; iwr -useb https://miner-relay.shenping120.de5.net/dl/uninstall-agent.txt | iex
# NOTE: Pure ASCII so Windows PowerShell 5.1 parses it reliably via "iwr | iex" or "-File".
param(
    [string]$ApiBase = $env:YUFU_API_BASE,
    [string]$Token    = $env:YUFU_TOKEN,
    [string]$Uuid     = ''
)

$ErrorActionPreference = 'Stop'
$ProgressPreference    = 'SilentlyContinue'
try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch {}
try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch {}

$ServiceName = 'YuFuProbe'
$InstallDir  = Join-Path $env:ProgramData 'YuFuProbe'

function Info($m) { Write-Host "[INFO] $m" -ForegroundColor Cyan }
function Ok($m)   { Write-Host "[OK]   $m" -ForegroundColor Green }
function Warn($m) { Write-Host "[WARN] $m" -ForegroundColor Yellow }
function Err($m) {
    Write-Host "[ERR]  $m" -ForegroundColor Red
    Write-Host "[HINT] Uninstall stopped; this window stays open so you can read the message." -ForegroundColor Yellow
    throw "UNINSTALL_FAILED: $m"
}
function Run-Quiet($exe, $argList) {
    try { & $exe @argList 2>$null | Out-Null } catch { return -1 }
    return $LASTEXITCODE
}

try {
    Info '[1/4] Checking administrator privileges and parameters'
    $admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    if (-not $admin) { Err 'Run PowerShell as Administrator first (right-click -> Run as administrator).' }
    if ([string]::IsNullOrWhiteSpace($ApiBase)) { $ApiBase = 'https://probe.shenping120.de5.net' }
    $ApiBase = $ApiBase.TrimEnd('/') -replace '^wss://','https://' -replace '^ws://','http://'
    if ([string]::IsNullOrWhiteSpace($Token)) { Err 'Missing -Token (or environment variable YUFU_TOKEN).' }
    if ($Token -match '[<>]') { Err 'Token looks like a placeholder <AgentToken>; replace it with the real agent token.' }
    Ok "API=$ApiBase"

    Info '[2/4] Reading machine UUID'
    if ([string]::IsNullOrWhiteSpace($Uuid) -and (Test-Path (Join-Path $InstallDir 'uuid'))) {
        $Uuid = (Get-Content (Join-Path $InstallDir 'uuid') -Raw).Trim()
    }
    if ([string]::IsNullOrWhiteSpace($Uuid)) {
        Warn 'UUID file not found; skipping panel unregister.'
    } else {
        Ok "UUID=$Uuid"
        $url = "$ApiBase/api/agents/$Uuid"
        Info "Unregistering from panel: $url"
        $done = $false
        try {
            Invoke-WebRequest -Method Delete -Uri $url -Headers @{ Authorization = "Bearer $Token" } -UseBasicParsing -TimeoutSec 30 | Out-Null
            $done = $true
        } catch {
            Warn "Invoke-WebRequest failed: $($_.Exception.Message)"
        }
        if (-not $done -and (Get-Command curl.exe -ErrorAction SilentlyContinue)) {
            & curl.exe -fsS -X DELETE -H "Authorization: Bearer $Token" --connect-timeout 10 --max-time 30 -o NUL $url
            if ($LASTEXITCODE -eq 0) { $done = $true }
        }
        if ($done) { Ok 'Panel record deleted.' } else { Warn 'Panel unregister failed; remove the machine manually in the panel if needed.' }
    }

    Info "[3/4] Stopping and removing Windows service $ServiceName"
    $old = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($old) {
        $rc = Run-Quiet 'sc.exe' @('stop', $ServiceName)
        if ($rc -ne 0) { Warn "sc.exe stop returned $rc" }
        Start-Sleep -Seconds 2
        $rc = Run-Quiet 'sc.exe' @('delete', $ServiceName)
        if ($rc -ne 0) { Warn "sc.exe delete returned $rc" }
    }
    Get-Process -Name 'yufu-agent' -ErrorAction SilentlyContinue | ForEach-Object {
        Info "Stopping agent process PID=$($_.Id)"
        try { Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue } catch {}
    }

    Info '[4/4] Removing local files'
    if (Test-Path $InstallDir) {
        try { Remove-Item -Path $InstallDir -Recurse -Force -ErrorAction Stop }
        catch { Warn "Could not fully remove $InstallDir : $($_.Exception.Message)" }
    }
    Get-ChildItem -Path $env:TEMP -Filter 'yufu_ps_*.ps1' -ErrorAction SilentlyContinue | ForEach-Object {
        try { Remove-Item $_.FullName -Force -ErrorAction SilentlyContinue } catch {}
    }
    Ok 'Uninstall finished.'
} catch {
    $msg = $_.Exception.Message
    if ($msg -notlike 'UNINSTALL_FAILED:*') {
        Write-Host "[ERR]  $msg" -ForegroundColor Red
        Write-Host "[HINT] Uninstall stopped; this window stays open so you can read the message." -ForegroundColor Yellow
    }
}
