// SPDX-License-Identifier: Apache-2.0
package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const jobColumns = `
	job_id, render_set_id, name, mode, engine, fidelity_tier, finalizer_profile,
	state, priority, blender_version, manifest_hash, spec_json,
	scout_peak_vram_mb, min_vram_mb, requires_osl, affinity_fingerprint,
	allow_autoexec, autoexec_grant_sig, total_samples, completed_samples,
	total_frames, completed_frames, progress_pct, latest_preview_artifact,
	final_artifact_id, degrade_notes_json, error_code, error_message,
	created_by, created_at, started_at, finished_at, updated_at`

const taskColumns = `
	task_id, job_id, kind, seq_index, hedge_of_task_id, frame_num,
	sample_start, sample_count, seed, state, assigned_worker_id,
	lease_generation, lease_token, lease_expires_at, heartbeat_at,
	attempt, max_attempts, checkpoint_json, output_blob_sha256,
	peak_vram_mb, duration_ms, samples_per_sec, error_class, error_detail,
	started_at, finished_at, updated_at`

const contribColumns = `
	contrib_id, job_id, frame_num, sample_start, sample_count,
	task_id, lease_generation, worker_id, exr_blob_sha256, passes_json, created_at`

func (s *SQLiteStore) CreateRenderSet(ctx context.Context, setID, name string, specJSON []byte, createdBy string, createdAt time.Time) error {
	if strings.TrimSpace(setID) == "" {
		return fmt.Errorf("%w: set_id is required", protocol.ErrInvalidRequest)
	}
	if createdAt.IsZero() {
		createdAt = s.now()
	}
	specStr := "{}"
	if len(specJSON) > 0 {
		specStr = string(specJSON)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO render_sets (set_id, name, spec_json, created_by, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			setID, name, specStr, createdBy, toUnixNano(createdAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) CreateJobWithTasksAndPins(ctx context.Context, job protocol.Job, tasks []protocol.Task, casHashes []string) error {
	if strings.TrimSpace(job.JobID) == "" {
		return fmt.Errorf("%w: job_id is required", protocol.ErrInvalidRequest)
	}
	now := s.now()
	if job.State == "" {
		job.State = protocol.JobQueued
	}
	if job.TotalFrames <= 0 {
		job.TotalFrames = 1
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = now
	}
	specJSON, err := marshalJSON(job.Spec, "{}")
	if err != nil {
		return fmt.Errorf("marshal job spec: %w", err)
	}
	notesJSON, err := marshalJSON(job.DegradeNotes, "[]")
	if err != nil {
		return fmt.Errorf("marshal degrade_notes: %w", err)
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO jobs (`+jobColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			job.JobID, nullString(job.RenderSetID), job.Name, string(job.Mode), string(job.Engine),
			string(job.FidelityTier), string(job.FinalizerProfile), string(job.State), job.Priority,
			job.BlenderVersion, job.ManifestHash, specJSON,
			job.ScoutPeakVRAMMB, job.MinVRAMMB, boolToInt(job.RequiresOSL), job.AffinityFingerprint,
			boolToInt(job.AllowAutoexec), job.AutoexecGrantSig, job.TotalSamples, job.CompletedSamples,
			job.TotalFrames, job.CompletedFrames, job.ProgressPct, nullString(job.LatestPreviewArtifact),
			nullString(job.FinalArtifactID), notesJSON, nullString(job.ErrorCode), nullString(job.ErrorMessage),
			job.CreatedBy, toUnixNano(job.CreatedAt), toNullUnixNano(job.StartedAt), toNullUnixNano(job.FinishedAt),
			toUnixNano(job.UpdatedAt),
		)
		if err != nil {
			return mapSQLiteErr(err)
		}

		for _, t := range tasks {
			if t.JobID == "" {
				t.JobID = job.JobID
			}
			if err := insertTaskTx(ctx, conn, t, now); err != nil {
				return err
			}
		}

		if err := pinBlobsTx(ctx, conn, "job", job.JobID, casHashes, now); err != nil {
			return err
		}
		return nil
	})
}

func (s *SQLiteStore) AddTasks(ctx context.Context, tasks []protocol.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	now := s.now()
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		for _, t := range tasks {
			if err := insertTaskTx(ctx, conn, t, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func insertTaskTx(ctx context.Context, conn *sql.Conn, t protocol.Task, now time.Time) error {
	if strings.TrimSpace(t.TaskID) == "" || strings.TrimSpace(t.JobID) == "" {
		return fmt.Errorf("%w: task_id and job_id are required", protocol.ErrInvalidRequest)
	}
	if t.State == "" {
		t.State = protocol.TaskQueued
	}
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = 4
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = now
	}
	checkpointStr := "{}"
	if len(t.Checkpoint) > 0 {
		checkpointStr = string(t.Checkpoint)
	}

	_, err := conn.ExecContext(ctx, `
		INSERT INTO tasks (`+taskColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.JobID, string(t.Kind), t.SeqIndex, nullString(t.HedgeOfTaskID), t.FrameNum,
		t.SampleStart, t.SampleCount, t.Seed, string(t.State), nullString(t.AssignedWorkerID),
		t.LeaseGeneration, nullString(t.LeaseToken), toNullUnixNano(t.LeaseExpiresAt), toNullUnixNano(t.HeartbeatAt),
		t.Attempt, t.MaxAttempts, checkpointStr, nullString(t.OutputBlobSHA256),
		t.PeakVRAMMB, sql.NullInt64{Int64: t.DurationMS, Valid: t.DurationMS > 0},
		sql.NullFloat64{Float64: t.SamplesPerSec, Valid: t.SamplesPerSec > 0},
		nullString(string(t.ErrorClass)), nullString(t.ErrorDetail),
		toNullUnixNano(t.StartedAt), toNullUnixNano(t.FinishedAt), toUnixNano(t.UpdatedAt),
	)
	return mapSQLiteErr(err)
}

func (s *SQLiteStore) GetJob(ctx context.Context, jobID string) (protocol.Job, error) {
	return getJobQuery(ctx, s.readDB, jobID)
}

func getJobQuery(ctx context.Context, q querier, jobID string) (protocol.Job, error) {
	row := q.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE job_id = ?`, jobID)
	j, err := scanJob(row)
	if err != nil {
		return protocol.Job{}, mapSQLiteErr(err)
	}
	return j, nil
}

func (s *SQLiteStore) ListJobs(ctx context.Context, filter protocol.JobFilter) ([]protocol.Job, error) {
	var conds []string
	var args []any

	if len(filter.States) > 0 {
		ph := make([]string, len(filter.States))
		for i, st := range filter.States {
			ph[i] = "?"
			args = append(args, string(st))
		}
		conds = append(conds, "state IN ("+strings.Join(ph, ",")+")")
	}
	if filter.RenderSetID != "" {
		conds = append(conds, "render_set_id = ?")
		args = append(args, filter.RenderSetID)
	}
	if filter.CreatedBy != "" {
		conds = append(conds, "created_by = ?")
		args = append(args, filter.CreatedBy)
	}

	query := `SELECT ` + jobColumns + ` FROM jobs`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY priority DESC, created_at ASC, job_id ASC`
	if filter.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, filter.Limit)
	}

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var jobs []protocol.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (s *SQLiteStore) UpdateJobState(ctx context.Context, jobID string, state protocol.JobState, patch protocol.JobStatePatch) error {
	now := s.now()
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		j, err := getJobQuery(ctx, conn, jobID)
		if err != nil {
			return err
		}

		if state != "" {
			j.State = state
		}
		if j.State == protocol.JobRunning && j.StartedAt == nil {
			t := now
			j.StartedAt = &t
		}
		if isTerminalJobState(j.State) && j.FinishedAt == nil {
			t := now
			j.FinishedAt = &t
		}

		if patch.ScoutPeakVRAMMB != nil {
			j.ScoutPeakVRAMMB = *patch.ScoutPeakVRAMMB
		}
		if patch.MinVRAMMB != nil {
			j.MinVRAMMB = *patch.MinVRAMMB
		}
		if patch.CompletedSamples != nil {
			j.CompletedSamples = *patch.CompletedSamples
		}
		if patch.CompletedFrames != nil {
			j.CompletedFrames = *patch.CompletedFrames
		}
		if patch.ProgressPct != nil {
			j.ProgressPct = *patch.ProgressPct
		}
		if patch.LatestPreviewArtifact != nil {
			j.LatestPreviewArtifact = *patch.LatestPreviewArtifact
		}
		if patch.FinalArtifactID != nil {
			j.FinalArtifactID = *patch.FinalArtifactID
		}
		if patch.DegradeNotes != nil {
			j.DegradeNotes = patch.DegradeNotes
		}
		if patch.ErrorCode != nil {
			j.ErrorCode = *patch.ErrorCode
		}
		if patch.ErrorMessage != nil {
			j.ErrorMessage = *patch.ErrorMessage
		}
		j.UpdatedAt = now

		notesJSON, err := marshalJSON(j.DegradeNotes, "[]")
		if err != nil {
			return fmt.Errorf("marshal degrade_notes: %w", err)
		}

		_, err = conn.ExecContext(ctx, `
			UPDATE jobs
			SET state = ?,
				scout_peak_vram_mb = ?,
				min_vram_mb = ?,
				completed_samples = ?,
				completed_frames = ?,
				progress_pct = ?,
				latest_preview_artifact = ?,
				final_artifact_id = ?,
				degrade_notes_json = ?,
				error_code = ?,
				error_message = ?,
				started_at = ?,
				finished_at = ?,
				updated_at = ?
			WHERE job_id = ?`,
			string(j.State), j.ScoutPeakVRAMMB, j.MinVRAMMB,
			j.CompletedSamples, j.CompletedFrames, j.ProgressPct,
			nullString(j.LatestPreviewArtifact), nullString(j.FinalArtifactID),
			notesJSON, nullString(j.ErrorCode), nullString(j.ErrorMessage),
			toNullUnixNano(j.StartedAt), toNullUnixNano(j.FinishedAt),
			toUnixNano(j.UpdatedAt), jobID,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		if isTerminalJobState(j.State) {
			return releasePinsTx(ctx, conn, "job", jobID)
		}
		return nil
	})
}

func (s *SQLiteStore) GetTask(ctx context.Context, taskID string) (protocol.Task, error) {
	return getTaskQuery(ctx, s.readDB, taskID)
}

func getTaskQuery(ctx context.Context, q querier, taskID string) (protocol.Task, error) {
	row := q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	t, err := scanTask(row)
	if err != nil {
		return protocol.Task{}, mapSQLiteErr(err)
	}
	return t, nil
}

func (s *SQLiteStore) ListTasksByJob(ctx context.Context, jobID string) ([]protocol.Task, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE job_id = ? ORDER BY seq_index ASC, task_id ASC`,
		jobID,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var tasks []protocol.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (s *SQLiteStore) ClaimNextTask(ctx context.Context, req protocol.TaskClaimRequest) (*protocol.Task, error) {
	if strings.TrimSpace(req.WorkerID) == "" {
		return nil, fmt.Errorf("%w: worker_id is required", protocol.ErrInvalidRequest)
	}
	now := req.Now
	if now.IsZero() {
		now = s.now()
	}
	ttl := req.LeaseTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}

	engineSet := make(map[protocol.RenderEngine]struct{}, len(req.SupportedEngines))
	for _, e := range req.SupportedEngines {
		engineSet[e] = struct{}{}
	}
	kindSet := make(map[protocol.TaskKind]struct{}, len(req.AllowedTaskKinds))
	for _, k := range req.AllowedTaskKinds {
		kindSet[k] = struct{}{}
	}

	var claimed *protocol.Task

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT
				t.task_id, t.job_id, t.kind, t.seq_index, t.hedge_of_task_id, t.frame_num,
				t.sample_start, t.sample_count, t.seed, t.state, t.assigned_worker_id,
				t.lease_generation, t.lease_token, t.lease_expires_at, t.heartbeat_at,
				t.attempt, t.max_attempts, t.checkpoint_json, t.output_blob_sha256,
				t.peak_vram_mb, t.duration_ms, t.samples_per_sec, t.error_class, t.error_detail,
				t.started_at, t.finished_at, t.updated_at,
				j.state, j.engine, j.fidelity_tier, j.blender_version, j.affinity_fingerprint,
				COALESCE(ho.assigned_worker_id, '')
			FROM tasks t
			JOIN jobs j ON j.job_id = t.job_id
			LEFT JOIN job_worker_strikes st ON st.job_id = t.job_id AND st.worker_id = ?
			LEFT JOIN tasks ho ON ho.task_id = t.hedge_of_task_id
			WHERE t.state = 'QUEUED'
			  AND NOT EXISTS (
				SELECT 1 FROM tasks done
				WHERE done.job_id = t.job_id AND done.kind = t.kind AND done.frame_num = t.frame_num
				  AND done.sample_start = t.sample_start AND done.sample_count = t.sample_count
				  AND done.state = 'COMPLETED'
			  )
			  AND (j.state IN ('QUEUED', 'RUNNING') OR (j.state = 'MERGING' AND t.kind = 'FINALIZE_MERGE'))
			  AND COALESCE(st.quarantined, 0) = 0
			  AND (CASE WHEN j.min_vram_mb > j.scout_peak_vram_mb THEN j.min_vram_mb ELSE j.scout_peak_vram_mb END) <= ?
			  AND (j.requires_osl = 0 OR ? = 1)
			  AND (j.allow_autoexec = 0 OR ? = 1)
			ORDER BY j.priority DESC, j.created_at ASC, t.seq_index ASC, t.task_id ASC`,
			req.WorkerID, req.AdmissionBudgetMB, boolToInt(req.SupportsOSL), boolToInt(req.AllowAutoexec),
		)
		if err != nil {
			return mapSQLiteErr(err)
		}

		var (
			selected         protocol.Task
			selectedJobState protocol.JobState
			found            bool
		)

		for rows.Next() {
			var (
				t                 protocol.Task
				kindStr           string
				hedgeNS           sql.NullString
				stateStr          string
				assignedNS        sql.NullString
				leaseTokenNS      sql.NullString
				leaseExpNI        sql.NullInt64
				hbNI              sql.NullInt64
				checkpointStr     string
				outputNS          sql.NullString
				durNI             sql.NullInt64
				spsNF             sql.NullFloat64
				errClassNS        sql.NullString
				errDetailNS       sql.NullString
				startedNI         sql.NullInt64
				finishedNI        sql.NullInt64
				updatedNano       int64
				jobStateStr       string
				engineStr         string
				fidelityStr       string
				blenderVersion    string
				affinityFP        string
				hedgeOrigWorkerID string
			)
			if err := rows.Scan(
				&t.TaskID, &t.JobID, &kindStr, &t.SeqIndex, &hedgeNS, &t.FrameNum,
				&t.SampleStart, &t.SampleCount, &t.Seed, &stateStr, &assignedNS,
				&t.LeaseGeneration, &leaseTokenNS, &leaseExpNI, &hbNI,
				&t.Attempt, &t.MaxAttempts, &checkpointStr, &outputNS,
				&t.PeakVRAMMB, &durNI, &spsNF, &errClassNS, &errDetailNS,
				&startedNI, &finishedNI, &updatedNano,
				&jobStateStr, &engineStr, &fidelityStr, &blenderVersion, &affinityFP,
				&hedgeOrigWorkerID,
			); err != nil {
				_ = rows.Close()
				return err
			}

			t.Kind = protocol.TaskKind(kindStr)
			t.State = protocol.TaskState(stateStr)
			if hedgeNS.Valid {
				t.HedgeOfTaskID = hedgeNS.String
			}
			if assignedNS.Valid {
				t.AssignedWorkerID = assignedNS.String
			}
			if leaseTokenNS.Valid {
				t.LeaseToken = leaseTokenNS.String
			}
			t.LeaseExpiresAt = fromNullUnixNano(leaseExpNI)
			t.HeartbeatAt = fromNullUnixNano(hbNI)
			t.Checkpoint = json.RawMessage(checkpointStr)
			if outputNS.Valid {
				t.OutputBlobSHA256 = outputNS.String
			}
			if durNI.Valid {
				t.DurationMS = durNI.Int64
			}
			if spsNF.Valid {
				t.SamplesPerSec = spsNF.Float64
			}
			if errClassNS.Valid {
				t.ErrorClass = protocol.ErrorClass(errClassNS.String)
			}
			if errDetailNS.Valid {
				t.ErrorDetail = errDetailNS.String
			}
			t.StartedAt = fromNullUnixNano(startedNI)
			t.FinishedAt = fromNullUnixNano(finishedNI)
			t.UpdatedAt = fromUnixNano(updatedNano)

			// Engine capability check.
			if _, ok := engineSet[protocol.RenderEngine(engineStr)]; !ok {
				continue
			}
			// Blender version compatibility check.
			if !versionListMatches(req.SupportedVersions, blenderVersion) {
				continue
			}
			// Task kind allowlist check.
			if len(kindSet) > 0 {
				if _, ok := kindSet[t.Kind]; !ok {
					continue
				}
			}
			// Affinity fingerprint check for STRICT / REFERENCE fidelity tiers.
			ft := protocol.FidelityTier(fidelityStr)
			if (ft == protocol.FidelityStrict || ft == protocol.FidelityReference) &&
				affinityFP != "" && req.AffinityFingerprint != affinityFP {
				continue
			}
			// Avoid dispatching a hedge task to the same worker already running the original.
			if t.HedgeOfTaskID != "" && hedgeOrigWorkerID == req.WorkerID {
				continue
			}

			selected = t
			selectedJobState = protocol.JobState(jobStateStr)
			found = true
			break
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		if !found {
			return nil
		}

		leaseToken, err := randomHex(16)
		if err != nil {
			return err
		}
		newGen := selected.LeaseGeneration + 1
		expiresAt := now.Add(ttl)
		nowNano := toUnixNano(now)
		expNano := toUnixNano(expiresAt)

		res, err := conn.ExecContext(ctx, `
			UPDATE workers SET active_tasks = active_tasks + 1, updated_at = ?
			WHERE worker_id = ? AND status = 'ready'
			  AND (active_session_id IS NULL OR active_session_id = '')`, nowNano, req.WorkerID)
		if err != nil {
			return mapSQLiteErr(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			// No task has been changed if the live coordinator won the race.
			return nil
		}

		res, err = conn.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'DISPATCHED',
				assigned_worker_id = ?,
				lease_generation = ?,
				lease_token = ?,
				lease_expires_at = ?,
				heartbeat_at = ?,
				attempt = attempt + 1,
				started_at = COALESCE(started_at, ?),
				updated_at = ?
			WHERE task_id = ? AND state = 'QUEUED'`,
			req.WorkerID, newGen, leaseToken, expNano, nowNano, nowNano, nowNano, selected.TaskID,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("%w: task %s changed concurrently", protocol.ErrConflict, selected.TaskID)
		}

		if selectedJobState == protocol.JobQueued {
			if _, err := conn.ExecContext(ctx, `
				UPDATE jobs
				SET state = 'RUNNING',
					started_at = COALESCE(started_at, ?),
					updated_at = ?
				WHERE job_id = ? AND state = 'QUEUED'`,
				nowNano, nowNano, selected.JobID,
			); err != nil {
				return mapSQLiteErr(err)
			}
		}

		selected.State = protocol.TaskDispatched
		selected.AssignedWorkerID = req.WorkerID
		selected.LeaseGeneration = newGen
		selected.LeaseToken = leaseToken
		selected.LeaseExpiresAt = &expiresAt
		hbTime := now
		selected.HeartbeatAt = &hbTime
		selected.Attempt++
		if selected.StartedAt == nil {
			st := now
			selected.StartedAt = &st
		}
		selected.UpdatedAt = now
		claimed = &selected
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *SQLiteStore) RenewTaskLease(ctx context.Context, taskID string, leaseGen int64, leaseToken string, ttl time.Duration, checkpoint []byte) error {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		now := s.now()
		expNano, nowNano := toUnixNano(now.Add(ttl)), toUnixNano(now)
		_, err := leasedTaskTx(ctx, conn, taskID, leaseGen, leaseToken, now)
		if err != nil {
			return err
		}

		if len(checkpoint) > 0 {
			_, err = conn.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'RUNNING',
					lease_expires_at = ?,
					heartbeat_at = ?,
					checkpoint_json = ?,
					updated_at = ?
				WHERE task_id = ?`,
				expNano, nowNano, string(checkpoint), nowNano, taskID,
			)
		} else {
			_, err = conn.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'RUNNING',
					lease_expires_at = ?,
					heartbeat_at = ?,
					updated_at = ?
				WHERE task_id = ?`,
				expNano, nowNano, nowNano, taskID,
			)
		}
		return mapSQLiteErr(err)
	})
}

func activeLease(t protocol.Task, now time.Time) bool {
	return (t.State == protocol.TaskDispatched || t.State == protocol.TaskRunning) &&
		(t.LeaseExpiresAt == nil || !now.After(*t.LeaseExpiresAt))
}

func leasedTaskTx(ctx context.Context, conn *sql.Conn, id string, gen int64, token string, now time.Time) (protocol.Task, error) {
	t, err := getTaskQuery(ctx, conn, id)
	if err != nil {
		return t, err
	}
	if !activeLease(t, now) || t.LeaseGeneration != gen || !leaseTokenMatches(nullString(t.LeaseToken), token) {
		return t, protocol.ErrStaleLease
	}
	return t, nil
}

func (s *SQLiteStore) RecordSampleContribution(ctx context.Context, contrib protocol.SampleContribution) (bool, error) {
	var allCovered bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		t, err := getTaskQuery(ctx, conn, contrib.TaskID)
		if errors.Is(err, protocol.ErrNotFound) {
			return protocol.ErrStaleLease
		}
		if err != nil {
			return err
		}
		if err := insertSampleContributionTx(ctx, conn, t, contrib, s.now()); err != nil {
			return err
		}

		var totalSamples int
		if err := conn.QueryRowContext(ctx, `SELECT total_samples FROM jobs WHERE job_id = ?`, contrib.JobID).Scan(&totalSamples); err != nil {
			return mapSQLiteErr(err)
		}
		covered, err := isFrameSamplesCoveredTx(ctx, conn, contrib.JobID, contrib.FrameNum, totalSamples)
		if err != nil {
			return err
		}
		allCovered = covered
		return nil
	})
	if err != nil {
		return false, err
	}
	return allCovered, nil
}

func insertSampleContributionTx(ctx context.Context, conn *sql.Conn, t protocol.Task, contrib protocol.SampleContribution, now time.Time) error {
	if t.TaskID != contrib.TaskID || t.AssignedWorkerID == "" || t.AssignedWorkerID != contrib.WorkerID ||
		t.LeaseGeneration != contrib.LeaseGeneration || (t.State != protocol.TaskCompleted && !activeLease(t, now)) {
		return protocol.ErrStaleLease
	}
	if t.Kind != protocol.TaskRenderSampleRange || t.JobID != contrib.JobID || t.FrameNum != contrib.FrameNum ||
		t.SampleStart != contrib.SampleStart || t.SampleCount != contrib.SampleCount ||
		contrib.SampleStart < 0 || contrib.SampleCount <= 0 || contrib.SampleStart > math.MaxInt-contrib.SampleCount ||
		!protocol.IsValidSHA256Hex(contrib.EXRBlobSHA256) {
		return fmt.Errorf("%w: invalid task contribution", protocol.ErrInvalidRequest)
	}
	passesJSON, err := marshalJSON(contrib.Passes, "[]")
	if err != nil {
		return fmt.Errorf("marshal passes: %w", err)
	}

	// A completed lease can only replay its existing, immutable ledger row.
	var existingTaskID, existingWorker, existingHash, existingPasses string
	var existingGen int64
	err = conn.QueryRowContext(ctx, `
		SELECT task_id, lease_generation, worker_id, exr_blob_sha256, passes_json
		FROM sample_contributions
		WHERE job_id = ? AND frame_num = ? AND sample_start = ? AND sample_count = ?`,
		contrib.JobID, contrib.FrameNum, contrib.SampleStart, contrib.SampleCount,
	).Scan(&existingTaskID, &existingGen, &existingWorker, &existingHash, &existingPasses)
	if err == nil {
		if existingTaskID == contrib.TaskID && existingGen == contrib.LeaseGeneration {
			if existingWorker != contrib.WorkerID || existingHash != contrib.EXRBlobSHA256 || existingPasses != passesJSON ||
				(t.OutputBlobSHA256 != "" && t.OutputBlobSHA256 != existingHash) {
				return protocol.ErrStaleLease
			}
			return nil
		}
		if t.State == protocol.TaskCompleted {
			return protocol.ErrStaleLease
		}
		return fmt.Errorf("%w: sample range [%d,%d) already contributed by task %s gen %d",
			protocol.ErrConflict, contrib.SampleStart, contrib.SampleStart+contrib.SampleCount, existingTaskID, existingGen)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return mapSQLiteErr(err)
	}

	if t.State == protocol.TaskCompleted {
		return protocol.ErrStaleLease
	}

	// Prevent partial overlapping sample ranges for the same (job_id, frame_num).
	newEnd := contrib.SampleStart + contrib.SampleCount
	var overlapCount int
	if err := conn.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM sample_contributions
		WHERE job_id = ? AND frame_num = ?
		  AND sample_start < ?
		  AND (sample_start + sample_count) > ?`,
		contrib.JobID, contrib.FrameNum, newEnd, contrib.SampleStart,
	).Scan(&overlapCount); err != nil {
		return mapSQLiteErr(err)
	}
	if overlapCount > 0 {
		return fmt.Errorf("%w: sample range [%d,%d) overlaps existing contribution",
			protocol.ErrConflict, contrib.SampleStart, newEnd)
	}

	if contrib.ContribID == "" {
		hexID, err := randomHex(12)
		if err != nil {
			return err
		}
		contrib.ContribID = "sc_" + hexID
	}
	if contrib.CreatedAt.IsZero() {
		contrib.CreatedAt = now
	}

	_, err = conn.ExecContext(ctx, `
		INSERT INTO sample_contributions (`+contribColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		contrib.ContribID, contrib.JobID, contrib.FrameNum, contrib.SampleStart, contrib.SampleCount,
		contrib.TaskID, contrib.LeaseGeneration, contrib.WorkerID, contrib.EXRBlobSHA256,
		passesJSON, toUnixNano(contrib.CreatedAt),
	)
	return mapSQLiteErr(err)
}

func isFrameSamplesCoveredTx(ctx context.Context, q querier, jobID string, frameNum int, totalSamples int) (bool, error) {
	if totalSamples <= 0 {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `
		SELECT sample_start, sample_count
		FROM sample_contributions
		WHERE job_id = ? AND frame_num = ?
		ORDER BY sample_start ASC, sample_count ASC`,
		jobID, frameNum,
	)
	if err != nil {
		return false, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	cursor := 0
	for rows.Next() {
		var start, count int
		if err := rows.Scan(&start, &count); err != nil {
			return false, err
		}
		if start != cursor || count <= 0 {
			return false, nil
		}
		cursor += count
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return cursor == totalSamples, nil
}

func (s *SQLiteStore) ListSampleContributions(ctx context.Context, jobID string, frameNum int) ([]protocol.SampleContribution, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT `+contribColumns+`
		FROM sample_contributions
		WHERE job_id = ? AND frame_num = ?
		ORDER BY sample_start ASC, contrib_id ASC`,
		jobID, frameNum,
	)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var list []protocol.SampleContribution
	for rows.Next() {
		var (
			c           protocol.SampleContribution
			passesJSON  string
			createdNano int64
		)
		if err := rows.Scan(
			&c.ContribID, &c.JobID, &c.FrameNum, &c.SampleStart, &c.SampleCount,
			&c.TaskID, &c.LeaseGeneration, &c.WorkerID, &c.EXRBlobSHA256,
			&passesJSON, &createdNano,
		); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(passesJSON), &c.Passes); err != nil {
			return nil, fmt.Errorf("unmarshal contribution passes: %w", err)
		}
		c.CreatedAt = fromUnixNano(createdNano)
		list = append(list, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

// The winner has already left the active states. Count every remaining
// reservation before clearing its owner, including multiple leases per worker.
func cancelSiblingsTx(ctx context.Context, conn *sql.Conn, t protocol.Task, now int64) error {
	const siblings = `job_id = ? AND kind = ? AND frame_num = ? AND sample_start = ? AND sample_count = ?
		AND state IN ('QUEUED', 'DISPATCHED', 'RUNNING')`
	args := []any{t.JobID, string(t.Kind), t.FrameNum, t.SampleStart, t.SampleCount}
	if _, err := conn.ExecContext(ctx, `
		UPDATE workers SET active_tasks = MAX(0, active_tasks - losers.n), updated_at = ?
		FROM (SELECT assigned_worker_id, COUNT(*) AS n FROM tasks
		      WHERE `+siblings+` AND assigned_worker_id IS NOT NULL GROUP BY assigned_worker_id) losers
		WHERE workers.worker_id = losers.assigned_worker_id`, append([]any{now}, args...)...); err != nil {
		return mapSQLiteErr(err)
	}
	_, err := conn.ExecContext(ctx, `
		UPDATE tasks SET state = 'CANCELED', error_class = 'CANCELED', assigned_worker_id = NULL,
			lease_generation = 0, lease_token = NULL, lease_expires_at = NULL, heartbeat_at = NULL,
			finished_at = ?, updated_at = ?
		WHERE `+siblings, append([]any{now, now}, args...)...)
	return mapSQLiteErr(err)
}

func (s *SQLiteStore) CompleteTask(ctx context.Context, taskID string, leaseGen int64, leaseToken string, res protocol.TaskCompletion) (bool, error) {
	var readyToFinalize bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		now := s.now()
		nowNano := toUnixNano(now)
		t, err := leasedTaskTx(ctx, conn, taskID, leaseGen, leaseToken, now)
		if err != nil {
			return err
		}
		jobID, kind, frameNum := t.JobID, t.Kind, t.FrameNum
		var (
			mode                      protocol.JobMode
			engine                    string
			state                     protocol.JobState
			totalSamples, totalFrames int
			scoutPeakVRAM             int64
		)
		if err := conn.QueryRowContext(ctx,
			`SELECT mode, engine, state, total_samples, total_frames, scout_peak_vram_mb FROM jobs WHERE job_id = ?`,
			jobID,
		).Scan(&mode, &engine, &state, &totalSamples, &totalFrames, &scoutPeakVRAM); err != nil {
			return mapSQLiteErr(err)
		}
		if isTerminalJobState(state) {
			return protocol.ErrStaleLease
		}
		if kind == protocol.TaskScoutFrame {
			scoutPeakVRAM = max(scoutPeakVRAM, res.PeakVRAMMB)
			res.Contributions, res.Artifacts = nil, nil
		}

		// A caller may have recorded the range separately before completing.
		// Never retire a different contribution's owner as a losing sibling.
		if kind == protocol.TaskRenderSampleRange && len(res.Contributions) == 0 {
			var recorded protocol.SampleContribution
			err := conn.QueryRowContext(ctx, `
				SELECT task_id, lease_generation, worker_id, exr_blob_sha256 FROM sample_contributions
				WHERE job_id = ? AND frame_num = ? AND sample_start = ? AND sample_count = ?`,
				t.JobID, t.FrameNum, t.SampleStart, t.SampleCount,
			).Scan(&recorded.TaskID, &recorded.LeaseGeneration, &recorded.WorkerID, &recorded.EXRBlobSHA256)
			if err == nil {
				if recorded.TaskID != t.TaskID || recorded.LeaseGeneration != leaseGen || recorded.WorkerID != t.AssignedWorkerID ||
					(res.OutputBlobSHA256 != "" && res.OutputBlobSHA256 != recorded.EXRBlobSHA256) {
					return protocol.ErrStaleLease
				}
				res.OutputBlobSHA256 = recorded.EXRBlobSHA256
			} else if !errors.Is(err, sql.ErrNoRows) {
				return mapSQLiteErr(err)
			}
		}
		for _, c := range res.Contributions {
			if c.JobID == "" {
				c.JobID = jobID
			}
			if c.TaskID == "" {
				c.TaskID = taskID
			}
			if c.LeaseGeneration == 0 {
				c.LeaseGeneration = leaseGen
			}
			if c.WorkerID == "" {
				c.WorkerID = t.AssignedWorkerID
			}
			if res.OutputBlobSHA256 != "" && c.EXRBlobSHA256 != res.OutputBlobSHA256 {
				return protocol.ErrInvalidRequest
			}
			if err := insertSampleContributionTx(ctx, conn, t, c, now); err != nil {
				return err
			}
			res.OutputBlobSHA256 = c.EXRBlobSHA256
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'COMPLETED',
				output_blob_sha256 = ?,
				peak_vram_mb = ?,
				duration_ms = ?,
				samples_per_sec = ?,
				lease_token = NULL,
				lease_expires_at = NULL,
				finished_at = ?,
				updated_at = ?
			WHERE task_id = ? AND lease_generation = ?`,
			nullString(res.OutputBlobSHA256), res.PeakVRAMMB,
			res.DurationMS, res.SamplesPerSec,
			nowNano, nowNano, taskID, leaseGen,
		); err != nil {
			return mapSQLiteErr(err)
		}

		if kind == protocol.TaskRenderSampleRange || kind == protocol.TaskRenderFrame {
			if err := cancelSiblingsTx(ctx, conn, t, nowNano); err != nil {
				return err
			}
		}
		if t.AssignedWorkerID != "" {
			if err := finishWorkerTaskTx(ctx, conn, t.AssignedWorkerID, engine, res.SamplesPerSec, nowNano); err != nil {
				return err
			}
		}

		var latestPreview, finalArtifact string
		for _, a := range res.Artifacts {
			if a.JobID == "" {
				a.JobID = jobID
			}
			if a.ArtifactID == "" {
				hexID, err := randomHex(12)
				if err != nil {
					return err
				}
				a.ArtifactID = "art_" + hexID
			}
			if err := insertArtifactTx(ctx, conn, a, now); err != nil {
				return err
			}
			if a.Kind == protocol.ArtifactProgressivePreview {
				latestPreview = a.ArtifactID
			}
			if a.Kind == protocol.ArtifactFinalOutput {
				finalArtifact = a.ArtifactID
			}
		}

		completedSamples, completedFrames, progressPct, ready, err := computeJobProgressTx(
			ctx, conn, jobID, mode, kind, frameNum, totalSamples, max(1, totalFrames),
		)
		if err != nil {
			return err
		}
		readyToFinalize = ready
		// A covered sample ledger still needs its finalizer and input pins.
		var finishedAt sql.NullInt64
		if kind == protocol.TaskFinalizeMerge || (kind == protocol.TaskRenderFrame && ready) {
			state = protocol.JobCompleted
			finishedAt = sql.NullInt64{Int64: nowNano, Valid: true}
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE jobs
			SET state = ?, finished_at = COALESCE(?, finished_at),
				scout_peak_vram_mb = ?, min_vram_mb = MAX(min_vram_mb, ?),
				completed_samples = ?,
				completed_frames = ?,
				progress_pct = ?,
				latest_preview_artifact = COALESCE(?, latest_preview_artifact),
				final_artifact_id = COALESCE(?, final_artifact_id),
				updated_at = ?
			WHERE job_id = ?`,
			string(state), finishedAt, scoutPeakVRAM, scoutPeakVRAM, completedSamples, completedFrames, progressPct,
			nullString(latestPreview), nullString(finalArtifact), nowNano, jobID,
		); err != nil {
			return mapSQLiteErr(err)
		}
		if isTerminalJobState(state) {
			return releasePinsTx(ctx, conn, "job", jobID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return readyToFinalize, nil
}

func computeJobProgressTx(
	ctx context.Context,
	conn *sql.Conn,
	jobID string,
	mode protocol.JobMode,
	completedKind protocol.TaskKind,
	completedFrame int,
	totalSamples int,
	totalFrames int,
) (completedSamples int, completedFrames int, progressPct float64, ready bool, err error) {
	// Load all tasks for this job to compute accurate completion counts.
	rows, err := conn.QueryContext(ctx, `
		SELECT task_id, kind, hedge_of_task_id, frame_num, sample_start, sample_count, state
		FROM tasks
		WHERE job_id = ?`,
		jobID,
	)
	if err != nil {
		return 0, 0, 0, false, mapSQLiteErr(err)
	}
	type miniTask struct {
		id, hedgeOf string
		kind        protocol.TaskKind
		frame       int
		sStart      int
		sCount      int
		state       protocol.TaskState
	}
	var all []miniTask
	for rows.Next() {
		var (
			mt      miniTask
			kindS   string
			hedgeNS sql.NullString
			stateS  string
		)
		if err := rows.Scan(&mt.id, &kindS, &hedgeNS, &mt.frame, &mt.sStart, &mt.sCount, &stateS); err != nil {
			_ = rows.Close()
			return 0, 0, 0, false, err
		}
		mt.kind = protocol.TaskKind(kindS)
		mt.state = protocol.TaskState(stateS)
		if hedgeNS.Valid {
			mt.hedgeOf = hedgeNS.String
		}
		all = append(all, mt)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, 0, false, err
	}
	if err := rows.Close(); err != nil {
		return 0, 0, 0, false, err
	}

	// Track which base task IDs have completed (either directly or via a hedge).
	completedBase := make(map[string]bool)
	hasSampleTasks := false
	hasFrameTasks := false
	frameSet := make(map[int]struct{})
	for _, mt := range all {
		baseID := mt.id
		if mt.hedgeOf != "" {
			baseID = mt.hedgeOf
		}
		if mt.state == protocol.TaskCompleted {
			completedBase[baseID] = true
		}
		switch mt.kind {
		case protocol.TaskRenderSampleRange:
			hasSampleTasks = true
			frameSet[mt.frame] = struct{}{}
		case protocol.TaskRenderFrame:
			hasFrameTasks = true
		}
	}

	if mode == protocol.JobModeStillClusterCycles || hasSampleTasks {
		// Check authoritative sample_contributions ledger first.
		var contribSum int
		var contribCount int
		if err := conn.QueryRowContext(ctx,
			`SELECT COUNT(1), COALESCE(SUM(sample_count), 0) FROM sample_contributions WHERE job_id = ?`,
			jobID,
		).Scan(&contribCount, &contribSum); err != nil {
			return 0, 0, 0, false, mapSQLiteErr(err)
		}

		if contribCount > 0 {
			completedSamples = contribSum
			// Collect distinct frames from contributions + tasks.
			cRows, err := conn.QueryContext(ctx,
				`SELECT DISTINCT frame_num FROM sample_contributions WHERE job_id = ?`,
				jobID,
			)
			if err != nil {
				return 0, 0, 0, false, mapSQLiteErr(err)
			}
			for cRows.Next() {
				var fn int
				if err := cRows.Scan(&fn); err != nil {
					_ = cRows.Close()
					return 0, 0, 0, false, err
				}
				frameSet[fn] = struct{}{}
			}
			if err := cRows.Err(); err != nil {
				_ = cRows.Close()
				return 0, 0, 0, false, err
			}
			_ = cRows.Close()
			if len(frameSet) == 0 {
				frameSet[completedFrame] = struct{}{}
			}

			coveredFrames := 0
			for fn := range frameSet {
				cov, err := isFrameSamplesCoveredTx(ctx, conn, jobID, fn, totalSamples)
				if err != nil {
					return 0, 0, 0, false, err
				}
				if cov {
					coveredFrames++
				}
			}
			completedFrames = coveredFrames
			if totalSamples > 0 {
				progressPct = clampPct(float64(completedSamples) / float64(totalSamples*totalFrames) * 100.0)
			}
			if completedKind != protocol.TaskScoutFrame && completedKind != protocol.TaskFinalizeMerge &&
				totalSamples > 0 && coveredFrames >= totalFrames {
				ready = true
			}
		} else {
			// Fallback when sample tasks were completed without explicit sample_contributions rows.
			seenBase := make(map[string]bool)
			remaining := 0
			baseTotal := 0
			for _, mt := range all {
				if mt.kind != protocol.TaskRenderSampleRange || mt.state == protocol.TaskCanceled {
					continue
				}
				baseID := mt.id
				if mt.hedgeOf != "" {
					baseID = mt.hedgeOf
				}
				if seenBase[baseID] {
					continue
				}
				seenBase[baseID] = true
				baseTotal++
				if completedBase[baseID] {
					completedSamples += mt.sCount
				} else {
					remaining++
				}
			}
			if totalSamples > 0 {
				progressPct = clampPct(float64(completedSamples) / float64(totalSamples*totalFrames) * 100.0)
			} else if baseTotal > 0 {
				progressPct = clampPct(float64(baseTotal-remaining) / float64(baseTotal) * 100.0)
			}
			if baseTotal > 0 && remaining == 0 {
				completedFrames = totalFrames
				if completedKind != protocol.TaskScoutFrame && completedKind != protocol.TaskFinalizeMerge {
					ready = true
				}
			}
		}
	} else if hasFrameTasks {
		doneFrames := make(map[int]struct{})
		seenBase := make(map[string]bool)
		remaining := 0
		baseTotal := 0
		for _, mt := range all {
			if mt.kind != protocol.TaskRenderFrame || mt.state == protocol.TaskCanceled {
				continue
			}
			baseID := mt.id
			if mt.hedgeOf != "" {
				baseID = mt.hedgeOf
			}
			if seenBase[baseID] {
				continue
			}
			seenBase[baseID] = true
			baseTotal++
			if completedBase[baseID] {
				doneFrames[mt.frame] = struct{}{}
				if mt.sCount > 0 {
					completedSamples += mt.sCount
				} else if totalSamples > 0 {
					completedSamples += totalSamples
				}
			} else {
				remaining++
			}
		}
		completedFrames = len(doneFrames)
		if totalFrames > 0 {
			progressPct = clampPct(float64(completedFrames) / float64(totalFrames) * 100.0)
		}
		if baseTotal > 0 && remaining == 0 && completedFrames >= totalFrames &&
			completedKind != protocol.TaskScoutFrame && completedKind != protocol.TaskFinalizeMerge {
			ready = true
		}
	}

	if completedKind == protocol.TaskFinalizeMerge {
		progressPct = 100.0
		ready = false
	}
	return completedSamples, completedFrames, progressPct, ready, nil
}

func clampPct(p float64) float64 {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func (s *SQLiteStore) FailTaskAndRecordStrike(ctx context.Context, taskID string, leaseGen int64, leaseToken string, fail protocol.TaskFailure) (bool, error) {
	now := s.now()
	nowNano := toUnixNano(now)
	var quarantined bool

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var (
			jobID       string
			stateStr    string
			workerNS    sql.NullString
			curGen      int64
			curTokenNS  sql.NullString
			attempt     int
			maxAttempts int
		)
		err := conn.QueryRowContext(ctx, `
			SELECT job_id, state, assigned_worker_id, lease_generation, lease_token, attempt, max_attempts
			FROM tasks
			WHERE task_id = ?`,
			taskID,
		).Scan(&jobID, &stateStr, &workerNS, &curGen, &curTokenNS, &attempt, &maxAttempts)
		if err != nil {
			return mapSQLiteErr(err)
		}

		state := protocol.TaskState(stateStr)
		if (state != protocol.TaskDispatched && state != protocol.TaskRunning) ||
			curGen != leaseGen || !leaseTokenMatches(curTokenNS, leaseToken) {
			return protocol.ErrStaleLease
		}

		workerID := ""
		if workerNS.Valid {
			workerID = workerNS.String
			if workerID != "" {
				if _, err := conn.ExecContext(ctx, `
					UPDATE workers
					SET active_tasks = CASE WHEN active_tasks > 0 THEN active_tasks - 1 ELSE 0 END,
						updated_at = ?
					WHERE worker_id = ?`,
					nowNano, workerID,
				); err != nil {
					return mapSQLiteErr(err)
				}
			}
		}

		// USER_YIELD / NoStrike requeues without recording strikes or consuming attempt budget.
		if fail.NoStrike || fail.ErrorClass == protocol.ErrClassUserYield {
			_, err := conn.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'QUEUED',
					assigned_worker_id = NULL,
					lease_token = NULL,
					lease_expires_at = NULL,
					heartbeat_at = NULL,
					attempt = CASE WHEN attempt > 0 THEN attempt - 1 ELSE 0 END,
					error_class = ?,
					error_detail = ?,
					updated_at = ?
				WHERE task_id = ?`,
				nullString(string(fail.ErrorClass)), nullString(fail.ErrorDetail), nowNano, taskID,
			)
			quarantined = false
			return mapSQLiteErr(err)
		}

		// Record / increment worker strike for this job.
		immediateQuarantine := fail.ErrorClass == protocol.ErrClassGPUOOM ||
			fail.ErrorClass == protocol.ErrClassRAMOOM ||
			fail.ErrorClass == protocol.ErrClassUMAPressure

		if workerID != "" {
			var (
				oldStrikes     int
				oldQuarantined int
				oldObsVRAM     int64
			)
			err := conn.QueryRowContext(ctx, `
				SELECT strike_count, quarantined, observed_vram_mb
				FROM job_worker_strikes
				WHERE job_id = ? AND worker_id = ?`,
				jobID, workerID,
			).Scan(&oldStrikes, &oldQuarantined, &oldObsVRAM)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return mapSQLiteErr(err)
			}

			newStrikes := oldStrikes + 1
			quarantined = intToBool(oldQuarantined) || immediateQuarantine || newStrikes >= 3
			obsVRAM := oldObsVRAM
			if fail.ObservedVRAMMB > obsVRAM {
				obsVRAM = fail.ObservedVRAMMB
			}
			reason := string(fail.ErrorClass)
			if reason == "" {
				reason = string(protocol.ErrClassTransient)
			}

			if _, err := conn.ExecContext(ctx, `
				INSERT INTO job_worker_strikes (job_id, worker_id, strike_count, quarantined, last_reason, observed_vram_mb, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(job_id, worker_id) DO UPDATE SET
					strike_count = excluded.strike_count,
					quarantined = excluded.quarantined,
					last_reason = excluded.last_reason,
					observed_vram_mb = excluded.observed_vram_mb,
					updated_at = excluded.updated_at`,
				jobID, workerID, newStrikes, boolToInt(quarantined), reason, obsVRAM, nowNano,
			); err != nil {
				return mapSQLiteErr(err)
			}
		}

		if fail.ErrorClass != protocol.ErrClassFatal && attempt < maxAttempts {
			_, err = conn.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'QUEUED',
					assigned_worker_id = NULL,
					lease_token = NULL,
					lease_expires_at = NULL,
					heartbeat_at = NULL,
					error_class = ?,
					error_detail = ?,
					updated_at = ?
				WHERE task_id = ?`,
				nullString(string(fail.ErrorClass)), nullString(fail.ErrorDetail), nowNano, taskID,
			)
		} else {
			_, err = conn.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'FAILED',
					lease_token = NULL,
					lease_expires_at = NULL,
					error_class = ?,
					error_detail = ?,
					finished_at = ?,
					updated_at = ?
				WHERE task_id = ?`,
				nullString(string(fail.ErrorClass)), nullString(fail.ErrorDetail), nowNano, nowNano, taskID,
			)
		}
		return mapSQLiteErr(err)
	})
	if err != nil {
		return false, err
	}
	return quarantined, nil
}

func (s *SQLiteStore) RequeueExpiredLeases(ctx context.Context, now time.Time) (int, error) {
	if now.IsZero() {
		now = s.now()
	}
	nowNano := toUnixNano(now)
	var count int

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT task_id, assigned_worker_id, attempt, max_attempts
			FROM tasks
			WHERE state IN ('DISPATCHED', 'RUNNING')
			  AND lease_expires_at IS NOT NULL
			  AND lease_expires_at <= ?`,
			nowNano,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}

		type expTask struct {
			taskID      string
			workerID    string
			attempt     int
			maxAttempts int
		}
		var expired []expTask
		for rows.Next() {
			var (
				et       expTask
				workerNS sql.NullString
			)
			if err := rows.Scan(&et.taskID, &workerNS, &et.attempt, &et.maxAttempts); err != nil {
				_ = rows.Close()
				return err
			}
			if workerNS.Valid {
				et.workerID = workerNS.String
			}
			expired = append(expired, et)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for _, et := range expired {
			if et.workerID != "" {
				if _, err := conn.ExecContext(ctx, `
					UPDATE workers
					SET active_tasks = CASE WHEN active_tasks > 0 THEN active_tasks - 1 ELSE 0 END,
						updated_at = ?
					WHERE worker_id = ?`,
					nowNano, et.workerID,
				); err != nil {
					return mapSQLiteErr(err)
				}
			}

			if et.attempt >= et.maxAttempts {
				if _, err := conn.ExecContext(ctx, `
					UPDATE tasks
					SET state = 'FAILED',
						lease_token = NULL,
						lease_expires_at = NULL,
						error_class = 'LEASE_EXPIRED',
						error_detail = 'lease expired after max attempts',
						finished_at = ?,
						updated_at = ?
					WHERE task_id = ?`,
					nowNano, nowNano, et.taskID,
				); err != nil {
					return mapSQLiteErr(err)
				}
			} else {
				if _, err := conn.ExecContext(ctx, `
					UPDATE tasks
					SET state = 'QUEUED',
						assigned_worker_id = NULL,
						lease_token = NULL,
						lease_expires_at = NULL,
						heartbeat_at = NULL,
						error_class = 'LEASE_EXPIRED',
						error_detail = 'lease expired',
						updated_at = ?
					WHERE task_id = ?`,
					nowNano, et.taskID,
				); err != nil {
					return mapSQLiteErr(err)
				}
			}
		}

		count = len(expired)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *SQLiteStore) CancelJobAndTasks(ctx context.Context, jobID string) ([]string, error) {
	now := s.now()
	nowNano := toUnixNano(now)
	var affectedWorkers []string

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(1) FROM jobs WHERE job_id = ?`, jobID).Scan(&exists); err != nil {
			return mapSQLiteErr(err)
		}
		if exists == 0 {
			return protocol.ErrNotFound
		}

		rows, err := conn.QueryContext(ctx, `
			SELECT assigned_worker_id
			FROM tasks
			WHERE job_id = ?
			  AND state IN ('DISPATCHED', 'RUNNING')
			  AND assigned_worker_id IS NOT NULL`,
			jobID,
		)
		if err != nil {
			return mapSQLiteErr(err)
		}
		workerCounts := make(map[string]int)
		for rows.Next() {
			var wid string
			if err := rows.Scan(&wid); err != nil {
				_ = rows.Close()
				return err
			}
			if wid != "" {
				workerCounts[wid]++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for wid, dec := range workerCounts {
			affectedWorkers = append(affectedWorkers, wid)
			if _, err := conn.ExecContext(ctx, `
				UPDATE workers
				SET active_tasks = CASE WHEN active_tasks >= ? THEN active_tasks - ? ELSE 0 END,
					updated_at = ?
				WHERE worker_id = ?`,
				dec, dec, nowNano, wid,
			); err != nil {
				return mapSQLiteErr(err)
			}
		}
		sort.Strings(affectedWorkers)

		if _, err := conn.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'CANCELED',
				lease_token = NULL,
				lease_expires_at = NULL,
				error_class = 'CANCELED',
				finished_at = COALESCE(finished_at, ?),
				updated_at = ?
			WHERE job_id = ? AND state IN ('QUEUED', 'DISPATCHED', 'RUNNING')`,
			nowNano, nowNano, jobID,
		); err != nil {
			return mapSQLiteErr(err)
		}

		if _, err := conn.ExecContext(ctx, `
			UPDATE jobs
			SET state = 'CANCELED',
				finished_at = COALESCE(finished_at, ?),
				updated_at = ?
			WHERE job_id = ?`,
			nowNano, nowNano, jobID,
		); err != nil {
			return mapSQLiteErr(err)
		}

		if err := releasePinsTx(ctx, conn, "job", jobID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return affectedWorkers, nil
}

func leaseTokenMatches(stored sql.NullString, candidate string) bool {
	if !stored.Valid || stored.String == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored.String), []byte(candidate)) == 1
}

func isTerminalJobState(st protocol.JobState) bool {
	return st == protocol.JobCompleted || st == protocol.JobFailed || st == protocol.JobCanceled
}

func scanJob(sc rowScanner) (protocol.Job, error) {
	var (
		j            protocol.Job
		renderSetNS  sql.NullString
		modeStr      string
		engineStr    string
		fidelityStr  string
		finalizerStr string
		stateStr     string
		specJSON     string
		reqOSLInt    int
		allowAutoInt int
		latestPrevNS sql.NullString
		finalArtNS   sql.NullString
		notesJSON    string
		errCodeNS    sql.NullString
		errMsgNS     sql.NullString
		createdNano  int64
		startedNI    sql.NullInt64
		finishedNI   sql.NullInt64
		updatedNano  int64
	)
	err := sc.Scan(
		&j.JobID, &renderSetNS, &j.Name, &modeStr, &engineStr, &fidelityStr, &finalizerStr,
		&stateStr, &j.Priority, &j.BlenderVersion, &j.ManifestHash, &specJSON,
		&j.ScoutPeakVRAMMB, &j.MinVRAMMB, &reqOSLInt, &j.AffinityFingerprint,
		&allowAutoInt, &j.AutoexecGrantSig, &j.TotalSamples, &j.CompletedSamples,
		&j.TotalFrames, &j.CompletedFrames, &j.ProgressPct, &latestPrevNS,
		&finalArtNS, &notesJSON, &errCodeNS, &errMsgNS,
		&j.CreatedBy, &createdNano, &startedNI, &finishedNI, &updatedNano,
	)
	if err != nil {
		return protocol.Job{}, err
	}
	if renderSetNS.Valid {
		j.RenderSetID = renderSetNS.String
	}
	j.Mode = protocol.JobMode(modeStr)
	j.Engine = protocol.RenderEngine(engineStr)
	j.FidelityTier = protocol.FidelityTier(fidelityStr)
	j.FinalizerProfile = protocol.FinalizerProfile(finalizerStr)
	j.State = protocol.JobState(stateStr)
	j.RequiresOSL = intToBool(reqOSLInt)
	j.AllowAutoexec = intToBool(allowAutoInt)
	if latestPrevNS.Valid {
		j.LatestPreviewArtifact = latestPrevNS.String
	}
	if finalArtNS.Valid {
		j.FinalArtifactID = finalArtNS.String
	}
	if errCodeNS.Valid {
		j.ErrorCode = errCodeNS.String
	}
	if errMsgNS.Valid {
		j.ErrorMessage = errMsgNS.String
	}
	j.CreatedAt = fromUnixNano(createdNano)
	j.StartedAt = fromNullUnixNano(startedNI)
	j.FinishedAt = fromNullUnixNano(finishedNI)
	j.UpdatedAt = fromUnixNano(updatedNano)

	if err := json.Unmarshal([]byte(specJSON), &j.Spec); err != nil {
		return protocol.Job{}, fmt.Errorf("unmarshal job spec: %w", err)
	}
	if err := json.Unmarshal([]byte(notesJSON), &j.DegradeNotes); err != nil {
		return protocol.Job{}, fmt.Errorf("unmarshal degrade_notes: %w", err)
	}
	return j, nil
}

func scanTask(sc rowScanner) (protocol.Task, error) {
	var (
		t             protocol.Task
		kindStr       string
		hedgeNS       sql.NullString
		stateStr      string
		assignedNS    sql.NullString
		leaseTokenNS  sql.NullString
		leaseExpNI    sql.NullInt64
		hbNI          sql.NullInt64
		checkpointStr string
		outputNS      sql.NullString
		durNI         sql.NullInt64
		spsNF         sql.NullFloat64
		errClassNS    sql.NullString
		errDetailNS   sql.NullString
		startedNI     sql.NullInt64
		finishedNI    sql.NullInt64
		updatedNano   int64
	)
	err := sc.Scan(
		&t.TaskID, &t.JobID, &kindStr, &t.SeqIndex, &hedgeNS, &t.FrameNum,
		&t.SampleStart, &t.SampleCount, &t.Seed, &stateStr, &assignedNS,
		&t.LeaseGeneration, &leaseTokenNS, &leaseExpNI, &hbNI,
		&t.Attempt, &t.MaxAttempts, &checkpointStr, &outputNS,
		&t.PeakVRAMMB, &durNI, &spsNF, &errClassNS, &errDetailNS,
		&startedNI, &finishedNI, &updatedNano,
	)
	if err != nil {
		return protocol.Task{}, err
	}
	t.Kind = protocol.TaskKind(kindStr)
	t.State = protocol.TaskState(stateStr)
	if hedgeNS.Valid {
		t.HedgeOfTaskID = hedgeNS.String
	}
	if assignedNS.Valid {
		t.AssignedWorkerID = assignedNS.String
	}
	if leaseTokenNS.Valid {
		t.LeaseToken = leaseTokenNS.String
	}
	t.LeaseExpiresAt = fromNullUnixNano(leaseExpNI)
	t.HeartbeatAt = fromNullUnixNano(hbNI)
	t.Checkpoint = json.RawMessage(checkpointStr)
	if outputNS.Valid {
		t.OutputBlobSHA256 = outputNS.String
	}
	if durNI.Valid {
		t.DurationMS = durNI.Int64
	}
	if spsNF.Valid {
		t.SamplesPerSec = spsNF.Float64
	}
	if errClassNS.Valid {
		t.ErrorClass = protocol.ErrorClass(errClassNS.String)
	}
	if errDetailNS.Valid {
		t.ErrorDetail = errDetailNS.String
	}
	t.StartedAt = fromNullUnixNano(startedNI)
	t.FinishedAt = fromNullUnixNano(finishedNI)
	t.UpdatedAt = fromUnixNano(updatedNano)
	return t, nil
}
