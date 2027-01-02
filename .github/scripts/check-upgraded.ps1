# After the setup program upgraded HTC Fleet: checks that the PC has one HTC
# Fleet, of -Version, whose service runs and answers on its pipe, with the
# htc-fleet (-Sid, its SID before) and settings (-Conf, the SHA-256 of
# 00-install.conf before) it had, with its distribution running, and that
# none of the uninstall's actions ran.
param(
  [Parameter(Mandatory)] [string]$Version,
  [Parameter(Mandatory)] [string]$Sid,
  [Parameter(Mandatory)] [string]$Conf
)
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot\..\..\windows\msi\version.ps1"
$want = ConvertTo-InstallerVersion $Version
$data = "$env:ProgramData\htc-fleet"
$wrong = @()

# Settings, Apps: the setup program, and the MSI that it hides.
$apps = @(Get-ChildItem HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall | Get-ItemProperty |
  Where-Object { $_.DisplayName -eq 'HTC Fleet' })
$apps | Format-List PSChildName, DisplayVersion, SystemComponent, BundleUpgradeCode
$bundles = @($apps | Where-Object { "$($_.BundleUpgradeCode)" -match '25F58966-81DE-4696-AEA6-6338902FA2D3' })
$products = @($apps | Where-Object { -not $_.BundleUpgradeCode })
if ($bundles.Count -ne 1 -or $bundles[0].DisplayVersion -ne $want) {
  $wrong += "Settings, Apps has $($bundles.Count) HTC Fleet setup programs ($($bundles.DisplayVersion -join ', ')), not one of $want"
}
if ($products.Count -ne 1 -or $products[0].DisplayVersion -ne $want) {
  $wrong += "$($products.Count) HTC Fleet MSIs are installed ($($products.DisplayVersion -join ', ')), not one of $want"
}

$service = Get-Service htc-wsl -ErrorAction SilentlyContinue
if (-not $service) { $wrong += 'there is no service htc-wsl' } elseif ($service.Status -ne 'Running') { $wrong += "htc-wsl is $($service.Status)" }
$account = Get-LocalUser htc-fleet -ErrorAction SilentlyContinue
if (-not $account) { $wrong += 'there is no htc-fleet' } elseif ($account.SID.Value -ne $Sid) { $wrong += "htc-fleet is $($account.SID.Value), not $Sid as before" }
$confFile = "$data\config.d\00-install.conf"
if (-not (Test-Path $confFile)) {
  $wrong += "there is no $confFile"
} elseif ((Get-FileHash -Algorithm SHA256 $confFile).Hash -ne $Conf) {
  $wrong += "$confFile changed"
}
if ((Get-ItemProperty 'HKLM:\SOFTWARE\HTC Fleet' -ErrorAction SilentlyContinue).Program -ne "$env:ProgramFiles\htc-fleet\htc-wsl.exe") {
  $wrong += 'HKLM\SOFTWARE\HTC Fleet, Program does not name htc-wsl.exe'
}
if (-not (Get-ItemProperty 'HKLM:\SOFTWARE\HTC Fleet\Service' -ErrorAction SilentlyContinue).Pipe) {
  $wrong += 'HKLM\SOFTWARE\HTC Fleet\Service has no Pipe, where the tray and htc-wsl find the service'
}

# What htc-wsl unregister and htc-wsl remove leave.
foreach ($f in 'unregister.log', 'remove.log') {
  if (Test-Path "$data\log\$f") {
    "== $f"
    Get-Content "$data\log\$f"
    $wrong += "the uninstall's $f is there"
  }
}
# Without the source htc-wsl, Get-WinEvent throws.
$events = @()
try {
  $events = @(Get-WinEvent -FilterHashtable @{ LogName = 'Application'; ProviderName = 'htc-wsl' } -MaxEvents 5 -ErrorAction SilentlyContinue)
} catch {
  $events = @()
}
if ($events) {
  $events | Format-List TimeCreated, Message
  $wrong += 'the uninstall wrote to the Application event log'
}
$log = Get-Content "$data\log\htc-wsl.log" -Raw -ErrorAction SilentlyContinue
if ($log -match 'removed, for the uninstall|the distribution is removed|removing the distribution') {
  $wrong += 'the service removed its distribution, for an uninstall'
}

# The service answers on its pipe, its distribution runs with no problem, and
# htc-zygote is still there, with the fleet's address.
try {
  & "$PSScriptRoot\wait-htc-wsl.ps1"
} catch {
  $wrong += "$_"
}
if ($wrong) { throw "after the upgrade to ${Version}: $($wrong -join '; ')" }
