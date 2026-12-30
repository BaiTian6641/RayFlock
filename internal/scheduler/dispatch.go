// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/scheduler/admission"
)

// Match the Store's logical completion key even for sibling tasks
// recovered without a hedge_of_task_id link.
type logicalUnit struct {
	job                 string
	kind                protocol.TaskKind
	frame, start, count int
}

func unit(t protocol.Task) logicalUnit {
	return logicalUnit{t.JobID, t.Kind, t.FrameNum, t.SampleStart, t.SampleCount}
}

type jobView struct {
	job      protocol.Job
	tasks    []protocol.Task
	slices   []protocol.SampleContribution
	won      map[logicalUnit]bool
	scouting bool
}

// Rebuild progress from logical winners, never by incrementing a counter per
// physical completion. Re-running this after a Manager restart is safe.
func (s *Scheduler) reconcile(ctx context.Context, v *jobView, finalID string, ready bool) error {
	j := &v.job
	v.won = map[logicalUnit]bool{}
	frames := map[int]bool{}
	state := j.State
	peak := j.ScoutPeakVRAMMB
	var hasMerge, merged, failed bool
	for _, t := range v.tasks {
		if t.Kind == protocol.TaskFinalizeMerge {
			hasMerge = true
		}
		if t.Kind == protocol.TaskScoutFrame {
			v.scouting = t.State != protocol.TaskCompleted
		}
		if t.State != protocol.TaskCompleted {
			continue
		}
		v.won[unit(t)] = true
		switch t.Kind {
		case protocol.TaskScoutFrame:
			peak = max(peak, t.PeakVRAMMB)
		case protocol.TaskRenderFrame:
			frames[t.FrameNum] = true
		case protocol.TaskFinalizeMerge:
			merged = true
		}
	}
	viable := map[logicalUnit]bool{}
	for _, t := range v.tasks {
		if t.State == protocol.TaskQueued || t.State == protocol.TaskDispatched || t.State == protocol.TaskRunning {
			viable[unit(t)] = true
		}
	}
	for _, t := range v.tasks {
		if t.State == protocol.TaskFailed && !v.won[unit(t)] && !viable[unit(t)] {
			failed = true
		}
	}
	samples, completed := 0, len(frames)
	if j.Mode == protocol.JobModeStillClusterCycles {
		rows, err := s.ledger(ctx, v)
		if err != nil {
			return err
		}
		slices.SortFunc(rows, func(a, b protocol.SampleContribution) int { return cmp.Compare(a.SampleStart, b.SampleStart) })
		end := 0
		for _, c := range rows {
			if c.JobID != j.JobID || c.FrameNum != j.Spec.FrameStart || c.SampleStart < end || c.SampleCount <= 0 ||
				c.SampleStart > j.TotalSamples-c.SampleCount || !protocol.IsValidSHA256Hex(c.EXRBlobSHA256) {
				return fmt.Errorf("%w: invalid contribution ledger for %s", protocol.ErrConflict, j.JobID)
			}
			end = c.SampleStart + c.SampleCount
			samples += c.SampleCount
		}
		// With disjoint in-bounds intervals this also proves no holes.
		covered := samples == j.TotalSamples && j.TotalSamples > 0
		if covered {
			v.slices = rows
			if merged {
				completed = 1
				state = protocol.JobCompleted
			} else if j.State != protocol.JobPaused {
				state = protocol.JobMerging
				if !hasMerge {
					t := newTask(*j, protocol.TaskFinalizeMerge, len(v.tasks), s.now())
					if err := s.store.AddTasks(ctx, []protocol.Task{t}); err != nil {
						return err
					}
					v.tasks = append(v.tasks, t)
				}
			}
		} else if ready || merged || j.State == protocol.JobMerging {
			return fmt.Errorf("%w: incomplete sample ledger for %s", protocol.ErrConflict, j.JobID)
		}
	} else if completed == j.TotalFrames && completed > 0 {
		state = protocol.JobCompleted
		samples = j.TotalSamples
	}
	if failed && state != protocol.JobCompleted {
		state = protocol.JobFailed
	}
	pct := 100 * float64(completed) / float64(max(1, j.TotalFrames))
	if j.Mode == protocol.JobModeStillClusterCycles && state != protocol.JobCompleted {
		pct = 99 * float64(samples) / float64(max(1, j.TotalSamples))
	}
	patch := protocol.JobStatePatch{CompletedFrames: &completed, CompletedSamples: &samples, ProgressPct: &pct, ScoutPeakVRAMMB: &peak}
	if peak > j.MinVRAMMB {
		patch.MinVRAMMB = &peak
		j.MinVRAMMB = peak
	}
	if state == protocol.JobCompleted && finalID == "" && j.FinalArtifactID == "" && j.Mode != protocol.JobModeAnimationPool {
		var err error
		finalID, err = s.recoverFinal(ctx, v)
		if err != nil {
			return err
		}
	}
	if state == protocol.JobCompleted && finalID != "" {
		patch.FinalArtifactID = &finalID
	}
	if j.State != state || j.CompletedFrames != completed || j.CompletedSamples != samples ||
		j.ProgressPct != pct || j.ScoutPeakVRAMMB != peak || patch.MinVRAMMB != nil || patch.FinalArtifactID != nil {
		if err := s.store.UpdateJobState(ctx, j.JobID, state, patch); err != nil {
			return err
		}
	}
	j.State, j.CompletedFrames, j.CompletedSamples, j.ProgressPct, j.ScoutPeakVRAMMB = state, completed, samples, pct, peak
	if terminal(state) {
		delete(s.strikes, j.JobID)
		return s.store.ReleasePins(ctx, "job", j.JobID)
	}
	return nil
}

func (v *jobView) allowed(t protocol.Task) bool {
	if v.won[unit(t)] {
		return false
	}
	switch v.job.State {
	case protocol.JobMerging:
		return t.Kind == protocol.TaskFinalizeMerge && len(v.slices) > 0
	case protocol.JobQueued, protocol.JobRunning:
		return t.Kind != protocol.TaskFinalizeMerge && v.scouting == (t.Kind == protocol.TaskScoutFrame)
	}
	return false
}

func (s *Scheduler) qualified(w protocol.WorkerRecord, j protocol.Job, k protocol.TaskKind, now time.Time) bool {
	return s.strikes[j.JobID][w.WorkerID] < 3 && admission.Eligible(w, j, k, now)
}

type pendingEvent struct {
	jobID   string
	kind    string
	payload any
}

type pendingAutoexec struct {
	workerID string
	job      protocol.Job
	task     protocol.Task
	slices   []protocol.SampleContribution
	now      time.Time
}

// Tick performs one lease sweep and dispatch pass. It is also useful with
// WithClock for deterministic simulation without real sleeps.
func (s *Scheduler) Tick(ctx context.Context) error {
	s.mu.Lock()
	assigned, deferredAutoexec, err := s.tick(ctx)
	s.mu.Unlock()

	events := make([]pendingEvent, 0, len(assigned)+len(deferredAutoexec))
	for _, t := range assigned {
		events = append(events, pendingEvent{
			jobID:   t.JobID,
			kind:    "task_dispatched",
			payload: map[string]string{"task_id": t.TaskID, "worker_id": t.AssignedWorkerID},
		})
	}
	for _, item := range deferredAutoexec {
		ev, verr := s.verifyAndDispatchAutoexec(ctx, item)
		if verr != nil {
			err = errors.Join(err, verr)
		}
		if ev != nil {
			events = append(events, *ev)
		}
	}
	for _, ev := range events {
		s.emit(ev.jobID, ev.kind, ev.payload)
	}
	return err
}

func (s *Scheduler) tick(ctx context.Context) ([]protocol.Task, []pendingAutoexec, error) {
	s.flushAllCancelsLocked()
	now := s.now()
	if _, err := s.store.RequeueExpiredLeases(ctx, now); err != nil {
		return nil, nil, err
	}
	jobs, err := s.store.ListJobs(ctx, protocol.JobFilter{States: []protocol.JobState{protocol.JobQueued, protocol.JobRunning, protocol.JobMerging, protocol.JobPaused}})
	if err != nil || len(jobs) == 0 {
		return nil, nil, err
	}
	slices.SortStableFunc(jobs, func(a, b protocol.Job) int {
		return cmp.Or(cmp.Compare(b.Priority, a.Priority), a.CreatedAt.Compare(b.CreatedAt))
	})
	busy := map[string]bool{}
	sessions, err := s.store.ListActiveSessions(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, live := range sessions {
		busy[live.AssignedWorkerID] = true
	}
	views := make(map[string]*jobView, len(jobs))
	for _, j := range jobs {
		if terminal(j.State) {
			continue
		}
		tasks, e := s.store.ListTasksByJob(ctx, j.JobID)
		if e != nil {
			return nil, nil, e
		}
		for _, t := range tasks {
			if active(t) {
				busy[t.AssignedWorkerID] = true
			}
		}
		if j.State == protocol.JobPaused {
			continue
		}
		v := &jobView{job: j, tasks: tasks}
		if e = s.reconcile(ctx, v, "", false); e != nil {
			err = errors.Join(err, e)
			continue
		}
		if !terminal(v.job.State) {
			views[j.JobID] = v
		}
	}
	workers, e := s.store.ListWorkers(ctx, protocol.WorkerFilter{OnlyReady: true})
	if e != nil {
		return nil, nil, errors.Join(err, e)
	}
	idle := make([]protocol.WorkerRecord, 0, len(workers))
	for _, w := range workers {
		s.linksMu.RLock()
		q := s.links[w.WorkerID]
		s.linksMu.RUnlock()
		if q != nil && (cap(q) == 0 || len(q) < cap(q)) && !busy[w.WorkerID] && w.ActiveTasks == 0 && w.ActiveSessionID == "" &&
			(s.workerBusy == nil || !s.workerBusy(w.WorkerID)) {
			idle = append(idle, w)
		}
	}
	var assigned []protocol.Task
	var deferredAutoexec []pendingAutoexec
	for _, j := range jobs {
		v := views[j.JobID]
		if v == nil {
			continue
		}
		admission.Rank(idle, j.Engine)
		for _, w := range idle {
			if busy[w.WorkerID] {
				continue
			}
			var kind protocol.TaskKind
			for _, t := range v.tasks {
				if t.State == protocol.TaskQueued && v.allowed(t) && s.qualified(w, v.job, t.Kind, now) {
					kind = t.Kind
					break
				}
			}
			if kind == "" {
				kind, e = s.hedge(ctx, v, w, workers, now)
				if e != nil {
					err = errors.Join(err, e)
					continue
				}
			}
			if kind == "" {
				continue
			}
			t, auto, e := s.claim(ctx, w, v.job, kind, views, now)
			if e != nil {
				err = errors.Join(err, e)
			}
			if t != nil {
				busy[w.WorkerID] = true
				assigned = append(assigned, *t)
			} else if auto != nil {
				busy[w.WorkerID] = true
				deferredAutoexec = append(deferredAutoexec, *auto)
			}
		}
	}
	return assigned, deferredAutoexec, err
}

func (s *Scheduler) claim(ctx context.Context, w protocol.WorkerRecord, j protocol.Job, kind protocol.TaskKind, views map[string]*jobView, now time.Time) (*protocol.Task, *pendingAutoexec, error) {
	// ClaimNextTask may select a different job with the same version/engine.
	// Recheck its complete admission policy and scout barrier before sending.
	req := protocol.TaskClaimRequest{
		WorkerID: w.WorkerID, JobID: j.JobID, AdmissionBudgetMB: w.AdmissionBudgetMB, SupportedVersions: []string{j.BlenderVersion},
		SupportedEngines: []protocol.RenderEngine{j.Engine}, SupportsOSL: w.VerifiedCaps.SupportsOSL,
		AllowAutoexec: w.AllowAutoexec, AffinityFingerprint: w.VerifiedCaps.AffinityFingerprint,
		AllowedTaskKinds: []protocol.TaskKind{kind}, LeaseTTL: s.ttl, Now: now,
	}
	t, err := s.store.ClaimNextTask(ctx, req)
	if errors.Is(err, protocol.ErrNotFound) || errors.Is(err, protocol.ErrWorkerQuarantined) {
		return nil, nil, nil
	}
	if err != nil || t == nil {
		return nil, nil, err
	}
	v := views[t.JobID]
	if v == nil || t.AssignedWorkerID != w.WorkerID || !active(*t) || t.LeaseToken == "" || t.LeaseGeneration <= 0 ||
		!v.allowed(*t) || !s.qualified(w, v.job, t.Kind, now) {
		return nil, nil, s.release(ctx, *t)
	}
	// Defer autoexec signer verification and dispatch until after s.mu is released
	// so external authenticator checks and audit callbacks never run under s.mu.
	if v.job.AllowAutoexec {
		for i := range v.tasks {
			if v.tasks[i].TaskID == t.TaskID {
				v.tasks[i] = *t
				break
			}
		}
		return nil, &pendingAutoexec{
			workerID: w.WorkerID,
			job:      v.job,
			task:     *t,
			slices:   slices.Clone(v.slices),
			now:      now,
		}, nil
	}
	if v.job.State == protocol.JobQueued {
		if err := s.store.UpdateJobState(ctx, t.JobID, protocol.JobRunning, protocol.JobStatePatch{}); err != nil {
			return nil, nil, errors.Join(err, s.release(ctx, *t))
		}
		v.job.State = protocol.JobRunning
	}
	job := v.job
	msg := protocol.WorkerServerMsg{Type: "assign_task", Job: &job, Task: t, Timestamp: now}
	if t.Kind == protocol.TaskFinalizeMerge {
		msg.Slices = v.slices
	}
	if err := s.PushWorker(w.WorkerID, msg); err != nil {
		return nil, nil, errors.Join(err, s.release(ctx, *t))
	}
	for i := range v.tasks {
		if v.tasks[i].TaskID == t.TaskID {
			v.tasks[i] = *t
			break
		}
	}
	return t, nil, nil
}

func (s *Scheduler) verifyAndDispatchAutoexec(ctx context.Context, item pendingAutoexec) (*pendingEvent, error) {
	signerID := item.job.Spec.Tags["_autoexec_signer_id"]
	var authErr error
	if s.auth == nil || len(item.job.AutoexecGrantSig) == 0 || signerID == "" {
		authErr = protocol.ErrForbidden
	} else {
		authErr = s.auth.VerifyAutoexecGrant(ctx, item.job.ManifestHash, item.job.AutoexecGrantSig, signerID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	curTask, err := s.store.GetTask(ctx, item.task.TaskID)
	if err != nil {
		return nil, err
	}
	if !active(curTask) || curTask.LeaseToken != item.task.LeaseToken || curTask.LeaseGeneration != item.task.LeaseGeneration {
		return nil, nil
	}
	curJob, err := s.store.GetJob(ctx, item.task.JobID)
	if err != nil {
		return nil, errors.Join(err, s.release(ctx, item.task))
	}
	if terminal(curJob.State) || curJob.State == protocol.JobPaused {
		return nil, s.release(ctx, item.task)
	}

	if authErr != nil {
		if errors.Is(authErr, protocol.ErrForbidden) || errors.Is(authErr, protocol.ErrUnauthorized) || errors.Is(authErr, protocol.ErrNotFound) {
			releaseErr := s.release(ctx, item.task)
			stateErr := s.store.UpdateJobState(ctx, item.task.JobID, protocol.JobFailed, protocol.JobStatePatch{})
			if stateErr == nil {
				delete(s.strikes, item.task.JobID)
				return &pendingEvent{
					jobID:   item.task.JobID,
					kind:    "autoexec_grant_expired",
					payload: map[string]string{"signer_id": signerID},
				}, releaseErr
			}
			return nil, errors.Join(releaseErr, stateErr)
		}
		return nil, errors.Join(authErr, s.release(ctx, item.task))
	}

	if curJob.State == protocol.JobQueued {
		if err := s.store.UpdateJobState(ctx, item.task.JobID, protocol.JobRunning, protocol.JobStatePatch{}); err != nil {
			return nil, errors.Join(err, s.release(ctx, item.task))
		}
		curJob.State = protocol.JobRunning
	}
	taskCopy := item.task
	msg := protocol.WorkerServerMsg{Type: "assign_task", Job: &curJob, Task: &taskCopy, Timestamp: item.now}
	if taskCopy.Kind == protocol.TaskFinalizeMerge {
		msg.Slices = item.slices
	}
	if err := s.PushWorker(item.workerID, msg); err != nil {
		return nil, errors.Join(err, s.release(ctx, item.task))
	}
	return &pendingEvent{
		jobID:   item.task.JobID,
		kind:    "task_dispatched",
		payload: map[string]string{"task_id": item.task.TaskID, "worker_id": item.task.AssignedWorkerID},
	}, nil
}

func (s *Scheduler) hedge(ctx context.Context, v *jobView, idle protocol.WorkerRecord, workers []protocol.WorkerRecord, now time.Time) (protocol.TaskKind, error) {
	for _, t := range v.tasks {
		if !active(t) || t.HedgeOfTaskID != "" || !v.allowed(t) || idle.WorkerID == t.AssignedWorkerID ||
			(t.Kind != protocol.TaskRenderSampleRange && t.Kind != protocol.TaskRenderFrame) ||
			!s.qualified(idle, v.job, t.Kind, now) {
			continue
		}
		start := t.UpdatedAt
		if t.StartedAt != nil {
			start = *t.StartedAt
		}
		if start.IsZero() || !straggler(t, v, workers, now.Sub(start)) {
			continue
		}
		h := newTask(v.job, t.Kind, len(v.tasks), now)
		h.FrameNum, h.Seed, h.SampleStart, h.SampleCount = t.FrameNum, t.Seed, t.SampleStart, t.SampleCount
		h.HedgeOfTaskID = t.TaskID
		if err := s.store.AddTasks(ctx, []protocol.Task{h}); err != nil {
			return "", err
		}
		v.tasks = append(v.tasks, h)
		return h.Kind, nil
	}
	return "", nil
}

func straggler(t protocol.Task, v *jobView, workers []protocol.WorkerRecord, elapsed time.Duration) bool {
	var durations []float64
	for _, peer := range v.tasks {
		if peer.HedgeOfTaskID == t.TaskID {
			return false
		}
		if peer.Kind != t.Kind || peer.State != protocol.TaskCompleted || peer.DurationMS <= 0 {
			continue
		}
		seconds := float64(peer.DurationMS) / 1000
		if t.Kind == protocol.TaskRenderSampleRange && peer.SampleCount > 0 {
			seconds *= float64(t.SampleCount) / float64(peer.SampleCount)
		}
		durations = append(durations, seconds)
	}
	if len(durations) > 0 {
		slices.Sort(durations)
		return elapsed.Seconds() > 2.5*durations[len(durations)/2]
	}
	for _, w := range workers {
		if w.WorkerID != t.AssignedWorkerID {
			continue
		}
		key := string(v.job.Engine)
		units := float64(t.SampleCount)
		if t.Kind == protocol.TaskRenderFrame {
			key += ":frames_per_min"
			units = 60 // seconds per minute for one frame
		}
		// Without peer timings or a matching measurement, defer hedging.
		rate := w.ThroughputEMA[key]
		return units > 0 && rate > 0 && !math.IsInf(rate, 0) && elapsed.Seconds() > 2.5*(units/rate)
	}
	return false
}
