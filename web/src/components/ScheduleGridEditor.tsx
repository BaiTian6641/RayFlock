// SPDX-License-Identifier: Apache-2.0
import React, { useEffect, useState } from 'react';
import {
  applySchedulePreset,
  cloneScheduleGrid,
  countActiveHours,
  DAY_LABELS,
  formatSlotRange,
  normalizeScheduleGrid,
  paintScheduleRange,
  SCHEDULE_DAYS,
  SLOTS_PER_DAY,
} from '../lib/schedule';
import type { ScheduleGrid, WorkerPolicy, WorkerRecord } from '../lib/types';

interface ScheduleGridEditorProps {
  worker: WorkerRecord;
  saving: boolean;
  onSave: (workerId: string, policy: WorkerPolicy) => Promise<void>;
  onClose: () => void;
}

interface DragState {
  startDay: number;
  startSlot: number;
  paintValue: boolean;
  baseGrid: ScheduleGrid;
}

const HOUR_TICKS = [0, 2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 22];

export const ScheduleGridEditor: React.FC<ScheduleGridEditorProps> = ({
  worker,
  saving,
  onSave,
  onClose,
}) => {
  const [grid, setGrid] = useState<ScheduleGrid>(() =>
    normalizeScheduleGrid(worker.schedule_grid, true),
  );
  const [vramReservedMb, setVramReservedMb] = useState<number>(worker.vram_reserved_user_mb);
  const [cpuThreadLimit, setCpuThreadLimit] = useState<number>(worker.cpu_thread_limit);
  const [overrideMode, setOverrideMode] = useState<string>(worker.local_override_mode || 'none');
  const [allowAutoexec, setAllowAutoexec] = useState<boolean>(worker.allow_autoexec);
  const [drag, setDrag] = useState<DragState | null>(null);
  const [hovered, setHovered] = useState<{ dayIdx: number; slotIdx: number } | null>(null);

  useEffect(() => {
    setGrid(normalizeScheduleGrid(worker.schedule_grid, true));
    setVramReservedMb(worker.vram_reserved_user_mb);
    setCpuThreadLimit(worker.cpu_thread_limit);
    setOverrideMode(worker.local_override_mode || 'none');
    setAllowAutoexec(worker.allow_autoexec);
  }, [worker]);

  useEffect(() => {
    if (!drag) return;
    const handleUp = () => setDrag(null);
    window.addEventListener('pointerup', handleUp);
    return () => window.removeEventListener('pointerup', handleUp);
  }, [drag]);

  const activeHours = countActiveHours(grid);

  const handleCellDown = (dayIdx: number, slotIdx: number) => {
    const day = SCHEDULE_DAYS[dayIdx];
    const nextValue = !grid[day][slotIdx];
    const baseGrid = cloneScheduleGrid(grid);
    setDrag({ startDay: dayIdx, startSlot: slotIdx, paintValue: nextValue, baseGrid });
    setGrid(paintScheduleRange(baseGrid, dayIdx, slotIdx, dayIdx, slotIdx, nextValue));
  };

  const handleCellEnter = (dayIdx: number, slotIdx: number) => {
    setHovered({ dayIdx, slotIdx });
    if (!drag) return;
    setGrid(
      paintScheduleRange(
        drag.baseGrid,
        drag.startDay,
        drag.startSlot,
        dayIdx,
        slotIdx,
        drag.paintValue,
      ),
    );
  };

  const handleSave = async () => {
    const policy: WorkerPolicy = {
      schedule_grid: grid,
      local_override_mode: overrideMode,
      vram_reserved_user_mb: Math.max(0, Math.round(vramReservedMb)),
      cpu_thread_limit: Math.max(0, Math.round(cpuThreadLimit)),
      allow_autoexec: allowAutoexec,
    };
    await onSave(worker.worker_id, policy);
  };

  const hoveredText = hovered
    ? `${DAY_LABELS[SCHEDULE_DAYS[hovered.dayIdx]]} ${formatSlotRange(hovered.slotIdx)} · ${
        grid[SCHEDULE_DAYS[hovered.dayIdx]][hovered.slotIdx] ? 'Render Allowed' : 'Paused'
      }`
    : 'Click or click-drag across any 30-min cells to paint allowed render windows';

  return (
    <div className="schedule-panel" role="region" aria-label="7x24 Schedule Grid Editor">
      <div className="toolbar">
        <div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <h3 style={{ margin: 0, fontSize: 14, fontWeight: 650 }}>
              Policy &amp; 7×24 Schedule — {worker.hostname}
            </h3>
            <span className="badge badge-cyan mono">{worker.worker_id}</span>
            <span className="badge badge-green mono">{activeHours.toFixed(1)} / 168 h/wk</span>
          </div>
          <div style={{ fontSize: 11.5, color: 'var(--text-muted)', marginTop: 3 }}>
            {hoveredText}
          </div>
        </div>
        <div className="toolbar-group">
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setGrid(applySchedulePreset('always'))}
          >
            24/7 Always
          </button>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setGrid(applySchedulePreset('nights_weekends'))}
          >
            Nights &amp; Weekends
          </button>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setGrid(applySchedulePreset('workday_quiet'))}
          >
            Workday Quiet
          </button>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => setGrid(applySchedulePreset('paused'))}
          >
            All Paused
          </button>
          <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
            Close
          </button>
        </div>
      </div>

      <div className="schedule-grid-wrap" onPointerLeave={() => setHovered(null)}>
        <div className="schedule-ruler">
          <div />
          {HOUR_TICKS.map((hour) => (
            <div key={hour} className="schedule-hour-tick">
              {String(hour).padStart(2, '0')}:00
            </div>
          ))}
        </div>

        {SCHEDULE_DAYS.map((day, dayIdx) => (
          <div key={day} className="schedule-row">
            <div className="schedule-day-label">{DAY_LABELS[day]}</div>
            {Array.from({ length: SLOTS_PER_DAY }, (_, slotIdx) => {
              const allowed = Boolean(grid[day][slotIdx]);
              const isHourStart = slotIdx % 2 === 0;
              return (
                <button
                  key={slotIdx}
                  type="button"
                  className={`schedule-cell${allowed ? ' allowed' : ''}${
                    isHourStart ? ' hour-start' : ''
                  }`}
                  title={`${DAY_LABELS[day]} ${formatSlotRange(slotIdx)} (${
                    allowed ? 'Allowed' : 'Paused'
                  })`}
                  aria-label={`${DAY_LABELS[day]} ${formatSlotRange(slotIdx)} ${
                    allowed ? 'allowed' : 'paused'
                  }`}
                  aria-pressed={allowed}
                  onPointerDown={(e) => {
                    e.preventDefault();
                    handleCellDown(dayIdx, slotIdx);
                  }}
                  onPointerEnter={() => handleCellEnter(dayIdx, slotIdx)}
                  onKeyDown={(e) => {
                    if (e.key === ' ' || e.key === 'Enter') {
                      e.preventDefault();
                      handleCellDown(dayIdx, slotIdx);
                      setDrag(null);
                    }
                  }}
                />
              );
            })}
          </div>
        ))}
      </div>

      <div className="form-grid-3" style={{ paddingTop: 6, borderTop: '1px solid var(--border-subtle)' }}>
        <label className="field-label">
          Local Override Mode
          <select
            className="select"
            value={overrideMode}
            onChange={(e) => setOverrideMode(e.target.value)}
          >
            <option value="none">Follow 7×24 Schedule (none)</option>
            <option value="idle_only">Idle-Only (&lt;500ms yield)</option>
            <option value="force_active">Force Active</option>
            <option value="force_paused">Force Paused</option>
            <option value="drain">Drain Active Tasks</option>
          </select>
        </label>
        <label className="field-label">
          Desktop VRAM Reserve (MB)
          <input
            type="number"
            className="input mono"
            min={0}
            step={512}
            value={vramReservedMb}
            onChange={(e) => setVramReservedMb(Number(e.target.value))}
          />
        </label>
        <label className="field-label">
          CPU Thread Limit (0 = auto)
          <input
            type="number"
            className="input mono"
            min={0}
            max={256}
            value={cpuThreadLimit}
            onChange={(e) => setCpuThreadLimit(Number(e.target.value))}
          />
        </label>
      </div>

      <div className="toolbar">
        <label
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 8,
            fontSize: 12,
            color: 'var(--text-secondary)',
            cursor: 'pointer',
          }}
        >
          <input
            type="checkbox"
            checked={allowAutoexec}
            onChange={(e) => setAllowAutoexec(e.target.checked)}
          />
          <span>
            Allow Python <span className="mono">--enable-autoexec</span> (dual-lock: still requires
            Admin Ed25519 signature per manifest)
          </span>
        </label>

        <div className="toolbar-group">
          <div style={{ display: 'inline-flex', alignItems: 'center', gap: 10, fontSize: 11, color: 'var(--text-muted)', marginRight: 8 }}>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
              <span
                style={{
                  width: 10,
                  height: 10,
                  borderRadius: 2,
                  background: 'rgba(34, 197, 94, 0.45)',
                  border: '1px solid rgba(34, 197, 94, 0.7)',
                }}
              />
              Allowed
            </span>
            <span style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
              <span
                style={{
                  width: 10,
                  height: 10,
                  borderRadius: 2,
                  background: '#141820',
                  border: '1px solid #2d3544',
                }}
              />
              Paused
            </span>
          </div>
          <button
            type="button"
            className="btn btn-primary"
            disabled={saving}
            onClick={() => void handleSave()}
          >
            {saving ? 'Saving Policy…' : 'Save Policy to Worker'}
          </button>
        </div>
      </div>
    </div>
  );
};
