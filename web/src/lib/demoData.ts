// SPDX-License-Identifier: Apache-2.0
import { encodeRFVFFrame, RFVFCodec } from './rfvf';
import { applySchedulePreset } from './schedule';
import type {
  Artifact,
  AuditEvent,
  AuthTokenRecord,
  HealthResponse,
  Job,
  Task,
  WarmSession,
  WorkerRecord,
} from './types';

const nowIso = (offsetSeconds = 0): string =>
  new Date(Date.now() + offsetSeconds * 1000).toISOString();

export const DEMO_HEALTH: HealthResponse = {
  status: 'ok',
  version: 'v0.1.0-rc1',
  uptime_seconds: 84210,
  workers_ready: 2,
  workers_total: 4,
  jobs_running: 1,
  jobs_queued: 1,
  sessions_active: 2,
  sqlite_wal: true,
  mdns_service: '_rayflock._tcp.local.',
  timestamp: nowIso(),
};

export const DEMO_WORKERS: WorkerRecord[] = [
  {
    worker_id: 'wrk-blackwell-01',
    hostname: 'studio-rtx-pro-sff',
    os: 'windows',
    arch: 'amd64',
    session_type: 'interactive',
    status: 'ready',
    blender_runtimes: [
      {
        version: '5.3.1',
        binary_path: 'C:/Program Files/Blender Foundation/Blender 5.3/blender.exe',
        supported_backends: ['OPTIX', 'CUDA', 'VULKAN'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
      {
        version: '5.2.0',
        binary_path: 'C:/Program Files/Blender Foundation/Blender 5.2/blender.exe',
        supported_backends: ['OPTIX', 'CUDA', 'VULKAN'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
      {
        version: '4.5.3',
        binary_path: 'C:/Program Files/Blender Foundation/Blender 4.5/blender.exe',
        supported_backends: ['OPTIX', 'CUDA'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
    ],
    gpu_devices: [
      {
        uuid: 'GPU-7f9a4b12-blackwell-sff-01',
        name: 'NVIDIA RTX PRO 4000 Blackwell SFF',
        vendor: 'NVIDIA',
        backend: 'OPTIX',
        total_vram_mb: 24576,
        free_vram_mb: 16240,
        driver_version: '580.42',
        compute_capability: 'sm_120',
        power_limit_w: 70.0,
        power_draw_w: 69.4,
        temperature_c: 67.0,
        sw_power_cap_active: true,
        hw_thermal_slowdown: false,
        ecc_uncorrected_errors: 0,
        enabled: true,
      },
    ],
    admission_budget_mb: 22528,
    vram_reserved_user_mb: 2048,
    unified_memory: false,
    uma_pressure_level: 'normal',
    verified_caps: {
      cycles_verified: true,
      eevee_verified: true,
      supports_osl: true,
      supports_metalrt: false,
      supports_optix: true,
      supports_vulkan: true,
      gpu_renderer: 'NVIDIA RTX PRO 4000 Blackwell SFF (Vulkan 1.4)',
      software_rasterizer: false,
      affinity_fingerprint: 'nv-sm120-r580-b53',
      verified_blender_series: ['5.3', '5.2', '4.5'],
      probe_notes: ['EcoQoS disabled on child processes', 'Blender 5.3.0 skipped (#166913)'],
    },
    schedule_grid: applySchedulePreset('always'),
    local_override_mode: 'none',
    allow_autoexec: false,
    shared_mounts: { studio_nas: '\\\\nas01\\projects' },
    throughput_ema: { CYCLES: 214.6, BLENDER_EEVEE: 48.2 },
    cpu_thread_limit: 16,
    active_tasks: 1,
    active_session_id: 'sess-watch-hero',
    last_heartbeat_at: nowIso(-2),
    created_at: nowIso(-86400 * 5),
    updated_at: nowIso(-2),
  },
  {
    worker_id: 'wrk-macstudio-01',
    hostname: 'mac-studio-m4max',
    os: 'darwin',
    arch: 'arm64',
    session_type: 'aqua_launchagent',
    status: 'ready',
    blender_runtimes: [
      {
        version: '5.3.1',
        binary_path: '/Applications/Blender.app/Contents/MacOS/Blender',
        supported_backends: ['METAL'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
      {
        version: '4.5.3',
        binary_path: '/Applications/Blender 4.5.app/Contents/MacOS/Blender',
        supported_backends: ['METAL'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
    ],
    gpu_devices: [
      {
        uuid: 'APPLE-M4MAX-40C-01',
        name: 'Apple M4 Max (40-Core MetalRT)',
        vendor: 'Apple',
        backend: 'METAL',
        total_vram_mb: 65536,
        free_vram_mb: 46820,
        driver_version: 'macOS 15.4 Metal 3.2',
        compute_capability: 'MetalRT',
        power_limit_w: 110.0,
        power_draw_w: 74.2,
        temperature_c: 62.0,
        sw_power_cap_active: false,
        hw_thermal_slowdown: false,
        ecc_uncorrected_errors: 0,
        enabled: true,
      },
    ],
    admission_budget_mb: 49152,
    vram_reserved_user_mb: 16384,
    unified_memory: true,
    uma_pressure_level: 'normal',
    verified_caps: {
      cycles_verified: true,
      eevee_verified: true,
      supports_osl: false,
      supports_metalrt: true,
      supports_optix: false,
      supports_vulkan: false,
      gpu_renderer: 'Apple M4 Max (Metal)',
      software_rasterizer: false,
      affinity_fingerprint: 'apple-m4max-metalrt-b53',
      verified_blender_series: ['5.3', '4.5'],
      probe_notes: ['APFS Clonefile CoW active', 'IOPMAssertion + caffeinate scoped'],
    },
    schedule_grid: applySchedulePreset('workday_quiet'),
    local_override_mode: 'none',
    allow_autoexec: false,
    shared_mounts: { studio_nas: '/Volumes/projects' },
    throughput_ema: { CYCLES: 148.2, BLENDER_EEVEE: 39.4 },
    cpu_thread_limit: 12,
    active_tasks: 1,
    last_heartbeat_at: nowIso(-3),
    created_at: nowIso(-86400 * 9),
    updated_at: nowIso(-3),
  },
  {
    worker_id: 'wrk-linux-rack-02',
    hostname: 'rack-render-02',
    os: 'linux',
    arch: 'amd64',
    session_type: 'headless_systemd',
    status: 'draining',
    blender_runtimes: [
      {
        version: '5.3.1',
        binary_path: '/opt/blender-5.3.1/blender',
        supported_backends: ['OPTIX', 'CUDA', 'VULKAN'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
    ],
    gpu_devices: [
      {
        uuid: 'GPU-9c12e088-rack-02',
        name: 'NVIDIA RTX PRO 4000 Blackwell SFF',
        vendor: 'NVIDIA',
        backend: 'OPTIX',
        total_vram_mb: 24576,
        free_vram_mb: 5120,
        driver_version: '580.42',
        compute_capability: 'sm_120',
        power_limit_w: 70.0,
        power_draw_w: 68.1,
        temperature_c: 89.0,
        sw_power_cap_active: false,
        hw_thermal_slowdown: true,
        ecc_uncorrected_errors: 2,
        enabled: true,
      },
    ],
    admission_budget_mb: 23552,
    vram_reserved_user_mb: 1024,
    unified_memory: false,
    uma_pressure_level: 'normal',
    verified_caps: {
      cycles_verified: true,
      eevee_verified: true,
      supports_osl: true,
      supports_metalrt: false,
      supports_optix: true,
      supports_vulkan: true,
      gpu_renderer: 'NVIDIA RTX PRO 4000 Blackwell SFF (Headless Vulkan)',
      software_rasterizer: false,
      affinity_fingerprint: 'nv-sm120-r580-b53',
      verified_blender_series: ['5.3'],
      probe_notes: ['DISPLAY unset; lavapipe disabled', 'NVML ECC counter alert'],
    },
    schedule_grid: applySchedulePreset('always'),
    local_override_mode: 'drain',
    allow_autoexec: false,
    shared_mounts: { studio_nas: '/mnt/projects' },
    throughput_ema: { CYCLES: 192.4 },
    cpu_thread_limit: 24,
    active_tasks: 0,
    last_heartbeat_at: nowIso(-4),
    created_at: nowIso(-86400 * 14),
    updated_at: nowIso(-4),
  },
  {
    worker_id: 'wrk-mbp-m3max',
    hostname: 'lead-artist-mbp16',
    os: 'darwin',
    arch: 'arm64',
    session_type: 'aqua_launchagent',
    status: 'idle_paused',
    blender_runtimes: [
      {
        version: '5.3.1',
        binary_path: '/Applications/Blender.app/Contents/MacOS/Blender',
        supported_backends: ['METAL'],
        supports_sample_subset: true,
        has_openimageio: true,
        has_replay_engine: true,
      },
    ],
    gpu_devices: [
      {
        uuid: 'APPLE-M3MAX-40C-01',
        name: 'Apple M3 Max (40-Core MetalRT)',
        vendor: 'Apple',
        backend: 'METAL',
        total_vram_mb: 49152,
        free_vram_mb: 11264,
        driver_version: 'macOS 15.4 Metal 3.2',
        compute_capability: 'MetalRT',
        power_limit_w: 80.0,
        power_draw_w: 22.5,
        temperature_c: 54.0,
        sw_power_cap_active: false,
        hw_thermal_slowdown: false,
        ecc_uncorrected_errors: 0,
        enabled: true,
      },
    ],
    admission_budget_mb: 32768,
    vram_reserved_user_mb: 16384,
    unified_memory: true,
    uma_pressure_level: 'warn',
    verified_caps: {
      cycles_verified: true,
      eevee_verified: true,
      supports_osl: false,
      supports_metalrt: true,
      supports_optix: false,
      supports_vulkan: false,
      gpu_renderer: 'Apple M3 Max (Metal)',
      software_rasterizer: false,
      affinity_fingerprint: 'apple-m3max-metalrt-b53',
      verified_blender_series: ['5.3'],
      probe_notes: ['User active (idle_only yielded in 180ms)'],
    },
    schedule_grid: applySchedulePreset('nights_weekends'),
    local_override_mode: 'idle_only',
    allow_autoexec: false,
    shared_mounts: {},
    throughput_ema: { CYCLES: 118.5 },
    cpu_thread_limit: 8,
    active_tasks: 0,
    last_heartbeat_at: nowIso(-6),
    created_at: nowIso(-86400 * 3),
    updated_at: nowIso(-6),
  },
];

export const DEMO_JOBS: Job[] = [
  {
    job_id: 'job-chronograph-hero',
    render_set_id: 'rset-watch-launch',
    name: 'Chronograph_Hero_4K_Studio',
    mode: 'STILL_CLUSTER_CYCLES',
    engine: 'CYCLES',
    fidelity_tier: 'VISUAL',
    finalizer_profile: 'REPLAY_VERIFIED',
    state: 'RUNNING',
    priority: 90,
    blender_version: '5.3.1',
    manifest_hash: '8d969eef6ecad3c29a3a629280e686cf0c3f5d5a86aff3ca12020c923adc6c92',
    spec: {
      scene_name: 'Studio_Main',
      camera_name: 'Cam_Hero_85mm',
      view_layer: 'Beauty',
      frame_start: 1,
      frame_end: 1,
      frame_step: 1,
      resolution_x: 3840,
      resolution_y: 2160,
      samples: 512,
      seed: 1337,
      sampling_pattern: 'SOBOL_BURLEY',
      output_format: 'OPEN_EXR_MULTILAYER',
      denoise_policy: 'UNIFIED_OIDN',
      has_cryptomatte: false,
      has_compositor: true,
      prefer_cluster: true,
      slice_samples: 128,
    },
    scout_peak_vram_mb: 7840,
    min_vram_mb: 8192,
    requires_osl: false,
    affinity_fingerprint: '',
    allow_autoexec: false,
    total_samples: 512,
    completed_samples: 320,
    total_frames: 1,
    completed_frames: 0,
    progress_pct: 62.5,
    latest_preview_artifact: 'progressive_320spp.webp',
    degrade_notes: [
      'Heterogeneous VISUAL tier active: Blackwell OptiX + Apple M4 Max MetalRT pooled with SOBOL_BURLEY sample subsets.',
      'Unified OIDN deferred to Finalizer Worker after OIIO FP64 pass-aware merge.',
    ],
    created_by: 'artist-mac',
    created_at: nowIso(-420),
    started_at: nowIso(-390),
    updated_at: nowIso(-2),
  },
  {
    job_id: 'job-archviz-walkthrough',
    name: 'Atrium_Dusk_Walkthrough_f001-120',
    mode: 'ANIMATION_POOL',
    engine: 'BLENDER_EEVEE',
    fidelity_tier: 'STRICT',
    finalizer_profile: 'NATIVE',
    state: 'QUEUED',
    priority: 75,
    blender_version: '5.3.1',
    manifest_hash: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    spec: {
      scene_name: 'Atrium_Dusk',
      camera_name: 'Cam_Dolly_01',
      view_layer: 'ViewLayer',
      frame_start: 1,
      frame_end: 120,
      frame_step: 1,
      resolution_x: 1920,
      resolution_y: 1080,
      samples: 64,
      seed: 42,
      output_format: 'PNG',
      denoise_policy: 'PRESERVE_SCENE',
      has_cryptomatte: false,
      has_compositor: true,
      prefer_cluster: true,
    },
    scout_peak_vram_mb: 5400,
    min_vram_mb: 6144,
    requires_osl: false,
    affinity_fingerprint: 'nv-sm120-r580-b53',
    allow_autoexec: false,
    total_samples: 7680,
    completed_samples: 0,
    total_frames: 120,
    completed_frames: 0,
    progress_pct: 0,
    degrade_notes: [
      'STRICT EEVEE animation affinity locked to nv-sm120-r580-b53; macOS Metal & Windows Session 0 nodes excluded for cross-frame consistency.',
    ],
    created_by: 'pipeline-ci',
    created_at: nowIso(-180),
    updated_at: nowIso(-30),
  },
  {
    job_id: 'job-chassis-cryptomatte',
    render_set_id: 'rset-watch-launch',
    name: 'Titanium_Case_Crypto_Pass',
    mode: 'STILL_SINGLE',
    engine: 'CYCLES',
    fidelity_tier: 'REFERENCE',
    finalizer_profile: 'LINEAR_MASTER',
    state: 'COMPLETED',
    priority: 80,
    blender_version: '5.3.1',
    manifest_hash: '6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f1d49c01e52ddb7875b4b',
    spec: {
      scene_name: 'Studio_Main',
      camera_name: 'Cam_Macro_100mm',
      view_layer: 'Crypto_Full',
      frame_start: 1,
      frame_end: 1,
      frame_step: 1,
      resolution_x: 2560,
      resolution_y: 1440,
      samples: 1024,
      seed: 9001,
      sampling_pattern: 'SOBOL_BURLEY',
      output_format: 'OPEN_EXR_MULTILAYER',
      denoise_policy: 'RAW_ONLY',
      has_cryptomatte: true,
      has_compositor: false,
      prefer_cluster: false,
    },
    scout_peak_vram_mb: 11200,
    min_vram_mb: 12288,
    requires_osl: true,
    affinity_fingerprint: 'nv-sm120-r580-b53',
    allow_autoexec: false,
    total_samples: 1024,
    completed_samples: 1024,
    total_frames: 1,
    completed_frames: 1,
    progress_pct: 100,
    latest_preview_artifact: 'case_macro_agx.png',
    final_artifact_id: 'art-case-exr',
    degrade_notes: [
      'Pre-Flight Gate: Strict Cryptomatte detected — automatically degraded from STILL_CLUSTER_CYCLES to single-node STILL_SINGLE.',
      'Pre-Flight Gate: OSL shader detected — excluded Apple Silicon Metal nodes; routed to NVIDIA Blackwell.',
    ],
    created_by: 'artist-mac',
    created_at: nowIso(-3600),
    started_at: nowIso(-3580),
    finished_at: nowIso(-3120),
    updated_at: nowIso(-3120),
  },
  {
    job_id: 'job-turntable-variant-b',
    render_set_id: 'rset-watch-launch',
    name: 'Chronograph_Turntable_DarkDial',
    mode: 'ANIMATION_POOL',
    engine: 'CYCLES',
    fidelity_tier: 'VISUAL',
    finalizer_profile: 'REPLAY_VERIFIED',
    state: 'PAUSED',
    priority: 45,
    blender_version: '5.3.1',
    manifest_hash: 'd4735e3a265e16eee03f59718b9b5d03019c07d8b6c51f90da3a666eec13ab35',
    spec: {
      scene_name: 'Studio_Main',
      camera_name: 'Cam_Turntable',
      view_layer: 'DarkDial',
      frame_start: 1,
      frame_end: 36,
      frame_step: 1,
      resolution_x: 1920,
      resolution_y: 1080,
      samples: 256,
      seed: 2026,
      sampling_pattern: 'SOBOL_BURLEY',
      output_format: 'PNG',
      denoise_policy: 'UNIFIED_OIDN',
      has_cryptomatte: false,
      has_compositor: true,
      prefer_cluster: true,
    },
    scout_peak_vram_mb: 6900,
    min_vram_mb: 8192,
    requires_osl: false,
    affinity_fingerprint: '',
    allow_autoexec: false,
    total_samples: 9216,
    completed_samples: 4608,
    total_frames: 36,
    completed_frames: 18,
    progress_pct: 50,
    degrade_notes: [],
    created_by: 'artist-mac',
    created_at: nowIso(-1900),
    started_at: nowIso(-1850),
    updated_at: nowIso(-600),
  },
];

export const DEMO_TASKS_BY_JOB: Record<string, Task[]> = {
  'job-chronograph-hero': [
    {
      task_id: 'tsk-chr-scout',
      job_id: 'job-chronograph-hero',
      kind: 'SCOUT_FRAME',
      seq_index: 0,
      frame_num: 1,
      sample_start: 0,
      sample_count: 16,
      seed: 1337,
      state: 'COMPLETED',
      assigned_worker_id: 'wrk-blackwell-01',
      lease_generation: 1,
      attempt: 1,
      max_attempts: 4,
      peak_vram_mb: 7840,
      duration_ms: 4120,
      samples_per_sec: 198.2,
      updated_at: nowIso(-360),
    },
    {
      task_id: 'tsk-chr-s0',
      job_id: 'job-chronograph-hero',
      kind: 'RENDER_SAMPLE_RANGE',
      seq_index: 1,
      frame_num: 1,
      sample_start: 0,
      sample_count: 128,
      seed: 1337,
      state: 'COMPLETED',
      assigned_worker_id: 'wrk-blackwell-01',
      lease_generation: 1,
      attempt: 1,
      max_attempts: 4,
      peak_vram_mb: 7920,
      duration_ms: 48200,
      samples_per_sec: 215.4,
      updated_at: nowIso(-210),
    },
    {
      task_id: 'tsk-chr-s1',
      job_id: 'job-chronograph-hero',
      kind: 'RENDER_SAMPLE_RANGE',
      seq_index: 2,
      frame_num: 1,
      sample_start: 128,
      sample_count: 128,
      seed: 1337,
      state: 'COMPLETED',
      assigned_worker_id: 'wrk-macstudio-01',
      lease_generation: 1,
      attempt: 1,
      max_attempts: 4,
      peak_vram_mb: 8190,
      duration_ms: 69400,
      samples_per_sec: 147.8,
      updated_at: nowIso(-95),
    },
    {
      task_id: 'tsk-chr-s2',
      job_id: 'job-chronograph-hero',
      kind: 'RENDER_SAMPLE_RANGE',
      seq_index: 3,
      frame_num: 1,
      sample_start: 256,
      sample_count: 128,
      seed: 1337,
      state: 'RUNNING',
      assigned_worker_id: 'wrk-blackwell-01',
      lease_generation: 2,
      attempt: 1,
      max_attempts: 4,
      peak_vram_mb: 7940,
      duration_ms: 24100,
      samples_per_sec: 213.9,
      updated_at: nowIso(-2),
    },
    {
      task_id: 'tsk-chr-s3',
      job_id: 'job-chronograph-hero',
      kind: 'RENDER_SAMPLE_RANGE',
      seq_index: 4,
      frame_num: 1,
      sample_start: 384,
      sample_count: 128,
      seed: 1337,
      state: 'RUNNING',
      assigned_worker_id: 'wrk-macstudio-01',
      lease_generation: 1,
      attempt: 1,
      max_attempts: 4,
      peak_vram_mb: 8210,
      duration_ms: 14800,
      samples_per_sec: 146.5,
      updated_at: nowIso(-2),
    },
    {
      task_id: 'tsk-chr-fin',
      job_id: 'job-chronograph-hero',
      kind: 'FINALIZE_MERGE',
      seq_index: 5,
      frame_num: 1,
      sample_start: 0,
      sample_count: 512,
      seed: 1337,
      state: 'QUEUED',
      lease_generation: 0,
      attempt: 0,
      max_attempts: 4,
      peak_vram_mb: 0,
      duration_ms: 0,
      samples_per_sec: 0,
      updated_at: nowIso(-390),
    },
  ],
};

export const DEMO_ARTIFACTS_BY_JOB: Record<string, Artifact[]> = {
  'job-chronograph-hero': [
    {
      artifact_id: 'art-chr-prev',
      job_id: 'job-chronograph-hero',
      kind: 'PROGRESSIVE_PREVIEW',
      name: 'progressive_320spp.webp',
      frame_num: 1,
      samples_accumulated: 320,
      blob_sha256: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
      content_type: 'image/webp',
      size_bytes: 482310,
      created_at: nowIso(-12),
    },
    {
      artifact_id: 'art-chr-s0',
      job_id: 'job-chronograph-hero',
      kind: 'SLICE_EXR',
      name: 'slice_f0001_0000_0128.exr',
      frame_num: 1,
      samples_accumulated: 128,
      blob_sha256: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
      content_type: 'image/x-exr',
      size_bytes: 41824000,
      created_at: nowIso(-210),
    },
  ],
  'job-chassis-cryptomatte': [
    {
      artifact_id: 'art-case-exr',
      job_id: 'job-chassis-cryptomatte',
      kind: 'FINAL_OUTPUT',
      name: 'case_macro_1024spp.exr',
      frame_num: 1,
      samples_accumulated: 1024,
      blob_sha256: 'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc',
      content_type: 'image/x-exr',
      size_bytes: 94210048,
      created_at: nowIso(-3120),
    },
    {
      artifact_id: 'art-case-png',
      job_id: 'job-chassis-cryptomatte',
      kind: 'FRAME_OUTPUT',
      name: 'case_macro_agx.png',
      frame_num: 1,
      samples_accumulated: 1024,
      blob_sha256: 'dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd',
      content_type: 'image/png',
      size_bytes: 6812400,
      created_at: nowIso(-3120),
    },
    {
      artifact_id: 'art-case-log',
      job_id: 'job-chassis-cryptomatte',
      kind: 'LOG',
      name: 'finalizer_replay.log',
      blob_sha256: 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee',
      content_type: 'text/plain',
      size_bytes: 18420,
      created_at: nowIso(-3118),
    },
  ],
};

export const DEMO_SESSIONS: WarmSession[] = [
  {
    session_id: 'sess-watch-hero',
    name: 'Chronograph Lookdev (Live)',
    manifest_hash: '8d969eef6ecad3c29a3a629280e686cf0c3f5d5a86aff3ca12020c923adc6c92',
    assigned_worker_id: 'wrk-blackwell-01',
    state: 'WARM',
    blender_version: '5.3.1',
    engine: 'CYCLES',
    epoch: 1,
    latest_rev: 14,
    applied_rev: 14,
    completed_rev: 14,
    lease_expires_at: nowIso(1800),
    created_by: 'artist-mac',
    created_at: nowIso(-900),
    updated_at: nowIso(-5),
  },
  {
    session_id: 'sess-atrium-lighting',
    name: 'Atrium Lighting Study',
    manifest_hash: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    assigned_worker_id: 'wrk-macstudio-01',
    state: 'WARM',
    blender_version: '5.3.1',
    engine: 'CYCLES',
    epoch: 2,
    latest_rev: 6,
    applied_rev: 6,
    completed_rev: 6,
    lease_expires_at: nowIso(1200),
    created_by: 'artist-mac',
    created_at: nowIso(-540),
    updated_at: nowIso(-18),
  },
];

export const DEMO_TOKENS: AuthTokenRecord[] = [
  {
    token_id: 'tok-adm-01',
    token_prefix: 'rf_adm_9a2f',
    role: 'admin',
    subject_id: 'studio-admin',
    scopes: ['admin:*', 'jobs:*', 'nodes:*', 'sessions:*', 'tokens:*'],
    single_use: false,
    created_at: nowIso(-86400 * 14),
  },
  {
    token_id: 'tok-cli-mac',
    token_prefix: 'rf_cli_41bc',
    role: 'client',
    subject_id: 'artist-mac-companion',
    scopes: ['jobs:write', 'jobs:read', 'sessions:*', 'cas:*'],
    single_use: false,
    expires_at: nowIso(86400 * 30),
    created_at: nowIso(-86400 * 3),
  },
  {
    token_id: 'tok-wrk-bw01',
    token_prefix: 'rf_wrk_7d8e',
    role: 'worker',
    subject_id: 'wrk-blackwell-01',
    scopes: ['worker:connect', 'cas:read', 'cas:write'],
    single_use: false,
    created_at: nowIso(-86400 * 5),
  },
  {
    token_id: 'tok-join-used',
    token_prefix: 'rf_join_3c01',
    role: 'join',
    subject_id: 'wrk-macstudio-01',
    scopes: ['node:join'],
    single_use: true,
    used_at: nowIso(-86400 * 9),
    expires_at: nowIso(-86400 * 8),
    created_at: nowIso(-86400 * 9),
  },
];

export const DEMO_AUDIT_EVENTS: AuditEvent[] = [
  {
    seq: 1042,
    entity_type: 'task',
    entity_id: 'tsk-chr-s1',
    event_type: 'sample_contribution_recorded',
    payload: {
      job_id: 'job-chronograph-hero',
      worker_id: 'wrk-macstudio-01',
      range: '[128, 256)',
      lease_generation: 1,
    },
    created_at: nowIso(-95),
  },
  {
    seq: 1041,
    entity_type: 'worker',
    entity_id: 'wrk-linux-rack-02',
    event_type: 'nvml_ecc_warning',
    payload: {
      gpu: 'NVIDIA RTX PRO 4000 Blackwell SFF',
      ecc_uncorrected_errors: 2,
      hw_thermal_slowdown: true,
      action: 'draining',
    },
    created_at: nowIso(-150),
  },
  {
    seq: 1040,
    entity_type: 'worker',
    entity_id: 'wrk-mbp-m3max',
    event_type: 'user_yield_idle_only',
    payload: { yield_ms: 180, strike_penalty: 0, uma_pressure_level: 'warn' },
    created_at: nowIso(-240),
  },
  {
    seq: 1039,
    entity_type: 'job',
    entity_id: 'job-chronograph-hero',
    event_type: 'preflight_passed',
    payload: { mode: 'STILL_CLUSTER_CYCLES', fidelity_tier: 'VISUAL', scout_vram_mb: 7840 },
    created_at: nowIso(-418),
  },
  {
    seq: 1038,
    entity_type: 'session',
    entity_id: 'sess-watch-hero',
    event_type: 'warm_session_ready',
    payload: { worker_id: 'wrk-blackwell-01', blender_version: '5.3.1', persistent_data: true },
    created_at: nowIso(-890),
  },
];

export interface SyntheticFrameParams {
  epoch: number;
  rev: bigint;
  samplesDone: number;
  samplesTarget: number;
  width: number;
  height: number;
  yawDeg: number;
  pitchDeg: number;
  lensMm: number;
  worldStrength: number;
  keyEnergy: number;
  denoise: boolean;
  elapsedMs: number;
}

/**
 * Generates an authentic 36-byte big-endian RFVF binary frame with an RGBA8_RAW
 * procedurally raytraced metallic sphere + studio cyclorama + progressive Cycles-like
 * noise convergence so the Live Viewport RFVF parser and canvas can be exercised offline.
 */
export function synthesizeDemoRFVFFrame(params: SyntheticFrameParams): ArrayBuffer {
  const {
    epoch,
    rev,
    samplesDone,
    samplesTarget,
    width,
    height,
    yawDeg,
    pitchDeg,
    lensMm,
    worldStrength,
    keyEnergy,
    denoise,
    elapsedMs,
  } = params;

  const rgba = new Uint8ClampedArray(width * height * 4);
  const yaw = (yawDeg * Math.PI) / 180;
  const pitch = (pitchDeg * Math.PI) / 180;
  const fovScale = 50 / Math.max(18, lensMm);
  const lightX = Math.cos(yaw + 0.65) * 0.8;
  const lightY = Math.sin(pitch + 0.7) * 0.65 + 0.45;
  const lightZ = Math.sin(yaw + 0.65) * 0.8 + 0.5;
  const lLen = Math.hypot(lightX, lightY, lightZ) || 1;
  const lx = lightX / lLen;
  const ly = lightY / lLen;
  const lz = lightZ / lLen;

  const noiseAmp = denoise
    ? Math.max(0.004, 0.04 / Math.sqrt(Math.max(1, samplesDone)))
    : Math.max(0.012, 0.24 / Math.sqrt(Math.max(1, samplesDone)));

  let rng = Number((rev * 2654435761n + BigInt(samplesDone * 97 + epoch * 13)) & 0xffffffffn) || 1;
  const nextRand = (): number => {
    rng ^= rng << 13;
    rng ^= rng >>> 17;
    rng ^= rng << 5;
    return ((rng >>> 0) / 0xffffffff) - 0.5;
  };

  const aspect = width / Math.max(1, height);
  const sphereR = 0.52 / fovScale;
  const cxOffset = Math.sin(yaw) * 0.14;
  const cyOffset = Math.sin(pitch) * 0.1;

  for (let y = 0; y < height; y++) {
    const ny = (1 - (2 * (y + 0.5)) / height) * fovScale;
    for (let x = 0; x < width; x++) {
      const nx = (((2 * (x + 0.5)) / width - 1) * aspect) * fovScale;
      const dx = nx - cxOffset;
      const dy = ny - cyOffset;
      const dist2 = dx * dx + dy * dy;

      let r = 0;
      let g = 0;
      let b = 0;

      if (dist2 <= sphereR * sphereR) {
        const nz = Math.sqrt(Math.max(0, sphereR * sphereR - dist2)) / sphereR;
        const snx = dx / sphereR;
        const sny = dy / sphereR;
        const ndotl = Math.max(0, snx * lx + sny * ly + nz * lz);
        const hx = lx;
        const hy = ly;
        const hz = lz + 1;
        const hLen = Math.hypot(hx, hy, hz) || 1;
        const spec = Math.pow(Math.max(0, (snx * hx + sny * hy + nz * hz) / hLen), 42);
        const fresnel = Math.pow(1 - Math.max(0, nz), 3);

        // Brushed titanium + warm amber studio rim + cyan fill
        const rim = Math.max(0, -snx * 0.7 + sny * 0.35 + 0.2) * fresnel;
        const keyScale = Math.min(2.2, Math.max(0.25, keyEnergy / 100));
        const envScale = Math.min(2.0, Math.max(0.15, worldStrength));

        r = (0.14 + 0.52 * ndotl * keyScale + 0.95 * spec * keyScale + 0.45 * rim) * (0.65 + 0.35 * envScale);
        g = (0.16 + 0.46 * ndotl * keyScale + 0.82 * spec * keyScale + 0.28 * rim + 0.18 * fresnel) * (0.65 + 0.35 * envScale);
        b = (0.20 + 0.42 * ndotl * keyScale + 0.74 * spec * keyScale + 0.52 * fresnel) * (0.65 + 0.35 * envScale);
      } else {
        // Studio cyclorama sweep with subtle floor reflection
        const floorT = Math.max(0, Math.min(1, (-ny + 0.25) * 1.4));
        const checker =
          ny < -0.22
            ? ((Math.floor((nx + Math.sin(yaw)) * 4) + Math.floor((1.1 / Math.max(0.12, -ny)) * 2)) & 1) * 0.035
            : 0;
        const env = Math.min(1.8, Math.max(0.2, worldStrength));
        const vignette = Math.max(0.35, 1 - 0.28 * (nx * nx + ny * ny));
        r = (0.055 + floorT * 0.045 + checker) * env * vignette;
        g = (0.064 + floorT * 0.052 + checker) * env * vignette;
        b = (0.082 + floorT * 0.065 + checker) * env * vignette;
      }

      const grain = nextRand() * noiseAmp;
      // Simple AgX-like shoulder curve
      const tonemap = (v: number): number => {
        const c = Math.max(0, v + grain);
        const mapped = c / (1 + c * 0.55);
        return Math.min(255, Math.max(0, Math.round(Math.pow(mapped, 1 / 2.2) * 255)));
      };

      const idx = (y * width + x) * 4;
      rgba[idx] = tonemap(r);
      rgba[idx + 1] = tonemap(g);
      rgba[idx + 2] = tonemap(b);
      rgba[idx + 3] = 255;
    }
  }

  return encodeRFVFFrame(
    {
      codec: RFVFCodec.RGBA8_RAW,
      flags: {
        isFinal: samplesDone >= samplesTarget,
        isDenoised: denoise,
        hasAlpha: false,
        isDisplayReferred: true,
      },
      epoch,
      rev,
      samplesDone,
      samplesTarget,
      width,
      height,
      elapsedMs,
    },
    new Uint8Array(rgba.buffer),
  );
}
