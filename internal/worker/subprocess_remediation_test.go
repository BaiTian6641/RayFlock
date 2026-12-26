// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestMissingBlendFailsBeforeLaunch(t *testing.T) {
	e := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{})
	for _, path := range []string{"", filepath.Join(t.TempDir(), "missing.blend"), t.TempDir()} {
		_, task := e.RunTask(t.Context(), protocol.TaskExecSpec{BlendPath: path}, nil)
		_, final := e.RunFinalize(t.Context(), protocol.FinalizeExecSpec{BlendPath: path})
		_, warm := e.StartWarmSession(t.Context(), protocol.WarmSessionStartSpec{BlendPath: path})
		for _, err := range []error{task, final, warm} {
			if err == nil || !strings.Contains(err.Error(), "blend file") {
				t.Fatalf("invalid blend file %q: %v", path, err)
			}
		}
	}
}

func pythonLauncher(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix shebang")
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python 3")
	}
	path := filepath.Join(t.TempDir(), "blender")
	if err = os.WriteFile(path, []byte("#!"+py+"\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSubprocessRejectsInvalidOutputsAndStartup(t *testing.T) {
	dir := t.TempDir()
	blend := filepath.Join(dir, "fixture.blend")
	if err := os.WriteFile(blend, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := pythonLauncher(t, `
import json, os, sys, time
from pathlib import Path
def arg(k): return sys.argv[sys.argv.index(k)+1]
assert arg("--python-exit-code") == "1"
spec = json.loads(Path(arg("--spec")).read_text())
assert os.environ["OCIO"] == os.environ["EXPECTED_OCIO"]
script = Path(arg("--python")).name
mode = os.environ["RESULT_MODE"]
if script == "warm_session_worker.py":
    if mode == "error": print('{"type":"error","message":"broken scene"}',flush=True)
    if mode == "timeout": time.sleep(30)
    sys.exit(0)
if script == "merge_exr_oiio.py":
    Path(spec["merged_exr_path"]).write_bytes(b"exr")
    sys.exit(0)
result = Path(arg("--result"))
output = Path(spec["output_dir"])/"image.png"
if mode == "missing": sys.exit(0)
if mode == "bad":
    result.write_text("{")
    sys.exit(0)
if mode == "link":
    output.symlink_to(os.environ["EXPECTED_OCIO"])
else:
    output.write_bytes(b"" if mode=="empty" else b"png")
if mode == "raw": output = spec["merged_exr_path"]
payload = {"ok": mode != "false", "output_path": str(output), "final_output_path": str(output)}
if mode == "stdout":
    print("RAYFLOCK_FINALIZE_JSON:"+json.dumps(payload),flush=True)
else:
    result.write_text(json.dumps(payload))
`)
	e := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin, WarmFrameStdout: true, WarmReadyTimeout: time.Second})
	t.Setenv("EXPECTED_OCIO", blend)
	env := map[string]string{"OCIO": blend}
	ctx := withLaunchOptions(t.Context(), launchOptions{EnvOverrides: env})
	for _, mode := range []string{"missing", "bad", "link", "empty", "false", "raw", "stdout"} {
		t.Setenv("RESULT_MODE", mode)
		if mode != "raw" && mode != "stdout" {
			_, err := e.RunTask(ctx, protocol.TaskExecSpec{Task: protocol.Task{Kind: protocol.TaskRenderFrame}, BlendPath: blend, OutputDir: t.TempDir(), EnvOverrides: env}, nil)
			if err == nil {
				t.Fatalf("render accepted %s", mode)
			}
		}
		spec := protocol.FinalizeExecSpec{Job: protocol.Job{FinalizerProfile: protocol.FinalizerReplayVerified}, Slices: []protocol.FinalizeSliceInput{{}}, BlendPath: blend, OutputDir: t.TempDir()}
		_, err := e.RunFinalize(ctx, spec)
		if (mode == "stdout") != (err == nil) {
			t.Fatalf("replay mode %s: %v", mode, err)
		}
	}
	for _, mode := range []string{"error", "exit", "timeout"} {
		t.Setenv("RESULT_MODE", mode)
		if mode == "timeout" {
			e.cfg.WarmReadyTimeout = 100 * time.Millisecond
		}
		_, err := e.StartWarmSession(ctx, protocol.WarmSessionStartSpec{SandboxDir: t.TempDir(), BlendPath: blend})
		if err == nil || (mode == "error" && !strings.Contains(err.Error(), "broken scene")) || (mode == "timeout" && !strings.Contains(err.Error(), "timed out")) {
			t.Fatalf("startup %s: %v", mode, err)
		}
	}
}

func TestProbeRequestsSelectedBackend(t *testing.T) {
	bin := pythonLauncher(t, `
import os,json,sys
def arg(k): return sys.argv[sys.argv.index(k)+1]
assert arg("--device")==os.environ["EXPECTED_BACKEND"]
if arg("--device") == "CPU":
    assert "--gpu-uuids" not in sys.argv
else:
    assert arg("--gpu-uuids")==os.environ["EXPECTED_UUIDS"]
with open(arg("--out"),"w") as out:
    json.dump({"device_backend":arg("--device"),"verified":{"cycles_verified":not os.getenv("FAIL_GPU"),"eevee_verified":True}},out)
`)
	tel := NewTelemetryCollector(TelemetryConfig{OptiXCacheDir: t.TempDir(), Runner: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("NVIDIA RTX, gpu, 580, 24000, 16000, 70, 70, Active, Not Active, 0, 43, 12.0\nNVIDIA RTX, gpu2, 580, 12000, 8000, 70, 70, Active, Not Active, 0, 43, 12.0"), nil
	}})
	e := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin, Telemetry: tel})
	t.Setenv("EXPECTED_BACKEND", "OPTIX")
	t.Setenv("EXPECTED_UUIDS", "gpu,gpu2")
	t.Setenv("FAIL_GPU", "")
	if caps, err := e.Probe(t.Context()); err != nil || primaryBackend(caps) != "OPTIX" {
		t.Fatalf("GPU probe: %v", err)
	}
	t.Setenv("EXPECTED_UUIDS", "gpu2")
	selected := func(id string) context.Context {
		return withLaunchOptions(t.Context(), launchOptions{policy: OwnerPolicyConfig{
			EnabledGPUUUIDsSet: true, EnabledGPUUUIDs: []string{id},
		}})
	}
	if caps, err := e.Probe(selected("gpu2")); err != nil || caps.GPUDevices[0].Enabled || !caps.GPUDevices[1].Enabled {
		t.Fatalf("filtered GPU probe: %v %+v", err, caps.GPUDevices)
	}
	if _, err := e.Probe(selected("absent")); err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("unavailable GPU: %v", err)
	}
	t.Setenv("EXPECTED_UUIDS", "gpu,gpu2")
	t.Setenv("FAIL_GPU", "1")
	if _, err := e.Probe(t.Context()); err == nil {
		t.Fatal("EEVEE alone promoted failed GPU")
	}
	t.Setenv("FAIL_GPU", "")
	t.Setenv("EXPECTED_BACKEND", "CPU")
	e.cfg.CPUOnly = true
	if caps, err := e.Probe(t.Context()); err != nil || primaryBackend(caps) != "CPU" {
		t.Fatalf("CPU probe: %v", err)
	}
}
