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
	"os"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func uploadIDForSHA(sha string) string {
	return "upl_" + sha
}

func validateUploadID(id string) error {
	if id == "" || len(id) > 128 {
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

// InitChunkedUpload initializes a resumable chunked upload session for a large asset,
// or resumes an existing unexpired upload targeting the same TargetSHA256.
func (s *FSStore) InitChunkedUpload(ctx context.Context, req protocol.InitUploadRequest) (protocol.ChunkedUpload, error) {
	if err := ctx.Err(); err != nil {
		return protocol.ChunkedUpload{}, err
	}
	if !protocol.IsValidSHA256Hex(req.TargetSHA256) {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: invalid target_sha256 %q", protocol.ErrInvalidRequest, req.TargetSHA256)
	}
	if req.TotalSize <= 0 {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: total_size must be positive", protocol.ErrInvalidRequest)
	}
	if req.ChunkSize < 0 {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: chunk_size must be non-negative", protocol.ErrInvalidRequest)
	}

	chunkSize := req.ChunkSize
	if chunkSize == 0 {
		chunkSize = s.cfg.DefaultChunkSize
	}

	codec := req.Codec
	if codec == "" {
		codec = protocol.CodecZstd
	}
	if codec != protocol.CodecIdentity && codec != protocol.CodecZstd {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: %q", protocol.ErrUnsupportedCodec, codec)
	}

	totalChunks64 := req.TotalSize / chunkSize
	if req.TotalSize%chunkSize != 0 {
		totalChunks64++
	}
	if totalChunks64 <= 0 || totalChunks64 > maxChunkedUploadParts {
		return protocol.ChunkedUpload{}, fmt.Errorf("%w: total_chunks %d out of bounds", protocol.ErrInvalidRequest, totalChunks64)
	}

	uploadID := uploadIDForSHA(req.TargetSHA256)
	s.lockUpload(uploadID)
	defer s.unlockUpload(uploadID)

	if req.MediaType != "" {
		s.mediaMu.Lock()
		s.uploadMediaTypes[uploadID] = req.MediaType
		s.mediaMu.Unlock()
	}

	now := s.now()
	existing, err := s.db.GetChunkedUpload(ctx, uploadID)
	if err == nil {
		sameGeometry := existing.TargetSHA256 == req.TargetSHA256 &&
			existing.TotalSize == req.TotalSize &&
			(req.ChunkSize == 0 || existing.ChunkSize == chunkSize)
		notExpired := existing.ExpiresAt.IsZero() || !now.After(existing.ExpiresAt)
		if sameGeometry && notExpired {
			if err := os.MkdirAll(s.uploadDir(uploadID), 0o755); err != nil {
				return protocol.ChunkedUpload{}, fmt.Errorf("ensure upload dir: %w", err)
			}
			// Keep only chunks that still have intact files on disk.
			presentOnDisk := make([]int, 0, len(existing.ReceivedChunks))
			for _, idx := range normalizeChunkIndices(existing.ReceivedChunks, existing.TotalChunks) {
				fi, serr := os.Stat(s.chunkPath(uploadID, idx))
				if serr == nil && fi.Mode().IsRegular() && fi.Size() == expectedChunkSize(existing, idx) {
					presentOnDisk = append(presentOnDisk, idx)
				}
			}
			existing.ReceivedChunks = presentOnDisk
			existing.ExpiresAt = now.Add(s.cfg.UploadTTL)
			if err := s.db.UpsertChunkedUpload(ctx, existing); err != nil {
				return protocol.ChunkedUpload{}, fmt.Errorf("refresh resumed upload: %w", err)
			}
			return existing, nil
		}
		// Expired or incompatible chunk geometry: wipe stale directory and restart.
		_ = os.RemoveAll(s.uploadDir(uploadID))
	} else if !errors.Is(err, protocol.ErrNotFound) {
		return protocol.ChunkedUpload{}, fmt.Errorf("lookup upload %s: %w", uploadID, err)
	}

	if err := os.MkdirAll(s.uploadDir(uploadID), 0o755); err != nil {
		return protocol.ChunkedUpload{}, fmt.Errorf("create upload dir: %w", err)
	}

	u := protocol.ChunkedUpload{
		UploadID:       uploadID,
		TargetSHA256:   req.TargetSHA256,
		TotalSize:      req.TotalSize,
		ChunkSize:      chunkSize,
		TotalChunks:    int(totalChunks64),
		ReceivedChunks: []int{},
		Codec:          codec,
		ExpiresAt:      now.Add(s.cfg.UploadTTL),
		CreatedAt:      now,
	}
	if err := s.db.UpsertChunkedUpload(ctx, u); err != nil {
		_ = os.RemoveAll(s.uploadDir(uploadID))
		return protocol.ChunkedUpload{}, fmt.Errorf("persist upload %s: %w", uploadID, err)
	}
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

	u, err := s.db.GetChunkedUpload(ctx, uploadID)
	if err != nil {
		return fmt.Errorf("get upload %s: %w", uploadID, err)
	}
	if !u.ExpiresAt.IsZero() && s.now().After(u.ExpiresAt) {
		return fmt.Errorf("%w: upload %s expired", protocol.ErrNotFound, uploadID)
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

	if chunkSHA != "" {
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if actualSHA != chunkSHA {
			return fmt.Errorf("%w: chunk %d sha %s != %s", protocol.ErrChecksumMismatch, chunkIdx, actualSHA, chunkSHA)
		}
	}
	if written != wantSize {
		return fmt.Errorf("%w: chunk %d size %d != expected %d", protocol.ErrChecksumMismatch, chunkIdx, written, wantSize)
	}

	// Atomically install chunk and perform read-modify-write on ReceivedChunks under uploadLock.
	s.lockUpload(uploadID)
	defer s.unlockUpload(uploadID)

	latest, err := s.db.GetChunkedUpload(ctx, uploadID)
	if err != nil {
		return fmt.Errorf("reload upload %s: %w", uploadID, err)
	}
	if !latest.ExpiresAt.IsZero() && s.now().After(latest.ExpiresAt) {
		return fmt.Errorf("%w: upload %s expired", protocol.ErrNotFound, uploadID)
	}
	if chunkIdx < 0 || chunkIdx >= latest.TotalChunks {
		return fmt.Errorf("%w: chunk index %d out of range [0,%d)", protocol.ErrInvalidRequest, chunkIdx, latest.TotalChunks)
	}

	if err := os.MkdirAll(s.uploadDir(uploadID), 0o755); err != nil {
		return fmt.Errorf("ensure upload dir: %w", err)
	}
	dst := s.chunkPath(uploadID, chunkIdx)
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(dst)
		if retryErr := os.Rename(tmpPath, dst); retryErr != nil {
			return fmt.Errorf("install chunk %d: %w", chunkIdx, retryErr)
		}
	}
	keepTmp = true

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

	u, err := s.db.GetChunkedUpload(ctx, uploadID)
	if err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("get upload %s: %w", uploadID, err)
	}
	if !u.ExpiresAt.IsZero() && s.now().After(u.ExpiresAt) {
		return protocol.BlobMeta{}, fmt.Errorf("%w: upload %s expired", protocol.ErrNotFound, uploadID)
	}

	received := normalizeChunkIndices(u.ReceivedChunks, u.TotalChunks)
	if len(received) != u.TotalChunks {
		return protocol.BlobMeta{}, fmt.Errorf("%w: received %d of %d chunks", protocol.ErrInvalidRequest, len(received), u.TotalChunks)
	}
	for i := 0; i < u.TotalChunks; i++ {
		if received[i] != i {
			return protocol.BlobMeta{}, fmt.Errorf("%w: missing chunk %d", protocol.ErrInvalidRequest, i)
		}
		fi, serr := os.Stat(s.chunkPath(uploadID, i))
		if serr != nil || !fi.Mode().IsRegular() {
			return protocol.BlobMeta{}, fmt.Errorf("%w: chunk %d missing on disk", protocol.ErrInvalidRequest, i)
		}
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
		n, cerr := s.copyWithPool(outWriter, &ctxReader{ctx: ctx, r: cf})
		closeErr := cf.Close()
		if cerr != nil {
			streamErr = fmt.Errorf("stream chunk %d: %w", i, cerr)
			break
		}
		if closeErr != nil {
			streamErr = fmt.Errorf("close chunk %d: %w", i, closeErr)
			break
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
		return protocol.BlobMeta{}, fmt.Errorf(
			"%w: committed sha=%s size=%d want sha=%s size=%d",
			protocol.ErrChecksumMismatch,
			actualSHA,
			totalUncompressed,
			u.TargetSHA256,
			u.TotalSize,
		)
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

	// Clean up temporary upload directory and DB state.
	_ = os.RemoveAll(s.uploadDir(uploadID))
	if err := s.db.DeleteChunkedUpload(ctx, uploadID); err != nil && !errors.Is(err, protocol.ErrNotFound) {
		return meta, fmt.Errorf("delete upload record %s: %w", uploadID, err)
	}
	s.mediaMu.Lock()
	delete(s.uploadMediaTypes, uploadID)
	s.mediaMu.Unlock()

	return meta, nil
}
