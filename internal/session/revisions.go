// SPDX-License-Identifier: Apache-2.0
package session

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type batch struct {
	s     protocol.WarmSession
	diff  protocol.SessionDiff
	timer *time.Timer
}

func (c *Coordinator) discard(id string) {
	if b := c.pending[id]; b != nil {
		b.timer.Stop()
		delete(c.pending, id)
	}
}

func (c *Coordinator) flush(b *batch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := b.s.SessionID
	if c.pending[id] != b {
		return
	}
	if !c.now().Before(b.s.LeaseExpiresAt) {
		c.discard(id)
		return
	}
	if err := c.send(b.s, "session_diff", &b.diff); err != nil {
		c.hub.notify(protocol.SessionEvent{Type: "error", SessionID: id, Epoch: b.s.Epoch, Rev: b.s.LatestRev, Message: err.Error(), Timestamp: c.now()}, false)
		// Backpressure: retain the newest patch, not a backlog of old renders.
		b.timer.Reset(max(c.window, 100*time.Millisecond))
		return
	}
	delete(c.pending, id)
}

// ApplyDiff commits the revision fence immediately. Only transmission of HOT
// attributes is batched. A fixed window prevents continuous input starving the
// renderer, and a WARM change flushes preceding HOT edits in the same message.
func (c *Coordinator) ApplyDiff(ctx context.Context, id string, d protocol.SessionDiff) error {
	d, err := checkedDiff(id, d)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.active(ctx, id)
	if err != nil {
		return err
	}
	if d.Epoch != s.Epoch || d.Rev <= s.LatestRev {
		return fmt.Errorf("%w: obsolete session revision", protocol.ErrConflict)
	}
	b := c.pending[id]
	if b == nil && s.LatestRev > s.CompletedRev {
		if err = c.send(s, "cancel_task", nil); err != nil {
			return err
		}
	}
	// Edits can queue during startup. They cannot acknowledge worker readiness.
	s.LatestRev = d.Rev
	if s.State == protocol.SessionWarm {
		s.State = protocol.SessionRendering
	}
	if err = c.store.UpdateSessionState(ctx, id, protocol.SessionPatch{LatestRev: &s.LatestRev, State: &s.State}); err != nil {
		return err
	}
	c.hub.track(s)
	if t := c.tiled[id]; t != nil {
		return c.queueTiles(t, s, d)
	}
	if b == nil {
		b = &batch{}
	}
	b.s = s
	merge(&b.diff, d)
	if d.Class == protocol.DiffWarm || c.window == 0 {
		c.discard(id)
		if err = c.send(s, "session_diff", &b.diff); err == nil {
			return nil
		}
	}
	if c.pending[id] == nil {
		c.pending[id] = b
		b.timer = time.AfterFunc(max(c.window, time.Millisecond), func() { c.flush(b) })
	}
	return err
}

// The frozen Store can create session pins and release an entire owner, but
// cannot add a pin to an existing row. Use a closed, epoch-specific pin owner
// for each replacement. It never occupies a worker or appears in active
// sessions. Its deterministic ID allows cleanup even after Manager restart.
func owner(id string, epoch uint64) string {
	if epoch == 1 {
		return id
	}
	return fmt.Sprintf("%s.%d", id, epoch)
}

func (c *Coordinator) release(ctx context.Context, s protocol.WarmSession) error {
	err := c.store.ReleasePins(ctx, "session", s.SessionID)
	// Include the previous, current and possibly staged next epoch.
	for e := max(uint64(2), s.Epoch-1); e <= s.Epoch+1; e++ {
		err = errors.Join(err, c.store.ReleasePins(ctx, "session", owner(s.SessionID, e)))
	}
	return err
}

func (c *Coordinator) ResyncSnapshot(ctx context.Context, id, hash string, epoch uint64) error {
	if !protocol.IsValidSHA256Hex(hash) {
		return protocol.ErrInvalidRequest
	}
	var hashes []string
	var err error
	if c.cas != nil {
		_, hashes, err = cas.ResolveManifest(ctx, c.cas, hash, nil)
	} else {
		var assets []string
		if c.resolve != nil {
			assets, err = c.resolve(ctx, hash)
			if err != nil {
				return err
			}
		}
		hashes, err = pins(hash, assets)
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.active(ctx, id)
	if err != nil {
		return err
	}
	if s.State == protocol.SessionResyncing && s.ManifestHash == hash && epoch == s.Epoch {
		// A full outbound queue may have interrupted the previous dispatch
		// after the durable epoch transition. Re-send without a second bump.
		return c.send(s, "session_resync", nil)
	}
	if epoch == 0 {
		epoch = s.Epoch + 1
	}
	if epoch != s.Epoch+1 || epoch > math.MaxUint32 {
		return protocol.ErrConflict
	}
	snapshot := s
	snapshot.SessionID, snapshot.State = owner(id, epoch), protocol.SessionClosed
	snapshot.ManifestHash, snapshot.Epoch = hash, epoch
	snapshot.LatestRev, snapshot.AppliedRev, snapshot.CompletedRev = 0, 0, 0
	snapshot.CreatedAt, snapshot.UpdatedAt = c.now(), c.now()
	if err = c.store.CreateSessionWithPins(ctx, snapshot, hashes); err != nil {
		// A prior attempt may have staged these pins before a failed
		// state write or restart. Reuse only that exact immutable snapshot.
		prior, lookupErr := c.store.GetSession(ctx, snapshot.SessionID)
		if lookupErr != nil || prior.State != protocol.SessionClosed || prior.Epoch != epoch ||
			prior.AssignedWorkerID != s.AssignedWorkerID || prior.ManifestHash != hash {
			return err
		}
	}
	if c.pending[id] == nil && s.LatestRev > s.CompletedRev {
		if err = c.send(s, "cancel_task", nil); err != nil {
			return err
		}
	}
	s.ManifestHash, s.Epoch, s.LatestRev, s.AppliedRev, s.CompletedRev = hash, epoch, 0, 0, 0
	s.State = protocol.SessionResyncing
	patch := protocol.SessionPatch{State: &s.State, ManifestHash: &hash, Epoch: &s.Epoch,
		LatestRev: &s.LatestRev, AppliedRev: &s.AppliedRev, CompletedRev: &s.CompletedRev}
	if err = c.store.UpdateSessionState(ctx, id, patch); err != nil {
		return err
	}
	c.discard(id)
	if t := c.tiled[id]; t != nil {
		s.WorkerIDs, s.TileGrid = t.session.WorkerIDs, t.session.TileGrid
		t.session = s
		t.scene = protocol.SessionDiff{ResolutionX: t.scene.ResolutionX, ResolutionY: t.scene.ResolutionY}
		t.queue = nil
		for _, w := range t.workers {
			w.active, w.ready, w.sent = nil, false, false
		}
	}
	c.hub.track(s)
	c.hub.notify(protocol.SessionEvent{Type: "resync_started", SessionID: id, Epoch: epoch, State: s.State, Timestamp: c.now()}, false)
	err = c.send(s, "session_resync", nil)
	// Retain the prior snapshot through the swap. Without a resolver the
	// original CAS dependencies stay pinned for the lifetime of the session.
	if epoch > 3 {
		err = errors.Join(err, c.store.ReleasePins(ctx, "session", owner(id, epoch-2)))
	}
	return err
}

// HandleWorkerEvent routes the JSON control side of a live worker connection.
func (c *Coordinator) HandleWorkerEvent(ctx context.Context, worker string, ev protocol.SessionEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.store.GetSession(ctx, ev.SessionID)
	if err != nil {
		return err
	}
	t := c.tiled[s.SessionID]
	if worker == "" || (s.AssignedWorkerID != worker && (t == nil || t.workers[worker] == nil)) {
		return protocol.ErrForbidden
	}
	if s.State == protocol.SessionClosed || s.State == protocol.SessionExpired {
		return protocol.ErrStaleLease
	}
	starting := s.State == protocol.SessionProvisioning || s.State == protocol.SessionResyncing
	if t != nil {
		starting = !t.workers[worker].ready
		ev.WorkerID = worker
	}
	// Process exits can carry the launch revision even after newer edits
	// queue. For errors without a state, recognize startup failure and the
	// worker's explicit unexpected-exit diagnostic. Patch errors stay live.
	fatal := ev.State == protocol.SessionClosed || (ev.State == "" &&
		((starting && ev.Rev == 0) || ev.Message == "warm session exited unexpectedly"))
	terminal := ev.Type == "closed" || (ev.Type == "error" && fatal)
	if terminal && ev.Epoch == 0 && s.Epoch == 1 {
		ev.Epoch = s.Epoch
	}
	if ev.Epoch != s.Epoch || ev.Rev > s.LatestRev {
		return protocol.ErrConflict
	}
	if terminal {
		if t != nil && worker != s.AssignedWorkerID {
			return c.detachWorker(t, worker)
		}
		s.State = protocol.SessionClosed
		if err := c.store.UpdateSessionState(context.WithoutCancel(ctx), s.SessionID, protocol.SessionPatch{State: &s.State}); err != nil {
			return err
		}
		if t != nil {
			for _, id := range t.session.WorkerIDs[1:] {
				target := s
				target.AssignedWorkerID = id
				err = errors.Join(err, c.sendMessage(target, protocol.WorkerServerMsg{Type: "stop_session"}))
			}
		}
		return errors.Join(err, c.endStream(ctx, s, ev))
	}
	if !c.now().Before(s.LeaseExpiresAt) {
		return protocol.ErrStaleLease
	}
	ready := ev.Type == "resync_done" || (ev.Type == "state_changed" && ev.State == protocol.SessionWarm)
	if ev.Rev != s.LatestRev && (!starting || !ready) {
		return protocol.ErrConflict
	}
	if t != nil && ready {
		return c.tileReady(ctx, t, worker, ev)
	}
	patch := protocol.SessionPatch{}
	switch ev.Type {
	case "ack_rev":
		if t != nil && s.AppliedRev == ev.Rev {
			return nil
		}
		patch.AppliedRev = &ev.Rev
	case "state_changed", "resync_done":
		if ev.Type == "resync_done" {
			ev.State = protocol.SessionWarm
		}
		if ev.State != protocol.SessionWarm && ev.State != protocol.SessionRendering && ev.State != protocol.SessionResyncing {
			return protocol.ErrInvalidRequest
		}
		if starting && ev.State == protocol.SessionRendering {
			return protocol.ErrConflict
		}
		s.State = ev.State
		patch.State = &s.State
		if ev.State == protocol.SessionWarm {
			if ev.Rev < s.LatestRev {
				s.State = protocol.SessionRendering
			} else {
				patch.AppliedRev = &ev.Rev
				patch.CompletedRev = &ev.Rev
			}
		}
	case "error":
		if t != nil {
			return c.tileError(t, worker, ev)
		}
		c.hub.notify(ev, false)
		return nil
	case "resync_started":
		c.hub.notify(ev, false)
		return nil
	default:
		return protocol.ErrInvalidRequest
	}
	if err = c.store.UpdateSessionState(ctx, s.SessionID, patch); err != nil {
		return err
	}
	if patch.State != nil {
		c.hub.track(s)
	}
	c.hub.notify(ev, false)
	if ev.Type == "resync_done" && (s.Epoch > 2 || (s.Epoch == 2 && (c.resolve != nil || c.cas != nil))) {
		return c.store.ReleasePins(ctx, "session", owner(s.SessionID, s.Epoch-1))
	}
	return nil
}
