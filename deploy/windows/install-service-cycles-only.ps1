# SPDX-License-Identifier: Apache-2.0
<#
.SYNOPSIS
    Installs an OPTIONAL Windows Session 0 Service for RayFlock Worker (Cycles-only).

.DESCRIPTION
    WARNING — SESSION 0 LIMITATION:
    Windows Session 0 isolates services from the interactive WDDM desktop graphics
    session. RayFlock automatically detects Session 0 (ProcessIdToSessionId == 0)
    and masks EEVEE / Vulkan off (eevee_verified = false), restricting this worker
    to Cycles (OptiX / CUDA / CPU) jobs only. Win32 GetLastInputInfo() Idle-Only
    detection is also unavailable in Session 0.

    For interactive workstations or nodes that must render EEVEE Vulkan, use
    deploy\windows\install-tray-worker.ps1 instead.

.EXAMPLE
    .\install-service-cycles-only.ps1 -ManagerUrl https://192.168.1.10:8443 -JoinToken rf_join_xxx -AcceptCyclesOnlyLimitation

.EXAMPLE
    .\install-service-cycles-only.ps1 -Uninstall
#>

[CmdletBinding()]
param(
    [string]$BinaryPath = "",
    [string]$ManagerUrl = "",
    [string]$JoinToken = "",
    [string]$BlenderPath = "",
    [string]$DataDir = "$env:ProgramData\RayFlock\worker",
    [string]$OptixCachePath = "$env:ProgramData\RayFlock\optix_cache",
    [string]$ServiceName = "RayFlockWorkerCyclesOnly",
    [int]$VramReserveMB = 1024,
    [switch]$AcceptCyclesOnlyLimitation,
    [switch]$Uninstall
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

function Test-IsAdministrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

if (-not (Test-IsAdministrator)) {
    throw "Administrator privileges are required to manage Windows Services. Re-run PowerShell as Administrator."
}

function Write-Info([string]$Msg) { Write-Host "[RayFlock] $Msg" -ForegroundColor Cyan }
function Write-Ok([string]$Msg)   { Write-Host "[RayFlock] OK: $Msg" -ForegroundColor Green }
function Write-Warn([string]$Msg) { Write-Host "[RayFlock] WARN: $Msg" -ForegroundColor Yellow }

if ($Uninstall) {
    $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($null -ne $svc) {
        if ($svc.Status -ne "Stopped") {
            Write-Info "Stopping service '$ServiceName'..."
            Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
        }
        Write-Info "Deleting service '$ServiceName'..."
        & sc.exe delete $ServiceName | Out-Null
        Write-Ok "Service '$ServiceName' removed."
    } else {
        Write-Warn "Service '$ServiceName' does not exist."
    }
    Write-Info "Data directory '$DataDir' and OptiX cache '$OptixCachePath' were preserved."
    exit 0
}

Write-Host ""
Write-Host "========================================================================" -ForegroundColor Yellow
Write-Host " WARNING: Windows Session 0 Service Mode — CYCLES ONLY (No EEVEE/Vulkan)" -ForegroundColor Yellow
Write-Host "========================================================================" -ForegroundColor Yellow
Write-Host " - Session 0 auto-masks EEVEE/Vulkan off (eevee_verified = false)."
Write-Host " - Win32 GetLastInputInfo() Idle-Only detection is unavailable."
Write-Host " - For EEVEE Vulkan + Tray Idle-Only, cancel and run:"
Write-Host "     .\deploy\windows\install-tray-worker.ps1"
Write-Host "========================================================================" -ForegroundColor Yellow
Write-Host ""

if (-not $AcceptCyclesOnlyLimitation) {
    $resp = Read-Host "Type 'CYCLES-ONLY' to confirm installing as a Session 0 service"
    if ($resp -ne "CYCLES-ONLY") {
        Write-Info "Aborted. Use install-tray-worker.ps1 for interactive Session 1+ full GPU support."
        exit 1
    }
}

function Resolve-RayFlockBinary([string]$Explicit) {
    if ($Explicit -and (Test-Path -LiteralPath $Explicit)) {
        return (Resolve-Path -LiteralPath $Explicit).Path
    }
    $candidates = @(
        (Join-Path $env:ProgramFiles "RayFlock\rayflock.exe"),
        (Join-Path $PSScriptRoot "..\..\bin\rayflock.exe"),
        (Join-Path $env:LOCALAPPDATA "RayFlock\bin\rayflock.exe")
    )
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c) {
            return (Resolve-Path -LiteralPath $c).Path
        }
    }
    $cmd = Get-Command "rayflock.exe" -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return ""
}

$resolvedBin = Resolve-RayFlockBinary -Explicit $BinaryPath
if (-not $resolvedBin) {
    throw "rayflock.exe not found. Pass -BinaryPath C:\Program Files\RayFlock\rayflock.exe."
}

# Copy binary into Program Files if currently under a user profile path so LocalSystem can execute it reliably
$installDir = Join-Path $env:ProgramFiles "RayFlock"
New-Item -ItemType Directory -Force -Path $installDir | Out-Null
$serviceBin = Join-Path $installDir "rayflock.exe"
if ((Resolve-Path -LiteralPath $resolvedBin).Path -ne $serviceBin) {
    Copy-Item -LiteralPath $resolvedBin -Destination $serviceBin -Force
    Write-Ok "Copied rayflock.exe to $serviceBin"
}

New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
New-Item -ItemType Directory -Force -Path $OptixCachePath | Out-Null

# Persist Machine-level OPTIX_CACHE_PATH so Session 0 LocalSystem service reuses compiled OptiX kernels
Write-Info "Setting Machine-scope OPTIX_CACHE_PATH=$OptixCachePath..."
[Environment]::SetEnvironmentVariable("OPTIX_CACHE_PATH", $OptixCachePath, "Machine")
$env:OPTIX_CACHE_PATH = $OptixCachePath

if ($JoinToken) {
    $joinArgs = @("worker", "join", "--data-dir", $DataDir, "--join-token", $JoinToken)
    if ($ManagerUrl) { $joinArgs += @("--manager", $ManagerUrl) }
    Write-Info "Exchanging single-use join token..."
    & $serviceBin @joinArgs
    if ($LASTEXITCODE -ne 0) {
        throw "rayflock worker join failed with exit code $LASTEXITCODE."
    }
    Write-Ok "Worker joined cluster; credentials persisted in $DataDir."
}

# Build service command line
$binCmd = "`"$serviceBin`" worker --service --cycles-only --data-dir `"$DataDir`" --vram-reserve-mb $VramReserveMB"
if ($ManagerUrl)  { $binCmd += " --manager `"$ManagerUrl`"" }
if ($BlenderPath) { $binCmd += " --blender `"$BlenderPath`"" }

$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($null -ne $existing) {
    Write-Info "Updating existing service '$ServiceName'..."
    Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
    & sc.exe config $ServiceName binPath= $binCmd start= auto | Out-Null
} else {
    Write-Info "Creating Windows Service '$ServiceName'..."
    New-Service `
        -Name $ServiceName `
        -BinaryPathName $binCmd `
        -DisplayName "RayFlock Render Worker (Session 0 — Cycles Only)" `
        -Description "RayFlock distributed Blender worker running in Session 0 (EEVEE/Vulkan auto-masked; Cycles OptiX/CUDA/CPU only)." `
        -StartupType Automatic | Out-Null
}

# Configure automatic restart on failure
& sc.exe failure $ServiceName reset= 86400 actions= restart/5000/restart/15000/restart/30000 | Out-Null

Write-Info "Starting service '$ServiceName'..."
Start-Service -Name $ServiceName
$svcState = (Get-Service -Name $ServiceName).Status
Write-Ok "Service '$ServiceName' is $svcState (Cycles-only; Win11 EcoQoS auto-disabled + Job Object supervision active)."
