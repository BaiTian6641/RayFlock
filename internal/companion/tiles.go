// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"cmp"
	"slices"
	"sort"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type ActiveTileInfo struct {
	TileID        int    `json:"tile_id"`
	X             int    `json:"x"`
	Y             int    `json:"y"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	CanvasW       int    `json:"canvas_w"`
	CanvasH       int    `json:"canvas_h"`
	WorkerSlot    int    `json:"worker_slot"`
	WorkerID      string `json:"worker_id"`
	ColorHex      string `json:"color_hex"`
	SamplesDone   uint32 `json:"samples_done,omitempty"`
	SamplesTarget uint32 `json:"samples_target,omitempty"`
}

type TileFrameInfo struct {
	ActiveTileInfo
	Seq           uint64 `json:"seq"`
	Codec         uint8  `json:"codec"`
	Flags         uint8  `json:"flags"`
	ElapsedMS     uint32 `json:"elapsed_ms"`
	SamplesDone   uint32 `json:"samples_done"`
	SamplesTarget uint32 `json:"samples_target"`
	Payload       []byte `json:"payload_base64"`
}

type TilePollResponse struct {
	SessionID      string                       `json:"session_id"`
	SessionState   protocol.SessionState        `json:"session_state"`
	Epoch          uint64                       `json:"epoch"`
	Rev            uint64                       `json:"rev"`
	CanvasW        int                          `json:"canvas_w"`
	CanvasH        int                          `json:"canvas_h"`
	TotalTiles     int                          `json:"total_tiles"`
	CompletedTiles int                          `json:"completed_tiles"`
	LatestSeq      uint64                       `json:"latest_seq"`
	Workers        []protocol.SessionWorkerInfo `json:"workers"`
	ActiveTiles    []ActiveTileInfo             `json:"active_tiles"`
	Tiles          []TileFrameInfo              `json:"tiles"`
}

type tileState struct {
	width, height, total int
	active               map[int]ActiveTileInfo
	completed            map[int]*cachedTile
	finalDone            map[int]bool
	lastSamples          map[int]uint32
	frames               []*cachedTile
}

type cachedTile struct {
	seq      uint64
	header   protocol.TileFrameHeader
	workerID string
	colorHex string
	payload  []byte
}

func (s *tileState) canvas(t protocol.TileRegion) bool {
	if s.total == 0 {
		s.width, s.height, s.total = t.CanvasW, t.CanvasH, t.TotalTiles
		s.active = make(map[int]ActiveTileInfo)
		s.completed = make(map[int]*cachedTile)
		s.finalDone = make(map[int]bool)
		s.lastSamples = make(map[int]uint32)
	}
	return s.width == t.CanvasW && s.height == t.CanvasH && s.total == t.TotalTiles
}

func tileInfo(t protocol.TileRegion, worker, color string) ActiveTileInfo {
	return ActiveTileInfo{TileID: t.TileID, X: t.X, Y: t.Y, Width: t.Width, Height: t.Height,
		CanvasW: t.CanvasW, CanvasH: t.CanvasH, WorkerSlot: t.WorkerSlot, WorkerID: worker, ColorHex: color}
}

// The Manager sends controls and pixels on separate channels. Either can
// arrive first, but a late assignment must never resurrect a completed tile.
func (b *SessionBridge) tileEventLocked(ev protocol.SessionEvent) {
	s, t := &b.tiles, *ev.Tile
	if !t.Valid() || !s.canvas(t) {
		return
	}
	done := s.completed[t.TileID]
	switch ev.Type {
	case "tile_assigned":
		if !s.finalDone[t.TileID] {
			s.active[t.TileID] = tileInfo(t, ev.WorkerID, ev.ColorHex)
		} else if done != nil && int(done.header.WorkerSlot) == t.WorkerSlot {
			done.workerID, done.colorHex = ev.WorkerID, ev.ColorHex
		}
	case "tile_progress":
		if !s.finalDone[t.TileID] {
			info := tileInfo(t, ev.WorkerID, ev.ColorHex)
			info.SamplesDone, info.SamplesTarget = ev.SamplesDone, ev.SamplesTarget
			s.active[t.TileID] = info
		}
	case "tile_completed":
		delete(s.active, t.TileID)
		s.finalDone[t.TileID] = true
		if done == nil {
			done = &cachedTile{}
			s.completed[t.TileID] = done
		}
		done.workerID, done.colorHex = ev.WorkerID, ev.ColorHex
	case "worker_disconnected":
		delete(s.active, t.TileID)
	}
}

func (b *SessionBridge) acceptTile(raw []byte) bool {
	h, err := protocol.DecodeTileFrameHeader(raw)
	if err != nil {
		return false
	}
	t := h.Region()
	payload := bytes.Clone(raw[protocol.RFVTHeaderSize:])
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	s := &b.tiles
	if !b.acceptRevisionLocked(uint64(h.Epoch), h.Rev) || !s.canvas(t) {
		b.droppedStale++
		return false
	}
	isFinal := (h.Flags&protocol.FrameFlagFinal) != 0 || h.SamplesTarget == 0 || h.SamplesDone >= h.SamplesTarget
	if s.finalDone[t.TileID] && s.completed[t.TileID] != nil && s.completed[t.TileID].seq != 0 {
		b.droppedStale++
		return false
	}
	if !isFinal && h.SamplesDone <= s.lastSamples[t.TileID] {
		b.droppedStale++
		return false
	}
	s.lastSamples[t.TileID] = h.SamplesDone

	workerID := s.active[t.TileID].WorkerID
	colorHex := s.active[t.TileID].ColorHex
	for _, w := range b.workers {
		if w.Slot == t.WorkerSlot {
			workerID, colorHex = w.WorkerID, w.ColorHex
			break
		}
	}
	b.tileSeq++
	frame := &cachedTile{
		seq: b.tileSeq, header: h, workerID: workerID, colorHex: colorHex, payload: payload,
	}
	// Retain only the newest wave per tile_id so memory stays bounded to TotalTiles.
	s.frames = slices.DeleteFunc(s.frames, func(prev *cachedTile) bool {
		return int(prev.header.TileID) == t.TileID
	})
	s.frames = append(s.frames, frame)
	if isFinal {
		s.finalDone[t.TileID] = true
		s.completed[t.TileID] = frame
		delete(s.active, t.TileID)
	} else {
		info := tileInfo(t, workerID, colorHex)
		info.SamplesDone, info.SamplesTarget = h.SamplesDone, h.SamplesTarget
		s.active[t.TileID] = info
	}
	return true
}

const maxTilePollPayloadBytes = 24 << 20 // ~32 MiB base64, well below Blender's 90 MiB IPC limit

// TilesSince returns one revision's telemetry and only the requested pixels.
// Sequence numbers keep increasing across revisions so clients can reuse a cursor.
func (b *SessionBridge) TilesSince(since uint64) TilePollResponse {
	b.touch()
	b.filterMu.Lock()
	defer b.filterMu.Unlock()
	s := &b.tiles
	first := sort.Search(len(s.frames), func(i int) bool { return s.frames[i].seq > since })
	out := TilePollResponse{SessionID: b.sessionID, SessionState: b.sessionState, Epoch: b.highWaterEpoch, Rev: b.highWaterRev,
		CanvasW: s.width, CanvasH: s.height, TotalTiles: s.total, CompletedTiles: len(s.finalDone), LatestSeq: b.tileSeq,
		Workers: append([]protocol.SessionWorkerInfo{}, b.workers...), ActiveTiles: make([]ActiveTileInfo, 0, len(s.active)),
		Tiles: make([]TileFrameInfo, 0, len(s.frames)-first)}
	for _, active := range s.active {
		out.ActiveTiles = append(out.ActiveTiles, active)
	}
	slices.SortFunc(out.ActiveTiles, func(a, b ActiveTileInfo) int { return cmp.Compare(a.TileID, b.TileID) })
	var sentBytes int
	for i, f := range s.frames[first:] {
		if i > 0 && sentBytes+len(f.payload) > maxTilePollPayloadBytes {
			out.LatestSeq = s.frames[first+i-1].seq
			break
		}
		h := f.header
		out.Tiles = append(out.Tiles, TileFrameInfo{
			ActiveTileInfo: tileInfo(h.Region(), f.workerID, f.colorHex), Seq: f.seq, Payload: f.payload,
			Codec: h.Codec, Flags: h.Flags, ElapsedMS: h.ElapsedMS, SamplesDone: h.SamplesDone, SamplesTarget: h.SamplesTarget,
		})
		sentBytes += len(f.payload)
	}
	return out
}
