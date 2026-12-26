// SPDX-License-Identifier: Apache-2.0
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const blobColumns = `
	sha256, size_bytes, compressed_size_bytes, codec, media_type,
	ref_pin_count, created_at, last_accessed_at`

const uploadColumns = `
	upload_id, target_sha256, total_size, chunk_size, total_chunks,
	received_chunks_json, codec, expires_at, created_at`

func (s *SQLiteStore) RecordBlob(ctx context.Context, b protocol.BlobMeta) error {
	if !protocol.IsValidSHA256Hex(b.SHA256) {
		return fmt.Errorf("%w: invalid blob sha256 %q", protocol.ErrInvalidRequest, b.SHA256)
	}
	now := s.now()
	if b.Codec == "" {
		b.Codec = protocol.CodecIdentity
	}
	if b.MediaType == "" {
		b.MediaType = "application/octet-stream"
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = now
	}
	if b.LastAccessedAt.IsZero() {
		b.LastAccessedAt = now
	}
	if b.RefPinCount < 0 {
		b.RefPinCount = 0
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO cas_blobs (`+blobColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(sha256) DO UPDATE SET
				size_bytes = excluded.size_bytes,
				compressed_size_bytes = excluded.compressed_size_bytes,
				codec = excluded.codec,
				media_type = excluded.media_type,
				last_accessed_at = MAX(cas_blobs.last_accessed_at, excluded.last_accessed_at)`,
			b.SHA256, b.SizeBytes, b.CompressedSizeBytes, string(b.Codec), b.MediaType,
			b.RefPinCount, toUnixNano(b.CreatedAt), toUnixNano(b.LastAccessedAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) HasBlobs(ctx context.Context, hashes []string) (map[string]protocol.BlobMeta, error) {
	result := make(map[string]protocol.BlobMeta, len(hashes))
	unique := dedupeNonEmpty(hashes)
	if len(unique) == 0 {
		return result, nil
	}

	const batchSize = 500
	for start := 0; start < len(unique); start += batchSize {
		end := start + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		ph := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, h := range chunk {
			ph[i] = "?"
			args[i] = h
		}
		rows, err := s.readDB.QueryContext(ctx,
			`SELECT `+blobColumns+` FROM cas_blobs WHERE sha256 IN (`+strings.Join(ph, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, mapSQLiteErr(err)
		}
		for rows.Next() {
			b, err := scanBlob(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			result[b.SHA256] = b
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *SQLiteStore) TouchBlobs(ctx context.Context, hashes []string, now time.Time) error {
	unique := dedupeNonEmpty(hashes)
	if len(unique) == 0 {
		return nil
	}
	if now.IsZero() {
		now = s.now()
	}
	nowNano := toUnixNano(now)

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		const batchSize = 500
		for start := 0; start < len(unique); start += batchSize {
			end := start + batchSize
			if end > len(unique) {
				end = len(unique)
			}
			chunk := unique[start:end]
			ph := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)+2)
			args = append(args, nowNano, nowNano)
			for i, h := range chunk {
				ph[i] = "?"
				args = append(args, h)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE cas_blobs
				SET last_accessed_at = CASE WHEN last_accessed_at < ? THEN ? ELSE last_accessed_at END
				WHERE sha256 IN (`+strings.Join(ph, ",")+`)`,
				args...,
			); err != nil {
				return mapSQLiteErr(err)
			}
		}
		return nil
	})
}

func pinBlobsTx(ctx context.Context, conn *sql.Conn, ownerType, ownerID string, hashes []string, now time.Time) error {
	unique := dedupeNonEmpty(hashes)
	if len(unique) == 0 {
		return nil
	}
	nowNano := toUnixNano(now)
	for _, sha := range unique {
		if !protocol.IsValidSHA256Hex(sha) {
			return fmt.Errorf("%w: invalid pinned sha256 %q", protocol.ErrInvalidRequest, sha)
		}
		// Ensure blob exists and atomically increment ref_pin_count.
		res, err := conn.ExecContext(ctx, `
			UPDATE cas_blobs
			SET ref_pin_count = ref_pin_count + 1,
				last_accessed_at = CASE WHEN last_accessed_at < ? THEN ? ELSE last_accessed_at END
			WHERE sha256 = ?`,
			nowNano, nowNano, sha,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: cas blob %s missing for %s pin %s", protocol.ErrNotFound, sha, ownerType, ownerID)
		}

		if _, err := conn.ExecContext(ctx, `
			INSERT INTO cas_pins (owner_type, owner_id, sha256, created_at)
			VALUES (?, ?, ?, ?)`,
			ownerType, ownerID, sha, nowNano,
		); err != nil {
			return mapSQLiteErr(err)
		}
	}
	return nil
}

func releasePinsTx(ctx context.Context, conn *sql.Conn, ownerType, ownerID string) error {
	rows, err := conn.QueryContext(ctx,
		`SELECT sha256 FROM cas_pins WHERE owner_type = ? AND owner_id = ?`,
		ownerType, ownerID,
	)
	if err != nil {
		return mapSQLiteErr(err)
	}
	var shas []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			_ = rows.Close()
			return err
		}
		shas = append(shas, sha)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if len(shas) == 0 {
		return nil
	}

	if _, err := conn.ExecContext(ctx,
		`DELETE FROM cas_pins WHERE owner_type = ? AND owner_id = ?`,
		ownerType, ownerID,
	); err != nil {
		return mapSQLiteErr(err)
	}

	for _, sha := range shas {
		if _, err := conn.ExecContext(ctx, `
			UPDATE cas_blobs
			SET ref_pin_count = CASE WHEN ref_pin_count > 0 THEN ref_pin_count - 1 ELSE 0 END
			WHERE sha256 = ?`,
			sha,
		); err != nil {
			return mapSQLiteErr(err)
		}
	}
	return nil
}

func (s *SQLiteStore) ReleasePins(ctx context.Context, ownerType, ownerID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return releasePinsTx(ctx, conn, ownerType, ownerID)
	})
}

func (s *SQLiteStore) SelectEvictableBlobs(ctx context.Context, graceCutoff time.Time, limit int) ([]protocol.BlobMeta, error) {
	query := `
		SELECT ` + blobColumns + `
		FROM cas_blobs b
		WHERE b.ref_pin_count = 0 AND b.last_accessed_at <= ?
		  AND NOT EXISTS (SELECT 1 FROM cas_pins p WHERE p.sha256 = b.sha256)
		  AND NOT EXISTS (SELECT 1 FROM sample_contributions sc WHERE sc.exr_blob_sha256 = b.sha256)
		  AND NOT EXISTS (SELECT 1 FROM artifacts a WHERE a.blob_sha256 = b.sha256)
		ORDER BY b.last_accessed_at ASC, b.sha256 ASC`
	args := []any{toUnixNano(graceCutoff)}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var blobs []protocol.BlobMeta
	for rows.Next() {
		b, err := scanBlob(rows)
		if err != nil {
			return nil, err
		}
		blobs = append(blobs, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return blobs, nil
}

// DeleteBlobIfUnpinned atomically deletes a CAS blob row inside BEGIN IMMEDIATE
// ONLY if ref_pin_count == 0 and no pins/contributions/artifacts reference it.
func (s *SQLiteStore) DeleteBlobIfUnpinned(ctx context.Context, sha256 string) (bool, error) {
	var deleted bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			DELETE FROM cas_blobs
			WHERE sha256 = ?
			  AND ref_pin_count = 0
			  AND NOT EXISTS (SELECT 1 FROM cas_pins WHERE sha256 = ?)
			  AND NOT EXISTS (SELECT 1 FROM sample_contributions WHERE exr_blob_sha256 = ?)
			  AND NOT EXISTS (SELECT 1 FROM artifacts WHERE blob_sha256 = ?)`,
			sha256, sha256, sha256, sha256,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		deleted = affected > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

func (s *SQLiteStore) UpsertChunkedUpload(ctx context.Context, u protocol.ChunkedUpload) error {
	if strings.TrimSpace(u.UploadID) == "" || !protocol.IsValidSHA256Hex(u.TargetSHA256) {
		return fmt.Errorf("%w: upload_id and valid target_sha256 are required", protocol.ErrInvalidRequest)
	}
	now := s.now()
	if u.Codec == "" {
		u.Codec = protocol.CodecZstd
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	if u.ExpiresAt.IsZero() {
		u.ExpiresAt = now.Add(24 * time.Hour)
	}
	chunksJSON, err := marshalJSON(u.ReceivedChunks, "[]")
	if err != nil {
		return fmt.Errorf("marshal received_chunks: %w", err)
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO cas_uploads (`+uploadColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(upload_id) DO UPDATE SET
				total_size = excluded.total_size,
				chunk_size = excluded.chunk_size,
				total_chunks = excluded.total_chunks,
				received_chunks_json = excluded.received_chunks_json,
				codec = excluded.codec,
				expires_at = excluded.expires_at,
				created_at = excluded.created_at`,
			u.UploadID, u.TargetSHA256, u.TotalSize, u.ChunkSize, u.TotalChunks,
			chunksJSON, string(u.Codec), toUnixNano(u.ExpiresAt), toUnixNano(u.CreatedAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) GetChunkedUpload(ctx context.Context, uploadID string) (protocol.ChunkedUpload, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+uploadColumns+` FROM cas_uploads WHERE upload_id = ?`, uploadID)
	var (
		u           protocol.ChunkedUpload
		chunksJSON  string
		codecStr    string
		expiresNano int64
		createdNano int64
	)
	err := row.Scan(
		&u.UploadID, &u.TargetSHA256, &u.TotalSize, &u.ChunkSize, &u.TotalChunks,
		&chunksJSON, &codecStr, &expiresNano, &createdNano,
	)
	if err != nil {
		return protocol.ChunkedUpload{}, mapSQLiteErr(err)
	}
	u.Codec = protocol.Codec(codecStr)
	u.ExpiresAt = fromUnixNano(expiresNano)
	u.CreatedAt = fromUnixNano(createdNano)
	if err := json.Unmarshal([]byte(chunksJSON), &u.ReceivedChunks); err != nil {
		return protocol.ChunkedUpload{}, fmt.Errorf("unmarshal received_chunks: %w", err)
	}
	return u, nil
}

// ExpiredUploadIDs also finds abandoned rows whose staging directory
// disappeared. The CAS rechecks expiry under its upload lock before removal.
func (s *SQLiteStore) ExpiredUploadIDs(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.readDB.QueryContext(ctx, "SELECT upload_id FROM cas_uploads WHERE expires_at <= ?", toUnixNano(now))
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *SQLiteStore) DeleteChunkedUpload(ctx context.Context, uploadID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DELETE FROM cas_uploads WHERE upload_id = ?`, uploadID)
		return mapSQLiteErr(err)
	})
}

func scanBlob(sc rowScanner) (protocol.BlobMeta, error) {
	var (
		b                protocol.BlobMeta
		codecStr         string
		createdNano      int64
		lastAccessedNano int64
	)
	err := sc.Scan(
		&b.SHA256, &b.SizeBytes, &b.CompressedSizeBytes, &codecStr, &b.MediaType,
		&b.RefPinCount, &createdNano, &lastAccessedNano,
	)
	if err != nil {
		return protocol.BlobMeta{}, err
	}
	b.Codec = protocol.Codec(codecStr)
	b.CreatedAt = fromUnixNano(createdNano)
	b.LastAccessedAt = fromUnixNano(lastAccessedNano)
	return b, nil
}

func dedupeNonEmpty(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
