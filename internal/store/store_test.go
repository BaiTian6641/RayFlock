// SPDX-License-Identifier: Apache-2.0
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func openTestStore(t *testing.T) (*store.SQLiteStore, *testutil.FakeClock) {
	t.Helper()
	clk := testutil.NewFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	dbPath := filepath.Join(t.TempDir(), "rayflock.db")
	st, err := store.Open(dbPath, store.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, clk
}

func makeWorker(id string, budgetMB int64, status protocol.WorkerStatus) protocol.WorkerRecord {
	return protocol.WorkerRecord{
		WorkerID:          id,
		Hostname:          id + ".local",
		OS:                "linux",
		Arch:              "amd64",
		SessionType:       "headless_systemd",
		Status:            status,
		AdmissionBudgetMB: budgetMB,
		BlenderRuntimes: []protocol.BlenderRuntimeInfo{
			{Version: "5.3.1", BinaryPath: "/usr/bin/blender", SupportedBackends: []string{"OPTIX"}, SupportsSampleSubset: true},
		},
		GPUDevices: []protocol.GPUDeviceInfo{
			{UUID: "GPU-" + id, Name: "RTX PRO 4000 Blackwell", Vendor: "NVIDIA", Backend: "OPTIX", TotalVRAMMB: 24576, FreeVRAMMB: budgetMB, Enabled: true},
		},
		VerifiedCaps: protocol.VerifiedCapabilities{
			CyclesVerified:        true,
			EEVEEVerified:         true,
			SupportsOSL:           true,
			SupportsOptiX:         true,
			AffinityFingerprint:   "blackwell-5.3.1-optix",
			VerifiedBlenderSeries: []string{"5.3"},
		},
		AllowAutoexec: true,
	}
}

func seedBlob(t *testing.T, st *store.SQLiteStore, label string, ts time.Time) string {
	t.Helper()
	sha := testutil.SHA256Hex([]byte(label))
	err := st.RecordBlob(context.Background(), protocol.BlobMeta{
		SHA256:              sha,
		SizeBytes:           4096,
		CompressedSizeBytes: 2048,
		Codec:               protocol.CodecZstd,
		MediaType:           "application/octet-stream",
		CreatedAt:           ts,
		LastAccessedAt:      ts,
	})
	if err != nil {
		t.Fatalf("RecordBlob(%s): %v", label, err)
	}
	return sha
}

func TestOpenIdempotentMigrations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := st1.UpsertWorker(context.Background(), makeWorker("w-persist", 20000, protocol.WorkerReady)); err != nil {
		t.Fatalf("UpsertWorker: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = st2.Close() }()

	w, err := st2.GetWorker(context.Background(), "w-persist")
	if err != nil {
		t.Fatalf("GetWorker after reopen: %v", err)
	}
	if w.AdmissionBudgetMB != 20000 {
		t.Fatalf("expected budget 20000, got %d", w.AdmissionBudgetMB)
	}
}

func TestWorkersLifecycleAndFiltering(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	w1 := makeWorker("w-blackwell", 22000, protocol.WorkerReady)
	w2 := makeWorker("w-macstudio", 48000, protocol.WorkerReady)
	w2.OS = "darwin"
	w2.Arch = "arm64"
	w2.UnifiedMemory = true
	w2.VerifiedCaps.SupportsOSL = false
	w2.VerifiedCaps.SoftwareRasterizer = true // should exclude EEVEE filter
	w2.BlenderRuntimes = []protocol.BlenderRuntimeInfo{
		{Version: "5.3.0", BinaryPath: "/old/blender", BlockedReason: "Blackwell regression"},
		{Version: "5.2.1", BinaryPath: "/opt/blender52"},
	}
	w2.VerifiedCaps.VerifiedBlenderSeries = []string{"5.2"}

	w3 := makeWorker("w-laptop", 6000, protocol.WorkerIdlePaused)

	for _, w := range []protocol.WorkerRecord{w1, w2, w3} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatalf("UpsertWorker(%s): %v", w.WorkerID, err)
		}
	}

	// Filter OnlyReady + MinVRAM + Engine EEVEE (w2 excluded due to SoftwareRasterizer)
	got, err := st.ListWorkers(ctx, protocol.WorkerFilter{
		OnlyReady:      true,
		MinVRAMMB:      16000,
		BlenderVersion: "5.3.1",
		Engine:         protocol.EngineEEVEE,
	})
	if err != nil {
		t.Fatalf("ListWorkers: %v", err)
	}
	if len(got) != 1 || got[0].WorkerID != "w-blackwell" {
		t.Fatalf("expected [w-blackwell], got %+v", got)
	}

	// Blocked 5.3.0 on w2 MUST NOT match 5.3.1 or 5.3.0
	gotBlocked, err := st.ListWorkers(ctx, protocol.WorkerFilter{BlenderVersion: "5.3.0"})
	if err != nil {
		t.Fatalf("ListWorkers(5.3.0): %v", err)
	}
	if len(gotBlocked) != 0 {
		t.Fatalf("expected 0 workers for blocked 5.3.0, got %d", len(gotBlocked))
	}

	// UpdateWorkerHeartbeat
	clk.Advance(10 * time.Second)
	if err := st.UpdateWorkerHeartbeat(ctx, "w-blackwell", protocol.WorkerHeartbeat{
		Status:            protocol.WorkerReady,
		AdmissionBudgetMB: 21500,
		UMAPressureLevel:  "normal",
		ActiveTasks:       1,
		Timestamp:         clk.Now(),
	}); err != nil {
		t.Fatalf("UpdateWorkerHeartbeat: %v", err)
	}
	updated, err := st.GetWorker(ctx, "w-blackwell")
	if err != nil || updated.AdmissionBudgetMB != 21500 || updated.ActiveTasks != 1 {
		t.Fatalf("unexpected updated worker: %+v err=%v", updated, err)
	}

	// SetWorkerPolicy (disable GPU, set VRAM reserve & autoexec)
	reserve := int64(2048)
	cpuLim := 8
	autoexec := false
	if err := st.SetWorkerPolicy(ctx, "w-blackwell", protocol.WorkerPolicy{
		VRAMReservedUserMB: &reserve,
		CPUThreadLimit:     &cpuLim,
		AllowAutoexec:      &autoexec,
		EnabledGPUUUIDs:    []string{},
	}); err != nil {
		t.Fatalf("SetWorkerPolicy: %v", err)
	}
	polW, _ := st.GetWorker(ctx, "w-blackwell")
	if polW.VRAMReservedUserMB != 2048 || polW.CPUThreadLimit != 8 || polW.AllowAutoexec || polW.GPUDevices[0].Enabled {
		t.Fatalf("policy not applied cleanly: %+v", polW)
	}

	// MarkStaleWorkersOffline: cutoff between w2/w3 (t=0) and w1 (t=10s)
	stale, err := st.MarkStaleWorkersOffline(ctx, clk.Now().Add(-5*time.Second))
	if err != nil {
		t.Fatalf("MarkStaleWorkersOffline: %v", err)
	}
	if len(stale) != 2 {
		t.Fatalf("expected 2 stale workers, got %v", stale)
	}
	w2After, _ := st.GetWorker(ctx, "w-macstudio")
	if w2After.Status != protocol.WorkerOffline {
		t.Fatalf("expected w-macstudio offline, got %s", w2After.Status)
	}
}

// Mandatory 64-goroutine concurrent SQLite WAL ClaimNextTask stress test:
// ZERO SQLITE_BUSY errors and ZERO double-claims across 64 concurrent workers competing for 100 tasks.
func TestConcurrentClaimNextTask64GoroutinesZeroBusyZeroDoubleClaim(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	const (
		numWorkers = 64
		numTasks   = 100
	)

	blobSHA := seedBlob(t, st, "stress-scene.blend", clk.Now())

	for i := 0; i < numWorkers; i++ {
		wid := fmt.Sprintf("worker-%02d", i)
		if err := st.UpsertWorker(ctx, makeWorker(wid, 24000, protocol.WorkerReady)); err != nil {
			t.Fatalf("UpsertWorker(%s): %v", wid, err)
		}
	}

	// Seed 2 jobs totaling 100 tasks (high priority 80 with 50 tasks, lower priority 40 with 50 tasks).
	for jIdx := 0; jIdx < 2; jIdx++ {
		jobID := fmt.Sprintf("job-stress-%d", jIdx)
		priority := 80
		if jIdx == 1 {
			priority = 40
		}
		tasks := make([]protocol.Task, 0, 50)
		for seq := 0; seq < 50; seq++ {
			tasks = append(tasks, protocol.Task{
				TaskID:      fmt.Sprintf("%s-task-%03d", jobID, seq),
				JobID:       jobID,
				Kind:        protocol.TaskRenderSampleRange,
				SeqIndex:    seq,
				FrameNum:    1,
				SampleStart: seq * 4,
				SampleCount: 4,
				Seed:        42,
				State:       protocol.TaskQueued,
				MaxAttempts: 4,
			})
		}
		job := protocol.Job{
			JobID:            jobID,
			Name:             jobID,
			Mode:             protocol.JobModeStillClusterCycles,
			Engine:           protocol.EngineCycles,
			FidelityTier:     protocol.FidelityVisual,
			FinalizerProfile: protocol.FinalizerNative,
			State:            protocol.JobQueued,
			Priority:         priority,
			BlenderVersion:   "5.3.1",
			ManifestHash:     blobSHA,
			TotalSamples:     200,
			TotalFrames:      1,
			CreatedBy:        "stress-test",
		}
		if err := st.CreateJobWithTasksAndPins(ctx, job, tasks, []string{blobSHA}); err != nil {
			t.Fatalf("CreateJobWithTasksAndPins(%s): %v", jobID, err)
		}
	}

	var (
		wg            sync.WaitGroup
		startGate     = make(chan struct{})
		claimedMu     sync.Mutex
		claimedByTask = make(map[string]string, numTasks)
		workerClaims  = make(map[string]int, numWorkers)
		errCount      atomic.Int64
		firstErr      atomic.Value
	)

	for i := 0; i < numWorkers; i++ {
		wid := fmt.Sprintf("worker-%02d", i)
		wg.Add(1)
		go func(workerID string) {
			defer wg.Done()
			<-startGate
			for {
				// Mix concurrent reads on readDB alongside writes on writeDB.
				if _, err := st.ListJobs(ctx, protocol.JobFilter{}); err != nil {
					errCount.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Errorf("ListJobs(%s): %w", workerID, err))
					return
				}

				task, err := st.ClaimNextTask(ctx, protocol.TaskClaimRequest{
					WorkerID:          workerID,
					AdmissionBudgetMB: 24000,
					SupportedVersions: []string{"5.3.1"},
					SupportedEngines:  []protocol.RenderEngine{protocol.EngineCycles},
					SupportsOSL:       true,
					AllowAutoexec:     true,
					LeaseTTL:          30 * time.Second,
					Now:               clk.Now(),
				})
				if err != nil {
					errCount.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Errorf("ClaimNextTask(%s): %w", workerID, err))
					return
				}
				if task == nil {
					return
				}
				if task.LeaseGeneration != 1 || task.LeaseToken == "" || task.State != protocol.TaskDispatched {
					errCount.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Errorf("invalid claimed task state: %+v", task))
					return
				}

				claimedMu.Lock()
				if prev, dup := claimedByTask[task.TaskID]; dup {
					claimedMu.Unlock()
					errCount.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Errorf("DOUBLE CLAIM on %s: %s and %s", task.TaskID, prev, workerID))
					return
				}
				claimedByTask[task.TaskID] = workerID
				workerClaims[workerID]++
				claimedMu.Unlock()
			}
		}(wid)
	}

	close(startGate)
	wg.Wait()

	if n := errCount.Load(); n != 0 {
		t.Fatalf("expected 0 errors (0 SQLITE_BUSY, 0 double-claims), got %d; first error: %v", n, firstErr.Load())
	}
	if len(claimedByTask) != numTasks {
		t.Fatalf("expected %d unique claimed tasks, got %d", numTasks, len(claimedByTask))
	}

	// Verify active_tasks accounting on every worker matches claimed counts exactly.
	totalActive := 0
	for i := 0; i < numWorkers; i++ {
		wid := fmt.Sprintf("worker-%02d", i)
		w, err := st.GetWorker(ctx, wid)
		if err != nil {
			t.Fatalf("GetWorker(%s): %v", wid, err)
		}
		if w.ActiveTasks != workerClaims[wid] {
			t.Fatalf("worker %s active_tasks=%d, want %d", wid, w.ActiveTasks, workerClaims[wid])
		}
		totalActive += w.ActiveTasks
	}
	if totalActive != numTasks {
		t.Fatalf("total active_tasks=%d, want %d", totalActive, numTasks)
	}

	// Both jobs must have transitioned QUEUED -> RUNNING.
	for jIdx := 0; jIdx < 2; jIdx++ {
		j, err := st.GetJob(ctx, fmt.Sprintf("job-stress-%d", jIdx))
		if err != nil {
			t.Fatalf("GetJob: %v", err)
		}
		if j.State != protocol.JobRunning || j.StartedAt == nil {
			t.Fatalf("expected job %s RUNNING with started_at, got state=%s started=%v", j.JobID, j.State, j.StartedAt)
		}
	}
}

func TestClaimNextTaskCapabilityGates(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	if err := st.UpsertWorker(ctx, makeWorker("w-metal", 16000, protocol.WorkerReady)); err != nil {
		t.Fatalf("UpsertWorker: %v", err)
	}
	if err := st.UpsertWorker(ctx, makeWorker("w-blackwell", 24000, protocol.WorkerReady)); err != nil {
		t.Fatalf("UpsertWorker: %v", err)
	}

	job := protocol.Job{
		JobID:               "job-strict-osl",
		Name:                "Strict OSL Autoexec",
		Mode:                protocol.JobModeStillSingle,
		Engine:              protocol.EngineCycles,
		FidelityTier:        protocol.FidelityStrict,
		FinalizerProfile:    protocol.FinalizerNative,
		State:               protocol.JobQueued,
		Priority:            90,
		BlenderVersion:      "5.3.1",
		ManifestHash:        testutil.SHA256Hex([]byte("m")),
		MinVRAMMB:           18000,
		RequiresOSL:         true,
		AllowAutoexec:       true,
		AffinityFingerprint: "blackwell-5.3.1-optix",
		TotalFrames:         1,
		CreatedBy:           "artist",
	}
	task := protocol.Task{
		TaskID:   "t-1",
		JobID:    job.JobID,
		Kind:     protocol.TaskRenderFrame,
		SeqIndex: 0,
		FrameNum: 1,
	}
	if err := st.CreateJobWithTasksAndPins(ctx, job, []protocol.Task{task}, nil); err != nil {
		t.Fatalf("CreateJobWithTasksAndPins: %v", err)
	}

	// Insufficient VRAM, no OSL, no autoexec, wrong affinity -> nil
	for _, tc := range []struct {
		name string
		req  protocol.TaskClaimRequest
	}{
		{"low_vram", protocol.TaskClaimRequest{WorkerID: "w-metal", AdmissionBudgetMB: 16000, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, SupportsOSL: true, AllowAutoexec: true, AffinityFingerprint: "blackwell-5.3.1-optix"}},
		{"no_osl", protocol.TaskClaimRequest{WorkerID: "w-blackwell", AdmissionBudgetMB: 24000, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, SupportsOSL: false, AllowAutoexec: true, AffinityFingerprint: "blackwell-5.3.1-optix"}},
		{"no_autoexec", protocol.TaskClaimRequest{WorkerID: "w-blackwell", AdmissionBudgetMB: 24000, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, SupportsOSL: true, AllowAutoexec: false, AffinityFingerprint: "blackwell-5.3.1-optix"}},
		{"wrong_affinity", protocol.TaskClaimRequest{WorkerID: "w-blackwell", AdmissionBudgetMB: 24000, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, SupportsOSL: true, AllowAutoexec: true, AffinityFingerprint: "metal-5.3.1"}},
		{"wrong_kind", protocol.TaskClaimRequest{WorkerID: "w-blackwell", AdmissionBudgetMB: 24000, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, SupportsOSL: true, AllowAutoexec: true, AffinityFingerprint: "blackwell-5.3.1-optix", AllowedTaskKinds: []protocol.TaskKind{protocol.TaskFinalizeMerge}}},
	} {
		got, err := st.ClaimNextTask(ctx, tc.req)
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if got != nil {
			t.Fatalf("%s: expected nil task, got %+v", tc.name, got)
		}
	}

	// Exact match succeeds.
	claimed, err := st.ClaimNextTask(ctx, protocol.TaskClaimRequest{
		WorkerID:            "w-blackwell",
		AdmissionBudgetMB:   24000,
		SupportedVersions:   []string{"5.3.1"},
		SupportedEngines:    []protocol.RenderEngine{protocol.EngineCycles},
		SupportsOSL:         true,
		AllowAutoexec:       true,
		AffinityFingerprint: "blackwell-5.3.1-optix",
		AllowedTaskKinds:    []protocol.TaskKind{protocol.TaskRenderFrame},
		Now:                 clk.Now(),
	})
	if err != nil || claimed == nil || claimed.TaskID != "t-1" {
		t.Fatalf("expected t-1 claimed, got %+v err=%v", claimed, err)
	}
}

func TestFencingTokenStaleLeaseAndSampleContributions(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	_ = st.UpsertWorker(ctx, makeWorker("w-a", 24000, protocol.WorkerReady))
	_ = st.UpsertWorker(ctx, makeWorker("w-b", 24000, protocol.WorkerReady))

	exr1 := seedBlob(t, st, "slice-0-64.exr", clk.Now())
	exr2 := seedBlob(t, st, "slice-64-128.exr", clk.Now())
	prevBlob := seedBlob(t, st, "preview.webp", clk.Now())

	job := protocol.Job{
		JobID:            "job-fence",
		Name:             "Cluster Cycles",
		Mode:             protocol.JobModeStillClusterCycles,
		Engine:           protocol.EngineCycles,
		FidelityTier:     protocol.FidelityVisual,
		FinalizerProfile: protocol.FinalizerReplayVerified,
		State:            protocol.JobQueued,
		Priority:         50,
		BlenderVersion:   "5.3.1",
		ManifestHash:     exr1,
		TotalSamples:     128,
		TotalFrames:      1,
		CreatedBy:        "artist",
	}
	tasks := []protocol.Task{
		{TaskID: "t-s1", JobID: job.JobID, Kind: protocol.TaskRenderSampleRange, SeqIndex: 0, FrameNum: 1, SampleStart: 0, SampleCount: 64},
		{TaskID: "t-s2", JobID: job.JobID, Kind: protocol.TaskRenderSampleRange, SeqIndex: 1, FrameNum: 1, SampleStart: 64, SampleCount: 64},
	}
	if err := st.CreateJobWithTasksAndPins(ctx, job, tasks, []string{exr1}); err != nil {
		t.Fatalf("CreateJobWithTasksAndPins: %v", err)
	}

	claimReq := func(wid string) protocol.TaskClaimRequest {
		return protocol.TaskClaimRequest{
			WorkerID:          wid,
			AdmissionBudgetMB: 24000,
			SupportedVersions: []string{"5.3.1"},
			SupportedEngines:  []protocol.RenderEngine{protocol.EngineCycles},
			LeaseTTL:          30 * time.Second,
			Now:               clk.Now(),
		}
	}

	// Worker A claims t-s1 (gen=1) and renews it -> RUNNING.
	tA, err := st.ClaimNextTask(ctx, claimReq("w-a"))
	if err != nil || tA == nil || tA.TaskID != "t-s1" || tA.LeaseGeneration != 1 {
		t.Fatalf("claim tA: %+v err=%v", tA, err)
	}
	if err := st.RenewTaskLease(ctx, tA.TaskID, tA.LeaseGeneration, tA.LeaseToken, 20*time.Second, json.RawMessage(`{"samples_done":32}`)); err != nil {
		t.Fatalf("RenewTaskLease: %v", err)
	}
	checkT, _ := st.GetTask(ctx, tA.TaskID)
	if checkT.State != protocol.TaskRunning || string(checkT.Checkpoint) != `{"samples_done":32}` {
		t.Fatalf("expected RUNNING with checkpoint, got %+v", checkT)
	}

	// Advance clock past lease expiry -> requeue expired leases.
	clk.Advance(25 * time.Second)
	requeued, err := st.RequeueExpiredLeases(ctx, clk.Now())
	if err != nil || requeued != 1 {
		t.Fatalf("RequeueExpiredLeases: count=%d err=%v", requeued, err)
	}
	wA, _ := st.GetWorker(ctx, "w-a")
	if wA.ActiveTasks != 0 {
		t.Fatalf("expected w-a active_tasks=0 after lease expiry, got %d", wA.ActiveTasks)
	}

	// Worker B claims t-s1 -> gen=2, attempt=2.
	tB, err := st.ClaimNextTask(ctx, claimReq("w-b"))
	if err != nil || tB == nil || tB.TaskID != "t-s1" || tB.LeaseGeneration != 2 || tB.Attempt != 2 {
		t.Fatalf("claim tB: %+v err=%v", tB, err)
	}

	// Zombie Worker A attempts renew, contribution, complete, fail -> ALL MUST return ErrStaleLease!
	if err := st.RenewTaskLease(ctx, tA.TaskID, tA.LeaseGeneration, tA.LeaseToken, 20*time.Second, nil); !errors.Is(err, protocol.ErrStaleLease) {
		t.Fatalf("zombie RenewTaskLease expected ErrStaleLease, got %v", err)
	}
	if _, err := st.RecordSampleContribution(ctx, protocol.SampleContribution{
		JobID: job.JobID, FrameNum: 1, SampleStart: 0, SampleCount: 64,
		TaskID: tA.TaskID, LeaseGeneration: tA.LeaseGeneration, LeaseToken: tA.LeaseToken, WorkerID: "w-a", EXRBlobSHA256: exr1, Passes: []string{"Combined"},
	}); !errors.Is(err, protocol.ErrStaleLease) {
		t.Fatalf("zombie RecordSampleContribution expected ErrStaleLease, got %v", err)
	}
	if _, err := st.CompleteTask(ctx, tA.TaskID, tA.LeaseGeneration, tA.LeaseToken, protocol.TaskCompletion{OutputBlobSHA256: exr1}); !errors.Is(err, protocol.ErrStaleLease) {
		t.Fatalf("zombie CompleteTask expected ErrStaleLease, got %v", err)
	}
	if _, err := st.FailTaskAndRecordStrike(ctx, tA.TaskID, tA.LeaseGeneration, tA.LeaseToken, protocol.TaskFailure{ErrorClass: protocol.ErrClassTransient}); !errors.Is(err, protocol.ErrStaleLease) {
		t.Fatalf("zombie FailTask expected ErrStaleLease, got %v", err)
	}

	// Worker B records [0,64) contribution (idempotent retry also succeeds) and completes t-s1.
	c1 := protocol.SampleContribution{
		JobID: job.JobID, FrameNum: 1, SampleStart: 0, SampleCount: 64,
		TaskID: tB.TaskID, LeaseGeneration: tB.LeaseGeneration, LeaseToken: tB.LeaseToken, WorkerID: "w-b", EXRBlobSHA256: exr1, Passes: []string{"Combined", "Denoising Normal"},
	}
	covered, err := st.RecordSampleContribution(ctx, c1)
	if err != nil || covered {
		t.Fatalf("RecordSampleContribution c1: covered=%v err=%v", covered, err)
	}
	// Idempotent retry by same task + generation succeeds.
	if covered, err := st.RecordSampleContribution(ctx, c1); err != nil || covered {
		t.Fatalf("idempotent c1 retry failed: covered=%v err=%v", covered, err)
	}

	ready, err := st.CompleteTask(ctx, tB.TaskID, tB.LeaseGeneration, tB.LeaseToken, protocol.TaskCompletion{
		OutputBlobSHA256: exr1,
		Contributions:    []protocol.SampleContribution{c1},
		PeakVRAMMB:       8192,
		DurationMS:       1200,
		SamplesPerSec:    53.3,
		Artifacts: []protocol.Artifact{
			{ArtifactID: "art-prev-1", JobID: job.JobID, Kind: protocol.ArtifactProgressivePreview, Name: "preview.webp", BlobSHA256: prevBlob, ContentType: "image/webp", SizeBytes: 4096},
		},
	})
	if err != nil || ready {
		t.Fatalf("CompleteTask t-s1: ready=%v err=%v", ready, err)
	}

	// Worker B claims t-s2, attempts out-of-lease [32,96) -> ErrInvalidRequest, then completes [64,128) -> readyToFinalize=true!
	tB2, err := st.ClaimNextTask(ctx, claimReq("w-b"))
	if err != nil || tB2 == nil || tB2.TaskID != "t-s2" {
		t.Fatalf("claim t-s2: %+v err=%v", tB2, err)
	}
	if _, err := st.RecordSampleContribution(ctx, protocol.SampleContribution{
		JobID: job.JobID, FrameNum: 1, SampleStart: 32, SampleCount: 64,
		TaskID: tB2.TaskID, LeaseGeneration: tB2.LeaseGeneration, LeaseToken: tB2.LeaseToken, WorkerID: "w-b", EXRBlobSHA256: exr2, Passes: []string{"Combined"},
	}); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("out-of-lease range expected ErrInvalidRequest, got %v", err)
	}

	ready, err = st.CompleteTask(ctx, tB2.TaskID, tB2.LeaseGeneration, tB2.LeaseToken, protocol.TaskCompletion{
		OutputBlobSHA256: exr2,
		PeakVRAMMB:       8200,
		DurationMS:       1100,
		SamplesPerSec:    58.1,
		Contributions: []protocol.SampleContribution{
			{JobID: job.JobID, FrameNum: 1, SampleStart: 64, SampleCount: 64, TaskID: tB2.TaskID, LeaseGeneration: tB2.LeaseGeneration, WorkerID: "w-b", EXRBlobSHA256: exr2, Passes: []string{"Combined"}},
		},
	})
	if err != nil || !ready {
		t.Fatalf("CompleteTask t-s2 expected readyToFinalize=true, got ready=%v err=%v", ready, err)
	}

	contribs, err := st.ListSampleContributions(ctx, job.JobID, 1)
	if err != nil || len(contribs) != 2 || contribs[0].SampleStart != 0 || contribs[1].SampleStart != 64 {
		t.Fatalf("ListSampleContributions unexpected: %+v err=%v", contribs, err)
	}
	jAfter, _ := st.GetJob(ctx, job.JobID)
	if jAfter.CompletedSamples != 128 || jAfter.CompletedFrames != 1 || jAfter.ProgressPct != 100.0 || jAfter.LatestPreviewArtifact != "art-prev-1" {
		t.Fatalf("job progress mismatch: %+v", jAfter)
	}
}

func TestStrikesQuarantineOOMAndUserYieldZeroStrike(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	_ = st.UpsertWorker(ctx, makeWorker("w-flaky", 24000, protocol.WorkerReady))
	_ = st.UpsertWorker(ctx, makeWorker("w-oom", 8000, protocol.WorkerReady))
	_ = st.UpsertWorker(ctx, makeWorker("w-healthy", 24000, protocol.WorkerReady))

	job := protocol.Job{
		JobID:            "job-strikes",
		Name:             "Strikes Job",
		Mode:             protocol.JobModeStillSingle,
		Engine:           protocol.EngineCycles,
		FidelityTier:     protocol.FidelityVisual,
		FinalizerProfile: protocol.FinalizerNative,
		State:            protocol.JobQueued,
		Priority:         50,
		BlenderVersion:   "5.3.1",
		ManifestHash:     testutil.SHA256Hex([]byte("s")),
		TotalFrames:      1,
		CreatedBy:        "artist",
	}
	if err := st.CreateJobWithTasksAndPins(ctx, job, []protocol.Task{
		{TaskID: "t-1", JobID: job.JobID, Kind: protocol.TaskRenderFrame, SeqIndex: 0, FrameNum: 1, MaxAttempts: 10},
	}, nil); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	claim := func(wid string) *protocol.Task {
		t.Helper()
		tk, err := st.ClaimNextTask(ctx, protocol.TaskClaimRequest{
			WorkerID:          wid,
			AdmissionBudgetMB: 24000,
			SupportedVersions: []string{"5.3.1"},
			SupportedEngines:  []protocol.RenderEngine{protocol.EngineCycles},
			Now:               clk.Now(),
		})
		if err != nil {
			t.Fatalf("ClaimNextTask(%s): %v", wid, err)
		}
		return tk
	}

	// 1) USER_YIELD must NOT record a strike and must NOT consume attempt budget!
	tk := claim("w-flaky")
	if tk == nil || tk.Attempt != 1 {
		t.Fatalf("expected attempt 1, got %+v", tk)
	}
	q, err := st.FailTaskAndRecordStrike(ctx, tk.TaskID, tk.LeaseGeneration, tk.LeaseToken, protocol.TaskFailure{
		ErrorClass:  protocol.ErrClassUserYield,
		ErrorDetail: "user moved mouse",
		NoStrike:    true,
	})
	if err != nil || q {
		t.Fatalf("USER_YIELD expected quarantined=false err=nil, got q=%v err=%v", q, err)
	}
	reloaded, _ := st.GetTask(ctx, tk.TaskID)
	if reloaded.State != protocol.TaskQueued || reloaded.Attempt != 0 {
		t.Fatalf("USER_YIELD should keep attempt=0 and QUEUED, got state=%s attempt=%d", reloaded.State, reloaded.Attempt)
	}

	// 2) GPU_OOM immediately quarantines w-oom on strike 1!
	tkOOM := claim("w-oom")
	if tkOOM == nil {
		t.Fatalf("expected w-oom to claim task")
	}
	q, err = st.FailTaskAndRecordStrike(ctx, tkOOM.TaskID, tkOOM.LeaseGeneration, tkOOM.LeaseToken, protocol.TaskFailure{
		ErrorClass:     protocol.ErrClassGPUOOM,
		ErrorDetail:    "CUDA out of memory",
		ObservedVRAMMB: 9200,
	})
	if err != nil || !q {
		t.Fatalf("GPU_OOM expected immediate quarantine=true, got q=%v err=%v", q, err)
	}
	if retry := claim("w-oom"); retry != nil {
		t.Fatalf("quarantined w-oom must not claim task again, got %+v", retry)
	}

	// 3) 3x TRANSIENT failures quarantine w-flaky on strike 3.
	for strike := 1; strike <= 3; strike++ {
		tkF := claim("w-flaky")
		if tkF == nil {
			t.Fatalf("strike %d: expected w-flaky to claim task", strike)
		}
		q, err := st.FailTaskAndRecordStrike(ctx, tkF.TaskID, tkF.LeaseGeneration, tkF.LeaseToken, protocol.TaskFailure{
			ErrorClass:  protocol.ErrClassTransient,
			ErrorDetail: fmt.Sprintf("transient #%d", strike),
		})
		if err != nil {
			t.Fatalf("strike %d fail err: %v", strike, err)
		}
		wantQ := strike == 3
		if q != wantQ {
			t.Fatalf("strike %d: quarantined=%v, want %v", strike, q, wantQ)
		}
	}
	if retry := claim("w-flaky"); retry != nil {
		t.Fatalf("3-strike quarantined w-flaky must not claim task, got %+v", retry)
	}

	// Healthy worker can still claim it cleanly!
	tkH := claim("w-healthy")
	if tkH == nil || tkH.TaskID != "t-1" {
		t.Fatalf("expected w-healthy to claim t-1, got %+v", tkH)
	}
}

func TestCASPinAtomicityCancelAndConcurrentGC(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	_ = st.UpsertWorker(ctx, makeWorker("w-1", 24000, protocol.WorkerReady))

	missingSHA := testutil.SHA256Hex([]byte("does-not-exist"))
	presentSHA := seedBlob(t, st, "scene-present.blend", clk.Now())

	// Missing CAS blob must fail atomically and roll back job creation!
	jobMissing := protocol.Job{
		JobID: "job-missing-blob", Name: "Missing", Mode: protocol.JobModeStillSingle, Engine: protocol.EngineCycles,
		FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerNative, State: protocol.JobQueued,
		BlenderVersion: "5.3.1", ManifestHash: missingSHA, TotalFrames: 1, CreatedBy: "u",
	}
	if err := st.CreateJobWithTasksAndPins(ctx, jobMissing, nil, []string{presentSHA, missingSHA}); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing blob, got %v", err)
	}
	if _, err := st.GetJob(ctx, "job-missing-blob"); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("failed CreateJobWithTasksAndPins must roll back job row, got err=%v", err)
	}
	has, _ := st.HasBlobs(ctx, []string{presentSHA})
	if has[presentSHA].RefPinCount != 0 {
		t.Fatalf("rolled-back pin must leave ref_pin_count=0, got %d", has[presentSHA].RefPinCount)
	}

	// Valid job pins presentSHA (deduplicated!).
	jobOK := protocol.Job{
		JobID: "job-pinned", Name: "Pinned", Mode: protocol.JobModeStillSingle, Engine: protocol.EngineCycles,
		FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerNative, State: protocol.JobQueued,
		BlenderVersion: "5.3.1", ManifestHash: presentSHA, TotalFrames: 1, CreatedBy: "u",
	}
	if err := st.CreateJobWithTasksAndPins(ctx, jobOK, []protocol.Task{
		{TaskID: "tp-1", JobID: jobOK.JobID, Kind: protocol.TaskRenderFrame, SeqIndex: 0, FrameNum: 1},
	}, []string{presentSHA, presentSHA}); err != nil {
		t.Fatalf("CreateJobWithTasksAndPins: %v", err)
	}

	// Claim task so worker has active_tasks=1.
	tk, _ := st.ClaimNextTask(ctx, protocol.TaskClaimRequest{
		WorkerID: "w-1", AdmissionBudgetMB: 24000, SupportedVersions: []string{"5.3.1"},
		SupportedEngines: []protocol.RenderEngine{protocol.EngineCycles}, Now: clk.Now(),
	})
	if tk == nil {
		t.Fatalf("expected claim")
	}

	// While pinned, SelectEvictableBlobs must NOT return it and DeleteBlobIfUnpinned MUST return false!
	clk.Advance(48 * time.Hour)
	evictable, err := st.SelectEvictableBlobs(ctx, clk.Now(), 10)
	if err != nil || len(evictable) != 0 {
		t.Fatalf("pinned blob must not be evictable: %+v err=%v", evictable, err)
	}
	deleted, err := st.DeleteBlobIfUnpinned(ctx, presentSHA)
	if err != nil || deleted {
		t.Fatalf("DeleteBlobIfUnpinned on pinned blob must return false, got deleted=%v err=%v", deleted, err)
	}

	// CancelJobAndTasks cancels task, decrements worker active_tasks, returns [w-1], and releases job pins!
	affected, err := st.CancelJobAndTasks(ctx, jobOK.JobID)
	if err != nil || len(affected) != 1 || affected[0] != "w-1" {
		t.Fatalf("CancelJobAndTasks: affected=%v err=%v", affected, err)
	}
	w1After, _ := st.GetWorker(ctx, "w-1")
	if w1After.ActiveTasks != 0 {
		t.Fatalf("expected active_tasks=0 after cancel, got %d", w1After.ActiveTasks)
	}

	// Now blob is unpinned and evictable, and DeleteBlobIfUnpinned deletes it atomically!
	evictable, err = st.SelectEvictableBlobs(ctx, clk.Now(), 10)
	if err != nil || len(evictable) != 1 || evictable[0].SHA256 != presentSHA {
		t.Fatalf("expected presentSHA evictable after cancel, got %+v err=%v", evictable, err)
	}
	deleted, err = st.DeleteBlobIfUnpinned(ctx, presentSHA)
	if err != nil || !deleted {
		t.Fatalf("DeleteBlobIfUnpinned expected true, got %v err=%v", deleted, err)
	}

	// Concurrent pin-vs-GC atomicity check: hold an active pin while 16 goroutines hammer DeleteBlobIfUnpinned.
	hotSHA := seedBlob(t, st, "hot-pinned-asset.vdb", clk.Now())
	pinJob := protocol.Job{
		JobID: "job-gc-shield", Name: "GC Shield", Mode: protocol.JobModeStillSingle, Engine: protocol.EngineCycles,
		FidelityTier: protocol.FidelityVisual, FinalizerProfile: protocol.FinalizerNative, State: protocol.JobQueued,
		BlenderVersion: "5.3.1", ManifestHash: hotSHA, TotalFrames: 1, CreatedBy: "u",
	}
	if err := st.CreateJobWithTasksAndPins(ctx, pinJob, nil, []string{hotSHA}); err != nil {
		t.Fatalf("CreateJobWithTasksAndPins(gc-shield): %v", err)
	}

	var gcWG sync.WaitGroup
	var badDelete atomic.Int32
	var gcErrs atomic.Int32
	for i := 0; i < 16; i++ {
		gcWG.Add(1)
		go func() {
			defer gcWG.Done()
			for j := 0; j < 20; j++ {
				del, err := st.DeleteBlobIfUnpinned(ctx, hotSHA)
				if err != nil {
					gcErrs.Add(1)
				}
				if del {
					badDelete.Add(1)
				}
			}
		}()
	}
	gcWG.Wait()
	if gcErrs.Load() != 0 || badDelete.Load() != 0 {
		t.Fatalf("concurrent GC on pinned blob: errs=%d badDeletes=%d", gcErrs.Load(), badDelete.Load())
	}
	if err := st.ReleasePins(ctx, "job", pinJob.JobID); err != nil {
		t.Fatalf("ReleasePins: %v", err)
	}
	deleted, err = st.DeleteBlobIfUnpinned(ctx, hotSHA)
	if err != nil || !deleted {
		t.Fatalf("expected deletion after ReleasePins, got deleted=%v err=%v", deleted, err)
	}
}

func TestSessionsUploadsTokensAndAudit(t *testing.T) {
	st, clk := openTestStore(t)
	ctx := context.Background()

	_ = st.UpsertWorker(ctx, makeWorker("w-live", 24000, protocol.WorkerReady))
	blobSHA := seedBlob(t, st, "live-scene.blend", clk.Now())

	// RenderSet
	if err := st.CreateRenderSet(ctx, "set-1", "Studio Matrix", []byte(`{"variants":3}`), "artist", clk.Now()); err != nil {
		t.Fatalf("CreateRenderSet: %v", err)
	}

	// Chunked upload CRUD
	up := protocol.ChunkedUpload{
		UploadID:       "up-1",
		TargetSHA256:   testutil.SHA256Hex([]byte("big-vdb")),
		TotalSize:      1024 * 1024 * 128,
		ChunkSize:      16 * 1024 * 1024,
		TotalChunks:    8,
		ReceivedChunks: []int{0, 1},
		Codec:          protocol.CodecZstd,
		ExpiresAt:      clk.Now().Add(time.Hour),
	}
	if err := st.UpsertChunkedUpload(ctx, up); err != nil {
		t.Fatalf("UpsertChunkedUpload: %v", err)
	}
	up.ReceivedChunks = []int{0, 1, 2}
	if err := st.UpsertChunkedUpload(ctx, up); err != nil {
		t.Fatalf("UpsertChunkedUpload update: %v", err)
	}
	gotUp, err := st.GetChunkedUpload(ctx, "up-1")
	if err != nil || len(gotUp.ReceivedChunks) != 3 {
		t.Fatalf("GetChunkedUpload: %+v err=%v", gotUp, err)
	}
	if err := st.DeleteChunkedUpload(ctx, "up-1"); err != nil {
		t.Fatalf("DeleteChunkedUpload: %v", err)
	}

	// WarmSession with pins + Update + ExpireStaleSessions
	sess := protocol.WarmSession{
		SessionID:        "sess-1",
		Name:             "Hero Lookdev",
		ManifestHash:     blobSHA,
		AssignedWorkerID: "w-live",
		State:            protocol.SessionProvisioning,
		BlenderVersion:   "5.3.1",
		Engine:           protocol.EngineCycles,
		Epoch:            1,
		LeaseExpiresAt:   clk.Now().Add(2 * time.Minute),
		CreatedBy:        "artist",
	}
	if err := st.CreateSessionWithPins(ctx, sess, []string{blobSHA}); err != nil {
		t.Fatalf("CreateSessionWithPins: %v", err)
	}
	warmState := protocol.SessionWarm
	rev := uint64(5)
	if err := st.UpdateSessionState(ctx, "sess-1", protocol.SessionPatch{State: &warmState, LatestRev: &rev}); err != nil {
		t.Fatalf("UpdateSessionState: %v", err)
	}
	active, err := st.ListActiveSessions(ctx)
	if err != nil || len(active) != 1 || active[0].LatestRev != 5 {
		t.Fatalf("ListActiveSessions: %+v err=%v", active, err)
	}

	clk.Advance(3 * time.Minute)
	expired, err := st.ExpireStaleSessions(ctx, clk.Now())
	if err != nil || len(expired) != 1 || expired[0].State != protocol.SessionExpired {
		t.Fatalf("ExpireStaleSessions: %+v err=%v", expired, err)
	}
	has, _ := st.HasBlobs(ctx, []string{blobSHA})
	if has[blobSHA].RefPinCount != 0 {
		t.Fatalf("expired session must release pins, got ref_pin_count=%d", has[blobSHA].RefPinCount)
	}
	wLive, _ := st.GetWorker(ctx, "w-live")
	if wLive.ActiveSessionID != "" {
		t.Fatalf("expired session must clear worker active_session_id, got %q", wLive.ActiveSessionID)
	}

	// Audit events
	if err := st.AppendAuditEvent(ctx, protocol.AuditEvent{
		EntityType: "session", EntityID: "sess-1", EventType: "expired", Payload: json.RawMessage(`{"reason":"lease_timeout"}`),
	}); err != nil {
		t.Fatalf("AppendAuditEvent: %v", err)
	}
	evs, err := st.ListAuditEvents(ctx, "session", "sess-1", 10)
	if err != nil || len(evs) != 1 || evs[0].EventType != "expired" {
		t.Fatalf("ListAuditEvents: %+v err=%v", evs, err)
	}
}
