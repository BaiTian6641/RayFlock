-- SPDX-License-Identifier: Apache-2.0
-- RayFlock Wave-0 Frozen SQLite WAL Schema (v1)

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
