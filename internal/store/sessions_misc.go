// SPDX-License-Identifier: Apache-2.0
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const sessionColumns = `
	session_id, name, manifest_hash, assigned_worker_id, state,
	blender_version, engine, epoch, latest_rev, applied_rev, completed_rev,
	lease_expires_at, created_by, created_at, updated_at`

const artifactColumns = `
	artifact_id, job_id, kind, name, frame_num, samples_accumulated,
	blob_sha256, content_type, size_bytes, created_at`

const tokenColumns = `
	token_id, token_prefix, token_hash, role, subject_id, scopes_json,
	pubkey_ed25519, single_use, used_at, expires_at, revoked_at, created_at`

func (s *SQLiteStore) CreateSessionWithPins(ctx context.Context, sess protocol.WarmSession, casHashes []string) error {
	if strings.TrimSpace(sess.SessionID) == "" || strings.TrimSpace(sess.AssignedWorkerID) == "" {
		return fmt.Errorf("%w: session_id and assigned_worker_id are required", protocol.ErrInvalidRequest)
	}
	now := s.now()
	if sess.State == "" {
		sess.State = protocol.SessionProvisioning
	}
	if sess.Epoch == 0 {
		sess.Epoch = 1
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = now
	}
	if sess.LeaseExpiresAt.IsZero() {
		sess.LeaseExpiresAt = now.Add(5 * time.Minute)
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Closed epoch snapshots are pin owners only. They must never
		// overwrite the active live reservation during resync.
		if sess.State != protocol.SessionClosed && sess.State != protocol.SessionExpired {
			targets := sess.WorkerIDs
			if len(targets) == 0 {
				targets = []string{sess.AssignedWorkerID}
			}
			seen := make(map[string]struct{}, len(targets))
			for _, wid := range targets {
				if wid == "" {
					continue
				}
				if _, dup := seen[wid]; dup {
					continue
				}
				seen[wid] = struct{}{}
				res, err := conn.ExecContext(ctx, `
					UPDATE workers SET active_session_id = ?, updated_at = ?
					WHERE worker_id = ? AND status = 'ready' AND active_tasks = 0
					  AND (active_session_id IS NULL OR active_session_id = '')`,
					sess.SessionID, toUnixNano(now), wid)
				if err != nil {
					return mapSQLiteErr(err)
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n != 1 {
					return protocol.ErrConflict
				}
			}
		}

		_, err := conn.ExecContext(ctx, `
			INSERT INTO warm_sessions (`+sessionColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sess.SessionID, sess.Name, sess.ManifestHash, sess.AssignedWorkerID, string(sess.State),
			sess.BlenderVersion, string(sess.Engine), int64(sess.Epoch), int64(sess.LatestRev),
			int64(sess.AppliedRev), int64(sess.CompletedRev),
			toUnixNano(sess.LeaseExpiresAt), sess.CreatedBy, toUnixNano(sess.CreatedAt), toUnixNano(sess.UpdatedAt),
		)
		if err != nil {
			return mapSQLiteErr(err)
		}

		if err := pinBlobsTx(ctx, conn, "session", sess.SessionID, casHashes, now); err != nil {
			return err
		}

		return nil
	})
}

func (s *SQLiteStore) UpdateSessionState(ctx context.Context, sessionID string, patch protocol.SessionPatch) error {
	now := s.now()
	nowNano := toUnixNano(now)

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		sess, err := getSessionQuery(ctx, conn, sessionID)
		if err != nil {
			return err
		}
		if sess.State == protocol.SessionClosed || sess.State == protocol.SessionExpired {
			return protocol.ErrStaleLease
		}

		if patch.State != nil {
			sess.State = *patch.State
		}
		if patch.ManifestHash != nil {
			sess.ManifestHash = *patch.ManifestHash
		}
		if patch.Epoch != nil {
			sess.Epoch = *patch.Epoch
		}
		if patch.LatestRev != nil {
			sess.LatestRev = *patch.LatestRev
		}
		if patch.AppliedRev != nil {
			sess.AppliedRev = *patch.AppliedRev
		}
		if patch.CompletedRev != nil {
			sess.CompletedRev = *patch.CompletedRev
		}
		if patch.LeaseExpiresAt != nil {
			sess.LeaseExpiresAt = *patch.LeaseExpiresAt
		}
		sess.UpdatedAt = now

		if _, err := conn.ExecContext(ctx, `
			UPDATE warm_sessions
			SET state = ?,
				manifest_hash = ?,
				epoch = ?,
				latest_rev = ?,
				applied_rev = ?,
				completed_rev = ?,
				lease_expires_at = ?,
				updated_at = ?
			WHERE session_id = ?`,
			string(sess.State), sess.ManifestHash, int64(sess.Epoch), int64(sess.LatestRev),
			int64(sess.AppliedRev), int64(sess.CompletedRev),
			toUnixNano(sess.LeaseExpiresAt), nowNano, sessionID,
		); err != nil {
			return mapSQLiteErr(err)
		}

		if sess.State == protocol.SessionClosed || sess.State == protocol.SessionExpired {
			if _, err := conn.ExecContext(ctx, `
				UPDATE workers
				SET active_session_id = NULL, updated_at = ?
				WHERE active_session_id = ?`,
				nowNano, sessionID,
			); err != nil {
				return mapSQLiteErr(err)
			}
			return releasePinsTx(ctx, conn, "session", sessionID)
		}
		return nil
	})
}

// ReleaseSessionWorker clears a single worker's session reservation when it detaches
// from a multi-worker tiled session while the primary session remains open.
func (s *SQLiteStore) ReleaseSessionWorker(ctx context.Context, workerID, sessionID string) error {
	nowNano := toUnixNano(s.now())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE workers
			SET active_session_id = NULL, updated_at = ?
			WHERE worker_id = ? AND active_session_id = ?`,
			nowNano, workerID, sessionID,
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) GetSession(ctx context.Context, sessionID string) (protocol.WarmSession, error) {
	return getSessionQuery(ctx, s.readDB, sessionID)
}

func getSessionQuery(ctx context.Context, q querier, sessionID string) (protocol.WarmSession, error) {
	row := q.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM warm_sessions WHERE session_id = ?`, sessionID)
	sess, err := scanSession(row)
	if err != nil {
		return protocol.WarmSession{}, mapSQLiteErr(err)
	}
	return sess, nil
}

func (s *SQLiteStore) ListActiveSessions(ctx context.Context) ([]protocol.WarmSession, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+sessionColumns+`
		FROM warm_sessions
		WHERE state NOT IN ('CLOSED', 'EXPIRED')
		ORDER BY created_at DESC, session_id ASC`,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var sessions []protocol.WarmSession
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessions, nil
}

func (s *SQLiteStore) ExpireStaleSessions(ctx context.Context, now time.Time) ([]protocol.WarmSession, error) {
	return s.expireSessionsWhere(ctx, now, `state NOT IN ('CLOSED', 'EXPIRED') AND lease_expires_at <= ?`, true)
}

// ExpireAllActiveSessions expires any warm sessions left open from a previous Manager process.
func (s *SQLiteStore) ExpireAllActiveSessions(ctx context.Context, now time.Time) ([]protocol.WarmSession, error) {
	return s.expireSessionsWhere(ctx, now, `state NOT IN ('CLOSED', 'EXPIRED')`, false)
}

func (s *SQLiteStore) expireSessionsWhere(ctx context.Context, now time.Time, whereClause string, bindNow bool) ([]protocol.WarmSession, error) {
	if now.IsZero() {
		now = s.now()
	}
	nowNano := toUnixNano(now)
	var expired []protocol.WarmSession

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var args []any
		if bindNow {
			args = append(args, nowNano)
		}
		rows, err := conn.QueryContext(ctx, `
			SELECT `+sessionColumns+`
			FROM warm_sessions
			WHERE `+whereClause+`
			ORDER BY lease_expires_at ASC, session_id ASC`,
			args...,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		for rows.Next() {
			sess, err := scanSession(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			expired = append(expired, sess)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for i := range expired {
			sess := &expired[i]
			if _, err := conn.ExecContext(ctx, `
				UPDATE warm_sessions
				SET state = 'EXPIRED', updated_at = ?
				WHERE session_id = ?`,
				nowNano, sess.SessionID,
			); err != nil {
				return mapSQLiteErr(err)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE workers
				SET active_session_id = NULL, updated_at = ?
				WHERE active_session_id = ?`,
				nowNano, sess.SessionID,
			); err != nil {
				return mapSQLiteErr(err)
			}
			if err := releasePinsTx(ctx, conn, "session", sess.SessionID); err != nil {
				return err
			}
			sess.State = protocol.SessionExpired
			sess.UpdatedAt = now
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return expired, nil
}

func (s *SQLiteStore) InsertArtifact(ctx context.Context, a protocol.Artifact) error {
	now := s.now()
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return insertArtifactTx(ctx, conn, a, now)
	})
}

func insertArtifactTx(ctx context.Context, conn *sql.Conn, a protocol.Artifact, now time.Time) error {
	if strings.TrimSpace(a.ArtifactID) == "" || strings.TrimSpace(a.JobID) == "" {
		return fmt.Errorf("%w: artifact_id and job_id are required", protocol.ErrInvalidRequest)
	}
	if a.Name != "" && !protocol.IsSafeArtifactName(a.Name) {
		return fmt.Errorf("%w: invalid artifact name %q", protocol.ErrInvalidRequest, a.Name)
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO artifacts (`+artifactColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ArtifactID, a.JobID, string(a.Kind), a.Name,
		nullInt(a.FrameNum), nullInt(a.SamplesAccumulated),
		a.BlobSHA256, a.ContentType, a.SizeBytes, toUnixNano(a.CreatedAt),
	)
	return mapSQLiteErr(err)
}

func (s *SQLiteStore) ListArtifacts(ctx context.Context, jobID string) ([]protocol.Artifact, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+artifactColumns+`
		FROM artifacts
		WHERE job_id = ?
		ORDER BY created_at DESC, artifact_id ASC`,
		jobID,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var list []protocol.Artifact
	for rows.Next() {
		var (
			a           protocol.Artifact
			kindStr     string
			frameNI     sql.NullInt64
			samplesNI   sql.NullInt64
			createdNano int64
		)
		if err := rows.Scan(
			&a.ArtifactID, &a.JobID, &kindStr, &a.Name, &frameNI, &samplesNI,
			&a.BlobSHA256, &a.ContentType, &a.SizeBytes, &createdNano,
		); err != nil {
			return nil, err
		}
		a.Kind = protocol.ArtifactKind(kindStr)
		a.FrameNum = fromNullInt(frameNI)
		a.SamplesAccumulated = fromNullInt(samplesNI)
		a.CreatedAt = fromUnixNano(createdNano)
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

func (s *SQLiteStore) CreateToken(ctx context.Context, t protocol.AuthTokenRecord) error {
	if strings.TrimSpace(t.TokenID) == "" || strings.TrimSpace(t.TokenPrefix) == "" || len(t.TokenHash) == 0 {
		return fmt.Errorf("%w: token_id, token_prefix, and token_hash are required", protocol.ErrInvalidRequest)
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = s.now()
	}
	scopesJSON, err := marshalJSON(t.Scopes, "[]")
	if err != nil {
		return fmt.Errorf("marshal scopes: %w", err)
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO auth_tokens (`+tokenColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.TokenID, t.TokenPrefix, t.TokenHash, string(t.Role), t.SubjectID, scopesJSON,
			t.PubKeyEd25519, boolToInt(t.SingleUse), toNullUnixNano(t.UsedAt),
			toNullUnixNano(t.ExpiresAt), toNullUnixNano(t.RevokedAt), toUnixNano(t.CreatedAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) LookupTokenByPrefix(ctx context.Context, prefix string) ([]protocol.AuthTokenRecord, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+tokenColumns+`
		FROM auth_tokens
		WHERE token_prefix = ? AND revoked_at IS NULL
		ORDER BY created_at DESC`,
		prefix,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	return scanTokens(rows)
}

func (s *SQLiteStore) ListTokens(ctx context.Context) ([]protocol.AuthTokenRecord, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+tokenColumns+`
		FROM auth_tokens
		ORDER BY created_at DESC, token_id ASC`,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	return scanTokens(rows)
}

// MarkTokenUsed atomically marks a token as used if and only if it is currently unused and unrevoked.
func (s *SQLiteStore) MarkTokenUsed(ctx context.Context, tokenID string, usedAt time.Time) error {
	if usedAt.IsZero() {
		usedAt = s.now()
	}
	usedNano := toUnixNano(usedAt)

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE auth_tokens
			SET used_at = ?
			WHERE token_id = ? AND used_at IS NULL AND revoked_at IS NULL`,
			usedNano, tokenID,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 1 {
			return nil
		}

		var exists int
		err = conn.QueryRowContext(ctx, `SELECT 1 FROM auth_tokens WHERE token_id = ?`, tokenID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.ErrNotFound
		}
		if err != nil {
			return mapSQLiteErr(err)
		}
		return fmt.Errorf("%w: token %s already used or revoked", protocol.ErrConflict, tokenID)
	})
}

func (s *SQLiteStore) RevokeToken(ctx context.Context, tokenID string) error {
	nowNano := toUnixNano(s.now())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE auth_tokens
			SET revoked_at = COALESCE(revoked_at, ?)
			WHERE token_id = ?`,
			nowNano, tokenID,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return protocol.ErrNotFound
		}
		return nil
	})
}

func (s *SQLiteStore) AppendAuditEvent(ctx context.Context, ev protocol.AuditEvent) error {
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = s.now()
	}
	payloadStr := "{}"
	if len(ev.Payload) > 0 {
		payloadStr = string(ev.Payload)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO events_audit (entity_type, entity_id, event_type, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			ev.EntityType, ev.EntityID, ev.EventType, payloadStr, toUnixNano(ev.CreatedAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) ListAuditEvents(ctx context.Context, entityType, entityID string, limit int) ([]protocol.AuditEvent, error) {
	var conds []string
	var args []any
	if entityType != "" {
		conds = append(conds, "entity_type = ?")
		args = append(args, entityType)
	}
	if entityID != "" {
		conds = append(conds, "entity_id = ?")
		args = append(args, entityID)
	}

	query := `SELECT seq, entity_type, entity_id, event_type, payload_json, created_at FROM events_audit`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY seq DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var events []protocol.AuditEvent
	for rows.Next() {
		var (
			ev          protocol.AuditEvent
			payloadStr  string
			createdNano int64
		)
		if err := rows.Scan(&ev.Seq, &ev.EntityType, &ev.EntityID, &ev.EventType, &payloadStr, &createdNano); err != nil {
			return nil, err
		}
		ev.Payload = json.RawMessage(payloadStr)
		ev.CreatedAt = fromUnixNano(createdNano)
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func scanSession(sc rowScanner) (protocol.WarmSession, error) {
	var (
		sess         protocol.WarmSession
		stateStr     string
		engineStr    string
		epoch        int64
		latestRev    int64
		appliedRev   int64
		completedRev int64
		leaseExpNano int64
		createdNano  int64
		updatedNano  int64
	)
	err := sc.Scan(
		&sess.SessionID, &sess.Name, &sess.ManifestHash, &sess.AssignedWorkerID, &stateStr,
		&sess.BlenderVersion, &engineStr, &epoch, &latestRev, &appliedRev, &completedRev,
		&leaseExpNano, &sess.CreatedBy, &createdNano, &updatedNano,
	)
	if err != nil {
		return protocol.WarmSession{}, err
	}
	sess.State = protocol.SessionState(stateStr)
	sess.Engine = protocol.RenderEngine(engineStr)
	sess.Epoch = uint64(epoch)
	sess.LatestRev = uint64(latestRev)
	sess.AppliedRev = uint64(appliedRev)
	sess.CompletedRev = uint64(completedRev)
	sess.LeaseExpiresAt = fromUnixNano(leaseExpNano)
	sess.CreatedAt = fromUnixNano(createdNano)
	sess.UpdatedAt = fromUnixNano(updatedNano)
	return sess, nil
}

func scanTokens(rows *sql.Rows) ([]protocol.AuthTokenRecord, error) {
	var tokens []protocol.AuthTokenRecord
	for rows.Next() {
		var (
			t           protocol.AuthTokenRecord
			roleStr     string
			scopesJSON  string
			singleInt   int
			usedNI      sql.NullInt64
			expNI       sql.NullInt64
			revNI       sql.NullInt64
			createdNano int64
		)
		if err := rows.Scan(
			&t.TokenID, &t.TokenPrefix, &t.TokenHash, &roleStr, &t.SubjectID, &scopesJSON,
			&t.PubKeyEd25519, &singleInt, &usedNI, &expNI, &revNI, &createdNano,
		); err != nil {
			return nil, err
		}
		t.Role = protocol.Role(roleStr)
		t.SingleUse = intToBool(singleInt)
		t.UsedAt = fromNullUnixNano(usedNI)
		t.ExpiresAt = fromNullUnixNano(expNI)
		t.RevokedAt = fromNullUnixNano(revNI)
		t.CreatedAt = fromUnixNano(createdNano)
		if err := json.Unmarshal([]byte(scopesJSON), &t.Scopes); err != nil {
			return nil, fmt.Errorf("unmarshal token scopes: %w", err)
		}
		tokens = append(tokens, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tokens, nil
}
