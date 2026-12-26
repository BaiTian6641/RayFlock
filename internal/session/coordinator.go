// SPDX-License-Identifier: Apache-2.0

// Package session manages leased warm workers and their revision streams.
package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/scheduler/admission"
)

var _ contracts.SessionCoordinator = (*Coordinator)(nil)

// Push must enqueue without blocking, e.g. scheduler.Scheduler.PushWorker.
type Push func(workerID string, msg protocol.WorkerServerMsg) error

type Config struct {
	CAS contracts.BlobStore
}

type Option func(*Coordinator)

func WithConfig(cfg Config) Option { return WithCAS(cfg.CAS) }

func WithCAS(blobs contracts.BlobStore) Option {
	return func(c *Coordinator) { c.cas = blobs }
}

func WithClock(now func() time.Time) Option { return func(c *Coordinator) { c.now = now } }
func WithLeaseTTL(ttl time.Duration) Option {
	return func(c *Coordinator) {
		if ttl > 0 {
			c.ttl = ttl
		}
	}
}
func WithCoalesceWindow(window time.Duration) Option {
	return func(c *Coordinator) {
		if window >= 0 {
			c.window = window
		}
	}
}

// WithSnapshotHashes resolves assets for a replacement manifest. The frozen
// ResyncSnapshot call itself only carries the new manifest digest.
func WithSnapshotHashes(resolve func(context.Context, string) ([]string, error)) Option {
	return func(c *Coordinator) { c.resolve = resolve }
}

type Coordinator struct {
	cas         contracts.BlobStore
	store       contracts.Store
	push        Push
	now         func() time.Time
	ttl, window time.Duration
	resolve     func(context.Context, string) ([]string, error)

	mu      sync.Mutex
	pending map[string]*batch
	tiled   map[string]*tileSession
	leased  sync.Map // worker ID -> tiled session ID, also read by Manager during push
	hub     frameHub
}

func New(store contracts.Store, push Push, opts ...Option) *Coordinator {
	c := &Coordinator{store: store, push: push, now: time.Now, ttl: time.Minute, window: 16 * time.Millisecond,
		pending: make(map[string]*batch), tiled: make(map[string]*tileSession), hub: frameHub{streams: make(map[string]*stream)}}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *Coordinator) send(s protocol.WarmSession, kind string, d *protocol.SessionDiff) error {
	if t := c.tiled[s.SessionID]; t != nil {
		var err error
		for _, id := range t.session.WorkerIDs {
			s.AssignedWorkerID = id
			err = errors.Join(err, c.sendMessage(s, protocol.WorkerServerMsg{Type: kind, Diff: d}))
		}
		return err
	}
	return c.sendMessage(s, protocol.WorkerServerMsg{Type: kind, Diff: d})
}

func (c *Coordinator) sendMessage(s protocol.WarmSession, msg protocol.WorkerServerMsg) error {
	if c.push == nil {
		return protocol.ErrNotFound
	}
	msg.Session, msg.Timestamp = &s, c.now()
	if msg.Type == "cancel_task" {
		// Live cancellation uses the session ID in the existing cancel_task
		// envelope. Session.Epoch and LatestRev identify the obsolete render.
		msg.CancelTaskID = s.SessionID
	}
	return c.push(s.AssignedWorkerID, msg)
}

func (c *Coordinator) active(ctx context.Context, id string) (protocol.WarmSession, error) {
	s, err := c.store.GetSession(ctx, id)
	if err != nil {
		return s, err
	}
	if s.State == protocol.SessionClosed || s.State == protocol.SessionExpired || !c.now().Before(s.LeaseExpiresAt) {
		return s, protocol.ErrStaleLease
	}
	return s, nil
}

func pins(manifest string, assets []string) ([]string, error) {
	out := make([]string, 0, len(assets)+1)
	seen := map[string]bool{}
	for _, hash := range append([]string{manifest}, assets...) {
		if !protocol.IsValidSHA256Hex(hash) {
			return nil, protocol.ErrInvalidRequest
		}
		if !seen[hash] {
			seen[hash] = true
			out = append(out, hash)
		}
	}
	return out, nil
}

func (c *Coordinator) CreateSession(ctx context.Context, r protocol.CreateSessionRequest, actor string) (protocol.WarmSession, error) {
	codec, ok := protocol.NormalizeFrameCodecName(r.Codec)
	if !ok {
		return protocol.WarmSession{}, protocol.ErrInvalidRequest
	}
	if r.Engine == "" {
		r.Engine = protocol.EngineCycles
	}
	_, _, _, ok = admission.Version(r.BlenderVersion)
	if !ok || (r.Engine != protocol.EngineCycles && r.Engine != protocol.EngineEEVEE) ||
		r.ResolutionX < 0 || r.ResolutionY < 0 || r.ResolutionX > math.MaxUint16 || r.ResolutionY > math.MaxUint16 {
		return protocol.WarmSession{}, protocol.ErrInvalidRequest
	}
	var manifest *protocol.Manifest
	var hashes []string
	var err error
	if c.cas != nil {
		manifest, hashes, err = cas.ResolveManifest(ctx, c.cas, r.ManifestHash, nil)
	} else {
		hashes, err = pins(r.ManifestHash, r.CASHashes)
	}
	if err != nil {
		return protocol.WarmSession{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	workers, err := c.store.ListWorkers(ctx, protocol.WorkerFilter{OnlyReady: true})
	if err != nil {
		return protocol.WarmSession{}, err
	}
	active, err := c.store.ListActiveSessions(ctx)
	if err != nil {
		return protocol.WarmSession{}, err
	}
	busy := map[string]bool{}
	for _, s := range active {
		busy[s.AssignedWorkerID] = true
	}
	admission.Rank(workers, r.Engine)
	now := c.now()
	job := protocol.Job{Engine: r.Engine, BlenderVersion: r.BlenderVersion}
	// Try the preferred worker first, preserving rank among the others.
	if i := slices.IndexFunc(workers, func(w protocol.WorkerRecord) bool { return w.WorkerID == r.PreferredWorker }); i > 0 {
		preferred := workers[i]
		copy(workers[1:i+1], workers[:i])
		workers[0] = preferred
	}
	s := protocol.WarmSession{
		SessionID: rand.Text(), Name: r.Name, ManifestHash: r.ManifestHash,
		State: protocol.SessionProvisioning, BlenderVersion: r.BlenderVersion, Engine: r.Engine, Epoch: 1,
		LeaseExpiresAt: now.Add(c.ttl), CreatedBy: actor, CreatedAt: now, UpdatedAt: now,
	}
	var candidates []protocol.WorkerRecord
	for _, w := range workers {
		if busy[w.WorkerID] || c.LeasedSession(w.WorkerID) != "" || w.ActiveTasks != 0 || w.ActiveSessionID != "" || !admission.Eligible(w, job, protocol.TaskRenderFrame, now) {
			continue
		}
		candidates = append(candidates, w)
	}
	var team []protocol.WorkerRecord
	if r.Tiled {
		for len(candidates) > 0 {
			s.AssignedWorkerID = candidates[0].WorkerID
			s.WorkerIDs = make([]string, len(candidates))
			for i, w := range candidates {
				s.WorkerIDs[i] = w.WorkerID
			}
			err = c.store.CreateSessionWithPins(ctx, s, hashes)
			if err == nil {
				team = candidates
				break
			}
			if !errors.Is(err, protocol.ErrConflict) {
				return protocol.WarmSession{}, err
			}
			// Drop any worker that raced with a batch claim and retry once with remaining idle workers.
			s.AssignedWorkerID, s.WorkerIDs = "", nil
			next := candidates[:0]
			for _, w := range candidates {
				cur, gerr := c.store.GetWorker(ctx, w.WorkerID)
				if gerr == nil && cur.Status == protocol.WorkerReady && cur.ActiveTasks == 0 && cur.ActiveSessionID == "" {
					next = append(next, cur)
				}
			}
			if len(next) == len(candidates) {
				next = candidates[1:]
			}
			candidates = next
		}
	} else {
		for _, w := range candidates {
			s.AssignedWorkerID = w.WorkerID
			err = c.store.CreateSessionWithPins(ctx, s, hashes)
			if errors.Is(err, protocol.ErrConflict) {
				s.AssignedWorkerID = ""
				continue
			}
			if err != nil {
				return protocol.WarmSession{}, err
			}
			break
		}
	}
	if s.AssignedWorkerID == "" {
		return protocol.WarmSession{}, fmt.Errorf("%w: no idle compatible live worker", protocol.ErrConflict)
	}
	var settings *protocol.SessionDiff
	if r.ResolutionX > 0 || r.ResolutionY > 0 {
		settings = &protocol.SessionDiff{SessionID: s.SessionID, Epoch: s.Epoch, Class: protocol.DiffHot}
		if r.ResolutionX > 0 {
			settings.ResolutionX = &r.ResolutionX
		}
		if r.ResolutionY > 0 {
			settings.ResolutionY = &r.ResolutionY
		}
	}
	// The frozen envelope carries startup settings in Job.Spec. Keep Diff
	// populated for clients that already consume the initial HOT settings.
	job.ManifestHash = r.ManifestHash
	job.Spec = protocol.JobSpec{Manifest: manifest, CASHashes: hashes, ResolutionX: r.ResolutionX, ResolutionY: r.ResolutionY}
	start := protocol.WorkerServerMsg{Type: "start_session", SessionCodec: codec, Job: &job, Diff: settings}
	if r.Tiled {
		err = c.startTiles(&s, r, team, start)
	} else {
		err = c.sendMessage(s, start)
	}
	if err != nil {
		closed := protocol.SessionClosed
		cleanup := context.WithoutCancel(ctx)
		return protocol.WarmSession{}, errors.Join(err, c.store.UpdateSessionState(cleanup, s.SessionID, protocol.SessionPatch{State: &closed}),
			c.store.ReleasePins(cleanup, "session", s.SessionID))
	}
	c.hub.track(s)
	return s, nil
}

func (c *Coordinator) RenewLease(ctx context.Context, id string) (time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.active(ctx, id)
	if err != nil {
		return time.Time{}, err
	}
	s.LeaseExpiresAt = c.now().Add(c.ttl)
	if err = c.store.UpdateSessionState(ctx, id, protocol.SessionPatch{LeaseExpiresAt: &s.LeaseExpiresAt}); err != nil {
		return time.Time{}, err
	}
	if b := c.pending[id]; b != nil {
		b.s.LeaseExpiresAt = s.LeaseExpiresAt
	}
	if t := c.tiled[id]; t != nil {
		t.session.LeaseExpiresAt = s.LeaseExpiresAt
	}
	c.hub.track(s)
	return s.LeaseExpiresAt, nil
}

func (c *Coordinator) CloseSession(ctx context.Context, id, reason string) error {
	// Public IDs are generated by rand.Text. Epoch pin owners are internal
	// and must never be independently releasable via the close endpoint.
	if strings.Contains(id, ".") {
		return protocol.ErrNotFound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if s.State == protocol.SessionClosed || s.State == protocol.SessionExpired {
		return c.endStream(ctx, s, protocol.SessionEvent{Type: "closed", Rev: s.LatestRev, Message: reason})
	}
	// Signal stop_session BEFORE clearing the SQLite active_session_id so the
	// Manager WS drain barrier is armed with zero gap before batch claims resume.
	stopErr := c.send(s, "stop_session", nil)
	s.State = protocol.SessionClosed
	if err = c.store.UpdateSessionState(ctx, id, protocol.SessionPatch{State: &s.State}); err != nil {
		return errors.Join(stopErr, err)
	}
	return errors.Join(stopErr, c.endStream(ctx, s, protocol.SessionEvent{Type: "closed", Rev: s.LatestRev, Message: reason}))
}

func (c *Coordinator) finish(ctx context.Context, s protocol.WarmSession, reason string) error {
	err := c.send(s, "stop_session", nil)
	return errors.Join(err, c.endStream(ctx, s, protocol.SessionEvent{Type: "closed", Rev: s.LatestRev, Message: reason}))
}

// Caller holds c.mu. Publish the final event and retire the stream before
// any pending timer or replacement session can reach this worker.
func (c *Coordinator) endStream(ctx context.Context, s protocol.WarmSession, ev protocol.SessionEvent) error {
	c.discard(s.SessionID)
	c.releaseTiles(s.SessionID)
	ev.SessionID, ev.State, ev.Epoch = s.SessionID, s.State, s.Epoch
	if ev.Timestamp.IsZero() {
		ev.Timestamp = c.now()
	}
	c.hub.notify(ev, true)
	return c.release(context.WithoutCancel(ctx), s)
}

// ExpireStaleSessions is called by the Manager's maintenance loop.
func (c *Coordinator) ExpireStaleSessions(ctx context.Context) ([]protocol.WarmSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expired, err := c.store.ExpireStaleSessions(ctx, c.now())
	for _, s := range expired {
		s.State = protocol.SessionExpired
		err = errors.Join(err, c.finish(ctx, s, "lease expired"))
	}
	return expired, err
}
