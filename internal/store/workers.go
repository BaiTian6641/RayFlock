// SPDX-License-Identifier: Apache-2.0
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const workerColumns = `
	worker_id, hostname, os, arch, session_type, status,
	blender_runtimes_json, gpu_devices_json, admission_budget_mb,
	vram_reserved_user_mb, unified_memory, uma_pressure_level,
	verified_caps_json, schedule_grid_json, local_override_mode,
	allow_autoexec, shared_mounts_json, throughput_ema_json,
	cpu_thread_limit, active_tasks, active_session_id,
	last_heartbeat_at, created_at, updated_at`

func (s *SQLiteStore) UpsertWorker(ctx context.Context, w protocol.WorkerRecord) error {
	if strings.TrimSpace(w.WorkerID) == "" {
		return fmt.Errorf("%w: worker_id is required", protocol.ErrInvalidRequest)
	}
	now := s.now()
	if w.Status == "" {
		w.Status = protocol.WorkerDetected
	}
	if w.UMAPressureLevel == "" {
		w.UMAPressureLevel = "normal"
	}
	if w.LocalOverrideMode == "" {
		w.LocalOverrideMode = "none"
	}
	if w.CreatedAt.IsZero() {
		w.CreatedAt = now
	}
	if w.UpdatedAt.IsZero() {
		w.UpdatedAt = now
	}
	if w.LastHeartbeatAt.IsZero() {
		w.LastHeartbeatAt = now
	}

	runtimesJSON, err := marshalJSON(w.BlenderRuntimes, "[]")
	if err != nil {
		return fmt.Errorf("marshal blender_runtimes: %w", err)
	}
	gpusJSON, err := marshalJSON(w.GPUDevices, "[]")
	if err != nil {
		return fmt.Errorf("marshal gpu_devices: %w", err)
	}
	verifiedJSON, err := marshalJSON(w.VerifiedCaps, "{}")
	if err != nil {
		return fmt.Errorf("marshal verified_caps: %w", err)
	}
	scheduleJSON, err := marshalJSON(w.ScheduleGrid, "{}")
	if err != nil {
		return fmt.Errorf("marshal schedule_grid: %w", err)
	}
	mountsJSON, err := marshalJSON(w.SharedMounts, "{}")
	if err != nil {
		return fmt.Errorf("marshal shared_mounts: %w", err)
	}
	emaJSON, err := marshalJSON(w.ThroughputEMA, "{}")
	if err != nil {
		return fmt.Errorf("marshal throughput_ema: %w", err)
	}

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO workers (`+workerColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(worker_id) DO UPDATE SET
				hostname = excluded.hostname,
				os = excluded.os,
				arch = excluded.arch,
				session_type = excluded.session_type,
				status = excluded.status,
				blender_runtimes_json = excluded.blender_runtimes_json,
				gpu_devices_json = excluded.gpu_devices_json,
				admission_budget_mb = excluded.admission_budget_mb,
				vram_reserved_user_mb = excluded.vram_reserved_user_mb,
				unified_memory = excluded.unified_memory,
				uma_pressure_level = excluded.uma_pressure_level,
				verified_caps_json = excluded.verified_caps_json,
				schedule_grid_json = excluded.schedule_grid_json,
				local_override_mode = excluded.local_override_mode,
				allow_autoexec = excluded.allow_autoexec,
				shared_mounts_json = excluded.shared_mounts_json,
				throughput_ema_json = CASE WHEN excluded.throughput_ema_json = '{}' THEN workers.throughput_ema_json ELSE excluded.throughput_ema_json END,
				cpu_thread_limit = excluded.cpu_thread_limit,
				active_tasks = MAX(excluded.active_tasks, (SELECT COUNT(*) FROM tasks
					WHERE assigned_worker_id = excluded.worker_id AND state IN ('DISPATCHED','RUNNING'))),
				active_session_id = (SELECT session_id FROM warm_sessions
					WHERE assigned_worker_id = excluded.worker_id AND state NOT IN ('CLOSED','EXPIRED')),
				last_heartbeat_at = excluded.last_heartbeat_at,
				updated_at = excluded.updated_at`,
			w.WorkerID, w.Hostname, w.OS, w.Arch, w.SessionType, string(w.Status),
			runtimesJSON, gpusJSON, w.AdmissionBudgetMB,
			w.VRAMReservedUserMB, boolToInt(w.UnifiedMemory), w.UMAPressureLevel,
			verifiedJSON, scheduleJSON, w.LocalOverrideMode,
			boolToInt(w.AllowAutoexec), mountsJSON, emaJSON,
			w.CPUThreadLimit, w.ActiveTasks, nullString(w.ActiveSessionID),
			toUnixNano(w.LastHeartbeatAt), toUnixNano(w.CreatedAt), toUnixNano(w.UpdatedAt),
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) GetWorker(ctx context.Context, workerID string) (protocol.WorkerRecord, error) {
	return getWorkerQuery(ctx, s.readDB, workerID)
}

func getWorkerQuery(ctx context.Context, q querier, workerID string) (protocol.WorkerRecord, error) {
	row := q.QueryRowContext(ctx, `SELECT `+workerColumns+` FROM workers WHERE worker_id = ?`, workerID)
	w, err := scanWorker(row)
	if err != nil {
		return protocol.WorkerRecord{}, mapSQLiteErr(err)
	}
	return w, nil
}

func (s *SQLiteStore) UpdateWorkerHeartbeat(ctx context.Context, workerID string, hb protocol.WorkerHeartbeat) error {
	// Always stamp last_heartbeat_at with Manager's authoritative clock so
	// worker clock skew or spoofed future timestamps cannot corrupt liveness.
	tsNano := toUnixNano(s.now())

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		cur, err := getWorkerQuery(ctx, conn, workerID)
		if err != nil {
			return err
		}

		status := cur.Status
		if hb.Status != "" {
			status = hb.Status
		}
		umaLevel := cur.UMAPressureLevel
		if hb.UMAPressureLevel != "" {
			umaLevel = hb.UMAPressureLevel
		}
		overrideMode := cur.LocalOverrideMode
		if hb.LocalOverrideMode != "" {
			overrideMode = hb.LocalOverrideMode
		}
		gpus := cur.GPUDevices
		if hb.GPUDevices != nil {
			gpus = hb.GPUDevices
		}
		gpusJSON, err := marshalJSON(gpus, "[]")
		if err != nil {
			return fmt.Errorf("marshal heartbeat gpu_devices: %w", err)
		}

		_, err = conn.ExecContext(ctx, `
			UPDATE workers
			SET status = ?,
				gpu_devices_json = ?,
				admission_budget_mb = ?,
				uma_pressure_level = ?,
				local_override_mode = ?,
				active_tasks = MAX(?, (SELECT COUNT(*) FROM tasks
					WHERE assigned_worker_id = workers.worker_id AND state IN ('DISPATCHED','RUNNING'))),
				active_session_id = COALESCE(
					(SELECT session_id FROM warm_sessions
						WHERE assigned_worker_id = workers.worker_id AND state NOT IN ('CLOSED','EXPIRED')),
					(SELECT session_id FROM warm_sessions
						WHERE session_id = workers.active_session_id AND state NOT IN ('CLOSED','EXPIRED'))
				),
				last_heartbeat_at = ?,
				updated_at = ?
			WHERE worker_id = ?`,
			string(status), gpusJSON, hb.AdmissionBudgetMB, umaLevel, overrideMode,
			hb.ActiveTasks, tsNano, tsNano, workerID,
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) SetWorkerPolicy(ctx context.Context, workerID string, policy protocol.WorkerPolicy) error {
	nowNano := toUnixNano(s.now())

	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		w, err := getWorkerQuery(ctx, conn, workerID)
		if err != nil {
			return err
		}

		if policy.Status != "" {
			w.Status = policy.Status
		}
		if policy.ScheduleGrid != nil {
			w.ScheduleGrid = policy.ScheduleGrid
		}
		if policy.LocalOverrideMode != "" {
			w.LocalOverrideMode = policy.LocalOverrideMode
		}
		if policy.VRAMReservedUserMB != nil {
			w.VRAMReservedUserMB = *policy.VRAMReservedUserMB
		}
		if policy.CPUThreadLimit != nil {
			w.CPUThreadLimit = *policy.CPUThreadLimit
		}
		if policy.AllowAutoexec != nil {
			w.AllowAutoexec = *policy.AllowAutoexec
		}
		if policy.SharedMounts != nil {
			w.SharedMounts = policy.SharedMounts
		}
		if policy.EnabledGPUUUIDs != nil {
			allowed := make(map[string]struct{}, len(policy.EnabledGPUUUIDs))
			for _, u := range policy.EnabledGPUUUIDs {
				allowed[u] = struct{}{}
			}
			for i := range w.GPUDevices {
				_, ok := allowed[w.GPUDevices[i].UUID]
				w.GPUDevices[i].Enabled = ok
			}
		}

		scheduleJSON, err := marshalJSON(w.ScheduleGrid, "{}")
		if err != nil {
			return fmt.Errorf("marshal schedule_grid: %w", err)
		}
		mountsJSON, err := marshalJSON(w.SharedMounts, "{}")
		if err != nil {
			return fmt.Errorf("marshal shared_mounts: %w", err)
		}
		gpusJSON, err := marshalJSON(w.GPUDevices, "[]")
		if err != nil {
			return fmt.Errorf("marshal gpu_devices: %w", err)
		}

		_, err = conn.ExecContext(ctx, `
			UPDATE workers
			SET status = ?,
				schedule_grid_json = ?,
				local_override_mode = ?,
				vram_reserved_user_mb = ?,
				cpu_thread_limit = ?,
				allow_autoexec = ?,
				shared_mounts_json = ?,
				gpu_devices_json = ?,
				updated_at = ?
			WHERE worker_id = ?`,
			string(w.Status), scheduleJSON, w.LocalOverrideMode,
			w.VRAMReservedUserMB, w.CPUThreadLimit, boolToInt(w.AllowAutoexec),
			mountsJSON, gpusJSON, nowNano, workerID,
		)
		return mapSQLiteErr(err)
	})
}

func (s *SQLiteStore) ListWorkers(ctx context.Context, filter protocol.WorkerFilter) ([]protocol.WorkerRecord, error) {
	var conds []string
	var args []any

	if filter.OnlyReady {
		conds = append(conds, "status = 'ready'")
	} else if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(filter.Status))
	}
	if filter.MinVRAMMB > 0 {
		conds = append(conds, "admission_budget_mb >= ?")
		args = append(args, filter.MinVRAMMB)
	}

	query := `SELECT ` + workerColumns + ` FROM workers`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY admission_budget_mb DESC, last_heartbeat_at DESC, worker_id ASC`

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	defer func() { _ = rows.Close() }()

	var result []protocol.WorkerRecord
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		if filter.BlenderVersion != "" && !workerSupportsVersion(w, filter.BlenderVersion) {
			continue
		}
		if filter.Engine != "" && !workerSupportsEngine(w, filter.Engine) {
			continue
		}
		result = append(result, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *SQLiteStore) MarkStaleWorkersOffline(ctx context.Context, cutoff time.Time) ([]string, error) {
	cutoffNano := toUnixNano(cutoff)
	nowNano := toUnixNano(s.now())
	var staleIDs []string

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT worker_id
			FROM workers
			WHERE status NOT IN ('offline', 'maintenance')
			  AND last_heartbeat_at < ?
			ORDER BY worker_id ASC`,
			cutoffNano,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			staleIDs = append(staleIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		if len(staleIDs) == 0 {
			return nil
		}

		_, err = conn.ExecContext(ctx, `
			UPDATE workers
			SET status = 'offline', updated_at = ?
			WHERE status NOT IN ('offline', 'maintenance')
			  AND last_heartbeat_at < ?`,
			nowNano, cutoffNano,
		)
		return mapSQLiteErr(err)
	})
	if err != nil {
		return nil, err
	}
	return staleIDs, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanWorker(sc rowScanner) (protocol.WorkerRecord, error) {
	var (
		w               protocol.WorkerRecord
		statusStr       string
		runtimesJSON    string
		gpusJSON        string
		unifiedInt      int
		verifiedJSON    string
		scheduleJSON    string
		allowAutoInt    int
		mountsJSON      string
		emaJSON         string
		activeSessionNS sql.NullString
		lastHBNano      int64
		createdNano     int64
		updatedNano     int64
	)
	err := sc.Scan(
		&w.WorkerID, &w.Hostname, &w.OS, &w.Arch, &w.SessionType, &statusStr,
		&runtimesJSON, &gpusJSON, &w.AdmissionBudgetMB,
		&w.VRAMReservedUserMB, &unifiedInt, &w.UMAPressureLevel,
		&verifiedJSON, &scheduleJSON, &w.LocalOverrideMode,
		&allowAutoInt, &mountsJSON, &emaJSON,
		&w.CPUThreadLimit, &w.ActiveTasks, &activeSessionNS,
		&lastHBNano, &createdNano, &updatedNano,
	)
	if err != nil {
		return protocol.WorkerRecord{}, err
	}

	w.Status = protocol.WorkerStatus(statusStr)
	w.UnifiedMemory = intToBool(unifiedInt)
	w.AllowAutoexec = intToBool(allowAutoInt)
	if activeSessionNS.Valid {
		w.ActiveSessionID = activeSessionNS.String
	}
	w.LastHeartbeatAt = fromUnixNano(lastHBNano)
	w.CreatedAt = fromUnixNano(createdNano)
	w.UpdatedAt = fromUnixNano(updatedNano)

	if err := json.Unmarshal([]byte(runtimesJSON), &w.BlenderRuntimes); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal blender_runtimes: %w", err)
	}
	if err := json.Unmarshal([]byte(gpusJSON), &w.GPUDevices); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal gpu_devices: %w", err)
	}
	if err := json.Unmarshal([]byte(verifiedJSON), &w.VerifiedCaps); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal verified_caps: %w", err)
	}
	if err := json.Unmarshal([]byte(scheduleJSON), &w.ScheduleGrid); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal schedule_grid: %w", err)
	}
	if err := json.Unmarshal([]byte(mountsJSON), &w.SharedMounts); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal shared_mounts: %w", err)
	}
	if err := json.Unmarshal([]byte(emaJSON), &w.ThroughputEMA); err != nil {
		return protocol.WorkerRecord{}, fmt.Errorf("unmarshal throughput_ema: %w", err)
	}
	return w, nil
}

func workerSupportsVersion(w protocol.WorkerRecord, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return true
	}
	var nonBlocked []string
	for _, rt := range w.BlenderRuntimes {
		if rt.BlockedReason != "" {
			if strings.TrimSpace(rt.Version) == want {
				return false
			}
			continue
		}
		if rt.Version != "" {
			nonBlocked = append(nonBlocked, rt.Version)
		}
	}
	if len(nonBlocked) > 0 {
		if versionListMatches(nonBlocked, want) {
			return true
		}
		if len(strings.Split(want, ".")) == 2 {
			return versionListMatches(w.VerifiedCaps.VerifiedBlenderSeries, want)
		}
		return false
	}
	return versionListMatches(w.VerifiedCaps.VerifiedBlenderSeries, want)
}

func workerSupportsEngine(w protocol.WorkerRecord, eng protocol.RenderEngine) bool {
	switch eng {
	case protocol.EngineCycles:
		return w.VerifiedCaps.CyclesVerified
	case protocol.EngineEEVEE:
		return w.VerifiedCaps.EEVEEVerified && !w.VerifiedCaps.SoftwareRasterizer
	default:
		return false
	}
}

// versionMatches checks exact equality and allows a 2-part major.minor requirement
// (e.g. want="5.3") to match an installed 3-part runtime (e.g. candidate="5.3.1"),
// while never letting a coarse series or different patch match a specific patch version
// (e.g. blocked "5.3.0" vs "5.3.1").
func versionMatches(candidate, want string) bool {
	c := strings.TrimSpace(candidate)
	w := strings.TrimSpace(want)
	if w == "" {
		return true
	}
	if c == "" {
		return false
	}
	if c == w {
		return true
	}
	cParts := strings.Split(c, ".")
	wParts := strings.Split(w, ".")
	if len(wParts) == 2 && len(cParts) >= 2 && cParts[0] == wParts[0] && cParts[1] == wParts[1] {
		return true
	}
	return false
}

func versionListMatches(supported []string, want string) bool {
	if strings.TrimSpace(want) == "" {
		return true
	}
	for _, s := range supported {
		if versionMatches(s, want) {
			return true
		}
	}
	return false
}

// Ensure errors package is used if needed.
var _ = errors.Is

func updateEMA(ema map[string]float64, key string, rate float64) {
	if prev := ema[key]; prev > 0 {
		rate = 0.7*prev + 0.3*rate
	}
	ema[key] = rate
}

// A whole frame can supply both measurements. Keep their histories independent.
func finishWorkerTaskTx(ctx context.Context, conn *sql.Conn, id, engine string, kind protocol.TaskKind, res protocol.TaskCompletion, now int64) error {
	var emaJSON sql.NullString
	samples := res.SamplesPerSec > 0 && !math.IsInf(res.SamplesPerSec, 0)
	frame := kind == protocol.TaskRenderFrame && res.DurationMS > 0
	if samples || frame {
		var raw string
		if err := conn.QueryRowContext(ctx, "SELECT throughput_ema_json FROM workers WHERE worker_id = ?", id).Scan(&raw); err != nil {
			return mapSQLiteErr(err)
		}
		ema := make(map[string]float64)
		if err := json.Unmarshal([]byte(raw), &ema); err != nil {
			return err
		}
		if samples {
			updateEMA(ema, engine, res.SamplesPerSec)
		}
		if frame {
			updateEMA(ema, engine+":frames_per_min", 60000/float64(res.DurationMS))
		}
		data, err := json.Marshal(ema)
		if err != nil {
			return err
		}
		emaJSON = nullString(string(data))
	}
	_, err := conn.ExecContext(ctx, `
		UPDATE workers SET active_tasks = MAX(0, active_tasks - 1),
			throughput_ema_json = COALESCE(?, throughput_ema_json), updated_at = ?
		WHERE worker_id = ?`, emaJSON, now, id)
	return mapSQLiteErr(err)
}
