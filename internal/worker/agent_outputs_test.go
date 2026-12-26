// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestFrameFileOutputsThroughSubprocessAndCAS(t *testing.T) {
	bin := pythonLauncher(t, `
import json, sys
from pathlib import Path
def arg(k): return sys.argv[sys.argv.index(k)+1]
if Path(arg("--python")).name == "probe_node.py":
    Path(arg("--out")).write_text(json.dumps({"verified":{"cycles_verified":True}}))
    sys.exit()
assert Path(arg("--python")).name == "render_frame.py"
spec = json.loads(Path(arg("--spec")).read_text())
assert spec["allow_autoexec"] and "--enable-autoexec" in sys.argv
out = Path(spec["output_dir"])
primary = out / "frame.png"
primary.write_bytes(b"primary")
files = []
for name in ("first", "second"):
    p = out / "file_outputs" / name / "frame.png"
    p.parent.mkdir(parents=True)
    p.write_text(name)
    files.append(str(p))
print("RAYFLOCK_RESULT_JSON:" + json.dumps({"ok":True,"output_path":str(primary),"file_output_paths":files}))
`)
	f := newSceneFixture(t)
	ex := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin, CPUOnly: true})
	var mu sync.Mutex
	uploaded := map[string]int{}
	link := connectTestAgent(t, ex, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			f.serveBlob(w, r)
			return
		}
		z, err := zstd.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer z.Close()
		data, err := io.ReadAll(z)
		if err != nil || digest(data) != filepath.Base(r.URL.Path) {
			t.Errorf("bad CAS body %q: %v", data, err)
		}
		mu.Lock()
		uploaded[string(data)]++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	key, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	link.agent.policy.SetOwnerPolicy(OwnerPolicyConfig{AllowAutoexec: true})
	link.agent.handleServerMessage(t.Context(), protocol.WorkerServerMsg{Type: "hello_ack", AdminPublicKeys: [][]byte{key}})
	for _, mode := range []protocol.JobMode{protocol.JobModeStillSingle, protocol.JobModeAnimationPool} {
		job := protocol.Job{JobID: "job", Mode: mode, ManifestHash: f.hash, AllowAutoexec: true, AutoexecGrantSig: auth.SignAutoexecGrant(priv, f.hash)}
		task := protocol.Task{TaskID: string(mode), Kind: protocol.TaskRenderFrame, FrameNum: 17, LeaseGeneration: 3}
		link.agent.assignTask(t.Context(), task, job, nil)
		result := link.next(t, "task_complete").Completion
		if result.OutputBlobSHA256 != digest([]byte("primary")) || len(result.Artifacts) != 3 {
			t.Fatalf("lost primary or file outputs: %+v", result)
		}
		names, ids := map[string]bool{}, map[string]bool{}
		for i, value := range []string{"primary", "first", "second"} {
			art := result.Artifacts[i]
			if art.Kind != protocol.ArtifactFrameOutput || names[art.Name] || ids[art.ArtifactID] || art.JobID != job.JobID ||
				art.BlobSHA256 != digest([]byte(value)) || art.SizeBytes != int64(len(value)) || art.ContentType != "image/png" ||
				art.FrameNum == nil || *art.FrameNum != 17 || (i == 0 && art.Name != "frame.png") {
				t.Fatalf("unexpected artifact %d: %+v", i, art)
			}
			names[art.Name], ids[art.ArtifactID] = true, true
		}
	}
	link.agent.execWG.Wait()
	if dirs, err := os.ReadDir(filepath.Join(link.agent.cacheDir, "sandboxes")); err != nil || len(dirs) != 0 {
		t.Fatalf("sandbox cleanup: %v %v", dirs, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, value := range []string{"primary", "first", "second"} {
		if uploaded[value] != 2 {
			t.Errorf("missing uploads: %v", uploaded)
		}
	}
}

func TestSubprocessRejectsUnsafeFileOutputs(t *testing.T) {
	bin := pythonLauncher(t, `
import json, sys
from pathlib import Path
def arg(k): return sys.argv[sys.argv.index(k)+1]
spec = json.loads(Path(arg("--spec")).read_text())
out = Path(spec["output_dir"])
primary = out / "primary.png"
primary.write_bytes(b"png")
aux = out / "aux.png"
mode = spec["task"]["task_id"]
if mode=="empty": aux.touch()
if mode=="directory": aux.mkdir()
if mode=="symlink": aux.symlink_to(primary)
if mode=="outside": aux=Path(spec["blend_path"])
if mode=="parent":
    (out/"nested").symlink_to(Path(spec["sandbox_dir"]),target_is_directory=True)
    aux=out/"nested"/"scene.blend"
Path(arg("--result")).write_text(json.dumps({"output_path":str(primary),"file_output_paths":[str(aux)]}))
`)
	dir := t.TempDir()
	blend := filepath.Join(dir, "scene.blend")
	if err := os.WriteFile(blend, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ex := NewSubprocessBlenderExecutor(SubprocessExecutorConfig{BlenderBinary: bin})
	for _, mode := range []string{"missing", "empty", "directory", "symlink", "outside", "parent"} {
		s := protocol.TaskExecSpec{Task: protocol.Task{Kind: protocol.TaskRenderFrame, TaskID: mode}, BlendPath: blend, SandboxDir: dir, OutputDir: filepath.Join(dir, mode)}
		if _, err := ex.RunTask(t.Context(), s, nil); err == nil {
			t.Errorf("accepted %s auxiliary path", mode)
		}
	}
}

func TestSharedMountCannotEscapeViaSymlink(t *testing.T) {
	base := t.TempDir()
	mount := filepath.Join(base, "mount")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("scene")
	for _, dir := range []string{base, mount} {
		if err := os.WriteFile(filepath.Join(dir, "scene.blend"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("..", filepath.Join(mount, "escape")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	srv := httptest.NewTestServer(t, http.NotFoundHandler())
	a := newTestAgent(t, srv, NewMockBlenderExecutor(MockExecutorConfig{}))
	a.policy.SetOwnerPolicy(OwnerPolicyConfig{SharedMounts: map[string]string{"assets": mount}})
	m := protocol.Manifest{SchemaVersion: 1, MainBlendPath: "main.blend", Entries: []protocol.ManifestEntry{
		{VirtualPath: "main.blend", SHA256: digest(data), SizeBytes: int64(len(data)), SharedHint: "assets:/scene.blend"},
	}}
	if _, err := a.materializeManifest(t.Context(), m, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	m.Entries[0].SharedHint = "assets:/escape/scene.blend"
	dst := t.TempDir()
	if _, err := a.materializeManifest(t.Context(), m, dst); err == nil {
		t.Fatal("accepted escape with matching hash")
	}
	if _, err := os.Stat(filepath.Join(dst, m.MainBlendPath)); !os.IsNotExist(err) {
		t.Fatalf("published escaped file: %v", err)
	}
}

func TestCASIndependentOfControlTimeout(t *testing.T) {
	data := []byte("render")
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write(data)
	}))
	srv.Client().Timeout = time.Millisecond
	a := newTestAgent(t, srv, NewMockBlenderExecutor(MockExecutorConfig{}))
	if a.client.Timeout != time.Millisecond || a.casClient.Timeout != 0 {
		t.Fatal("unexpected control or CAS timeout")
	}
	if tr, ok := a.casClient.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout == 0 || tr.DialContext == nil {
		t.Fatal("missing transfer connection bounds")
	}
	dst := filepath.Join(t.TempDir(), "out.exr")
	if err := a.fetchBlobToFile(t.Context(), digest(data), dst); err != nil {
		t.Fatal(err)
	}
	if got, _, err := a.uploadFileToManagerCAS(t.Context(), dst); err != nil || got != digest(data) {
		t.Fatalf("upload: %q %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.fetchBlobToFile(ctx, digest(data), dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download: %v", err)
	}
	if _, _, err := a.uploadFileToManagerCAS(ctx, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled upload: %v", err)
	}
}
