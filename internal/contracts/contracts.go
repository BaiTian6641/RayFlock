// SPDX-License-Identifier: Apache-2.0
package contracts

import (
	"context"
	"io"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Store is the authoritative persistence boundary backed by dual-pool SQLite WAL.
type Store interface {
	UpsertWorker(ctx context.Context, w protocol.WorkerRecord) error
	GetWorker(ctx context.Context, workerID string) (protocol.WorkerRecord, error)
	UpdateWorkerHeartbeat(ctx context.Context, workerID string, hb protocol.WorkerHeartbeat) error
	SetWorkerPolicy(ctx context.Context, workerID string, policy protocol.WorkerPolicy) error
	ListWorkers(ctx context.Context, filter protocol.WorkerFilter) ([]protocol.WorkerRecord, error)
	MarkStaleWorkersOffline(ctx context.Context, cutoff time.Time) ([]string, error)

	CreateRenderSet(ctx context.Context, setID, name string, specJSON []byte, createdBy string, createdAt time.Time) error
	CreateJobWithTasksAndPins(ctx context.Context, job protocol.Job, tasks []protocol.Task, casHashes []string) error
	AddTasks(ctx context.Context, tasks []protocol.Task) error
	GetJob(ctx context.Context, jobID string) (protocol.Job, error)
	ListJobs(ctx context.Context, filter protocol.JobFilter) ([]protocol.Job, error)
	UpdateJobState(ctx context.Context, jobID string, state protocol.JobState, patch protocol.JobStatePatch) error
	GetTask(ctx context.Context, taskID string) (protocol.Task, error)
	ListTasksByJob(ctx context.Context, jobID string) ([]protocol.Task, error)
	ClaimNextTask(ctx context.Context, req protocol.TaskClaimRequest) (*protocol.Task, error)
	RenewTaskLease(ctx context.Context, taskID string, leaseGen int64, leaseToken string, ttl time.Duration, checkpoint []byte) error
	RecordSampleContribution(ctx context.Context, contrib protocol.SampleContribution) (allRangesCovered bool, err error)
	ListSampleContributions(ctx context.Context, jobID string, frameNum int) ([]protocol.SampleContribution, error)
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
	ListActiveSessions(ctx context.Context) ([]protocol.WarmSession, error)
	ExpireStaleSessions(ctx context.Context, now time.Time) ([]protocol.WarmSession, error)
	InsertArtifact(ctx context.Context, a protocol.Artifact) error
	ListArtifacts(ctx context.Context, jobID string) ([]protocol.Artifact, error)
	CreateToken(ctx context.Context, t protocol.AuthTokenRecord) error
	LookupTokenByPrefix(ctx context.Context, prefix string) ([]protocol.AuthTokenRecord, error)
	ListTokens(ctx context.Context) ([]protocol.AuthTokenRecord, error)
	MarkTokenUsed(ctx context.Context, tokenID string, usedAt time.Time) error
	RevokeToken(ctx context.Context, tokenID string) error
	AppendAuditEvent(ctx context.Context, ev protocol.AuditEvent) error
	ListAuditEvents(ctx context.Context, entityType, entityID string, limit int) ([]protocol.AuditEvent, error)
	Close() error
}

// BlobStore manages Content-Addressed Storage, Zstd streaming, chunked uploads, GC, and CoW sandboxes.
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

// Scheduler coordinates heterogeneous task planning, leasing, hedging, and self-healing.
type Scheduler interface {
	SubmitJob(ctx context.Context, req protocol.CreateJobRequest, actor string) (protocol.Job, error)
	SubmitRenderSet(ctx context.Context, req protocol.CreateRenderSetRequest, actor string) ([]protocol.Job, error)
	PauseJob(ctx context.Context, jobID string, mode protocol.StopMode) error
	ResumeJob(ctx context.Context, jobID string) error
	CancelJob(ctx context.Context, jobID string) error
	OnWorkerConnected(ctx context.Context, w protocol.WorkerRecord, push chan<- protocol.WorkerServerMsg)
	OnWorkerDisconnected(ctx context.Context, workerID string)
	OnWorkerMessage(ctx context.Context, workerID string, msg protocol.WorkerClientMsg) error
	RunLoop(ctx context.Context) error
}

// SessionCoordinator manages warm live-viewport sessions, diff coalescing, monotonic rev preemption, and frame fan-out.
type SessionCoordinator interface {
	CreateSession(ctx context.Context, req protocol.CreateSessionRequest, actor string) (protocol.WarmSession, error)
	ApplyDiff(ctx context.Context, sessionID string, diff protocol.SessionDiff) error
	ResyncSnapshot(ctx context.Context, sessionID string, newManifestHash string, newEpoch uint64) error
	RenewLease(ctx context.Context, sessionID string) (time.Time, error)
	CloseSession(ctx context.Context, sessionID string, reason string) error
	SubscribeFrames(ctx context.Context, sessionID string) (frames <-chan []byte, ctrl <-chan protocol.SessionEvent, unsub func(), err error)
	HandleWorkerFrame(sessionID string, rawFrame []byte)
}

// BlenderExecutor abstracts real headless Blender subprocesses and deterministic MockBlenderExecutor for L2/L3 testing.
type BlenderExecutor interface {
	Probe(ctx context.Context) (protocol.NodeCapabilities, error)
	RunTask(ctx context.Context, spec protocol.TaskExecSpec, onProgress func(protocol.TaskProgress)) (protocol.TaskExecResult, error)
	RunFinalize(ctx context.Context, spec protocol.FinalizeExecSpec) (protocol.FinalizeResult, error)
	StartWarmSession(ctx context.Context, spec protocol.WarmSessionStartSpec) (WarmSessionHandle, error)
}

// WarmSessionHandle controls a running warm Blender live-session daemon.
type WarmSessionHandle interface {
	SendDiff(ctx context.Context, diff protocol.SessionDiff) error
	CancelRevision(ctx context.Context, epoch uint64, rev uint64) error
	Frames() <-chan []byte
	Close() error
}

// Authenticator verifies bearer tokens, exchanges join tokens, and validates Ed25519 autoexec grants.
type Authenticator interface {
	VerifyBearer(ctx context.Context, rawToken string, requiredScope string) (protocol.Principal, error)
	ExchangeJoinToken(ctx context.Context, joinToken string, workerID string, pubKeyEd25519 []byte) (workerToken string, err error)
	VerifyAutoexecGrant(ctx context.Context, manifestHash string, grantSig []byte, signerID string) error
}
