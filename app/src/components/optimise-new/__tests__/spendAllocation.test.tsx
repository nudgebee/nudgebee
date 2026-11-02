import '@testing-library/jest-dom';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import SpendView from '@components/optimise-new/spend/SpendView';
import { buildKeyCoverage, buildSplit, cloudTotals, defaultTagKey, tagKeyLabel } from '@components/optimise-new/spend/allocationModel';
import type { SpendWindow } from '@api1/spend-windows';
import type { TagKeyRow, TagValueRow } from '@api1/spend-tags';

const replace = jest.fn(() => Promise.resolve(true));
jest.mock('next/router', () => ({ useRouter: () => ({ push: jest.fn(), replace, query: {}, pathname: '/optimise' }) }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { TimeSeries: () => <div data-testid='trend-chart' /> } }));

const windows = jest.fn();
const tagKeys = jest.fn();
const tagValues = jest.fn();
const tagResources = jest.fn();
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: {
    getCloudAccounts: () =>
      Promise.resolve([
        { id: 'aws-a', account_name: 'aws-a', cloud_provider: 'AWS', account_env: 'prod' },
        { id: 'gcp-c', account_name: 'gcp-c', cloud_provider: 'GCP', account_env: 'dev' },
        { id: 'k8s-b', account_name: 'k8s-b', cloud_provider: 'K8S', account_env: 'prod' },
      ]),
  },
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
  v({ kind: 'untagged', service: 'ComputeSavingsPlans', mtdSpend: 468, lmSamePeriodSpend: 468, resourceCount: 0 }),
  v({ kind: 'untagged_other_services', mtdSpend: 6864.99 - 1479 - 52 - 1444 - 468, lmSamePeriodSpend: 7593.87 - 1465 - 38 - 1494 - 468 }),
  v({ accountId: 'gcp-c', currency: 'INR', kind: 'untagged', service: 'Vertex AI', mtdSpend: 4227424.77, lmSamePeriodSpend: 5047821.73 }),
];

afterEach(cleanup);
beforeEach(() => {
  jest.clearAllMocks();
  windows.mockResolvedValue(WINDOWS);
  tagKeys.mockResolvedValue([
    k({ covered: 1531, valueCount: 2 }),
    k({ key: 'aws:eks:cluster-name', covered: 1134, valueCount: 2 }),
    k({ accountId: 'gcp-c', currency: 'INR', key: 'k8s-namespace', covered: 227459, valueCount: 2 }),
  ]);
  tagValues.mockResolvedValue(VALUES);
  // Unordered, as the server returns them.
  tagResources.mockResolvedValue([
    { accountId: 'aws-a', currency: 'USD', resourceId: 'db-2', resourceName: null, mtdSpend: 544 },
    { accountId: 'aws-a', currency: 'USD', resourceId: 'db-1', resourceName: 'orders-db', mtdSpend: 900 },
  ]);
});

describe('Allocation model', () => {
  const isCluster = (id: string) => id === 'k8s-b';

  it('totals the cloud bill per currency and leaves cluster accounts out', () => {
    const totals = cloudTotals(WINDOWS, isCluster);
    expect(totals.map((t) => [t.currency, t.mtd, t.accounts])).toEqual([
      ['USD', 6864.99, 1],
      ['INR', 4227424.77, 1],
    ]);
  });

  it('reads AWS keys without their prefix', () => {
    expect(tagKeyLabel('user:Environment')).toBe('Environment');
    expect(tagKeyLabel('k8s-namespace')).toBe('k8s-namespace');
  });

  it('gives each key its share of each currency, best covered first', async () => {
    const totals = cloudTotals(WINDOWS, isCluster);
    const coverage = buildKeyCoverage(await tagKeys(), totals);
    expect(coverage.map((c) => c.label)).toEqual(['Environment', 'k8s-namespace', 'aws:eks:cluster-name']);
    expect(coverage[0].byCurrency.USD.pct).toBeCloseTo((1531 / 6864.99) * 100);
    expect(coverage[2].provider).toBe(true);
    expect(defaultTagKey(coverage)).toBe('user:Environment');
  });

  it('splits a currency into its values and the spend without the key, adding up to the bill', () => {
    const [usd, inr] = buildSplit(VALUES, cloudTotals(WINDOWS, isCluster), 'Environment');
    expect(usd.rows.map((r) => r.label)).toEqual(['production', 'dev', 'No Environment tag']);
    expect(usd.rows.reduce((s, r) => s + r.mtd, 0)).toBeCloseTo(6864.99, 2);
    expect(usd.rows.reduce((s, r) => s + r.lm, 0)).toBeCloseTo(7593.87, 2);
    expect(usd.coveredPct).toBeCloseTo(((1479 + 52) / 6864.99) * 100);
    expect(usd.missing.map((m) => [m.service, m.named])).toEqual([
      ['AmazonRDS', true],
      ['ComputeSavingsPlans', true],
      ['Other services', false],
    ]);
    expect(inr.coveredPct).toBe(0);
    expect(inr.rows.map((r) => r.label)).toEqual(['No Environment tag']);
  });
});

describe('Allocation view', () => {
  const openAllocation = async () => {
    render(<SpendView />);
    fireEvent.click(await screen.findByText('Tags'));
  };

  it('opens on the best-covered key and reads cloud accounts only', async () => {
    await openAllocation();
    expect(await screen.findByText('Spend by Environment')).toBeInTheDocument();
    expect(tagKeys).toHaveBeenCalledWith({ accountIds: ['aws-a', 'gcp-c'], month: null });
    expect(tagValues).toHaveBeenCalledWith({ accountIds: ['aws-a', 'gcp-c'], tagKey: 'user:Environment', month: null });
    expect(replace).toHaveBeenCalledWith(expect.objectContaining({ query: { view: 'tags' }, hash: 'spend' }), undefined, { shallow: true });

    const split = document.getElementById('spend-tag-split') as HTMLElement;
    expect(within(split).getByText('production')).toBeInTheDocument();
    expect(within(split).getAllByText('No Environment tag')).toHaveLength(2);
    expect(within(split).getByText(/No INR account carries Environment/)).toBeInTheDocument();
    expect(screen.getByText('Provider')).toBeInTheDocument();
  });

  it('splits by another key when asked', async () => {
    await openAllocation();
    await screen.findByText('Spend by Environment');
    fireEvent.click(document.getElementById('spend-tag-split-aws:eks:cluster-name') as HTMLElement);
    await waitFor(() => expect(tagValues).toHaveBeenLastCalledWith({ accountIds: ['aws-a', 'gcp-c'], tagKey: 'aws:eks:cluster-name', month: null }));
  });

  it('opens the resources of a service without the key', async () => {
    await openAllocation();
    // AmazonRDS: the USD block comes first.
    fireEvent.click((await screen.findAllByRole('button', { name: /See resources/ }))[0]);
    expect(await screen.findByText('orders-db')).toBeInTheDocument();
    expect(screen.getByText('db-2')).toBeInTheDocument();
    const drawerRows = screen.getAllByRole('row').map((r) => r.textContent || '');
    expect(drawerRows.findIndex((t) => t.includes('orders-db'))).toBeLessThan(drawerRows.findIndex((t) => t.includes('db-2')));
    expect(tagResources).toHaveBeenCalledWith({ accountIds: ['aws-a', 'gcp-c'], tagKey: 'user:Environment', service: 'AmazonRDS', month: null });
    // ComputeSavingsPlans and Vertex AI have no resources to list.
    expect(screen.getAllByText(/billing lines with no resource/)).toHaveLength(2);
  });

  it('waits for the totals before picking a key, then reads its split once', async () => {
    let resolveWindows: (rows: SpendWindow[]) => void = () => {};
    windows.mockReturnValue(new Promise((resolve) => (resolveWindows = resolve)));
    await openAllocation();
    await waitFor(() => expect(tagKeys).toHaveBeenCalled());
    expect(tagValues).not.toHaveBeenCalled();
    resolveWindows(WINDOWS);
    expect(await screen.findByText('Spend by Environment')).toBeInTheDocument();
    expect(tagValues).toHaveBeenCalledTimes(1);
  });

  it("reads the split once for a new scope, never with the old scope's key", async () => {
    await openAllocation();
    expect(await screen.findByText('Spend by Environment')).toBeInTheDocument();
    tagValues.mockClear();
    fireEvent.click(screen.getByText('Production'));
    await waitFor(() => expect(tagKeys).toHaveBeenLastCalledWith({ accountIds: ['aws-a'], month: null }));
    await screen.findByText('Spend by Environment');
    await waitFor(() => expect(tagValues).toHaveBeenCalledTimes(1));
    expect(tagValues).toHaveBeenCalledWith({ accountIds: ['aws-a'], tagKey: 'user:Environment', month: null });
  });

  it('says so when coverage fails, and retries', async () => {
    tagKeys.mockRejectedValueOnce(new Error('boom'));
    await openAllocation();
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Spend by Environment')).toBeInTheDocument();
    expect(tagKeys).toHaveBeenCalledTimes(2);
  });
});
