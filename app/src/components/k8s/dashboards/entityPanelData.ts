/**
 * Turns a platform-data (`nudgebee`) panel's rows into the series a stat, gauge,
 * time series or bar chart draws — the same PanelData every other datasource
 * hands those renderers, so thresholds, combine and the chart code apply as they
 * are.
 *
 * Which column is which comes from the query the author built:
 * - the value is the first numeric column selected;
 * - the time axis is the time column, when the query buckets it (`date_unit`);
 * - every other text column splits the value into one series per distinct value.
 */
import type { PanelData, PanelSeries } from './usePanelData';
import { findColumn, findTable, type EntityQueryDraft, type EntityTable } from './entityQuery';
import type { PanelCombine } from '@api1/dashboards';

export interface EntityRows {
  /** The query's own column names, in the order the rows hold them. */
  columns: string[];
  rows: string[][];
  truncated?: boolean;
}

export type EntityPanelData = { data: PanelData } | { problem: string };

const PERIODIC: Record<string, string> = { hour: 'hourly', day: 'daily', week: 'weekly', month: 'monthly' };

/** Shows only an UTC date (and the hour, for an hour bucket): buckets are UTC days. */
export function bucketCaption(ms: number, unit: string): string {
  const d = new Date(ms);
  const date = d.toLocaleDateString(undefined, { day: 'numeric', month: 'short', timeZone: 'UTC' });
  if (unit === 'hour') {
    return `${date} ${d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', hour12: false, timeZone: 'UTC' })} UTC`;
  }
  return `${unit === 'week' ? 'Week of ' : ''}${date} UTC`;
}

/**
 * The snapshot rule a table declares: its rows are states as of a period, so its
 * values may never be added across periods.
 */
export function snapshotProblem(table: EntityTable, draft: EntityQueryDraft): string | undefined {
  const snapshot = table.snapshot;
  if (!snapshot) return undefined;
  if (draft.bucket !== snapshot.unit || draft.timeColumn !== snapshot.column) {
    return `This table holds ${PERIODIC[snapshot.unit] || snapshot.unit} levels; it needs a ${snapshot.unit} bucket on ${
      findColumn(table, snapshot.column)?.label || snapshot.column
    }.`;
  }
  return undefined;
}

/** A period's start. Buckets are UTC: a value with no zone ("2026-11-05 00:00:00") is read as UTC, never local. */
function parseUTC(value: string | undefined): number {
  if (!value) return NaN;
  const iso = value.trim().replace(' ', 'T');
  return Date.parse(/[zZ]|[+-]\d\d:?\d\d$/.test(iso) ? iso : `${iso}Z`);
}

export function entityPanelData(result: EntityRows, draft: EntityQueryDraft, panelType: string, combine: PanelCombine): EntityPanelData {
  const table = findTable(draft.table);
  const snapshot = snapshotProblem(table, draft);
  if (snapshot) return { problem: snapshot };

  const index = (name: string) => result.columns.indexOf(name);
  const bucketColumn = draft.bucket && index(draft.timeColumn) >= 0 ? draft.timeColumn : '';
  const valueColumn = result.columns.find((name) => findColumn(table, name)?.type === 'number');
  if (!valueColumn) return { problem: 'Pick a number column (a count or a sum) to show.' };
  const chart = panelType === 'timeseries' || panelType === 'bar';
  if (chart && !bucketColumn) return { problem: 'A chart needs a time bucket on its time column.' };

  const splitColumns = result.columns.filter((name) => name !== bucketColumn && name !== valueColumn && findColumn(table, name)?.type === 'string');
  const vi = index(valueColumn);
  const bi = bucketColumn ? index(bucketColumn) : -1;
  const si = splitColumns.map(index);

  type Point = { split: string; at: number | undefined; value: number | null };
  const points: Point[] = result.rows.map((row) => {
    const raw = row[vi];
    const n = raw === '' || raw === undefined ? NaN : Number(raw);
    const at = bi >= 0 ? parseUTC(row[bi]) : undefined;
    return {
      split: si.map((i) => row[i] || '—').join(' · '),
      at: at !== undefined && Number.isFinite(at) ? at : undefined,
      value: Number.isFinite(n) ? n : null,
    };
  });
  const splits = [...new Set(points.map((p) => p.split))];
  const label = (split: string) => split || table.columns.find((c) => c.name === valueColumn)?.label || valueColumn;
  const truncated = result.truncated ? { truncated: true } : {};

  if (!chart) {
    // One number. With a bucket, the panel's latest period — picked once for the
    // whole panel, so a split with no row in it adds nothing rather than its own
    // older value. Without one, the rows add up.
    let rows = points;
    let caption = '';
    if (bi >= 0) {
      const latest = Math.max(...points.map((p) => p.at ?? -Infinity));
      if (!Number.isFinite(latest)) return { data: { labels: [], series: [], ...truncated } };
      rows = points.filter((p) => p.at === latest);
      caption = bucketCaption(latest, draft.bucket);
    }
    const values = rows.map((p) => p.value).filter((v): v is number => v !== null);
    if (values.length === 0) return { data: { labels: [], series: [], ...truncated } };
    const sum = values.reduce((a, b) => a + b, 0);
    const value = combine === 'avg' ? sum / values.length : sum;
    const series: PanelSeries[] = [{ label: caption || label(''), values: [value] }];
    return { data: { labels: [caption], series, ...truncated } };
  }

  // A chart: one point per bucket, one series per split value. A bucket a series
  // has no row for is a gap, never a zero.
  const axis = [...new Set(points.map((p) => p.at).filter((t): t is number => t !== undefined))].sort((a, b) => a - b);
  const series: PanelSeries[] = splits.map((split) => {
    const byBucket = new Map<number, number | null>();
    for (const p of points) {
      if (p.split !== split || p.at === undefined) continue;
      const prev = byBucket.get(p.at);
      byBucket.set(p.at, p.value === null ? prev ?? null : (prev ?? 0) + p.value);
    }
    return { label: label(split), values: axis.map((t) => (byBucket.has(t) ? byBucket.get(t)! : null)) };
  });
  // Periods are UTC: the axis shows their UTC labels. Raw instants would be
  // drawn in the browser's zone, putting a day at "05:30".
  return { data: { labels: axis.map((t) => bucketCaption(t, draft.bucket)), series, ...truncated } };
}
