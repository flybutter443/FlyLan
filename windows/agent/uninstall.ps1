# 卸载 FlyLan 被控端
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Start-Process powershell -Verb RunAs -ArgumentList @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "`"$PSCommandPath`"")
  exit
}
if (Test-Path "C:\FlyLan\flylan-agent.exe") {
  Start-Process -FilePath "C:\FlyLan\flylan-agent.exe" -ArgumentList "-uninstall-service" -Wait -WindowStyle Hidden -ErrorAction SilentlyContinue
}
# 程序不在了也把服务删掉
Stop-Service -Name "FlyLanAgent" -Force -ErrorAction SilentlyContinue
sc.exe delete FlyLanAgent 2>&1 | Out-Null
Get-ScheduledTask -TaskName "FlyLanAgent" -ErrorAction SilentlyContinue | Stop-ScheduledTask -ErrorAction SilentlyContinue
Unregister-ScheduledTask -TaskName "FlyLanAgent" -Confirm:$false -ErrorAction SilentlyContinue
Get-Process flylan-agent -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 800
Get-NetFirewallRule -DisplayName "FlyLan Agent" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
Get-NetFirewallRule -DisplayName "FlyLan Agent LAN" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
Remove-Item "C:\FlyLan" -Recurse -Force -ErrorAction SilentlyContinue
Write-Host "已卸载。" -ForegroundColor Green
Read-Host "按回车关闭"
