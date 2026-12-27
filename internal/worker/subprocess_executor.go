// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

var (
	_ contracts.BlenderExecutor   = (*SubprocessBlenderExecutor)(nil)
	_ contracts.WarmSessionHandle = (*subprocessWarmSessionHandle)(nil)
)

const (
	// MaxStderrCaptureBytes bounds captured stderr tail to prevent memory blowup on noisy renders.
	MaxStderrCaptureBytes = 64 * 1024
)

// SubprocessExecutorConfig configures SubprocessBlenderExecutor.
type SubprocessExecutorConfig struct {
	WorkerID         string
	BlenderBinary    string
	ScriptsDir       string // Root directory containing runtime/, finalizer/, live_session/
	WorkDir          string
	OptiXCacheDir    string
	UserReserveMB    int64
	GraceTimeout     time.Duration
	Telemetry        *TelemetryCollector
	CPUOnly          bool // Explicitly disable GPU probing and execution.
	WarmReadyTimeout time.Duration
	WarmFrameStdout  bool // If true, read length-prefixed RFVF frames directly from stdout instead of TCP frame-addr
}

// SubprocessBlenderExecutor executes real headless Blender subprocesses under
// strict security flags (--background --factory-startup --disable-autoexec),
// scrubbed Python environment variables, cross-OS process-tree supervision,
// and hard hardware/software-rasterizer gates.
type SubprocessBlenderExecutor struct {
	cfg       SubprocessExecutorConfig
	telemetry *TelemetryCollector

	freeVRAMMu       sync.Mutex
	measuredFreeVRAM map[string]int64
}

// MeasuredFreeVRAM returns a snapshot of the most recent probe-measured free VRAM per GPU UUID
// (distinguishing an explicitly measured 0 MB from missing telemetry).
func (e *SubprocessBlenderExecutor) MeasuredFreeVRAM() map[string]int64 {
	e.freeVRAMMu.Lock()
	defer e.freeVRAMMu.Unlock()
	return maps.Clone(e.measuredFreeVRAM)
}

// NewSubprocessBlenderExecutor constructs a production Blender subprocess executor.
func NewSubprocessBlenderExecutor(cfg SubprocessExecutorConfig) *SubprocessBlenderExecutor {
	if cfg.GraceTimeout <= 0 {
		cfg.GraceTimeout = defaultGraceTimeout
	}
	if cfg.WarmReadyTimeout <= 0 {
		cfg.WarmReadyTimeout = OptiXFirstCompileTimeout
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(os.TempDir(), "rayflock-worker")
	}
	if cfg.ScriptsDir == "" {
		cfg.ScriptsDir = locateDefaultBlenderScriptsDir()
	}
	tel := cfg.Telemetry
	if tel == nil {
		tel = NewTelemetryCollector(TelemetryConfig{OptiXCacheDir: cfg.OptiXCacheDir})
	}
	return &SubprocessBlenderExecutor{
		cfg:       cfg,
		telemetry: tel,
	}
}

// BuildBlenderArgs builds the canonical headless Blender argv.
// Invariant: ALWAYS includes --background and --factory-startup; ALWAYS includes
// --disable-autoexec unless allowAutoexec is explicitly true (which passes
// --enable-autoexec since Blender 5.x --factory-startup disables autoexec by default).
func BuildBlenderArgs(blendPath, scriptPath string, allowAutoexec bool, scriptArgs []string) []string {
	args := make([]string, 0, 8+len(scriptArgs))
	args = append(args, "--background", "--factory-startup", "--python-exit-code", "1")
	if allowAutoexec {
		args = append(args, "--enable-autoexec")
	} else {
		args = append(args, "--disable-autoexec")
	}
	if blendPath != "" {
		args = append(args, blendPath)
	}
	if scriptPath != "" {
		args = append(args, "--python", scriptPath)
	}
	if len(scriptArgs) > 0 {
		args = append(args, "--")
		args = append(args, scriptArgs...)
	}
	return args
}

// Probe inspects host hardware, NVIDIA/Metal GPU telemetry, and executes
// blender/runtime/probe_node.py to verify real Cycles/EEVEE readiness.
func (e *SubprocessBlenderExecutor) Probe(ctx context.Context) (protocol.NodeCapabilities, error) {
	return e.probe(ctx, nil)
}

func (e *SubprocessBlenderExecutor) probe(ctx context.Context, discovered []protocol.GPUDeviceInfo) (protocol.NodeCapabilities, error) {
	host := DetectHostSystemInfo(ctx, e.cfg.UserReserveMB)
	caps := protocol.NodeCapabilities{
		WorkerID:          e.cfg.WorkerID,
		Hostname:          host.Hostname,
		OS:                host.OS,
		Arch:              host.Arch,
		SessionType:       host.SessionType,
		UnifiedMemory:     host.UnifiedMemory,
		SystemRAMMB:       host.SystemRAMMB,
		AdmissionBudgetMB: host.AdmissionBudgetMB,
		CPUCores:          host.CPUCores,
	}

	// 1. Collect GPU hardware telemetry (Blackwell 70W SwPowerCap healthy, ECC/thermal checks).
	gpuReports, _ := e.telemetry.QueryGPUs(ctx)
	measuredFree := make(map[string]int64, len(gpuReports))
	hasBlackwell := false
	hasNvidia := false
	policy := launchOptionsFrom(ctx).policy
	for _, r := range gpuReports {
		if r.Device.UUID != "" && r.FreeVRAMMeasured {
			measuredFree[r.Device.UUID] = r.Device.FreeVRAMMB
		}
		if e.cfg.CPUOnly || !policy.allowsGPU(r.Device.UUID) {
			r.Device.Enabled = false
		}
		caps.GPUDevices = append(caps.GPUDevices, r.Device)
		if r.Device.Enabled && r.IsBlackwell {
			hasBlackwell = true
		}
		if r.Device.Enabled && strings.EqualFold(r.Device.Vendor, "NVIDIA") {
			hasNvidia = true
		}
		caps.Verified.ProbeNotes = append(caps.Verified.ProbeNotes, r.Advisories...)
	}
	if len(discovered) != 0 {
		caps.GPUDevices = discovered
	}
	backend := primaryBackend(caps)
	ids := selectedUUIDs(caps, backend)
	if !e.cfg.CPUOnly && len(caps.GPUDevices) != 0 {
		if err := checkRequestedGPUs(caps, policy); err != nil {
			return caps, err
		}
	}

	// 2. Locate Blender binary.
	blenderBin := e.resolveBlenderBinary("")
	if blenderBin == "" {
		return caps, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: "blender executable not found",
		}
	}

	// 3. Prepare probe workspace and execute blender/runtime/probe_node.py (ALWAYS --disable-autoexec).
	probeDir, err := os.MkdirTemp("", "rayflock-probe-*")
	if err != nil {
		return caps, err
	}
	defer func() { _ = os.RemoveAll(probeDir) }()
	probeOutPath := filepath.Join(probeDir, "probe_result.json")
	probeScript := filepath.Join(e.cfg.ScriptsDir, "runtime", "probe_node.py")

	extraEnv := map[string]string{}
	if hasNvidia {
		if cacheDir, cerr := e.telemetry.EnsureOptiXCacheDir(); cerr == nil {
			extraEnv["OPTIX_CACHE_PATH"] = cacheDir
		}
	}

	var stdoutBuf, stderrBuf tailBuffer
	stderrBuf.limit = MaxStderrCaptureBytes
	stdoutBuf.limit = MaxStderrCaptureBytes

	scriptArgs := []string{"--out", probeOutPath, "--work-dir", probeDir, "--device", backend}
	if len(ids) > 0 {
		scriptArgs = append(scriptArgs, "--gpu-uuids", strings.Join(ids, ","))
	}
	runProbe := func(runCtx context.Context) error {
		args := BuildBlenderArgs("", probeScript, false, scriptArgs)
		cmd := exec.Command(blenderBin, args...)
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf

		sp, serr := StartSupervisedCommand(runCtx, cmd, ProcessSupervisionOpts{
			GraceTimeout:   e.cfg.GraceTimeout,
			DisableEcoQoS:  true,
			PreventSleep:   false,
			ScrubPythonEnv: true,
			ExtraEnv:       extraEnv,
		})
		if serr != nil {
			return serr
		}
		defer func() { _ = sp.Close() }()
		return sp.Wait()
	}

	var waitErr error
	if hasNvidia {
		waitErr = e.telemetry.WithOptiXWarmupLock(ctx, runProbe)
	} else {
		waitErr = runProbe(ctx)
	}

	if waitErr != nil {
		exitCode, sig := extractExitInfo(waitErr)
		cls, detail := ClassifyExecError(ctx.Err(), exitCode, stderrBuf.String()+"\n"+stdoutBuf.String(), sig, false, host.UMAPressure)
		if cls == protocol.ErrClassSWRasterizer {
			caps.Verified.SoftwareRasterizer = true
			caps.Verified.EEVEEVerified = false
		}
		return caps, &TaskExecError{Class: cls, Detail: detail, Cause: waitErr}
	}

	// 4. Parse probe JSON (prefer output file, fallback to RAYFLOCK_PROBE_JSON: line in stdout).
	var parsed probeScriptOutput
	rawJSON, err := os.ReadFile(probeOutPath)
	if err != nil {
		rawJSON = extractPrefixedJSON(stdoutBuf.String(), "RAYFLOCK_PROBE_JSON:")
	}
	if len(rawJSON) == 0 {
		return caps, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: "probe_node.py exited 0 without producing probe JSON output",
		}
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		return caps, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: fmt.Sprintf("invalid probe_node.py JSON: %v", err),
			Cause:  err,
		}
	}

	// 5. Merge probe output and enforce hard platform gates.
	if len(parsed.BlenderRuntimes) > 0 {
		caps.BlenderRuntimes = parsed.BlenderRuntimes
	} else if parsed.BlenderVersion != "" {
		rt := protocol.BlenderRuntimeInfo{
			Version:              parsed.BlenderVersion,
			BinaryPath:           blenderBin,
			SupportedBackends:    parsed.SupportedBackends,
			SupportsSampleSubset: parsed.SupportsSampleSubset,
			HasOpenImageIO:       parsed.HasOpenImageIO,
			HasReplayEngine:      parsed.HasReplayEngine,
		}
		caps.BlenderRuntimes = []protocol.BlenderRuntimeInfo{rt}
	}

	// Enforce Blackwell Blender version gate (block 5.3.0 and < 4.4.0).
	if hasBlackwell {
		for i := range caps.BlenderRuntimes {
			if blocked, reason := IsBlackwellBlockedBlenderVersion(caps.BlenderRuntimes[i].Version); blocked {
				caps.BlenderRuntimes[i].BlockedReason = reason
				caps.Verified.ProbeNotes = append(caps.Verified.ProbeNotes, "BLOCKED: "+reason)
			}
		}
	}

	if len(caps.GPUDevices) == 0 && len(parsed.GPUDevices) > 0 {
		for _, gpu := range parsed.GPUDevices {
			if strings.EqualFold(gpu.Backend, "CPU") {
				continue
			}
			gpu.Enabled = gpu.Enabled && !e.cfg.CPUOnly && policy.allowsGPU(gpu.UUID)
			caps.GPUDevices = append(caps.GPUDevices, gpu)
		}
		// Blender may be the first source of device data (e.g. HIP).
		if backend == "CPU" && primaryBackend(caps) != "CPU" {
			return e.probe(ctx, caps.GPUDevices)
		}
	}
	if !e.cfg.CPUOnly && backend == "CPU" && len(policy.EnabledGPUUUIDs) > 0 {
		return caps, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "requested GPUs unavailable"}
	}
	caps.Verified.CyclesVerified = parsed.Verified.CyclesVerified
	caps.Verified.EEVEEVerified = parsed.Verified.EEVEEVerified && !e.cfg.CPUOnly
	caps.Verified.SupportsOSL = parsed.Verified.SupportsOSL
	caps.Verified.SupportsMetalRT = parsed.Verified.SupportsMetalRT
	caps.Verified.SupportsOptiX = parsed.Verified.SupportsOptiX
	caps.Verified.SupportsVulkan = parsed.Verified.SupportsVulkan
	caps.Verified.GPURenderer = parsed.Verified.GPURenderer
	caps.Verified.SoftwareRasterizer = parsed.Verified.SoftwareRasterizer
	caps.Verified.AffinityFingerprint = parsed.Verified.AffinityFingerprint
	caps.Verified.VerifiedBlenderSeries = parsed.Verified.VerifiedBlenderSeries
	caps.Verified.ProbeNotes = append(caps.Verified.ProbeNotes, parsed.Verified.ProbeNotes...)

	// Windows Session 0 hard gate: mask EEVEE to Cycles-only.
	if host.IsSession0 {
		caps.Verified.EEVEEVerified = false
		caps.Verified.ProbeNotes = append(caps.Verified.ProbeNotes, "Windows Session 0 detected: EEVEE/Vulkan masked to Cycles-only")
	}

	// Software rasterizer hard gate.
	if caps.Verified.SoftwareRasterizer {
		caps.Verified.EEVEEVerified = false
		return caps, &TaskExecError{
			Class:  protocol.ErrClassSWRasterizer,
			Detail: fmt.Sprintf("software rasterizer rejected (%s)", caps.Verified.GPURenderer),
		}
	}

	if (parsed.OK != nil && !*parsed.OK) || (parsed.DeviceBackend != "" && !strings.EqualFold(parsed.DeviceBackend, backend)) || (backend != "CPU" && !caps.Verified.CyclesVerified) {
		return caps, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "Cycles probe failed for selected backend " + backend}
	}
	for i, g := range caps.GPUDevices {
		if !strings.EqualFold(g.Backend, backend) {
			caps.GPUDevices[i].Enabled = false
		}
	}

	policy.VRAMReservedUserMB = max(policy.VRAMReservedUserMB, e.cfg.UserReserveMB)
	e.freeVRAMMu.Lock()
	e.measuredFreeVRAM = maps.Clone(measuredFree)
	e.freeVRAMMu.Unlock()
	caps.AdmissionBudgetMB = admissionBudget(caps, policy, measuredFree)

	// Ensure AffinityFingerprint is populated.
	if caps.Verified.AffinityFingerprint == "" {
		series := "unknown"
		if len(caps.BlenderRuntimes) > 0 && caps.BlenderRuntimes[0].Version != "" {
			series = caps.BlenderRuntimes[0].Version
		}
		caps.Verified.AffinityFingerprint = fmt.Sprintf("%s-%s-%s-%s", caps.OS, caps.Arch, backend, series)
	}

	return caps, nil
}

func checkRequestedGPUs(caps protocol.NodeCapabilities, policy OwnerPolicyConfig) error {
	backend := primaryBackend(caps)
	for _, id := range policy.EnabledGPUUUIDs {
		if !slices.ContainsFunc(caps.GPUDevices, func(g protocol.GPUDeviceInfo) bool {
			return g.Enabled && g.UUID == id && strings.EqualFold(backend, g.Backend)
		}) {
			return &TaskExecError{Class: protocol.ErrClassFatal, Detail: "requested GPU unavailable: " + id}
		}
	}
	return nil
}

type probeScriptOutput struct {
	OK                   *bool                         `json:"ok"`
	DeviceBackend        string                        `json:"device_backend"`
	BlenderVersion       string                        `json:"blender_version"`
	SupportedBackends    []string                      `json:"supported_backends"`
	SupportsSampleSubset bool                          `json:"supports_sample_subset"`
	HasOpenImageIO       bool                          `json:"has_openimageio"`
	HasReplayEngine      bool                          `json:"has_replay_engine"`
	BlenderRuntimes      []protocol.BlenderRuntimeInfo `json:"blender_runtimes"`
	GPUDevices           []protocol.GPUDeviceInfo      `json:"gpu_devices"`
	Verified             protocol.VerifiedCapabilities `json:"verified"`
}

// RunTask executes SCOUT_FRAME, RENDER_SAMPLE_RANGE, or RENDER_FRAME in a supervised
// headless Blender subprocess.
func (e *SubprocessBlenderExecutor) RunTask(
	ctx context.Context,
	spec protocol.TaskExecSpec,
	onProgress func(protocol.TaskProgress),
) (protocol.TaskExecResult, error) {
	if err := requireBlendFile(spec.BlendPath); err != nil {
		return protocol.TaskExecResult{}, err
	}
	var scriptRel string
	switch spec.Task.Kind {
	case protocol.TaskRenderSampleRange:
		scriptRel = filepath.Join("runtime", "render_slice.py")
	case protocol.TaskScoutFrame, protocol.TaskRenderFrame:
		scriptRel = filepath.Join("runtime", "render_frame.py")
	default:
		return protocol.TaskExecResult{
			ErrorClass:  protocol.ErrClassFatal,
			ErrorDetail: fmt.Sprintf("unsupported task kind %q for RunTask", spec.Task.Kind),
		}, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: fmt.Sprintf("unsupported task kind %q for RunTask", spec.Task.Kind),
		}
	}

	blenderBin := e.resolveBlenderBinary(spec.BlenderBinary)
	if blenderBin == "" {
		return protocol.TaskExecResult{
			ErrorClass:  protocol.ErrClassFatal,
			ErrorDetail: "blender executable not found",
		}, &TaskExecError{Class: protocol.ErrClassFatal, Detail: "blender executable not found"}
	}

	if err := os.MkdirAll(spec.OutputDir, 0o755); err != nil {
		return protocol.TaskExecResult{}, fmt.Errorf("mkdir output_dir: %w", err)
	}

	specPath := filepath.Join(spec.OutputDir, "task_spec.json")
	resultPath := filepath.Join(spec.OutputDir, "task_result.json")
	if err := clearResult(resultPath); err != nil {
		return protocol.TaskExecResult{}, err
	}
	specBytes, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return protocol.TaskExecResult{}, err
	}
	if err := os.WriteFile(specPath, specBytes, 0o600); err != nil {
		return protocol.TaskExecResult{}, err
	}

	scriptPath := filepath.Join(e.cfg.ScriptsDir, scriptRel)
	extraEnv := make(map[string]string, len(spec.EnvOverrides)+2)
	for k, v := range spec.EnvOverrides {
		extraEnv[k] = v
	}
	useOptiX := strings.EqualFold(spec.DeviceBackend, "OPTIX")
	if useOptiX {
		if cacheDir, cerr := e.telemetry.EnsureOptiXCacheDir(); cerr == nil {
			extraEnv["OPTIX_CACHE_PATH"] = cacheDir
		}
	}

	started := time.Now()
	var res protocol.TaskExecResult
	var stderrBuf tailBuffer
	stderrBuf.limit = MaxStderrCaptureBytes
	var stdoutResultLine []byte

	runOnce := func(runCtx context.Context) error {
		if err := requireBlendFile(spec.BlendPath); err != nil {
			return err
		}
		args := BuildBlenderArgs(spec.BlendPath, scriptPath, spec.AllowAutoexec, []string{
			"--spec", specPath,
			"--result", resultPath,
		})
		cmd := exec.Command(blenderBin, args...)
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			return err
		}

		sp, err := StartSupervisedCommand(runCtx, cmd, ProcessSupervisionOpts{
			GraceTimeout:   e.cfg.GraceTimeout,
			DisableEcoQoS:  true,
			PreventSleep:   true,
			ScrubPythonEnv: true,
			ExtraEnv:       extraEnv,
		})
		if err != nil {
			return err
		}
		defer func() { _ = sp.Close() }()

		var ioWG sync.WaitGroup
		ioWG.Add(2)

		// Stream stdout for structured progress updates and fallback result JSON.
		go func() {
			defer ioWG.Done()
			scanner := bufio.NewScanner(stdoutPipe)
			scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for scanner.Scan() {
				line := scanner.Text()
				if raw, ok := cutAnyPrefix(line, "RAYFLOCK_PROGRESS_JSON:", "RAYFLOCK_PROGRESS:"); ok {
					var p protocol.TaskProgress
					if json.Unmarshal([]byte(strings.TrimSpace(raw)), &p) == nil {
						if p.TaskID == "" {
							p.TaskID = spec.Task.TaskID
						}
						if p.LeaseGeneration == 0 {
							p.LeaseGeneration = spec.Task.LeaseGeneration
						}
						if onProgress != nil {
							onProgress(p)
						}
					}
					continue
				}
				if raw, ok := cutAnyPrefix(line, "RAYFLOCK_RESULT_JSON:", "RAYFLOCK_RESULT:"); ok {
					stdoutResultLine = append([]byte(nil), []byte(strings.TrimSpace(raw))...)
					continue
				}
				// Fallback parser for native Blender Cycles stdout progress ("Sample 16/64").
				if onProgress != nil {
					if p, ok := parseBlenderSampleProgress(line, spec.Task.TaskID, spec.Task.LeaseGeneration, started); ok {
						onProgress(p)
					}
				}
			}
		}()

		// Capture bounded stderr tail.
		go func() {
			defer ioWG.Done()
			_, _ = io.Copy(&stderrBuf, stderrPipe)
		}()

		// Drain both pipes strictly before calling sp.Wait().
		ioWG.Wait()
		return sp.Wait()
	}

	var runErr error
	if useOptiX {
		runErr = e.telemetry.WithOptiXWarmupLock(ctx, runOnce)
	} else {
		runErr = runOnce(ctx)
	}

	elapsedMS := time.Since(started).Milliseconds()
	if runErr != nil {
		exitCode, sig := extractExitInfo(runErr)
		uma := ReadUMAPressure(context.Background())
		cls, detail := ClassifyExecError(ctx.Err(), exitCode, stderrBuf.String(), sig, false, uma)
		res.DurationMS = elapsedMS
		res.ErrorClass = cls
		res.ErrorDetail = detail
		return res, &TaskExecError{
			Class:    cls,
			Detail:   detail,
			NoStrike: cls == protocol.ErrClassCanceled || cls == protocol.ErrClassUserYield,
			Cause:    runErr,
		}
	}

	if err := readResult(resultPath, stdoutResultLine, &res); err != nil {
		return res, err
	}
	if err := verifyOutput(res.OutputPath, spec.OutputDir, spec.SandboxDir); err != nil {
		return res, err
	}
	for _, file := range res.FileOutputPaths {
		if err := verifyOutput(file, spec.OutputDir); err != nil {
			return res, err
		}
	}
	if res.DurationMS == 0 {
		res.DurationMS = elapsedMS
	}
	return res, nil
}

// RunFinalize executes the two-stage Finalizer pipeline:
// 1. blender/finalizer/merge_exr_oiio.py (pass-aware multi-part FP64 OpenImageIO merge, always --disable-autoexec)
// 2. blender/finalizer/replay_finalize.py (ReplayEngine compositor + AgX/OCIO + File Output redirection)
func (e *SubprocessBlenderExecutor) RunFinalize(ctx context.Context, spec protocol.FinalizeExecSpec) (protocol.FinalizeResult, error) {
	if err := requireBlendFile(spec.BlendPath); err != nil {
		return protocol.FinalizeResult{}, err
	}
	if len(spec.Slices) == 0 {
		return protocol.FinalizeResult{}, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: "finalize spec requires at least one EXR slice",
		}
	}
	blenderBin := e.resolveBlenderBinary(spec.BlenderBinary)
	if blenderBin == "" {
		return protocol.FinalizeResult{}, &TaskExecError{
			Class:  protocol.ErrClassFatal,
			Detail: "blender executable not found",
		}
	}
	if err := os.MkdirAll(spec.OutputDir, 0o755); err != nil {
		return protocol.FinalizeResult{}, fmt.Errorf("mkdir finalize output_dir: %w", err)
	}

	started := time.Now()
	mergedEXR := filepath.Join(spec.OutputDir, "merged.exr")
	mergeSpecPath := filepath.Join(spec.OutputDir, "merge_spec.json")
	mergeResPath := filepath.Join(spec.OutputDir, "merge_result.json")

	if err := clearResult(mergedEXR); err != nil {
		return protocol.FinalizeResult{}, err
	}
	mergePayload := map[string]any{
		"slices":          spec.Slices,
		"merged_exr_path": mergedEXR,
		"output_dir":      spec.OutputDir,
		"job_id":          spec.Job.JobID,
		"frame_num":       spec.Task.FrameNum,
	}
	b, err := json.MarshalIndent(mergePayload, "", "  ")
	if err != nil {
		return protocol.FinalizeResult{}, err
	}
	if err := os.WriteFile(mergeSpecPath, b, 0o600); err != nil {
		return protocol.FinalizeResult{}, err
	}

	// Stage 1: merge_exr_oiio.py (NEVER needs autoexec).
	mergeScript := filepath.Join(e.cfg.ScriptsDir, "finalizer", "merge_exr_oiio.py")
	if _, err := e.runSimpleBlenderScript(ctx, blenderBin, "", mergeScript, false, []string{
		"--spec", mergeSpecPath,
		"--result", mergeResPath,
	}); err != nil {
		return protocol.FinalizeResult{}, err
	}

	if err := verifyOutput(mergedEXR, spec.OutputDir); err != nil {
		return protocol.FinalizeResult{}, err
	}
	res := protocol.FinalizeResult{MergedEXRPath: mergedEXR}

	// Stage 2: replay_finalize.py unless LINEAR_MASTER linear-EXR-only profile is requested.
	if spec.Job.FinalizerProfile != protocol.FinalizerLinearMaster {
		replaySpecPath := filepath.Join(spec.OutputDir, "replay_spec.json")
		replayResPath := filepath.Join(spec.OutputDir, "replay_result.json")
		if err := clearResult(replayResPath); err != nil {
			return res, err
		}
		replayPayload := map[string]any{
			"allow_autoexec":    spec.AllowAutoexec,
			"merged_exr_path":   mergedEXR,
			"output_dir":        spec.OutputDir,
			"blend_path":        spec.BlendPath,
			"denoise_policy":    spec.DenoisePolicy,
			"output_format":     spec.OutputFormat,
			"finalizer_profile": spec.Job.FinalizerProfile,
			"scene_name":        spec.Job.Spec.SceneName,
			"view_layer":        spec.Job.Spec.ViewLayer,
			"camera_name":       spec.Job.Spec.CameraName,
			"frame_num":         spec.Task.FrameNum,
		}
		rb, err := json.MarshalIndent(replayPayload, "", "  ")
		if err != nil {
			return res, err
		}
		if err := os.WriteFile(replaySpecPath, rb, 0o600); err != nil {
			return res, err
		}
		replayScript := filepath.Join(e.cfg.ScriptsDir, "finalizer", "replay_finalize.py")
		if err := requireBlendFile(spec.BlendPath); err != nil {
			return res, err
		}
		stdout, err := e.runSimpleBlenderScript(ctx, blenderBin, spec.BlendPath, replayScript, spec.AllowAutoexec, []string{"--spec", replaySpecPath, "--result", replayResPath})
		if err != nil {
			return res, err
		}
		if err := readResult(replayResPath, extractPrefixedJSON(stdout, "RAYFLOCK_FINALIZE_JSON:"), &res); err != nil {
			return res, err
		}
		res.MergedEXRPath = mergedEXR
		if err := verifyOutput(res.FinalOutputPath, spec.OutputDir); err != nil {
			return res, err
		}
		final, _ := os.Stat(res.FinalOutputPath)
		merged, _ := os.Stat(mergedEXR)
		if final == nil || merged == nil || os.SameFile(final, merged) {
			return res, errors.New("replay did not produce a distinct final output")
		}
		for _, file := range res.FileOutputPaths {
			if err := verifyOutput(file, spec.OutputDir); err != nil {
				return res, err
			}
		}
		if res.FinalizerMethod == "" {
			res.FinalizerMethod = "REPLAY_ENGINE"
		}
	} else {
		res.FinalOutputPath = mergedEXR
		res.FinalizerMethod = "LINEAR_OIIO"
	}

	res.DurationMS = time.Since(started).Milliseconds()
	return res, nil
}

func (e *SubprocessBlenderExecutor) runSimpleBlenderScript(
	ctx context.Context,
	blenderBin, blendPath, scriptPath string,
	allowAutoexec bool,
	scriptArgs []string,
) (string, error) {
	var stderrBuf, stdoutBuf tailBuffer
	stdoutBuf.limit = 4 << 20
	stderrBuf.limit = MaxStderrCaptureBytes
	args := BuildBlenderArgs(blendPath, scriptPath, allowAutoexec, scriptArgs)
	cmd := exec.Command(blenderBin, args...)
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	sp, err := StartSupervisedCommand(ctx, cmd, ProcessSupervisionOpts{
		GraceTimeout:   e.cfg.GraceTimeout,
		DisableEcoQoS:  true,
		PreventSleep:   true,
		ScrubPythonEnv: true,
		ExtraEnv:       launchOptionsFrom(ctx).EnvOverrides,
	})
	if err != nil {
		return "", err
	}
	defer func() { _ = sp.Close() }()

	if err := sp.Wait(); err != nil {
		exitCode, sig := extractExitInfo(err)
		cls, detail := ClassifyExecError(ctx.Err(), exitCode, stderrBuf.String(), sig, false, ReadUMAPressure(context.Background()))
		return "", &TaskExecError{Class: cls, Detail: detail, Cause: err}
	}
	return stdoutBuf.String(), nil
}

// WriteLengthPrefixedRFVF writes a big-endian length followed by an RFVF or RFVT frame.
func WriteLengthPrefixedRFVF(w io.Writer, frame []byte) error {
	if _, _, err := protocol.PeekFrameRevision(frame); err != nil {
		return err
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(frame)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(frame)
	return err
}

// ReadLengthPrefixedRFVF reads one length-prefixed RFVF or RFVT frame.
func ReadLengthPrefixedRFVF(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	maxLen := uint32(protocol.RFVTHeaderSize + protocol.MaxFramePayloadBytes)
	if n < protocol.RFVFHeaderSize || n > maxLen {
		return nil, fmt.Errorf("%w: invalid length-prefixed frame size %d", protocol.ErrInvalidFrame, n)
	}
	frame := make([]byte, n)
	if _, err := io.ReadFull(r, frame); err != nil {
		return nil, err
	}
	if _, _, err := protocol.PeekFrameRevision(frame); err != nil {
		return nil, err
	}
	if !protocol.IsTileFrame(frame) && n > protocol.RFVFHeaderSize+protocol.MaxFramePayloadBytes {
		return nil, protocol.ErrInvalidFrame
	}
	return frame, nil
}

func (e *SubprocessBlenderExecutor) resolveBlenderBinary(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if e.cfg.BlenderBinary != "" {
		return e.cfg.BlenderBinary
	}
	if p, err := exec.LookPath("blender"); err == nil {
		return p
	}
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{"/Applications/Blender.app/Contents/MacOS/Blender"}
	case "windows":
		pf := os.Getenv("ProgramFiles")
		if pf == "" {
			pf = `C:\Program Files`
		}
		for _, ver := range []string{"5.3", "5.2", "5.1", "5.0", "4.5", "4.4"} {
			candidates = append(candidates, filepath.Join(pf, "Blender Foundation", "Blender "+ver, "blender.exe"))
		}
	default:
		candidates = []string{"/snap/bin/blender", "/usr/bin/blender", "/usr/local/bin/blender"}
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func locateDefaultBlenderScriptsDir() string {
	if cwd, err := os.Getwd(); err == nil {
		cand := filepath.Join(cwd, "blender")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand
		}
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "blender")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand
		}
	}
	return "blender"
}

var blenderSampleRe = regexp.MustCompile(`Sample\s+(\d+)/(\d+)`)

func parseBlenderSampleProgress(line, taskID string, leaseGen int64, started time.Time) (protocol.TaskProgress, bool) {
	m := blenderSampleRe.FindStringSubmatch(line)
	if len(m) != 3 {
		return protocol.TaskProgress{}, false
	}
	done, err1 := strconv.Atoi(m[1])
	total, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || total <= 0 {
		return protocol.TaskProgress{}, false
	}
	pct := float64(done) * 100.0 / float64(total)
	if pct > 100 {
		pct = 100
	}
	return protocol.TaskProgress{
		TaskID:          taskID,
		LeaseGeneration: leaseGen,
		SamplesDone:     done,
		SamplesTotal:    total,
		ProgressPct:     pct,
		ElapsedMS:       time.Since(started).Milliseconds(),
	}, true
}

func cutAnyPrefix(s string, prefixes ...string) (string, bool) {
	for _, p := range prefixes {
		if after, ok := strings.CutPrefix(s, p); ok {
			return after, true
		}
	}
	return "", false
}

func extractPrefixedJSON(text, prefix string) []byte {
	for _, line := range strings.Split(text, "\n") {
		if rest := strings.TrimPrefix(strings.TrimSpace(line), prefix); rest != strings.TrimSpace(line) {
			return []byte(strings.TrimSpace(rest))
		}
	}
	return nil
}

func extractExitInfo(err error) (exitCode int, signalName string) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		exitCode = ee.ExitCode()
		// WaitStatus string includes signal name on Unix (e.g. "signal: killed").
		s := ee.String()
		if strings.Contains(strings.ToLower(s), "killed") {
			signalName = "SIGKILL"
		} else if strings.Contains(strings.ToLower(s), "terminated") {
			signalName = "SIGTERM"
		}
		return exitCode, signalName
	}
	return -1, ""
}

// tailBuffer retains the last `limit` bytes written to it (thread-safe).
type tailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (tb *tailBuffer) Write(p []byte) (int, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.limit <= 0 {
		return tb.buf.Write(p)
	}
	if len(p) >= tb.limit {
		tb.buf.Reset()
		_, _ = tb.buf.Write(p[len(p)-tb.limit:])
		return len(p), nil
	}
	if tb.buf.Len()+len(p) > tb.limit {
		excess := tb.buf.Len() + len(p) - tb.limit
		tb.buf.Next(excess)
	}
	_, _ = tb.buf.Write(p)
	return len(p), nil
}

func (tb *tailBuffer) String() string {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.buf.String()
}
