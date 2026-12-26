// SPDX-License-Identifier: Apache-2.0
package companion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	// DefaultChunkThresholdBytes matches RFC-0001 (>64 MiB uses resumable chunked uploads).
	DefaultChunkThresholdBytes int64 = 64 * 1024 * 1024
	// DefaultChunkSizeBytes is the default chunk size for resumable large asset uploads (16 MiB).
	DefaultChunkSizeBytes int64 = 16 * 1024 * 1024
	// DefaultUploadConcurrency bounds concurrent Go hashing and HTTP CAS upload streams.
	DefaultUploadConcurrency = 4
)

// LocalAssetFile maps a local workstation file to its sanitized virtual sandbox path.
type LocalAssetFile struct {
	VirtualPath string `json:"virtual_path"`
	LocalPath   string `json:"local_path"`
	Category    string `json:"category"`
	SharedHint  string `json:"shared_hint,omitempty"`
}

// UploadManifestRequest is sent by Blender Extension (or CLI) to /ipc/v1/cas/upload-manifest.
type UploadManifestRequest struct {
	MainBlendPath  string           `json:"main_blend_path"`
	BlenderVersion string           `json:"blender_version"`
	OCIOConfigPath string           `json:"ocio_config_path,omitempty"`
	Files          []LocalAssetFile `json:"files"`
	PreFlightNotes []string         `json:"preflight_notes,omitempty"`
	Concurrency    int              `json:"concurrency,omitempty"`
	ChunkThreshold int64            `json:"chunk_threshold,omitempty"`
	ChunkSize      int64            `json:"chunk_size,omitempty"`
}

// UploadManifestResponse summarizes deduplicated CAS uploads and returns the validated manifest.
type UploadManifestResponse struct {
	ManifestHash  string            `json:"manifest_hash"`
	Manifest      protocol.Manifest `json:"manifest"`
	UploadedCount int               `json:"uploaded_count"`
	SkippedCount  int               `json:"skipped_count"`
	UploadedBytes int64             `json:"uploaded_bytes"`
	CASHashes     []string          `json:"cas_hashes"`
}

type hashedAsset struct {
	file   LocalAssetFile
	vpath  string
	sha256 string
	size   int64
}

type casMissingReq struct {
	Hashes []string `json:"hashes"`
}

type casMissingResp struct {
	Missing []string `json:"missing"`
	Present []string `json:"present"`
}

// UploadManifest hashes local assets in Go, queries Manager /api/v1/cas/missing,
// and streams only missing blobs concurrently using Zstd (or chunked resumable
// uploads for files exceeding ChunkThreshold).
func (s *CompanionServer) UploadManifest(ctx context.Context, req UploadManifestRequest) (UploadManifestResponse, error) {
	if len(req.Files) == 0 {
		return UploadManifestResponse{}, fmt.Errorf("%w: files list cannot be empty", protocol.ErrInvalidRequest)
	}
	mainPath, err := protocol.SanitizeVirtualPath(req.MainBlendPath)
	if err != nil {
		return UploadManifestResponse{}, fmt.Errorf("main_blend_path: %w", err)
	}
	concurrency := req.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultUploadConcurrency
	}
	if concurrency > 16 {
		concurrency = 16
	}
	chunkThreshold := req.ChunkThreshold
	if chunkThreshold <= 0 {
		chunkThreshold = DefaultChunkThresholdBytes
	}
	chunkSize := req.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSizeBytes
	}

	// 1. Validate virtual paths and detect cross-OS case-insensitive collisions up front.
	seenLower := make(map[string]string, len(req.Files))
	sanitized := make([]LocalAssetFile, len(req.Files))
	for i, f := range req.Files {
		vp, serr := protocol.SanitizeVirtualPath(f.VirtualPath)
		if serr != nil {
			return UploadManifestResponse{}, fmt.Errorf("files[%d].virtual_path: %w", i, serr)
		}
		if f.LocalPath == "" {
			return UploadManifestResponse{}, fmt.Errorf("%w: files[%d].local_path empty", protocol.ErrInvalidRequest, i)
		}
		low := strings.ToLower(vp)
		if prev, dup := seenLower[low]; dup {
			return UploadManifestResponse{}, fmt.Errorf("%w: %q collides with %q", protocol.ErrPathCaseCollision, vp, prev)
		}
		seenLower[low] = vp
		f.VirtualPath = vp
		if f.Category == "" {
			f.Category = inferAssetCategory(vp)
		}
		sanitized[i] = f
	}

	// 2. Hash all files concurrently in Go.
	hashed := make([]hashedAsset, len(sanitized))
	if err := parallelFor(ctx, len(sanitized), concurrency, func(idx int) error {
		f := sanitized[idx]
		sha, size, herr := hashLocalFile(f.LocalPath)
		if herr != nil {
			return fmt.Errorf("hash %q: %w", f.LocalPath, herr)
		}
		hashed[idx] = hashedAsset{
			file:   f,
			vpath:  f.VirtualPath,
			sha256: sha,
			size:   size,
		}
		return nil
	}); err != nil {
		return UploadManifestResponse{}, err
	}

	// Build unique hash -> file map and manifest entries.
	byHash := make(map[string]hashedAsset, len(hashed))
	allHashes := make([]string, 0, len(hashed))
	entries := make([]protocol.ManifestEntry, 0, len(hashed))
	for _, h := range hashed {
		entries = append(entries, protocol.ManifestEntry{
			VirtualPath: h.vpath,
			SHA256:      h.sha256,
			SizeBytes:   h.size,
			Category:    h.file.Category,
			SharedHint:  h.file.SharedHint,
		})
		if _, exists := byHash[h.sha256]; !exists {
			byHash[h.sha256] = h
			allHashes = append(allHashes, h.sha256)
		}
	}
	sort.Strings(allHashes)

	manifest := protocol.Manifest{
		SchemaVersion:  1,
		MainBlendPath:  mainPath,
		BlenderVersion: req.BlenderVersion,
		OCIOConfigPath: req.OCIOConfigPath,
		Entries:        entries,
		PreFlightNotes: req.PreFlightNotes,
	}
	if err := protocol.ValidateManifest(manifest); err != nil {
		return UploadManifestResponse{}, err
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return UploadManifestResponse{}, err
	}
	mSum := sha256.Sum256(manifestJSON)
	manifestHash := hex.EncodeToString(mSum[:])

	// Query Manager /api/v1/cas/missing for all asset hashes plus the manifest blob itself.
	queryHashes := append(append([]string(nil), allHashes...), manifestHash)
	missingList, err := s.checkMissingCAS(ctx, queryHashes)
	if err != nil {
		return UploadManifestResponse{}, err
	}
	missingSet := make(map[string]bool, len(missingList))
	for _, h := range missingList {
		missingSet[h] = true
	}

	toUpload := make([]hashedAsset, 0, len(missingList))
	for _, sha := range allHashes {
		if missingSet[sha] {
			toUpload = append(toUpload, byHash[sha])
		}
	}

	var uploadedCount atomic.Int64
	var uploadedBytes atomic.Int64

	// 3. Stream missing blobs concurrently in Go (single Zstd PUT or resumable chunked upload).
	if err := parallelFor(ctx, len(toUpload), concurrency, func(idx int) error {
		asset := toUpload[idx]
		if asset.size > chunkThreshold {
			if uerr := s.uploadChunkedZstd(ctx, asset.file.LocalPath, asset.sha256, asset.size, chunkSize); uerr != nil {
				return fmt.Errorf("chunked upload %s (%s): %w", asset.vpath, asset.sha256, uerr)
			}
		} else {
			if uerr := s.uploadSingleZstdFile(ctx, asset.file.LocalPath, asset.sha256, asset.size); uerr != nil {
				return fmt.Errorf("upload %s (%s): %w", asset.vpath, asset.sha256, uerr)
			}
		}
		uploadedCount.Add(1)
		uploadedBytes.Add(asset.size)
		return nil
	}); err != nil {
		return UploadManifestResponse{}, err
	}

	// 4. Upload manifest JSON blob if missing from Manager CAS.
	if missingSet[manifestHash] {
		if err := s.uploadSingleZstdBytes(ctx, manifestJSON, manifestHash, "application/json"); err != nil {
			return UploadManifestResponse{}, fmt.Errorf("upload manifest blob: %w", err)
		}
		uploadedCount.Add(1)
		uploadedBytes.Add(int64(len(manifestJSON)))
	}

	allCASHashes := append(allHashes, manifestHash)
	skipped := len(queryHashes) - int(uploadedCount.Load())
	if skipped < 0 {
		skipped = 0
	}

	return UploadManifestResponse{
		ManifestHash:  manifestHash,
		Manifest:      manifest,
		UploadedCount: int(uploadedCount.Load()),
		SkippedCount:  skipped,
		UploadedBytes: uploadedBytes.Load(),
		CASHashes:     allCASHashes,
	}, nil
}

func (s *CompanionServer) checkMissingCAS(ctx context.Context, hashes []string) ([]string, error) {
	body, err := json.Marshal(casMissingReq{Hashes: hashes})
	if err != nil {
		return nil, err
	}
	req, err := s.newManagerRequest(ctx, http.MethodPost, "/api/v1/cas/missing", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("cas missing check HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out casMissingResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Missing, nil
}

func (s *CompanionServer) uploadSingleZstdFile(ctx context.Context, localPath, sha string, size int64) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	pr, pw := io.Pipe()
	go func() {
		zw, zerr := zstd.NewWriter(pw, zstd.WithEncoderConcurrency(1))
		if zerr != nil {
			_ = pw.CloseWithError(zerr)
			return
		}
		if _, cerr := io.Copy(zw, f); cerr != nil {
			_ = zw.Close()
			_ = pw.CloseWithError(cerr)
			return
		}
		if cerr := zw.Close(); cerr != nil {
			_ = pw.CloseWithError(cerr)
			return
		}
		_ = pw.Close()
	}()

	req, err := s.newManagerRequest(ctx, http.MethodPut, "/api/v1/cas/blobs/"+sha, pr)
	if err != nil {
		_ = pr.Close()
		return err
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", size))

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("cas put HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (s *CompanionServer) uploadSingleZstdBytes(ctx context.Context, data []byte, sha, contentType string) error {
	var comp bytes.Buffer
	zw, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}

	req, err := s.newManagerRequest(ctx, http.MethodPut, "/api/v1/cas/blobs/"+sha, bytes.NewReader(comp.Bytes()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", len(data)))

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("cas put bytes HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (s *CompanionServer) uploadChunkedZstd(ctx context.Context, localPath, targetSHA string, totalSize, chunkSize int64) error {
	initReqBody, err := json.Marshal(protocol.InitUploadRequest{
		TargetSHA256: targetSHA,
		TotalSize:    totalSize,
		ChunkSize:    chunkSize,
		Codec:        protocol.CodecZstd,
		MediaType:    "application/octet-stream",
	})
	if err != nil {
		return err
	}
	req, err := s.newManagerRequest(ctx, http.MethodPost, "/api/v1/cas/uploads", bytes.NewReader(initReqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	var upload protocol.ChunkedUpload
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		_ = resp.Body.Close()
		return fmt.Errorf("init chunked upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.NewDecoder(resp.Body).Decode(&upload); err != nil {
		_ = resp.Body.Close()
		return err
	}
	_ = resp.Body.Close()

	if upload.ChunkSize > 0 {
		chunkSize = upload.ChunkSize
	}
	totalChunks := upload.TotalChunks
	if totalChunks <= 0 {
		totalChunks = int((totalSize + chunkSize - 1) / chunkSize)
	}
	received := make(map[int]bool, len(upload.ReceivedChunks))
	for _, idx := range upload.ReceivedChunks {
		received[idx] = true
	}

	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, chunkSize)
	for idx := 0; idx < totalChunks; idx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if received[idx] {
			continue
		}
		offset := int64(idx) * chunkSize
		remain := totalSize - offset
		readLen := chunkSize
		if remain < readLen {
			readLen = remain
		}
		chunk := buf[:readLen]
		if _, err := io.ReadFull(io.NewSectionReader(f, offset, readLen), chunk); err != nil {
			return fmt.Errorf("read chunk %d: %w", idx, err)
		}
		csum := sha256.Sum256(chunk)
		chunkSHA := hex.EncodeToString(csum[:])

		var comp bytes.Buffer
		zw, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return err
		}
		if _, err := zw.Write(chunk); err != nil {
			_ = zw.Close()
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}

		putPath := fmt.Sprintf("/api/v1/cas/uploads/%s/chunks/%d", upload.UploadID, idx)
		preq, err := s.newManagerRequest(ctx, http.MethodPut, putPath, bytes.NewReader(comp.Bytes()))
		if err != nil {
			return err
		}
		preq.Header.Set("Content-Encoding", "zstd")
		preq.Header.Set("X-RayFlock-Chunk-SHA256", chunkSHA)
		preq.Header.Set("X-RayFlock-Uncompressed-Size", fmt.Sprintf("%d", len(chunk)))

		presp, err := s.httpClient.Do(preq)
		if err != nil {
			return err
		}
		if presp.StatusCode < 200 || presp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(presp.Body, 2048))
			_ = presp.Body.Close()
			return fmt.Errorf("put chunk %d HTTP %d: %s", idx, presp.StatusCode, strings.TrimSpace(string(raw)))
		}
		_ = presp.Body.Close()
	}

	// Commit chunked upload.
	commitPath := fmt.Sprintf("/api/v1/cas/uploads/%s/commit", upload.UploadID)
	creq, err := s.newManagerRequest(ctx, http.MethodPost, commitPath, nil)
	if err != nil {
		return err
	}
	cresp, err := s.httpClient.Do(creq)
	if err != nil {
		return err
	}
	defer func() { _ = cresp.Body.Close() }()
	if cresp.StatusCode < 200 || cresp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(cresp.Body, 2048))
		return fmt.Errorf("commit chunked upload HTTP %d: %s", cresp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func hashLocalFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func parallelFor(ctx context.Context, n, workers int, fn func(idx int) error) error {
	if n <= 0 {
		return nil
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > n {
		workers = n
	}

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan int, n)
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)

	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if pctx.Err() != nil {
					return
				}
				if err := fn(idx); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func inferAssetCategory(vpath string) string {
	switch strings.ToLower(filepath.Ext(vpath)) {
	case ".blend":
		return "blend"
	case ".png", ".jpg", ".jpeg", ".webp", ".exr", ".hdr", ".tif", ".tiff", ".tx":
		return "image"
	case ".vdb":
		return "vdb"
	case ".abc":
		return "alembic"
	case ".usd", ".usda", ".usdc", ".usdz":
		return "usd"
	case ".ocio":
		return "ocio"
	case ".ttf", ".otf", ".woff", ".woff2":
		return "font"
	case ".ies":
		return "ies"
	case ".osl":
		return "osl"
	case ".wav", ".mp3", ".flac", ".ogg":
		return "audio"
	default:
		return "cache"
	}
}
