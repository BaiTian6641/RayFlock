// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
