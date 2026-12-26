// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func uploadIDForSHA(sha string) string {
	return "upl_" + sha
}

func validateUploadID(id string) error {
	if id == "" || id == "." || len(id) > 128 {
		return fmt.Errorf("%w: invalid upload_id", protocol.ErrInvalidRequest)
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, `/\:`) {
		return fmt.Errorf("%w: illegal characters in upload_id %q", protocol.ErrInvalidPath, id)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] == 0x7f {
			return fmt.Errorf("%w: control character in upload_id", protocol.ErrInvalidPath)
		}
	}
	return nil
}

func expectedChunkSize(u protocol.ChunkedUpload, chunkIdx int) int64 {
	if chunkIdx == u.TotalChunks-1 {
		return u.TotalSize - int64(u.TotalChunks-1)*u.ChunkSize
	}
	return u.ChunkSize
}

func insertSortedUniqueInt(slice []int, v int) []int {
	idx, found := slices.BinarySearch(slice, v)
	if found {
		return slice
	}
	out := make([]int, len(slice)+1)
	copy(out[:idx], slice[:idx])
	out[idx] = v
	copy(out[idx+1:], slice[idx:])
	return out
}

func normalizeChunkIndices(indices []int, totalChunks int) []int {
	if len(indices) == 0 {
		return []int{}
	}
	cp := make([]int, 0, len(indices))
	for _, idx := range indices {
		if idx >= 0 && idx < totalChunks {
			cp = append(cp, idx)
		}
	}
	slices.Sort(cp)
	return slices.Compact(cp)
}

func validGeometry(u protocol.ChunkedUpload) bool {
	return u.TotalSize > 0 && u.ChunkSize > 0 && u.ChunkSize < math.MaxInt64 &&
		u.TotalChunks > 0 && u.TotalChunks <= maxChunkedUploadParts &&
		int64(u.TotalChunks) == 1+(u.TotalSize-1)/u.ChunkSize &&
		(u.Codec == protocol.CodecIdentity || u.Codec == protocol.CodecZstd)
}

func sameGeometry(a, b protocol.ChunkedUpload) bool {
	return a.TargetSHA256 == b.TargetSHA256 && a.TotalSize == b.TotalSize &&
		a.ChunkSize == b.ChunkSize && a.TotalChunks == b.TotalChunks && a.Codec == b.Codec
}

// Caller holds the per-upload lock. Codec describes upload geometry; each
// request may independently use identity or zstd transport.
func (s *FSStore) activeUpload(ctx context.Context, id string) (protocol.ChunkedUpload, error) {
	u, err := s.db.GetChunkedUpload(ctx, id)
	if err != nil {
		return u, err
	}
	if !s.now().Before(u.ExpiresAt) {
		return u, fmt.Errorf("%w: upload %s expired", protocol.ErrNotFound, id)
	}
	if !validGeometry(u) || !protocol.IsValidSHA256Hex(u.TargetSHA256) || u.UploadID != id || uploadIDForSHA(u.TargetSHA256) != id {
		return u, fmt.Errorf("%w: inconsistent upload geometry", protocol.ErrInvalidRequest)
	}
	return u, nil
}

// InitChunkedUpload resumes only a live upload with the same geometry.
func (s *FSStore) InitChunkedUpload(ctx context.Context, req protocol.InitUploadRequest) (protocol.ChunkedUpload, error) {
	if err := ctx.Err(); err != nil {
		return protocol.ChunkedUpload{}, err
	}
	if !protocol.IsValidSHA256Hex(req.TargetSHA256) || req.TotalSize <= 0 || req.ChunkSize < 0 {
		return protocol.ChunkedUpload{}, protocol.ErrInvalidRequest
	}
	id := uploadIDForSHA(req.TargetSHA256)
	s.lockUpload(id)
	defer s.unlockUpload(id)
	now := s.now()
	old, err := s.db.GetChunkedUpload(ctx, id)
	if err != nil && !errors.Is(err, protocol.ErrNotFound) {
		return protocol.ChunkedUpload{}, err
	}
	live := err == nil && now.Before(old.ExpiresAt) && validGeometry(old)
	if req.ChunkSize == 0 {
		req.ChunkSize = s.cfg.DefaultChunkSize
		if live {
			req.ChunkSize = old.ChunkSize
		}
	}
	if req.Codec == "" {
		req.Codec = protocol.CodecZstd
		if live {
			req.Codec = old.Codec
		}
	}
	if req.Codec != protocol.CodecIdentity && req.Codec != protocol.CodecZstd {
		return protocol.ChunkedUpload{}, protocol.ErrUnsupportedCodec
	}
	u := protocol.ChunkedUpload{
		UploadID: id, TargetSHA256: req.TargetSHA256, TotalSize: req.TotalSize, ChunkSize: req.ChunkSize,
		TotalChunks: int(1 + (req.TotalSize-1)/req.ChunkSize), ReceivedChunks: []int{},
		Codec: req.Codec, ExpiresAt: now.Add(s.cfg.UploadTTL), CreatedAt: now,
	}
	if !validGeometry(u) {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: invalid upload geometry", protocol.ErrInvalidRequest)
	}

	resume := live && sameGeometry(old, u)
	if resume {
		u.CreatedAt = old.CreatedAt
		for _, idx := range normalizeChunkIndices(old.ReceivedChunks, u.TotalChunks) {
			fi, err := os.Lstat(s.chunkPath(id, idx))
			if err == nil && fi.Mode().IsRegular() && fi.Size() == expectedChunkSize(u, idx) {
				u.ReceivedChunks = append(u.ReceivedChunks, idx)
			}
		}
	} else if err := os.RemoveAll(s.uploadDir(id)); err != nil {
		return protocol.ChunkedUpload{}, fmt.Errorf("reset upload %s: %w", id, err)
	}
	if err := os.MkdirAll(s.uploadDir(id), 0o755); err != nil {
		return protocol.ChunkedUpload{}, fmt.Errorf("create upload dir: %w", err)
	}
	if err := s.db.UpsertChunkedUpload(ctx, u); err != nil {
		return protocol.ChunkedUpload{}, fmt.Errorf("persist upload %s: %w", id, err)
	}
	s.mediaMu.Lock()
	if !resume {
		delete(s.uploadMediaTypes, id)
	}
	if req.MediaType != "" {
		s.uploadMediaTypes[id] = req.MediaType
	}
	s.mediaMu.Unlock()
	return u, nil
}

// PutChunk validates, optionally decompresses, checksum-verifies, and atomically writes
// a single indexed chunk, updating ReceivedChunks idempotently in Store.
func (s *FSStore) PutChunk(
	ctx context.Context,
	uploadID string,
	chunkIdx int,
	chunkSHA string,
	codec protocol.Codec,
	r io.Reader,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateUploadID(uploadID); err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("%w: nil chunk reader", protocol.ErrInvalidRequest)
	}
	if chunkSHA != "" && !protocol.IsValidSHA256Hex(chunkSHA) {
		return fmt.Errorf("%w: invalid chunk sha256 %q", protocol.ErrInvalidRequest, chunkSHA)
	}
	inCodec, err := normalizeInputCodec(codec)
	if err != nil {
		return err
	}

	// Keep network reads outside the lock, then fence a re-init at install.
	s.lockUpload(uploadID)
	u, err := s.activeUpload(ctx, uploadID)
	s.unlockUpload(uploadID)
	if err != nil {
		return err
	}
	if chunkIdx < 0 || chunkIdx >= u.TotalChunks {
		return fmt.Errorf("%w: chunk index %d out of range [0,%d)", protocol.ErrInvalidRequest, chunkIdx, u.TotalChunks)
	}

	wantSize := expectedChunkSize(u, chunkIdx)

	tmpFile, tmpPath, err := s.createTempFile("chunk")
	if err != nil {
		return err
	}
	keepTmp := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	cr := &ctxReader{ctx: ctx, r: r}
	var src io.Reader = cr
	var dec *zstd.Decoder
	if inCodec == protocol.CodecZstd {
		dec, err = s.getDecoder(cr)
		if err != nil {
			return fmt.Errorf("acquire zstd decoder: %w", err)
		}
		src = dec
	}

	hasher := sha256.New()
	bw := bufio.NewWriterSize(tmpFile, streamBufSize)
	written, copyErr := s.copyWithPool(io.MultiWriter(hasher, bw), io.LimitReader(src, wantSize+1))
	if dec != nil {
		s.putDecoder(dec, copyErr == nil)
	}
	if copyErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: read chunk %d: %v", protocol.ErrInvalidRequest, chunkIdx, copyErr)
	}

	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush chunk temp file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync chunk temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return fmt.Errorf("close chunk temp file: %w", err)
	}
	tmpFile = nil

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if chunkSHA != "" && actualSHA != chunkSHA {
		return fmt.Errorf("%w: chunk %d sha %s != %s", protocol.ErrChecksumMismatch, chunkIdx, actualSHA, chunkSHA)
	}
	if written != wantSize {
		return fmt.Errorf("%w: chunk %d size %d != expected %d", protocol.ErrChecksumMismatch, chunkIdx, written, wantSize)
	}

	// Atomically install chunk and perform read-modify-write on ReceivedChunks under uploadLock.
	s.lockUpload(uploadID)
	defer s.unlockUpload(uploadID)

	latest, err := s.activeUpload(ctx, uploadID)
	if err != nil {
		return err
	}
	if !sameGeometry(latest, u) || !latest.CreatedAt.Equal(u.CreatedAt) {
		return fmt.Errorf("%w: upload changed during chunk transfer", protocol.ErrConflict)
	}

	dst := s.chunkPath(uploadID, chunkIdx)
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("install chunk %d: %w", chunkIdx, err)
	}
	keepTmp = true
	// Persist the ingest digest even without a client checksum. Mark locally
	// computed digests so a bad upload can be distinguished from disk damage.
	if chunkSHA == "" {
		actualSHA = "?" + actualSHA
	}
	if err := writeFileAtomic(dst+".sha256", func(w io.Writer) error {
		_, err := io.WriteString(w, actualSHA)
		return err
	}); err != nil {
		return s.rejectChunks(ctx, latest, []int{chunkIdx}, err)
	}

	latest.ReceivedChunks = insertSortedUniqueInt(normalizeChunkIndices(latest.ReceivedChunks, latest.TotalChunks), chunkIdx)
	if err := s.db.UpsertChunkedUpload(ctx, latest); err != nil {
		return fmt.Errorf("update upload %s received chunks: %w", uploadID, err)
	}
	return nil
}

// CommitChunkedUpload verifies all chunks 0..TotalChunks-1 are present, streams them in order
// into a Zstd-compressed CAS blob while verifying the full uncompressed TargetSHA256,
// atomically installs the blob, records metadata, and cleans up the upload session.
func (s *FSStore) CommitChunkedUpload(ctx context.Context, uploadID string) (protocol.BlobMeta, error) {
	if err := ctx.Err(); err != nil {
		return protocol.BlobMeta{}, err
	}
	if err := validateUploadID(uploadID); err != nil {
		return protocol.BlobMeta{}, err
	}

	s.lockUpload(uploadID)
	defer s.unlockUpload(uploadID)

	u, err := s.activeUpload(ctx, uploadID)
	if err != nil {
		return protocol.BlobMeta{}, err
	}
	u.ReceivedChunks = normalizeChunkIndices(u.ReceivedChunks, u.TotalChunks)
	if len(u.ReceivedChunks) != u.TotalChunks {
		return protocol.BlobMeta{}, fmt.Errorf("%w: received %d of %d chunks", protocol.ErrInvalidRequest, len(u.ReceivedChunks), u.TotalChunks)
	}
	var bad, unverified []int
	for _, i := range u.ReceivedChunks {
		fi, err := os.Lstat(s.chunkPath(uploadID, i))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return protocol.BlobMeta{}, err
		}
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != expectedChunkSize(u, i) {
			bad = append(bad, i)
		}
	}
	if len(bad) != 0 {
		return protocol.BlobMeta{}, s.rejectChunks(ctx, u, bad, protocol.ErrChecksumMismatch)
	}

	tmpFile, tmpPath, err := s.createTempFile("commit")
	if err != nil {
		return protocol.BlobMeta{}, err
	}
	keepTmp := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	bw := bufio.NewWriterSize(tmpFile, streamBufSize)
	cw := &countingWriter{w: bw}

	var (
		totalUncompressed int64
		compressedSize    int64
		storedCodec       protocol.Codec
	)

	storeZstd := s.shouldCompressIdentity(u.TotalSize)
	var outWriter io.Writer
	var enc *zstd.Encoder
	if storeZstd {
		enc, err = s.getEncoder(cw)
		if err != nil {
			return protocol.BlobMeta{}, fmt.Errorf("acquire zstd encoder: %w", err)
		}
		outWriter = io.MultiWriter(hasher, enc)
		storedCodec = protocol.CodecZstd
	} else {
		outWriter = io.MultiWriter(hasher, cw)
		storedCodec = protocol.CodecIdentity
	}

	var streamErr error
	for i := 0; i < u.TotalChunks; i++ {
		if err := ctx.Err(); err != nil {
			streamErr = err
			break
		}
		cf, oerr := os.Open(s.chunkPath(uploadID, i))
		if oerr != nil {
			streamErr = fmt.Errorf("open chunk %d: %w", i, oerr)
			break
		}
		part := sha256.New()
		n, cerr := s.copyWithPool(io.MultiWriter(outWriter, part), &ctxReader{ctx: ctx, r: cf})
		closeErr := cf.Close()
		if cerr != nil {
			streamErr = fmt.Errorf("stream chunk %d: %w", i, cerr)
			break
		}
		if closeErr != nil {
			streamErr = fmt.Errorf("close chunk %d: %w", i, closeErr)
			break
		}
		digest, err := os.ReadFile(s.chunkPath(uploadID, i) + ".sha256")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			streamErr = err
			break
		}
		// Old uploads may predate the digest sidecars.
		if err != nil || strings.HasPrefix(string(digest), "?") {
			unverified = append(unverified, i)
		}
		if n != expectedChunkSize(u, i) || (err == nil && strings.TrimPrefix(string(digest), "?") != hex.EncodeToString(part.Sum(nil))) {
			bad = append(bad, i)
		}
		totalUncompressed += n
	}

	if enc != nil {
		closeErr := enc.Close()
		s.putEncoder(enc, streamErr == nil && closeErr == nil)
		if streamErr == nil && closeErr != nil {
			streamErr = fmt.Errorf("finalize zstd commit: %w", closeErr)
		}
	}
	if streamErr != nil {
		return protocol.BlobMeta{}, streamErr
	}

	if err := bw.Flush(); err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("flush committed blob: %w", err)
	}
	compressedSize = cw.n

	if err := tmpFile.Sync(); err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("sync committed blob: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return protocol.BlobMeta{}, fmt.Errorf("close committed blob: %w", err)
	}
	tmpFile = nil

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != u.TargetSHA256 || totalUncompressed != u.TotalSize {
		// If the disk bytes are intact, a whole-file digest cannot identify
		// which client bytes were wrong. Retry unchecked chunks first.
		if len(bad) == 0 {
			bad = unverified
		}
		if len(bad) == 0 {
			bad = u.ReceivedChunks
		}
		return protocol.BlobMeta{}, s.rejectChunks(ctx, u, bad, protocol.ErrChecksumMismatch)
	}

	s.mediaMu.RLock()
	mediaType := s.uploadMediaTypes[uploadID]
	s.mediaMu.RUnlock()
	if mediaType == "" {
		mediaType = DefaultMediaType
	}

	s.lockSHA(u.TargetSHA256)
	meta, err := s.installVerifiedBlobLocked(
		ctx,
		u.TargetSHA256,
		tmpPath,
		totalUncompressed,
		compressedSize,
		storedCodec,
		mediaType,
	)
	s.unlockSHA(u.TargetSHA256)
	if err != nil {
		return protocol.BlobMeta{}, err
	}
	keepTmp = true

	return meta, s.removeUpload(ctx, uploadID)
}

// rejectChunks runs under the upload lock. Keep the rest of the upload resumable.
func (s *FSStore) rejectChunks(ctx context.Context, u protocol.ChunkedUpload, bad []int, cause error) error {
	rejected := make(map[int]bool, len(bad))
	for _, idx := range bad {
		rejected[idx] = true
	}
	u.ReceivedChunks = slices.DeleteFunc(slices.Clone(u.ReceivedChunks), func(i int) bool { return rejected[i] })
	err := s.db.UpsertChunkedUpload(ctx, u)
	for _, idx := range bad {
		path := s.chunkPath(u.UploadID, idx)
		for _, file := range []string{path, path + ".sha256"} {
			if e := os.Remove(file); e != nil && !errors.Is(e, os.ErrNotExist) {
				err = errors.Join(err, e)
			}
		}
	}
	return errors.Join(fmt.Errorf("%w: rejected %d chunk(s), first index %d", cause, len(bad), bad[0]), err)
}

// Caller holds the upload lock.
func (s *FSStore) removeUpload(ctx context.Context, id string) error {
	if err := os.RemoveAll(s.uploadDir(id)); err != nil {
		return err
	}
	if err := s.db.DeleteChunkedUpload(ctx, id); err != nil && !errors.Is(err, protocol.ErrNotFound) {
		return err
	}
	s.mediaMu.Lock()
	delete(s.uploadMediaTypes, id)
	s.mediaMu.Unlock()
	return nil
}

// SweepExpiredUploads also cleans up orphan staging directories. Recheck each
// record under the same lock as Init, PutChunk installation, and Commit.
func (s *FSStore) SweepExpiredUploads(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.IsZero() {
		now = s.now()
	}
	dirs, err := os.ReadDir(s.uploadsDir)
	if err != nil {
		return err
	}
	ids := make(map[string]bool)
	for _, d := range dirs {
		if d.IsDir() && strings.HasPrefix(d.Name(), "upl_") && protocol.IsValidSHA256Hex(strings.TrimPrefix(d.Name(), "upl_")) {
			ids[d.Name()] = true
		}
	}
	if db, ok := s.db.(interface {
		ExpiredUploadIDs(context.Context, time.Time) ([]string, error)
	}); ok {
		expired, err := db.ExpiredUploadIDs(ctx, now)
		if err != nil {
			return err
		}
		for _, id := range expired {
			if err := validateUploadID(id); err != nil {
				return err
			}
			ids[id] = true
		}
	}
	for id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.lockUpload(id)
		u, err := s.db.GetChunkedUpload(ctx, id)
		if errors.Is(err, protocol.ErrNotFound) || (err == nil && !now.Before(u.ExpiresAt)) {
			err = s.removeUpload(ctx, id)
		}
		s.unlockUpload(id)
		if err != nil {
			return err
		}
	}
	return nil
}
