// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	p "github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestIPCTilePolling(t *testing.T) {
	ctx := t.Context()
	workers := []p.SessionWorkerInfo{
		{WorkerID: "a", Label: "M1", ColorHex: "#22c55e"},
		{WorkerID: "b", Label: "M2 Ultra", ColorHex: "#f59e0b", Slot: 1},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req p.CreateSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Tiled || req.TileCols != 2 || req.TileRows != 1 || req.OverscanPx != 16 {
			t.Errorf("start request %+v: %v", req, err)
		}
		writeJSON(w, http.StatusCreated, p.WarmSession{SessionID: "s", State: p.SessionWarm, Epoch: 1, TileGrid: &p.TileGridSpec{Cols: 2, Rows: 1, Workers: workers}})
	})
	connected := make(chan *websocket.Conn, 1)
	mux.HandleFunc("/api/v1/ws/sessions/s", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		connected <- conn
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	})
	manager := httptest.NewTestServer(t, mux)
	client := manager.Client()
	s, err := NewCompanionServer(Config{ManagerURL: manager.URL, HTTPClient: client, FrameCacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ipc := s.buildMux()
	start := httptest.NewRecorder()
	ipc.ServeHTTP(start, httptest.NewRequest("POST", "/ipc/v1/sessions/start", bytes.NewBufferString(`{"tiled":true,"tile_cols":2,"tile_rows":1,"overscan_px":16}`)))
	if start.Code != 201 {
		t.Fatal(start.Body.String())
	}
	conn := <-connected
	event := func(kind string, id int, rev uint64) {
		t.Helper()
		raw, err := json.Marshal(p.SessionEvent{SessionID: "s", Type: kind, Epoch: 1, Rev: rev, WorkerID: workers[id].WorkerID,
			ColorHex: workers[id].ColorHex, Tile: &p.TileRegion{TileID: id, TotalTiles: 2, X: id * 8, Width: 8, Height: 4, CanvasW: 16, CanvasH: 4, WorkerSlot: id}})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}
	frame := func(id int, rev uint64) {
		t.Helper()
		raw, err := p.EncodeTileFrame(p.TileFrameHeader{BinaryFrameHeader: p.BinaryFrameHeader{Epoch: 1, Rev: rev, Width: 8, Height: 4,
			Codec: p.FrameCodecPNGSDR8, Flags: p.FrameFlagFinal, ElapsedMS: 45, SamplesDone: 8, SamplesTarget: 8},
			TileID: uint16(id), TotalTiles: 2, TileX: uint16(id * 8), CanvasW: 16, CanvasH: 4, WorkerSlot: uint8(id)}, []byte{1, 2, byte(id)})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageBinary, raw); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(since string, seq uint64, active int) TilePollResponse {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			rec := httptest.NewRecorder()
			ipc.ServeHTTP(rec, httptest.NewRequest("GET", "/ipc/v1/sessions/s/tiles?since_seq="+since, nil))
			var out TilePollResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
				t.Fatal(rec.Code, rec.Body.String(), err)
			}
			if out.LatestSeq == seq && len(out.ActiveTiles) == active {
				return out
			}
			if time.Now().After(deadline) {
				t.Fatal("poll timed out", rec.Body.String())
			}
		}
	}
	event("tile_assigned", 0, 1)
	event("tile_assigned", 1, 1)
	a := poll("0", 0, 2)
	if a.SessionID != "s" || len(a.Workers) != 2 || a.ActiveTiles[1].WorkerID != "b" || a.CanvasW != 16 || a.CanvasH != 4 || a.TotalTiles != 2 {
		t.Fatal(a)
	}
	event("tile_completed", 1, 1)
	frame(1, 1)
	frame(1, 1)
	event("tile_assigned", 1, 1)
	b := poll("0", 1, 1)
	if b.CompletedTiles != 1 || len(b.Tiles) != 1 || b.Tiles[0].X != 8 || b.Tiles[0].WorkerID != "b" || b.Tiles[0].ColorHex != "#f59e0b" ||
		!bytes.Equal(b.Tiles[0].Payload, []byte{1, 2, 1}) || b.Tiles[0].ElapsedMS != 45 || b.Tiles[0].SamplesDone != 8 {
		t.Fatal(b)
	}
	frame(0, 1)
	event("tile_completed", 0, 1)
	c := poll("1", 2, 0)
	if c.CompletedTiles != 2 || len(c.Tiles) != 1 || c.Tiles[0].Seq != 2 || c.Tiles[0].WorkerID != "a" || len(poll("2", 2, 0).Tiles) != 0 {
		t.Fatal(c)
	}
	bridge := s.getSession("s")
	if _, _, err := bridge.PushDiff(p.SessionDiff{Rev: 2, Samples: new(5)}); err != nil {
		t.Fatal(err)
	}
	if cleared := poll("0", 2, 0); cleared.Rev != 2 || cleared.CompletedTiles != 0 || len(cleared.Tiles) != 0 {
		t.Fatal(cleared)
	}
	event("tile_assigned", 1, 1)
	frame(1, 1)
	frame(0, 2)
	if next := poll("2", 3, 0); next.Rev != 2 || len(next.Tiles) != 1 || next.Tiles[0].TileID != 0 || bridge.LatestFrame() != nil {
		t.Fatal(next)
	}
	bridge.acceptEvent(p.SessionEvent{Type: "resync_started", Epoch: 2, State: p.SessionResyncing})
	if next := poll("0", 3, 0); next.Epoch != 2 || next.Rev != 0 || len(next.Tiles) != 0 {
		t.Fatal(next)
	}
}
