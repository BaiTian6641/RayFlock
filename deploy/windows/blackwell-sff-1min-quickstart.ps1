# SPDX-License-Identifier: Apache-2.0
<#
.SYNOPSIS
    1-Minute Turnkey Quickstart for Windows 11 NVIDIA RTX PRO 4000 Blackwell SFF Workstations.

.DESCRIPTION
    Validates hardware & software readiness for NVIDIA RTX PRO 4000 Blackwell SFF
    (sm_120, 24 GB GDDR7 ECC, 70W TDP, Vulkan 1.4), blocks known incompatible Blender
    versions (5.3.0 #166913/#166795 and 4.2 LTS), enforces R580+ driver for Blender 5.3.1
    CUDA 13, checks ECC errors and WDDM TdrDelay, configures persistent OPTIX_CACHE_PATH,
    joins the RayFlock cluster via --pin or --join-token, and launches the User-Session
    Tray Worker (Session 1+ for full Cycles OptiX + EEVEE Vulkan + Idle-Only).

.EXAMPLE
    .\blackwell-sff-1min-quickstart.ps1 -ManagerUrl https://192.168.8.10:8443 -Pin 482910

.EXAMPLE
    .\blackwell-sff-1min-quickstart.ps1 -ManagerUrl https://192.168.8.10:8443 -JoinToken rf_join_xxx -IdleOnly
#>

[CmdletBinding()]
param(
    [string]$ManagerUrl = "",
    [string]$Pin = "",
    [string]$JoinToken = "",
    [string]$BlenderPath = "",
    [string]$BinaryPath = "",
    [string]$OptixCachePath = "$env:LOCALAPPDATA\RayFlock\optix_cache",
    [int]$VramReserveMB = 2048,
    [switch]$IdleOnly,
    [switch]$SkipProbe
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

function Write-Step([string]$Msg) { Write-Host "`n==> $Msg" -ForegroundColor Cyan }
function Write-Ok([string]$Msg)   { Write-Host "  [OK]   $Msg" -ForegroundColor Green }
function Write-Warn([string]$Msg) { Write-Host "  [WARN] $Msg" -ForegroundColor Yellow }
function Write-Fail([string]$Msg) { Write-Host "  [FAIL] $Msg" -ForegroundColor Red }

Write-Host "========================================================================" -ForegroundColor Cyan
Write-Host " RayFlock — Windows 11 RTX PRO 4000 Blackwell SFF 1-Minute Quickstart" -ForegroundColor Cyan
Write-Host "========================================================================" -ForegroundColor Cyan

# Step 1: Locate Blender executable and enforce Blackwell version gate
Write-Step "Step 1/5 — Checking Blender version (Blackwell hard gate)"

function Find-BlenderExe([string]$Explicit) {
    if ($Explicit -and (Test-Path -LiteralPath $Explicit)) {
        return (Resolve-Path -LiteralPath $Explicit).Path
    }
    $cmd = Get-Command "blender.exe" -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    foreach ($ver in @("5.3", "5.2", "5.1", "5.0", "4.5")) {
        $cand = Join-Path $env:ProgramFiles "Blender Foundation\Blender $ver\blender.exe"
        if (Test-Path -LiteralPath $cand) { return $cand }
    }
    return ""
}

$blenderExe = Find-BlenderExe -Explicit $BlenderPath
if (-not $blenderExe) {
    Write-Fail "Blender executable not found."
    throw "Install Blender 5.3.1+ (recommended), 5.2 LTS, or 4.5 LTS and re-run (or pass -BlenderPath)."
}

$verLine = (& $blenderExe --version | Select-Object -First 1)
if ($verLine -notmatch 'Blender\s+(\d+)\.(\d+)\.(\d+)') {
    throw "Could not parse Blender version from: $verLine"
}
$bMaj = [int]$Matches[1]
$bMin = [int]$Matches[2]
$bPat = [int]$Matches[3]
$bVer = "$bMaj.$bMin.$bPat"

if ($bMaj -eq 5 -and $bMin -eq 3 -and $bPat -eq 0) {
    Write-Fail "Blender 5.3.0 is BLOCKED on NVIDIA Blackwell (upstream bugs #166913 / #166795)."
    throw "Upgrade to Blender 5.3.1+ or 5.2 LTS before joining a Blackwell worker."
}
if ($bMaj -lt 4 -or ($bMaj -eq 4 -and $bMin -lt 4)) {
    Write-Fail "Blender $bVer (e.g. stock 4.2 LTS) does not support Blackwell sm_120 Cycles OptiX."
    throw "Install Blender 5.3.1+, 5.2 LTS, or 4.5 LTS."
}
Write-Ok "Certified Blender $bVer detected at $blenderExe"

# Step 2: Run blackwell_probe.py (E10) and validate GPU driver, 70W envelope, ECC
Write-Step "Step 2/5 — Probing NVIDIA RTX PRO 4000 Blackwell SFF hardware & driver"

$probeScript = Join-Path $PSScriptRoot "..\..\scripts\m0\blackwell_probe.py"
$probeJsonPath = Join-Path $env:TEMP "rayflock_blackwell_probe.json"

$pythonCmd = $null
foreach ($py in @("python", "python3", "py")) {
    $c = Get-Command $py -ErrorAction SilentlyContinue
    if ($c) { $pythonCmd = $c.Source; break }
}

if (-not $SkipProbe -and $pythonCmd -and (Test-Path -LiteralPath $probeScript)) {
    $pyArgs = @($probeScript, "--blender", $blenderExe, "--json-out", $probeJsonPath)
    if ([System.IO.Path]::GetFileNameWithoutExtension($pythonCmd) -eq "py") {
        $pyArgs = @("-3") + $pyArgs
    }
    Write-Host "  Running scripts\m0\blackwell_probe.py ..."
    & $pythonCmd @pyArgs | Out-Null
    if (Test-Path -LiteralPath $probeJsonPath) {
        $report = Get-Content -LiteralPath $probeJsonPath -Raw | ConvertFrom-Json
        if (-not $report.nvidia.available) {
            Write-Fail "nvidia-smi not available: $($report.nvidia.error)"
            throw "Install NVIDIA RTX Enterprise / Studio R580+ driver for Blackwell."
        }
        foreach ($gpu in $report.nvidia.gpus) {
            $name = $gpu.raw.name
            $drv = $gpu.raw.driver_version
            $drvMaj = [int]$gpu.driver_major
            $vram = $gpu.raw.'memory.total'
            $pwrLim = $gpu.raw.'power.limit'
            Write-Host "  GPU: $name | VRAM: ${vram} MiB | Driver: $drv | Limit: ${pwrLim}W"
            if ([int]$gpu.ecc_uncorrected -gt 0) {
                Write-Fail "Uncorrected ECC errors detected ($($gpu.ecc_uncorrected))! Hardware check required."
                throw "Refusing to onboard GPU with uncorrected ECC faults."
            }
            if ($bMaj -ge 5 -and $bMin -ge 3 -and $drvMaj -lt 580) {
                Write-Fail "Driver $drv < R580. Blender $bVer requires R580+ (CUDA 13) on Blackwell."
                throw "Upgrade NVIDIA driver to R580+."
            } elseif ($drvMaj -lt 570) {
                Write-Fail "Driver $drv < R570. Blackwell sm_120 requires R570+ (R580+ for Blender 5.3.1)."
                throw "Upgrade NVIDIA driver to R580+."
            } else {
                Write-Ok "NVIDIA Driver $drv satisfies Blackwell CUDA 13 / OptiX gate."
            }
            if ($gpu.sw_power_cap_healthy_envelope) {
                Write-Ok "70W SwPowerCap active — healthy normal SFF workstation power envelope."
            }
            if ($gpu.hw_thermal_slowdown) {
                Write-Warn "HwThermalSlowdown active — check SFF workstation chassis airflow."
            }
        }
        if ($report.windows_session.applicable -and $report.windows_session.tdr_delay -lt 10) {
            Write-Warn "WDDM TdrDelay is $($report.windows_session.tdr_delay)s (default 2s). For heavy Cycles frames, optionally run:"
            Write-Host "         .\deploy\windows\configure-tdr-delay.ps1 -DelaySeconds 30" -ForegroundColor Gray
        }
    }
} else {
    Write-Warn "Skipping blackwell_probe.py (Python or script unavailable); verifying directly via nvidia-smi..."
    $smiOut = & nvidia-smi --query-gpu=name,driver_version,memory.total,ecc.errors.uncorrected.aggregate.total --format=csv,noheader,nounits
    if ($LASTEXITCODE -ne 0) { throw "nvidia-smi failed. Verify NVIDIA R580+ driver installation." }
    foreach ($line in ($smiOut -split "`r?`n" | Where-Object { $_.Trim() -ne "" })) {
        $cols = $line -split "," | ForEach-Object { $_.Trim() }
        $drvMaj = [int](($cols[1] -split "\.")[0])
        if ($bMaj -ge 5 -and $bMin -ge 3 -and $drvMaj -lt 580) {
            throw "Driver $($cols[1]) < R580 required for Blender $bVer CUDA 13 on Blackwell."
        }
        if ($cols[3] -match '^\d+$' -and [int]$cols[3] -gt 0) {
            throw "Uncorrected ECC errors detected ($($cols[3])) on $($cols[0])."
        }
        Write-Ok "GPU verified: $($cols[0]) | Driver $($cols[1]) | VRAM $($cols[2]) MiB | ECC errors: $($cols[3])"
    }
}

# Step 3: Persistent OPTIX_CACHE_PATH
Write-Step "Step 3/5 — Persisting OPTIX_CACHE_PATH (avoids repeat 10-min cold PTX JIT warmup)"
New-Item -ItemType Directory -Force -Path $OptixCachePath | Out-Null
[Environment]::SetEnvironmentVariable("OPTIX_CACHE_PATH", $OptixCachePath, "User")
$env:OPTIX_CACHE_PATH = $OptixCachePath
Write-Ok "OPTIX_CACHE_PATH=$OptixCachePath"

# Step 4: Install & Start Interactive User-Session Tray Worker
Write-Step "Step 4/5 — Installing & starting User-Session Tray Worker (Session 1+)"
$trayInstaller = Join-Path $PSScriptRoot "install-tray-worker.ps1"
if (-not (Test-Path -LiteralPath $trayInstaller)) {
    throw "Missing $trayInstaller"
}

$trayParams = @{
    BlenderPath    = $blenderExe
    OptixCachePath = $OptixCachePath
    VramReserveMB  = $VramReserveMB
}
if ($BinaryPath) { $trayParams["BinaryPath"] = $BinaryPath }
if ($ManagerUrl) { $trayParams["ManagerUrl"] = $ManagerUrl }
if ($Pin)        { $trayParams["Pin"]        = $Pin }
if ($JoinToken)  { $trayParams["JoinToken"]  = $JoinToken }
if ($IdleOnly)   { $trayParams["IdleOnly"]   = $true }

& $trayInstaller @trayParams

# Step 5: Summary
Write-Step "Step 5/5 — Blackwell SFF Workstation Ready"
Write-Ok "Node is registered as an interactive User-Session Tray Worker (Cycles OptiX + EEVEE Vulkan)."
Write-Host "  - First Cycles OptiX frame compiles Blackwell sm_120 PTX kernels into OPTIX_CACHE_PATH (up to 10-min grace window); subsequent jobs start immediately."
Write-Host "  - Run 'rayflock doctor' anytime to verify TLS, VRAM budget, and export a redacted diagnostics bundle."
if ($ManagerUrl) {
    Write-Host "  - Open RayFlock Monitor: $ManagerUrl" -ForegroundColor Green
}
