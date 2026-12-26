# RayFlock — Wave-0 冻结工程契约、数据库 Schema、通信协议与 QA 验证规范

> **Go Module**：`github.com/BaiTian6641/RayFlock` · **CLI**：`rayflock` · **mDNS**：`_rayflock._tcp.local.` · **Token 前缀**：`rf_adm_` / `rf_wrk_` / `rf_cli_` / `rf_join_` · **二进制帧 Magic**：`RFVF`  
> 本文档为多代理并行开发前的唯一接口真相源。Wave-0 冻结后，各并行流在独立 Git Worktree 中按契约编码，零文件冲突。

---

## 1. 纯 Go 零 CGO 技术栈选型（5 平台交叉编译）

所有目标平台（`darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64`）以 **`CGO_ENABLED=0`** 编译：
- **SQLite WAL**：`modernc.org/sqlite` — 双连接池隔离：`writeDB` 限 `SetMaxOpenConns(1)` 且全部写事务走 `BEGIN IMMEDIATE`；`readDB` 开 `min(16, NumCPU*2)`。DSN 统一：`?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)`。
- **HTTP & WebSocket**：Go 1.22+ stdlib `net/http.ServeMux` + `github.com/coder/websocket`。
- **流式压缩**：`github.com/klauspost/compress/zstd`（`sync.Pool` 复用 + `zstd.WithEncoderConcurrency(1)`）。
- **mDNS / CLI / OS / GPU 遥测**：`github.com/grandcat/zeroconf`（封装在 `internal/discovery` 接口后）、`github.com/spf13/cobra`、`golang.org/x/sys`、`github.com/NVIDIA/go-nvml/pkg/nvml`（动态 `dlopen` 优雅降级）、stdlib `crypto/ed25519` / `crypto/sha256` / `crypto/subtle` / `log/slog`。
- **Web Monitor**：TypeScript + Vite SPA，编译后经 `go:embed` 内嵌进 `rayflock` 二进制。
- **Blender 端（`GPL-3.0-or-later`）**：纯 Python `py3-none-any.whl` 依赖 + Blender 预置 `numpy` / `OpenImageIO` / `PyOpenColorIO` / `pxr` / `gpu`（零 C-ABI 绑定，跨 Blender 4.2 Py3.11 → 5.1–5.3 Py3.13）。

---

## 2. Monorepo 目录所有权与双许可证边界

```text
RayFlock/
├── LICENSE                         # 双许可证边界声明
├── LICENSES/
│   ├── Apache-2.0.txt              # Go 控制面/Worker/Companion/CLI/协议/Web/Python SDK
│   └── GPL-3.0-or-later.txt        # blender/ 目录下所有导入 bpy 的代码
├── go.mod / go.sum                 # [WAVE 0 锁定]
├── cmd/rayflock/                   # [Stream H] up|manager|worker|companion|tray|render|live|doctor|token
├── internal/
│   ├── protocol/                   # [WAVE 0 冻结] REST DTO、WS 信封、36B RFVF 帧编解码、错误码
│   ├── contracts/                  # [WAVE 0 冻结] Store/BlobStore/Scheduler/Session/Executor/Auth 接口
│   ├── testutil/                   # [WAVE 0 冻结] FakeClock、临时目录、确定性 EXR/PNG 测试夹具
│   ├── store/                      # [Stream A] 双池 SQLite WAL + migrations/001_init.sql
│   ├── auth/                       # [Stream A] 6位PIN/JoinToken、SHA-256 令牌、Ed25519 Autoexec 签名
│   ├── discovery/                  # [Stream A] mDNS _rayflock._tcp.local. + 显式 TCP/Tailscale
│   ├── cas/                        # [Stream B] Zstd 流式 CAS、>64MiB 分块续传、CoW 沙盒、Pin-Safe GC
│   ├── scheduler/                  # [Stream C] 算力画像、Scout VRAM、Sample-Range、Fencing 租约、3-Strike
│   ├── session/                    # [Stream C] Warm Session 协调、Diff 合并、单调 Rev 抢占、环形帧扇出
│   ├── worker/                     # [Stream D] 能力验证探针、EcoQoS/UMA/OptiX 预热、PGID/JobObject、MockExecutor
│   ├── companion/                  # [Stream D] 本地轻量 Go 伴生代理（UDS/NamedPipe 零线程 IPC）
│   ├── tray/                       # [Stream H] 跨平台 Worker Tray（Idle-Only、7×24 时间表、逐 GPU、Drain）
│   ├── manager/                    # [Stream G] HTTP/2 REST + WS、TLS/Tailscale、go:embed Web UI、doctor 诊断包
│   └── chaos/                      # [Stream L] 混沌故障注入 C1–C6 + Go Fuzzers
├── blender/                        # [GPL-3.0-or-later 严格边界]
│   ├── LICENSE                     # GPL-3.0-or-later
│   ├── extension/                  # [Stream I] Blender 4.2–5.3 Extension（blender_manifest.toml + UI + Live View）
│   ├── adapters/                   # [Stream E] v42 / v44 / v50 / v53 版本适配器
│   ├── asset_tracer/               # [Stream K] 9 类资产闭包 + 自底向上 DAG 重写 + Smart Unpack-to-CAS
│   ├── runtime/                    # [Stream E] probe_node.py / render_slice.py / render_frame.py（软光栅 exit 78）
│   ├── live_session/               # [Stream E] warm_session_worker.py（Persistent Data + Viewer Node 抽帧）
│   └── finalizer/                  # [Stream E] merge_exr_oiio.py + replay_finalize.py
├── web/                            # [Stream F] RayFlock Monitor (TypeScript + Vite SPA)
├── sdk/python/                     # [Stream H] Apache-2.0 rayflock-client 纯 Python SDK
├── tests/golden/                   # [Stream E/M] 真实无头 Blender 黄金场景 + Gate 4A/4B 校验器
├── deploy/                         # [Stream J] Win Tray/Autologon/Service、macOS LaunchAgent、Linux systemd/Docker
└── docs/                           # [Stream J] RFC-0001 v2.0、OpenAPI 3.1、兼容性矩阵、中英双语手册
```

---

## 3. 核心 Go 接口契约（`internal/contracts/`）

```go
package contracts

import (
	"context"
	"io"
	"time"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type Store interface {
	UpsertWorker(ctx context.Context, w protocol.WorkerRecord) error
	UpdateWorkerHeartbeat(ctx context.Context, workerID string, hb protocol.WorkerHeartbeat) error
	SetWorkerPolicy(ctx context.Context, workerID string, policy protocol.WorkerPolicy) error
	ListWorkers(ctx context.Context, filter protocol.WorkerFilter) ([]protocol.WorkerRecord, error)
	MarkStaleWorkersOffline(ctx context.Context, cutoff time.Time) ([]string, error)

	CreateJobWithTasksAndPins(ctx context.Context, job protocol.Job, tasks []protocol.Task, casHashes []string) error
	GetJob(ctx context.Context, jobID string) (protocol.Job, error)
	ListJobs(ctx context.Context, filter protocol.JobFilter) ([]protocol.Job, error)
	UpdateJobState(ctx context.Context, jobID string, state protocol.JobState, patch protocol.JobStatePatch) error
	ListTasksByJob(ctx context.Context, jobID string) ([]protocol.Task, error)
	ClaimNextTask(ctx context.Context, req protocol.TaskClaimRequest) (*protocol.Task, error)
	RenewTaskLease(ctx context.Context, taskID string, leaseGen int64, leaseToken string, ttl time.Duration, checkpoint []byte) error
	RecordSampleContribution(ctx context.Context, contrib protocol.SampleContribution) (allRangesCovered bool, err error)
	CompleteTask(ctx context.Context, taskID string, leaseGen int64, leaseToken string, res protocol.TaskCompletion) (jobReadyToFinalize bool, err error)
	FailTaskAndRecordStrike(ctx context.Context, taskID string, leaseGen int64, leaseToken string, fail protocol.TaskFailure) (quarantined bool, err error)
	RequeueExpiredLeases(ctx context.Context, now time.Time) (int, error)
	CancelJobAndTasks(ctx context.Context, jobID string) (affectedWorkerIDs []string, err error)

	RecordBlob(ctx context.Context, b protocol.BlobMeta) error
	HasBlobs(ctx context.Context, hashes []string) (map[string]protocol.BlobMeta, error)
	TouchBlobs(ctx context.Context, hashes []string, now time.Time) error
	ReleasePins(ctx context.Context, ownerType, ownerID string) error
	SelectEvictableBlobs(ctx context.Context, graceCutoff time.Time, limit int) ([]protocol.BlobMeta, error)
	DeleteBlobIfUnpinned(ctx context.Context, sha256 string) (bool, error)
	UpsertChunkedUpload(ctx context.Context, u protocol.ChunkedUpload) error
	GetChunkedUpload(ctx context.Context, uploadID string) (protocol.ChunkedUpload, error)
	DeleteChunkedUpload(ctx context.Context, uploadID string) error

	CreateSessionWithPins(ctx context.Context, s protocol.WarmSession, casHashes []string) error
	UpdateSessionState(ctx context.Context, sessionID string, patch protocol.SessionPatch) error
	GetSession(ctx context.Context, sessionID string) (protocol.WarmSession, error)
	ExpireStaleSessions(ctx context.Context, now time.Time) ([]protocol.WarmSession, error)
	InsertArtifact(ctx context.Context, a protocol.Artifact) error
	ListArtifacts(ctx context.Context, jobID string) ([]protocol.Artifact, error)
	CreateToken(ctx context.Context, t protocol.AuthTokenRecord) error
	LookupTokenByPrefix(ctx context.Context, prefix string) ([]protocol.AuthTokenRecord, error)
	RevokeToken(ctx context.Context, tokenID string) error
	AppendAuditEvent(ctx context.Context, ev protocol.AuditEvent) error
}

type BlobStore interface {
	CheckMissing(ctx context.Context, hashes []string) (missing, present []string, err error)
	PutStream(ctx context.Context, expectedSHA string, expectedSize int64, codec protocol.Codec, r io.Reader) (protocol.BlobMeta, error)
	OpenStream(ctx context.Context, sha256 string, acceptZstd bool) (io.ReadCloser, protocol.BlobMeta, protocol.Codec, error)
	InitChunkedUpload(ctx context.Context, req protocol.InitUploadRequest) (protocol.ChunkedUpload, error)
	PutChunk(ctx context.Context, uploadID string, chunkIdx int, chunkSHA string, codec protocol.Codec, r io.Reader) error
	CommitChunkedUpload(ctx context.Context, uploadID string) (protocol.BlobMeta, error)
	RunGC(ctx context.Context, now time.Time) (reclaimedBytes int64, deletedCount int, err error)
	MaterializeSandbox(ctx context.Context, manifest protocol.Manifest, sandboxDir string, sharedMounts map[string]string) (blendPath string, err error)
}

type Scheduler interface {
	SubmitJob(ctx context.Context, req protocol.CreateJobRequest, actor string) (protocol.Job, error)
	SubmitRenderSet(ctx context.Context, req protocol.CreateRenderSetRequest, actor string) ([]protocol.Job, error)
	PauseJob(ctx context.Context, jobID string, mode protocol.StopMode) error
	ResumeJob(ctx context.Context, jobID string) error
	OnWorkerConnected(ctx context.Context, w protocol.WorkerRecord, push chan<- protocol.WorkerServerMsg)
	OnWorkerDisconnected(ctx context.Context, workerID string)
	OnWorkerMessage(ctx context.Context, workerID string, msg protocol.WorkerClientMsg) error
	RunLoop(ctx context.Context) error
}

type SessionCoordinator interface {
	CreateSession(ctx context.Context, req protocol.CreateSessionRequest, actor string) (protocol.WarmSession, error)
	ApplyDiff(ctx context.Context, sessionID string, diff protocol.SessionDiff) error
	ResyncSnapshot(ctx context.Context, sessionID string, newManifestHash string, newEpoch uint64) error
	RenewLease(ctx context.Context, sessionID string) (time.Time, error)
	CloseSession(ctx context.Context, sessionID string, reason string) error
	SubscribeFrames(ctx context.Context, sessionID string) (frames <-chan []byte, ctrl <-chan protocol.SessionEvent, unsub func(), err error)
	HandleWorkerFrame(sessionID string, rawFrame []byte)
}

type BlenderExecutor interface {
	Probe(ctx context.Context) (protocol.NodeCapabilities, error)
	RunTask(ctx context.Context, spec protocol.TaskExecSpec, onProgress func(protocol.TaskProgress)) (protocol.TaskExecResult, error)
	RunFinalize(ctx context.Context, spec protocol.FinalizeExecSpec) (protocol.FinalizeResult, error)
	StartWarmSession(ctx context.Context, spec protocol.WarmSessionStartSpec) (WarmSessionHandle, error)
}

type WarmSessionHandle interface {
	SendDiff(ctx context.Context, diff protocol.SessionDiff) error
	CancelRevision(ctx context.Context, epoch uint64, rev uint64) error
	Frames() <-chan []byte
	Close() error
}

type Authenticator interface {
	VerifyBearer(ctx context.Context, rawToken string, requiredScope string) (protocol.Principal, error)
	ExchangeJoinToken(ctx context.Context, joinToken string, workerID string, pubKeyEd25519 []byte) (workerToken string, err error)
	VerifyAutoexecGrant(ctx context.Context, manifestHash string, grantSig []byte, signerID string) error
}
```

---

## 4. 完整 SQLite WAL Schema（`internal/store/migrations/001_init.sql`）

```sql
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);

CREATE TABLE auth_tokens (
    token_id       TEXT PRIMARY KEY,
    token_prefix   TEXT NOT NULL,
    token_hash     BLOB NOT NULL,
    role           TEXT NOT NULL CHECK (role IN ('admin','worker','client','join')),
    subject_id     TEXT NOT NULL,
    scopes_json    TEXT NOT NULL,
    pubkey_ed25519 BLOB,
    single_use     INTEGER NOT NULL DEFAULT 0,
    used_at        INTEGER,
    expires_at     INTEGER,
    revoked_at     INTEGER,
    created_at     INTEGER NOT NULL
);
CREATE INDEX idx_auth_tokens_prefix ON auth_tokens(token_prefix) WHERE revoked_at IS NULL;

CREATE TABLE workers (
    worker_id              TEXT PRIMARY KEY,
    hostname               TEXT NOT NULL,
    os                     TEXT NOT NULL,
    arch                   TEXT NOT NULL,
    session_type           TEXT NOT NULL,
    status                 TEXT NOT NULL CHECK (status IN ('detected','ready','idle_paused','draining','drained','offline','maintenance')),
    blender_runtimes_json  TEXT NOT NULL,
    gpu_devices_json       TEXT NOT NULL,
    admission_budget_mb    INTEGER NOT NULL DEFAULT 0,
    vram_reserved_user_mb  INTEGER NOT NULL DEFAULT 0,
    unified_memory         INTEGER NOT NULL DEFAULT 0,
    uma_pressure_level     TEXT NOT NULL DEFAULT 'normal',
    verified_caps_json     TEXT NOT NULL,
    schedule_grid_json     TEXT NOT NULL DEFAULT '{}',
    local_override_mode    TEXT NOT NULL DEFAULT 'none',
    allow_autoexec         INTEGER NOT NULL DEFAULT 0,
    shared_mounts_json     TEXT NOT NULL DEFAULT '{}',
    throughput_ema_json    TEXT NOT NULL DEFAULT '{}',
    cpu_thread_limit       INTEGER NOT NULL DEFAULT 0,
    active_tasks           INTEGER NOT NULL DEFAULT 0,
    active_session_id      TEXT,
    last_heartbeat_at      INTEGER NOT NULL,
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);
CREATE INDEX idx_workers_ready_budget ON workers(status, admission_budget_mb DESC, last_heartbeat_at DESC);

CREATE TABLE render_sets (
    set_id      TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    spec_json   TEXT NOT NULL,
    created_by  TEXT NOT NULL,
    created_at  INTEGER NOT NULL
);

CREATE TABLE jobs (
    job_id                  TEXT PRIMARY KEY,
    render_set_id           TEXT REFERENCES render_sets(set_id) ON DELETE SET NULL,
    name                    TEXT NOT NULL,
    mode                    TEXT NOT NULL CHECK (mode IN ('STILL_SINGLE','STILL_CLUSTER_CYCLES','ANIMATION_POOL')),
    engine                  TEXT NOT NULL CHECK (engine IN ('CYCLES','BLENDER_EEVEE')),
    fidelity_tier           TEXT NOT NULL CHECK (fidelity_tier IN ('PREVIEW','VISUAL','STRICT','REFERENCE')),
    finalizer_profile       TEXT NOT NULL CHECK (finalizer_profile IN ('NATIVE','REPLAY_VERIFIED','LINEAR_MASTER')),
    state                   TEXT NOT NULL CHECK (state IN ('QUEUED','RUNNING','PAUSED','MERGING','COMPLETED','FAILED','CANCELED')),
    priority                INTEGER NOT NULL DEFAULT 50,
    blender_version         TEXT NOT NULL,
    manifest_hash           TEXT NOT NULL,
    spec_json               TEXT NOT NULL,
    scout_peak_vram_mb      INTEGER NOT NULL DEFAULT 0,
    min_vram_mb             INTEGER NOT NULL DEFAULT 0,
    requires_osl            INTEGER NOT NULL DEFAULT 0,
    affinity_fingerprint    TEXT NOT NULL DEFAULT '',
    allow_autoexec          INTEGER NOT NULL DEFAULT 0,
    autoexec_grant_sig      BLOB,
    total_samples           INTEGER NOT NULL DEFAULT 0,
    completed_samples       INTEGER NOT NULL DEFAULT 0,
    total_frames            INTEGER NOT NULL DEFAULT 1,
    completed_frames        INTEGER NOT NULL DEFAULT 0,
    progress_pct            REAL NOT NULL DEFAULT 0.0,
    latest_preview_artifact TEXT,
    final_artifact_id       TEXT,
    degrade_notes_json      TEXT NOT NULL DEFAULT '[]',
    error_code              TEXT,
    error_message           TEXT,
    created_by              TEXT NOT NULL,
    created_at              INTEGER NOT NULL,
    started_at              INTEGER,
    finished_at             INTEGER,
    updated_at              INTEGER NOT NULL
);
CREATE INDEX idx_jobs_queue ON jobs(state, priority DESC, created_at ASC);

CREATE TABLE tasks (
    task_id              TEXT PRIMARY KEY,
    job_id               TEXT NOT NULL REFERENCES jobs(job_id) ON DELETE CASCADE,
    kind                 TEXT NOT NULL CHECK (kind IN ('SCOUT_FRAME','RENDER_SAMPLE_RANGE','RENDER_FRAME','FINALIZE_MERGE')),
    seq_index            INTEGER NOT NULL,
    hedge_of_task_id     TEXT,
    frame_num            INTEGER NOT NULL,
    sample_start         INTEGER NOT NULL DEFAULT 0,
    sample_count         INTEGER NOT NULL DEFAULT 0,
    seed                 INTEGER NOT NULL DEFAULT 0,
    state                TEXT NOT NULL CHECK (state IN ('QUEUED','DISPATCHED','RUNNING','COMPLETED','FAILED','CANCELED')),
    assigned_worker_id   TEXT REFERENCES workers(worker_id),
    lease_generation     INTEGER NOT NULL DEFAULT 0,
    lease_token          TEXT,
    lease_expires_at     INTEGER,
    heartbeat_at         INTEGER,
    attempt              INTEGER NOT NULL DEFAULT 0,
    max_attempts         INTEGER NOT NULL DEFAULT 4,
    checkpoint_json      TEXT NOT NULL DEFAULT '{}',
    output_blob_sha256   TEXT,
    peak_vram_mb         INTEGER NOT NULL DEFAULT 0,
    duration_ms          INTEGER,
    samples_per_sec      REAL,
    error_class          TEXT CHECK (error_class IS NULL OR error_class IN ('GPU_OOM','RAM_OOM','UMA_PRESSURE','GPU_DEVICE_LOST','CUDA_ILLEGAL_ADDR','SW_RASTERIZER','ECC_ERROR','TRANSIENT','FATAL','CANCELED','LEASE_EXPIRED','USER_YIELD')),
    error_detail         TEXT,
    started_at           INTEGER,
    finished_at          INTEGER,
    updated_at           INTEGER NOT NULL
);
CREATE INDEX idx_tasks_dispatch ON tasks(state, job_id, seq_index);
CREATE INDEX idx_tasks_lease_expiry ON tasks(lease_expires_at) WHERE state IN ('DISPATCHED','RUNNING');

CREATE TABLE sample_contributions (
    contrib_id         TEXT PRIMARY KEY,
    job_id             TEXT NOT NULL REFERENCES jobs(job_id) ON DELETE CASCADE,
    frame_num          INTEGER NOT NULL,
    sample_start       INTEGER NOT NULL,
    sample_count       INTEGER NOT NULL,
    task_id            TEXT NOT NULL REFERENCES tasks(task_id),
    lease_generation   INTEGER NOT NULL,
    worker_id          TEXT NOT NULL,
    exr_blob_sha256    TEXT NOT NULL REFERENCES cas_blobs(sha256),
    passes_json        TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    UNIQUE(job_id, frame_num, sample_start, sample_count)
);

CREATE TABLE job_worker_strikes (
    job_id           TEXT NOT NULL REFERENCES jobs(job_id) ON DELETE CASCADE,
    worker_id        TEXT NOT NULL REFERENCES workers(worker_id) ON DELETE CASCADE,
    strike_count     INTEGER NOT NULL DEFAULT 1,
    quarantined      INTEGER NOT NULL DEFAULT 0,
    last_reason      TEXT NOT NULL,
    observed_vram_mb INTEGER NOT NULL DEFAULT 0,
    updated_at       INTEGER NOT NULL,
    PRIMARY KEY (job_id, worker_id)
);

CREATE TABLE cas_blobs (
    sha256                TEXT PRIMARY KEY CHECK (length(sha256) = 64),
    size_bytes            INTEGER NOT NULL,
    compressed_size_bytes INTEGER NOT NULL,
    codec                 TEXT NOT NULL CHECK (codec IN ('identity','zstd')),
    media_type            TEXT NOT NULL DEFAULT 'application/octet-stream',
    ref_pin_count         INTEGER NOT NULL DEFAULT 0 CHECK (ref_pin_count >= 0),
    created_at            INTEGER NOT NULL,
    last_accessed_at      INTEGER NOT NULL
);
CREATE INDEX idx_cas_blobs_gc ON cas_blobs(ref_pin_count, last_accessed_at ASC);

CREATE TABLE cas_pins (
    owner_type TEXT NOT NULL CHECK (owner_type IN ('job','session','upload')),
    owner_id   TEXT NOT NULL,
    sha256     TEXT NOT NULL REFERENCES cas_blobs(sha256),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (owner_type, owner_id, sha256)
);
CREATE INDEX idx_cas_pins_sha ON cas_pins(sha256);

CREATE TABLE cas_uploads (
    upload_id            TEXT PRIMARY KEY,
    target_sha256        TEXT NOT NULL CHECK (length(target_sha256) = 64),
    total_size           INTEGER NOT NULL,
    chunk_size           INTEGER NOT NULL,
    total_chunks         INTEGER NOT NULL,
    received_chunks_json TEXT NOT NULL DEFAULT '[]',
    codec                TEXT NOT NULL DEFAULT 'zstd',
    expires_at           INTEGER NOT NULL,
    created_at           INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_cas_uploads_target ON cas_uploads(target_sha256);

CREATE TABLE warm_sessions (
    session_id         TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    manifest_hash      TEXT NOT NULL,
    assigned_worker_id TEXT NOT NULL REFERENCES workers(worker_id),
    state              TEXT NOT NULL CHECK (state IN ('PROVISIONING','WARM','RENDERING','RESYNCING','CLOSED','EXPIRED')),
    blender_version    TEXT NOT NULL,
    engine             TEXT NOT NULL CHECK (engine IN ('CYCLES','BLENDER_EEVEE')),
    epoch              INTEGER NOT NULL DEFAULT 1,
    latest_rev         INTEGER NOT NULL DEFAULT 0,
    applied_rev        INTEGER NOT NULL DEFAULT 0,
    completed_rev      INTEGER NOT NULL DEFAULT 0,
    lease_expires_at   INTEGER NOT NULL,
    created_by         TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL
);

CREATE TABLE artifacts (
    artifact_id         TEXT PRIMARY KEY,
    job_id              TEXT NOT NULL REFERENCES jobs(job_id) ON DELETE CASCADE,
    kind                TEXT NOT NULL CHECK (kind IN ('PROGRESSIVE_PREVIEW','SLICE_EXR','FRAME_OUTPUT','FINAL_OUTPUT','DIAGNOSTIC','LOG')),
    name                TEXT NOT NULL,
    frame_num           INTEGER,
    samples_accumulated INTEGER,
    blob_sha256         TEXT NOT NULL REFERENCES cas_blobs(sha256),
    content_type        TEXT NOT NULL,
    size_bytes          INTEGER NOT NULL,
    created_at          INTEGER NOT NULL
);
CREATE INDEX idx_artifacts_job ON artifacts(job_id, kind, created_at DESC);

CREATE TABLE events_audit (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    entity_type  TEXT NOT NULL,
    entity_id    TEXT NOT NULL,
    event_type   TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at   INTEGER NOT NULL
);
CREATE INDEX idx_events_audit_entity ON events_audit(entity_type, entity_id, seq DESC);
```

---

## 5. REST / WS 与 36 字节 `RFVF` 二进制渐进帧协议
- **REST/WS 端点**：`/api/v1/health` · `/api/v1/tokens` · `/api/v1/nodes/join` · `/api/v1/nodes` · `/api/v1/nodes/{id}/policy` · `/api/v1/diagnostics/bundle` · `/api/v1/cas/missing` · `/api/v1/cas/blobs/{sha256}` · `/api/v1/cas/uploads` (+ `/chunks/{idx}` + `/commit`) · `/api/v1/jobs` (+ `/pause|resume` + `/artifacts/{name}`) · `/api/v1/render-sets` · `/api/v1/sessions` · `WS /api/v1/ws/worker` · `WS /api/v1/ws/events` · `WS /api/v1/ws/sessions/{id}`。
- **二进制帧头（36 字节 Big-Endian）**：
  - `0..3` Magic `"RFVF"` · `4` Version `0x01` · `5` Codec (`0x01=WebP_SDR8`, `0x02=RGBA8_RAW`, `0x03=RGBA16F_ZSTD`, `0x04=PNG_SDR8`) · `6` Flags (`bit0=is_final`, `bit1=is_denoised`, `bit2=has_alpha`, `bit3=is_display_referred`) · `7` Reserved `0x00` · `8..11` `uint32 epoch` · `12..19` `uint64 rev` · `20..23` `uint32 samples_done` · `24..27` `uint32 samples_target` · `28..29` `uint16 width` · `30..31` `uint16 height` · `32..35` `uint32 elapsed_ms` · `36..N` Payload。

---

## 6. 五层 QA 验证金字塔
1. **L1 单元/竞态/模糊**：`go test -race ./...` + 64 协程 SQLite WAL 并发抢单（0 `SQLITE_BUSY`、0 双领）+ 3 个 Fuzzer（`SanitizeVirtualPath`、`BinaryFrameDecode`、`ManifestValidate`）。
2. **L2 Mock 集群集成**：`MockBlenderExecutor` 模拟 RTX PRO 4000 Blackwell 24GB + Mac Studio 64GB + Laptop 8GB 端到端全链路（`<10s`）。
3. **L3 混沌故障注入（C1–C6）**：断网过期重派防重复计权、8GB OOM 升级至 24GB、慢节点 2.5× 投机对冲、并发提单+CAS GC 零误删、500ms 连发 50 次相机旋转终帧严格 `rev=50`、Manager 强杀 WAL 续跑。
4. **L4 真实 Blender 5.3.1 黄金回归**：Gate 4A (`SSIM ≥ 0.9999`, `PSNR ≥ 60 dB`)、Gate 4B (`SSIM ≥ 0.985`, `PSNR ≥ 34 dB`, `|Δμ| < 0.005`)、Alpha 三底色合成校验。
5. **L5 发布与安全门禁**：`blender --command extension validate`、`tsc --noEmit` + Playwright E2E、`golangci-lint` + `govulncheck`、`--disable-autoexec` 渗透测试、5 平台 `CGO_ENABLED=0` 构建 + `SHA256SUMS`。
