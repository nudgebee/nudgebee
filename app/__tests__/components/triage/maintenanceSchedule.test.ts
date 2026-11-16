import {
  formatScheduleSummary,
  listTimeZones,
  newOnceWindow,
  nowInTimeZone,
  parseSchedule,
  serializeSchedule,
  validateSchedule,
  MAX_MAINTENANCE_WINDOWS,
} from '@components/triage/maintenanceSchedule';
import type { MaintenanceSchedule } from '@api1/triage';

const dubai: MaintenanceSchedule = { timezone: 'Asia/Dubai', windows: [{ days: ['sun'], start: '02:00', end: '06:00' }] };

describe('serializeSchedule', () => {
  it('orders days by week, drops repeats and trims times', () => {
    const out = serializeSchedule({ timezone: 'UTC', windows: [{ days: ['sun', 'mon', 'sun', 'wed'], start: ' 22:00', end: '02:00 ' }] });
    expect(out).toEqual({ timezone: 'UTC', windows: [{ days: ['mon', 'wed', 'sun'], start: '22:00', end: '02:00' }] });
  });

  it('round-trips through parseSchedule as object and JSON string', () => {
    const out = serializeSchedule(dubai);
    expect(parseSchedule(out)).toEqual(out);
    expect(parseSchedule(JSON.stringify(out))).toEqual(out);
  });
});

describe('parseSchedule', () => {
  it('returns null for a rule without a schedule', () => {
    expect(parseSchedule(null)).toBeNull();
    expect(parseSchedule(undefined)).toBeNull();
    expect(parseSchedule('not json')).toBeNull();
    expect(parseSchedule({ timezone: 'UTC' })).toBeNull();
  });

  it('drops unknown days', () => {
    expect(parseSchedule({ timezone: 'UTC', windows: [{ days: ['sun', 'funday'], start: '01:00', end: '02:00' }] })?.windows[0].days).toEqual([
      'sun',
    ]);
  });
});

describe('validateSchedule', () => {
  it('accepts a valid schedule, including one that runs past midnight', () => {
    expect(validateSchedule(dubai)).toBeNull();
    expect(validateSchedule({ timezone: 'UTC', windows: [{ days: ['fri'], start: '22:00', end: '02:00' }] })).toBeNull();
  });

  it('rejects what the server rejects', () => {
    expect(validateSchedule({ ...dubai, timezone: '' })).toMatch(/time zone/);
    expect(validateSchedule({ ...dubai, windows: [] })).toMatch(/at least one/);
    expect(validateSchedule({ ...dubai, windows: [{ days: [], start: '02:00', end: '06:00' }] })).toMatch(/day/);
    expect(validateSchedule({ ...dubai, windows: [{ days: ['sun'], start: '2:00', end: '06:00' }] })).toMatch(/start time/);
    expect(validateSchedule({ ...dubai, windows: [{ days: ['sun'], start: '02:00', end: '24:00' }] })).toMatch(/end time/);
    expect(validateSchedule({ ...dubai, windows: [{ days: ['sun'], start: '02:00', end: '02:00' }] })).toMatch(/cannot be the same/);
    const tooMany = Array.from({ length: MAX_MAINTENANCE_WINDOWS + 1 }, () => dubai.windows[0]);
    expect(validateSchedule({ ...dubai, windows: tooMany })).toMatch(/at most 14/);
  });

  it('names the window when there are several', () => {
    expect(validateSchedule({ ...dubai, windows: [dubai.windows[0], { days: [], start: '01:00', end: '02:00' }] })).toMatch(/^Window 2:/);
  });
});

describe('formatScheduleSummary', () => {
  it('matches the backend summary for one window', () => {
    expect(formatScheduleSummary(dubai)).toBe('Sun 02:00–06:00 Asia/Dubai');
  });

  it('marks windows that end the next day and joins several', () => {
    expect(
      formatScheduleSummary({
        timezone: 'UTC',
        windows: [
          { days: ['sat', 'fri'], start: '22:00', end: '02:00' },
          { days: ['sun'], start: '01:00', end: '03:00' },
        ],
      })
    ).toBe('Fri, Sat 22:00–02:00 (next day); Sun 01:00–03:00 UTC');
  });

  it('is empty without a schedule', () => {
    expect(formatScheduleSummary(null)).toBe('');
  });
});

describe('listTimeZones', () => {
  const original = (Intl as any).supportedValuesOf;
  afterEach(() => {
    (Intl as any).supportedValuesOf = original;
  });

  it('uses the browser list and always offers UTC', () => {
    (Intl as any).supportedValuesOf = () => ['Asia/Dubai', 'Europe/London'];
    expect(listTimeZones()).toEqual(['UTC', 'Asia/Dubai', 'Europe/London']);
  });

  it('falls back to a fixed list when the browser cannot list zones', () => {
    (Intl as any).supportedValuesOf = undefined;
    const zones = listTimeZones();
    expect(zones).toContain('UTC');
    expect(zones).toContain('Asia/Dubai');
  });
});

describe('one-time window', () => {
  // 18:00:30 UTC = 22:00:30 in Dubai (UTC+4, no DST).
  const now = new Date('2026-11-16T18:00:30Z');
  const once: MaintenanceSchedule = { timezone: 'Asia/Dubai', once: { start: '2026-11-16T22:00', end: '2026-11-17T01:00' } };

  it('reads the current wall-clock time in the chosen zone, rounded down to the minute', () => {
    expect(nowInTimeZone('Asia/Dubai', now)).toBe('2026-11-16T22:00');
    expect(nowInTimeZone('UTC', now)).toBe('2026-11-16T18:00');
    expect(nowInTimeZone('Not/AZone', now)).toBe('2026-11-16T18:00');
  });

  it('defaults to now in the zone for two hours, across midnight', () => {
    expect(newOnceWindow('Asia/Dubai', now)).toEqual({ start: '2026-11-16T22:00', end: '2026-11-17T00:00' });
  });

  it('parses and serializes only `once`', () => {
    expect(parseSchedule(once)).toEqual(once);
    expect(parseSchedule(JSON.stringify(once))).toEqual(once);
    // The editor keeps the weekly rows while "One time" is chosen; they are not sent.
    expect(serializeSchedule({ ...once, windows: dubai.windows, once: { start: ' 2026-11-16T22:00', end: '2026-11-17T01:00 ' } })).toEqual(once);
    expect(serializeSchedule(dubai)).toEqual(dubai);
    expect(serializeSchedule(dubai)).not.toHaveProperty('once');
  });

  it('accepts a valid window, up to exactly 14 days', () => {
    expect(validateSchedule(once, now)).toBeNull();
    expect(validateSchedule({ ...once, once: { start: '2026-11-16T22:00', end: '2026-11-30T22:00' } }, now)).toBeNull();
  });

  it('rejects what the server rejects', () => {
    const v = (start: string, end: string) => validateSchedule({ ...once, once: { start, end } }, now);
    expect(validateSchedule({ ...once, timezone: '' }, now)).toMatch(/time zone/);
    expect(v('', '2026-11-17T01:00')).toMatch(/start date/);
    expect(v('2026-11-16T22:00', '')).toMatch(/end date/);
    expect(v('2026-11-16T22:00', '2026-02-30T01:00')).toMatch(/end date/);
    expect(v('2026-11-16 22:00', '2026-11-17T01:00')).toMatch(/start date/);
    expect(v('2026-11-17T01:00', '2026-11-17T01:00')).toMatch(/after the start/);
    expect(v('2026-11-17T01:00', '2026-11-16T23:00')).toMatch(/after the start/);
    expect(v('2026-11-16T22:00', '2026-11-30T22:01')).toMatch(/at most 14 days/);
    // Past in Dubai even though it is still ahead of UTC's wall clock.
    expect(v('2026-11-16T20:00', '2026-11-16T21:00')).toMatch(/future/);
    expect(v('2026-11-16T20:00', '2026-11-16T22:00')).toMatch(/future/);
  });

  it('summarises like the server', () => {
    expect(formatScheduleSummary(once)).toBe('16 Nov 22:00 – 17 Nov 01:00 Asia/Dubai');
    expect(formatScheduleSummary({ timezone: 'Asia/Dubai', once: { start: '2026-12-30T22:00', end: '2027-01-02T01:00' } })).toBe(
      '30 Dec 2026 22:00 – 2 Jan 2027 01:00 Asia/Dubai'
    );
  });
});
