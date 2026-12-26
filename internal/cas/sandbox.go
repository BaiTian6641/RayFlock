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
	"path/filepath"
	"strings"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// MaterializeSandbox validates the manifest, creates sandboxDir and its writable
// .rayflock_tx subdirectory, populates all manifest entries via shared mounts or
// OS-native CoW cloning (APFS clonefile / Linux FICLONE / independent copy fallback),
// and returns the absolute path to the materialized MainBlendPath.
func (s *FSStore) MaterializeSandbox(
	ctx context.Context,
	manifest protocol.Manifest,
	sandboxDir string,
	sharedMounts map[string]string,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := protocol.ValidateManifest(manifest); err != nil {
		return "", err
	}
	if sandboxDir == "" {
		return "", fmt.Errorf("%w: sandboxDir is required", protocol.ErrInvalidRequest)
	}

	absSandbox, err := filepath.Abs(sandboxDir)
	if err != nil {
		return "", fmt.Errorf("resolve sandboxDir: %w", err)
	}

	// Pre-validate normalized virtual paths and check for .rayflock_tx collisions.
	sanitizedPaths := make([]string, len(manifest.Entries))
	sharedResolved := make([]sharedFile, len(manifest.Entries))
	neededHashes := make([]string, 0, len(manifest.Entries))
	seenHash := make(map[string]struct{}, len(manifest.Entries))

	for i, entry := range manifest.Entries {
		vp, err := protocol.SanitizeVirtualPath(entry.VirtualPath)
		if err != nil {
			return "", fmt.Errorf("entries[%d].virtual_path: %w", i, err)
		}
		if vp == txCacheDirName || strings.HasPrefix(vp, txCacheDirName+"/") {
			return "", fmt.Errorf("%w: virtual_path %q collides with reserved %s directory", protocol.ErrInvalidPath, vp, txCacheDirName)
		}
		sanitizedPaths[i] = vp

		if resolved, ok := resolveSharedMountFile(entry.SharedHint, entry.SizeBytes, sharedMounts); ok {
			sharedResolved[i] = resolved
			continue
		}
		if _, dup := seenHash[entry.SHA256]; !dup {
			seenHash[entry.SHA256] = struct{}{}
			neededHashes = append(neededHashes, entry.SHA256)
		}
	}

	if err := os.MkdirAll(absSandbox, 0o755); err != nil {
		return "", fmt.Errorf("create sandbox: %w", err)
	}
	root, err := os.OpenRoot(absSandbox)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(txCacheDirName, 0o755); err != nil {
		return "", fmt.Errorf("create sandbox tx cache dir: %w", err)
	}

	var metas map[string]protocol.BlobMeta
	if len(neededHashes) > 0 {
		metas, err = s.db.HasBlobs(ctx, neededHashes)
		if err != nil {
			return "", fmt.Errorf("lookup manifest blobs: %w", err)
		}
		present := make([]string, 0, len(neededHashes))
		for _, h := range neededHashes {
			if _, ok := metas[h]; !ok {
				return "", fmt.Errorf("%w: manifest blob %s not found in cas", protocol.ErrNotFound, h)
			}
			present = append(present, h)
		}
		if err := s.db.TouchBlobs(ctx, present, s.now()); err != nil {
			return "", fmt.Errorf("touch manifest blobs: %w", err)
		}
	}

	for i, entry := range manifest.Entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		vp := sanitizedPaths[i]
		dstPath := filepath.Join(absSandbox, filepath.FromSlash(vp))
		rel, err := filepath.Rel(absSandbox, dstPath)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%w: path %q escapes sandbox", protocol.ErrInvalidPath, vp)
		}
		// A reused sandbox may contain a symlink to shared storage.
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return "", fmt.Errorf("create sandbox parent dir for %s: %w", vp, err)
		}
		if shared := sharedResolved[i]; shared.root != "" {
			if err := s.copyShared(ctx, shared, dstPath, entry.SHA256); err != nil {
				return "", fmt.Errorf("materialize shared %s: %w", vp, err)
			}
			continue
		}

		meta := metas[entry.SHA256]
		if err := s.materializeBlobToPath(ctx, meta, dstPath); err != nil {
			return "", fmt.Errorf("materialize %s (%s): %w", vp, entry.SHA256, err)
		}
	}

	mainVP, err := protocol.SanitizeVirtualPath(manifest.MainBlendPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(absSandbox, filepath.FromSlash(mainVP)), nil
}

func (s *FSStore) materializeBlobToPath(ctx context.Context, meta protocol.BlobMeta, dstPath string) error {
	sha := meta.SHA256
	switch meta.Codec {
	case protocol.CodecIdentity:
		s.rlockSHA(sha)
		defer s.runlockSHA(sha)

		srcPath := s.BlobPath(sha)
		if _, err := os.Stat(srcPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: blob %s missing on disk", protocol.ErrNotFound, sha)
			}
			return err
		}
		_, err := cloneOrCopyFile(srcPath, dstPath)
		return err

	case protocol.CodecZstd:
		cachePath := s.cachePath(sha)

		// Fast path: uncompressed materialization cache already populated.
		s.rlockSHA(sha)
		if fi, err := os.Stat(cachePath); err == nil && fi.Mode().IsRegular() && fi.Size() == meta.SizeBytes {
			_, cloneErr := cloneOrCopyFile(cachePath, dstPath)
			s.runlockSHA(sha)
			return cloneErr
		}

		// Cache miss: open compressed blob file while holding rlock so GC cannot delete it mid-open.
		blobFile, openErr := os.Open(s.BlobPath(sha))
		s.runlockSHA(sha)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				return fmt.Errorf("%w: blob %s missing on disk", protocol.ErrNotFound, sha)
			}
			return openErr
		}

		tmpFile, tmpPath, err := s.createTempFile("mat")
		if err != nil {
			_ = blobFile.Close()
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

		dec, derr := s.getDecoder(&ctxReader{ctx: ctx, r: blobFile})
		if derr != nil {
			_ = blobFile.Close()
			return fmt.Errorf("acquire zstd decoder: %w", derr)
		}

		hasher := sha256.New()
		bw := bufio.NewWriterSize(tmpFile, streamBufSize)
		written, copyErr := s.copyWithPool(io.MultiWriter(hasher, bw), dec)
		s.putDecoder(dec, copyErr == nil)
		_ = blobFile.Close()
		if copyErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("decompress blob %s: %w", sha, copyErr)
		}
		if err := bw.Flush(); err != nil {
			return fmt.Errorf("flush materialized cache temp: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			tmpFile = nil
			return fmt.Errorf("close materialized cache temp: %w", err)
		}
		tmpFile = nil

		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if actualSHA != sha || (meta.SizeBytes >= 0 && written != meta.SizeBytes) {
			return fmt.Errorf("%w: materialized blob %s got sha=%s size=%d", protocol.ErrChecksumMismatch, sha, actualSHA, written)
		}

		// Install uncompressed cache file atomically and CoW-clone to dstPath under lockSHA.
		s.lockSHA(sha)
		defer s.unlockSHA(sha)

		// Only persist into cache/ if the backing blob still exists (not concurrently evicted).
		if _, statErr := os.Stat(s.BlobPath(sha)); statErr == nil {
			if fi, cerr := os.Stat(cachePath); cerr != nil || !fi.Mode().IsRegular() || fi.Size() != meta.SizeBytes {
				if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
					return fmt.Errorf("create cache shard dir: %w", err)
				}
				if err := os.Rename(tmpPath, cachePath); err != nil {
					_ = os.Remove(cachePath)
					if retryErr := os.Rename(tmpPath, cachePath); retryErr != nil {
						return fmt.Errorf("install materialized cache %s: %w", sha, retryErr)
					}
				}
				keepTmp = true
			}
			_, err = cloneOrCopyFile(cachePath, dstPath)
			return err
		}

		// Backing blob was concurrently evicted; clone/move temp directly without leaving an orphan cache file.
		_, err = cloneOrCopyFile(tmpPath, dstPath)
		return err

	default:
		return fmt.Errorf("%w: stored codec %q", protocol.ErrUnsupportedCodec, meta.Codec)
	}
}

type sharedFile struct {
	root, rel string
}

// Copy and hash the same opened bytes, so a changed mount cannot substitute
// different content between verification and publication.
func (s *FSStore) copyShared(ctx context.Context, src sharedFile, dst, expected string) error {
	in, err := os.OpenInRoot(src.root, src.rel)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return writeFileAtomic(dst, func(w io.Writer) error {
		h := sha256.New()
		if _, err := s.copyWithPool(io.MultiWriter(w, h), &ctxReader{ctx: ctx, r: in}); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != expected {
			return protocol.ErrChecksumMismatch
		}
		return nil
	})
}

// resolveSharedMountFile resolves an optional entry.SharedHint against configured sharedMounts
// using longest-prefix matching and strict path-traversal protection.
func resolveSharedMountFile(hint string, expectedSize int64, sharedMounts map[string]string) (sharedFile, bool) {
	if hint == "" || len(sharedMounts) == 0 {
		return sharedFile{}, false
	}
	normHint := strings.ReplaceAll(hint, "\\", "/")

	var (
		bestPrefix string
		bestRoot   string
	)
	for rawPrefix, localRoot := range sharedMounts {
		if rawPrefix == "" || localRoot == "" {
			continue
		}
		prefix := strings.TrimRight(strings.ReplaceAll(rawPrefix, "\\", "/"), "/")
		if prefix == "" {
			continue
		}
		if normHint == prefix || strings.HasPrefix(normHint, prefix+"/") {
			if len(prefix) > len(bestPrefix) {
				bestPrefix = prefix
				bestRoot = localRoot
			}
		}
	}
	if bestPrefix == "" {
		return sharedFile{}, false
	}

	absRoot, err := filepath.Abs(bestRoot)
	if err != nil {
		return sharedFile{}, false
	}

	root, err := filepath.EvalSymlinks(absRoot)
	if err != nil || normHint == bestPrefix {
		return sharedFile{}, false
	}
	safeRel, err := protocol.SanitizeVirtualPath(strings.TrimPrefix(normHint, bestPrefix+"/"))
	if err != nil {
		return sharedFile{}, false
	}
	candidate, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(safeRel)))
	if err != nil {
		return sharedFile{}, false
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return sharedFile{}, false
	}
	fi, err := os.Stat(candidate)
	if err != nil || !fi.Mode().IsRegular() {
		return sharedFile{}, false
	}
	if expectedSize > 0 && fi.Size() != expectedSize {
		return sharedFile{}, false
	}
	return sharedFile{root: root, rel: rel}, true
}
