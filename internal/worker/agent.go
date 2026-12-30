// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/auth"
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
	LeaseRenewInterval time.Duration // Default 15s, independent of device telemetry.
	AdminPublicKeys    []ed25519.PublicKey
	AdminKeyExpiries   []int64               // Optional unix-nano expiry parallel to AdminPublicKeys (0 = no expiry).
	OnConnected        func(context.Context) // Optional hook invoked after hello_ack registration on each connection.
	WarmCodec          string                // RFVF codec, defaults to WEBP_SDR8.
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
	cancel      context.CancelCauseFunc
	done        chan struct{}
	stopping    atomic.Bool
	yieldReason atomic.Pointer[yieldInfo]
}

type yieldInfo struct {
	class    protocol.ErrorClass
	noStrike bool
	detail   string
}

type trustedAdminKey struct {
	pub       ed25519.PublicKey
	expiresAt time.Time // zero = no expiry
}

// WorkerAgent connects to Manager over WebSocket (/api/v1/ws/worker), executes
// capability probing before advertising ready, runs leased render/finalize tasks,
// honors owner-first local policies, and hosts warm live-viewport sessions.
type WorkerAgent struct {
	cfg       WorkerAgentConfig
	client    *http.Client
	casClient *http.Client
	policy    *LocalPolicyEngine
	telemetry *TelemetryCollector
	cacheDir  string

	mu               sync.Mutex
	adminKeys        []trustedAdminKey
	measuredFreeVRAM map[string]int64
	connHelloAcked   atomic.Bool
	execWG           sync.WaitGroup
	wsConn           *websocket.Conn
	wsWriteMu        sync.Mutex
	probedOK         bool
	caps             protocol.NodeCapabilities
	probedGPUs       []protocol.GPUDeviceInfo
	activeTasks      map[string]*runningTask
	activeSession    *activeWarmSession
	sessionMu        sync.Mutex // serialize replacement while the old pump drains
	lastStatus       protocol.WorkerStatus
}

// NewWorkerAgent creates a WorkerAgent with safe defaults.
func NewWorkerAgent(cfg WorkerAgentConfig) (*WorkerAgent, error) {
	if cfg.Executor == nil {
		return nil, errors.New("worker agent requires non-nil Executor")
	}
	if cfg.ManagerURL == "" {
		return nil, errors.New("worker agent requires ManagerURL")
	}
	if cfg.LeaseRenewInterval <= 0 {
		cfg.LeaseRenewInterval = 15 * time.Second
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
		if ex, ok := cfg.Executor.(*SubprocessBlenderExecutor); ok {
			tel = ex.telemetry
		} else {
			tel = NewTelemetryCollector(TelemetryConfig{})
		}
	}
	cacheDir := cfg.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "rayflock-worker-cache")
	}
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cacheDir, "blobs"), 0o755); err != nil {
		return nil, fmt.Errorf("create worker cache dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cacheDir, "sandboxes"), 0o755); err != nil {
		return nil, fmt.Errorf("create worker sandbox dir: %w", err)
	}

	cfg.AdminPublicKeys = copyAdminKeys(cfg.AdminPublicKeys)
	initialKeys := buildTrustedAdminKeys(cfg.AdminPublicKeys, cfg.AdminKeyExpiries)
	return &WorkerAgent{
		cfg:              cfg,
		client:           client,
		casClient:        newCASClient(client),
		adminKeys:        initialKeys,
		measuredFreeVRAM: make(map[string]int64),
		policy:           policy,
		telemetry:        tel,
		cacheDir:         cacheDir,
		activeTasks:      make(map[string]*runningTask),
		lastStatus:       protocol.WorkerDetected,
	}, nil
}

// Preserve caller TLS, authentication and proxy settings, but never apply a
// control request's wall-clock timeout to a streaming CAS body.
func newCASClient(control *http.Client) *http.Client {
	client := *control
	client.Timeout = 0
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if base, ok := transport.(*http.Transport); ok {
		tr := base.Clone()
		if tr.DialContext == nil {
			tr.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		}
		if tr.ResponseHeaderTimeout == 0 {
			tr.ResponseHeaderTimeout = 60 * time.Second
		}
		client.Transport = tr
	}
	return &client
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

// Capabilities returns the worker's current probed capabilities after applying local policy.
func (a *WorkerAgent) Capabilities() protocol.NodeCapabilities {
	return a.currentCapabilities(a.policy.Config())
}

// Run probes the node, connects to Manager /api/v1/ws/worker, and runs until ctx is canceled.
func (a *WorkerAgent) Run(ctx context.Context) error {
	defer a.stopAllWork()
	// Mandatory pre-ready capability probe: if Probe fails, worker stays `detected`!
	a.runProbe(ctx)

	backoff := a.cfg.ReconnectBackoff
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		err := a.runSessionOnce(ctx)
		if ctx.Err() != nil {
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

type freeVRAMReporter interface {
	MeasuredFreeVRAM() map[string]int64
}

func (a *WorkerAgent) runProbe(ctx context.Context) {
	caps, err := a.cfg.Executor.Probe(withLaunchOptions(ctx, launchOptions{policy: a.policy.Config()}))
	if caps.WorkerID == "" {
		caps.WorkerID = a.cfg.WorkerID
	}
	verified := err == nil &&
		!caps.Verified.SoftwareRasterizer &&
		(caps.Verified.CyclesVerified || caps.Verified.EEVEEVerified)

	var probeMeasured map[string]int64
	if rep, ok := a.cfg.Executor.(freeVRAMReporter); ok {
		probeMeasured = rep.MeasuredFreeVRAM()
	}

	a.mu.Lock()
	a.caps = caps
	a.probedGPUs = caps.GPUDevices
	if a.measuredFreeVRAM == nil {
		a.measuredFreeVRAM = make(map[string]int64)
	}
	if len(probeMeasured) > 0 {
		maps.Copy(a.measuredFreeVRAM, probeMeasured)
	} else if !caps.UnifiedMemory && caps.AdmissionBudgetMB == 0 {
		for _, g := range caps.GPUDevices {
			if g.Enabled && g.UUID != "" && g.TotalVRAMMB > 0 && g.FreeVRAMMB == 0 {
				a.measuredFreeVRAM[g.UUID] = 0
			}
		}
	}
	a.recalculateBudgetLocked(a.policy.Config())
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
	conn.SetReadLimit(int64(protocol.RFVTHeaderSize + protocol.MaxFramePayloadBytes))

	a.mu.Lock()
	a.wsConn = conn
	a.connHelloAcked.Store(false)
	a.mu.Unlock()
	capsCopy := a.currentCapabilities(a.policy.Config())

	defer func() {
		a.mu.Lock()
		if a.wsConn == conn {
			a.wsConn = nil
			// Delivered keys are scoped to this Manager connection.
			a.adminKeys = buildTrustedAdminKeys(a.cfg.AdminPublicKeys, a.cfg.AdminKeyExpiries)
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

	// Device queries must never delay per-task renewal or owner activity checks.
	go func() {
		defer loops.Done()
		t := time.NewTicker(a.cfg.HeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				a.refreshTelemetry(connCtx)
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
	// Drain before reconnecting so old generations cannot write to a new WS.
	a.stopAllWork()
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
		var msg struct {
			protocol.WorkerServerMsg
			Codec     json.RawMessage `json:"codec"`
			SessionID string          `json:"session_id"`
			Epoch     uint64          `json:"epoch"`
			Rev       uint64          `json:"rev"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.Type == "session_cancel" && msg.Session == nil && msg.Diff == nil && (msg.Rev != 0 || msg.Epoch != 0 || msg.SessionID != "") {
			msg.Diff = &protocol.SessionDiff{SessionID: msg.SessionID, Epoch: msg.Epoch, Rev: msg.Rev}
		}
		if msg.SessionCodec == "" && (msg.Type == "start_session" || msg.Type == "session_resync") {
			msg.SessionCodec = sessionCodec(data, msg.Codec)
		}
		a.handleServerMessage(ctx, msg.WorkerServerMsg)
	}
}

func (a *WorkerAgent) handleServerMessage(ctx context.Context, msg protocol.WorkerServerMsg) {
	switch msg.Type {
	case "ping":
		_ = a.sendJSON(ctx, protocol.WorkerClientMsg{
			Type:      "pong",
			Timestamp: a.now(),
		})
	case "hello_ack", "policy_update":
		// A hello replaces the previous connection's trust set, including
		// when the Manager omits an empty list. Policy deltas may omit keys.
		if msg.Type == "hello_ack" || msg.AdminPublicKeys != nil {
			keys := buildTrustedAdminKeys(msg.AdminPublicKeys, msg.AdminKeyExpiries)
			a.mu.Lock()
			a.adminKeys = keys
			a.mu.Unlock()
		}
		if msg.Type == "hello_ack" && a.cfg.OnConnected != nil && a.connHelloAcked.CompareAndSwap(false, true) {
			cb := a.cfg.OnConnected
			a.execWG.Go(func() { cb(ctx) })
		}
		if msg.Policy != nil {
			a.applyPolicy(*msg.Policy)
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
			a.assignTask(ctx, *msg.Task, *msg.Job, msg.Slices)
		}
	case "cancel_task", "session_cancel":
		if !a.cancelSessionRevision(msg) && msg.Type == "cancel_task" && msg.CancelTaskID != "" {
			a.cancelTask(msg.CancelTaskID, protocol.ErrClassCanceled, true, "canceled by manager")
		}
	case "start_session", "session_resync":
		if msg.Session != nil {
			a.startWarmSession(ctx, msg)
		}
	case "session_diff":
		if msg.Diff != nil {
			a.forwardSessionDiff(*msg.Diff)
		}
	case "stop_session":
		a.stopWarmSession(msg.Session)
	}
}

// Register synchronously so a following cancel cannot overtake its assignment.
func (a *WorkerAgent) assignTask(parent context.Context, task protocol.Task, job protocol.Job, contributions []protocol.SampleContribution) {
	ctx, cancel := context.WithCancelCause(parent)
	rt := &runningTask{taskID: task.TaskID, leaseGen: task.LeaseGeneration, leaseToken: task.LeaseToken, cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	if old := a.activeTasks[task.TaskID]; old != nil {
		if old.leaseGen >= rt.leaseGen {
			a.mu.Unlock()
			cancel(nil)
			return
		}
		old.stopping.Store(true)
		old.cancel(nil)
	}
	a.activeTasks[rt.taskID] = rt
	a.mu.Unlock()
	a.execWG.Go(func() {
		defer close(rt.done)
		defer func() {
			cancel(nil)
			a.clearActiveTask(rt)
		}()
		a.executeAssignedTask(parent, ctx, rt, task, job, contributions)
	})
	a.execWG.Go(func() {
		ticker := time.NewTicker(a.cfg.LeaseRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				hb, _ := a.buildHeartbeat(ctx)
				if ctx.Err() != nil {
					return
				}
				if err := a.sendJSON(parent, protocol.WorkerClientMsg{
					Type: "heartbeat", TaskID: task.TaskID, LeaseGen: task.LeaseGeneration,
					LeaseToken: task.LeaseToken, Heartbeat: &hb, Timestamp: a.now(),
				}); err != nil {
					cancel(err)
					return
				}
			}
		}
	})
}

func (a *WorkerAgent) executeAssignedTask(
	parentCtx, taskCtx context.Context,
	rt *runningTask,
	task protocol.Task,
	job protocol.Job,
	contributions []protocol.SampleContribution,
) {
	// Never overlap batch Blender execution with an active or draining live session.
	if err := a.waitOrYieldForLiveSession(taskCtx); err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}

	// Gate task admission against probe readiness and local owner policy.
	_, decision := a.buildHeartbeat(parentCtx)
	if !decision.CanAcceptTasks {
		a.clearActiveTask(rt)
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

	sandboxDir, err := os.MkdirTemp(filepath.Join(a.cacheDir, "sandboxes"), "task_"+sanitizeFileToken(task.TaskID)+"_*")
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}
	defer func() { _ = os.RemoveAll(sandboxDir) }()
	blendPath, env, err := a.prepareScene(taskCtx, &job, sandboxDir)
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}
	outputDir, err := os.MkdirTemp(sandboxDir, "out-*")
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}
	polCfg := a.policy.Config()
	caps := a.currentCapabilities(polCfg)
	if job.Engine == protocol.EngineEEVEE && task.Kind != protocol.TaskFinalizeMerge && !caps.Verified.EEVEEVerified {
		a.reportTaskFailure(parentCtx, rt, protocol.ErrClassUserYield, "EEVEE GPU disabled or unavailable", 0, true)
		return
	}
	taskCtx = a.withSceneOptions(taskCtx, env, job)
	if task.Kind == protocol.TaskFinalizeMerge {
		a.executeFinalizeTask(parentCtx, taskCtx, rt, task, job, contributions, sandboxDir, blendPath, outputDir, caps)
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
		GPUUUIDs:       selectedUUIDs(caps, backend),
		EnvOverrides:   env,
		CPUThreadLimit: polCfg.CPUThreadLimit,
		AllowAutoexec:  a.autoexecAllowed(job),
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

	completion := protocol.TaskCompletion{PeakVRAMMB: res.PeakVRAMMB, DurationMS: res.DurationMS}
	if task.Kind != protocol.TaskScoutFrame {
		var auxiliary []string
		if task.Kind == protocol.TaskRenderFrame {
			auxiliary = res.FileOutputPaths
		}
		err := a.uploadOutputs(taskCtx, task, job.JobID, outputDir, res.OutputPath, auxiliary, &completion)
		if err != nil {
			a.handleTaskError(parentCtx, rt, err)
			return
		}
		completion.SamplesPerSec = res.SamplesPerSec
	}
	if task.Kind == protocol.TaskRenderSampleRange {
		completion.Contributions = []protocol.SampleContribution{{
			ContribID:       fmt.Sprintf("%s-g%d", task.TaskID, task.LeaseGeneration),
			JobID:           job.JobID,
			FrameNum:        task.FrameNum,
			SampleStart:     task.SampleStart,
			SampleCount:     task.SampleCount,
			TaskID:          task.TaskID,
			LeaseGeneration: task.LeaseGeneration,
			WorkerID:        a.cfg.WorkerID,
			EXRBlobSHA256:   completion.OutputBlobSHA256,
			Passes:          res.Passes,
			CreatedAt:       a.now(),
		}}
	}
	if taskCtx.Err() != nil {
		a.handleTaskError(parentCtx, rt, taskCtx.Err())
		return
	}
	a.clearActiveTask(rt)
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
	contributions []protocol.SampleContribution,
	sandboxDir, blendPath, outputDir string,
	caps protocol.NodeCapabilities,
) {
	sliceInputs := make([]protocol.FinalizeSliceInput, 0, len(contributions))
	sliceDir := filepath.Join(sandboxDir, "contributions")
	if err := os.MkdirAll(sliceDir, 0o755); err != nil {
		a.reportTaskFailure(parentCtx, rt, protocol.ErrClassTransient, err.Error(), 0, false)
		return
	}
	for i, s := range contributions {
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
		AllowAutoexec: a.autoexecAllowed(job),
	}

	finRes, err := a.cfg.Executor.RunFinalize(taskCtx, finSpec)
	if err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}

	finalPath := finRes.FinalOutputPath
	if finalPath == "" && job.FinalizerProfile == protocol.FinalizerLinearMaster {
		finalPath = finRes.MergedEXRPath
	}
	completion := protocol.TaskCompletion{DurationMS: finRes.DurationMS}
	if err := a.uploadOutputs(taskCtx, task, job.JobID, outputDir, finalPath, finRes.FileOutputPaths, &completion); err != nil {
		a.handleTaskError(parentCtx, rt, err)
		return
	}
	if taskCtx.Err() != nil {
		a.handleTaskError(parentCtx, rt, taskCtx.Err())
		return
	}
	a.clearActiveTask(rt)
	_ = a.sendJSON(parentCtx, protocol.WorkerClientMsg{
		Type:       "task_complete",
		TaskID:     task.TaskID,
		LeaseGen:   task.LeaseGeneration,
		LeaseToken: task.LeaseToken,
		Completion: &completion,
		Timestamp:  a.now(),
	})
}

// The frozen protocol and store support FRAME_OUTPUT for rendered files and
// FINAL_OUTPUT for replay files. The scheduler selects the first frame or last
// final, so retain the primary's name, hash and position even on collisions.
func (a *WorkerAgent) uploadOutputs(ctx context.Context, task protocol.Task, jobID, dir, primary string, auxiliary []string, completion *protocol.TaskCompletion) error {
	mainIndex := 0
	if task.Kind == protocol.TaskFinalizeMerge {
		mainIndex = len(auxiliary)
	}
	paths := slices.Insert(slices.Clone(auxiliary), mainIndex, primary)
	names := map[string]bool{filepath.Base(primary): true}
	for _, path := range paths {
		if err := verifyOutput(path, dir); err != nil {
			return err
		}
	}
	for i, path := range paths {
		art, err := a.uploadArtifact(ctx, task, jobID, path, i)
		if err != nil {
			return err
		}
		if i == mainIndex {
			completion.OutputBlobSHA256 = art.BlobSHA256
		} else {
			for names[art.Name] {
				art.Name = fmt.Sprintf("file_%d_%s", i, art.Name)
			}
			names[art.Name] = true
		}
		completion.Artifacts = append(completion.Artifacts, art)
	}
	return nil
}

func (a *WorkerAgent) uploadArtifact(ctx context.Context, task protocol.Task, jobID, path string, index int) (protocol.Artifact, error) {
	kind := protocol.ArtifactFrameOutput
	switch task.Kind {
	case protocol.TaskRenderSampleRange:
		kind = protocol.ArtifactSliceEXR
	case protocol.TaskFinalizeMerge:
		kind = protocol.ArtifactFinalOutput
	}
	hash, size, err := a.uploadFileToManagerCAS(ctx, path)
	if err != nil {
		return protocol.Artifact{}, err
	}
	return protocol.Artifact{
		ArtifactID: fmt.Sprintf("art_%s_g%d_%d", task.TaskID, task.LeaseGeneration, index),
		JobID:      jobID, Kind: kind, Name: filepath.Base(path), FrameNum: &task.FrameNum,
		BlobSHA256: hash, ContentType: guessContentType(path), SizeBytes: size, CreatedAt: a.now(),
	}, nil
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

func (a *WorkerAgent) clearActiveTask(rt *runningTask) {
	rt.stopping.Store(true)
	a.mu.Lock()
	if a.activeTasks[rt.taskID] == rt {
		delete(a.activeTasks, rt.taskID)
	}
	a.mu.Unlock()
}

func (a *WorkerAgent) reportTaskFailure(
	ctx context.Context,
	rt *runningTask,
	cls protocol.ErrorClass,
	detail string,
	obsVRAM int64,
	noStrike bool,
) {
	a.clearActiveTask(rt)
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
		rt.stop(cls, noStrike, detail)
	}
}

func (a *WorkerAgent) yieldAllActiveTasks(cls protocol.ErrorClass, noStrike bool, detail string) {
	a.mu.Lock()
	if s := a.activeSession; s != nil {
		if cls == protocol.ErrClassUserYield {
			s.cancel(ErrImmediateYield)
		} else {
			s.cancel(nil)
		}
	}
	tasks := make([]*runningTask, 0, len(a.activeTasks))
	for _, rt := range a.activeTasks {
		tasks = append(tasks, rt)
	}
	a.mu.Unlock()
	for _, rt := range tasks {
		rt.stop(cls, noStrike, detail)
	}
}

func (rt *runningTask) stop(cls protocol.ErrorClass, noStrike bool, detail string) {
	rt.stopping.Store(true)
	if !rt.yieldReason.CompareAndSwap(nil, &yieldInfo{class: cls, noStrike: noStrike, detail: detail}) {
		return
	}
	if cls == protocol.ErrClassUserYield {
		rt.cancel(ErrImmediateYield)
	} else {
		rt.cancel(nil)
	}
}

func (a *WorkerAgent) stopAllWork() {
	a.yieldAllActiveTasks(protocol.ErrClassCanceled, true, "worker shutting down")
	a.execWG.Wait()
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
	// The tray can update the shared policy independently of Manager messages.
	polCfg := a.policy.Config()
	a.recalculateBudgetLocked(polCfg)
	caps := a.caps
	a.mu.Unlock()

	caps.GPUDevices = effectiveGPUs(caps.GPUDevices, polCfg)
	uma := a.readUMAPressure(ctx)
	idleSec := a.readIdleSeconds(ctx)
	onBatt := a.readOnBattery(ctx)

	policyTime := a.now()
	if a.cfg.NowFunc == nil {
		policyTime = policyTime.Local()
	}
	activeWork := activeTasks
	if activeSessionID != "" {
		activeWork++
	}
	snap := PolicySnapshot{
		Now:         policyTime,
		ProbedOK:    probedOK,
		ActiveTasks: activeWork,
		IdleSeconds: idleSec,
		OnBattery:   onBatt,
		UMAPressure: uma,
		GPUDevices:  caps.GPUDevices,
	}
	decision := a.policy.Evaluate(snap)

	a.mu.Lock()
	a.lastStatus = decision.Status
	a.mu.Unlock()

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

func effectiveGPUs(devices []protocol.GPUDeviceInfo, policy OwnerPolicyConfig) []protocol.GPUDeviceInfo {
	out := slices.Clone(devices)
	for i, g := range out {
		out[i].Enabled = g.Enabled && policy.allowsGPU(g.UUID)
	}
	return out
}

func (a *WorkerAgent) applyPolicy(policy protocol.WorkerPolicy) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.policy.ApplyManagerPolicy(policy)
	a.recalculateBudgetLocked(a.policy.Config())
}

func (a *WorkerAgent) waitOrYieldForLiveSession(ctx context.Context) error {
	for {
		a.mu.Lock()
		s := a.activeSession
		stopping := s != nil && s.stopping
		var done <-chan struct{}
		if s != nil {
			done = s.done
		}
		a.mu.Unlock()
		if s == nil {
			return nil
		}
		if !stopping {
			return &TaskExecError{
				Class:    protocol.ErrClassUserYield,
				Detail:   "worker busy with active live session",
				NoStrike: true,
			}
		}
		select {
		case <-done:
		case <-ctx.Done():
			return &TaskExecError{
				Class:    protocol.ErrClassCanceled,
				Detail:   "canceled while waiting for live session drain",
				NoStrike: true,
				Cause:    ctx.Err(),
			}
		}
	}
}

func (a *WorkerAgent) recalculateBudgetLocked(policy OwnerPolicyConfig) {
	a.caps.AdmissionBudgetMB = admissionBudget(a.caps, policy, a.measuredFreeVRAM)
}

func admissionBudget(caps protocol.NodeCapabilities, policy OwnerPolicyConfig, measuredFree map[string]int64) int64 {
	reserve := max(int64(0), policy.VRAMReservedUserMB)
	if caps.UnifiedMemory {
		return conservativeUMABudgetMB(caps.SystemRAMMB, reserve)
	}
	if len(caps.GPUDevices) == 0 {
		return max(0, caps.SystemRAMMB-reserve)
	}
	// VRAM is not pooled. Keep the probe's largest-device rule, bounded by
	// currently available memory when telemetry measured it (including explicit 0 MB).
	var best int64
	for _, gpu := range caps.GPUDevices {
		if gpu.Enabled && policy.allowsGPU(gpu.UUID) {
			available := max(int64(0), gpu.TotalVRAMMB-reserve)
			if measured, ok := measuredFree[gpu.UUID]; ok {
				available = min(available, max(int64(0), measured))
			} else if gpu.FreeVRAMMB > 0 {
				available = min(available, gpu.FreeVRAMMB)
			}
			best = max(best, available)
		}
	}
	return best
}

func (a *WorkerAgent) currentCapabilities(policy OwnerPolicyConfig) protocol.NodeCapabilities {
	a.mu.Lock()
	caps := a.caps
	measured := maps.Clone(a.measuredFreeVRAM)
	a.mu.Unlock()
	caps.GPUDevices = effectiveGPUs(caps.GPUDevices, policy)
	caps.AdmissionBudgetMB = admissionBudget(caps, policy, measured)
	if policy.EnabledGPUUUIDsSet && primaryBackend(caps) == "CPU" {
		caps.Verified.EEVEEVerified = false
	}
	return caps
}

func selectedUUIDs(caps protocol.NodeCapabilities, backend string) []string {
	var ids, synthetic []string
	anyDisabled := false
	for _, g := range caps.GPUDevices {
		if !strings.EqualFold(g.Backend, backend) {
			continue
		}
		if !g.Enabled {
			anyDisabled = true
			continue
		}
		if g.UUID == "" || g.UUID == "APPLE-METAL-UMA-0" {
			continue
		}
		if strings.HasPrefix(g.UUID, "AMD-DRM-") || strings.HasPrefix(g.UUID, "INTEL-DRM-") {
			synthetic = append(synthetic, g.UUID)
			continue
		}
		ids = append(ids, g.UUID)
	}
	if anyDisabled && len(synthetic) > 0 {
		ids = append(ids, synthetic...)
	}
	return ids
}

// Replace the slice instead of modifying snapshots held by concurrent writers.
// Telemetry must never promote a device that did not pass the readiness probe.
func (a *WorkerAgent) refreshTelemetry(ctx context.Context) {
	reports, err := a.telemetry.QueryGPUs(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() { a.recalculateBudgetLocked(a.policy.Config()) }()
	if err != nil || len(reports) == 0 {
		return
	}
	devices := slices.Clone(a.probedGPUs)
	if devices == nil {
		devices = slices.Clone(a.caps.GPUDevices)
	}
	hasNVIDIAReports := false
	for _, r := range reports {
		if strings.EqualFold(r.Device.Vendor, "NVIDIA") {
			hasNVIDIAReports = true
			break
		}
	}
	for i, old := range devices {
		// A partial nvidia-smi result cannot certify a missing NVIDIA GPU,
		// but unrelated vendor telemetry (e.g., Apple Metal/AMD on hybrid or mock hosts)
		// must not disable NVIDIA devices.
		if hasNVIDIAReports && strings.EqualFold(old.Vendor, "NVIDIA") {
			devices[i].Enabled = false
		}
		for _, r := range reports {
			if old.UUID == r.Device.UUID {
				updated := r.Device
				updated.Backend = old.Backend
				updated.Enabled = old.Enabled && updated.Enabled
				devices[i] = updated
				break
			}
		}
	}
	if a.measuredFreeVRAM == nil {
		a.measuredFreeVRAM = make(map[string]int64)
	}
	for _, r := range reports {
		if r.Device.UUID != "" && r.FreeVRAMMeasured {
			a.measuredFreeVRAM[r.Device.UUID] = r.Device.FreeVRAMMB
		}
	}
	a.caps.GPUDevices = devices
}

func copyAdminKeys[T ~[]byte](keys []T) []ed25519.PublicKey {
	out := make([]ed25519.PublicKey, 0, len(keys))
	for _, key := range keys {
		if len(key) == ed25519.PublicKeySize {
			out = append(out, ed25519.PublicKey(slices.Clone(key)))
		}
	}
	return out
}

func buildTrustedAdminKeys[T ~[]byte](keys []T, expiries []int64) []trustedAdminKey {
	out := make([]trustedAdminKey, 0, len(keys))
	for i, key := range keys {
		if len(key) != ed25519.PublicKeySize {
			continue
		}
		var exp time.Time
		if i < len(expiries) && expiries[i] > 0 {
			exp = time.Unix(0, expiries[i]).UTC()
		}
		out = append(out, trustedAdminKey{
			pub:       ed25519.PublicKey(slices.Clone(key)),
			expiresAt: exp,
		})
	}
	return out
}

func (a *WorkerAgent) withSceneOptions(ctx context.Context, env map[string]string, job protocol.Job) context.Context {
	return withLaunchOptions(ctx, launchOptions{
		EnvOverrides:   env,
		verifyAutoexec: func() bool { return a.autoexecAllowed(job) },
	})
}

func (a *WorkerAgent) autoexecAllowed(job protocol.Job) bool {
	if !job.AllowAutoexec || !protocol.IsValidSHA256Hex(job.ManifestHash) || len(job.AutoexecGrantSig) != ed25519.SignatureSize {
		return false
	}
	a.mu.Lock()
	keys := a.adminKeys
	a.mu.Unlock()
	if len(keys) == 0 || !a.policy.Config().AllowAutoexec {
		return false
	}
	now := a.now()
	payload := []byte(auth.AutoexecGrantDomain + strings.ToLower(job.ManifestHash))
	for _, k := range keys {
		if len(k.pub) != ed25519.PublicKeySize {
			continue
		}
		if !k.expiresAt.IsZero() && !now.Before(k.expiresAt) {
			continue
		}
		if ed25519.Verify(k.pub, payload, job.AutoexecGrantSig) {
			return true
		}
	}
	return false
}

// --- CAS download / sandbox materialization / upload helpers ---

func (a *WorkerAgent) prepareScene(ctx context.Context, job *protocol.Job, dir string) (string, map[string]string, error) {
	inline := job.Spec.Manifest
	if job.ManifestHash != "" {
		m, err := a.fetchManifestBlob(ctx, job.ManifestHash)
		if err != nil {
			return "", nil, err
		}
		if inline != nil && !protocol.ManifestsEqual(*inline, m) {
			return "", nil, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "inline manifest differs from Manager CAS"}
		}
		job.Spec.Manifest = &m
	} else if _, synthetic := a.cfg.Executor.(*MockBlenderExecutor); !synthetic || inline == nil {
		return "", nil, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "missing CAS manifest hash"}
	}
	m := *job.Spec.Manifest
	blend, err := a.materializeManifest(ctx, m, dir)
	if err != nil {
		return "", nil, err
	}
	blend, err = resolvedFile(blend, dir)
	if err != nil {
		return "", nil, err
	}
	var env map[string]string
	if m.OCIOConfigPath != "" {
		vp, err := protocol.SanitizeVirtualPath(m.OCIOConfigPath)
		if err != nil {
			return "", nil, err
		}
		ocio, err := resolvedFile(filepath.Join(dir, filepath.FromSlash(vp)), dir)
		if err != nil {
			return "", nil, err
		}
		env = map[string]string{"OCIO": ocio}
	}
	return blend, env, nil
}

func (a *WorkerAgent) fetchManifestBlob(ctx context.Context, sha string) (protocol.Manifest, error) {
	// Always fetch the authority from Manager, even on a local cache hit.
	var m protocol.Manifest
	dir, err := os.MkdirTemp(a.cacheDir, "manifest-*")
	if err != nil {
		return m, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "manifest.json")
	if err := a.fetchBlobToFile(ctx, sha, path); err != nil {
		return m, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	return m, protocol.ValidateManifest(m)
}

func (a *WorkerAgent) materializeManifest(ctx context.Context, manifest protocol.Manifest, sandboxDir string) (string, error) {
	if err := protocol.ValidateManifest(manifest); err != nil {
		return "", &TaskExecError{Class: protocol.ErrClassFatal, Detail: err.Error(), Cause: err}
	}

	polCfg := a.policy.Config()
	if a.cfg.BlobStore != nil {
		sizes := make(map[string]int64, len(manifest.Entries))
		hashes := make([]string, 0, len(manifest.Entries))
		for _, e := range manifest.Entries {
			hashes = append(hashes, e.SHA256)
			sizes[e.SHA256] = e.SizeBytes
		}
		missing, _, err := a.cfg.BlobStore.CheckMissing(ctx, hashes)
		if err != nil {
			return "", err
		}
		for _, sha := range missing {
			if err := a.pullBlobIntoStore(ctx, sha, sizes[sha]); err != nil {
				return "", err
			}
		}
		blend, err := a.cfg.BlobStore.MaterializeSandbox(ctx, manifest, sandboxDir, polCfg.SharedMounts)
		if err != nil {
			return "", err
		}
		// BlobStore implementations may fall back to hardlinks. Replace
		// staged entries with private, verified inodes before Blender opens them.
		for _, entry := range manifest.Entries {
			path := filepath.Join(sandboxDir, filepath.FromSlash(entry.VirtualPath))
			if err := copyVerified(ctx, path, path, entry.SHA256); err != nil {
				return "", err
			}
		}
		return blend, nil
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
		if entry.SharedHint != "" && copySharedMount(ctx, polCfg.SharedMounts, entry.SharedHint, dst, entry.SHA256) == nil {
			continue
		}
		if err := a.ensureLocalBlob(ctx, entry.SHA256); err != nil {
			return "", err
		}
		src := filepath.Join(a.cacheDir, "blobs", entry.SHA256)
		if err := copyVerified(ctx, src, dst, entry.SHA256); err != nil {
			return "", err
		}
	}

	mainClean, err := protocol.SanitizeVirtualPath(manifest.MainBlendPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(sandboxDir, filepath.FromSlash(mainClean)), nil
}

func (a *WorkerAgent) pullBlobIntoStore(ctx context.Context, sha string, size int64) error {
	body, codec, err := a.openManagerBlobHTTP(ctx, sha)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	_, err = a.cfg.BlobStore.PutStream(ctx, sha, size, codec, body)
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

	return installVerified(ctx, reader, dstPath, sha, nil)
}

func copyVerified(ctx context.Context, src, dst, sha string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = in.Close()
		}
	}()
	return installVerified(ctx, in, dst, sha, func() {
		closed = true
		_ = in.Close()
	})
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func installVerified(ctx context.Context, reader io.Reader, dstPath, sha string, beforeRename func()) error {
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
	if _, err := io.Copy(io.MultiWriter(tmp, h), contextReader{ctx, reader}); err != nil {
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
	if beforeRename != nil {
		beforeRename()
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (a *WorkerAgent) openManagerBlobHTTP(ctx context.Context, sha string) (io.ReadCloser, protocol.Codec, error) {
	if !protocol.IsValidSHA256Hex(sha) {
		return nil, "", protocol.ErrInvalidRequest
	}
	u := strings.TrimRight(a.cfg.ManagerURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if a.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.BearerToken)
	}
	req.Header.Set("Accept-Encoding", "zstd")

	resp, err := a.casClient.Do(req)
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
	defer func() { _ = f.Close() }()
	size, err := io.Copy(h, contextReader{ctx, f})
	if err != nil {
		return "", 0, err
	}
	if size == 0 {
		return "", 0, errors.New("cannot upload empty render output")
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	reader, writer := io.Pipe()
	u := strings.TrimRight(a.cfg.ManagerURL, "/") + "/api/v1/cas/blobs/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, reader)
	if err != nil {
		return "", 0, err
	}
	if a.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.BearerToken)
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", guessContentType(filePath))
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", size))

	// Backpressure from HTTP bounds RAM to the encoder and copy buffers.
	done := make(chan error, 1)
	go func() {
		enc, err := zstd.NewWriter(writer, zstd.WithEncoderConcurrency(1))
		if err == nil {
			_, err = io.Copy(enc, contextReader{ctx, f})
			err = errors.Join(err, enc.Close())
		}
		_ = writer.CloseWithError(err)
		done <- err
	}()
	resp, err := a.casClient.Do(req)
	_ = reader.Close()
	streamErr := <-done
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", 0, fmt.Errorf("upload CAS blob %s: HTTP %d: %s", sha, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if streamErr != nil {
		return "", 0, streamErr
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
		if !g.Enabled {
			continue
		}
		if g.Backend != "" && !strings.EqualFold(g.Backend, "CPU") {
			return strings.ToUpper(g.Backend)
		}
		if g.Backend == "" {
			switch strings.ToUpper(g.Vendor) {
			case "NVIDIA":
				return "OPTIX"
			case "APPLE":
				return "METAL"
			case "AMD":
				return "HIP"
			case "INTEL":
				return "ONEAPI"
			}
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

func copySharedMount(ctx context.Context, mounts map[string]string, hint, dst, sha string) error {
	prefix, rel, ok := strings.Cut(hint, ":")
	base := mounts[prefix]
	if !ok || base == "" {
		return protocol.ErrInvalidPath
	}
	cleanRel, err := protocol.SanitizeVirtualPath(strings.TrimLeft(rel, "/"))
	if err != nil {
		return err
	}
	// Open relative to the mount and verify that same descriptor. Never
	// resolve a hint to a pathname and reopen it outside the root.
	in, err := os.OpenInRoot(base, filepath.FromSlash(cleanRel))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return protocol.ErrInvalidPath
	}
	return installVerified(ctx, in, dst, sha, nil)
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
