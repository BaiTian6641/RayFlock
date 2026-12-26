# RayFlock — Agent Engineering & Architecture Rules

> **Repository:** `git@github.com:BaiTian6641/RayFlock.git`  
> **Go Module:** `github.com/BaiTian6641/RayFlock`  
> **CLI Binary:** `rayflock`  
> **mDNS Service:** `_rayflock._tcp.local.`  
> **Binary Frame 4CC:** `RFVF`

## 1. Authoritative Design Docs (Read Before Coding)
1. [RFC-0001 v2.0 Architecture Specification](docs/rfc/RFC-0001-Architecture-v2.md)
2. [Wave-0 Frozen Contracts, SQLite WAL DDL & Wire Protocols](docs/rfc/Wave0-Contracts-and-Protocol.md)
3. [20-Hour Multi-Agent Parallel Execution Master Plan](docs/rfc/Parallel-Sprint-Plan-20h.md)

## 2. Hard Architectural & License Invariants (NEVER VIOLATE)
- **Dual Open-Source License Boundary**:
  - `Apache-2.0`: All Go code (`cmd/`, `internal/`), protocol specs, `web/`, `sdk/python/`, `deploy/`, `docs/`.
  - `GPL-3.0-or-later`: **Everything under `blender/`** (`blender/extension/`, `blender/adapters/`, `blender/asset_tracer/`, `blender/runtime/`, `blender/live_session/`, `blender/finalizer/`) — every file that imports `bpy` MUST live strictly inside `blender/` and carry GPL-3.0-or-later headers.
- **Zero-CGO Pure-Go Core**: Build Go binaries with `CGO_ENABLED=0` across `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`. SQLite uses `modernc.org/sqlite` with dual pools (`writeDB` max 1 conn + `BEGIN IMMEDIATE`; `readDB` max N conns) and WAL pragmas in DSN.
- **Blender Thread Safety**: Never run long-lived network threads inside Blender's Python process. `blender/extension/` communicates exclusively with the local Go `rayflock companion` over non-blocking local IPC + `bpy.app.timers`.
- **Blender Version & Hardware Hard Gates**:
  - Blender 4.2–4.5 vs 5.0–5.2 vs 5.3.1+ version adapters are mandatory (`scene.node_tree` → `scene.compositing_node_group` → `scene.compositor_effects`; `BLENDER_EEVEE_NEXT` ↔ `BLENDER_EEVEE`; `CompositorNodeOutputFile.file_output_items`; `Denoise` input sockets; pure-Python `py3-none-any.whl` only to survive Blender 5.1 Python 3.11 → 3.13 ABI break).
  - Target workstation GPU: **NVIDIA RTX PRO 4000 Blackwell SFF** (`sm_120`, 24 GB GDDR7 ECC, 70W TDP, Vulkan 1.4). Skip Blender 5.3.0 (Blackwell `#166913`/`#166795`); require Blender `5.3.1+` / `5.2 LTS` / `4.5 LTS` and R580+ driver for CUDA 13; treat 70W `SwPowerCap` as healthy envelope; check NVML uncorrected ECC errors.
  - Windows 11: User-Session Tray Agent default (Session 0 auto-masks to Cycles-only), explicitly disable Win11 `EcoQoS` on child `blender.exe`, use Win32 Job Objects (`KILL_ON_JOB_CLOSE`).
  - macOS Apple Silicon: `Aqua` `LaunchAgent` (`ProcessType=Interactive`), scoped `IOPMAssertion` + `caffeinate -i -s -w <pid>`, UMA memory-pressure circuit breaker, APFS `unix.Clonefile` CoW sandboxes.
  - Linux: `unset DISPLAY WAYLAND_DISPLAY`, `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"`, mandatory `gpu.platform.renderer_get()` fail-fast guard (`exit 78`), `NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics` in Docker.
- **Distributed Cycles Sample-Range Math**: Use `use_sample_subset = True`, `sample_offset`, `sample_subset_length`, identical `seed`, `samples = N_total`, `use_adaptive_sampling = False`, `use_denoising = False`, and `OpenImageIO` pass-aware FP64 accumulation with Manager's authoritative `sample_contributions` ledger + `lease_generation` fencing tokens.
- **Security**: Always launch Worker Blender with `--factory-startup --disable-autoexec` and scrubbed Python env vars; autoexec requires Worker opt-in + Admin Ed25519 signature over `manifest_hash`. Never execute arbitrary Python over live-session RPC.

## 3. Parallel Multi-Agent Workflow Rules
- **Wave-0 Freeze First**: Lock `go.mod`, `internal/protocol/`, `internal/contracts/`, `internal/store/migrations/001_init.sql`, and `internal/testutil/` before fanning out parallel streams.
- **Git Worktree Isolation**: Every parallel coding stream (including `Official Codex (gpt-6.3-astra / xhigh)`) MUST work in its own dedicated `git worktree` and own strictly disjoint directories. Never write to the same worktree concurrently from two agents.
- **Sequential Gate Merges**: Only the Orchestrator merges completed worktree branches into `main`, running `go test -race ./...`, `pytest`, `npm run build`, and `blender --command extension validate` at every gate.
