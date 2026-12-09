import * as React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import { CostOverTime } from '../cost-analyser/components/CostOverTime';

jest.mock('@ui/Chart', () => {
  const Chart = () => null;
  Chart.TimeSeries = () => <div data-testid='chart-stub' />;
  return { __esModule: true, default: Chart };
});
jest.mock('@shared/tables/CustomTable', () => ({ __esModule: true, default: () => null }));

const base = { timeSeries: null, granularity: 'day' as const, startDate: '2026-10-19', endDate: '2026-10-19' };

describe('CostOverTime way-back button', () => {
  it('offers a way back to the range the chart was drilled in from and calls it on click', () => {
    const onReset = jest.fn();
    render(<CostOverTime {...base} periodReset={{ label: 'Back to Oct 19 – Oct 25', onReset }} />);
    fireEvent.click(screen.getByRole('button', { name: 'Back to Oct 19 – Oct 25' }));
    expect(onReset).toHaveBeenCalledTimes(1);
  });

  it('shows no way-back button when the range was not drilled into', () => {
    render(<CostOverTime {...base} />);
    expect(screen.queryByRole('button', { name: /^Back to/ })).toBeNull();
  });
});
