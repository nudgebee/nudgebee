import { queryGraphQL } from '@lib/HttpService';
import apiCloudAccount from '../index';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  gqlStringify: jest.fn((v) => JSON.stringify(v)),
}));

const query = queryGraphQL as jest.Mock;

const cpuItem = (resourceId: string, fraction: number) => ({
  name: 'cpu/utilization',
  resource_id: resourceId,
  values: [fraction],
  timestamps: ['2026-11-17T06:00:00Z'],
});

const ok = (items: ReturnType<typeof cpuItem>[]) => ({ data: { data: { cloud_list_metrics: { items } } } });

beforeEach(() => {
  query.mockReset();
});

// A GCP credential failure made every utilization read fail, but the column just
// showed `-` and the page said nothing — the gateway answers HTTP 200 with an
// `errors` array, and this fetcher only ever read `data.cloud_list_metrics.items`.
// Regression guard for #43824: a refused read must come back as an error the table
// can show, while any series that did arrive is still returned.
describe('live metrics surface a refused read', () => {
  it('returns the gateway error instead of a silent empty map', async () => {
    query.mockResolvedValue({
      data: { errors: [{ message: 'rpc error: code = Unauthenticated desc = Request had invalid authentication credentials.' }] },
    });

    const res = await apiCloudAccount.getLiveMetricsForResources({
      account_id: 'acct',
      service_name: 'Compute Engine',
      resources: [{ resourse_id: 'inst-a', region: 'us-central1' }],
    });

    expect(res.error).toContain('Unauthenticated');
    expect(res.metrics).toEqual({});
  });

  it('reports no error when the read succeeds', async () => {
    query.mockResolvedValue(ok([cpuItem('inst-a', 0.263)]));

    const res = await apiCloudAccount.getLiveMetricsForResources({
      account_id: 'acct',
      service_name: 'Compute Engine',
      resources: [{ resourse_id: 'inst-a', region: 'us-central1' }],
    });

    expect(res.error).toBeUndefined();
    // GCP reports utilization as a 0-1 fraction, scaled to percent for display.
    expect(res.metrics['inst-a'].cpu.value).toBeCloseTo(26.3);
  });

  it('keeps one region series when another region is refused', async () => {
    query.mockResolvedValueOnce({ data: { errors: [{ message: 'code = PermissionDenied' }] } }).mockResolvedValueOnce(ok([cpuItem('inst-b', 0.5)]));

    const res = await apiCloudAccount.getLiveMetricsForResources({
      account_id: 'acct',
      service_name: 'Compute Engine',
      resources: [
        { resourse_id: 'inst-a', region: 'us-central1' },
        { resourse_id: 'inst-b', region: 'us-east1' },
      ],
    });

    expect(res.error).toContain('PermissionDenied');
    expect(res.metrics['inst-b'].cpu.value).toBeCloseTo(50);
  });
});
