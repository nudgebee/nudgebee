import { queryGraphQL } from '@lib/HttpService';
import apiSpendWindows, { formatDataThrough, primarySpendWindow, samePeriodCaption, type SpendWindow } from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn() }));

const ok = (rows: unknown[]) => ({ data: { data: { spend_windows_v2: { rows } } } });

describe('listSpendWindows', () => {
  beforeEach(() => jest.clearAllMocks());

  it('asks for year to date only when the caller shows it', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(ok([]));
    await apiSpendWindows.listSpendWindows({ accountIds: ['a', 'b'] });
    await apiSpendWindows.listSpendWindows({ accountIds: ['a', 'b'], withYtd: true });
    const [first, second] = (queryGraphQL as jest.Mock).mock.calls;
    expect(first[2].columns).not.toContain('ytd_spend');
    expect(second[2].columns).toContain('ytd_spend');
    expect(second[2].where).toEqual({ account_id: { _in: ['a', 'b'] } });
    // The biggest-mover columns cost a heap scan; nothing here reads them.
    expect(second[2].columns).not.toContain('top_mover_service');
  });

  it('filters one service at the service grain, which has no year to date', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(ok([]));
    await apiSpendWindows.listSpendWindows({ accountIds: ['a'], serviceName: 'AmazonEC2', withYtd: true });
    const vars = (queryGraphQL as jest.Mock).mock.calls[0][2];
    expect(vars.where).toEqual({ account_id: { _eq: 'a' }, resource_service_name: { _eq: 'AmazonEC2' } });
    expect(vars.columns).toContain('resource_service_name');
    expect(vars.columns).not.toContain('ytd_spend');
  });

  it('throws on a GraphQL error so a failed load never reads as $0', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { errors: [{ message: 'permission denied' }] } });
    await expect(apiSpendWindows.listSpendWindows({ accountIds: ['a'] })).rejects.toThrow('permission denied');
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: {} });
    await expect(apiSpendWindows.listSpendWindows({ accountIds: ['a'] })).rejects.toThrow('Failed to load spend');
  });

  it('maps rows and keeps a missing projection as null, not 0', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(
      ok([
        {
          account_id: 'a',
          currency_type: 'USD',
          data_through: null,
          mtd_spend: 0,
          lm_full_spend: 90,
          projected_month_end: null,
          run_rate_daily: null,
        },
      ])
    );
    const [w] = await apiSpendWindows.listSpendWindows({ accountIds: ['a'] });
    expect(w).toMatchObject({
      accountId: 'a',
      currency: 'USD',
      dataThrough: null,
      mtdSpend: 0,
      lmFullSpend: 90,
      projectedMonthEnd: null,
      runRateDaily: null,
    });
  });

  it('sends no request for no accounts', async () => {
    expect(await apiSpendWindows.listSpendWindows({ accountIds: [] })).toEqual([]);
    expect(queryGraphQL).not.toHaveBeenCalled();
  });
});

describe('primarySpendWindow', () => {
  const w = (currency: string, mtdSpend: number, lmFullSpend = 0) => ({ currency, mtdSpend, lmFullSpend } as SpendWindow);

  it('picks the currency the account spends most in', () => {
    expect(primarySpendWindow([w('USD', 10), w('INR', 900)])?.currency).toBe('INR');
    expect(primarySpendWindow([w('USD', 0, 500), w('INR', 100)])?.currency).toBe('USD');
  });

  it('breaks a tie alphabetically and returns null for no rows', () => {
    expect(primarySpendWindow([w('USD', 5), w('EUR', 5)])?.currency).toBe('EUR');
    expect(primarySpendWindow([])).toBeNull();
  });
});

describe('captions', () => {
  it('names no single day when the accounts end on different days', () => {
    expect(samePeriodCaption('2026-10-24', '2026-10-20')).toBe('vs the same days of Sep');
  });

  it('names the same days of last month, clamped to its length', () => {
    expect(samePeriodCaption('2026-10-24')).toBe('vs 1–24 Sep');
    expect(samePeriodCaption('2026-03-31')).toBe('vs 1–28 Feb');
    expect(samePeriodCaption('2026-01-15')).toBe('vs 1–15 Dec');
    expect(samePeriodCaption('2024-03-31')).toBe('vs 1–29 Feb');
  });

  it("reads the final day as a calendar day, whatever the viewer's zone", () => {
    expect(formatDataThrough('2026-10-01')).toBe('1 Oct');
  });
});
