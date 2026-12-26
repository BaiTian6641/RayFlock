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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func TestMockBlenderExecutorLifecycle(t *testing.T) {
	ctx := context.Background()

	// 1. Verify realistic hardware profiles.
	bw := NewMockBlenderExecutor(MockExecutorConfig{WorkerID: "wrk-bw", Profile: ProfileBlackwell24GB})
	ms := NewMockBlenderExecutor(MockExecutorConfig{WorkerID: "wrk-ms", Profile: ProfileMacStudio64GB})
	lap := NewMockBlenderExecutor(MockExecutorConfig{WorkerID: "wrk-lap", Profile: ProfileLaptop8GB})

	bwCaps, err := bw.Probe(ctx)
	if err != nil {
		t.Fatalf("Blackwell Probe: %v", err)
	}
	if !bwCaps.Verified.CyclesVerified || !bwCaps.Verified.SupportsOptiX || !bwCaps.Verified.SupportsOSL {
		t.Fatalf("unexpected Blackwell caps: %+v", bwCaps.Verified)
	}
	if len(bwCaps.GPUDevices) != 1 || !bwCaps.GPUDevices[0].SwPowerCapActive || bwCaps.GPUDevices[0].PowerLimitW != 70.0 {
		t.Fatalf("expected 70W SwPowerCap Blackwell GPU, got %+v", bwCaps.GPUDevices)
	}

	msCaps, err := ms.Probe(ctx)
	if err != nil {
		t.Fatalf("MacStudio Probe: %v", err)
	}
	if !msCaps.UnifiedMemory || !msCaps.Verified.SupportsMetalRT || msCaps.Verified.SupportsOSL {
		t.Fatalf("unexpected MacStudio caps: unified=%v verified=%+v", msCaps.UnifiedMemory, msCaps.Verified)
	}

	// 2. RunTask + progress reporting + EXR output.
	outDir := t.TempDir()
	var progressCount atomic.Int32
	taskSpec := protocol.TaskExecSpec{
		Task: protocol.Task{
			TaskID:          "task-slice-1",
			JobID:           "job-1",
			Kind:            protocol.TaskRenderSampleRange,
			FrameNum:        1,
			SampleStart:     0,
			SampleCount:     32,
			LeaseGeneration: 1,
		},
		Job: protocol.Job{
			JobID:            "job-1",
			FinalizerProfile: protocol.FinalizerReplayVerified,
			Spec:             protocol.JobSpec{Samples: 128, OutputFormat: "PNG"},
		},
		OutputDir: outDir,
	}
	res, err := bw.RunTask(ctx, taskSpec, func(p protocol.TaskProgress) {
		progressCount.Add(1)
	})
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if progressCount.Load() < 3 {
		t.Fatalf("expected >= 3 progress callbacks, got %d", progressCount.Load())
	}
	rawEXR, err := os.ReadFile(res.OutputPath)
	if err != nil {
		t.Fatalf("read slice EXR: %v", err)
	}
	if len(rawEXR) < 8 || !bytes.Equal(rawEXR[:4], []byte{0x76, 0x2f, 0x31, 0x01}) {
		t.Fatalf("expected OpenEXR magic header in %s", res.OutputPath)
	}

	// 3. RunFinalize produces merged EXR and final output.
	finRes, err := bw.RunFinalize(ctx, protocol.FinalizeExecSpec{
		Job:       taskSpec.Job,
		Task:      protocol.Task{TaskID: "task-fin-1", JobID: "job-1", Kind: protocol.TaskFinalizeMerge, FrameNum: 1},
		OutputDir: filepath.Join(outDir, "final"),
		Slices: []protocol.FinalizeSliceInput{
			{EXRPath: res.OutputPath, SampleStart: 0, SampleCount: 32, WorkerID: "wrk-bw"},
		},
		OutputFormat: "PNG",
	})
	if err != nil {
		t.Fatalf("RunFinalize: %v", err)
	}
	if finRes.FinalizerMethod != "REPLAY_ENGINE" {
		t.Fatalf("expected REPLAY_ENGINE, got %q", finRes.FinalizerMethod)
	}
	if _, err := os.Stat(finRes.MergedEXRPath); err != nil {
		t.Fatalf("merged EXR missing: %v", err)
	}
	if _, err := os.Stat(finRes.FinalOutputPath); err != nil {
		t.Fatalf("final output missing: %v", err)
	}

	// 4. Laptop 8GB automatic GPU OOM when scene exceeds admission budget.
	lap.SetSimulatedPeakVRAM(12000)
	oomRes, err := lap.RunTask(ctx, taskSpec, nil)
	if err == nil {
		t.Fatalf("expected GPU OOM on Laptop 8GB")
	}
	if oomRes.ErrorClass != protocol.ErrClassGPUOOM {
		t.Fatalf("expected ErrClassGPUOOM, got %q (%v)", oomRes.ErrorClass, err)
	}

	// 5. Injectable fault (ECC error).
	bw.SetFaultInjector(func(spec protocol.TaskExecSpec) *MockFault {
		return &MockFault{ErrorClass: protocol.ErrClassECCError, Detail: "injected ecc"}
	})
	eccRes, err := bw.RunTask(ctx, taskSpec, nil)
	if err == nil || eccRes.ErrorClass != protocol.ErrClassECCError {
		t.Fatalf("expected injected ECC error, got %q err=%v", eccRes.ErrorClass, err)
	}
	bw.SetFaultInjector(nil)

	// 6. StartWarmSession + SendDiff monotonic rev + CancelRevision + 36B RFVF verification.
	warmMock := NewMockBlenderExecutor(MockExecutorConfig{
		WorkerID:         "wrk-warm",
		Profile:          ProfileBlackwell24GB,
		WarmFrameLatency: 15 * time.Millisecond,
		ProgressiveSteps: 2,
	})
	handle, err := warmMock.StartWarmSession(ctx, protocol.WarmSessionStartSpec{
		Session:     protocol.WarmSession{SessionID: "sess-1", Epoch: 1},
		ResolutionX: 640,
		ResolutionY: 360,
	})
	if err != nil {
		t.Fatalf("StartWarmSession: %v", err)
	}
	defer func() { _ = handle.Close() }()

	// Burst monotonic diffs 1..5 quickly: only highest rev (5) must settle as final.
	for rev := uint64(1); rev <= 5; rev++ {
		if err := handle.SendDiff(ctx, protocol.SessionDiff{
			SessionID: "sess-1",
			Epoch:     1,
			Rev:       rev,
			Class:     protocol.DiffHot,
		}); err != nil {
			t.Fatalf("SendDiff(%d): %v", rev, err)
		}
	}
	// Stale diff (rev=2 < 5) must be ignored.
	_ = handle.SendDiff(ctx, protocol.SessionDiff{SessionID: "sess-1", Epoch: 1, Rev: 2, Class: protocol.DiffHot})

	deadline := time.After(3 * time.Second)
	var finalFrame protocol.BinaryFrame
	gotFinal := false
	for !gotFinal {
		select {
		case raw, ok := <-handle.Frames():
			if !ok {
				t.Fatal("warm session frames channel closed unexpectedly")
			}
			dec, derr := protocol.DecodeBinaryFrame(raw)
			if derr != nil {
				t.Fatalf("DecodeBinaryFrame: %v", derr)
			}
			if dec.Header.Rev == 5 && (dec.Header.Flags&protocol.FrameFlagFinal) != 0 {
				finalFrame = dec
				gotFinal = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for final RFVF frame for rev=5")
		}
	}
	if finalFrame.Header.Epoch != 1 || finalFrame.Header.Rev != 5 || finalFrame.Header.Width != 640 || finalFrame.Header.Height != 360 {
		t.Fatalf("unexpected final RFVF header: %+v", finalFrame.Header)
	}
	if len(finalFrame.Payload) == 0 {
		t.Fatalf("expected non-empty PNG payload in RFVF frame")
	}

	// Test CancelRevision suppresses rev=6 while rev=7 completes.
	slowWarm := NewMockBlenderExecutor(MockExecutorConfig{
		WorkerID:         "wrk-warm-cancel",
		Profile:          ProfileBlackwell24GB,
		WarmFrameLatency: 80 * time.Millisecond,
		ProgressiveSteps: 2,
	})
	ch, err := slowWarm.StartWarmSession(ctx, protocol.WarmSessionStartSpec{
		Session: protocol.WarmSession{SessionID: "sess-cancel", Epoch: 2},
	})
	if err != nil {
		t.Fatalf("StartWarmSession cancel test: %v", err)
	}
	if err := ch.SendDiff(ctx, protocol.SessionDiff{SessionID: "sess-cancel", Epoch: 2, Rev: 6, Class: protocol.DiffHot}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := ch.CancelRevision(ctx, 2, 6); err != nil {
		t.Fatal(err)
	}
	if err := ch.SendDiff(ctx, protocol.SessionDiff{SessionID: "sess-cancel", Epoch: 2, Rev: 7, Class: protocol.DiffHot}); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(3 * time.Second)
	for {
		select {
		case raw := <-ch.Frames():
			dec, err := protocol.DecodeBinaryFrame(raw)
			if err != nil {
				t.Fatalf("DecodeBinaryFrame: %v", err)
			}
			if dec.Header.Rev == 6 {
				t.Fatalf("received canceled revision rev=6 frame after CancelRevision")
			}
			if dec.Header.Rev == 7 && (dec.Header.Flags&protocol.FrameFlagFinal) != 0 {
				if err := ch.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for rev=7 after canceling rev=6")
		}
	}
}

func TestProcessGroupKillZeroOrphans(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}

	// Spawn a shell that traps SIGTERM and launches a grandchild sleep process.
	// This validates BOTH Setpgid=true AND SIGTERM -> grace -> SIGKILL to -pgid,
	// proving zero lingering parent or grandchild processes remain after cancel.
	script := `trap '' TERM; sleep 60 & echo $!; wait`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := exec.Command("/bin/sh", "-c", script)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}

	sp, err := StartSupervisedCommand(ctx, cmd, ProcessSupervisionOpts{
		GraceTimeout:   150 * time.Millisecond,
		PreventSleep:   false,
		ScrubPythonEnv: true,
	})
	if err != nil {
		t.Fatalf("StartSupervisedCommand: %v", err)
	}
	defer func() { _ = sp.Close() }()

	// Read grandchild PID printed by the shell.
	buf := make([]byte, 64)
	n, err := stdout.Read(buf)
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || grandchildPID <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(buf[:n]), err)
	}
	parentPID := sp.PID()
	if !IsProcessAlive(parentPID) || !IsProcessAlive(grandchildPID) {
		t.Fatalf("expected parent (%d) and grandchild (%d) alive before cancel", parentPID, grandchildPID)
	}

	// Trigger cancellation -> SIGTERM (ignored by trap) -> 150ms grace -> SIGKILL to -pgid.
	startCancel := time.Now()
	cancel()
	_, _ = io.Copy(io.Discard, stdout)
	_ = sp.Wait()
	elapsed := time.Since(startCancel)

	if elapsed > 2*time.Second {
		t.Fatalf("termination took too long: %v", elapsed)
	}

	// Give the OS kernel a brief moment to reap killed grandchild into init.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if !IsProcessAlive(parentPID) && !IsProcessAlive(grandchildPID) && !IsProcessGroupAlive(parentPID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if IsProcessAlive(parentPID) {
		t.Fatalf("parent process %d still alive after process-group kill", parentPID)
	}
	if IsProcessAlive(grandchildPID) {
		t.Fatalf("grandchild orphan process %d still alive after process-group kill", grandchildPID)
	}
	if IsProcessGroupAlive(parentPID) {
		t.Fatalf("process group %d still has lingering members", parentPID)
	}
}

func TestClassifyExecError(t *testing.T) {
	cases := []struct {
		name     string
		ctxErr   error
		exitCode int
		stderr   string
		sig      string
		yield    bool
		uma      UMAPressure
		want     protocol.ErrorClass
	}{
		{"exit_78_sw_rasterizer", nil, 78, "gpu renderer llvmpipe", "", false, UMAPressureNormal, protocol.ErrClassSWRasterizer},
		{"stderr_lavapipe", nil, 1, "RAYFLOCK_SW_RASTERIZER: lavapipe detected", "", false, UMAPressureNormal, protocol.ErrClassSWRasterizer},
		{"cuda_oom", nil, 1, "CUDA error: Out of memory in cuMemAlloc", "", false, UMAPressureNormal, protocol.ErrClassGPUOOM},
		{"optix_oom", nil, 1, "OPTIX_ERROR_CUDA_OUT_OF_MEMORY during launch", "", false, UMAPressureNormal, protocol.ErrClassGPUOOM},
		{"metal_oom", nil, 1, "Metal: out of memory allocating buffer", "", false, UMAPressureNormal, protocol.ErrClassGPUOOM},
		{"host_sigkill_137", nil, 137, "", "SIGKILL", false, UMAPressureNormal, protocol.ErrClassRAMOOM},
		{"bad_alloc", nil, 1, "terminate called after throwing std::bad_alloc", "", false, UMAPressureNormal, protocol.ErrClassRAMOOM},
		{"uma_critical", nil, 1, "killed", "", false, UMAPressureCritical, protocol.ErrClassUMAPressure},
		{"ecc_error", nil, 1, "CUDA_ERROR_ECC_UNCORRECTABLE on device 0", "", false, UMAPressureNormal, protocol.ErrClassECCError},
		{"device_lost", nil, 1, "VK_ERROR_DEVICE_LOST during draw", "", false, UMAPressureNormal, protocol.ErrClassGPUDeviceLost},
		{"user_yield", context.Canceled, -1, "", "", true, UMAPressureNormal, protocol.ErrClassUserYield},
		{"ctx_canceled", context.Canceled, -1, "", "", false, UMAPressureNormal, protocol.ErrClassCanceled},
		{"fatal_blend", nil, 1, "Error: File is not a blend file", "", false, UMAPressureNormal, protocol.ErrClassFatal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := ClassifyExecError(tc.ctxErr, tc.exitCode, tc.stderr, tc.sig, tc.yield, tc.uma)
			if got != tc.want {
				t.Fatalf("ClassifyExecError = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnvScrubAndBuildBlenderArgs(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"PYTHONPATH=/evil/py",
		"PYTHONHOME=/evil/home",
		"PYTHONSTARTUP=/evil/start.py",
		"BLENDER_USER_SCRIPTS=/evil/scripts",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-0",
	}

	linuxEnv := envSliceToMap(ScrubEnvForOS("linux", base, map[string]string{"OPTIX_CACHE_PATH": "/var/cache/optix"}))
	for _, forbidden := range []string{"PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "BLENDER_USER_SCRIPTS", "DISPLAY", "WAYLAND_DISPLAY"} {
		if _, ok := linuxEnv[forbidden]; ok {
			t.Fatalf("expected %s scrubbed on Linux, still present", forbidden)
		}
	}
	if linuxEnv["VK_LOADER_DRIVERS_DISABLE"] != LinuxVulkanDisableSWDrivers {
		t.Fatalf("expected VK_LOADER_DRIVERS_DISABLE=%q, got %q", LinuxVulkanDisableSWDrivers, linuxEnv["VK_LOADER_DRIVERS_DISABLE"])
	}
	if linuxEnv["OPTIX_CACHE_PATH"] != "/var/cache/optix" {
		t.Fatalf("expected OPTIX_CACHE_PATH preserved")
	}

	safeArgs := BuildBlenderArgs("/tmp/scene.blend", "/scripts/render_slice.py", false, []string{"--spec", "s.json"})
	if !containsSlice(safeArgs, "--background") || !containsSlice(safeArgs, "--factory-startup") || !containsSlice(safeArgs, "--disable-autoexec") {
		t.Fatalf("safe Blender args missing mandatory security flags: %v", safeArgs)
	}

	autoexecArgs := BuildBlenderArgs("/tmp/scene.blend", "/scripts/render_slice.py", true, nil)
	if !containsSlice(autoexecArgs, "--background") || !containsSlice(autoexecArgs, "--factory-startup") {
		t.Fatalf("autoexec args missing mandatory flags: %v", autoexecArgs)
	}
	if containsSlice(autoexecArgs, "--disable-autoexec") {
		t.Fatalf("expected --disable-autoexec omitted when allowAutoexec=true: %v", autoexecArgs)
	}
}

func TestTelemetryBlackwellAndOptiXWarmup(t *testing.T) {
	// RTX PRO 4000 Blackwell SFF 70W SwPowerCap must be treated as healthy normal envelope!
	healthyCSV := "NVIDIA RTX PRO 4000 Blackwell SFF Edition, GPU-c199cc33, 580.85.02, 24467, 23900, 69.8, 70.0, Active, Not Active, 0, 66, 12.0\n"
	reports := ParseNvidiaSMICSV(healthyCSV, nvidiaFullFields)
	if len(reports) != 1 {
		t.Fatalf("expected 1 GPU report, got %d", len(reports))
	}
	r := reports[0]
	if !r.IsBlackwell || !r.SwPowerCapHealthyEnvelope || r.Status != GPUHealthHealthy || !r.Device.Enabled {
		t.Fatalf("70W Blackwell SwPowerCap should be healthy envelope: %+v", r)
	}

	// Thermal slowdown & ECC uncorrected error flagging.
	faultCSV := strings.Join([]string{
		"NVIDIA RTX PRO 4000 Blackwell SFF Edition, GPU-therm, 580.85.02, 24467, 23900, 69.8, 70.0, Active, Active, 0, 91, 12.0",
		"NVIDIA RTX PRO 4000 Blackwell SFF Edition, GPU-ecc, 580.85.02, 24467, 23900, 65.0, 70.0, Not Active, Not Active, 3, 62, 12.0",
	}, "\n")
	faults := ParseNvidiaSMICSV(faultCSV, nvidiaFullFields)
	if len(faults) != 2 {
		t.Fatalf("expected 2 reports, got %d", len(faults))
	}
	if faults[0].Status != GPUHealthThermalWarning || !faults[0].Device.HwThermalSlowdown {
		t.Fatalf("expected thermal warning, got %+v", faults[0])
	}
	if faults[1].Status != GPUHealthECCFault || faults[1].Device.Enabled || faults[1].Device.ECCUncorrectedErrors != 3 {
		t.Fatalf("expected ECC fault disabling GPU, got %+v", faults[1])
	}

	// Blackwell Blender version gate.
	if blocked, _ := IsBlackwellBlockedBlenderVersion("5.3.0"); !blocked {
		t.Fatal("Blender 5.3.0 must be blocked on Blackwell")
	}
	if blocked, _ := IsBlackwellBlockedBlenderVersion("4.2.9"); !blocked {
		t.Fatal("Blender 4.2.9 must be blocked on Blackwell")
	}
	for _, okVer := range []string{"5.3.1", "5.2.0", "4.5.3"} {
		if blocked, reason := IsBlackwellBlockedBlenderVersion(okVer); blocked {
			t.Fatalf("expected Blender %s allowed on Blackwell, blocked: %s", okVer, reason)
		}
	}

	// OptiX cache dir & serialized warmup mutex.
	cacheDir := filepath.Join(t.TempDir(), "optix_cache")
	tel := NewTelemetryCollector(TelemetryConfig{
		OptiXCacheDir: cacheDir,
		WarmupTimeout: OptiXFirstCompileTimeout,
	})
	gotDir, err := tel.EnsureOptiXCacheDir()
	if err != nil || gotDir != cacheDir {
		t.Fatalf("EnsureOptiXCacheDir = (%q, %v)", gotDir, err)
	}
	if st, err := os.Stat(gotDir); err != nil || !st.IsDir() {
		t.Fatalf("OptiX cache dir missing: %v", err)
	}

	var cur, maxConc atomic.Int32
	var firstDone atomic.Bool
	var secondEnteredBeforeFirstDone atomic.Bool
	var wg sync.WaitGroup
	// First compile fails -> lock stays un-warmed so two concurrent callers strictly serialize.
	for i := 0; i < 2; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = tel.WithOptiXWarmupLock(context.Background(), func(ctx context.Context) error {
				c := cur.Add(1)
				for {
					prev := maxConc.Load()
					if c <= prev || maxConc.CompareAndSwap(prev, c) {
						break
					}
				}
				if idx == 1 && !firstDone.Load() && cur.Load() > 1 {
					secondEnteredBeforeFirstDone.Store(true)
				}
				time.Sleep(25 * time.Millisecond)
				if idx == 0 {
					firstDone.Store(true)
				}
				cur.Add(-1)
				return nil
			})
		}()
	}
	wg.Wait()
	if secondEnteredBeforeFirstDone.Load() || maxConc.Load() != 1 {
		t.Fatalf("expected OptiX first-compile warmup strictly serialized, maxConc=%d", maxConc.Load())
	}
	if !tel.IsOptiXWarmed() {
		t.Fatal("expected OptiX marked warmed after first compile")
	}

	// Host system info smoke check (verifies macOS sysctl / Linux proc / Windows APIs run cleanly).
	hostInfo := DetectHostSystemInfo(context.Background(), 2048)
	if hostInfo.OS != runtime.GOOS || hostInfo.CPUCores <= 0 {
		t.Fatalf("unexpected DetectHostSystemInfo: %+v", hostInfo)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && (!hostInfo.UnifiedMemory || hostInfo.SystemRAMMB <= 0) {
		t.Fatalf("expected Apple Silicon unified memory + positive RAM, got %+v", hostInfo)
	}

	// Memory pressure parsers (Darwin & Linux).
	if p := parseDarwinMemoryPressure("1", "", 0); p != UMAPressureNormal {
		t.Fatalf("darwin level 1 = %q", p)
	}
	if p := parseDarwinMemoryPressure("2", "", 0); p != UMAPressureWarn {
		t.Fatalf("darwin level 2 = %q", p)
	}
	if p := parseDarwinMemoryPressure("4", "", 0); p != UMAPressureCritical {
		t.Fatalf("darwin level 4 = %q", p)
	}
	if b := conservativeUMABudgetMB(65536, 4096); b != (65536*70)/100-4096 {
		t.Fatalf("unexpected conservative UMA budget: %d", b)
	}
	tot, avail, lpress := parseLinuxMeminfo("MemTotal:       32768000 kB\nMemAvailable:    2048000 kB\n")
	if tot != 32000 || avail != 2000 || lpress != UMAPressureCritical {
		t.Fatalf("parseLinuxMeminfo = (%d, %d, %q)", tot, avail, lpress)
	}
}

func TestSubprocessBlenderExecutorWithStub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix python3 stub test")
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	root := t.TempDir()
	scriptsDir := filepath.Join(root, "blender")
	for _, sub := range []string{"runtime", "finalizer", "live_session"} {
		if err := os.MkdirAll(filepath.Join(scriptsDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, fn := range []string{"probe_node.py", "render_slice.py", "render_frame.py", "merge_exr_oiio.py", "replay_finalize.py", "warm_session_worker.py"} {
			_ = os.WriteFile(filepath.Join(scriptsDir, sub, fn), []byte("# stub\n"), 0o644)
		}
	}

	// Build an executable stub pretending to be Blender CLI.
	fakeBlender := filepath.Join(root, "fake_blender.py")
	stubCode := fmt.Sprintf(`#!%s
import json, os, socket, struct, sys

argv = sys.argv[1:]
assert argv[argv.index("--python-exit-code")+1]=="1"
assert "--background" in argv, f"missing --background: {argv}"
assert "--factory-startup" in argv, f"missing --factory-startup: {argv}"
assert "PYTHONPATH" not in os.environ, "PYTHONPATH was not scrubbed!"

script = argv[argv.index("--python") + 1]
extra = argv[argv.index("--") + 1:] if "--" in argv else []
base = os.path.basename(script)

def argval(flag):
    if flag in extra:
        return extra[extra.index(flag) + 1]
    return ""

mode = os.environ.get("FAKE_BLENDER_MODE", "ok")

if base == "probe_node.py":
    assert "--disable-autoexec" in argv, "probe must ALWAYS disable autoexec"
    if mode == "sw_raster":
        sys.stderr.write("RAYFLOCK_SW_RASTERIZER: llvmpipe\n")
        sys.exit(78)
    out = argval("--out")
    payload = {
        "blender_version": "5.3.1",
        "supported_backends": ["METAL", "CPU"],
        "supports_sample_subset": True,
        "has_openimageio": True,
        "has_replay_engine": True,
        "verified": {
            "cycles_verified": True,
            "eevee_verified": True,
            "supports_metalrt": True,
            "gpu_renderer": "Stub Metal GPU",
            "affinity_fingerprint": "stub-metal-5.3",
            "verified_blender_series": ["5.3"]
        }
    }
    with open(out, "w") as f:
        json.dump(payload, f)
    sys.exit(0)

if base == "render_frame.py":
    with open(argval("--spec")) as f:
        spec = json.load(f)
    assert spec["task"]["kind"]=="SCOUT_FRAME"
    out_file = os.path.join(spec["output_dir"], "scout.webp")
    with open(out_file, "wb") as f:
        f.write(b"SCOUT")
    print("RAYFLOCK_RESULT:" + json.dumps({"output_path":out_file,"ok":True}))
    sys.exit(0)

if base == "render_slice.py":
    if mode == "gpu_oom":
        sys.stderr.write("CUDA error: Out of memory in cuMemAlloc\n")
        sys.exit(1)
    spec_path = argval("--spec")
    res_path = argval("--result")
    with open(spec_path) as f:
        spec = json.load(f)
    print("RAYFLOCK_PROGRESS:" + json.dumps({"samples_done": 16, "samples_total": 32, "progress_pct": 50.0}), flush=True)
    out_file = os.path.join(spec["output_dir"], "slice.exr")
    with open(out_file, "wb") as f:
        f.write(b"\x76\x2f\x31\x01\x02\x00\x00\x00STUB_EXR")
    with open(res_path, "w") as f:
        json.dump({"output_path": out_file, "passes": ["ViewLayer.Combined"], "peak_vram_mb": 1024, "duration_ms": 12, "samples_per_sec": 120.0}, f)
    sys.exit(0)

if base == "merge_exr_oiio.py":
    assert "--disable-autoexec" in argv
    with open(argval("--spec")) as f:
        spec = json.load(f)
    with open(spec["merged_exr_path"], "wb") as f:
        f.write(b"\x76\x2f\x31\x01\x02\x00\x00\x00MERGED")
    sys.exit(0)

if base == "replay_finalize.py":
    with open(argval("--spec")) as f:
        spec = json.load(f)
    final_png = os.path.join(spec["output_dir"], "final.png")
    with open(final_png, "wb") as f:
        f.write(b"\x89PNG\r\n\x1a\nSTUB")
    with open(argval("--result"), "w") as f:
        json.dump({"merged_exr_path": spec["merged_exr_path"], "final_output_path": final_png, "finalizer_method": "REPLAY_ENGINE"}, f)
    sys.exit(0)

if base == "warm_session_worker.py":
    addr = argval("--frame-addr")
    if addr:
        host, port = addr.rsplit(":", 1)
        sock = socket.create_connection((host, int(port)), timeout=5)
    print(json.dumps({"type":"ready"}),flush=True)
    for line in sys.stdin:
        msg = json.loads(line)
        if msg["cmd"] == "shutdown":
            break
        if msg["cmd"] == "apply_diff":
            d = msg["diff"]
            payload = b"STUB_WEBP_PAYLOAD"
            hdr = struct.pack(">4sBBBB I Q I I H H I", b"RFVF", 1, 1, 0x09, 0, int(d.get("epoch", 1)), int(d.get("rev", 1)), 16, 16, 640, 360, 25)
            frame = hdr + payload
            raw=struct.pack(">I",len(frame))+frame
            if addr:
                sock.sendall(raw)
            else:
                sys.stdout.buffer.write(raw)
                sys.stdout.flush()
    if addr:
        sock.close()
    print(json.dumps({"type":"closed"}),flush=True)
    sys.exit(0)
`, pyBin)
	if err := os.WriteFile(fakeBlender, []byte(stubCode), 0o755); err != nil {
		t.Fatal(err)
	}

	// Ensure PYTHONPATH is set in parent process to confirm child scrub removes it!
	t.Setenv("PYTHONPATH", "/should/be/scrubbed")

	blendPath := filepath.Join(root, "test.blend")
	if err := os.WriteFile(blendPath, []byte("blend"), 0600); err != nil {
		t.Fatal(err)
	}
	// Keep TCP coverage where native listeners are available.
	stdoutFrames := false
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); errors.Is(err, syscall.EPERM) {
		stdoutFrames = true
	} else if err != nil {
		t.Fatal(err)
	} else {
		_ = ln.Close()
	}
	execImpl := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{
		WorkerID:        "wrk-subproc",
		WarmFrameStdout: stdoutFrames,
		BlenderBinary:   fakeBlender,
		ScriptsDir:      scriptsDir,
		GraceTimeout:    500 * time.Millisecond,
	})

	// 1. Successful Probe.
	caps, err := execImpl.Probe(context.Background())
	if err != nil {
		t.Fatalf("Subprocess Probe: %v", err)
	}
	if !caps.Verified.CyclesVerified || caps.Verified.AffinityFingerprint != "stub-metal-5.3" {
		t.Fatalf("unexpected probe caps: %+v", caps.Verified)
	}

	// 2. Exit 78 -> ErrClassSWRasterizer.
	t.Setenv("FAKE_BLENDER_MODE", "sw_raster")
	_, err = execImpl.Probe(context.Background())
	var te *TaskExecError
	if !errors.As(err, &te) || te.Class != protocol.ErrClassSWRasterizer {
		t.Fatalf("expected ErrClassSWRasterizer on exit 78, got %v", err)
	}

	// 3. RunTask with progress + EXR output.
	t.Setenv("FAKE_BLENDER_MODE", "ok")
	var gotProgress bool
	taskOutDir := filepath.Join(root, "task_out")
	res, err := execImpl.RunTask(context.Background(), protocol.TaskExecSpec{
		BlendPath: blendPath,
		Task:      protocol.Task{TaskID: "t1", Kind: protocol.TaskRenderSampleRange, FrameNum: 1, SampleStart: 0, SampleCount: 32, LeaseGeneration: 1},
		OutputDir: taskOutDir,
	}, func(p protocol.TaskProgress) {
		if p.SamplesDone == 16 && p.SamplesTotal == 32 {
			gotProgress = true
		}
	})
	if err != nil {
		t.Fatalf("Subprocess RunTask: %v", err)
	}
	if !gotProgress || res.PeakVRAMMB != 1024 {
		t.Fatalf("expected progress & result, got progress=%v res=%+v", gotProgress, res)
	}

	// 4. RunTask CUDA OOM stderr -> ErrClassGPUOOM.
	t.Setenv("FAKE_BLENDER_MODE", "gpu_oom")
	oomRes, err := execImpl.RunTask(context.Background(), protocol.TaskExecSpec{
		BlendPath: blendPath,
		Task:      protocol.Task{TaskID: "t2", Kind: protocol.TaskRenderSampleRange, FrameNum: 1},
		OutputDir: filepath.Join(root, "task_oom"),
	}, nil)
	if err == nil || oomRes.ErrorClass != protocol.ErrClassGPUOOM {
		t.Fatalf("expected ErrClassGPUOOM, got %q err=%v", oomRes.ErrorClass, err)
	}

	// 5. RunFinalize 2-stage pipeline.
	t.Setenv("FAKE_BLENDER_MODE", "ok")
	finRes, err := execImpl.RunFinalize(context.Background(), protocol.FinalizeExecSpec{
		BlendPath: blendPath,
		Job:       protocol.Job{JobID: "j1", FinalizerProfile: protocol.FinalizerReplayVerified},
		Task:      protocol.Task{TaskID: "tfin", Kind: protocol.TaskFinalizeMerge, FrameNum: 1},
		OutputDir: filepath.Join(root, "fin_out"),
		Slices:    []protocol.FinalizeSliceInput{{EXRPath: res.OutputPath, SampleStart: 0, SampleCount: 32}},
	})
	if err != nil {
		t.Fatalf("Subprocess RunFinalize: %v", err)
	}
	if finRes.FinalizerMethod != "REPLAY_ENGINE" {
		t.Fatalf("expected REPLAY_ENGINE, got %q", finRes.FinalizerMethod)
	}

	scout, err := execImpl.RunTask(t.Context(), protocol.TaskExecSpec{
		BlendPath: blendPath, Task: protocol.Task{Kind: protocol.TaskScoutFrame}, OutputDir: filepath.Join(root, "scout"),
	}, nil)
	if err != nil || filepath.Base(scout.OutputPath) != "scout.webp" {
		t.Fatalf("scout routing: %v %+v", err, scout)
	}
	// 6. StartWarmSession length-prefixed 36B RFVF binary frames.
	warmHandle, err := execImpl.StartWarmSession(context.Background(), protocol.WarmSessionStartSpec{
		BlendPath:  blendPath,
		Session:    protocol.WarmSession{SessionID: "ws-stub", Epoch: 3},
		SandboxDir: filepath.Join(root, "warm_sandbox"),
	})
	if err != nil {
		t.Fatalf("StartWarmSession: %v", err)
	}
	if err := warmHandle.SendDiff(context.Background(), protocol.SessionDiff{
		SessionID: "ws-stub",
		Epoch:     3,
		Rev:       9,
		Class:     protocol.DiffHot,
	}); err != nil {
		t.Fatalf("SendDiff: %v", err)
	}
	select {
	case raw := <-warmHandle.Frames():
		dec, derr := protocol.DecodeBinaryFrame(raw)
		if derr != nil {
			t.Fatalf("DecodeBinaryFrame: %v", derr)
		}
		if dec.Header.Epoch != 3 || dec.Header.Rev != 9 || string(dec.Payload) != "STUB_WEBP_PAYLOAD" {
			t.Fatalf("unexpected warm frame: hdr=%+v payload=%q", dec.Header, dec.Payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for length-prefixed RFVF frame from warm_session_worker stub")
	}
	if err := warmHandle.Close(); err != nil {
		t.Fatalf("warmHandle.Close: %v", err)
	}
}

func TestWorkerAgentLifecycleAndIdleOnlyYield(t *testing.T) {
	// Mock Manager HTTP + WS server backing CAS and /api/v1/ws/worker.
	var casMu sync.Mutex
	casBlobs := make(map[string][]byte)

	manifest, seedBlobs := testutil.SampleManifest(t)
	for sha, data := range seedBlobs {
		casBlobs[sha] = data
	}

	var connMu sync.Mutex
	var activeWS *websocket.Conn
	clientMsgs := make(chan protocol.WorkerClientMsg, 64)
	binaryFrames := make(chan []byte, 32)
	connectedCh := make(chan struct{}, 4)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cas/blobs/", func(w http.ResponseWriter, r *http.Request) {
		sha := strings.TrimPrefix(r.URL.Path, "/api/v1/cas/blobs/")
		switch r.Method {
		case http.MethodGet:
			casMu.Lock()
			raw, ok := casBlobs[sha]
			casMu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			if strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
				var comp bytes.Buffer
				zw, _ := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
				_, _ = zw.Write(raw)
				_ = zw.Close()
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write(comp.Bytes())
				return
			}
			_, _ = w.Write(raw)
		case http.MethodPut:
			var rd io.Reader = r.Body
			if strings.Contains(r.Header.Get("Content-Encoding"), "zstd") {
				zr, err := zstd.NewReader(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				defer zr.Close()
				rd = zr
			}
			raw, err := io.ReadAll(rd)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != sha {
				http.Error(w, "checksum mismatch", http.StatusBadRequest)
				return
			}
			casMu.Lock()
			casBlobs[sha] = raw
			casMu.Unlock()
			w.WriteHeader(http.StatusCreated)
		}
	})
	mux.HandleFunc("/api/v1/ws/worker", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rf_wrk_testsecret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		connMu.Lock()
		activeWS = c
		connMu.Unlock()
		select {
		case connectedCh <- struct{}{}:
		default:
		}
		defer func() { _ = c.Close(websocket.StatusNormalClosure, "done") }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				cp := append([]byte(nil), data...)
				binaryFrames <- cp
				continue
			}
			var msg protocol.WorkerClientMsg
			if json.Unmarshal(data, &msg) == nil {
				clientMsgs <- msg
			}
		}
	})

	srv := httptest.NewTestServer(t, mux)
	client := srv.Client()

	sendToWorker := func(t *testing.T, msg protocol.WorkerServerMsg) {
		t.Helper()
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		connMu.Lock()
		c := activeWS
		connMu.Unlock()
		if c == nil {
			t.Fatal("worker WS not connected")
		}
		if err := c.Write(context.Background(), websocket.MessageText, raw); err != nil {
			t.Fatalf("write server msg: %v", err)
		}
	}

	waitMsg := func(t *testing.T, match func(protocol.WorkerClientMsg) bool) protocol.WorkerClientMsg {
		t.Helper()
		timeout := time.After(4 * time.Second)
		for {
			select {
			case m := <-clientMsgs:
				if match(m) {
					return m
				}
			case <-timeout:
				t.Fatal("timed out waiting for expected WorkerClientMsg")
			}
		}
	}

	// --- Subtest 1: Probe failure keeps worker in `detected` (never `ready`) ---
	failingExec := NewMockBlenderExecutor(MockExecutorConfig{
		WorkerID:   "wrk-unverified",
		Profile:    ProfileBlackwell24GB,
		ProbeError: errors.New("exit 78 software rasterizer"),
	})
	agentFail, err := NewWorkerAgent(WorkerAgentConfig{
		WorkerID:           "wrk-unverified",
		ManagerURL:         srv.URL,
		HTTPClient:         client,
		BearerToken:        "rf_wrk_testsecret",
		CacheDir:           t.TempDir(),
		Executor:           failingExec,
		HeartbeatInterval:  2 * time.Second,
		PolicyPollInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctxFail, cancelFail := context.WithCancel(context.Background())
	doneFail := make(chan error, 1)
	go func() { doneFail <- agentFail.Run(ctxFail) }()

	helloFail := waitMsg(t, func(m protocol.WorkerClientMsg) bool { return m.Type == "hello" })
	if helloFail.Heartbeat == nil || helloFail.Heartbeat.Status != protocol.WorkerDetected {
		t.Fatalf("expected status=detected when probe fails, got %+v", helloFail.Heartbeat)
	}
	cancelFail()
	if err := <-doneFail; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("agentFail.Run: %v", err)
	}

	// --- Subtest 2, 3, 4: Ready worker executing task, Idle-Only <500ms yield, and Warm Session ---
	var idleSec atomic.Int64
	idleSec.Store(300) // Start idle (satisfies 120s idle_only threshold).

	goodExec := NewMockBlenderExecutor(MockExecutorConfig{
		WorkerID:         "wrk-ready",
		Profile:          ProfileBlackwell24GB,
		TaskLatency:      30 * time.Millisecond,
		WarmFrameLatency: 10 * time.Millisecond,
		ProgressiveSteps: 2,
	})
	policy := NewLocalPolicyEngine(OwnerPolicyConfig{
		LocalOverrideMode: "idle_only",
		IdleThresholdSec:  120,
	})
	agent, err := NewWorkerAgent(WorkerAgentConfig{
		WorkerID:           "wrk-ready",
		ManagerURL:         srv.URL,
		HTTPClient:         client,
		BearerToken:        "rf_wrk_testsecret",
		CacheDir:           t.TempDir(),
		Executor:           goodExec,
		Policy:             policy,
		HeartbeatInterval:  2 * time.Second,
		PolicyPollInterval: 25 * time.Millisecond,
		IdleSecondsFunc:    func(context.Context) int { return int(idleSec.Load()) },
		OnBatteryFunc:      func(context.Context) bool { return false },
		UMAPressureFunc:    func(context.Context) UMAPressure { return UMAPressureNormal },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("agent.Run: %v", err)
		}
	}()

	hello := waitMsg(t, func(m protocol.WorkerClientMsg) bool { return m.Type == "hello" })
	if hello.Heartbeat == nil || hello.Heartbeat.Status != protocol.WorkerReady {
		t.Fatalf("expected status=ready after successful probe, got %+v", hello.Heartbeat)
	}

	// Subtest 2: Assign RENDER_SAMPLE_RANGE task, verify CAS download/upload + task_complete + contribution.
	job := protocol.Job{
		JobID:            "job-cluster-1",
		Mode:             protocol.JobModeStillClusterCycles,
		Engine:           protocol.EngineCycles,
		FinalizerProfile: protocol.FinalizerReplayVerified,
		BlenderVersion:   "5.3.1",
		Spec: protocol.JobSpec{
			Samples:      128,
			OutputFormat: "PNG",
			Manifest:     &manifest,
		},
	}
	task := protocol.Task{
		TaskID:          "task-range-1",
		JobID:           job.JobID,
		Kind:            protocol.TaskRenderSampleRange,
		FrameNum:        1,
		SampleStart:     0,
		SampleCount:     32,
		LeaseGeneration: 2,
		LeaseToken:      "lease-abc",
	}
	sendToWorker(t, protocol.WorkerServerMsg{
		Type: "assign_task",
		Task: &task,
		Job:  &job,
	})
	compMsg := waitMsg(t, func(m protocol.WorkerClientMsg) bool { return m.Type == "task_complete" && m.TaskID == "task-range-1" })
	if compMsg.Completion == nil || compMsg.Completion.OutputBlobSHA256 == "" || len(compMsg.Completion.Contributions) != 1 {
		t.Fatalf("expected uploaded EXR + sample contribution, got %+v", compMsg.Completion)
	}
	casMu.Lock()
	_, uploadedExists := casBlobs[compMsg.Completion.OutputBlobSHA256]
	casMu.Unlock()
	if !uploadedExists {
		t.Fatalf("expected uploaded output blob %s in Manager CAS", compMsg.Completion.OutputBlobSHA256)
	}

	// Subtest 3: Idle-Only instant <500ms cancel when user moves mouse (idle -> 0s).
	goodExec.SetTaskLatency(5 * time.Second)
	longTask := task
	longTask.TaskID = "task-yield-1"
	longTask.LeaseGeneration = 3
	sendToWorker(t, protocol.WorkerServerMsg{
		Type: "assign_task",
		Task: &longTask,
		Job:  &job,
	})
	// Wait briefly for task to enter running state, then simulate user returning!
	time.Sleep(60 * time.Millisecond)
	yieldStart := time.Now()
	idleSec.Store(0)

	failMsg := waitMsg(t, func(m protocol.WorkerClientMsg) bool { return m.Type == "task_failed" && m.TaskID == "task-yield-1" })
	yieldElapsed := time.Since(yieldStart)
	if yieldElapsed >= 500*time.Millisecond {
		t.Fatalf("Idle-Only yield took %v, exceeded <500ms SLO", yieldElapsed)
	}
	if failMsg.Failure == nil || failMsg.Failure.ErrorClass != protocol.ErrClassUserYield || !failMsg.Failure.NoStrike {
		t.Fatalf("expected ErrClassUserYield with NoStrike=true, got %+v", failMsg.Failure)
	}

	// Restore idle state & test Subtest 4: Warm Session + 36B RFVF binary streaming over Worker WS.
	idleSec.Store(300)
	sendToWorker(t, protocol.WorkerServerMsg{
		Type:    "start_session",
		Session: &protocol.WarmSession{SessionID: "sess-ws-1", Epoch: 1, Engine: protocol.EngineCycles, BlenderVersion: "5.3.1"},
		Job:     &job,
	})
	_ = waitMsg(t, func(m protocol.WorkerClientMsg) bool {
		return m.Type == "session_event" && m.SessionEvent != nil && m.SessionEvent.State == protocol.SessionWarm
	})
	sendToWorker(t, protocol.WorkerServerMsg{
		Type: "session_diff",
		Diff: &protocol.SessionDiff{SessionID: "sess-ws-1", Epoch: 1, Rev: 4, Class: protocol.DiffHot},
	})
	select {
	case rawFrame := <-binaryFrames:
		dec, err := protocol.DecodeBinaryFrame(rawFrame)
		if err != nil {
			t.Fatalf("DecodeBinaryFrame from worker WS: %v", err)
		}
		if dec.Header.Epoch != 1 || dec.Header.Rev != 4 {
			t.Fatalf("unexpected RFVF frame header: %+v", dec.Header)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RFVF binary frame streamed over worker WS")
	}
	sendToWorker(t, protocol.WorkerServerMsg{Type: "stop_session"})
	_ = waitMsg(t, func(m protocol.WorkerClientMsg) bool {
		return m.Type == "session_event" && m.SessionEvent != nil && m.SessionEvent.State == protocol.SessionClosed
	})
}

func TestLocalPolicyEngineOwnerPrecedence(t *testing.T) {
	// Build a 7x24 grid where Monday 10:00 (slot 20) is allowed and Monday 14:00 (slot 28) is disallowed.
	monSlots := make([]bool, 48)
	monSlots[20] = true
	grid := protocol.ScheduleGrid{"mon": monSlots}

	eng := NewLocalPolicyEngine(OwnerPolicyConfig{
		LocalOverrideMode: "none",
		ScheduleGrid:      grid,
		PauseOnBattery:    true,
		MaxGPUTempC:       88.0,
		AllowAutoexec:     false,
	})

	mon10 := time.Date(2026, 4, 6, 10, 15, 0, 0, time.UTC) // Monday
	mon14 := time.Date(2026, 4, 6, 14, 15, 0, 0, time.UTC) // Monday

	// 70W SwPowerCap on Blackwell stays Ready during allowed schedule window.
	d := eng.Evaluate(PolicySnapshot{
		Now:        mon10,
		ProbedOK:   true,
		GPUDevices: []protocol.GPUDeviceInfo{ProfileBlackwell24GB.GPU},
	})
	if d.Status != protocol.WorkerReady || !d.CanAcceptTasks {
		t.Fatalf("expected Ready with 70W SwPowerCap inside schedule window, got %+v", d)
	}

	// Outside schedule window -> paused + yield active task with NoStrike.
	d = eng.Evaluate(PolicySnapshot{Now: mon14, ProbedOK: true, ActiveTasks: 1})
	if d.Status != protocol.WorkerIdlePaused || !d.YieldActiveTask || d.YieldErrorClass != protocol.ErrClassUserYield || !d.YieldNoStrike {
		t.Fatalf("expected schedule pause yield, got %+v", d)
	}

	// Battery pause -> instant yield with NoStrike.
	d = eng.Evaluate(PolicySnapshot{Now: mon10, ProbedOK: true, ActiveTasks: 1, OnBattery: true})
	if d.Status != protocol.WorkerIdlePaused || !d.YieldActiveTask || d.YieldErrorClass != protocol.ErrClassUserYield || !d.YieldNoStrike {
		t.Fatalf("expected battery pause yield, got %+v", d)
	}

	// Thermal slowdown pauses admission.
	hotGPU := ProfileBlackwell24GB.GPU
	hotGPU.HwThermalSlowdown = true
	d = eng.Evaluate(PolicySnapshot{Now: mon10, ProbedOK: true, GPUDevices: []protocol.GPUDeviceInfo{hotGPU}})
	if d.Status != protocol.WorkerIdlePaused || d.CanAcceptTasks {
		t.Fatalf("expected thermal pause on HwThermalSlowdown, got %+v", d)
	}

	// Drain mode transitions draining -> drained without aborting active task.
	eng.SetLocalOverrideMode("drain")
	d = eng.Evaluate(PolicySnapshot{Now: mon10, ProbedOK: true, ActiveTasks: 1})
	if d.Status != protocol.WorkerDraining || d.CanAcceptTasks || d.YieldActiveTask {
		t.Fatalf("expected draining without yielding active task, got %+v", d)
	}
	d = eng.Evaluate(PolicySnapshot{Now: mon10, ProbedOK: true, ActiveTasks: 0})
	if d.Status != protocol.WorkerDrained || d.CanAcceptTasks {
		t.Fatalf("expected drained once active tasks=0, got %+v", d)
	}

	// Owner policy precedence: Manager cannot clear local drain or enable AllowAutoexec.
	wantAutoexec := true
	eng.ApplyManagerPolicy(protocol.WorkerPolicy{
		LocalOverrideMode: "force_active",
		AllowAutoexec:     &wantAutoexec,
	})
	cfg := eng.Config()
	if cfg.LocalOverrideMode != "drain" || cfg.AllowAutoexec {
		t.Fatalf("Manager overrode owner local policy: %+v", cfg)
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func containsSlice(s []string, target string) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}
