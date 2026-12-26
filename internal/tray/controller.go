// SPDX-License-Identifier: Apache-2.0
package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

// TrayControllerConfig configures a cross-platform owner-first TrayController.
type TrayControllerConfig struct {
	WorkerID        string
	PolicyPath      string // Path to persisted tray_policy.json (0600); empty disables disk persistence
	InitialPolicy   *TrayPolicy
	PolicyEngine    *worker.LocalPolicyEngine
	ManagerURL      string
	ManagerToken    string
	HTTPClient      *http.Client
	Telemetry       *worker.TelemetryCollector
	KnownGPUs       []protocol.GPUDeviceInfo
	OnPolicyChanged func(TrayPolicy)

	// Optional live state & sensor hooks (overrideable for WorkerAgent integration & deterministic tests).
	NowFunc          func() time.Time
	ProbedOKFunc     func() bool
	ActiveTasksFunc  func() int
	WorkerStatusFunc func() protocol.WorkerStatus
	IdleSecondsFunc  func(context.Context) int
	OnBatteryFunc    func(context.Context) bool
	UMAPressureFunc  func(context.Context) worker.UMAPressure
	GPUsFunc         func(context.Context) []protocol.GPUDeviceInfo
}

// ManagerSyncStatus captures the most recent Manager PUT /api/v1/nodes/{id}/policy sync outcome.
type ManagerSyncStatus struct {
	Enabled   bool      `json:"enabled"`
	Synced    bool      `json:"synced"`
	LastSync  time.Time `json:"last_sync,omitempty"`
	LastError string    `json:"last_error,omitempty"`
}

// TrayHostTelemetry summarizes live workstation sensors displayed in the Tray dashboard.
type TrayHostTelemetry struct {
	OS                string             `json:"os"`
	Arch              string             `json:"arch"`
	Hostname          string             `json:"hostname"`
	SessionType       string             `json:"session_type"`
	UnifiedMemory     bool               `json:"unified_memory"`
	SystemRAMMB       int64              `json:"system_ram_mb"`
	AdmissionBudgetMB int64              `json:"admission_budget_mb"`
	CPUCores          int                `json:"cpu_cores"`
	IdleSeconds       int                `json:"idle_seconds"`
	OnBattery         bool               `json:"on_battery"`
	UMAPressure       worker.UMAPressure `json:"uma_pressure"`
}

// TrayStateSnapshot is returned by GET /tray/api/state for the local control panel.
type TrayStateSnapshot struct {
	WorkerID        string                   `json:"worker_id"`
	Status          protocol.WorkerStatus    `json:"status"`
	CanAcceptTasks  bool                     `json:"can_accept_tasks"`
	YieldActiveTask bool                     `json:"yield_active_task"`
	DecisionReason  string                   `json:"decision_reason"`
	ActiveTasks     int                      `json:"active_tasks"`
	Policy          TrayPolicy               `json:"policy"`
	GPUs            []protocol.GPUDeviceInfo `json:"gpus"`
	Host            TrayHostTelemetry        `json:"host"`
	ManagerURL      string                   `json:"manager_url,omitempty"`
	ManagerSync     ManagerSyncStatus        `json:"manager_sync"`
	PolicyPath      string                   `json:"policy_path,omitempty"`
	Timestamp       time.Time                `json:"timestamp"`
}

// TrayPolicyPatch supports partial updates via PUT/POST /tray/api/policy.
type TrayPolicyPatch struct {
	Mode               *TrayMode              `json:"mode,omitempty"`
	IdleThresholdSec   *int                   `json:"idle_threshold_sec,omitempty"`
	ScheduleGrid       protocol.ScheduleGrid  `json:"schedule_grid,omitempty"`
	GPUEnabled         map[string]bool        `json:"gpu_enabled,omitempty"`
	VRAMReservedUserMB *int64                 `json:"vram_reserved_user_mb,omitempty"`
	CPUThreadLimit     *int                   `json:"cpu_thread_limit,omitempty"`
	PauseOnBattery     *bool                  `json:"pause_on_battery,omitempty"`
	ThermalLimitC      *float64               `json:"thermal_limit_c,omitempty"`
	AllowAutoexec      *bool                  `json:"allow_autoexec,omitempty"`
	SharedMounts       map[string]string      `json:"shared_mounts,omitempty"`
}

// TrayController manages workstation owner-first policy state, persists tray_policy.json (0600),
// bridges directly to worker.LocalPolicyEngine, and syncs policy updates to Manager.
type TrayController struct {
	cfg        TrayControllerConfig
	httpClient *http.Client
	telemetry  *worker.TelemetryCollector

	mu                 sync.RWMutex
	policy             TrayPolicy
	engine             *worker.LocalPolicyEngine
	knownGPUs          []protocol.GPUDeviceInfo
	lastManagerSync    ManagerSyncStatus
	lastManagerAttempt *protocol.WorkerPolicy
}

// NewTrayController initializes a TrayController, loading tray_policy.json if present.
func NewTrayController(cfg TrayControllerConfig) (*TrayController, error) {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	tel := cfg.Telemetry
	if tel == nil {
		tel = worker.NewTelemetryCollector(worker.TelemetryConfig{})
	}

	var pol TrayPolicy
	if cfg.PolicyPath != "" {
		loaded, existed, err := LoadPolicyFile(cfg.PolicyPath)
		if err != nil {
			return nil, err
		}
		if existed {
			pol = loaded
		} else if cfg.InitialPolicy != nil {
			pol = cfg.InitialPolicy.Clone()
		} else {
			pol = loaded
		}
	} else if cfg.InitialPolicy != nil {
		pol = cfg.InitialPolicy.Clone()
	} else {
		pol = DefaultPolicy()
	}

	pol.Normalize()
	if err := pol.Validate(); err != nil {
		return nil, err
	}

	knownGPUs := make([]protocol.GPUDeviceInfo, len(cfg.KnownGPUs))
	copy(knownGPUs, cfg.KnownGPUs)
	for _, g := range knownGPUs {
		if g.UUID != "" {
			if _, ok := pol.GPUEnabled[g.UUID]; !ok {
				pol.GPUEnabled[g.UUID] = g.Enabled
			}
		}
	}

	engine := cfg.PolicyEngine
	if engine == nil {
		engine = worker.NewLocalPolicyEngine(pol.ToOwnerPolicyConfig(knownGPUs))
	}

	ctrl := &TrayController{
		cfg:       cfg,
		httpClient: httpClient,
		telemetry: tel,
		policy:    pol,
		engine:    engine,
		knownGPUs: knownGPUs,
		lastManagerSync: ManagerSyncStatus{
			Enabled: cfg.ManagerURL != "" && cfg.WorkerID != "",
		},
	}

	ctrl.mu.Lock()
	ctrl.syncToLocalEngineLocked()
	ctrl.mu.Unlock()

	return ctrl, nil
}

// PolicyEngine returns the bridged worker.LocalPolicyEngine.
func (c *TrayController) PolicyEngine() *worker.LocalPolicyEngine {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.engine
}

// Policy returns a deep copy of the authoritative owner TrayPolicy.
func (c *TrayController) Policy() TrayPolicy {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.policy.Clone()
}

// OwnerPolicyConfig returns a worker.OwnerPolicyConfig snapshot suitable for worker.NewLocalPolicyEngine.
func (c *TrayController) OwnerPolicyConfig() worker.OwnerPolicyConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.policy.ToOwnerPolicyConfig(c.knownGPUs)
}

// SetKnownGPUs refreshes the list of discovered local GPU devices while preserving
// every explicit owner enable/disable toggle in GPUEnabled.
func (c *TrayController) SetKnownGPUs(gpus []protocol.GPUDeviceInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]protocol.GPUDeviceInfo, len(gpus))
	for i, g := range gpus {
		if allow, explicit := c.policy.GPUEnabled[g.UUID]; explicit {
			g.Enabled = allow
		} else if g.UUID != "" {
			c.policy.GPUEnabled[g.UUID] = g.Enabled
		}
		cp[i] = g
	}
	c.knownGPUs = cp
	c.syncToLocalEngineLocked()
}

// UpdatePolicy validates, applies, persists (0600), bridges to LocalPolicyEngine,
// and synchronizes the updated owner policy to Manager.
func (c *TrayController) UpdatePolicy(ctx context.Context, patch TrayPolicyPatch) (TrayPolicy, error) {
	c.mu.Lock()
	next := c.policy.Clone()
	if patch.Mode != nil {
		next.Mode = *patch.Mode
	}
	if patch.IdleThresholdSec != nil {
		next.IdleThresholdSec = *patch.IdleThresholdSec
	}
	if patch.ScheduleGrid != nil {
		next.ScheduleGrid = cloneScheduleGrid(patch.ScheduleGrid)
	}
	if patch.GPUEnabled != nil {
		for uuid, enabled := range patch.GPUEnabled {
			if strings.TrimSpace(uuid) != "" {
				next.GPUEnabled[uuid] = enabled
			}
		}
	}
	if patch.VRAMReservedUserMB != nil {
		next.VRAMReservedUserMB = *patch.VRAMReservedUserMB
	}
	if patch.CPUThreadLimit != nil {
		next.CPUThreadLimit = *patch.CPUThreadLimit
	}
	if patch.PauseOnBattery != nil {
		next.PauseOnBattery = *patch.PauseOnBattery
	}
	if patch.ThermalLimitC != nil {
		next.ThermalLimitC = *patch.ThermalLimitC
	}
	if patch.AllowAutoexec != nil {
		next.AllowAutoexec = *patch.AllowAutoexec
	}
	if patch.SharedMounts != nil {
		next.SharedMounts = cloneStringMap(patch.SharedMounts)
	}

	next.Normalize()
	if err := next.Validate(); err != nil {
		c.mu.Unlock()
		return TrayPolicy{}, err
	}
	next.UpdatedAt = c.now()

	if c.cfg.PolicyPath != "" {
		if err := SavePolicyFile(c.cfg.PolicyPath, next); err != nil {
			c.mu.Unlock()
			return TrayPolicy{}, err
		}
	}

	c.policy = next
	for i := range c.knownGPUs {
		if allow, ok := c.policy.GPUEnabled[c.knownGPUs[i].UUID]; ok {
			c.knownGPUs[i].Enabled = allow
		}
	}
	c.syncToLocalEngineLocked()
	cb := c.cfg.OnPolicyChanged
	polCopy := c.policy.Clone()
	c.mu.Unlock()

	if cb != nil {
		cb(polCopy)
	}

	// Best-effort sync to Manager; local owner policy is already active & persisted even if Manager is offline.
	_ = c.SyncToManager(ctx)
	return polCopy, nil
}

// SetMode switches the owner's scheduling mode (active, idle_only, drain, paused).
func (c *TrayController) SetMode(ctx context.Context, mode TrayMode) (TrayPolicy, error) {
	return c.UpdatePolicy(ctx, TrayPolicyPatch{Mode: &mode})
}

// Drain switches to graceful drain mode: finish current slice, accept no new work, then pause.
func (c *TrayController) Drain(ctx context.Context) (TrayPolicy, error) {
	return c.SetMode(ctx, ModeDrain)
}

// Pause immediately pauses rendering and yields any active task with USER_YIELD (0-strike).
func (c *TrayController) Pause(ctx context.Context) (TrayPolicy, error) {
	return c.SetMode(ctx, ModePaused)
}

// Resume exits paused/drain mode into targetMode (defaults to ModeActive when empty).
func (c *TrayController) Resume(ctx context.Context, targetMode TrayMode) (TrayPolicy, error) {
	if targetMode == "" {
		targetMode = ModeActive
	}
	if targetMode != ModeActive && targetMode != ModeIdleOnly {
		return TrayPolicy{}, fmt.Errorf("resume target mode must be active or idle_only, got %q", targetMode)
	}
	return c.SetMode(ctx, targetMode)
}

// ToggleGPU enables or disables a specific GPU UUID locally.
func (c *TrayController) ToggleGPU(ctx context.Context, uuid string, enabled bool) (TrayPolicy, error) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return TrayPolicy{}, fmt.Errorf("gpu uuid is required")
	}
	return c.UpdatePolicy(ctx, TrayPolicyPatch{
		GPUEnabled: map[string]bool{uuid: enabled},
	})
}

// SetScheduleSlot toggles a single half-hour slot [0..47] on day ("mon".."sun").
func (c *TrayController) SetScheduleSlot(ctx context.Context, day string, slot int, allowed bool) (TrayPolicy, error) {
	day = strings.ToLower(strings.TrimSpace(day))
	if slot < 0 || slot >= SlotsPerDay {
		return TrayPolicy{}, fmt.Errorf("schedule slot %d out of range [0, %d)", slot, SlotsPerDay)
	}
	cur := c.Policy()
	grid := cloneScheduleGrid(cur.ScheduleGrid)
	if _, ok := grid[day]; !ok {
		return TrayPolicy{}, fmt.Errorf("invalid schedule day %q", day)
	}
	grid[day][slot] = allowed
	return c.UpdatePolicy(ctx, TrayPolicyPatch{ScheduleGrid: grid})
}

// ApplyManagerPolicy handles a remote policy update pushed by Manager.
// Invariant: Owner Local Policy ALWAYS overrides Manager!
// Remote directives are recorded for diagnostics but NEVER overwrite owner local mode,
// schedule grid, GPU toggles, VRAM reserve, CPU limit, battery/thermal limits, or enable allow_autoexec.
// Returns false to indicate local owner policy remained authoritative.
func (c *TrayController) ApplyManagerPolicy(remote protocol.WorkerPolicy) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := remote
	c.lastManagerAttempt = &cp
	// Re-assert local owner policy onto LocalPolicyEngine so owner settings always win.
	c.syncToLocalEngineLocked()
	return false
}

// Evaluate computes the authoritative owner-first PolicyDecision for snap using live TrayPolicy.
func (c *TrayController) Evaluate(snap worker.PolicySnapshot) worker.PolicyDecision {
	c.mu.RLock()
	pol := c.policy.Clone()
	c.mu.RUnlock()

	if !snap.ProbedOK {
		return worker.PolicyDecision{
			Status:         protocol.WorkerDetected,
			CanAcceptTasks: false,
			Reason:         "worker capability probe not yet verified",
		}
	}

	// Overlay owner GPU enable/disable toggles onto snapshot GPUs.
	gpus := make([]protocol.GPUDeviceInfo, len(snap.GPUDevices))
	copy(gpus, snap.GPUDevices)
	for i := range gpus {
		if allow, explicit := pol.GPUEnabled[gpus[i].UUID]; explicit {
			gpus[i].Enabled = allow
		}
	}

	// 1. Hard hardware safety: ECC uncorrected errors -> maintenance.
	for _, g := range gpus {
		if g.ECCUncorrectedErrors > 0 {
			return worker.PolicyDecision{
				Status:          protocol.WorkerMaintenance,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassECCError,
				YieldNoStrike:   false,
				Reason:          fmt.Sprintf("GPU %s reported %d uncorrected ECC errors", g.Name, g.ECCUncorrectedErrors),
			}
		}
	}

	// 2. UMA critical memory pressure circuit breaker.
	if snap.UMAPressure == worker.UMAPressureCritical {
		return worker.PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUMAPressure,
			YieldNoStrike:   true,
			Reason:          "UMA critical memory pressure circuit breaker engaged",
		}
	}

	// 3. Thermal ceiling protection (70W SwPowerCap is healthy; only HwThermalSlowdown or >= ThermalLimitC pauses).
	for _, g := range gpus {
		if !g.Enabled {
			continue
		}
		if g.HwThermalSlowdown || (pol.ThermalLimitC > 0 && g.TemperatureC >= pol.ThermalLimitC) {
			return worker.PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: false,
				Reason:          fmt.Sprintf("GPU thermal ceiling active on %s (temp=%.1fC, limit=%.1fC, hw_thermal=%v)", g.Name, g.TemperatureC, pol.ThermalLimitC, g.HwThermalSlowdown),
			}
		}
	}

	// 4. Laptop battery protection.
	if pol.PauseOnBattery && snap.OnBattery {
		return worker.PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "paused on laptop battery power",
		}
	}

	// 5. Owner scheduling mode.
	now := snap.Now
	if now.IsZero() {
		now = c.now()
	}

	switch pol.Mode {
	case ModePaused:
		return worker.PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "workstation owner paused worker",
		}
	case ModeDrain:
		if snap.ActiveTasks > 0 {
			return worker.PolicyDecision{
				Status:         protocol.WorkerDraining,
				CanAcceptTasks: false,
				Reason:         "draining active task before pause",
			}
		}
		return worker.PolicyDecision{
			Status:         protocol.WorkerDrained,
			CanAcceptTasks: false,
			Reason:         "worker drained",
		}
	case ModeIdleOnly:
		if !worker.IsScheduleAllowed(pol.ScheduleGrid, now) {
			return worker.PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassUserYield,
				YieldNoStrike:   true,
				Reason:          "outside 7x24 allowed schedule window",
			}
		}
		if snap.IdleSeconds < pol.IdleThresholdSec {
			return worker.PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassUserYield,
				YieldNoStrike:   true,
				Reason:          fmt.Sprintf("idle_only: user activity detected (idle=%ds < %ds)", snap.IdleSeconds, pol.IdleThresholdSec),
			}
		}
		return worker.PolicyDecision{
			Status:         protocol.WorkerReady,
			CanAcceptTasks: true,
			Reason:         "idle_only: user idle threshold satisfied",
		}
	case ModeActive:
		if !worker.IsScheduleAllowed(pol.ScheduleGrid, now) {
			return worker.PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassUserYield,
				YieldNoStrike:   true,
				Reason:          "outside 7x24 allowed schedule window",
			}
		}
		return worker.PolicyDecision{
			Status:         protocol.WorkerReady,
			CanAcceptTasks: true,
			Reason:         "active",
		}
	default:
		return worker.PolicyDecision{
			Status:         protocol.WorkerIdlePaused,
			CanAcceptTasks: false,
			Reason:         "unknown tray mode",
		}
	}
}

// SyncToManager pushes the owner's local policy to Manager PUT /api/v1/nodes/{id}/policy.
func (c *TrayController) SyncToManager(ctx context.Context) error {
	if c.cfg.ManagerURL == "" || c.cfg.WorkerID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	snap := c.Snapshot(ctx)
	c.mu.RLock()
	wirePol := c.policy.ToProtocolPolicy(snap.Status, snap.GPUs)
	c.mu.RUnlock()

	body, err := json.Marshal(wirePol)
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(c.cfg.ManagerURL, "/") + "/api/v1/nodes/" + url.PathEscape(c.cfg.WorkerID) + "/policy"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		c.recordSyncResult(false, err.Error())
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.ManagerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.ManagerToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.recordSyncResult(false, err.Error())
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		msg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		c.recordSyncResult(false, msg)
		return fmt.Errorf("manager policy sync failed: %s", msg)
	}

	c.recordSyncResult(true, "")
	return nil
}

// Snapshot gathers current policy, host telemetry, GPU status, and evaluated PolicyDecision.
func (c *TrayController) Snapshot(ctx context.Context) TrayStateSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.RLock()
	pol := c.policy.Clone()
	syncSt := c.lastManagerSync
	knownGPUs := make([]protocol.GPUDeviceInfo, len(c.knownGPUs))
	copy(knownGPUs, c.knownGPUs)
	c.mu.RUnlock()

	hostInfo := worker.DetectHostSystemInfo(ctx, pol.VRAMReservedUserMB)
	idleSec := hostInfo.IdleSeconds
	if c.cfg.IdleSecondsFunc != nil {
		idleSec = c.cfg.IdleSecondsFunc(ctx)
	}
	onBattery := hostInfo.OnBattery
	if c.cfg.OnBatteryFunc != nil {
		onBattery = c.cfg.OnBatteryFunc(ctx)
	}
	umaPressure := hostInfo.UMAPressure
	if c.cfg.UMAPressureFunc != nil {
		umaPressure = c.cfg.UMAPressureFunc(ctx)
	}

	gpus := knownGPUs
	if c.cfg.GPUsFunc != nil {
		gpus = c.cfg.GPUsFunc(ctx)
	} else if len(gpus) == 0 && c.telemetry != nil {
		if reports, err := c.telemetry.QueryGPUs(ctx); err == nil && len(reports) > 0 {
			gpus = make([]protocol.GPUDeviceInfo, 0, len(reports))
			for _, r := range reports {
				gpus = append(gpus, r.Device)
			}
		}
	}
	// Reflect owner GPU toggles in returned GPU list.
	gpusOut := make([]protocol.GPUDeviceInfo, len(gpus))
	for i, g := range gpus {
		if allow, explicit := pol.GPUEnabled[g.UUID]; explicit {
			g.Enabled = allow
		}
		gpusOut[i] = g
	}

	activeTasks := 0
	if c.cfg.ActiveTasksFunc != nil {
		activeTasks = c.cfg.ActiveTasksFunc()
	}
	probedOK := true
	if c.cfg.ProbedOKFunc != nil {
		probedOK = c.cfg.ProbedOKFunc()
	}

	now := c.now()
	decision := c.Evaluate(worker.PolicySnapshot{
		Now:         now,
		ProbedOK:    probedOK,
		ActiveTasks: activeTasks,
		IdleSeconds: idleSec,
		OnBattery:   onBattery,
		UMAPressure: umaPressure,
		GPUDevices:  gpusOut,
	})

	status := decision.Status
	if c.cfg.WorkerStatusFunc != nil {
		if ws := c.cfg.WorkerStatusFunc(); ws != "" {
			status = ws
		}
	}

	return TrayStateSnapshot{
		WorkerID:        c.cfg.WorkerID,
		Status:          status,
		CanAcceptTasks:  decision.CanAcceptTasks,
		YieldActiveTask: decision.YieldActiveTask,
		DecisionReason:  decision.Reason,
		ActiveTasks:     activeTasks,
		Policy:          pol,
		GPUs:            gpusOut,
		Host: TrayHostTelemetry{
			OS:                hostInfo.OS,
			Arch:              hostInfo.Arch,
			Hostname:          hostInfo.Hostname,
			SessionType:       hostInfo.SessionType,
			UnifiedMemory:     hostInfo.UnifiedMemory,
			SystemRAMMB:       hostInfo.SystemRAMMB,
			AdmissionBudgetMB: hostInfo.AdmissionBudgetMB,
			CPUCores:          hostInfo.CPUCores,
			IdleSeconds:       idleSec,
			OnBattery:         onBattery,
			UMAPressure:       umaPressure,
		},
		ManagerURL:  c.cfg.ManagerURL,
		ManagerSync: syncSt,
		PolicyPath:  c.cfg.PolicyPath,
		Timestamp:   now,
	}
}

func (c *TrayController) syncToLocalEngineLocked() {
	if c.engine == nil {
		return
	}
	c.engine.SetLocalOverrideMode(c.policy.EffectiveLocalOverrideMode())
	if c.policy.IdleThresholdSec > 0 {
		c.engine.SetIdleThresholdSec(c.policy.IdleThresholdSec)
	}
	vram := c.policy.VRAMReservedUserMB
	cpu := c.policy.CPUThreadLimit
	protoPol := protocol.WorkerPolicy{
		ScheduleGrid:       cloneScheduleGrid(c.policy.ScheduleGrid),
		VRAMReservedUserMB: &vram,
		CPUThreadLimit:     &cpu,
		EnabledGPUUUIDs:    c.policy.EnabledGPUUUIDList(c.knownGPUs),
		SharedMounts:       cloneStringMap(c.policy.SharedMounts),
	}
	if !c.policy.AllowAutoexec {
		f := false
		protoPol.AllowAutoexec = &f
	}
	c.engine.ApplyManagerPolicy(protoPol)
}

func (c *TrayController) recordSyncResult(ok bool, errMsg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastManagerSync = ManagerSyncStatus{
		Enabled:   c.cfg.ManagerURL != "" && c.cfg.WorkerID != "",
		Synced:    ok,
		LastSync:  c.now(),
		LastError: errMsg,
	}
}

func (c *TrayController) now() time.Time {
	if c.cfg.NowFunc != nil {
		return c.cfg.NowFunc()
	}
	return time.Now().UTC()
}
