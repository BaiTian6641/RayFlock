// SPDX-License-Identifier: Apache-2.0
import type { ScheduleDay, ScheduleGrid } from './types';

export const SCHEDULE_DAYS: readonly ScheduleDay[] = [
  'mon',
  'tue',
  'wed',
  'thu',
  'fri',
  'sat',
  'sun',
] as const;

export const DAY_LABELS: Record<ScheduleDay, string> = {
  mon: 'Mon',
  tue: 'Tue',
  wed: 'Wed',
  thu: 'Thu',
  fri: 'Fri',
  sat: 'Sat',
  sun: 'Sun',
};

export const SLOTS_PER_DAY = 48; // 30-minute intervals: 00:00..24:00

export type SchedulePreset = 'always' | 'nights_weekends' | 'workday_quiet' | 'paused';

export function createScheduleGrid(defaultAllowed = true): ScheduleGrid {
  const grid = {} as ScheduleGrid;
  for (const day of SCHEDULE_DAYS) {
    grid[day] = Array.from({ length: SLOTS_PER_DAY }, () => defaultAllowed);
  }
  return grid;
}

export function cloneScheduleGrid(grid: ScheduleGrid): ScheduleGrid {
  const next = {} as ScheduleGrid;
  for (const day of SCHEDULE_DAYS) {
    next[day] = [...grid[day]];
  }
  return next;
}

/**
 * Normalizes a partial or external schedule grid into an exact 7x48 boolean map.
 * Empty/missing days default to `defaultAllowed` (true = allowed to render).
 */
export function normalizeScheduleGrid(
  raw?: Partial<Record<string, unknown>> | null,
  defaultAllowed = true,
): ScheduleGrid {
  const normalized = {} as ScheduleGrid;
  for (const day of SCHEDULE_DAYS) {
    const candidate = raw && Array.isArray(raw[day]) ? (raw[day] as unknown[]) : null;
    if (!candidate || candidate.length === 0) {
      normalized[day] = Array.from({ length: SLOTS_PER_DAY }, () => defaultAllowed);
      continue;
    }
    const slots = new Array<boolean>(SLOTS_PER_DAY);
    for (let i = 0; i < SLOTS_PER_DAY; i++) {
      slots[i] = i < candidate.length ? Boolean(candidate[i]) : defaultAllowed;
    }
    normalized[day] = slots;
  }
  return normalized;
}

export function serializeScheduleGrid(grid: ScheduleGrid): string {
  const clean = normalizeScheduleGrid(grid, false);
  return JSON.stringify(clean);
}

export function deserializeScheduleGrid(json: string, defaultAllowed = true): ScheduleGrid {
  const parsed: unknown = JSON.parse(json);
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error('ScheduleGrid JSON must be an object keyed by day name');
  }
  return normalizeScheduleGrid(parsed as Record<string, unknown>, defaultAllowed);
}

export function setScheduleSlot(
  grid: ScheduleGrid,
  day: ScheduleDay,
  slotIndex: number,
  allowed: boolean,
): ScheduleGrid {
  if (slotIndex < 0 || slotIndex >= SLOTS_PER_DAY) {
    return grid;
  }
  if (grid[day][slotIndex] === allowed) {
    return grid;
  }
  const next = cloneScheduleGrid(grid);
  next[day][slotIndex] = allowed;
  return next;
}

/**
 * Applies a rectangular brush stroke across (dayStart..dayEnd) x (slotStart..slotEnd), inclusive.
 */
export function paintScheduleRange(
  grid: ScheduleGrid,
  dayA: number,
  slotA: number,
  dayB: number,
  slotB: number,
  allowed: boolean,
): ScheduleGrid {
  const minDay = Math.max(0, Math.min(dayA, dayB));
  const maxDay = Math.min(SCHEDULE_DAYS.length - 1, Math.max(dayA, dayB));
  const minSlot = Math.max(0, Math.min(slotA, slotB));
  const maxSlot = Math.min(SLOTS_PER_DAY - 1, Math.max(slotA, slotB));

  const next = cloneScheduleGrid(grid);
  for (let d = minDay; d <= maxDay; d++) {
    const day = SCHEDULE_DAYS[d];
    for (let s = minSlot; s <= maxSlot; s++) {
      next[day][s] = allowed;
    }
  }
  return next;
}

export function applySchedulePreset(preset: SchedulePreset): ScheduleGrid {
  if (preset === 'always') {
    return createScheduleGrid(true);
  }
  if (preset === 'paused') {
    return createScheduleGrid(false);
  }
  const grid = createScheduleGrid(true);
  const workdays: ScheduleDay[] = ['mon', 'tue', 'wed', 'thu', 'fri'];
  if (preset === 'nights_weekends') {
    // Pause Mon-Fri 08:00 (slot 16) .. 19:00 (slot 38 exclusive -> slots 16..37)
    for (const day of workdays) {
      for (let s = 16; s < 38; s++) {
        grid[day][s] = false;
      }
    }
    return grid;
  }
  // workday_quiet: pause Mon-Fri 09:00 (slot 18) .. 18:00 (slot 36)
  for (const day of workdays) {
    for (let s = 18; s < 36; s++) {
      grid[day][s] = false;
    }
  }
  return grid;
}

export function formatSlotTime(slotIndex: number): string {
  const clamped = Math.max(0, Math.min(SLOTS_PER_DAY, slotIndex));
  const totalMinutes = clamped * 30;
  const hours = Math.floor(totalMinutes / 60);
  const minutes = totalMinutes % 60;
  return `${String(hours).padStart(2, '0')}:${String(minutes).padStart(2, '0')}`;
}

export function formatSlotRange(slotIndex: number): string {
  return `${formatSlotTime(slotIndex)}–${formatSlotTime(slotIndex + 1)}`;
}

export function countActiveHours(grid: ScheduleGrid): number {
  let slots = 0;
  for (const day of SCHEDULE_DAYS) {
    const row = grid[day];
    for (let i = 0; i < SLOTS_PER_DAY; i++) {
      if (row[i]) {
        slots++;
      }
    }
  }
  return slots * 0.5;
}

export function isSlotAllowedAt(grid: ScheduleGrid, date: Date): boolean {
  // JS getDay(): 0 = Sun, 1 = Mon, ... 6 = Sat
  const jsDay = date.getDay();
  const dayIndex = jsDay === 0 ? 6 : jsDay - 1;
  const day = SCHEDULE_DAYS[dayIndex];
  const slot = date.getHours() * 2 + (date.getMinutes() >= 30 ? 1 : 0);
  return Boolean(grid[day]?.[slot]);
}
