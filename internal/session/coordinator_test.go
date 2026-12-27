// SPDX-License-Identifier: Apache-2.0
package session

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

// Session mutations are serialized by the coordinator.
type store struct {
	contracts.Store
	sessions map[string]p.WarmSession
	pins     map[string][]string
	workers  []p.WorkerRecord
}

func (m *store) ListWorkers(context.Context, p.WorkerFilter) ([]p.WorkerRecord, error) {
	return slices.Clone(m.workers), nil
}
func (m *store) CreateSessionWithPins(_ context.Context, s p.WarmSession, hashes []string) error {
	if _, ok := m.sessions[s.SessionID]; ok {
		return p.ErrConflict
	}
	m.sessions[s.SessionID] = s
	m.pins[s.SessionID] = hashes
	return nil
}
func (m *store) GetSession(_ context.Context, id string) (p.WarmSession, error) {
	s, ok := m.sessions[id]
	if !ok {
		return s, p.ErrNotFound
	}
	return s, nil
}
func (m *store) UpdateSessionState(_ context.Context, id string, b p.SessionPatch) error {
	s := m.sessions[id]
	if b.State != nil {
		s.State = *b.State
	}
	if b.ManifestHash != nil {
		s.ManifestHash = *b.ManifestHash
	}
	if b.Epoch != nil {
		s.Epoch = *b.Epoch
	}
	if b.LatestRev != nil {
		s.LatestRev = *b.LatestRev
	}
	if b.AppliedRev != nil {
		s.AppliedRev = *b.AppliedRev
	}
	if b.CompletedRev != nil {
		s.CompletedRev = *b.CompletedRev
	}
	if b.LeaseExpiresAt != nil {
		s.LeaseExpiresAt = *b.LeaseExpiresAt
	}
	m.sessions[id] = s
	return nil
}
func (m *store) ListActiveSessions(context.Context) ([]p.WarmSession, error) {
	var active []p.WarmSession
	for _, s := range m.sessions {
		if s.State != p.SessionClosed && s.State != p.SessionExpired {
			active = append(active, s)
		}
	}
	return active, nil
}
func (m *store) ExpireStaleSessions(ctx context.Context, now time.Time) ([]p.WarmSession, error) {
	var expired []p.WarmSession
	active, _ := m.ListActiveSessions(ctx)
	for _, s := range active {
		if !s.LeaseExpiresAt.After(now) {
			s.State = p.SessionExpired
			m.sessions[s.SessionID] = s
			expired = append(expired, s)
		}
	}
	return expired, nil
}
func (m *store) ReleasePins(_ context.Context, kind, id string) error {
	if kind != "session" {
		return p.ErrInvalidRequest
	}
	delete(m.pins, id)
	return nil
}

func sha(v string) string { return testutil.SHA256Hex([]byte(v)) }
func request() p.CreateSessionRequest {
	return p.CreateSessionRequest{Name: "lookdev", BlenderVersion: "5.3.1", Engine: p.EngineCycles, ManifestHash: sha("project"),
		CASHashes: []string{sha("scene"), sha("project")}, ResolutionX: 1200, ResolutionY: 720}
}
func worker(id string, rate float64) p.WorkerRecord {
	return p.WorkerRecord{WorkerID: id, Status: p.WorkerReady, VerifiedCaps: p.VerifiedCapabilities{CyclesVerified: true},
		BlenderRuntimes: []p.BlenderRuntimeInfo{{Version: "5.3.1"}}, ThroughputEMA: map[string]float64{"CYCLES": rate}}
}
func setup(opts ...Option) (*Coordinator, *store, chan p.WorkerServerMsg) {
	m := &store{sessions: map[string]p.WarmSession{}, pins: map[string][]string{}, workers: []p.WorkerRecord{worker("w", 10)}}
	out := make(chan p.WorkerServerMsg, 256)
	return New(m, func(id string, msg p.WorkerServerMsg) error {
		if id != msg.Session.AssignedWorkerID {
			return p.ErrForbidden
		}
		select {
		case out <- msg:
			return nil
		default:
			return p.ErrConflict
		}
	}, opts...), m, out
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatal("unexpected closed channel")
		}
		return v
	case <-time.After(time.Second):
		t.Fatal("timed out")
	}
	var zero T
	return zero
}
func create(t *testing.T, c *Coordinator, ch <-chan p.WorkerServerMsg) string {
	t.Helper()
	s, err := c.CreateSession(t.Context(), request(), "me")
	must(t, err)
	msg := receive(t, ch)
	if msg.Type != "start_session" || msg.Session.SessionID != s.SessionID || *msg.Diff.ResolutionY != 720 {
		t.Fatal(msg)
	}
	return s.SessionID
}
func warm(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	must(t, c.HandleWorkerEvent(t.Context(), "w", p.SessionEvent{Type: "state_changed", SessionID: id, Epoch: 1, State: p.SessionWarm}))
}
func camera(rev uint64) p.SessionDiff {
	return p.SessionDiff{Epoch: 1, Rev: rev, Class: p.DiffHot, Camera: &p.CameraPatch{LensMM: float64(rev), SensorWidth: 72, FollowView3D: true}}
}
func frame(t *testing.T, epoch uint32, rev uint64, b byte) []byte {
	t.Helper()
	raw, err := p.EncodeBinaryFrame(p.BinaryFrameHeader{Epoch: epoch, Rev: rev, Codec: p.FrameCodecWebPSDR8, Flags: p.FrameFlagFinal}, []byte{b})
	must(t, err)
	return raw
}

func TestSessionSelectionAndLease(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Time{})
	c, m, ch := setup(WithClock(clock.Now), WithLeaseTTL(10*time.Second))
	paused := worker("paused", 999)
	paused.LocalOverrideMode = "drain"
	occupied := worker("occupied", 999)
	occupied.ActiveSessionID = "other"
	m.workers = append(m.workers, worker("best", 100), paused, occupied)
	id := create(t, c, ch)
	if m.sessions[id].AssignedWorkerID != "best" || !slices.Equal(m.pins[id], []string{sha("project"), sha("scene")}) {
		t.Fatal(m.sessions, m.pins)
	}
	clock.Advance(5 * time.Second)
	until, err := c.RenewLease(ctx, id)
	must(t, err)
	if !until.Equal(clock.Now().Add(10 * time.Second)) {
		t.Fatal(until)
	}
	second := create(t, c, ch)
	if m.sessions[second].AssignedWorkerID != "w" {
		t.Fatal("double booked")
	}
	if _, err := c.CreateSession(ctx, request(), "me"); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	must(t, c.CloseSession(ctx, second, "done"))
	if receive(t, ch).Type != "stop_session" || len(m.pins) != 1 {
		t.Fatal("leaked session")
	}
	frames, ctrl, unsub, err := c.SubscribeFrames(ctx, id)
	must(t, err)
	defer unsub()
	clock.Advance(10 * time.Second)
	if _, err := c.RenewLease(ctx, id); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal(err)
	}
	if err = c.ApplyDiff(ctx, id, camera(1)); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal(err)
	}
	expired, err := c.ExpireStaleSessions(ctx)
	must(t, err)
	if len(expired) != 1 || len(m.pins) != 0 || receive(t, ch).Type != "stop_session" || receive(t, ctrl).State != p.SessionExpired {
		t.Fatal(expired)
	}
	if _, ok := <-frames; ok {
		t.Fatal("subscription survived expiry")
	}
}

func TestPreferredWorkerAndFailedStart(t *testing.T) {
	c, m, ch := setup()
	m.workers = append(m.workers, worker("slower", 1))
	r := request()
	r.PreferredWorker = "slower"
	s, err := c.CreateSession(t.Context(), r, "artist")
	must(t, err)
	if receive(t, ch).Session.AssignedWorkerID != "slower" {
		t.Fatal(s)
	}
	c.push = func(string, p.WorkerServerMsg) error { return p.ErrNotFound }
	if _, err = c.CreateSession(t.Context(), r, "artist"); !errors.Is(err, p.ErrNotFound) || len(m.pins) != 1 {
		t.Fatal(err, m.pins)
	}
}

func TestDiffAllowlistAndRevisionFence(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup(WithCoalesceWindow(0))
	id := create(t, c, ch)
	makeInput := func(v any) p.ShaderInputPatch {
		return p.ShaderInputPatch{MaterialName: "Mat", NodeName: "RGB", InputName: "Color", Value: v}
	}
	negative := -1
	var invalid = []p.SessionDiff{
		{}, {Epoch: 1, Rev: 1, Class: p.DiffHot},
		{Epoch: 1, Rev: 1, Class: "PYTHON", Camera: &p.CameraPatch{LensMM: 30}},
		{Epoch: 1, Rev: 1, Class: p.DiffResync, ManifestHash: sha("bad")},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, World: &p.WorldPatch{}},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, Camera: &p.CameraPatch{LensMM: math.NaN()}},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, Lights: []p.LightPatch{{Name: "Sun"}}},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, Objects: []p.ObjectTransformPatch{{Name: "Cube"}}},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, Samples: &negative},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, ShaderInputs: []p.ShaderInputPatch{makeInput("exec('bad')")}},
		{Epoch: 1, Rev: 1, Class: p.DiffWarm, ShaderInputs: []p.ShaderInputPatch{makeInput("//cas/../../private")}},
		{Epoch: 1, Rev: 1, Class: p.DiffWarm, ShaderInputs: []p.ShaderInputPatch{makeInput(map[string]any{"python": "bad"})}},
		{Epoch: 1, Rev: 1, Class: p.DiffHot, ShaderInputs: []p.ShaderInputPatch{makeInput([]any{1.0, 2.0, "bad"})}},
	}
	for i, d := range invalid {
		if err := c.ApplyDiff(ctx, id, d); !errors.Is(err, p.ErrInvalidRequest) {
			t.Errorf("invalid diff %d accepted: %v", i, err)
		}
	}
	if len(ch) != 0 || m.sessions[id].LatestRev != 0 {
		t.Fatal("invalid diff had effects")
	}
	must(t, c.ApplyDiff(ctx, id, camera(3)))
	if receive(t, ch).Diff.Rev != 3 {
		t.Fatal("missing hot diff")
	}
	for _, rev := range []uint64{2, 3} {
		if err := c.ApplyDiff(ctx, id, camera(rev)); !errors.Is(err, p.ErrConflict) {
			t.Fatal(err)
		}
	}
	d := camera(4)
	d.Epoch = 2
	if err := c.ApplyDiff(ctx, id, d); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	d.Epoch = 1
	d.Class = p.DiffWarm
	d.Frame = &negative
	d.ShaderInputs = []p.ShaderInputPatch{makeInput("//cas/tex/a.png")}
	must(t, c.ApplyDiff(ctx, id, d))
	cancel := receive(t, ch)
	if cancel.Type != "cancel_task" || cancel.Session.LatestRev != 3 || cancel.CancelTaskID != id {
		t.Fatal(cancel)
	}
	if receive(t, ch).Diff.Rev != 4 {
		t.Fatal("missing warm diff")
	}
	ev := p.SessionEvent{SessionID: id, Epoch: 1, Rev: 4, Type: "ack_rev"}
	if err := c.HandleWorkerEvent(ctx, "wrong", ev); !errors.Is(err, p.ErrForbidden) {
		t.Fatal(err)
	}
	must(t, c.HandleWorkerEvent(ctx, "w", ev))
	if m.sessions[id].AppliedRev != 4 {
		t.Fatal("missing ACK")
	}
}

func TestFiftyRapidDiffsAndLatestFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c, m, ch := setup()
		id := create(t, c, ch)
		warm(t, c, id)
		frames, _, unsub, err := c.SubscribeFrames(ctx, id)
		must(t, err)
		defer unsub()
		slow, _, stop, err := c.SubscribeFrames(ctx, id)
		must(t, err)
		defer stop()
		for i := uint64(1); i <= 50; i++ {
			must(t, c.ApplyDiff(ctx, id, camera(i)))
			c.HandleWorkerFrame(id, frame(t, 1, i-1, 1))
			if len(frames) != 0 {
				t.Fatalf("stale rev %d queued", i-1)
			}
			c.HandleWorkerFrame(id, frame(t, 1, i, 1))
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		var last uint64
		count := 0
		for len(ch) > 0 {
			msg := <-ch
			if msg.Type != "session_diff" {
				continue
			}
			if msg.Diff.Rev <= last {
				t.Fatal("out of order")
			}
			count++
			last = msg.Diff.Rev
		}
		if count == 0 || count >= 50 || last != 50 || m.sessions[id].LatestRev != 50 {
			t.Fatal(count, last)
		}
		raw := frame(t, 1, 50, 99)
		c.HandleWorkerFrame(id, raw)
		raw[len(raw)-1] = 0
		c.HandleWorkerFrame(id, frame(t, 1, 49, 2))
		c.HandleWorkerFrame(id, frame(t, 0, 900, 2))
		c.HandleWorkerFrame(id, []byte("RFVF"))
		for _, sub := range []<-chan []byte{frames, slow} {
			f, err := p.DecodeBinaryFrame(receive(t, sub))
			must(t, err)
			if f.Header.Rev != 50 || f.Payload[0] != 99 || len(sub) != 0 {
				t.Fatal(f)
			}
		}
	})
}

func TestHotMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, ch := setup()
		id := create(t, c, ch)
		first := camera(1)
		energy := 120.0
		strength := 3.0
		hide := true
		first.Lights = []p.LightPatch{{Name: "key", Energy: &energy}}
		first.World = &p.WorldPatch{Strength: &strength}
		first.Objects = []p.ObjectTransformPatch{{Name: "A", HideRender: &hide}}
		first.ShaderInputs = []p.ShaderInputPatch{{MaterialName: "m", NodeName: "a", InputName: "in", Value: 0.5}}
		must(t, c.ApplyDiff(t.Context(), id, first))
		energy = 999
		next := camera(2)
		color := [3]float64{1, 0, 0}
		next.Lights = []p.LightPatch{{Name: "key", Color: &color}, {Name: "fill", Energy: &energy}}
		next.World = &p.WorldPatch{Color: &color}
		mat := [16]float64{1}
		next.Objects = []p.ObjectTransformPatch{{Name: "A", MatrixWorld: &mat}}
		next.ShaderInputs = []p.ShaderInputPatch{{MaterialName: "m", NodeName: "a", InputName: "in", Value: 0.8}}
		must(t, c.ApplyDiff(t.Context(), id, next))
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if len(ch) != 1 {
			t.Fatal("not coalesced")
		}
		d := receive(t, ch).Diff
		if d.Rev != 2 || d.Camera.LensMM != 2 || len(d.Lights) != 2 || *d.Lights[0].Energy != 120 || *d.Lights[0].Color != color ||
			*d.World.Strength != 3 || *d.World.Color != color || !*d.Objects[0].HideRender || d.Objects[0].MatrixWorld == nil || d.Objects[0].MatrixWorld[0] != 1 ||
			len(d.ShaderInputs) != 1 || d.ShaderInputs[0].Value != 0.8 {
			t.Fatal(d)
		}
	})
}

func TestResyncKeepsSubscribers(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup(WithCoalesceWindow(time.Hour), WithSnapshotHashes(func(context.Context, string) ([]string, error) { return []string{sha("new asset")}, nil }))
	id := create(t, c, ch)
	warm(t, c, id)
	frames, ctrl, stop, err := c.SubscribeFrames(ctx, id)
	must(t, err)
	defer stop()
	must(t, c.ApplyDiff(ctx, id, camera(1)))
	c.HandleWorkerFrame(id, frame(t, 1, 1, 10))
	if err := c.ResyncSnapshot(ctx, id, sha("new"), 1); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	must(t, c.ResyncSnapshot(ctx, id, sha("new"), 2))
	if receive(t, ch).Type != "session_resync" || receive(t, ctrl).Type != "resync_started" || len(c.pending) != 0 {
		t.Fatal("resync failed")
	}
	s := m.sessions[id]
	if s.ManifestHash != sha("new") || s.Epoch != 2 || s.LatestRev != 0 || !slices.Contains(m.pins[owner(id, 2)], sha("new asset")) || len(m.pins[id]) == 0 {
		t.Fatal(s, m.pins)
	}
	c.HandleWorkerFrame(id, frame(t, 1, 999, 10))
	if len(frames) > 0 {
		t.Fatal("old epoch received")
	}
	if c.HandleWorkerFrameFrom("w", id, frame(t, 2, 0, 11)) {
		t.Fatal("frame accepted during resync")
	}
	late := p.SessionEvent{SessionID: id, Epoch: 1, Type: "closed"}
	if err := c.HandleWorkerEvent(ctx, "w", late); !errors.Is(err, p.ErrConflict) {
		t.Fatal("previous process closed replacement epoch", err)
	}
	must(t, c.HandleWorkerEvent(ctx, "w", p.SessionEvent{SessionID: id, Epoch: 2, Type: "resync_done"}))
	c.HandleWorkerFrame(id, frame(t, 2, 0, 11))
	if receive(t, frames)[36] != 11 {
		t.Fatal("stream was torn down")
	}
	if len(m.pins[id]) != 0 || m.sessions[id].State != p.SessionWarm {
		t.Fatal("old snapshot retained")
	}
	if err := c.ApplyDiff(ctx, id, camera(2)); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	must(t, c.CloseSession(ctx, id, "closed"))
	if len(m.pins) != 0 {
		t.Fatal(m.pins)
	}
}

func TestConcurrentSubscriptions(t *testing.T) {
	ctx := t.Context()
	c, _, ch := setup()
	id := create(t, c, ch)
	warm(t, c, id)
	raw := frame(t, 1, 0, 1)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		subCtx, cancel := context.WithCancel(ctx)
		frames, _, unsub, err := c.SubscribeFrames(subCtx, id)
		must(t, err)
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				c.HandleWorkerFrame(id, raw)
			}
			cancel()
			unsub()
			unsub()
			for range frames {
			}
		})
	}
	must(t, c.CloseSession(ctx, id, "test"))
	wg.Wait()
}

type interruptedStore struct{ *store }

func (interruptedStore) UpdateSessionState(context.Context, string, p.SessionPatch) error {
	return errInterrupted
}

var errInterrupted = errors.New("interrupted session write")

func TestResyncRetry(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup()
	id := create(t, c, ch)
	c.store = interruptedStore{m}
	if err := c.ResyncSnapshot(ctx, id, sha("new"), 2); !errors.Is(err, errInterrupted) {
		t.Fatal(err)
	}
	if m.sessions[id].Epoch != 1 || len(m.pins[id]) == 0 || len(ch) > 0 {
		t.Fatal("released original snapshot after failed update")
	}
	c.store = m
	transport := c.push
	c.push = func(string, p.WorkerServerMsg) error { return p.ErrConflict }
	if err := c.ResyncSnapshot(ctx, id, sha("new"), 2); !errors.Is(err, p.ErrConflict) {
		t.Fatal(err)
	}
	c.push = transport
	must(t, c.ResyncSnapshot(ctx, id, sha("new"), 2))
	msg := receive(t, ch)
	if msg.Type != "session_resync" || msg.Session.Epoch != 2 || len(m.pins) != 2 {
		t.Fatal(msg, m.pins)
	}
	if err := c.CloseSession(ctx, owner(id, 2), ""); !errors.Is(err, p.ErrNotFound) {
		t.Fatal(err)
	}
	must(t, c.CloseSession(ctx, id, "end"))
	if len(m.pins) != 0 {
		t.Fatal(m.pins)
	}
}

func TestRetryLatestHotBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, ch := setup()
		id := create(t, c, ch)
		transport := c.push
		c.push = func(string, p.WorkerServerMsg) error { return p.ErrConflict }
		must(t, c.ApplyDiff(t.Context(), id, camera(1)))
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		c.push = transport
		must(t, c.ApplyDiff(t.Context(), id, camera(2)))
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		if len(ch) != 1 || receive(t, ch).Diff.Rev != 2 {
			t.Fatal("lost newest batch on backpressure")
		}
	})
}
