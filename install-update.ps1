# Update NetSplit without replacing an existing config.json.
# Usage: powershell -NoProfile -ExecutionPolicy Bypass -File .\install-update.ps1 -SourceDir <built tree> -InstallDir C:\Users\UID05232\NetSplit
param(
  [Parameter(Mandatory = $true)][string]$SourceDir,
  [string]$InstallDir = (Join-Path $env:USERPROFILE 'NetSplit')
)

$ErrorActionPreference = 'Stop'
$exeSrc = Join-Path $SourceDir 'NetSplit.exe'
if (-not (Test-Path -LiteralPath $exeSrc)) {
  $exeSrc = Join-Path $SourceDir 'NetSplit-v120.exe'
}
if (-not (Test-Path -LiteralPath $exeSrc)) { throw "missing NetSplit.exe in $SourceDir" }

New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
Get-Process NetSplit -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Seconds 1
Copy-Item -LiteralPath $exeSrc -Destination (Join-Path $InstallDir 'NetSplit.exe') -Force

$liveConfig = Join-Path $InstallDir 'config.json'
$newConfig = Join-Path $SourceDir 'config.json'
if (Test-Path -LiteralPath $liveConfig) {
  Write-Output "KEEP_CONFIG $liveConfig"
} elseif (Test-Path -LiteralPath $newConfig) {
  Copy-Item -LiteralPath $newConfig -Destination $liveConfig
  Write-Output "NEW_CONFIG $liveConfig"
} else {
  throw "no config.json to install"
}

$srcDest = Join-Path $InstallDir 'src'
if (Test-Path -LiteralPath $srcDest) { Remove-Item -LiteralPath $srcDest -Recurse -Force }
Copy-Item -LiteralPath $SourceDir -Destination $srcDest -Recurse -Force
Write-Output "UPDATED $InstallDir"
