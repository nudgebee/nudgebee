import type { SpendAnomalyMarker } from '@api1/spend-anomaly';
import { primarySpendWindow, spendWindowsByAccount, type DailySpend, type SpendService, type SpendWindow } from '@api1/spend-windows';
import { CATEGORY_LABELS } from '../utils';

export const isK8s = (provider: string) => !['aws', 'amazon', 'azure', 'microsoft', 'gcp', 'google'].includes((provider || '').toLowerCase());

/** The name the screen shows for a service. A cluster's spend is node cost, stored with no service tag. */
export const serviceLabel = (service: string, provider: string) => (service === 'Untagged' && isK8s(provider) ? 'Node cost' : service);

/** "$6,512", "₹4,056.7k": whole units below 100k, thousands above. */
export function formatMoney(value: number, symbol: string): string {
  const sign = value < 0 ? '-' : '';
  const abs = Math.abs(value);
  if (abs >= 100000) return `${sign}${symbol}${(abs / 1000).toLocaleString('en-US', { minimumFractionDigits: 1, maximumFractionDigits: 1 })}k`;
  return `${sign}${symbol}${Math.round(abs).toLocaleString('en-US')}`;
}

/** Changes past this read as ">999%": against a near-zero baseline the exact figure means nothing. */
export const CHANGE_PCT_CAP = 999;

/** A change's size without its sign, "47.8%", or ">999%" past the cap. */
export function formatChangePct(pct: number, format: (abs: number) => string | number = (abs) => abs.toFixed(1)): string {
  const abs = Math.abs(pct);
  return abs > CHANGE_PCT_CAP ? `>${CHANGE_PCT_CAP}%` : `${format(abs)}%`;
}

export interface SavingsRow {
  account_id: string;
  safety_band: string | null;
  category: string;
  severity: string;
  count: number;
  sum_estimated_savings: number;
}

export interface SavingsSummary {
  open: number;
  /** Open savings by raw category (RightSizing, InfraUpgrade, …), largest first. */
  byCategory: { category: string; dollars: number }[];
  safe: { count: number; dollars: number };
  review: { count: number; dollars: number };
  /** Share of open savings whose blast radius has not been assessed, 0–100. */
  notAssessedPct: number;
}

export function buildSavingsSummary(rows: SavingsRow[]): SavingsSummary {
  let open = 0;
  let notAssessed = 0;
  const byCategory: Record<string, number> = {};
  const safe = { count: 0, dollars: 0 };
  const review = { count: 0, dollars: 0 };
  for (const r of rows) {
    open += r.sum_estimated_savings;
    byCategory[r.category] = (byCategory[r.category] || 0) + r.sum_estimated_savings;
    if (r.safety_band === 'safe') {
      safe.count += r.count;
      safe.dollars += r.sum_estimated_savings;
    } else if (r.safety_band === 'review' || r.safety_band === 'risky') {
      review.count += r.count;
      review.dollars += r.sum_estimated_savings;
    } else {
      notAssessed += r.sum_estimated_savings;
    }
  }
  return {
    open,
    byCategory: Object.entries(byCategory)
      .map(([category, dollars]) => ({ category, dollars }))
      .sort((a, b) => b.dollars - a.dollars),
    safe,
    review,
    notAssessedPct: open > 0 ? Math.round((notAssessed / open) * 100) : 0,
  };
}

export const categoryLabel = (category: string): string => CATEGORY_LABELS[category] || category;

export interface AccountRow {
  accountId: string;
  name: string;
  provider: string;
  spend: SpendWindow | null;
  openSavings: number;
  safeSavings: number;
  critical: number;
}

/** One row per scoped account, sorted by open savings, then by name. */
export function buildAccountRows(
  accountIds: string[],
  accounts: Record<string, { account_name: string; cloud_provider: string }>,
  windows: SpendWindow[] | null,
  savings: SavingsRow[] | null
): AccountRow[] {
  const spendByAccount = windows ? spendWindowsByAccount(windows) : {};
  const totals: Record<string, { open: number; safe: number; critical: number }> = {};
  for (const r of savings || []) {
    const t = (totals[r.account_id] ||= { open: 0, safe: 0, critical: 0 });
    t.open += r.sum_estimated_savings;
    if (r.safety_band === 'safe') t.safe += r.sum_estimated_savings;
    if (r.severity === 'Critical') t.critical += r.count;
  }
  return accountIds
    .map((id) => ({
      accountId: id,
      name: accounts[id]?.account_name || id,
      provider: accounts[id]?.cloud_provider || '',
      spend: primarySpendWindow(spendByAccount[id] || []),
      openSavings: totals[id]?.open || 0,
      safeSavings: totals[id]?.safe || 0,
      critical: totals[id]?.critical || 0,
    }))
    .sort((a, b) => b.openSavings - a.openSavings || a.name.localeCompare(b.name));
}

const DAY_MS = 24 * 60 * 60 * 1000;

/**
 * One currency's daily spend for the `days` days ending `lastDay`, a value per
 * calendar day (0 where no row was stored), so the line ends on the tile's day.
 */
export function dailySeries(rows: DailySpend[], currency: string, lastDay: string, days: number): { labels: string[]; values: number[] } {
  const byDay: Record<string, number> = {};
  for (const r of rows) {
    if ((r.currency || 'USD') === currency) byDay[r.day] = (byDay[r.day] || 0) + r.amount;
  }
  const end = Date.parse(`${lastDay}T00:00:00Z`);
  const labels: string[] = [];
  const values: number[] = [];
  for (let i = days - 1; i >= 0; i--) {
    const day = new Date(end - i * DAY_MS).toISOString().slice(0, 10);
    labels.push(day);
    values.push(byDay[day] || 0);
  }
  return { labels, values };
}

/** The last day of the month before `today`'s, for a trend when no day of this month is final. */
export function lastDayOfPreviousMonth(today: Date = new Date()): string {
  return new Date(Date.UTC(today.getUTCFullYear(), today.getUTCMonth(), 0)).toISOString().slice(0, 10);
}

/**
 * The `count` largest changes in one currency across the accounts, largest
 * either way first. Each account sends its own top movers, so the currency's
 * top `count` are always among them.
 */
export function topMovers(services: SpendService[], currency: string, count = 5): SpendService[] {
  return services
    .filter((s) => (s.currency || 'USD') === currency && s.moverRank !== null && s.change !== 0)
    .sort((a, b) => Math.abs(b.change) - Math.abs(a.change) || a.service.localeCompare(b.service) || a.accountId.localeCompare(b.accountId))
    .slice(0, count);
}

/**
 * The `count` services with the most spend this month in one currency across
 * the accounts. Each account sends its own top services by spend, so the
 * currency's top `count` are always among them.
 */
export function topSpend(services: SpendService[], currency: string, count = 5): SpendService[] {
  return services
    .filter((s) => (s.currency || 'USD') === currency && s.serviceRank !== null && s.mtdSpend > 0)
    .sort((a, b) => b.mtdSpend - a.mtdSpend || a.service.localeCompare(b.service) || a.accountId.localeCompare(b.accountId))
    .slice(0, count);
}

/**
 * One account's top `count` services by spend in one currency, in the server's
 * order. Every service row carries its spend rank, including the ones read only
 * because they are top movers, so the rank is what bounds the list.
 */
export function accountTopServices(services: SpendService[], accountId: string, currency: string, count = 5): SpendService[] {
  return services
    .filter((s) => s.accountId === accountId && (s.currency || 'USD') === (currency || 'USD') && s.serviceRank !== null && s.serviceRank <= count)
    .sort((a, b) => (a.serviceRank as number) - (b.serviceRank as number));
}

// ─── Table view ────────────────────────────────────────────────────────────

/** Spend up by more than this % against the same days of last month asks for attention. */
export const NEEDS_ACTION_RISE_PCT = 20;

export type NeedsAction = { kind: 'rise'; pct: number; service: string | null; amount: number | null } | { kind: 'safe'; amount: number };

export interface TableRow {
  /** Account and currency: an account billed in two currencies has a row in each block. */
  key: string;
  accountId: string;
  name: string;
  provider: string;
  currency: string;
  dataThrough: string | null;
  mtd: number;
  /** This month against the same days of last month; null before any day of this month is final. */
  change: number | null;
  changePct: number | null;
  lastMonth: number;
  projected: number | null;
  ytd: number | null;
  /** Savings are per account, so only the account's main currency row carries them. */
  savings: { open: number; safe: number; critical: number } | null;
  action: NeedsAction | null;
}

export interface TableBlock {
  currency: string;
  /** The latest final billing day among the block's accounts. */
  dataThrough: string | null;
  rows: TableRow[];
}

/**
 * Why an account needs attention, the first that applies: spend up more than
 * NEEDS_ACTION_RISE_PCT, naming its largest rising service by the server's
 * mover rank; else savings safe to apply now.
 */
export function needsAction(row: Omit<TableRow, 'action' | 'key'>, services: SpendService[]): NeedsAction | null {
  if (row.changePct !== null && row.changePct > NEEDS_ACTION_RISE_PCT) {
    const rising = services
      .filter((s) => s.accountId === row.accountId && (s.currency || 'USD') === row.currency && s.moverRank !== null && s.change > 0)
      .sort((a, b) => (a.moverRank as number) - (b.moverRank as number))[0];
    return { kind: 'rise', pct: row.changePct, service: rising?.service ?? null, amount: rising?.change ?? null };
  }
  if (row.savings && row.savings.safe > 0) return { kind: 'safe', amount: row.savings.safe };
  return null;
}

/** One block per billing currency, one row per account in it, from the windows the server computed. */
export function buildTableBlocks(windows: SpendWindow[], accountRows: AccountRow[], services: SpendService[]): TableBlock[] {
  const accounts = Object.fromEntries(accountRows.map((a) => [a.accountId, a]));
  // Each account's main currency, from these same windows, so its savings sit on one row.
  const mainCurrency = Object.fromEntries(
    Object.entries(spendWindowsByAccount(windows)).map(([id, rows]) => [id, primarySpendWindow(rows)?.currency || 'USD'])
  );
  const blocks: Record<string, TableBlock> = {};
  for (const w of windows) {
    const account = accounts[w.accountId];
    if (!account) continue;
    const currency = w.currency || 'USD';
    const block = (blocks[currency] ||= { currency, dataThrough: null, rows: [] });
    if (w.dataThrough && (!block.dataThrough || w.dataThrough > block.dataThrough)) block.dataThrough = w.dataThrough;
    const main = mainCurrency[w.accountId] === currency;
    const base = {
      accountId: w.accountId,
      name: account.name,
      provider: account.provider,
      currency,
      dataThrough: w.dataThrough,
      mtd: w.mtdSpend,
      change: w.dataThrough ? w.mtdSpend - w.lmSamePeriodSpend : null,
      changePct: w.changeVsSamePeriodPct,
      lastMonth: w.lmFullSpend,
      projected: w.projectedMonthEnd,
      ytd: w.ytdSpend,
      savings: main ? { open: account.openSavings, safe: account.safeSavings, critical: account.critical } : null,
    };
    block.rows.push({ ...base, key: `${w.accountId}|${currency}`, action: needsAction(base, services) });
  }
  // USD first, then the other currencies by name.
  return Object.values(blocks).sort((a, b) => (a.currency === 'USD' ? -1 : b.currency === 'USD' ? 1 : a.currency.localeCompare(b.currency)));
}

export type TableSortKey = 'name' | 'mtd' | 'change' | 'lastMonth' | 'projected' | 'ytd' | 'open' | 'safe' | 'critical' | 'action';

const sortValue = (row: TableRow, key: TableSortKey): number | string | null => {
  switch (key) {
    case 'name':
      return row.name.toLowerCase();
    case 'open':
      return row.savings?.open ?? null;
    case 'safe':
      return row.savings?.safe ?? null;
    case 'critical':
      return row.savings?.critical ?? null;
    case 'action':
      return row.action ? (row.action.kind === 'rise' ? 2 : 1) : null;
    default:
      return row[key];
  }
};

/**
 * Rows in the order asked for, rows without a value last. With no sort chosen,
 * the largest change either way comes first.
 */
export function sortTableRows(rows: TableRow[], sort: { key: TableSortKey; order: 'asc' | 'desc' } | null): TableRow[] {
  const byName = (a: TableRow, b: TableRow) => a.name.localeCompare(b.name);
  if (!sort) {
    const size = (r: TableRow) => (r.change === null ? -1 : Math.abs(r.change));
    return [...rows].sort((a, b) => size(b) - size(a) || byName(a, b));
  }
  const dir = sort.order === 'asc' ? 1 : -1;
  return [...rows].sort((a, b) => {
    const va = sortValue(a, sort.key);
    const vb = sortValue(b, sort.key);
    if (va === null || vb === null) return va === vb ? byName(a, b) : va === null ? 1 : -1;
    if (va < vb) return -dir;
    if (va > vb) return dir;
    return byName(a, b);
  });
}

/** Whether a row matches the search: its account name or one of its top services, by the names the screen shows. */
export function matchesSearch(row: TableRow, query: string, services: SpendService[]): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  if (row.name.toLowerCase().includes(q)) return true;
  return services.some(
    (s) => s.accountId === row.accountId && (s.currency || 'USD') === row.currency && serviceLabel(s.service, row.provider).toLowerCase().includes(q)
  );
}

// ─── Spend anomalies ───────────────────────────────────────────────────────

/** What an account's spend anomalies say: the account's own, and each service's. */
export interface AccountAnomalies {
  /** 'anomaly' when any is open, else 'expected'. */
  marker: SpendAnomalyMarker['marker'];
  account: SpendAnomalyMarker | null;
  services: Record<string, SpendAnomalyMarker>;
}

// An open anomaly outranks one marked expected for the same account or service.
const stronger = (a: SpendAnomalyMarker | null | undefined, b: SpendAnomalyMarker) =>
  !a || (a.marker === 'expected' && b.marker === 'anomaly') ? b : a;

export function anomaliesByAccount(markers: SpendAnomalyMarker[]): Record<string, AccountAnomalies> {
  const out: Record<string, AccountAnomalies> = {};
  for (const m of markers) {
    const acc = (out[m.accountId] ||= { marker: 'expected', account: null, services: {} });
    if (m.scope === 'account') acc.account = stronger(acc.account, m);
    else acc.services[m.name] = stronger(acc.services[m.name], m);
    if (m.marker === 'anomaly') acc.marker = 'anomaly';
  }
  return out;
}

/** The accounts with an open spend anomaly: the ones the header offers to show. */
export function accountsWithAnomaly(byAccount: Record<string, AccountAnomalies>): string[] {
  return Object.keys(byAccount).filter((id) => byAccount[id].marker === 'anomaly');
}

/** The flagged services an account's top list leaves out, biggest spend first, from the services the page has. */
export function flaggedOutsideTop(
  anomalies: AccountAnomalies | undefined,
  top: SpendService[],
  services: SpendService[],
  accountId: string,
  currency: string
): SpendService[] {
  if (!anomalies) return [];
  const shown = new Set(top.map((s) => s.service));
  const seen = new Set<string>();
  return services
    .filter((s) => {
      if (s.accountId !== accountId || (s.currency || 'USD') !== (currency || 'USD') || shown.has(s.service) || !anomalies.services[s.service])
        return false;
      if (seen.has(s.service)) return false;
      seen.add(s.service);
      return true;
    })
    .sort((a, b) => b.mtdSpend - a.mtdSpend);
}

/** The event page an anomaly is triaged on; null when it has no event. */
export function anomalyHref(marker: SpendAnomalyMarker): string | null {
  return marker.eventId ? `/investigate?id=${marker.eventId}&accountId=${marker.accountId}` : null;
}
