<!-- SPDX-License-Identifier: Apache-2.0 -->
# RayFlock Architecture, License Compliance & Security Model

This document specifies RayFlock's dual open-source license boundary, threat model, cryptographic access controls, sandbox integrity invariants, distributed lease fencing, and diagnostic redaction guarantees.

---

## 1. Dual Open-Source License Compliance Boundary

Upstream Blender's Python API (`bpy`) is licensed under **GNU General Public License v2.0 or later (`GPL-2.0-or-later`)** (standalone Cycles is `Apache-2.0`). RayFlock licenses its own `blender/` subtree under **`GPL-3.0-or-later`** and separates processes, repository directories, and release packages so both licenses remain clear and mechanically checkable.

### 1.1 Directory Ownership & License Mapping

| Scope | License (SPDX) | Included Components |
| :--- | :--- | :--- |
| **Everything outside `blender/`** | **`Apache-2.0`** (`LICENSES/Apache-2.0.txt`) | Go Control Plane (`internal/manager`, `internal/scheduler`, `internal/session`, `internal/store`, `internal/auth`, `internal/cas`, `internal/discovery`), Go Worker Supervisor & Local Companion (`internal/worker`, `internal/companion`), CLI & Tray (`cmd/rayflock`, `internal/tray`), Wire Protocol & Contracts (`internal/protocol`, `internal/contracts`), Web Monitor SPA (`web/`), Pure-Python Client SDK (`sdk/python/`), Deployment manifests & scripts (`deploy/`, `scripts/`), Documentation (`docs/`). |
| **Everything inside `blender/`** | **`GPL-3.0-or-later`** (`LICENSES/GPL-3.0-or-later.txt` & `blender/LICENSE`) | RayFlock for Blender Extension (`blender/extension/`), Blender 4.2–5.3+ version adapters (`blender/adapters/`), 9-class asset tracer & DAG rewriter (`blender/asset_tracer/`), headless render/probe runtime (`blender/runtime/`), warm live-session daemon (`blender/live_session/`), OpenImageIO + `ReplayEngine` finalizer (`blender/finalizer/`), M0 verification scripts (`blender/m0/`). |

### 1.2 Architectural Isolation & Mechanical Enforcement
1. **Strict Process & IPC Boundary**: The Apache-2.0 Go binaries (`rayflock manager`, `rayflock worker`, `rayflock companion`) **never** link against Blender or embed CPython. All communication with Blender crosses an OS process boundary:
   - **Creator side**: `blender/extension/` (GPL-3.0) communicates with the local Apache-2.0 `rayflock companion` exclusively over local IPC (Unix Domain Socket on macOS/Linux, loopback HTTP on Windows) driven by main-thread `bpy.app.timers`. This preserves license independence while obeying Blender's *Python Threads are Not Supported* rule.
   - **Worker side**: `internal/worker/SubprocessBlenderExecutor` spawns `blender` as a child process using standard CLI flags, JSON spec files, stdout/stderr pipes, and framed `RFVF`/`RFVT` binary streams.
2. **Automated CI License Gate (`make license-check`)**: Every merge gate and CI build verifies that **zero** Python files outside `blender/` import `bpy`:
   ```bash
   grep -rn --include="*.py" -E '^\s*(import\s+bpy|from\s+bpy\b)' . \
     --exclude-dir=blender --exclude-dir=.git --exclude-dir=node_modules --exclude-dir=.worktrees
   ```
3. **Pure-Python Extension Distribution**: `blender/extension/` ships pure-Python code with zero bundled binary wheels, validates cleanly with `blender --command extension validate`, and runs across Blender 4.2–5.0 (Python 3.11) and Blender 5.1–5.3+ (Python 3.13).
4. **Package License Notices**: The extension ZIP contains the `GPL-3.0-or-later` SPDX metadata declared in `blender_manifest.toml`; `rayflock_blender_runtime` archives include `blender/LICENSE`; the Linux NVIDIA Docker image bundles the repository `LICENSE` alongside `LICENSES/Apache-2.0.txt` and `LICENSES/GPL-3.0-or-later.txt`.

---

## 2. Threat Model & Blender Subprocess Hardening

Rendering untrusted or third-party `.blend` files on a shared studio cluster presents three high-severity attack vectors:
1. **Arbitrary Python execution** embedded in `.blend` Text data-blocks (`Register` scripts), Drivers, or startup add-ons.
2. **Arbitrary file write / path traversal** via malicious `CompositorNodeOutputFile` paths or crafted CAS manifests.
3. **Remote code execution via live-viewport RPC** or poisoned host Python environment variables.

### 2.1 Mandatory Headless Invocation Invariant
Every Blender subprocess launched by `internal/worker/subprocess_executor.go` (`BuildBlenderArgs`) enforces:
- `--background` (non-interactive headless execution)
- `--factory-startup` (ignores host user preferences, third-party add-ons, and startup `.blend` files)
- `--disable-autoexec` (**ALWAYS present by default**; blocks embedded `.blend` auto-run Python scripts and Python drivers)

### 2.2 Child Environment Scrubbing
Before spawning any Blender process (`internal/worker/proc_common.go` `ScrubEnvForOS`), RayFlock unconditionally strips Python/Blender code-injection variables:
- `PYTHONPATH`
- `PYTHONHOME`
- `PYTHONSTARTUP`
- `BLENDER_USER_SCRIPTS`

On Linux, RayFlock additionally strips `DISPLAY` and `WAYLAND_DISPLAY` and injects `VK_LOADER_DRIVERS_DISABLE="*lavapipe*,*lvp*,*swrast*"` to prevent both X11 hijacking and silent CPU software rasterization.

### 2.3 Autoexec Authorization (Worker Opt-In + Admin Ed25519 Grant)
Certain production rigs (e.g., Rigify UI scripts or custom Python drivers) require Blender script execution. RayFlock enforces a **cryptographic dual-lock** before passing `--enable-autoexec`:

```mermaid
flowchart LR
    A["1. Asset Closure<br/>SHA-256 manifest_hash"] --> B["2. Admin Grant<br/>Ed25519('rayflock:autoexec-grant:v1:' + manifest_hash)"]
    B --> C["3. Manager Submit & Dispatch<br/>VerifyAutoexecGrant() against active<br/>Admin pubkey_ed25519"]
    C --> D["4. Worker Pre-Launch Gate<br/>Verify local allow_autoexec == 1<br/>and Admin signature on manifest_hash"]
    D -->|Verified| E["Launch with --enable-autoexec<br/>for exact manifest_hash"]
    D -->|Otherwise| F["Launch with --disable-autoexec"]
```

- **Lock 1 (Worker Owner Consent)**: Every worker defaults to `allow_autoexec = 0`. A studio machine never executes `.blend` Python unless its owner explicitly enables it in local worker policy. Manager cannot override a worker's `allow_autoexec = 0`.
- **Lock 2 (Admin Ed25519 Signature over `manifest_hash`)**: Implemented in `internal/auth/auth.go` (`SignAutoexecGrant` / `VerifyAutoexecGrant`):
  - Domain-separated signed message: `rayflock:autoexec-grant:v1:<lowercase_manifest_sha256>`.
  - Verified against an active, non-revoked, unexpired `admin` token's registered `pubkey_ed25519` stored in `auth_tokens`.
  - Because `manifest_hash` commits to the `.blend` file and every external dependency SHA-256, modifying even a single byte of any script or linked library invalidates the signature and causes `ErrForbidden`.

### 2.4 Allowed Live-Session Updates
`RayFlock Live` (`internal/session/diff.go` and `blender/live_session/patches.py`) does not accept or evaluate arbitrary Python strings over the network. Each WebSocket patch must match a typed schema (`CameraPatch`, `ObjectTransformPatch`, `LightPatch`, `ShaderInputPatch`, `WorldPatch`, and scalar fields including `frame`, `samples`, `progressive`, `resolution_x`, `resolution_y`, `denoise`, and `tile`), narrowing the attack surface available to authenticated `client` tokens.

### 2.5 Compositor `File Output` Redirection & Filename Sanitization
A malicious `.blend` file can define `CompositorNodeOutputFile` nodes pointing to `/etc/...`, `~/.ssh/...`, or `../../...`. Before executing any render or finalizer pass, `blender/adapters/compat.py` (`redirect_file_output_nodes`) walks every compositor tree (`scene.node_tree`, `scene.compositing_node_group`, `scene.compositor_effects`, and nested node groups), redirects `.directory` / `.base_path` into an exclusive `tempfile.mkdtemp` inside the task sandbox output directory, and strips path separators / traversal sequences from `file_name`, `file_output_items[*].name`, and `file_slots[*].path`.

---

## 3. Authentication, Pairing & Transport Security

### 3.1 Opaque Role-Scoped Bearer Tokens
Implemented in `internal/auth/auth.go`:
- **Entropy**: 256-bit (`32` CSPRNG bytes) base64url secret prefixed by role:
  - `rf_adm_` — Cluster administration, token minting/revocation, Ed25519 autoexec signing.
  - `rf_wrk_` — Worker WebSocket control channel, task execution, CAS read/write, live sessions (`worker:connect`, `tasks:execute`, `cas:read`, `cas:write`, `sessions:execute`).
  - `rf_cli_` — Artist client / Blender Extension / Python SDK job & live-session submission.
  - `rf_join_` — Short-lived single-use worker onboarding token (`nodes:join`).
- **Database Hash Storage vs. Local Credential Files**: SQLite (`auth_tokens`) stores only `token_prefix` (role prefix + 8 chars for indexed lookup) and `token_hash` (32-byte SHA-256 digest). Verification uses `crypto/subtle.ConstantTimeCompare` and checks `revoked_at`, `expires_at`, `single_use`/`used_at`, and required scope. `single_use` is restricted to `join` tokens; revoking or expiring a token actively cancels established WebSocket sessions bound to that `token_id`. On workstations, plaintext runtime credentials are stored with `0600` permissions in local enrollment/state files (`worker.token`, `<data-dir>/internal_creds.json`, `companion.json`, and optional desktop bootstrap output logs), which must remain private to the local OS user.

### 3.2 Atomic Single-Use Pairing PIN & Join Exchange
- **6-Digit Pairing PIN** (`CreatePairingPIN`): Uniform CSPRNG `000000`–`999999` bound to a short-lived `rf_join_` token (default 10-minute TTL). Stored only as a SHA-256 hash in memory and matched in constant time.
- **Atomic Consumption** (`ExchangeJoinToken`): Marks the `rf_join_` token consumed inside a SQLite `BEGIN IMMEDIATE` conditional update (`MarkTokenUsed`) before minting a persistent `rf_wrk_` token bound to the worker's `worker_id` and Ed25519 public key. Concurrent replay attempts receive `ErrUnauthorized`.

### 3.3 Transport Encryption & Discovery
- **TLS by Default**: Manager listens over HTTPS/WSS (`:8443` default). On LAN clusters without an enterprise CA, clients and workers support **TOFU (Trust On First Use)** certificate fingerprint pinning stored locally at first pairing, detecting subsequent MITM certificate swaps.
- **LAN mDNS vs. Tailscale**: `_rayflock._tcp.local.` advertises service presence and TLS fingerprint metadata on trusted LANs only; cross-subnet or remote workers bypass mDNS and connect explicitly over WireGuard/Tailscale (`https://<tailnet-host>:8443`).

---

## 4. CAS Data Plane, Path-Traversal & Case-Collision Safety

### 4.1 Strict Virtual Path Sanitization (`SanitizeVirtualPath`)
Every virtual path in a CAS `Manifest` (and every relative path resolved under `shared_mounts`) is validated by `internal/protocol/validate.go`:
- Rejects empty strings, invalid UTF-8, and paths `> 1024` bytes.
- Rejects ASCII control bytes (`< 0x20`, `0x7f`), NUL bytes, and Windows backslashes (`\`).
- Rejects absolute or home-relative prefixes (`/`, `~`), Windows drive letters (`C:`), and any colon (`:`).
- Rejects `.` and `..` path segments, empty segments (`//`), trailing spaces or trailing dots on any segment (Windows filesystem quirk), and Windows reserved device names (`CON`, `PRN`, `AUX`, `NUL`, `COM1`–`COM9`, `LPT1`–`LPT9`, with or without extensions).
- Enforces post-clean containment (`out` is neither `".."` nor prefixed by `"../"`).
- Artifact downloads additionally enforce `IsSafeArtifactName` (single filename without `/` or `\`) on both Manager acceptance and CLI download, and serve non-raster artifacts with `Content-Disposition: attachment`, `Content-Security-Policy: sandbox`, and `X-Content-Type-Options: nosniff`. Authenticated CAS downloads set `Cache-Control: private, no-store`.

### 4.2 Cross-OS Case-Collision & Sandbox Containment
- **Case-Insensitive Collision Rejection (`ValidateManifest`)**: Linux filesystems are typically case-sensitive whereas macOS APFS (default) and Windows NTFS are case-insensitive. `ValidateManifest` tracks lowercase normalized paths and rejects manifests containing colliding entries (e.g. `textures/Wood.png` vs `textures/wood.png`) with `ErrPathCaseCollision` before a job is accepted.
- **Reserved `.rayflock_tx` Guard**: `MaterializeSandbox` rejects any manifest entry colliding with `.rayflock_tx` (the writable per-sandbox directory for Blender 5.2+ `.tx` derived texture caches).
- **Secondary Escape Check**: `MaterializeSandbox` verifies `filepath.Rel(absSandbox, dstPath)` never escapes `absSandbox`; `resolveSharedMountFile` applies longest-prefix matching + `SanitizeVirtualPath` + `filepath.Rel` containment + exact file-size check before cloning/linking from a read-only studio NAS mount.

### 4.3 Content Integrity & Pin-Safe Garbage Collection
- **End-to-End SHA-256 Verification**: Blobs are verified against their declared lowercase 64-hex SHA-256 on upload (`PutStream` / `CommitChunkedUpload`) and again on Zstd decompression during sandbox materialization (`ErrChecksumMismatch` aborts immediately).
- **Pin-Safe Atomic GC (`internal/cas/gc.go`)**: Active jobs and warm sessions hold foreign-keyed rows in `cas_pins` maintaining `cas_blobs.ref_pin_count >= 0`. During GC, `evictCandidate` acquires a per-SHA mutex, re-checks `LastAccessedAt` and `RefPinCount`, and executes **`Store.DeleteBlobIfUnpinned` inside SQLite FIRST**. On-disk blob and cache files are unlinked **only** if SQLite atomically confirmed `ref_pin_count == 0` and deleted the metadata row — eliminating TOCTOU deletion of in-flight assets.

---

## 5. Lease Fencing & Process Termination

### 5.1 Monotonic Fencing Tokens (`lease_generation` + `lease_token`)
In distributed rendering, a worker that temporarily stalls (network partition, laptop sleep, or slow disk) may wake up and attempt to upload results after its task lease has expired and been reassigned to a healthy worker. RayFlock prevents split-brain corruption at the SQLite transaction layer (`internal/store/jobs.go`):

1. **Atomic Claim (`ClaimNextTask`)**: Inside a single-writer `BEGIN IMMEDIATE` transaction, Manager increments `tasks.lease_generation = lease_generation + 1` and mints a fresh 128-bit random `lease_token`.
2. **Stale-Lease Rejection**: Every mutating worker call — `RenewTaskLease`, `RecordSampleContribution`, `CompleteTask`, and `FailTaskAndRecordStrike` — must present the exact current `(lease_generation, lease_token)`. Any stale or zombie worker is rejected with `ErrStaleLease`.
3. **Authoritative `sample_contributions` Ledger**:
   - Enforces `UNIQUE(job_id, frame_num, sample_start, sample_count)` at the schema level.
   - Executes an explicit half-open interval overlap query (`sample_start < newEnd AND (sample_start + sample_count) > newStart`) inside `BEGIN IMMEDIATE` before inserting any contribution.
   - Guarantees **zero duplicate weighting** and **zero overlapping sample ranges** even across speculative hedge tasks (`hedge_of_task_id`) and network flaps.

### 5.2 Cross-OS Process Termination
To terminate canceled, yielded (`<500 ms` Idle-Only), or failed `blender` child processes and release GPU memory:
- **macOS & Linux (`internal/worker/proc_unix.go`)**: Spawns Blender in its own process group (`Setpgid = true`). Termination sends `SIGTERM` to `-pgid`, waits for `GraceTimeout` (default `3 s`), then sweeps `-pgid` with `SIGKILL` (followed by a post-`Wait` sweep for detached grandchildren).
- **Windows (`internal/worker/proc_windows.go`)**: Assigns every `blender.exe` to a dedicated Win32 Job Object configured with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`. Calling `TerminateJobObject` or closing the handle (including if `rayflock.exe` itself crashes) instructs the Windows kernel to terminate `blender.exe` and all child processes atomically.

---

## 6. `rayflock doctor` Redaction Scope

Running `rayflock doctor --manager <url> --bundle-out <path.tar.gz>` (or `GET /api/v1/diagnostics/bundle`) downloads a `.tar.gz` troubleshooting archive containing five JSON files: `summary.json`, `workers.json`, `jobs.json`, `audit_events.json`, and `runtime.json`.

### What Is Included
- Cluster and runtime summary (`summary.json`, `runtime.json`): OS, architecture, Manager version, configured timeouts, and worker counts.
- Worker topology and telemetry (`workers.json`): OS, arch, CPU cores, session type, Blender runtimes, verified capabilities, affinity fingerprints, GPU name/driver/VRAM/power/ECC counters, and WDDM/OptiX status.
- Job metadata and recent audit trail (`jobs.json`, `audit_events.json`): job IDs, fidelity tiers, error classes, `degrade_notes`, and recent `events_audit` rows.

### Redaction Rules (`internal/manager/doctor.go`)
| Category | Handling |
| :--- | :--- |
| **Bearer & Join Tokens** | Token secrets matching `rf_adm_*`, `rf_wrk_*`, `rf_cli_*`, `rf_join_*` and `Authorization:`/`Cookie:` header strings are scrubbed by the doctor redactor. Only non-secret `token_id`, role, and scope metadata are exported. |
| **Pairing PINs** | Omitted from diagnostics bundles (startup console/service logs are not included in the archive). |
| **Cryptographic Private Keys** | TLS server private keys (`*.key`) and Admin/Worker Ed25519 private keys are not exported. |
| **SQLite Raw Database & CAS Assets** | Raw `.blend` files, textures, rendered frames, and `rayflock.db` files are not exported. |
| **Host Paths & URL Credentials** | User home paths (`/Users/<name>`, `C:\Users\<name>`, `/home/<name>`) and embedded `user:pass@host` URL credentials are redacted before archiving. |

> **Operator Note**: Review all five files (`summary.json`, `workers.json`, `jobs.json`, `audit_events.json`, `runtime.json`) before sharing a bundle publicly in case scene titles, worker hostnames, or job names contain NDA client information.
