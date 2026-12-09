import { parseRecommendationMeta } from '@components/autopilot/taskChanges';
import { formatClockCompact } from '@shared/format/Datetime';

describe('parseRecommendationMeta — replica tasks', () => {
  it('shows the hour a forecast target was forecast for', () => {
    const forecastFor = '2026-10-16T14:00:00Z';
    const [[label, current, target]] = parseRecommendationMeta({ change_to: 6, forecast_for: forecastFor });
    expect(label.text).toBe('Replicas');
    expect(current.text).toBe('current');
    expect(target.text).toBe(`6 (forecast for ${formatClockCompact(forecastFor)})`);
  });

  it('shows a plain target when it was not forecast', () => {
    const [[, , target]] = parseRecommendationMeta({ change_to: 4 });
    expect(target.text).toBe('4');
  });

  it('keeps the volume row unchanged', () => {
    const [[label, , target]] = parseRecommendationMeta({ change_by: '10%' });
    expect(label.text).toBe('Storage size');
    expect(target.text).toBe('+10%');
  });
});

describe('parseRecommendationMeta — vertical rightsizing tasks', () => {
  const recs = (cpu, memory) => [
    { resource: 'cpu', allocated: { request: cpu, limit: null }, recommended: { request: cpu / 2, limit: null } },
    { resource: 'memory', allocated: { request: memory, limit: null }, recommended: { request: memory / 2, limit: null } },
  ];
  const labels = (rows) => rows.map(([label]) => label.text);

  it('lists the changes when the container is named differently from the workload', () => {
    const rows = parseRecommendationMeta({ name: 'payments-api', recommendation: { app: recs(0.1, 268435456) } });
    expect(labels(rows)).toEqual(['Cpu Request', 'Memory Request']);
    expect(rows[0][1].text).toBe('100m');
    expect(rows[0][2].text).toBe('50m');
  });

  it('lists the changes when the container is named like the workload', () => {
    const rows = parseRecommendationMeta({ name: 'invoices', recommendation: { invoices: recs(0.1, 268435456) } });
    expect(labels(rows)).toEqual(['Cpu Request', 'Memory Request']);
  });

  it('labels each row with its container when there are several', () => {
    const rows = parseRecommendationMeta({ name: 'web', recommendation: { app: recs(0.2, 268435456), proxy: recs(0.1, 134217728) } });
    expect(labels(rows)).toEqual(['app · Cpu Request', 'app · Memory Request', 'proxy · Cpu Request', 'proxy · Memory Request']);
  });

  it('ignores entries that are not a container list, and empty items in a list', () => {
    const rows = parseRecommendationMeta({ name: 'web', recommendation: { app: [...recs(0.2, 268435456), null], cpu: { request: 0.1 } } });
    expect(labels(rows)).toEqual(['Cpu Request', 'Memory Request']);
  });
});
