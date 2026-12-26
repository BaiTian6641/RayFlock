// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func digest(s string) string { return testutil.SHA256Hex([]byte(s)) }
func request() p.CreateJobRequest {
	return p.CreateJobRequest{Name: "shot", Mode: p.JobModeStillClusterCycles, Engine: p.EngineCycles,
		BlenderVersion: "5.3.1", ManifestHash: digest("manifest"), MinVRAMMB: 1, Priority: 50,
		Spec: p.JobSpec{FrameStart: 7, FrameEnd: 7, Samples: 64, SliceSamples: 32, Seed: 93, PreferCluster: true, CASHashes: []string{digest("asset")}}}
}
func worker(id string, mem int64, rate float64) p.WorkerRecord {
	return p.WorkerRecord{WorkerID: id, Status: p.WorkerReady, AdmissionBudgetMB: mem,
		BlenderRuntimes: []p.BlenderRuntimeInfo{{Version: "5.3.1", SupportsSampleSubset: true, HasOpenImageIO: true, HasReplayEngine: true}},
		GPUDevices:      []p.GPUDeviceInfo{{Backend: "OPTIX", Enabled: true}},
		VerifiedCaps:    p.VerifiedCapabilities{CyclesVerified: true, SupportsOSL: true, AffinityFingerprint: "certified"},
		ThroughputEMA:   map[string]float64{"CYCLES": rate}}
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func submit(t *testing.T, s *Scheduler, r p.CreateJobRequest) p.Job {
	t.Helper()
	j, err := s.SubmitJob(t.Context(), r, "artist")
	must(t, err)
	return j
}
func setup(t *testing.T, opts ...Option) (*Scheduler, *memoryStore) {
	t.Helper()
	m := newStore()
	return New(m, nil, append([]Option{WithClock(m.clock.Now)}, opts...)...), m
}
func connect(t *testing.T, s *Scheduler, w p.WorkerRecord) chan p.WorkerServerMsg {
	t.Helper()
	ch := make(chan p.WorkerServerMsg, 16)
	s.OnWorkerConnected(t.Context(), w, ch)
	return ch
}
func recv(t *testing.T, ch <-chan p.WorkerServerMsg, kind string) p.WorkerServerMsg {
	t.Helper()
	select {
	case msg := <-ch:
		if msg.Type != kind {
			t.Fatalf("got %s, want %s", msg.Type, kind)
		}
		return msg
	case <-time.After(time.Second):
		t.Fatalf("missing %s", kind)
	}
	return p.WorkerServerMsg{}
}
func msg(t *p.Task, kind string) p.WorkerClientMsg {
	return p.WorkerClientMsg{Type: kind, TaskID: t.TaskID, LeaseGen: t.LeaseGeneration, LeaseToken: t.LeaseToken}
}
func done(task *p.Task) p.WorkerClientMsg {
	m := msg(task, "task_complete")
	m.Completion = &p.TaskCompletion{OutputBlobSHA256: digest(task.TaskID), DurationMS: 1000}
	if task.Kind == p.TaskRenderSampleRange {
		m.Completion.Contributions = []p.SampleContribution{{FrameNum: task.FrameNum, SampleStart: task.SampleStart,
			SampleCount: task.SampleCount, EXRBlobSHA256: m.Completion.OutputBlobSHA256}}
	}
	return m
}
func failure(task *p.Task, class p.ErrorClass) p.WorkerClientMsg {
	m := msg(task, "task_failed")
	m.Failure = &p.TaskFailure{ErrorClass: class}
	return m
}

func TestPreflight(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*p.CreateJobRequest)
	}{
		{"cryptomatte", func(r *p.CreateJobRequest) { r.Spec.HasCryptomatte = true }},
		{"4.2", func(r *p.CreateJobRequest) { r.BlenderVersion = "4.2.4" }},
		{"4.3", func(r *p.CreateJobRequest) { r.BlenderVersion = "4.3" }},
		{"eevee", func(r *p.CreateJobRequest) { r.Engine = p.EngineEEVEE; r.FidelityTier = p.FidelityVisual }},
		{"no preference", func(r *p.CreateJobRequest) { r.Spec.PreferCluster = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m := setup(t)
			r := request()
			tc.edit(&r)
			j := submit(t, s, r)
			if j.Mode != p.JobModeStillSingle || len(j.DegradeNotes) == 0 || len(m.order) != 1 || m.tasks[m.order[0]].Kind != p.TaskRenderFrame {
				t.Fatalf("unsafe plan %+v", j)
			}
		})
	}
	for _, rate := range []float64{15, 16} {
		s, _ := setup(t)
		connect(t, s, worker("a", 24000, 85))
		connect(t, s, worker("b", 8000, rate))
		j := submit(t, s, request())
		if (j.Mode == p.JobModeStillClusterCycles) != (rate > 15) {
			t.Errorf("85 + %v: %s", rate, j.Mode)
		}
	}
	s, m := setup(t)
	r := request()
	r.Spec.Samples = 77
	r.MinVRAMMB = 0
	r.Spec.CASHashes = append(r.Spec.CASHashes, r.ManifestHash)
	j := submit(t, s, r)
	tasks, err := m.ListTasksByJob(t.Context(), j.JobID)
	must(t, err)
	if len(tasks) != 4 || tasks[0].Kind != p.TaskScoutFrame || !slices.Equal(m.pins[j.JobID], []string{r.ManifestHash, digest("asset")}) {
		t.Fatal(tasks, m.pins)
	}
	end := 0
	for i, task := range tasks[1:] {
		if task.SampleStart != end || task.SampleCount != min(32, 77-end) || task.Seed != 93 || task.SeqIndex != i+1 || task.FrameNum != 7 {
			t.Fatal(task)
		}
		end += task.SampleCount
	}
	if end != 77 || j.Spec.SamplingPattern != "TABULATED_SOBOL" {
		t.Fatal(j)
	}
	r.Spec.Samples = -1
	if _, err = s.SubmitJob(t.Context(), r, "bad"); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal(err)
	}
}

type grant struct{ contracts.Authenticator }

func (grant) VerifyAutoexecGrant(_ context.Context, h string, sig []byte, id string) error {
	if h != digest("manifest") || string(sig) != "signed" || id != "admin" {
		return p.ErrForbidden
	}
	return nil
}

func TestAutoexecOSLAndAffinity(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	r := request()
	r.AllowAutoexec = true
	r.RequiresOSL = true
	r.AutoexecSignerID = "admin"
	r.AutoexecGrantSig = []byte("invalid")
	if _, err := s.SubmitJob(ctx, r, "user"); !errors.Is(err, p.ErrForbidden) {
		t.Fatal(err)
	}
	s.auth = grant{}
	if _, err := s.SubmitJob(ctx, r, "user"); !errors.Is(err, p.ErrForbidden) {
		t.Fatal(err)
	}
	r.AutoexecGrantSig = []byte("signed")
	r.FidelityTier = p.FidelityStrict
	a := worker("a", 24000, 100)
	a.AllowAutoexec = true
	a.GPUDevices[0].Backend = "METAL"
	metal := connect(t, s, a)
	disabled := connect(t, s, worker("b", 24000, 100))
	c := worker("c", 24000, 10)
	c.AllowAutoexec = true
	enabled := connect(t, s, c)
	j := submit(t, s, r)
	if j.Spec.Tags["_autoexec_signer_id"] != "admin" || r.Spec.Tags != nil {
		t.Fatal("signer missing or caller tags mutated", j.Spec.Tags)
	}
	must(t, s.Tick(ctx))
	if len(metal) != 0 || len(disabled) != 0 || len(m.jobs) != 1 || j.AffinityFingerprint != "certified" || !recv(t, enabled, "assign_task").Job.AllowAutoexec {
		t.Fatal("grant or worker gate bypassed")
	}
}

func TestRenderSet(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	r := request()
	r.Mode = p.JobModeAnimationPool
	set := p.CreateRenderSetRequest{Name: "review", BaseJob: r, Variants: []p.RenderSetVariant{
		{Name: "A", SceneName: "s1", CameraName: "cam", ViewLayer: "foreground", FrameStart: 2, FrameEnd: 7, FrameStep: 2, Samples: 10},
		{Name: "B", SceneName: "s2", CameraName: "cam2", ViewLayer: "background", ResolutionX: 800, ResolutionY: 600},
	}}
	jobs, err := s.SubmitRenderSet(ctx, set, "artist")
	must(t, err)
	if len(jobs) != 2 || jobs[0].RenderSetID != jobs[1].RenderSetID || !json.Valid(m.renderSets[jobs[0].RenderSetID]) || jobs[0].Spec.Samples != 10 || jobs[1].Spec.CameraName != "cam2" || jobs[1].Spec.ResolutionX != 800 {
		t.Fatal(jobs)
	}
	tasks, err := m.ListTasksByJob(ctx, jobs[0].JobID)
	must(t, err)
	if len(tasks) != 3 || tasks[2].FrameNum != 6 || tasks[1].Kind != p.TaskRenderFrame {
		t.Fatal(tasks)
	}
	set.Variants[1].FrameStep = -1
	if _, err := s.SubmitRenderSet(ctx, set, "artist"); err == nil || len(m.renderSets) != 1 {
		t.Fatal("invalid set partly persisted")
	}
}

func TestScoutBarrier(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	a := connect(t, s, worker("a", 24000, 100))
	b := connect(t, s, worker("b", 8000, 80))
	r := request()
	r.MinVRAMMB = 0
	j := submit(t, s, r)
	must(t, s.Tick(ctx))
	scout := recv(t, a, "assign_task")
	if scout.Task.Kind != p.TaskScoutFrame || len(b) > 0 {
		t.Fatal("missing barrier")
	}
	d := done(scout.Task)
	d.Completion.PeakVRAMMB = 12000
	d.Completion.Artifacts = []p.Artifact{{Kind: p.ArtifactFrameOutput, Name: "scout.png", ContentType: "image/png", BlobSHA256: d.Completion.OutputBlobSHA256}}
	must(t, s.OnWorkerMessage(ctx, "a", d))
	if m.jobs[j.JobID].MinVRAMMB != 12000 || len(m.artifacts[j.JobID]) != 0 || m.jobs[j.JobID].FinalArtifactID != "" {
		t.Fatal("scout admitted as delivery or minimum not raised", m.jobs[j.JobID])
	}
	must(t, s.Tick(ctx))
	if m.jobs[j.JobID].ScoutPeakVRAMMB != 12000 || len(b) > 0 || recv(t, a, "assign_task").Task.Kind != p.TaskRenderSampleRange {
		t.Fatal("peak not applied")
	}
}

func TestEscalation(t *testing.T) {
	for _, class := range []p.ErrorClass{p.ErrClassGPUOOM, p.ErrClassRAMOOM, p.ErrClassUMAPressure} {
		t.Run(string(class), func(t *testing.T) {
			ctx := t.Context()
			s, m := setup(t)
			small := connect(t, s, worker("8", 8192, 10))
			r := request()
			r.Mode = p.JobModeStillSingle
			j := submit(t, s, r)
			must(t, s.Tick(ctx))
			task := recv(t, small, "assign_task").Task
			f := failure(task, class)
			if class != p.ErrClassRAMOOM {
				f.Failure.ObservedVRAMMB = 9100
			}
			big := connect(t, s, worker("24", 24576, 5))
			must(t, s.OnWorkerMessage(ctx, "8", f))
			must(t, s.Tick(ctx))
			next := recv(t, big, "assign_task")
			if next.Task.TaskID != task.TaskID || next.Task.LeaseGeneration <= task.LeaseGeneration ||
				m.jobs[j.JobID].MinVRAMMB <= max(8192, f.Failure.ObservedVRAMMB) || len(small) != 0 || s.strikes[j.JobID]["8"] < 3 {
				t.Fatal(next)
			}
		})
	}
}

func TestYieldAndThreeStrikes(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	ch := connect(t, s, worker("w", 8192, 1))
	r := request()
	r.Mode = p.JobModeStillSingle
	j := submit(t, s, r)
	for i := 0; i < 6; i++ {
		must(t, s.Tick(ctx))
		task := recv(t, ch, "assign_task").Task
		class := p.ErrClassUserYield
		if i >= 3 {
			class = p.ErrClassTransient
		}
		f := failure(task, class)
		f.Failure.NoStrike = i >= 3
		must(t, s.OnWorkerMessage(ctx, "w", f))
		if m.failures[i].NoStrike != (i < 3) || s.strikes[j.JobID]["w"] != max(0, i-2) {
			t.Fatal(i, m.failures, s.strikes)
		}
	}
	must(t, s.Tick(ctx))
	if len(ch) > 0 {
		t.Fatal("quarantined worker dispatched")
	}
	r.Priority = 100
	other := submit(t, s, r)
	must(t, s.Tick(ctx))
	if recv(t, ch, "assign_task").Job.JobID != other.JobID {
		t.Fatal("quarantine leaked across jobs")
	}
}

func TestLeaseFencing(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t, WithLeaseTTL(10*time.Second))
	a := connect(t, s, worker("a", 8000, 10))
	j := submit(t, s, request())
	must(t, s.Tick(ctx))
	old := recv(t, a, "assign_task").Task
	m.clock.Advance(9 * time.Second)
	h := msg(old, "heartbeat")
	h.Heartbeat = &p.WorkerHeartbeat{AdmissionBudgetMB: 8000, Status: p.WorkerReady}
	must(t, s.OnWorkerMessage(ctx, "a", h))
	m.clock.Advance(2 * time.Second)
	progress := msg(old, "task_progress")
	progress.Progress = &p.TaskProgress{TaskID: old.TaskID, LeaseGeneration: old.LeaseGeneration}
	must(t, s.OnWorkerMessage(ctx, "a", progress))
	m.clock.Advance(10 * time.Second)
	for _, late := range []p.WorkerClientMsg{h, progress, failure(old, p.ErrClassCanceled), done(old)} {
		if err := s.OnWorkerMessage(ctx, "a", late); !errors.Is(err, p.ErrStaleLease) {
			t.Fatal(late.Type, err)
		}
	}
	s.OnWorkerDisconnected(ctx, "a")
	b := connect(t, s, worker("b", 24000, 10))
	must(t, s.Tick(ctx))
	next := recv(t, b, "assign_task").Task
	if next.TaskID != old.TaskID || next.LeaseGeneration == old.LeaseGeneration {
		t.Fatal(next)
	}
	for _, bad := range []p.WorkerClientMsg{h, progress, failure(old, p.ErrClassGPUOOM), done(old)} {
		if err := s.OnWorkerMessage(ctx, "a", bad); !errors.Is(err, p.ErrStaleLease) {
			t.Fatal(err)
		}
		bad.LeaseGen = next.LeaseGeneration
		if err := s.OnWorkerMessage(ctx, "b", bad); !errors.Is(err, p.ErrStaleLease) {
			t.Fatal(err)
		}
	}
	forged := done(next)
	forged.Completion.Contributions = nil
	if err := s.OnWorkerMessage(ctx, "b", forged); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal("accepted empty contribution", err)
	}
	forged.Completion.Contributions = []p.SampleContribution{{SampleStart: 7, SampleCount: 999}}
	if err := s.OnWorkerMessage(ctx, "b", forged); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal(err)
	}
	if len(m.ledger[j.JobID]) != 0 || len(m.failures) != 0 {
		t.Fatal("zombie modified records")
	}
	must(t, s.OnWorkerMessage(ctx, "b", done(next)))
	if err := s.OnWorkerMessage(ctx, "b", done(next)); !errors.Is(err, p.ErrStaleLease) || len(m.ledger[j.JobID]) != 1 {
		t.Fatal(err)
	}
}

func TestHedgeAndFinalize(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	a := connect(t, s, worker("a", 24000, 32))
	b := connect(t, s, worker("b", 24000, 32))
	j := submit(t, s, request())
	must(t, s.Tick(ctx))
	slow := recv(t, a, "assign_task").Task
	fast := recv(t, b, "assign_task").Task
	m.clock.Advance(time.Second)
	must(t, s.OnWorkerMessage(ctx, "b", done(fast)))
	m.clock.Advance(1500 * time.Millisecond)
	must(t, s.Tick(ctx))
	if len(b) != 0 {
		t.Fatal("hedged before >2.5x")
	}
	m.clock.Advance(time.Millisecond)
	must(t, s.Tick(ctx))
	hedge := recv(t, b, "assign_task").Task
	if hedge.HedgeOfTaskID != slow.TaskID || hedge.SampleStart != slow.SampleStart || hedge.Seed != slow.Seed {
		t.Fatal(hedge)
	}
	must(t, s.OnWorkerMessage(ctx, "b", done(hedge)))
	if recv(t, a, "cancel_task").CancelTaskID != slow.TaskID {
		t.Fatal("loser not canceled")
	}
	if err := s.OnWorkerMessage(ctx, "a", done(slow)); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal(err)
	}
	if len(m.ledger[j.JobID]) != 2 || m.jobs[j.JobID].State != p.JobMerging || m.jobs[j.JobID].CompletedSamples != 64 {
		t.Fatal(m.jobs[j.JobID])
	}
	must(t, s.Tick(ctx))
	merge := recv(t, a, "assign_task")
	if merge.Task.Kind != p.TaskFinalizeMerge || len(merge.Slices) != 2 || merge.Slices[0].TaskID != hedge.TaskID || merge.Slices[1].TaskID != fast.TaskID {
		t.Fatal(merge)
	}
	output := done(merge.Task)
	output.Completion.Artifacts = []p.Artifact{{ArtifactID: "final", BlobSHA256: digest("png"), Kind: p.ArtifactFinalOutput}}
	must(t, s.OnWorkerMessage(ctx, "a", output))
	must(t, s.Tick(ctx))
	result := m.jobs[j.JobID]
	if result.State != p.JobCompleted || result.FinalArtifactID != "final" || result.ProgressPct != 100 || len(m.pins) != 0 || len(m.order) != 4 {
		t.Fatal(result)
	}
}

func TestConcurrentFrameWinners(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	w := worker("a", 24000, 60)
	w.ThroughputEMA["CYCLES:frames_per_min"] = 60
	a := connect(t, s, w)
	b := connect(t, s, worker("b", 24000, 60))
	r := request()
	r.Mode = p.JobModeAnimationPool
	j := submit(t, s, r)
	must(t, s.Tick(ctx))
	original := recv(t, a, "assign_task").Task
	m.clock.Advance(3 * time.Second)
	must(t, s.Tick(ctx))
	hedge := recv(t, b, "assign_task").Task
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, task := range []*p.Task{original, hedge} {
		wg.Go(func() { results <- s.OnWorkerMessage(ctx, task.AssignedWorkerID, done(task)) })
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, p.ErrStaleLease) {
			t.Fatal(err)
		}
	}
	if len(a)+len(b) != 1 || len(m.failures) != 0 {
		t.Fatalf("expected one cancel and no requeue: a=%d b=%d failures=%v", len(a), len(b), m.failures)
	}
	for _, peer := range []struct {
		ch   chan p.WorkerServerMsg
		task *p.Task
	}{{a, original}, {b, hedge}} {
		if len(peer.ch) > 0 && recv(t, peer.ch, "cancel_task").CancelTaskID != peer.task.TaskID {
			t.Fatal("wrong cancellation target")
		}
	}
	if wins != 1 || len(m.artifacts[j.JobID]) != 1 || m.jobs[j.JobID].CompletedFrames != 1 {
		t.Fatal("duplicate logical frame")
	}
}

func TestHedgeThresholdUsesMatchingUnits(t *testing.T) {
	w := worker("w", 24000, 1000)
	workers := []p.WorkerRecord{w}
	v := &jobView{job: p.Job{Engine: p.EngineCycles}}
	task := p.Task{TaskID: "task", AssignedWorkerID: "w", Kind: p.TaskRenderFrame, SampleCount: 200}
	if straggler(task, v, workers, time.Hour) {
		t.Fatal("sample rate used as a frame rate")
	}
	w.ThroughputEMA["CYCLES:frames_per_min"] = 12
	checkThreshold := func(at time.Duration) {
		t.Helper()
		if straggler(task, v, workers, at) || !straggler(task, v, workers, at+time.Millisecond) {
			t.Fatalf("%s hedge threshold should be strictly above %s", task.Kind, at)
		}
	}
	checkThreshold(12500 * time.Millisecond) // 2.5 × 60/12 seconds
	task.Kind = p.TaskRenderSampleRange
	checkThreshold(500 * time.Millisecond) // 2.5 × 200/1000 seconds
	delete(w.ThroughputEMA, "CYCLES")
	if straggler(task, v, workers, time.Hour) {
		t.Fatal("frame rate used as a sample rate")
	}
}

func TestClusterPredictionIgnoresFrameRates(t *testing.T) {
	s, _ := setup(t)
	for _, id := range []string{"a", "b"} {
		w := worker(id, 24000, 0)
		w.ThroughputEMA["CYCLES:frames_per_min"] = 120
		connect(t, s, w)
	}
	r := request()
	r.Spec.PreferCluster = false
	if j := submit(t, s, r); j.Mode != p.JobModeStillSingle {
		t.Fatal("frame rates influenced sample speed prediction", j.Mode)
	}
}

func TestPauseResumeCancel(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	ch := connect(t, s, worker("w", 24000, 8))
	j := submit(t, s, request())
	must(t, s.Tick(ctx))
	task := recv(t, ch, "assign_task").Task
	must(t, s.PauseJob(ctx, j.JobID, p.StopModeGraceful))
	must(t, s.OnWorkerMessage(ctx, "w", done(task)))
	must(t, s.Tick(ctx))
	if len(ch) > 0 || m.jobs[j.JobID].State != p.JobPaused {
		t.Fatal("graceful pause")
	}
	must(t, s.ResumeJob(ctx, j.JobID))
	must(t, s.Tick(ctx))
	task = recv(t, ch, "assign_task").Task
	must(t, s.PauseJob(ctx, j.JobID, p.StopModeImmediate))
	if recv(t, ch, "cancel_task").CancelTaskID != task.TaskID || !m.failures[0].NoStrike {
		t.Fatal("immediate pause")
	}
	must(t, s.ResumeJob(ctx, j.JobID))
	must(t, s.Tick(ctx))
	task = recv(t, ch, "assign_task").Task
	must(t, s.CancelJob(ctx, j.JobID))
	if recv(t, ch, "cancel_task").CancelTaskID != task.TaskID || len(m.pins) != 0 || m.jobs[j.JobID].State != p.JobCanceled {
		t.Fatal("cancel")
	}
	if err := s.ResumeJob(ctx, j.JobID); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
}

func TestRunLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan p.AuditEvent, 16)
	s, _ := setup(t, WithEvents(func(e p.AuditEvent) { events <- e }), WithInterval(time.Millisecond*10))
	ch := connect(t, s, worker("w", 24000, 8))
	exited := make(chan error, 1)
	go func() { exited <- s.RunLoop(ctx) }()
	j := submit(t, s, request())
	task := recv(t, ch, "assign_task").Task
	must(t, s.OnWorkerMessage(ctx, "w", done(task)))
	cancel()
	if err := <-exited; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(events)
	seen := map[string]bool{}
	for ev := range events {
		if ev.EntityID == j.JobID {
			seen[ev.EventType] = true
		}
	}
	if !seen["job_submitted"] || !seen["task_dispatched"] || !seen["task_complete"] {
		t.Fatal(seen)
	}
}

type interruptedStore struct{ *memoryStore }

func (m interruptedStore) ListSampleContributions(ctx context.Context, id string, frame int) ([]p.SampleContribution, error) {
	rows, err := m.memoryStore.ListSampleContributions(ctx, id, frame)
	if len(rows) > 0 {
		return nil, errInterrupted
	}
	return rows, err
}
func (m interruptedStore) InsertArtifact(context.Context, p.Artifact) error { return errInterrupted }

var errInterrupted = errors.New("interrupted output write")

func TestRecoveryAfterTaskCommit(t *testing.T) {
	ctx := t.Context()
	m := newStore()
	s := New(interruptedStore{m}, nil, WithClock(m.clock.Now))
	ch := connect(t, s, worker("w", 24000, 10))
	r := request()
	r.Spec.Samples = 32
	j := submit(t, s, r)
	must(t, s.Tick(ctx))
	first := recv(t, ch, "assign_task").Task
	if err := s.OnWorkerMessage(ctx, "w", done(first)); !errors.Is(err, errInterrupted) {
		t.Fatal(err)
	}
	if len(m.ledger[j.JobID]) != 1 || m.tasks[first.TaskID].State != p.TaskCompleted {
		t.Fatal("completion and ledger did not commit together")
	}
	// Restart with the same durable rows but no in-memory state.
	s = New(m, nil, WithClock(m.clock.Now))
	ch = connect(t, s, worker("w", 24000, 10))
	must(t, s.Tick(ctx))
	merge := recv(t, ch, "assign_task")
	if len(merge.Slices) != 1 || merge.Slices[0].EXRBlobSHA256 != digest(first.TaskID) {
		t.Fatal(merge)
	}
	s.store = interruptedStore{m}
	if err := s.OnWorkerMessage(ctx, "w", done(merge.Task)); !errors.Is(err, errInterrupted) {
		t.Fatal(err)
	}
	s = New(m, nil, WithClock(m.clock.Now))
	must(t, s.Tick(ctx))
	result := m.jobs[j.JobID]
	if result.State != p.JobCompleted || result.FinalArtifactID == "" || len(m.pins) > 0 || len(m.artifacts[j.JobID]) != 1 {
		t.Fatal(result)
	}
}

func TestRecoveryNeverReconstructsMissingContributions(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	ch := connect(t, s, worker("w", 24000, 10))
	r := request()
	r.Spec.Samples = 32
	j := submit(t, s, r)
	must(t, s.Tick(ctx))
	task := *recv(t, ch, "assign_task").Task
	row := p.SampleContribution{JobID: j.JobID, FrameNum: task.FrameNum, SampleCount: task.SampleCount,
		WorkerID: "w", TaskID: task.TaskID, LeaseGeneration: task.LeaseGeneration, EXRBlobSHA256: digest(task.TaskID)}
	m.ledger[j.JobID] = []p.SampleContribution{row}
	must(t, s.Tick(ctx))
	if m.jobs[j.JobID].CompletedSamples != 0 || len(m.order) != 1 {
		t.Fatal("provisional contribution triggered progress or merge")
	}
	delete(m.ledger, j.JobID)
	task.State, task.OutputBlobSHA256 = p.TaskCompleted, row.EXRBlobSHA256
	m.tasks[task.TaskID] = task
	if err := s.Tick(ctx); !errors.Is(err, p.ErrConflict) || len(m.ledger[j.JobID]) != 0 || len(m.order) != 1 {
		t.Fatal("missing contribution should block finalization", err)
	}
}
