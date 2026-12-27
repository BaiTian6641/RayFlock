// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

type delayedWarmClose struct {
	*eventHandle
	closing chan struct{}
	release chan struct{}
}

func (h *delayedWarmClose) Close() error {
	close(h.closing)
	<-h.release
	return h.eventHandle.Close()
}

func TestWarmReplacementJoinsOldPumpBeforeNewSession(t *testing.T) {
	f := newSceneFixture(t)
	ex := &testExecutor{MockBlenderExecutor: NewMockBlenderExecutor(MockExecutorConfig{})}
	newHandle := func() *eventHandle {
		return &eventHandle{events: make(chan protocol.SessionEvent, 4), frames: make(chan []byte, 4)}
	}
	old := &delayedWarmClose{newHandle(), make(chan struct{}), make(chan struct{})}
	next := newHandle()
	starts := make(chan protocol.WarmSessionStartSpec, 4)
	ex.warm = func(_ context.Context, s protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
		starts <- s
		if s.Session.SessionID == "old" {
			return old, nil
		}
		return next, nil
	}
	link := connectTestAgent(t, ex, f.serveBlob)
	session := func(id string) *protocol.WarmSession {
		return &protocol.WarmSession{SessionID: id, Epoch: 1, ManifestHash: f.hash}
	}
	send := func(id, codec string) {
		link.agent.handleServerMessage(t.Context(), protocol.WorkerServerMsg{Type: "start_session", Session: session(id), SessionCodec: codec})
	}
	event := func(id, kind string, state protocol.SessionState) {
		t.Helper()
		ev := link.next(t, "session_event").SessionEvent
		if ev.SessionID != id || ev.Type != kind || ev.State != state {
			t.Fatalf("expected %s %s, got %+v", id, kind, ev)
		}
	}
	frame := func(id string) []byte {
		raw, err := protocol.EncodeBinaryFrame(protocol.BinaryFrameHeader{Codec: protocol.FrameCodecRGBA16FZstd, Epoch: 1, Rev: 1, Width: 1, Height: 1}, []byte(id))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	send("old", "RGBA16F_ZSTD")
	awaitValue(t, starts)
	event("old", "state_changed", protocol.SessionWarm)
	old.frames <- frame("old")
	link.next(t, "frame:old")
	next.frames <- frame("new")
	returned := make(chan struct{})
	go func() { defer close(returned); send("new", " rgba16f_zstd ") }()
	awaitValue(t, old.closing)
	old.frames <- frame("late-old")
	select {
	case <-returned:
		t.Error("replacement returned before old handle closed")
	default:
	}
	if len(starts) > 0 {
		t.Error("new process started while old process still running")
	}
	close(old.release)
	awaitValue(t, returned)
	event("old", "closed", protocol.SessionClosed)
	if spec := awaitValue(t, starts); spec.Session.SessionID != "new" || spec.Codec != "RGBA16F_ZSTD" {
		t.Fatalf("bad negotiated spec %+v", spec)
	}
	event("new", "state_changed", protocol.SessionWarm)
	link.next(t, "frame:new")
	link.agent.stopWarmSession(session("new"))
	event("new", "closed", protocol.SessionClosed)
}

func TestWarmTerminalFailuresAndResync(t *testing.T) {
	f := newSceneFixture(t)
	ex := &testExecutor{MockBlenderExecutor: NewMockBlenderExecutor(MockExecutorConfig{})}
	handles := make(chan *eventHandle, 4)
	ex.warm = func(_ context.Context, s protocol.WarmSessionStartSpec) (contracts.WarmSessionHandle, error) {
		if s.Session.SessionID == "failure" {
			return nil, errors.New("startup failed")
		}
		if s.Session.SessionID != "live" || s.Codec != "PNG_SDR8" {
			t.Errorf("unexpected warm launch: %+v", s)
		}
		h := &eventHandle{events: make(chan protocol.SessionEvent, 2), frames: make(chan []byte)}
		handles <- h
		return h, nil
	}
	link := connectTestAgent(t, ex, f.serveBlob)
	send := func(kind, id, codec string, epoch uint64) {
		link.agent.handleServerMessage(t.Context(), protocol.WorkerServerMsg{
			Type: kind, SessionCodec: codec, Session: &protocol.WarmSession{SessionID: id, Epoch: epoch, ManifestHash: f.hash},
		})
	}
	closed := func(id, detail string) {
		t.Helper()
		ev := link.next(t, "session_event").SessionEvent
		if ev.SessionID != id || ev.Type != "closed" || ev.State != protocol.SessionClosed || !strings.Contains(ev.Message, detail) {
			t.Fatalf("expected terminal event for %s: %+v", id, ev)
		}
	}
	send("start_session", "bad", "UNKNOWN", 1)
	closed("bad", "unsupported RFVF codec")
	send("start_session", "failure", "WEBP_SDR8", 1)
	closed("failure", "startup failed")
	send("start_session", "live", "PNG_SDR8", 1)
	if ev := link.next(t, "session_event").SessionEvent; ev.State != protocol.SessionWarm {
		t.Fatal(ev)
	}
	first := awaitValue(t, handles)
	send("session_resync", "live", "", 2)
	for _, want := range []string{"resync_started", "resync_done"} {
		ev := link.next(t, "session_event").SessionEvent
		if ev.Epoch != 2 || ev.Type != want || !first.closed.Load() {
			t.Fatalf("resync got %+v", ev)
		}
	}
	crashed := awaitValue(t, handles)
	crashed.closed.Store(true)
	close(crashed.events)
	close(crashed.frames)
	closed("live", "unexpectedly")
}

func TestSameRevisionTilesReachWarmSubprocess(t *testing.T) {
	reader, writer := net.Pipe()
	defer func() { _ = reader.Close() }()
	defer func() { _ = writer.Close() }()
	if err := reader.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	h := &subprocessWarmSessionHandle{stdin: writer}
	s := &activeWarmSession{session: protocol.WarmSession{SessionID: "tiled", Epoch: 1}, wake: make(chan struct{}, 1), ready: true}
	a := &WorkerAgent{activeSession: s}
	done := make(chan error, 1)
	go func() { done <- a.writeSessionCommands(t.Context(), s, h) }()
	dec := json.NewDecoder(reader)
	for i := range 2 {
		tile := protocol.TileRegion{TileID: i, TotalTiles: 2, X: i * 16, Width: 16, Height: 16, CanvasW: 32, CanvasH: 16, WorkerSlot: 1}
		diff := protocol.SessionDiff{SessionID: "tiled", Epoch: 1, Rev: 7, Class: protocol.DiffHot, Tile: &tile}
		a.handleServerMessage(t.Context(), protocol.WorkerServerMsg{Type: "session_diff", Diff: &diff})
		var cmd struct {
			Cmd  string
			Diff protocol.SessionDiff
		}
		if err := dec.Decode(&cmd); err != nil || cmd.Cmd != "apply_diff" || cmd.Diff.Rev != 7 || cmd.Diff.Tile == nil || *cmd.Diff.Tile != tile {
			t.Fatalf("command %d: %+v %v", i, cmd, err)
		}
	}
	a.stopWarmSession(&s.session)
	if err := awaitValue(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestLengthPrefixedTileFrame(t *testing.T) {
	raw, err := protocol.EncodeTileFrame(protocol.TileFrameHeader{
		BinaryFrameHeader: protocol.BinaryFrameHeader{Codec: 1, Epoch: 2, Rev: 7, Width: 4, Height: 4},
		TileID:            1, TotalTiles: 2, TileX: 4, CanvasW: 8, CanvasH: 4,
	}, []byte("pixels"))
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := WriteLengthPrefixedRFVF(&wire, raw); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadLengthPrefixedRFVF(&wire); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("frame %x: %v", got, err)
	}
}
