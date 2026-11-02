import { queryGraphQL } from '@lib/HttpService';
import apiSpendWindows, {
  daysLeftInMonth,
  formatDataThrough,
  primarySpendWindow,
  samePeriodCaption,
  summarizeSpendByCurrency,
  type SpendWindow,
} from '../index';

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

  it('marks a permission refusal so the caller can say why, not offer a retry', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { errors: [{ message: 'forbidden', extensions: { code: 'FORBIDDEN' } }] } });
    await expect(apiSpendWindows.listSpendWindows({ accountIds: ['a'] })).rejects.toMatchObject({ denied: true });
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { errors: [{ message: 'boom' }] } });
    await expect(apiSpendWindows.listSpendWindows({ accountIds: ['a'] })).rejects.toMatchObject({ denied: false });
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
    expect(samePeriodCaption('2026-03-30')).toBe('vs 1–28 Feb');
    expect(samePeriodCaption('2026-01-15')).toBe('vs 1–15 Dec');
    expect(samePeriodCaption('2024-03-30')).toBe('vs 1–29 Feb');
  });

  it('names the whole month before a complete month', () => {
    expect(samePeriodCaption('2026-03-31')).toBe('vs Feb');
    expect(samePeriodCaption('2026-02-28')).toBe('vs Jan');
  });

  it("reads the final day as a calendar day, whatever the viewer's zone", () => {
    expect(formatDataThrough('2026-10-01')).toBe('1 Oct');
  });
});

describe('listDailySpend', () => {
  beforeEach(() => jest.clearAllMocks());

  it('reads the same spend rows as the windows, scoped to the accounts', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({
      data: { data: { spend_groupings_v2: { rows: [{ spend_date: '2026-10-01T00:00:00Z', currency_type: 'INR', spend_amount: 12 }] } } },
    });
    const rows = await apiSpendWindows.listDailySpend({ accountIds: ['a', 'b'], from: '2026-07-27', to: '2026-10-25' });
    const vars = (queryGraphQL as jest.Mock).mock.calls[0][2];
    expect(vars.where).toEqual({
      account_id: { _in: ['a', 'b'] },
      exclude_aggregate: { _eq: false },
      spend_date: { _between: { _gte: '2026-07-27', _lt: '2026-10-25' } },
    });
    expect(rows).toEqual([{ day: '2026-10-01', currency: 'INR', amount: 12 }]);
  });

  it('treats a full page as a failure rather than a short trend', async () => {
    const limit = 5000;
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { spend_groupings_v2: { rows: new Array(limit).fill({}) } } } });
    await expect(apiSpendWindows.listDailySpend({ accountIds: ['a'], from: 'x', to: 'y' })).rejects.toThrow('Failed to load spend trend');
  });
});

describe('listSpendServices', () => {
  beforeEach(() => jest.clearAllMocks());

  it("asks the server for each account's top 5 movers and top 5 by spend in one read", async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(
      ok([
        {
          account_id: 'a',
          currency_type: 'INR',
          resource_service_name: 'Vertex AI',
          mtd_spend: 12000,
          lm_full_spend: 15100,
          projected_month_end: null,
          share_of_account_pct: 41.5,
          mtd_change: -972702.5,
          mover_rank: 1,
          service_rank: 2,
          data_through: '2026-10-26',
        },
      ])
    );
    const rows = await apiSpendWindows.listSpendServices({ accountIds: ['a', 'b'] });
    const vars = (queryGraphQL as jest.Mock).mock.calls[0][2];
    expect(vars.where).toEqual({
      account_id: { _in: ['a', 'b'] },
      _or: [{ mover_rank: { _lte: 5 } }, { service_rank: { _lte: 5 } }],
    });
    expect(rows).toEqual([
      {
        accountId: 'a',
        currency: 'INR',
        service: 'Vertex AI',
        mtdSpend: 12000,
        lmFullSpend: 15100,
        projectedMonthEnd: null,
        shareOfAccountPct: 41.5,
        change: -972702.5,
        moverRank: 1,
        serviceRank: 2,
        dataThrough: '2026-10-26',
      },
    ]);
  });

  it('keeps a service that did not change unranked as a mover', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(
      ok([{ account_id: 'a', resource_service_name: 'S3', mtd_spend: 5, mtd_change: 0, mover_rank: null, service_rank: 1 }])
    );
    const [row] = await apiSpendWindows.listSpendServices({ accountIds: ['a'] });
    expect(row.moverRank).toBeNull();
    expect(row.serviceRank).toBe(1);
  });

  it('treats a full page as a failure rather than a short list', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue(ok(new Array(10000).fill({})));
    await expect(apiSpendWindows.listSpendServices({ accountIds: ['a'] })).rejects.toThrow('Failed to load services');
  });
});

describe('summarizeSpendByCurrency', () => {
  const w = (overrides: Partial<SpendWindow>): SpendWindow => ({
    accountId: 'a',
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

  it('keeps currencies apart and compares like for like', () => {
    const blocks = summarizeSpendByCurrency(
      [
        w({ accountId: 'a', mtdSpend: 600, lmSamePeriodSpend: 700, lmFullSpend: 900, runRateDaily: 20, projectedMonthEnd: 740 }),
        w({ accountId: 'b', dataThrough: '2026-10-23', mtdSpend: 400, lmSamePeriodSpend: 300, lmFullSpend: 400 }),
        w({ accountId: 'c', currency: 'CAD', mtdSpend: 50, lmFullSpend: 60 }),
      ],
      (id) => id.toUpperCase()
    );
    expect(blocks.map((b) => b.currency)).toEqual(['USD', 'CAD']);
    const usd = blocks[0];
    expect(usd).toMatchObject({
      accountIds: ['a', 'b'],
      accountNames: ['A', 'B'],
      dataThrough: '2026-10-24',
      firstDataThrough: '2026-10-23',
      mtd: 1000,
      lmSamePeriod: 1000,
      lastMonth: 1300,
      projected: 740,
      runRateDaily: 20,
      mtdChange: 0,
    });
    // Only the account with a projection is compared with its own close.
    expect(usd.projectedChange).toBe(-17.8);
  });

  it('drops a currency with nothing this month or last', () => {
    expect(summarizeSpendByCurrency([w({ currency: 'EUR' })], (id) => id)).toEqual([]);
  });
});

describe('daysLeftInMonth', () => {
  it('counts the days after the final day', () => {
    expect(daysLeftInMonth('2026-10-24')).toBe(7);
    expect(daysLeftInMonth('2028-02-28')).toBe(1);
  });
});
