import QueryMetricsCard from '../QueryMetricsCard';

jest.mock('@components/k8s/details/QueryMetrics', () => () => null);
jest.mock('@assets', () => ({ MetricsInvestigateIcon: () => null }));

const results = [{ query_key: 'Memory used (%)', payload: [{ metric: { host: 'web-01' }, timestamps: [1, 2, 3], values: [13.4, 60, 95.9] }] }];
const evidence = (extra = {}) => ({
  type: 'json',
  data: JSON.stringify({ data: { results } }),
  additional_info: { title: 'Host metrics', actual_action_name: 'metrics' },
  ...extra,
});
const event = { id: 'ev-1', cloud_account_id: 'acc', starts_at: '2026-11-15T19:23:42' };

describe('QueryMetricsCard', () => {
  it('keeps one id per evidence across rebuilds of the card list', () => {
    // The page builds its cards more than once and keeps the first card per id: a new id on
    // each build showed the same evidence twice.
    const first = new QueryMetricsCard('', evidence(), event, 3);
    const second = new QueryMetricsCard('', evidence(), event, 3);
    expect(first.id).toBe(second.id);
    expect(new QueryMetricsCard('', evidence(), event, 4).id).not.toBe(first.id);
    // The same position on another event is another card.
    expect(new QueryMetricsCard('', evidence(), { ...event, id: 'ev-2' }, 3).id).not.toBe(first.id);
  });

  it('shows the highlights the action wrote, from an array or from its JSON text', async () => {
    const written = [{ message: 'Memory used: 13.4% at 19:06 UTC, peak 95.9% at 19:23 UTC', severity: 'Info' }];
    for (const insight of [written, JSON.stringify(written)]) {
      const card = new QueryMetricsCard('', evidence({ insight }), event, 0);
      expect(await card.canRenderContent()).toBe(true);
      expect(card.getHighLightsData()).toEqual(written);
    }
  });

  it('summarises the series itself when the action wrote no highlights', async () => {
    const card = new QueryMetricsCard('', evidence(), event, 0);
    expect(await card.canRenderContent()).toBe(true);
    const messages = card.getHighLightsData().map((h) => h.message);
    expect(messages).toHaveLength(1);
    expect(messages[0]).toMatch(/^Memory used \(%\): peak 95\.9/);
  });
});
