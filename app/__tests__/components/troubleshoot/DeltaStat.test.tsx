import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import '@testing-library/jest-dom';
import { DeltaStat } from '@components/troubleshoot/analytics/TroubleshootAnalytics';

// Mock next/router since TroubleshootAnalytics imports useRouter
jest.mock('next/router', () => ({
  useRouter: () => ({
    push: jest.fn(),
    replace: jest.fn(),
    pathname: '/troubleshoot',
    query: {},
  }),
}));

// Mock TimeSeriesChart in case canvas/chart libraries aren't loaded in JSDOM
jest.mock('@components/common/charts/TimeSeriesChart', () => () => <div data-testid='time-series-chart' />);

describe('DeltaStat', () => {
  it('renders "new" when previous is 0 and current > 0', () => {
    render(<DeltaStat label='Investigations' value={5} previous={0} />);
    expect(screen.getByText('Investigations')).toBeInTheDocument();
    expect(screen.getByText('5')).toBeInTheDocument();
    expect(screen.getByText(/new/i)).toBeInTheDocument();
    expect(screen.getByText(/vs previous 0/i)).toBeInTheDocument();
  });

  it('renders "no change" when previous is 0 and current is 0', () => {
    render(<DeltaStat label='Investigations' value={0} previous={0} />);
    expect(screen.getByText('Investigations')).toBeInTheDocument();
    expect(screen.getByText('0')).toBeInTheDocument();
    expect(screen.getByText(/no change/i)).toBeInTheDocument();
    expect(screen.getByText(/vs previous 0/i)).toBeInTheDocument();
  });

  it('renders "no change" when previous > 0 and current equals previous (delta = 0)', () => {
    render(<DeltaStat label='Investigations' value={10} previous={10} />);
    expect(screen.getByText('10')).toBeInTheDocument();
    expect(screen.getByText(/no change/i)).toBeInTheDocument();
    expect(screen.getByText(/vs previous 10/i)).toBeInTheDocument();
  });

  it('renders formatted delta and percentage when previous > 0 and current > previous', () => {
    render(<DeltaStat label='Investigations' value={15} previous={10} />);
    expect(screen.getByText('15')).toBeInTheDocument();
    expect(screen.getByText(/5 \(50%\)/)).toBeInTheDocument();
    expect(screen.getByText(/vs previous 10/i)).toBeInTheDocument();
  });

  it('renders formatted delta and percentage when previous > 0 and current < previous', () => {
    render(<DeltaStat label='Investigations' value={5} previous={10} />);
    expect(screen.getByText('5')).toBeInTheDocument();
    expect(screen.getByText(/5 \(50%\)/)).toBeInTheDocument();
    expect(screen.getByText(/vs previous 10/i)).toBeInTheDocument();
  });

  it('calls onClick when clicked', () => {
    const handleClick = jest.fn();
    render(<DeltaStat label='Clickable' value={10} previous={5} onClick={handleClick} />);
    fireEvent.click(screen.getByText('Clickable'));
    expect(handleClick).toHaveBeenCalledTimes(1);
  });
});
