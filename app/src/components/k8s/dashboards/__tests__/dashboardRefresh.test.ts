import {
  autoRefreshMs,
  formatRefreshMs,
  fromRefreshValue,
  MIN_REFRESH_MS,
  parseRefreshMs,
  REFRESH_AUTO,
  REFRESH_OFF,
  refreshOptions,
  toRefreshValue,
} from '../dashboardRefresh';

/*
 * The stored value is whatever the author or a Grafana file put there, so these
 * cover the vocabulary that actually arrives: our own options, an interval
 * below the floor, one we do not offer, and the several ways of saying off.
 */

describe('parseRefreshMs', () => {
  it('reads the intervals the picker offers', () => {
    expect(parseRefreshMs('30s')).toBe(30 * 1000);
    expect(parseRefreshMs('1m')).toBe(60 * 1000);
    expect(parseRefreshMs('5m')).toBe(5 * 60 * 1000);
    expect(parseRefreshMs('15m')).toBe(15 * 60 * 1000);
  });

  it('reads the units an imported dashboard can carry', () => {
    expect(parseRefreshMs('1h')).toBe(60 * 60 * 1000);
    expect(parseRefreshMs('1d')).toBe(24 * 60 * 60 * 1000);
  });

  it('raises an interval below the floor instead of rejecting the dashboard', () => {
    expect(parseRefreshMs('10s')).toBe(MIN_REFRESH_MS);
    expect(parseRefreshMs('5s')).toBe(MIN_REFRESH_MS);
  });

  it('treats everything it cannot read as off', () => {
    expect(parseRefreshMs('')).toBeNull();
    expect(parseRefreshMs(undefined)).toBeNull();
    expect(parseRefreshMs(null)).toBeNull();
    expect(parseRefreshMs('off')).toBeNull();
    expect(parseRefreshMs('false')).toBeNull();
    expect(parseRefreshMs('5')).toBeNull();
    expect(parseRefreshMs('0s')).toBeNull();
    expect(parseRefreshMs('10ms')).toBeNull();
  });

  it('ignores case and surrounding space, as a hand-edited definition has them', () => {
    expect(parseRefreshMs(' 5M ')).toBe(5 * 60 * 1000);
  });
});

describe('toRefreshValue', () => {
  it('shows the floor for an interval the floor raised, not the stored string', () => {
    expect(toRefreshValue('10s')).toBe('30s');
  });

  it('keeps an interval it does not offer, so the picker states what is running', () => {
    expect(toRefreshValue('1h')).toBe('1h');
  });

  it('is off for an empty or unreadable value', () => {
    expect(toRefreshValue('')).toBe(REFRESH_OFF);
    expect(toRefreshValue(undefined)).toBe(REFRESH_OFF);
  });
});

describe('autoRefreshMs', () => {
  const HOUR = 60 * 60 * 1000;
  const DAY = 24 * HOUR;
  const WIDTH = 1900;

  it('asks roughly once per pixel of the range', () => {
    // 30 days across 1900px is ~1364s of data per pixel, stepped to 10s.
    expect(autoRefreshMs(30 * DAY, WIDTH)).toBe(1360 * 1000);
    // 7 days is ~318s per pixel.
    expect(autoRefreshMs(7 * DAY, WIDTH)).toBe(320 * 1000);
  });

  it('holds the floor on short ranges, where one pixel is a couple of seconds', () => {
    // The raw division gives ~1.9s here — the case Grafana's own Auto does not guard.
    expect(autoRefreshMs(HOUR, WIDTH)).toBe(MIN_REFRESH_MS);
    expect(autoRefreshMs(3 * HOUR, WIDTH)).toBe(MIN_REFRESH_MS);
  });

  it('is unmoved by a range creeping forward, so the timer is not re-armed each tick', () => {
    // A "Current Month" window grows by one tick's worth between refreshes.
    expect(autoRefreshMs(30 * DAY + 30 * 1000, WIDTH)).toBe(autoRefreshMs(30 * DAY, WIDTH));
  });

  it('falls back to the floor before the grid has been measured', () => {
    expect(autoRefreshMs(30 * DAY, 0)).toBe(MIN_REFRESH_MS);
    expect(autoRefreshMs(0, WIDTH)).toBe(MIN_REFRESH_MS);
  });

  it('asks less often on a narrower grid, the same range', () => {
    expect(autoRefreshMs(30 * DAY, 950)).toBeGreaterThan(autoRefreshMs(30 * DAY, 1900));
  });
});

describe('formatRefreshMs', () => {
  it('writes a duration the way the picker reads it', () => {
    expect(formatRefreshMs(30 * 1000)).toBe('30s');
    expect(formatRefreshMs(60 * 1000)).toBe('1m');
    expect(formatRefreshMs(320 * 1000)).toBe('5m');
    expect(formatRefreshMs(1360 * 1000)).toBe('23m');
    expect(formatRefreshMs(2 * 60 * 60 * 1000)).toBe('2h');
  });
});

describe('fromRefreshValue', () => {
  it('stores off as the empty string the definition already uses', () => {
    expect(fromRefreshValue(REFRESH_OFF)).toBe('');
    expect(fromRefreshValue('5m')).toBe('5m');
  });
});

describe('refreshOptions', () => {
  const OURS = [REFRESH_OFF, REFRESH_AUTO, '30s', '1m', '5m', '15m'];

  it('offers only our intervals for a dashboard on one of them', () => {
    expect(refreshOptions('5m').map((o) => o.value)).toEqual(OURS);
    expect(refreshOptions('').map((o) => o.value)).toEqual(OURS);
    expect(refreshOptions(REFRESH_AUTO).map((o) => o.value)).toEqual(OURS);
  });

  it('adds the dashboard’s own interval when we do not offer it', () => {
    expect(refreshOptions('1h')).toContainEqual({ label: '1h', value: '1h' });
  });

  it('adds nothing for an interval the floor folded onto one of ours', () => {
    expect(refreshOptions('10s').map((o) => o.value)).toEqual(OURS);
  });

  it('names the choices only — what Auto resolves to is shown on the control, not in the menu', () => {
    expect(refreshOptions(REFRESH_AUTO).find((o) => o.value === REFRESH_AUTO)?.label).toBe('Auto');
  });
});

/*
 * Grafana writes `refresh: "auto"` into the dashboard JSON, so an imported file
 * carries it. Before this it parsed as nothing and the dashboard came back Off
 * with no sign it had ever been set.
 */
describe('a dashboard imported on Auto', () => {
  it('reads as Auto in the picker rather than Off', () => {
    expect(toRefreshValue('auto')).toBe(REFRESH_AUTO);
    expect(toRefreshValue(' AUTO ')).toBe(REFRESH_AUTO);
  });

  it('is stored back verbatim, the way Grafana writes it', () => {
    expect(fromRefreshValue(REFRESH_AUTO)).toBe('auto');
  });

  it('has no fixed interval of its own — autoRefreshMs resolves it against the range', () => {
    expect(parseRefreshMs('auto')).toBeNull();
  });
});
