// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"fmt"
	"maps"
	"slices"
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
	EnabledGPUUUIDsSet bool // An explicit empty list disables every GPU.
	SharedMounts       map[string]string
}

// IdleUnsupported distinguishes a missing desktop provider from recent input.
const IdleUnsupported = -1

// PolicySnapshot captures real-time node telemetry for policy evaluation.
type PolicySnapshot struct {
	Now         time.Time
	ProbedOK    bool
	ActiveTasks int
	IdleSeconds int
	OnBattery   bool
	UMAPressure UMAPressure
	GPUDevices  []protocol.GPUDeviceInfo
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
	mu     sync.RWMutex
	cfg    OwnerPolicyConfig
	remote protocol.WorkerPolicy
}

// NewLocalPolicyEngine initializes a LocalPolicyEngine with safe defaults.
func NewLocalPolicyEngine(cfg OwnerPolicyConfig) *LocalPolicyEngine {
	e := &LocalPolicyEngine{}
	e.SetOwnerPolicy(cfg)
	return e
}

// SetOwnerPolicy replaces only the local settings, preserving Manager limits.
func (e *LocalPolicyEngine) SetOwnerPolicy(cfg OwnerPolicyConfig) {
	e.mu.Lock()
	defer e.mu.Unlock()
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
	cfg.LocalOverrideMode = strings.ToLower(cfg.LocalOverrideMode)
	cfg.EnabledGPUUUIDsSet = cfg.EnabledGPUUUIDsSet || cfg.EnabledGPUUUIDs != nil
	cfg.EnabledGPUUUIDs = slices.Clone(cfg.EnabledGPUUUIDs)
	cfg.ScheduleGrid = copyGrid(cfg.ScheduleGrid)
	cfg.SharedMounts = maps.Clone(cfg.SharedMounts)
	e.cfg = cfg
}

// SetLocalOverrideMode updates the workstation owner's local override mode immediately.
func (e *LocalPolicyEngine) SetLocalOverrideMode(mode string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if mode == "" {
		mode = "none"
	}
	e.cfg.LocalOverrideMode = strings.ToLower(mode)
}

// SetIdleThresholdSec configures the Idle-Only user inactivity threshold.
func (e *LocalPolicyEngine) SetIdleThresholdSec(sec int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if sec > 0 {
		e.cfg.IdleThresholdSec = sec
	}
}

func copyGrid(grid protocol.ScheduleGrid) protocol.ScheduleGrid {
	dst := make(protocol.ScheduleGrid, len(grid))
	for day, slots := range grid {
		dst[day] = slices.Clone(slots)
	}
	return dst
}

func (cfg OwnerPolicyConfig) allowsGPU(id string) bool {
	return !cfg.EnabledGPUUUIDsSet || slices.Contains(cfg.EnabledGPUUUIDs, id)
}

// Config intersects the current remote limits with the owner's immutable baseline.
func (e *LocalPolicyEngine) Config() OwnerPolicyConfig {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.configLocked()
}

func (e *LocalPolicyEngine) configLocked() OwnerPolicyConfig {
	cp, p := e.cfg, e.remote
	cp.SharedMounts = maps.Clone(cp.SharedMounts)
	cp.ScheduleGrid = copyGrid(cp.ScheduleGrid)
	if len(p.ScheduleGrid) > 0 {
		if len(cp.ScheduleGrid) == 0 {
			cp.ScheduleGrid = copyGrid(p.ScheduleGrid)
		} else {
			for day, slots := range cp.ScheduleGrid {
				remote := p.ScheduleGrid[day]
				for i := range slots {
					slots[i] = slots[i] && i < len(remote) && remote[i]
				}
			}
		}
	}
	cp.EnabledGPUUUIDs = slices.Clone(cp.EnabledGPUUUIDs)
	if p.EnabledGPUUUIDs != nil {
		cp.EnabledGPUUUIDsSet = true
		cp.EnabledGPUUUIDs = make([]string, 0, len(p.EnabledGPUUUIDs))
		for _, id := range p.EnabledGPUUUIDs {
			if e.cfg.allowsGPU(id) {
				cp.EnabledGPUUUIDs = append(cp.EnabledGPUUUIDs, id)
			}
		}
	}
	if p.VRAMReservedUserMB != nil {
		cp.VRAMReservedUserMB = max(cp.VRAMReservedUserMB, *p.VRAMReservedUserMB)
	}
	if v := p.CPUThreadLimit; v != nil && *v > 0 && (cp.CPUThreadLimit == 0 || *v < cp.CPUThreadLimit) {
		cp.CPUThreadLimit = *v
	}
	if p.AllowAutoexec != nil {
		cp.AllowAutoexec = cp.AllowAutoexec && *p.AllowAutoexec
	}
	switch {
	case cp.LocalOverrideMode == "force_paused" || p.LocalOverrideMode == "force_paused":
		cp.LocalOverrideMode = "force_paused"
	case cp.LocalOverrideMode == "drain" || p.LocalOverrideMode == "drain":
		cp.LocalOverrideMode = "drain"
	case cp.LocalOverrideMode == "idle_only" || p.LocalOverrideMode == "idle_only":
		cp.LocalOverrideMode = "idle_only"
	}
	return cp
}

// ApplyManagerPolicy accepts partial updates. A Manager cannot authorize a
// local filesystem mount, expand the GPU list or override an owner limit.
func (e *LocalPolicyEngine) ApplyManagerPolicy(p protocol.WorkerPolicy) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p.ScheduleGrid != nil {
		e.remote.ScheduleGrid = copyGrid(p.ScheduleGrid)
	}
	if p.EnabledGPUUUIDs != nil {
		e.remote.EnabledGPUUUIDs = slices.Clone(p.EnabledGPUUUIDs)
	}
	if p.LocalOverrideMode != "" {
		e.remote.LocalOverrideMode = strings.ToLower(p.LocalOverrideMode)
	}
	if p.VRAMReservedUserMB != nil && *p.VRAMReservedUserMB >= 0 {
		v := *p.VRAMReservedUserMB
		e.remote.VRAMReservedUserMB = &v
	}
	if p.CPUThreadLimit != nil && *p.CPUThreadLimit >= 0 {
		v := *p.CPUThreadLimit
		e.remote.CPUThreadLimit = &v
	}
	if p.AllowAutoexec != nil {
		v := *p.AllowAutoexec
		e.remote.AllowAutoexec = &v
	}
}

// Evaluate computes the worker's advertised status and whether active tasks must yield.
func (e *LocalPolicyEngine) Evaluate(snap PolicySnapshot) PolicyDecision {
	e.mu.RLock()
	cfg := e.configLocked()
	idleOnly := e.cfg.LocalOverrideMode == "idle_only" || e.remote.LocalOverrideMode == "idle_only"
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
	switch {
	case cfg.LocalOverrideMode == "force_paused":
		return PolicyDecision{
			Status:          protocol.WorkerIdlePaused,
			CanAcceptTasks:  false,
			YieldActiveTask: snap.ActiveTasks > 0,
			YieldErrorClass: protocol.ErrClassUserYield,
			YieldNoStrike:   true,
			Reason:          "workstation owner force_paused",
		}
	case idleOnly:
		if snap.IdleSeconds == IdleUnsupported {
			return PolicyDecision{
				Status:          protocol.WorkerIdlePaused,
				CanAcceptTasks:  false,
				YieldActiveTask: snap.ActiveTasks > 0,
				YieldErrorClass: protocol.ErrClassUserYield,
				YieldNoStrike:   true,
				Reason:          "idle_only: desktop idle detection unavailable (paused fail-safe)",
			}
		}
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
	}

	// Every scheduled mode must satisfy both the owner and Manager windows.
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

	if cfg.LocalOverrideMode == "drain" {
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
	}
	// Thermal protection (only HwThermalSlowdown or exceeding MaxGPUTempC; 70W SwPowerCap is healthy!).
	for _, g := range snap.GPUDevices {
		if !g.Enabled || !cfg.allowsGPU(g.UUID) {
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
