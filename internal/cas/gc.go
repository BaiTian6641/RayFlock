// SPDX-License-Identifier: Apache-2.0
package cas

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// RunGC performs pin-safe garbage collection of unpinned blobs older than GracePeriod.
// When Config.MaxDiskBytes > 0, GC only evicts LRU candidates while disk usage exceeds MaxDiskBytes.
// For every candidate, the per-SHA lock is acquired and Store.DeleteBlobIfUnpinned is invoked FIRST;
// the backing blob (and any uncompressed materialization cache file) is deleted from disk ONLY if
// the Store atomically confirmed ref_pin_count == 0 and removed the row.
func (s *FSStore) RunGC(ctx context.Context, now time.Time) (reclaimedBytes int64, deletedCount int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if now.IsZero() {
		now = s.now()
	}

	graceCutoff := now.Add(-s.gracePeriod)

	var usedBytes int64
	if s.cfg.MaxDiskBytes > 0 {
		usedBytes, err = s.diskUsageBytes()
		if err != nil {
			return 0, 0, fmt.Errorf("measure cas disk usage: %w", err)
		}
		if usedBytes <= s.cfg.MaxDiskBytes {
			return 0, 0, nil
		}
	}

	attempted := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return reclaimedBytes, deletedCount, err
		}
		if s.cfg.MaxDiskBytes > 0 && usedBytes <= s.cfg.MaxDiskBytes {
			break
		}

		candidates, err := s.db.SelectEvictableBlobs(ctx, graceCutoff, s.cfg.GCBatchLimit)
		if err != nil {
			return reclaimedBytes, deletedCount, fmt.Errorf("select evictable blobs: %w", err)
		}
		if len(candidates) == 0 {
			break
		}

		progressed := false
		for _, cand := range candidates {
			if err := ctx.Err(); err != nil {
				return reclaimedBytes, deletedCount, err
			}
			if s.cfg.MaxDiskBytes > 0 && usedBytes <= s.cfg.MaxDiskBytes {
				break
			}
			if _, seen := attempted[cand.SHA256]; seen {
				continue
			}
			attempted[cand.SHA256] = struct{}{}

			freed, deleted, err := s.evictCandidate(ctx, cand.SHA256, graceCutoff)
			if err != nil {
				return reclaimedBytes, deletedCount, err
			}
			if deleted {
				reclaimedBytes += freed
				deletedCount++
				if usedBytes > freed {
					usedBytes -= freed
				} else {
					usedBytes = 0
				}
				progressed = true
			}
		}

		if !progressed {
			break
		}
	}

	return reclaimedBytes, deletedCount, nil
}

func (s *FSStore) evictCandidate(ctx context.Context, sha string, graceCutoff time.Time) (int64, bool, error) {
	s.lockSHA(sha)
	defer s.unlockSHA(sha)

	// Re-check freshness under the per-SHA lock so a concurrent PutStream/OpenStream touch
	// that happened after SelectEvictableBlobs is respected.
	metas, err := s.db.HasBlobs(ctx, []string{sha})
	if err != nil {
		return 0, false, fmt.Errorf("recheck blob %s before gc: %w", sha, err)
	}
	meta, ok := metas[sha]
	if !ok || meta.RefPinCount > 0 || meta.LastAccessedAt.After(graceCutoff) {
		return 0, false, nil
	}

	// Authoritative atomic DB check & deletion MUST happen BEFORE touching disk!
	deleted, err := s.db.DeleteBlobIfUnpinned(ctx, sha)
	if err != nil {
		return 0, false, fmt.Errorf("delete unpinned blob %s: %w", sha, err)
	}
	if !deleted {
		return 0, false, nil
	}

	var freed int64
	freed += removeFileAndSize(s.BlobPath(sha))
	freed += removeFileAndSize(s.cachePath(sha))
	return freed, true, nil
}

func removeFileAndSize(path string) int64 {
	var size int64
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		size = fi.Size()
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0
	}
	return size
}

func (s *FSStore) diskUsageBytes() (int64, error) {
	var total int64
	for _, root := range []string{s.blobsDir, s.cacheDir} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if info.Mode().IsRegular() {
				total += info.Size()
			}
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	return total, nil
}
