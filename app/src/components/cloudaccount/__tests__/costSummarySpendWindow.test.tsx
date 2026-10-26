import '@testing-library/jest-dom';
import { cleanup, render, screen } from '@testing-library/react';
import { CloudCostSummary } from '@components/cloudaccount/CloudCostSummary';
import type { SpendWindow } from '@api1/spend-windows';

jest.mock('@shared/charts/DoughnutChart', () => ({
  __esModule: true,
  default: ({ displayValue }: { displayValue: string }) => <div data-testid='savings-doughnut'>{displayValue}</div>,
}));

afterEach(cleanup);

const spendWindow = (overrides: Partial<SpendWindow> = {}): SpendWindow => ({
  accountId: 'acct-1',
  currency: 'USD',
  dataThrough: '2026-10-25',
  mtdSpend: 4059,
  mtdCharges: 4732,
  mtdAdjustments: -673,
  mtdCredits: -4059,
  lmSamePeriodSpend: 4585,
  lmFullSpend: 5396,
  ytdSpend: null,
  runRateDaily: 167,
  projectedMonthEnd: 5058,
  changeVsSamePeriodPct: -11.5,
  ...overrides,
});

// The card reads spend_windows_v2: spend is charges plus adjustments, before
// credits, and the forecast is the server's projection, so it agrees with Home,
// the Summary rail and the cluster summary.
describe('CloudCostSummary from spend windows', () => {
  it('shows spend and the server projection, and no "Net spend" line', () => {
    const { container } = render(<CloudCostSummary clusterSummary={{ spend_window: spendWindow() }} currencySymbol='$' />);
    const text = container.textContent || '';
    expect(text).toContain('$5,058');
    expect(text).toContain('Last month:');
    expect(text).toContain('$5,396');
    expect(text).toContain('$4,059');
    expect(text).toContain('Through 25 Oct');
    expect(text).not.toContain('Net spend');
  });

  it('names charges, adjustments and credits, and does not deduct the credits', () => {
    render(<CloudCostSummary clusterSummary={{ spend_window: spendWindow() }} currencySymbol='$' />);
    expect(screen.getByText('This month, before credits')).toBeInTheDocument();
    expect(screen.getByText(/^Charges:/)).toHaveTextContent('Charges: $4,732');
    expect(screen.getByText(/^Discounts and adjustments:/)).toHaveTextContent('-$673');
    expect(screen.getByText(/^Credits \(not deducted\):/)).toHaveTextContent('-$4,059');
  });

  it('leaves the breakdown out when spend is all charges', () => {
    render(<CloudCostSummary clusterSummary={{ spend_window: spendWindow({ mtdAdjustments: 0, mtdCredits: 0 }) }} currencySymbol='$' />);
    expect(screen.queryByText('This month, before credits')).not.toBeInTheDocument();
  });

  it('says the month has no final day yet instead of showing $0', () => {
    const empty = spendWindow({
      dataThrough: null,
      mtdSpend: 0,
      mtdCharges: 0,
      mtdAdjustments: 0,
      mtdCredits: 0,
      runRateDaily: null,
      projectedMonthEnd: null,
    });
    const { container } = render(<CloudCostSummary clusterSummary={{ spend_window: empty }} currencySymbol='$' />);
    expect(screen.getByText(/^No \w+ data yet$/)).toBeInTheDocument();
    expect(container.textContent).not.toContain('$0');
  });

  it('says spend could not be loaded when the request failed', () => {
    const { container } = render(<CloudCostSummary clusterSummary={{ spend_window: null, spend_unavailable: true }} currencySymbol='$' />);
    expect(screen.getAllByText("Couldn't load spend")).toHaveLength(2);
    expect(container.textContent).not.toContain('$0');
  });

  it("labels the figures with the row's own currency, not the account-level lookup", () => {
    const { container } = render(<CloudCostSummary clusterSummary={{ spend_window: spendWindow({ currency: 'INR' }) }} currencySymbol='$' />);
    expect(container.textContent).toContain('\u20b94,059');
    expect(container.textContent).not.toContain('$4,059');
  });

  it('keeps the direction of the change when last month was negative', () => {
    // -100 to 50 is up 150%, not down.
    const { container } = render(
      <CloudCostSummary clusterSummary={{ spend_window: spendWindow({ lmFullSpend: -100, projectedMonthEnd: 50 }) }} currencySymbol='$' />
    );
    expect(container.textContent).toContain('150');
  });

  it('sizes the savings share against the projected month as an annual run rate', () => {
    // $500/mo savings over a $5,000 projected month: 6,000 / 60,000 = 10%.
    render(
      <CloudCostSummary
        clusterSummary={{
          spend_window: spendWindow({ projectedMonthEnd: 5000 }),
          recommendation_aggregate: { aggregate: { sum: { estimated_savings: 500 } } },
        }}
        currencySymbol='$'
      />
    );
    expect(screen.getByTestId('savings-doughnut')).toHaveTextContent('10');
  });
});
