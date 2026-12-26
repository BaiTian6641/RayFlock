<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock Operator & Studio Onboarding Guide (English)

Welcome to **RayFlock** — the open-source heterogeneous distributed rendering and interactive Lookdev platform for **Blender 4.2 LTS – 5.3.1+**.

RayFlock converges every GPU in your studio — **NVIDIA Blackwell / RTX (`OptiX` / `Vulkan`)**, **Apple Silicon Mac Studio / MacBook (`Metal` / `MetalRT`)**, and **Linux/Windows workstations** — onto a single frame or animation queue while keeping your Blender `.blend` project 100% authoritative on your local workstation.

---

## 1. Quick Start (`rayflock up`)

A single zero-dependency Go binary (`rayflock`) bundles the **Manager**, **Worker**, **Local Companion**, **Worker Tray**, **CLI**, and embedded **RayFlock Monitor Web UI**.

### 1.1 Launch a Local Studio Cluster in One Command
On your primary workstation (or dedicated studio server):

```bash
rayflock up
```

What `rayflock up` starts automatically:
1. **Manager** on `https://<lan-ip>:8443` with SQLite WAL dual-pool database and Content-Addressed Storage (CAS).
2. **Embedded RayFlock Monitor** (Web UI) at `https://localhost:8443` — live cluster health, GPU VRAM/power telemetry, render queue, and progressive previews.
3. **Local Worker** (auto-probed via headless micro-render before promoting from `detected` → `ready`).
4. **LAN mDNS Discovery** broadcasting `_rayflock._tcp.local.` alongside a one-time **6-digit Pairing PIN** printed in the console.

### 1.2 Install RayFlock for Blender (4.2 – 5.3.1+)
1. Download or build `rayflock_blender_extension.zip` (`make extension`).
2. In Blender: **Edit → Preferences → Get Extensions → Install from Disk…** and select `rayflock_blender_extension.zip`.
3. Enable **RayFlock** (it uses only pure-Python `py3-none-any.whl` wheels, so the exact same `.zip` works on Blender 4.2–5.0 Python 3.11 and Blender 5.1–5.3+ Python 3.13).
4. Start the local companion (`rayflock companion`) or enable auto-launch in the RayFlock N-panel. Your native Cycles/EEVEE panels remain untouched; RayFlock adds **Live View** and **Render Cluster** controls without running background network threads inside Blender.

---

## 2. Pairing Workers & Managing Tokens

RayFlock never stores plaintext credentials on the Manager; all tokens are 256-bit opaque secrets stored only as SHA-256 digests (`rf_adm_`, `rf_wrk_`, `rf_cli_`, `rf_join_`).

### Option A: 6-Digit Pairing PIN (Fastest on Studio LAN)
1. On the Manager host (or in **RayFlock Monitor → Nodes → Add Worker**), generate a short-lived 6-digit PIN (default 10-minute TTL):
   ```bash
   rayflock token create --pin
   # Example output: Pairing PIN: 482910 (expires in 10m)
   ```
2. On the new Worker machine:
   ```bash
   rayflock worker join --manager https://192.168.8.10:8443 --pin 482910
   ```
   *(On the same LAN subnet, `--manager` can be omitted to discover `_rayflock._tcp.local.` via mDNS.)*

### Option B: Single-Use Join Token (`rf_join_...`, Ideal for CI / Docker / Tailscale)
1. Mint a single-use join token on the Manager:
   ```bash
   rayflock token create --role join --subject rtx4000-bw-01 --ttl 30m
   # Prints plaintext rf_join_... ONCE
   ```
2. Join the Worker (exchanges `rf_join_...` atomically for a persistent `rf_wrk_...` credential bound to the worker's Ed25519 identity):
   ```bash
   rayflock worker join --manager https://192.168.8.10:8443 --join-token rf_join_<secret>
   ```

### Token Administration
```bash
rayflock token list                  # Lists token IDs, prefixes, roles, scopes (never secrets)
rayflock token revoke <token_id>     # Immediately revokes compromised or retired nodes
```

---

## 3. Networking, TLS TOFU & Tailscale Setup

### 3.1 TLS TOFU (Trust On First Use)
- RayFlock Manager serves HTTPS/WSS on port `8443` by default, auto-generating a self-signed TLS certificate if `--tls-cert`/`--tls-key` are not provided.
- During `rayflock worker join` (or first Blender Companion connect), RayFlock displays the Manager's SHA-256 certificate fingerprint and pins it locally (TOFU). Any future unexpected certificate swap aborts the connection immediately.
- Studios with an internal PKI or ACME/Tailscale certificates can pass `--tls-cert` and `--tls-key` (or set `RAYFLOCK_TLS_CERT` / `RAYFLOCK_TLS_KEY` in `/etc/rayflock/manager.env`).

### 3.2 Tailscale / Multi-Subnet Deployment
mDNS (`_rayflock._tcp.local.`) is confined to a single Layer-2 LAN broadcast domain. When connecting remote studio workstations or home RTX nodes over **Tailscale**:
1. Bind Manager on `0.0.0.0:8443` (or your Tailscale MagicDNS IP) and optionally provision a Tailscale HTTPS cert (`tailscale cert <host>.tailnet.ts.net`).
2. Pass `--manager https://<host>.tailnet.ts.net:8443` explicitly when joining workers (bypassing mDNS).
3. RayFlock CAS uses **Zstd streaming** + **chunked resumable uploads (`>64 MiB`)** + SHA-256 deduplication so large `.blend`, UDIM, and OpenVDB assets transfer once across your tailnet and stay cached locally on remote workers.

---

## 4. 1-Minute RTX PRO 4000 Blackwell SFF Onboarding Guide

The **NVIDIA RTX PRO 4000 Blackwell SFF** (`sm_120`, 24 GB GDDR7 ECC, 70 W SFF TDP, Vulkan 1.4) is a first-class certified target in RayFlock. Because Blackwell has strict driver and Blender version gates, use our turnkey quickstart scripts below to onboard a node in under one minute.

### Hardware & Software Prerequisites
| Requirement | Certified Value | Notes |
| :--- | :--- | :--- |
| **Blender Version** | **5.3.1+** *(recommended)*, **5.2 LTS**, or **4.5 LTS** | **5.3.0** (`#166913`/`#166795`) and **4.2 LTS** are **hard-blocked** by RayFlock on Blackwell. |
| **NVIDIA Driver** | **R580+** for Blender 5.3.1 (CUDA 13); **R570+** for 4.5 / 5.2 LTS | Verified on live Fedora 44 with Driver `620.85.02`. |
| **Power & Thermal** | `70 W` TDP (`SwPowerCap` = **Healthy / Green**) | `SwPowerCap` is the normal SFF operating envelope; only `HwThermalSlowdown` warns. |
| **ECC Integrity** | `0` uncorrected ECC errors | Any uncorrected ECC error (`> 0`) automatically isolates the GPU (`ecc_fault`). |
| **OptiX Cache** | Persistent `OPTIX_CACHE_PATH` | First Cycles OptiX job takes up to 2–10 min for cold `sm_120` PTX JIT; subsequent jobs start instantly. |

### 4.1 Windows 11 — 1-Minute Turnkey Onboarding
Run from a normal **interactive Desktop PowerShell** (Session 1+ — do **not** run inside Session 0):

```powershell
# 1. Generate a 6-digit PIN on Manager (or copy rf_join_... from Web Monitor)
# 2. Run the 1-minute Blackwell SFF quickstart on the Windows 11 workstation:
.\deploy\windows\blackwell-sff-1min-quickstart.ps1 `
    -ManagerUrl https://192.168.8.10:8443 `
    -Pin 482910 `
    -VramReserveMB 2048 `
    -IdleOnly
```

What this script does automatically:
1. Verifies Blender is **5.3.1+ / 5.2 LTS / 4.5 LTS** (refuses `5.3.0` and `4.2 LTS`).
2. Executes [`scripts/m0/blackwell_probe.py`](../scripts/m0/blackwell_probe.py) to validate NVIDIA R580+ driver, 24 GB VRAM, 70 W `SwPowerCap`, and `0` uncorrected ECC errors.
3. Checks WDDM `TdrDelay` (if still at Windows default `2 s`, recommends running `.\deploy\windows\configure-tdr-delay.ps1 -DelaySeconds 30` as Administrator + reboot for heavy Cycles scenes).
4. Persists `OPTIX_CACHE_PATH` (`%LOCALAPPDATA%\RayFlock\optix_cache`) in the User environment.
5. Registers and starts the **Interactive User-Session Tray Worker** (`RayFlock-Worker-Tray`) so **Cycles OptiX**, **EEVEE Vulkan**, and **`GetLastInputInfo()` Idle-Only** all work natively, while `rayflock worker` automatically disables Win11 **EcoQoS** and wraps `blender.exe` in a Win32 Job Object (`KILL_ON_JOB_CLOSE`).

### 4.2 Linux (Fedora 44 / Ubuntu 24.04) — 1-Minute Turnkey Onboarding
Matched to our empirically tested **Fedora 44 RTX PRO 4000 Blackwell SFF** node:

```bash
# Option 1: Interactive foreground test (fastest verification)
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --pin 482910

# Option 2: Headless production systemd service (recommended for dedicated workstations)
sudo ./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token rf_join_<secret> \
    --mode systemd

# Option 3: NVIDIA Docker container (ships certified Blender 5.3.1, zero Xvfb)
./deploy/linux/blackwell-linux-1min-quickstart.sh \
    --manager https://192.168.8.10:8443 \
    --join-token rf_join_<secret> \
    --mode docker
```

What this script verifies automatically:
- Driver `>= R580` (CUDA 13), `ecc.errors.uncorrected == 0`, 70 W `SwPowerCap` green status, and `nvidia-persistenced.service` active.
- Certified Blender `5.3.1+` / `5.2 LTS` / `4.5 LTS` (blocks `5.3.0` and `4.2 LTS`).
- Runs `blackwell_probe.py` with `DISPLAY`/`WAYLAND_DISPLAY` unset and `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"` (enforcing hardware Vulkan / `exit 78` software-rasterizer rejection).
- Checks XFS/Btrfs `FICLONE` CoW sandbox support and persists `OPTIX_CACHE_PATH=/var/cache/rayflock/optix`.

---

## 5. Platform Deployment Reference

### 5.1 Windows 11: Tray Agent (Default) vs. Session 0 Service
- **Default (`deploy/windows/install-tray-worker.ps1`)**: Interactive Session 1+ logon Scheduled Task. Supports **Cycles OptiX/CUDA + EEVEE Vulkan + Idle-Only (`GetLastInputInfo()`)**. For unattended headless Windows render boxes that still need EEVEE Vulkan, pair this with Sysinternals **Autologon** into a dedicated locked desktop session.
- **Optional Cycles-Only Service (`deploy/windows/install-service-cycles-only.ps1`)**: Runs in Windows **Session 0** before user logon. Because Session 0 blocks interactive WDDM Vulkan graphics, RayFlock automatically masks EEVEE off (`eevee_verified=false`) and routes only Cycles jobs to the node.
- **Optional WDDM TDR Helper (`deploy/windows/configure-tdr-delay.ps1`)**: Raises `TdrDelay=30s` and `TdrDdiDelay=35s` to prevent spurious GPU resets during heavy Cycles kernels. Supports `-ShowStatus` and clean `-Revert` rollback (reboot required).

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

### 5.3 Linux (`systemd` & Docker NVIDIA)
- **`systemd` units**: [`deploy/linux/rayflock-manager.service`](../deploy/linux/rayflock-manager.service) and [`deploy/linux/rayflock-worker.service`](../deploy/linux/rayflock-worker.service). The worker unit runs as non-root `rayflock` (`SupplementaryGroups=video render`), unsets `DISPLAY`/`WAYLAND_DISPLAY`, blocks software Vulkan ICDs, preserves `/dev/nvidia*`, `/dev/dri/renderD*`, and `/dev/kfd` via `DeviceAllow`, orders after `nvidia-persistenced.service`, and keeps `MemoryDenyWriteExecute=no` so OptiX PTX JIT works cleanly.
- **Docker NVIDIA**: [`deploy/linux/Dockerfile.worker-nvidia`](../deploy/linux/Dockerfile.worker-nvidia) + [`deploy/linux/docker-compose.yml`](../deploy/linux/docker-compose.yml). Sets `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`, mounts host `OPTIX_CACHE_PATH`, allocates `shm_size: "2gb"`, runs as non-root UID `10001`, and ships **zero `Xvfb`**.

---

## 6. Worker Tray Controls & Owner-First Policy

**Core Studio Rule: The workstation owner's local policy ALWAYS overrides the Manager.**

| Control | Behavior |
| :--- | :--- |
| **Idle-Only Mode** | Automatically pauses (`idle_paused`) whenever the artist touches the mouse or keyboard, yielding active render tasks in **`<500 ms` with zero failure strikes** (`USER_YIELD`) so the task immediately reschedules to another node. Resumes automatically after the configured idle threshold. |
| **7×24 Schedule Grid** | 48 half-hour slots per day (`mon`–`sun`). Ideal for letting artist workstations join the render farm overnight and on weekends automatically. |
| **Per-GPU UUID Toggle** | On multi-GPU workstations, disable GPU 0 (display) during work hours while keeping GPU 1 dedicated to RayFlock. |
| **VRAM Desktop Reserve & Scout-Frame Guard** | Reserves configurable VRAM (e.g. `2048 MB` on 24 GB Blackwell, `4096 MB` on 64 GB Mac Studio) for viewport/OS apps. Before fanning out heavy jobs, Manager schedules a 1-sample `SCOUT_FRAME` to measure true `scout_peak_vram_mb` and exclude undersized GPUs before OOM occurs. |
| **CPU Thread Limit** | Caps Blender CPU threads (`scene.render.threads_mode = 'FIXED'`) for CPU fallback or OpenImageIO/compositor passes. |
| **Drain Mode** | Stops accepting new tasks (`draining` → `drained`) while cleanly finishing the current slice/frame — zero wasted render work before rebooting or launching a heavy local game/sim. |
| **Battery & Thermal Guard** | Automatically pauses laptops when running on battery (`pmset` / `GetSystemPowerStatus` / `/sys/class/power_supply`) or when NVIDIA `HwThermalSlowdown` triggers. |

---

## 7. Production Workflows: Live View, Render Sets & Pre-Flight Gate

### 7.1 Interactive Lookdev (`RayFlock Live`)
1. Open your scene in Blender and click **Start Live Session** in the RayFlock panel.
2. RayFlock traces the 9 external asset classes, uploads only missing SHA-256 blobs via Local Companion, and boots a persistent-data **Warm Blender Daemon** on a fast remote GPU.
3. Orbiting the 3D viewport (72 mm exact FoV projection match), adjusting lights, tweaking shader inputs, or scrubbing the timeline sends lightweight allowlisted diff patches with monotonic `(epoch, rev)` numbers — stale in-flight frames are dropped automatically.
4. View results either in the default docked **Image Editor Live View** (preserving native **AgX / ACES 2.0 / `$OCIO`** and 3D modeling ergonomics) or toggle the optional **`POST_VIEW` GPU overlay** (keeps Blender 3D Gizmos interactive above the remote raytraced frame).

### 7.2 Multi-Variant Render Sets & Pre-Flight Gate
Submit batches across `Scene × Camera/Timeline Marker × ViewLayer` matrices from the Blender Extension, CLI, or `POST /api/v1/render-sets`. Before any task dispatches, the **Pre-Flight Gate** inspects the scene and surfaces transparent `degrade_notes` rather than silently producing corrupted frames:
- **Cryptomatte detected (`V1`)** → Automatically degrades `STILL_CLUSTER_CYCLES` to `STILL_SINGLE` (single full frame) so rank-sorted matte channels stay exact.
- **OSL shaders detected (`requires_osl=true`)** → Automatically excludes Apple Silicon Metal nodes and routes strictly to OSL-capable workers.
- **Blender 4.2 / 4.3** → Automatically degrades cluster sample-range stills to `STILL_SINGLE` (no `use_sample_subset`).
- **Small / fast frames (`<= 15%` predicted speedup)** → Automatically avoids cluster merge overhead and assigns the single fastest eligible GPU.
- **EEVEE or `STRICT` animation shots** → Automatically locks all frames to one `affinity_fingerprint` (`os-arch-backend-series`) to eliminate cross-vendor shading shimmer.

---

## 8. Diagnostics (`rayflock doctor`) & Troubleshooting

### 8.1 1-Click Redacted Diagnostics Bundle
```bash
# Run interactive local & cluster health checks
rayflock doctor

# Export a redacted support bundle (.tar.gz) safe to share in issue reports
rayflock doctor --bundle rayflock-diag.tar.gz
```
All bearer tokens (`rf_*`), private keys, pairing PINs, raw `.blend`/CAS assets, and home-directory usernames are automatically scrubbed (see [Architecture & Security](architecture-security.md#6-rayflock-doctor-redaction-guarantees)).

### 8.2 Common Issues & Resolution Table

| Symptom / Error Class | Root Cause | Resolution |
| :--- | :--- | :--- |
| **`SW_RASTERIZER` (`exit 78`)** on Linux | Headless Vulkan/GL fell back to `llvmpipe`/`lavapipe`/`swrast`, or `DISPLAY` leaked into worker env, or container lacked `graphics` capability. | Verify `UnsetEnvironment=DISPLAY WAYLAND_DISPLAY`, `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`, `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics` (Docker), and `video,render` group membership. |
| **Windows Worker shows `EEVEE: Masked`** | Worker is running inside Windows **Session 0** (Windows Service). | Uninstall the Session 0 service and run `deploy\windows\install-tray-worker.ps1` inside an interactive User Session (Session 1+). |
| **Blackwell Worker shows `BLOCKED` Blender runtime** | Blender **5.3.0** (`#166913`/`#166795`) or **4.2 LTS** is installed, or NVIDIA driver is `< R580` with Blender 5.3.1. | Install **Blender 5.3.1+** (or `5.2 LTS` / `4.5 LTS`) and upgrade NVIDIA driver to **R580+**. Verify with `python3 scripts/m0/blackwell_probe.py`. |
| **`GPU_DEVICE_LOST` / TDR Timeout on Windows** | Windows WDDM default `TdrDelay=2s` reset the display GPU during a heavy Cycles kernel. | Run `.\deploy\windows\configure-tdr-delay.ps1 -DelaySeconds 30` as Administrator and **reboot**. |
| **First Blackwell Cycles frame slow (3–8 min)** | Cold OptiX `sm_120` PTX JIT compilation. | Normal on the very first run (10-min grace window). Ensure `OPTIX_CACHE_PATH` points to persistent storage (host bind volume in Docker) so subsequent jobs start in seconds. |
| **`GPU_OOM` / `UMA_PRESSURE` / 3-Strike Quarantine** | Scene exceeded worker's VRAM or Apple Silicon UMA 70% threshold; after 3 failures on the same job, that worker is quarantined for that job only (`job_worker_strikes`). | Increase VRAM reserve or let the scheduler route the job to a larger-memory node (e.g. 24 GB Blackwell or 64 GB Mac Studio). Healthy jobs continue running on the quarantined worker unaffected. |
| **`ECC_ERROR` (`ecc_fault`)** | NVIDIA GPU reported uncorrected ECC memory errors (`> 0`). | RayFlock automatically disabled the GPU to protect render correctness. Power-cycle/reseat the GPU and inspect hardware via `nvidia-smi -q -d ECC`. |
| **macOS Worker renders slowly on M-series** | Agent started without `ProcessType=Interactive` (pinned to Efficiency cores by `PRIO_DARWIN_BG`). | Reinstall using `./deploy/macos/install-launchagent.sh` which sets `LimitLoadToSessionType=Aqua` and `ProcessType=Interactive`. |
