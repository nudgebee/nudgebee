import '@testing-library/jest-dom';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import SpendView, { formatMoney } from '@components/optimise-new/spend/SpendView';
import { buildAccountRows, buildSavingsSummary, dailySeries, topMovers, type SavingsRow } from '@components/optimise-new/spend/spendModel';
import { GraphQLReadError } from '@lib/accessDenied';
import type { SpendMover, SpendWindow } from '@api1/spend-windows';

const push = jest.fn();
jest.mock('next/router', () => ({ useRouter: () => ({ push, query: {}, pathname: '/optimise' }) }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { TimeSeries: () => <div data-testid='trend-chart' /> } }));

const windows = jest.fn();
const daily = jest.fn();
const movers = jest.fn();
const savings = jest.fn();
const totals = jest.fn();
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: {
    getCloudAccounts: () =>
      Promise.resolve([
        { id: 'aws-a', account_name: 'aws-a', cloud_provider: 'AWS', account_env: 'prod' },
        { id: 'k8s-b', account_name: 'k8s-b', cloud_provider: 'K8S', account_env: 'prod' },
      ]),
  },
}));
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: {
    listSpendWindows: (args: unknown) => windows(args),
    listDailySpend: (args: unknown) => daily(args),
    listSpendMovers: (args: unknown) => movers(args),
  },
}));
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getRecommendationSavingsBreakdown: (args: unknown) => savings(args),
    getRecommendationResolutionStatusTotals: (args: unknown) => totals(args),
  },
}));

const w = (overrides: Partial<SpendWindow>): SpendWindow => ({
  accountId: 'aws-a',
  currency: 'USD',
  dataThrough: '2026-10-24',
  mtdSpend: 0,
  mtdCharges: 0,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 0,
  lmFullSpend: 0,
  ytdSpend: null,
  runRateDaily: null,
  projectedMonthEnd: null,
  changeVsSamePeriodPct: null,
  ...overrides,
});

const m = (overrides: Partial<SpendMover>): SpendMover => ({
  accountId: 'aws-a',
  currency: 'USD',
  service: 'AmazonEC2',
  change: 0,
  dataThrough: '2026-10-24',
  ...overrides,
});

const s = (overrides: Partial<SavingsRow>): SavingsRow => ({
  account_id: 'aws-a',
  safety_band: null,
  category: 'RightSizing',
  severity: 'High',
  count: 1,
  sum_estimated_savings: 0,
  ...overrides,
});

afterEach(cleanup);
beforeEach(() => {
  jest.clearAllMocks();
  windows.mockResolvedValue([
    w({ mtdSpend: 6512, lmSamePeriodSpend: 7284, lmFullSpend: 9104, runRateDaily: 258, projectedMonthEnd: 8318, changeVsSamePeriodPct: -10.6 }),
  ]);
  daily.mockResolvedValue([]);
  movers.mockResolvedValue([m({ service: 'AmazonEC2', change: -612 }), m({ accountId: 'k8s-b', service: 'Untagged', change: 96 })]);
  savings.mockResolvedValue([
    s({ safety_band: 'safe', count: 3, sum_estimated_savings: 120, severity: 'Critical' }),
    s({ safety_band: 'review', count: 2, sum_estimated_savings: 80, account_id: 'k8s-b' }),
  ]);
  totals.mockResolvedValue({ Success: { count: 6, savings: 40 }, InProgress: { count: 1, savings: 0 } });
});

describe('Spend tab model', () => {
  it('splits savings into safe, needs review and not assessed', () => {
    const summary = buildSavingsSummary([
      s({ safety_band: 'safe', sum_estimated_savings: 60, count: 2 }),
      s({ safety_band: 'risky', sum_estimated_savings: 20, category: 'InfraUpgrade' }),
      s({ safety_band: 'review', sum_estimated_savings: 10 }),
      s({ safety_band: null, sum_estimated_savings: 10, category: 'K8sSpotRecommendation' }),
    ]);
    expect(summary).toMatchObject({ open: 100, safe: { count: 2, dollars: 60 }, review: { count: 2, dollars: 30 }, notAssessedPct: 10 });
    expect(summary.byCategory.map((c) => c.category)).toEqual(['RightSizing', 'InfraUpgrade', 'K8sSpotRecommendation']);
  });

  it('lists every scoped account by open savings and counts its critical findings', () => {
    const rows = buildAccountRows(
      ['aws-a', 'k8s-b', 'idle'],
      { 'aws-a': { account_name: 'aws-a', cloud_provider: 'AWS' }, 'k8s-b': { account_name: 'k8s-b', cloud_provider: 'K8S' } },
      [w({ accountId: 'aws-a', mtdSpend: 10 })],
      [s({ account_id: 'k8s-b', sum_estimated_savings: 50, severity: 'Critical', count: 4 }), s({ account_id: 'aws-a', sum_estimated_savings: 5 })]
    );
    expect(rows.map((r) => r.accountId)).toEqual(['k8s-b', 'aws-a', 'idle']);
    expect(rows[0]).toMatchObject({ openSavings: 50, critical: 4, spend: null });
    expect(rows[1].spend?.mtdSpend).toBe(10);
  });

  it('draws one value per day, ending on the final day', () => {
    const series = dailySeries(
      [
        { day: '2026-10-24', currency: 'USD', amount: 5 },
        { day: '2026-10-25', currency: 'USD', amount: 9 },
        { day: '2026-10-24', currency: 'INR', amount: 99 },
      ],
      'USD',
      '2026-10-24',
      3
    );
    expect(series).toEqual({ labels: ['2026-10-22', '2026-10-23', '2026-10-24'], values: [0, 0, 5] });
  });

  it('ranks movers within a currency by the size of the change, either way', () => {
    const rows = [
      m({ service: 'Up', change: 120 }),
      m({ service: 'Down', change: -240 }),
      m({ accountId: 'aws-c', service: 'Down', change: -240 }),
      m({ service: 'Other currency', currency: 'INR', change: -9000 }),
      m({ service: 'Flat', change: 0 }),
      m({ service: 'No currency', currency: '', change: 50 }),
    ];
    expect(topMovers(rows, 'USD', 3).map((r) => [r.service, r.accountId])).toEqual([
      ['Down', 'aws-a'],
      ['Down', 'aws-c'],
      ['Up', 'aws-a'],
    ]);
    expect(topMovers(rows, 'USD').map((r) => r.service)).toEqual(['Down', 'Down', 'Up', 'No currency']);
    expect(topMovers(rows, 'INR').map((r) => r.service)).toEqual(['Other currency']);
  });

  it('formats large amounts in thousands', () => {
    expect(formatMoney(6512, '$')).toBe('$6,512');
    expect(formatMoney(4056700, '₹')).toBe('₹4,056.7k');
    expect(formatMoney(-612, '$')).toBe('-$612');
  });
});

describe('Spend tab', () => {
  it('shows each band from its own request, with links that reproduce the tiles', async () => {
    render(<SpendView />);
    const spendBand = await screen.findByText('Spend this month').then(() => within(document.getElementById('spend-band') as HTMLElement));
    expect(await spendBand.findByText('$6,512')).toBeInTheDocument();
    expect(spendBand.getByText('$8,318')).toBeInTheDocument();
    expect(spendBand.getByText(/at \$258\/day for the 7 days left/)).toBeInTheDocument();
    expect(screen.getByText('Data through 24 Oct (UTC) · the newest billing day is left out until it is final')).toBeInTheDocument();
    expect((await screen.findByText('View in Cost →')).closest('a')).toHaveAttribute(
      'href',
      '/optimise?severity=Critical&severity=High&severity=Medium&severity=Low&severity=Info#cost'
    );
    expect(await screen.findByText('6')).toBeInTheDocument();
    // Spend is scoped to the explicit account list, so its scans stay on the account index.
    expect(windows).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'] });
    expect(daily.mock.calls[0][0].accountIds).toEqual(['aws-a', 'k8s-b']);
    // Savings and results read every account, as the Cost and Resolutions tabs do.
    expect(savings.mock.calls[0][0].accountId).toBeUndefined();
    expect(totals).toHaveBeenCalledWith({ accountId: undefined });
  });

  it("lists the biggest changes with their account, and a cluster's spend as node cost", async () => {
    render(<SpendView />);
    const panel = await screen
      .findByText('Biggest changes vs 1–24 Sep')
      .then(() => within(document.getElementById('spend-movers-USD') as HTMLElement));
    expect(await panel.findByText('AmazonEC2')).toBeInTheDocument();
    expect(panel.getByText('-$612')).toBeInTheDocument();
    expect(panel.getByText('Node cost')).toBeInTheDocument();
    expect(panel.getByText('+$96')).toBeInTheDocument();
    expect(panel.queryByText('Untagged')).toBeNull();
    expect(movers).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'] });
  });

  it('fails the biggest changes on their own, keeping the tiles', async () => {
    movers.mockRejectedValue(new GraphQLReadError('boom', false));
    render(<SpendView />);
    expect(await screen.findByText("Couldn't load the biggest changes.")).toBeInTheDocument();
    expect(within(document.getElementById('spend-band') as HTMLElement).getByText('$6,512')).toBeInTheDocument();
  });

  it('says why spend is empty for a role without the Spend permission, and still shows savings', async () => {
    windows.mockRejectedValue(new GraphQLReadError('forbidden', true));
    daily.mockRejectedValue(new GraphQLReadError('forbidden', true));
    render(<SpendView />);
    expect(await screen.findByText(/Spend needs the Spend permission/)).toBeInTheDocument();
    expect(screen.queryByText('Retry')).toBeNull();
    expect(await screen.findByText('Safe to apply now')).toBeInTheDocument();
  });

  it('offers a retry when a band fails, never $0', async () => {
    savings.mockRejectedValue(new GraphQLReadError('boom', false));
    render(<SpendView />);
    expect(await screen.findByText("Couldn't load savings.")).toBeInTheDocument();
    expect(within(document.getElementById('spend-savings-band') as HTMLElement).queryByText('Open savings')).toBeNull();
  });

  it('says there is no billing data rather than showing zeros', async () => {
    windows.mockResolvedValue([]);
    render(<SpendView />);
    expect(await screen.findByText('No billing data yet')).toBeInTheDocument();
  });

  it('shows the first days of a month as no data yet, not $0 and -100%', async () => {
    windows.mockResolvedValue([w({ dataThrough: null, lmFullSpend: 8071 })]);
    render(<SpendView />);
    expect(await screen.findByText(/No \w+ data yet/)).toBeInTheDocument();
    expect(screen.getByText('needs one complete day')).toBeInTheDocument();
    await waitFor(() => expect(within(document.getElementById('spend-band') as HTMLElement).getByText('$8,071')).toBeInTheDocument());
  });

  it('says the filters match no account instead of asking to set up billing', async () => {
    render(<SpendView />);
    await screen.findByText('Spend this month');
    screen.getByText('Non-production').click();
    expect(await screen.findByText('No accounts match these filters')).toBeInTheDocument();
    expect(screen.queryByText('No billing data yet')).toBeNull();
  });
});
