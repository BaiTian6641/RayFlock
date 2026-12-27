// SPDX-License-Identifier: Apache-2.0
package session

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// Frames have their own lock. A slow Store transaction or worker control
// queue must never stall the binary data path.
type frameHub struct {
	mu      sync.Mutex
	streams map[string]*stream
}

type stream struct {
	workerID   string
	tiled      bool
	ready      bool
	epoch, rev uint64
	expiry     time.Time
	subs       map[*subscription]struct{}
}

type subscription struct {
	frames chan []byte
	ctrl   chan protocol.SessionEvent
	stop   func() bool
}

func (sub *subscription) discardFrames() {
	for {
		select {
		case <-sub.frames:
		default:
			return
		}
	}
}

// Every producer holds the hub lock. A subscriber may drain the channel
// between a failed send and eviction, so both operations are nonblocking.
func offer[T any](ch chan T, v T) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- v:
	default:
	}
}

func (h *frameHub) track(s protocol.WarmSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.streams[s.SessionID]
	if st == nil {
		st = &stream{subs: make(map[*subscription]struct{}), tiled: s.TileGrid != nil}
		h.streams[s.SessionID] = st
	}
	ready := s.State == protocol.SessionWarm || s.State == protocol.SessionRendering
	if !ready || st.workerID != s.AssignedWorkerID || st.epoch != s.Epoch || st.rev != s.LatestRev {
		for sub := range st.subs {
			sub.discardFrames()
		}
	}
	st.workerID, st.ready = s.AssignedWorkerID, ready
	st.epoch, st.rev, st.expiry = s.Epoch, s.LatestRev, s.LeaseExpiresAt
}

func (h *frameHub) notify(ev protocol.SessionEvent, closeStream bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.streams[ev.SessionID]
	if st == nil {
		return
	}
	for sub := range st.subs {
		offer(sub.ctrl, ev)
		if closeStream {
			st.remove(sub)
		}
	}
	if closeStream {
		delete(h.streams, ev.SessionID)
	}
}

func (st *stream) remove(sub *subscription) {
	if _, ok := st.subs[sub]; !ok {
		return
	}
	delete(st.subs, sub)
	sub.stop()
	sub.discardFrames()
	close(sub.frames)
	close(sub.ctrl)
}

// SubscribeFrames delivers immutable, shared frame snapshots. Unsubscribe
// and context cancellation are idempotent, including during session teardown.
func (c *Coordinator) SubscribeFrames(ctx context.Context, id string) (<-chan []byte, <-chan protocol.SessionEvent, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.active(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	c.hub.track(s)
	h := &c.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.streams[id]
	frameCap, ctrlCap := 1, 8
	if t := c.tiled[id]; t != nil {
		// Reserve room for progressive sample waves plus final tiles across the grid.
		grid := t.session.TileGrid
		frameCap = max(64, grid.Cols*grid.Rows*6)
		ctrlCap = 2*frameCap + len(grid.Workers) + 16
	}
	sub := &subscription{frames: make(chan []byte, frameCap), ctrl: make(chan protocol.SessionEvent, ctrlCap)}
	if t := c.tiled[id]; t != nil {
		sub.ctrl <- protocol.SessionEvent{Type: "state_changed", SessionID: id, Epoch: s.Epoch, Rev: s.LatestRev,
			State: s.State, Workers: t.session.TileGrid.Workers, Timestamp: c.now()}
	}
	unsub := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		st.remove(sub)
	}
	sub.stop = context.AfterFunc(ctx, unsub)
	st.subs[sub] = struct{}{}
	return sub.frames, sub.ctrl, unsub, nil
}

func (c *Coordinator) HandleWorkerFrame(id string, raw []byte) {
	c.handleFrame("", id, raw)
}

// HandleWorkerFrameFrom binds a network frame to its authenticated sender.
// HandleWorkerFrame remains available to trusted, already-routed callers.
func (c *Coordinator) HandleWorkerFrameFrom(workerID, sessionID string, rawFrame []byte) bool {
	return workerID != "" && c.handleFrame(workerID, sessionID, rawFrame)
}

func (c *Coordinator) handleFrame(workerID, id string, raw []byte) bool {
	if protocol.IsTileFrame(raw) {
		return c.handleTile(workerID, id, raw)
	}
	epoch, rev, err := protocol.PeekFrameRevision(raw)
	if err != nil || len(raw) > protocol.RFVFHeaderSize+protocol.MaxFramePayloadBytes ||
		raw[5] < protocol.FrameCodecWebPSDR8 || raw[5] > protocol.FrameCodecPNGSDR8 {
		return false
	}
	h := &c.hub
	h.mu.Lock()
	st := h.streams[id]
	// Reject unsolicited future revisions as well as stale ones. Only a
	// committed diff or snapshot can move the viewport forward.
	if st == nil || st.tiled || !st.ready || (workerID != "" && st.workerID != workerID) ||
		uint64(epoch) != st.epoch || rev != st.rev || !c.now().Before(st.expiry) || len(st.subs) == 0 {
		h.mu.Unlock()
		return false
	}
	isFinal := raw[6]&protocol.FrameFlagFinal != 0
	buf := bytes.Clone(raw)
	for sub := range st.subs {
		offer(sub.frames, buf)
	}
	h.mu.Unlock()
	if isFinal {
		c.completeWholeFrame(id, uint64(epoch), rev)
	}
	return true
}

func (c *Coordinator) completeWholeFrame(id string, epoch, rev uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, err := c.store.GetSession(context.Background(), id)
	if err != nil || s.Epoch != epoch || s.LatestRev != rev || s.State != protocol.SessionRendering {
		return
	}
	state := protocol.SessionWarm
	r := rev
	if err := c.store.UpdateSessionState(context.Background(), id, protocol.SessionPatch{State: &state, AppliedRev: &r, CompletedRev: &r}); err == nil {
		s.State, s.AppliedRev, s.CompletedRev = state, rev, rev
		c.hub.track(s)
	}
}
