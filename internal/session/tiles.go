// SPDX-License-Identifier: Apache-2.0
package session

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type sessionWorkerReleaser interface {
	ReleaseSessionWorker(ctx context.Context, workerID, sessionID string) error
}

// The durable session owns the primary reservation. Extra leases, worker
// readiness and the current revision's queue live under Coordinator.mu.
type tileSession struct {
	session    protocol.WarmSession
	workers    map[string]*tileWorker
	scene      protocol.SessionDiff
	queue      []protocol.TileRegion
	retries    map[int]int
	retryTimer *time.Timer
	done       int
	failed     int
}

type tileWorker struct {
	info        protocol.SessionWorkerInfo
	ready       bool
	sent        bool
	active      *protocol.TileRegion
	samplesDone uint32
}

// LeasedSession can be called from the Manager push callback under Coordinator.mu.
func (c *Coordinator) LeasedSession(workerID string) string {
	id, ok := c.leased.Load(workerID)
	if !ok {
		return ""
	}
	return id.(string)
}

// SessionTiles attaches the in-memory portion of a SQLite session to a REST response.
func (c *Coordinator) SessionTiles(s *protocol.WarmSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tiled[s.SessionID]; t != nil {
		s.WorkerIDs, s.TileGrid = t.session.WorkerIDs, t.session.TileGrid
	}
}

func (c *Coordinator) startTiles(s *protocol.WarmSession, r protocol.CreateSessionRequest, team []protocol.WorkerRecord, start protocol.WorkerServerMsg) error {
	grid, err := tileGrid(r, team)
	if err != nil {
		return err
	}
	s.TileGrid = grid
	s.WorkerIDs = make([]string, 0, len(grid.Workers))
	t := &tileSession{workers: make(map[string]*tileWorker, len(team))}
	for _, w := range grid.Workers {
		s.WorkerIDs = append(s.WorkerIDs, w.WorkerID)
		t.workers[w.WorkerID] = &tileWorker{info: w}
		c.leased.Store(w.WorkerID, s.SessionID)
	}
	t.session = *s
	// Match the warm agent's default canvas when either dimension is omitted.
	t.scene.ResolutionX = new(cmp.Or(r.ResolutionX, 640))
	t.scene.ResolutionY = new(cmp.Or(r.ResolutionY, 360))
	c.tiled[s.SessionID] = t
	target := *s
	for i, worker := range s.WorkerIDs {
		target.AssignedWorkerID = worker
		if err := c.sendMessage(target, start); err != nil {
			for _, started := range s.WorkerIDs[:i] {
				target.AssignedWorkerID = started
				err = errors.Join(err, c.sendMessage(target, protocol.WorkerServerMsg{Type: "stop_session"}))
			}
			c.releaseTiles(s.SessionID)
			return err
		}
	}
	return nil
}

func (c *Coordinator) releaseTiles(id string) {
	if t := c.tiled[id]; t != nil {
		if t.retryTimer != nil {
			t.retryTimer.Stop()
			t.retryTimer = nil
		}
		for worker := range t.workers {
			c.leased.Delete(worker)
		}
		delete(c.tiled, id)
	}
}

func (c *Coordinator) queueTiles(t *tileSession, s protocol.WarmSession, d protocol.SessionDiff) error {
	if t.retryTimer != nil {
		t.retryTimer.Stop()
		t.retryTimer = nil
	}
	s.WorkerIDs, s.TileGrid = t.session.WorkerIDs, t.session.TileGrid
	t.session = s
	// Fold into fresh slices. Previously enqueued messages may still be
	// marshaled by the Manager's WebSocket writers.
	var scene protocol.SessionDiff
	merge(&scene, t.scene)
	merge(&scene, d)
	scene.Tile = nil
	t.scene = scene
	t.queue = centerOut(s.TileGrid, *scene.ResolutionX, *scene.ResolutionY)
	t.retries = make(map[int]int)
	t.done = 0
	t.failed = 0
	for _, w := range t.workers {
		w.active, w.sent, w.samplesDone = nil, false, 0
	}
	return c.dispatchTiles(t)
}

func (c *Coordinator) dispatchTiles(t *tileSession) error {
	var err error
	for _, id := range t.session.WorkerIDs {
		err = errors.Join(err, c.assignTile(t, t.workers[id]))
	}
	// If outbound queues were temporarily full and no worker took a tile, retry this revision shortly.
	if len(t.queue) > 0 && t.retryTimer == nil {
		hasActive, hasReady := false, false
		for _, w := range t.workers {
			if w.active != nil {
				hasActive = true
				break
			}
			if w.ready {
				hasReady = true
			}
		}
		if !hasActive && hasReady {
			sid, ep, rev := t.session.SessionID, t.session.Epoch, t.session.LatestRev
			t.retryTimer = time.AfterFunc(150*time.Millisecond, func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				cur := c.tiled[sid]
				if cur == nil || cur.session.Epoch != ep || cur.session.LatestRev != rev {
					return
				}
				cur.retryTimer = nil
				_ = c.dispatchTiles(cur)
			})
		}
	}
	return err
}

func (c *Coordinator) tileError(t *tileSession, worker string, ev protocol.SessionEvent) error {
	w := t.workers[worker]
	if w == nil || w.active == nil {
		c.hub.notify(ev, false)
		return nil
	}
	failed := *w.active
	w.active, w.sent, w.samplesDone = nil, false, 0
	c.hub.notify(ev, false)
	if t.retries == nil {
		t.retries = make(map[int]int)
	}
	if t.retries[failed.TileID] < 2 {
		t.retries[failed.TileID]++
		t.queue = append([]protocol.TileRegion{failed}, t.queue...)
		return c.dispatchTiles(t)
	}
	t.failed++
	if t.done+t.failed >= failed.TotalTiles {
		state := protocol.SessionWarm
		t.session.State = state
		_ = c.store.UpdateSessionState(context.Background(), t.session.SessionID, protocol.SessionPatch{State: &state})
		c.hub.notify(protocol.SessionEvent{
			Type: "state_changed", SessionID: t.session.SessionID, Epoch: t.session.Epoch, Rev: t.session.LatestRev,
			State: state, WorkerID: worker, Tile: &failed, Message: "tile retries exhausted", Timestamp: c.now(),
		}, false)
		return nil
	}
	return c.dispatchTiles(t)
}

func (c *Coordinator) assignTile(t *tileSession, w *tileWorker) error {
	if !w.ready || w.active != nil || len(t.queue) == 0 {
		return nil
	}
	s := t.session
	s.AssignedWorkerID = w.info.WorkerID
	tile := t.queue[0]
	tile.WorkerSlot = w.info.Slot
	d := protocol.SessionDiff{SessionID: s.SessionID, Epoch: s.Epoch, Rev: s.LatestRev, Class: protocol.DiffHot}
	if !w.sent {
		d = t.scene
	}
	d.Tile = &tile
	if err := c.sendMessage(s, protocol.WorkerServerMsg{Type: "session_diff", Diff: &d}); err != nil {
		return err
	}
	t.queue = t.queue[1:]
	w.active, w.sent, w.samplesDone = &tile, true, 0
	c.hub.notify(protocol.SessionEvent{Type: "tile_assigned", SessionID: s.SessionID, Epoch: s.Epoch, Rev: s.LatestRev,
		State: protocol.SessionRendering, WorkerID: w.info.WorkerID, ColorHex: w.info.ColorHex, Tile: &tile, Timestamp: c.now()}, false)
	return nil
}

func (c *Coordinator) handleTile(worker, id string, raw []byte) bool {
	h, err := protocol.DecodeTileFrameHeader(raw)
	if err != nil {
		return false
	}
	c.mu.Lock()
	t := c.tiled[id]
	if t == nil || uint64(h.Epoch) != t.session.Epoch || h.Rev != t.session.LatestRev || !c.now().Before(t.session.LeaseExpiresAt) {
		c.mu.Unlock()
		return false
	}
	w := t.workers[worker]
	if w == nil || w.active == nil {
		c.mu.Unlock()
		return false
	}
	region := h.Region()
	region.OverscanPx = t.session.TileGrid.OverscanPx
	if region != *w.active {
		c.mu.Unlock()
		return false
	}
	isFinal := (h.Flags&protocol.FrameFlagFinal) != 0 || h.SamplesTarget == 0 || h.SamplesDone >= h.SamplesTarget
	if !isFinal && h.SamplesDone <= w.samplesDone {
		c.mu.Unlock()
		return false
	}
	buf := bytes.Clone(raw)
	remainingFinals := region.TotalTiles - (t.done + t.failed)
	c.hub.mu.Lock()
	if st := c.hub.streams[id]; st != nil {
		for sub := range st.subs {
			if isFinal {
				select {
				case sub.frames <- buf:
				default:
					offer(sub.frames, buf)
				}
			} else if cap(sub.frames)-len(sub.frames) > remainingFinals {
				select {
				case sub.frames <- buf:
				default:
				}
			}
		}
	}
	c.hub.mu.Unlock()

	if !isFinal {
		w.samplesDone = h.SamplesDone
		epoch := t.session.Epoch
		colorHex := w.info.ColorHex
		c.mu.Unlock()
		c.hub.notify(protocol.SessionEvent{
			Type: "tile_progress", SessionID: id, Epoch: epoch, Rev: h.Rev,
			State: protocol.SessionRendering, WorkerID: worker, ColorHex: colorHex,
			Tile: &region, SamplesDone: h.SamplesDone, SamplesTarget: h.SamplesTarget,
			ElapsedMS: h.ElapsedMS, Timestamp: c.now(),
		}, false)
		return true
	}

	w.active = nil
	w.samplesDone = 0
	t.done++
	epoch := t.session.Epoch
	ev := protocol.SessionEvent{
		Type: "tile_completed", SessionID: id, Epoch: epoch, Rev: h.Rev,
		WorkerID: worker, ColorHex: w.info.ColorHex, Tile: &region,
		SamplesDone: h.SamplesDone, SamplesTarget: h.SamplesTarget,
		ElapsedMS: h.ElapsedMS, Timestamp: c.now(),
	}
	revFinished := t.done+t.failed >= region.TotalTiles
	allSucceeded := revFinished && t.failed == 0
	if revFinished {
		t.session.State = protocol.SessionWarm
		if allSucceeded {
			t.session.AppliedRev, t.session.CompletedRev = h.Rev, h.Rev
		}
		ev.State = protocol.SessionWarm
	}
	var dispatchErr error
	if !revFinished {
		c.hub.notify(ev, false)
		dispatchErr = c.dispatchTiles(t)
	}
	c.mu.Unlock()

	// Persist terminal state outside Coordinator.mu so SQLite writes never block other sessions.
	if revFinished {
		state := protocol.SessionWarm
		patch := protocol.SessionPatch{State: &state}
		if allSucceeded {
			rev := h.Rev
			patch.AppliedRev, patch.CompletedRev = &rev, &rev
		}
		if perr := c.store.UpdateSessionState(context.Background(), id, patch); perr != nil {
			ev.State = ""
			dispatchErr = errors.Join(dispatchErr, perr)
		}
		c.hub.notify(ev, false)
	}
	if dispatchErr != nil {
		c.hub.notify(protocol.SessionEvent{Type: "error", SessionID: id, Epoch: epoch, Rev: h.Rev,
			WorkerID: worker, Message: dispatchErr.Error(), Timestamp: c.now()}, false)
	}
	return true
}

// Keep slot numbers stable on departure: frames already in transit still
// refer to the original worker slots.
func (c *Coordinator) detachWorker(t *tileSession, id string) error {
	w := t.workers[id]
	delete(t.workers, id)
	c.leased.Delete(id)
	s := &t.session
	if rel, ok := c.store.(sessionWorkerReleaser); ok {
		_ = rel.ReleaseSessionWorker(context.Background(), id, s.SessionID)
	}
	grid := *s.TileGrid
	grid.Workers = slices.DeleteFunc(slices.Clone(grid.Workers), func(info protocol.SessionWorkerInfo) bool { return info.WorkerID == id })
	s.TileGrid = &grid
	s.WorkerIDs = slices.DeleteFunc(slices.Clone(s.WorkerIDs), func(worker string) bool { return worker == id })
	c.hub.notify(protocol.SessionEvent{Type: "worker_disconnected", SessionID: s.SessionID, Epoch: s.Epoch, Rev: s.LatestRev,
		WorkerID: id, Workers: grid.Workers, Tile: w.active, Timestamp: c.now()}, false)
	if w.active == nil {
		return nil
	}
	t.queue = append([]protocol.TileRegion{*w.active}, t.queue...)
	return c.dispatchTiles(t)
}

func (c *Coordinator) tileReady(ctx context.Context, t *tileSession, worker string, ev protocol.SessionEvent) error {
	s := &t.session
	w := t.workers[worker]
	if w.ready {
		return nil
	}
	state := protocol.SessionWarm
	if s.LatestRev > s.CompletedRev {
		state = protocol.SessionRendering
	}
	if state != s.State {
		if err := c.store.UpdateSessionState(ctx, s.SessionID, protocol.SessionPatch{State: &state}); err != nil {
			return err
		}
		s.State = state
		c.hub.track(*s)
	}
	w.ready = true
	ev.State, ev.Rev, ev.Workers = state, s.LatestRev, s.TileGrid.Workers
	c.hub.notify(ev, false)
	err := c.dispatchTiles(t)
	if ev.Type == "resync_done" && (s.Epoch > 2 || (s.Epoch == 2 && (c.resolve != nil || c.cas != nil))) {
		for _, other := range t.workers {
			if !other.ready {
				return err
			}
		}
		err = errors.Join(err, c.store.ReleasePins(ctx, "session", owner(s.SessionID, s.Epoch-1)))
	}
	return err
}
