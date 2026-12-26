<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock Operator & Studio Onboarding Guide (English)

This guide covers installation, node pairing, TLS/Tailscale networking, worker policies, and troubleshooting for RayFlock across **Blender 4.2 LTS – 5.3.1+** on macOS (Apple Silicon Metal), Linux (NVIDIA OptiX/Vulkan and AMD HIP/Vulkan), and Windows 11.

---

## 1. Quick Start (`rayflock up` or Desktop Apps)

A single CGo-free Go binary (`rayflock`) bundles the **Manager**, **Worker**, **Local Companion**, **Worker Tray**, **CLI**, and embedded **RayFlock Monitor Web UI**. On macOS (`RayFlock Controller.app` / `RayFlock Worker.app`) and Windows (`RayFlock-Controller.exe` / `RayFlock-Worker.exe`), standalone desktop apps wrap the same binary and bundled runtime.

### 1.1 Start a workstation

Install the CLI and Blender. Download `rayflock_blender_runtime.tar.gz` or `rayflock_blender_runtime.zip` from the same release and extract it on each worker. The GPL runtime is separate from the Apache-licensed CLI and the Blender extension. A source checkout already has the `blender/` directory. For local packaging use `make runtime`.

```bash
tar -xzf rayflock_blender_runtime.tar.gz
rayflock up --data-dir "$HOME/.local/share/rayflock" --blender-scripts-dir "$PWD/blender" --idle-only=false
```

`rayflock up` defaults to Idle-Only (120 s threshold) on interactive desktops; passing `--idle-only=false` lets the local worker accept jobs while you work.

Open `https://127.0.0.1:8443` and enter the initial admin token under **Connection & Token**. Save it securely when first printed. Demo Mode is off by default. Enabling it simulates jobs locally until you exit the demo or reload the page.

`up` starts a Manager with SQLite WAL and CAS, a local worker, the tray UI and Companion. It advertises `_rayflock._tcp.local.` via mDNS. For a dedicated Manager, run `rayflock manager --listen 0.0.0.0:8443 --data-dir /var/lib/rayflock/manager`. CAS lives under the Manager data directory.

### 1.2 Connect the Blender extension

Install `rayflock_blender_extension.zip` using **Edit -> Preferences -> Get Extensions -> Install from Disk** and enable RayFlock. When `rayflock up` or `RayFlock Controller.app` is running locally, the extension auto-discovers `companion.json` and connects without manual configuration. Leave **Companion URL** blank unless overriding a custom endpoint; keep `companion.json` private because it contains the local IPC bearer token. For linked `.blend` libraries, UDIMs, sequences, caches, or custom `$OCIO` configurations, set **RayFlock Scripts** in addon preferences to the absolute path of the extracted `blender/` directory.

Both `up` and `companion` write this file under `$XDG_CONFIG_HOME/rayflock/` or `~/.config/rayflock/` on Linux and macOS, and `%APPDATA%\rayflock\` on Windows. Override it with `--discovery-file PATH`. With a remote Manager, run `rayflock companion --manager https://192.168.8.10:8443` with a client credential in `RAYFLOCK_TOKEN`. Run only one Companion per discovery path.

---

## 2. Pairing workers and managing tokens

The Manager database stores token hashes. For restart, `up` stores separate internal worker and client credentials in `<data-dir>/internal_creds.json` (0600). The six-digit PIN printed on startup is reserved for one external worker and expires after 30 minutes.

On an administrator's machine, set `RAYFLOCK_TOKEN` to the admin credential in a private shell. Use either the startup PIN or one of these commands to issue a fresh credential.

```bash
export RAYFLOCK_MANAGER=https://192.168.8.10:8443
rayflock token pin --ttl 10m
rayflock token create --role join --subject rtx4000-bw-01 --ttl 30m
rayflock token list
rayflock token revoke "$TOKEN_ID"
```

On the worker, use the actual PIN in place of `482910`. Alternatively, replace `--pin 482910` with `--join-token "$RAYFLOCK_JOIN_TOKEN"`. Supply the fingerprint from the Manager console with `--tls-fp` if available. Use the same state directory, token file and worker ID on subsequent starts.

```bash
export RAYFLOCK_MANAGER=https://192.168.8.10:8443
export RAYFLOCK_DATA_DIR="$HOME/.local/share/rayflock/worker"
export RAYFLOCK_BLENDER_SCRIPTS="$PWD/blender"
rayflock worker join --manager "$RAYFLOCK_MANAGER" --pin 482910 \
  --data-dir "$RAYFLOCK_DATA_DIR" --token-file "$RAYFLOCK_DATA_DIR/worker.token"
rayflock worker --manager "$RAYFLOCK_MANAGER" --data-dir "$RAYFLOCK_DATA_DIR" \
  --token-file "$RAYFLOCK_DATA_DIR/worker.token" --blender-scripts-dir "$RAYFLOCK_BLENDER_SCRIPTS"
```

`worker join` writes an `rf_wrk_` credential together with the Manager URL, worker ID, certificate fingerprint, and admin public keys into `worker.token` (`0600`) and exits. `worker` can also enroll on first start using `RAYFLOCK_PIN` or `RAYFLOCK_JOIN_TOKEN`. Clear the one-time secret after enrollment. The default paths are `<data-dir>/worker.token` and `<data-dir>/cache`. To switch Manager URL or worker ID, run `worker join` again. For a pre-issued worker credential use `--token` or `RAYFLOCK_TOKEN`. Omit the Manager URL and unset `RAYFLOCK_MANAGER` to discover a Manager over mDNS.

To submit a staged scene from a client, run `rayflock render --manifest /path/to/stage/manifest.json` with the Manager URL and client token configured. Keep the sibling `blobs/` tree or the files at their manifest paths. The CLI checks every file before uploading.

---

## 3. Networking, TLS TOFU and Tailscale

### 3.1 Trust on first use

The Manager uses HTTPS/WSS by default and generates a self-signed certificate unless you pass both `--tls-cert` and `--tls-key`. Clients can use `--ca-cert` with an internal CA. Verify the first connection using a trusted copy of the Manager fingerprint. The CLI compares the certificate with any supplied or discovered fingerprint and saves the leaf SHA-256 by host and port in `known_managers.json` (0600). Workers keep this file in their data directory. Other CLI clients use the RayFlock configuration directory. On `TOFU fingerprint mismatch`, stop and confirm the change with the operator. For an authorized certificate rotation, update the affected `known_managers.json` entry with the verified new digest and re-enroll workers with the new fingerprint (`rayflock worker join`).

### 3.2 Tailscale / Multi-Subnet Deployment
mDNS (`_rayflock._tcp.local.`) is confined to a single Layer-2 LAN broadcast domain. When connecting remote studio workstations or home RTX nodes over **Tailscale**:
1. Bind Manager on `0.0.0.0:8443` (or your Tailscale MagicDNS IP) and optionally provision a Tailscale HTTPS cert (`tailscale cert <host>.tailnet.ts.net`).
2. Pass `--manager https://<host>.tailnet.ts.net:8443` explicitly when joining workers (bypassing mDNS).
3. RayFlock CAS uses **Zstd streaming** + **chunked resumable uploads (`>64 MiB`)** + SHA-256 deduplication so large `.blend`, UDIM, and OpenVDB assets transfer once across your tailnet and stay cached locally on remote workers.

---

## 4. Blackwell Worker Setup (NVIDIA RTX PRO 4000 Blackwell SFF)

The **NVIDIA RTX PRO 4000 Blackwell SFF** (`sm_120`, 24 GB GDDR7 ECC, 70 W SFF TDP, Vulkan 1.4) is a tested target in RayFlock. Recommended Blender and driver versions are listed below; the onboarding scripts run preliminary checks (blocking `<4.4` and `5.3.0`), and final eligibility is determined by the worker runtime probe (`blender/adapters/compat.py`, which also blocks 4.4 and 5.0–5.1 on Blackwell).

### Hardware & Software Prerequisites
| Requirement | Certified Value | Notes |
| :--- | :--- | :--- |
| **Blender Version** | **5.3.1+** *(recommended)*, **5.2 LTS**, or **4.5 LTS** | **5.3.0** (`#166913`/`#166795`), **4.2–4.4**, and **5.0–5.1** are blocked by the Blender adapter on Blackwell. |
| **NVIDIA Driver** | **R580+** for Blender 5.3.1 (CUDA 13); **R570+** for 4.5 / 5.2 LTS | Tested on Fedora 44 with Driver `620.85.02`. |
| **Power & Thermal** | `70 W` TDP (`SwPowerCap` classified healthy) | `SwPowerCap` is normal on a 70 W SFF board; `HwThermalSlowdown` triggers a warning. |
| **ECC Integrity** | `0` uncorrected ECC errors | Any uncorrected ECC error (`> 0`) isolates the GPU (`ecc_fault`). |
| **OptiX Cache** | Persistent `OPTIX_CACHE_PATH` | First Cycles OptiX run can take several minutes for `sm_120` PTX JIT; keeping the cache directory reduces subsequent compilation time. |

### 4.1 Windows 11 Onboarding
Run from a normal **interactive Desktop PowerShell** (Session 1+, not Session 0):

```powershell
# 1. Generate a 6-digit PIN on Manager (or copy rf_join_... from Web Monitor)
# 2. Run the 1-minute Blackwell SFF quickstart on the Windows 11 workstation:
.\deploy\windows\blackwell-sff-1min-quickstart.ps1 `
    -ManagerUrl https://192.168.8.10:8443 `
    -Pin 482910 `
    -VramReserveMB 2048 `
    -IdleOnly
```

What this script does:
1. Checks that Blender is not `<4.4` or `5.3.0` (final version eligibility is enforced by the runtime probe).
2. Runs [`scripts/m0/blackwell_probe.py`](../scripts/m0/blackwell_probe.py) to check the NVIDIA driver, VRAM, `SwPowerCap`, and ECC error counters.
3. Reads the current WDDM `TdrDelay` setting for diagnostics.
4. Persists `OPTIX_CACHE_PATH` (`%LOCALAPPDATA%\RayFlock\optix_cache`) in the User environment.
5. Registers and starts the **Interactive User-Session Tray Worker** (`RayFlock-Worker-Tray`) so **Cycles OptiX**, **EEVEE Vulkan**, and **`GetLastInputInfo()` Idle-Only** work in Session 1+, while `rayflock worker` disables Win11 **EcoQoS** and wraps `blender.exe` in a Win32 Job Object (`KILL_ON_JOB_CLOSE`).

### 4.2 Linux (Fedora 44 / Ubuntu 24.04) Onboarding
Tested on **Fedora 44 + RTX PRO 4000 Blackwell SFF**:

```bash
# Option 1: Interactive foreground test (fastest verification)
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --pin 482910

# Option 2: Headless production systemd service (recommended for dedicated workstations)
sudo ./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token "$RAYFLOCK_JOIN_TOKEN" \
    --mode systemd

# Option 3: NVIDIA Docker container (ships certified Blender 5.3.1, zero Xvfb)
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token "$RAYFLOCK_JOIN_TOKEN" \
    --mode docker
```

What this script checks:
- Driver `>= R580` (for Blender 5.3.1, including Docker mode), `ecc.errors.uncorrected == 0`, `SwPowerCap` status, and `nvidia-persistenced.service`.
- Preliminary Blender version check in non-Docker modes (rejects `<4.4` and `5.3.0`; final eligibility is checked by the runtime probe).
- Runs `blackwell_probe.py` in non-Docker modes with `DISPLAY`/`WAYLAND_DISPLAY` unset and `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"` (skipped in Docker mode).
- Checks XFS/Btrfs `FICLONE` support and persists `OPTIX_CACHE_PATH=/var/cache/rayflock/optix`.

---

## 5. Platform Deployment Reference

### 5.1 Windows 11: Tray Agent (Default) vs. Session 0 Service
- **Default (`deploy/windows/install-tray-worker.ps1`)**: Interactive Session 1+ logon Scheduled Task. Supports **Cycles OptiX/CUDA + EEVEE Vulkan + Idle-Only (`GetLastInputInfo()`)**. For unattended headless Windows render boxes that still need EEVEE Vulkan, pair this with Sysinternals **Autologon** into a dedicated locked desktop session.
- **Optional Cycles-Only Service (`deploy/windows/install-service-cycles-only.ps1`)**: Runs in Windows **Session 0** before user logon. Because Session 0 blocks interactive WDDM Vulkan graphics, RayFlock automatically masks EEVEE off (`eevee_verified=false`) and routes only Cycles jobs to the node.
- **WDDM TDR Diagnostics (`deploy/windows/configure-tdr-delay.ps1`)**: Inspects WDDM TDR registry values (`-ShowStatus`) and supports `-Revert`. Microsoft reserves TDR registry edits strictly for driver testing and debugging; diagnose the underlying GPU reset before modifying TDR settings.

**Enrollment and runtime paths.** The Windows tray installer starts `rayflock worker --tray-listen 127.0.0.1:18443`. Pass `-BlenderScriptsDir` to point it to an extracted runtime. For Session 0 install NSSM in a protected location, extract the runtime under `C:\Program Files\RayFlock`, then run the following in elevated PowerShell. NSSM starts `worker --cycles-only --idle-only=false`.

```powershell
.\deploy\windows\install-service-cycles-only.ps1 -NssmPath 'C:\Program Files\NSSM\nssm.exe' -ManagerUrl https://192.168.8.10:8443 -Pin 482910 -AcceptCyclesOnlyLimitation
```

### 5.2 macOS Apple Silicon (Mac Studio / MacBook Pro)
Install as an **`Aqua` `LaunchAgent`** (`ProcessType=Interactive`):

```bash
./deploy/macos/install-launchagent.sh \
    --manager https://192.168.8.10:8443 \
    --pin 482910 \
    --vram-reserve-mb 4096 \
    --idle-only
```

Why `Aqua` + `ProcessType=Interactive` matters on macOS:
- `LimitLoadToSessionType=Aqua` keeps Metal/MetalRT GPU contexts and `ioreg HIDIdleTime` accessible.
- `ProcessType=Interactive` prevents `launchd` from applying `PRIO_DARWIN_BG`, which would lock Blender onto Apple Silicon Efficiency cores.
- Active leases hold a scoped `/usr/bin/caffeinate -i -s -w <pid>` assertion (preventing idle sleep during rendering without disabling screen lock or keeping the Mac awake when idle).
- Apple Silicon Unified Memory uses a conservative **70% working-set budget** minus `--vram-reserve-mb`, backed by a `kern.memorystatus_vm_pressure_level` circuit breaker to stop Swap thrashing, plus **APFS `unix.Clonefile`** (`<5 ms` zero-copy sandboxes).
- To remove later: `./deploy/macos/uninstall-launchagent.sh` (add `--purge-cache` or `--purge-config` if desired).

The macOS installer accepts `--blender-scripts-dir`.

### 5.3 Linux (`systemd` & Docker NVIDIA)
- **`systemd` units**: [`deploy/linux/rayflock-manager.service`](../deploy/linux/rayflock-manager.service) and [`deploy/linux/rayflock-worker.service`](../deploy/linux/rayflock-worker.service). The worker unit runs as non-root `rayflock` (`SupplementaryGroups=video render`), unsets `DISPLAY`/`WAYLAND_DISPLAY`, blocks software Vulkan ICDs, preserves `/dev/nvidia*`, `/dev/dri/renderD*`, and `/dev/kfd` via `DeviceAllow`, orders after `nvidia-persistenced.service`, and keeps `MemoryDenyWriteExecute=no` so OptiX PTX JIT works cleanly.
- **Docker NVIDIA**: [`deploy/linux/Dockerfile.worker-nvidia`](../deploy/linux/Dockerfile.worker-nvidia) + [`deploy/linux/docker-compose.yml`](../deploy/linux/docker-compose.yml). Sets `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`, mounts host `OPTIX_CACHE_PATH`, allocates `shm_size: "2gb"`, runs as non-root UID `10001`, and ships **zero `Xvfb`**.

The Linux systemd unit expects `/opt/rayflock/blender` and reads `RAYFLOCK_MANAGER` from `/etc/rayflock/worker.env`. Enroll with the service account and the paths from the unit before starting it. For Docker, provision the host worker state and OptiX directories for UID 10001. Set `RAYFLOCK_MANAGER` to a URL reachable from the container. Supply a fresh `RAYFLOCK_PIN` or `RAYFLOCK_JOIN_TOKEN` for first start only and preserve the state volume across container recreations.

---

## 6. Worker Tray Controls & Local Policy

**Local worker policies constrain Manager scheduling.**

| Control | Behavior |
| :--- | :--- |
| **Idle-Only Mode** | Idle-Only stops active tasks when user activity resumes (`<500 ms`, recorded as `USER_YIELD` with zero failure strikes) so the task reschedules to another node. Resumes automatically after the configured idle threshold (default 120 s). |
| **7x24 Schedule Grid** | 48 half-hour slots per day (`mon`–`sun`) for overnight and weekend worker availability. |
| **Per-GPU UUID Toggle** | On multi-GPU workstations, disable GPU 0 (display) during work hours while keeping GPU 1 enabled for RayFlock. |
| **VRAM Desktop Reserve & Scout-Frame Estimate** | Reserves configurable VRAM (e.g. `2048 MB` on 24 GB Blackwell, `4096 MB` on 64 GB Mac Studio) for viewport/OS apps. Before fanning out heavy jobs, Manager can run a 1-sample `SCOUT_FRAME` to estimate `scout_peak_vram_mb` and filter out undersized GPUs. |
| **CPU Thread Limit** | Caps Blender CPU threads (`scene.render.threads_mode = 'FIXED'`) for CPU fallback or OpenImageIO/compositor passes. |
| **Drain Mode** | Drain finishes the current task before accepting no further work (`draining` -> `drained`). |
| **Battery & Thermal Guard** | Pauses laptops when running on battery (`pmset` / `GetSystemPowerStatus` / `/sys/class/power_supply`) or when NVIDIA `HwThermalSlowdown` triggers. |

---

## 7. Production Workflows: Live Viewport, F12 Return & Pre-Flight Gate

### 7.1 Interactive Live Viewport (`RENDERED` Shading Takeover & Progressive Tiling)
1. Ensure the scene has an active camera, enable **Use RayFlock Cluster** in the 3D Viewport N-panel (`RayFlock` tab), and switch viewport shading to **Rendered** (or click **Start RayFlock Live** for a docked Image Editor).
2. RayFlock collects scene dependencies (set **RayFlock Scripts** to the extracted `blender/` directory for linked libraries, UDIMs, sequences, caches, or custom `$OCIO`), uploads missing SHA-256 blobs via Local Companion, and boots persistent-data **Warm Blender Workers** across idle cluster nodes.
3. While orbiting or dragging lights/objects, RayFlock sends a low-resolution `1 spp` preview (`interactive_scale`, default `0.5x`). After `250 ms` without changes, it switches back to target resolution and streams progressive sample waves (`1 -> 2 -> 4 -> ... -> N` for Cycles; `min(2, N) -> N` for EEVEE) over the prior canvas.
4. Per-node colored tile overlays show each worker's active tile and sample progress bar. You can toggle **Cluster Tile Partitioning** on or off (plus `tile_cols`, `tile_rows`, `progressive_live`, `interactive_scale`, preview samples, and EEVEE overscan) in **Edit -> Preferences -> Add-ons -> RayFlock** or the N-panel.

### 7.2 Native `F12` / `Ctrl+F12` Return, Render Sets & Pre-Flight Gate
When **Use RayFlock Cluster** is active, pressing `F12` (Render Image) or `Ctrl+F12` (Render Animation) submits PNG, WebP, or OpenEXR renders to the cluster, updates Blender's window progress bar, saves completed frames to the scene's output directory, and loads the result into the Image Editor. From the N-panel, Render Sets submit individually tagged jobs across `Scene x Camera x ViewLayer`; CLI `--render-set` uses the Manager's `POST /api/v1/render-sets` endpoint. Before dispatch, the **Pre-Flight Gate** inspects the scene and surfaces `degrade_notes`:
- **Cryptomatte detected (`V1`)** -> Degrades `STILL_CLUSTER_CYCLES` to `STILL_SINGLE` (single full frame).
- **OSL shaders detected (`requires_osl=true`)** -> Excludes Apple Silicon Metal nodes.
- **Blender 4.2 / 4.3** -> Degrades cluster sample-range stills to `STILL_SINGLE` (no `use_sample_subset`).
- **Small / fast frames (`<= 15%` predicted speedup)** -> Skips cluster merge overhead and assigns a single GPU.
- **EEVEE or `STRICT` fidelity** -> Matches workers by `affinity_fingerprint` (`os-arch-backend-series`) to reduce cross-vendor variance (EEVEE defaults to `STRICT` when fidelity is omitted; CLI and extension default to `VISUAL`).

---

## 8. Diagnostics (`rayflock doctor`) & Troubleshooting

### 8.1 1-Click Redacted Diagnostics Bundle
Set `RAYFLOCK_MANAGER` and supply a token with `diagnostics:read` in `RAYFLOCK_TOKEN` for the bundle download.

```bash
# Run interactive local & cluster health checks
rayflock doctor

# Export a redacted support bundle (.tar.gz) safe to share in issue reports
rayflock doctor --manager "$RAYFLOCK_MANAGER" --bundle-out rayflock-diag.tar.gz
```
All bearer tokens (`rf_*`), private keys, pairing PINs, raw `.blend`/CAS assets, and home-directory usernames are automatically scrubbed (see [Architecture & Security](architecture-security.md#6-rayflock-doctor-redaction-guarantees)).

### 8.2 Common Issues & Resolution Table

| Symptom / Error Class | Root Cause | Resolution |
| :--- | :--- | :--- |
| **`SW_RASTERIZER` (`exit 78`)** on Linux | Headless Vulkan/GL fell back to `llvmpipe`/`lavapipe`/`swrast`, or `DISPLAY` leaked into worker env, or container lacked `graphics` capability. | Verify `UnsetEnvironment=DISPLAY WAYLAND_DISPLAY`, `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`, `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics` (Docker), and `video,render` group membership. |
| **Windows Worker shows `EEVEE: Masked`** | Worker is running inside Windows **Session 0** (Windows Service). | Uninstall the Session 0 service and run `deploy\windows\install-tray-worker.ps1` inside an interactive User Session (Session 1+). |
| **Blackwell Worker shows `BLOCKED` Blender runtime** | Blender **5.3.0** (`#166913`/`#166795`) or **4.2 LTS** is installed, or NVIDIA driver is `< R580` with Blender 5.3.1. | Install **Blender 5.3.1+** (or `5.2 LTS` / `4.5 LTS`) and upgrade NVIDIA driver to **R580+**. Verify with `python3 scripts/m0/blackwell_probe.py`. |
| **`GPU_DEVICE_LOST` / TDR Timeout on Windows** | A long GPU kernel triggered a Windows WDDM driver reset. | Diagnose the GPU driver, shader/memory load, or scene complexity first. (`configure-tdr-delay.ps1 -ShowStatus` inspects current values; Microsoft reserves TDR registry changes for driver debugging.) |
| **First Blackwell Cycles frame slow (3–8 min)** | Cold OptiX `sm_120` PTX JIT compilation. | Normal on the first run (10-min grace window). Keep `OPTIX_CACHE_PATH` on persistent storage (host bind volume in Docker) to reduce subsequent compilation time. |
| **`GPU_OOM` / `UMA_PRESSURE` / 3-Strike Quarantine** | Scene exceeded worker VRAM or Apple Silicon UMA 70% budget; after 3 failures on the same job, that worker is quarantined for that job only (`job_worker_strikes`). | Reduce scene memory use or select a worker with more available memory (e.g. 24 GB Blackwell or 64 GB Mac Studio). Other jobs continue running on the quarantined worker. |
| **`ECC_ERROR` (`ecc_fault`)** | NVIDIA GPU reported uncorrected ECC memory errors (`> 0`). | RayFlock automatically disabled the GPU to protect render correctness. Power-cycle/reseat the GPU and inspect hardware via `nvidia-smi -q -d ECC`. |
| **macOS Worker renders slowly on M-series** | Agent started without `ProcessType=Interactive` (pinned to Efficiency cores by `PRIO_DARWIN_BG`). | Reinstall using `./deploy/macos/install-launchagent.sh` which sets `LimitLoadToSessionType=Aqua` and `ProcessType=Interactive`. |
