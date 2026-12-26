// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

// Test Store models persistent generation fencing, durable requeue and
// unique sample rows. Leave policy checks to the scheduler where possible.
type memoryStore struct {
	contracts.Store
	mu         sync.Mutex
	clock      *testutil.FakeClock
	workers    map[string]p.WorkerRecord
	jobs       map[string]p.Job
	tasks      map[string]p.Task
	order      []string
	pins       map[string][]string
	ledger     map[string][]p.SampleContribution
	artifacts  map[string][]p.Artifact
	failures   []p.TaskFailure
	renderSets map[string][]byte
}

func newStore() *memoryStore {
	return &memoryStore{clock: testutil.NewFakeClock(time.Time{}), workers: map[string]p.WorkerRecord{}, jobs: map[string]p.Job{},
		tasks: map[string]p.Task{}, pins: map[string][]string{}, ledger: map[string][]p.SampleContribution{},
		artifacts: map[string][]p.Artifact{}, renderSets: map[string][]byte{}}
}
func (m *memoryStore) UpsertWorker(_ context.Context, w p.WorkerRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workers[w.WorkerID] = w
	return nil
}
func (m *memoryStore) SetWorkerPolicy(_ context.Context, id string, policy p.WorkerPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.workers[id]
	w.Status = policy.Status
	m.workers[id] = w
	return nil
}
func (m *memoryStore) GetWorker(_ context.Context, id string) (p.WorkerRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.workers[id], nil
}
func (m *memoryStore) UpdateWorkerHeartbeat(_ context.Context, id string, h p.WorkerHeartbeat) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.workers[id]
	w.Status = h.Status
	w.AdmissionBudgetMB = h.AdmissionBudgetMB
	m.workers[id] = w
	return nil
}
func (m *memoryStore) ListWorkers(_ context.Context, _ p.WorkerFilter) ([]p.WorkerRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var workers []p.WorkerRecord
	for _, w := range m.workers {
		workers = append(workers, w)
	}
	return workers, nil
}
func (m *memoryStore) ListActiveSessions(context.Context) ([]p.WarmSession, error) { return nil, nil }
func (m *memoryStore) CreateRenderSet(_ context.Context, id, _ string, raw []byte, _ string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renderSets[id] = raw
	return nil
}
func (m *memoryStore) add(tasks []p.Task) {
	for _, t := range tasks {
		m.tasks[t.TaskID] = t
		m.order = append(m.order, t.TaskID)
	}
}
func (m *memoryStore) CreateJobWithTasksAndPins(_ context.Context, j p.Job, ts []p.Task, pins []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[j.JobID] = j
	m.pins[j.JobID] = pins
	m.add(ts)
	return nil
}
func (m *memoryStore) AddTasks(_ context.Context, ts []p.Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(ts)
	return nil
}
func (m *memoryStore) GetJob(_ context.Context, id string) (p.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return j, p.ErrNotFound
	}
	return j, nil
}
func (m *memoryStore) ListJobs(_ context.Context, f p.JobFilter) ([]p.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var jobs []p.Job
	for _, j := range m.jobs {
		if slices.Contains(f.States, j.State) {
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}
func (m *memoryStore) UpdateJobState(_ context.Context, id string, state p.JobState, b p.JobStatePatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	j.State = state
	if b.CompletedFrames != nil {
		j.CompletedFrames = *b.CompletedFrames
	}
	if b.CompletedSamples != nil {
		j.CompletedSamples = *b.CompletedSamples
	}
	if b.ProgressPct != nil {
		j.ProgressPct = *b.ProgressPct
	}
	if b.MinVRAMMB != nil {
		j.MinVRAMMB = *b.MinVRAMMB
	}
	if b.ScoutPeakVRAMMB != nil {
		j.ScoutPeakVRAMMB = *b.ScoutPeakVRAMMB
	}
	if b.FinalArtifactID != nil {
		j.FinalArtifactID = *b.FinalArtifactID
	}
	m.jobs[id] = j
	return nil
}
func (m *memoryStore) GetTask(_ context.Context, id string) (p.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return t, p.ErrNotFound
	}
	return t, nil
}
func (m *memoryStore) ListTasksByJob(_ context.Context, id string) ([]p.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ts []p.Task
	for _, key := range m.order {
		if m.tasks[key].JobID == id {
			ts = append(ts, m.tasks[key])
		}
	}
	return ts, nil
}
func (m *memoryStore) ClaimNextTask(_ context.Context, r p.TaskClaimRequest) (*p.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var chosen p.Task
	for _, key := range m.order {
		t := m.tasks[key]
		j := m.jobs[t.JobID]
		if t.State != p.TaskQueued || terminal(j.State) || j.State == p.JobPaused ||
			!slices.Contains(r.AllowedTaskKinds, t.Kind) || !slices.Contains(r.SupportedVersions, j.BlenderVersion) ||
			!slices.Contains(r.SupportedEngines, j.Engine) || r.AdmissionBudgetMB < max(j.MinVRAMMB, j.ScoutPeakVRAMMB) {
			continue
		}
		if chosen.TaskID == "" || j.Priority > m.jobs[chosen.JobID].Priority {
			chosen = t
		}
	}
	if chosen.TaskID == "" {
		return nil, p.ErrNotFound
	}
	chosen.State = p.TaskDispatched
	chosen.AssignedWorkerID = r.WorkerID
	chosen.Attempt++
	chosen.LeaseGeneration++
	chosen.LeaseToken = fmt.Sprintf("%s-%d", chosen.TaskID, chosen.LeaseGeneration)
	expires := r.Now.Add(r.LeaseTTL)
	chosen.StartedAt = &r.Now
	chosen.LeaseExpiresAt = &expires
	m.tasks[chosen.TaskID] = chosen
	return &chosen, nil
}
func (m *memoryStore) fenced(id string, g int64, token string) (p.Task, error) {
	t := m.tasks[id]
	if !active(t) || t.LeaseGeneration != g || t.LeaseToken != token || !m.clock.Now().Before(*t.LeaseExpiresAt) {
		return t, p.ErrStaleLease
	}
	return t, nil
}
func (m *memoryStore) RenewTaskLease(_ context.Context, id string, g int64, token string, ttl time.Duration, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.fenced(id, g, token)
	if err != nil {
		return err
	}
	until := m.clock.Now().Add(ttl)
	t.State = p.TaskRunning
	t.LeaseExpiresAt = &until
	t.Checkpoint = b
	m.tasks[id] = t
	return nil
}
func (m *memoryStore) FailTaskAndRecordStrike(_ context.Context, id string, g int64, token string, f p.TaskFailure) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.fenced(id, g, token)
	if err != nil {
		return false, err
	}
	m.failures = append(m.failures, f)
	t.State = p.TaskQueued
	t.AssignedWorkerID = ""
	t.ErrorClass = f.ErrorClass
	m.tasks[id] = t
	return false, nil
}
func (m *memoryStore) RequeueExpiredLeases(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, t := range m.tasks {
		if active(t) && !now.Before(*t.LeaseExpiresAt) {
			t.State = p.TaskQueued
			t.AssignedWorkerID = ""
			m.tasks[id] = t
			n++
		}
	}
	return n, nil
}
func (m *memoryStore) CompleteTask(_ context.Context, id string, g int64, token string, r p.TaskCompletion) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.fenced(id, g, token)
	if err != nil {
		return false, err
	}
	if t.Kind == p.TaskRenderSampleRange {
		if len(r.Contributions) != 1 {
			return false, p.ErrInvalidRequest
		}
		c := r.Contributions[0]
		if c.TaskID != id || c.LeaseGeneration != g || c.WorkerID != t.AssignedWorkerID {
			return false, p.ErrStaleLease
		}
		for _, v := range m.ledger[c.JobID] {
			if v.SampleStart == c.SampleStart {
				return false, p.ErrConflict
			}
		}
		m.ledger[c.JobID] = append(m.ledger[c.JobID], c)
	}
	t.State = p.TaskCompleted
	t.PeakVRAMMB = r.PeakVRAMMB
	t.DurationMS = r.DurationMS
	t.OutputBlobSHA256 = r.OutputBlobSHA256
	m.tasks[id] = t
	for key, other := range m.tasks {
		if key != id && unit(t) == unit(other) && (active(other) || other.State == p.TaskQueued) {
			other.State, other.AssignedWorkerID = p.TaskCanceled, ""
			m.tasks[key] = other
		}
	}
	return false, nil
}
func (m *memoryStore) ListSampleContributions(_ context.Context, id string, _ int) ([]p.SampleContribution, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ledger[id]), nil
}
func (m *memoryStore) InsertArtifact(_ context.Context, a p.Artifact) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.artifacts[a.JobID] = append(m.artifacts[a.JobID], a)
	return nil
}
func (m *memoryStore) ListArtifacts(_ context.Context, id string) ([]p.Artifact, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.artifacts[id]), nil
}
func (m *memoryStore) CancelJobAndTasks(_ context.Context, id string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	j.State = p.JobCanceled
	m.jobs[id] = j
	var workers []string
	for k, t := range m.tasks {
		if t.JobID == id && t.State != p.TaskCompleted {
			if active(t) {
				workers = append(workers, t.AssignedWorkerID)
			}
			t.State = p.TaskCanceled
			m.tasks[k] = t
		}
	}
	return workers, nil
}
func (m *memoryStore) ReleasePins(_ context.Context, kind, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kind != "job" {
		return p.ErrInvalidRequest
	}
	delete(m.pins, id)
	return nil
}
