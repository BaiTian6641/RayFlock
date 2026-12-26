// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	// DefaultGracePeriod is the minimum age since last access before an unpinned blob is GC-eligible.
	DefaultGracePeriod = 10 * time.Minute
	// DefaultChunkSize is the default resumable chunked upload chunk size (16 MiB).
	DefaultChunkSize int64 = 16 * 1024 * 1024
	// DefaultUploadTTL is the default expiration lifetime of a resumable chunked upload.
	DefaultUploadTTL = 24 * time.Hour
	// DefaultGCBatchLimit is the default batch size fetched per Store.SelectEvictableBlobs query.
	DefaultGCBatchLimit = 100
	// DefaultMediaType is recorded when a blob has no explicit content type.
	DefaultMediaType = "application/octet-stream"

	txCacheDirName        = ".rayflock_tx"
	streamBufSize         = 64 * 1024
	zstdDecoderMaxMemory  = 128 << 20 // 128 MiB cap against pathological Zstd window sizes
	maxChunkedUploadParts = 1_000_000
)

// Config configures the filesystem-backed Content-Addressed Storage implementation.
type Config struct {
	// RootDir is the base directory containing blobs/, uploads/, tmp/, and cache/.
	RootDir string
	// MaxDiskBytes caps total on-disk CAS usage during RunGC.
	// When > 0, RunGC only evicts unpinned past-grace blobs until usage <= MaxDiskBytes.
	// When <= 0, RunGC evicts all unpinned blobs older than GracePeriod.
	MaxDiskBytes int64
	// GracePeriod controls how recently accessed blobs are protected from GC.
	// 0 defaults to DefaultGracePeriod (10m); negative values disable the grace period (0).
	GracePeriod time.Duration
	// DefaultChunkSize sets the chunk size used when InitUploadRequest.ChunkSize == 0 (default 16 MiB).
	DefaultChunkSize int64
	// UploadTTL sets the expiry duration for resumable chunked uploads (default 24h).
	UploadTTL time.Duration
	// GCBatchLimit controls the batch limit passed to Store.SelectEvictableBlobs (default 100).
	GCBatchLimit int
	// MinCompressBytes, when > 0, causes identity uploads with a known expectedSize below this
	// threshold to be stored as identity rather than Zstd. When <= 0, all identity uploads use Zstd
	// unless DisableCompression is set.
	MinCompressBytes int64
	// DisableCompression stores identity uploads uncompressed on disk.
	DisableCompression bool
	// ZstdLevel sets the Zstd encoder compression level (defaults to zstd.SpeedDefault).
	ZstdLevel zstd.EncoderLevel
	// Now optionally supplies a deterministic clock (defaults to time.Now().UTC()).
	Now func() time.Time
}

// FSStore implements contracts.BlobStore on local disk backed by a contracts.Store metadata index.
type FSStore struct {
	root        string
	blobsDir    string
	uploadsDir  string
	tmpDir      string
	cacheDir    string
	db          contracts.Store
	cfg         Config
	gracePeriod time.Duration
	zstdLevel   zstd.EncoderLevel
	now         func() time.Time

	shaLocks    [256]sync.RWMutex
	uploadLocks [64]sync.Mutex

	encPool sync.Pool
	decPool sync.Pool
	bufPool sync.Pool

	mediaMu          sync.RWMutex
	uploadMediaTypes map[string]string
}

var _ contracts.BlobStore = (*FSStore)(nil)

// New creates and initializes a filesystem-backed CAS store at cfg.RootDir.
func New(cfg Config, db contracts.Store) (*FSStore, error) {
	if cfg.RootDir == "" {
		return nil, fmt.Errorf("%w: cas RootDir is required", protocol.ErrInvalidRequest)
	}
	if db == nil {
		return nil, fmt.Errorf("%w: cas Store is required", protocol.ErrInvalidRequest)
	}

	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve cas root: %w", err)
	}

	grace := cfg.GracePeriod
	switch {
	case grace == 0:
		grace = DefaultGracePeriod
	case grace < 0:
		grace = 0
	}

	if cfg.DefaultChunkSize <= 0 {
		cfg.DefaultChunkSize = DefaultChunkSize
	}
	if cfg.UploadTTL <= 0 {
		cfg.UploadTTL = DefaultUploadTTL
	}
	if cfg.GCBatchLimit <= 0 {
		cfg.GCBatchLimit = DefaultGCBatchLimit
	}

	level := cfg.ZstdLevel
	if level == 0 {
		level = zstd.SpeedDefault
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	s := &FSStore{
		root:             absRoot,
		blobsDir:         filepath.Join(absRoot, "blobs"),
		uploadsDir:       filepath.Join(absRoot, "uploads"),
		tmpDir:           filepath.Join(absRoot, "tmp"),
		cacheDir:         filepath.Join(absRoot, "cache"),
		db:               db,
		cfg:              cfg,
		gracePeriod:      grace,
		zstdLevel:        level,
		now:              nowFn,
		uploadMediaTypes: make(map[string]string),
	}

	for _, dir := range []string{s.blobsDir, s.uploadsDir, s.tmpDir, s.cacheDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("init cas dir %s: %w", dir, err)
		}
	}

	// Validate Zstd encoder/decoder configuration up front and seed pools.
	enc, err := s.newZstdEncoder()
	if err != nil {
		return nil, fmt.Errorf("init zstd encoder: %w", err)
	}
	s.encPool.Put(enc)

	dec, err := s.newZstdDecoder()
	if err != nil {
		return nil, fmt.Errorf("init zstd decoder: %w", err)
	}
	s.decPool.Put(dec)

	s.bufPool.New = func() any {
		b := make([]byte, streamBufSize)
		return &b
	}

	return s, nil
}

// Root returns the absolute root directory of the CAS store.
func (s *FSStore) Root() string {
	return s.root
}

// BlobPath returns the sharded on-disk path for a validated lowercase 64-hex SHA-256 digest.
func (s *FSStore) BlobPath(sha string) string {
	return filepath.Join(s.blobsDir, sha[0:2], sha[2:4], sha)
}

func (s *FSStore) cachePath(sha string) string {
	return filepath.Join(s.cacheDir, sha[0:2], sha[2:4], sha)
}

func (s *FSStore) uploadDir(uploadID string) string {
	return filepath.Join(s.uploadsDir, uploadID)
}

func (s *FSStore) chunkPath(uploadID string, idx int) string {
	return filepath.Join(s.uploadsDir, uploadID, fmt.Sprintf("chunk_%d", idx))
}

func (s *FSStore) newZstdEncoder() (*zstd.Encoder, error) {
	return zstd.NewWriter(
		nil,
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(s.zstdLevel),
	)
}

func (s *FSStore) newZstdDecoder() (*zstd.Decoder, error) {
	return zstd.NewReader(
		nil,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(zstdDecoderMaxMemory),
	)
}

func (s *FSStore) getEncoder(w io.Writer) (*zstd.Encoder, error) {
	if v := s.encPool.Get(); v != nil {
		enc := v.(*zstd.Encoder)
		enc.Reset(w)
		return enc, nil
	}
	enc, err := s.newZstdEncoder()
	if err != nil {
		return nil, err
	}
	enc.Reset(w)
	return enc, nil
}

func (s *FSStore) putEncoder(enc *zstd.Encoder, healthy bool) {
	if enc == nil {
		return
	}
	enc.Reset(nil)
	if healthy {
		s.encPool.Put(enc)
	}
}

func (s *FSStore) getDecoder(r io.Reader) (*zstd.Decoder, error) {
	var dec *zstd.Decoder
	if v := s.decPool.Get(); v != nil {
		dec = v.(*zstd.Decoder)
	} else {
		var err error
		dec, err = s.newZstdDecoder()
		if err != nil {
			return nil, err
		}
	}
	if err := dec.Reset(r); err != nil {
		_ = dec.Reset(nil)
		return nil, err
	}
	return dec, nil
}

func (s *FSStore) putDecoder(dec *zstd.Decoder, healthy bool) {
	if dec == nil {
		return
	}
	_ = dec.Reset(nil)
	if healthy {
		s.decPool.Put(dec)
	}
}

func (s *FSStore) lockSHA(sha string)    { s.shaLocks[shaStripe(sha)].Lock() }
func (s *FSStore) unlockSHA(sha string)  { s.shaLocks[shaStripe(sha)].Unlock() }
func (s *FSStore) rlockSHA(sha string)   { s.shaLocks[shaStripe(sha)].RLock() }
func (s *FSStore) runlockSHA(sha string) { s.shaLocks[shaStripe(sha)].RUnlock() }

func (s *FSStore) lockUpload(uploadID string) {
	s.uploadLocks[stringStripe(uploadID, len(s.uploadLocks))].Lock()
}
func (s *FSStore) unlockUpload(uploadID string) {
	s.uploadLocks[stringStripe(uploadID, len(s.uploadLocks))].Unlock()
}

func shaStripe(sha string) int {
	if len(sha) >= 2 {
		hi := hexVal(sha[0])
		lo := hexVal(sha[1])
		if hi >= 0 && lo >= 0 {
			return (hi << 4) | lo
		}
	}
	return stringStripe(sha, 256)
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}

func stringStripe(s string, buckets int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return int(h.Sum32() % uint32(buckets))
}

func (s *FSStore) createTempFile(prefix string) (*os.File, string, error) {
	f, err := os.CreateTemp(s.tmpDir, prefix+"-*")
	if err != nil {
		return nil, "", fmt.Errorf("create temp file: %w", err)
	}
	return f, f.Name(), nil
}

func normalizeInputCodec(codec protocol.Codec) (protocol.Codec, error) {
	switch codec {
	case "", protocol.CodecIdentity:
		return protocol.CodecIdentity, nil
	case protocol.CodecZstd:
		return protocol.CodecZstd, nil
	default:
		return "", fmt.Errorf("%w: %q", protocol.ErrUnsupportedCodec, codec)
	}
}

func (s *FSStore) shouldCompressIdentity(expectedSize int64) bool {
	if s.cfg.DisableCompression {
		return false
	}
	if s.cfg.MinCompressBytes > 0 && expectedSize > 0 && expectedSize < s.cfg.MinCompressBytes {
		return false
	}
	return true
}

func (s *FSStore) copyWithPool(dst io.Writer, src io.Reader) (int64, error) {
	bp := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bp)
	return io.CopyBuffer(dst, src, *bp)
}

func blobFileHealthy(path string, meta protocol.BlobMeta) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if meta.CompressedSizeBytes > 0 && fi.Size() != meta.CompressedSizeBytes {
		return false
	}
	return true
}

// CheckMissing returns which SHA-256 blobs are missing vs present.
// Presence requires both a metadata record in Store and a valid backing file on disk.
func (s *FSStore) CheckMissing(ctx context.Context, hashes []string) (missing, present []string, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	missing = make([]string, 0)
	present = make([]string, 0)
	if len(hashes) == 0 {
		return missing, present, nil
	}

	unique := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		if !protocol.IsValidSHA256Hex(h) {
			return nil, nil, fmt.Errorf("%w: invalid sha256 %q", protocol.ErrInvalidRequest, h)
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		unique = append(unique, h)
	}

	metas, err := s.db.HasBlobs(ctx, unique)
	if err != nil {
		return nil, nil, fmt.Errorf("query blobs: %w", err)
	}

	for _, h := range unique {
		meta, ok := metas[h]
		if !ok {
			missing = append(missing, h)
			continue
		}
		s.rlockSHA(h)
		okOnDisk := blobFileHealthy(s.BlobPath(h), meta)
		s.runlockSHA(h)
		if okOnDisk {
			present = append(present, h)
		} else {
			missing = append(missing, h)
		}
	}
	return missing, present, nil
}

// PutStream verifies and atomically stores a single blob stream into CAS.
// If codec is CodecZstd, the incoming stream is decompressed on the fly to verify the
// uncompressed SHA-256 while persisting the verified Zstd payload without re-compression.
// If codec is CodecIdentity, the stream is hashed and compressed on the fly via pooled Zstd.
func (s *FSStore) PutStream(
	ctx context.Context,
	expectedSHA string,
	expectedSize int64,
	codec protocol.Codec,
	r io.Reader,
) (protocol.BlobMeta, error) {
	if err := ctx.Err(); err != nil {
		return protocol.BlobMeta{}, err
	}
	if !protocol.IsValidSHA256Hex(expectedSHA) {
		return protocol.BlobMeta{}, fmt.Errorf("%w: invalid sha256 %q", protocol.ErrInvalidRequest, expectedSHA)
	}
	if expectedSize < 0 {
		return protocol.BlobMeta{}, fmt.Errorf("%w: negative expected size %d", protocol.ErrInvalidRequest, expectedSize)
	}
	if r == nil {
		return protocol.BlobMeta{}, fmt.Errorf("%w: nil reader", protocol.ErrInvalidRequest)
	}
	inCodec, err := normalizeInputCodec(codec)
	if err != nil {
		return protocol.BlobMeta{}, err
	}

	tmpFile, tmpPath, err := s.createTempFile("blob")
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

	cr := &ctxReader{ctx: ctx, r: r}
	hasher := sha256.New()

	var (
		uncompressedSize int64
		compressedSize   int64
		storedCodec      protocol.Codec
	)

	if inCodec == protocol.CodecZstd {
		bw := bufio.NewWriterSize(tmpFile, streamBufSize)
		cw := &countingWriter{w: bw}
		tee := io.TeeReader(cr, cw)

		dec, derr := s.getDecoder(tee)
		if derr != nil {
			return protocol.BlobMeta{}, fmt.Errorf("acquire zstd decoder: %w", derr)
		}

		var src io.Reader = dec
		if expectedSize > 0 {
			src = io.LimitReader(dec, expectedSize+1)
		}
		n, copyErr := s.copyWithPool(hasher, src)
		s.putDecoder(dec, copyErr == nil)
		if copyErr != nil {
			if ctx.Err() != nil {
				return protocol.BlobMeta{}, ctx.Err()
			}
			return protocol.BlobMeta{}, fmt.Errorf("%w: zstd decode failed: %v", protocol.ErrInvalidRequest, copyErr)
		}
		if expectedSize > 0 && n > expectedSize {
			return protocol.BlobMeta{}, fmt.Errorf("%w: uncompressed stream exceeds expected size %d", protocol.ErrChecksumMismatch, expectedSize)
		}
		if cw.n == 0 {
			return protocol.BlobMeta{}, fmt.Errorf("%w: empty zstd stream", protocol.ErrInvalidRequest)
		}

		// Ensure there are no trailing non-Zstd bytes left in the input stream.
		var trail [1]byte
		tn, terr := cr.Read(trail[:])
		if tn > 0 {
			return protocol.BlobMeta{}, fmt.Errorf("%w: trailing garbage after zstd stream", protocol.ErrInvalidRequest)
		}
		if terr != nil && !errors.Is(terr, io.EOF) {
			return protocol.BlobMeta{}, fmt.Errorf("verify zstd EOF: %w", terr)
		}

		if err := bw.Flush(); err != nil {
			return protocol.BlobMeta{}, fmt.Errorf("flush blob temp file: %w", err)
		}
		uncompressedSize = n
		compressedSize = cw.n
		storedCodec = protocol.CodecZstd
	} else {
		var src io.Reader = cr
		if expectedSize > 0 {
			src = io.LimitReader(cr, expectedSize+1)
		}

		bw := bufio.NewWriterSize(tmpFile, streamBufSize)
		if s.shouldCompressIdentity(expectedSize) {
			cw := &countingWriter{w: bw}
			enc, eerr := s.getEncoder(cw)
			if eerr != nil {
				return protocol.BlobMeta{}, fmt.Errorf("acquire zstd encoder: %w", eerr)
			}

			n, copyErr := s.copyWithPool(io.MultiWriter(hasher, enc), src)
			closeErr := enc.Close()
			s.putEncoder(enc, copyErr == nil && closeErr == nil)
			if copyErr != nil {
				if ctx.Err() != nil {
					return protocol.BlobMeta{}, ctx.Err()
				}
				return protocol.BlobMeta{}, fmt.Errorf("stream compress blob: %w", copyErr)
			}
			if closeErr != nil {
				return protocol.BlobMeta{}, fmt.Errorf("finalize zstd blob: %w", closeErr)
			}
			if err := bw.Flush(); err != nil {
				return protocol.BlobMeta{}, fmt.Errorf("flush blob temp file: %w", err)
			}
			uncompressedSize = n
			compressedSize = cw.n
			storedCodec = protocol.CodecZstd
		} else {
			n, copyErr := s.copyWithPool(io.MultiWriter(hasher, bw), src)
			if copyErr != nil {
				if ctx.Err() != nil {
					return protocol.BlobMeta{}, ctx.Err()
				}
				return protocol.BlobMeta{}, fmt.Errorf("stream write blob: %w", copyErr)
			}
			if err := bw.Flush(); err != nil {
				return protocol.BlobMeta{}, fmt.Errorf("flush blob temp file: %w", err)
			}
			uncompressedSize = n
			compressedSize = n
			storedCodec = protocol.CodecIdentity
		}
	}

	if err := tmpFile.Sync(); err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("sync blob temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return protocol.BlobMeta{}, fmt.Errorf("close blob temp file: %w", err)
	}
	tmpFile = nil

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		return protocol.BlobMeta{}, fmt.Errorf("%w: got %s want %s", protocol.ErrChecksumMismatch, actualSHA, expectedSHA)
	}
	if expectedSize > 0 && uncompressedSize != expectedSize {
		return protocol.BlobMeta{}, fmt.Errorf("%w: uncompressed size %d != expected %d", protocol.ErrChecksumMismatch, uncompressedSize, expectedSize)
	}

	s.lockSHA(expectedSHA)
	defer s.unlockSHA(expectedSHA)

	meta, err := s.installVerifiedBlobLocked(
		ctx,
		expectedSHA,
		tmpPath,
		uncompressedSize,
		compressedSize,
		storedCodec,
		DefaultMediaType,
	)
	if err != nil {
		return protocol.BlobMeta{}, err
	}
	keepTmp = true
	return meta, nil
}

// installVerifiedBlobLocked atomically moves tmpPath into final CAS storage (or deduplicates if
// an intact copy already exists) and records metadata in Store. Caller MUST hold lockSHA(sha).
func (s *FSStore) installVerifiedBlobLocked(
	ctx context.Context,
	sha string,
	tmpPath string,
	uncompressedSize int64,
	compressedSize int64,
	storedCodec protocol.Codec,
	mediaType string,
) (protocol.BlobMeta, error) {
	if mediaType == "" {
		mediaType = DefaultMediaType
	}

	finalPath := s.BlobPath(sha)
	metas, err := s.db.HasBlobs(ctx, []string{sha})
	if err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("lookup existing blob: %w", err)
	}

	now := s.now()
	if existing, ok := metas[sha]; ok && blobFileHealthy(finalPath, existing) {
		_ = os.Remove(tmpPath)
		if err := s.db.TouchBlobs(ctx, []string{sha}, now); err != nil {
			return protocol.BlobMeta{}, fmt.Errorf("touch existing blob: %w", err)
		}
		existing.LastAccessedAt = now
		return existing, nil
	}

	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return protocol.BlobMeta{}, fmt.Errorf("create blob shard dir: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		// Remove any stale/corrupt target before retrying once.
		_ = os.Remove(finalPath)
		if retryErr := os.Rename(tmpPath, finalPath); retryErr != nil {
			return protocol.BlobMeta{}, fmt.Errorf("install blob %s: %w", sha, retryErr)
		}
	}

	meta := protocol.BlobMeta{
		SHA256:              sha,
		SizeBytes:           uncompressedSize,
		CompressedSizeBytes: compressedSize,
		Codec:               storedCodec,
		MediaType:           mediaType,
		CreatedAt:           now,
		LastAccessedAt:      now,
	}
	if err := s.db.RecordBlob(ctx, meta); err != nil {
		_ = os.Remove(finalPath)
		return protocol.BlobMeta{}, fmt.Errorf("record blob %s: %w", sha, err)
	}
	return meta, nil
}

// OpenStream opens a CAS blob for reading. When stored as Zstd and acceptZstd is true,
// the raw Zstd file stream is returned directly with zero re-compression; otherwise
// transparent streaming decompression yields identity bytes.
func (s *FSStore) OpenStream(
	ctx context.Context,
	sha256Hex string,
	acceptZstd bool,
) (io.ReadCloser, protocol.BlobMeta, protocol.Codec, error) {
	if err := ctx.Err(); err != nil {
		return nil, protocol.BlobMeta{}, "", err
	}
	if !protocol.IsValidSHA256Hex(sha256Hex) {
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("%w: invalid sha256 %q", protocol.ErrInvalidRequest, sha256Hex)
	}

	s.rlockSHA(sha256Hex)
	metas, err := s.db.HasBlobs(ctx, []string{sha256Hex})
	if err != nil {
		s.runlockSHA(sha256Hex)
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("lookup blob %s: %w", sha256Hex, err)
	}
	meta, ok := metas[sha256Hex]
	if !ok {
		s.runlockSHA(sha256Hex)
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("%w: blob %s", protocol.ErrNotFound, sha256Hex)
	}

	f, err := os.Open(s.BlobPath(sha256Hex))
	if err != nil {
		s.runlockSHA(sha256Hex)
		if errors.Is(err, os.ErrNotExist) {
			return nil, protocol.BlobMeta{}, "", fmt.Errorf("%w: blob %s missing on disk", protocol.ErrNotFound, sha256Hex)
		}
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("open blob %s: %w", sha256Hex, err)
	}

	now := s.now()
	if err := s.db.TouchBlobs(ctx, []string{sha256Hex}, now); err != nil {
		s.runlockSHA(sha256Hex)
		_ = f.Close()
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("touch blob %s: %w", sha256Hex, err)
	}
	meta.LastAccessedAt = now
	s.runlockSHA(sha256Hex)

	switch meta.Codec {
	case protocol.CodecZstd:
		if acceptZstd {
			return f, meta, protocol.CodecZstd, nil
		}
		dec, derr := s.getDecoder(f)
		if derr != nil {
			_ = f.Close()
			return nil, protocol.BlobMeta{}, "", fmt.Errorf("acquire zstd decoder: %w", derr)
		}
		return &pooledZstdReadCloser{
			dec:   dec,
			file:  f,
			store: s,
		}, meta, protocol.CodecIdentity, nil

	case protocol.CodecIdentity:
		return f, meta, protocol.CodecIdentity, nil

	default:
		_ = f.Close()
		return nil, protocol.BlobMeta{}, "", fmt.Errorf("%w: stored codec %q", protocol.ErrUnsupportedCodec, meta.Codec)
	}
}

type pooledZstdReadCloser struct {
	dec    *zstd.Decoder
	file   *os.File
	store  *FSStore
	closed atomic.Bool
	erred  atomic.Bool
}

func (r *pooledZstdReadCloser) Read(p []byte) (int, error) {
	n, err := r.dec.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.erred.Store(true)
	}
	return n, err
}

func (r *pooledZstdReadCloser) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	dec := r.dec
	r.dec = nil
	r.store.putDecoder(dec, !r.erred.Load())
	return r.file.Close()
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
