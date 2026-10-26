import '@testing-library/jest-dom';
import { cleanup, render, renderHook, screen, waitFor } from '@testing-library/react';
import { ClusterLastMonthSpend, ClusterProjectedSpend } from '@components/k8s/common/ClusterSpendFigures';
import { useAccountSpendWindow } from '@hooks/useAccountSpendWindow';
import type { SpendWindow } from '@api1/spend-windows';

const listSpendWindows = jest.fn();
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: { listSpendWindows: (args: unknown) => listSpendWindows(args) },
}));

afterEach(cleanup);

const spendWindow = (overrides: Partial<SpendWindow> = {}): SpendWindow => ({
  accountId: 'k8s-dev',
  currency: 'USD',
  dataThrough: '2026-10-25',
  mtdSpend: 6,
  mtdCharges: 6,
  mtdAdjustments: 0,
  mtdCredits: 0,
  lmSamePeriodSpend: 700,
  lmFullSpend: 834,
  ytdSpend: null,
  runRateDaily: 0.2,
  projectedMonthEnd: 7,
  changeVsSamePeriodPct: -99,
  ...overrides,
});

const state = (window: SpendWindow | null, failed = false) => ({ window, loading: false, failed });

// The Optimize cards show the cluster's spend as the cluster summary does: last
// month as the figure, this month's projection beneath it. They used to show
// year-to-date spend labelled "/ mo", and year to date ÷ months as an average.
describe('cluster spend figures', () => {
  beforeEach(() => jest.useFakeTimers().setSystemTime(new Date(Date.UTC(2026, 9, 27, 12))));
  afterEach(() => jest.useRealTimers());

  it('shows last month and this month projected, through the last final day', () => {
    const { container } = render(
      <>
        <ClusterLastMonthSpend state={state(spendWindow())} />
        <ClusterProjectedSpend state={state(spendWindow())} />
      </>
    );
    expect(container.textContent).toContain('$834');
    expect(container.textContent).toContain('Projected October');
    expect(container.textContent).toContain('$7');
    expect(container.textContent).toContain('through 25 Oct');
    expect(container.textContent).not.toContain('/ mo');
  });

  it('says the month has no data yet instead of projecting $0', () => {
    render(<ClusterProjectedSpend state={state(spendWindow({ dataThrough: null, projectedMonthEnd: null }))} />);
    expect(screen.getByText('No October data yet')).toBeInTheDocument();
  });

  it('shows a dash and says spend failed, never $0', () => {
    const { container } = render(
      <>
        <ClusterLastMonthSpend state={state(null, true)} />
        <ClusterProjectedSpend state={state(null, true)} />
      </>
    );
    expect(container.textContent).toContain('—');
    expect(container.textContent).toContain("Couldn't load spend");
    expect(container.textContent).not.toContain('$0');
  });

  it('says there is no billing data for a cluster without any', () => {
    render(<ClusterProjectedSpend state={state(null)} />);
    expect(screen.getByText('No billing data yet')).toBeInTheDocument();
  });

  it('writes the figure in the cluster billing currency', () => {
    const { container } = render(<ClusterLastMonthSpend state={state(spendWindow({ currency: 'INR', lmFullSpend: 5000 }))} />);
    expect(container.textContent).toContain('₹');
  });
});

describe('useAccountSpendWindow', () => {
  beforeEach(() => listSpendWindows.mockReset());

  it('reads one account and keeps its main currency', async () => {
    listSpendWindows.mockResolvedValue([spendWindow({ currency: 'EUR', lmFullSpend: 1 }), spendWindow()]);
    const { result } = renderHook(() => useAccountSpendWindow('k8s-dev'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(listSpendWindows).toHaveBeenCalledWith({ accountIds: ['k8s-dev'] });
    expect(result.current.window?.currency).toBe('USD');
  });

  it('reports a failed request instead of an empty one', async () => {
    listSpendWindows.mockRejectedValue(new Error('denied'));
    const { result } = renderHook(() => useAccountSpendWindow('k8s-dev'));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current).toMatchObject({ window: null, failed: true });
  });

  it('never returns the previous cluster figures for the new one', async () => {
    listSpendWindows.mockResolvedValueOnce([spendWindow({ accountId: 'a', lmFullSpend: 100 })]).mockReturnValueOnce(new Promise(() => {}));
    const { result, rerender } = renderHook(({ id }) => useAccountSpendWindow(id), { initialProps: { id: 'a' } });
    await waitFor(() => expect(result.current.window?.lmFullSpend).toBe(100));
    rerender({ id: 'b' });
    expect(result.current).toMatchObject({ window: null, loading: true });
  });

  it('asks nothing for the demo account or when turned off', () => {
    renderHook(() => useAccountSpendWindow('demo'));
    renderHook(() => useAccountSpendWindow('k8s-dev', false));
    expect(listSpendWindows).not.toHaveBeenCalled();
  });
});
