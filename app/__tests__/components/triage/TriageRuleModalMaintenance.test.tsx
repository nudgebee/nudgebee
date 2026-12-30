import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';

jest.mock('@utils/colors');
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn(), info: jest.fn() } }));
jest.mock('@shared/widgets/CustomDateTimePicker', () => ({ __esModule: true, default: () => <div data-testid='date-picker' /> }));
jest.mock('@api1/triage', () => ({
  __esModule: true,
  default: {
    createTriageRule: jest.fn(),
    updateTriageRule: jest.fn(),
    previewTriageRule: jest.fn(),
    listTriageSources: jest.fn(() => Promise.resolve([])),
  },
}));

import TriageRuleModal from '@components/triage/TriageRuleModal';

const apiTriage = require('@api1/triage').default;
const { toast } = require('@ui/Toast');

const schedule = { timezone: 'Asia/Dubai', windows: [{ days: ['sun'], start: '02:00', end: '06:00' }] };

describe('TriageRuleModal — maintenance window', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiTriage.createTriageRule.mockResolvedValue({ success: true });
    apiTriage.updateTriageRule.mockResolvedValue({ success: true });
  });

  it('creates a maintenance rule with its schedule and without apply-to-existing', async () => {
    render(<TriageRuleModal open handleClose={jest.fn()} accountId='acc-1' isCreate />);

    fireEvent.click(screen.getByRole('tab', { name: 'Maintenance window' }));
    const consequences = await screen.findByTestId('maintenance-consequences');
    expect(consequences).toHaveTextContent('do not send notifications');
    expect(consequences).toHaveTextContent('Alerts after the window notify normally');
    expect(consequences).not.toHaveTextContent('P3');
    expect(screen.queryByText('Apply this rule to existing events')).not.toBeInTheDocument();

    fireEvent.change(screen.getByPlaceholderText('e.g., Suppress maintenance alerts'), { target: { value: 'Site X patching' } });
    fireEvent.change(screen.getByPlaceholderText('env:production,team:platform'), { target: { value: 'group:Site X' } });
    fireEvent.click(screen.getByText('Sat'));
    fireEvent.click(screen.getByText('Create Rule'));

    await waitFor(() => expect(apiTriage.createTriageRule).toHaveBeenCalled());
    const payload = apiTriage.createTriageRule.mock.calls[0][0];
    expect(payload).toMatchObject({
      rule_type: 'maintenance_window',
      action: 'pause_notifications',
      apply_to_existing: false,
      match_labels: '{"group":"Site X"}',
    });
    expect(payload.schedule.windows).toEqual([{ days: ['sat', 'sun'], start: '02:00', end: '06:00' }]);
    expect(typeof payload.schedule.timezone).toBe('string');
  });

  it('refuses to save a window with no days', async () => {
    render(<TriageRuleModal open handleClose={jest.fn()} accountId='acc-1' isCreate />);

    fireEvent.click(screen.getByRole('tab', { name: 'Maintenance window' }));
    fireEvent.change(screen.getByPlaceholderText('e.g., Suppress maintenance alerts'), { target: { value: 'x' } });
    fireEvent.change(screen.getByPlaceholderText('env:production,team:platform'), { target: { value: 'group:a' } });
    fireEvent.click(await screen.findByText('Sun'));
    fireEvent.click(screen.getByText('Create Rule'));

    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('pick at least one day'));
    expect(apiTriage.createTriageRule).not.toHaveBeenCalled();
  });

  it('editing a maintenance rule locks the type and keeps the schedule', async () => {
    const rule = {
      id: 'mw-1',
      name: 'Site X patching',
      rule_type: 'maintenance_window',
      action: 'pause_notifications',
      priority: 50,
      enabled: true,
      match_labels: '{"group":"Site X"}',
      schedule,
      is_editable: true,
      can_override: false,
      match_count: 0,
      created_at: '',
      updated_at: '',
    };
    render(<TriageRuleModal open handleClose={jest.fn()} accountId='acc-1' isCreate={false} rule={rule} />);

    expect(screen.getByRole('tab', { name: 'Suppression' })).toHaveAttribute('aria-disabled', 'true');
    fireEvent.click(screen.getByText('Save Changes'));

    await waitFor(() => expect(apiTriage.updateTriageRule).toHaveBeenCalled());
    expect(apiTriage.updateTriageRule.mock.calls[0][0]).toMatchObject({ rule_id: 'mw-1', rule_type: 'maintenance_window', schedule });
  });

  const onceRule = (once: { start: string; end: string }) => ({
    id: 'mw-2',
    name: 'Emergency DB patch',
    rule_type: 'maintenance_window',
    action: 'pause_notifications',
    priority: 50,
    enabled: true,
    match_labels: '{"group":"Site X"}',
    schedule: { timezone: 'Asia/Dubai', once },
    is_editable: true,
    can_override: false,
    match_count: 0,
    created_at: '',
    updated_at: '',
  });

  it('editing a one-time rule opens in one-time mode and saves only `once`', async () => {
    const once = { start: '2099-01-01T10:00', end: '2099-01-01T12:00' };
    render(<TriageRuleModal open handleClose={jest.fn()} accountId='acc-1' isCreate={false} rule={onceRule(once)} />);

    expect(screen.getByRole('radio', { name: 'One time' })).toHaveAttribute('aria-checked', 'true');
    fireEvent.click(screen.getByText('Save Changes'));

    await waitFor(() => expect(apiTriage.updateTriageRule).toHaveBeenCalled());
    expect(apiTriage.updateTriageRule.mock.calls[0][0].schedule).toEqual({ timezone: 'Asia/Dubai', once });
  });

  it('refuses to save a one-time window that has already ended', async () => {
    render(
      <TriageRuleModal
        open
        handleClose={jest.fn()}
        accountId='acc-1'
        isCreate={false}
        rule={onceRule({ start: '2020-01-01T10:00', end: '2020-01-01T12:00' })}
      />
    );
    fireEvent.click(screen.getByText('Save Changes'));

    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('The end must be in the future'));
    expect(apiTriage.updateTriageRule).not.toHaveBeenCalled();
  });

  it('editing another rule type cannot turn it into a maintenance window', () => {
    const rule = {
      id: 'r-1',
      name: 'Suppress dev',
      rule_type: 'suppression',
      action: 'suppress',
      priority: 10,
      enabled: true,
      match_namespace: 'dev',
      is_editable: true,
      can_override: false,
      match_count: 0,
      created_at: '',
      updated_at: '',
    };
    render(<TriageRuleModal open handleClose={jest.fn()} accountId='acc-1' isCreate={false} rule={rule} />);
    expect(screen.getByRole('tab', { name: 'Maintenance window' })).toHaveAttribute('aria-disabled', 'true');
  });
});
