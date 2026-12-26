# RayFlock

**Open-source heterogeneous distributed rendering and interactive Lookdev platform for Blender 4.2 – 5.3+.**

*Converge every GPU in your studio — NVIDIA Blackwell / RTX (`OptiX` / `Vulkan`), Apple Silicon Mac Studio (`Metal` / `MetalRT`), and multi-OS workstations — onto one frame, while keeping your Blender project 100% local.*

---

## Core Architecture Highlights

- **Single Zero-Dependency Go Binary (`rayflock`)**: Dual-role `Manager + Worker + Local Companion + CLI + embedded Web Monitor` (`CGO_ENABLED=0`, SQLite WAL dual-pool, mDNS + Tailscale support).
- **Zero-Sync CAS Data Plane**: Content-Addressed Read-Only Storage (SHA-256 deduplication, Zstd streaming, chunked resumable uploads for multi-GB OpenVDB/Alembic, APFS `Clonefile` / Linux `FICLONE` zero-copy sandboxes, plus optional shared-mount fast path).
- **Medium-to-Strong Interactive Viewport Linkage (`RayFlock Live`)**: Warm persistent-data remote Blender sessions, declarative allowlisted diff RPC (Camera/Viewport 72mm exact projection, Transform, Lights, Shader inputs, World, Timeline), monotonic revision preemption, docked native `Image Editor` Live View (native `AgX`/OCIO) + optional `POST_VIEW` GPU overlay preserving 3D Gizmos.
- **Cycles Sample-Range Joint Rendering**: Exact Blender 4.4–5.3 `use_sample_subset` + `sample_offset` slicing, authoritative `sample_contributions` ledger with Fencing Token leases, Pass-aware `OpenImageIO` FP64 accumulation, unified OIDN + `ReplayEngine` / 4.2–5.3 Compositor & `AgX` fidelity.
- **Commercial-Grade Studio UX**: Cross-OS Worker Tray (Idle-Only auto-yield, 7×24 schedule grid, per-GPU UUID toggle, VRAM headroom & Scout-Frame peak guard, Drain mode, laptop battery/thermal pause), Multi-Scene/Camera/ViewLayer Render Sets with Pre-Flight Gate, 3-Strike per-job quarantine, and 1-Click Redacted Diagnostics (`rayflock doctor`).

## Documentation

- [RFC-0001 v2.0 — Architecture Specification](docs/rfc/RFC-0001-Architecture-v2.md)
- [Wave-0 Frozen Contracts, SQLite Schema & Wire Protocols](docs/rfc/Wave0-Contracts-and-Protocol.md)
- [20-Hour Multi-Agent Parallel Sprint Master Plan](docs/rfc/Parallel-Sprint-Plan-20h.md)

## Licensing

RayFlock uses a clean dual open-source license boundary:
- **Apache-2.0** (`LICENSES/Apache-2.0.txt`): Go Manager, Worker Supervisor, Local Companion, CLI, Wire Protocol, Web Monitor, Python Client SDK, deployment configs, and docs.
- **GPL-3.0-or-later** (`LICENSES/GPL-3.0-or-later.txt` & `blender/LICENSE`): Blender 4.2+/5.x Extension (`blender/extension/`) and all `bpy`-importing runtime, adapter, live-session, asset-tracer, and finalizer scripts under `blender/`.
