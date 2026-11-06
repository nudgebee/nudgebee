import { entityPanelData } from '../entityPanelData';
import { buildEntityQuery, defaultDraft, draftFromQuery, ENTITY_TABLES, MAX_ENTITY_LIMIT, type EntityQueryDraft } from '../entityQuery';
import type { PanelData } from '../usePanelData';

const draft = (over: Partial<EntityQueryDraft> = {}): EntityQueryDraft => ({
  ...defaultDraft('event_groupings_v2'),
  columns: ['priority', 'event_count'],
  timeColumn: 'starts_at',
  bucket: 'day',
  ...over,
});

const day = (d: number) => `2026-11-0${d}T00:00:00Z`;
const rows = (cells: [string, string, string][]) => ({ columns: ['starts_at', 'priority', 'event_count'], rows: cells.map((c) => [...c]) });

function data(result: ReturnType<typeof entityPanelData>): PanelData {
  if ('problem' in result) throw new Error(result.problem);
  return result.data;
}

describe('entityPanelData — charts', () => {
  it('one series per split value, periods in order, a missing period a gap and never a zero', () => {
    const out = data(
      entityPanelData(
        // Newest first, as a bucketed query is ordered.
        rows([
          [day(3), 'P0', '2'],
          [day(3), 'P1', '5'],
          [day(1), 'P0', '4'],
          [day(2), 'P1', '1'],
        ]),
        draft(),
        'timeseries',
        'sum'
      )
    );
    // Dates in the viewer's locale order ("Nov 1" or "1 Nov"), always marked UTC.
    expect(out.labels).toHaveLength(3);
    out.labels.forEach((label, i) => expect(label).toMatch(new RegExp(`^(Nov ${i + 1}|${i + 1} Nov) UTC$`)));
    expect(out.timestamps).toBeUndefined(); // a day is drawn by its UTC date, not as an instant in the browser's zone
    expect(out.series.map((s) => [s.label, s.values])).toEqual([
      ['P0', [4, null, 2]],
      ['P1', [null, 1, 5]],
    ]);
    expect(out.labels[0]).toMatch(/UTC$/);
  });

  it('a chart without a bucket says what it needs', () => {
    const out = entityPanelData(rows([[day(1), 'P0', '1']]), draft({ bucket: '' }), 'timeseries', 'sum');
    expect(out).toEqual({ problem: 'A chart needs a time bucket on its time column.' });
  });

  it('a query with no number column says what it needs', () => {
    const out = entityPanelData({ columns: ['starts_at', 'priority'], rows: [[day(1), 'P0']] }, draft({ columns: ['priority'] }), 'bar', 'sum');
    expect(out).toEqual({ problem: 'Pick a number column (a count or a sum) to show.' });
  });

  it('reads a period with no zone as UTC', () => {
    const out = data(
      entityPanelData({ columns: ['starts_at', 'priority', 'event_count'], rows: [['2026-11-05 00:00:00', 'P0', '1']] }, draft(), 'stat', 'sum')
    );
    expect(out.labels[0]).toMatch(/^(Nov 5|5 Nov) UTC$/);
  });

  it('carries the row limit through, so the panel can say it shows part of the data', () => {
    expect(data(entityPanelData({ ...rows([[day(1), 'P0', '1']]), truncated: true }, draft(), 'timeseries', 'sum')).truncated).toBe(true);
  });
});

describe('entityPanelData — stat', () => {
  it('with a bucket, the latest period picked once for the panel: a split absent from it adds nothing', () => {
    const out = data(
      entityPanelData(
        rows([
          [day(3), 'P0', '2'],
          [day(2), 'P0', '7'],
          [day(2), 'P1', '9'], // P1 cleared on day 3: its older value must not count
        ]),
        draft(),
        'stat',
        'sum'
      )
    );
    expect(out.series).toHaveLength(1);
    expect(out.series[0].values).toEqual([2]);
    expect(out.series[0].label).toMatch(/UTC$/);
  });

  it('without a bucket, the rows add up (or average, as the panel combines)', () => {
    const noBucket = {
      columns: ['priority', 'event_count'],
      rows: [
        ['P0', '2'],
        ['P1', '6'],
      ],
    };
    expect(data(entityPanelData(noBucket, draft({ bucket: '' }), 'stat', 'sum')).series[0].values).toEqual([8]);
    expect(data(entityPanelData(noBucket, draft({ bucket: '' }), 'gauge', 'avg')).series[0].values).toEqual([4]);
  });

  it('no rows is no number, not zero', () => {
    expect(data(entityPanelData(rows([]), draft(), 'stat', 'sum')).series).toEqual([]);
  });
});

describe('snapshot tables (levels per period)', () => {
  const levels = ENTITY_TABLES.find((t) => t.value === 'event_groupings_v2')!;
  beforeAll(() => {
    levels.snapshot = { column: 'starts_at', unit: 'day' };
  });
  afterAll(() => {
    delete levels.snapshot;
  });

  it('a stat without the bucket is refused rather than adding the days up', () => {
    const out = entityPanelData({ columns: ['priority', 'event_count'], rows: [['P0', '2']] }, draft({ bucket: '' }), 'stat', 'sum');
    expect(out).toEqual({ problem: expect.stringMatching(/holds daily levels; it needs a day bucket/) });
  });

  it('a coarser bucket is refused: a week would add up seven daily levels', () => {
    const out = entityPanelData(rows([[day(1), 'P0', '2']]), draft({ bucket: 'week' }), 'timeseries', 'sum');
    expect(out).toEqual({ problem: expect.stringMatching(/needs a day bucket/) });
  });

  it('a new panel on it starts bucketed by its own period', () => {
    expect(defaultDraft('event_groupings_v2')).toMatchObject({ bucket: 'day', timeColumn: 'starts_at' });
  });
});

describe('the stored query keeps its bucket', () => {
  it('builds a date_unit column, newest first at the row limit, and reopens with the same bucket', () => {
    const query = buildEntityQuery(draft({ bucket: 'week', sortColumn: 'event_count' }));
    expect(query.columns[0]).toEqual({ name: 'starts_at', expr: 'date_unit', args: ['week'] });
    expect(query.order_by).toEqual([{ column: 'starts_at', order: 'desc' }]);
    expect(query.limit).toBe(MAX_ENTITY_LIMIT);

    const reopened = draftFromQuery(query, '');
    expect(reopened).toMatchObject({ bucket: 'week', timeColumn: 'starts_at', columns: ['starts_at', 'priority', 'event_count'] });
    expect(buildEntityQuery(reopened)).toEqual(query);
  });

  it('a query without a bucket is unchanged', () => {
    const query = buildEntityQuery(draft({ bucket: '' }));
    expect(query.columns).toEqual([{ name: 'priority' }, { name: 'event_count' }]);
    expect(draftFromQuery(query).bucket).toBe('');
  });
});
