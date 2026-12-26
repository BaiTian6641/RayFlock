// SPDX-License-Identifier: Apache-2.0
package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func batchJob(id string) p.Job {
	return p.Job{JobID: id, Mode: p.JobModeStillSingle, Engine: p.EngineCycles, FidelityTier: p.FidelityVisual,
		FinalizerProfile: p.FinalizerNative, BlenderVersion: "5.3.1", TotalFrames: 1, TotalSamples: 8}
}

func claimRequest(id string) p.TaskClaimRequest {
	return p.TaskClaimRequest{WorkerID: id, SupportedVersions: []string{"5.3.1"}, SupportedEngines: []p.RenderEngine{p.EngineCycles},
		AdmissionBudgetMB: 24000, LeaseTTL: time.Minute}
}

func claimTask(t *testing.T, db *store.SQLiteStore, worker string) p.Task {
	t.Helper()
	task, err := db.ClaimNextTask(t.Context(), claimRequest(worker))
	check(t, err)
	if task == nil {
		t.Fatal("expected a task")
	}
	return *task
}

func checkPins(t *testing.T, db *store.SQLiteStore, sha string, count int) {
	t.Helper()
	blobs, err := db.HasBlobs(t.Context(), []string{sha})
	check(t, err)
	if b, ok := blobs[sha]; !ok || int(b.RefPinCount) != count {
		t.Fatalf("expected %d pins, got %+v", count, b)
	}
}

func sample(t p.Task, hash string) p.SampleContribution {
	return p.SampleContribution{JobID: t.JobID, TaskID: t.TaskID, WorkerID: t.AssignedWorkerID, LeaseGeneration: t.LeaseGeneration,
		LeaseToken: t.LeaseToken, FrameNum: t.FrameNum, SampleStart: t.SampleStart, SampleCount: t.SampleCount, EXRBlobSHA256: hash}
}

func TestWinnerRetiresAllSiblingsAndPreventsReclaim(t *testing.T) {
	for _, kind := range []p.TaskKind{p.TaskRenderFrame, p.TaskRenderSampleRange} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := t.Context()
			db, clock := openTestStore(t)
			for _, w := range []string{"a", "b", "c"} {
				check(t, db.UpsertWorker(ctx, makeWorker(w, 24000, p.WorkerReady)))
			}
			job := batchJob("race")
			job.Mode, job.TotalFrames = p.JobModeAnimationPool, 2
			if kind == p.TaskRenderSampleRange {
				job.Mode, job.TotalFrames, job.TotalSamples = p.JobModeStillClusterCycles, 1, 16
			}
			var tasks []p.Task
			for i, id := range []string{"original", "hedge", "other", "queued", "unrelated"} {
				task := p.Task{TaskID: id, JobID: job.JobID, SeqIndex: i, Kind: kind, FrameNum: 5, SampleCount: 8}
				if id == "hedge" {
					task.HedgeOfTaskID = "original"
				}
				if id == "unrelated" {
					if kind == p.TaskRenderFrame {
						task.FrameNum++
					} else {
						task.SampleStart += 8
					}
				}
				tasks = append(tasks, task)
			}
			check(t, db.CreateJobWithTasksAndPins(ctx, job, tasks, nil))
			a := claimTask(t, db, "a")
			b := claimTask(t, db, "b")
			c := claimTask(t, db, "c")
			check(t, db.RenewTaskLease(ctx, a.TaskID, a.LeaseGeneration, a.LeaseToken, time.Minute, nil))
			winner, loser := a, b
			if kind == p.TaskRenderSampleRange {
				winner, loser = b, a
			}
			result := p.TaskCompletion{OutputBlobSHA256: seedBlob(t, db, "winner", clock.Now())}
			if kind == p.TaskRenderSampleRange {
				result.Contributions = []p.SampleContribution{sample(winner, result.OutputBlobSHA256)}
			}
			// Failure after candidate retirement must roll back counters, ledger and leases.
			broken := result
			broken.Artifacts = []p.Artifact{{Kind: p.ArtifactDiagnostic, BlobSHA256: "missing"}}
			if _, err := db.CompleteTask(ctx, winner.TaskID, winner.LeaseGeneration, winner.LeaseToken, broken); err == nil {
				t.Fatal("expected artifact failure")
			}
			for _, id := range []string{"a", "b", "c"} {
				w, err := db.GetWorker(ctx, id)
				check(t, err)
				if w.ActiveTasks != 1 {
					t.Fatal("partial commit", w)
				}
			}
			_, err := db.CompleteTask(ctx, winner.TaskID, winner.LeaseGeneration, winner.LeaseToken, result)
			check(t, err)
			for _, id := range []string{loser.TaskID, c.TaskID, "queued"} {
				row, err := db.GetTask(ctx, id)
				check(t, err)
				if row.State != p.TaskCanceled || row.ErrorClass != p.ErrClassCanceled || row.AssignedWorkerID != "" ||
					row.LeaseGeneration != 0 || row.LeaseToken != "" || row.LeaseExpiresAt != nil || row.HeartbeatAt != nil {
					t.Fatalf("sibling still leased: %+v", row)
				}
			}
			for _, id := range []string{"a", "b", "c"} {
				w, err := db.GetWorker(ctx, id)
				check(t, err)
				if w.ActiveTasks != 0 {
					t.Fatal(w)
				}
			}
			if _, err := db.CompleteTask(ctx, loser.TaskID, loser.LeaseGeneration, loser.LeaseToken, result); !errors.Is(err, p.ErrStaleLease) {
				t.Fatal(err)
			}
			if _, err := db.RecordSampleContribution(ctx, sample(loser, result.OutputBlobSHA256)); !errors.Is(err, p.ErrStaleLease) {
				t.Fatal(err)
			}
			late := tasks[0]
			late.TaskID = "late"
			check(t, db.AddTasks(ctx, []p.Task{late}))
			if next := claimTask(t, db, "a"); next.TaskID != "unrelated" {
				t.Fatal(next)
			}
			if next, err := db.ClaimNextTask(ctx, claimRequest("b")); err != nil || next != nil {
				t.Fatal(next, err)
			}
		})
	}
}

func TestBatchLiveReservationRace(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	sha := seedBlob(t, db, "session", clock.Now())
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("reservation-%d", i)
		w := makeWorker(id, 24000, p.WorkerReady)
		check(t, db.UpsertWorker(ctx, w))
		check(t, db.CreateJobWithTasksAndPins(ctx, batchJob(id), []p.Task{{TaskID: id, Kind: p.TaskRenderFrame}}, nil))
		session := p.WarmSession{SessionID: id, AssignedWorkerID: id, Engine: p.EngineCycles, ManifestHash: sha}
		var task *p.Task
		var batchErr, liveErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() { <-start; task, batchErr = db.ClaimNextTask(ctx, claimRequest(id)) })
		wg.Go(func() { <-start; liveErr = db.CreateSessionWithPins(ctx, session, []string{sha}) })
		close(start)
		wg.Wait()
		check(t, batchErr)
		// A heartbeat in flight and a replacement connection cannot erase a reservation.
		check(t, db.UpdateWorkerHeartbeat(ctx, id, p.WorkerHeartbeat{Status: p.WorkerReady}))
		check(t, db.UpsertWorker(ctx, w))
		current, err := db.GetWorker(ctx, id)
		check(t, err)
		if task != nil {
			if !errors.Is(liveErr, p.ErrConflict) || current.ActiveTasks != 1 || current.ActiveSessionID != "" {
				t.Fatal(current, liveErr)
			}
			if err := db.CreateSessionWithPins(ctx, session, []string{sha}); !errors.Is(err, p.ErrConflict) {
				t.Fatal(err)
			}
			if _, err := db.GetSession(ctx, id); !errors.Is(err, p.ErrNotFound) {
				t.Fatal(err)
			}
		} else {
			check(t, liveErr)
			if current.ActiveTasks != 0 || current.ActiveSessionID != id {
				t.Fatal(current)
			}
			if next, err := db.ClaimNextTask(ctx, claimRequest(id)); err != nil || next != nil {
				t.Fatal(next, err)
			}
			other := session
			other.SessionID += "-other"
			if err := db.CreateSessionWithPins(ctx, other, nil); !errors.Is(err, p.ErrConflict) {
				t.Fatal(err)
			}
			checkPins(t, db, sha, 1)
			closed := p.SessionClosed
			check(t, db.UpdateSessionState(ctx, id, p.SessionPatch{State: &closed}))
			check(t, db.ReleasePins(ctx, "session", id))
		}
		checkPins(t, db, sha, 0)
		_, err = db.CancelJobAndTasks(ctx, id)
		check(t, err)
	}
}

func TestLeaseExpiryAndContributionIdentity(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	job := batchJob("fence")
	job.Mode = p.JobModeStillClusterCycles
	task := p.Task{TaskID: "range", JobID: job.JobID, Kind: p.TaskRenderSampleRange, FrameNum: 3, SampleCount: 8}
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{task}, nil))
	hash := seedBlob(t, db, "correct", clock.Now())
	bad := func(c p.SampleContribution) {
		t.Helper()
		if _, err := db.RecordSampleContribution(ctx, c); !errors.Is(err, p.ErrStaleLease) && !errors.Is(err, p.ErrInvalidRequest) {
			t.Fatalf("accepted %+v or wrong error: %v", c, err)
		}
	}
	bad(sample(task, hash))
	task = claimTask(t, db, "w")
	c := sample(task, hash)
	for _, edit := range []func(*p.SampleContribution){
		func(c *p.SampleContribution) { c.TaskID = "bogus" },
		func(c *p.SampleContribution) { c.JobID = "bogus" },
		func(c *p.SampleContribution) { c.LeaseGeneration++ },
		func(c *p.SampleContribution) { c.WorkerID = "other" },
		func(c *p.SampleContribution) { c.FrameNum++ },
		func(c *p.SampleContribution) { c.SampleStart++ },
		func(c *p.SampleContribution) { c.SampleCount-- },
	} {
		invalid := c
		edit(&invalid)
		bad(invalid)
		if _, err := db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, p.TaskCompletion{Contributions: []p.SampleContribution{invalid}}); err == nil {
			t.Fatal("unfenced completion", invalid)
		}
	}
	clock.Advance(time.Minute - time.Nanosecond)
	check(t, db.RenewTaskLease(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, time.Second, nil))
	clock.Advance(time.Second)
	if err := db.RenewTaskLease(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, time.Minute, nil); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal(err)
	}
	bad(c)
	if _, err := db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, p.TaskCompletion{Contributions: []p.SampleContribution{c}}); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal(err)
	}
	for _, f := range []p.TaskFailure{
		{ErrorClass: p.ErrClassGPUOOM}, {ErrorClass: p.ErrClassUserYield, NoStrike: true},
		{ErrorClass: p.ErrClassCanceled}, {ErrorClass: p.ErrClassLeaseExpired},
	} {
		if q, err := db.FailTaskAndRecordStrike(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, f); q || !errors.Is(err, p.ErrStaleLease) {
			t.Fatalf("accepted failure at expiry: %+v, quarantined=%v err=%v", f, q, err)
		}
	}
	w, err := db.GetWorker(ctx, "w")
	check(t, err)
	if w.ActiveTasks != 1 {
		t.Fatal("late failure changed reservation", w.ActiveTasks)
	}
	rows, err := db.ListSampleContributions(ctx, task.JobID, task.FrameNum)
	check(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	if n, err := db.RequeueExpiredLeases(ctx, clock.Now()); err != nil || n != 1 {
		t.Fatal("expected exactly one expired lease", n, err)
	}
	task = claimTask(t, db, "w")
	c = sample(task, hash)
	_, err = db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, p.TaskCompletion{Contributions: []p.SampleContribution{c}})
	check(t, err)
	bad(c) // A completed assignment no longer has an active lease.
	changed := c
	changed.Passes = []string{"Combined"}
	bad(changed)
	c.EXRBlobSHA256 = seedBlob(t, db, "different", clock.Now())
	bad(c)
}

func TestStandaloneContributionRetiredWithLease(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	job := batchJob("retry")
	job.Mode = p.JobModeStillClusterCycles
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{{TaskID: "slice", Kind: p.TaskRenderSampleRange, SampleCount: 8}}, nil))
	hash := seedBlob(t, db, "provisional", clock.Now())
	for _, cleanup := range []bool{false, true} {
		task := claimTask(t, db, "w")
		_, err := db.RecordSampleContribution(ctx, sample(task, hash))
		check(t, err)
		clock.Set(*task.LeaseExpiresAt)
		if cleanup {
			cancel := p.TaskFailure{ErrorClass: p.ErrClassCanceled, NoStrike: true}
			if _, err := db.FailTaskAndRecordStrike(ctx, task.TaskID, task.LeaseGeneration, "wrong", cancel); !errors.Is(err, p.ErrStaleLease) {
				t.Fatal("cleanup bypassed token", err)
			}
			_, err = db.FailTaskAndRecordStrike(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, cancel)
		} else {
			_, err = db.RequeueExpiredLeases(ctx, clock.Now())
		}
		check(t, err)
		rows, err := db.ListSampleContributions(ctx, job.JobID, 0)
		check(t, err)
		if len(rows) != 0 {
			t.Fatal("expired row blocked retry", rows)
		}
	}
	task := claimTask(t, db, "w")
	check(t, db.UpdateJobState(ctx, job.JobID, p.JobFailed, p.JobStatePatch{}))
	if _, err := db.RecordSampleContribution(ctx, sample(task, hash)); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal("terminal job accepted a contribution", err)
	}
}

func TestOnlyCompletedRangesAdvanceJob(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	for _, id := range []string{"a", "b"} {
		check(t, db.UpsertWorker(ctx, makeWorker(id, 24000, p.WorkerReady)))
	}
	job := batchJob("provisional")
	job.Mode = p.JobModeStillClusterCycles
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{
		{TaskID: "first", Kind: p.TaskRenderSampleRange, SampleCount: 4},
		{TaskID: "second", Kind: p.TaskRenderSampleRange, SampleStart: 4, SampleCount: 4, SeqIndex: 1},
	}, nil))
	first, second := claimTask(t, db, "a"), claimTask(t, db, "b")
	row := sample(first, seedBlob(t, db, "first", clock.Now()))
	_, err := db.RecordSampleContribution(ctx, row)
	check(t, err)
	complete := func(task p.Task, c p.SampleContribution) bool {
		t.Helper()
		ready, err := db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken,
			p.TaskCompletion{Contributions: []p.SampleContribution{c}})
		check(t, err)
		return ready
	}
	if complete(second, sample(second, seedBlob(t, db, "second", clock.Now()))) {
		t.Fatal("pending first range triggered finalize")
	}
	got, err := db.GetJob(ctx, job.JobID)
	check(t, err)
	if got.CompletedSamples != 4 || got.CompletedFrames != 0 || got.ProgressPct != 50 {
		t.Fatal("unexpected progress", got.CompletedSamples, got.CompletedFrames, got.ProgressPct)
	}
	if !complete(first, row) {
		t.Fatal("exact coverage did not trigger finalize")
	}
}

func TestIndependentThroughputEMAs(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	w := makeWorker("w", 24000, p.WorkerReady)
	w.ThroughputEMA = map[string]float64{"BLENDER_EEVEE:frames_per_min": 42}
	check(t, db.UpsertWorker(ctx, w))
	exr := seedBlob(t, db, "slice", clock.Now())
	for i, tc := range []struct {
		kind                          p.TaskKind
		ms                            int64
		rate, wantSamples, wantFrames float64
	}{
		{p.TaskRenderSampleRange, 100, 100, 100, 0},
		{p.TaskRenderFrame, 3000, 0, 100, 20},
		{p.TaskRenderFrame, 1500, 50, 85, 26},
		{p.TaskRenderFrame, 0, -1, 85, 26},
		{p.TaskRenderSampleRange, 50, 105, 91, 26},
	} {
		job := batchJob(fmt.Sprint(i))
		if tc.kind == p.TaskRenderSampleRange {
			job.Mode = p.JobModeStillClusterCycles
		}
		check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{{TaskID: job.JobID, Kind: tc.kind, SampleCount: 8}}, nil))
		task := claimTask(t, db, "w")
		res := p.TaskCompletion{DurationMS: tc.ms, SamplesPerSec: tc.rate}
		if tc.kind == p.TaskRenderSampleRange {
			res.Contributions = []p.SampleContribution{sample(task, exr)}
		}
		_, err := db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, res)
		check(t, err)
		got, err := db.GetWorker(ctx, "w")
		check(t, err)
		ema := got.ThroughputEMA
		if math.Abs(ema["CYCLES"]-tc.wantSamples) > 1e-10 || math.Abs(ema["CYCLES:frames_per_min"]-tc.wantFrames) > 1e-10 ||
			ema["BLENDER_EEVEE:frames_per_min"] != 42 {
			t.Fatalf("after observation %d: %v", i, ema)
		}
	}
}

func TestTerminalStateReleasesOnlyItsOwnPins(t *testing.T) {
	db, clock := openTestStore(t)
	ctx := t.Context()
	sha := seedBlob(t, db, "shared", clock.Now())
	check(t, db.CreateJobWithTasksAndPins(ctx, batchJob("survivor"), nil, []string{sha}))
	for _, state := range []p.JobState{p.JobCompleted, p.JobFailed, p.JobCanceled} {
		id := string(state)
		check(t, db.CreateJobWithTasksAndPins(ctx, batchJob(id), nil, []string{sha}))
		check(t, db.UpdateJobState(ctx, id, p.JobPaused, p.JobStatePatch{}))
		checkPins(t, db, sha, 2)
		for range 2 {
			check(t, db.UpdateJobState(ctx, id, state, p.JobStatePatch{}))
		}
		checkPins(t, db, sha, 1)
	}
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	for i, kind := range []p.TaskKind{p.TaskRenderFrame, p.TaskRenderSampleRange, p.TaskFinalizeMerge} {
		job := batchJob("delivery")
		if kind == p.TaskRenderFrame {
			job.JobID = "single"
		} else {
			job.Mode = p.JobModeStillClusterCycles
		}
		task := p.Task{TaskID: string(kind), JobID: job.JobID, Kind: kind, SampleCount: 8}
		if kind == p.TaskFinalizeMerge {
			check(t, db.AddTasks(ctx, []p.Task{task}))
			check(t, db.UpdateJobState(ctx, job.JobID, p.JobMerging, p.JobStatePatch{}))
		} else {
			check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{task}, []string{sha}))
		}
		claimed := claimTask(t, db, "w")
		result := p.TaskCompletion{SamplesPerSec: float64(10 + 10*i)}
		if kind == p.TaskRenderSampleRange {
			result.Contributions = []p.SampleContribution{sample(claimed, sha)}
		}
		_, err := db.CompleteTask(ctx, claimed.TaskID, claimed.LeaseGeneration, claimed.LeaseToken, result)
		check(t, err)
		after, err := db.GetJob(ctx, job.JobID)
		check(t, err)
		if kind == p.TaskRenderSampleRange {
			if after.State == p.JobCompleted {
				t.Fatal("premature terminal state")
			}
			checkPins(t, db, sha, 2)
		} else {
			if after.State != p.JobCompleted || after.FinishedAt == nil {
				t.Fatal(after)
			}
			checkPins(t, db, sha, 1)
		}
		w, err := db.GetWorker(ctx, "w")
		check(t, err)
		if rate := w.ThroughputEMA[string(p.EngineCycles)]; math.Abs(rate-[]float64{10, 13, 18.1}[i]) > 1e-10 {
			t.Fatalf("EMA = %v", rate)
		}
	}
}

func TestRepairPreservesPinAndGCSkipsReferencedBlobs(t *testing.T) {
	db, clock := openTestStore(t)
	ctx := t.Context()
	start := clock.Now()
	pinned := seedBlob(t, db, "pinned", start)
	output := seedBlob(t, db, "artifact", start)
	exr := seedBlob(t, db, "ledger", start)
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	job := batchJob("gc")
	job.Mode = p.JobModeStillClusterCycles
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{{TaskID: "gc-range", Kind: p.TaskRenderSampleRange, SampleCount: 8}}, []string{pinned}))
	clock.Advance(time.Hour)
	check(t, db.TouchBlobs(ctx, []string{pinned}, clock.Now()))
	check(t, db.RecordBlob(ctx, p.BlobMeta{SHA256: pinned, SizeBytes: 12, CompressedSizeBytes: 12, Codec: p.CodecIdentity,
		MediaType: "image/png", RefPinCount: 8, CreatedAt: clock.Now(), LastAccessedAt: start}))
	all, err := db.HasBlobs(ctx, []string{pinned})
	check(t, err)
	b := all[pinned]
	if b.SizeBytes != 12 || b.CompressedSizeBytes != 12 || b.Codec != p.CodecIdentity || b.MediaType != "image/png" ||
		b.RefPinCount != 1 || !b.CreatedAt.Equal(start) || !b.LastAccessedAt.Equal(clock.Now()) {
		t.Fatal(b)
	}
	task := claimTask(t, db, "w")
	_, err = db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken, p.TaskCompletion{
		Contributions: []p.SampleContribution{sample(task, exr)}, Artifacts: []p.Artifact{{Kind: p.ArtifactSliceEXR, BlobSHA256: output}}})
	check(t, err)
	fresh := seedBlob(t, db, "deletable", clock.Now())
	rows, err := db.SelectEvictableBlobs(ctx, clock.Now(), 1)
	check(t, err)
	if len(rows) != 1 || rows[0].SHA256 != fresh {
		t.Fatal(rows)
	}
}

func TestTerminalPinReleaseRollback(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rollback.db")
	db, err := store.Open(path)
	check(t, err)
	defer func() { _ = db.Close() }()
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	sha := seedBlob(t, db, "pinned", time.Now())
	job := batchJob("atomic")
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{{TaskID: "task", Kind: p.TaskRenderFrame}}, []string{sha}))
	claimed := claimTask(t, db, "w")

	// Fail the last step of release, after cas_pins has been deleted.
	fault, err := sql.Open("sqlite", path)
	check(t, err)
	defer func() { _ = fault.Close() }()
	_, err = fault.ExecContext(ctx, `CREATE TRIGGER fail_release BEFORE UPDATE OF ref_pin_count ON cas_blobs
		WHEN NEW.ref_pin_count < OLD.ref_pin_count BEGIN SELECT RAISE(ABORT,'injected pin failure'); END`)
	check(t, err)
	if err := db.UpdateJobState(ctx, job.JobID, p.JobFailed, p.JobStatePatch{}); err == nil {
		t.Fatal("expected failed state transition")
	}
	if _, err := db.CompleteTask(ctx, claimed.TaskID, claimed.LeaseGeneration, claimed.LeaseToken, p.TaskCompletion{}); err == nil {
		t.Fatal("expected failed completion")
	}
	task, err := db.GetTask(ctx, claimed.TaskID)
	check(t, err)
	current, err := db.GetJob(ctx, job.JobID)
	check(t, err)
	w, err := db.GetWorker(ctx, "w")
	check(t, err)
	if current.State != p.JobRunning || task.State != p.TaskDispatched || w.ActiveTasks != 1 {
		t.Fatal(current.State, task.State, w.ActiveTasks)
	}
	checkPins(t, db, sha, 1)
	_, err = fault.ExecContext(ctx, "DROP TRIGGER fail_release")
	check(t, err)
	_, err = db.CompleteTask(ctx, claimed.TaskID, claimed.LeaseGeneration, claimed.LeaseToken, p.TaskCompletion{})
	check(t, err)
	checkPins(t, db, sha, 0)
}

func TestReservationRejectsOfflineAndRollsBackMissingPins(t *testing.T) {
	ctx := t.Context()
	db, _ := openTestStore(t)
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerOffline)))
	check(t, db.CreateJobWithTasksAndPins(ctx, batchJob("job"), []p.Task{{TaskID: "frame", Kind: p.TaskRenderFrame}}, nil))
	sess := p.WarmSession{SessionID: "s", AssignedWorkerID: "w", Engine: p.EngineCycles}
	if task, err := db.ClaimNextTask(ctx, claimRequest("w")); err != nil || task != nil {
		t.Fatal(task, err)
	}
	if err := db.CreateSessionWithPins(ctx, sess, nil); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	check(t, db.SetWorkerPolicy(ctx, "w", p.WorkerPolicy{Status: p.WorkerReady}))
	if err := db.CreateSessionWithPins(ctx, sess, []string{strings.Repeat("f", 64)}); !errors.Is(err, p.ErrNotFound) {
		t.Fatal(err)
	}
	task := claimTask(t, db, "w")
	if task.LeaseGeneration != 1 || task.Attempt != 1 {
		t.Fatal(task)
	}
}

func TestSampleCompletionRequiresExactContribution(t *testing.T) {
	ctx := t.Context()
	db, clock := openTestStore(t)
	check(t, db.UpsertWorker(ctx, makeWorker("w", 24000, p.WorkerReady)))
	job := batchJob("empty-ledger")
	job.Mode = p.JobModeStillClusterCycles
	check(t, db.CreateJobWithTasksAndPins(ctx, job, []p.Task{{TaskID: "slice", Kind: p.TaskRenderSampleRange, SampleCount: 8}}, nil))
	task := claimTask(t, db, "w")
	hash := seedBlob(t, db, "slice", clock.Now())
	c := sample(task, hash)
	complete := func(rows ...p.SampleContribution) (bool, error) {
		return db.CompleteTask(ctx, task.TaskID, task.LeaseGeneration, task.LeaseToken,
			p.TaskCompletion{OutputBlobSHA256: hash, Contributions: rows})
	}
	for _, rows := range [][]p.SampleContribution{nil, {c, c}} {
		if ready, err := complete(rows...); ready || !errors.Is(err, p.ErrInvalidRequest) {
			t.Fatal("invalid completion", ready, err)
		}
	}
	rows, err := db.ListSampleContributions(ctx, job.JobID, 0)
	check(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	// Missing or mismatched lease token must fail closed on standalone contribution API.
	noTok := c
	noTok.LeaseToken = ""
	if _, err := db.RecordSampleContribution(ctx, noTok); !errors.Is(err, p.ErrStaleLease) {
		t.Fatalf("missing token accepted: %v", err)
	}
	wrongTok := c
	wrongTok.LeaseToken = "wrong-token"
	if _, err := db.RecordSampleContribution(ctx, wrongTok); !errors.Is(err, p.ErrStaleLease) {
		t.Fatalf("wrong token accepted: %v", err)
	}
	_, err = db.RecordSampleContribution(ctx, c)
	check(t, err)
	if ready, err := complete(); ready || !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal("standalone row bypassed completion fence", ready, err)
	}
	if ready, err := complete(c); !ready || err != nil {
		t.Fatal(ready, err)
	}
	if _, err := db.RecordSampleContribution(ctx, c); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal("write after completion", err)
	}
}
