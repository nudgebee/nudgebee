import { primarySpendWindow, spendWindowsByAccount, type DailySpend, type SpendService, type SpendWindow } from '@api1/spend-windows';
import { CATEGORY_LABELS } from '../utils';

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
