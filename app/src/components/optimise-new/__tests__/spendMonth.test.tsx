import '@testing-library/jest-dom';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import SpendView from '@components/optimise-new/spend/SpendView';
import { spendMonth } from '@components/optimise-new/spend/spendMonth';
import { trendEnd } from '@components/optimise-new/spend/useSpendData';
import { monthLabel, previousMonths, samePeriodCaption, type SpendWindow } from '@api1/spend-windows';

// A router whose query follows replace(), so the month kept in the URL round-trips.
const mockRouter = { query: {} as Record<string, unknown>, listeners: new Set<() => void>() };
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
      const replace = (url: { query: Record<string, unknown> }) => {
        mockRouter.query = url.query;
        mockRouter.listeners.forEach((l) => l());
        return Promise.resolve(true);
      };
      return { push: jest.fn(), replace, query, pathname: '/optimise' };
    },
  };
});
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { TimeSeries: () => <div data-testid='trend-chart' /> } }));
jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ id, options = [], value, onSelect }: any) => (
    <select
      data-testid={id}
      value={value?.value || ''}
      onChange={(e) => onSelect(null, options.find((o: any) => o.value === e.target.value) || null)}
    >
      <option value=''>--</option>
      {options.map((o: any) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
    </select>
  ),
}));

const windows = jest.fn();
const daily = jest.fn();
const services = jest.fn();
const markers = jest.fn();
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: { getCloudAccounts: () => Promise.resolve([{ id: 'aws-a', account_name: 'aws-a', cloud_provider: 'AWS', account_env: 'prod' }]) },
}));
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: {
    listSpendWindows: (args: unknown) => windows(args),
    listDailySpend: (args: unknown) => daily(args),
    listSpendServices: (args: unknown) => services(args),
    listSpendServicesByName: () => Promise.resolve([]),
  },
}));
jest.mock('@api1/spend-anomaly', () => ({
  ...jest.requireActual('@api1/spend-anomaly'),
  listSpendAnomalyMarkers: (args: unknown) => markers(args),
}));
jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getRecommendationSavingsBreakdown: () => Promise.resolve([]),
    getRecommendationResolutionStatusTotals: () => Promise.resolve({}),
  },
}));

const w = (overrides: Partial<SpendWindow>): SpendWindow => ({
  accountId: 'aws-a',
  currency: 'USD',
  dataThrough: '2026-10-24',
  mtdSpend: 100,
  mtdCharges: 100,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 90,
  lmFullSpend: 120,
  ytdSpend: null,
  runRateDaily: 4,
  projectedMonthEnd: 130,
  changeVsSamePeriodPct: 11.1,
  ...overrides,
});

afterEach(cleanup);
beforeEach(() => {
  jest.clearAllMocks();
  mockRouter.query = {};
  daily.mockResolvedValue([]);
  services.mockResolvedValue([]);
  markers.mockResolvedValue([]);
});

describe('Spend month', () => {
  it('keeps the current month in its own words', () => {
    const current = spendMonth(null, new Date(Date.UTC(2026, 10, 2)));
    expect(current).toMatchObject({ key: null, closed: false, name: 'November', lastDay: null });
    expect(current.label).toMatchObject({
      spendTitle: 'Spend this month',
      column: 'This month',
      vsLong: 'vs same days last month',
      noData: 'No November data yet',
    });
  });

  it('names a closed month and the month before it', () => {
    const feb = spendMonth('2026-02');
    expect(feb).toMatchObject({ key: '2026-02', closed: true, name: 'February', previousName: 'January', lastDay: '2026-02-28' });
    expect(feb.label).toMatchObject({ spendTitle: 'Spend in Feb 2026', previousColumn: 'Jan 2026', vsShort: 'vs Jan 2026' });
    expect(spendMonth('2026-01').label.previousColumn).toBe('Dec 2025');
  });

  it('offers the twelve months before this one, newest first', () => {
    const months = previousMonths(12, new Date(Date.UTC(2026, 10, 2)));
    expect(months).toHaveLength(12);
    expect(months[0]).toBe('2026-10');
    expect(months[11]).toBe('2025-11');
    expect(monthLabel('2026-10')).toBe('Oct 2026');
  });

  it('compares a complete month with the whole month before it', () => {
    expect(samePeriodCaption('2026-09-30')).toBe('vs Aug');
    expect(samePeriodCaption('2026-02-28')).toBe('vs Jan');
    expect(samePeriodCaption('2026-10-24')).toBe('vs 1–24 Sep');
  });

  it('ends the trend on the day after a closed month, or today', () => {
    const today = new Date(Date.UTC(2026, 10, 2, 9));
    expect(trendEnd('2026-09', today).toISOString().slice(0, 10)).toBe('2026-10-01');
    expect(trendEnd(null, today)).toBe(today);
  });
});

describe('Spend tab month filter', () => {
  it('reads every spend band for the picked month and keeps savings current', async () => {
    const picked = previousMonths(12)[1];
    const label = monthLabel(picked);
    windows.mockImplementation(({ month }: { month?: string | null }) =>
      Promise.resolve([month ? w({ dataThrough: spendMonth(month).lastDay, projectedMonthEnd: 100, changeVsSamePeriodPct: -16.7 }) : w({})])
    );
    render(<SpendView />);

    expect(await screen.findByText('Projected month end')).toBeInTheDocument();
    expect(screen.getAllByText('Spend this month').length).toBeGreaterThan(0);
    expect(windows).toHaveBeenLastCalledWith({ accountIds: ['aws-a'], month: null });
    expect(markers).toHaveBeenCalledTimes(1);

    fireEvent.change(screen.getByTestId('spend-month-filter'), { target: { value: picked } });

    await waitFor(() => expect(screen.queryByText('Projected month end')).not.toBeInTheDocument());
    expect(screen.getAllByText(`Spend in ${label}`).length).toBeGreaterThan(0);
    expect(windows).toHaveBeenLastCalledWith({ accountIds: ['aws-a'], month: picked });
    expect(services).toHaveBeenLastCalledWith({ accountIds: ['aws-a'], month: picked });
    const [y, m] = picked.split('-').map(Number);
    expect(daily).toHaveBeenLastCalledWith(expect.objectContaining({ to: new Date(Date.UTC(y, m, 1)).toISOString().slice(0, 10) }));
    expect(markers).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.getByText(/open now · USD per month/)).toBeInTheDocument());
  });
});
