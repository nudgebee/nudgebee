import '@testing-library/jest-dom';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import SpendView, { formatMoney } from '@components/optimise-new/spend/SpendView';
import {
  accountsWithAnomaly,
  anomaliesByAccount,
  anomalyHref,
  buildAccountRows,
  buildSavingsSummary,
  buildTableBlocks,
  dailySeries,
  flaggedOutsideTop,
  formatChangePct,
  matchesSearch,
  sortTableRows,
  topMovers,
  topSpend,
  type AccountRow,
  type SavingsRow,
} from '@components/optimise-new/spend/spendModel';
import { GraphQLReadError } from '@lib/accessDenied';
import type { SpendService, SpendWindow } from '@api1/spend-windows';
import type { SpendAnomalyMarker } from '@api1/spend-anomaly';

const push = jest.fn();
const replace = jest.fn(() => Promise.resolve(true));
jest.mock('next/router', () => ({ useRouter: () => ({ push, replace, query: {}, pathname: '/optimise' }) }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { TimeSeries: () => <div data-testid='trend-chart' /> } }));

const windows = jest.fn();
const daily = jest.fn();
const services = jest.fn();
const savings = jest.fn();
const totals = jest.fn();
const markers = jest.fn();
const servicesByName = jest.fn();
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
    listSpendServices: (args: unknown) => services(args),
    listSpendServicesByName: (args: unknown) => servicesByName(args),
  },
}));
jest.mock('@api1/spend-anomaly', () => ({
  ...jest.requireActual('@api1/spend-anomaly'),
  listSpendAnomalyMarkers: (args: unknown) => markers(args),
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

const m = (overrides: Partial<SpendService>): SpendService => ({
  accountId: 'aws-a',
  currency: 'USD',
  service: 'AmazonEC2',
  mtdSpend: 0,
  lmFullSpend: 0,
  projectedMonthEnd: null,
  shareOfAccountPct: null,
  change: 0,
  moverRank: 1,
  serviceRank: 1,
  dataThrough: '2026-10-24',
  ...overrides,
});

const a = (overrides: Partial<SpendAnomalyMarker>): SpendAnomalyMarker => ({
  id: 'an-1',
  accountId: 'aws-a',
  scope: 'service',
  name: 'AmazonEC2',
  marker: 'anomaly',
  startDate: '2026-09-14',
  acceptedAt: null,
  acceptReason: null,
  eventId: 'ev-1',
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
  services.mockResolvedValue([
    m({ service: 'AmazonEC2', mtdSpend: 5000, shareOfAccountPct: 70, change: -612, moverRank: 1, serviceRank: 1 }),
    m({ service: 'AmazonS3', mtdSpend: 1500, shareOfAccountPct: 20.4, change: 0, moverRank: null, serviceRank: 2 }),
    m({ accountId: 'k8s-b', service: 'Untagged', mtdSpend: 827, shareOfAccountPct: 100, change: 96, moverRank: 1, serviceRank: 1 }),
    // Read only as a top mover: the server still gives it its spend rank.
    m({ service: 'AmazonBedrock', mtdSpend: 3, shareOfAccountPct: 0.1, change: -461, moverRank: 2, serviceRank: 7 }),
  ]);
  savings.mockResolvedValue([
    s({ safety_band: 'safe', count: 3, sum_estimated_savings: 120, severity: 'Critical' }),
    s({ safety_band: 'review', count: 2, sum_estimated_savings: 80, account_id: 'k8s-b' }),
  ]);
  totals.mockResolvedValue({ Success: { count: 6, savings: 40 }, InProgress: { count: 1, savings: 0 } });
  markers.mockResolvedValue([]);
  servicesByName.mockResolvedValue([]);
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
    expect(topMovers([m({ service: 'Unranked', change: 10, moverRank: null })], 'USD')).toEqual([]);
  });

  it('ranks top spend within a currency by spend this month, leaving out services with none', () => {
    const rows = [
      m({ service: 'Small', mtdSpend: 10, serviceRank: 3 }),
      m({ service: 'Big', mtdSpend: 900, serviceRank: 1 }),
      m({ accountId: 'aws-c', service: 'Mid', mtdSpend: 300, serviceRank: 1 }),
      m({ service: 'Credit only', mtdSpend: -5, serviceRank: 4 }),
      m({ service: 'Mover only', mtdSpend: 2, serviceRank: 9 }),
      m({ service: 'Other currency', currency: 'INR', mtdSpend: 9000, serviceRank: 1 }),
    ];
    expect(topSpend(rows, 'USD').map((r) => r.service)).toEqual(['Big', 'Mid', 'Small', 'Mover only']);
    expect(topSpend(rows, 'USD', 1).map((r) => r.service)).toEqual(['Big']);
  });

  it('formats large amounts in thousands', () => {
    expect(formatMoney(6512, '$')).toBe('$6,512');
    expect(formatMoney(4056700, '₹')).toBe('₹4,056.7k');
    expect(formatMoney(-612, '$')).toBe('-$612');
  });
});

describe('formatChangePct', () => {
  it('prints the size of a change, and caps it past 999%', () => {
    expect(formatChangePct(-47.8)).toBe('47.8%');
    expect(formatChangePct(999)).toBe('999.0%');
    expect(formatChangePct(999.1)).toBe('>999%');
    expect(formatChangePct(-2000552.83)).toBe('>999%');
    expect(formatChangePct(12, String)).toBe('12%');
  });
});

describe('Spend table view model', () => {
  const acct = (overrides: Partial<AccountRow>): AccountRow => ({
    accountId: 'aws-a',
    name: 'aws-a',
    provider: 'AWS',
    spend: w({}),
    openSavings: 0,
    safeSavings: 0,
    critical: 0,
    ...overrides,
  });

  it('gives an account a row per currency, with its savings on its main currency only, read from the same windows', () => {
    const blocks = buildTableBlocks(
      [
        w({ accountId: 'aws-a', currency: 'USD', mtdSpend: 1000, lmSamePeriodSpend: 1200, changeVsSamePeriodPct: -16.7, ytdSpend: 9000 }),
        w({ accountId: 'aws-a', currency: 'INR', mtdSpend: 500, lmSamePeriodSpend: 400, changeVsSamePeriodPct: 25 }),
        w({ accountId: 'gone', currency: 'USD', mtdSpend: 5 }),
      ],
      // No Cards-view windows for the account: the table does not need them.
      [acct({ spend: null, openSavings: 300, safeSavings: 40, critical: 2 })],
      []
    );
    expect(blocks.map((b) => b.currency)).toEqual(['USD', 'INR']);
    const [usd, inr] = blocks;
    expect(usd.rows).toHaveLength(1);
    expect(usd.rows[0]).toMatchObject({ change: -200, ytd: 9000, savings: { open: 300, safe: 40, critical: 2 } });
    expect(inr.rows[0].savings).toBeNull();
  });

  it('flags a rise over 20% with the largest rising service, else savings safe to apply', () => {
    const services = [
      m({ service: 'Falling', change: -500, moverRank: 1 }),
      m({ service: 'Rising', change: 300, moverRank: 2 }),
      m({ service: 'Smaller', change: 100, moverRank: 3 }),
    ];
    const [rising] = buildTableBlocks(
      [w({ mtdSpend: 1500, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 50 })],
      [acct({ safeSavings: 40 })],
      services
    );
    expect(rising.rows[0].action).toEqual({ kind: 'rise', pct: 50, service: 'Rising', amount: 300 });

    const [noService] = buildTableBlocks([w({ mtdSpend: 1500, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 50 })], [acct({})], []);
    expect(noService.rows[0].action).toEqual({ kind: 'rise', pct: 50, service: null, amount: null });

    const [safe] = buildTableBlocks(
      [w({ mtdSpend: 1050, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 5 })],
      [acct({ safeSavings: 40 })],
      services
    );
    expect(safe.rows[0].action).toEqual({ kind: 'safe', amount: 40 });

    const [none] = buildTableBlocks([w({ mtdSpend: 1050, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 5 })], [acct({})], services);
    expect(none.rows[0].action).toBeNull();
  });

  it('puts the largest change either way first, rows without a change last', () => {
    const [block] = buildTableBlocks(
      [
        w({ accountId: 'a', mtdSpend: 100, lmSamePeriodSpend: 90 }),
        w({ accountId: 'b', mtdSpend: 100, lmSamePeriodSpend: 400 }),
        w({ accountId: 'c', dataThrough: null }),
        w({ accountId: 'd', mtdSpend: 300, lmSamePeriodSpend: 100 }),
      ],
      ['a', 'b', 'c', 'd'].map((id) => acct({ accountId: id, name: id })),
      []
    );
    expect(sortTableRows(block.rows, null).map((r) => r.accountId)).toEqual(['b', 'd', 'a', 'c']);
    expect(sortTableRows(block.rows, { key: 'change', order: 'asc' }).map((r) => r.accountId)).toEqual(['b', 'a', 'd', 'c']);
    expect(sortTableRows(block.rows, { key: 'name', order: 'desc' }).map((r) => r.accountId)).toEqual(['d', 'c', 'b', 'a']);
  });

  it('matches an account by its name or one of its services', () => {
    const [block] = buildTableBlocks([w({})], [acct({ name: 'aws-prod' })], []);
    const services = [m({ service: 'AmazonRDS' })];
    expect(matchesSearch(block.rows[0], 'prod', services)).toBe(true);
    expect(matchesSearch(block.rows[0], 'rds', services)).toBe(true);
    expect(matchesSearch(block.rows[0], 'lambda', services)).toBe(false);
  });

  it('matches a service by the name the screen shows: a cluster’s untagged spend is Node cost', () => {
    const [block] = buildTableBlocks(
      [w({ accountId: 'k8s-a' }), w({ accountId: 'aws-a' })],
      [acct({ accountId: 'k8s-a', name: 'cluster-a', provider: 'kubernetes' }), acct({ accountId: 'aws-a', name: 'aws-a' })],
      []
    );
    const cluster = block.rows.find((r) => r.accountId === 'k8s-a')!;
    const aws = block.rows.find((r) => r.accountId === 'aws-a')!;
    const services = [m({ accountId: 'k8s-a', service: 'Untagged' }), m({ accountId: 'aws-a', service: 'Untagged' })];
    expect(matchesSearch(cluster, 'Node cost', services)).toBe(true);
    expect(matchesSearch(aws, 'Node cost', services)).toBe(false);
    // A cloud account's untagged spend is still shown, and found, as Untagged.
    expect(matchesSearch(aws, 'untagged', services)).toBe(true);
    expect(matchesSearch(cluster, 'no-such-name', services)).toBe(false);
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
    expect(windows).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'], month: null });
    expect(daily.mock.calls[0][0].accountIds).toEqual(['aws-a', 'k8s-b']);
    // Savings and results read every account, as the Cost and Resolutions tabs do.
    expect(savings.mock.calls[0][0].accountId).toBeUndefined();
    expect(totals).toHaveBeenCalledWith({ accountId: undefined });
  });

  it("lists the biggest changes with their account, and a cluster's spend as node cost", async () => {
    render(<SpendView />);
    await screen.findByText('vs 1–24 Sep');
    const panel = within(document.getElementById('spend-services-USD') as HTMLElement);
    expect(await panel.findByText('AmazonEC2')).toBeInTheDocument();
    expect(panel.getByText('-$612')).toBeInTheDocument();
    expect(panel.getByText('Node cost')).toBeInTheDocument();
    expect(panel.getByText('+$96')).toBeInTheDocument();
    expect(panel.queryByText('Untagged')).toBeNull();
    expect(panel.queryByText('AmazonS3')).toBeNull();
    expect(services).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'], month: null });
  });

  it('switches the same box to the services with the most spend, with their share of the account', async () => {
    render(<SpendView />);
    const panel = await screen.findByText('vs 1–24 Sep').then(() => within(document.getElementById('spend-services-USD') as HTMLElement));
    fireEvent.click(panel.getByText('Top spend'));
    expect(await panel.findByText('$5,000')).toBeInTheDocument();
    expect(panel.getByText('70%')).toBeInTheDocument();
    expect(panel.getByText('AmazonS3')).toBeInTheDocument();
    expect(panel.getByText('$1,500')).toBeInTheDocument();
    expect(panel.getByText('1–24 Oct · share of its account')).toBeInTheDocument();
    expect(services).toHaveBeenCalledTimes(1);
  });

  it('expands an account to its top services by spend, highest first', async () => {
    render(<SpendView />);
    const table = await screen.findByText('aws-a').then(() => within(document.getElementById('spend-accounts-table') as HTMLElement));
    fireEvent.click(await table.findByText('$6,512'));
    const expanded = within(await waitFor(() => document.getElementById('spend-account-services-aws-a') as HTMLElement));
    const names = expanded.getAllByText(/^Amazon/).map((el) => el.textContent);
    expect(names).toEqual(['AmazonEC2', 'AmazonS3']);
    expect(expanded.queryByText('AmazonBedrock')).toBeNull();
    expect(expanded.getByText("Top 2 services · 90% of aws-a's spend this month")).toBeInTheDocument();
    expect(expanded.getByText('Open account →').closest('a')).toHaveAttribute('href', '/cloud-account/details/aws-a#summary');
  });

  it('says spend failed in an expanded row rather than that the account has none', async () => {
    windows.mockRejectedValue(new GraphQLReadError('boom', false));
    render(<SpendView />);
    await waitFor(() => expect(document.getElementById('spend-accounts-table')).not.toBeNull());
    const link = await within(document.getElementById('spend-accounts-table') as HTMLElement).findByText('aws-a');
    fireEvent.click((link.closest('tr') as HTMLElement).querySelectorAll('td')[1]);
    await waitFor(() => expect(document.getElementById('spend-account-services-aws-a')).not.toBeNull());
    const expanded = within(document.getElementById('spend-account-services-aws-a') as HTMLElement);
    expect(await expanded.findByText("Couldn't load spend.")).toBeInTheDocument();
    expect(expanded.queryByText('No spend this month.')).toBeNull();
  });

  it('switches to the Table view, kept in the URL, with year to date and what needs action', async () => {
    windows.mockImplementation((args: { withYtd?: boolean }) =>
      Promise.resolve([
        w({
          mtdSpend: 1500,
          lmSamePeriodSpend: 1000,
          lmFullSpend: 1300,
          changeVsSamePeriodPct: 50,
          projectedMonthEnd: 1800,
          ytdSpend: args?.withYtd ? 12345 : null,
        }),
      ])
    );
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Table'));
    expect(replace).toHaveBeenCalledWith(expect.objectContaining({ query: { view: 'table' }, hash: 'spend' }), undefined, { shallow: true });
    const table = await waitFor(() => {
      const el = document.getElementById('spend-table-USD');
      expect(el).not.toBeNull();
      return within(el as HTMLElement);
    });
    expect(await table.findByText('$12,345')).toBeInTheDocument();
    expect(table.getByText('+$500')).toBeInTheDocument();
    // The only service that moved for this account fell, so none is named.
    expect(table.getByText('Spend up 50% vs 1–24 Sep')).toBeInTheDocument();
    expect(windows).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'], withYtd: true, month: null });
    expect(document.getElementById('spend-band')).toBeNull();
  });

  it('caps the change against a near-zero baseline in both views and the headline', async () => {
    windows.mockResolvedValue([w({ mtdSpend: 1677.78, lmSamePeriodSpend: 0.0838617, lmFullSpend: 1, changeVsSamePeriodPct: 2000552.83 })]);
    render(<SpendView />);
    const cards = await waitFor(() => {
      const el = document.getElementById('spend-accounts-table');
      expect(el).not.toBeNull();
      return within(el as HTMLElement);
    });
    expect(await cards.findByText('▲ >999%')).toBeInTheDocument();
    expect(within(document.getElementById('spend-band') as HTMLElement).getByText('>999%')).toBeInTheDocument();
    fireEvent.click(screen.getByText('Table'));
    const table = await waitFor(() => {
      const el = document.getElementById('spend-table-USD');
      expect(el).not.toBeNull();
      return within(el as HTMLElement);
    });
    expect(await table.findByText('▲ >999%')).toBeInTheDocument();
    expect(table.getByText(/^Spend up >999% vs/)).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/2000552/);
  });

  it("names a cluster's rising untagged spend Node cost in Needs action, as the Cards view does", async () => {
    windows.mockResolvedValue([w({ accountId: 'k8s-b', mtdSpend: 1500, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 50 })]);
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Table'));
    await waitFor(() => expect(document.getElementById('spend-table-USD')).not.toBeNull());
    const table = within(document.getElementById('spend-table-USD') as HTMLElement);
    expect(await table.findByText('Node cost up $96 vs 1–24 Sep')).toBeInTheDocument();
    expect(table.queryByText(/Untagged/)).toBeNull();
  });

  it("reuses the Table view's year to date when switching back to it", async () => {
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Table'));
    await waitFor(() => expect(document.getElementById('spend-table-USD')).not.toBeNull());
    fireEvent.click(screen.getByText('Cards'));
    await waitFor(() => expect(document.getElementById('spend-band')).not.toBeNull());
    fireEvent.click(screen.getByText('Table'));
    await waitFor(() => expect(document.getElementById('spend-table-USD')).not.toBeNull());
    expect(windows.mock.calls.filter(([args]) => args?.withYtd)).toHaveLength(1);
  });

  it('closes expanded rows when a search moves another account into their place', async () => {
    windows.mockResolvedValue([
      w({ accountId: 'aws-a', mtdSpend: 1500, lmSamePeriodSpend: 1000, changeVsSamePeriodPct: 50 }),
      w({ accountId: 'k8s-b', mtdSpend: 100, lmSamePeriodSpend: 90, changeVsSamePeriodPct: 11.1 }),
    ]);
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Table'));
    await waitFor(() => expect(document.getElementById('spend-table-USD')).not.toBeNull());
    const first = await within(document.getElementById('spend-table-USD') as HTMLElement).findByText('aws-a');
    fireEvent.click((first.closest('tr') as HTMLElement).querySelectorAll('td')[1]);
    await waitFor(() => expect(document.getElementById('spend-account-services-aws-a')).not.toBeNull());

    fireEvent.change(screen.getByPlaceholderText('Search accounts or services'), { target: { value: 'k8s' } });
    await waitFor(() => expect(within(document.getElementById('spend-table-USD') as HTMLElement).queryByText('aws-a')).toBeNull());
    expect(document.getElementById('spend-account-services-k8s-b')).toBeNull();
  });

  it('says savings failed in the Table view rather than showing every account without savings', async () => {
    savings.mockRejectedValue(new GraphQLReadError('boom', false));
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Table'));
    expect(await screen.findByText("Couldn't load savings.")).toBeInTheDocument();
  });

  it('fails the services box on its own, keeping the tiles', async () => {
    services.mockRejectedValue(new GraphQLReadError('boom', false));
    render(<SpendView />);
    expect(await screen.findByText("Couldn't load services.")).toBeInTheDocument();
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

describe('Spend anomaly markers model', () => {
  it('lets an open anomaly outrank one marked expected, per account and per service', () => {
    const byAccount = anomaliesByAccount([
      a({ id: 'x', name: 'AmazonEC2', marker: 'expected' }),
      a({ id: 'y', name: 'AmazonEC2', marker: 'anomaly' }),
      a({ id: 'z', accountId: 'gcp', scope: 'account', name: 'gcp', marker: 'expected' }),
    ]);
    expect(byAccount['aws-a'].marker).toBe('anomaly');
    expect(byAccount['aws-a'].services.AmazonEC2.id).toBe('y');
    expect(byAccount.gcp.marker).toBe('expected');
    expect(byAccount.gcp.account?.id).toBe('z');
    expect(accountsWithAnomaly(byAccount)).toEqual(['aws-a']);
  });

  it('lists the flagged services a top list leaves out, biggest spend first, once each', () => {
    const flags = anomaliesByAccount([a({ name: 'AmazonRDS' }), a({ id: 'b', name: 'AmazonECR' }), a({ id: 'c', name: 'AmazonEC2' })]);
    const top = [m({ service: 'AmazonEC2' })];
    const all = [
      m({ service: 'AmazonEC2' }),
      m({ service: 'AmazonECR', mtdSpend: 5 }),
      m({ service: 'AmazonRDS', mtdSpend: 50 }),
      m({ service: 'AmazonRDS', mtdSpend: 50 }),
      m({ service: 'AmazonRDS', mtdSpend: 50, currency: 'EUR' }),
    ];
    expect(flaggedOutsideTop(flags['aws-a'], top, all, 'aws-a', 'USD').map((x) => x.service)).toEqual(['AmazonRDS', 'AmazonECR']);
    expect(flaggedOutsideTop(undefined, top, all, 'aws-a', 'USD')).toEqual([]);
  });

  it('links to the anomaly event, or nowhere when it has none', () => {
    expect(anomalyHref(a({}))).toBe('/investigate?id=ev-1&accountId=aws-a');
    expect(anomalyHref(a({ eventId: null }))).toBeNull();
  });
});

describe('Spend anomaly markers', () => {
  it('counts the accounts with an open anomaly and narrows the table to them', async () => {
    markers.mockResolvedValue([a({})]);
    render(<SpendView />);
    expect(await screen.findByText('1 account has a spend anomaly')).toBeInTheDocument();
    const table = within(document.getElementById('spend-accounts-table') as HTMLElement);
    expect(table.getByText('k8s-b')).toBeInTheDocument();
    fireEvent.click(screen.getByText('Show it'));
    expect(await screen.findByText('Showing the 1 account with a spend anomaly')).toBeInTheDocument();
    const narrowed = within(document.getElementById('spend-accounts-table') as HTMLElement);
    expect(narrowed.getByText('aws-a')).toBeInTheDocument();
    expect(narrowed.queryByText('k8s-b')).toBeNull();
    fireEvent.click(screen.getByText('Show all'));
    expect(await within(document.getElementById('spend-accounts-table') as HTMLElement).findByText('k8s-b')).toBeInTheDocument();
    expect(markers).toHaveBeenCalledWith({ accountIds: ['aws-a', 'k8s-b'] });
  });

  it('expands an account from its marker, to the service it flags and the account line, each linking to its event', async () => {
    markers.mockResolvedValue([a({}), a({ id: 'acct', scope: 'account', name: 'aws-a', startDate: '2026-10-07', eventId: 'ev-acct' })]);
    render(<SpendView />);
    const table = await screen.findByText('aws-a').then(() => within(document.getElementById('spend-accounts-table') as HTMLElement));
    fireEvent.click(await table.findByText('Anomaly'));
    const expanded = within(await waitFor(() => document.getElementById('spend-account-services-aws-a') as HTMLElement));
    expect((await expanded.findByText('Anomaly · since 14 Sep')).closest('a')).toHaveAttribute('href', '/investigate?id=ev-1&accountId=aws-a');
    expect(expanded.getByText('Account spend unusual since 7 Oct')).toBeInTheDocument();
    expect(expanded.getByText('See what changed →').closest('a')).toHaveAttribute('href', '/investigate?id=ev-acct&accountId=aws-a');
  });

  it('lists a flagged service outside the top, reading the ones the page does not have', async () => {
    markers.mockResolvedValue([a({ name: 'AmazonBedrock' }), a({ id: 'rds', name: 'AmazonRDS', marker: 'expected', acceptReason: 'migration' })]);
    servicesByName.mockResolvedValue([
      m({ service: 'AmazonRDS', mtdSpend: 40, shareOfAccountPct: 0.6, change: 40, moverRank: null, serviceRank: 9 }),
    ]);
    render(<SpendView />);
    const table = await screen.findByText('aws-a').then(() => within(document.getElementById('spend-accounts-table') as HTMLElement));
    fireEvent.click(await table.findByText('$6,512'));
    const expanded = within(await waitFor(() => document.getElementById('spend-account-services-aws-a') as HTMLElement));
    expect(await expanded.findByText('Flagged, outside the top 2')).toBeInTheDocument();
    expect(expanded.getByText('AmazonBedrock')).toBeInTheDocument();
    expect(await expanded.findByText('AmazonRDS')).toBeInTheDocument();
    expect(expanded.getByText('Expected')).toBeInTheDocument();
    expect(expanded.getByText("Top 2 services + 2 flagged · 91% of aws-a's spend this month")).toBeInTheDocument();
    expect(servicesByName).toHaveBeenCalledWith({ accountIds: ['aws-a'], services: ['AmazonRDS'], month: null });
  });

  it('shows no markers and no notice when anomalies cannot be read', async () => {
    markers.mockRejectedValue(new GraphQLReadError('denied', true));
    render(<SpendView />);
    await screen.findByText('aws-a');
    await waitFor(() => expect(markers).toHaveBeenCalled());
    expect(screen.queryByText(/spend anomal/)).toBeNull();
    expect(screen.queryByText('Anomaly')).toBeNull();
    expect(screen.queryByText(/Couldn.t load/)).toBeNull();
  });
});
