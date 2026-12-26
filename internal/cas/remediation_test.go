// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestResolveManifestOptionalNotes(t *testing.T) {
	ctx := t.Context()
	fs, err := New(Config{RootDir: t.TempDir()}, newMemStore())
	requireOK(t, err)
	put := func(data []byte) string {
		h := testutil.SHA256Hex(data)
		_, err := fs.PutStream(ctx, h, int64(len(data)), p.CodecIdentity, bytes.NewReader(data))
		requireOK(t, err)
		return h
	}
	m, assets := testutil.SampleManifest(t)
	for _, data := range assets {
		put(data)
	}
	raw, err := json.Marshal(m)
	requireOK(t, err)
	// Marshal omits an empty slice, so supply the explicit wire form.
	hash := put(append(raw[:len(raw)-1], `,"preflight_notes":[]}`...))
	resolved, pins, err := ResolveManifest(ctx, fs, hash, &m)
	requireOK(t, err)
	if resolved.PreFlightNotes == nil || pins[0] != hash {
		t.Fatal("lost the original CAS manifest")
	}
	m.PreFlightNotes = []string{"different"}
	if _, _, err = ResolveManifest(ctx, fs, hash, &m); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal("accepted inconsistent notes", err)
	}
}

func assertMissingFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent: %v", path, err)
	}
}

// Simulate a Store retaining the first two full LRU pages at deletion time.
type retainingStore struct {
	*memStore
	attempts map[string]int
	retained map[string]bool
}

func (db *retainingStore) DeleteBlobIfUnpinned(ctx context.Context, sha string) (bool, error) {
	db.attempts[sha]++
	if db.retained[sha] {
		return false, nil
	}
	return db.memStore.DeleteBlobIfUnpinned(ctx, sha)
}

func TestGCContinuesPastRetainedPages(t *testing.T) {
	db := &retainingStore{newMemStore(), map[string]int{}, map[string]bool{}}
	clock := testutil.NewFakeClock(time.Now())
	fs, err := New(Config{RootDir: t.TempDir(), Now: clock.Now, DisableCompression: true, GCBatchLimit: 2, GracePeriod: -1}, db)
	requireOK(t, err)
	for i := range 9 {
		data := []byte{byte(i)}
		sha := testutil.SHA256Hex(data)
		_, err = fs.PutStream(t.Context(), sha, 1, p.CodecIdentity, bytes.NewReader(data))
		requireOK(t, err)
		db.retained[sha] = i < 4
		clock.Advance(time.Second)
	}
	freed, n, err := fs.RunGC(t.Context(), clock.Now())
	requireOK(t, err)
	if n != 5 || freed != 5 {
		t.Fatal(n, freed)
	}
	for sha, keep := range db.retained {
		_, err := os.Stat(fs.BlobPath(sha))
		if (err == nil) != keep || db.attempts[sha] != 1 {
			t.Fatal(sha, keep, db.attempts, err)
		}
	}
}

func TestSharedMountVerificationContainmentAndIsolation(t *testing.T) {
	ctx := t.Context()
	fs, err := New(Config{RootDir: t.TempDir(), DisableCompression: true}, newMemStore())
	requireOK(t, err)
	parent := t.TempDir()
	root := filepath.Join(parent, "mount")
	requireOK(t, os.Mkdir(root, 0o755))
	data := []byte("scene bytes")
	src, hash := testutil.WriteTempFile(t, root, "asset.blend", data)
	sandbox := t.TempDir()
	m := p.Manifest{SchemaVersion: 1, MainBlendPath: "main.blend", Entries: []p.ManifestEntry{
		{VirtualPath: "main.blend", SharedHint: "share/asset.blend", SHA256: hash, SizeBytes: int64(len(data))},
	}}
	mounts := map[string]string{"share": root}
	requireOK(t, os.WriteFile(src, bytes.Repeat([]byte("x"), len(data)), 0o644))
	if _, err := fs.MaterializeSandbox(ctx, m, sandbox, mounts); !errors.Is(err, p.ErrChecksumMismatch) {
		t.Fatal(err)
	}
	assertMissingFile(t, filepath.Join(sandbox, "main.blend"))
	requireOK(t, os.WriteFile(src, data, 0o644))
	isolated := func(from, to string) {
		t.Helper()
		a, err := os.Stat(from)
		requireOK(t, err)
		b, err := os.Stat(to)
		requireOK(t, err)
		if os.SameFile(a, b) {
			t.Fatalf("%s aliases %s", to, from)
		}
		requireOK(t, os.WriteFile(to, []byte("edited"), 0o644))
		got, err := os.ReadFile(from)
		requireOK(t, err)
		if !bytes.Equal(got, data) {
			t.Fatal("source modified")
		}
	}
	dst, err := fs.MaterializeSandbox(ctx, m, sandbox, mounts)
	requireOK(t, err)
	isolated(src, dst)
	_, err = copyFileAtomic(src, dst)
	requireOK(t, err)
	isolated(src, dst)
	t.Run("symlinks", func(t *testing.T) {
		link := filepath.Join(parent, "alias")
		if err := os.Symlink(root, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		mounts["share"] = link
		dst, err := fs.MaterializeSandbox(ctx, m, sandbox, mounts)
		requireOK(t, err)
		isolated(src, dst)
		// A preexisting sandbox directory must not route a write into the mount.
		requireOK(t, os.Symlink(root, filepath.Join(sandbox, "redirect")))
		redirect := m
		redirect.MainBlendPath = "redirect/other.blend"
		redirect.Entries = slices.Clone(m.Entries)
		redirect.Entries[0].VirtualPath = redirect.MainBlendPath
		if _, err := fs.MaterializeSandbox(ctx, redirect, sandbox, mounts); err == nil {
			t.Fatal("wrote through a sandbox symlink")
		}
		assertMissingFile(t, filepath.Join(root, "other.blend"))
		outside, _ := testutil.WriteTempFile(t, parent, "mount-escape/out.blend", data)
		requireOK(t, os.Symlink(outside, filepath.Join(root, "escape.blend")))
		m.Entries[0].SharedHint = "share/escape.blend"
		if _, err := fs.MaterializeSandbox(ctx, m, t.TempDir(), mounts); !errors.Is(err, p.ErrNotFound) {
			t.Fatalf("followed mount escape: %v", err)
		}
	})
	_, err = fs.PutStream(ctx, hash, int64(len(data)), p.CodecIdentity, bytes.NewReader(data))
	requireOK(t, err)
	dst, err = fs.MaterializeSandbox(ctx, m, sandbox, nil)
	requireOK(t, err)
	isolated(fs.BlobPath(hash), dst)
}

func TestCorruptChunkIsEvictedAndResumable(t *testing.T) {
	for _, damage := range []string{"same size", "truncated", "missing", "bad input"} {
		t.Run(damage, func(t *testing.T) {
			ctx := t.Context()
			db := newMemStore()
			cfg := Config{RootDir: t.TempDir()}
			fs, err := New(cfg, db)
			requireOK(t, err)
			data := []byte("aaaabbbbcccc")
			req := p.InitUploadRequest{TargetSHA256: testutil.SHA256Hex(data), TotalSize: int64(len(data)), ChunkSize: 4}
			u, err := fs.InitChunkedUpload(ctx, req)
			requireOK(t, err)
			put := func(i int, part []byte) {
				t.Helper()
				requireOK(t, fs.PutChunk(ctx, u.UploadID, i, "", p.CodecIdentity, bytes.NewReader(part)))
			}
			for i := range 3 {
				part := data[4*i : 4*i+4]
				if i == 1 && damage == "bad input" {
					part = []byte("oops")
				}
				put(i, part)
			}
			bad := fs.chunkPath(u.UploadID, 1)
			switch damage {
			case "same size":
				requireOK(t, os.WriteFile(bad, []byte("xxxx"), 0o600))
			case "truncated":
				requireOK(t, os.Truncate(bad, 1))
			case "missing":
				requireOK(t, os.Remove(bad))
			}
			// The repair data must survive a process restart.
			fs, err = New(cfg, db)
			requireOK(t, err)
			if _, err := fs.CommitChunkedUpload(ctx, u.UploadID); !errors.Is(err, p.ErrChecksumMismatch) {
				t.Fatal(err)
			}
			remaining, err := db.GetChunkedUpload(ctx, u.UploadID)
			requireOK(t, err)
			want := []int{0, 2}
			if damage == "bad input" {
				want = nil
			}
			if !slices.Equal(remaining.ReceivedChunks, want) {
				t.Fatal(remaining)
			}
			assertMissingFile(t, bad)
			assertMissingFile(t, bad+".sha256")
			resumed, err := fs.InitChunkedUpload(ctx, req)
			requireOK(t, err)
			if !slices.Equal(resumed.ReceivedChunks, want) {
				t.Fatal(resumed)
			}
			for i := range 3 {
				if !slices.Contains(want, i) {
					put(i, data[4*i:4*i+4])
				}
			}
			_, err = fs.CommitChunkedUpload(ctx, u.UploadID)
			requireOK(t, err)
		})
	}
}

func TestUploadGeometryResetAndInFlightFencing(t *testing.T) {
	ctx := t.Context()
	db := newMemStore()
	fs, err := New(Config{RootDir: t.TempDir()}, db)
	requireOK(t, err)
	req := p.InitUploadRequest{TargetSHA256: testutil.SHA256Hex([]byte("12345678")), TotalSize: 8, ChunkSize: 4, Codec: p.CodecIdentity}
	u, err := fs.InitChunkedUpload(ctx, req)
	requireOK(t, err)
	send := func() {
		t.Helper()
		requireOK(t, fs.PutChunk(ctx, u.UploadID, 0, "", p.CodecIdentity, strings.NewReader("1234")))
	}
	send()
	r, w := io.Pipe()
	defer func() { _ = r.Close(); _ = w.Close() }()
	done := make(chan error, 1)
	go func() { done <- fs.PutChunk(ctx, u.UploadID, 1, "", p.CodecIdentity, r) }()
	_, err = w.Write([]byte("5678"))
	requireOK(t, err)
	req.Codec = p.CodecZstd
	u2, err := fs.InitChunkedUpload(ctx, req)
	requireOK(t, err)
	requireOK(t, w.Close())
	if err := <-done; !errors.Is(err, p.ErrConflict) {
		t.Fatal("installed stale chunk", err)
	}
	if u2.Codec != req.Codec || len(u2.ReceivedChunks) != 0 {
		t.Fatal(u2)
	}
	assertDirEmpty(t, fs.uploadDir(u.UploadID))
	send()
	req.TotalSize = 9
	u, err = fs.InitChunkedUpload(ctx, req)
	requireOK(t, err)
	if u.TotalChunks != 3 || len(u.ReceivedChunks) != 0 {
		t.Fatal(u)
	}
	assertDirEmpty(t, fs.uploadDir(u.UploadID))
	send()
	req.ChunkSize = 5
	u, err = fs.InitChunkedUpload(ctx, req)
	requireOK(t, err)
	if u.TotalChunks != 2 || len(u.ReceivedChunks) != 0 {
		t.Fatal(u)
	}
	assertDirEmpty(t, fs.uploadDir(u.UploadID))
	u.TotalChunks++
	requireOK(t, db.UpsertChunkedUpload(ctx, u))
	if err := fs.PutChunk(ctx, u.UploadID, 0, "", p.CodecIdentity, strings.NewReader("12345")); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal(err)
	}
	if _, err := fs.CommitChunkedUpload(ctx, u.UploadID); !errors.Is(err, p.ErrInvalidRequest) {
		t.Fatal(err)
	}
}

func TestUploadQuotaSweepAndMissingStagingDir(t *testing.T) {
	ctx := t.Context()
	clock := testutil.NewFakeClock(time.Now())
	db, err := store.Open(filepath.Join(t.TempDir(), "db"), store.WithClock(clock.Now))
	requireOK(t, err)
	defer func() { _ = db.Close() }()
	fs, err := New(Config{RootDir: t.TempDir(), Now: clock.Now, MaxDiskBytes: 100, GracePeriod: -1, UploadTTL: time.Hour, DisableCompression: true}, db)
	requireOK(t, err)
	data := bytes.Repeat([]byte("x"), 80)
	sha := testutil.SHA256Hex(data)
	_, err = fs.PutStream(ctx, sha, 80, p.CodecIdentity, bytes.NewReader(data))
	requireOK(t, err)
	initUpload := func(name string) p.ChunkedUpload {
		t.Helper()
		u, err := fs.InitChunkedUpload(ctx, p.InitUploadRequest{TargetSHA256: testutil.SHA256Hex([]byte(name)), TotalSize: 160, ChunkSize: 80, MediaType: "test/raw"})
		requireOK(t, err)
		return u
	}
	u := initUpload("staged")
	requireOK(t, fs.PutChunk(ctx, u.UploadID, 0, "", p.CodecIdentity, bytes.NewReader(data)))
	_, n, err := fs.RunGC(ctx, clock.Now())
	requireOK(t, err)
	if n != 1 {
		t.Fatal("upload staging omitted from quota")
	}
	_, err = db.GetChunkedUpload(ctx, u.UploadID)
	requireOK(t, err)
	gone := initUpload("missing")
	requireOK(t, os.RemoveAll(fs.uploadDir(gone.UploadID)))
	clock.Advance(30 * time.Minute)
	live := initUpload("live")
	clock.Advance(30 * time.Minute)
	_, _, err = fs.RunGC(ctx, clock.Now())
	requireOK(t, err)
	for _, id := range []string{u.UploadID, gone.UploadID} {
		if _, err := db.GetChunkedUpload(ctx, id); !errors.Is(err, p.ErrNotFound) {
			t.Fatal(err)
		}
		assertMissingFile(t, fs.uploadDir(id))
		if _, ok := fs.uploadMediaTypes[id]; ok {
			t.Fatal("stale media type")
		}
	}
	_, err = db.GetChunkedUpload(ctx, live.UploadID)
	requireOK(t, err)
}
