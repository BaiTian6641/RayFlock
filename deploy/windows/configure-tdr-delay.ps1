# SPDX-License-Identifier: Apache-2.0
<#
.SYNOPSIS
    Opt-in Windows WDDM TdrDelay / TdrDdiDelay registry helper for heavy Cycles/OptiX frames.

.DESCRIPTION
    Windows WDDM defaults to a 2-second GPU Timeout Detection and Recovery (TdrDelay=2)
    and 5-second DDI timeout (TdrDdiDelay=5). Heavy Cycles/OptiX kernels or initial
    Blackwell (sm_120) shader execution on a display-attached GPU can trigger spurious
    TDR device resets (CUDA_ERROR_LAUNCH_TIMEOUT / VK_ERROR_DEVICE_LOST).

    This opt-in script raises TdrDelay (default 30s) and TdrDdiDelay (default 35s),
    backs up prior values, and provides a clean -Revert switch.

    A SYSTEM REBOOT IS REQUIRED after applying or reverting WDDM TDR settings.

.EXAMPLE
    .\configure-tdr-delay.ps1 -ShowStatus

.EXAMPLE
    .\configure-tdr-delay.ps1 -DelaySeconds 30 -DdiDelaySeconds 35

.EXAMPLE
    .\configure-tdr-delay.ps1 -Revert
#>

[CmdletBinding()]
param(
    [ValidateRange(2, 120)]
    [int]$DelaySeconds = 30,

    [ValidateRange(5, 130)]
    [int]$DdiDelaySeconds = 35,

    [switch]$ShowStatus,
    [switch]$Revert,
    [switch]$Force
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$RegPath = "HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers"
$BackupDir = Join-Path $env:ProgramData "RayFlock"
$BackupFile = Join-Path $BackupDir "tdr-delay-backup.json"

function Test-IsAdministrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-CurrentTdrSettings {
    $props = Get-ItemProperty -LiteralPath $RegPath -ErrorAction SilentlyContinue
    $tdr = if ($null -ne $props -and ($props.PSObject.Properties.Name -contains "TdrDelay")) { [int]$props.TdrDelay } else { $null }
    $ddi = if ($null -ne $props -and ($props.PSObject.Properties.Name -contains "TdrDdiDelay")) { [int]$props.TdrDdiDelay } else { $null }
    return [PSCustomObject]@{
        RegistryPath       = $RegPath
        TdrDelay           = $tdr
        EffectiveTdrDelay  = if ($null -ne $tdr) { "$tdr s (custom)" } else { "2 s (Windows default)" }
        TdrDdiDelay        = $ddi
        EffectiveDdiDelay  = if ($null -ne $ddi) { "$ddi s (custom)" } else { "5 s (Windows default)" }
    }
}

$current = Get-CurrentTdrSettings
if ($ShowStatus) {
    Write-Host "[RayFlock] Current WDDM TDR Registry State:" -ForegroundColor Cyan
    $current | Format-List
    exit 0
}

if (-not (Test-IsAdministrator)) {
    throw "Administrator privileges are required to modify '$RegPath'. Re-run PowerShell as Administrator (or use -ShowStatus for read-only check)."
}

if ($Revert) {
    Write-Host "[RayFlock] Reverting WDDM TdrDelay / TdrDdiDelay settings..." -ForegroundColor Cyan
    if (Test-Path -LiteralPath $BackupFile) {
        $backup = Get-Content -LiteralPath $BackupFile -Raw | ConvertFrom-Json
        if ($null -ne $backup.TdrDelay) {
            Set-ItemProperty -LiteralPath $RegPath -Name "TdrDelay" -Value ([int]$backup.TdrDelay) -Type DWord
            Write-Host "[RayFlock] Restored previous TdrDelay=$($backup.TdrDelay)s from backup." -ForegroundColor Green
        } else {
            Remove-ItemProperty -LiteralPath $RegPath -Name "TdrDelay" -ErrorAction SilentlyContinue
            Write-Host "[RayFlock] Removed custom TdrDelay (restored Windows default 2s)." -ForegroundColor Green
        }
        if ($null -ne $backup.TdrDdiDelay) {
            Set-ItemProperty -LiteralPath $RegPath -Name "TdrDdiDelay" -Value ([int]$backup.TdrDdiDelay) -Type DWord
            Write-Host "[RayFlock] Restored previous TdrDdiDelay=$($backup.TdrDdiDelay)s from backup." -ForegroundColor Green
        } else {
            Remove-ItemProperty -LiteralPath $RegPath -Name "TdrDdiDelay" -ErrorAction SilentlyContinue
            Write-Host "[RayFlock] Removed custom TdrDdiDelay (restored Windows default 5s)." -ForegroundColor Green
        }
        Remove-Item -LiteralPath $BackupFile -Force -ErrorAction SilentlyContinue
    } else {
        Remove-ItemProperty -LiteralPath $RegPath -Name "TdrDelay" -ErrorAction SilentlyContinue
        Remove-ItemProperty -LiteralPath $RegPath -Name "TdrDdiDelay" -ErrorAction SilentlyContinue
        Write-Host "[RayFlock] Removed custom TdrDelay and TdrDdiDelay (restored Windows defaults: 2s / 5s)." -ForegroundColor Green
    }
    Write-Host "[RayFlock] IMPORTANT: Reboot Windows for WDDM TDR changes to take effect." -ForegroundColor Yellow
    exit 0
}

if ($DdiDelaySeconds -lt ($DelaySeconds + 5)) {
    $DdiDelaySeconds = $DelaySeconds + 5
    Write-Host "[RayFlock] Adjusted TdrDdiDelay to ${DdiDelaySeconds}s (recommended >= TdrDelay + 5s)." -ForegroundColor Yellow
}

if (-not $Force) {
    Write-Host "[RayFlock] Current: TdrDelay=$($current.EffectiveTdrDelay), TdrDdiDelay=$($current.EffectiveDdiDelay)" -ForegroundColor Cyan
    Write-Host "[RayFlock] Planned: TdrDelay=${DelaySeconds}s, TdrDdiDelay=${DdiDelaySeconds}s at $RegPath" -ForegroundColor Cyan
    $confirm = Read-Host "Apply WDDM TDR changes? [y/N]"
    if ($confirm -notin @("y", "Y", "yes", "YES")) {
        Write-Host "[RayFlock] Aborted. No registry keys were modified." -ForegroundColor Yellow
        exit 0
    }
}

# Save backup once so -Revert returns to original pre-RayFlock state
New-Item -ItemType Directory -Force -Path $BackupDir | Out-Null
if (-not (Test-Path -LiteralPath $BackupFile)) {
    $backupObj = [PSCustomObject]@{
        SavedAt     = (Get-Date).ToString("o")
        TdrDelay    = $current.TdrDelay
        TdrDdiDelay = $current.TdrDdiDelay
    }
    $backupObj | ConvertTo-Json | Set-Content -LiteralPath $BackupFile -Encoding UTF8
    Write-Host "[RayFlock] Saved pre-change backup to $BackupFile" -ForegroundColor Cyan
}

New-ItemProperty -LiteralPath $RegPath -Name "TdrDelay" -Value $DelaySeconds -PropertyType DWord -Force | Out-Null
New-ItemProperty -LiteralPath $RegPath -Name "TdrDdiDelay" -Value $DdiDelaySeconds -PropertyType DWord -Force | Out-Null

Write-Host "[RayFlock] OK: Configured TdrDelay=${DelaySeconds}s and TdrDdiDelay=${DdiDelaySeconds}s." -ForegroundColor Green
Write-Host "[RayFlock] IMPORTANT: Reboot Windows for WDDM TDR changes to take effect." -ForegroundColor Yellow
Write-Host "[RayFlock] To undo later, run: .\configure-tdr-delay.ps1 -Revert" -ForegroundColor Cyan
