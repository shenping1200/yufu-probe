# 渔夫探针 Windows 客户端一键安装（PowerShell，需管理员权限）
# 用法：
#   powershell -ExecutionPolicy Bypass -File .\install-agent.ps1 -Server ws://198.185.149.87:19527 -Token <AgentToken> -Interval 10
# 或先设环境变量后用一行命令：
#   $env:YUFU_SERVER="ws://198.185.149.87:19527"; $env:YUFU_TOKEN="<AgentToken>"; iwr -useb https://raw.githubusercontent.com/shenping1200/yufu-probe/main/install-agent.ps1 | iex
param(
    [string]$Server = $env:YUFU_SERVER,
    [string]$Token  = $env:YUFU_TOKEN,
    [int]$Interval  = 5,
    [string]$Repo   = 'shenping1200/yufu-probe',
    [string]$Branch = 'main'
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8

function Info($m) { Write-Host "[INFO] $m" -ForegroundColor Cyan }
function Ok($m)   { Write-Host "[OK]   $m" -ForegroundColor Green }
function Err($m)  { Write-Host "[ERR]  $m" -ForegroundColor Red; exit 1 }

$admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $admin) { Err '请以管理员身份运行 PowerShell' }
if ([string]::IsNullOrWhiteSpace($Server)) { Err '缺少 -Server（或环境变量 YUFU_SERVER），例如 ws://198.185.149.87:19527' }
if ([string]::IsNullOrWhiteSpace($Token))  { Err '缺少 -Token（或环境变量 YUFU_TOKEN）' }
if ($Interval -lt 1 -or $Interval -gt 60)  { Err '上报间隔须在 1~60 秒之间' }

$ServiceName = 'YuFuProbe'
$InstallDir  = Join-Path $env:ProgramData 'YuFuProbe'
$ExePath     = Join-Path $InstallDir 'yufu-agent.exe'
$ConfigPath  = Join-Path $InstallDir 'agent.yaml'
$UuidFile    = Join-Path $InstallDir 'uuid'
$Base        = "https://raw.githubusercontent.com/$Repo/$Branch"

New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null

Info "下载客户端 $Base/dist/yufu-agent-windows-amd64.exe"
$tmpExe = Join-Path $InstallDir 'yufu-agent.new.exe'
try {
    Invoke-WebRequest -Uri "$Base/dist/yufu-agent-windows-amd64.exe" -OutFile $tmpExe -UseBasicParsing
} catch {
    Err "下载失败: $($_.Exception.Message)"
}
if ((Get-Item $tmpExe).Length -lt 100000) { Err '下载文件过小，可能不是有效程序' }

# 旧服务存在则先停掉并删除，避免 binPath 更新失败
$old = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($old) {
    Info "停止并移除旧服务 $ServiceName"
    sc.exe stop $ServiceName | Out-Null
    Start-Sleep -Seconds 1
    sc.exe delete $ServiceName | Out-Null
    Start-Sleep -Seconds 1
}
Move-Item -Path $tmpExe -Destination $ExePath -Force

$cfg = @"
server: "$Server"
token: "$Token"
interval: $Interval
uuid_file: "$UuidFile"
"@
[IO.File]::WriteAllText($ConfigPath, $cfg, [Text.UTF8Encoding]::new($false))
Ok "配置已写入 $ConfigPath（上报间隔 ${Interval}s）"

$binPath = '"' + $ExePath + '" -config "' + $ConfigPath + '"'
Info "创建 Windows 服务 $ServiceName（开机自启 + 崩溃自动重启）"
$rc = sc.exe create $ServiceName binPath= $binPath start= auto DisplayName= "YuFu Probe Agent"
if ($LASTEXITCODE -ne 0) { Err "创建服务失败: $rc" }
sc.exe failure $ServiceName reset= 30 actions= 'restart/5000/restart/5000/restart/5000' | Out-Null
sc.exe description $ServiceName "YuFu Probe Agent (WebSocket reverse tunnel + Web SSH)" | Out-Null

$rc = sc.exe start $ServiceName
if ($LASTEXITCODE -ne 0) { Err "启动服务失败: $rc" }
Start-Sleep -Seconds 2
$svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if (-not $svc -or $svc.Status -ne 'Running') { Err '服务未处于运行状态，请检查事件查看器' }

$uuid = if (Test-Path $UuidFile) { (Get-Content $UuidFile -Raw).Trim() } else { '(等待首次运行生成)' }
Ok "服务运行中：$ServiceName"
Ok "机器 UUID：$uuid"
Ok "面板里打开终端即可连接本机 PowerShell"
