import { renderHook, waitFor } from '@testing-library/react';
import type { SpendWindow } from '@api1/spend-windows';
import { useSpendData } from '@components/optimise-new/spend/useSpendData';
import type { Environment } from '@components/optimise-new/summary/insights';

const windows = jest.fn();
const cloudAccounts = jest.fn();

jest.mock('@api1/home', () => ({
  __esModule: true,
  default: { getCloudAccounts: () => cloudAccounts() },
}));
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: {
    listSpendWindows: (args: unknown) => windows(args),
    listDailySpend: () => Promise.resolve([]),
    listSpendServices: () => Promise.resolve([]),
    listSpendServicesByName: () => Promise.resolve([]),
  },
}));
jest.mock('@api1/spend-anomaly', () => ({
  ...jest.requireActual('@api1/spend-anomaly'),
  listSpendAnomalyMarkers: () => Promise.resolve([]),
}));
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getRecommendationSavingsBreakdown: () => Promise.resolve([]),
    getRecommendationResolutionStatusTotals: () => Promise.resolve({}),
  },
}));

const w = (accountId: string): SpendWindow => ({
  accountId,
  currency: 'USD',
  dataThrough: '2026-11-12',
  mtdSpend: 100,
  mtdCharges: 100,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 90,
  lmFullSpend: 120,
  ytdSpend: 400,
  runRateDaily: 4,
  projectedMonthEnd: 130,
  changeVsSamePeriodPct: 11.1,
});

const tableIds = () =>
  windows.mock.calls
    .map(([args]) => args as { accountIds: string[]; withYtd?: boolean })
    .filter((a) => a.withYtd)
    .map((a) => a.accountIds.join(','));

beforeEach(() => {
  jest.clearAllMocks();
  cloudAccounts.mockResolvedValue([
    { id: 'dev-a', account_name: 'dev-a', cloud_provider: 'GCP', account_env: 'dev' },
    { id: 'dev-b', account_name: 'dev-b', cloud_provider: 'AZURE', account_env: 'dev' },
  ]);
  windows.mockImplementation(({ accountIds }: { accountIds: string[] }) => Promise.resolve(accountIds.map(w)));
});

// The table keeps its year-to-date rows for the scope they were read for, so
// coming back to a scope must never reuse rows another scope replaced.
describe('Spend table scope', () => {
  it('shows every account again after an environment that matches none', async () => {
    const { result, rerender } = renderHook(({ env }: { env: Environment | null }) => useSpendData(null, env, true), {
      initialProps: { env: null as Environment | null },
    });
    await waitFor(() => expect(result.current.tableWindows.data).toHaveLength(2));

    rerender({ env: 'prod' });
    await waitFor(() => expect(result.current.tableWindows).toEqual({ status: 'ok', data: [] }));

    rerender({ env: null });
    await waitFor(() => expect(result.current.tableWindows.data).toHaveLength(2));
  });

  it('reads the table again when a load for another scope was left unfinished', async () => {
    const { result, rerender } = renderHook(({ id }: { id: string | null }) => useSpendData(id, null, true), {
      initialProps: { id: null as string | null },
    });
    await waitFor(() => expect(result.current.tableWindows.data).toHaveLength(2));

    windows.mockImplementation(({ accountIds, withYtd }: { accountIds: string[]; withYtd?: boolean }) =>
      withYtd && accountIds.length === 1 ? new Promise(() => {}) : Promise.resolve(accountIds.map(w))
    );
    rerender({ id: 'dev-a' });
    await waitFor(() => expect(result.current.tableWindows.status).toBe('loading'));

    rerender({ id: null });
    await waitFor(() => expect(result.current.tableWindows.data).toHaveLength(2));
    expect(tableIds()).toEqual(['dev-a,dev-b', 'dev-a', 'dev-a,dev-b']);
  });
});
