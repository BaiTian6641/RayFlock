# SPDX-License-Identifier: Apache-2.0
<#
.SYNOPSIS
    Installs an OPTIONAL Windows Session 0 Service for RayFlock Worker (Cycles-only).

.DESCRIPTION
    Install NSSM in an administrator-controlled directory and pass -NssmPath
    or put nssm.exe on PATH. NSSM owns the Windows service lifecycle and starts
    the console worker. Extract the GPL runtime into C:\Program Files\RayFlock.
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
    [string]$Pin = "",
    [string]$NssmPath = "nssm.exe",
    [string]$BlenderScriptsDir = "$env:ProgramFiles\RayFlock\blender",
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

$nssm = (Get-Command $NssmPath -CommandType Application -ErrorAction Stop).Source
if (-not (Test-Path -LiteralPath (Join-Path $BlenderScriptsDir "runtime\probe_node.py"))) {
    throw "Extract the GPL runtime and specify -BlenderScriptsDir."
}
$BlenderScriptsDir = (Resolve-Path -LiteralPath $BlenderScriptsDir).Path
if ($Pin -and $JoinToken) { throw "Specify either -Pin or -JoinToken." }
$existing = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
if ($existing -and $existing.Status -ne "Stopped") {
    Stop-Service -Name $ServiceName -ErrorAction Stop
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

# Restrict enrollment and TOFU state to administrators and the service identity.
& icacls.exe $DataDir /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
if ($LASTEXITCODE -ne 0) { throw "Could not protect the service data directory." }
$tokenFile = Join-Path $DataDir "worker.token"
if ($JoinToken -or $Pin) {
    $joinArgs = @("worker", "join", "--data-dir", $DataDir, "--token-file", $tokenFile)
    if ($ManagerUrl) { $joinArgs += @("--manager", $ManagerUrl) }
    if ($Pin) { $joinArgs += @("--pin", $Pin) }
    if ($JoinToken) { $joinArgs += @("--join-token", $JoinToken) }
    & $serviceBin @joinArgs
    if ($LASTEXITCODE -ne 0) { throw "rayflock worker join failed." }
}
if (-not (Test-Path -LiteralPath $tokenFile -PathType Leaf)) {
    throw "Enroll the worker using -Pin or -JoinToken."
}

# Only NSSM implements the Service Control Manager protocol. Store the quoted
# argument string directly as REG_SZ to preserve spaces on Windows PowerShell 5.
if ($existing) {
    & sc.exe config $ServiceName binPath= ("`"$nssm`"") start= auto | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Cannot configure NSSM service wrapper." }
} else {
    & $nssm install $ServiceName $serviceBin
    if ($LASTEXITCODE -ne 0) { throw "NSSM installation failed." }
}

$workerArgs = "worker --cycles-only --idle-only=false --data-dir `"$DataDir`" --token-file `"$tokenFile`" --blender-scripts-dir `"$BlenderScriptsDir`" --vram-reserve-mb $VramReserveMB"
if ($ManagerUrl) { $workerArgs += " --manager `"$ManagerUrl`"" }
if ($BlenderPath) { $workerArgs += " --blender `"$BlenderPath`"" }
$params = "HKLM:\SYSTEM\CurrentControlSet\Services\$ServiceName\Parameters"
if (-not (Test-Path $params)) { New-Item -Path $params | Out-Null }
Set-ItemProperty -Path $params -Name Application -Value $serviceBin
Set-ItemProperty -Path $params -Name AppDirectory -Value $DataDir
Set-ItemProperty -Path $params -Name AppParameters -Value $workerArgs
New-ItemProperty -Path $params -Name AppEnvironmentExtra -PropertyType MultiString `
    -Value @("OPTIX_CACHE_PATH=$OptixCachePath") -Force | Out-Null
Set-Service -Name $ServiceName -StartupType Automatic
Start-Service -Name $ServiceName
Write-Ok "NSSM started $ServiceName with the Cycles-only worker."
