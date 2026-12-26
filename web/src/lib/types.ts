// SPDX-License-Identifier: Apache-2.0

export type Role = 'admin' | 'worker' | 'client' | 'join';

export type WorkerStatus =
  | 'detected'
  | 'ready'
  | 'idle_paused'
  | 'draining'
  | 'drained'
  | 'offline'
  | 'maintenance';

export type JobMode = 'STILL_SINGLE' | 'STILL_CLUSTER_CYCLES' | 'ANIMATION_POOL';
export type RenderEngine = 'CYCLES' | 'BLENDER_EEVEE';
export type FidelityTier = 'PREVIEW' | 'VISUAL' | 'STRICT' | 'REFERENCE';
export type FinalizerProfile = 'NATIVE' | 'REPLAY_VERIFIED' | 'LINEAR_MASTER';

export type JobState =
  | 'QUEUED'
  | 'RUNNING'
  | 'PAUSED'
  | 'MERGING'
  | 'COMPLETED'
  | 'FAILED'
  | 'CANCELED';

export type TaskKind =
  | 'SCOUT_FRAME'
  | 'RENDER_SAMPLE_RANGE'
  | 'RENDER_FRAME'
  | 'FINALIZE_MERGE';

export type TaskState =
  | 'QUEUED'
  | 'DISPATCHED'
  | 'RUNNING'
  | 'COMPLETED'
  | 'FAILED'
  | 'CANCELED';

export type ErrorClass =
  | 'GPU_OOM'
  | 'RAM_OOM'
  | 'UMA_PRESSURE'
  | 'GPU_DEVICE_LOST'
  | 'CUDA_ILLEGAL_ADDR'
  | 'SW_RASTERIZER'
  | 'ECC_ERROR'
  | 'TRANSIENT'
  | 'FATAL'
  | 'CANCELED'
  | 'LEASE_EXPIRED'
  | 'USER_YIELD';

export type SessionState =
  | 'PROVISIONING'
  | 'WARM'
  | 'RENDERING'
  | 'RESYNCING'
  | 'CLOSED'
  | 'EXPIRED';

export type ArtifactKind =
  | 'PROGRESSIVE_PREVIEW'
  | 'SLICE_EXR'
  | 'FRAME_OUTPUT'
  | 'FINAL_OUTPUT'
  | 'DIAGNOSTIC'
  | 'LOG';

export type StopMode = 'GRACEFUL' | 'IMMEDIATE';
export type DiffClass = 'HOT' | 'WARM' | 'RESYNC' | 'RESTART';

export type ScheduleDay = 'mon' | 'tue' | 'wed' | 'thu' | 'fri' | 'sat' | 'sun';
export type ScheduleGrid = Record<ScheduleDay, boolean[]>;

export interface APIError {
  code: string;
  message: string;
  details?: Record<string, unknown>;
}

export interface BlenderRuntimeInfo {
  version: string;
  binary_path: string;
  supported_backends: string[];
  supports_sample_subset: boolean;
  has_openimageio: boolean;
  has_replay_engine: boolean;
  blocked_reason?: string;
}

export interface GPUDeviceInfo {
  uuid: string;
  name: string;
  vendor: string;
  backend: string;
  total_vram_mb: number;
  free_vram_mb: number;
  driver_version?: string;
  compute_capability?: string;
  power_limit_w?: number;
  power_draw_w?: number;
  temperature_c?: number;
  sw_power_cap_active: boolean;
  hw_thermal_slowdown: boolean;
  ecc_uncorrected_errors: number;
  enabled: boolean;
}

export interface VerifiedCapabilities {
  cycles_verified: boolean;
  eevee_verified: boolean;
  supports_osl: boolean;
  supports_metalrt: boolean;
  supports_optix: boolean;
  supports_vulkan: boolean;
  gpu_renderer?: string;
  software_rasterizer: boolean;
  affinity_fingerprint: string;
  verified_blender_series: string[];
  probe_notes?: string[];
}

export interface WorkerPolicy {
  status?: WorkerStatus;
  schedule_grid?: Partial<Record<string, boolean[]>>;
  local_override_mode?: string;
  vram_reserved_user_mb?: number;
  cpu_thread_limit?: number;
  allow_autoexec?: boolean;
  enabled_gpu_uuids?: string[];
  shared_mounts?: Record<string, string>;
}

export interface WorkerRecord {
  worker_id: string;
  hostname: string;
  os: string;
  arch: string;
  session_type: string;
  status: WorkerStatus;
  blender_runtimes: BlenderRuntimeInfo[];
  gpu_devices: GPUDeviceInfo[];
  admission_budget_mb: number;
  vram_reserved_user_mb: number;
  unified_memory: boolean;
  uma_pressure_level: 'normal' | 'warn' | 'critical' | string;
  verified_caps: VerifiedCapabilities;
  schedule_grid: Partial<Record<string, boolean[]>>;
  local_override_mode: string;
  allow_autoexec: boolean;
  shared_mounts: Record<string, string>;
  throughput_ema: Record<string, number>;
  cpu_thread_limit: number;
  active_tasks: number;
  active_session_id?: string;
  last_heartbeat_at: string;
  created_at: string;
  updated_at: string;
}

export interface JobSpec {
  scene_name?: string;
  camera_name?: string;
  view_layer?: string;
  frame_start: number;
  frame_end: number;
  frame_step: number;
  resolution_x: number;
  resolution_y: number;
  samples: number;
  seed: number;
  sampling_pattern?: string;
  output_format: string;
  denoise_policy: string;
  has_cryptomatte: boolean;
  has_compositor: boolean;
  prefer_cluster: boolean;
  slice_samples?: number;
  tags?: Record<string, string>;
  cas_hashes?: string[];
}

export interface CreateJobRequest {
  render_set_id?: string;
  name: string;
  mode: JobMode;
  engine: RenderEngine;
  fidelity_tier: FidelityTier;
  finalizer_profile: FinalizerProfile;
  priority: number;
  blender_version: string;
  manifest_hash: string;
  spec: JobSpec;
  min_vram_mb?: number;
  requires_osl?: boolean;
  affinity_fingerprint?: string;
  allow_autoexec?: boolean;
}

export interface RenderSetVariant {
  name: string;
  scene_name: string;
  camera_name: string;
  view_layer: string;
  frame_start: number;
  frame_end: number;
  frame_step: number;
  samples?: number;
  resolution_x?: number;
  resolution_y?: number;
}

export interface CreateRenderSetRequest {
  name: string;
  base_job: CreateJobRequest;
  variants: RenderSetVariant[];
}

export interface Job {
  job_id: string;
  render_set_id?: string;
  name: string;
  mode: JobMode;
  engine: RenderEngine;
  fidelity_tier: FidelityTier;
  finalizer_profile: FinalizerProfile;
  state: JobState;
  priority: number;
  blender_version: string;
  manifest_hash: string;
  spec: JobSpec;
  scout_peak_vram_mb: number;
  min_vram_mb: number;
  requires_osl: boolean;
  affinity_fingerprint: string;
  allow_autoexec: boolean;
  total_samples: number;
  completed_samples: number;
  total_frames: number;
  completed_frames: number;
  progress_pct: number;
  latest_preview_artifact?: string;
  final_artifact_id?: string;
  degrade_notes: string[];
  error_code?: string;
  error_message?: string;
  created_by: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
}

export interface Task {
  task_id: string;
  job_id: string;
  kind: TaskKind;
  seq_index: number;
  hedge_of_task_id?: string;
  frame_num: number;
  sample_start: number;
  sample_count: number;
  seed: number;
  state: TaskState;
  assigned_worker_id?: string;
  lease_generation: number;
  attempt: number;
  max_attempts: number;
  output_blob_sha256?: string;
  peak_vram_mb: number;
  duration_ms: number;
  samples_per_sec: number;
  error_class?: ErrorClass;
  error_detail?: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
}

export interface Artifact {
  artifact_id: string;
  job_id: string;
  kind: ArtifactKind;
  name: string;
  frame_num?: number;
  samples_accumulated?: number;
  blob_sha256: string;
  content_type: string;
  size_bytes: number;
  created_at: string;
}

export interface JobDetailResponse {
  job: Job;
  tasks: Task[];
  artifacts: Artifact[];
}

export interface WarmSession {
  session_id: string;
  name: string;
  manifest_hash: string;
  assigned_worker_id: string;
  state: SessionState;
  blender_version: string;
  engine: RenderEngine;
  epoch: number;
  latest_rev: number;
  applied_rev: number;
  completed_rev: number;
  lease_expires_at: string;
  created_by: string;
  created_at: string;
  updated_at: string;
}

export interface CreateSessionRequest {
  name: string;
  manifest_hash: string;
  blender_version: string;
  engine: RenderEngine;
  preferred_worker?: string;
  cas_hashes?: string[];
  resolution_x?: number;
  resolution_y?: number;
}

export interface CameraPatch {
  name?: string;
  matrix_world: number[];
  lens_mm: number;
  sensor_width: number;
  clip_start: number;
  clip_end: number;
  is_ortho: boolean;
  ortho_scale?: number;
  shift_x?: number;
  shift_y?: number;
  follow_view3d?: boolean;
}

export interface LightPatch {
  name: string;
  energy?: number;
  color?: [number, number, number];
  size?: number;
  matrix_world?: number[];
}

export interface WorldPatch {
  strength?: number;
  color?: [number, number, number];
  rotation_rad?: number;
}

export interface SessionDiff {
  session_id: string;
  epoch: number;
  rev: number;
  class: DiffClass;
  camera?: CameraPatch;
  lights?: LightPatch[];
  world?: WorldPatch;
  frame?: number;
  samples?: number;
  progressive?: boolean;
  resolution_x?: number;
  resolution_y?: number;
  denoise?: boolean;
  manifest_hash?: string;
}

export interface SessionEvent {
  session_id: string;
  type: string;
  state?: SessionState;
  epoch?: number;
  rev?: number;
  message?: string;
  timestamp: string;
}

export interface AuthTokenRecord {
  token_id: string;
  token_prefix: string;
  role: Role;
  subject_id: string;
  scopes: string[];
  single_use: boolean;
  used_at?: string;
  expires_at?: string;
  revoked_at?: string;
  created_at: string;
}

export interface CreateTokenRequest {
  role: Exclude<Role, 'worker'>;
  subject_id: string;
  scopes?: string[];
  single_use?: boolean;
  ttl_seconds?: number;
}

export interface CreateTokenResponse {
  token: string;
  pairing_code?: string;
  record: AuthTokenRecord;
}

export interface AuditEvent {
  seq: number;
  entity_type: string;
  entity_id: string;
  event_type: string;
  payload: Record<string, unknown>;
  created_at: string;
}

export interface HealthResponse {
  status: string;
  version?: string;
  uptime_seconds?: number;
  workers_ready?: number;
  workers_total?: number;
  jobs_running?: number;
  jobs_queued?: number;
  sessions_active?: number;
  sqlite_wal?: boolean;
  mdns_service?: string;
  timestamp?: string;
}
