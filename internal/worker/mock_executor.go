// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

var (
	_ contracts.BlenderExecutor   = (*MockBlenderExecutor)(nil)
	_ contracts.WarmSessionHandle = (*MockWarmSessionHandle)(nil)
)

// MockHardwareProfile describes a realistic RayFlock worker hardware profile for L2/L3 testing.
type MockHardwareProfile struct {
	Name                string
	OS                  string
	Arch                string
	SessionType         string
	UnifiedMemory       bool
	SystemRAMMB         int64
	AdmissionBudgetMB   int64
	CPUCores            int
	BlenderVersion      string
	GPU                 protocol.GPUDeviceInfo
	Verified            protocol.VerifiedCapabilities
	DefaultTaskLatency  time.Duration
	DefaultWarmLatency  time.Duration
	ThroughputSamplesPS float64
}

// Exported realistic hardware profiles matching RayFlock's target workstation matrix.
var (
	ProfileBlackwell24GB = MockHardwareProfile{
		Name:              "blackwell-rtx-pro-4000-24gb",
		OS:                "windows",
		Arch:              "amd64",
		SessionType:       "interactive",
		UnifiedMemory:     false,
		SystemRAMMB:       65536,
		AdmissionBudgetMB: 22528,
		CPUCores:          24,
		BlenderVersion:    "5.3.1",
		GPU: protocol.GPUDeviceInfo{
			UUID:              "GPU-blackwell-4000-sff-0001",
			Name:              "NVIDIA RTX PRO 4000 Blackwell SFF Edition",
			Vendor:            "NVIDIA",
			Backend:           "OPTIX",
			TotalVRAMMB:       24467,
			FreeVRAMMB:        23800,
			DriverVersion:     "580.85.02",
			ComputeCapability: "sm_120",
			PowerLimitW:       70.0,
			PowerDrawW:        68.5,
			TemperatureC:      64.0,
			SwPowerCapActive:  true,
			Enabled:           true,
		},
		Verified: protocol.VerifiedCapabilities{
			CyclesVerified:        true,
			EEVEEVerified:         true,
			SupportsOSL:           true,
			SupportsOptiX:         true,
			SupportsVulkan:        true,
			GPURenderer:           "NVIDIA RTX PRO 4000 Blackwell SFF/Vulkan",
			AffinityFingerprint:   "windows-amd64-OPTIX-5.3",
			VerifiedBlenderSeries: []string{"5.3", "5.2", "4.5"},
		},
		DefaultTaskLatency:  15 * time.Millisecond,
		DefaultWarmLatency:  8 * time.Millisecond,
		ThroughputSamplesPS: 256.0,
	}

	ProfileMacStudio64GB = MockHardwareProfile{
		Name:              "mac-studio-m2-ultra-64gb",
		OS:                "darwin",
		Arch:              "arm64",
		SessionType:       "aqua_launchagent",
		UnifiedMemory:     true,
		SystemRAMMB:       65536,
		AdmissionBudgetMB: 40960,
		CPUCores:          24,
		BlenderVersion:    "5.3.1",
		GPU: protocol.GPUDeviceInfo{
			UUID:        "APPLE-M2-ULTRA-METAL-0",
			Name:        "Apple M2 Ultra (60-core Metal GPU)",
			Vendor:      "Apple",
			Backend:     "METAL",
			TotalVRAMMB: 45875,
			FreeVRAMMB:  42000,
			Enabled:     true,
		},
		Verified: protocol.VerifiedCapabilities{
			CyclesVerified:        true,
			EEVEEVerified:         true,
			SupportsOSL:           false, // OSL is not supported on Apple Metal
			SupportsMetalRT:       true,
			GPURenderer:           "Apple M2 Ultra Metal",
			AffinityFingerprint:   "darwin-arm64-METAL-5.3",
			VerifiedBlenderSeries: []string{"5.3", "5.2", "4.5"},
		},
		DefaultTaskLatency:  22 * time.Millisecond,
		DefaultWarmLatency:  12 * time.Millisecond,
		ThroughputSamplesPS: 160.0,
	}

	ProfileLaptop8GB = MockHardwareProfile{
		Name:              "laptop-rtx-8gb",
		OS:                "linux",
		Arch:              "amd64",
		SessionType:       "interactive",
		UnifiedMemory:     false,
		SystemRAMMB:       16384,
		AdmissionBudgetMB: 6144,
		CPUCores:          12,
		BlenderVersion:    "5.3.1",
		GPU: protocol.GPUDeviceInfo{
			UUID:              "GPU-laptop-8gb-0001",
			Name:              "NVIDIA GeForce RTX 4060 Laptop GPU",
			Vendor:            "NVIDIA",
			Backend:           "OPTIX",
			TotalVRAMMB:       8192,
			FreeVRAMMB:        7200,
			DriverVersion:     "580.65.01",
			ComputeCapability: "sm_89",
			PowerLimitW:       95.0,
			PowerDrawW:        72.0,
			TemperatureC:      74.0,
			Enabled:           true,
		},
		Verified: protocol.VerifiedCapabilities{
			CyclesVerified:        true,
			EEVEEVerified:         true,
			SupportsOSL:           true,
			SupportsOptiX:         true,
			SupportsVulkan:        true,
			GPURenderer:           "NVIDIA GeForce RTX 4060 Laptop GPU/Vulkan",
			AffinityFingerprint:   "linux-amd64-OPTIX-5.3",
			VerifiedBlenderSeries: []string{"5.3", "5.2", "4.5"},
		},
		DefaultTaskLatency:  40 * time.Millisecond,
		DefaultWarmLatency:  20 * time.Millisecond,
		ThroughputSamplesPS: 48.0,
	}
)

// MockFault defines an injectable failure or straggler slowdown for L2/L3 chaos tests.
type MockFault struct {
	ErrorClass     protocol.ErrorClass
	Detail         string
	ObservedVRAMMB int64
	Delay          time.Duration
	NoStrike       bool
}

// MockExecutorConfig configures a MockBlenderExecutor instance.
type MockExecutorConfig struct {
	WorkerID            string
	Hostname            string
	Profile             MockHardwareProfile
	TaskLatency         time.Duration
	WarmFrameLatency    time.Duration
	ProgressiveSteps    int   // Frames per SendDiff (default 2: draft + final)
	SimulatedPeakVRAMMB int64 // If > Profile.AdmissionBudgetMB, automatically triggers GPU_OOM
	ProbeError          error
	FaultInjector       func(spec protocol.TaskExecSpec) *MockFault
}

// MockBlenderExecutor is a fast, deterministic contracts.BlenderExecutor for L2/L3
// cluster simulation, chaos fault injection, and warm-session RFVF frame verification.
type MockBlenderExecutor struct {
	mu                  sync.RWMutex
	workerID            string
	hostname            string
	profile             MockHardwareProfile
	taskLatency         time.Duration
	warmFrameLatency    time.Duration
	progressiveSteps    int
	simulatedPeakVRAMMB int64
	probeError          error
	faultInjector       func(spec protocol.TaskExecSpec) *MockFault

	probeCalls    atomic.Int64
	taskCalls     atomic.Int64
	finalizeCalls atomic.Int64
	sessionCalls  atomic.Int64
}

// NewMockBlenderExecutor creates a deterministic MockBlenderExecutor for the given profile.
func NewMockBlenderExecutor(cfg MockExecutorConfig) *MockBlenderExecutor {
	p := cfg.Profile
	if p.Name == "" {
		p = ProfileBlackwell24GB
	}
	workerID := cfg.WorkerID
	if workerID == "" {
		workerID = "mock-" + p.Name
	}
	hostname := cfg.Hostname
	if hostname == "" {
		hostname = workerID + ".local"
	}
	taskLatency := cfg.TaskLatency
	if taskLatency <= 0 {
		taskLatency = p.DefaultTaskLatency
	}
	warmLatency := cfg.WarmFrameLatency
	if warmLatency <= 0 {
		warmLatency = p.DefaultWarmLatency
	}
	steps := cfg.ProgressiveSteps
	if steps <= 0 {
		steps = 2
	}
	return &MockBlenderExecutor{
		workerID:            workerID,
		hostname:            hostname,
		profile:             p,
		taskLatency:         taskLatency,
		warmFrameLatency:    warmLatency,
		progressiveSteps:    steps,
		simulatedPeakVRAMMB: cfg.SimulatedPeakVRAMMB,
		probeError:          cfg.ProbeError,
		faultInjector:       cfg.FaultInjector,
	}
}

// SetProbeError dynamically injects or clears a Probe failure.
func (m *MockBlenderExecutor) SetProbeError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.probeError = err
}

// SetTaskLatency dynamically overrides simulated task execution duration (useful for straggler tests).
func (m *MockBlenderExecutor) SetTaskLatency(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taskLatency = d
}

// SetSimulatedPeakVRAM dynamically overrides simulated peak VRAM usage (auto-triggers GPU_OOM if > budget).
func (m *MockBlenderExecutor) SetSimulatedPeakVRAM(vramMB int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.simulatedPeakVRAMMB = vramMB
}

// SetFaultInjector installs a dynamic chaos fault injector callback.
func (m *MockBlenderExecutor) SetFaultInjector(fn func(spec protocol.TaskExecSpec) *MockFault) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.faultInjector = fn
}

// CallCounts returns counters for test assertions.
func (m *MockBlenderExecutor) CallCounts() (probes, tasks, finalizes, sessions int64) {
	return m.probeCalls.Load(), m.taskCalls.Load(), m.finalizeCalls.Load(), m.sessionCalls.Load()
}

// Probe returns realistic NodeCapabilities derived from the configured profile.
func (m *MockBlenderExecutor) Probe(ctx context.Context) (protocol.NodeCapabilities, error) {
	m.probeCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return protocol.NodeCapabilities{}, err
	}

	m.mu.RLock()
	p := m.profile
	probeErr := m.probeError
	workerID := m.workerID
	hostname := m.hostname
	m.mu.RUnlock()

	caps := protocol.NodeCapabilities{
		WorkerID:          workerID,
		Hostname:          hostname,
		OS:                p.OS,
		Arch:              p.Arch,
		SessionType:       p.SessionType,
		UnifiedMemory:     p.UnifiedMemory,
		SystemRAMMB:       p.SystemRAMMB,
		AdmissionBudgetMB: p.AdmissionBudgetMB,
		CPUCores:          p.CPUCores,
		BlenderRuntimes: []protocol.BlenderRuntimeInfo{{
			Version:              p.BlenderVersion,
			BinaryPath:           "/mock/blender-" + p.BlenderVersion,
			SupportedBackends:    []string{p.GPU.Backend, "CPU"},
			SupportsSampleSubset: true,
			HasOpenImageIO:       true,
			HasReplayEngine:      true,
		}},
		GPUDevices: []protocol.GPUDeviceInfo{p.GPU},
		Verified:   p.Verified,
	}

	if probeErr != nil {
		caps.Verified.CyclesVerified = false
		caps.Verified.EEVEEVerified = false
		return caps, probeErr
	}
	return caps, nil
}

// RunTask simulates Cycles/EEVEE rendering with progress callbacks, VRAM OOM checks,
// injectable chaos faults, and deterministic synthetic EXR/PNG output generation.
func (m *MockBlenderExecutor) RunTask(
	ctx context.Context,
	spec protocol.TaskExecSpec,
	onProgress func(protocol.TaskProgress),
) (protocol.TaskExecResult, error) {
	m.taskCalls.Add(1)
	started := time.Now()

	m.mu.RLock()
	p := m.profile
	latency := m.taskLatency
	simVRAM := m.simulatedPeakVRAMMB
	injector := m.faultInjector
	m.mu.RUnlock()

	// Check dynamic fault injector first.
	if injector != nil {
		if fault := injector(spec); fault != nil {
			if fault.Delay > 0 {
				if err := sleepCtx(ctx, fault.Delay); err != nil {
					return protocol.TaskExecResult{
							DurationMS:  time.Since(started).Milliseconds(),
							ErrorClass:  protocol.ErrClassCanceled,
							ErrorDetail: "task canceled during injected delay",
						}, &TaskExecError{
							Class:    protocol.ErrClassCanceled,
							Detail:   "task canceled during injected delay",
							NoStrike: true,
							Cause:    err,
						}
				}
			}
			if fault.ErrorClass != "" {
				return protocol.TaskExecResult{
						PeakVRAMMB:  fault.ObservedVRAMMB,
						DurationMS:  time.Since(started).Milliseconds(),
						ErrorClass:  fault.ErrorClass,
						ErrorDetail: fault.Detail,
					}, &TaskExecError{
						Class:          fault.ErrorClass,
						Detail:         fault.Detail,
						ObservedVRAMMB: fault.ObservedVRAMMB,
						NoStrike:       fault.NoStrike,
					}
			}
		}
	}

	// Derive simulated VRAM demand from explicit override or job spec hint.
	peakVRAM := simVRAM
	if peakVRAM <= 0 {
		if spec.Job.MinVRAMMB > 0 {
			peakVRAM = spec.Job.MinVRAMMB
		} else {
			peakVRAM = 2048
		}
	}
	if p.AdmissionBudgetMB > 0 && peakVRAM > p.AdmissionBudgetMB {
		detail := fmt.Sprintf("simulated GPU OOM on %s: scene requires %d MB > budget %d MB", p.Name, peakVRAM, p.AdmissionBudgetMB)
		return protocol.TaskExecResult{
				PeakVRAMMB:  peakVRAM,
				DurationMS:  time.Since(started).Milliseconds(),
				ErrorClass:  protocol.ErrClassGPUOOM,
				ErrorDetail: detail,
			}, &TaskExecError{
				Class:          protocol.ErrClassGPUOOM,
				Detail:         detail,
				ObservedVRAMMB: peakVRAM,
			}
	}

	// Simulate progressive work in 3 slices so cancellation & progress reporting behave realistically.
	totalSamples := spec.Task.SampleCount
	if totalSamples <= 0 {
		totalSamples = spec.Job.Spec.Samples
	}
	if totalSamples <= 0 {
		totalSamples = 32
	}
	const chunks = 3
	stepDelay := latency / chunks
	for i := 1; i <= chunks; i++ {
		if stepDelay > 0 {
			if err := sleepCtx(ctx, stepDelay); err != nil {
				return protocol.TaskExecResult{
						DurationMS:  time.Since(started).Milliseconds(),
						ErrorClass:  protocol.ErrClassCanceled,
						ErrorDetail: "mock render canceled",
					}, &TaskExecError{
						Class:    protocol.ErrClassCanceled,
						Detail:   "mock render canceled",
						NoStrike: true,
						Cause:    err,
					}
			}
		} else if err := ctx.Err(); err != nil {
			return protocol.TaskExecResult{
					DurationMS:  time.Since(started).Milliseconds(),
					ErrorClass:  protocol.ErrClassCanceled,
					ErrorDetail: "mock render canceled",
				}, &TaskExecError{
					Class:    protocol.ErrClassCanceled,
					Detail:   "mock render canceled",
					NoStrike: true,
					Cause:    err,
				}
		}
		if onProgress != nil {
			done := (totalSamples * i) / chunks
			onProgress(protocol.TaskProgress{
				TaskID:          spec.Task.TaskID,
				LeaseGeneration: spec.Task.LeaseGeneration,
				SamplesDone:     done,
				SamplesTotal:    totalSamples,
				ProgressPct:     float64(i) * 100.0 / float64(chunks),
				PeakVRAMMB:      peakVRAM,
				ElapsedMS:       time.Since(started).Milliseconds(),
			})
		}
	}

	outDir := spec.OutputDir
	if outDir == "" {
		var err error
		outDir, err = os.MkdirTemp("", "rayflock-mock-out-*")
		if err != nil {
			return protocol.TaskExecResult{}, err
		}
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return protocol.TaskExecResult{}, err
	}

	var outPath string
	var payload []byte
	var passes []string
	if spec.Task.Kind == protocol.TaskRenderSampleRange || spec.Task.Kind == protocol.TaskScoutFrame || spec.Job.Spec.OutputFormat == "OPEN_EXR_MULTILAYER" {
		outPath = filepath.Join(outDir, fmt.Sprintf("slice_f%04d_s%d_%d.exr", spec.Task.FrameNum, spec.Task.SampleStart, spec.Task.SampleCount))
		payload = synthEXRBytes(fmt.Sprintf("%s:%s:%d:%d:%d", spec.Job.JobID, spec.Task.TaskID, spec.Task.FrameNum, spec.Task.SampleStart, spec.Task.SampleCount))
		passes = []string{"ViewLayer.Combined", "ViewLayer.Denoising Albedo", "ViewLayer.Denoising Normal", "ViewLayer.Depth"}
	} else {
		outPath = filepath.Join(outDir, fmt.Sprintf("frame_%04d.png", spec.Task.FrameNum))
		payload = synthPNGBytes(64, 36, byte(spec.Task.FrameNum+1))
		passes = []string{"ViewLayer.Combined"}
	}
	if err := os.WriteFile(outPath, payload, 0o644); err != nil {
		return protocol.TaskExecResult{}, err
	}

	durMS := time.Since(started).Milliseconds()
	if durMS <= 0 {
		durMS = 1
	}
	return protocol.TaskExecResult{
		OutputPath:    outPath,
		Passes:        passes,
		PeakVRAMMB:    peakVRAM,
		DurationMS:    durMS,
		SamplesPerSec: p.ThroughputSamplesPS,
	}, nil
}

// RunFinalize verifies input slice files exist and produces deterministic merged EXR + final image outputs.
func (m *MockBlenderExecutor) RunFinalize(ctx context.Context, spec protocol.FinalizeExecSpec) (protocol.FinalizeResult, error) {
	m.finalizeCalls.Add(1)
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return protocol.FinalizeResult{}, err
	}
	if len(spec.Slices) == 0 {
		return protocol.FinalizeResult{}, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: "finalize requires at least one slice",
		}
	}
	for _, s := range spec.Slices {
		if _, err := os.Stat(s.EXRPath); err != nil {
			return protocol.FinalizeResult{}, &TaskExecError{
				Class:  protocol.ErrClassFatal,
				Detail: fmt.Sprintf("missing slice EXR %q: %v", s.EXRPath, err),
				Cause:  err,
			}
		}
	}

	outDir := spec.OutputDir
	if outDir == "" {
		var err error
		outDir, err = os.MkdirTemp("", "rayflock-mock-fin-*")
		if err != nil {
			return protocol.FinalizeResult{}, err
		}
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return protocol.FinalizeResult{}, err
	}

	mergedPath := filepath.Join(outDir, "merged.exr")
	if err := os.WriteFile(mergedPath, synthEXRBytes(fmt.Sprintf("merged:%s:%d", spec.Job.JobID, len(spec.Slices))), 0o644); err != nil {
		return protocol.FinalizeResult{}, err
	}

	method := "REPLAY_ENGINE"
	finalPath := filepath.Join(outDir, "final.png")
	if spec.Job.FinalizerProfile == protocol.FinalizerLinearMaster || spec.OutputFormat == "OPEN_EXR_MULTILAYER" {
		method = "LINEAR_OIIO"
		finalPath = mergedPath
	} else {
		if err := os.WriteFile(finalPath, synthPNGBytes(64, 36, byte(len(spec.Slices))), 0o644); err != nil {
			return protocol.FinalizeResult{}, err
		}
	}

	durMS := time.Since(started).Milliseconds()
	if durMS <= 0 {
		durMS = 1
	}
	return protocol.FinalizeResult{
		MergedEXRPath:   mergedPath,
		FinalOutputPath: finalPath,
		FinalizerMethod: method,
		DurationMS:      durMS,
	}, nil
}

// StartWarmSession returns a deterministic MockWarmSessionHandle that emits real
// RFVF frames and RFVT tiles honoring revision preemption and CancelRevision.
func (m *MockBlenderExecutor) StartWarmSession(ctx context.Context, spec protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
	m.sessionCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	warmLatency := m.warmFrameLatency
	steps := m.progressiveSteps
	m.mu.RUnlock()

	w := spec.ResolutionX
	if w <= 0 {
		w = 640
	}
	h := spec.ResolutionY
	if h <= 0 {
		h = 360
	}

	handle := &MockWarmSessionHandle{
		sessionID:   spec.Session.SessionID,
		width:       uint16(w),
		height:      uint16(h),
		frameDelay:  warmLatency,
		steps:       steps,
		latestEpoch: spec.Session.Epoch,
		frames:      make(chan []byte, 16),
		triggerCh:   make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
	}
	if handle.latestEpoch == 0 {
		handle.latestEpoch = 1
	}

	handle.wg.Add(1)
	go handle.renderLoop()

	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = handle.Close()
			case <-handle.doneCh:
			}
		}()
	}

	return handle, nil
}

// MockWarmSessionHandle simulates a warm Blender live-viewport daemon with monotonic
// (epoch, rev) preemption and CancelRevision suppression.
type MockWarmSessionHandle struct {
	sessionID  string
	width      uint16
	height     uint16
	frameDelay time.Duration
	steps      int

	mu            sync.Mutex
	latestEpoch   uint64
	latestRev     uint64
	tileSamples   int
	canceledEpoch uint64
	canceledRev   uint64
	pendingDiff   *protocol.SessionDiff
	activeCancel  context.CancelFunc
	closed        bool

	frames    chan []byte
	triggerCh chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// SendDiff queues a new monotonic revision and preempts any lower-revision in-flight render.
func (h *MockWarmSessionHandle) SendDiff(ctx context.Context, diff protocol.SessionDiff) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("warm session closed")
	}
	epoch := diff.Epoch
	if epoch == 0 {
		epoch = h.latestEpoch
	}
	// Ignore stale (epoch, rev) strictly behind latest seen revision.
	if epoch < h.latestEpoch || (epoch == h.latestEpoch && diff.Rev < h.latestRev) {
		h.mu.Unlock()
		return nil
	}
	diff.Epoch = epoch
	if diff.Tile != nil {
		if diff.Samples != nil {
			h.tileSamples = *diff.Samples
		} else if h.tileSamples != 0 {
			diff.Samples = new(h.tileSamples)
		}
	}
	h.latestEpoch = epoch
	h.latestRev = diff.Rev
	diffCopy := diff
	h.pendingDiff = &diffCopy
	if h.activeCancel != nil {
		h.activeCancel()
	}
	h.mu.Unlock()

	select {
	case h.triggerCh <- struct{}{}:
	default:
	}
	return nil
}

// CancelRevision immediately aborts any in-flight or pending render with (epoch, rev) <= target.
func (h *MockWarmSessionHandle) CancelRevision(ctx context.Context, epoch uint64, rev uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	if epoch > h.canceledEpoch || (epoch == h.canceledEpoch && rev > h.canceledRev) {
		h.canceledEpoch = epoch
		h.canceledRev = rev
	}
	if h.pendingDiff != nil && isSuperseded(h.pendingDiff.Epoch, h.pendingDiff.Rev, epoch, rev) {
		h.pendingDiff = nil
	}
	if h.activeCancel != nil && isSuperseded(h.latestEpoch, h.latestRev, epoch, rev) {
		h.activeCancel()
	}
	return nil
}

// Frames returns the channel of encoded viewport frames.
func (h *MockWarmSessionHandle) Frames() <-chan []byte {
	return h.frames
}

// Close shuts down the mock warm session and closes Frames().
func (h *MockWarmSessionHandle) Close() error {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		if h.activeCancel != nil {
			h.activeCancel()
		}
		h.mu.Unlock()
		close(h.doneCh)
		h.wg.Wait()
		close(h.frames)
	})
	return nil
}

func (h *MockWarmSessionHandle) renderLoop() {
	defer h.wg.Done()
	for {
		select {
		case <-h.doneCh:
			return
		case <-h.triggerCh:
			for {
				h.mu.Lock()
				if h.closed || h.pendingDiff == nil {
					h.mu.Unlock()
					break
				}
				diff := *h.pendingDiff
				h.pendingDiff = nil
				renderCtx, cancel := context.WithCancel(context.Background())
				h.activeCancel = cancel
				h.mu.Unlock()

				h.renderDiff(renderCtx, diff)

				cancel()
				h.mu.Lock()
				h.activeCancel = nil
				h.mu.Unlock()
			}
		}
	}
}

func (h *MockWarmSessionHandle) renderDiff(ctx context.Context, diff protocol.SessionDiff) {
	started := time.Now()
	w := h.width
	height := h.height
	if diff.ResolutionX != nil && *diff.ResolutionX > 0 {
		w = uint16(*diff.ResolutionX)
	}
	if diff.ResolutionY != nil && *diff.ResolutionY > 0 {
		height = uint16(*diff.ResolutionY)
	}
	targetSamples := uint32(16)
	if diff.Samples != nil && *diff.Samples > 0 {
		targetSamples = uint32(*diff.Samples)
	}

	steps := h.steps
	if steps < 1 || diff.Tile != nil {
		steps = 1
	}

	for step := 1; step <= steps; step++ {
		if h.frameDelay > 0 {
			if err := sleepCtx(ctx, h.frameDelay); err != nil {
				return
			}
		}

		// Re-check cancellation and monotonic preemption right before emitting.
		h.mu.Lock()
		aborted := h.closed ||
			isSuperseded(diff.Epoch, diff.Rev, h.canceledEpoch, h.canceledRev) ||
			diff.Epoch < h.latestEpoch ||
			(diff.Epoch == h.latestEpoch && diff.Rev < h.latestRev)
		h.mu.Unlock()
		if aborted || ctx.Err() != nil {
			return
		}

		samplesDone := uint32((int(targetSamples) * step) / steps)
		if samplesDone == 0 {
			samplesDone = 1
		}
		flags := protocol.FrameFlagDisplayReferred
		if step == steps {
			flags |= protocol.FrameFlagFinal | protocol.FrameFlagDenoised
		}

		hdr := protocol.BinaryFrameHeader{
			Version:       protocol.RFVFVersion,
			Codec:         protocol.FrameCodecPNGSDR8,
			Flags:         flags,
			Epoch:         uint32(diff.Epoch),
			Rev:           diff.Rev,
			SamplesDone:   samplesDone,
			SamplesTarget: targetSamples,
			Width:         w,
			Height:        height,
			ElapsedMS:     uint32(time.Since(started).Milliseconds()),
		}
		seed := byte((diff.Rev + uint64(step)) % 251)
		var raw []byte
		var err error
		if t := diff.Tile; t != nil {
			hdr.Width, hdr.Height = uint16(t.Width), uint16(t.Height)
			raw, err = protocol.EncodeTileFrame(protocol.TileFrameHeader{
				BinaryFrameHeader: hdr, TileID: uint16(t.TileID), TotalTiles: uint16(t.TotalTiles),
				TileX: uint16(t.X), TileY: uint16(t.Y), CanvasW: uint16(t.CanvasW), CanvasH: uint16(t.CanvasH),
				WorkerSlot: uint8(t.WorkerSlot),
			}, synthPNGBytes(t.Width, t.Height, seed))
		} else {
			raw, err = protocol.EncodeBinaryFrame(hdr, synthPNGBytes(16, 16, seed))
		}
		if err != nil {
			return
		}

		select {
		case h.frames <- raw:
		case <-ctx.Done():
			return
		case <-h.doneCh:
			return
		}
	}
}

func isSuperseded(epoch, rev, cancelEpoch, cancelRev uint64) bool {
	if cancelEpoch == 0 {
		return false
	}
	if epoch < cancelEpoch {
		return true
	}
	return epoch == cancelEpoch && rev <= cancelRev
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func synthEXRBytes(tag string) []byte {
	buf := make([]byte, 128)
	// OpenEXR magic header: 0x76 0x2f 0x31 0x01 + version 2
	copy(buf[:8], []byte{0x76, 0x2f, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00})
	copy(buf[8:], []byte("RAYFLOCK_MOCK_EXR:"+tag))
	return buf
}

func synthPNGBytes(w, h int, seed byte) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: byte((x*7 + int(seed)*13) % 256),
				G: byte((y*11 + int(seed)*17) % 256),
				B: byte(((x + y) * 5) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
