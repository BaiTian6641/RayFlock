// SPDX-License-Identifier: Apache-2.0

package chaos_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/manager"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/scheduler"
	"github.com/BaiTian6641/RayFlock/internal/session"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
	"github.com/BaiTian6641/RayFlock/internal/worker"
)

const (
	timeout   = 30 * time.Second
	sliceSize = 32
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// The Manager deliberately doesn't echo task errors over WS. Observe the
// result of the real scheduler call, including the worker's actual envelope.
type report struct {
	worker string
	msg    protocol.WorkerClientMsg
	err    error
}

type observedScheduler struct {
	*scheduler.Scheduler
	reports chan report
}

// Keep the next diff at the Manager until the client has seen 45 and
// injected the late frames. The client can still send the entire burst.
type gatedSession struct {
	*session.Coordinator
	resume chan struct{}
}

func (s *gatedSession) ApplyDiff(ctx context.Context, id string, diff protocol.SessionDiff) error {
	if diff.Rev == 46 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.resume:
		}
	}
	return s.Coordinator.ApplyDiff(ctx, id, diff)
}

func (s *observedScheduler) OnWorkerMessage(ctx context.Context, id string, msg protocol.WorkerClientMsg) error {
	err := s.Scheduler.OnWorkerMessage(ctx, id, msg)
	if msg.Type == "task_complete" || msg.Type == "task_failed" {
		select {
		case s.reports <- report{id, msg, err}:
		case <-ctx.Done():
		}
	}
	return err
}

type cluster struct {
	*manager.Server
	dir      string
	client   *http.Client
	sched    *scheduler.Scheduler
	db       *store.SQLiteStore
	clock    *testutil.FakeClock
	sessions *gatedSession
	reports  <-chan report
	admin    string
}

// Open separately from Start so C6 can inspect recovery before the scheduler
// has had any opportunity to reconcile or reconstruct missing ledger rows.
func openCluster(t *testing.T, dir string) *cluster {
	t.Helper()
	clock := testutil.NewFakeClock(time.Time{})
	db, err := store.Open(filepath.Join(dir, "rayflock.db"), store.WithClock(clock.Now))
	check(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	authn := auth.NewService(db, auth.WithClock(clock.Now))
	sched := &observedScheduler{
		Scheduler: scheduler.New(db, authn, scheduler.WithClock(clock.Now), scheduler.WithInterval(40*time.Millisecond)),
		reports:   make(chan report, 64),
	}
	live := &gatedSession{
		Coordinator: session.New(db, sched.PushWorker, session.WithClock(clock.Now), session.WithCoalesceWindow(5*time.Millisecond)),
		resume:      make(chan struct{}),
	}
	srv, err := manager.NewServer(manager.Config{
		DataDir: dir, ListenAddr: "127.0.0.1:0", InsecureHTTP: true,
		Clock: clock.Now, Store: db, Auth: authn, Scheduler: sched, Sessions: live,
	})
	check(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	return &cluster{Server: srv, dir: dir, client: &http.Client{Transport: &http.Transport{}}, sched: sched.Scheduler,
		db: db, clock: clock, sessions: live, reports: sched.reports}
}

func startCluster(t *testing.T, dir string) *cluster {
	t.Helper()
	c := openCluster(t, dir)
	token, err := c.BootstrapAdminToken(t.Context())
	check(t, err)
	c.admin = token
	c.start(t)
	return c
}

// Some build sandboxes forbid even loopback binds. In that case keep the
// HTTP/1.1 upgrade, WS framing, auth, routes and scheduler, replacing only TCP.
// Buffer the client side of net.Pipe so a burst of WS writes does not
// depend on the server finishing one SQLite transaction per message.
type bufferedConn struct {
	net.Conn
	send chan []byte
	done chan struct{}
	once sync.Once
}

func (c *bufferedConn) Write(p []byte) (int, error) {
	select {
	case <-c.done:
		return 0, net.ErrClosed
	case c.send <- bytes.Clone(p):
		return len(p), nil
	}
}

func (c *bufferedConn) flush() {
	defer func() { _ = c.Close() }()
	for {
		select {
		case <-c.done:
			return
		case b := <-c.send:
			if _, err := c.Conn.Write(b); err != nil {
				return
			}
		}
	}
}

func (c *bufferedConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		conn := &bufferedConn{Conn: client, send: make(chan []byte, 128), done: make(chan struct{})}
		go conn.flush()
		return conn, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}

func (c *cluster) start(t *testing.T) {
	t.Helper()
	t.Cleanup(c.client.CloseIdleConnections)
	err := c.Start(t.Context())
	if !errors.Is(err, os.ErrPermission) {
		check(t, err)
		return
	}
	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	c.client.Transport = &http.Transport{DialContext: l.dial}
	srv := &http.Server{Handler: c.Handler(), BaseContext: func(net.Listener) context.Context { return t.Context() }}
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve Manager: %v", err)
		}
	})
	wg.Go(func() {
		if err := c.sched.RunLoop(t.Context()); !errors.Is(err, context.Canceled) {
			t.Errorf("scheduler: %v", err)
		}
	})
	t.Cleanup(func() {
		_ = srv.Close()
		wg.Wait()
	})
}

func (c *cluster) request(ctx context.Context, method, path string, body, result any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL()+"/api/v1/"+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, detail)
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

func (c *cluster) workerToken(t *testing.T, id string) string {
	t.Helper()
	var r struct{ Token string }
	check(t, c.request(t.Context(), "POST", "tokens", map[string]string{"role": "worker", "subject_id": id}, &r))
	if r.Token == "" {
		t.Fatal("missing worker token")
	}
	return r.Token
}

func (c *cluster) runAgent(t *testing.T, token string, cfg worker.MockExecutorConfig) {
	t.Helper()
	agent, err := worker.NewWorkerAgent(worker.WorkerAgentConfig{
		WorkerID: cfg.WorkerID, ManagerURL: c.URL(), BearerToken: token, HTTPClient: c.client,
		CacheDir:          filepath.Join(c.dir, "workers", cfg.WorkerID),
		Executor:          worker.NewMockBlenderExecutor(cfg),
		HeartbeatInterval: 250 * time.Millisecond, ReconnectBackoff: 100 * time.Millisecond,
		IdleSecondsFunc: func(context.Context) int { return 999 },
		OnBatteryFunc:   func(context.Context) bool { return false },
		UMAPressureFunc: func(context.Context) worker.UMAPressure { return worker.UMAPressureNormal },
	})
	check(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("agent %s exited: %v", cfg.WorkerID, err)
			}
		case <-time.After(timeout):
			t.Errorf("agent %s failed to stop", cfg.WorkerID)
		}
	})
}

func (c *cluster) waitWorker(t *testing.T, id string, status protocol.WorkerStatus) {
	t.Helper()
	eventually(t, id+" "+string(status), func() bool {
		w, err := c.db.GetWorker(t.Context(), id)
		if errors.Is(err, protocol.ErrNotFound) {
			return false
		}
		check(t, err)
		return w.Status == status
	})
}

func (c *cluster) worker(t *testing.T, id string, profile worker.MockHardwareProfile, fault func(protocol.TaskExecSpec) *worker.MockFault) {
	t.Helper()
	c.runAgent(t, c.workerToken(t, id), worker.MockExecutorConfig{
		WorkerID: id, Profile: profile, FaultInjector: fault,
	})
	c.waitWorker(t, id, protocol.WorkerReady)
}

func (c *cluster) put(ctx context.Context, data []byte) (string, error) {
	hash := testutil.SHA256Hex(data)
	_, err := c.CAS().PutStream(ctx, hash, int64(len(data)), protocol.CodecIdentity, bytes.NewReader(data))
	return hash, err
}

func (c *cluster) scene(t *testing.T) protocol.CreateJobRequest {
	t.Helper()
	m, blobs := testutil.SampleManifest(t)
	var hashes []string
	for _, entry := range m.Entries {
		h, err := c.put(t.Context(), blobs[entry.SHA256])
		check(t, err)
		hashes = append(hashes, h)
	}
	raw, err := json.Marshal(m)
	check(t, err)
	manifest, err := c.put(t.Context(), raw)
	check(t, err)
	return protocol.CreateJobRequest{
		Name: t.Name(), Mode: protocol.JobModeStillClusterCycles, Engine: protocol.EngineCycles,
		FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerReplayVerified,
		BlenderVersion: m.BlenderVersion, ManifestHash: manifest, MinVRAMMB: 4096,
		Spec: protocol.JobSpec{
			FrameStart: 1, FrameEnd: 1, FrameStep: 1, Samples: sliceSize, SliceSamples: sliceSize,
			PreferCluster: true, Seed: 42, OutputFormat: "PNG", Manifest: &m, CASHashes: hashes,
		},
	}
}

func (c *cluster) submit(t *testing.T, slices int) protocol.Job {
	t.Helper()
	req := c.scene(t)
	req.Spec.Samples = sliceSize * slices
	var job protocol.Job
	check(t, c.request(t.Context(), "POST", "jobs", req, &job))
	if job.Mode != req.Mode || job.TotalSamples != req.Spec.Samples || job.MinVRAMMB != req.MinVRAMMB {
		t.Fatalf("unexpected cluster plan: %+v", job)
	}
	return job
}

func (c *cluster) tasks(t *testing.T, id string) []protocol.Task {
	t.Helper()
	tasks, err := c.db.ListTasksByJob(t.Context(), id)
	check(t, err)
	return tasks
}

func (c *cluster) ledger(t *testing.T, id string) []protocol.SampleContribution {
	t.Helper()
	rows, err := c.db.ListSampleContributions(t.Context(), id, 1)
	check(t, err)
	return rows
}

// Require exact coverage, physical winners matching the authoritative ledger,
// and a real merged PNG in CAS, not just a terminal state transition.
func (c *cluster) completed(t *testing.T, job protocol.Job) []protocol.SampleContribution {
	t.Helper()
	var final protocol.Job
	eventually(t, job.JobID+" COMPLETED", func() bool {
		var err error
		final, err = c.db.GetJob(t.Context(), job.JobID)
		check(t, err)
		if final.State == protocol.JobFailed || final.State == protocol.JobCanceled {
			t.Fatalf("job %s: %s, tasks %+v", job.JobID, final.State, c.tasks(t, job.JobID))
		}
		return final.State == protocol.JobCompleted
	})
	if final.CompletedSamples != job.TotalSamples || final.TotalSamples != job.TotalSamples ||
		final.ProgressPct != 100 || final.FinalArtifactID == "" {
		t.Fatalf("incorrect job accounting: %+v", final)
	}
	rows := c.ledger(t, job.JobID)
	next := 0
	for _, row := range rows {
		task, err := c.db.GetTask(t.Context(), row.TaskID)
		check(t, err)
		if row.SampleStart != next || row.SampleCount != sliceSize || row.FrameNum != 1 ||
			task.State != protocol.TaskCompleted || task.Kind != protocol.TaskRenderSampleRange ||
			task.SampleStart != next || task.SampleCount != sliceSize || row.WorkerID != task.AssignedWorkerID ||
			row.LeaseGeneration != task.LeaseGeneration || row.EXRBlobSHA256 != task.OutputBlobSHA256 {
			t.Fatalf("incorrect contribution at %d: %+v, task %+v", next, row, task)
		}
		next += row.SampleCount
	}
	if next != job.TotalSamples {
		t.Fatalf("ledger covers %d/%d samples: %+v", next, job.TotalSamples, rows)
	}
	var merged string
	for _, task := range c.tasks(t, job.JobID) {
		if task.Kind == protocol.TaskFinalizeMerge {
			if merged != "" || task.State != protocol.TaskCompleted || task.OutputBlobSHA256 == "" {
				t.Fatalf("unexpected merge: %+v", task)
			}
			merged = task.OutputBlobSHA256
		}
	}
	arts, err := c.db.ListArtifacts(t.Context(), job.JobID)
	check(t, err)
	for _, a := range arts {
		if a.ArtifactID == final.FinalArtifactID && a.Kind == protocol.ArtifactFinalOutput && a.BlobSHA256 == merged {
			r, _, _, err := c.CAS().OpenStream(t.Context(), merged, false)
			check(t, err)
			defer func() { _ = r.Close() }()
			data, err := io.ReadAll(r)
			check(t, err)
			if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) || testutil.SHA256Hex(data) != merged {
				t.Fatal("corrupt merged artifact")
			}
			return rows
		}
	}
	t.Fatalf("missing final artifact %q from merge %q", final.FinalArtifactID, merged)
	return nil
}

func (c *cluster) reportFrom(t *testing.T, workerID string) report {
	t.Helper()
	for {
		r := receive(t, c.reports, "task result from "+workerID)
		if r.worker == workerID {
			return r
		}
		check(t, r.err)
	}
}

func TestChaosC1_DisconnectLeaseExpiryAndZombieFencing(t *testing.T) {
	c := startCluster(t, t.TempDir())
	ctx := t.Context()
	started := make(chan protocol.Task, 1)
	resume := make(chan struct{})
	c.worker(t, "a", worker.ProfileLaptop8GB, func(spec protocol.TaskExecSpec) *worker.MockFault {
		select {
		case started <- spec.Task:
		case <-ctx.Done():
		}
		select {
		case <-resume:
		case <-ctx.Done():
		}
		return nil
	})
	job := c.submit(t, 1)
	old := receive(t, started, "stalled slice")
	if old.Kind != protocol.TaskRenderSampleRange || old.LeaseGeneration != 1 || old.LeaseToken == "" || old.LeaseExpiresAt == nil {
		t.Fatalf("unexpected first claim: %+v", old)
	}
	// Drain blocks new assignments while allowing the stalled agent to
	// actually upload its EXR and send the zombie completion over its WS.
	check(t, c.request(ctx, "PUT", "nodes/a/policy", protocol.WorkerPolicy{LocalOverrideMode: "drain"}, nil))
	c.waitWorker(t, "a", protocol.WorkerDraining)
	n, err := c.db.RequeueExpiredLeases(ctx, *old.LeaseExpiresAt)
	check(t, err)
	if n != 1 {
		t.Fatalf("requeued %d leases, want 1", n)
	}
	c.clock.Set(*old.LeaseExpiresAt)
	c.worker(t, "b", worker.ProfileBlackwell24GB, nil)
	before := c.completed(t, job)
	if before[0].TaskID != old.TaskID || before[0].WorkerID != "b" || before[0].LeaseGeneration != 2 {
		t.Fatalf("wrong replacement: %+v", before)
	}
	close(resume)
	late := c.reportFrom(t, "a")
	m := late.msg
	if m.Type != "task_complete" || m.TaskID != old.TaskID || m.LeaseGen != 1 || m.LeaseToken != old.LeaseToken ||
		m.Completion == nil || len(m.Completion.Contributions) != 1 || !errors.Is(late.err, protocol.ErrStaleLease) {
		t.Fatalf("zombie completion: %+v, err %v", m, late.err)
	}
	zombieContrib := m.Completion.Contributions[0]
	zombieContrib.LeaseToken = m.LeaseToken
	covered, err := c.db.RecordSampleContribution(ctx, zombieContrib)
	if covered || !errors.Is(err, protocol.ErrStaleLease) {
		t.Fatalf("zombie contribution: covered=%v, err=%v", covered, err)
	}
	if after := c.completed(t, job); !reflect.DeepEqual(before, after) {
		t.Fatalf("zombie changed ledger: before %+v, after %+v", before, after)
	}
}

func TestChaosC2_OOMEscalation8GBTo24GB(t *testing.T) {
	dir := t.TempDir()
	c := startCluster(t, dir)
	ctx := t.Context()
	c.worker(t, "laptop", worker.ProfileLaptop8GB, func(protocol.TaskExecSpec) *worker.MockFault {
		return &worker.MockFault{ErrorClass: protocol.ErrClassGPUOOM, ObservedVRAMMB: 8192, Detail: "heavy scene"}
	})
	job := c.submit(t, 1)
	r := c.reportFrom(t, "laptop")
	check(t, r.err)
	f := r.msg.Failure
	if r.msg.Type != "task_failed" || r.msg.LeaseGen != 1 || f == nil || f.ErrorClass != protocol.ErrClassGPUOOM || f.ObservedVRAMMB != 8192 {
		t.Fatalf("expected laptop GPU_OOM, got %+v", r.msg)
	}
	raised, err := c.db.GetJob(ctx, job.JobID)
	check(t, err)
	if raised.MinVRAMMB <= 8192 {
		t.Fatalf("minimum still %d MB after GPU_OOM", raised.MinVRAMMB)
	}
	// VRAM admission alone would also exclude the laptop. Check the
	// independent durable quarantine, which has no Store getter.
	db, err := sql.Open("sqlite", filepath.Join(dir, "rayflock.db")+"?_pragma=query_only(ON)")
	check(t, err)
	defer func() { _ = db.Close() }()
	var quarantined, observed, strikes int
	var reason string
	check(t, db.QueryRowContext(ctx, `SELECT quarantined, observed_vram_mb, strike_count, last_reason
		FROM job_worker_strikes WHERE job_id=? AND worker_id=?`, job.JobID, "laptop").Scan(&quarantined, &observed, &strikes, &reason))
	if quarantined != 1 || observed != 8192 || strikes != 1 || reason != string(protocol.ErrClassGPUOOM) {
		t.Fatalf("quarantine=%d observed=%d strikes=%d reason=%s", quarantined, observed, strikes, reason)
	}
	c.worker(t, "blackwell", worker.ProfileBlackwell24GB, nil)
	win := c.completed(t, job)[0]
	if win.TaskID != r.msg.TaskID || win.WorkerID != "blackwell" || win.LeaseGeneration != 2 {
		t.Fatalf("expected retry on Blackwell, got %+v", win)
	}
}

func TestChaosC3_SlowStragglerSpeculativeHedge(t *testing.T) {
	c := startCluster(t, t.TempDir())
	started := make(chan protocol.Task, 1)
	c.worker(t, "slow", worker.ProfileLaptop8GB, func(spec protocol.TaskExecSpec) *worker.MockFault {
		started <- spec.Task
		return &worker.MockFault{Delay: time.Minute}
	})
	job := c.submit(t, 2)
	slow := receive(t, started, "slow worker rendering first slice")
	if slow.Kind != protocol.TaskRenderSampleRange || slow.SampleStart != 0 || slow.AssignedWorkerID != "slow" {
		t.Fatalf("wrong straggler: %+v", slow)
	}
	c.worker(t, "fast", worker.ProfileBlackwell24GB, nil)
	peer := c.reportFrom(t, "fast")
	check(t, peer.err)
	if peer.msg.Type != "task_complete" || peer.msg.Completion == nil || peer.msg.Completion.DurationMS <= 0 {
		t.Fatalf("missing measured peer: %+v", peer.msg)
	}
	// Frozen time also rules out a hedge before a measured peer exists.
	if tasks := c.tasks(t, job.JobID); len(tasks) != 2 || tasks[1].TaskID != peer.msg.TaskID {
		t.Fatalf("premature hedge or wrong peer: %+v", tasks)
	}
	c.clock.Advance(3 * time.Duration(peer.msg.Completion.DurationMS) * time.Millisecond)
	cancel := c.reportFrom(t, "slow")
	f := cancel.msg.Failure
	if cancel.msg.TaskID != slow.TaskID || cancel.msg.Type != "task_failed" || f == nil ||
		f.ErrorClass != protocol.ErrClassCanceled || !f.NoStrike || f.ErrorDetail != "canceled by manager" {
		t.Fatalf("slow agent did not receive cancel_task: %+v", cancel.msg)
	}
	rows := c.completed(t, job)
	win, err := c.db.GetTask(t.Context(), rows[0].TaskID)
	check(t, err)
	if win.HedgeOfTaskID != slow.TaskID || win.AssignedWorkerID != "fast" || win.Seed != slow.Seed ||
		rows[1].TaskID != peer.msg.TaskID || rows[1].WorkerID != "fast" {
		t.Fatalf("expected peer and winning hedge, got %+v and %+v", rows, win)
	}
	loser, err := c.db.GetTask(t.Context(), slow.TaskID)
	check(t, err)
	if loser.LeaseToken != "" || loser.LeaseExpiresAt != nil || loser.State == protocol.TaskCompleted {
		t.Fatalf("losing lease not retired: %+v", loser)
	}
	t.Logf("hedge won, original state=%s error_class=%s after cancel_task", loser.State, loser.ErrorClass)
}

// Exercise shared pins as well as a private scene and manifest per client.
func (c *cluster) uploadJob(ctx context.Context, i int, texture []byte) (protocol.Job, error) {
	var job protocol.Job
	scene := []byte(fmt.Sprintf("BLENDER-v503-chaos-scene-%d", i))
	mainHash, err := c.put(ctx, scene)
	if err != nil {
		return job, err
	}
	texHash, err := c.put(ctx, texture)
	if err != nil {
		return job, err
	}
	m := protocol.Manifest{
		SchemaVersion: 1, MainBlendPath: "main.blend", BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "main.blend", SHA256: mainHash, SizeBytes: int64(len(scene)), Category: "blend"},
			{VirtualPath: "cas/albedo.png", SHA256: texHash, SizeBytes: int64(len(texture)), Category: "image"},
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return job, err
	}
	manifest, err := c.put(ctx, raw)
	if err != nil {
		return job, err
	}
	req := protocol.CreateJobRequest{
		Name: fmt.Sprintf("scene-%d", i), Mode: protocol.JobModeStillSingle, Engine: protocol.EngineCycles,
		BlenderVersion: m.BlenderVersion, ManifestHash: manifest, MinVRAMMB: 4096,
		Spec: protocol.JobSpec{FrameStart: 1, FrameEnd: 1, Samples: 16, OutputFormat: "PNG",
			Manifest: &m, CASHashes: []string{mainHash, texHash}},
	}
	if i%2 == 0 {
		req.MinVRAMMB = 65536 // keep cancellation targets queued
	}
	err = c.request(ctx, "POST", "jobs", req, &job)
	return job, err
}

func (c *cluster) sandbox(ctx context.Context, job protocol.Job) error {
	hashes := append([]string{job.ManifestHash}, job.Spec.CASHashes...)
	missing, _, err := c.CAS().CheckMissing(ctx, hashes)
	if err != nil || len(missing) != 0 {
		return fmt.Errorf("active job %s missing %v: %v", job.JobID, missing, err)
	}
	dir := filepath.Join(c.dir, "sandboxes", job.JobID)
	m := *job.Spec.Manifest
	main, err := c.CAS().MaterializeSandbox(ctx, m, dir, nil)
	if err != nil {
		return err
	}
	if main != filepath.Join(dir, m.MainBlendPath) {
		return fmt.Errorf("wrong sandbox main file %s", main)
	}
	for _, e := range m.Entries {
		data, err := os.ReadFile(filepath.Join(dir, e.VirtualPath))
		if err != nil {
			return err
		}
		if testutil.SHA256Hex(data) != e.SHA256 {
			return fmt.Errorf("corrupt sandbox file %s for %s", e.VirtualPath, job.JobID)
		}
	}
	return nil
}

func TestChaosC4_ConcurrentJobSubmitAndCASGCZeroLoss(t *testing.T) {
	const clients = 12
	c := startCluster(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	texture := testutil.DeterministicPNG(t, 16, 16, 7)
	garbage, err := c.put(ctx, []byte("unreferenced control"))
	check(t, err)
	var deleted atomic.Int64
	for range 4 {
		wg.Go(func() {
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				_, n, err := c.CAS().RunGC(ctx, c.clock.Now())
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("concurrent GC: %v", err)
					}
					return
				}
				deleted.Add(int64(n))
			}
		})
	}

	// Only advance beyond the grace period once every upload has an owner.
	// A second advance ages the touches performed by MaterializeSandbox.
	var jobs [clients]protocol.Job
	copyFiles, finish := make(chan struct{}), make(chan struct{})
	results := make(chan error, clients)
	for i := range clients {
		wg.Go(func() {
			job, err := c.uploadJob(ctx, i, texture)
			jobs[i] = job
			results <- err
			select {
			case <-ctx.Done():
				return
			case <-copyFiles:
			}
			results <- c.sandbox(ctx, job)
			select {
			case <-ctx.Done():
				return
			case <-finish:
			}
			if i%2 == 0 {
				err = c.request(ctx, "DELETE", "jobs/"+job.JobID, nil, nil)
			} else {
				// Rematerialize the shared asset as other owners release it.
				err = c.sandbox(ctx, job)
			}
			results <- err
		})
	}
	waitClients := func(what string) {
		t.Helper()
		for range clients {
			check(t, receive(t, results, what))
		}
	}
	waitClients("concurrent uploads and job pins")
	c.clock.Advance(time.Hour)
	eventually(t, "GC of unpinned control", func() bool { return deleted.Load() > 0 })
	if _, err := os.Stat(c.CAS().(*cas.FSStore).BlobPath(garbage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced control survived collection: %v", err)
	}
	shared := testutil.SHA256Hex(texture)
	inputs := []string{shared}
	for _, job := range jobs {
		inputs = append(inputs, job.ManifestHash, job.Spec.CASHashes[0])
	}
	meta, err := c.db.HasBlobs(ctx, inputs)
	check(t, err)
	for _, sha := range inputs {
		want := 1
		if sha == shared {
			want = clients
		}
		if meta[sha].RefPinCount != want {
			t.Fatalf("blob %s: pins=%d, want %d", sha, meta[sha].RefPinCount, want)
		}
	}
	close(copyFiles)
	waitClients("sandbox copies")
	if n := deleted.Load(); n != 1 {
		t.Fatalf("GC deleted %d blobs while pinned, want only unreferenced control", n)
	}
	c.clock.Advance(time.Hour)
	close(finish)
	waitClients("concurrent cancellation and rematerialization")
	meta, err = c.db.HasBlobs(ctx, []string{shared})
	check(t, err)
	if pins := meta[shared].RefPinCount; pins != clients/2 {
		t.Fatalf("shared texture has %d pins after cancellation, want %d", pins, clients/2)
	}
	c.clock.Advance(time.Hour)
	c.worker(t, "renderer", worker.ProfileBlackwell24GB, nil)
	eventually(t, "all jobs canceled or completed", func() bool {
		for i, job := range jobs {
			j, err := c.db.GetJob(ctx, job.JobID)
			check(t, err)
			if j.State == protocol.JobFailed {
				t.Fatalf("job %s failed during GC: %+v", j.JobID, c.tasks(t, j.JobID))
			}
			if (i%2 == 0 && j.State != protocol.JobCanceled) ||
				(i%2 == 1 && (j.State != protocol.JobCompleted || j.FinalArtifactID == "")) {
				return false
			}
		}
		return true
	})
	// A worker read can refresh an asset during execution. Age those final
	// reads too, and prove that unpinning made every input collectible.
	c.clock.Advance(time.Hour)
	eventually(t, "collection of all released inputs", func() bool {
		left, err := c.db.HasBlobs(ctx, inputs)
		check(t, err)
		return len(left) == 0 && deleted.Load() >= int64(len(inputs)+1)
	})
	if got := deleted.Load(); got != int64(len(inputs)+1) {
		t.Fatalf("deleted %d blobs, want %d inputs and one control", got, len(inputs))
	}
}

func TestChaosC5_LiveSession50RapidCameraDiffsAndStaleRFVFDrop(t *testing.T) {
	c := startCluster(t, t.TempDir())
	c.worker(t, "live", worker.ProfileBlackwell24GB, nil)
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	scene := c.scene(t)
	var live protocol.WarmSession
	check(t, c.request(ctx, "POST", "sessions", protocol.CreateSessionRequest{
		Name: "orbit", Engine: scene.Engine, BlenderVersion: scene.BlenderVersion, PreferredWorker: "live",
		ManifestHash: scene.ManifestHash, CASHashes: scene.Spec.CASHashes, ResolutionX: 640, ResolutionY: 360,
	}, &live))
	id := live.SessionID
	eventually(t, "warm session", func() bool {
		cur, err := c.db.GetSession(ctx, id)
		check(t, err)
		return cur.State == protocol.SessionWarm && cur.AssignedWorkerID == "live"
	})
	ws, _, err := websocket.Dial(ctx, "ws://"+c.Addr()+"/api/v1/ws/sessions/"+id, &websocket.DialOptions{
		HTTPClient: c.client, HTTPHeader: http.Header{"Authorization": {"Bearer " + c.admin}},
	})
	check(t, err)
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(protocol.RFVFHeaderSize + protocol.MaxFramePayloadBytes)
	// Check the unbuffered decision at the coordinator too. Its single-frame
	// mailbox could otherwise overwrite a leaked stale frame before WS reads it.
	frames, _, unsub, err := c.sessions.SubscribeFrames(ctx, id)
	check(t, err)
	defer unsub()
	var diffs [50][]byte
	for i := range diffs {
		rev := uint64(i + 1)
		sin, cos := math.Sincos(float64(rev) * math.Pi / 100)
		diffs[i], err = json.Marshal(protocol.SessionDiff{
			SessionID: id, Epoch: live.Epoch, Rev: rev, Class: protocol.DiffHot,
			Camera: &protocol.CameraPatch{Name: "Camera", LensMM: 50, SensorWidth: 36, ClipStart: 0.1, ClipEnd: 1000,
				MatrixWorld: [16]float64{cos, -sin, 0, 0, sin, cos, 0, 0, 0, 0, 1, 0, 0, -4, 2, 1}},
		})
		check(t, err)
	}
	var last uint64
	readFinal := func(want uint64) protocol.BinaryFrame {
		t.Helper()
		for {
			typ, raw, err := ws.Read(ctx)
			check(t, err)
			if typ == websocket.MessageText {
				var ev protocol.SessionEvent
				check(t, json.Unmarshal(raw, &ev))
				if ev.Type == "error" {
					t.Fatalf("session rejected diff: %+v", ev)
				}
				continue
			}
			frame, err := protocol.DecodeBinaryFrame(raw)
			check(t, err)
			h := frame.Header
			if uint64(h.Epoch) != live.Epoch || h.Rev == 0 || h.Rev < last || h.Rev > want || len(frame.Payload) == 0 {
				t.Fatalf("invalid frame after rev %d (target %d): %+v", last, want, h)
			}
			last = h.Rev
			if last == want && h.Flags&protocol.FrameFlagFinal != 0 {
				return frame
			}
		}
	}
	start := time.Now()
	for _, data := range diffs {
		check(t, ws.Write(ctx, websocket.MessageText, data))
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("50 camera diffs took %s, limit 500ms", elapsed)
	}
	current := readFinal(45)
	observed, err := protocol.DecodeBinaryFrame(receive(t, frames, "coordinator rev 45"))
	check(t, err)
	if observed.Header != current.Header {
		t.Fatalf("coordinator and WS disagree at 45: %+v vs %+v", observed.Header, current.Header)
	}
	for _, rev := range []uint64{5, 12, 30} {
		h := current.Header
		h.Rev = rev
		stale, err := protocol.EncodeBinaryFrame(h, current.Payload)
		check(t, err)
		c.sessions.HandleWorkerFrame(id, stale)
		select {
		case <-frames:
			t.Fatalf("subscriber received stale revision %d after 45", rev)
		default:
		}
	}
	close(c.sessions.resume)
	final := readFinal(50)
	if final.Header.SamplesDone != final.Header.SamplesTarget || final.Header.SamplesDone == 0 {
		t.Fatalf("unsettled final frame: %+v", final.Header)
	}
	t.Logf("sent 50 camera diffs in %s, rejected 5/12/30 after 45, settled on %d", elapsed, last)
	check(t, c.request(ctx, "DELETE", "sessions/"+id, nil, nil))
}

const crashDirEnv = "RAYFLOCK_CHAOS_C6_DIR"

type crashCheckpoint struct {
	First  protocol.SampleContribution
	Second protocol.Task
	Token  string
}

// Run the first cluster in a disposable process. The pipe is only a barrier
// and a record of pre-crash identities. No state is restored from it.
func runUntilCrash(t *testing.T, dir string) {
	c := startCluster(t, dir)
	c.worker(t, "a", worker.ProfileMacStudio64GB, nil)
	token := c.workerToken(t, "b")
	inFlight := make(chan protocol.Task, 1)
	c.runAgent(t, token, worker.MockExecutorConfig{
		WorkerID: "b", Profile: worker.ProfileBlackwell24GB,
		FaultInjector: func(spec protocol.TaskExecSpec) *worker.MockFault {
			inFlight <- spec.Task
			return &worker.MockFault{Delay: time.Minute}
		},
	})
	c.waitWorker(t, "b", protocol.WorkerReady)
	// A's larger admission budget places it first. The scheduler's clock
	// stays frozen, preventing speculation or expiration before the kill.
	job := c.submit(t, 2)
	second := receive(t, inFlight, "worker B running slice 2")
	if second.Kind != protocol.TaskRenderSampleRange || second.SampleStart != sliceSize ||
		second.LeaseGeneration != 1 || second.LeaseExpiresAt == nil {
		t.Fatalf("wrong in-flight slice: %+v", second)
	}
	check(t, c.reportFrom(t, "a").err)
	rows := c.ledger(t, job.JobID)
	if len(rows) != 1 || rows[0].WorkerID != "a" || rows[0].SampleStart != 0 || rows[0].SampleCount != sliceSize {
		t.Fatalf("pre-crash ledger: %+v", rows)
	}
	check(t, json.NewEncoder(os.Stdout).Encode(crashCheckpoint{rows[0], second, token}))
	<-time.After(2 * timeout)
	t.Fatal("parent did not kill Manager")
}

func killFirstManager(t *testing.T, dir string) crashCheckpoint {
	t.Helper()
	exe, err := os.Executable()
	check(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestChaosC6_ManagerHardKillWALRecovery$")
	cmd.Env = append(os.Environ(), crashDirEnv+"="+dir)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	check(t, err)
	check(t, cmd.Start())
	var snapshot crashCheckpoint
	decodeErr := json.NewDecoder(out).Decode(&snapshot)
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if decodeErr != nil {
		t.Fatalf("Manager failed before crash checkpoint: %v (exit %v)", decodeErr, waitErr)
	}
	check(t, killErr)
	var exit *exec.ExitError
	if !errors.As(waitErr, &exit) {
		t.Fatalf("expected hard-killed child, got %v", waitErr)
	}
	wal, err := os.Stat(filepath.Join(dir, "rayflock.db-wal"))
	check(t, err)
	if wal.Size() <= 32 {
		t.Fatalf("no WAL frames after kill (size %d)", wal.Size())
	}
	return snapshot
}

func TestChaosC6_ManagerHardKillWALRecovery(t *testing.T) {
	if dir := os.Getenv(crashDirEnv); dir != "" {
		runUntilCrash(t, dir)
		return
	}
	dir := t.TempDir()
	snap := killFirstManager(t, dir)
	c := openCluster(t, dir)
	ctx := t.Context()
	job, err := c.db.GetJob(ctx, snap.First.JobID)
	check(t, err)
	if job.State != protocol.JobRunning || job.CompletedSamples != sliceSize || job.TotalSamples != 2*sliceSize {
		t.Fatalf("unexpected recovered job: %+v", job)
	}
	if rows := c.ledger(t, job.JobID); len(rows) != 1 || !reflect.DeepEqual(rows[0], snap.First) {
		t.Fatalf("WAL did not preserve first contribution: before %+v, after %+v", snap.First, rows)
	}
	pending, err := c.db.GetTask(ctx, snap.Second.TaskID)
	check(t, err)
	if pending.LeaseGeneration != 1 || pending.LeaseToken != snap.Second.LeaseToken || pending.AssignedWorkerID != "b" ||
		pending.LeaseExpiresAt == nil || (pending.State != protocol.TaskDispatched && pending.State != protocol.TaskRunning) {
		t.Fatalf("lost active lease across kill: %+v", pending)
	}

	c.clock.Set(pending.LeaseExpiresAt.Add(time.Second))
	c.start(t)
	eventually(t, "expired slice requeued on restart", func() bool {
		cur, err := c.db.GetTask(ctx, pending.TaskID)
		check(t, err)
		return cur.State == protocol.TaskQueued && cur.ErrorClass == protocol.ErrClassLeaseExpired &&
			cur.LeaseToken == "" && cur.AssignedWorkerID == ""
	})
	// Reuse B's original credential, also recovered from the same database.
	c.runAgent(t, snap.Token, worker.MockExecutorConfig{WorkerID: "b", Profile: worker.ProfileBlackwell24GB})
	rows := c.completed(t, job)
	if !reflect.DeepEqual(rows[0], snap.First) || rows[1].TaskID != pending.TaskID ||
		rows[1].LeaseGeneration != 2 || rows[1].WorkerID != "b" {
		t.Fatalf("incorrect post-recovery winners: %+v", rows)
	}
}
