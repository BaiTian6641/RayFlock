// SPDX-License-Identifier: Apache-2.0
package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/cas"
	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	sqlitestore "github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func TestSessionManifestPinsAndResyncReservation(t *testing.T) {
	ctx := t.Context()
	db, err := sqlitestore.Open(filepath.Join(t.TempDir(), "session.db"))
	must(t, err)
	defer func() { _ = db.Close() }()
	must(t, db.UpsertWorker(ctx, worker("w", 100)))
	blobs, err := cas.New(cas.Config{RootDir: t.TempDir()}, db)
	must(t, err)
	ch := make(chan p.WorkerServerMsg, 4)
	c := New(db, func(_ string, msg p.WorkerServerMsg) error { ch <- msg; return nil }, WithConfig(Config{CAS: blobs}))
	put := func(b []byte) string {
		h := testutil.SHA256Hex(b)
		_, err := blobs.PutStream(ctx, h, int64(len(b)), p.CodecIdentity, bytes.NewReader(b))
		must(t, err)
		return h
	}
	m, assets := testutil.SampleManifest(t)
	raw, err := json.Marshal(m)
	must(t, err)
	r := request()
	r.ManifestHash = put(raw)
	r.CASHashes = []string{sha("ignore")}
	if _, err := c.CreateSession(ctx, r, "user"); !errors.Is(err, p.ErrNotFound) {
		t.Fatal("missing assets", err)
	}
	hashes := []string{r.ManifestHash}
	for _, b := range assets {
		hashes = append(hashes, put(b))
	}
	sess, err := c.CreateSession(ctx, r, "user")
	must(t, err)
	start := receive(t, ch)
	if start.Job == nil || start.Job.Spec.Manifest == nil || !slices.Equal(start.Job.Spec.Manifest.Entries, m.Entries) {
		t.Fatal(start)
	}
	checkPins := func(want int) {
		meta, err := db.HasBlobs(ctx, hashes)
		must(t, err)
		for _, h := range hashes {
			if int(meta[h].RefPinCount) != want {
				t.Fatal("pin count", h, meta[h])
			}
		}
	}
	checkPins(1)
	must(t, c.ResyncSnapshot(ctx, sess.SessionID, r.ManifestHash, 2))
	checkPins(2)
	w, err := db.GetWorker(ctx, "w")
	must(t, err)
	if w.ActiveSessionID != sess.SessionID {
		t.Fatal("snapshot hijacked reservation", w.ActiveSessionID)
	}
	must(t, c.CloseSession(ctx, sess.SessionID, "done"))
	checkPins(0)
}

type batchRace struct {
	*store
	attempts []string
}

func (db *batchRace) CreateSessionWithPins(ctx context.Context, s p.WarmSession, hashes []string) error {
	db.attempts = append(db.attempts, s.AssignedWorkerID)
	if len(db.attempts) == 1 {
		return p.ErrConflict
	}
	return db.store.CreateSessionWithPins(ctx, s, hashes)
}

func TestSessionConflictRetryResolutionAndOwnership(t *testing.T) {
	c, m, ch := setup()
	m.workers = append(m.workers, worker("preferred", 1))
	db := &batchRace{store: m}
	c.store = db
	r := request()
	r.PreferredWorker = "preferred"
	s, err := c.CreateSession(t.Context(), r, "artist")
	must(t, err)
	if !slices.Equal(db.attempts, []string{"preferred", "w"}) || s.AssignedWorkerID != "w" {
		t.Fatal(db.attempts, s)
	}
	start := receive(t, ch)
	if start.Type != "start_session" || start.Job == nil || start.Job.Spec.ResolutionX != r.ResolutionX || start.Job.Spec.ResolutionY != r.ResolutionY ||
		start.Diff == nil || *start.Diff.ResolutionX != r.ResolutionX || *start.Diff.ResolutionY != r.ResolutionY {
		t.Fatal(start)
	}
	frames, _, unsubscribe, err := c.SubscribeFrames(t.Context(), s.SessionID)
	must(t, err)
	defer unsubscribe()
	raw := frame(t, 1, 0, 9)
	if c.HandleWorkerFrameFrom("w", s.SessionID, raw) {
		t.Fatal("frame accepted while provisioning")
	}
	warm(t, c, s.SessionID)
	for _, w := range []string{"", "preferred", "other"} {
		if c.HandleWorkerFrameFrom(w, s.SessionID, raw) || len(frames) != 0 {
			t.Fatal("accepted spoofed frame", w)
		}
	}
	invalid := bytes.Clone(raw)
	invalid[5] = 255
	if c.HandleWorkerFrameFrom("w", s.SessionID, invalid) || c.HandleWorkerFrameFrom("w", s.SessionID, frame(t, 1, 1, 2)) {
		t.Fatal("invalid codec or future revision")
	}
	if !c.HandleWorkerFrameFrom("w", s.SessionID, raw) || !bytes.Equal(receive(t, frames), raw) {
		t.Fatal("dropped owner frame")
	}
}

func TestSessionCodecNegotiation(t *testing.T) {
	ctx := t.Context()
	c, m, ch := setup()
	r := request()
	r.Codec = "HDR"
	if _, err := c.CreateSession(ctx, r, "artist"); !errors.Is(err, p.ErrInvalidRequest) ||
		len(m.sessions) != 0 || len(m.pins) != 0 || len(ch) != 0 {
		t.Fatal("invalid codec had side effects", err)
	}
	for _, tc := range []struct{ in, want string }{
		{"", "WEBP_SDR8"}, {" rgba16f_zstd ", "RGBA16F_ZSTD"}, {"rgba8_raw", "RGBA8_RAW"}, {"PNG_SDR8", "PNG_SDR8"},
	} {
		r.Codec = tc.in
		s, err := c.CreateSession(ctx, r, "artist")
		must(t, err)
		start := receive(t, ch)
		if start.Type != "start_session" || start.SessionCodec != tc.want || start.Job == nil || start.Diff == nil {
			t.Fatal(tc, start)
		}
		must(t, c.CloseSession(ctx, s.SessionID, "done"))
		if receive(t, ch).Type != "stop_session" {
			t.Fatal("missing session stop")
		}
	}
}

func TestWorkerTerminalEventsReleaseReservation(t *testing.T) {
	ctx := t.Context()
	db, err := sqlitestore.Open(filepath.Join(t.TempDir(), "terminal.db"))
	must(t, err)
	defer func() { _ = db.Close() }()
	must(t, db.UpsertWorker(ctx, worker("w", 100)))
	r := request()
	for _, hash := range r.CASHashes {
		must(t, db.RecordBlob(ctx, p.BlobMeta{SHA256: hash, Codec: p.CodecIdentity}))
	}
	ch := make(chan p.WorkerServerMsg, 8)
	c := New(db, func(_ string, msg p.WorkerServerMsg) error { ch <- msg; return nil }, WithCoalesceWindow(time.Hour))
	for _, tc := range []struct {
		name    string
		started bool
		event   p.SessionEvent
	}{
		{"startup", false, p.SessionEvent{Type: "error", State: p.SessionClosed, Message: "could not start Blender"}},
		{"startup before ready", false, p.SessionEvent{Type: "error", Message: "startup failed"}},
		{"crash with pending edit", true, p.SessionEvent{Type: "error", State: p.SessionClosed, Message: "warm session exited unexpectedly"}},
		{"unexpected exit without state", true, p.SessionEvent{Type: "error", Message: "warm session exited unexpectedly"}},
		{"closed", true, p.SessionEvent{Type: "closed", Rev: 1, Message: "worker stopped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := create(t, c, ch)
			if tc.started {
				warm(t, c, id)
			}
			frames, ctrl, stop, err := c.SubscribeFrames(ctx, id)
			must(t, err)
			defer stop()
			must(t, c.ApplyDiff(ctx, id, camera(1)))
			raw := frame(t, 1, 1, 8)
			if c.HandleWorkerFrameFrom("w", id, raw) != tc.started {
				t.Fatal("readiness mismatch")
			}
			ev := tc.event
			ev.SessionID, ev.Epoch = id, 1
			if err := c.HandleWorkerEvent(ctx, "other", ev); !errors.Is(err, p.ErrForbidden) {
				t.Fatal("accepted spoofed event", err)
			}
			if _, err := c.RenewLease(ctx, id); err != nil {
				t.Fatal("spoofed event closed the session", err)
			}
			must(t, c.HandleWorkerEvent(ctx, "w", ev))
			got := receive(t, ctrl)
			if got.Type != ev.Type || got.State != p.SessionClosed || got.Message != ev.Message || got.SessionID != id {
				t.Fatal("lost terminal event", got)
			}
			if _, ok := <-ctrl; ok {
				t.Fatal("control stream remained open")
			}
			if _, ok := <-frames; ok || c.HandleWorkerFrameFrom("w", id, raw) {
				t.Fatal("late or buffered frame delivered after shutdown")
			}
			if len(c.pending) != 0 || len(c.hub.streams) != 0 || len(ch) != 0 {
				t.Fatal("worker termination left pending work")
			}
			if _, err := c.RenewLease(ctx, id); !errors.Is(err, p.ErrStaleLease) {
				t.Fatal("renewed a dead session", err)
			}
			sess, err := db.GetSession(ctx, id)
			must(t, err)
			if sess.State != p.SessionClosed {
				t.Fatal(sess.State)
			}
			// A late heartbeat from the old worker must not restore its reservation.
			must(t, db.UpdateWorkerHeartbeat(ctx, "w", p.WorkerHeartbeat{Status: p.WorkerReady, ActiveSessionID: id}))
			w, err := db.GetWorker(ctx, "w")
			must(t, err)
			if w.ActiveSessionID != "" {
				t.Fatal("retained reservation", w.ActiveSessionID)
			}
			blobs, err := db.HasBlobs(ctx, r.CASHashes)
			must(t, err)
			for _, h := range r.CASHashes {
				if blobs[h].RefPinCount != 0 {
					t.Fatal("retained session pin", h)
				}
			}
		})
	}
}

func TestWorkerPatchErrorAndFrameBarrier(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Time{})
	c, m, ch := setup(WithClock(clock.Now), WithCoalesceWindow(0))
	first := create(t, c, ch)
	warm(t, c, first)
	old, _, stop, err := c.SubscribeFrames(ctx, first)
	must(t, err)
	defer stop()
	raw := frame(t, 1, 0, 5)
	if !c.HandleWorkerFrameFrom("w", first, raw) {
		t.Fatal("warm frame rejected")
	}
	must(t, c.CloseSession(ctx, first, "done"))
	if receive(t, ch).Type != "stop_session" {
		t.Fatal("missing stop")
	}
	if _, ok := <-old; ok {
		t.Fatal("queued frame survived close")
	}

	second := create(t, c, ch)
	frames, ctrl, unsub, err := c.SubscribeFrames(ctx, second)
	must(t, err)
	defer unsub()
	if c.HandleWorkerFrameFrom("w", first, raw) || c.HandleWorkerFrameFrom("w", second, raw) {
		t.Fatal("old frame crossed session boundary")
	}
	must(t, c.ApplyDiff(ctx, second, camera(1)))
	_, err = c.RenewLease(ctx, second)
	must(t, err)
	raw = frame(t, 1, 1, 9)
	if c.HandleWorkerFrameFrom("w", second, raw) {
		t.Fatal("early edit or renewal bypassed warm barrier")
	}
	// Worker readiness can arrive at the original launch revision.
	warm(t, c, second)
	if receive(t, ctrl).Type != "state_changed" || m.sessions[second].CompletedRev != 0 {
		t.Fatal("startup acknowledged a queued revision")
	}
	ev := p.SessionEvent{SessionID: second, Type: "error", Epoch: 1, Rev: 1, Message: "invalid light name"}
	must(t, c.HandleWorkerEvent(ctx, "w", ev))
	if receive(t, ctrl).Message != ev.Message || len(m.pins[second]) == 0 {
		t.Fatal("recoverable patch failure closed session")
	}
	until, err := c.RenewLease(ctx, second)
	must(t, err)
	if !c.HandleWorkerFrameFrom("w", second, raw) || !bytes.Equal(receive(t, frames), raw) {
		t.Fatal("live session stopped delivering frames")
	}
	clock.Set(until)
	if c.HandleWorkerFrameFrom("w", second, raw) {
		t.Fatal("expired session accepted a frame before the sweep")
	}
}
