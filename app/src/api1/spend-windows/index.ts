import { queryGraphQL } from '@lib/HttpService';
import { GraphQLReadError, throwOnGraphQLErrors } from '@lib/accessDenied';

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
  month?: string | null;
}

/**
 * "2026-09": the windows read that month as "this month", through its last
 * final day, against the month before. Null reads the current month.
 */
export const monthFilter = (month?: string | null) => (month ? { month: { _eq: month } } : {});

const toNumber = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0);
const toNullableNumber = (v: unknown): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : null);

const apiSpendWindows = {
  /** Throws when the request fails, so callers never show a failed load as $0. */
  async listSpendWindows({ accountIds, serviceName, withYtd = false, month }: ListSpendWindowsArgs): Promise<SpendWindow[]> {
    if (!accountIds?.length) return [];
    const columns = withYtd && !serviceName ? [...BASE_COLUMNS, 'ytd_spend'] : [...BASE_COLUMNS];
    if (serviceName) columns.push('resource_service_name');
    const where: Record<string, unknown> = {
      account_id: accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds },
      ...monthFilter(month),
    };
    if (serviceName) where.resource_service_name = { _eq: serviceName };

    const response = await queryGraphQL(spendWindowsQuery(columns), 'SpendWindows', { where, columns });
    throwOnGraphQLErrors(response, 'Failed to load spend');
    const rows = response?.data?.data?.spend_windows_v2?.rows;
    if (!Array.isArray(rows)) throw new GraphQLReadError('Failed to load spend', false);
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

  /**
   * Daily spend per billing currency over [from, to), on the same rows the
   * windows call spend (`exclude_aggregate = false`), for the given accounts.
   */
  async listDailySpend({ accountIds, from, to }: { accountIds: string[]; from: string; to: string }): Promise<DailySpend[]> {
    if (!accountIds?.length) return [];
    const where = {
      account_id: accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds },
      exclude_aggregate: { _eq: false },
      spend_date: { _between: { _gte: from, _lt: to } },
    };
    const response = await queryGraphQL(DAILY_SPEND_QUERY, 'SpendDailyByCurrency', { where, limit: DAILY_SPEND_LIMIT });
    throwOnGraphQLErrors(response, 'Failed to load spend trend');
    const rows = response?.data?.data?.spend_groupings_v2?.rows;
    if (!Array.isArray(rows) || rows.length >= DAILY_SPEND_LIMIT) throw new GraphQLReadError('Failed to load spend trend', false);
    return rows.map((r: any) => ({
      day: String(r.spend_date || '').slice(0, 10),
      currency: r.currency_type || '',
      amount: toNumber(r.spend_amount),
    }));
  },

  /**
   * Each account's top services in one read, both ranked by the server: the
   * ones that changed most this month against the same days of last month
   * (`mover_rank`, the order of `top_mover_*`) and the ones it spends most on
   * (`service_rank`). A service can be both.
   */
  async listSpendServices({ accountIds, month }: { accountIds: string[]; month?: string | null }): Promise<SpendService[]> {
    if (!accountIds?.length) return [];
    const where = {
      account_id: accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds },
      ...monthFilter(month),
      _or: [{ mover_rank: { _lte: SERVICES_PER_ACCOUNT } }, { service_rank: { _lte: SERVICES_PER_ACCOUNT } }],
    };
    return readSpendServices(where);
  },

  /** The named services of these accounts, whatever their rank: a flagged service can sit outside the top. */
  async listSpendServicesByName({
    accountIds,
    services,
    month,
  }: {
    accountIds: string[];
    services: string[];
    month?: string | null;
  }): Promise<SpendService[]> {
    if (!accountIds?.length || !services?.length) return [];
    return readSpendServices({ account_id: { _in: accountIds }, resource_service_name: { _in: services }, ...monthFilter(month) });
  },
};

async function readSpendServices(where: Record<string, unknown>): Promise<SpendService[]> {
  const response = await queryGraphQL(SPEND_SERVICES_QUERY, 'SpendServices', { where, limit: SERVICES_LIMIT });
  throwOnGraphQLErrors(response, 'Failed to load services');
  const rows = response?.data?.data?.spend_windows_v2?.rows;
  if (!Array.isArray(rows) || rows.length >= SERVICES_LIMIT) throw new GraphQLReadError('Failed to load services', false);
  return rows.map((r: any) => ({
    accountId: r.account_id || '',
    currency: r.currency_type || '',
    service: r.resource_service_name || '',
    mtdSpend: toNumber(r.mtd_spend),
    lmFullSpend: toNumber(r.lm_full_spend),
    projectedMonthEnd: toNullableNumber(r.projected_month_end),
    shareOfAccountPct: toNullableNumber(r.share_of_account_pct),
    change: toNumber(r.mtd_change),
    moverRank: toNullableNumber(r.mover_rank),
    serviceRank: toNullableNumber(r.service_rank),
    dataThrough: r.data_through || null,
  }));
}

export interface DailySpend {
  day: string;
  currency: string;
  amount: number;
}

/** One of an account's top services this month, in its account's currency. */
export interface SpendService {
  accountId: string;
  currency: string;
  service: string;
  mtdSpend: number;
  lmFullSpend: number;
  /** Null before any day of this month is final. */
  projectedMonthEnd: number | null;
  /** This service's share of its account's spend this month. */
  shareOfAccountPct: number | null;
  /** mtd_spend − lm_same_period_spend, as the server computes it. */
  change: number;
  /** 1 = the account's biggest change; null when the service did not change. */
  moverRank: number | null;
  /** 1 = the account's biggest spend this month. */
  serviceRank: number | null;
  dataThrough: string | null;
}

// At most 2 × SERVICES_PER_ACCOUNT rows per account and currency; a full page means the answer was cut.
const SERVICES_LIMIT = 10000;

const SERVICES_PER_ACCOUNT = 5;

const SPEND_SERVICES_QUERY = `
query SpendServices($where: SpendWindowsWhereRequest, $limit: Int) {
  spend_windows_v2(where: $where, limit: $limit) {
    rows {
      account_id currency_type resource_service_name mtd_spend lm_full_spend projected_month_end share_of_account_pct mtd_change mover_rank
      service_rank data_through
    }
  }
}`;

// Ninety days in dozens of currencies fit with room to spare; a full page means the answer was cut.
const DAILY_SPEND_LIMIT = 5000;

const DAILY_SPEND_QUERY = `
query SpendDailyByCurrency($where: SpendGroupingsWhereRequest, $limit: Int) {
  spend_groupings_v2(where: $where, limit: $limit, order_by: [{column: "spend_date", order: asc}], column_transformations: [{name: "spend_date", expr: "date_unit", args: ["day"]}]) {
    rows { spend_date currency_type spend_amount }
  }
}`;

/** Spend summed within one billing currency across a set of accounts. */
export interface SpendCurrencyBlock {
  /** ISO code ("USD"); blocks are per currency, never per symbol. */
  currency: string;
  currencySymbol: string;
  accountIds: string[];
  accountNames: string[];
  /** Latest final billing day among the block's accounts; null before any day of this month is final. */
  dataThrough: string | null;
  /** Earliest final billing day among them; differs from dataThrough when accounts lag each other. */
  firstDataThrough: string | null;
  mtd: number;
  lmSamePeriod: number;
  lastMonth: number;
  projected: number | null;
  /** Daily rate summed over the accounts that have a projection. */
  runRateDaily: number | null;
  ytd: number;
  /** vs the same days of last month; null when there is nothing to compare. */
  mtdChange: number | null;
  /** Projected month end vs last month's close. */
  projectedChange: number | null;
}

const DEFAULT_CURRENCY = 'USD';

/**
 * Sums spend windows into one block per billing currency. USD, CAD and AUD all
 * render as "$" and are never added together; a row with no currency is read as
 * USD. Blocks with nothing this month or last month are dropped.
 */
export function summarizeSpendByCurrency(rows: SpendWindow[], accountName: (accountId: string) => string): SpendCurrencyBlock[] {
  const byCurrency: Record<string, SpendCurrencyBlock & { lastMonthProjected: number }> = {};
  for (const row of rows) {
    const currency = row.currency || DEFAULT_CURRENCY;
    const block = (byCurrency[currency] ||= {
      currency,
      currencySymbol: currencySymbolFor(currency),
      accountIds: [],
      accountNames: [],
      dataThrough: null,
      firstDataThrough: null,
      mtd: 0,
      lmSamePeriod: 0,
      lastMonth: 0,
      projected: null,
      runRateDaily: null,
      ytd: 0,
      mtdChange: null,
      projectedChange: null,
      // Last month for only the accounts that have a projection, so the
      // projection is compared with the same accounts' close.
      lastMonthProjected: 0,
    });
    if (!block.accountIds.includes(row.accountId)) block.accountIds.push(row.accountId);
    const name = accountName(row.accountId);
    if (!block.accountNames.includes(name)) block.accountNames.push(name);
    if (row.dataThrough && (!block.dataThrough || row.dataThrough > block.dataThrough)) block.dataThrough = row.dataThrough;
    if (row.dataThrough && (!block.firstDataThrough || row.dataThrough < block.firstDataThrough)) block.firstDataThrough = row.dataThrough;
    block.mtd += row.mtdSpend;
    block.lmSamePeriod += row.lmSamePeriodSpend;
    block.lastMonth += row.lmFullSpend;
    block.ytd += row.ytdSpend || 0;
    if (row.projectedMonthEnd !== null) {
      block.projected = (block.projected || 0) + row.projectedMonthEnd;
      block.runRateDaily = (block.runRateDaily || 0) + (row.runRateDaily || 0);
      block.lastMonthProjected += row.lmFullSpend;
    }
  }

  const pct = (value: number, base: number) => Math.round(((value - base) / Math.abs(base)) * 1000) / 10;
  return Object.values(byCurrency)
    .filter((v) => v.mtd > 0 || v.lastMonth > 0)
    .map(({ lastMonthProjected, ...v }) => ({
      ...v,
      mtdChange: v.dataThrough && v.lmSamePeriod !== 0 ? pct(v.mtd, v.lmSamePeriod) : null,
      projectedChange: v.projected !== null && lastMonthProjected !== 0 ? pct(v.projected, lastMonthProjected) : null,
    }));
}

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
 * compared over its own days, so the caption names no single day. A complete
 * month is compared with the whole month before it: "vs Aug".
 */
export function samePeriodCaption(day: string, firstDay: string = day): string {
  const { y, m, d } = parseDay(day);
  const lastMonth = (m + 11) % 12;
  if (firstDay !== day) return `vs the same days of ${MONTHS[lastMonth]}`;
  if (daysLeftInMonth(day) === 0) return `vs ${MONTHS[lastMonth]}`;
  const lastMonthDays = new Date(Date.UTC(y, m, 0)).getUTCDate();
  return `vs 1–${Math.min(d, lastMonthDays)} ${MONTHS[lastMonth]}`;
}

/** Days of the month still to come after `day`, the last final billing day. */
export function daysLeftInMonth(day: string): number {
  const { y, m, d } = parseDay(day);
  return new Date(Date.UTC(y, m + 1, 0)).getUTCDate() - d;
}

/** The current UTC month's and last month's names, for "No November data yet" and "October, closed". */
export function monthNames(now: Date = new Date()): { current: string; last: string } {
  const m = now.getUTCMonth();
  return { current: MONTH_NAMES[m], last: MONTH_NAMES[(m + 11) % 12] };
}

/** "2026-09" → "Sep 2026" */
export function monthLabel(month: string): string {
  const [y, m] = month.split('-').map(Number);
  return `${MONTHS[m - 1]} ${y}`;
}

/** The `count` UTC months before the current one, newest first: ["2026-10", "2026-09", …]. */
export function previousMonths(count: number, now: Date = new Date()): string[] {
  return Array.from({ length: count }, (_, i) => new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - 1 - i, 1)).toISOString().slice(0, 7));
}

export default apiSpendWindows;
