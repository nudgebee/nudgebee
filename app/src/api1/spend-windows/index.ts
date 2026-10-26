import { queryGraphQL } from '@lib/HttpService';

/**
 * Monthly spend windows from `spend_windows_v2`: one row per account and billing
 * currency, or per service when `serviceName` is given. Every window ends on
 * `dataThrough`, the last billing day treated as final, so "this month",
 * "the same days last month" and the projection are computed server-side and
 * read the same on every screen. `dataThrough` is null in the first days of a
 * month, before any day of it is final; the month figures are then 0 and the
 * projection null.
 */
export interface SpendWindow {
  accountId: string;
  currency: string;
  dataThrough: string | null;
  mtdSpend: number;
  mtdCharges: number;
  mtdAdjustments: number;
  mtdCredits: number;
  lmSamePeriodSpend: number;
  lmFullSpend: number;
  ytdSpend: number | null;
  runRateDaily: number | null;
  projectedMonthEnd: number | null;
  changeVsSamePeriodPct: number | null;
}

const BASE_COLUMNS = [
  'account_id',
  'currency_type',
  'data_through',
  'mtd_spend',
  'mtd_charges',
  'mtd_adjustments',
  'mtd_credits',
  'lm_same_period_spend',
  'lm_full_spend',
  'run_rate_daily',
  'projected_month_end',
  'change_vs_same_period_pct',
];

// Year to date widens the scan to 1 January, so only callers that show it ask.
const spendWindowsQuery = (columns: string[]) => `
query SpendWindows($where: SpendWindowsWhereRequest, $columns: [String]) {
  spend_windows_v2(where: $where, columns: $columns) {
    rows { ${columns.join(' ')} }
  }
}`;

interface ListSpendWindowsArgs {
  accountIds: string[];
  serviceName?: string;
  withYtd?: boolean;
}

const toNumber = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0);
const toNullableNumber = (v: unknown): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : null);

const apiSpendWindows = {
  /** Throws when the request fails, so callers never show a failed load as $0. */
  async listSpendWindows({ accountIds, serviceName, withYtd = false }: ListSpendWindowsArgs): Promise<SpendWindow[]> {
    if (!accountIds?.length) return [];
    const columns = withYtd && !serviceName ? [...BASE_COLUMNS, 'ytd_spend'] : [...BASE_COLUMNS];
    if (serviceName) columns.push('resource_service_name');
    const where: Record<string, unknown> = {
      account_id: accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds },
    };
    if (serviceName) where.resource_service_name = { _eq: serviceName };

    const response = await queryGraphQL(spendWindowsQuery(columns), 'SpendWindows', { where, columns });
    const errors = response?.data?.errors;
    if (Array.isArray(errors) && errors.length > 0) {
      throw new Error(errors[0]?.message || 'Failed to load spend');
    }
    const rows = response?.data?.data?.spend_windows_v2?.rows;
    if (!Array.isArray(rows)) throw new Error('Failed to load spend');
    return rows.map((r: any) => ({
      accountId: r.account_id,
      currency: r.currency_type || '',
      dataThrough: r.data_through || null,
      mtdSpend: toNumber(r.mtd_spend),
      mtdCharges: toNumber(r.mtd_charges),
      mtdAdjustments: toNumber(r.mtd_adjustments),
      mtdCredits: toNumber(r.mtd_credits),
      lmSamePeriodSpend: toNumber(r.lm_same_period_spend),
      lmFullSpend: toNumber(r.lm_full_spend),
      ytdSpend: toNullableNumber(r.ytd_spend),
      runRateDaily: toNullableNumber(r.run_rate_daily),
      projectedMonthEnd: toNullableNumber(r.projected_month_end),
      changeVsSamePeriodPct: toNullableNumber(r.change_vs_same_period_pct),
    }));
  },
};

/**
 * The row a single-currency surface shows for an account: the currency it
 * spends most in (this month, then last month), ties broken alphabetically so
 * the pick is stable.
 */
export function primarySpendWindow(rows: SpendWindow[]): SpendWindow | null {
  if (!rows.length) return null;
  const weight = (w: SpendWindow) => Math.abs(w.mtdSpend) + Math.abs(w.lmFullSpend);
  return [...rows].sort((a, b) => weight(b) - weight(a) || a.currency.localeCompare(b.currency))[0];
}

/** Rows grouped by account. */
export function spendWindowsByAccount(rows: SpendWindow[]): Record<string, SpendWindow[]> {
  const out: Record<string, SpendWindow[]> = {};
  for (const row of rows) {
    if (!row.accountId) continue;
    (out[row.accountId] ||= []).push(row);
  }
  return out;
}

/**
 * The narrow symbol for a billing currency code ("$", "₹", "€"), so every
 * currency a provider reports renders, not only USD and INR.
 */
export function currencySymbolFor(currency: string, fallback = '$'): string {
  if (!currency) return fallback;
  try {
    return (
      new Intl.NumberFormat('en-US', { style: 'currency', currency, currencyDisplay: 'narrowSymbol' })
        .formatToParts(0)
        .find((p) => p.type === 'currency')?.value || fallback
    );
  } catch {
    return fallback;
  }
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const MONTH_NAMES = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December'];

// dataThrough is a UTC calendar day ("2026-10-24"); read it without a time zone
// so a viewer west of UTC does not see the day before.
const parseDay = (day: string) => {
  const [y, m, d] = day.split('-').map(Number);
  return { y, m: m - 1, d };
};

/** "24 Oct" */
export function formatDataThrough(day: string): string {
  const { m, d } = parseDay(day);
  return `${d} ${MONTHS[m]}`;
}

/**
 * "vs 1–24 Sep": the same days of last month that this month is compared with.
 * When accounts end on different days (`firstDay` earlier than `day`), each is
 * compared over its own days, so the caption names no single day.
 */
export function samePeriodCaption(day: string, firstDay: string = day): string {
  const { y, m, d } = parseDay(day);
  const lastMonth = (m + 11) % 12;
  if (firstDay !== day) return `vs the same days of ${MONTHS[lastMonth]}`;
  const lastMonthDays = new Date(Date.UTC(y, m, 0)).getUTCDate();
  return `vs 1–${Math.min(d, lastMonthDays)} ${MONTHS[lastMonth]}`;
}

/** The current UTC month's and last month's names, for "No November data yet" and "October, closed". */
export function monthNames(now: Date = new Date()): { current: string; last: string } {
  const m = now.getUTCMonth();
  return { current: MONTH_NAMES[m], last: MONTH_NAMES[(m + 11) % 12] };
}

export default apiSpendWindows;
