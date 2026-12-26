// SPDX-License-Identifier: Apache-2.0
package session

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// The durable session owns the primary reservation. Extra leases, worker
// readiness and the current revision's queue live under Coordinator.mu.
type tileSession struct {
	session protocol.WarmSession
	workers map[string]*tileWorker
	scene   protocol.SessionDiff
	queue   []protocol.TileRegion
	done    int
}

type tileWorker struct {
	info   protocol.SessionWorkerInfo
	ready  bool
	sent   bool
	active *protocol.TileRegion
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
		for worker := range t.workers {
			c.leased.Delete(worker)
		}
		delete(c.tiled, id)
	}
}

func (c *Coordinator) queueTiles(t *tileSession, s protocol.WarmSession, d protocol.SessionDiff) error {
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
	t.done = 0
	for _, w := range t.workers {
		w.active, w.sent = nil, false
	}
	return c.dispatchTiles(t)
}

func (c *Coordinator) dispatchTiles(t *tileSession) error {
	var err error
	for _, id := range t.session.WorkerIDs {
		err = errors.Join(err, c.assignTile(t, t.workers[id]))
	}
	return err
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
	w.active, w.sent = &tile, true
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
	defer c.mu.Unlock()
	t := c.tiled[id]
	if t == nil || uint64(h.Epoch) != t.session.Epoch || h.Rev != t.session.LatestRev || !c.now().Before(t.session.LeaseExpiresAt) {
		return false
	}
	w := t.workers[worker]
	if w == nil || w.active == nil {
		return false
	}
	region := h.Region()
	region.OverscanPx = t.session.TileGrid.OverscanPx
	if region != *w.active {
		return false
	}
	w.active = nil
	t.done++
	buf := bytes.Clone(raw)
	c.hub.mu.Lock()
	for sub := range c.hub.streams[id].subs {
		sub.frames <- buf
	}
	c.hub.mu.Unlock()
	ev := protocol.SessionEvent{Type: "tile_completed", SessionID: id, Epoch: t.session.Epoch, Rev: h.Rev,
		WorkerID: worker, ColorHex: w.info.ColorHex, Tile: &region, ElapsedMS: h.ElapsedMS, Timestamp: c.now()}
	if t.done == region.TotalTiles {
		state := protocol.SessionWarm
		err = c.store.UpdateSessionState(context.Background(), id, protocol.SessionPatch{State: &state, AppliedRev: &h.Rev, CompletedRev: &h.Rev})
		if err == nil {
			t.session.State, t.session.AppliedRev, t.session.CompletedRev = state, h.Rev, h.Rev
			ev.State = state
		}
	}
	c.hub.notify(ev, false)
	if err == nil {
		err = c.assignTile(t, w)
	}
	if err != nil {
		c.hub.notify(protocol.SessionEvent{Type: "error", SessionID: id, Epoch: t.session.Epoch, Rev: h.Rev,
			WorkerID: worker, Message: err.Error(), Timestamp: c.now()}, false)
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
	err := c.assignTile(t, w)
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
