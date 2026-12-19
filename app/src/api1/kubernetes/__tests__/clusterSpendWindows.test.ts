import { queryGraphQL } from '@lib/HttpService';
import apiKubernetes from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), gqlStringify: jest.fn() }));
jest.mock('@api1/mock', () => ({}));
jest.mock('@api1/observability', () => ({}));
jest.mock('@context/DataContext', () => ({ getClusterData: jest.fn() }));
const optimizeSummaryInfographic = jest.fn();
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: { optimizeSummaryInfographic: (accountId: string) => optimizeSummaryInfographic(accountId) },
}));
const listSpendWindows = jest.fn();
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: { listSpendWindows: (args: unknown) => listSpendWindows(args) },
}));

const spendWindow = {
  accountId: 'acct-1',
  currency: 'USD',
  dataThrough: '2026-10-25',
  mtdSpend: 440,
  mtdCharges: 440,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 400,
  lmFullSpend: 495,
  ytdSpend: null,
  runRateDaily: 17,
  projectedMonthEnd: 550,
  changeVsSamePeriodPct: 10,
};

// The cluster cards read their month, last month and projection from
// spend_windows_v2, the same figures as Home's cloud cards and the Summary rail,
// instead of computing windows from the browser's clock.
describe('cluster spend from spend windows', () => {
  beforeEach(() => jest.clearAllMocks());

  it('fills the yearly-saving rollup from the account window', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { recommendation_aggregate: { rows: [{ sum_estimated_savings: 10 }] } } } });
    listSpendWindows.mockResolvedValue([spendWindow]);

    const out = await apiKubernetes.listk8ClustersYearlySaving('acct-1');

    expect(listSpendWindows).toHaveBeenCalledWith({ accountIds: ['acct-1'] });
    expect(out.data).toMatchObject({ mtd_cost: 440, previous_cost: 495, current_month_projected_spend: 550, yearly_recommendation_saving: 120 });
  });

  it('keeps the savings figure when the spend request fails', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { recommendation_aggregate: { rows: [{ sum_estimated_savings: 10 }] } } } });
    listSpendWindows.mockRejectedValue(new Error('spend denied'));

    const out = await apiKubernetes.listk8ClustersYearlySaving('acct-2');

    expect(out.data).toMatchObject({ mtd_cost: null, previous_cost: null, current_month_projected_spend: null, yearly_recommendation_saving: 120 });
  });

  it('tolerates an empty recommendation aggregate instead of throwing', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { recommendation_aggregate: { rows: [] } } } });
    listSpendWindows.mockResolvedValue([spendWindow]);

    const out = await apiKubernetes.listk8ClustersYearlySaving('acct-3');

    expect(out).not.toBeInstanceOf(Error);
    expect(out.data.yearly_recommendation_saving).toBe(0);
    expect(out.data.mtd_cost).toBe(440);
  });

  it('reports a failed spend request on the cluster summary as a Cost section error', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    optimizeSummaryInfographic.mockResolvedValue({ data: {} });
    listSpendWindows.mockRejectedValue(new Error('spend denied'));

    const out: any = await apiKubernetes.getk8ClusterData('acct-4');

    expect(out.errors).toEqual([{ section: 'Cost', message: 'spend denied' }]);
    expect(out.data).toMatchObject({ current_month_spend: null, last_month_spend: null, current_month_projected_spend: null });
  });

  it('shows no month figure before any day of the month is final', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    optimizeSummaryInfographic.mockResolvedValue({ data: {} });
    listSpendWindows.mockResolvedValue([{ ...spendWindow, dataThrough: null, mtdSpend: 0, projectedMonthEnd: null }]);

    const out: any = await apiKubernetes.getk8ClusterData('acct-5');

    expect(out.data).toMatchObject({ current_month_spend: null, last_month_spend: 495, current_month_projected_spend: null, data_through: null });
  });

  it('takes the summary savings and count from the Optimize tab totals', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    listSpendWindows.mockResolvedValue([spendWindow]);
    optimizeSummaryInfographic.mockResolvedValue({
      data: {
        workload_rightsize: { aggregate: { count: 60, sum: { estimated_savings: 80 } } },
        unused_pvc: { aggregate: { count: 2, sum: { estimated_savings: 14.5 } } },
        count_optimize_recommendations: 82,
      },
    });

    const out: any = await apiKubernetes.getk8ClusterData('acct-6');

    expect(optimizeSummaryInfographic).toHaveBeenCalledWith('acct-6');
    expect(out.data).toMatchObject({ recommended_saving: 94.5, yearly_recommendation_saving: 1134, total_recommendations: 82 });
    expect(out.errors).toBeUndefined();
  });

  it('reports a failed recommendations request as a Recommendations section error', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    listSpendWindows.mockResolvedValue([spendWindow]);
    optimizeSummaryInfographic.mockResolvedValue({ data: {}, errors: [{ message: 'recommendation:Read denied' }] });

    const out: any = await apiKubernetes.getk8ClusterData('acct-7');

    expect(out.errors).toEqual([{ section: 'Recommendations', message: 'recommendation:Read denied' }]);
    expect(out.data).toMatchObject({ recommended_saving: 0, yearly_recommendation_saving: 0, total_recommendations: 0, current_month_spend: 440 });
  });
});
