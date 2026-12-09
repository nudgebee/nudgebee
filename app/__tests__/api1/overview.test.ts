import apiOverview from '@api1/overview';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  gqlStringify: jest.requireActual('@lib/HttpService').gqlStringify,
}));

const mockQuery = queryGraphQL as jest.Mock;

// Spend comes from spend_windows_v2 (operation SpendWindows); everything else
// from the CloudAccountsOverview rollup. Route each to its own fixture.
const respond = (overview: Record<string, unknown>, spendRows: unknown[] = []) =>
  mockQuery.mockImplementation((_query: string, operationName: string) =>
    Promise.resolve(operationName === 'SpendWindows' ? { data: { data: { spend_windows_v2: { rows: spendRows } } } } : { data: { data: overview } })
  );

const spendRow = (overrides: Record<string, unknown>) => ({
  account_id: 'a1',
  currency_type: 'USD',
  data_through: '2026-10-25',
  mtd_spend: 0,
  mtd_charges: 0,
  mtd_adjustments: 0,
  mtd_credits: 0,
  lm_same_period_spend: 0,
  lm_full_spend: 0,
  ytd_spend: 0,
  run_rate_daily: null,
  projected_month_end: null,
  change_vs_same_period_pct: null,
  ...overrides,
});

// These two rollups are what makes the Account Overview page one request per
// provider family rather than one per account, so the row -> summary folding is
// the part worth pinning: the query engine returns one row per (account_id,
// currency) / (account_id, severity) pair, not one row per account.
describe('apiOverview.listCloudAccountSummaries', () => {
  beforeEach(() => mockQuery.mockReset());

  it('makes no request and returns nothing for an empty account list', async () => {
    await expect(apiOverview.listCloudAccountSummaries([])).resolves.toEqual({});
    expect(mockQuery).not.toHaveBeenCalled();
  });

  it('folds grouped rows onto their account and zero-fills accounts with no data', async () => {
    respond(
      {
        recommendations: { rows: [{ account_id: 'a1', count: 4, sum_estimated_savings: 30 }] },
        resources: { rows: [{ account_id: 'a1', count: 12 }] },
        alerts: { rows: [{ account_id: 'a1', event_count: 3 }] },
      },
      [spendRow({ mtd_spend: 100, lm_full_spend: 240, ytd_spend: 900, projected_month_end: 124 })]
    );

    const summaries = await apiOverview.listCloudAccountSummaries(['a1', 'a2']);

    expect(summaries.a1).toEqual({
      accountId: 'a1',
      currency: 'USD',
      dataThrough: '2026-10-25',
      mtdSpend: 100,
      lastMonthSpend: 240,
      ytdSpend: 900,
      projectedMonthEnd: 124,
      resourceCount: 12,
      recommendationCount: 4,
      estimatedSavings: 30,
      alertCount: 3,
    });
    // a2 is connected but has no spend/recommendations yet — it still needs a
    // summary so the page renders a card rather than dropping the account.
    expect(summaries.a2).toMatchObject({ accountId: 'a2', mtdSpend: 0, resourceCount: 0, alertCount: 0 });
  });

  // A card shows one currency; adding USD and EUR into one figure was wrong.
  it('shows the currency an account spends most in, without adding currencies together', async () => {
    respond({}, [spendRow({ mtd_spend: 100 }), spendRow({ currency_type: 'EUR', mtd_spend: 25 })]);

    const summaries = await apiOverview.listCloudAccountSummaries(['a1']);
    expect(summaries.a1).toMatchObject({ currency: 'USD', mtdSpend: 100 });
  });

  it('ignores rows for accounts that were not asked for', async () => {
    respond({ resources: { rows: [{ account_id: 'other', count: 99 }] } }, [spendRow({ account_id: 'other', mtd_spend: 5 })]);

    const summaries = await apiOverview.listCloudAccountSummaries(['a1']);
    expect(Object.keys(summaries)).toEqual(['a1']);
    expect(summaries.a1.resourceCount).toBe(0);
  });
});

describe('apiOverview.listVmAccountSummaries', () => {
  beforeEach(() => mockQuery.mockReset());

  it('keys vulnerability counts by severity and totals them', async () => {
    mockQuery.mockResolvedValue({
      data: {
        data: {
          resources: { rows: [{ account_id: 'v1', count: 7 }] },
          vulnerabilities: {
            rows: [
              { account_id: 'v1', severity: 'Critical', count: 2 },
              { account_id: 'v1', severity: 'High', count: 5 },
              { account_id: 'v1', severity: null, count: 1 },
            ],
          },
        },
      },
    });

    const summaries = await apiOverview.listVmAccountSummaries(['v1']);
    expect(summaries.v1).toEqual({
      accountId: 'v1',
      vmCount: 7,
      severities: { Critical: 2, High: 5, Unknown: 1 },
      vulnerabilityCount: 8,
    });
  });

  it('makes no request for an empty account list', async () => {
    await expect(apiOverview.listVmAccountSummaries([])).resolves.toEqual({});
    expect(mockQuery).not.toHaveBeenCalled();
  });
});
