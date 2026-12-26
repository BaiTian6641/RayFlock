# SPDX-License-Identifier: Apache-2.0
<#
.SYNOPSIS
    Installs and starts the RayFlock Windows 11 User-Session Tray Worker (default recommended mode).

.DESCRIPTION
    Registers an interactive logon Scheduled Task (Session 1+) so Blender EEVEE Vulkan
    and Win32 GetLastInputInfo() Idle-Only auto-yield work natively without Windows
    Session 0 graphics isolation.

    Also configures persistent OPTIX_CACHE_PATH for RTX/Blackwell PTX JIT shader reuse.
    Note: `rayflock worker` automatically disables Windows 11 EcoQoS (Efficiency Mode)
    on spawned `blender.exe` processes via SetProcessInformation(ProcessPowerThrottling)
    and isolates child processes inside a Win32 Job Object (KILL_ON_JOB_CLOSE).

.EXAMPLE
    .\install-tray-worker.ps1 -ManagerUrl https://192.168.1.10:8443 -Pin 482910

.EXAMPLE
    .\install-tray-worker.ps1 -ManagerUrl https://manager.tailnet.ts.net:8443 -JoinToken rf_join_xxx -VramReserveMB 2048

.EXAMPLE
    .\install-tray-worker.ps1 -Uninstall
#>

[CmdletBinding()]
param(
    [string]$BinaryPath = "",
    [string]$ManagerUrl = "",
    [string]$Pin = "",
    [string]$JoinToken = "",
    [string]$BlenderPath = "",
    [string]$BlenderScriptsDir = (Join-Path $PSScriptRoot "..\..\blender"),
    [string]$OptixCachePath = "$env:LOCALAPPDATA\RayFlock\optix_cache",
    [string]$DataDir = "$env:LOCALAPPDATA\RayFlock\worker",
    [int]$VramReserveMB = 2048,
    [switch]$IdleOnly,
    [switch]$NoStart,
    [switch]$Uninstall
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$TaskName = "RayFlock-Worker-Tray"
$TaskPath = "\RayFlock\"

function Write-Info([string]$Msg) { Write-Host "[RayFlock] $Msg" -ForegroundColor Cyan }
function Write-Ok([string]$Msg)   { Write-Host "[RayFlock] OK: $Msg" -ForegroundColor Green }
function Write-Warn([string]$Msg) { Write-Host "[RayFlock] WARN: $Msg" -ForegroundColor Yellow }

if ($Uninstall) {
    Write-Info "Removing Scheduled Task '$TaskPath$TaskName'..."
    $existing = Get-ScheduledTask -TaskName $TaskName -TaskPath $TaskPath -ErrorAction SilentlyContinue
    if ($null -ne $existing) {
        Stop-ScheduledTask -TaskName $TaskName -TaskPath $TaskPath -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskName $TaskName -TaskPath $TaskPath -Confirm:$false
        Write-Ok "Scheduled Task removed."
    } else {
        Write-Warn "Scheduled Task '$TaskPath$TaskName' was not found."
    }
    Write-Info "Preserved worker config/cache under '$DataDir' and '$OptixCachePath'."
    exit 0
}

# Verify we are in an interactive user session (Session 1+), NOT Session 0.
$currentSessionId = (Get-Process -Id $PID).SessionId
if ($currentSessionId -eq 0) {
    Write-Warn "Current shell is in Windows Session 0. Interactive Tray Worker requires Session 1+."
    Write-Warn "Run this script from a normal desktop PowerShell session, or use install-service-cycles-only.ps1 for headless Cycles-only servers."
}

# Locate rayflock.exe
function Resolve-RayFlockBinary([string]$Explicit) {
    if ($Explicit -and (Test-Path -LiteralPath $Explicit)) {
        return (Resolve-Path -LiteralPath $Explicit).Path
    }
    $cmd = Get-Command "rayflock.exe" -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }

    $candidates = @(
        (Join-Path $env:LOCALAPPDATA "RayFlock\bin\rayflock.exe"),
        (Join-Path $PSScriptRoot "..\..\bin\rayflock.exe"),
        (Join-Path $env:ProgramFiles "RayFlock\rayflock.exe")
    )
    foreach ($c in $candidates) {
        if (Test-Path -LiteralPath $c) {
            return (Resolve-Path -LiteralPath $c).Path
        }
    }
    return ""
}

$resolvedBin = Resolve-RayFlockBinary -Explicit $BinaryPath
if (-not $resolvedBin) {
    throw "rayflock.exe not found. Pass -BinaryPath or place rayflock.exe in PATH or $env:LOCALAPPDATA\RayFlock\bin\rayflock.exe."
}
Write-Ok "Using RayFlock binary: $resolvedBin"

# Create persistent directories
New-Item -ItemType Directory -Force -Path $OptixCachePath | Out-Null
New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
$logDir = Join-Path $DataDir "logs"
New-Item -ItemType Directory -Force -Path $logDir | Out-Null

# Persist OPTIX_CACHE_PATH in User environment so OptiX PTX JIT compiles survive reboots
Write-Info "Configuring persistent OPTIX_CACHE_PATH=$OptixCachePath (User scope)..."
[Environment]::SetEnvironmentVariable("OPTIX_CACHE_PATH", $OptixCachePath, "User")
$env:OPTIX_CACHE_PATH = $OptixCachePath
Write-Ok "OPTIX_CACHE_PATH configured."

if (-not (Test-Path -LiteralPath (Join-Path $BlenderScriptsDir "runtime\probe_node.py"))) {
    throw "Extract the GPL runtime and specify -BlenderScriptsDir."
}
$BlenderScriptsDir = (Resolve-Path -LiteralPath $BlenderScriptsDir).Path
$tokenFile = Join-Path $DataDir "worker.token"
# Keep one-time credentials out of the scheduled task.
if ($Pin -and $JoinToken) {
    throw "Specify either -Pin or -JoinToken, not both."
}
if ($Pin -or $JoinToken) {
    $joinArgs = @("worker", "join", "--data-dir", $DataDir, "--token-file", $tokenFile)
    if ($ManagerUrl) { $joinArgs += @("--manager", $ManagerUrl) }
    if ($Pin)        { $joinArgs += @("--pin", $Pin) }
    if ($JoinToken)  { $joinArgs += @("--join-token", $JoinToken) }

    Write-Info "Pairing worker with RayFlock Manager..."
    & $resolvedBin @joinArgs
    if ($LASTEXITCODE -ne 0) {
        throw "rayflock worker join failed with exit code $LASTEXITCODE."
    }
    Write-Ok "Worker paired successfully; credentials stored under $DataDir."
}

# Build worker launch arguments (Tray mode runs in interactive Session 1+)
$workerArgs = New-Object System.Collections.Generic.List[string]
if (-not (Test-Path -LiteralPath $tokenFile -PathType Leaf)) {
    throw "Enroll the worker using -Pin or -JoinToken."
}
$workerArgs.Add("worker")
$workerArgs.Add("--tray-listen")
$workerArgs.Add("127.0.0.1:18443")
$workerArgs.Add("--token-file")
$workerArgs.Add("`"$tokenFile`"")
$workerArgs.Add("--blender-scripts-dir")
$workerArgs.Add("`"$BlenderScriptsDir`"")
$workerArgs.Add("--data-dir")
$workerArgs.Add("`"$DataDir`"")
$workerArgs.Add("--vram-reserve-mb")
$workerArgs.Add($VramReserveMB.ToString())
if ($ManagerUrl) {
    $workerArgs.Add("--manager")
    $workerArgs.Add("`"$ManagerUrl`"")
}
if ($BlenderPath) {
    $workerArgs.Add("--blender")
    $workerArgs.Add("`"$BlenderPath`"")
}
if ($IdleOnly) {
    $workerArgs.Add("--idle-only")
}
$argString = [string]::Join(" ", $workerArgs)

# Register interactive logon Scheduled Task (Session 1+)
Write-Info "Registering interactive logon Scheduled Task '$TaskPath$TaskName' for $env:USERDOMAIN\$env:USERNAME..."
$action = New-ScheduledTaskAction -Execute $resolvedBin -Argument $argString -WorkingDirectory $DataDir
$trigger = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"
$principal = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType Interactive -RunLevel Limited

# Allow running on battery in Task Scheduler because RayFlock's native power monitor
# cleanly pauses/yields on battery instead of Windows abruptly terminating blender.exe.
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -MultipleInstances IgnoreNew `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1)

Register-ScheduledTask `
    -TaskName $TaskName `
    -TaskPath $TaskPath `
    -Action $action `
    -Trigger $trigger `
    -Principal $principal `
    -Settings $settings `
    -Description "RayFlock User-Session Tray Worker (Interactive Session 1+ for full Cycles + EEVEE Vulkan & Idle-Only)" `
    -Force | Out-Null

Write-Ok "Scheduled Task registered ($TaskPath$TaskName)."
Write-Info "Reminder: rayflock worker automatically disables Windows 11 EcoQoS on child blender.exe processes and binds children to a Win32 Job Object (KILL_ON_JOB_CLOSE)."
Write-Info "Tip: For unattended headless Windows studio workstations that still need EEVEE Vulkan, configure Windows Autologon (Sysinternals) into this user session rather than Session 0."

if (-not $NoStart) {
    Write-Info "Starting RayFlock Tray Worker now..."
    Start-ScheduledTask -TaskName $TaskName -TaskPath $TaskPath
    Write-Ok "RayFlock Tray Worker started in Session $currentSessionId."
}
