# FlyLan 被控端安装：复制到 C:\FlyLan，放行防火墙，装成系统服务（开机即在线，登录界面、锁屏和 UAC 弹窗也能看到和控制）。
# 装不成服务时退回旧办法：登录后自动启动。
param(
  [string]$Server = "",
  [string]$Token = "",
  [string]$Name = ""
)
$ErrorActionPreference = "Stop"

$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  $args2 = @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "`"$PSCommandPath`"")
  if ($Server) { $args2 += @("-Server", "`"$Server`"") }
  if ($Token)  { $args2 += @("-Token", "`"$Token`"") }
  if ($Name)   { $args2 += @("-Name", "`"$Name`"") }
  Start-Process powershell -Verb RunAs -ArgumentList $args2
  exit
}

$src = Split-Path -Parent $PSCommandPath
$dst = "C:\FlyLan"
$exe = Join-Path $dst "flylan-agent.exe"
$cfgPath = Join-Path $dst "flylan-agent.json"

# 控制台下载的安装包自带服务器地址和令牌
$bundled = Join-Path $src "flylan-agent.json"
if ((-not $Server -or -not $Token) -and (Test-Path $bundled)) {
  try {
    $b = Get-Content $bundled -Raw | ConvertFrom-Json
    if (-not $Server) { $Server = $b.server }
    if (-not $Token)  { $Token = $b.token }
  } catch {}
}
# 重装时沿用上次的服务器地址和令牌
if ((-not $Server -or -not $Token) -and (Test-Path $cfgPath)) {
  try {
    $old = Get-Content $cfgPath -Raw | ConvertFrom-Json
    if (-not $Server) { $Server = $old.server }
    if (-not $Token)  { $Token = $old.token }
    if (-not $Name)   { $Name = $old.name }
  } catch {}
}
if (-not $Server) { $Server = Read-Host "服务器地址（例如 http://192.168.1.10/p/fly.lan）" }
if (-not $Token)  { $Token = Read-Host "被控端令牌（服务器启动时显示的 -token 后面那串）" }
if (-not $Server -or -not $Token) { Write-Host "地址和令牌都要填。" -ForegroundColor Red; Read-Host "按回车退出"; exit 1 }
if ($Server -notmatch "^https?://") { $Server = "http://" + $Server }

Write-Host "停止旧版本…"
# 先停服务，不然它会把被结束的程序马上拉起来
Stop-Service -Name "FlyLanAgent" -Force -ErrorAction SilentlyContinue
Get-ScheduledTask -TaskName "FlyLanAgent" -ErrorAction SilentlyContinue | Stop-ScheduledTask -ErrorAction SilentlyContinue
Get-Process flylan-agent -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 800

Write-Host "复制文件到 $dst …"
New-Item -ItemType Directory -Force -Path $dst | Out-Null
Copy-Item (Join-Path $src "flylan-agent.exe") $dst -Force
Copy-Item (Join-Path $src "ffmpeg.exe") $dst -Force
$cfg = @{ server = $Server; token = $Token; name = $Name } | ConvertTo-Json
[IO.File]::WriteAllText($cfgPath, $cfg, (New-Object Text.UTF8Encoding($false)))

Write-Host "放行防火墙（画面直连用 UDP）…"
Get-NetFirewallRule -DisplayName "FlyLan Agent" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName "FlyLan Agent" -Direction Inbound -Program $exe -Protocol UDP -Action Allow -Profile Any | Out-Null
# 局域网内电脑之间互传更新
Get-NetFirewallRule -DisplayName "FlyLan Agent LAN" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
New-NetFirewallRule -DisplayName "FlyLan Agent LAN" -Direction Inbound -Program $exe -Protocol TCP -LocalPort 9302 -Action Allow -Profile Any | Out-Null

Write-Host "安装系统服务…"
$p = Start-Process -FilePath $exe -ArgumentList "-install-service" -WorkingDirectory $dst -Wait -PassThru -WindowStyle Hidden
if ($p.ExitCode -eq 0) {
  Unregister-ScheduledTask -TaskName "FlyLanAgent" -Confirm:$false -ErrorAction SilentlyContinue
  Start-Sleep -Seconds 3
  if ((Get-Service -Name "FlyLanAgent" -ErrorAction SilentlyContinue).Status -eq "Running") {
    Write-Host "安装完成：被控端是系统服务，开机即在线，登录界面、锁屏和 UAC 弹窗也能看到和控制。控制台应该能看到这台电脑了。" -ForegroundColor Green
  } else {
    Write-Host "服务已安装，但还没跑起来。重启电脑试试；有问题看 $dst\flylan-service.log 和 flylan-agent.log" -ForegroundColor Yellow
  }
  Read-Host "按回车关闭"
  exit
}

Write-Host "系统服务没装上（看 $dst\flylan-agent.log），改成登录后自动启动…" -ForegroundColor Yellow
# 这时程序以登录用户身份运行，要能在这里写日志
$users = (New-Object Security.Principal.SecurityIdentifier("S-1-5-32-545")).Translate([Security.Principal.NTAccount]).Value
icacls $dst /grant "${users}:(OI)(CI)M" /T /Q | Out-Null
$action = New-ScheduledTaskAction -Execute $exe -ArgumentList "-no-service" -WorkingDirectory $dst
$trigger = New-ScheduledTaskTrigger -AtLogOn
$prin = New-ScheduledTaskPrincipal -GroupId $users -RunLevel Highest
$set = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) `
  -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew
Register-ScheduledTask -TaskName "FlyLanAgent" -Action $action -Trigger $trigger -Principal $prin -Settings $set -Force | Out-Null

Start-ScheduledTask -TaskName "FlyLanAgent"
Start-Sleep -Seconds 3
if (Get-Process flylan-agent -ErrorAction SilentlyContinue) {
  Write-Host "安装完成，被控端已在运行（登录后才在线）。控制台应该能看到这台电脑了。" -ForegroundColor Green
} else {
  Write-Host "已安装，但程序没有马上启动。注销后重新登录（或重启）就会运行；有问题看 $dst\flylan-agent.log" -ForegroundColor Yellow
}
Read-Host "按回车关闭"
