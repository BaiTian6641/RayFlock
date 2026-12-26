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
