import type { SpendWindow } from '@api1/spend-windows';
import type { TagKeyRow, TagValueRow } from '@api1/spend-tags';

/** One billing currency's cloud bill this month, the total every split adds up to. */
export interface CurrencyTotal {
  currency: string;
  mtd: number;
  lm: number;
  accounts: number;
  /** The latest day any account runs through; accounts can lag behind it. */
  dataThrough: string | null;
}

/**
 * The cloud bill per currency, USD first, from the same windows the Cards
 * view reads, over cloud accounts only: the spend-by-tag tables leave cluster
 * accounts out, because their cost estimates compute the cloud bill already holds.
 */
export function cloudTotals(windows: SpendWindow[], isCluster: (accountId: string) => boolean): CurrencyTotal[] {
  const byCurrency = new Map<string, CurrencyTotal & { ids: Set<string> }>();
  windows.forEach((w) => {
    if (isCluster(w.accountId)) return;
    // A row with no currency counts as USD, as the Cards view counts it.
    const currency = w.currency || 'USD';
    const t = byCurrency.get(currency) || { currency, mtd: 0, lm: 0, accounts: 0, dataThrough: null, ids: new Set<string>() };
    t.mtd += w.mtdSpend;
    t.lm += w.lmSamePeriodSpend;
    t.ids.add(w.accountId);
    if (w.dataThrough && (!t.dataThrough || w.dataThrough > t.dataThrough)) t.dataThrough = w.dataThrough;
    byCurrency.set(currency, t);
  });
  return (
    [...byCurrency.values()]
      .map(({ ids, ...t }) => ({ ...t, accounts: ids.size }))
      // A currency with no spend this month has nothing to split.
      .filter((t) => t.mtd !== 0)
      // Amounts in different currencies do not compare, so USD leads and the rest go alphabetically.
      .sort((a, b) => Number(b.currency === 'USD') - Number(a.currency === 'USD') || a.currency.localeCompare(b.currency))
  );
}

const PROVIDER_PREFIXES = ['aws:', 'goog-', 'system:'];

/** AWS keys are stored with their CUR prefix; `user:Team` reads as `Team`. */
export const tagKeyLabel = (key: string) => (key.startsWith('user:') ? key.slice('user:'.length) : key);

/** Keys the cloud provider sets itself. Other tooling keys look like any tag. */
export const isProviderKey = (key: string) => PROVIDER_PREFIXES.some((p) => key.startsWith(p));

export interface KeyCoverage {
  key: string;
  label: string;
  provider: boolean;
  valueCount: number;
  /** Per currency: the spend that carries the key and its share of the bill (0–100). */
  byCurrency: Record<string, { covered: number; pct: number }>;
  /** The key's best share across currencies, which orders the list. */
  bestPct: number;
}

/** Each key's reach per currency, best-covered first; keys set by people before the provider's. */
export function buildKeyCoverage(
  rows: TagKeyRow[],
  totals: CurrencyTotal[],
  totalFor?: (key: string, currency: string) => number | undefined
): KeyCoverage[] {
  const totalOf = Object.fromEntries(totals.map((t) => [t.currency, t.mtd]));
  const byKey = new Map<string, KeyCoverage>();
  rows.forEach((r) => {
    const k = byKey.get(r.key) || {
      key: r.key,
      label: tagKeyLabel(r.key),
      provider: isProviderKey(r.key),
      valueCount: 0,
      byCurrency: {},
      bestPct: 0,
    };
    const c = k.byCurrency[r.currency] || { covered: 0, pct: 0 };
    c.covered += r.covered;
    k.byCurrency[r.currency] = c;
    // The server counts values across every account read, so any row carries the key's count.
    k.valueCount = Math.max(k.valueCount, r.valueCount);
    byKey.set(r.key, k);
  });
  const keys = [...byKey.values()];
  keys.forEach((k) => {
    Object.entries(k.byCurrency).forEach(([currency, c]) => {
      // A key is measured against the bill of the clouds that use it: an AWS
      // tag never sits on a GCP line, so GCP spend is not spend it could cover.
      const total = totalFor?.(k.key, currency) ?? totalOf[currency];
      c.pct = total > 0 ? Math.max(0, Math.min(100, (c.covered / total) * 100)) : 0;
    });
    k.bestPct = Math.max(0, ...Object.values(k.byCurrency).map((c) => c.pct));
  });
  return keys.sort((a, b) => Number(a.provider) - Number(b.provider) || b.bestPct - a.bestPct || a.label.localeCompare(b.label));
}

/** The key the view opens on: the best-covered key a person set, else the best-covered one. */
export const defaultTagKey = (keys: KeyCoverage[]): string | null => keys[0]?.key ?? null;

export interface SplitRow {
  label: string;
  kind: 'value' | 'other' | 'none';
  mtd: number;
  lm: number;
  change: number;
  /** Null when there was nothing on the same days last month. */
  changePct: number | null;
  /** Share of the currency's bill, 0–100. */
  share: number;
  accounts: number;
  /** Each account's spend on this row this month, largest first. */
  byAccount: { accountId: string; mtd: number }[];
  resources: number;
}

export interface MissingService {
  service: string;
  /** False for the row that holds the services after the top ten. */
  named: boolean;
  mtd: number;
  /** Share of the spend without the key, 0–100. */
  share: number;
  resources: number;
  /** Each account's spend on this service without the key, largest first. */
  byAccount: { accountId: string; mtd: number }[];
}

export interface SplitBlock {
  currency: string;
  total: number;
  accounts: number;
  dataThrough: string | null;
  /** The currency's values, largest first, then the rest of them, then the spend without the key. */
  rows: SplitRow[];
  coveredPct: number;
  missing: MissingService[];
  /** Spend without the key on lines with no resource (fees, Savings Plans, tax): no tag can sit on it. */
  noResource: number;
}

interface Accumulator {
  mtd: number;
  lm: number;
  accounts: Set<string>;
  byAccount: Map<string, number>;
  resources: number;
}

const emptyAcc = (): Accumulator => ({ mtd: 0, lm: 0, accounts: new Set(), byAccount: new Map(), resources: 0 });

const addTo = (acc: Accumulator, r: TagValueRow) => {
  acc.mtd += r.mtdSpend;
  acc.lm += r.lmSamePeriodSpend;
  if (r.mtdSpend !== 0 || r.lmSamePeriodSpend !== 0) acc.accounts.add(r.accountId);
  if (r.mtdSpend !== 0) acc.byAccount.set(r.accountId, (acc.byAccount.get(r.accountId) || 0) + r.mtdSpend);
  acc.resources += r.resourceCount;
};

const toSplitRow = (label: string, kind: SplitRow['kind'], acc: Accumulator, total: number): SplitRow => ({
  label,
  kind,
  mtd: acc.mtd,
  lm: acc.lm,
  change: acc.mtd - acc.lm,
  changePct: acc.lm !== 0 ? ((acc.mtd - acc.lm) / Math.abs(acc.lm)) * 100 : null,
  share: total !== 0 ? (acc.mtd / total) * 100 : 0,
  accounts: acc.accounts.size,
  byAccount: [...acc.byAccount.entries()].map(([accountId, mtd]) => ({ accountId, mtd })).sort((a, b) => b.mtd - a.mtd),
  resources: acc.resources,
});

/**
 * One key's split per currency, in the order of `totals`. The server names the
 * top values and services per currency and folds the rest, so the rows of a
 * currency add up to its bill.
 */
export function buildSplit(rows: TagValueRow[], totals: CurrencyTotal[], keyLabel: string): SplitBlock[] {
  return totals.map((t) => {
    const mine = rows.filter((r) => r.currency === t.currency);
    const values = new Map<string, Accumulator>();
    const other = emptyAcc();
    const none = emptyAcc();
    const services = new Map<string, Accumulator>();
    const otherServices = emptyAcc();
    const noResource = emptyAcc();
    mine.forEach((r) => {
      if (r.kind === 'value' && r.value !== null) {
        const acc = values.get(r.value) || emptyAcc();
        addTo(acc, r);
        values.set(r.value, acc);
      } else if (r.kind === 'other_values') {
        addTo(other, r);
      } else if (r.kind === 'untagged_no_resource') {
        addTo(none, r);
        addTo(noResource, r);
      } else {
        addTo(none, r);
        if (r.kind === 'untagged' && r.service !== null) {
          const acc = services.get(r.service) || emptyAcc();
          addTo(acc, r);
          services.set(r.service, acc);
        } else {
          addTo(otherServices, r);
        }
      }
    });
    const valueRows = [...values.entries()]
      .map(([label, acc]) => toSplitRow(label, 'value', acc, t.mtd))
      .sort((a, b) => b.mtd - a.mtd || a.label.localeCompare(b.label));
    const splitRows = [...valueRows];
    if (other.accounts.size > 0) splitRows.push(toSplitRow('Other values', 'other', other, t.mtd));
    if (none.accounts.size > 0) splitRows.push(toSplitRow(`No ${keyLabel} tag`, 'none', none, t.mtd));
    const missing: MissingService[] = [...services.entries()]
      .map(([service, acc]) => ({
        service,
        named: true,
        mtd: acc.mtd,
        share: none.mtd !== 0 ? (acc.mtd / none.mtd) * 100 : 0,
        resources: acc.resources,
        byAccount: [...acc.byAccount.entries()].map(([accountId, mtd]) => ({ accountId, mtd })).sort((a, b) => b.mtd - a.mtd),
      }))
      .sort((a, b) => b.mtd - a.mtd || a.service.localeCompare(b.service));
    if (otherServices.accounts.size > 0) {
      missing.push({
        service: 'Other services',
        named: false,
        mtd: otherServices.mtd,
        share: none.mtd !== 0 ? (otherServices.mtd / none.mtd) * 100 : 0,
        resources: otherServices.resources,
        byAccount: [...otherServices.byAccount.entries()].map(([accountId, mtd]) => ({ accountId, mtd })).sort((a, b) => b.mtd - a.mtd),
      });
    }
    const covered = valueRows.reduce((s, r) => s + r.mtd, 0) + other.mtd;
    return {
      currency: t.currency,
      total: t.mtd,
      accounts: t.accounts,
      dataThrough: t.dataThrough,
      rows: splitRows,
      coveredPct: t.mtd > 0 ? Math.max(0, Math.min(100, (covered / t.mtd) * 100)) : 0,
      missing,
      noResource: noResource.mtd,
    };
  });
}
