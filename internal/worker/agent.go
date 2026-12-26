// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// WorkerAgentConfig configures a RayFlock WorkerAgent connecting to Manager.
type WorkerAgentConfig struct {
	WorkerID           string
	ManagerURL         string // e.g. "https://manager.local:8443" or "http://127.0.0.1:8443"
	BearerToken        string
	CacheDir           string
	Executor           contracts.BlenderExecutor
	BlobStore          contracts.BlobStore // Optional local BlobStore; falls back to disk CAS cache if nil
	Telemetry          *TelemetryCollector
	Policy             *LocalPolicyEngine
	HTTPClient         *http.Client
	HeartbeatInterval  time.Duration // Default 5s
	PolicyPollInterval time.Duration // Default 100ms for <500ms Idle-Only yield
	ReconnectBackoff   time.Duration // Default 1s
	// Optional sensor overrides for deterministic unit/chaos tests.
	NowFunc         func() time.Time
	IdleSecondsFunc func(context.Context) int
	OnBatteryFunc   func(context.Context) bool
	UMAPressureFunc func(context.Context) UMAPressure
}

type runningTask struct {
	taskID      string
	leaseGen    int64
	leaseToken  string
	cancel      context.CancelFunc
	yieldReason atomic.Pointer[yieldInfo]
}

type yieldInfo struct {
	class    protocol.ErrorClass
	noStrike bool
	detail   string
}

// WorkerAgent connects to Manager over WebSocket (/api/v1/ws/worker), executes
// capability probing before advertising ready, runs leased render/finalize tasks,
// honors owner-first local policies, and hosts warm live-viewport sessions.
type WorkerAgent struct {
	cfg       WorkerAgentConfig
	client    *http.Client
	policy    *LocalPolicyEngine
	telemetry *TelemetryCollector
	cacheDir  string

	mu            sync.Mutex
	wsConn        *websocket.Conn
	wsWriteMu     sync.Mutex
	probedOK      bool
	caps          protocol.NodeCapabilities
	activeTasks   map[string]*runningTask
	activeSession *activeWarmSession
	lastStatus    protocol.WorkerStatus
}

type activeWarmSession struct {
	session    protocol.WarmSession
	handle     contracts.WarmSessionHandle
	sandboxDir string
	cancel     context.CancelFunc
	done       chan struct{}
}

// NewWorkerAgent creates a WorkerAgent with safe defaults.
func NewWorkerAgent(cfg WorkerAgentConfig) (*WorkerAgent, error) {
	if cfg.Executor == nil {
		return nil, errors.New("worker agent requires non-nil Executor")
	}
	if cfg.ManagerURL == "" {
		return nil, errors.New("worker agent requires ManagerURL")
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	if cfg.PolicyPollInterval <= 0 {
		cfg.PolicyPollInterval = 100 * time.Millisecond
	}
	if cfg.ReconnectBackoff <= 0 {
		cfg.ReconnectBackoff = 1 * time.Second
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	policy := cfg.Policy
	if policy == nil {
		policy = NewLocalPolicyEngine(OwnerPolicyConfig{})
	}
	tel := cfg.Telemetry
	if tel == nil {
		tel = NewTelemetryCollector(TelemetryConfig{})
	}
	cacheDir := cfg.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "rayflock-worker-cache")
	}
	if err := os.MkdirAll(filepath.Join(cacheDir, "blobs"), 0o755); err != nil {
		return nil, fmt.Errorf("create worker cache dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cacheDir, "sandboxes"), 0o755); err != nil {
		return nil, fmt.Errorf("create worker sandbox dir: %w", err)
	}

	return &WorkerAgent{
		cfg:         cfg,
		client:      client,
		policy:      policy,
		telemetry:   tel,
		cacheDir:    cacheDir,
		activeTasks: make(map[string]*runningTask),
		lastStatus:  protocol.WorkerDetected,
	}, nil
}

// Policy exposes the local owner policy engine (e.g. for Tray UI toggles).
func (a *WorkerAgent) Policy() *LocalPolicyEngine {
	return a.policy
}

// CurrentStatus returns the worker's latest evaluated protocol.WorkerStatus.
func (a *WorkerAgent) CurrentStatus() protocol.WorkerStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastStatus
}

// Run probes the node, connects to Manager /api/v1/ws/worker, and runs until ctx is canceled.
func (a *WorkerAgent) Run(ctx context.Context) error {
	// Mandatory pre-ready capability probe: if Probe fails, worker stays `detected`!
	a.runProbe(ctx)

	backoff := a.cfg.ReconnectBackoff
	for {
		if ctx.Err() != nil {
			a.stopAllWork()
			return ctx.Err()
		}

		err := a.runSessionOnce(ctx)
		if ctx.Err() != nil {
			a.stopAllWork()
			return ctx.Err()
		}
		if err != nil {
			// Re-probe on reconnect if node hasn't passed probe yet.
			a.mu.Lock()
			needProbe := !a.probedOK
			a.mu.Unlock()
			if needProbe {
				a.runProbe(ctx)
			}
		}

		if err := sleepCtx(ctx, backoff); err != nil {
			a.stopAllWork()
			return err
		}
		if backoff < 15*time.Second {
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}
}

func (a *WorkerAgent) runProbe(ctx context.Context) {
	caps, err := a.cfg.Executor.Probe(ctx)
	if caps.WorkerID == "" {
		caps.WorkerID = a.cfg.WorkerID
	}
	verified := err == nil &&
		!caps.Verified.SoftwareRasterizer &&
		(caps.Verified.CyclesVerified || caps.Verified.EEVEEVerified)

	a.mu.Lock()
	a.caps = caps
	a.probedOK = verified
	if !verified {
		a.lastStatus = protocol.WorkerDetected
	}
	a.mu.Unlock()
}

func (a *WorkerAgent) runSessionOnce(ctx context.Context) error {
	wsURL, err := buildWSURL(a.cfg.ManagerURL, "/api/v1/ws/worker")
	if err != nil {
		return err
	}
	hdr := http.Header{}
	if a.cfg.BearerToken != "" {
		hdr.Set("Authorization", "Bearer "+a.cfg.BearerToken)
	}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient: a.client,
		HTTPHeader: hdr,
	})
	if err != nil {
		return err
	}
	conn.SetReadLimit(int64(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes))

	a.mu.Lock()
	a.wsConn = conn
	capsCopy := a.caps
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		if a.wsConn == conn {
			a.wsConn = nil
		}
		a.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "worker disconnecting")
	}()

	// Send initial hello with probed capabilities and current policy-evaluated status.
	hb, _ := a.buildHeartbeat(ctx)
	if err := a.sendJSON(ctx, protocol.WorkerClientMsg{
		Type:         "hello",
		Capabilities: &capsCopy,
		Heartbeat:    &hb,
		Timestamp:    a.now(),
	}); err != nil {
		return err
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	var loops sync.WaitGroup
	loops.Add(2)

	// Periodic heartbeat loop (renews task leases & reports telemetry).
	go func() {
		defer loops.Done()
		t := time.NewTicker(a.cfg.HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				hb, decision := a.buildHeartbeat(connCtx)
				if decision.YieldActiveTask {
					a.yieldAllActiveTasks(decision.YieldErrorClass, decision.YieldNoStrike, decision.Reason)
				}
				_ = a.sendJSON(connCtx, protocol.WorkerClientMsg{
					Type:      "heartbeat",
					Heartbeat: &hb,
					Timestamp: a.now(),
				})
			}
		}
	}()

	// Fast owner policy monitor loop (<500ms Idle-Only instant yield!).
	go func() {
		defer loops.Done()
		t := time.NewTicker(a.cfg.PolicyPollInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				hb, decision := a.buildHeartbeat(connCtx)
				if decision.YieldActiveTask {
					a.yieldAllActiveTasks(decision.YieldErrorClass, decision.YieldNoStrike, decision.Reason)
					// Immediately inform Manager of status transition (e.g. idle_paused).
					_ = a.sendJSON(connCtx, protocol.WorkerClientMsg{
						Type:      "heartbeat",
						Heartbeat: &hb,
						Timestamp: a.now(),
					})
				}
			}
		}
	}()

	// Read control messages from Manager until connection drops or ctx cancels.
	readErr := a.readLoop(connCtx, conn)
	cancelConn()
	loops.Wait()
	return readErr
}

func (a *WorkerAgent) readLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if msgType != websocket.MessageText {
			continue
		}
		var msg protocol.WorkerServerMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		a.handleServerMessage(ctx, msg)
	}
}

func (a *WorkerAgent) handleServerMessage(ctx context.Context, msg protocol.WorkerServerMsg) {
	switch msg.Type {
	case "ping":
		_ = a.sendJSON(ctx, protocol.WorkerClientMsg{
			Type:      "pong",
			Timestamp: a.now(),
		})
	case "policy_update":
		if msg.Policy != nil {
			a.policy.ApplyManagerPolicy(*msg.Policy)
			hb, decision := a.buildHeartbeat(ctx)
			if decision.YieldActiveTask {
				a.yieldAllActiveTasks(decision.YieldErrorClass, decision.YieldNoStrike, decision.Reason)
			}
			_ = a.sendJSON(ctx, protocol.WorkerClientMsg{
				Type:      "heartbeat",
				Heartbeat: &hb,
				Timestamp: a.now(),
			})
		}
	case "assign_task":
		if msg.Task != nil && msg.Job != nil {
			go a.executeAssignedTask(ctx, *msg.Task, *msg.Job, msg.Slices)
		}
	case "cancel_task":
		if msg.CancelTaskID != "" {
			a.cancelTask(msg.CancelTaskID, protocol.ErrClassCanceled, true, "canceled by manager")
		}
	case "start_session":
		if msg.Session != nil {
			go a.startWarmSession(ctx, *msg.Session, msg.Job)
		}
	case "session_diff":
		if msg.Diff != nil {
			a.forwardSessionDiff(ctx, *msg.Diff)
		}
	case "session_resync":
		if msg.Session != nil {
			go a.resyncWarmSession(ctx, *msg.Session, msg.Job)
		}
	case "stop_session":
		a.stopWarmSession(ctx, "stopped by manager")
	}
}

func (a *WorkerAgent) executeAssignedTask(
	parentCtx context.Context,
	task protocol.Task,
	job protocol.Job,
	slices []protocol.SampleContribution,
) {
	// Gate task admission against probe readiness and local owner policy.
	_, decision := a.buildHeartbeat(parentCtx)
	if !decision.CanAcceptTasks {
		_ = a.sendJSON(parentCtx, protocol.WorkerClientMsg{
			Type:       "task_failed",
			TaskID:     task.TaskID,
			LeaseGen:   task.LeaseGeneration,
			LeaseToken: task.LeaseToken,
			Failure: &protocol.TaskFailure{
				ErrorClass:  protocol.ErrClassUserYield,
				ErrorDetail: "worker declined task: " + decision.Reason,
				NoStrike:    true,
			},
			Timestamp: a.now(),
		})
		return
	}

	taskCtx, cancel := context.WithCancel(parentCtx)
	rt := &runningTask{
		taskID:     task.TaskID,
		leaseGen:   task.LeaseGeneration,
		leaseToken: task.LeaseToken,
		cancel:     cancel,
	}

	a.mu.Lock()
	a.activeTasks[task.TaskID] = rt
	caps := a.caps
	a.mu.Unlock()

	defer func() {
		cancel()
		a.mu.Lock()
		delete(a.activeTasks, task.TaskID)
		a.mu.Unlock()
	}()

	// Re-check policy immediately after registering active task to close any race window.
	if _, dec := a.buildHeartbeat(taskCtx); dec.YieldActiveTask {
		rt.yieldReason.Store(&yieldInfo{class: dec.YieldErrorClass, noStrike: dec.YieldNoStrike, detail: dec.Reason})
		cancel()
	}

	sandboxDir := filepath.Join(a.cacheDir, "sandboxes", fmt.Sprintf("task_%s_g%d", sanitizeFileToken(task.TaskID), task.LeaseGeneration))
	outputDir := filepath.Join(sandboxDir, "out")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		a.reportTaskFailure(parentCtx, rt, protocol.ErrClassTransient, err.Error(), 0, false)
		return
	}
	defer func() { _ = os.RemoveAll(sandboxDir) }()

	// Materialize scene manifest from Manager CAS (if manifest present).
	blendPath := ""
	if job.Spec.Manifest != nil {
		var merr error
		blendPath, merr = a.materializeManifest(taskCtx, *job.Spec.Manifest, sandboxDir)
		if merr != nil {
			a.handleTaskError(parentCtx, rt, merr)
			return
		}
	}

	polCfg := a.policy.Config()
	allowAutoexec := job.AllowAutoexec && polCfg.AllowAutoexec

	if task.Kind == protocol.TaskFinalizeMerge {
		a.executeFinalizeTask(parentCtx, taskCtx, rt, task, job, slices, sandboxDir, blendPath, outputDir, caps, allowAutoexec)
		return
	}

	backend := primaryBackend(caps)
	execSpec := protocol.TaskExecSpec{
		Task:           task,
		Job:            job,
		SandboxDir:     sandboxDir,
		BlendPath:      blendPath,
		OutputDir:      outputDir,
		BlenderBinary:  selectBlenderBinary(caps, job.BlenderVersion),
		DeviceBackend:  backend,
		GPUUUIDs:       polCfg.EnabledGPUUUIDs,
		CPUThreadLimit: polCfg.CPUThreadLimit,
		AllowAutoexec:  allowAutoexec,
	}

	res, err := a.cfg.Executor.RunTask(taskCtx, execSpec, func(p protocol.TaskProgress) {
		p.TaskID = task.TaskID
		p.LeaseGeneration = task.LeaseGeneration
		_ = a.sendJSON(parentCtx, protocol.WorkerClientMsg{
			Type:       "task_progress",
			TaskID:     task.TaskID,
			LeaseGen:   task.LeaseGeneration,
			LeaseToken: task.LeaseToken,
			Progress:   &p,
			Timestamp:  a.now(),
		})
	})
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}

	// Upload output blob to Manager CAS (Zstd streaming).
	outSHA := ""
	var outSize int64
	if res.OutputPath != "" {
		var uerr error
		outSHA, outSize, uerr = a.uploadFileToManagerCAS(taskCtx, res.OutputPath)
		if uerr != nil {
			a.handleTaskError(parentCtx, rt, uerr)
			return
		}
	}

	completion := protocol.TaskCompletion{
		OutputBlobSHA256: outSHA,
		PeakVRAMMB:       res.PeakVRAMMB,
		DurationMS:       res.DurationMS,
		SamplesPerSec:    res.SamplesPerSec,
	}
	if task.Kind == protocol.TaskRenderSampleRange && outSHA != "" {
		completion.Contributions = []protocol.SampleContribution{{
			ContribID:       fmt.Sprintf("%s-g%d", task.TaskID, task.LeaseGeneration),
			JobID:           job.JobID,
			FrameNum:        task.FrameNum,
			SampleStart:     task.SampleStart,
			SampleCount:     task.SampleCount,
			TaskID:          task.TaskID,
			LeaseGeneration: task.LeaseGeneration,
			WorkerID:        a.cfg.WorkerID,
			EXRBlobSHA256:   outSHA,
			Passes:          res.Passes,
			CreatedAt:       a.now(),
		}}
	}
	if outSHA != "" {
		frameNum := task.FrameNum
		kind := protocol.ArtifactFrameOutput
		contentType := "image/png"
		if task.Kind == protocol.TaskRenderSampleRange || strings.HasSuffix(strings.ToLower(res.OutputPath), ".exr") {
			kind = protocol.ArtifactSliceEXR
			contentType = "image/x-exr"
		}
		completion.Artifacts = []protocol.Artifact{{
			ArtifactID:  fmt.Sprintf("art_%s_g%d", task.TaskID, task.LeaseGeneration),
			JobID:       job.JobID,
			Kind:        kind,
			Name:        filepath.Base(res.OutputPath),
			FrameNum:    &frameNum,
			BlobSHA256:  outSHA,
			ContentType: contentType,
			SizeBytes:   outSize,
			CreatedAt:   a.now(),
		}}
	}

	_ = a.sendJSON(parentCtx, protocol.WorkerClientMsg{
		Type:       "task_complete",
		TaskID:     task.TaskID,
		LeaseGen:   task.LeaseGeneration,
		LeaseToken: task.LeaseToken,
		Completion: &completion,
		Timestamp:  a.now(),
	})
}

func (a *WorkerAgent) executeFinalizeTask(
	parentCtx, taskCtx context.Context,
	rt *runningTask,
	task protocol.Task,
	job protocol.Job,
	slices []protocol.SampleContribution,
	sandboxDir, blendPath, outputDir string,
	caps protocol.NodeCapabilities,
	allowAutoexec bool,
) {
	sliceInputs := make([]protocol.FinalizeSliceInput, 0, len(slices))
	sliceDir := filepath.Join(sandboxDir, "slices")
	if err := os.MkdirAll(sliceDir, 0o755); err != nil {
		a.reportTaskFailure(parentCtx, rt, protocol.ErrClassTransient, err.Error(), 0, false)
		return
	}
	for i, s := range slices {
		dst := filepath.Join(sliceDir, fmt.Sprintf("slice_%04d_s%d_%d.exr", i, s.SampleStart, s.SampleCount))
		if err := a.fetchBlobToFile(taskCtx, s.EXRBlobSHA256, dst); err != nil {
			a.handleTaskError(parentCtx, rt, err)
			return
		}
		sliceInputs = append(sliceInputs, protocol.FinalizeSliceInput{
			EXRPath:     dst,
			SampleStart: s.SampleStart,
			SampleCount: s.SampleCount,
			WorkerID:    s.WorkerID,
		})
	}

	finSpec := protocol.FinalizeExecSpec{
		Job:           job,
		Task:          task,
		SandboxDir:    sandboxDir,
		BlendPath:     blendPath,
		OutputDir:     outputDir,
		BlenderBinary: selectBlenderBinary(caps, job.BlenderVersion),
		Slices:        sliceInputs,
		DenoisePolicy: job.Spec.DenoisePolicy,
		OutputFormat:  job.Spec.OutputFormat,
		AllowAutoexec: allowAutoexec,
	}

	finRes, err := a.cfg.Executor.RunFinalize(taskCtx, finSpec)
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}

	finalPath := finRes.FinalOutputPath
	if finalPath == "" {
		finalPath = finRes.MergedEXRPath
	}
	outSHA, outSize, err := a.uploadFileToManagerCAS(taskCtx, finalPath)
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}

	frameNum := task.FrameNum
	completion := protocol.TaskCompletion{
		OutputBlobSHA256: outSHA,
		DurationMS:       finRes.DurationMS,
		Artifacts: []protocol.Artifact{{
			ArtifactID:  fmt.Sprintf("final_%s_g%d", task.TaskID, task.LeaseGeneration),
			JobID:       job.JobID,
			Kind:        protocol.ArtifactFinalOutput,
			Name:        filepath.Base(finalPath),
			FrameNum:    &frameNum,
			BlobSHA256:  outSHA,
			ContentType: guessContentType(finalPath),
			SizeBytes:   outSize,
			CreatedAt:   a.now(),
		}},
	}
	_ = a.sendJSON(parentCtx, protocol.WorkerClientMsg{
		Type:       "task_complete",
		TaskID:     task.TaskID,
		LeaseGen:   task.LeaseGeneration,
		LeaseToken: task.LeaseToken,
		Completion: &completion,
		Timestamp:  a.now(),
	})
}

func (a *WorkerAgent) handleTaskError(parentCtx context.Context, rt *runningTask, err error) {
	if yi := rt.yieldReason.Load(); yi != nil {
		a.reportTaskFailure(parentCtx, rt, yi.class, yi.detail, 0, yi.noStrike)
		return
	}
	var te *TaskExecError
	if errors.As(err, &te) {
		a.reportTaskFailure(parentCtx, rt, te.Class, te.Detail, te.ObservedVRAMMB, te.NoStrike)
		return
	}
	if errors.Is(err, context.Canceled) {
		a.reportTaskFailure(parentCtx, rt, protocol.ErrClassCanceled, err.Error(), 0, true)
		return
	}
	a.reportTaskFailure(parentCtx, rt, protocol.ErrClassTransient, err.Error(), 0, false)
}

func (a *WorkerAgent) reportTaskFailure(
	ctx context.Context,
	rt *runningTask,
	cls protocol.ErrorClass,
	detail string,
	obsVRAM int64,
	noStrike bool,
) {
	_ = a.sendJSON(ctx, protocol.WorkerClientMsg{
		Type:       "task_failed",
		TaskID:     rt.taskID,
		LeaseGen:   rt.leaseGen,
		LeaseToken: rt.leaseToken,
		Failure: &protocol.TaskFailure{
			ErrorClass:     cls,
			ErrorDetail:    detail,
			ObservedVRAMMB: obsVRAM,
			NoStrike:       noStrike,
		},
		Timestamp: a.now(),
	})
}

func (a *WorkerAgent) cancelTask(taskID string, cls protocol.ErrorClass, noStrike bool, detail string) {
	a.mu.Lock()
	rt := a.activeTasks[taskID]
	a.mu.Unlock()
	if rt != nil {
		rt.yieldReason.Store(&yieldInfo{class: cls, noStrike: noStrike, detail: detail})
		rt.cancel()
	}
}

func (a *WorkerAgent) yieldAllActiveTasks(cls protocol.ErrorClass, noStrike bool, detail string) {
	a.mu.Lock()
	tasks := make([]*runningTask, 0, len(a.activeTasks))
	for _, rt := range a.activeTasks {
		tasks = append(tasks, rt)
	}
	a.mu.Unlock()
	for _, rt := range tasks {
		rt.yieldReason.Store(&yieldInfo{class: cls, noStrike: noStrike, detail: detail})
		rt.cancel()
	}
}

func (a *WorkerAgent) startWarmSession(parentCtx context.Context, sess protocol.WarmSession, job *protocol.Job) {
	a.stopWarmSession(parentCtx, "replaced by new session")

	sessCtx, cancel := context.WithCancel(parentCtx)
	sandboxDir := filepath.Join(a.cacheDir, "sandboxes", "session_"+sanitizeFileToken(sess.SessionID))
	if err := os.MkdirAll(sandboxDir, 0o755); err != nil {
		cancel()
		a.sendSessionEvent(parentCtx, sess.SessionID, "error", protocol.SessionClosed, sess.Epoch, sess.LatestRev, err.Error())
		return
	}

	blendPath := ""
	if job != nil && job.Spec.Manifest != nil {
		var err error
		blendPath, err = a.materializeManifest(sessCtx, *job.Spec.Manifest, sandboxDir)
		if err != nil {
			cancel()
			_ = os.RemoveAll(sandboxDir)
			a.sendSessionEvent(parentCtx, sess.SessionID, "error", protocol.SessionClosed, sess.Epoch, sess.LatestRev, err.Error())
			return
		}
	} else if sess.ManifestHash != "" && protocol.IsValidSHA256Hex(sess.ManifestHash) {
		if manifest, err := a.fetchManifestBlob(sessCtx, sess.ManifestHash); err == nil {
			blendPath, _ = a.materializeManifest(sessCtx, manifest, sandboxDir)
		}
	}

	a.mu.Lock()
	caps := a.caps
	a.mu.Unlock()
	polCfg := a.policy.Config()

	handle, err := a.cfg.Executor.StartWarmSession(sessCtx, protocol.WarmSessionStartSpec{
		Session:       sess,
		SandboxDir:    sandboxDir,
		BlendPath:     blendPath,
		BlenderBinary: selectBlenderBinary(caps, sess.BlenderVersion),
		DeviceBackend: primaryBackend(caps),
		GPUUUIDs:      polCfg.EnabledGPUUUIDs,
		ResolutionX:   640,
		ResolutionY:   360,
		AllowAutoexec: false,
	})
	if err != nil {
		cancel()
		_ = os.RemoveAll(sandboxDir)
		a.sendSessionEvent(parentCtx, sess.SessionID, "error", protocol.SessionClosed, sess.Epoch, sess.LatestRev, err.Error())
		return
	}

	active := &activeWarmSession{
		session:    sess,
		handle:     handle,
		sandboxDir: sandboxDir,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	a.mu.Lock()
	a.activeSession = active
	a.mu.Unlock()

	a.sendSessionEvent(parentCtx, sess.SessionID, "state_changed", protocol.SessionWarm, sess.Epoch, sess.LatestRev, "warm session ready")

	// Stream 36-byte RFVF binary frames from WarmSessionHandle directly to Manager WS.
	go func() {
		defer close(active.done)
		for frame := range handle.Frames() {
			if err := a.sendBinary(sessCtx, frame); err != nil {
				return
			}
		}
	}()
}

func (a *WorkerAgent) forwardSessionDiff(ctx context.Context, diff protocol.SessionDiff) {
	a.mu.Lock()
	active := a.activeSession
	a.mu.Unlock()
	if active == nil {
		return
	}
	if err := active.handle.SendDiff(ctx, diff); err != nil {
		a.sendSessionEvent(ctx, diff.SessionID, "error", protocol.SessionWarm, diff.Epoch, diff.Rev, err.Error())
		return
	}
	a.sendSessionEvent(ctx, diff.SessionID, "ack_rev", protocol.SessionRendering, diff.Epoch, diff.Rev, "")
}

func (a *WorkerAgent) resyncWarmSession(ctx context.Context, sess protocol.WarmSession, job *protocol.Job) {
	a.sendSessionEvent(ctx, sess.SessionID, "resync_started", protocol.SessionResyncing, sess.Epoch, sess.LatestRev, "resyncing snapshot")
	a.startWarmSession(ctx, sess, job)
	a.sendSessionEvent(ctx, sess.SessionID, "resync_done", protocol.SessionWarm, sess.Epoch, sess.LatestRev, "resync complete")
}

func (a *WorkerAgent) stopWarmSession(ctx context.Context, reason string) {
	a.mu.Lock()
	active := a.activeSession
	a.activeSession = nil
	a.mu.Unlock()
	if active == nil {
		return
	}
	active.cancel()
	_ = active.handle.Close()
	<-active.done
	_ = os.RemoveAll(active.sandboxDir)
	a.sendSessionEvent(ctx, active.session.SessionID, "closed", protocol.SessionClosed, active.session.Epoch, active.session.LatestRev, reason)
}

func (a *WorkerAgent) stopAllWork() {
	a.yieldAllActiveTasks(protocol.ErrClassCanceled, true, "worker shutting down")
	a.stopWarmSession(context.Background(), "worker shutting down")
}

func (a *WorkerAgent) sendSessionEvent(
	ctx context.Context,
	sessionID, evType string,
	state protocol.SessionState,
	epoch, rev uint64,
	msg string,
) {
	_ = a.sendJSON(ctx, protocol.WorkerClientMsg{
		Type: "session_event",
		SessionEvent: &protocol.SessionEvent{
			SessionID: sessionID,
			Type:      evType,
			State:     state,
			Epoch:     epoch,
			Rev:       rev,
			Message:   msg,
			Timestamp: a.now(),
		},
		Timestamp: a.now(),
	})
}

func (a *WorkerAgent) buildHeartbeat(ctx context.Context) (protocol.WorkerHeartbeat, PolicyDecision) {
	a.mu.Lock()
	probedOK := a.probedOK
	activeTasks := len(a.activeTasks)
	activeSessionID := ""
	if a.activeSession != nil {
		activeSessionID = a.activeSession.session.SessionID
	}
	caps := a.caps
	a.mu.Unlock()

	uma := a.readUMAPressure(ctx)
	idleSec := a.readIdleSeconds(ctx)
	onBatt := a.readOnBattery(ctx)

	snap := PolicySnapshot{
		Now:         a.now(),
		ProbedOK:    probedOK,
		ActiveTasks: activeTasks,
		IdleSeconds: idleSec,
		OnBattery:   onBatt,
		UMAPressure: uma,
		GPUDevices:  caps.GPUDevices,
	}
	decision := a.policy.Evaluate(snap)

	a.mu.Lock()
	a.lastStatus = decision.Status
	a.mu.Unlock()

	polCfg := a.policy.Config()
	hb := protocol.WorkerHeartbeat{
		Status:            decision.Status,
		GPUDevices:        caps.GPUDevices,
		AdmissionBudgetMB: caps.AdmissionBudgetMB,
		UMAPressureLevel:  string(uma),
		ActiveTasks:       activeTasks,
		ActiveSessionID:   activeSessionID,
		LocalOverrideMode: polCfg.LocalOverrideMode,
		OnBattery:         onBatt,
		IdleSeconds:       idleSec,
		Timestamp:         a.now(),
	}
	return hb, decision
}

func (a *WorkerAgent) sendJSON(ctx context.Context, msg protocol.WorkerClientMsg) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	a.mu.Lock()
	conn := a.wsConn
	a.mu.Unlock()
	if conn == nil {
		return errors.New("worker websocket not connected")
	}
	a.wsWriteMu.Lock()
	defer a.wsWriteMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, raw)
}

func (a *WorkerAgent) sendBinary(ctx context.Context, payload []byte) error {
	a.mu.Lock()
	conn := a.wsConn
	a.mu.Unlock()
	if conn == nil {
		return errors.New("worker websocket not connected")
	}
	a.wsWriteMu.Lock()
	defer a.wsWriteMu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageBinary, payload)
}

// --- CAS download / sandbox materialization / upload helpers ---

func (a *WorkerAgent) fetchManifestBlob(ctx context.Context, sha string) (protocol.Manifest, error) {
	tmp := filepath.Join(a.cacheDir, "blobs", sha)
	if err := a.ensureLocalBlob(ctx, sha); err != nil {
		return protocol.Manifest{}, err
	}
	raw, err := os.ReadFile(tmp)
	if err != nil {
		return protocol.Manifest{}, err
	}
	var m protocol.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return protocol.Manifest{}, err
	}
	return m, nil
}

func (a *WorkerAgent) materializeManifest(ctx context.Context, manifest protocol.Manifest, sandboxDir string) (string, error) {
	if err := protocol.ValidateManifest(manifest); err != nil {
		return "", &TaskExecError{Class: protocol.ErrClassFatal, Detail: err.Error(), Cause: err}
	}

	polCfg := a.policy.Config()
	if a.cfg.BlobStore != nil {
		hashes := make([]string, 0, len(manifest.Entries))
		for _, e := range manifest.Entries {
			hashes = append(hashes, e.SHA256)
		}
		missing, _, err := a.cfg.BlobStore.CheckMissing(ctx, hashes)
		if err != nil {
			return "", err
		}
		for _, sha := range missing {
			if err := a.pullBlobIntoStore(ctx, sha); err != nil {
				return "", err
			}
		}
		return a.cfg.BlobStore.MaterializeSandbox(ctx, manifest, sandboxDir, polCfg.SharedMounts)
	}

	// Built-in local disk CAS cache + safe sandbox materialization.
	for _, entry := range manifest.Entries {
		vp, err := protocol.SanitizeVirtualPath(entry.VirtualPath)
		if err != nil {
			return "", &TaskExecError{Class: protocol.ErrClassFatal, Detail: err.Error(), Cause: err}
		}
		dst := filepath.Join(sandboxDir, filepath.FromSlash(vp))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		// Check shared mount hint first before downloading over network.
		if entry.SharedHint != "" {
			if sharedPath, ok := resolveSharedMount(polCfg.SharedMounts, entry.SharedHint); ok {
				if err := linkOrCopyFile(sharedPath, dst); err == nil {
					continue
				}
			}
		}
		if err := a.ensureLocalBlob(ctx, entry.SHA256); err != nil {
			return "", err
		}
		src := filepath.Join(a.cacheDir, "blobs", entry.SHA256)
		if err := linkOrCopyFile(src, dst); err != nil {
			return "", err
		}
	}

	mainClean, err := protocol.SanitizeVirtualPath(manifest.MainBlendPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(sandboxDir, filepath.FromSlash(mainClean)), nil
}

func (a *WorkerAgent) pullBlobIntoStore(ctx context.Context, sha string) error {
	body, codec, err := a.openManagerBlobHTTP(ctx, sha)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	_, err = a.cfg.BlobStore.PutStream(ctx, sha, -1, codec, body)
	return err
}

func (a *WorkerAgent) ensureLocalBlob(ctx context.Context, sha string) error {
	if !protocol.IsValidSHA256Hex(sha) {
		return fmt.Errorf("%w: %q", protocol.ErrInvalidRequest, sha)
	}
	finalPath := filepath.Join(a.cacheDir, "blobs", sha)
	if _, err := os.Stat(finalPath); err == nil {
		return nil
	}
	return a.fetchBlobToFile(ctx, sha, finalPath)
}

func (a *WorkerAgent) fetchBlobToFile(ctx context.Context, sha, dstPath string) error {
	body, codec, err := a.openManagerBlobHTTP(ctx, sha)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()

	var reader io.Reader = body
	if codec == protocol.CodecZstd {
		dec, zerr := zstd.NewReader(body)
		if zerr != nil {
			return zerr
		}
		defer dec.Close()
		reader = dec
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".blob-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), reader); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != sha {
		return fmt.Errorf("%w: expected %s got %s", protocol.ErrChecksumMismatch, sha, got)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (a *WorkerAgent) openManagerBlobHTTP(ctx context.Context, sha string) (io.ReadCloser, protocol.Codec, error) {
	u := strings.TrimRight(a.cfg.ManagerURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if a.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.BearerToken)
	}
	req.Header.Set("Accept-Encoding", "zstd")

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, "", fmt.Errorf("fetch CAS blob %s: HTTP %d", sha, resp.StatusCode)
	}
	codec := protocol.CodecIdentity
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "zstd") {
		codec = protocol.CodecZstd
	}
	return resp.Body, codec, nil
}

func (a *WorkerAgent) uploadFileToManagerCAS(ctx context.Context, filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	_ = f.Close()
	if err != nil {
		return "", 0, err
	}
	sha := hex.EncodeToString(h.Sum(nil))

	// Compress with Zstd (single-threaded encoder for low memory footprint).
	src, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = src.Close() }()

	var comp bytes.Buffer
	zw, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return "", 0, err
	}
	if _, err := io.Copy(zw, src); err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}

	u := strings.TrimRight(a.cfg.ManagerURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(comp.Bytes()))
	if err != nil {
		return "", 0, err
	}
	if a.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.BearerToken)
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", guessContentType(filePath))
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", size))

	resp, err := a.client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", 0, fmt.Errorf("upload CAS blob %s: HTTP %d: %s", sha, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return sha, size, nil
}

func (a *WorkerAgent) now() time.Time {
	if a.cfg.NowFunc != nil {
		return a.cfg.NowFunc()
	}
	return time.Now().UTC()
}

func (a *WorkerAgent) readIdleSeconds(ctx context.Context) int {
	if a.cfg.IdleSecondsFunc != nil {
		return a.cfg.IdleSecondsFunc(ctx)
	}
	return ReadUserIdleSeconds(ctx)
}

func (a *WorkerAgent) readOnBattery(ctx context.Context) bool {
	if a.cfg.OnBatteryFunc != nil {
		return a.cfg.OnBatteryFunc(ctx)
	}
	return IsOnBattery(ctx)
}

func (a *WorkerAgent) readUMAPressure(ctx context.Context) UMAPressure {
	if a.cfg.UMAPressureFunc != nil {
		return a.cfg.UMAPressureFunc(ctx)
	}
	return ReadUMAPressure(ctx)
}

func buildWSURL(baseURL, path string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported manager URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}

func primaryBackend(caps protocol.NodeCapabilities) string {
	for _, g := range caps.GPUDevices {
		if g.Enabled && g.Backend != "" {
			return g.Backend
		}
	}
	return "CPU"
}

func selectBlenderBinary(caps protocol.NodeCapabilities, requestedVersion string) string {
	for _, rt := range caps.BlenderRuntimes {
		if rt.BlockedReason != "" {
			continue
		}
		if requestedVersion != "" && strings.HasPrefix(rt.Version, requestedVersion) && rt.BinaryPath != "" {
			return rt.BinaryPath
		}
	}
	for _, rt := range caps.BlenderRuntimes {
		if rt.BlockedReason == "" && rt.BinaryPath != "" {
			return rt.BinaryPath
		}
	}
	return ""
}

func resolveSharedMount(mounts map[string]string, hint string) (string, bool) {
	if len(mounts) == 0 || hint == "" {
		return "", false
	}
	prefix, rel, ok := strings.Cut(hint, ":")
	if !ok {
		return "", false
	}
	base, exists := mounts[prefix]
	if !exists || base == "" {
		return "", false
	}
	cleanRel, err := protocol.SanitizeVirtualPath(strings.TrimLeft(rel, "/"))
	if err != nil {
		return "", false
	}
	candidate := filepath.Join(base, filepath.FromSlash(cleanRel))
	if _, err := os.Stat(candidate); err == nil {
		return candidate, true
	}
	return "", false
}

func linkOrCopyFile(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "item"
	}
	return b.String()
}

func guessContentType(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".exr":
		return "image/x-exr"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}
