import { firstConnectedAt, historyDays, noComparisonReason } from '../baseline';

const DAY = 86400000;
const dec16 = Date.parse('2026-12-16T15:00:00Z');

describe('noComparisonReason', () => {
  // The customer case: accounts connected on Dec 1, a 16-day window, so the
  // previous 16 days are mostly before anything was connected.
  it('refuses a previous period that starts before the accounts were connected', () => {
    expect(noComparisonReason(59, Date.parse('2026-11-15T00:00:00Z'), '2026-12-01T00:00:00Z')).toMatch(/before these accounts were connected/);
  });

  it('refuses a previous period with too few problems', () => {
    expect(noComparisonReason(4, dec16 - 14 * DAY, '2022-12-16T08:50:20Z')).toMatch(/too little data/);
  });

  it('allows a full previous period on older accounts', () => {
    expect(noComparisonReason(59, dec16 - 14 * DAY, '2022-12-16T08:50:20Z')).toBeNull();
  });

  it('falls back to the size rule when the connection date is unknown', () => {
    expect(noComparisonReason(59, dec16 - 14 * DAY, undefined)).toBeNull();
    expect(noComparisonReason(3, dec16 - 14 * DAY, 'not a date')).toMatch(/too little data/);
  });
});

describe('historyDays', () => {
  it('counts whole days since the first account was connected', () => {
    expect(historyDays(dec16, '2026-12-01T00:00:00Z')).toBe(15);
  });

  it('reads a time without a zone as UTC, whatever the browser zone', () => {
    const end = Date.parse('2026-12-02T23:00:00Z');
    expect(historyDays(end, '2026-12-01T23:30:00')).toBe(historyDays(end, '2026-12-01T23:30:00Z'));
    expect(historyDays(end, '2026-12-01T23:30:00')).toBe(0);
  });

  it('is null when the date is unknown and never negative', () => {
    expect(historyDays(dec16, null)).toBeNull();
    expect(historyDays(dec16, '2026-12-20T00:00:00Z')).toBe(0);
  });
});

describe('firstConnectedAt', () => {
  const rows = [{ id: 'a', created_at: '2026-12-11T06:29:57' }, { id: 'b', created_at: '2022-12-16T08:50:20' }, { id: 'c' }];

  it('takes the earliest of the accounts in view', () => {
    expect(firstConnectedAt(rows, ['a', 'c'])).toBe('2026-12-11T06:29:57');
  });

  it('reads every account when none is picked', () => {
    expect(firstConnectedAt(rows, [])).toBe('2022-12-16T08:50:20');
  });

  it('is null when nothing in view has a creation time', () => {
    expect(firstConnectedAt(rows, ['c'])).toBeNull();
    expect(firstConnectedAt(undefined, [])).toBeNull();
  });
});
