// SPDX-License-Identifier: Apache-2.0

// Package scheduler coordinates batch workers around the Store's durable
// lease, strike and contribution records.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

var _ contracts.Scheduler = (*Scheduler)(nil)

type Config struct {
	CAS contracts.BlobStore
}

type Option func(*Scheduler)

func WithConfig(cfg Config) Option { return WithCAS(cfg.CAS) }

func WithCAS(blobs contracts.BlobStore) Option {
	return func(s *Scheduler) { s.cas = blobs }
}

func WithClock(now func() time.Time) Option             { return func(s *Scheduler) { s.now = now } }
func WithEvents(fn func(protocol.AuditEvent)) Option    { return func(s *Scheduler) { s.events = fn } }
func WithScoutPolicy(fn func(protocol.Job) bool) Option { return func(s *Scheduler) { s.scout = fn } }
func WithWorkerBusy(fn func(workerID string) bool) Option {
	return func(s *Scheduler) { s.workerBusy = fn }
}
func WithLeaseTTL(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.ttl = d
		}
	}
}
func WithInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.interval = d
		}
	}
}

type Scheduler struct {
	cas           contracts.BlobStore
	store         contracts.Store
	auth          contracts.Authenticator
	now           func() time.Time
	interval, ttl time.Duration
	scout         func(protocol.Job) bool
	workerBusy    func(workerID string) bool
	events        func(protocol.AuditEvent)
	wake          chan struct{}

	// Serialize multi-call Store transitions, including winner selection.
	// No network writes or user callbacks run under this lock.
	mu      sync.Mutex
	strikes map[string]map[string]int
	linksMu sync.RWMutex
	links   map[string]chan<- protocol.WorkerServerMsg
}

func New(store contracts.Store, auth contracts.Authenticator, opts ...Option) *Scheduler {
	s := &Scheduler{
		store: store, auth: auth, now: time.Now, interval: time.Second, ttl: 60 * time.Second,
		links: make(map[string]chan<- protocol.WorkerServerMsg), wake: make(chan struct{}, 1),
		strikes: make(map[string]map[string]int),
		scout: func(j protocol.Job) bool {
			return j.Mode == protocol.JobModeStillClusterCycles || j.TotalFrames > 1 || j.TotalSamples >= 256 ||
				(j.Spec.ResolutionY > 0 && j.Spec.ResolutionX > (3840*2160-1)/j.Spec.ResolutionY)
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Signal wakes the background dispatch loop (e.g. after a live session finishes draining).
func (s *Scheduler) Signal() { s.signal() }

func (s *Scheduler) emit(id, kind string, payload any) {
	if s.events == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.events(protocol.AuditEvent{EntityType: "job", EntityID: id, EventType: kind, Payload: raw, CreatedAt: s.now()})
}

func (s *Scheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// PushWorker also serves as the session coordinator's transport. The Manager
// owns the outbound queues and must disconnect before closing one.
func (s *Scheduler) PushWorker(id string, msg protocol.WorkerServerMsg) error {
	s.linksMu.RLock()
	defer s.linksMu.RUnlock()
	ch := s.links[id]
	if ch == nil {
		return protocol.ErrNotFound
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = s.now()
	}
	select {
	case ch <- msg:
		return nil
	default:
		return fmt.Errorf("%w: worker %s queue full", protocol.ErrConflict, id)
	}
}

func (s *Scheduler) OnWorkerConnected(ctx context.Context, w protocol.WorkerRecord, push chan<- protocol.WorkerServerMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.store.UpsertWorker(ctx, w); err != nil {
		slog.Error("register worker", "id", w.WorkerID, "error", err)
		return
	}
	s.linksMu.Lock()
	s.links[w.WorkerID] = push
	s.linksMu.Unlock()
	s.signal()
}

// RegisterWorkerLink attaches an already-persisted worker's outbound push channel
// without rewriting the worker record (prevents racing policy sync overwrites).
func (s *Scheduler) RegisterWorkerLink(workerID string, push chan<- protocol.WorkerServerMsg) {
	s.mu.Lock()
	s.linksMu.Lock()
	s.links[workerID] = push
	s.linksMu.Unlock()
	s.mu.Unlock()
	s.signal()
}

func (s *Scheduler) OnWorkerDisconnected(ctx context.Context, id string) {
	s.disconnect(ctx, id, nil, false)
}

// OnWorkerDisconnectedConn ignores teardown from a superseded connection.
func (s *Scheduler) OnWorkerDisconnectedConn(ctx context.Context, id string, push chan<- protocol.WorkerServerMsg) {
	s.disconnect(ctx, id, push, true)
}

func (s *Scheduler) disconnect(ctx context.Context, id string, push chan<- protocol.WorkerServerMsg, fenced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linksMu.Lock()
	if current, ok := s.links[id]; fenced && (!ok || current != push) {
		s.linksMu.Unlock()
		return
	}
	delete(s.links, id)
	s.linksMu.Unlock()
	// Preserve outstanding leases for reconnect until their actual expiry.
	if err := s.store.SetWorkerPolicy(ctx, id, protocol.WorkerPolicy{Status: protocol.WorkerOffline}); err != nil {
		slog.Warn("mark disconnected worker offline", "id", id, "error", err)
	}
}

func terminal(state protocol.JobState) bool {
	return state == protocol.JobCompleted || state == protocol.JobFailed || state == protocol.JobCanceled
}

func active(t protocol.Task) bool {
	return t.State == protocol.TaskRunning || t.State == protocol.TaskDispatched
}

func (s *Scheduler) cancel(t protocol.Task) error {
	return s.PushWorker(t.AssignedWorkerID, protocol.WorkerServerMsg{Type: "cancel_task", CancelTaskID: t.TaskID})
}

func (s *Scheduler) release(ctx context.Context, t protocol.Task) error {
	_, err := s.store.FailTaskAndRecordStrike(ctx, t.TaskID, t.LeaseGeneration, t.LeaseToken,
		protocol.TaskFailure{ErrorClass: protocol.ErrClassCanceled, NoStrike: true})
	return err
}

func (s *Scheduler) PauseJob(ctx context.Context, id string, mode protocol.StopMode) error {
	if mode != protocol.StopModeGraceful && mode != protocol.StopModeImmediate {
		return protocol.ErrInvalidRequest
	}
	s.mu.Lock()
	err := s.pause(ctx, id, mode)
	s.mu.Unlock()
	if err == nil {
		s.emit(id, "job_paused", mode)
	}
	return err
}

func (s *Scheduler) pause(ctx context.Context, id string, mode protocol.StopMode) error {
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if terminal(j.State) {
		return protocol.ErrConflict
	}
	if err = s.store.UpdateJobState(ctx, id, protocol.JobPaused, protocol.JobStatePatch{}); err != nil || mode == protocol.StopModeGraceful {
		return err
	}
	tasks, err := s.store.ListTasksByJob(ctx, id)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if active(t) {
			err = errors.Join(err, s.cancel(t), s.release(ctx, t))
		}
	}
	return errors.Join(err, s.store.UpdateJobState(ctx, id, protocol.JobPaused, protocol.JobStatePatch{}))
}

func (s *Scheduler) ResumeJob(ctx context.Context, id string) error {
	s.mu.Lock()
	j, err := s.store.GetJob(ctx, id)
	if err == nil && j.State != protocol.JobPaused {
		err = protocol.ErrConflict
	}
	if err == nil {
		err = s.store.UpdateJobState(ctx, id, protocol.JobQueued, protocol.JobStatePatch{})
	}
	s.mu.Unlock()
	if err == nil {
		s.signal()
		s.emit(id, "job_resumed", protocol.JobQueued)
	}
	return err
}

func (s *Scheduler) CancelJob(ctx context.Context, id string) error {
	s.mu.Lock()
	err := s.cancelJob(ctx, id)
	s.mu.Unlock()
	if err == nil {
		s.emit(id, "job_canceled", protocol.JobCanceled)
	}
	return err
}

func (s *Scheduler) cancelJob(ctx context.Context, id string) error {
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if j.State == protocol.JobCanceled {
		return s.store.ReleasePins(ctx, "job", id)
	}
	if terminal(j.State) {
		return protocol.ErrConflict
	}
	tasks, err := s.store.ListTasksByJob(ctx, id)
	if err != nil {
		return err
	}
	workers, err := s.store.CancelJobAndTasks(ctx, id)
	if err != nil {
		return err
	}
	sent := map[string]bool{}
	for _, t := range tasks {
		if active(t) {
			err = errors.Join(err, s.cancel(t))
			sent[t.AssignedWorkerID] = true
		}
	}
	for _, w := range workers {
		if !sent[w] {
			err = errors.Join(err, s.PushWorker(w, protocol.WorkerServerMsg{Type: "cancel_task", Job: &j}))
		}
	}
	delete(s.strikes, id)
	return errors.Join(err, s.store.ReleasePins(ctx, "job", id))
}

func (s *Scheduler) RunLoop(ctx context.Context) error {
	timer := time.NewTicker(s.interval)
	defer timer.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("scheduler tick", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		case <-s.wake:
		}
	}
}
