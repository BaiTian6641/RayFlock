// SPDX-License-Identifier: Apache-2.0
package protocol

import (
	"encoding/json"
	"time"
)

// Auth token prefixes (opaque bearer tokens; only SHA-256 stored in DB).
const (
	TokenPrefixAdmin  = "rf_adm_"
	TokenPrefixWorker = "rf_wrk_"
	TokenPrefixClient = "rf_cli_"
	TokenPrefixJoin   = "rf_join_"
)

// mDNS service type and default ports.
const (
	MDNSServiceType    = "_rayflock._tcp"
	MDNSDomain         = "local."
	DefaultManagerPort = 8443
	DefaultCompanionIP = "127.0.0.1"
)

type Role string

const (
	RoleAdmin  Role = "admin"
	RoleWorker Role = "worker"
	RoleClient Role = "client"
	RoleJoin   Role = "join"
)

type WorkerStatus string

const (
	WorkerDetected    WorkerStatus = "detected"
	WorkerReady       WorkerStatus = "ready"
	WorkerIdlePaused  WorkerStatus = "idle_paused"
	WorkerDraining    WorkerStatus = "draining"
	WorkerDrained     WorkerStatus = "drained"
	WorkerOffline     WorkerStatus = "offline"
	WorkerMaintenance WorkerStatus = "maintenance"
)

type JobMode string

const (
	JobModeStillSingle        JobMode = "STILL_SINGLE"
	JobModeStillClusterCycles JobMode = "STILL_CLUSTER_CYCLES"
	JobModeAnimationPool      JobMode = "ANIMATION_POOL"
)

type RenderEngine string

const (
	EngineCycles RenderEngine = "CYCLES"
	EngineEEVEE  RenderEngine = "BLENDER_EEVEE"
)

type FidelityTier string

const (
	FidelityPreview   FidelityTier = "PREVIEW"
	FidelityVisual    FidelityTier = "VISUAL"
	FidelityStrict    FidelityTier = "STRICT"
	FidelityReference FidelityTier = "REFERENCE"
)

type FinalizerProfile string

const (
	FinalizerNative         FinalizerProfile = "NATIVE"
	FinalizerReplayVerified FinalizerProfile = "REPLAY_VERIFIED"
	FinalizerLinearMaster   FinalizerProfile = "LINEAR_MASTER"
)

type JobState string

const (
	JobQueued    JobState = "QUEUED"
	JobRunning   JobState = "RUNNING"
	JobPaused    JobState = "PAUSED"
	JobMerging   JobState = "MERGING"
	JobCompleted JobState = "COMPLETED"
	JobFailed    JobState = "FAILED"
	JobCanceled  JobState = "CANCELED"
)

type TaskKind string

const (
	TaskScoutFrame        TaskKind = "SCOUT_FRAME"
	TaskRenderSampleRange TaskKind = "RENDER_SAMPLE_RANGE"
	TaskRenderFrame       TaskKind = "RENDER_FRAME"
	TaskFinalizeMerge     TaskKind = "FINALIZE_MERGE"
)

type TaskState string

const (
	TaskQueued     TaskState = "QUEUED"
	TaskDispatched TaskState = "DISPATCHED"
	TaskRunning    TaskState = "RUNNING"
	TaskCompleted  TaskState = "COMPLETED"
	TaskFailed     TaskState = "FAILED"
	TaskCanceled   TaskState = "CANCELED"
)

type ErrorClass string

const (
	ErrClassGPUOOM          ErrorClass = "GPU_OOM"
	ErrClassRAMOOM          ErrorClass = "RAM_OOM"
	ErrClassUMAPressure     ErrorClass = "UMA_PRESSURE"
	ErrClassGPUDeviceLost   ErrorClass = "GPU_DEVICE_LOST"
	ErrClassCUDAIllegalAddr ErrorClass = "CUDA_ILLEGAL_ADDR"
	ErrClassSWRasterizer    ErrorClass = "SW_RASTERIZER"
	ErrClassECCError        ErrorClass = "ECC_ERROR"
	ErrClassTransient       ErrorClass = "TRANSIENT"
	ErrClassFatal           ErrorClass = "FATAL"
	ErrClassCanceled        ErrorClass = "CANCELED"
	ErrClassLeaseExpired    ErrorClass = "LEASE_EXPIRED"
	ErrClassUserYield       ErrorClass = "USER_YIELD"
)

type Codec string

const (
	CodecIdentity Codec = "identity"
	CodecZstd     Codec = "zstd"
)

type SessionState string

const (
	SessionProvisioning SessionState = "PROVISIONING"
	SessionWarm         SessionState = "WARM"
	SessionRendering    SessionState = "RENDERING"
	SessionResyncing    SessionState = "RESYNCING"
	SessionClosed       SessionState = "CLOSED"
	SessionExpired      SessionState = "EXPIRED"
)

type ArtifactKind string

const (
	ArtifactProgressivePreview ArtifactKind = "PROGRESSIVE_PREVIEW"
	ArtifactSliceEXR           ArtifactKind = "SLICE_EXR"
	ArtifactFrameOutput        ArtifactKind = "FRAME_OUTPUT"
	ArtifactFinalOutput        ArtifactKind = "FINAL_OUTPUT"
	ArtifactDiagnostic         ArtifactKind = "DIAGNOSTIC"
	ArtifactLog                ArtifactKind = "LOG"
)

type StopMode string

const (
	StopModeGraceful  StopMode = "GRACEFUL"
	StopModeImmediate StopMode = "IMMEDIATE"
)

// Auth & Principal types.
type Principal struct {
	TokenID   string     `json:"token_id"`
	Role      Role       `json:"role"`
	SubjectID string     `json:"subject_id"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type AuthTokenRecord struct {
	TokenID       string     `json:"token_id"`
	TokenPrefix   string     `json:"token_prefix"`
	TokenHash     []byte     `json:"-"`
	Role          Role       `json:"role"`
	SubjectID     string     `json:"subject_id"`
	Scopes        []string   `json:"scopes"`
	PubKeyEd25519 []byte     `json:"pubkey_ed25519,omitempty"`
	SingleUse     bool       `json:"single_use"`
	UsedAt        *time.Time `json:"used_at,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// Worker hardware & capabilities types.
type BlenderRuntimeInfo struct {
	Version              string   `json:"version"`
	BinaryPath           string   `json:"binary_path"`
	SupportedBackends    []string `json:"supported_backends"`
	SupportsSampleSubset bool     `json:"supports_sample_subset"`
	HasOpenImageIO       bool     `json:"has_openimageio"`
	HasReplayEngine      bool     `json:"has_replay_engine"`
	BlockedReason        string   `json:"blocked_reason,omitempty"`
}

type GPUDeviceInfo struct {
	UUID                 string  `json:"uuid"`
	Name                 string  `json:"name"`
	Vendor               string  `json:"vendor"`
	Backend              string  `json:"backend"` // OPTIX, CUDA, METAL, HIP, ONEAPI, VULKAN, CPU
	TotalVRAMMB          int64   `json:"total_vram_mb"`
	FreeVRAMMB           int64   `json:"free_vram_mb"`
	DriverVersion        string  `json:"driver_version,omitempty"`
	ComputeCapability    string  `json:"compute_capability,omitempty"`
	PowerLimitW          float64 `json:"power_limit_w,omitempty"`
	PowerDrawW           float64 `json:"power_draw_w,omitempty"`
	TemperatureC         float64 `json:"temperature_c,omitempty"`
	SwPowerCapActive     bool    `json:"sw_power_cap_active"`
	HwThermalSlowdown    bool    `json:"hw_thermal_slowdown"`
	ECCUncorrectedErrors int64   `json:"ecc_uncorrected_errors"`
	Enabled              bool    `json:"enabled"`
}

type VerifiedCapabilities struct {
	CyclesVerified        bool     `json:"cycles_verified"`
	EEVEEVerified         bool     `json:"eevee_verified"`
	SupportsOSL           bool     `json:"supports_osl"`
	SupportsMetalRT       bool     `json:"supports_metalrt"`
	SupportsOptiX         bool     `json:"supports_optix"`
	SupportsVulkan        bool     `json:"supports_vulkan"`
	GPURenderer           string   `json:"gpu_renderer,omitempty"`
	SoftwareRasterizer    bool     `json:"software_rasterizer"`
	AffinityFingerprint   string   `json:"affinity_fingerprint"`
	VerifiedBlenderSeries []string `json:"verified_blender_series"`
	ProbeNotes            []string `json:"probe_notes,omitempty"`
}

type NodeCapabilities struct {
	WorkerID          string               `json:"worker_id"`
	Hostname          string               `json:"hostname"`
	OS                string               `json:"os"`
	Arch              string               `json:"arch"`
	SessionType       string               `json:"session_type"` // interactive, service_session0, aqua_launchagent, headless_systemd, docker
	UnifiedMemory     bool                 `json:"unified_memory"`
	SystemRAMMB       int64                `json:"system_ram_mb"`
	AdmissionBudgetMB int64                `json:"admission_budget_mb"`
	CPUCores          int                  `json:"cpu_cores"`
	BlenderRuntimes   []BlenderRuntimeInfo `json:"blender_runtimes"`
	GPUDevices        []GPUDeviceInfo      `json:"gpu_devices"`
	Verified          VerifiedCapabilities `json:"verified"`
}

// ScheduleGrid maps day names ("mon".."sun") to 48 half-hour boolean slots (true = allowed to render).
type ScheduleGrid map[string][]bool

type WorkerPolicy struct {
	Status             WorkerStatus      `json:"status,omitempty"`
	ScheduleGrid       ScheduleGrid      `json:"schedule_grid,omitempty"`
	LocalOverrideMode  string            `json:"local_override_mode,omitempty"` // none, force_paused, force_active, idle_only, drain
	VRAMReservedUserMB *int64            `json:"vram_reserved_user_mb,omitempty"`
	CPUThreadLimit     *int              `json:"cpu_thread_limit,omitempty"`
	AllowAutoexec      *bool             `json:"allow_autoexec,omitempty"`
	EnabledGPUUUIDs    []string          `json:"enabled_gpu_uuids"`
	SharedMounts       map[string]string `json:"shared_mounts,omitempty"`
}

type WorkerRecord struct {
	WorkerID           string               `json:"worker_id"`
	Hostname           string               `json:"hostname"`
	OS                 string               `json:"os"`
	Arch               string               `json:"arch"`
	SessionType        string               `json:"session_type"`
	Status             WorkerStatus         `json:"status"`
	BlenderRuntimes    []BlenderRuntimeInfo `json:"blender_runtimes"`
	GPUDevices         []GPUDeviceInfo      `json:"gpu_devices"`
	AdmissionBudgetMB  int64                `json:"admission_budget_mb"`
	VRAMReservedUserMB int64                `json:"vram_reserved_user_mb"`
	UnifiedMemory      bool                 `json:"unified_memory"`
	UMAPressureLevel   string               `json:"uma_pressure_level"` // normal, warn, critical
	VerifiedCaps       VerifiedCapabilities `json:"verified_caps"`
	ScheduleGrid       ScheduleGrid         `json:"schedule_grid"`
	LocalOverrideMode  string               `json:"local_override_mode"`
	AllowAutoexec      bool                 `json:"allow_autoexec"`
	SharedMounts       map[string]string    `json:"shared_mounts"`
	ThroughputEMA      map[string]float64   `json:"throughput_ema"` // engine -> samples/sec or frames/min
	CPUThreadLimit     int                  `json:"cpu_thread_limit"`
	ActiveTasks        int                  `json:"active_tasks"`
	ActiveSessionID    string               `json:"active_session_id,omitempty"`
	LastHeartbeatAt    time.Time            `json:"last_heartbeat_at"`
	CreatedAt          time.Time            `json:"created_at"`
	UpdatedAt          time.Time            `json:"updated_at"`
}

type WorkerHeartbeat struct {
	Status            WorkerStatus    `json:"status"`
	GPUDevices        []GPUDeviceInfo `json:"gpu_devices,omitempty"`
	AdmissionBudgetMB int64           `json:"admission_budget_mb"`
	UMAPressureLevel  string          `json:"uma_pressure_level"`
	ActiveTasks       int             `json:"active_tasks"`
	ActiveSessionID   string          `json:"active_session_id,omitempty"`
	LocalOverrideMode string          `json:"local_override_mode,omitempty"`
	OnBattery         bool            `json:"on_battery"`
	IdleSeconds       int             `json:"idle_seconds"`
	Timestamp         time.Time       `json:"timestamp"`
}

type WorkerFilter struct {
	Status         WorkerStatus `json:"status,omitempty"`
	MinVRAMMB      int64        `json:"min_vram_mb,omitempty"`
	BlenderVersion string       `json:"blender_version,omitempty"`
	Engine         RenderEngine `json:"engine,omitempty"`
	OnlyReady      bool         `json:"only_ready,omitempty"`
}

// CAS & Asset Manifest types.
type BlobMeta struct {
	SHA256              string    `json:"sha256"`
	SizeBytes           int64     `json:"size_bytes"`
	CompressedSizeBytes int64     `json:"compressed_size_bytes"`
	Codec               Codec     `json:"codec"`
	MediaType           string    `json:"media_type"`
	RefPinCount         int       `json:"ref_pin_count"`
	CreatedAt           time.Time `json:"created_at"`
	LastAccessedAt      time.Time `json:"last_accessed_at"`
}

type ManifestEntry struct {
	VirtualPath string `json:"virtual_path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	Category    string `json:"category"` // blend, linked_blend, image, udim, sequence, vdb, alembic, usd, cache, ocio, font, ies, osl, audio
	SharedHint  string `json:"shared_hint,omitempty"`
}

type Manifest struct {
	SchemaVersion  int             `json:"schema_version"`
	MainBlendPath  string          `json:"main_blend_path"`
	BlenderVersion string          `json:"blender_version"`
	OCIOConfigPath string          `json:"ocio_config_path,omitempty"`
	Entries        []ManifestEntry `json:"entries"`
	PreFlightNotes []string        `json:"preflight_notes,omitempty"`
}

type InitUploadRequest struct {
	TargetSHA256 string `json:"target_sha256"`
	TotalSize    int64  `json:"total_size"`
	ChunkSize    int64  `json:"chunk_size"`
	Codec        Codec  `json:"codec"`
	MediaType    string `json:"media_type,omitempty"`
}

type ChunkedUpload struct {
	UploadID       string    `json:"upload_id"`
	TargetSHA256   string    `json:"target_sha256"`
	TotalSize      int64     `json:"total_size"`
	ChunkSize      int64     `json:"chunk_size"`
	TotalChunks    int       `json:"total_chunks"`
	ReceivedChunks []int     `json:"received_chunks"`
	Codec          Codec     `json:"codec"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
}

// Jobs, Tasks, Render Sets & Sample Contributions.
type JobSpec struct {
	SceneName        string            `json:"scene_name,omitempty"`
	CameraName       string            `json:"camera_name,omitempty"`
	ViewLayer        string            `json:"view_layer,omitempty"`
	FrameStart       int               `json:"frame_start"`
	FrameEnd         int               `json:"frame_end"`
	FrameStep        int               `json:"frame_step"`
	ResolutionX      int               `json:"resolution_x"`
	ResolutionY      int               `json:"resolution_y"`
	Samples          int               `json:"samples"`
	Seed             int               `json:"seed"`
	SamplingPattern  string            `json:"sampling_pattern,omitempty"`
	OutputFormat     string            `json:"output_format"` // PNG, OPEN_EXR, OPEN_EXR_MULTILAYER, WEBP
	DenoisePolicy    string            `json:"denoise_policy"` // PRESERVE_SCENE, UNIFIED_OIDN, RAW_ONLY
	HasCryptomatte   bool              `json:"has_cryptomatte"`
	HasCompositor    bool              `json:"has_compositor"`
	PreferCluster    bool              `json:"prefer_cluster"`
	SliceSamples     int               `json:"slice_samples,omitempty"`
	Tags             map[string]string `json:"tags,omitempty"`
	CASHashes        []string          `json:"cas_hashes,omitempty"`
	Manifest         *Manifest         `json:"manifest,omitempty"`
}

type CreateJobRequest struct {
	RenderSetID        string           `json:"render_set_id,omitempty"`
	Name               string           `json:"name"`
	Mode               JobMode          `json:"mode"`
	Engine             RenderEngine     `json:"engine"`
	FidelityTier       FidelityTier     `json:"fidelity_tier"`
	FinalizerProfile   FinalizerProfile `json:"finalizer_profile"`
	Priority           int              `json:"priority"`
	BlenderVersion     string           `json:"blender_version"`
	ManifestHash       string           `json:"manifest_hash"`
	Spec               JobSpec          `json:"spec"`
	MinVRAMMB          int64            `json:"min_vram_mb,omitempty"`
	RequiresOSL        bool             `json:"requires_osl,omitempty"`
	AffinityFingerprint string          `json:"affinity_fingerprint,omitempty"`
	AllowAutoexec      bool             `json:"allow_autoexec,omitempty"`
	AutoexecGrantSig   []byte           `json:"autoexec_grant_sig,omitempty"`
	AutoexecSignerID   string           `json:"autoexec_signer_id,omitempty"`
}

type RenderSetVariant struct {
	Name        string `json:"name"`
	SceneName   string `json:"scene_name"`
	CameraName  string `json:"camera_name"`
	ViewLayer   string `json:"view_layer"`
	FrameStart  int    `json:"frame_start"`
	FrameEnd    int    `json:"frame_end"`
	FrameStep   int    `json:"frame_step"`
	Samples     int    `json:"samples,omitempty"`
	ResolutionX int    `json:"resolution_x,omitempty"`
	ResolutionY int    `json:"resolution_y,omitempty"`
}

type CreateRenderSetRequest struct {
	Name     string             `json:"name"`
	BaseJob  CreateJobRequest   `json:"base_job"`
	Variants []RenderSetVariant `json:"variants"`
}

type Job struct {
	JobID                 string           `json:"job_id"`
	RenderSetID           string           `json:"render_set_id,omitempty"`
	Name                  string           `json:"name"`
	Mode                  JobMode          `json:"mode"`
	Engine                RenderEngine     `json:"engine"`
	FidelityTier          FidelityTier     `json:"fidelity_tier"`
	FinalizerProfile      FinalizerProfile `json:"finalizer_profile"`
	State                 JobState         `json:"state"`
	Priority              int              `json:"priority"`
	BlenderVersion        string           `json:"blender_version"`
	ManifestHash          string           `json:"manifest_hash"`
	Spec                  JobSpec          `json:"spec"`
	ScoutPeakVRAMMB       int64            `json:"scout_peak_vram_mb"`
	MinVRAMMB             int64            `json:"min_vram_mb"`
	RequiresOSL           bool             `json:"requires_osl"`
	AffinityFingerprint   string           `json:"affinity_fingerprint"`
	AllowAutoexec         bool             `json:"allow_autoexec"`
	AutoexecGrantSig      []byte           `json:"autoexec_grant_sig,omitempty"`
	TotalSamples          int              `json:"total_samples"`
	CompletedSamples      int              `json:"completed_samples"`
	TotalFrames           int              `json:"total_frames"`
	CompletedFrames       int              `json:"completed_frames"`
	ProgressPct           float64          `json:"progress_pct"`
	LatestPreviewArtifact string           `json:"latest_preview_artifact,omitempty"`
	FinalArtifactID       string           `json:"final_artifact_id,omitempty"`
	DegradeNotes          []string         `json:"degrade_notes"`
	ErrorCode             string           `json:"error_code,omitempty"`
	ErrorMessage          string           `json:"error_message,omitempty"`
	CreatedBy             string           `json:"created_by"`
	CreatedAt             time.Time        `json:"created_at"`
	StartedAt             *time.Time       `json:"started_at,omitempty"`
	FinishedAt            *time.Time       `json:"finished_at,omitempty"`
	UpdatedAt             time.Time        `json:"updated_at"`
}

type JobFilter struct {
	States      []JobState `json:"states,omitempty"`
	RenderSetID string     `json:"render_set_id,omitempty"`
	CreatedBy   string     `json:"created_by,omitempty"`
	Limit       int        `json:"limit,omitempty"`
}

type JobStatePatch struct {
	ScoutPeakVRAMMB       *int64   `json:"scout_peak_vram_mb,omitempty"`
	MinVRAMMB             *int64   `json:"min_vram_mb,omitempty"`
	CompletedSamples      *int     `json:"completed_samples,omitempty"`
	CompletedFrames       *int     `json:"completed_frames,omitempty"`
	ProgressPct           *float64 `json:"progress_pct,omitempty"`
	LatestPreviewArtifact *string  `json:"latest_preview_artifact,omitempty"`
	FinalArtifactID       *string  `json:"final_artifact_id,omitempty"`
	DegradeNotes          []string `json:"degrade_notes,omitempty"`
	ErrorCode             *string  `json:"error_code,omitempty"`
	ErrorMessage          *string  `json:"error_message,omitempty"`
}

type Task struct {
	TaskID           string          `json:"task_id"`
	JobID            string          `json:"job_id"`
	Kind             TaskKind        `json:"kind"`
	SeqIndex         int             `json:"seq_index"`
	HedgeOfTaskID    string          `json:"hedge_of_task_id,omitempty"`
	FrameNum         int             `json:"frame_num"`
	SampleStart      int             `json:"sample_start"`
	SampleCount      int             `json:"sample_count"`
	Seed             int             `json:"seed"`
	State            TaskState       `json:"state"`
	AssignedWorkerID string          `json:"assigned_worker_id,omitempty"`
	LeaseGeneration  int64           `json:"lease_generation"`
	LeaseToken       string          `json:"lease_token,omitempty"`
	LeaseExpiresAt   *time.Time      `json:"lease_expires_at,omitempty"`
	HeartbeatAt      *time.Time      `json:"heartbeat_at,omitempty"`
	Attempt          int             `json:"attempt"`
	MaxAttempts      int             `json:"max_attempts"`
	Checkpoint       json.RawMessage `json:"checkpoint,omitempty"`
	OutputBlobSHA256 string          `json:"output_blob_sha256,omitempty"`
	PeakVRAMMB       int64           `json:"peak_vram_mb"`
	DurationMS       int64           `json:"duration_ms"`
	SamplesPerSec    float64         `json:"samples_per_sec"`
	ErrorClass       ErrorClass      `json:"error_class,omitempty"`
	ErrorDetail      string          `json:"error_detail,omitempty"`
	StartedAt        *time.Time      `json:"started_at,omitempty"`
	FinishedAt       *time.Time      `json:"finished_at,omitempty"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type TaskClaimRequest struct {
	WorkerID             string         `json:"worker_id"`
	JobID                string         `json:"job_id,omitempty"`
	AdmissionBudgetMB    int64          `json:"admission_budget_mb"`
	SupportedVersions    []string       `json:"supported_versions"`
	SupportedEngines     []RenderEngine `json:"supported_engines"`
	SupportsOSL          bool           `json:"supports_osl"`
	AllowAutoexec        bool           `json:"allow_autoexec"`
	AffinityFingerprint  string         `json:"affinity_fingerprint"`
	AllowedTaskKinds     []TaskKind     `json:"allowed_task_kinds,omitempty"`
	LeaseTTL             time.Duration  `json:"lease_ttl"`
	Now                  time.Time      `json:"now"`
}

type SampleContribution struct {
	ContribID       string    `json:"contrib_id"`
	JobID           string    `json:"job_id"`
	FrameNum        int       `json:"frame_num"`
	SampleStart     int       `json:"sample_start"`
	SampleCount     int       `json:"sample_count"`
	TaskID          string    `json:"task_id"`
	LeaseGeneration int64     `json:"lease_generation"`
	LeaseToken      string    `json:"lease_token,omitempty"`
	WorkerID        string    `json:"worker_id"`
	EXRBlobSHA256   string    `json:"exr_blob_sha256"`
	Passes          []string  `json:"passes"`
	CreatedAt       time.Time `json:"created_at"`
}

type TaskCompletion struct {
	OutputBlobSHA256 string               `json:"output_blob_sha256"`
	PeakVRAMMB       int64                `json:"peak_vram_mb"`
	DurationMS       int64                `json:"duration_ms"`
	SamplesPerSec    float64              `json:"samples_per_sec"`
	Contributions    []SampleContribution `json:"contributions,omitempty"`
	Artifacts        []Artifact           `json:"artifacts,omitempty"`
}

type TaskFailure struct {
	ErrorClass     ErrorClass `json:"error_class"`
	ErrorDetail    string     `json:"error_detail"`
	ObservedVRAMMB int64      `json:"observed_vram_mb,omitempty"`
	NoStrike       bool       `json:"no_strike,omitempty"` // true for USER_YIELD / CANCELED
}

// Warm Live Session types.
type TileRegion struct {
	TileID     int `json:"tile_id"`
	TotalTiles int `json:"total_tiles"`
	X          int `json:"x"`
	Y          int `json:"y"`
	Width      int `json:"width"`
	Height     int `json:"height"`
	CanvasW    int `json:"canvas_w"`
	CanvasH    int `json:"canvas_h"`
	OverscanPx int `json:"overscan_px,omitempty"`
	WorkerSlot int `json:"worker_slot"`
}

type SessionWorkerInfo struct {
	WorkerID string `json:"worker_id,omitempty"`
	Label    string `json:"label,omitempty"`
	ColorHex string `json:"color_hex,omitempty"`
	Slot     int    `json:"slot"`
}

type TileGridSpec struct {
	Cols       int                 `json:"cols,omitempty"`
	Rows       int                 `json:"rows,omitempty"`
	OverscanPx int                 `json:"overscan_px,omitempty"`
	Workers    []SessionWorkerInfo `json:"workers,omitempty"`
}

type WarmSession struct {
	SessionID        string       `json:"session_id"`
	Name             string       `json:"name"`
	ManifestHash     string       `json:"manifest_hash"`
	AssignedWorkerID string       `json:"assigned_worker_id"`
	State            SessionState `json:"state"`
	BlenderVersion   string       `json:"blender_version"`
	Engine           RenderEngine `json:"engine"`
	Epoch            uint64       `json:"epoch"`
	LatestRev        uint64       `json:"latest_rev"`
	AppliedRev       uint64       `json:"applied_rev"`
	CompletedRev     uint64       `json:"completed_rev"`
	LeaseExpiresAt   time.Time    `json:"lease_expires_at"`
	CreatedBy        string       `json:"created_by"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`

	WorkerIDs []string      `json:"worker_ids,omitempty"`
	TileGrid  *TileGridSpec `json:"tile_grid,omitempty"`
}

type CreateSessionRequest struct {
	Name            string       `json:"name"`
	ManifestHash    string       `json:"manifest_hash"`
	BlenderVersion  string       `json:"blender_version"`
	Engine          RenderEngine `json:"engine"`
	PreferredWorker string       `json:"preferred_worker,omitempty"`
	Tiled           bool         `json:"tiled,omitempty"`
	TileCols        int          `json:"tile_cols,omitempty"`
	TileRows        int          `json:"tile_rows,omitempty"`
	OverscanPx      int          `json:"overscan_px,omitempty"`
	CASHashes       []string     `json:"cas_hashes,omitempty"`
	ResolutionX     int          `json:"resolution_x,omitempty"`
	ResolutionY     int          `json:"resolution_y,omitempty"`
	Codec           string       `json:"codec,omitempty"` // WEBP_SDR8, RGBA8_RAW, RGBA16F_ZSTD, PNG_SDR8
}

type SessionPatch struct {
	State          *SessionState `json:"state,omitempty"`
	ManifestHash   *string       `json:"manifest_hash,omitempty"`
	Epoch          *uint64       `json:"epoch,omitempty"`
	LatestRev      *uint64       `json:"latest_rev,omitempty"`
	AppliedRev     *uint64       `json:"applied_rev,omitempty"`
	CompletedRev   *uint64       `json:"completed_rev,omitempty"`
	LeaseExpiresAt *time.Time    `json:"lease_expires_at,omitempty"`
}

// Declarative allowlisted Diff RPC (NEVER arbitrary Python).
type DiffClass string

const (
	DiffHot     DiffClass = "HOT"
	DiffWarm    DiffClass = "WARM"
	DiffResync  DiffClass = "RESYNC"
	DiffRestart DiffClass = "RESTART"
)

type CameraPatch struct {
	Name         string      `json:"name,omitempty"`
	MatrixWorld  [16]float64 `json:"matrix_world"`
	LensMM       float64     `json:"lens_mm"`
	SensorWidth  float64     `json:"sensor_width"` // 72.0 for Follow Viewport 1:1 projection, 36.0 default camera
	ClipStart    float64     `json:"clip_start"`
	ClipEnd      float64     `json:"clip_end"`
	IsOrtho      bool        `json:"is_ortho"`
	OrthoScale   float64     `json:"ortho_scale,omitempty"`
	ShiftX       float64     `json:"shift_x,omitempty"`
	ShiftY       float64     `json:"shift_y,omitempty"`
	FollowView3D bool        `json:"follow_view3d,omitempty"`
}

type LightPatch struct {
	Name        string      `json:"name"`
	Energy      *float64    `json:"energy,omitempty"`
	Color       *[3]float64 `json:"color,omitempty"`
	Size        *float64    `json:"size,omitempty"`
	MatrixWorld *[16]float64 `json:"matrix_world,omitempty"`
}

type ObjectTransformPatch struct {
	Name        string       `json:"name"`
	MatrixWorld *[16]float64 `json:"matrix_world,omitempty"`
	HideRender  *bool        `json:"hide_render,omitempty"`
}

type ShaderInputPatch struct {
	MaterialName string `json:"material_name"`
	NodeName     string `json:"node_name"`
	InputName    string `json:"input_name"`
	Value        any    `json:"value"` // float64, [3]float64, [4]float64, or CAS path string
}

type WorldPatch struct {
	Strength    *float64    `json:"strength,omitempty"`
	Color       *[3]float64 `json:"color,omitempty"`
	RotationRad *float64    `json:"rotation_rad,omitempty"`
}

type SessionDiff struct {
	Tile         *TileRegion            `json:"tile,omitempty"`
	SessionID    string                 `json:"session_id"`
	Epoch        uint64                 `json:"epoch"`
	Rev          uint64                 `json:"rev"`
	Class        DiffClass              `json:"class"`
	Camera       *CameraPatch           `json:"camera,omitempty"`
	Lights       []LightPatch           `json:"lights,omitempty"`
	Objects      []ObjectTransformPatch `json:"objects,omitempty"`
	ShaderInputs []ShaderInputPatch     `json:"shader_inputs,omitempty"`
	World        *WorldPatch            `json:"world,omitempty"`
	Frame        *int                   `json:"frame,omitempty"`
	Samples      *int                   `json:"samples,omitempty"`
	Progressive  *bool                  `json:"progressive,omitempty"`
	ResolutionX  *int                   `json:"resolution_x,omitempty"`
	ResolutionY  *int                   `json:"resolution_y,omitempty"`
	Denoise      *bool                  `json:"denoise,omitempty"`
	ManifestHash string                 `json:"manifest_hash,omitempty"`
}

type SessionEvent struct {
	SessionID string       `json:"session_id"`
	Type      string       `json:"type"` // state_changed, ack_rev, resync_started, resync_done, tile_assigned, tile_progress, tile_completed, worker_disconnected, error, closed
	State     SessionState `json:"state,omitempty"`
	Epoch     uint64       `json:"epoch,omitempty"`
	Rev       uint64       `json:"rev,omitempty"`
	Message   string       `json:"message,omitempty"`
	Timestamp time.Time    `json:"timestamp"`

	WorkerID      string              `json:"worker_id,omitempty"`
	ColorHex      string              `json:"color_hex,omitempty"`
	Tile          *TileRegion         `json:"tile,omitempty"`
	SamplesDone   uint32              `json:"samples_done,omitempty"`
	SamplesTarget uint32              `json:"samples_target,omitempty"`
	ElapsedMS     uint32              `json:"elapsed_ms,omitempty"`
	Workers       []SessionWorkerInfo `json:"workers,omitempty"`
}

// Artifacts & Audit events.
type Artifact struct {
	ArtifactID         string       `json:"artifact_id"`
	JobID              string       `json:"job_id"`
	Kind               ArtifactKind `json:"kind"`
	Name               string       `json:"name"`
	FrameNum           *int         `json:"frame_num,omitempty"`
	SamplesAccumulated *int         `json:"samples_accumulated,omitempty"`
	BlobSHA256         string       `json:"blob_sha256"`
	ContentType        string       `json:"content_type"`
	SizeBytes          int64        `json:"size_bytes"`
	CreatedAt          time.Time    `json:"created_at"`
}

type AuditEvent struct {
	Seq        int64           `json:"seq"`
	EntityType string          `json:"entity_type"`
	EntityID   string          `json:"entity_id"`
	EventType  string          `json:"event_type"`
	Payload    json.RawMessage `json:"payload"`
	CreatedAt  time.Time       `json:"created_at"`
}

// Executor specs & results (Worker <-> BlenderExecutor).
type TaskExecSpec struct {
	Task           Task              `json:"task"`
	Job            Job               `json:"job"`
	SandboxDir     string            `json:"sandbox_dir"`
	BlendPath      string            `json:"blend_path"`
	OutputDir      string            `json:"output_dir"`
	BlenderBinary  string            `json:"blender_binary"`
	DeviceBackend  string            `json:"device_backend"`
	GPUUUIDs       []string          `json:"gpu_uuids,omitempty"`
	CPUThreadLimit int               `json:"cpu_thread_limit"`
	AllowAutoexec  bool              `json:"allow_autoexec"`
	EnvOverrides   map[string]string `json:"env_overrides,omitempty"`
}

type TaskProgress struct {
	TaskID             string  `json:"task_id"`
	LeaseGeneration    int64   `json:"lease_generation"`
	SamplesDone        int     `json:"samples_done"`
	SamplesTotal       int     `json:"samples_total"`
	ProgressPct        float64 `json:"progress_pct"`
	PeakVRAMMB         int64   `json:"peak_vram_mb"`
	PreviewWebPBytes   []byte  `json:"preview_webp_bytes,omitempty"`
	ElapsedMS          int64   `json:"elapsed_ms"`
}

type TaskExecResult struct {
	OutputPath      string     `json:"output_path"`
	FileOutputPaths []string   `json:"file_output_paths,omitempty"`
	Passes          []string   `json:"passes,omitempty"`
	PeakVRAMMB      int64      `json:"peak_vram_mb"`
	DurationMS      int64      `json:"duration_ms"`
	SamplesPerSec   float64    `json:"samples_per_sec"`
	ErrorClass      ErrorClass `json:"error_class,omitempty"`
	ErrorDetail     string     `json:"error_detail,omitempty"`
}

type FinalizeSliceInput struct {
	EXRPath     string `json:"exr_path"`
	SampleStart int    `json:"sample_start"`
	SampleCount int    `json:"sample_count"`
	WorkerID    string `json:"worker_id"`
}

type FinalizeExecSpec struct {
	Job           Job                  `json:"job"`
	Task          Task                 `json:"task"`
	SandboxDir    string               `json:"sandbox_dir"`
	BlendPath     string               `json:"blend_path"`
	OutputDir     string               `json:"output_dir"`
	BlenderBinary string               `json:"blender_binary"`
	Slices        []FinalizeSliceInput `json:"slices"`
	DenoisePolicy string               `json:"denoise_policy"`
	OutputFormat  string               `json:"output_format"`
	AllowAutoexec bool                 `json:"allow_autoexec"`
}

type FinalizeResult struct {
	MergedEXRPath     string   `json:"merged_exr_path"`
	FinalOutputPath   string   `json:"final_output_path"`
	FileOutputPaths   []string `json:"file_output_paths,omitempty"`
	FinalizerMethod   string   `json:"finalizer_method"` // REPLAY_ENGINE, COMPOSITOR_IMAGE, LINEAR_OIIO
	FallbackReason    string   `json:"fallback_reason,omitempty"`
	DurationMS        int64    `json:"duration_ms"`
}

type WarmSessionStartSpec struct {
	Session       WarmSession `json:"session"`
	SandboxDir    string      `json:"sandbox_dir"`
	BlendPath     string      `json:"blend_path"`
	BlenderBinary string      `json:"blender_binary"`
	DeviceBackend string      `json:"device_backend"`
	GPUUUIDs      []string    `json:"gpu_uuids,omitempty"`
	ResolutionX   int         `json:"resolution_x"`
	ResolutionY   int         `json:"resolution_y"`
	Codec         string      `json:"codec,omitempty"`
	AllowAutoexec bool        `json:"allow_autoexec"`
}

// Worker WebSocket control messages (Manager <-> Worker).
type WorkerServerMsg struct {
	Type            string               `json:"type"` // hello_ack, assign_task, cancel_task, start_session, session_diff, session_resync, stop_session, policy_update, ping
	Task            *Task                `json:"task,omitempty"`
	Job             *Job                 `json:"job,omitempty"`
	Slices          []SampleContribution `json:"slices,omitempty"`
	CancelTaskID    string               `json:"cancel_task_id,omitempty"`
	Session         *WarmSession         `json:"session,omitempty"`
	SessionCodec    string               `json:"session_codec,omitempty"`
	Diff            *SessionDiff         `json:"diff,omitempty"`
	Policy           *WorkerPolicy        `json:"policy,omitempty"`
	AdminPublicKeys  [][]byte             `json:"admin_public_keys,omitempty"`
	AdminKeyExpiries []int64              `json:"admin_key_expiries,omitempty"` // unix nano parallel to AdminPublicKeys; 0 = no expiry
	Timestamp        time.Time            `json:"timestamp"`
}

type WorkerClientMsg struct {
	Type           string          `json:"type"` // hello, heartbeat, task_progress, task_complete, task_failed, session_event, pong
	Capabilities   *NodeCapabilities `json:"capabilities,omitempty"`
	Heartbeat      *WorkerHeartbeat  `json:"heartbeat,omitempty"`
	TaskID         string          `json:"task_id,omitempty"`
	LeaseGen       int64           `json:"lease_generation,omitempty"`
	LeaseToken     string          `json:"lease_token,omitempty"`
	Progress       *TaskProgress   `json:"progress,omitempty"`
	Completion     *TaskCompletion `json:"completion,omitempty"`
	Failure        *TaskFailure    `json:"failure,omitempty"`
	SessionEvent   *SessionEvent   `json:"session_event,omitempty"`
	Timestamp      time.Time       `json:"timestamp"`
}
