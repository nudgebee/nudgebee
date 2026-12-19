import '@testing-library/jest-dom';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import SpendView from '@components/optimise-new/spend/SpendView';
import { buildKeyCoverage, buildSplit, defaultTagKey, keyScope, tagKeyLabel } from '@components/optimise-new/spend/allocationModel';
import type { SpendWindow } from '@api1/spend-windows';
import type { TagKeyRow, TagValueRow } from '@api1/spend-tags';

// A router whose query follows replace(), so state kept in the URL round-trips.
const mockRouter = { query: {} as Record<string, unknown>, listeners: new Set<() => void>() };
const replace = jest.fn((url: { query: Record<string, unknown> }) => {
  mockRouter.query = url.query;
  mockRouter.listeners.forEach((l) => l());
  return Promise.resolve(true);
});
jest.mock('next/router', () => {
  const { useSyncExternalStore } = jest.requireActual('react');
  return {
    useRouter: () => {
      const query = useSyncExternalStore(
        (l: () => void) => {
          mockRouter.listeners.add(l);
          return () => mockRouter.listeners.delete(l);
        },
        () => mockRouter.query
      );
      return { push: jest.fn(), replace: (url: { query: Record<string, unknown> }) => replace(url), query, pathname: '/optimise' };
    },
  };
});
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { TimeSeries: () => <div data-testid='trend-chart' /> } }));

const windows = jest.fn();
const tagKeys = jest.fn();
const tagValues = jest.fn();
const tagResources = jest.fn();
const ACCOUNTS = [
  { id: 'aws-a', account_name: 'aws-a', cloud_provider: 'AWS', account_env: 'prod' },
  { id: 'gcp-c', account_name: 'gcp-c', cloud_provider: 'GCP', account_env: 'dev' },
  { id: 'k8s-b', account_name: 'k8s-b', cloud_provider: 'K8S', account_env: 'prod' },
];
const mockCloudAccounts = jest.fn();
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: { getCloudAccounts: () => mockCloudAccounts() },
}));
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: {
    listSpendWindows: (args: unknown) => windows(args),
    listDailySpend: () => Promise.resolve([]),
    listSpendServices: () => Promise.resolve([]),
  },
}));
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getRecommendationSavingsBreakdown: () => Promise.resolve([]),
    getRecommendationResolutionStatusTotals: () => Promise.resolve({}),
  },
}));
jest.mock('@api1/spend-tags', () => ({
  __esModule: true,
  default: {
    listTagKeys: (args: unknown) => tagKeys(args),
    listTagValues: (args: unknown) => tagValues(args),
    listTagResources: (args: unknown) => tagResources(args),
  },
}));

const w = (overrides: Partial<SpendWindow>): SpendWindow => ({
  accountId: 'aws-a',
  currency: 'USD',
  dataThrough: '2026-10-26',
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

const k = (overrides: Partial<TagKeyRow>): TagKeyRow => ({
  accountId: 'aws-a',
  currency: 'USD',
  key: 'user:Environment',
  covered: 0,
  valueCount: 1,
  dataThrough: '2026-10-26',
  providers: ['AWS'],
  scopeSpend: 6864.99,
  scopeAccounts: 1,
  scopeDataThrough: '2026-10-26',
  ...overrides,
});

const v = (overrides: Partial<TagValueRow>): TagValueRow => ({
  accountId: 'aws-a',
  currency: 'USD',
  kind: 'value',
  value: null,
  service: null,
  mtdSpend: 0,
  lmSamePeriodSpend: 0,
  resourceCount: 0,
  dataThrough: '2026-10-26',
  ...overrides,
});

// The dev bill on 28 Oct: USD on one AWS account, INR on one GCP account, and a cluster.
const WINDOWS = [
  w({ mtdSpend: 6864.99, lmSamePeriodSpend: 7593.87 }),
  w({ accountId: 'gcp-c', currency: 'INR', mtdSpend: 4227424.77, lmSamePeriodSpend: 5047821.73 }),
  w({ accountId: 'k8s-b', mtdSpend: 1644, lmSamePeriodSpend: 1700 }),
];

const VALUES = [
  v({ value: 'production', mtdSpend: 1479, lmSamePeriodSpend: 1465, resourceCount: 53 }),
  v({ value: 'dev', mtdSpend: 52, lmSamePeriodSpend: 38, resourceCount: 5 }),
  v({ kind: 'untagged', service: 'AmazonRDS', mtdSpend: 1444, lmSamePeriodSpend: 1494, resourceCount: 47 }),
  v({ kind: 'untagged_no_resource', mtdSpend: 468, lmSamePeriodSpend: 468 }),
  v({ kind: 'untagged_other_services', mtdSpend: 6864.99 - 1479 - 52 - 1444 - 468, lmSamePeriodSpend: 7593.87 - 1465 - 38 - 1494 - 468 }),
  v({ accountId: 'gcp-c', currency: 'INR', kind: 'untagged', service: 'Vertex AI', mtdSpend: 4227424.77, lmSamePeriodSpend: 5047821.73 }),
];

afterEach(cleanup);
beforeEach(() => {
  jest.clearAllMocks();
  mockRouter.query = {};
  mockCloudAccounts.mockResolvedValue(ACCOUNTS);
  windows.mockResolvedValue(WINDOWS);
  tagKeys.mockResolvedValue([
    k({ covered: 1531, valueCount: 2 }),
    k({ key: 'aws:eks:cluster-name', covered: 1134, valueCount: 2 }),
    k({ accountId: 'gcp-c', currency: 'INR', key: 'k8s-namespace', covered: 227459, valueCount: 2, providers: ['GCP'], scopeSpend: 4227424.77 }),
  ]);
  tagValues.mockResolvedValue(VALUES);
  // Unordered, as the server returns them.
  tagResources.mockResolvedValue([
    { accountId: 'aws-a', currency: 'USD', resourceId: 'db-2', resourceName: null, mtdSpend: 544 },
    { accountId: 'aws-a', currency: 'USD', resourceId: 'db-1', resourceName: 'orders-db', mtdSpend: 900 },
  ]);
});

describe('Allocation model', () => {
  it('measures a key against the bill the server scoped it to, per currency, USD first', async () => {
    const rows = [
      k({ currency: 'INR', key: 'team', scopeSpend: 500, scopeAccounts: 2 }),
      k({ key: 'team', scopeSpend: 900, scopeAccounts: 3, scopeDataThrough: '2026-10-24' }),
      k({ accountId: 'aws-b', key: 'team', scopeSpend: 900, scopeAccounts: 3, scopeDataThrough: '2026-10-24' }),
      k({ currency: 'EUR', key: 'team', scopeSpend: 0 }),
      // A currency where no line carries the key still has a bill to split.
      k({ currency: 'GBP', key: 'team', covered: 0, scopeSpend: 72 }),
    ];
    expect(keyScope(rows, 'team')).toEqual([
      { currency: 'USD', mtd: 900, accounts: 3, dataThrough: '2026-10-24' },
      { currency: 'GBP', mtd: 72, accounts: 1, dataThrough: '2026-10-26' },
      { currency: 'INR', mtd: 500, accounts: 2, dataThrough: '2026-10-26' },
    ]);
    expect(keyScope(rows, 'absent')).toEqual([]);
  });

  it('reads AWS keys without their prefix', () => {
    expect(tagKeyLabel('user:Environment')).toBe('Environment');
    expect(tagKeyLabel('k8s-namespace')).toBe('k8s-namespace');
  });

  it('gives each key its share of each currency, best covered first', async () => {
    const coverage = buildKeyCoverage(await tagKeys());
    expect(coverage.map((c) => c.label)).toEqual(['Environment', 'k8s-namespace', 'aws:eks:cluster-name']);
    expect(coverage[0].byCurrency.USD.pct).toBeCloseTo((1531 / 6864.99) * 100);
    expect(coverage[1].byCurrency.INR.pct).toBeCloseTo((227459 / 4227424.77) * 100);
    expect(coverage[2].provider).toBe(true);
    expect(defaultTagKey(coverage)).toBe('user:Environment');
  });

  it('splits a currency into its values and the spend without the key, adding up to the bill', () => {
    const bills = [
      { currency: 'USD', mtd: 6864.99, accounts: 1, dataThrough: null },
      { currency: 'INR', mtd: 4227424.77, accounts: 1, dataThrough: null },
    ];
    const [usd, inr] = buildSplit(VALUES, bills, 'Environment');
    expect(usd.rows.map((r) => r.label)).toEqual(['production', 'dev', 'No Environment tag']);
    expect(usd.rows.reduce((s, r) => s + r.mtd, 0)).toBeCloseTo(6864.99, 2);
    expect(usd.rows.reduce((s, r) => s + r.lm, 0)).toBeCloseTo(7593.87, 2);
    expect(usd.coveredPct).toBeCloseTo(((1479 + 52) / 6864.99) * 100);
    expect(usd.missing.map((m) => [m.service, m.named])).toEqual([
      ['AmazonRDS', true],
      ['Other services', false],
    ]);
    expect(usd.noResource).toBe(468);
    expect(inr.coveredPct).toBe(0);
    expect(inr.rows.map((r) => r.label)).toEqual(['No Environment tag']);
  });
});

describe('Allocation view', () => {
  const openAllocation = async () => {
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Tags'));
  };
  const chip = (name: RegExp) => screen.getByRole('button', { name });

  it('opens on the best-covered key and splits only the clouds that use it', async () => {
    await openAllocation();
    expect(await screen.findByText(/Environment covers/)).toBeInTheDocument();
    expect(tagKeys).toHaveBeenCalledWith({ accountIds: ['aws-a', 'gcp-c'], month: null, tagFilters: [] });
    // Environment is an AWS tag: the GCP account is left out, not counted as untagged.
    expect(tagValues).toHaveBeenCalledWith({ accountIds: ['aws-a'], tagKey: 'user:Environment', month: null, tagFilters: [] });
    expect(screen.getByText(/AWS accounts only · GCP has no line with this key/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'production' })).toBeInTheDocument();
    expect(screen.queryByText('INR')).not.toBeInTheDocument();
  });

  it('splits a GCP key over the GCP account only', async () => {
    await openAllocation();
    await screen.findByText(/Environment covers/);
    fireEvent.click(chip(/k8s-namespace/));
    await waitFor(() => expect(tagValues).toHaveBeenLastCalledWith({ accountIds: ['gcp-c'], tagKey: 'k8s-namespace', month: null, tagFilters: [] }));
    expect(mockRouter.query).toMatchObject({ view: 'tags', tagKey: 'k8s-namespace' });
  });

  it("tells taggable spend from spend no tag can sit on, and opens a service's resources", async () => {
    await openAllocation();
    expect(await screen.findByText(/Can't be tagged: \$468/)).toBeInTheDocument();
    fireEvent.click(await screen.findByRole('button', { name: /See resources to tag/ }));
    expect(await screen.findByText('orders-db')).toBeInTheDocument();
    const drawerRows = screen.getAllByRole('row').map((r) => r.textContent || '');
    expect(drawerRows.findIndex((t) => t.includes('orders-db'))).toBeLessThan(drawerRows.findIndex((t) => t.includes('db-2')));
    expect(tagResources).toHaveBeenCalledWith({
      accountIds: ['aws-a'],
      tagKey: 'user:Environment',
      service: 'AmazonRDS',
      month: null,
      tagFilters: [],
    });
  });

  it('ranks the untagged spend by account, as a share of each bill', async () => {
    await openAllocation();
    fireEvent.click(await screen.findByRole('tab', { name: 'By account' }));
    const table = document.getElementById('spend-tag-missing-accounts-USD') as HTMLElement;
    expect(within(table).getByText('aws-a')).toBeInTheDocument();
    expect(within(table).getByRole('button', { name: /Focus on this account/ })).toBeInTheDocument();
  });

  it('clears the split to every key, and splits again from there', async () => {
    await openAllocation();
    await screen.findByText(/Environment covers/);
    fireEvent.click(chip(/Environment · /));
    const overview = await waitFor(() => document.getElementById('spend-tag-overview') as HTMLElement);
    expect(within(overview).getByText('aws:eks:cluster-name')).toBeInTheDocument();
    expect(mockRouter.query).toMatchObject({ tagKey: 'none' });
    fireEvent.click(within(overview).getAllByRole('button', { name: /Split by this/ })[0]);
    expect(await screen.findByText(/Environment covers/)).toBeInTheDocument();
  });

  it("opens a value's accounts, services and resources, and narrows the view to it", async () => {
    await openAllocation();
    fireEvent.click(await screen.findByRole('button', { name: 'production' }));
    expect(await screen.findByText('Environment = production')).toBeInTheDocument();
    expect(tagResources).toHaveBeenCalledWith({
      accountIds: ['aws-a'],
      tagKey: 'user:Environment',
      tagValue: 'production',
      month: null,
      tagFilters: [],
    });
    expect(tagValues).toHaveBeenCalledWith({
      accountIds: ['aws-a'],
      tagKey: 'nb_service_name',
      month: null,
      tagFilters: [{ key: 'user:Environment', value: 'production' }],
    });
    expect(document.getElementById('spend-tag-value-accounts')).toHaveTextContent('aws-a');

    fireEvent.click(screen.getByRole('button', { name: 'Filter by production' }));
    expect(await screen.findByRole('button', { name: /Tag: Environment = production/ })).toBeInTheDocument();
    expect(mockRouter.query).toMatchObject({ filterKey: 'user:Environment', filterValue: 'production' });
    await waitFor(() =>
      expect(tagKeys).toHaveBeenLastCalledWith({
        accountIds: ['aws-a', 'gcp-c'],
        month: null,
        tagFilters: [{ key: 'user:Environment', value: 'production' }],
      })
    );
  });

  it('keeps the tag filter to the Tags view and says so on Cards', async () => {
    mockRouter.query = { view: 'tags', filterKey: 'user:Environment', filterValue: 'production' };
    render(<SpendView />);
    expect(await screen.findByRole('button', { name: /Tag: Environment = production/ })).toBeInTheDocument();
    fireEvent.click(screen.getByText('Cards'));
    expect(await screen.findByRole('button', { name: 'Tag filter: Tags view only' })).toBeInTheDocument();
    expect(windows).not.toHaveBeenCalledWith(expect.objectContaining({ tagFilter: expect.anything() }));
  });

  it("under a tag filter, scopes the split to the key's clouds and keeps the filter in the drawer", async () => {
    mockRouter.query = { view: 'tags', filterKey: 'user:Environment', filterValue: 'production' };
    // Under the filter the server reads only lines carrying it: the AWS keys.
    tagKeys.mockResolvedValue([
      k({ covered: 1479, valueCount: 1, scopeSpend: 1479 }),
      k({ key: 'aws:eks:cluster-name', covered: 1100, valueCount: 2, scopeSpend: 1479 }),
    ]);
    render(<SpendView />);
    // The filter key is never split by itself: the view opens on the next AWS key.
    await waitFor(() =>
      expect(tagValues).toHaveBeenCalledWith({
        accountIds: ['aws-a'],
        tagKey: 'aws:eks:cluster-name',
        month: null,
        tagFilters: [{ key: 'user:Environment', value: 'production' }],
      })
    );
    expect(await screen.findByText(/filtered spend across 1 account/)).toBeInTheDocument();
    expect(screen.queryByText('INR')).not.toBeInTheDocument();

    fireEvent.click(await screen.findByRole('button', { name: 'production' }));
    await waitFor(() =>
      expect(tagValues).toHaveBeenCalledWith({
        accountIds: ['aws-a'],
        tagKey: 'nb_service_name',
        month: null,
        tagFilters: [
          { key: 'aws:eks:cluster-name', value: 'production' },
          { key: 'user:Environment', value: 'production' },
        ],
      })
    );
    expect(tagResources).toHaveBeenCalledWith({
      accountIds: ['aws-a'],
      tagKey: 'aws:eks:cluster-name',
      tagValue: 'production',
      month: null,
      tagFilters: [{ key: 'user:Environment', value: 'production' }],
    });
  });

  it('under a tag filter whose lines carry no other key, splits the filtered spend by service', async () => {
    mockRouter.query = { view: 'tags', filterKey: 'goog-model', filterValue: 'flash' };
    // The server lists only the filter's own key, which the view never splits by.
    tagKeys.mockResolvedValue([
      k({ accountId: 'gcp-c', currency: 'INR', key: 'goog-model', covered: 78680.32, providers: ['GCP'], scopeSpend: 78680.32 }),
    ]);
    tagValues.mockResolvedValue([
      v({ accountId: 'gcp-c', currency: 'INR', value: 'Vertex AI', mtdSpend: 70000, resourceCount: 2 }),
      v({ accountId: 'gcp-c', currency: 'INR', value: 'Cloud Storage', mtdSpend: 8680.32, resourceCount: 1 }),
    ]);
    render(<SpendView />);
    await waitFor(() =>
      expect(tagValues).toHaveBeenCalledWith({
        accountIds: ['gcp-c'],
        tagKey: 'nb_service_name',
        month: null,
        tagFilters: [{ key: 'goog-model', value: 'flash' }],
      })
    );
    expect(await screen.findByText(/filtered spend across 1 account/)).toBeInTheDocument();
    expect(screen.getByText('Vertex AI')).toBeInTheDocument();
    expect(screen.getByText('Cloud Storage')).toBeInTheDocument();
    expect(screen.queryByText(/No tags on/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Service covers/)).not.toBeInTheDocument();
  });

  it('says plainly when a tag filter has no spend this month', async () => {
    mockRouter.query = { view: 'tags', filterKey: 'goog-model', filterValue: 'unused' };
    tagKeys.mockResolvedValue([]);
    render(<SpendView />);
    expect(await screen.findByText("No spend on this month's cloud bill for goog-model = unused")).toBeInTheDocument();
    expect(screen.queryByText(/billing sync/)).not.toBeInTheDocument();
    expect(tagValues).not.toHaveBeenCalled();
  });

  it('opens a shared link on its split key', async () => {
    mockRouter.query = { view: 'tags', tagKey: 'aws:eks:cluster-name' };
    render(<SpendView />);
    await waitFor(() =>
      expect(tagValues).toHaveBeenCalledWith({ accountIds: ['aws-a'], tagKey: 'aws:eks:cluster-name', month: null, tagFilters: [] })
    );
  });

  it('waits for the totals before picking a key, then reads its split once', async () => {
    let resolveWindows: (rows: SpendWindow[]) => void = () => {};
    windows.mockReturnValue(new Promise((resolve) => (resolveWindows = resolve)));
    await openAllocation();
    await waitFor(() => expect(tagKeys).toHaveBeenCalled());
    expect(tagValues).not.toHaveBeenCalled();
    resolveWindows(WINDOWS);
    expect(await screen.findByText(/Environment covers/)).toBeInTheDocument();
    expect(tagValues).toHaveBeenCalledTimes(1);
  });

  it("reads the split once for a new scope, never with the old scope's key", async () => {
    await openAllocation();
    expect(await screen.findByText(/Environment covers/)).toBeInTheDocument();
    tagValues.mockClear();
    fireEvent.click(screen.getByText('Production'));
    await waitFor(() => expect(tagKeys).toHaveBeenLastCalledWith({ accountIds: ['aws-a'], month: null, tagFilters: [] }));
    await screen.findByText(/Environment covers/);
    await waitFor(() => expect(tagValues).toHaveBeenCalledTimes(1));
    expect(tagValues).toHaveBeenCalledWith({ accountIds: ['aws-a'], tagKey: 'user:Environment', month: null, tagFilters: [] });
  });

  it("says Azure tags aren't read, rather than promising them after the next billing sync", async () => {
    mockCloudAccounts.mockResolvedValue([{ id: 'az-d', account_name: 'az-d', cloud_provider: 'AZURE', account_env: 'prod' }]);
    windows.mockResolvedValue([w({ accountId: 'az-d', mtdSpend: 512 })]);
    tagKeys.mockResolvedValue([]);
    await openAllocation();
    expect(await screen.findByText("Azure tags aren't read yet")).toBeInTheDocument();
    expect(screen.queryByText(/next billing sync/)).not.toBeInTheDocument();
  });

  it('tells a GCP account with no tags to wait for the next billing sync', async () => {
    mockCloudAccounts.mockResolvedValue([{ id: 'gcp-c', account_name: 'gcp-c', cloud_provider: 'GCP', account_env: 'dev' }]);
    windows.mockResolvedValue([w({ accountId: 'gcp-c', currency: 'INR', mtdSpend: 4227424.77 })]);
    tagKeys.mockResolvedValue([]);
    await openAllocation();
    expect(await screen.findByText(/next billing sync/)).toBeInTheDocument();
    expect(screen.queryByText(/aren't read yet/)).not.toBeInTheDocument();
  });

  it('says so when coverage fails, and retries', async () => {
    tagKeys.mockRejectedValueOnce(new Error('boom'));
    await openAllocation();
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }));
    expect(await screen.findByText(/Environment covers/)).toBeInTheDocument();
    expect(tagKeys).toHaveBeenCalledTimes(2);
  });
});
