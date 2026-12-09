import React from 'react';
import { render, screen } from '@testing-library/react';
import LastExecutedTime from '../LastExecutedTime';

const minutesAgo = (m: number) => new Date(Date.now() - m * 60_000).toISOString();

describe('LastExecutedTime', () => {
  beforeEach(() => {
    jest.useFakeTimers();
    jest.setSystemTime(new Date('2026-11-13T10:00:00Z'));
  });

  afterEach(() => {
    jest.useRealTimers();
  });

  it('shows the execution time when a run has executed', () => {
    render(<LastExecutedTime lastExecutedTime={minutesAgo(10)} lastScheduleTime={minutesAgo(2)} />);
    expect(screen.queryByTestId('auto-optimize-last-checked')).toBeNull();
    expect(screen.getByText('10m')).toBeInTheDocument();
  });

  it('shows when the schedule last checked if nothing has executed', () => {
    render(<LastExecutedTime lastExecutedTime={null} lastScheduleTime={minutesAgo(2)} />);
    expect(screen.getByTestId('auto-optimize-last-checked')).toHaveTextContent('Checked 2mago');
  });

  it('keeps an hours-long check time on one line', () => {
    render(<LastExecutedTime lastExecutedTime={null} lastScheduleTime={minutesAgo(192)} />);
    expect(screen.getByText('3h 12m')).toHaveStyle({ whiteSpace: 'nowrap' });
    expect(screen.getByText('Checked')).toHaveStyle({ color: 'var(--ds-gray-500)', fontSize: 'var(--ds-text-small)' });
  });

  it('shows a dash when the schedule has never run', () => {
    render(<LastExecutedTime lastExecutedTime={null} lastScheduleTime={null} />);
    expect(screen.queryByTestId('auto-optimize-last-checked')).toBeNull();
    expect(screen.getByText('-')).toBeInTheDocument();
  });
});
