// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/testutil"
)

// memStore is a thread-safe in-memory contracts.Store test double enforcing
// SQLite WAL pin/FK/uniqueness invariants for CAS testing.
type memStore struct {
	mu      sync.Mutex
	blobs   map[string]protocol.BlobMeta
	pins    map[string]map[string]struct{} // ownerKey ("type:id") -> set of sha256
	uploads map[string]protocol.ChunkedUpload
}

var _ contracts.Store = (*memStore)(nil)

func newMemStore() *memStore {
	return &memStore{
		blobs:   make(map[string]protocol.BlobMeta),
		pins:    make(map[string]map[string]struct{}),
		uploads: make(map[string]protocol.ChunkedUpload),
	}
}

func (m *memStore) RecordBlob(_ context.Context, b protocol.BlobMeta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.blobs[b.SHA256]; ok {
		b.RefPinCount = existing.RefPinCount
		b.CreatedAt = existing.CreatedAt
	}
	m.blobs[b.SHA256] = b
	return nil
}

func (m *memStore) HasBlobs(_ context.Context, hashes []string) (map[string]protocol.BlobMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]protocol.BlobMeta, len(hashes))
	for _, h := range hashes {
		if b, ok := m.blobs[h]; ok {
			out[h] = b
		}
	}
	return out, nil
}

func (m *memStore) TouchBlobs(_ context.Context, hashes []string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range hashes {
		if b, ok := m.blobs[h]; ok {
			b.LastAccessedAt = now
			m.blobs[h] = b
		}
	}
	return nil
}

func (m *memStore) CreateJobWithTasksAndPins(_ context.Context, job protocol.Job, _ []protocol.Task, casHashes []string) error {
	return m.pinLocked("job", job.JobID, casHashes)
}

func (m *memStore) CreateSessionWithPins(_ context.Context, s protocol.WarmSession, casHashes []string) error {
	return m.pinLocked("session", s.SessionID, casHashes)
}

func (m *memStore) pinLocked(ownerType, ownerID string, casHashes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, h := range casHashes {
		if _, ok := m.blobs[h]; !ok {
			return fmt.Errorf("%w: blob %s missing for pin", protocol.ErrNotFound, h)
		}
	}
	ownerKey := ownerType + ":" + ownerID
	set, ok := m.pins[ownerKey]
	if !ok {
		set = make(map[string]struct{}, len(casHashes))
		m.pins[ownerKey] = set
	}
	for _, h := range casHashes {
		if _, already := set[h]; !already {
			set[h] = struct{}{}
			b := m.blobs[h]
			b.RefPinCount++
			m.blobs[h] = b
		}
	}
	return nil
}

func (m *memStore) ReleasePins(_ context.Context, ownerType, ownerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ownerKey := ownerType + ":" + ownerID
	set, ok := m.pins[ownerKey]
	if !ok {
		return nil
	}
	for h := range set {
		if b, exists := m.blobs[h]; exists {
			if b.RefPinCount > 0 {
				b.RefPinCount--
			}
			m.blobs[h] = b
		}
	}
	delete(m.pins, ownerKey)
	return nil
}

func (m *memStore) SelectEvictableBlobs(_ context.Context, graceCutoff time.Time, limit int) ([]protocol.BlobMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	candidates := make([]protocol.BlobMeta, 0)
	for _, b := range m.blobs {
		if b.RefPinCount == 0 && !b.LastAccessedAt.After(graceCutoff) {
			candidates = append(candidates, b)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].LastAccessedAt.Equal(candidates[j].LastAccessedAt) {
			return candidates[i].SHA256 < candidates[j].SHA256
		}
		return candidates[i].LastAccessedAt.Before(candidates[j].LastAccessedAt)
	})
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates, nil
}

func (m *memStore) DeleteBlobIfUnpinned(_ context.Context, sha256Hex string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blobs[sha256Hex]
	if !ok || b.RefPinCount > 0 {
		return false, nil
	}
	delete(m.blobs, sha256Hex)
	return true, nil
}

func (m *memStore) UpsertChunkedUpload(_ context.Context, u protocol.ChunkedUpload) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Enforce UNIQUE(target_sha256) matching 001_init.sql idx_cas_uploads_target.
	for id, existing := range m.uploads {
		if existing.TargetSHA256 == u.TargetSHA256 && id != u.UploadID {
			return fmt.Errorf("%w: duplicate target_sha256 %s", protocol.ErrConflict, u.TargetSHA256)
		}
	}
	cp := u
	cp.ReceivedChunks = slices.Clone(u.ReceivedChunks)
	m.uploads[u.UploadID] = cp
	return nil
}

func (m *memStore) GetChunkedUpload(_ context.Context, uploadID string) (protocol.ChunkedUpload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[uploadID]
	if !ok {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: upload %s", protocol.ErrNotFound, uploadID)
	}
	cp := u
	cp.ReceivedChunks = slices.Clone(u.ReceivedChunks)
	return cp, nil
}

func (m *memStore) DeleteChunkedUpload(_ context.Context, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploads, uploadID)
	return nil
}

func (m *memStore) Close() error { return nil }

// Unused Store methods stubbed cleanly for interface satisfaction.
func (m *memStore) UpsertWorker(context.Context, protocol.WorkerRecord) error { return nil }
func (m *memStore) GetWorker(context.Context, string) (protocol.WorkerRecord, error) {
	return protocol.WorkerRecord{}, protocol.ErrNotFound
}
func (m *memStore) UpdateWorkerHeartbeat(context.Context, string, protocol.WorkerHeartbeat) error {
	return nil
}
func (m *memStore) SetWorkerPolicy(context.Context, string, protocol.WorkerPolicy) error { return nil }
func (m *memStore) ListWorkers(context.Context, protocol.WorkerFilter) ([]protocol.WorkerRecord, error) {
	return nil, nil
}
func (m *memStore) MarkStaleWorkersOffline(context.Context, time.Time) ([]string, error) {
	return nil, nil
}
func (m *memStore) CreateRenderSet(context.Context, string, string, []byte, string, time.Time) error {
	return nil
}
func (m *memStore) AddTasks(context.Context, []protocol.Task) error { return nil }
func (m *memStore) GetJob(context.Context, string) (protocol.Job, error) {
	return protocol.Job{}, protocol.ErrNotFound
}
func (m *memStore) ListJobs(context.Context, protocol.JobFilter) ([]protocol.Job, error) {
	return nil, nil
}
func (m *memStore) UpdateJobState(context.Context, string, protocol.JobState, protocol.JobStatePatch) error {
	return nil
}
func (m *memStore) GetTask(context.Context, string) (protocol.Task, error) {
	return protocol.Task{}, protocol.ErrNotFound
}
func (m *memStore) ListTasksByJob(context.Context, string) ([]protocol.Task, error) { return nil, nil }
func (m *memStore) ClaimNextTask(context.Context, protocol.TaskClaimRequest) (*protocol.Task, error) {
	return nil, nil
}
func (m *memStore) RenewTaskLease(context.Context, string, int64, string, time.Duration, []byte) error {
	return nil
}
func (m *memStore) RecordSampleContribution(context.Context, protocol.SampleContribution) (bool, error) {
	return false, nil
}
func (m *memStore) ListSampleContributions(context.Context, string, int) ([]protocol.SampleContribution, error) {
	return nil, nil
}
func (m *memStore) CompleteTask(context.Context, string, int64, string, protocol.TaskCompletion) (bool, error) {
	return false, nil
}
func (m *memStore) FailTaskAndRecordStrike(context.Context, string, int64, string, protocol.TaskFailure) (bool, error) {
	return false, nil
}
func (m *memStore) RequeueExpiredLeases(context.Context, time.Time) (int, error) { return 0, nil }
func (m *memStore) CancelJobAndTasks(context.Context, string) ([]string, error)  { return nil, nil }
func (m *memStore) UpdateSessionState(context.Context, string, protocol.SessionPatch) error {
	return nil
}
func (m *memStore) GetSession(context.Context, string) (protocol.WarmSession, error) {
	return protocol.WarmSession{}, protocol.ErrNotFound
}
func (m *memStore) ListActiveSessions(context.Context) ([]protocol.WarmSession, error) {
	return nil, nil
}
func (m *memStore) ExpireStaleSessions(context.Context, time.Time) ([]protocol.WarmSession, error) {
	return nil, nil
}
func (m *memStore) InsertArtifact(context.Context, protocol.Artifact) error { return nil }
func (m *memStore) ListArtifacts(context.Context, string) ([]protocol.Artifact, error) {
	return nil, nil
}
func (m *memStore) CreateToken(context.Context, protocol.AuthTokenRecord) error { return nil }
func (m *memStore) LookupTokenByPrefix(context.Context, string) ([]protocol.AuthTokenRecord, error) {
	return nil, nil
}
func (m *memStore) ListTokens(context.Context) ([]protocol.AuthTokenRecord, error) { return nil, nil }
func (m *memStore) MarkTokenUsed(context.Context, string, time.Time) error         { return nil }
func (m *memStore) RevokeToken(context.Context, string) error                      { return nil }
func (m *memStore) AppendAuditEvent(context.Context, protocol.AuditEvent) error    { return nil }
func (m *memStore) ListAuditEvents(context.Context, string, string, int) ([]protocol.AuditEvent, error) {
	return nil, nil
}

func compressZstd(t testing.TB, raw []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(raw, nil)
}

func decompressZstd(t testing.TB, comp []byte) []byte {
	t.Helper()
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer dec.Close()
	out, err := dec.DecodeAll(comp, nil)
	if err != nil {
		t.Fatalf("zstd DecodeAll: %v", err)
	}
	return out
}

func assertDirEmpty(t testing.TB, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected %s to be empty, found %d entries", dir, len(entries))
	}
}

func TestPutAndOpenStream_IdentityAndZstd(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root, Now: clock.Now}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. PutStream with CodecIdentity -> stored compressed as CodecZstd.
	raw1 := bytes.Repeat([]byte("RAYFLOCK_BLENDER_MESH_DATA_0123456789\n"), 200)
	sha1 := testutil.SHA256Hex(raw1)

	meta1, err := store.PutStream(ctx, sha1, int64(len(raw1)), protocol.CodecIdentity, bytes.NewReader(raw1))
	if err != nil {
		t.Fatalf("PutStream identity: %v", err)
	}
	if meta1.SHA256 != sha1 {
		t.Fatalf("sha = %s, want %s", meta1.SHA256, sha1)
	}
	if meta1.SizeBytes != int64(len(raw1)) {
		t.Fatalf("size = %d, want %d", meta1.SizeBytes, len(raw1))
	}
	if meta1.Codec != protocol.CodecZstd {
		t.Fatalf("stored codec = %s, want zstd", meta1.Codec)
	}
	if meta1.CompressedSizeBytes <= 0 || meta1.CompressedSizeBytes >= meta1.SizeBytes {
		t.Fatalf("expected compression ratio < 1, got compressed=%d uncompressed=%d", meta1.CompressedSizeBytes, meta1.SizeBytes)
	}

	// Verify exact sharded disk layout: <root>/blobs/<sha[0:2]>/<sha[2:4]>/<sha>
	wantPath := filepath.Join(root, "blobs", sha1[0:2], sha1[2:4], sha1)
	fi, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("blob not found at sharded path %s: %v", wantPath, err)
	}
	if fi.Size() != meta1.CompressedSizeBytes {
		t.Fatalf("disk size = %d, meta compressed = %d", fi.Size(), meta1.CompressedSizeBytes)
	}

	// OpenStream with acceptZstd=true -> raw Zstd stream with zero re-compression + LastAccessedAt touched.
	clock.Advance(3 * time.Minute)
	rcZ, omZ, outCodecZ, err := store.OpenStream(ctx, sha1, true)
	if err != nil {
		t.Fatalf("OpenStream(acceptZstd=true): %v", err)
	}
	gotZstd, err := io.ReadAll(rcZ)
	if err != nil {
		t.Fatalf("ReadAll zstd: %v", err)
	}
	if err := rcZ.Close(); err != nil {
		t.Fatalf("Close zstd: %v", err)
	}
	if outCodecZ != protocol.CodecZstd {
		t.Fatalf("codec = %s, want zstd", outCodecZ)
	}
	if !omZ.LastAccessedAt.Equal(clock.Now()) {
		t.Fatalf("LastAccessedAt = %v, want %v", omZ.LastAccessedAt, clock.Now())
	}
	if !bytes.Equal(decompressZstd(t, gotZstd), raw1) {
		t.Fatalf("decompressed zstd stream did not match original bytes")
	}

	// OpenStream with acceptZstd=false -> transparently decompressed identity bytes.
	rcRaw, _, outCodecRaw, err := store.OpenStream(ctx, sha1, false)
	if err != nil {
		t.Fatalf("OpenStream(acceptZstd=false): %v", err)
	}
	gotRaw, err := io.ReadAll(rcRaw)
	if err != nil {
		t.Fatalf("ReadAll identity: %v", err)
	}
	// Double close must be idempotent and safe for decoder pool.
	if err := rcRaw.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rcRaw.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if outCodecRaw != protocol.CodecIdentity {
		t.Fatalf("codec = %s, want identity", outCodecRaw)
	}
	if !bytes.Equal(gotRaw, raw1) {
		t.Fatalf("identity stream mismatch")
	}

	// 2. PutStream with pre-compressed CodecZstd -> verifies raw SHA-256 and stores compressed payload directly.
	raw2 := bytes.Repeat([]byte("OPENVDB_SPARSE_VOXEL_GRID_BLOCK_"), 500)
	sha2 := testutil.SHA256Hex(raw2)
	comp2 := compressZstd(t, raw2)

	meta2, err := store.PutStream(ctx, sha2, int64(len(raw2)), protocol.CodecZstd, bytes.NewReader(comp2))
	if err != nil {
		t.Fatalf("PutStream zstd: %v", err)
	}
	if meta2.SizeBytes != int64(len(raw2)) || meta2.CompressedSizeBytes != int64(len(comp2)) || meta2.Codec != protocol.CodecZstd {
		t.Fatalf("unexpected zstd meta: %+v (want raw=%d comp=%d)", meta2, len(raw2), len(comp2))
	}
	onDisk2, err := os.ReadFile(store.BlobPath(sha2))
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", sha2, err)
	}
	if !bytes.Equal(onDisk2, comp2) {
		t.Fatalf("expected zero-recompression byte-identical zstd payload on disk")
	}

	// 3. Empty 0-byte blob (identity + valid empty zstd frame) + invalid empty zstd rejection.
	emptySHA := testutil.SHA256Hex(nil)
	if _, err := store.PutStream(ctx, emptySHA, 0, protocol.CodecZstd, bytes.NewReader(nil)); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for 0-byte zstd stream, got %v", err)
	}
	emptyComp := compressZstd(t, nil)
	if _, err := store.PutStream(ctx, emptySHA, 0, protocol.CodecZstd, bytes.NewReader(emptyComp)); err != nil {
		t.Fatalf("PutStream empty zstd frame: %v", err)
	}
	rcEmpty, _, _, err := store.OpenStream(ctx, emptySHA, false)
	if err != nil {
		t.Fatalf("OpenStream empty: %v", err)
	}
	gotEmpty, _ := io.ReadAll(rcEmpty)
	_ = rcEmpty.Close()
	if len(gotEmpty) != 0 {
		t.Fatalf("expected 0 bytes, got %d", len(gotEmpty))
	}

	// 4. Identity-stored blob when MinCompressBytes > expectedSize.
	idStore, err := New(Config{RootDir: t.TempDir(), MinCompressBytes: 4096, Now: clock.Now}, newMemStore())
	if err != nil {
		t.Fatalf("New identity store: %v", err)
	}
	smallRaw := []byte("tiny-hdr-metadata")
	smallSHA := testutil.SHA256Hex(smallRaw)
	smallMeta, err := idStore.PutStream(ctx, smallSHA, int64(len(smallRaw)), protocol.CodecIdentity, bytes.NewReader(smallRaw))
	if err != nil {
		t.Fatalf("PutStream small identity: %v", err)
	}
	if smallMeta.Codec != protocol.CodecIdentity || smallMeta.CompressedSizeBytes != smallMeta.SizeBytes {
		t.Fatalf("expected identity storage below MinCompressBytes, got %+v", smallMeta)
	}
	rcSmall, _, smallCodec, err := idStore.OpenStream(ctx, smallSHA, true)
	if err != nil {
		t.Fatalf("OpenStream small identity: %v", err)
	}
	gotSmall, _ := io.ReadAll(rcSmall)
	_ = rcSmall.Close()
	if smallCodec != protocol.CodecIdentity || !bytes.Equal(gotSmall, smallRaw) {
		t.Fatalf("small identity open mismatch: codec=%s data=%q", smallCodec, gotSmall)
	}

	// 5. Validation errors.
	if _, err := store.PutStream(ctx, "not-a-sha", 0, protocol.CodecIdentity, bytes.NewReader(raw1)); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for bad sha, got %v", err)
	}
	if _, err := store.PutStream(ctx, sha1, 0, protocol.Codec("gzip"), bytes.NewReader(raw1)); !errors.Is(err, protocol.ErrUnsupportedCodec) {
		t.Fatalf("expected ErrUnsupportedCodec, got %v", err)
	}
	if _, _, _, err := store.OpenStream(ctx, testutil.SHA256Hex([]byte("absent")), true); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	assertDirEmpty(t, filepath.Join(root, "tmp"))
}

func TestPutStream_ChecksumMismatchDeduplicationAndSelfHeal(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root, Now: clock.Now}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	good := bytes.Repeat([]byte("good-cycles-asset-payload-"), 64)
	goodSHA := testutil.SHA256Hex(good)
	bad := append([]byte(nil), good...)
	bad[10] ^= 0xff

	// Identity checksum mismatch.
	if _, err := store.PutStream(ctx, goodSHA, int64(len(good)), protocol.CodecIdentity, bytes.NewReader(bad)); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for bad identity payload, got %v", err)
	}
	// Zstd checksum mismatch.
	if _, err := store.PutStream(ctx, goodSHA, int64(len(good)), protocol.CodecZstd, bytes.NewReader(compressZstd(t, bad))); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for bad zstd payload, got %v", err)
	}
	// Wrong expectedSize (both smaller and larger).
	if _, err := store.PutStream(ctx, goodSHA, int64(len(good)-1), protocol.CodecIdentity, bytes.NewReader(good)); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for smaller expectedSize, got %v", err)
	}
	if _, err := store.PutStream(ctx, goodSHA, int64(len(good)+1), protocol.CodecIdentity, bytes.NewReader(good)); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for larger expectedSize, got %v", err)
	}
	// Trailing garbage after Zstd frame rejected.
	withGarbage := append(compressZstd(t, good), []byte("GARBAGE")...)
	if _, err := store.PutStream(ctx, goodSHA, 0, protocol.CodecZstd, bytes.NewReader(withGarbage)); err == nil {
		t.Fatalf("expected error for zstd stream with trailing garbage")
	}
	assertDirEmpty(t, filepath.Join(root, "tmp"))

	// Deduplication preserves CreatedAt and updates LastAccessedAt.
	metaA, err := store.PutStream(ctx, goodSHA, int64(len(good)), protocol.CodecIdentity, bytes.NewReader(good))
	if err != nil {
		t.Fatalf("first PutStream: %v", err)
	}
	clock.Advance(5 * time.Minute)
	metaB, err := store.PutStream(ctx, goodSHA, int64(len(good)), protocol.CodecIdentity, bytes.NewReader(good))
	if err != nil {
		t.Fatalf("dedup PutStream: %v", err)
	}
	if !metaB.CreatedAt.Equal(metaA.CreatedAt) || !metaB.LastAccessedAt.Equal(clock.Now()) {
		t.Fatalf("dedup timestamps mismatch: A=%+v B=%+v", metaA, metaB)
	}

	// CheckMissing deduplicates input and detects partial disk loss.
	otherSHA := testutil.SHA256Hex([]byte("not-uploaded"))
	missing, present, err := store.CheckMissing(ctx, []string{goodSHA, otherSHA, goodSHA})
	if err != nil {
		t.Fatalf("CheckMissing: %v", err)
	}
	if !slices.Equal(present, []string{goodSHA}) || !slices.Equal(missing, []string{otherSHA}) {
		t.Fatalf("CheckMissing = missing:%v present:%v", missing, present)
	}

	// Simulate partial disk loss: remove backing file while Store still holds metadata.
	if err := os.Remove(store.BlobPath(goodSHA)); err != nil {
		t.Fatalf("remove blob file: %v", err)
	}
	missing, present, err = store.CheckMissing(ctx, []string{goodSHA})
	if err != nil {
		t.Fatalf("CheckMissing after disk loss: %v", err)
	}
	if len(present) != 0 || !slices.Equal(missing, []string{goodSHA}) {
		t.Fatalf("expected partial disk loss to report missing, got missing=%v present=%v", missing, present)
	}

	// Re-PutStream self-heals the missing disk file.
	if _, err := store.PutStream(ctx, goodSHA, int64(len(good)), protocol.CodecIdentity, bytes.NewReader(good)); err != nil {
		t.Fatalf("self-heal PutStream: %v", err)
	}
	missing, present, err = store.CheckMissing(ctx, []string{goodSHA})
	if err != nil {
		t.Fatalf("CheckMissing after self-heal: %v", err)
	}
	if len(missing) != 0 || !slices.Equal(present, []string{goodSHA}) {
		t.Fatalf("expected self-healed blob to be present, got missing=%v present=%v", missing, present)
	}
	assertDirEmpty(t, filepath.Join(root, "tmp"))
}

func TestChunkedUpload_ResumableOutOfOrderRetryAndCommit(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewFakeClock(time.Date(2026, 5, 2, 8, 0, 0, 0, time.UTC))
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root, Now: clock.Now}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Verify default 16 MiB chunk size when ChunkSize == 0.
	defSHA := testutil.SHA256Hex([]byte("large-vdb-placeholder"))
	defUpload, err := store.InitChunkedUpload(ctx, protocol.InitUploadRequest{
		TargetSHA256: defSHA,
		TotalSize:    DefaultChunkSize*2 + 123,
		ChunkSize:    0,
	})
	if err != nil {
		t.Fatalf("InitChunkedUpload default chunk size: %v", err)
	}
	if defUpload.ChunkSize != DefaultChunkSize || defUpload.TotalChunks != 3 {
		t.Fatalf("expected default 16MiB/3 chunks, got %+v", defUpload)
	}

	// Build a 5-chunk asset where the last chunk is partial (4*64 KiB + 17 KiB = 273 KiB).
	const chunkSize int64 = 64 * 1024
	totalSize := chunkSize*4 + 17*1024
	payload := make([]byte, totalSize)
	for i := range payload {
		payload[i] = byte((i*31 + i/257) & 0xff)
	}
	targetSHA := testutil.SHA256Hex(payload)

	u, err := store.InitChunkedUpload(ctx, protocol.InitUploadRequest{
		TargetSHA256: targetSHA,
		TotalSize:    totalSize,
		ChunkSize:    chunkSize,
		Codec:        protocol.CodecZstd,
		MediaType:    "application/vnd.openvdb",
	})
	if err != nil {
		t.Fatalf("InitChunkedUpload: %v", err)
	}
	if u.TotalChunks != 5 {
		t.Fatalf("TotalChunks = %d, want 5", u.TotalChunks)
	}

	chunkSlice := func(idx int) []byte {
		start := int64(idx) * chunkSize
		end := min(start+chunkSize, totalSize)
		return payload[start:end]
	}

	// Bounds checks and corrupt chunk rejection.
	if err := store.PutChunk(ctx, u.UploadID, -1, "", protocol.CodecIdentity, bytes.NewReader(chunkSlice(0))); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for idx=-1, got %v", err)
	}
	if err := store.PutChunk(ctx, u.UploadID, 5, "", protocol.CodecIdentity, bytes.NewReader(chunkSlice(0))); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for idx=5, got %v", err)
	}
	corruptChunk := append([]byte(nil), chunkSlice(1)...)
	corruptChunk[0] ^= 0xaa
	if err := store.PutChunk(ctx, u.UploadID, 1, testutil.SHA256Hex(chunkSlice(1)), protocol.CodecIdentity, bytes.NewReader(corruptChunk)); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch for corrupt chunk, got %v", err)
	}

	// Upload chunks out of order: 4, 1 (zstd), 3.
	if err := store.PutChunk(ctx, u.UploadID, 4, testutil.SHA256Hex(chunkSlice(4)), protocol.CodecIdentity, bytes.NewReader(chunkSlice(4))); err != nil {
		t.Fatalf("PutChunk(4): %v", err)
	}
	if err := store.PutChunk(ctx, u.UploadID, 1, testutil.SHA256Hex(chunkSlice(1)), protocol.CodecZstd, bytes.NewReader(compressZstd(t, chunkSlice(1)))); err != nil {
		t.Fatalf("PutChunk(1 zstd): %v", err)
	}
	if err := store.PutChunk(ctx, u.UploadID, 3, "", protocol.CodecIdentity, bytes.NewReader(chunkSlice(3))); err != nil {
		t.Fatalf("PutChunk(3): %v", err)
	}

	// Retry duplicate chunk 1 idempotently.
	if err := store.PutChunk(ctx, u.UploadID, 1, testutil.SHA256Hex(chunkSlice(1)), protocol.CodecIdentity, bytes.NewReader(chunkSlice(1))); err != nil {
		t.Fatalf("retry PutChunk(1): %v", err)
	}

	// Resume upload by re-calling InitChunkedUpload with same TargetSHA256.
	resumed, err := store.InitChunkedUpload(ctx, protocol.InitUploadRequest{
		TargetSHA256: targetSHA,
		TotalSize:    totalSize,
		ChunkSize:    0, // omit chunk size on resume
	})
	if err != nil {
		t.Fatalf("resume InitChunkedUpload: %v", err)
	}
	if resumed.UploadID != u.UploadID {
		t.Fatalf("resumed upload ID = %s, want %s", resumed.UploadID, u.UploadID)
	}
	if !slices.Equal(resumed.ReceivedChunks, []int{1, 3, 4}) {
		t.Fatalf("resumed ReceivedChunks = %v, want [1 3 4]", resumed.ReceivedChunks)
	}

	// Commit with missing chunks must fail cleanly without destroying upload state.
	if _, err := store.CommitChunkedUpload(ctx, u.UploadID); !errors.Is(err, protocol.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest when committing incomplete upload, got %v", err)
	}

	// Upload remaining chunks 0 and 2 concurrently.
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, idx := range []int{0, 2} {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := chunkSlice(i)
			errCh <- store.PutChunk(ctx, u.UploadID, i, testutil.SHA256Hex(c), protocol.CodecZstd, bytes.NewReader(compressZstd(t, c)))
		}(idx)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		if e != nil {
			t.Fatalf("concurrent PutChunk failed: %v", e)
		}
	}

	// Commit full upload and verify integrity + cleanup.
	meta, err := store.CommitChunkedUpload(ctx, u.UploadID)
	if err != nil {
		t.Fatalf("CommitChunkedUpload: %v", err)
	}
	if meta.SHA256 != targetSHA || meta.SizeBytes != totalSize || meta.MediaType != "application/vnd.openvdb" {
		t.Fatalf("unexpected committed meta: %+v", meta)
	}

	// Upload directory and DB record must be cleaned up.
	if _, err := os.Stat(filepath.Join(root, "uploads", u.UploadID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected upload dir removed, stat err = %v", err)
	}
	if _, err := db.GetChunkedUpload(ctx, u.UploadID); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("expected upload record deleted, got err = %v", err)
	}

	// Read back committed blob via OpenStream and verify exact payload.
	rc, _, outCodec, err := store.OpenStream(ctx, targetSHA, false)
	if err != nil {
		t.Fatalf("OpenStream committed blob: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll committed blob: %v", err)
	}
	if outCodec != protocol.CodecIdentity || !bytes.Equal(got, payload) {
		t.Fatalf("committed blob payload mismatch (len got=%d want=%d)", len(got), len(payload))
	}
	assertDirEmpty(t, filepath.Join(root, "tmp"))
}

func TestChunkedUpload_CorruptFullChecksumAndRecovery(t *testing.T) {
	ctx := context.Background()
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	payload := bytes.Repeat([]byte("ALEMBIC_ARCHIVE_FRAME_"), 400)
	targetSHA := testutil.SHA256Hex(payload)
	const chunkSize int64 = 4096

	u, err := store.InitChunkedUpload(ctx, protocol.InitUploadRequest{
		TargetSHA256: targetSHA,
		TotalSize:    int64(len(payload)),
		ChunkSize:    chunkSize,
	})
	if err != nil {
		t.Fatalf("InitChunkedUpload: %v", err)
	}

	for i := 0; i < u.TotalChunks; i++ {
		start := int64(i) * chunkSize
		end := min(start+chunkSize, int64(len(payload)))
		part := append([]byte(nil), payload[start:end]...)
		checksum := testutil.SHA256Hex(part)
		if i == 1 {
			checksum = ""
			part[0] ^= 0xff // silently corrupt chunk 1 without per-chunk SHA
		}
		if err := store.PutChunk(ctx, u.UploadID, i, checksum, protocol.CodecIdentity, bytes.NewReader(part)); err != nil {
			t.Fatalf("PutChunk(%d): %v", i, err)
		}
	}

	if _, err := store.CommitChunkedUpload(ctx, u.UploadID); !errors.Is(err, protocol.ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch on commit, got %v", err)
	}
	assertDirEmpty(t, filepath.Join(root, "tmp"))

	remaining, err := db.GetChunkedUpload(ctx, u.UploadID)
	if err != nil || !slices.Equal(remaining.ReceivedChunks, []int{0, 2}) {
		t.Fatalf("wrong retry set: %+v, %v", remaining, err)
	}
	// Replace corrupted chunk 1 with valid bytes and commit successfully.
	validChunk1 := payload[chunkSize : chunkSize*2]
	if err := store.PutChunk(ctx, u.UploadID, 1, testutil.SHA256Hex(validChunk1), protocol.CodecIdentity, bytes.NewReader(validChunk1)); err != nil {
		t.Fatalf("repair PutChunk(1): %v", err)
	}
	meta, err := store.CommitChunkedUpload(ctx, u.UploadID)
	if err != nil {
		t.Fatalf("CommitChunkedUpload after repair: %v", err)
	}
	if meta.SHA256 != targetSHA {
		t.Fatalf("sha mismatch after repair: %s", meta.SHA256)
	}
}

func TestGC_GracePeriodQuotaAndCacheCleanup(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewFakeClock(time.Date(2026, 5, 3, 12, 0, 0, 0, time.UTC))
	db := newMemStore()
	root := t.TempDir()

	// Use incompressible-ish deterministic data so each blob occupies a known disk footprint.
	makeBlob := func(seed uint64, size int) ([]byte, string) {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		b := make([]byte, size)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b, testutil.SHA256Hex(b)
	}

	// Put 4 blobs (~4 KiB each) at t=0, t=1m, t=2m, t=3m; quota = 9 KiB so at least 2 must be evicted.
	store, err := New(Config{
		RootDir:      root,
		MaxDiskBytes: 9 * 1024,
		GracePeriod:  10 * time.Minute,
		Now:          clock.Now,
	}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	shas := make([]string, 4)
	for i := 0; i < 4; i++ {
		data, sha := makeBlob(uint64(i+1), 4096)
		shas[i] = sha
		if _, err := store.PutStream(ctx, sha, int64(len(data)), protocol.CodecIdentity, bytes.NewReader(data)); err != nil {
			t.Fatalf("PutStream %d: %v", i, err)
		}
		clock.Advance(1 * time.Minute)
	}

	// Pin oldest blob shas[0].
	if err := db.CreateJobWithTasksAndPins(ctx, protocol.Job{JobID: "job-1"}, nil, []string{shas[0]}); err != nil {
		t.Fatalf("pin shas[0]: %v", err)
	}

	// Within grace period: nothing evicted.
	reclaimed, deleted, err := store.RunGC(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunGC within grace: %v", err)
	}
	if reclaimed != 0 || deleted != 0 {
		t.Fatalf("expected 0 evictions within grace period, got reclaimed=%d deleted=%d", reclaimed, deleted)
	}

	// Advance past grace period for all 4 blobs.
	clock.Advance(15 * time.Minute)
	reclaimed, deleted, err = store.RunGC(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunGC over quota: %v", err)
	}
	if deleted != 2 || reclaimed <= 0 {
		t.Fatalf("expected 2 LRU unpinned blobs evicted, got deleted=%d reclaimed=%d", deleted, reclaimed)
	}

	// shas[0] (pinned) and shas[3] (newest) must remain; shas[1] and shas[2] (oldest unpinned) evicted.
	missing, present, err := store.CheckMissing(ctx, shas)
	if err != nil {
		t.Fatalf("CheckMissing: %v", err)
	}
	if !slices.Equal(present, []string{shas[0], shas[3]}) {
		t.Fatalf("present = %v, want [%s %s]", present, shas[0], shas[3])
	}
	if !slices.Equal(missing, []string{shas[1], shas[2]}) {
		t.Fatalf("missing = %v, want [%s %s]", missing, shas[1], shas[2])
	}

	// Release pin on shas[0] and run unconditional GC (MaxDiskBytes=0) -> remaining old blobs evicted.
	if err := db.ReleasePins(ctx, "job", "job-1"); err != nil {
		t.Fatalf("ReleasePins: %v", err)
	}

	// Materialize shas[3] first so an uncompressed cache/ file also exists and verify GC cleans both blobs/ and cache/.
	matManifest := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  "main.blend",
		BlenderVersion: "5.3.1",
		Entries: []protocol.ManifestEntry{
			{VirtualPath: "main.blend", SHA256: shas[3], SizeBytes: 4096, Category: "blend"},
		},
	}
	if _, err := store.MaterializeSandbox(ctx, matManifest, filepath.Join(root, "gc-mat-sb"), nil); err != nil {
		t.Fatalf("MaterializeSandbox shas[3]: %v", err)
	}
	if _, err := os.Stat(store.cachePath(shas[3])); err != nil {
		t.Fatalf("expected cache file for shas[3] before GC: %v", err)
	}
	// Advance past grace again because MaterializeSandbox touched shas[3].
	clock.Advance(15 * time.Minute)

	gcAllStore, err := New(Config{RootDir: root, MaxDiskBytes: 0, GracePeriod: 10 * time.Minute, Now: clock.Now}, db)
	if err != nil {
		t.Fatalf("New gcAllStore: %v", err)
	}
	reclaimed2, deleted2, err := gcAllStore.RunGC(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunGC all: %v", err)
	}
	if deleted2 != 2 || reclaimed2 <= 4096 {
		t.Fatalf("expected remaining 2 blobs + cache evicted, got deleted=%d reclaimed=%d", deleted2, reclaimed2)
	}
	if _, err := os.Stat(store.cachePath(shas[3])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cache file for shas[3] deleted by GC, stat err=%v", err)
	}
}

// pinInjectingStore wraps memStore to deterministically inject a concurrent job pin
// right before DeleteBlobIfUnpinned runs (the narrowest possible TOCTOU window).
type pinInjectingStore struct {
	*memStore
	targetSHA string
	injected  atomic.Bool
}

func (p *pinInjectingStore) DeleteBlobIfUnpinned(ctx context.Context, sha string) (bool, error) {
	if sha == p.targetSHA && p.injected.CompareAndSwap(false, true) {
		// Simulate a concurrent job submission pinning this blob right after SelectEvictableBlobs + HasBlobs!
		_ = p.CreateJobWithTasksAndPins(ctx, protocol.Job{JobID: "racy-job"}, nil, []string{sha})
	}
	return p.memStore.DeleteBlobIfUnpinned(ctx, sha)
}

func TestGC_AtomicPinRaceBetweenSelectAndDelete(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewFakeClock(time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC))
	baseDB := newMemStore()
	data := bytes.Repeat([]byte("RACE_PIN_PROTECTED_BLOB_"), 100)
	sha := testutil.SHA256Hex(data)

	hookDB := &pinInjectingStore{memStore: baseDB, targetSHA: sha}
	store, err := New(Config{
		RootDir:      t.TempDir(),
		MaxDiskBytes: 0,
		GracePeriod:  10 * time.Minute,
		Now:          clock.Now,
	}, hookDB)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := store.PutStream(ctx, sha, int64(len(data)), protocol.CodecIdentity, bytes.NewReader(data)); err != nil {
		t.Fatalf("PutStream: %v", err)
	}

	clock.Advance(20 * time.Minute)
	reclaimed, deleted, err := store.RunGC(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if !hookDB.injected.Load() {
		t.Fatalf("expected DeleteBlobIfUnpinned race hook to fire")
	}
	if deleted != 0 || reclaimed != 0 {
		t.Fatalf("expected 0 deletions when concurrent pin raced before DeleteBlobIfUnpinned, got deleted=%d reclaimed=%d", deleted, reclaimed)
	}
	// Backing file on disk MUST still exist and be readable!
	rc, _, _, err := store.OpenStream(ctx, sha, false)
	if err != nil {
		t.Fatalf("pinned blob must still be readable after aborted GC: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("blob bytes corrupted after aborted GC")
	}
}

func TestGC_ConcurrentPinStress(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	db := newMemStore()
	root := t.TempDir()

	// Use GracePeriod < 0 (zero grace) and MaxDiskBytes = 0 so GC aggressively attempts to evict every unpinned blob.
	store, err := New(Config{
		RootDir:      root,
		MaxDiskBytes: 0,
		GracePeriod:  -1,
		GCBatchLimit: 16,
		Now:          func() time.Time { return baseTime },
	}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const numBlobs = 32
	blobData := make([][]byte, numBlobs)
	blobSHAs := make([]string, numBlobs)
	for i := 0; i < numBlobs; i++ {
		data := bytes.Repeat([]byte(fmt.Sprintf("stress-blob-%02d-", i)), 128)
		sha := testutil.SHA256Hex(data)
		blobData[i] = data
		blobSHAs[i] = sha
		if _, err := store.PutStream(ctx, sha, int64(len(data)), protocol.CodecIdentity, bytes.NewReader(data)); err != nil {
			t.Fatalf("seed PutStream %d: %v", i, err)
		}
	}

	stressCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	var (
		wg             sync.WaitGroup
		pinnedChecks   atomic.Int64
		totalGCEvicted atomic.Int64
		reuploads      atomic.Int64
		violations     atomic.Int64
		firstErr       atomic.Value
	)
	recordErr := func(err error) {
		violations.Add(1)
		firstErr.CompareAndSwap(nil, err)
	}

	// 12 concurrent job-submission + pin + read + release goroutines.
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(workerIdx+101), 0xdeadbeef))
			iter := 0
			for stressCtx.Err() == nil {
				iter++
				idx := rng.IntN(numBlobs)
				sha := blobSHAs[idx]
				jobID := fmt.Sprintf("job-%d-%d", workerIdx, iter)

				// Attempt to atomically pin blob for a new job.
				err := db.CreateJobWithTasksAndPins(ctx, protocol.Job{JobID: jobID}, nil, []string{sha})
				if errors.Is(err, protocol.ErrNotFound) {
					// Blob was legitimately evicted while unpinned; re-upload it and continue.
					if _, perr := store.PutStream(ctx, sha, int64(len(blobData[idx])), protocol.CodecIdentity, bytes.NewReader(blobData[idx])); perr != nil {
						recordErr(fmt.Errorf("re-upload %s: %w", sha, perr))
						return
					}
					reuploads.Add(1)
					continue
				}
				if err != nil {
					recordErr(fmt.Errorf("pin %s: %w", sha, err))
					return
				}

				// While pinned, backing file MUST exist and stream back exact verified bytes!
				rc, _, _, oerr := store.OpenStream(ctx, sha, false)
				if oerr != nil {
					_ = db.ReleasePins(ctx, "job", jobID)
					recordErr(fmt.Errorf("USE-AFTER-DELETE: pinned blob %s failed OpenStream: %w", sha, oerr))
					return
				}
				got, rerr := io.ReadAll(rc)
				_ = rc.Close()
				if rerr != nil || !bytes.Equal(got, blobData[idx]) {
					_ = db.ReleasePins(ctx, "job", jobID)
					recordErr(fmt.Errorf("pinned blob %s corrupted read: err=%v len=%d", sha, rerr, len(got)))
					return
				}

				// Yield briefly while still pinned so GC goroutines race against this pin!
				runtime.Gosched()
				if _, serr := os.Stat(store.BlobPath(sha)); serr != nil {
					_ = db.ReleasePins(ctx, "job", jobID)
					recordErr(fmt.Errorf("USE-AFTER-DELETE: pinned blob %s vanished on disk: %w", sha, serr))
					return
				}

				pinnedChecks.Add(1)
				if err := db.ReleasePins(ctx, "job", jobID); err != nil {
					recordErr(fmt.Errorf("release pin %s: %w", jobID, err))
					return
				}
			}
		}(g)
	}

	// 4 concurrent GC goroutines continuously sweeping unpinned blobs.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for stressCtx.Err() == nil {
				_, deleted, gerr := store.RunGC(ctx, baseTime.Add(time.Minute))
				if gerr != nil {
					recordErr(fmt.Errorf("RunGC error: %w", gerr))
					return
				}
				totalGCEvicted.Add(int64(deleted))
				runtime.Gosched()
			}
		}()
	}

	wg.Wait()

	if v := violations.Load(); v > 0 {
		t.Fatalf("detected %d pin-safety violations; first error: %v", v, firstErr.Load())
	}
	if pinnedChecks.Load() == 0 {
		t.Fatalf("expected non-zero verified pinned reads during stress")
	}
	if totalGCEvicted.Load() == 0 {
		t.Fatalf("expected GC to evict at least some unpinned blobs during stress")
	}
	t.Logf("pin-GC stress OK: pinnedChecks=%d gcEvicted=%d reuploads=%d violations=0",
		pinnedChecks.Load(), totalGCEvicted.Load(), reuploads.Load())
}

func TestMaterializeSandbox_ValidationCoWAndSharedMounts(t *testing.T) {
	ctx := context.Background()
	db := newMemStore()
	root := t.TempDir()

	store, err := New(Config{RootDir: root}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	manifest, blobs := testutil.SampleManifest(t)
	// Add a third large VDB asset, a duplicate-SHA entry, and a fourth identity-stored blob.
	vdbData := bytes.Repeat([]byte("OPENVDB_SMOKE_FRAME_0001_"), 256)
	vdbSHA := testutil.SHA256Hex(vdbData)
	blobs[vdbSHA] = vdbData
	manifest.Entries = append(manifest.Entries,
		protocol.ManifestEntry{
			VirtualPath: "cas/vdb/smoke_0001.vdb",
			SHA256:      vdbSHA,
			SizeBytes:   int64(len(vdbData)),
			Category:    "vdb",
		},
		protocol.ManifestEntry{
			VirtualPath: "cas/vdb/smoke_alias.vdb",
			SHA256:      vdbSHA,
			SizeBytes:   int64(len(vdbData)),
			Category:    "vdb",
		},
	)

	for sha, data := range blobs {
		if _, err := store.PutStream(ctx, sha, int64(len(data)), protocol.CodecIdentity, bytes.NewReader(data)); err != nil {
			t.Fatalf("PutStream %s: %v", sha, err)
		}
	}

	// Store an identity-codec blob via a store with DisableCompression=true sharing the same root & db.
	idStore, err := New(Config{RootDir: root, DisableCompression: true}, db)
	if err != nil {
		t.Fatalf("New identity store: %v", err)
	}
	ocioData := []byte("ocio_profile_version: 2\nroles:\n  default: Linear\n")
	ocioSHA := testutil.SHA256Hex(ocioData)
	if _, err := idStore.PutStream(ctx, ocioSHA, int64(len(ocioData)), protocol.CodecIdentity, bytes.NewReader(ocioData)); err != nil {
		t.Fatalf("PutStream identity ocio: %v", err)
	}
	manifest.Entries = append(manifest.Entries, protocol.ManifestEntry{
		VirtualPath: "cas/ocio/config.ocio",
		SHA256:      ocioSHA,
		SizeBytes:   int64(len(ocioData)),
		Category:    "ocio",
	})

	// 1. Validation rejections: path traversal, case collision, invalid SHA, reserved .rayflock_tx.
	badTraversal := manifest
	badTraversal.Entries = append(slices.Clone(manifest.Entries), protocol.ManifestEntry{
		VirtualPath: "../escape.txt",
		SHA256:      vdbSHA,
		SizeBytes:   int64(len(vdbData)),
	})
	if _, err := store.MaterializeSandbox(ctx, badTraversal, filepath.Join(t.TempDir(), "s1"), nil); !errors.Is(err, protocol.ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for traversal, got %v", err)
	}

	badCase := manifest
	badCase.Entries = append(slices.Clone(manifest.Entries), protocol.ManifestEntry{
		VirtualPath: "CAS/TEX/ALBEDO.PNG",
		SHA256:      vdbSHA,
		SizeBytes:   int64(len(vdbData)),
	})
	if _, err := store.MaterializeSandbox(ctx, badCase, filepath.Join(t.TempDir(), "s2"), nil); !errors.Is(err, protocol.ErrPathCaseCollision) {
		t.Fatalf("expected ErrPathCaseCollision, got %v", err)
	}

	badTX := manifest
	badTX.Entries = append(slices.Clone(manifest.Entries), protocol.ManifestEntry{
		VirtualPath: ".rayflock_tx/conflict.tx",
		SHA256:      vdbSHA,
		SizeBytes:   int64(len(vdbData)),
	})
	if _, err := store.MaterializeSandbox(ctx, badTX, filepath.Join(t.TempDir(), "s3"), nil); !errors.Is(err, protocol.ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath for .rayflock_tx collision, got %v", err)
	}

	// 2. Materialize valid manifest into sandbox1 (cold cache) and sandbox2 (warm cache CoW).
	sandbox1 := filepath.Join(root, "sandboxes", "sb1")
	blendPath1, err := store.MaterializeSandbox(ctx, manifest, sandbox1, nil)
	if err != nil {
		t.Fatalf("MaterializeSandbox(sb1): %v", err)
	}
	if !filepath.IsAbs(blendPath1) || blendPath1 != filepath.Join(sandbox1, "main.blend") {
		t.Fatalf("unexpected blendPath = %q", blendPath1)
	}

	// Verify .rayflock_tx exists and is writable.
	txProbe := filepath.Join(sandbox1, ".rayflock_tx", "probe.tx")
	if err := os.WriteFile(txProbe, []byte("tx-cache"), 0o644); err != nil {
		t.Fatalf(".rayflock_tx not writable: %v", err)
	}

	// Verify every materialized file matches its exact SHA-256.
	for _, e := range manifest.Entries {
		p := filepath.Join(sandbox1, filepath.FromSlash(e.VirtualPath))
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile materialized %s: %v", p, err)
		}
		if gotSHA := testutil.SHA256Hex(got); gotSHA != e.SHA256 {
			t.Fatalf("materialized %s sha=%s want=%s", e.VirtualPath, gotSHA, e.SHA256)
		}
	}

	// Second materialization hits warm uncompressed cache; identity-stored ocio clones directly without cache/.
	sandbox2 := filepath.Join(root, "sandboxes", "sb2")
	blendPath2, err := store.MaterializeSandbox(ctx, manifest, sandbox2, nil)
	if err != nil {
		t.Fatalf("MaterializeSandbox(sb2): %v", err)
	}
	if blendPath2 != filepath.Join(sandbox2, "main.blend") {
		t.Fatalf("unexpected blendPath2 = %q", blendPath2)
	}
	if _, err := os.Stat(store.cachePath(ocioSHA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected identity-stored blob to clone directly without cache/ copy, stat err=%v", err)
	}
	// Re-materializing into an already-populated sandboxDir must replace existing files cleanly.
	if _, err := store.MaterializeSandbox(ctx, manifest, sandbox2, nil); err != nil {
		t.Fatalf("re-MaterializeSandbox(sb2): %v", err)
	}

	// 3. Shared mount materialization + path traversal defense on SharedHint.
	sharedRoot := t.TempDir()
	hdriBytes := bytes.Repeat([]byte("EXR_STUDIO_HDRI_MAP_"), 128)
	hdriPath, hdriSHA := testutil.WriteTempFile(t, sharedRoot, filepath.Join("env", "studio.exr"), hdriBytes)
	_ = hdriPath

	sharedManifest := manifest
	sharedManifest.Entries = append(slices.Clone(manifest.Entries), protocol.ManifestEntry{
		VirtualPath: "cas/env/studio.exr",
		SHA256:      hdriSHA, // NOT uploaded to CAS! Must resolve via sharedMounts.
		SizeBytes:   int64(len(hdriBytes)),
		Category:    "image",
		SharedHint:  "studio_nas/env/studio.exr",
	})
	sandbox3 := filepath.Join(root, "sandboxes", "sb3")
	if _, err := store.MaterializeSandbox(ctx, sharedManifest, sandbox3, map[string]string{
		"studio_nas": sharedRoot,
	}); err != nil {
		t.Fatalf("MaterializeSandbox with shared mount: %v", err)
	}
	gotHDRI, err := os.ReadFile(filepath.Join(sandbox3, "cas", "env", "studio.exr"))
	if err != nil {
		t.Fatalf("read shared materialized hdri: %v", err)
	}
	if !bytes.Equal(gotHDRI, hdriBytes) {
		t.Fatalf("shared mount file mismatch")
	}

	// Path traversal in SharedHint must NOT read outside sharedRoot (falls back to CAS -> ErrNotFound).
	escapeManifest := manifest
	escapeManifest.Entries = append(slices.Clone(manifest.Entries), protocol.ManifestEntry{
		VirtualPath: "cas/env/evil.exr",
		SHA256:      hdriSHA,
		SizeBytes:   0,
		Category:    "image",
		SharedHint:  "studio_nas/../../etc/hosts",
	})
	if _, err := store.MaterializeSandbox(ctx, escapeManifest, filepath.Join(root, "sandboxes", "sb4"), map[string]string{
		"studio_nas": sharedRoot,
	}); !errors.Is(err, protocol.ErrNotFound) {
		t.Fatalf("expected traversal SharedHint to be rejected and fall back to CAS ErrNotFound, got %v", err)
	}
}

func TestConcurrentZstdPoolSafety(t *testing.T) {
	ctx := context.Background()
	db := newMemStore()
	store, err := New(Config{RootDir: t.TempDir()}, db)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const workers = 16
	const iters = 15
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				raw := bytes.Repeat([]byte(fmt.Sprintf("worker-%02d-iter-%02d-payload-", id, i)), 64+i*3)
				sha := testutil.SHA256Hex(raw)
				codec := protocol.CodecIdentity
				var reader io.Reader = bytes.NewReader(raw)
				if (id+i)%2 == 1 {
					codec = protocol.CodecZstd
					reader = bytes.NewReader(compressZstd(t, raw))
				}
				if _, err := store.PutStream(ctx, sha, int64(len(raw)), codec, reader); err != nil {
					errCh <- fmt.Errorf("PutStream: %w", err)
					return
				}
				rc, _, _, err := store.OpenStream(ctx, sha, false)
				if err != nil {
					errCh <- fmt.Errorf("OpenStream: %w", err)
					return
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil || !bytes.Equal(got, raw) {
					errCh <- fmt.Errorf("OpenStream verify mismatch: err=%v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent zstd pool error: %v", e)
	}
}
