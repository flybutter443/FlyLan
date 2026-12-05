# 启动 FlyLan 独立服务器。第一次运行会请求管理员权限放行 TCP 9300。
$ErrorActionPreference = "Stop"
$dir = Split-Path -Parent $PSCommandPath
$exe = Join-Path $dir "flylan-server.exe"
if (-not (Get-NetFirewallRule -DisplayName "FlyLan Server" -ErrorAction SilentlyContinue)) {
  $principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
  if ($principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    New-NetFirewallRule -DisplayName "FlyLan Server" -Direction Inbound -Program $exe -Protocol TCP -LocalPort 9300 -Action Allow -Profile Any | Out-Null
  } else {
    Start-Process powershell -Verb RunAs -Wait -ArgumentList @("-NoProfile", "-Command",
      "New-NetFirewallRule -DisplayName 'FlyLan Server' -Direction Inbound -Program '$exe' -Protocol TCP -LocalPort 9300 -Action Allow -Profile Any | Out-Null")
  }
}
Set-Location $dir
& $exe -addr ":9300" -data (Join-Path $dir "data")
Read-Host "服务器已停止，按回车关闭"
