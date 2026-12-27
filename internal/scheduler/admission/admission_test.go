// SPDX-License-Identifier: Apache-2.0
package admission

import (
	"testing"
	"time"

	p "github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestEligibility(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		want   bool
		change func(*p.WorkerRecord, *p.Job)
	}{
		{"ready", true, func(*p.WorkerRecord, *p.Job) {}},
		{"detected", false, func(w *p.WorkerRecord, _ *p.Job) { w.Status = p.WorkerDetected }},
		{"force_paused", false, func(w *p.WorkerRecord, _ *p.Job) { w.LocalOverrideMode = "force_paused" }},
		{"drain", false, func(w *p.WorkerRecord, _ *p.Job) { w.LocalOverrideMode = "drain" }},
		{"idle_paused", false, func(w *p.WorkerRecord, _ *p.Job) { w.LocalOverrideMode = "idle_paused" }},
		{"slot allowed", true, func(w *p.WorkerRecord, _ *p.Job) {
			w.ScheduleGrid = p.ScheduleGrid{"wed": make([]bool, 48)}
			w.ScheduleGrid["wed"][25] = true
		}},
		{"slot denied", false, func(w *p.WorkerRecord, _ *p.Job) {
			w.ScheduleGrid = p.ScheduleGrid{"wed": make([]bool, 48)}
			w.ScheduleGrid["wed"][24] = true
		}},
		{"missing day", false, func(w *p.WorkerRecord, _ *p.Job) { w.ScheduleGrid = p.ScheduleGrid{"mon": make([]bool, 48)} }},
		{"owner override", true, func(w *p.WorkerRecord, _ *p.Job) {
			w.LocalOverrideMode = "force_active"
			w.ScheduleGrid = p.ScheduleGrid{"wed": make([]bool, 48)}
		}},
		{"budget", false, func(w *p.WorkerRecord, j *p.Job) { j.MinVRAMMB = w.AdmissionBudgetMB + 1 }},
		{"scout", false, func(w *p.WorkerRecord, j *p.Job) { j.ScoutPeakVRAMMB = w.AdmissionBudgetMB + 1 }},
		{"UMA critical", false, func(w *p.WorkerRecord, _ *p.Job) { w.UMAPressureLevel = "critical" }},
		{"ECC", false, func(w *p.WorkerRecord, _ *p.Job) { w.GPUDevices[0].ECCUncorrectedErrors = 1 }},
		{"disabled ECC", true, func(w *p.WorkerRecord, _ *p.Job) {
			w.GPUDevices = append(w.GPUDevices, p.GPUDeviceInfo{ECCUncorrectedErrors: 1})
		}},
		{"wrong version", false, func(_ *p.WorkerRecord, j *p.Job) { j.BlenderVersion = "5.2.0" }},
		{"patch exact", false, func(_ *p.WorkerRecord, j *p.Job) { j.BlenderVersion = "5.3.2" }},
		{"series", true, func(_ *p.WorkerRecord, j *p.Job) { j.BlenderVersion = "5.3" }},
		{"blocked", false, func(w *p.WorkerRecord, _ *p.Job) { w.BlenderRuntimes[0].BlockedReason = "unsupported" }},
		{"5.3.0", false, func(w *p.WorkerRecord, j *p.Job) {
			j.BlenderVersion = "5.3.0"
			w.BlenderRuntimes[0].Version = j.BlenderVersion
		}},
		{"4.2 Blackwell", false, func(w *p.WorkerRecord, j *p.Job) {
			j.BlenderVersion = "4.2.1"
			w.BlenderRuntimes[0].Version = j.BlenderVersion
		}},
		{"R570", false, func(w *p.WorkerRecord, _ *p.Job) { w.GPUDevices[0].DriverVersion = "570.0" }},
		{"OSL Metal", false, func(w *p.WorkerRecord, j *p.Job) { j.RequiresOSL = true; w.GPUDevices[0].Backend = "METAL" }},
		{"OSL unavailable", false, func(w *p.WorkerRecord, j *p.Job) { j.RequiresOSL = true; w.VerifiedCaps.SupportsOSL = false }},
		{"no autoexec", false, func(_ *p.WorkerRecord, j *p.Job) { j.AllowAutoexec = true }},
		{"autoexec enabled", true, func(w *p.WorkerRecord, j *p.Job) { w.AllowAutoexec = true; j.AllowAutoexec = true }},
		{"strict mismatch", false, func(_ *p.WorkerRecord, j *p.Job) { j.FidelityTier = p.FidelityStrict; j.AffinityFingerprint = "b" }},
		{"reference mismatch", false, func(_ *p.WorkerRecord, j *p.Job) { j.FidelityTier = p.FidelityReference; j.AffinityFingerprint = "b" }},
		{"reference match", true, func(_ *p.WorkerRecord, j *p.Job) { j.FidelityTier = p.FidelityReference; j.AffinityFingerprint = "a" }},
		{"EEVEE session zero", false, func(w *p.WorkerRecord, j *p.Job) { j.Engine = p.EngineEEVEE; w.SessionType = "service_session0" }},
		{"software rasterizer", false, func(w *p.WorkerRecord, j *p.Job) { j.Engine = p.EngineEEVEE; w.VerifiedCaps.SoftwareRasterizer = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := p.Job{BlenderVersion: "5.3.1", Engine: p.EngineCycles}
			w := p.WorkerRecord{Status: p.WorkerReady, AdmissionBudgetMB: 24000,
				BlenderRuntimes: []p.BlenderRuntimeInfo{{Version: "5.3.1"}},
				GPUDevices:      []p.GPUDeviceInfo{{Enabled: true, Backend: "OPTIX", ComputeCapability: "sm_120", DriverVersion: "580.1", SwPowerCapActive: true}},
				VerifiedCaps:    p.VerifiedCapabilities{CyclesVerified: true, EEVEEVerified: true, SupportsOSL: true, AffinityFingerprint: "a"}}
			tc.change(&w, &j)
			if got := Eligible(w, j, p.TaskRenderFrame, now); got != tc.want {
				t.Fatalf("eligible=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestTaskSpecificCapabilities(t *testing.T) {
	j := p.Job{BlenderVersion: "5.2.0", Engine: p.EngineCycles}
	w := p.WorkerRecord{Status: p.WorkerReady, VerifiedCaps: p.VerifiedCapabilities{CyclesVerified: true, SupportsOSL: true},
		BlenderRuntimes: []p.BlenderRuntimeInfo{{Version: j.BlenderVersion}}}
	now := time.Now()
	if Eligible(w, j, p.TaskRenderSampleRange, now) || Eligible(w, j, p.TaskFinalizeMerge, now) {
		t.Fatal("missing runtime features")
	}
	rt := &w.BlenderRuntimes[0]
	rt.SupportsSampleSubset = true
	if Eligible(w, j, p.TaskRenderSampleRange, now) {
		t.Fatal("sample range requires OpenImageIO")
	}
	rt.HasOpenImageIO = true
	if !Eligible(w, j, p.TaskRenderSampleRange, now) || !Eligible(w, j, p.TaskFinalizeMerge, now) {
		t.Fatal("capable worker excluded")
	}
	j.FinalizerProfile = p.FinalizerReplayVerified
	if Eligible(w, j, p.TaskFinalizeMerge, now) {
		t.Fatal("replay unavailable")
	}
	j.RequiresOSL = true
	rt.SupportedBackends = []string{"METAL"}
	if Eligible(w, j, p.TaskRenderFrame, now) {
		t.Fatal("Metal-only runtime")
	}
	rt.SupportedBackends = append(rt.SupportedBackends, "CPU")
	if !Eligible(w, j, p.TaskRenderFrame, now) {
		t.Fatal("CPU runtime excluded")
	}
	w.GPUDevices = []p.GPUDeviceInfo{{Backend: "OPTIX", Enabled: false}}
	if Eligible(w, j, p.TaskRenderFrame, now) {
		t.Fatal("all devices disabled")
	}
}
