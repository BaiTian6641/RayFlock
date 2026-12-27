// SPDX-License-Identifier: Apache-2.0
package session

import (
	"bytes"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func TestCenterOutGrid(t *testing.T) {
	r := request()
	r.Engine = p.EngineEEVEE
	for _, tc := range []struct{ n, cols, rows int }{{1, 2, 2}, {2, 3, 2}, {3, 4, 3}, {4, 4, 3}, {5, 4, 4}, {9, 5, 4}} {
		g, err := tileGrid(r, make([]p.WorkerRecord, tc.n))
		must(t, err)
		if g.Cols != tc.cols || g.Rows != tc.rows || g.OverscanPx != 32 || g.Cols*g.Rows < tc.n*2 {
			t.Fatal(tc, g)
		}
	}
	r.TileCols, r.TileRows, r.OverscanPx = 3, 3, 12
	g, err := tileGrid(r, []p.WorkerRecord{worker("a", 1)})
	must(t, err)
	tiles := centerOut(g, 101, 53)
	pixels := make([]int, 101*53)
	for i, id := range []int{4, 5, 8, 7, 6, 3, 0, 1, 2} {
		tile := tiles[i]
		if tile.TileID != id || tile.TotalTiles != 9 || tile.OverscanPx != 12 || !tile.Valid() {
			t.Fatal(i, tile)
		}
		for y := tile.Y; y < tile.Y+tile.Height; y++ {
			for x := tile.X; x < tile.X+tile.Width; x++ {
				pixels[y*101+x]++
			}
		}
	}
	if slices.ContainsFunc(pixels, func(n int) bool { return n != 1 }) {
		t.Fatal("grid has overlaps or holes")
	}
	d := p.SessionDiff{Epoch: 1, Rev: 1, Class: p.DiffHot, Tile: &tiles[0]}
	got, err := checkedDiff("s", d)
	must(t, err)
	if got.Tile == d.Tile || *got.Tile != tiles[0] {
		t.Fatal(got)
	}
	d.Tile.X = 100
	if _, err := checkedDiff("s", d); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal("accepted invalid tile", err)
	}
}

func tileFrame(t *testing.T, d *p.SessionDiff) []byte {
	t.Helper()
	r := d.Tile
	raw, err := p.EncodeTileFrame(p.TileFrameHeader{
		BinaryFrameHeader: p.BinaryFrameHeader{Codec: 1, Epoch: uint32(d.Epoch), Rev: d.Rev,
			Width: uint16(r.Width), Height: uint16(r.Height), ElapsedMS: 37},
		TileID: uint16(r.TileID), TotalTiles: uint16(r.TotalTiles), TileX: uint16(r.X), TileY: uint16(r.Y),
		CanvasW: uint16(r.CanvasW), CanvasH: uint16(r.CanvasH), WorkerSlot: uint8(r.WorkerSlot),
	}, []byte{byte(r.TileID)})
	must(t, err)
	return raw
}

func TestFourWorkerTileStealingAndPreemption(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup()
	m.workers = append(m.workers, worker("b", 9), worker("c", 8), worker("d", 7), worker("busy", 100))
	m.workers[4].ActiveTasks = 1
	for i, name := range []string{"NVIDIA RTX PRO 4000 Blackwell SFF Edition", "AMD Radeon 8060S Graphics", "Apple M2 Ultra (60-core Metal GPU)", "Apple M1"} {
		m.workers[i].GPUDevices = []p.GPUDeviceInfo{{Name: name, Enabled: true}}
		m.workers[i].VerifiedCaps.EEVEEVerified = true
	}
	r := request()
	r.Tiled, r.Engine, r.PreferredWorker = true, p.EngineEEVEE, "w"
	s, err := c.CreateSession(ctx, r, "artist")
	must(t, err)
	id := s.SessionID
	if !slices.Equal(s.WorkerIDs, []string{"w", "b", "c", "d"}) || s.AssignedWorkerID != "w" || s.TileGrid.OverscanPx != 32 {
		t.Fatal(s)
	}
	if _, err := c.CreateSession(ctx, request(), "other"); !errors.Is(err, p.ErrConflict) {
		t.Fatal("worker double-booked", err)
	}
	for i, label := range []string{"RTX PRO 4000", "Radeon 8060S", "M2 Ultra", "M1"} {
		msg := receive(t, ch)
		info := s.TileGrid.Workers[i]
		if msg.Type != "start_session" || msg.Session.AssignedWorkerID != info.WorkerID || info.Label != label || info.ColorHex != tileColors[i] || info.Slot != i {
			t.Fatal(msg, info)
		}
	}
	first := camera(1)
	first.Lights = []p.LightPatch{{Name: "Sun", Energy: new(3.0)}}
	first.World = &p.WorldPatch{Strength: new(1.0)}
	first.Denoise = new(false)
	must(t, c.ApplyDiff(ctx, id, first))
	if len(ch) != 0 {
		t.Fatal("tiles dispatched before warm")
	}
	for _, worker := range s.WorkerIDs {
		must(t, c.HandleWorkerEvent(ctx, worker, p.SessionEvent{SessionID: id, Epoch: 1, Type: "state_changed", State: p.SessionWarm}))
	}
	frames, ctrl, unsub, err := c.SubscribeFrames(ctx, id)
	must(t, err)
	defer unsub()
	if len(receive(t, ctrl).Workers) != 4 {
		t.Fatal("missing worker list")
	}
	initial := make([]*p.SessionDiff, 4)
	for i := range initial {
		d := receive(t, ch).Diff
		if d.Camera == nil || d.Tile.WorkerSlot != i || d.Tile.TotalTiles != 12 || d.Tile.OverscanPx != 32 {
			t.Fatal(d)
		}
		initial[i] = d
	}
	raw := tileFrame(t, initial[1])
	if c.HandleWorkerFrameFrom("w", id, raw) || c.HandleWorkerFrameFrom("d", id, frame(t, 1, 1, 1)) ||
		!c.HandleWorkerFrameFrom("b", id, raw) || c.HandleWorkerFrameFrom("b", id, raw) {
		t.Fatal("ownership or duplicate fence")
	}
	if !bytes.Equal(receive(t, frames), raw) {
		t.Fatal("frame changed")
	}
	completed, assigned := receive(t, ctrl), receive(t, ctrl)
	if completed.Type != "tile_completed" || completed.ElapsedMS != 37 || completed.WorkerID != "b" ||
		assigned.Type != "tile_assigned" || assigned.ColorHex != "#f59e0b" || assigned.WorkerID != "b" {
		t.Fatal(completed, assigned)
	}
	stolen := receive(t, ch).Diff
	if stolen.Rev != 1 || stolen.Camera != nil || *stolen.Tile != *assigned.Tile {
		t.Fatal(stolen)
	}
	must(t, c.ApplyDiff(ctx, id, p.SessionDiff{Epoch: 1, Rev: 2, Class: p.DiffHot, Samples: new(4), ResolutionX: new(999),
		Lights: []p.LightPatch{{Name: "Sun", Energy: new(7.0)}}, World: &p.WorldPatch{Strength: new(4.0)}}))
	if *initial[0].World.Strength != 1 || *initial[0].Lights[0].Energy != 3 {
		t.Fatal("published scene mutated")
	}
	for _, worker := range s.WorkerIDs {
		msg := receive(t, ch)
		if msg.Type != "cancel_task" || msg.CancelTaskID != id || msg.Session.LatestRev != 1 || msg.Session.AssignedWorkerID != worker {
			t.Fatal(msg)
		}
	}
	if c.HandleWorkerFrameFrom("b", id, tileFrame(t, stolen)) {
		t.Fatal("stale tile")
	}
	var active []p.WorkerServerMsg
	for i := range 4 {
		msg := receive(t, ch)
		d := msg.Diff
		if d.Rev != 2 || d.Camera.LensMM != 1 || *d.Lights[0].Energy != 7 || *d.Samples != 4 || *d.Denoise || d.Tile.CanvasW != 999 || d.Tile.WorkerSlot != i {
			t.Fatal(d)
		}
		active = append(active, msg)
	}
	must(t, c.HandleWorkerEvent(ctx, "d", p.SessionEvent{Type: "closed", SessionID: id, Epoch: 1, Rev: 2}))
	if c.LeasedSession("d") != "" || c.HandleWorkerFrameFrom("d", id, tileFrame(t, active[3].Diff)) {
		t.Fatal("disconnected worker retained lease")
	}
	if !c.HandleWorkerFrameFrom("w", id, tileFrame(t, active[0].Diff)) {
		t.Fatal("primary tile")
	}
	retry := receive(t, ch)
	if retry.Diff.Tile.TileID != active[3].Diff.Tile.TileID || retry.Diff.Tile.WorkerSlot != 0 {
		t.Fatal("tile not reclaimed", retry.Diff.Tile)
	}
	active = append(active[1:3], retry)
	for len(active) > 0 {
		var wg sync.WaitGroup
		for _, msg := range active {
			buf := tileFrame(t, msg.Diff)
			wg.Go(func() {
				if !c.HandleWorkerFrameFrom(msg.Session.AssignedWorkerID, id, buf) {
					t.Error("valid tile rejected")
				}
			})
		}
		wg.Wait()
		active = nil
		for len(ch) > 0 {
			active = append(active, receive(t, ch))
		}
	}
	if len(frames) != 12 || m.sessions[id].CompletedRev != 2 || m.sessions[id].State != p.SessionWarm {
		t.Fatal(len(frames), m.sessions[id])
	}
	seen := map[uint16]bool{}
	for range 12 {
		h, err := p.DecodeTileFrameHeader(receive(t, frames))
		must(t, err)
		if seen[h.TileID] || h.Rev != 2 {
			t.Fatal(h)
		}
		seen[h.TileID] = true
	}
	must(t, c.CloseSession(ctx, id, "done"))
	for _, worker := range s.WorkerIDs[:3] {
		if msg := receive(t, ch); msg.Type != "stop_session" || msg.Session.AssignedWorkerID != worker || c.LeasedSession(worker) != "" {
			t.Fatal(msg)
		}
	}
	if len(ch) != 0 || len(m.pins) != 0 {
		t.Fatal("leaked session")
	}
}

func TestTileExpiryAndResync(t *testing.T) {
	clock := testutil.NewFakeClock(time.Time{})
	c, m, ch := setup(WithClock(clock.Now))
	m.workers = append(m.workers, worker("b", 5))
	r := request()
	r.Tiled = true
	s, err := c.CreateSession(t.Context(), r, "artist")
	must(t, err)
	if s.TileGrid.OverscanPx != 0 {
		t.Fatal(s.TileGrid)
	}
	for range 2 {
		receive(t, ch)
	}
	must(t, c.ResyncSnapshot(t.Context(), s.SessionID, sha("new"), 2))
	for _, worker := range s.WorkerIDs {
		if msg := receive(t, ch); msg.Type != "session_resync" || msg.Session.Epoch != 2 || msg.Session.AssignedWorkerID != worker {
			t.Fatal(msg)
		}
	}
	clock.Set(s.LeaseExpiresAt)
	_, err = c.ExpireStaleSessions(t.Context())
	must(t, err)
	for _, worker := range s.WorkerIDs {
		if msg := receive(t, ch); msg.Type != "stop_session" || c.LeasedSession(worker) != "" {
			t.Fatal(msg)
		}
	}
}

func TestTileStartRollbackAndPrimaryExit(t *testing.T) {
	c, m, ch := setup()
	m.workers = append(m.workers, worker("b", 5), worker("c", 1))
	r := request()
	r.Tiled = true
	push := c.push
	c.push = func(id string, msg p.WorkerServerMsg) error {
		if id == "c" && msg.Type == "start_session" {
			return p.ErrNotFound
		}
		return push(id, msg)
	}
	if _, err := c.CreateSession(t.Context(), r, "artist"); !errors.Is(err, p.ErrNotFound) {
		t.Fatal(err)
	}
	for _, kind := range []string{"start_session", "stop_session"} {
		for _, id := range []string{"w", "b"} {
			if msg := receive(t, ch); msg.Type != kind || msg.Session.AssignedWorkerID != id {
				t.Fatal(msg)
			}
		}
	}
	c.push = push
	s, err := c.CreateSession(t.Context(), r, "artist")
	must(t, err)
	if len(s.WorkerIDs) != 3 || len(m.pins) != 1 {
		t.Fatal("incomplete rollback", s.WorkerIDs, m.pins)
	}
	for range s.WorkerIDs {
		receive(t, ch)
	}
	must(t, c.HandleWorkerEvent(t.Context(), s.AssignedWorkerID, p.SessionEvent{Type: "closed", SessionID: s.SessionID, Epoch: 1}))
	for _, id := range s.WorkerIDs[1:] {
		if msg := receive(t, ch); msg.Type != "stop_session" || msg.Session.AssignedWorkerID != id {
			t.Fatal(msg)
		}
	}
	if len(m.pins) != 0 || m.sessions[s.SessionID].State != p.SessionClosed || len(c.tiled) != 0 {
		t.Fatal("primary exit leaked the session")
	}
}

func TestProgressiveTileSampleStreaming(t *testing.T) {
	ctx := t.Context()
	c, _, ch := setup()
	r := request()
	r.Tiled = true
	s, err := c.CreateSession(ctx, r, "artist")
	must(t, err)
	id := s.SessionID
	receive(t, ch) // start_session
	must(t, c.HandleWorkerEvent(ctx, "w", p.SessionEvent{SessionID: id, Epoch: 1, Type: "state_changed", State: p.SessionWarm}))
	frames, ctrl, unsub, err := c.SubscribeFrames(ctx, id)
	must(t, err)
	defer unsub()
	receive(t, ctrl) // initial state_changed

	prog := true
	must(t, c.ApplyDiff(ctx, id, p.SessionDiff{Epoch: 1, Rev: 1, Class: p.DiffHot, Samples: new(16), Progressive: &prog}))
	d := receive(t, ch).Diff
	receive(t, ctrl) // tile_assigned

	mkTile := func(done, target uint32, final bool) []byte {
		flags := p.FrameFlagHasAlpha | p.FrameFlagDisplayReferred
		if final {
			flags |= p.FrameFlagFinal
		}
		raw, err := p.EncodeTileFrame(p.TileFrameHeader{
			BinaryFrameHeader: p.BinaryFrameHeader{
				Version: 1, Codec: p.FrameCodecPNGSDR8, Flags: flags,
				Epoch: 1, Rev: 1, SamplesDone: done, SamplesTarget: target,
				Width: uint16(d.Tile.Width), Height: uint16(d.Tile.Height), ElapsedMS: done * 10,
			},
			TileID: uint16(d.Tile.TileID), TotalTiles: uint16(d.Tile.TotalTiles),
			TileX: uint16(d.Tile.X), TileY: uint16(d.Tile.Y),
			CanvasW: uint16(d.Tile.CanvasW), CanvasH: uint16(d.Tile.CanvasH),
			WorkerSlot: uint8(d.Tile.WorkerSlot),
		}, []byte("png"))
		must(t, err)
		return raw
	}

	if !c.HandleWorkerFrameFrom("w", id, mkTile(1, 16, false)) {
		t.Fatal("step 1/16 rejected")
	}
	if c.HandleWorkerFrameFrom("w", id, mkTile(1, 16, false)) {
		t.Fatal("duplicate step 1/16 accepted")
	}
	receive(t, frames)
	if ev := receive(t, ctrl); ev.Type != "tile_progress" || ev.SamplesDone != 1 || ev.SamplesTarget != 16 {
		t.Fatalf("unexpected progress event: %+v", ev)
	}
	if len(ch) != 0 {
		t.Fatal("next tile must not be stolen before final sample")
	}
	if !c.HandleWorkerFrameFrom("w", id, mkTile(4, 16, false)) {
		t.Fatal("step 4/16 rejected")
	}
	receive(t, frames)
	if ev := receive(t, ctrl); ev.Type != "tile_progress" || ev.SamplesDone != 4 {
		t.Fatalf("unexpected progress event 4/16: %+v", ev)
	}

	if !c.HandleWorkerFrameFrom("w", id, mkTile(16, 16, true)) {
		t.Fatal("final 16/16 rejected")
	}
	receive(t, frames)
	if ev := receive(t, ctrl); ev.Type != "tile_completed" || ev.SamplesDone != 16 {
		t.Fatalf("unexpected completion event: %+v", ev)
	}
	if ev := receive(t, ctrl); ev.Type != "tile_assigned" {
		t.Fatalf("expected stolen tile_assigned, got %+v", ev)
	}
	if nextDiff := receive(t, ch).Diff; nextDiff.Tile.TileID == d.Tile.TileID {
		t.Fatal("same tile re-assigned")
	}
}

func TestTiledRetryExhaustionAndVisibilityOnlyObjectPatch(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup()
	r := request()
	r.Tiled, r.Engine = true, p.EngineCycles
	s, err := c.CreateSession(ctx, r, "artist")
	must(t, err)
	id := s.SessionID
	receive(t, ch) // start_session
	must(t, c.HandleWorkerEvent(ctx, "w", p.SessionEvent{SessionID: id, Epoch: 1, Type: "state_changed", State: p.SessionWarm}))

	// Apply visibility-only object patch (MatrixWorld nil) and verify it is preserved without zero matrix.
	d1 := p.SessionDiff{
		Epoch: 1, Rev: 1, Class: p.DiffHot,
		Objects: []p.ObjectTransformPatch{{Name: "AreaLight", HideRender: new(true)}},
	}
	must(t, c.ApplyDiff(ctx, id, d1))
	first := receive(t, ch).Diff
	if len(first.Objects) != 1 || first.Objects[0].MatrixWorld != nil || first.Objects[0].HideRender == nil || !*first.Objects[0].HideRender {
		t.Fatalf("unexpected object patch: %+v", first.Objects)
	}

	// Exhaust retries on every tile and confirm session settles back to WARM instead of stalling in RENDERING.
	cur := first
	for {
		must(t, c.HandleWorkerEvent(ctx, "w", p.SessionEvent{
			SessionID: id, Epoch: 1, Rev: 1, Type: "error", Tile: cur.Tile, Message: "simulated tile error",
		}))
		select {
		case msg := <-ch:
			cur = msg.Diff
		default:
			got := m.sessions[id]
			if got.State != p.SessionWarm {
				t.Fatalf("expected session state WARM after retry exhaustion, got %s", got.State)
			}
			return
		}
	}
}
