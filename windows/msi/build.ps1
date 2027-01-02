# Builds htc-fleet-wsl-VERSION-x64-unsigned.msi from what "make windows" put in
# bin\windows: htc-wsl.exe, htc-fleet-tray.exe and htc-fleet-wsl.tar.gz. With
# -Setup it also builds the setup program around it,
# htc-fleet-setup-VERSION-x64-unsigned.exe, with the release keys of
# keys\ci.pub and keys\offline.pub. Needs WiX 5.0.2:
#   dotnet tool install --global wix --version 5.0.2
# For -Setup it adds WiX's extensions for bundles and its Util extension, of
# the same version, to the user's cache of extensions.
#
# With -Signed the names lack "-unsigned"; the release workflow's job
# windows-sign signs each file before the next one packs it. With -Msi FILE,
# -Setup builds no MSI and puts that one in the setup program.
#
# Settings, Apps shows the installer's version: 0.1.1018 for v0.1.1-rc.18.
#
#   windows\msi\build.ps1 -Version 1.2.3 [-Setup [-Msi FILE]] [-Signed] [-BinDir bin\windows] [-Out DIR]
param(
    [Parameter(Mandatory)] [string]$Version,
    [switch]$Setup,
    [string]$Msi,
    [switch]$Signed,
    [string]$BinDir = 'bin\windows',
    [string]$Out = 'bin\windows'
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$root = Join-Path $here '..\..'
if ($Msi -and -not $Setup) { throw '-Msi goes with -Setup' }

$wixVersion = '5.0.2'
$wix = "$(wix --version)"
if ($LASTEXITCODE -ne 0 -or $wix -notmatch "^$([regex]::Escape($wixVersion))(\+|$)") {
    throw "this needs WiX $wixVersion, not $wix`: dotnet tool install --global wix --version $wixVersion"
}

# The MSI and the setup program carry the same version, in which the third
# number holds the release candidate, so that each release upgrades the one
# before: v0.1.1-rc.18 is 0.1.1018 and v0.1.1 is 0.1.1999. version.ps1 says
# how, and refuses what does not fit.
. (Join-Path $here 'version.ps1')
$msiVersion = ConvertTo-InstallerVersion $Version
$suffix = if ($Signed) { '' } else { '-unsigned' }

New-Item -ItemType Directory -Force $Out | Out-Null
$BinDir = (Resolve-Path $BinDir).Path
$Out = (Resolve-Path $Out).Path
Copy-Item -Force (Join-Path $root 'LICENSE') (Join-Path $BinDir 'LICENSE.txt')

if ($Msi) {
    $Msi = (Resolve-Path $Msi).Path
} else {
    $Msi = Join-Path $Out "htc-fleet-wsl-$Version-x64$suffix.msi"
    wix build -arch x64 -d "Version=$msiVersion" -d "BinDir=$BinDir" -o $Msi (Join-Path $here 'htc-fleet-wsl.wxs')
    if ($LASTEXITCODE -ne 0) { throw "wix build failed with $LASTEXITCODE" }
    Write-Host $Msi
}
if (-not $Setup) { return }

$keys = @(Get-Content (Join-Path $root 'keys\ci.pub'), (Join-Path $root 'keys\offline.pub') |
    ForEach-Object { $_.Trim() } | Where-Object { $_ }) -join ','
# WiX's extensions for bundles and for searches. Their files are not named
# after their packages, so wix build cannot find them by the packages' names:
# it gets the files' paths.
$cache = if ($env:WIX_EXTENSIONS) { $env:WIX_EXTENSIONS } else { $env:USERPROFILE }
function Get-Extension([string]$name) {
    wix extension add -g "$name/$wixVersion" | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "wix extension add $name failed with $LASTEXITCODE" }
    $dir = Join-Path $cache ".wix\extensions\$name\$wixVersion\wixext5"
    $found = @(Get-ChildItem $dir -Filter '*.wixext.dll')
    if ($found.Count -ne 1) { throw "$dir has $($found.Count) extensions, not one" }
    $found[0].FullName
}
$bal = Get-Extension 'WixToolset.Bal.wixext'
$util = Get-Extension 'WixToolset.Util.wixext'

# Signed, the bundle's engine is signed before the whole: wix burn detach,
# then reattach.
$exe = Join-Path $Out "htc-fleet-setup-$Version-x64$suffix.exe"
wix build -arch x64 -ext $bal -ext $util -d "Version=$msiVersion" -d "BinDir=$BinDir" -d "Msi=$Msi" -d "ReleaseKeys=$keys" `
    -d "Theme=$(Join-Path $here 'setup-theme.xml')" `
    -o $exe (Join-Path $here 'htc-fleet-setup.wxs')
if ($LASTEXITCODE -ne 0) { throw "wix build of the setup program failed with $LASTEXITCODE" }
Write-Host $exe
