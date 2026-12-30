// When a comparison or a history-based number on the Analytics tab says more
// about how new the accounts are than about the accounts themselves. Kept out of
// the component so the rules can be tested.

const DAY_MS = 86400000;

// Below this many problems the previous period is too thin to compare with: going
// from 4 to 9 reads as "up 125%" and means nothing.
export const MIN_PREVIOUS_PROBLEMS = 10;

// Recurrence needs time to show: on an account a few weeks old almost nothing
// can have happened before.
export const MIN_HISTORY_DAYS = 30;

// Database times come without a zone and are UTC; Date.parse would read them
// as the browser's local time.
const timeOf = (value: unknown): number | null => {
  if (typeof value !== 'string' || value === '') return null;
  const zoned = /(Z|[+-]\d{2}:?\d{2})$/.test(value) || !value.includes('T') ? value : `${value}Z`;
  const ms = Date.parse(zoned);
  return Number.isFinite(ms) ? ms : null;
};

// Why a period-over-period delta should not be shown, or null when it is a fair
// comparison. connectedAt is when the first of the accounts in view was connected.
export const noComparisonReason = (previous: number, previousStartMs: number, connectedAt: unknown): string | null => {
  const connectedMs = timeOf(connectedAt);
  if (connectedMs !== null && previousStartMs < connectedMs) {
    return 'No comparison: the previous period starts before these accounts were connected';
  }
  if (previous < MIN_PREVIOUS_PROBLEMS) {
    return 'No comparison: too little data in the previous period';
  }
  return null;
};

// Whole days of history the accounts in view have at endMs, or null when the
// connection date is unknown.
export const historyDays = (endMs: number, connectedAt: unknown): number | null => {
  const connectedMs = timeOf(connectedAt);
  if (connectedMs === null) return null;
  return Math.max(0, Math.floor((endMs - connectedMs) / DAY_MS));
};

// When the first of the accounts in view was connected, from the account
// directory (accounts_list rows). An empty accountIds means every account the
// user can read. Null when no row in view carries a creation time.
export const firstConnectedAt = (rows: unknown, accountIds: string[]): string | null => {
  if (!Array.isArray(rows)) return null;
  const inView = new Set(accountIds);
  let first: { at: string; ms: number } | null = null;
  rows.forEach((row: any) => {
    if (!row || (inView.size > 0 && !inView.has(row.id))) return;
    const ms = timeOf(row.created_at);
    if (ms !== null && (first === null || ms < first.ms)) first = { at: row.created_at, ms };
  });
  return first ? (first as { at: string }).at : null;
};
