# YuFu Probe Windows Agent Installer (PowerShell, run as Administrator, via CF tunnel)
# Usage (one line, only AgentToken required):
#   $env:YUFU_TOKEN="<AgentToken>"; iwr -useb https://miner-relay.shenping120.de5.net/dl/install-agent.txt | iex
# (.txt is served as text/plain so PS 5.1 returns a string; for .ps1 use:
#   $r=iwr -useb https://miner-relay.shenping120.de5.net/dl/install-agent.ps1; iex $(if($r.Content -is [byte[]]){[Text.Encoding]::UTF8.GetString($r.Content)}else{$r.Content})
# )
# Or explicit parameters:
#   powershell -ExecutionPolicy Bypass -File .\install-agent.ps1 -Server wss://probe.shenping120.de5.net -Token <AgentToken> -Interval 10
# NOTE: This file is intentionally pure ASCII so Windows PowerShell 5.1 can parse it
# reliably both via "iwr | iex" (where charset may be missing) and via "-File".
param(
    [string]$Server   = $env:YUFU_SERVER,
    [string]$Token    = $env:YUFU_TOKEN,
    [int]$Interval    = 5,
    [string]$Base     = 'https://miner-relay.shenping120.de5.net/dl'
)

$ErrorActionPreference = 'Stop'
$ProgressPreference    = 'SilentlyContinue'
try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch {}
# Windows PowerShell 5.1 on older systems may not enable TLS 1.2 by default.
try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch {}

$ServiceName = 'YuFuProbe'
$InstallDir  = Join-Path $env:ProgramData 'YuFuProbe'
$ExePath     = Join-Path $InstallDir 'yufu-agent.exe'
$ConfigPath  = Join-Path $InstallDir 'agent.yaml'
$UuidFile    = Join-Path $InstallDir 'uuid'
$LogFile     = Join-Path $InstallDir 'install.log'

function Info($m) { Write-Host "[INFO] $m" -ForegroundColor Cyan }
function Ok($m)   { Write-Host "[OK]   $m" -ForegroundColor Green }
function Warn($m) { Write-Host "[WARN] $m" -ForegroundColor Yellow }
# NEVER call exit here: under "iwr | iex", exit closes the whole PowerShell window.
function Err($m) {
    Write-Host "[ERR]  $m" -ForegroundColor Red
    Write-Host "[HINT] Installer stopped; this window stays open so you can read the message." -ForegroundColor Yellow
    throw "INSTALL_FAILED: $m"
}
function Log($m) {
    try { Add-Content -Path $LogFile -Value ("{0} {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $m) -Encoding UTF8 } catch {}
}
# sc.exe / native commands may return non-zero codes that should not abort the installer.
function Run-Quiet($exe, $argList) {
    try { & $exe @argList 2>$null | Out-Null } catch { return -1 }
    return $LASTEXITCODE
}

function Get-File($url, $out) {
    Info "Downloading $url"
    try {
        Invoke-WebRequest -Uri $url -OutFile $out -UseBasicParsing -TimeoutSec 180
        return
    } catch {
        Info "Invoke-WebRequest failed, trying curl.exe fallback: $($_.Exception.Message)"
    }
    if (Get-Command curl.exe -ErrorAction SilentlyContinue) {
        & curl.exe -fL --retry 2 --connect-timeout 20 --max-time 180 -o $out $url
        if ($LASTEXITCODE -ne 0) { Err "Download failed (curl exit $LASTEXITCODE): $url" }
    } else {
        Err "Download failed: $url"
    }
}

try {
    Info "[1/6] Checking administrator privileges and parameters"
    Log "=== Install start ==="
    $admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    if (-not $admin) { Err 'Run PowerShell as Administrator first (right-click -> Run as administrator), then re-run the install command.' }
    if ([string]::IsNullOrWhiteSpace($Server)) { $Server = 'wss://probe.shenping120.de5.net' }
    if ([string]::IsNullOrWhiteSpace($Token))  { Err 'Missing -Token (or environment variable YUFU_TOKEN).' }
    if ($Token -match '[<>]') { Err 'Token looks like a placeholder <AgentToken>; replace it with the real agent token.' }
    if ($Interval -lt 1 -or $Interval -gt 60)  { Err 'Interval must be between 1 and 60 seconds.' }
    Ok "Admin OK, server=$Server, interval=${Interval}s"

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Log "Server=$Server Interval=$Interval Base=$Base"

    Info "[2/6] Downloading Windows agent via CF tunnel"
    $tmpExe = Join-Path $InstallDir 'yufu-agent.new.exe'
    if (Test-Path $tmpExe) { Remove-Item $tmpExe -Force -ErrorAction SilentlyContinue }
    # Version query bypasses Cloudflare edge cache so updates always reach the client.
    Get-File "$Base/yufu-agent-windows-amd64.exe?v=202612302219" $tmpExe
    $sz = (Get-Item $tmpExe).Length
    if ($sz -lt 100000) { Err "Downloaded file too small ($sz bytes), likely invalid." }
    Ok "Agent downloaded ($sz bytes)"

    Info "[3/6] Writing config (YAML single quotes to avoid backslash escaping)"
    # Old version used double quotes around C:\ProgramData\... ; YAML treats \u as a
    # Unicode escape and fails to parse, so the agent exited with "server address required".
    $uuidYaml = ($UuidFile -replace '\\', '/')
    $cfg = @"
server: '$Server'
token: '$Token'
interval: $Interval
uuid_file: '$uuidYaml'
"@
    [IO.File]::WriteAllText($ConfigPath, $cfg, [Text.UTF8Encoding]::new($false))
    Ok "Config written to $ConfigPath"
    Log "Config written uuid_file=$uuidYaml"

    Info "[4/6] Installing Windows service $ServiceName (auto start + auto restart on crash)"
    $old = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($old) {
        Info "Stopping old service $ServiceName (current status: $($old.Status))"
        $rc = Run-Quiet 'sc.exe' @('stop', $ServiceName)
        if ($rc -ne 0) { Warn "sc.exe stop returned $rc (service may already be stopped)" }
        Start-Sleep -Seconds 2
        # Kill any lingering agent process so the exe file is not locked
        Get-Process -Name 'yufu-agent' -ErrorAction SilentlyContinue | ForEach-Object {
            Info "Stopping leftover process yufu-agent PID=$($_.Id)"
            try { Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue } catch {}
        }
        Info "Removing old service $ServiceName"
        $rc = Run-Quiet 'sc.exe' @('delete', $ServiceName)
        if ($rc -ne 0) { Warn "sc.exe delete returned $rc" }
        # Wait until the service record is really gone (delete may be pending)
        for ($i = 0; $i -lt 15; $i++) {
            Start-Sleep -Seconds 1
            if (-not (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue)) { break }
        }
        if (Get-Service -Name $ServiceName -ErrorAction SilentlyContinue) {
            Err 'Old service is still present (marked for deletion or locked). Reboot Windows and re-run this installer.'
        }
    }
    try {
        Move-Item -Path $tmpExe -Destination $ExePath -Force -ErrorAction Stop
    } catch {
        Warn "Move-Item failed ($($_.Exception.Message)); killing agent process and retrying"
        Get-Process -Name 'yufu-agent' -ErrorAction SilentlyContinue | ForEach-Object {
            try { Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue } catch {}
        }
        Start-Sleep -Seconds 1
        Move-Item -Path $tmpExe -Destination $ExePath -Force
    }
    # New-Service keeps embedded quotes in BinaryPathName intact; sc.exe via PS 5.1 does not.
    $binPath = '"' + $ExePath + '" -config "' + $ConfigPath + '"'
    try {
        New-Service -Name $ServiceName -BinaryPathName $binPath -DisplayName 'YuFu Probe Agent' -StartupType Automatic -ErrorAction Stop | Out-Null
    } catch {
        Err "New-Service failed: $($_.Exception.Message)"
    }
    Run-Quiet 'sc.exe' @('failure', $ServiceName, 'reset= 30', 'actions= restart/5000/restart/5000/restart/5000') | Out-Null
    Run-Quiet 'sc.exe' @('description', $ServiceName, 'YuFu Probe Agent (WebSocket reverse tunnel + Web SSH)') | Out-Null
    Ok "Service installed (auto start + crash restart configured)"

    Info "[5/6] Starting service and waiting for first heartbeat"
    try { Start-Service $ServiceName -ErrorAction Stop } catch { Err "Start-Service failed: $($_.Exception.Message)" }
    $uuid = ''
    for ($i = 0; $i -lt 15; $i++) {
        Start-Sleep -Seconds 1
        if (Test-Path $UuidFile) {
            $uuid = (Get-Content $UuidFile -Raw).Trim()
            if ($uuid) { break }
        }
        $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
        if (-not $svc -or $svc.Status -ne 'Running') { Err "Service stopped unexpectedly (status=$($svc.Status)); check Event Viewer or $LogFile" }
    }
    $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if (-not $svc -or $svc.Status -ne 'Running') { Err 'Service is not running; check Event Viewer.' }

    Info "[6/6] Result"
    Ok "Service running: $ServiceName"
    Ok "Machine UUID: $uuid"
    Ok "Open the Web Terminal in the panel to connect to this Windows PowerShell."
    Log "Install OK UUID=$uuid"
} catch {
    $msg = $_.Exception.Message
    if ($msg -notlike 'INSTALL_FAILED:*') {
        Write-Host "[ERR]  $msg" -ForegroundColor Red
        Write-Host "[HINT] Installer stopped; this window stays open so you can read the message." -ForegroundColor Yellow
    }
    Log ("Failed: " + $msg)
}
