import '@testing-library/jest-dom';
import { cleanup, render, renderHook, screen, waitFor } from '@testing-library/react';
import AccountClusterPane from '@components/optimise-new/summary/AccountClusterPane';
import { useSummaryData } from '@components/optimise-new/summary/useSummaryData';
import type { SpendWindow } from '@api1/spend-windows';

const spendRows = jest.fn();
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: {
    getCloudAccounts: () =>
      Promise.resolve([
        { id: 'aws-a', account_name: 'aws-a', cloud_provider: 'AWS', account_env: 'prod' },
        { id: 'aws-b', account_name: 'aws-b', cloud_provider: 'AWS', account_env: 'prod' },
        { id: 'gcp-inr', account_name: 'gcp-inr', cloud_provider: 'GCP', account_env: 'prod' },
      ]),
  },
}));
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: { listSpendWindows: (args: unknown) => spendRows(args) },
}));
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getOptimisationSummaryRecommendations: () => Promise.resolve({ data: { recommendation: [] } }),
    getK8sRecommendationSummaryByRuleName: () => Promise.resolve([]),
    getK8sRecommendationSummaryByAccount: () => Promise.resolve([]),
    getRecommendationResolutionStatusTotals: () => Promise.resolve({}),
    getK8sRecommendation: () => Promise.resolve({ data: { recommendation: [] } }),
    getK8sRecommendationSafetyGroups: () => Promise.resolve([]),
  },
}));

afterEach(cleanup);

const row = (overrides: Partial<SpendWindow>): SpendWindow => ({
  accountId: 'aws-a',
  currency: 'USD',
  dataThrough: '2026-10-24',
  mtdSpend: 0,
  mtdCharges: 0,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 0,
  lmFullSpend: 0,
  ytdSpend: 0,
  runRateDaily: null,
  projectedMonthEnd: null,
  changeVsSamePeriodPct: null,
  ...overrides,
});

// The rail sums the server's per-account windows within each billing currency.
// The badge compares this month with the same days of last month, not with all
// of last month, which read as a large drop late in every month.
describe('Summary rail from spend windows', () => {
  it('sums each currency and compares like for like', async () => {
    spendRows.mockResolvedValue([
      row({ accountId: 'aws-a', mtdSpend: 600, lmSamePeriodSpend: 700, lmFullSpend: 900, ytdSpend: 6000, projectedMonthEnd: 780 }),
      row({
        accountId: 'aws-b',
        dataThrough: '2026-10-25',
        mtdSpend: 400,
        lmSamePeriodSpend: 300,
        lmFullSpend: 400,
        ytdSpend: 3000,
        projectedMonthEnd: 500,
      }),
      row({
        accountId: 'gcp-inr',
        currency: 'INR',
        dataThrough: '2026-10-23',
        mtdSpend: 2000,
        lmSamePeriodSpend: 2500,
        lmFullSpend: 3000,
        ytdSpend: 20000,
        projectedMonthEnd: 2700,
      }),
    ]);
    const { result } = renderHook(() => useSummaryData());
    await waitFor(() => expect(result.current.costLoading).toBe(false));
    expect(spendRows).toHaveBeenCalledWith(expect.objectContaining({ withYtd: true }));

    const usd = result.current.costByCurrency.find((c) => c.currencySymbol === '$');
    expect(usd).toMatchObject({ mtd: 1000, lastMonth: 1300, projected: 1280, ytd: 9000, dataThrough: '2026-10-25', firstDataThrough: '2026-10-24' });
    expect(usd?.accountNames).toEqual(['aws-a', 'aws-b']);
    // (1000 - 1000) / 1000: flat against the same days, though 23% below all of September.
    expect(usd?.mtdChange).toBe(0);
    // (1280 - 1300) / 1300
    expect(usd?.projectedChange).toBe(-1.5);

    const inr = result.current.costByCurrency.find((c) => c.currencySymbol === '₹');
    expect(inr).toMatchObject({ mtd: 2000, lastMonth: 3000, projected: 2700, mtdChange: -20, dataThrough: '2026-10-23' });
  });

  it('compares the projection with last month for the same accounts only', async () => {
    // aws-b has no final day this month (a lagging billing sync): it has no
    // projection, so its $1,000 last month must not count against aws-a's.
    spendRows.mockResolvedValue([
      row({ accountId: 'aws-a', mtdSpend: 400, lmSamePeriodSpend: 400, lmFullSpend: 500, projectedMonthEnd: 500 }),
      row({ accountId: 'aws-b', dataThrough: null, lmFullSpend: 1000 }),
    ]);
    const { result } = renderHook(() => useSummaryData());
    await waitFor(() => expect(result.current.costLoading).toBe(false));
    expect(result.current.costByCurrency[0]).toMatchObject({ projected: 500, lastMonth: 1500, projectedChange: 0 });
  });

  it('keeps currencies that share a symbol apart', async () => {
    spendRows.mockResolvedValue([row({ accountId: 'aws-a', mtdSpend: 100 }), row({ accountId: 'aws-b', currency: 'CAD', mtdSpend: 40 })]);
    const { result } = renderHook(() => useSummaryData());
    await waitFor(() => expect(result.current.costLoading).toBe(false));
    const blocks = result.current.costByCurrency.map((c) => [c.currency, c.currencySymbol, c.mtd]);
    expect(blocks).toEqual(
      expect.arrayContaining([
        ['USD', '$', 100],
        ['CAD', '$', 40],
      ])
    );
    expect(blocks).toHaveLength(2);
  });

  it('lists an account once per block when it has more than one row in it', async () => {
    spendRows.mockResolvedValue([row({ accountId: 'aws-a', mtdSpend: 10 }), row({ accountId: 'aws-a', currency: '', mtdSpend: 5 })]);
    const { result } = renderHook(() => useSummaryData());
    await waitFor(() => expect(result.current.costLoading).toBe(false));
    expect(result.current.costByCurrency[0]).toMatchObject({ accountNames: ['aws-a'], mtd: 15 });
  });

  it('has no projection or badge for a currency with no final day this month', async () => {
    spendRows.mockResolvedValue([row({ accountId: 'aws-a', dataThrough: null, lmFullSpend: 900, ytdSpend: 9000 })]);
    const { result } = renderHook(() => useSummaryData());
    await waitFor(() => expect(result.current.costLoading).toBe(false));
    expect(result.current.costByCurrency[0]).toMatchObject({ mtd: 0, lastMonth: 900, projected: null, mtdChange: null, projectedChange: null });
  });

  describe('rendering', () => {
    beforeEach(() => jest.useFakeTimers().setSystemTime(new Date(Date.UTC(2026, 9, 26, 12))));
    afterEach(() => jest.useRealTimers());

    it('labels the badge with the days it compares', () => {
      render(
        <AccountClusterPane
          accounts={[]}
          costLoading={false}
          costByCurrency={[
            {
              currency: 'USD',
              currencySymbol: '$',
              accountNames: ['aws-a'],
              dataThrough: '2026-10-24',
              firstDataThrough: '2026-10-24',
              mtd: 6512,
              lastMonth: 9104,
              projected: 8318,
              ytd: 70800,
              mtdChange: -10.6,
              projectedChange: -8.6,
            },
          ]}
        />
      );
      expect(screen.getByText('Month to date')).toBeInTheDocument();
      expect(screen.getByText('vs 1–24 Sep')).toBeInTheDocument();
      expect(screen.getByText('Last month')).toBeInTheDocument();
      expect(screen.getByText('September, closed')).toBeInTheDocument();
      expect(screen.getByText("vs September's close")).toBeInTheDocument();
      expect(screen.getByText('through 24 Oct')).toBeInTheDocument();
      expect(screen.queryByText('Prev. Month')).not.toBeInTheDocument();
    });

    it('names no single day when the accounts end on different days', () => {
      render(
        <AccountClusterPane
          accounts={[]}
          costLoading={false}
          costByCurrency={[
            {
              currency: 'USD',
              currencySymbol: '$',
              accountNames: ['aws-a', 'aws-b'],
              dataThrough: '2026-10-24',
              firstDataThrough: '2026-10-20',
              mtd: 6512,
              lastMonth: 9104,
              projected: 8318,
              ytd: 70800,
              mtdChange: -10.6,
              projectedChange: -8.6,
            },
          ]}
        />
      );
      expect(screen.getByText('vs the same days of Sep')).toBeInTheDocument();
      expect(screen.getByText('through 20 Oct–24 Oct')).toBeInTheDocument();
    });

    it('says the month has no data yet instead of $0', () => {
      render(
        <AccountClusterPane
          accounts={[]}
          costLoading={false}
          costByCurrency={[
            {
              currency: 'USD',
              currencySymbol: '$',
              accountNames: ['aws-a'],
              dataThrough: null,
              firstDataThrough: null,
              mtd: 0,
              lastMonth: 9104,
              projected: null,
              ytd: 70800,
              mtdChange: null,
              projectedChange: null,
            },
          ]}
        />
      );
      expect(screen.getByText('No October data yet')).toBeInTheDocument();
      expect(screen.getByText('needs one complete day')).toBeInTheDocument();
      expect(screen.queryByText('$0')).not.toBeInTheDocument();
    });
  });
});
