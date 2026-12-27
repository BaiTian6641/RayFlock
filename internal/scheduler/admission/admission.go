// SPDX-License-Identifier: Apache-2.0

// Package admission implements the worker gates shared by live and batch jobs.
package admission

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Version parses a Blender series or a fully qualified release.
func Version(version string) (major, minor, patch int, ok bool) {
	parts := strings.Split(version, ".")
	if len(parts) != 2 && len(parts) != 3 {
		return
	}
	var numbers [3]int
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return
		}
		numbers[i] = int(n)
	}
	return numbers[0], numbers[1], numbers[2], true
}

func scheduled(w protocol.WorkerRecord, now time.Time) bool {
	switch strings.ToLower(w.LocalOverrideMode) {
	case "force_active":
		return true
	case "", "none", "idle_only": // idle workers signal idle_paused via status.
	default:
		return false
	}
	if len(w.ScheduleGrid) == 0 {
		return true
	}
	day := strings.ToLower(now.Weekday().String()[:3])
	slots := w.ScheduleGrid[day]
	return len(slots) == 48 && slots[now.Hour()*2+now.Minute()/30]
}

func blackwell(g protocol.GPUDeviceInfo) bool {
	cc := strings.ToLower(g.ComputeCapability)
	return strings.Contains(strings.ToLower(g.Name), "blackwell") ||
		strings.HasPrefix(cc, "12.") || strings.HasPrefix(cc, "sm_12") || cc == "120"
}

// Eligible checks capabilities and owner policy independently of current load.
// A two-component version requests a series, a three-component one an exact build.
func Eligible(w protocol.WorkerRecord, j protocol.Job, kind protocol.TaskKind, now time.Time) bool {
	caps := w.VerifiedCaps
	if w.Status != protocol.WorkerReady || !scheduled(w, now) ||
		w.AdmissionBudgetMB < max(j.MinVRAMMB, j.ScoutPeakVRAMMB) ||
		strings.EqualFold(w.UMAPressureLevel, "critical") || (j.AllowAutoexec && !w.AllowAutoexec) {
		return false
	}
	switch j.Engine {
	case protocol.EngineCycles:
		if !caps.CyclesVerified {
			return false
		}
	case protocol.EngineEEVEE:
		if !caps.EEVEEVerified || caps.SoftwareRasterizer || w.SessionType == "service_session0" {
			return false
		}
	default:
		return false
	}
	if (j.FidelityTier == protocol.FidelityStrict || j.FidelityTier == protocol.FidelityReference) &&
		(j.AffinityFingerprint == "" || j.AffinityFingerprint != caps.AffinityFingerprint) {
		return false
	}

	var hasBlackwell, enabled, nonMetal bool
	for _, gpu := range w.GPUDevices {
		if !gpu.Enabled {
			continue
		}
		if gpu.ECCUncorrectedErrors != 0 {
			return false
		}
		enabled = true
		hasBlackwell = hasBlackwell || blackwell(gpu)
		nonMetal = nonMetal || !strings.HasPrefix(strings.ToUpper(gpu.Backend), "METAL")
	}
	if len(w.GPUDevices) != 0 && !enabled {
		return false
	}
	if j.RequiresOSL && (!caps.SupportsOSL || (enabled && !nonMetal)) {
		return false
	}

	for _, rt := range w.BlenderRuntimes {
		if rt.BlockedReason != "" || (rt.Version != j.BlenderVersion &&
			(strings.Count(j.BlenderVersion, ".") != 1 || !strings.HasPrefix(rt.Version, j.BlenderVersion+"."))) {
			continue
		}
		major, minor, patch, ok := Version(rt.Version)
		if !ok || (major == 5 && minor == 3 && patch == 0) || (hasBlackwell && major == 4 && minor == 2) {
			continue
		}
		if hasBlackwell && major == 5 && minor >= 3 && !driverSupportsCUDA13(w) {
			continue
		}
		if j.RequiresOSL && len(rt.SupportedBackends) > 0 && !slices.ContainsFunc(rt.SupportedBackends, func(b string) bool {
			return !strings.HasPrefix(strings.ToUpper(b), "METAL")
		}) {
			continue
		}
		if kind == protocol.TaskRenderSampleRange && (!rt.SupportsSampleSubset || !rt.HasOpenImageIO) {
			continue
		}
		if kind == protocol.TaskFinalizeMerge && (!rt.HasOpenImageIO ||
			(j.FinalizerProfile == protocol.FinalizerReplayVerified && !rt.HasReplayEngine)) {
			continue
		}
		return true
	}
	return false
}

func driverSupportsCUDA13(w protocol.WorkerRecord) bool {
	for _, g := range w.GPUDevices {
		if g.Enabled && blackwell(g) && g.DriverVersion != "" {
			branch, _, _ := strings.Cut(strings.TrimPrefix(g.DriverVersion, "R"), ".")
			if n, err := strconv.Atoi(branch); err != nil || n < 580 {
				return false
			}
		}
	}
	return true
}

// Rank prefers measured throughput, then available memory. IDs break ties.
func Rank(workers []protocol.WorkerRecord, engine protocol.RenderEngine) {
	slices.SortFunc(workers, func(a, b protocol.WorkerRecord) int {
		return cmp.Or(cmp.Compare(b.ThroughputEMA[string(engine)], a.ThroughputEMA[string(engine)]),
			cmp.Compare(b.AdmissionBudgetMB, a.AdmissionBudgetMB), cmp.Compare(a.WorkerID, b.WorkerID))
	})
}
