<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock Hardware, OS & Blender Compatibility Matrix

> **Supported configurations and tested versions**: Blender **4.2 LTS – 5.3.1+** · Go `1.27.5` (`CGO_ENABLED=0`: `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`) · OpenImageIO **3.1.16** (tested in Blender 5.3.1) · Pure-Python Blender Extension

This matrix documents every supported Blender release, operating system, GPU architecture, and distributed rendering feature in RayFlock, along with the **hard admission gates** enforced automatically by the Worker probe (`blender/runtime/probe_node.py`), Worker telemetry (`internal/worker/telemetry.go`), and Manager scheduler (`internal/scheduler/admission/admission.go`).

---

## 1. Blender Version Support Matrix

| Blender Release | Adapter Family | Status | NVIDIA Blackwell (`sm_120`) | Cycles Sample-Range (`use_sample_subset`) | EEVEE Engine ID | Compositor & File Output API | Python / Extension ABI |
| :--- | :---: | :---: | :---: | :---: | :--- | :--- | :--- |
| **4.2 LTS** (`4.2.x`) | `v42` | Supported (Legacy LTS) | **BLOCKED** (lacks `sm_120` Cycles OptiX) | **Not Supported** (Pre-Flight Gate degrades to `STILL_SINGLE`) | `BLENDER_EEVEE_NEXT` | `scene.node_tree`, `CompositorNodeComposite`, `file_slots`, `base_path` | Python 3.11 (`py3-none-any.whl`) |
| **4.3.x** | `v42` | Compatible (Fallback) | **BLOCKED** | **Not Supported** (degrades to `STILL_SINGLE`) | `BLENDER_EEVEE_NEXT` | `scene.node_tree`, `file_slots` | Python 3.11 (`py3-none-any.whl`) |
| **4.4.x** | `v44` | Supported | **Blocked by the Blender adapter** (use 4.5 LTS+) | **Supported** (`TABULATED_SOBOL` / `SOBOL_BURLEY` / `BLUE_NOISE`) | `BLENDER_EEVEE_NEXT` | `scene.node_tree`, `file_slots` | Python 3.11 (pure Python) |
| **4.5 LTS** (`4.5.x`) | `v44` | **CERTIFIED** | **CERTIFIED** (Driver **R570+**) | **Supported** (`TABULATED_SOBOL` / `SOBOL_BURLEY` / `BLUE_NOISE`) | `BLENDER_EEVEE_NEXT` | `scene.node_tree`, `file_slots` | Python 3.11 (pure Python) |
| **5.0 – 5.1** | `v50` | Supported | **Blocked by the Blender adapter** (use 5.2 LTS or 5.3.1+) | **Supported** (`TABULATED_SOBOL` / `BLUE_NOISE`) | `BLENDER_EEVEE` | `scene.compositing_node_group`, `NodeGroupOutput`, `media_type` split, `file_output_items`, Denoise input sockets | 5.0: Py 3.11; **5.1+: Py 3.13** (pure Python) |
| **5.2 LTS** (`5.2.x`) | `v50` | **CERTIFIED** | **CERTIFIED** (Driver **R570+**) | **Supported** (`TABULATED_SOBOL` / `BLUE_NOISE`) | `BLENDER_EEVEE` | `scene.compositing_node_group`, `file_output_items`, `blender_tx/*.tx` routed to Worker `.rayflock_tx` | Python 3.13 (`py3-none-any.whl`) |
| **5.3.0** | `v53` | **BLOCKED (Hard Gate)** | **HARD BLOCKED** (upstream regressions `#166913` & `#166795`) | N/A (rejected by `admission.Eligible()` & `probe_node.py`) | N/A | N/A (upgrade to **5.3.1+**) | N/A |
| **5.3.1+** | `v53` | **CERTIFIED (M0 Verified)** | **CERTIFIED** (Driver **R580+ / CUDA 13**) | **Supported** (`TABULATED_SOBOL`, multi-part OpenEXR subimages) | `BLENDER_EEVEE` | `scene.compositing_node_group` + **`scene.compositor_effects`** (Scene Effects Stack), `media_type` split, `file_output_items` | Python 3.13 (`py3-none-any.whl`) |

### Key Blender 5.0–5.3.1 Empirical API Invariants
Verified during Phase M0 against Blender **5.3.1** (Python 3.13.13, OpenImageIO 3.1.16):
1. **Multi-Part OpenEXR Subimages**: Blender 5.3.1 `OPEN_EXR_MULTILAYER` emits multi-part OpenEXR files where each render pass occupies its own subimage (`ViewLayer.Combined`, `ViewLayer.Depth`, `ViewLayer.Denoising Albedo`, `ViewLayer.Denoising Normal`, etc.). RayFlock's `merge_exr_oiio.py` iterates every subimage via `ImageInput.seek_subimage(idx, 0)` and writes all subimages via `ImageOutput.open(..., "AppendSubimage")`, preserving subimage names for `ReplayEngine`.
2. **`ImageFormatSettings.media_type` Split**: Blender 5.0+ requires setting `media_type = 'MULTI_LAYER_IMAGE'` before `file_format = 'OPEN_EXR_MULTILAYER'`, and `media_type = 'IMAGE'` before `PNG`/`WEBP`/`OPEN_EXR`.
3. **Cycles Sampling Pattern Selection**: `blender/adapters/compat.py` tries `TABULATED_SOBOL` first and falls back to `SOBOL_BURLEY` (Blender 4.5+ exposes `TABULATED_SOBOL` directly), and normalizes legacy `'BLUE_NOISE_PURE'` requests to `'BLUE_NOISE'`.
4. **Headless GPU Initialization**: Blender 5.2+ requires calling `gpu.init()` before `gpu.platform.renderer_get()` in `--background` mode. On Blender 4.2–5.1 (where `gpu.init()` does not exist), `compat.check_gpu_hardware_guard()` initializes the context with a 16x16 1-sample EEVEE pass before checking the renderer string.
5. **Headless `CompositorNodeViewer` Limitation**: In Blender 5.3.1 `--background`, `Viewer Node` stays `256×256` zeroed. `warm_session_worker.py` verifies pixel dimensions and automatically uses fast tmpfs `RenderResult.save_render()` (`OPEN_EXR` 16-bit half-float / `WEBP`) on `/dev/shm` (Linux) or RAM/temp storage (macOS/Windows).

---

## 2. Operating System × Hardware × Session Matrix

| Platform & Deployment Mode | Session Type | GPU Compute / Graphics Backends | Cycles | EEVEE / Vulkan | Idle-Only Auto-Yield | CoW Sandbox Method | Platform-Specific Safeguards |
| :--- | :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **macOS Apple Silicon** (M1/M2/M3/M4, Mac Studio, MacBook Pro), `Aqua` `LaunchAgent` | `aqua_launchagent` (`ProcessType=Interactive`) | `Metal` / `MetalRT` (default on M3/M4) | **Full** (OSL excluded) | **Full** (Metal) | **Yes** (`ioreg HIDIdleTime`) | Copy/verify in Worker (CAS supports APFS `unix.Clonefile` + copy fallback) | Prevents `PRIO_DARWIN_BG` E-core lock; scoped `/usr/bin/caffeinate -i -s -w <pid>` per lease; 70% UMA budget + `kern.memorystatus_vm_pressure_level` circuit breaker; battery pause (`pmset`). |
| **Windows 11 Workstation**, User-Session Tray Agent *(Default)* | `interactive` (**Session 1+**) | NVIDIA `OptiX` / `CUDA` / `Vulkan 1.4`; AMD `HIP` / `Vulkan` | **Full** | **Full** (Vulkan) | **Yes** (`GetLastInputInfo()` `<500 ms` yield) | Copy/verify | Windows installer uses `--tray-listen 127.0.0.1:18443` (desktop wrappers use `127.0.0.1:8445`). Disables Win11 **EcoQoS** (`SetProcessInformation`); Win32 Job Object (`KILL_ON_JOB_CLOSE`); persistent `OPTIX_CACHE_PATH`; battery pause (`GetSystemPowerStatus`). |
| **Windows 11 Server**, Optional Windows Service *(Headless)* | `service_session0` (**Session 0**) | NVIDIA `OptiX` / `CUDA` (Compute only) | **Full** | **AUTO-MASKED** (`eevee_verified=false`) | **No** (Session 0 isolated) | Copy/verify | NSSM starts `worker --cycles-only --idle-only=false` with a service-specific `OPTIX_CACHE_PATH`. Win11 EcoQoS and Job Object safeguards remain active. |
| **Linux Native (`systemd`)**, Fedora 44 / RHEL / Ubuntu 24.04 | `headless_systemd` | NVIDIA `OptiX` / `CUDA` / `Vulkan 1.4`; AMD `HIP` / `Vulkan` (`amdgpu` DRM sysfs) | **Full** | **Full** (Headless Vulkan) | Policy / Schedule | Copy/verify in Worker (CAS supports XFS/Btrfs `FICLONE` + copy fallback) | `UnsetEnvironment=DISPLAY WAYLAND_DISPLAY`; `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`; `exit 78` on swrast during EEVEE execution; `DeviceAllow` preserves `/dev/nvidia*`, `/dev/dri/renderD*`, `/dev/kfd`; `After=nvidia-persistenced.service`; `MemoryDenyWriteExecute=no` for PTX JIT. |
| **Linux Docker (`nvidia-container-toolkit`)** | `docker` | NVIDIA `OptiX` / `CUDA` / `Vulkan 1.4` | **Full** | **Full** (Headless Vulkan, **zero `Xvfb`**) | Policy / Schedule | Copy/verify (CAS supports `FICLONE` + copy fallback) | Mandatory `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics`; host-mounted `OPTIX_CACHE_PATH`; `shm_size: 2gb`; non-root `rayflock` user (`video,render`); zero `mesa-vulkan-drivers` or `xvfb`. |

### NVIDIA RTX PRO 4000 Blackwell SFF (`sm_120`) Certification Envelope

Empirically verified on live Fedora 44 workstation (`NVIDIA RTX PRO 4000 Blackwell SFF Edition`, `24467 MiB` GDDR7 ECC, Driver `620.85.02`, `70.00 W` TDP):

| Check | Requirement / Threshold | RayFlock Behavior |
| :--- | :--- | :--- |
| **Blender Release** | **5.3.1+**, **5.2 LTS**, or **4.5 LTS** | **5.3.0** (`#166913`/`#166795`), **4.2–4.4**, and **5.0–5.1** are blocked by `blender/adapters/compat.py` on Blackwell. |
| **NVIDIA Driver** | **R580+** for Blender 5.3.1 (CUDA 13); **R570+** min for 4.5 LTS / 5.2 LTS | `< R570` disables GPU (`driver_blocked`); `R570–R579` warns and excludes Blender 5.3+ jobs (`driverSupportsCUDA13`). |
| **Power Cap (`SwPowerCap`)** | `70 W` SFF TDP | Active `clocks_event_reasons.sw_power_cap` is classified **Healthy (Green)** (normal SFF operating envelope). |
| **Thermal (`HwThermalSlowdown`)** | Active thermal throttle flag | Classified **Warning (Amber)**, surfaced in Web Monitor and `rayflock doctor`. |
| **ECC Memory Health** | `ecc.errors.uncorrected.aggregate.total == 0` | Any uncorrected ECC error (`> 0`) triggers **Hard Isolation (`ecc_fault`)**, immediately disqualifying the GPU (`enabled = false`) to protect render integrity. |
| **OptiX PTX JIT Warmup** | Persistent `OPTIX_CACHE_PATH` | Serialized warmup mutex (`WithOptiXWarmupLock`) + **10-minute first-compile grace window** (`OptiXFirstCompileTimeout`); a persistent cache can reduce subsequent compilation time. |

---

## 3. Feature Support & Automatic Degradation Matrix

| Feature | Supported Versions & Hardware | Pre-Flight Gate / Runtime Behavior | Degradation or Exclusion Rule |
| :--- | :--- | :--- | :--- |
| **Cycles Sample-Range Distributed Rendering** (`STILL_CLUSTER_CYCLES`) | Blender **4.4 – 5.3.1+** on OptiX, CUDA, Metal, HIP, CPU | Shared `seed`, `samples = N_total`, `use_adaptive_sampling = False`, `use_denoising = False`, disjoint `[sample_offset, sample_offset + sample_subset_length)`. | Automatically degrades to `STILL_SINGLE` with visible `degrade_notes` if: Blender `4.2–4.3`, engine is `BLENDER_EEVEE`, `samples < 2`, predicted cluster speedup `<= 15%`, or `< 2` qualified measured workers (unless `prefer_cluster=true`). |
| **Multi-Part EXR Pass-Aware OIIO FP64 Merge** | Finalizer nodes where runtime probe confirms `has_openimageio=true` | FP64 sample-weighted accumulation driven by Manager's authoritative `sample_contributions` ledger: premultiplied `Combined` and `Alpha` weighted sum (never pre-divided); `Denoising Albedo.{R,G,B}` and `Denoising Normal.{X,Y,Z}` linear weighted sum (never renormalized); `Depth.Z` pixel-wise `min`; discrete ID/Vector winner-take-all. | Admission checks `has_openimageio` at runtime; workers lacking `OpenImageIO` are excluded from `FINALIZE_MERGE` tasks. |
| **`ReplayEngine` + Blender 5.3 `compositor_effects` & `AgX`** | Blender **4.2 – 5.3.1+** (`has_replay_engine=true`) | Scheduler/CLI default profile is `NATIVE`; extension-submitted cluster stills request `REPLAY_VERIFIED`. Replays merged Multi-Part EXR via `ReplayEngine(bpy.types.RenderEngine)` + `RenderResult.load_from_file()`, preserving `scene.compositing_node_group`, `scene.compositor_effects`, Glare/Denoise (conditional on `denoise_policy`), `AgX`/OCIO, and sandboxed `File Output` nodes. | M0 verified `ReplayEngine` at the **120.0 dB zero-error ceiling (0.0 max diff)**; `replay_finalize.py` retains a `COMPOSITOR_IMAGE` fallback if `ReplayEngine` is unavailable. |
| **Open Shading Language (OSL)** | Cycles on **CPU** and supported **OptiX** builds | Detected per worker via `bpy.app.build_options.cycles_osl` (`supports_osl`). | **Apple Silicon Metal nodes are automatically excluded** whenever `job.requires_osl = true` (Metal Cycles does not support OSL). |
| **Cryptomatte Passes** | Blender **4.2 – 5.3.1+** | Inspected by Pre-Flight Gate (`spec.has_cryptomatte`). | **V1**: Automatically degrades `STILL_CLUSTER_CYCLES` -> `STILL_SINGLE` (single full-frame render) with explicit note *"Cryptomatte requires a single full-frame render"* to prevent invalid rank-merging. **V1.5 roadmap**: `uint32` MurmurHash3 bit-exact rebinning + manifest union. |
| **EEVEE Vulkan Software-Rasterizer Guard** | Linux / Windows / macOS | Runs isolated graphics child probe (`probe_node.py --graphics-child`) + runtime `check_gpu_hardware_guard()` inspecting `gpu.platform.renderer_get()`. | The probe marks software graphics (`llvmpipe`, `lavapipe`, `swrast`, `softpipe`, `swiftshader`, `mesa software`, `Microsoft Basic Render Driver`) unavailable (`eevee_verified=false`). EEVEE execution and probes using `--require-hw-gpu` exit `78` (`SW_RASTERIZER`). |
| **RayFlock Live Interactive Viewport** | Blender **4.2 – 5.3.1+** (`Warm Blender Daemon`, `use_persistent_data=True`) | In-place `RENDERED` shading takeover (or docked `Image Editor`), optional multi-node `RFVT` progressive tile streaming (`0->N` samples with Cinebench worker overlay), low-res `1 spp` fast-orbit preview, and zero-flash upscale on settle. | 72 mm virtual sensor projection matches `RegionView3D` 1:1. Users can toggle **Cluster Tile Partitioning** in addon preferences; EEVEE tiles add `32 px` overscan by default. |
| **9-Class Pre-Open CAS Asset Closure** | Cross-OS POSIX `//cas/...` paths | Traces UDIM tiles, Image/MovieClip/VSE sequences, OpenVDB, Alembic/USD (`pxr.UsdUtils.ComputeAllDependencies`), Geometry/Sim/Mantaflow/PointCache bakes, nested Linked `.blend` DAG + Library Overrides, `$OCIO`, external fonts, IES/OSL/audio. | Pre-checks cross-OS case collisions (`ErrPathCaseCollision`); routes Blender 5.2+ `blender_tx/*.tx` to writable `.rayflock_tx/` inside each worker sandbox. |

---

## 4. Fidelity Tiers & Empirical Verification Gates (M0 Baseline)

| Fidelity Tier | Intended Workload | Hardware Mixing Allowed? | Default Finalizer Profile | Quantitative Acceptance Gate |
| :--- | :--- | :---: | :--- | :--- |
| **`PREVIEW`** | Interactive Lookdev (`RayFlock Live`), quick lighting checks | Yes (any ready GPU) | Display SDR / HDR live stream | Warm interactive first frame **P50 ≤ 500 ms**, **P95 ≤ 1.2 s** *(M0 M1 8-core: P50 = 348.1 ms, P95 = 417.7 ms, 5.13x over cold)* |
| **`VISUAL`** | Heterogeneous joint Cycles stills (e.g. Blackwell OptiX + Mac Studio Metal) | Yes (verified Cycles workers) | `REPLAY_VERIFIED` | **Gate 4A** (same-backend split vs single-pass): `SSIM ≥ 0.9999`, `PSNR ≥ 60 dB` *(M0: SSIM = 1.000000, PSNR = 148.89 dB)*<br>**Gate 4B** (cross-backend heterogeneous): `SSIM ≥ 0.985`, `PSNR ≥ 34 dB`, `\|Δμ\| < 0.005` |
| **`STRICT`** | Production animation pools and EEVEE shots (EEVEE defaults to `STRICT` only when fidelity is omitted; CLI and extension default to `VISUAL`) | **No** (matches a single `affinity_fingerprint`: `os-arch-backend-series`) | `NATIVE` / `REPLAY_VERIFIED` | Reduces cross-vendor shading variance across frames. |
| **`REFERENCE`** | Regression golden frames, bug repros, color sign-off | **No** (enforces `affinity_fingerprint` matching) | `NATIVE` / `LINEAR_MASTER` | Targets matching hardware/backend cohorts for comparison runs. |

### Reference Hardware Hosts Verified in Phase M0

| Host Role | Hardware | OS | Blender | Key M0 Result |
| :--- | :--- | :--- | :---: | :--- |
| Primary Creator / Metal Test | Apple M1 (8-core GPU, 16 GB UMA) | macOS arm64 | `5.3.1` | E03/E04 `148.89 dB / SSIM 1.0`; E06/E07 warm `P50 348.1 ms`; E08/E09 `ReplayEngine` `120.0 dB` bit-exact; E11 3-level DAG + UDIM pass |
| Blackwell SFF Workstation | NVIDIA RTX PRO 4000 Blackwell SFF (`24467 MiB`, 70W, Driver `620.85.02`) | Fedora 44 Linux x86_64 | `5.3.1` | E10 probe PASS: R580+ gate PASS, 70W `SwPowerCap` healthy, `0` uncorrected ECC errors |
| Apple Silicon Studio Node | Mac Studio (Apple M2 Ultra, 64 GB UMA) | macOS arm64 | `5.3.1` | Verified Metal/UMA target baseline |
| AMD APU Linux Node | AMD Ryzen AI MAX+ PRO 395 w/ Radeon 8060S | Ubuntu Linux x86_64 | `5.3.1` (`/snap/bin/blender`) | Verified non-NVIDIA Linux Vulkan/ROCm worker baseline |
