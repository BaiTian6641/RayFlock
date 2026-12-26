// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func (s *Scheduler) OnWorkerMessage(ctx context.Context, id string, msg protocol.WorkerClientMsg) error {
	s.mu.Lock()
	jobID, err := s.message(ctx, id, msg)
	s.mu.Unlock()
	if err == nil && jobID != "" {
		if msg.Type == "task_progress" {
			s.emit(jobID, msg.Type, msg.Progress)
		} else {
			s.signal()
			s.emit(jobID, msg.Type, map[string]string{"worker_id": id, "task_id": msg.TaskID})
		}
	}
	return err
}

func (s *Scheduler) message(ctx context.Context, id string, m protocol.WorkerClientMsg) (string, error) {
	switch m.Type {
	case "hello", "pong", "session_event": // routed by the Manager
		return "", nil
	case "heartbeat":
		if m.Heartbeat == nil {
			return "", protocol.ErrInvalidRequest
		}
		if m.TaskID == "" && m.LeaseGen == 0 && m.LeaseToken == "" {
			return "", s.store.UpdateWorkerHeartbeat(ctx, id, *m.Heartbeat)
		}
	case "task_progress", "task_complete", "task_failed":
	default:
		return "", protocol.ErrInvalidRequest
	}
	if m.TaskID == "" || m.LeaseToken == "" || m.LeaseGen <= 0 {
		return "", protocol.ErrStaleLease
	}
	t, err := s.store.GetTask(ctx, m.TaskID)
	if err != nil {
		return "", err
	}
	if !active(t) || t.AssignedWorkerID != id || t.LeaseGeneration != m.LeaseGen || t.LeaseToken != m.LeaseToken ||
		t.LeaseExpiresAt == nil || !s.now().Before(*t.LeaseExpiresAt) {
		return "", protocol.ErrStaleLease
	}
	j, err := s.store.GetJob(ctx, t.JobID)
	if err != nil {
		return "", err
	}
	if terminal(j.State) || (j.State == protocol.JobMerging && t.Kind != protocol.TaskFinalizeMerge) {
		return "", protocol.ErrStaleLease
	}
	switch m.Type {
	case "heartbeat":
		if err := s.store.RenewTaskLease(ctx, t.TaskID, m.LeaseGen, m.LeaseToken, s.ttl, nil); err != nil {
			return "", err
		}
		return "", s.store.UpdateWorkerHeartbeat(ctx, id, *m.Heartbeat)
	case "task_progress":
		if m.Progress == nil {
			return "", protocol.ErrInvalidRequest
		}
		p := *m.Progress
		if (p.TaskID != "" && p.TaskID != t.TaskID) || (p.LeaseGeneration != 0 && p.LeaseGeneration != t.LeaseGeneration) {
			return "", protocol.ErrStaleLease
		}
		p.PreviewWebPBytes = nil
		checkpoint, err := json.Marshal(p)
		if err != nil {
			return "", err
		}
		return j.JobID, s.store.RenewTaskLease(ctx, t.TaskID, m.LeaseGen, m.LeaseToken, s.ttl, checkpoint)
	case "task_failed":
		if m.Failure == nil {
			return "", protocol.ErrInvalidRequest
		}
		return j.JobID, s.fail(ctx, j, t, *m.Failure)
	case "task_complete":
		if m.Completion == nil {
			return "", protocol.ErrInvalidRequest
		}
		return j.JobID, s.complete(ctx, j, t, *m.Completion)
	}
	return "", protocol.ErrInvalidRequest
}

func (s *Scheduler) fail(ctx context.Context, j protocol.Job, t protocol.Task, f protocol.TaskFailure) error {
	oom := false
	switch f.ErrorClass {
	case protocol.ErrClassGPUOOM, protocol.ErrClassRAMOOM, protocol.ErrClassUMAPressure:
		oom = true
		if f.ObservedVRAMMB <= 0 {
			w, err := s.store.GetWorker(ctx, t.AssignedWorkerID)
			if err != nil {
				return err
			}
			f.ObservedVRAMMB = w.AdmissionBudgetMB
		}
		if f.ObservedVRAMMB == math.MaxInt64 {
			return protocol.ErrInvalidRequest
		}
	case protocol.ErrClassUserYield, protocol.ErrClassCanceled, protocol.ErrClassGPUDeviceLost, protocol.ErrClassCUDAIllegalAddr,
		protocol.ErrClassSWRasterizer, protocol.ErrClassECCError, protocol.ErrClassTransient, protocol.ErrClassFatal, protocol.ErrClassLeaseExpired:
	default:
		return protocol.ErrInvalidRequest
	}
	// CANCELED is already penalty-free in the store. Only release() may
	// mark it NoStrike to retire a lease past the worker's deadline.
	f.NoStrike = f.ErrorClass == protocol.ErrClassUserYield
	quarantined, err := s.store.FailTaskAndRecordStrike(ctx, t.TaskID, t.LeaseGeneration, t.LeaseToken, f)
	if err != nil {
		return err
	}
	if !f.NoStrike && f.ErrorClass != protocol.ErrClassCanceled {
		if s.strikes[j.JobID] == nil {
			s.strikes[j.JobID] = make(map[string]int)
		}
		s.strikes[j.JobID][t.AssignedWorkerID]++
		if quarantined || oom {
			s.strikes[j.JobID][t.AssignedWorkerID] = 3
		}
	}
	current, err := s.store.GetJob(ctx, j.JobID)
	if err != nil {
		return err
	}
	if terminal(current.State) {
		delete(s.strikes, j.JobID)
		return s.store.ReleasePins(ctx, "job", j.JobID)
	}
	if oom || j.State == protocol.JobPaused {
		patch := protocol.JobStatePatch{}
		if oom {
			minimum := max(current.MinVRAMMB, j.MinVRAMMB, f.ObservedVRAMMB+1)
			patch.MinVRAMMB = &minimum
		}
		return s.store.UpdateJobState(ctx, j.JobID, j.State, patch)
	}
	return nil
}

// Only the EXR digest and pass list come from the worker. The ledger's range,
// owner and fencing information come from the Manager's claimed task.
func (s *Scheduler) contribution(t protocol.Task, r protocol.TaskCompletion) (protocol.SampleContribution, error) {
	c := protocol.SampleContribution{EXRBlobSHA256: r.OutputBlobSHA256}
	if len(r.Contributions) != 1 {
		return c, protocol.ErrInvalidRequest
	}
	v := r.Contributions[0]
	if (v.JobID != "" && v.JobID != t.JobID) || (v.WorkerID != "" && v.WorkerID != t.AssignedWorkerID) ||
		(v.TaskID != "" && v.TaskID != t.TaskID) || (v.LeaseGeneration != 0 && v.LeaseGeneration != t.LeaseGeneration) {
		return c, protocol.ErrStaleLease
	}
	if v.SampleStart != t.SampleStart || v.SampleCount != t.SampleCount || v.FrameNum != t.FrameNum ||
		(v.EXRBlobSHA256 != "" && r.OutputBlobSHA256 != "" && v.EXRBlobSHA256 != r.OutputBlobSHA256) {
		return c, protocol.ErrInvalidRequest
	}
	c.Passes = v.Passes
	if v.EXRBlobSHA256 != "" {
		c.EXRBlobSHA256 = v.EXRBlobSHA256
	}
	if !protocol.IsValidSHA256Hex(c.EXRBlobSHA256) {
		return c, protocol.ErrInvalidRequest
	}
	c.ContribID, c.TaskID, c.JobID, c.WorkerID = rand.Text(), t.TaskID, t.JobID, t.AssignedWorkerID
	c.SampleStart, c.SampleCount, c.FrameNum = t.SampleStart, t.SampleCount, t.FrameNum
	c.LeaseGeneration, c.CreatedAt = t.LeaseGeneration, s.now()
	return c, nil
}

func (s *Scheduler) complete(ctx context.Context, j protocol.Job, t protocol.Task, r protocol.TaskCompletion) error {
	tasks, err := s.store.ListTasksByJob(ctx, j.JobID)
	if err != nil {
		return err
	}
	for _, other := range tasks {
		if other.State == protocol.TaskCompleted && unit(other) == unit(t) {
			return protocol.ErrStaleLease
		}
	}
	v := jobView{job: j}
	if t.Kind == protocol.TaskScoutFrame {
		// A scout can return a normal PNG frame. Only its measurements
		// matter for admission, never its slices or delivery artifacts.
		r.Contributions, r.Artifacts = nil, nil
	} else if t.Kind == protocol.TaskRenderSampleRange {
		c, err := s.contribution(t, r)
		if err != nil {
			return err
		}
		r.Contributions = []protocol.SampleContribution{c}
		r.OutputBlobSHA256 = c.EXRBlobSHA256
	} else if len(r.Contributions) > 0 {
		return protocol.ErrInvalidRequest
	}

	finalID := ""
	r.Artifacts = slices.Clone(r.Artifacts)
	if (t.Kind == protocol.TaskFinalizeMerge || t.Kind == protocol.TaskRenderFrame) && r.OutputBlobSHA256 != "" &&
		!slices.ContainsFunc(r.Artifacts, isOutput) {
		kind := protocol.ArtifactFinalOutput
		if j.Mode == protocol.JobModeAnimationPool {
			kind = protocol.ArtifactFrameOutput
		}
		r.Artifacts = []protocol.Artifact{{Kind: kind, Name: fmt.Sprintf("frame-%d", t.FrameNum), FrameNum: &t.FrameNum, BlobSHA256: r.OutputBlobSHA256}}
	}
	for i := range r.Artifacts {
		a := &r.Artifacts[i]
		if isOutput(*a) && t.Kind != protocol.TaskRenderFrame && t.Kind != protocol.TaskFinalizeMerge {
			return protocol.ErrInvalidRequest
		}
		if !protocol.IsValidSHA256Hex(a.BlobSHA256) || (a.JobID != "" && a.JobID != j.JobID) ||
			(a.Name != "" && !protocol.IsSafeArtifactName(a.Name)) {
			return protocol.ErrInvalidRequest
		}
		if a.ArtifactID == "" {
			a.ArtifactID = rand.Text()
		}
		a.JobID, a.CreatedAt = j.JobID, s.now()
		if a.Kind == protocol.ArtifactFinalOutput || (finalID == "" && a.Kind == protocol.ArtifactFrameOutput) {
			finalID = a.ArtifactID
			r.OutputBlobSHA256 = a.BlobSHA256
		}
	}
	if (t.Kind == protocol.TaskFinalizeMerge || t.Kind == protocol.TaskRenderFrame) && finalID == "" {
		return protocol.ErrInvalidRequest
	}

	// CompleteTask is the fencing boundary. Never write a contribution or
	// artifact before this compare-and-set has succeeded.
	ready, err := s.store.CompleteTask(ctx, t.TaskID, t.LeaseGeneration, t.LeaseToken, r)
	if err != nil {
		return err
	}
	for _, other := range tasks {
		if other.TaskID != t.TaskID && unit(other) == unit(t) && active(other) {
			// CompleteTask retired the lease. Use its pre-commit owner to
			// stop the losing render without requeueing the logical unit.
			err = errors.Join(err, s.cancel(other))
		}
	}
	if e := s.persistArtifacts(ctx, t, r); e != nil {
		return errors.Join(err, e)
	}
	latest, e := s.store.ListTasksByJob(ctx, j.JobID)
	if e != nil {
		return errors.Join(err, e)
	}
	v.tasks = latest
	return errors.Join(err, s.reconcile(ctx, &v, finalID, ready))
}

func isOutput(a protocol.Artifact) bool {
	return a.Kind == protocol.ArtifactFinalOutput || a.Kind == protocol.ArtifactFrameOutput
}

// Some Store implementations materialize outputs in CompleteTask. Only
// insert rows missing from that commit.
func (s *Scheduler) persistArtifacts(ctx context.Context, t protocol.Task, r protocol.TaskCompletion) error {
	if len(r.Artifacts) != 0 {
		rows, err := s.store.ListArtifacts(ctx, t.JobID)
		if err != nil {
			return err
		}
		ids := make(map[string]bool, len(rows))
		for _, a := range rows {
			ids[a.ArtifactID] = true
		}
		for _, a := range r.Artifacts {
			if !ids[a.ArtifactID] {
				if err := s.store.InsertArtifact(ctx, a); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
