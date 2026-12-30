/**
 * A dashboard's own refresh interval — the `refresh` on its definition.
 *
 * The stored value is a Grafana duration string ("30s", "5m"): a dashboard
 * imported from Grafana brings its own and `nativeImport` keeps it verbatim, so
 * the field has to stay in that vocabulary. These helpers are the one place
 * that turns it into something a timer can use.
 */

/** The Off option's value in the picker. The definition stores an empty string for off, not this. */
export const REFRESH_OFF = 'off';

/**
 * "Let the dashboard decide" — stored verbatim, because Grafana stores it that
 * way too (`refresh: "auto"`), so an imported dashboard keeps working and one we
 * export still reads as Grafana's own.
 */
export const REFRESH_AUTO = 'auto';

/** The intervals the picker offers. */
export const REFRESH_OPTIONS: { label: string; value: string }[] = [
  { label: 'Off', value: REFRESH_OFF },
  { label: 'Auto', value: REFRESH_AUTO },
  { label: '30s', value: '30s' },
  { label: '1m', value: '1m' },
  { label: '5m', value: '5m' },
  { label: '15m', value: '15m' },
];

/**
 * The shortest interval a dashboard may refresh on. One tick refetches every
 * panel, each fanned out across the accounts it is scoped to, so the floor is
 * what keeps a wall of open dashboards from becoming a query generator.
 */
export const MIN_REFRESH_MS = 30 * 1000;

/** The step Auto's computed interval is rounded to. See `autoRefreshMs`. */
const AUTO_STEP_MS = 10 * 1000;

const UNIT_MS: Record<string, number> = { s: 1000, m: 60 * 1000, h: 60 * 60 * 1000, d: 24 * 60 * 60 * 1000 };

/**
 * How often to refresh, in ms, or null for not at all.
 *
 * An interval below the floor is raised to it rather than rejected: a Grafana
 * file saying "10s" is a legitimate dashboard, just not one we will poll that
 * fast. Anything unparseable is off — "", "off", and Grafana's older `false`
 * once `nativeImport` has dropped it for being no string.
 */
export function parseRefreshMs(value?: string | null): number | null {
  const match = /^(\d+(?:\.\d+)?)(s|m|h|d)$/.exec((value || '').trim().toLowerCase());
  if (!match) return null;
  const ms = Number(match[1]) * UNIT_MS[match[2]];
  if (!(ms > 0)) return null;
  return Math.max(ms, MIN_REFRESH_MS);
}

/**
 * How often an "Auto" dashboard refreshes, in ms: one pixel's worth of its own
 * time range. A chart cannot show a change smaller than a pixel, so refreshing
 * faster than that spends queries to redraw the same picture — a month-long
 * dashboard of daily bars asks once every twenty-odd minutes, a one-hour one as
 * often as the floor allows.
 *
 * Two deliberate differences from Grafana, which does the same division:
 *   - the floor applies here too. Grafana's Auto ignores its own picker's
 *     minimum (measured: 10s on an instance offering nothing under 1m), and one
 *     tick here is a query per panel per account, not one query.
 *   - the result is rounded to a 10s step, so a rolling range creeping forward
 *     on every tick does not re-arm the timer with a slightly different
 *     interval each time.
 *
 * Known limitation: this divides the DASHBOARD's range, and a panel on a table
 * with a `minWindowDays` widens past it (see `panelQueryWindow` — a dashboard on
 * "Last 1 Hour" can be drawing 14 days of daily buckets). Such a panel is asked
 * more often than its own window warrants. It needs no guard today because
 * widening only happens when the range is SHORTER than the table's minimum, and
 * every range that short already lands on the floor.
 */
export function autoRefreshMs(rangeMs: number, widthPx: number): number {
  if (!(rangeMs > 0) || !(widthPx > 0)) return MIN_REFRESH_MS;
  const stepped = Math.round(rangeMs / widthPx / AUTO_STEP_MS) * AUTO_STEP_MS;
  return Math.max(stepped, MIN_REFRESH_MS);
}

/**
 * The stored value as the picker's value. An interval the floor raised reads as
 * the floor, so the picker never shows "10s" beside a timer running at 30s.
 */
export function toRefreshValue(stored?: string | null): string {
  if ((stored || '').trim().toLowerCase() === REFRESH_AUTO) return REFRESH_AUTO;
  const ms = parseRefreshMs(stored);
  if (ms === null) return REFRESH_OFF;
  if (ms === MIN_REFRESH_MS) return '30s';
  return (stored || '').trim().toLowerCase();
}

/** What the definition stores for a picker value. */
export function fromRefreshValue(value: string): string {
  return value === REFRESH_OFF ? '' : value;
}

/** A duration as the picker writes it: "30s", "5m", "2h". */
export function formatRefreshMs(ms: number): string {
  const seconds = Math.round(ms / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes}m`;
  return `${Math.round(minutes / 60)}h`;
}

/**
 * The picker's options for one dashboard: ours, plus its own interval when that
 * is something we do not offer. Without it a dashboard imported on "1h" would
 * show an empty picker while refreshing hourly.
 *
 * The menu names the choices only. What Auto currently works out to is shown on
 * the Refresh half of the control instead, where Grafana puts it, so the number
 * appears once rather than beside every mention of Auto.
 */
export function refreshOptions(stored?: string | null): { label: string; value: string }[] {
  const current = toRefreshValue(stored);
  if (REFRESH_OPTIONS.some((option) => option.value === current)) return REFRESH_OPTIONS;
  return [...REFRESH_OPTIONS, { label: current, value: current }];
}
