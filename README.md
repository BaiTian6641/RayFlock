<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock

RayFlock distributes Blender render jobs and live viewport previews across macOS, Linux, and Windows workers (Blender 4.2 LTS through 5.3.1+). It runs across Apple Silicon Metal, NVIDIA OptiX/CUDA/Vulkan, and AMD HIP/Vulkan while keeping the artist's local `.blend` file as the sole editable source.

A single CGo-free Go binary (`rayflock`) bundles the Manager, Worker supervisor, Local Companion IPC bridge, CLI, Worker Tray UI, and embedded Web Monitor. Native macOS `.app` wrappers (`RayFlock Controller.app`, `RayFlock Worker.app`) and Windows tray executables (`RayFlock-Controller.exe`, `RayFlock-Worker.exe`) wrap the same binary from source builds.

> Note: The instructions and diagrams below describe the `main` branch at `76d0eef`. Earlier tags (such as `v0.1.0-rc1`) predate the desktop app wrappers, `F12` render return, and `RFVT` tiled live viewport; the GitHub release workflow packages CLI, extension, and runtime archives rather than desktop app bundles.

---

## Architecture

RayFlock separates control, asset storage, local Blender IPC, and remote execution across four planes. Because Blender's Python API (`bpy`, upstream `GPL-2.0-or-later`) does not support long-lived background Python threads [1], RayFlock places all `bpy`-importing code under `blender/` (`GPL-3.0-or-later`) and never opens network sockets inside Blender. Main-thread `bpy.app.timers` talks over loopback HTTP (or optional Unix Domain Socket on macOS/Linux) to the local Apache-2.0 Go Companion, which owns WebSocket streams, Zstd CAS uploads, and tile/frame caches.

Figure 1 shows the process layout, transport protocols, and Apache-2.0 / `GPL-3.0-or-later` boundary.

```mermaid
flowchart TB
    subgraph Creator["Artist Workstation (Authoritative .blend)"]
        EXT["RayFlock Blender Extension (GPL-3.0-or-later)<br/>RENDERED Shading Takeover + F12/Ctrl+F12 Return<br/>Main-Thread bpy.app.timers Only"]
        COMP["Local Companion (Go, Apache-2.0)<br/>Loopback HTTP / Optional UDS, CAS Upload, Tile & Frame Cache"]
        CLI["rayflock CLI & Python SDK (Apache-2.0)"]
    end

    subgraph Control["RayFlock Manager (Go Single Binary, Apache-2.0)"]
        API["HTTPS / WSS API (TLS TOFU)"]
        SCHED["Batch Scheduler<br/>Fencing Leases, 3-Strike Isolation, Admission"]
        SESS["Live Session Coordinator<br/>Revision Fence, Center-Out Tile Queue"]
        DB[("SQLite WAL<br/>1 Writer + N Readers")]
        CAS[("Content-Addressed Storage<br/>SHA-256 + Zstd + Pin-Safe GC")]
        MON["Embedded Web Monitor (React/Vite)"]
    end

    subgraph Workers["Heterogeneous Worker Pool (macOS / Linux / Windows)"]
        LIVE["Warm Live Workers (GPL-3.0-or-later runtime)<br/>Persistent Data + Allowlisted Diff RPC + RFVT/RFVF"]
        BATCH["Batch Workers (GPL-3.0-or-later runtime)<br/>Cycles Sample-Range Slicing + Animation Pool"]
        FIN["Finalizer Worker (OpenImageIO + ReplayEngine)<br/>FP64 Pass-Aware Merge + AgX / Compositor Replay"]
    end

    EXT <-->|"Loopback HTTP / Optional UDS"| COMP
    COMP <-->|"HTTPS + WSS"| API
    CLI <-->|"HTTPS"| API
    MON <-->|"HTTPS + WSS"| API
    API <--> SCHED
    API <--> SESS
    API <--> CAS
    SCHED <--> DB
    SESS <--> DB
    API <-->|"WSS Control + RFVT/RFVF"| LIVE
    API <-->|"WSS Control"| BATCH
    API <-->|"WSS Control"| FIN
    CAS <-->|"HTTPS Blobs"| LIVE
    BATCH -->|"HTTPS Upload (32-bit EXR Slices)"| CAS
    CAS -->|"HTTPS Fetch by SHA-256"| FIN
    FIN -->|"HTTPS Upload (Final Artifact)"| CAS
```
*Figure 1. RayFlock four-plane architecture, network protocols, and process-level dual-license boundary.*

All batch EXR slices and final artifacts flow through Manager CAS by SHA-256 rather than worker-to-worker links, and live viewport frames stream over authenticated Manager WebSockets. Worker child processes run inside OS process groups (Unix `Setpgid`) or Win32 Job Objects (`KILL_ON_JOB_CLOSE`) to contain crashes and clean up subprocesses on cancellation.

### Interactive Viewport Pipeline (`RFVT` Progressive Tiling)

Switching a 3D Viewport to **Rendered** shading (when cluster mode is enabled) routes preview rendering to the cluster in place. Figure 2 shows the low-resolution orbit pass and the progressive sample-streaming refinement loop.

```mermaid
sequenceDiagram
    participant VP as Blender 3D Viewport
    participant CO as Local Companion
    participant MG as Manager Session Coordinator
    participant WK as Warm Workers

    VP->>CO: Orbit drag (coalesced <= 90 ms)
    CO->>MG: HOT session_diff (0.5x res, 1 spp, progressive=false)
    MG->>WK: JSON session_diff with tile region (center-out spiral)
    WK-->>MG: Binary RFVT tile response (1 spp)
    MG-->>CO: Forward RFVT tile
    VP->>CO: Poll /ipc/v1/sessions/{id}/tiles?since_seq=N
    CO-->>VP: Latest wave per tile_id -> Draw tile and worker overlay

    Note over VP: Viewport settles for 250 ms
    VP->>CO: Refine session_diff (1.0x res, target spp, progressive=true)
    CO->>MG: Advance monotonic (epoch, rev)
    MG->>WK: Work-stealing JSON tile dispatch (EEVEE +32px overscan)
    loop Cycles waves (1 -> 2 -> 4 -> ... -> N) or EEVEE (min(2,N) -> N)
        WK-->>MG: Binary RFVT intermediate or final wave
        MG-->>CO: Forward wave (reserves channel slots for final tiles)
        VP->>CO: Poll /tiles -> Upscale prior canvas + paint wave + progress bar
    end
```
*Figure 2. Low-resolution orbit pass followed by progressive sample streaming across tiled workers.*

Artists can turn **Cluster Tile Partitioning** on or off in **Edit -> Preferences -> Add-ons -> RayFlock** (or in the 3D Viewport N-panel), along with `tile_cols`, `tile_rows`, `progressive_live`, `interactive_scale`, preview samples (`1–512`), tile overlays, and EEVEE overscan padding. Disabling tiling routes the same low-resolution orbit pass and progressive `RFVF` stream to a single warm worker.

---

## Core Capabilities

| Area | Implemented Behavior |
| :--- | :--- |
| Live viewport (`RayFlock Live`) | Takes over 3D Viewport `RENDERED` shading in place (or displays in a docked Image Editor). Accepts allowlisted declarative diffs (`camera`, `lights`, `objects`, `shader_inputs`, `world`, `frame`, `samples`, `progressive`) behind monotonic `(epoch, rev)` fences. Does not execute Python strings over live RPC. |
| Cycles sample-range stills | Splits Blender 4.4–5.3.1+ stills into disjoint `[sample_offset, sample_offset + sample_subset_length)` intervals with shared seed and disabled per-slice adaptive sampling/denoising. Merges 32-bit multi-part OpenEXR slices via FP64 sample-weighted accumulation (`OpenImageIO`), applies conditional OIDN per `denoise_policy`, and runs `ReplayEngine` (default `REPLAY_VERIFIED` from the extension; `NATIVE` from CLI/scheduler, with `COMPOSITOR_IMAGE` fallback). |
| Native `F12` / `Ctrl+F12` return | With **Use RayFlock Cluster** enabled, standard Render Image and Render Animation shortcuts submit to RayFlock, update Blender's window progress bar, save completed frames to the scene's output directory, and load finished renders into the Image Editor. |
| Asset transfer | Traces 9 external asset classes (UDIMs, image/movie/VSE sequences, OpenVDB, Alembic/USD dependencies, Geometry/Fluid/PointCache bakes, nested linked `.blend` DAGs with Library Overrides, `$OCIO`, fonts, IES/OSL/audio) when **RayFlock Scripts** points to the extracted `blender/` directory. Uploads missing SHA-256 blobs over Zstd streaming and chunked uploads. The default worker copies and verifies files into task sandboxes; the separate filesystem CAS supports APFS `Clonefile` and Linux `FICLONE` with independent-copy fallback. |
| Worker policy | Local worker policies constrain Manager scheduling. Supports Idle-Only auto-yield (`<500 ms`, zero failure strikes), 7x24 half-hour schedules, per-GPU UUID toggles, VRAM desktop reserves, 1-sample `SCOUT_FRAME` VRAM estimation, Drain mode, and laptop battery/thermal pause. |
| Blender subprocess security | Every worker Blender process starts with `--background --factory-startup --disable-autoexec` and scrubbed Python environment variables. Enabling `.blend` scripts (`--enable-autoexec`) requires both local worker owner opt-in (`allow_autoexec=1`) and an Admin Ed25519 signature over `manifest_hash`. EEVEE execution and probes with `--require-hw-gpu` exit `78` on software rasterizers (`llvmpipe`, `lavapipe`, `swrast`). |

---

## Tested Four-Node Cluster Observations

Table 1 lists the four-node testbed used during development on Blender `5.3.1` (Go `1.27.5`, `CGO_ENABLED=0`, OpenImageIO `3.1.16`). Note that unified memory (UMA) and discrete GPU VRAM are not interchangeable admission pools.

*Table 1. Four-node hardware testbed (Blender 5.3.1).*

| Node | Hardware | OS & Service Mode | Backends | Observed Check |
| :--- | :--- | :--- | :--- | :--- |
| `wrk-macbook-pro` | Apple M1 (8-core GPU, 16 GB UMA) | macOS arm64 (`Aqua` LaunchAgent + Controller.app) | Metal | M0 Cycles split `32+96` vs `128 spp`: 148.89 dB PSNR, SSIM 1.000000; `ReplayEngine` 120.0 dB zero-error ceiling; warm render P50 `348.1 ms` |
| `wrk-mac-studio` | Apple M2 Ultra (64 GB UMA) | macOS arm64 (`Aqua` LaunchAgent + Worker.app) | Metal | Participates in 4-node progressive `RFVT` tiling and Cycles/EEVEE batch pools |
| `wrk-blackwell-sff` | NVIDIA RTX PRO 4000 Blackwell SFF (24 GB GDDR7 ECC, 70 W TDP, Driver `620.85.02`) | Fedora 44 Linux x86_64 (`systemd --user`, headless) | OptiX, CUDA 13, Vulkan 1.4 | R580+ gate pass, 70 W `SwPowerCap` classified healthy, `0` uncorrected ECC errors, headless Vulkan pass |
| `wrk-ryzen-395` | AMD Ryzen AI MAX+ PRO 395 / Radeon 8060S (64 GB) | Ubuntu Linux x86_64 (`systemd --user`, headless) | HIP, Vulkan | Linux `amdgpu` DRM sysfs telemetry (`/dev/kfd` gated), 61,440 MB configured budget |

Table 2 records observations from the live four-node `RFVT` viewport test scene (default Blender cube scene, `640x360`, Cycles) and the separate EEVEE overscan benchmark. These are measurements from the stated configuration, not universal latency guarantees.

*Table 2. Live viewport observations and EEVEE overscan measurements (Blender 5.3.1).*

| Observation | Configuration | Measured Value |
| :--- | :--- | :--- |
| 4-node progressive tiled viewport (warm) | `640x360`, 4x3 grid (12 tiles), Cycles `16 spp` (`1->2->4->8->16`) | `0.44 s` full frame across all 4 nodes with intermediate sample waves |
| Low-resolution orbit preview | `320x180` (`0.5x`), 12 tiles, Cycles `1 spp` | `0.35 s` full canvas; prior canvas preserved on `320->640` upscale (`mean_rgb = 0.2299`) |
| EEVEE tiled rendering (SSR + GI on) | `640x360`, 2x2 tiles, `32` TAA samples vs full-frame EXR | `0 px` overscan: `56.77 dB` PSNR; `32 px` (default): `62.67 dB` (`+5.9 dB`); `64 px`: `64.56 dB` |

See [M0 Verification Report](docs/m0-verification.md) for M0 batch/warm-render methodology and [EEVEE Tiled Rendering Study](docs/eevee-tiled-rendering-study.md) for per-overscan seam measurements.

---

## Quick Start

### 1. Start the Controller (Manager + Companion + Local Worker)

**Option A (macOS desktop app)**: Build `RayFlock Controller.app` with `./desktop/macos/build_macos_apps.sh` and open it from `dist/`. It manages the `Aqua` LaunchAgent, embedded Web Monitor, PIN generation, and Blender Extension installation.

**Option B (Cross-platform CLI)**: Download or build the `rayflock` binary and matching `rayflock_blender_runtime.tar.gz` (or `.zip`), then start a local stack. Because `rayflock up` defaults to Idle-Only (120 s idle threshold) on interactive desktops, pass `--idle-only=false` if you want the local worker to render while you work:

```bash
tar -xzf rayflock_blender_runtime.tar.gz
rayflock up \
  --data-dir "$HOME/.local/share/rayflock" \
  --blender-scripts-dir "$PWD/blender" \
  --idle-only=false
```

Open `https://127.0.0.1:8443` in a browser and sign in with the bootstrap admin token printed on first startup.

### 2. Install the Blender Extension

In Blender 4.2–5.3.1+:
1. Go to **Edit -> Preferences -> Get Extensions -> Install from Disk** and select `rayflock_blender_extension.zip`.
2. Enable **RayFlock**. When `rayflock up` or `RayFlock Controller.app` runs locally, the extension auto-discovers `$XDG_CONFIG_HOME/rayflock/companion.json` (falling back to `~/.config/rayflock/companion.json` on macOS/Linux, or `%APPDATA%\rayflock\companion.json` on Windows).
3. For linked `.blend` libraries, UDIMs, image/VDB sequences, caches, or custom `$OCIO` configurations, set **RayFlock Scripts** in addon preferences to the absolute path of the extracted `blender/` directory.
4. Enable **Use RayFlock Cluster** in the 3D Viewport N-panel (`RayFlock` tab). Switching viewport shading to **Rendered** streams progressive tiles from the cluster; `F12` and `Ctrl+F12` submit still and animation jobs and return completed frames into Blender.

### 3. Join Additional Workers

Generate a 6-digit pairing PIN (valid 10 minutes) on the Manager and copy the Manager's TLS SHA-256 fingerprint:

```bash
export RAYFLOCK_MANAGER=https://192.168.8.10:8443
export RAYFLOCK_TOKEN="<admin-token>"
rayflock token pin --ttl 10m
```

Join a remote workstation (replace the Manager URL, PIN, and verified TLS fingerprint):

```bash
# Generic Linux / macOS worker
export RAYFLOCK_TLS_FP="<manager-tls-sha256>"
rayflock worker join --manager https://192.168.8.10:8443 --pin 482910 \
  --tls-fp "$RAYFLOCK_TLS_FP" \
  --data-dir "$HOME/.local/share/rayflock/worker"
rayflock worker --data-dir "$HOME/.local/share/rayflock/worker" \
  --blender-scripts-dir "$PWD/blender"

# macOS Aqua LaunchAgent (Apple Silicon)
./deploy/macos/install-launchagent.sh --manager https://192.168.8.10:8443 --pin 482910

# NVIDIA RTX PRO 4000 Blackwell SFF onboarding (Linux)
./deploy/linux/blackwell-linux-1min-quickstart.sh --manager https://192.168.8.10:8443 --pin 482910
```

On Windows 11, run `.\deploy\windows\blackwell-sff-1min-quickstart.ps1` from an interactive desktop PowerShell session, or build and run `RayFlock-Worker.exe`.

---

## Building From Source

Requires **Go `1.27.5`** (as pinned in `go.mod`), Node.js `22+`, Python `3.10+`, and Blender `5.3.1` (pass `BLENDER=/path/to/blender` outside macOS). Running `make release` also runs `make qualify`, which requires `golangci-lint`, `govulncheck`, and the Blender integration suite.

```bash
# 1. Build embedded Web Monitor SPA
(cd web && npm ci && npm run build)

# 2. Verify dual-license boundary and run full Go race suite
python3 deploy/check_licenses.py
go test -race -count=1 ./...

# 3. Validate Blender extension and package runtime
make extension runtime BLENDER=/path/to/blender

# 4. Run full qualification gate and cross-compile 5-platform static binaries
make release BLENDER=/path/to/blender
```

---

## Documentation

| Document | Scope |
| :--- | :--- |
| [Operator Guide (English)](docs/operator-guide-en.md) | Deployment, TLS TOFU, Tailscale, Blackwell onboarding, Tray controls, troubleshooting |
| [运维与工作室接入指南 (简体中文)](docs/operator-guide-zh.md) | Chinese operator manual for macOS, Windows 11, Linux `systemd`, and NVIDIA Docker |
| [Architecture, License & Security Model](docs/architecture-security.md) | Dual-license enforcement, autoexec Ed25519 dual-lock, CAS sanitization, lease fencing, `rayflock doctor` |
| [Hardware, OS & Blender Compatibility Matrix](docs/compatibility-matrix.md) | Blender 4.2–5.3.1+ adapter rules, Blackwell `sm_120` gates, fidelity tiers, degradation rules |
| [EEVEE Tiled Rendering Study](docs/eevee-tiled-rendering-study.md) | Empirical Blender 5.3.1 overscan guard-band measurements (`0/32/64/96 px`) and limits |
| [Phase M0 Verification Report](docs/m0-verification.md) | Blender 5.3.1 API observations, EXR subimage merging, `ReplayEngine` checks, hardware probes |
| [RFC-0001 v2.0 Specification](docs/rfc/RFC-0001-Architecture-v2.md) | System architecture RFC and design rationale |
| [Wave-0 Frozen Contracts & Protocols](docs/rfc/Wave0-Contracts-and-Protocol.md) | Go interfaces, SQLite WAL DDL, CAS/WS routes, and 36-byte `RFVF` frame layout (52-byte `RFVT` tile framing is defined in [internal/protocol/frame.go](internal/protocol/frame.go)) |

---

## References & Open-Source Acknowledgments

### Blender Ecosystem & Distributed Rendering Prior Art

| Project | License | Relevance to RayFlock |
| :--- | :--- | :--- |
| [Blender](https://www.blender.org/) (`bpy` / EEVEE) | `GPL-2.0-or-later` (upstream) | Host DCC, EEVEE Next Vulkan/Metal renderer, Blender 4.2+ Extension manifest format, and the [Python threading constraints](https://docs.blender.org/api/5.0/info_gotchas_threading.html) [1] that motivated RayFlock's separate Go Local Companion. RayFlock licenses its own `blender/` subtree under `GPL-3.0-or-later`. |
| [Cycles](https://github.com/blender/cycles/blob/main/LICENSE) | `Apache-2.0` (standalone) | Path-tracing engine and `use_sample_subset` / `sample_offset` range slicing used by `STILL_CLUSTER_CYCLES` and progressive live streaming. |
| [Flamenco](https://flamenco.blender.org/) (Blender Studio) | `GPL-3.0-or-later` | Reference for Blender-native Manager/Worker orchestration, studio job lifecycles, and cross-platform asset path handling. |
| [SheepIt Render Farm client](https://gitlab.com/sheepitrenderfarm/client) | `GPL-2.0-only` | Prior art in distributed multi-node Cycles frame/tile work splitting across heterogeneous consumer GPUs. |
| [CrowdRender](https://www.crowd-render.com/) | Proprietary / Commercial | Prior art in multi-node interactive and still rendering workflows inside Blender. |

**Design references**: Owner-first tray scheduling and Render Sets take workflow inspiration from KeyShot Network Rendering; dual-role workstation participation and progressive viewport convergence draw on SOLIDWORKS Visualize Boost; live per-node colored tile brackets reference Maxon Cinebench's bucket display.

### Imaging, Scene Interchange & Python Dependencies

| Dependency | License | Use in RayFlock |
| :--- | :--- | :--- |
| [OpenImageIO](https://github.com/AcademySoftwareFoundation/OpenImageIO/blob/v3.1.16.0/LICENSE.md) | `Apache-2.0` | Multi-part 32-bit OpenEXR subimage reading/writing, FP64 pass-aware merging, and tile image I/O (runtime-checked via `has_openimageio`). |
| [OpenEXR](https://github.com/AcademySoftwareFoundation/openexr/blob/main/LICENSE.md) | `BSD-3-Clause` | Multi-part 32-bit linear render interchange format between slice workers and finalizers. |
| [OpenColorIO](https://opencolorio.org/) | `BSD-3-Clause` | `$OCIO` configuration/LUT tracing and `AgX` / ACES display transforms. |
| [Open Image Denoise (OIDN)](https://github.com/RenderKit/oidn/blob/master/LICENSE.txt) | `Apache-2.0` | Unified post-merge Cycles denoising backend inside Blender. |
| [OpenUSD](https://github.com/PixarAnimationStudios/OpenUSD/blob/v26.08/LICENSE.txt) | `TOST 1.0` | Optional `pxr.UsdUtils.ComputeAllDependencies` USD dependency resolution (with pure-Python text fallback scanner in `blender/asset_tracer/usd_tracer.py`). |
| [NumPy](https://github.com/numpy/numpy/blob/main/doc/source/license.rst) | `BSD-3-Clause` | FP64 EXR slice accumulation, linear frame conversion, and tile overscan array slicing. |
| [python-zstandard](https://github.com/indygreg/python-zstandard/blob/main/LICENSE) | `BSD-3-Clause` | Optional Python Zstd frame compression backend (falls back to stored-block framing when absent). |

### Core Go, Frontend & Optional Deployment Dependencies

| Dependency | License | Use in RayFlock |
| :--- | :--- | :--- |
| [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) | `BSD-3-Clause` | Pure-Go CGo-free SQLite engine powering Manager's WAL dual-pool store. |
| [`github.com/coder/websocket`](https://pkg.go.dev/github.com/coder/websocket) | `ISC` | WebSocket transport for worker control, live sessions, and Monitor events. |
| [`github.com/klauspost/compress/zstd`](https://github.com/klauspost/compress/blob/v1.21.0/LICENSE) | `BSD-3-Clause` | Pure-Go Zstd streaming compression for CAS blobs and frame payloads. |
| [`github.com/spf13/cobra`](https://pkg.go.dev/github.com/spf13/cobra) | `Apache-2.0` | CLI command hierarchy. |
| [`golang.org/x/sys`](https://github.com/golang/sys/blob/master/LICENSE) | `BSD-3-Clause` | Direct Go OS supervision, Win32 API calls, and APFS/Linux CoW filesystem syscalls. |
| [React](https://react.dev/) / React DOM / [Vite](https://vite.dev/) / Vitest / TypeScript | `MIT` / `Apache-2.0` (TS) | Embedded zero-CDN RayFlock Monitor SPA and test toolchain (`web/`). |
| [NVIDIA Container Toolkit](https://github.com/NVIDIA/nvidia-container-toolkit/blob/main/LICENSE) / [NSSM](https://nssm.cc/download) | `Apache-2.0` / Public Domain | Optional Linux GPU Docker runtime and Windows Session 0 Cycles-only service wrapper (`deploy/`). |

---

## Licensing

RayFlock enforces a process-level and directory-level dual open-source license boundary checked by `deploy/check_licenses.py`:

- **Apache-2.0** ([LICENSES/Apache-2.0.txt](LICENSES/Apache-2.0.txt)): Go Manager, Worker Supervisor, Local Companion, CLI, desktop wrappers (`desktop/`, `internal/wintray/`), Wire Protocol, Web Monitor (`web/`), Python Client SDK (`sdk/python/`), deployment scripts (`deploy/`), and documentation (`docs/`).
- **GPL-3.0-or-later** ([LICENSES/GPL-3.0-or-later.txt](LICENSES/GPL-3.0-or-later.txt) & [blender/LICENSE](blender/LICENSE)): Blender Extension (`blender/extension/`) and all `bpy`-importing runtime, adapter, live-session, asset-tracer, and finalizer modules under `blender/`.
