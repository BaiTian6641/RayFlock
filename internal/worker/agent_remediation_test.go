// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

type sceneFixture struct {
	manifest protocol.Manifest
	hash     string
	blobs    map[string][]byte
}

func newSceneFixture(t *testing.T) sceneFixture {
	t.Helper()
	m := protocol.Manifest{SchemaVersion: 1, MainBlendPath: "main.blend", OCIOConfigPath: "cas/color/config.ocio"}
	b := map[string][]byte{}
	for _, name := range []string{m.MainBlendPath, m.OCIOConfigPath} {
		data := []byte("fixture " + name)
		hash := digest(data)
		b[hash] = data
		m.Entries = append(m.Entries, protocol.ManifestEntry{VirtualPath: name, SHA256: hash, SizeBytes: int64(len(data))})
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b[digest(raw)] = raw
	return sceneFixture{m, digest(raw), b}
}

func (f sceneFixture) serveBlob(w http.ResponseWriter, r *http.Request) {
	if data, ok := f.blobs[filepath.Base(r.URL.Path)]; ok {
		_, _ = w.Write(data)
		return
	}
	http.NotFound(w, r)
}

func newTestAgent(t *testing.T, srv *httptest.Server, ex contracts.BlenderExecutor) *WorkerAgent {
	t.Helper()
	client := srv.Client()
	a, err := NewWorkerAgent(WorkerAgentConfig{WorkerID: "test", ManagerURL: srv.URL, HTTPClient: client, CacheDir: t.TempDir(), Executor: ex,
		LeaseRenewInterval: 10 * time.Millisecond, HeartbeatInterval: time.Hour,
		IdleSecondsFunc: func(context.Context) int { return 600 }, OnBatteryFunc: func(context.Context) bool { return false }, UMAPressureFunc: func(context.Context) UMAPressure { return UMAPressureNormal },
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestManifestAuthorityAndIsolation(t *testing.T) {
	f := newSceneFixture(t)
	bad := []byte("bad manifest")
	f.blobs[digest(bad)] = []byte("wrong bytes")
	invalid := []byte(`{"schema_version":0}`)
	f.blobs[digest(invalid)] = invalid
	srv := httptest.NewTestServer(t, http.HandlerFunc(f.serveBlob))
	a := newTestAgent(t, srv, NewSubprocessBlenderExecutor(SubprocessExecutorConfig{}))
	job := protocol.Job{ManifestHash: f.hash}
	blend, env, err := a.prepareScene(t.Context(), &job, t.TempDir())
	if err != nil || job.Spec.Manifest == nil || !filepath.IsAbs(env["OCIO"]) {
		t.Fatalf("CAS-only scene: %v %+v", err, env)
	}
	cache := filepath.Join(a.cacheDir, "blobs", f.manifest.Entries[0].SHA256)
	orig, _ := os.Stat(cache)
	copyInfo, _ := os.Stat(blend)
	if os.SameFile(orig, copyInfo) {
		t.Fatal("sandbox shares cache inode")
	}
	if err := os.WriteFile(blend, []byte("overwritten"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(cache); err != nil || digest(data) != f.manifest.Entries[0].SHA256 {
		t.Fatal("local cache was modified")
	}
	mismatch := f.manifest
	mismatch.BlenderVersion = "wrong"
	for _, tc := range []protocol.Job{
		{ManifestHash: f.hash, Spec: protocol.JobSpec{Manifest: &mismatch}},
		{ManifestHash: digest(bad), Spec: job.Spec},
		{ManifestHash: digest(invalid)},
		{ManifestHash: digest(nil), Spec: job.Spec},
		{Spec: job.Spec},
		{},
	} {
		if _, _, err := a.prepareScene(t.Context(), &tc, t.TempDir()); err == nil {
			t.Fatalf("accepted invalid job %+v", tc)
		}
	}
	// A good cached manifest cannot hide a failed later Manager fetch.
	delete(f.blobs, f.hash)
	if _, _, err := a.prepareScene(t.Context(), &job, t.TempDir()); err == nil {
		t.Fatal("used stale manifest")
	}
}

func TestAutoexecRequiresOwnerAndGrant(t *testing.T) {
	key, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	job := protocol.Job{ManifestHash: digest([]byte("scene")), AllowAutoexec: true}
	a := &WorkerAgent{policy: NewLocalPolicyEngine(OwnerPolicyConfig{AllowAutoexec: true})}
	if a.autoexecAllowed(job) {
		t.Fatal("unsigned grant")
	}
	job.AutoexecGrantSig = auth.SignAutoexecGrant(priv, job.ManifestHash)
	a.cfg.AdminPublicKeys = []ed25519.PublicKey{nil, key}
	if !a.autoexecAllowed(job) {
		t.Fatal("valid domain-separated grant rejected")
	}
	job.ManifestHash = digest(nil)
	if a.autoexecAllowed(job) {
		t.Fatal("grant reused for another manifest")
	}
	a.cfg.AdminPublicKeys = nil
	a.policy.SetOwnerPolicy(OwnerPolicyConfig{})
	if a.autoexecAllowed(job) {
		t.Fatal("missing owner opt-in")
	}
}

type sizeStore struct {
	contracts.BlobStore
	sizes map[string]int64
}

func (s sizeStore) CheckMissing(_ context.Context, h []string) ([]string, []string, error) {
	return h, nil, nil
}
func (s sizeStore) PutStream(_ context.Context, h string, n int64, _ protocol.Codec, _ io.Reader) (protocol.BlobMeta, error) {
	s.sizes[h] = n
	return protocol.BlobMeta{}, nil
}
func (s sizeStore) MaterializeSandbox(context.Context, protocol.Manifest, string, map[string]string) (string, error) {
	return "", protocol.ErrNotFound
}

func TestBlobStoreExpectedSizeAndMaterializationError(t *testing.T) {
	f := newSceneFixture(t)
	srv := httptest.NewTestServer(t, http.HandlerFunc(f.serveBlob))
	a := newTestAgent(t, srv, NewMockBlenderExecutor(MockExecutorConfig{}))
	store := sizeStore{sizes: map[string]int64{}}
	a.cfg.BlobStore = store
	f.manifest.Entries[0].SizeBytes = 0
	if _, err := a.materializeManifest(t.Context(), f.manifest, t.TempDir()); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatal(err)
	}
	for _, e := range f.manifest.Entries {
		if n, ok := store.sizes[e.SHA256]; !ok || n != e.SizeBytes {
			t.Fatalf("expected size %d, got %d", e.SizeBytes, n)
		}
	}
}

type testExecutor struct {
	*MockBlenderExecutor
	task  func(context.Context, protocol.TaskExecSpec) (protocol.TaskExecResult, error)
	final func(context.Context, protocol.FinalizeExecSpec) (protocol.FinalizeResult, error)
	warm  func(context.Context, protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error)
}

func (e *testExecutor) RunTask(ctx context.Context, s protocol.TaskExecSpec, _ func(protocol.TaskProgress)) (protocol.TaskExecResult, error) {
	return e.task(ctx, s)
}
func (e *testExecutor) RunFinalize(ctx context.Context, s protocol.FinalizeExecSpec) (protocol.FinalizeResult, error) {
	return e.final(ctx, s)
}
func (e *testExecutor) StartWarmSession(ctx context.Context, s protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
	return e.warm(ctx, s)
}

func awaitValue[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case x := <-c:
		return x
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
	}
	var zero T
	return zero
}

type testLink struct {
	agent  *WorkerAgent
	msgs   chan protocol.WorkerClientMsg
	cancel context.CancelFunc
	done   chan struct{}
}

func connectTestAgent(t *testing.T, ex contracts.BlenderExecutor, cas http.HandlerFunc) *testLink {
	t.Helper()
	l := &testLink{msgs: make(chan protocol.WorkerClientMsg, 128), done: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cas/blobs/", cas)
	mux.HandleFunc("/api/v1/ws/worker", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			var m protocol.WorkerClientMsg
			if err := wsjson.Read(r.Context(), c, &m); err != nil {
				return
			}
			select {
			case l.msgs <- m:
			case <-t.Context().Done():
				return
			}
		}
	})
	srv := httptest.NewTestServer(t, mux)
	l.agent = newTestAgent(t, srv, ex)
	ctx, cancel := context.WithCancel(t.Context())
	l.cancel = cancel
	go func() { defer close(l.done); _ = l.agent.Run(ctx) }()
	t.Cleanup(func() { cancel(); awaitValue(t, l.done) })
	if m := awaitValue(t, l.msgs); m.Type != "hello" || m.Heartbeat.Status != protocol.WorkerReady {
		t.Fatalf("unexpected hello %+v", m)
	}
	return l
}

func (l *testLink) next(t *testing.T, kind string) protocol.WorkerClientMsg {
	t.Helper()
	for {
		m := awaitValue(t, l.msgs)
		if m.Type == kind {
			return m
		}
		if m.Type != "heartbeat" {
			t.Fatalf("wanted %s, got %s: %+v %+v", kind, m.Type, m.Failure, m.SessionEvent)
		}
	}
}

func checkOCIO(t *testing.T, env map[string]string) {
	t.Helper()
	if b, err := os.ReadFile(env["OCIO"]); err != nil || string(b) != "fixture cas/color/config.ocio" {
		t.Errorf("OCIO missing: %v %q", err, b)
	}
}

func TestLeaseThroughCASRenderFinalizeAndUpload(t *testing.T) {
	f := newSceneFixture(t)
	stages := make(chan string)
	release := make(chan struct{})
	wait := func(ctx context.Context, stage string) {
		select {
		case stages <- stage:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	var puts atomic.Int32
	cas := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			if filepath.Base(r.URL.Path) == f.hash {
				wait(r.Context(), "manifest")
			}
			f.serveBlob(w, r)
			return
		}
		if r.ContentLength >= 0 || r.Header.Get("Content-Encoding") != "zstd" {
			t.Errorf("upload was not streaming: %d", r.ContentLength)
		}
		z, err := zstd.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer z.Close()
		data, err := io.ReadAll(z)
		if err != nil || digest(data) != filepath.Base(r.URL.Path) || strconv.Itoa(len(data)) != r.Header.Get("X-RayFlock-Uncompressed-Size") {
			t.Errorf("invalid CAS upload: %v", err)
		}
		puts.Add(1)
		wait(r.Context(), "upload")
		if string(data) == "reject.webp" {
			http.Error(w, "rejected", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}
	ex := &testExecutor{MockBlenderExecutor: NewMockBlenderExecutor(MockExecutorConfig{})}
	ex.task = func(ctx context.Context, s protocol.TaskExecSpec) (protocol.TaskExecResult, error) {
		checkOCIO(t, s.EnvOverrides)
		if s.Job.Spec.Manifest == nil || s.AllowAutoexec {
			t.Error("missing verified scene or unsafe autoexec")
		}
		wait(ctx, "render")
		path := filepath.Join(s.OutputDir, "frame.exr")
		return protocol.TaskExecResult{OutputPath: path, PeakVRAMMB: 99, DurationMS: 42, SamplesPerSec: 77}, os.WriteFile(path, []byte("frame"), 0600)
	}
	ex.final = func(ctx context.Context, s protocol.FinalizeExecSpec) (protocol.FinalizeResult, error) {
		checkOCIO(t, launchOptionsFrom(ctx).EnvOverrides)
		wait(ctx, "finalize")
		write := func(name string) string {
			path := filepath.Join(s.OutputDir, name)
			if err := os.WriteFile(path, []byte(name), 0600); err != nil {
				t.Error(err)
			}
			return path
		}
		paths := []string{write("aux.png"), write("aux.exr")}
		switch s.Task.TaskID {
		case "missing":
			paths = []string{filepath.Join(s.OutputDir, "missing")}
		case "reject":
			paths = []string{write("reject.webp")}
		}
		return protocol.FinalizeResult{FinalOutputPath: write("final.webp"), FileOutputPaths: paths}, nil
	}
	link := connectTestAgent(t, ex, cas)
	for _, tc := range []struct {
		id     string
		kind   protocol.TaskKind
		stages string
		want   string
	}{
		{"scout", protocol.TaskScoutFrame, "manifest render", "task_complete"},
		{"frame", protocol.TaskRenderFrame, "manifest render upload", "task_complete"},
		{"final", protocol.TaskFinalizeMerge, "manifest finalize upload upload upload", "task_complete"},
		{"missing", protocol.TaskFinalizeMerge, "manifest finalize", "task_failed"},
		{"reject", protocol.TaskFinalizeMerge, "manifest finalize upload", "task_failed"},
	} {
		task := protocol.Task{TaskID: tc.id, Kind: tc.kind, LeaseGeneration: 9, LeaseToken: "fenced"}
		link.agent.assignTask(t.Context(), task, protocol.Job{ManifestHash: f.hash, AllowAutoexec: true}, nil)
		for _, stage := range strings.Fields(tc.stages) {
			if got := awaitValue(t, stages); got != stage {
				t.Fatalf("stage=%q, want %q", got, stage)
			}
			for {
				h := link.next(t, "heartbeat")
				if h.TaskID != tc.id {
					continue
				}
				if h.LeaseGen != 9 || h.LeaseToken != "fenced" || h.Heartbeat == nil || h.Heartbeat.ActiveTasks < 1 {
					t.Fatalf("invalid renewal %+v", h)
				}
				break
			}
			release <- struct{}{}
		}
		c := link.next(t, tc.want).Completion
		switch tc.id {
		case "scout":
			if c.PeakVRAMMB != 99 || c.DurationMS != 42 || c.SamplesPerSec != 0 || len(c.Artifacts) != 0 || c.OutputBlobSHA256 != "" || puts.Load() != 0 {
				t.Fatalf("scout delivery: %+v", c)
			}
		case "frame":
			if len(c.Artifacts) != 1 || c.Artifacts[0].Kind != protocol.ArtifactFrameOutput || c.Artifacts[0].ContentType != "image/x-exr" {
				t.Fatalf("frame: %+v", c)
			}
		case "final":
			if len(c.Artifacts) != 3 || c.OutputBlobSHA256 != c.Artifacts[2].BlobSHA256 || c.Artifacts[2].Name != "final.webp" {
				t.Fatalf("final outputs: %+v", c)
			}
			for i, mime := range []string{"image/png", "image/x-exr", "image/webp"} {
				a := c.Artifacts[i]
				if a.Kind != protocol.ArtifactFinalOutput || a.ContentType != mime || a.BlobSHA256 != digest([]byte(a.Name)) {
					t.Fatalf("artifact: %+v", a)
				}
			}
		}
	}
}

type eventHandle struct {
	commands chan string
	events   chan protocol.SessionEvent
	frames   chan []byte
	closed   atomic.Bool
}

func (h *eventHandle) SendDiff(_ context.Context, d protocol.SessionDiff) error {
	h.commands <- fmt.Sprintf("apply %d", d.Rev)
	return nil
}
func (h *eventHandle) CancelRevision(_ context.Context, epoch, rev uint64) error {
	h.commands <- fmt.Sprintf("cancel %d %d", epoch, rev)
	return nil
}
func (h *eventHandle) Frames() <-chan []byte                { return h.frames }
func (h *eventHandle) Events() <-chan protocol.SessionEvent { return h.events }
func (h *eventHandle) Close() error {
	if !h.closed.Swap(true) {
		h.events <- protocol.SessionEvent{Type: "closed", Epoch: 3, Rev: 2, Message: "actual close"}
		close(h.events)
		close(h.frames)
	}
	return nil
}

func TestProvisioningQueueEventsAndCancel(t *testing.T) {
	f := newSceneFixture(t)
	ex := &testExecutor{MockBlenderExecutor: NewMockBlenderExecutor(MockExecutorConfig{})}
	h := &eventHandle{commands: make(chan string, 8), events: make(chan protocol.SessionEvent, 8), frames: make(chan []byte)}
	started := make(chan struct{})
	ready := make(chan struct{})
	ex.warm = func(ctx context.Context, s protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
		opts := launchOptionsFrom(ctx)
		checkOCIO(t, opts.EnvOverrides)
		if s.ResolutionX != 128 || s.ResolutionY != 72 || opts.Codec != "RGBA8_RAW" || s.AllowAutoexec {
			t.Errorf("incorrect warm spec %+v %+v", s, opts)
		}
		close(started)
		select {
		case <-ready:
			return h, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	link := connectTestAgent(t, ex, f.serveBlob)
	ctx := withLaunchOptions(t.Context(), launchOptions{Codec: "RGBA8_RAW"})
	send := func(m protocol.WorkerServerMsg) { link.agent.handleServerMessage(ctx, m) }
	session := protocol.WarmSession{SessionID: "live", Epoch: 3, ManifestHash: f.hash}
	width, height := 128, 72
	send(protocol.WorkerServerMsg{Type: "start_session", Session: &session, Diff: &protocol.SessionDiff{ResolutionX: &width, ResolutionY: &height}})
	awaitValue(t, started)
	for rev := uint64(1); rev <= 2; rev++ {
		send(protocol.WorkerServerMsg{Type: "session_diff", Diff: &protocol.SessionDiff{SessionID: "live", Epoch: 3, Rev: rev}})
	}
	if len(link.msgs) != 0 || len(h.commands) != 0 {
		t.Fatal("premature ready or diff delivery")
	}
	close(ready)
	if ev := link.next(t, "session_event").SessionEvent; ev.State != protocol.SessionWarm {
		t.Fatalf("ready: %+v", ev)
	}
	session.LatestRev = 1
	send(protocol.WorkerServerMsg{Type: "cancel_task", CancelTaskID: "live", Session: &session})
	send(protocol.WorkerServerMsg{Type: "session_cancel", Diff: &protocol.SessionDiff{SessionID: "live", Epoch: 3, Rev: 2}})
	for _, want := range []string{"apply 1", "apply 2", "cancel 3 1", "cancel 3 2"} {
		if cmd := awaitValue(t, h.commands); cmd != want {
			t.Fatalf("command %q, want %q", cmd, want)
		}
	}
	for _, kind := range []string{"error", "ack_rev"} {
		h.events <- protocol.SessionEvent{Type: kind, Epoch: 3, Rev: 2, Message: "from Python"}
		if ev := link.next(t, "session_event").SessionEvent; ev.Type != kind || ev.Message != "from Python" || ev.Rev != 2 {
			t.Fatalf("event %+v", ev)
		}
	}
	send(protocol.WorkerServerMsg{Type: "stop_session"})
	if ev := link.next(t, "session_event").SessionEvent; ev.Type != "closed" || ev.Message != "actual close" {
		t.Fatalf("close %+v", ev)
	}
	session.ManifestHash = digest(nil)
	send(protocol.WorkerServerMsg{Type: "session_resync", Session: &session})
	for _, kind := range []string{"resync_started", "error"} {
		if ev := link.next(t, "session_event").SessionEvent; ev.Type != kind {
			t.Fatalf("failed live fetch: %+v", ev)
		}
	}
}

func TestRunDrainsTasksAndProvisioning(t *testing.T) {
	f := newSceneFixture(t)
	ex := &testExecutor{MockBlenderExecutor: NewMockBlenderExecutor(MockExecutorConfig{})}
	started := make(chan string, 2)
	release := make(chan struct{})
	stopping := make(chan struct{}, 2)
	block := func(ctx context.Context, dir string) {
		started <- dir
		<-ctx.Done()
		stopping <- struct{}{}
		<-release
	}
	ex.task = func(ctx context.Context, s protocol.TaskExecSpec) (protocol.TaskExecResult, error) {
		block(ctx, s.SandboxDir)
		return protocol.TaskExecResult{}, ctx.Err()
	}
	ex.warm = func(ctx context.Context, s protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
		block(ctx, s.SandboxDir)
		return nil, ctx.Err()
	}
	link := connectTestAgent(t, ex, f.serveBlob)
	link.agent.handleServerMessage(t.Context(), protocol.WorkerServerMsg{Type: "start_session", Session: &protocol.WarmSession{SessionID: "live", ManifestHash: f.hash}})
	link.agent.assignTask(t.Context(), protocol.Task{TaskID: "render"}, protocol.Job{ManifestHash: f.hash}, nil)
	dirs := []string{awaitValue(t, started), awaitValue(t, started)}
	link.cancel()
	awaitValue(t, stopping)
	awaitValue(t, stopping)
	select {
	case <-link.done:
		t.Error("Run returned before shutdown finished")
	default:
	}
	close(release)
	awaitValue(t, link.done)
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("sandbox not removed %s", dir)
		}
	}
}

func TestTelemetryRefreshAndGPUAllowlist(t *testing.T) {
	var row string
	tel := NewTelemetryCollector(TelemetryConfig{Runner: func(context.Context, string, ...string) ([]byte, error) { return []byte(row), nil }})
	a := &WorkerAgent{policy: NewLocalPolicyEngine(OwnerPolicyConfig{}), telemetry: tel, probedOK: true,
		caps: protocol.NodeCapabilities{GPUDevices: []protocol.GPUDeviceInfo{{UUID: "gpu", Backend: "OPTIX", Enabled: true}}}}
	a.cfg.UMAPressureFunc = func(context.Context) UMAPressure { return UMAPressureNormal }
	a.cfg.IdleSecondsFunc = func(context.Context) int { return 500 }
	a.cfg.OnBatteryFunc = func(context.Context) bool { return false }
	row = "NVIDIA RTX, gpu, 580, 24000, 517, 70, 70, Active, Active, 0, 73, 12.0"
	a.refreshTelemetry(t.Context())
	h, d := a.buildHeartbeat(t.Context())
	if h.GPUDevices[0].FreeVRAMMB != 517 || !h.GPUDevices[0].HwThermalSlowdown || d.CanAcceptTasks {
		t.Fatalf("thermal: %+v %+v", h, d)
	}
	a.policy.ApplyManagerPolicy(protocol.WorkerPolicy{EnabledGPUUUIDs: []string{}})
	h, _ = a.buildHeartbeat(t.Context())
	if h.GPUDevices[0].Enabled || primaryBackend(a.currentCapabilities(a.policy.Config())) != "CPU" {
		t.Fatal("empty allowlist enabled GPU")
	}
	row = "NVIDIA RTX, gpu, 580, 24000, 16000, 70, 70, Active, Not Active, 2, 43, 12.0"
	a.refreshTelemetry(t.Context())
	h, d = a.buildHeartbeat(t.Context())
	if h.GPUDevices[0].ECCUncorrectedErrors != 2 || d.Status != protocol.WorkerMaintenance {
		t.Fatalf("ECC: %+v %+v", h, d)
	}
}

func TestOCIORequiresMaterializedLocalPath(t *testing.T) {
	for _, path := range []string{"../outside.ocio", "/absolute.ocio", "cas/missing.ocio"} {
		f := newSceneFixture(t)
		f.manifest.OCIOConfigPath = path
		raw, err := json.Marshal(f.manifest)
		if err != nil {
			t.Fatal(err)
		}
		f.blobs[digest(raw)] = raw
		srv := httptest.NewTestServer(t, http.HandlerFunc(f.serveBlob))
		a := newTestAgent(t, srv, NewSubprocessBlenderExecutor(SubprocessExecutorConfig{}))
		if _, _, err := a.prepareScene(t.Context(), &protocol.Job{ManifestHash: digest(raw)}, t.TempDir()); err == nil {
			t.Fatalf("unsafe OCIO %q accepted", path)
		}
	}
}

func TestSessionCodecSettings(t *testing.T) {
	for data, want := range map[string]string{
		`{"diff":{"codec":"RGBA8_RAW"}}`: "RGBA8_RAW",
		`{"session":{"codec":4}}`:        "PNG_SDR8",
		`{}`:                             "",
	} {
		if got := sessionCodec([]byte(data), nil); got != want {
			t.Fatalf("codec %s, want %s", got, want)
		}
	}
}
