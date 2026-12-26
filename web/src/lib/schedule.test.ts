// SPDX-License-Identifier: Apache-2.0
import { describe, expect, it } from 'vitest';
import {
  applySchedulePreset,
  countActiveHours,
  createScheduleGrid,
  deserializeScheduleGrid,
  formatSlotRange,
  formatSlotTime,
  isSlotAllowedAt,
  normalizeScheduleGrid,
  paintScheduleRange,
  SCHEDULE_DAYS,
  serializeScheduleGrid,
  SLOTS_PER_DAY,
} from './schedule';

describe('7x24 half-hour ScheduleGrid serialization and painting', () => {
  it('creates exact 7x48 grids and computes weekly active hours', () => {
    const allOn = createScheduleGrid(true);
    expect(Object.keys(allOn)).toEqual([...SCHEDULE_DAYS]);
    for (const day of SCHEDULE_DAYS) {
      expect(allOn[day]).toHaveLength(SLOTS_PER_DAY);
      expect(allOn[day].every(Boolean)).toBe(true);
    }
    expect(countActiveHours(allOn)).toBe(168);

    const allOff = createScheduleGrid(false);
    expect(countActiveHours(allOff)).toBe(0);
  });

  it('serializes and deserializes losslessly to Go ScheduleGrid map[string][]bool JSON', () => {
    const grid = applySchedulePreset('nights_weekends');
    const json = serializeScheduleGrid(grid);
    const parsedRaw = JSON.parse(json) as Record<string, boolean[]>;

    expect(Object.keys(parsedRaw)).toEqual(['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun']);
    expect(parsedRaw.mon).toHaveLength(48);
    // Mon 08:00 (slot 16) .. 18:30 (slot 37) paused; 19:00 (slot 38) allowed
    expect(parsedRaw.mon[15]).toBe(true);
    expect(parsedRaw.mon[16]).toBe(false);
    expect(parsedRaw.mon[37]).toBe(false);
    expect(parsedRaw.mon[38]).toBe(true);
    // Weekend fully allowed
    expect(parsedRaw.sat.every(Boolean)).toBe(true);
    expect(parsedRaw.sun.every(Boolean)).toBe(true);

    const restored = deserializeScheduleGrid(json);
    expect(restored).toEqual(grid);
    // 168h - (5 weekdays * 11h paused) = 113h
    expect(countActiveHours(restored)).toBe(113);
  });

  it('normalizes partial/empty grids and rejects invalid JSON shapes', () => {
    const normalized = normalizeScheduleGrid({ mon: [false, true] }, true);
    expect(normalized.mon).toHaveLength(48);
    expect(normalized.mon[0]).toBe(false);
    expect(normalized.mon[1]).toBe(true);
    expect(normalized.mon[2]).toBe(true);
    expect(normalized.sun).toHaveLength(48);
    expect(normalized.sun.every(Boolean)).toBe(true);

    expect(() => deserializeScheduleGrid('[]')).toThrow();
    expect(() => deserializeScheduleGrid('null')).toThrow();
  });

  it('paints rectangular ranges immutably in both forward and reverse drag directions', () => {
    const base = createScheduleGrid(false);
    // Drag from Wed (2), slot 20 back to Mon (0), slot 16
    const painted = paintScheduleRange(base, 2, 20, 0, 16, true);

    // Base remains untouched
    expect(countActiveHours(base)).toBe(0);

    // 3 days * 5 slots (16..20 inclusive) = 15 half-hour slots = 7.5 hours
    expect(countActiveHours(painted)).toBe(7.5);
    expect(painted.mon[15]).toBe(false);
    expect(painted.mon[16]).toBe(true);
    expect(painted.tue[18]).toBe(true);
    expect(painted.wed[20]).toBe(true);
    expect(painted.wed[21]).toBe(false);
    expect(painted.thu[18]).toBe(false);
  });

  it('formats slot times and evaluates local Date membership accurately', () => {
    expect(formatSlotTime(0)).toBe('00:00');
    expect(formatSlotTime(1)).toBe('00:30');
    expect(formatSlotTime(19)).toBe('09:30');
    expect(formatSlotTime(48)).toBe('24:00');
    expect(formatSlotRange(18)).toBe('09:00–09:30');

    const quiet = applySchedulePreset('workday_quiet');
    // 168 - 5 * 9 = 123 hours
    expect(countActiveHours(quiet)).toBe(123);

    // Monday 10:15 local time -> paused
    const monMorning = new Date(2026, 0, 5, 10, 15, 0); // Jan 5, 2026 is Monday
    expect(isSlotAllowedAt(quiet, monMorning)).toBe(false);

    // Monday 18:15 local time -> allowed
    const monEvening = new Date(2026, 0, 5, 18, 15, 0);
    expect(isSlotAllowedAt(quiet, monEvening)).toBe(true);

    // Sunday 12:00 local time -> allowed
    const sunNoon = new Date(2026, 0, 11, 12, 0, 0); // Jan 11, 2026 is Sunday
    expect(isSlotAllowedAt(quiet, sunNoon)).toBe(true);
  });
});
