// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestBlenderWarmSessionSmoke(t *testing.T) {
	const installed = "/Applications/Blender.app/Contents/MacOS/Blender"
	bin := installed
	if _, err := os.Stat(bin); os.IsNotExist(err) {
		var err error
		bin, err = exec.LookPath("blender")
		if err != nil {
			if os.Getenv("RAYFLOCK_REQUIRE_BLENDER") == "1" {
				t.Fatalf("RAYFLOCK_REQUIRE_BLENDER=1 but Blender is unavailable: %v", err)
			}
			t.Skip("Blender not installed")
		}
	}
	scripts, err := filepath.Abs("../../blender")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	args := BuildBlenderArgs("", filepath.Join(scripts, "golden", "scenes.py"), false, []string{"build-gate4a", "--out-dir", dir})
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = ScrubChildEnv(os.Environ(), nil)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create Blender fixture: %v\n%s", err, out)
	}
	executor := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin, ScriptsDir: scripts, WarmFrameStdout: true})
	h, err := executor.StartWarmSession(ctx, protocol.WarmSessionStartSpec{
		BlendPath: filepath.Join(dir, "scene_gate4a_alpha.blend"), SandboxDir: dir,
		Session:     protocol.WarmSession{SessionID: "smoke", Epoch: 2, Engine: protocol.EngineCycles},
		ResolutionX: 32, ResolutionY: 24, DeviceBackend: "CPU", Codec: "png_sdr8",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	events := h.(*subprocessWarmSessionHandle).Events()
	event := func(kind string) protocol.SessionEvent {
		t.Helper()
		select {
		case ev, open := <-events:
			if !open || ev.Type != kind {
				t.Fatalf("expected %s, got %+v", kind, ev)
			}
			return ev
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return protocol.SessionEvent{}
	}
	// An invalid target exercises the production patches.py error path.
	if err = h.SendDiff(ctx, protocol.SessionDiff{SessionID: "smoke", Epoch: 2, Rev: 1, Class: protocol.DiffHot, Lights: []protocol.LightPatch{{Name: "nonexistent"}}}); err != nil {
		t.Fatal(err)
	}
	if ev := event("error"); ev.Message == "" {
		t.Fatal("missing patch error detail")
	}
	samples := 1
	if err = h.SendDiff(ctx, protocol.SessionDiff{SessionID: "smoke", Epoch: 2, Rev: 2, Class: protocol.DiffHot, Samples: &samples}); err != nil {
		t.Fatal(err)
	}
	if ev := event("ack_rev"); ev.Epoch != 2 || ev.Rev != 2 {
		t.Fatalf("wrong ack %+v", ev)
	}
	select {
	case raw := <-h.Frames():
		frame, err := protocol.DecodeBinaryFrame(raw)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Header.Rev != 2 || frame.Header.Epoch != 2 || frame.Header.Width != 32 || frame.Header.Height != 24 || frame.Header.Codec != protocol.FrameCodecPNGSDR8 || len(frame.Payload) == 0 {
			t.Fatalf("invalid frame %+v", frame.Header)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = h.CancelRevision(ctx, 2, 2); err != nil {
		t.Fatal(err)
	}
	if ev := event("canceled"); ev.Epoch != 2 || ev.Rev != 2 {
		t.Fatalf("wrong cancel %+v", ev)
	}
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	event("closed")
}

// Exercise the checked-in Python command dispatcher and patches on hosts with
// Python but without Blender. Only scene data and image generation are replaced.
func TestWarmPythonProtocol(t *testing.T) {
	bin := pythonLauncher(t, `
import runpy, sys, types, json
from pathlib import Path
sys.dont_write_bytecode = True
sys.modules["bpy"] = types.ModuleType("bpy")
sys.modules["numpy"] = types.ModuleType("numpy")
ns=runpy.run_path(sys.argv[sys.argv.index("--python")+1])
worker=ns["Session"]
N=types.SimpleNamespace
light=N(type="LIGHT",data=N(energy=1))
scene=N(objects={"Key":light},render=N(resolution_x=40,resolution_y=24,engine="CYCLES",use_persistent_data=True))
worker.__init__.__globals__["load_snapshot"]=lambda cfg: scene
spec=ns["common"].read_spec()
assert spec["codec"] == "RGBA16F_ZSTD"
sess=worker(spec)
assert sess.codec == 3
sess.event("ready")
for line in sys.stdin:
    cmd=json.loads(line)
    assert "cmd" in cmd and "type" not in cmd
    sess.command(cmd)
    if sess.closing:
        sess.event("closed")
        break
    if cmd["cmd"]=="apply_diff":
        assert light.data.energy==2.5
        sess.event("ack_rev")
`)
	scripts, err := filepath.Abs("../../blender")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	blend := filepath.Join(dir, "scene.blend")
	if err := os.WriteFile(blend, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ex := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin, ScriptsDir: scripts, WarmFrameStdout: true, WarmReadyTimeout: 5 * time.Second})
	h, err := ex.StartWarmSession(t.Context(), protocol.WarmSessionStartSpec{Session: protocol.WarmSession{SessionID: "wire", Epoch: 4}, Codec: "rgba16f_zstd", SandboxDir: dir, BlendPath: blend})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	energy := 2.5
	if err = h.SendDiff(t.Context(), protocol.SessionDiff{SessionID: "wire", Class: protocol.DiffHot, Epoch: 4, Rev: 7, Lights: []protocol.LightPatch{{Name: "Key", Energy: &energy}}}); err != nil {
		t.Fatal(err)
	}
	if err = h.CancelRevision(t.Context(), 4, 7); err != nil {
		t.Fatal(err)
	}
	if err = h.Close(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ack_rev", "canceled", "closed"} {
		ev := awaitValue(t, h.(*subprocessWarmSessionHandle).Events())
		if ev.Type != want || ev.Epoch != 4 || ev.Rev != 7 {
			t.Fatalf("expected %q from Python, got %+v", want, ev)
		}
	}
}
