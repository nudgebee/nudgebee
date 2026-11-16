import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import '@testing-library/jest-dom';
import MaintenanceScheduleEditor from '@components/triage/MaintenanceScheduleEditor';
import { serializeSchedule } from '@components/triage/maintenanceSchedule';
import type { MaintenanceSchedule } from '@api1/triage';

jest.mock('@utils/colors');

jest.mock('@mui/x-date-pickers/LocalizationProvider', () => ({
  LocalizationProvider: ({ children }: { children: React.ReactNode }) => <>{children}</>,
}));
jest.mock('@mui/x-date-pickers/AdapterDayjs', () => ({ AdapterDayjs: class {} }));
// Renders the widget's own input with the wall-clock value, so a change can be typed into it.
jest.mock('@mui/x-date-pickers/DateTimePicker', () => {
  // eslint-disable-next-line @typescript-eslint/no-var-requires
  const dayjs = require('dayjs');
  return {
    DateTimePicker: ({ value, onChange, renderInput }: any) =>
      renderInput({
        inputRef: { current: null },
        inputProps: { value: value ? value.format('YYYY-MM-DDTHH:mm') : '', onChange: (e: any) => onChange(dayjs(e.target.value)) },
        InputProps: {},
      }),
  };
});

const schedule: MaintenanceSchedule = { timezone: 'Asia/Dubai', windows: [{ days: ['sun'], start: '02:00', end: '06:00' }] };

describe('MaintenanceScheduleEditor', () => {
  it('adds a day when its chip is clicked; the payload keeps week order', () => {
    const onChange = jest.fn();
    render(<MaintenanceScheduleEditor value={schedule} onChange={onChange} />);

    fireEvent.click(screen.getByText('Mon'));

    const next = onChange.mock.calls[0][0];
    expect(next.windows[0].days).toEqual(['sun', 'mon']);
    expect(serializeSchedule(next).windows[0].days).toEqual(['mon', 'sun']);
  });

  it('removes a day when a selected chip is clicked', () => {
    const onChange = jest.fn();
    render(<MaintenanceScheduleEditor value={schedule} onChange={onChange} />);

    fireEvent.click(screen.getByText('Sun'));

    expect(onChange.mock.calls[0][0].windows[0].days).toEqual([]);
  });

  it('adds a window, and a lone window cannot be removed', () => {
    const onChange = jest.fn();
    render(<MaintenanceScheduleEditor value={schedule} onChange={onChange} />);

    expect(screen.getByRole('button', { name: 'Remove window 1' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: /Add window/ }));

    expect(onChange.mock.calls[0][0].windows).toHaveLength(2);
  });

  it('removes the chosen window', () => {
    const onChange = jest.fn();
    const two: MaintenanceSchedule = { ...schedule, windows: [schedule.windows[0], { days: ['sat'], start: '22:00', end: '01:00' }] };
    render(<MaintenanceScheduleEditor value={two} onChange={onChange} />);

    fireEvent.click(screen.getByRole('button', { name: 'Remove window 1' }));

    expect(onChange.mock.calls[0][0].windows).toEqual([{ days: ['sat'], start: '22:00', end: '01:00' }]);
  });

  it('says when a window ends the next day', () => {
    render(
      <MaintenanceScheduleEditor value={{ timezone: 'UTC', windows: [{ days: ['fri'], start: '22:00', end: '02:00' }] }} onChange={jest.fn()} />
    );
    expect(screen.getByText('Ends at 02:00 the next day')).toBeInTheDocument();
  });

  it('edits the start time', () => {
    const onChange = jest.fn();
    render(<MaintenanceScheduleEditor value={schedule} onChange={onChange} />);

    fireEvent.change(screen.getByDisplayValue('02:00'), { target: { value: '03:30' } });

    expect(onChange.mock.calls[0][0].windows[0]).toMatchObject({ start: '03:30', end: '06:00' });
  });

  describe('one-time mode', () => {
    const once: MaintenanceSchedule = { timezone: 'Asia/Dubai', once: { start: '2026-11-16T22:00', end: '2026-11-17T01:00' } };

    afterEach(() => jest.useRealTimers());

    it('starts in weekly mode for a weekly schedule', () => {
      render(<MaintenanceScheduleEditor value={schedule} onChange={jest.fn()} />);
      expect(screen.getByRole('radio', { name: 'Repeats weekly' })).toHaveAttribute('aria-checked', 'true');
      expect(screen.queryByTestId('maintenance-once')).not.toBeInTheDocument();
    });

    it('switching to one time starts now in the chosen zone for two hours and sends only `once`', () => {
      jest.useFakeTimers();
      jest.setSystemTime(new Date('2026-11-16T18:00:30Z'));
      const onChange = jest.fn();
      render(<MaintenanceScheduleEditor value={schedule} onChange={onChange} />);

      fireEvent.click(screen.getByRole('radio', { name: 'One time' }));

      const next = onChange.mock.calls[0][0];
      expect(next.once).toEqual({ start: '2026-11-16T22:00', end: '2026-11-17T00:00' });
      expect(serializeSchedule(next)).toEqual({ timezone: 'Asia/Dubai', once: { start: '2026-11-16T22:00', end: '2026-11-17T00:00' } });
    });

    it('shows a stored one-time window with its help text and no weekly rows', () => {
      render(<MaintenanceScheduleEditor value={once} onChange={jest.fn()} />);
      expect(screen.getByRole('radio', { name: 'One time' })).toHaveAttribute('aria-checked', 'true');
      expect(screen.getByDisplayValue('2026-11-16T22:00')).toBeInTheDocument();
      expect(screen.getByDisplayValue('2026-11-17T01:00')).toBeInTheDocument();
      expect(screen.getByTestId('maintenance-mode-help')).toHaveTextContent(/unplanned maintenance.*stops matching/);
      expect(screen.queryByTestId('maintenance-window-0')).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: /Add window/ })).not.toBeInTheDocument();
    });

    it('edits the end as a wall-clock value', () => {
      const onChange = jest.fn();
      render(<MaintenanceScheduleEditor value={once} onChange={onChange} />);

      fireEvent.change(screen.getByDisplayValue('2026-11-17T01:00'), { target: { value: '2026-11-17T03:30' } });

      expect(onChange.mock.calls[0][0].once).toEqual({ start: '2026-11-16T22:00', end: '2026-11-17T03:30' });
    });

    it('switching back to weekly drops `once` and keeps the weekly rows', () => {
      const onChange = jest.fn();
      render(<MaintenanceScheduleEditor value={{ ...once, windows: schedule.windows }} onChange={onChange} />);

      fireEvent.click(screen.getByRole('radio', { name: 'Repeats weekly' }));

      expect(onChange.mock.calls[0][0]).toEqual(schedule);
    });
  });
});
