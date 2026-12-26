// SPDX-License-Identifier: Apache-2.0
import React, { useMemo, useState } from 'react';
import { errorMessage } from '../lib/api';
import { countActiveHours, normalizeScheduleGrid } from '../lib/schedule';
import type { WorkerPolicy, WorkerRecord, WorkerStatus } from '../lib/types';
import { AlertIcon, CalendarIcon, PauseIcon, PlayIcon } from './Icons';
import { ScheduleGridEditor } from './ScheduleGridEditor';

interface NodesViewProps {
  workers: WorkerRecord[];
  onUpdatePolicy: (workerId: string, policy: WorkerPolicy) => Promise<void>;
  onJumpToSession: (sessionId: string) => void;
}

function statusBadgeClass(status: WorkerStatus): string {
  switch (status) {
    case 'ready':
      return 'badge-green';
    case 'draining':
    case 'idle_paused':
      return 'badge-yellow';
    case 'detected':
      return 'badge-cyan';
    case 'maintenance':
      return 'badge-purple';
    case 'drained':
    case 'offline':
    default:
      return 'badge-slate';
  }
}

function umaBadgeClass(level: string): string {
  switch (level) {
    case 'critical':
      return 'badge-red';
    case 'warn':
      return 'badge-yellow';
    default:
      return 'badge-green';
  }
}

function formatGB(mb: number): string {
  return `${(mb / 1024).toFixed(1)} GB`;
}

function relativeSeconds(iso: string): string {
  const diff = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (diff < 60) return `${diff}s ago`;
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  return `${Math.floor(diff / 3600)}h ago`;
}

export const NodesView: React.FC<NodesViewProps> = ({
  workers,
  onUpdatePolicy,
  onJumpToSession,
}) => {
  const [actionError, setActionError] = useState<string | null>(null);
  const [filterStatus, setFilterStatus] = useState<'all' | WorkerStatus>('all');
  const [search, setSearch] = useState('');
  const [editingWorkerId, setEditingWorkerId] = useState<string | null>(null);
  const [busyWorkerId, setBusyWorkerId] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<string | null>(null);

  const summary = useMemo(() => {
    let totalVramMb = 0;
    let freeVramMb = 0;
    let activeTasks = 0;
    let hardwareAlerts = 0;
    let readyCount = 0;

    for (const w of workers) {
      if (w.status === 'ready') readyCount++;
      activeTasks += w.active_tasks;
      if (w.unified_memory && (w.uma_pressure_level === 'warn' || w.uma_pressure_level === 'critical')) {
        hardwareAlerts++;
      }
      for (const gpu of w.gpu_devices) {
        totalVramMb += gpu.total_vram_mb;
        freeVramMb += gpu.free_vram_mb;
        if (gpu.hw_thermal_slowdown || gpu.ecc_uncorrected_errors > 0) {
          hardwareAlerts++;
        }
      }
    }
    return { readyCount, totalVramMb, freeVramMb, activeTasks, hardwareAlerts };
  }, [workers]);

  const filteredWorkers = useMemo(() => {
    const q = search.trim().toLowerCase();
    return workers.filter((w) => {
      if (filterStatus !== 'all' && w.status !== filterStatus) return false;
      if (!q) return true;
      return (
        w.hostname.toLowerCase().includes(q) ||
        w.worker_id.toLowerCase().includes(q) ||
        w.os.toLowerCase().includes(q) ||
        w.gpu_devices.some((g) => g.name.toLowerCase().includes(q))
      );
    });
  }, [workers, filterStatus, search]);

  const editingWorker = useMemo(
    () => workers.find((w) => w.worker_id === editingWorkerId) ?? null,
    [workers, editingWorkerId],
  );

  const applyQuickPolicy = async (workerId: string, policy: WorkerPolicy, label: string) => {
    setBusyWorkerId(workerId);
    setFeedback(null);
    setActionError(null);
    try {
      await onUpdatePolicy(workerId, policy);
      setFeedback(`Updated ${workerId}: ${label}`);
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setBusyWorkerId(null);
    }
  };

  return (
    <>
      {actionError && <div role="alert" className="api-error">{actionError}</div>}
      <div className="kpi-grid">
        <div className="kpi-card">
          <div className="kpi-label">Ready Workers</div>
          <div className="kpi-value">
            {summary.readyCount} <span style={{ fontSize: 13, color: 'var(--text-muted)' }}>/ {workers.length}</span>
          </div>
          <div className="kpi-sub">Verified Cycles &amp; EEVEE pool</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Cluster VRAM Free</div>
          <div className="kpi-value">{formatGB(summary.freeVramMb)}</div>
          <div className="kpi-sub mono">Total {formatGB(summary.totalVramMb)} across GPUs</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Active Tasks</div>
          <div className="kpi-value">{summary.activeTasks}</div>
          <div className="kpi-sub">Sample slices &amp; frame leases</div>
        </div>
        <div className="kpi-card">
          <div className="kpi-label">Hardware Health Alerts</div>
          <div
            className="kpi-value"
            style={{ color: summary.hardwareAlerts > 0 ? 'var(--status-yellow)' : 'var(--status-green)' }}
          >
            {summary.hardwareAlerts}
          </div>
          <div className="kpi-sub">Thermal slowdown · ECC · UMA pressure</div>
        </div>
      </div>

      <div className="toolbar">
        <div className="toolbar-group">
          {(['all', 'ready', 'idle_paused', 'draining', 'offline'] as const).map((st) => (
            <button
              key={st}
              type="button"
              className={`chip-tab${filterStatus === st ? ' active' : ''}`}
              onClick={() => setFilterStatus(st)}
            >
              {st === 'all' ? `All (${workers.length})` : st.replace('_', ' ')}
            </button>
          ))}
        </div>
        <div className="toolbar-group">
          {feedback && <span className="badge badge-green">{feedback}</span>}
          <input
            type="search"
            className="input"
            style={{ width: 230 }}
            placeholder="Filter hostname, GPU, OS…"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
      </div>

      {editingWorker && (
        <ScheduleGridEditor
          worker={editingWorker}
          saving={busyWorkerId === editingWorker.worker_id}
          onSave={async (id, policy) => {
            await applyQuickPolicy(id, policy, '7×24 schedule & policy saved');
          }}
          onClose={() => setEditingWorkerId(null)}
        />
      )}

      <div className="workers-grid">
        {filteredWorkers.map((worker) => {
          const isBusy = busyWorkerId === worker.worker_id;
          const scheduleHours = countActiveHours(normalizeScheduleGrid(worker.schedule_grid, true));
          const isEditing = editingWorkerId === worker.worker_id;

          return (
            <article key={worker.worker_id} className="worker-card">
              <div className="worker-card-header">
                <div>
                  <h3 className="worker-hostname">{worker.hostname}</h3>
                  <div className="worker-submeta mono">
                    <span>{worker.worker_id}</span>
                    <span>·</span>
                    <span>
                      {worker.os}/{worker.arch}
                    </span>
                    <span>·</span>
                    <span>{worker.session_type}</span>
                    <span>·</span>
                    <span>HB {relativeSeconds(worker.last_heartbeat_at)}</span>
                  </div>
                </div>
                <div style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-end', gap: 5 }}>
                  <span className={`badge ${statusBadgeClass(worker.status)}`}>
                    <span className="badge-dot" />
                    {worker.status.toUpperCase()}
                  </span>
                  {worker.local_override_mode && worker.local_override_mode !== 'none' && (
                    <span className="badge badge-amber mono">override:{worker.local_override_mode}</span>
                  )}
                </div>
              </div>

              {/* GPU Telemetry & Hardware Health Badges */}
              {worker.gpu_devices.map((gpu) => {
                const usedMb = Math.max(0, gpu.total_vram_mb - gpu.free_vram_mb);
                const usedPct = gpu.total_vram_mb > 0 ? Math.min(100, (usedMb / gpu.total_vram_mb) * 100) : 0;
                const reservePct =
                  gpu.total_vram_mb > 0
                    ? Math.min(45, (worker.vram_reserved_user_mb / gpu.total_vram_mb) * 100)
                    : 0;
                const isBlackwell70W =
                  gpu.name.toLowerCase().includes('blackwell') ||
                  gpu.compute_capability === 'sm_120' ||
                  gpu.power_limit_w === 70;

                return (
                  <div key={gpu.uuid} className="gpu-block">
                    <div className="gpu-header">
                      <div style={{ display: 'flex', alignItems: 'center', gap: 7, minWidth: 0 }}>
                        <span className="gpu-name">{gpu.name}</span>
                        <span className="badge badge-cyan mono">{gpu.backend}</span>
                        {gpu.compute_capability && (
                          <span className="badge badge-slate mono">{gpu.compute_capability}</span>
                        )}
                      </div>
                      <div className="gpu-metrics mono">
                        {gpu.power_draw_w !== undefined && (
                          <span>
                            {gpu.power_draw_w.toFixed(1)}
                            {gpu.power_limit_w ? `/${gpu.power_limit_w.toFixed(0)}W` : 'W'}
                          </span>
                        )}
                        {gpu.temperature_c !== undefined && (
                          <span
                            style={{
                              color:
                                gpu.temperature_c >= 83
                                  ? 'var(--status-red)'
                                  : gpu.temperature_c >= 75
                                    ? 'var(--status-yellow)'
                                    : 'var(--text-secondary)',
                            }}
                          >
                            {gpu.temperature_c.toFixed(0)}°C
                          </span>
                        )}
                      </div>
                    </div>

                    <div className="vram-bar-track" aria-label={`VRAM usage ${usedPct.toFixed(0)}%`}>
                      <div
                        className={`vram-bar-fill${usedPct > 85 ? ' high' : ''}`}
                        style={{ width: `${usedPct.toFixed(1)}%` }}
                      />
                      {reservePct > 0 && (
                        <div
                          className="vram-bar-reserve"
                          style={{ width: `${reservePct.toFixed(1)}%` }}
                          title={`User desktop VRAM reserve: ${formatGB(worker.vram_reserved_user_mb)}`}
                        />
                      )}
                    </div>

                    <div className="vram-caption mono">
                      <span>
                        VRAM {formatGB(usedMb)} / {formatGB(gpu.total_vram_mb)} ({usedPct.toFixed(0)}%)
                      </span>
                      <span>
                        Budget {formatGB(worker.admission_budget_mb)} · Rsv {formatGB(worker.vram_reserved_user_mb)}
                      </span>
                    </div>

                    <div className="badge-row">
                      {/* Blackwell 70W SwPowerCap is explicitly HEALTHY GREEN per RFC-0001 */}
                      {gpu.sw_power_cap_active && (
                        <span
                          className="badge badge-green"
                          title="70W SFF SwPowerCap envelope is expected healthy operation on RTX PRO 4000 Blackwell SFF"
                        >
                          <span className="badge-dot" />
                          SwPowerCap Healthy{isBlackwell70W ? ' · 70W SFF' : ''}
                        </span>
                      )}

                      {gpu.hw_thermal_slowdown && (
                        <span className="badge badge-red">
                          <AlertIcon size={12} />
                          HwThermalSlowdown
                        </span>
                      )}

                      {gpu.ecc_uncorrected_errors > 0 ? (
                        <span className="badge badge-red mono">
                          <AlertIcon size={12} />
                          ECC Uncorrected: {gpu.ecc_uncorrected_errors}
                        </span>
                      ) : (
                        isBlackwell70W && (
                          <span className="badge badge-green mono">ECC 0 err</span>
                        )
                      )}

                      {worker.unified_memory && (
                        <span className={`badge ${umaBadgeClass(worker.uma_pressure_level)}`}>
                          <span className="badge-dot" />
                          Apple UMA: {worker.uma_pressure_level}
                        </span>
                      )}

                      {gpu.driver_version && (
                        <span className="badge badge-slate mono">drv {gpu.driver_version}</span>
                      )}

                      {worker.session_type === 'service_session0' && (
                        <span className="badge badge-yellow">Session 0 · Cycles-Only</span>
                      )}
                    </div>
                  </div>
                );
              })}

              {/* Blender Runtimes & Throughput */}
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
                <div className="badge-row">
                  {worker.blender_runtimes.map((rt) => (
                    <span
                      key={rt.version}
                      className={`badge mono ${rt.blocked_reason ? 'badge-red' : 'badge-slate'}`}
                      title={
                        rt.blocked_reason
                          ? `Blocked: ${rt.blocked_reason}`
                          : `${rt.binary_path} · Backends: ${rt.supported_backends.join(', ')}`
                      }
                    >
                      Blender {rt.version}
                      {rt.supports_sample_subset ? ' · Subset' : ''}
                    </span>
                  ))}
                  {worker.verified_caps.supports_osl ? (
                    <span className="badge badge-slate mono">OSL</span>
                  ) : (
                    <span className="badge badge-slate mono" style={{ opacity: 0.65 }}>
                      No OSL
                    </span>
                  )}
                </div>

                <div className="mono" style={{ fontSize: 11.5, color: 'var(--text-secondary)' }}>
                  {worker.throughput_ema.CYCLES
                    ? `${worker.throughput_ema.CYCLES.toFixed(1)} spp/s`
                    : 'Calibrating…'}
                </div>
              </div>

              {/* Active Work & Policy Actions */}
              <div className="worker-footer">
                <div className="toolbar-group" style={{ fontSize: 11.5 }}>
                  <span className="badge badge-slate mono">Tasks: {worker.active_tasks}</span>
                  <span className="badge badge-slate mono">Sched: {scheduleHours.toFixed(0)}h/wk</span>
                  {worker.active_session_id && (
                    <button
                      type="button"
                      className="btn btn-cyan btn-sm mono"
                      onClick={() => onJumpToSession(worker.active_session_id!)}
                    >
                      Live: {worker.active_session_id}
                    </button>
                  )}
                </div>

                <div className="toolbar-group">
                  {worker.status !== 'draining' && worker.status !== 'drained' && (
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={isBusy}
                      onClick={() =>
                        void applyQuickPolicy(
                          worker.worker_id,
                          { status: 'draining', local_override_mode: 'drain' },
                          'draining',
                        )
                      }
                    >
                      Drain
                    </button>
                  )}

                  {worker.status === 'ready' ? (
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={isBusy}
                      onClick={() =>
                        void applyQuickPolicy(
                          worker.worker_id,
                          { status: 'idle_paused', local_override_mode: 'force_paused' },
                          'paused',
                        )
                      }
                    >
                      <PauseIcon size={11} />
                      Pause
                    </button>
                  ) : (
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={isBusy}
                      onClick={() =>
                        void applyQuickPolicy(
                          worker.worker_id,
                          { status: 'ready', local_override_mode: 'none' },
                          'resumed',
                        )
                      }
                    >
                      <PlayIcon size={11} />
                      Resume
                    </button>
                  )}

                  <button
                    type="button"
                    className={`btn btn-sm${isEditing ? ' btn-primary' : ''}`}
                    onClick={() => setEditingWorkerId(isEditing ? null : worker.worker_id)}
                  >
                    <CalendarIcon size={12} />
                    Schedule
                  </button>
                </div>
              </div>
            </article>
          );
        })}
      </div>
    </>
  );
};
