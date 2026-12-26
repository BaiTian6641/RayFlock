// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// OwnerPolicyConfig configures the workstation owner's local rendering policy.
// Local owner policy ALWAYS overrides Manager policy directives.
type OwnerPolicyConfig struct {
	LocalOverrideMode  string // none, force_paused, force_active, idle_only, drain
	ScheduleGrid       protocol.ScheduleGrid
	IdleThresholdSec   int     // Minimum user idle seconds before rendering in idle_only mode (default 120s)
	PauseOnBattery     bool    // Pause & yield active tasks when running on laptop battery
	MaxGPUTempC        float64 // Thermal pause threshold (default 88°C)
	VRAMReservedUserMB int64
	CPUThreadLimit     int
	AllowAutoexec      bool
	EnabledGPUUUIDs    []string
	SharedMounts       map[string]string
}

// PolicySnapshot captures real-time node telemetry for policy evaluation.
type PolicySnapshot struct {
	Now          time.Time
	ProbedOK     bool
	ActiveTasks  int
	IdleSeconds  int
	OnBattery    bool
	UMAPressure  UMAPressure
	GPUDevices   []protocol.GPUDeviceInfo
}

// PolicyDecision is the output of LocalPolicyEngine.Evaluate.
type PolicyDecision struct {
	Status          protocol.WorkerStatus
	CanAcceptTasks  bool
	YieldActiveTask bool
	YieldErrorClass protocol.ErrorClass
	YieldNoStrike   bool
	Reason          string
}

// LocalPolicyEngine evaluates owner-first workstation scheduling rules:
// Idle-Only (<500ms instant yield with ErrClassUserYield & NoStrike=true),
// Drain mode, 7x24 half-hour ScheduleGrid, battery/thermal pause, and UMA/ECC safety.
type LocalPolicyEngine struct {
	mu  sync.RWMutex
	cfg OwnerPolicyConfig
}

// NewLocalPolicyEngine initializes a LocalPolicyEngine with safe defaults.
func NewLocalPolicyEngine(cfg OwnerPolicyConfig) *LocalPolicyEngine {
	if cfg.LocalOverrideMode == "" {
		cfg.LocalOverrideMode = "none"
	}
	if cfg.IdleThresholdSec <= 0 {
		cfg.IdleThresholdSec = 120
	}
	if cfg.MaxGPUTempC <= 0 {
		cfg.MaxGPUTempC = 88.0
	}
	if cfg.SharedMounts == nil {
		cfg.SharedMounts = map[string]string{}
	}
	return &LocalPolicyEngine{cfg: cfg}
}

// SetLocalOverrideMode updates the workstation owner's local override mode immediately.
func (e *LocalPolicyEngine) SetLocalOverrideMode(mode string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if mode == "" {
		mode = "none"
	}
	e.cfg.LocalOverrideMode = mode
}

// SetIdleThresholdSec configures the Idle-Only user inactivity threshold.
func (e *LocalPolicyEngine) SetIdleThresholdSec(sec int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if sec > 0 {
		e.cfg.IdleThresholdSec = sec
	}
}

// Config returns a copy of the active OwnerPolicyConfig.
func (e *LocalPolicyEngine) Config() OwnerPolicyConfig {
	e.mu.RLock()
	defer e.mu.RUnlock()
	cp := e.cfg
	if e.cfg.SharedMounts != nil {
		cp.SharedMounts = make(map[string]string, len(e.cfg.SharedMounts))
		for k, v := range e.cfg.SharedMounts {
			cp.SharedMounts[k] = v
		}
	}
	if e.cfg.EnabledGPUUUIDs != nil {
		cp.EnabledGPUUUIDs = append([]string(nil), e.cfg.EnabledGPUUUIDs...)
	}
	return cp
}

// ApplyManagerPolicy applies policy updates pushed by Manager without letting Manager
// override a stricter local owner override (force_paused, idle_only, drain) or grant
// AllowAutoexec if the local owner opted out.
func (e *LocalPolicyEngine) ApplyManagerPolicy(p protocol.WorkerPolicy) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if len(p.ScheduleGrid) > 0 {
		e.cfg.ScheduleGrid = p.ScheduleGrid
	}
	if p.VRAMReservedUserMB != nil && *p.VRAMReservedUserMB >= 0 {
		e.cfg.VRAMReservedUserMB = *p.VRAMReservedUserMB
	}
	if p.CPUThreadLimit != nil && *p.CPUThreadLimit >= 0 {
		e.cfg.CPUThreadLimit = *p.CPUThreadLimit
	}
	if len(p.EnabledGPUUUIDs) > 0 {
		e.cfg.EnabledGPUUUIDs = append([]string(nil), p.EnabledGPUUUIDs...)
	}
	if len(p.SharedMounts) > 0 {
		if e.cfg.SharedMounts == nil {
			e.cfg.SharedMounts = make(map[string]string, len(p.SharedMounts))
		}
		for k, v := range p.SharedMounts {
			e.cfg.SharedMounts[k] = v
		}
	}
	// Manager can tighten (pause/drain) if local owner hasn't locked a stricter mode,
	// but NEVER force-override local force_paused, idle_only, or drain back to active.
	if p.LocalOverrideMode != "" {
		if e.cfg.LocalOverrideMode == "none" {
			e.cfg.LocalOverrideMode = p.LocalOverrideMode
		}
	}
	// Autoexec requires explicit local Worker opt-in; Manager can only revoke, never enable.
	if p.AllowAutoexec != nil && !*p.AllowAutoexec {
		e.cfg.AllowAutoexec = false
	}
}

// Evaluate computes the worker's advertised status and whether active tasks must yield.
func (e *LocalPolicyEngine) Evaluate(snap PolicySnapshot) PolicyDecision {
	e.mu.RLock()
	cfg := e.cfg
	e.mu.RUnlock()

	if !snap.ProbedOK {
		return PolicyDecision{
			Status:         protocol.WorkerDetected,
			CanAcceptTasks: false,
			Reason:         "worker capability probe not yet verified",
		}
	}

	// Hard hardware safety checks first: ECC uncorrected errors -> maintenance.
	for _, g := range snap.GPUDevices {
		if g.ECCUncorrectedErrors > 0 {
			return PolicyDecision{
				Status:          protocol.WorkerMaintenance,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassECCError,
				YieldNoStrike:   false,
				Reason:          fmt.Sprintf("GPU %s reported %d uncorrected ECC errors", g.Name, g.ECCUncorrectedErrors),
			}
		}
	}

	// Apple Silicon UMA critical memory pressure circuit breaker.
	if snap.UMAPressure == UMAPressureCritical {
		return PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUMAPressure,
			YieldNoStrike:   true,
			Reason:          "UMA critical memory pressure circuit breaker engaged",
		}
	}

	// Thermal protection (only HwThermalSlowdown or exceeding MaxGPUTempC; 70W SwPowerCap is healthy!).
	for _, g := range snap.GPUDevices {
		if !g.Enabled {
			continue
		}
		if g.HwThermalSlowdown || (cfg.MaxGPUTempC > 0 && g.TemperatureC >= cfg.MaxGPUTempC) {
			return PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: false, // finish current slice or pause new admission; avoid thrashing
				Reason:          fmt.Sprintf("GPU thermal protection active on %s (temp=%.1fC, hw_thermal=%v)", g.Name, g.TemperatureC, g.HwThermalSlowdown),
			}
		}
	}

	// Laptop battery protection.
	if cfg.PauseOnBattery && snap.OnBattery {
		return PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "paused on battery power",
		}
	}

	// Local owner override modes.
	switch strings.ToLower(cfg.LocalOverrideMode) {
	case "force_paused":
		return PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "workstation owner force_paused",
		}
	case "drain":
		if snap.ActiveTasks > 0 {
			return PolicyDecision{
				Status:         protocol.WorkerDraining,
				CanAcceptTasks: false,
				Reason:         "draining active tasks before standby",
			}
		}
		return PolicyDecision{
			Status:         protocol.WorkerDrained,
			CanAcceptTasks: false,
			Reason:         "worker drained",
		}
	case "idle_only":
		if snap.IdleSeconds < cfg.IdleThresholdSec {
			return PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassUserYield,
				YieldNoStrike:   true,
				Reason:          fmt.Sprintf("idle_only: user active (idle=%ds < %ds)", snap.IdleSeconds, cfg.IdleThresholdSec),
			}
		}
		return PolicyDecision{
			Status:         protocol.WorkerReady,
			CanAcceptTasks: true,
			Reason:         "idle_only: user idle threshold satisfied",
		}
	case "force_active":
		return PolicyDecision{
			Status:         protocol.WorkerReady,
			CanAcceptTasks: true,
			Reason:         "owner force_active",
		}
	}

	// Default ("none"): check 7x24 half-hour ScheduleGrid if configured.
	now := snap.Now
	if now.IsZero() {
		now = time.Now()
	}
	if !IsScheduleAllowed(cfg.ScheduleGrid, now) {
		return PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "outside 7x24 allowed schedule window",
		}
	}

	return PolicyDecision{
		Status:         protocol.WorkerReady,
		CanAcceptTasks: true,
		Reason:         "ready",
	}
}

// IsScheduleAllowed checks whether t falls inside an allowed half-hour slot in grid.
// An empty grid allows rendering 24/7.
func IsScheduleAllowed(grid protocol.ScheduleGrid, t time.Time) bool {
	if len(grid) == 0 {
		return true
	}
	dayKey := weekdayKey(t.Weekday())
	slots, ok := grid[dayKey]
	if !ok || len(slots) == 0 {
		return false
	}
	slotIdx := t.Hour()*2 + t.Minute()/30
	if slotIdx < 0 || slotIdx >= len(slots) {
		return false
	}
	return slots[slotIdx]
}

func weekdayKey(d time.Weekday) string {
	switch d {
	case time.Monday:
		return "mon"
	case time.Tuesday:
		return "tue"
	case time.Wednesday:
		return "wed"
	case time.Thursday:
		return "thu"
	case time.Friday:
		return "fri"
	case time.Saturday:
		return "sat"
	case time.Sunday:
		return "sun"
	default:
		return "mon"
	}
}
