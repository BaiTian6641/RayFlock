// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/auth"
	"github.com/BaiTian6641/RayFlock/internal/cas"
	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func TestSubmitJobResolvesManifestFromCAS(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	must(t, err)
	defer func() { _ = db.Close() }()
	blobs, err := cas.New(cas.Config{RootDir: t.TempDir(), DisableCompression: true}, db)
	must(t, err)
	s := New(db, nil, WithConfig(Config{CAS: blobs}))
	put := func(data []byte) string {
		sha := testutil.SHA256Hex(data)
		_, err := blobs.PutStream(ctx, sha, int64(len(data)), p.CodecIdentity, bytes.NewReader(data))
		must(t, err)
		return sha
	}
	m, assets := testutil.SampleManifest(t)
	alias := m.Entries[0]
	alias.VirtualPath = "copy.blend"
	m.Entries = append(m.Entries, alias)
	raw, err := json.MarshalIndent(m, "", "  ")
	must(t, err)
	r := request()
	r.ManifestHash = put(raw)
	r.Spec.CASHashes = []string{digest("unrelated")}
	if _, err := s.SubmitJob(ctx, r, "caller"); !errors.Is(err, p.ErrNotFound) {
		t.Fatal("accepted missing assets", err)
	}
	for _, data := range assets {
		put(data)
	}
	fake := m
	fake.Entries = slices.Clone(m.Entries)
	fake.Entries[0].SHA256 = digest("forged")
	r.Spec.Manifest = &fake
	if _, err := s.SubmitJob(ctx, r, "caller"); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal("accepted forged manifest", err)
	}
	r.Spec.Manifest = nil
	j := submit(t, s, r)
	want := []string{r.ManifestHash}
	for _, entry := range m.Entries[:len(m.Entries)-1] {
		want = append(want, entry.SHA256)
	}
	got, err := db.GetJob(ctx, j.JobID)
	must(t, err)
	if got.Spec.Manifest == nil || !slices.Equal(got.Spec.Manifest.Entries, m.Entries) || !slices.Equal(got.Spec.CASHashes, want) {
		t.Fatalf("resolved job: %+v", got.Spec)
	}
	metadata, err := db.HasBlobs(ctx, want)
	must(t, err)
	for _, sha := range want {
		if metadata[sha].RefPinCount != 1 {
			t.Fatal(sha, metadata[sha])
		}
	}
	r.Spec.Manifest = &m
	submit(t, s, r)
	must(t, os.WriteFile(blobs.BlobPath(r.ManifestHash), append(raw, ' '), 0o600))
	if _, err := s.SubmitJob(ctx, r, "caller"); !errors.Is(err, p.ErrChecksumMismatch) {
		t.Fatal("missing hash check", err)
	}
	r.Spec.Manifest = nil
	for _, invalid := range []string{"{", `{"schema_version":2}`} {
		r.ManifestHash = put([]byte(invalid))
		if _, err := s.SubmitJob(ctx, r, "caller"); !errors.Is(err, p.ErrInvalidRequest) {
			t.Fatal(invalid, err)
		}
	}
}

func TestConnectionDisconnectFencedByQueue(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	w := worker("w", 8000, 10)
	old := connect(t, s, w)
	current := connect(t, s, w)
	s.OnWorkerDisconnectedConn(ctx, w.WorkerID, old)
	must(t, s.PushWorker(w.WorkerID, p.WorkerServerMsg{Type: "ping"}))
	recv(t, current, "ping")
	if len(old) != 0 || m.workers[w.WorkerID].Status != p.WorkerReady {
		t.Fatal("stale disconnect took out replacement")
	}
	s.OnWorkerDisconnectedConn(ctx, w.WorkerID, current)
	if err := s.PushWorker(w.WorkerID, p.WorkerServerMsg{}); !errors.Is(err, p.ErrNotFound) || m.workers[w.WorkerID].Status != p.WorkerOffline {
		t.Fatal(err)
	}
}

func TestNormalizeCyclesPattern(t *testing.T) {
	s, _ := setup(t)
	for _, tc := range []struct{ version, in, out string }{
		{"4.5.1", "TABULATED_SOBOL", "SOBOL_BURLEY"},
		{"5.0", "SOBOL_BURLEY", "TABULATED_SOBOL"},
		{"5.2", "BLUE_NOISE_PURE", "BLUE_NOISE"},
		{"5.3.1", "BLUE_NOISE", "BLUE_NOISE"},
	} {
		r := request()
		r.BlenderVersion, r.Spec.SamplingPattern = tc.version, tc.in
		if got := submit(t, s, r).Spec.SamplingPattern; got != tc.out {
			t.Fatal(tc, got)
		}
	}
}

func TestWorkerCancelExpiresBeforeStoreWrite(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Time{})
	// Model a message checked by the scheduler just before the deadline
	// which only obtains SQLite's write lock at the deadline.
	writeClock := testutil.NewFakeClock(clock.Now())
	db, err := store.Open(filepath.Join(t.TempDir(), "lease.db"), store.WithClock(writeClock.Now))
	must(t, err)
	defer func() { _ = db.Close() }()
	s := New(db, nil, WithClock(clock.Now))
	ch := connect(t, s, worker("w", 24000, 10))
	r := request()
	r.Spec.CASHashes = nil
	must(t, db.RecordBlob(ctx, p.BlobMeta{SHA256: r.ManifestHash, Codec: p.CodecIdentity}))
	j := submit(t, s, r)
	must(t, s.Tick(ctx))
	task := recv(t, ch, "assign_task").Task
	clock.Set(task.LeaseExpiresAt.Add(-time.Nanosecond))
	writeClock.Set(*task.LeaseExpiresAt)
	cancel := failure(task, p.ErrClassCanceled)
	cancel.Failure.NoStrike = true
	if err := s.OnWorkerMessage(ctx, "w", cancel); !errors.Is(err, p.ErrStaleLease) {
		t.Fatal("worker used scheduler release privilege", err)
	}
	must(t, s.PauseJob(ctx, j.JobID, p.StopModeImmediate))
	recv(t, ch, "cancel_task")
	got, err := db.GetTask(ctx, task.TaskID)
	must(t, err)
	if got.State != p.TaskQueued || got.Attempt != 0 || got.AssignedWorkerID != "" {
		t.Fatal("scheduler failed to release expired assignment", got)
	}
}

func TestDispatchRejectsExpiredAutoexecAndRespectsWorkerBusy(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Time{})
	db, err := store.Open(filepath.Join(t.TempDir(), "autoexec.db"), store.WithClock(clock.Now))
	must(t, err)
	defer func() { _ = db.Close() }()
	authn := auth.NewService(db, auth.WithClock(clock.Now))
	pub, priv, err := auth.GenerateEd25519Keypair()
	must(t, err)
	_, _, err = authn.MintTokenWithPubKey(ctx, p.RoleAdmin, "expiring-admin", []string{"*"}, time.Minute, false, pub)
	must(t, err)

	busyFlag := true
	s := New(db, authn, WithClock(clock.Now), WithWorkerBusy(func(id string) bool { return id == "w" && busyFlag }))
	w := worker("w", 24000, 10)
	w.AllowAutoexec = true
	ch := connect(t, s, w)
	r := request()
	r.Spec.CASHashes = nil
	r.AllowAutoexec = true
	r.AutoexecSignerID = "expiring-admin"
	r.AutoexecGrantSig = auth.SignAutoexecGrant(priv, r.ManifestHash)
	must(t, db.RecordBlob(ctx, p.BlobMeta{SHA256: r.ManifestHash, Codec: p.CodecIdentity}))
	j := submit(t, s, r)

	// While worker is marked live-busy (draining), scheduler must not claim batch tasks.
	must(t, s.Tick(ctx))
	select {
	case msg := <-ch:
		t.Fatalf("unexpected dispatch while worker live-busy: %+v", msg)
	default:
	}

	// Expire the Admin signer before freeing the worker -> dispatch MUST fail the job, never send assign_task!
	clock.Advance(2 * time.Minute)
	busyFlag = false
	must(t, s.Tick(ctx))
	select {
	case msg := <-ch:
		t.Fatalf("expired autoexec job must never dispatch: %+v", msg)
	default:
	}
	got, err := db.GetJob(ctx, j.JobID)
	must(t, err)
	if got.State != p.JobFailed {
		t.Fatalf("expected expired autoexec job to fail, got %s", got.State)
	}
}

type callbackCheckingAuth struct {
	*auth.Service
	onVerify func()
}

func (a callbackCheckingAuth) VerifyAutoexecGrant(ctx context.Context, manifestHash string, grantSig []byte, signerID string) error {
	if a.onVerify != nil {
		a.onVerify()
	}
	return a.Service.VerifyAutoexecGrant(ctx, manifestHash, grantSig, signerID)
}

func TestAutoexecVerifyAndExpiredEventRunOutsideSchedulerLock(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Time{})
	db, err := store.Open(filepath.Join(t.TempDir(), "autoexec-lock.db"), store.WithClock(clock.Now))
	must(t, err)
	defer func() { _ = db.Close() }()
	baseAuth := auth.NewService(db, auth.WithClock(clock.Now))
	pub, priv, err := auth.GenerateEd25519Keypair()
	must(t, err)
	_, _, err = baseAuth.MintTokenWithPubKey(ctx, p.RoleAdmin, "expiring-admin", []string{"*"}, time.Minute, false, pub)
	must(t, err)

	var s *Scheduler
	verifyLockFree := false
	eventLockFree := false
	seenExpired := false

	authn := callbackCheckingAuth{
		Service: baseAuth,
		onVerify: func() {
			if s.mu.TryLock() {
				verifyLockFree = true
				s.mu.Unlock()
			}
		},
	}
	s = New(db, authn, WithClock(clock.Now), WithEvents(func(ev p.AuditEvent) {
		if ev.EventType == "autoexec_grant_expired" {
			seenExpired = true
			if s.mu.TryLock() {
				eventLockFree = true
				s.mu.Unlock()
			}
		}
	}))

	w := worker("w", 24000, 10)
	w.AllowAutoexec = true
	connect(t, s, w)
	r := request()
	r.Spec.CASHashes = nil
	r.AllowAutoexec = true
	r.AutoexecSignerID = "expiring-admin"
	r.AutoexecGrantSig = auth.SignAutoexecGrant(priv, r.ManifestHash)
	must(t, db.RecordBlob(ctx, p.BlobMeta{SHA256: r.ManifestHash, Codec: p.CodecIdentity}))
	submit(t, s, r)

	clock.Advance(2 * time.Minute)
	must(t, s.Tick(ctx))
	if !verifyLockFree {
		t.Fatal("VerifyAutoexecGrant ran while Scheduler.mu was held")
	}
	if !seenExpired || !eventLockFree {
		t.Fatalf("autoexec_grant_expired callback failed lock invariant: seen=%v lockFree=%v", seenExpired, eventLockFree)
	}
}

func TestCancelJobRetriesFullWorkerQueue(t *testing.T) {
	ctx := t.Context()
	s, m := setup(t)
	w := worker("w", 24000, 8)
	ch := make(chan p.WorkerServerMsg, 1)
	s.OnWorkerConnected(ctx, w, ch)

	j := submit(t, s, request())
	must(t, s.Tick(ctx))
	task := recv(t, ch, "assign_task").Task

	// Fill the worker's 1-slot outbound queue so CancelJob hits ErrConflict.
	must(t, s.PushWorker("w", p.WorkerServerMsg{Type: "ping"}))

	if err := s.CancelJob(ctx, j.JobID); !errors.Is(err, p.ErrConflict) {
		t.Fatalf("first CancelJob with full queue = %v, want ErrConflict", err)
	}
	if m.jobs[j.JobID].State != p.JobCanceled {
		t.Fatalf("job state = %s, want CANCELED", m.jobs[j.JobID].State)
	}

	// Drain the blocking ping, then retry CancelJob: cancel_task must be delivered!
	recv(t, ch, "ping")
	must(t, s.CancelJob(ctx, j.JobID))
	msg := recv(t, ch, "cancel_task")
	if msg.CancelTaskID != task.TaskID {
		t.Fatalf("cancel_task target = %q, want %q", msg.CancelTaskID, task.TaskID)
	}

	// A second retry after delivery must be idempotent and emit no duplicate cancel.
	must(t, s.CancelJob(ctx, j.JobID))
	select {
	case extra := <-ch:
		t.Fatalf("unexpected duplicate message after cancel drained: %+v", extra)
	default:
	}

	// Also verify Tick() opportunistically flushes pending cancels even without CancelJob retry.
	j2 := submit(t, s, request())
	must(t, s.Tick(ctx))
	task2 := recv(t, ch, "assign_task").Task
	must(t, s.PushWorker("w", p.WorkerServerMsg{Type: "ping"}))
	if err := s.CancelJob(ctx, j2.JobID); !errors.Is(err, p.ErrConflict) {
		t.Fatalf("second job CancelJob with full queue = %v, want ErrConflict", err)
	}
	recv(t, ch, "ping")
	must(t, s.Tick(ctx))
	msg2 := recv(t, ch, "cancel_task")
	if msg2.CancelTaskID != task2.TaskID {
		t.Fatalf("Tick flush cancel_task target = %q, want %q", msg2.CancelTaskID, task2.TaskID)
	}
}
