import React from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import AutoOptimizeStatusDialog from '@components/autopilot/AutoOptimizeStatusDialog';
import apiAutoPilot from '@api1/autoPilot';
import { toast } from '@ui/Toast';

jest.mock('@api1/autoPilot', () => ({ __esModule: true, default: { updateAutoPilotStatus: jest.fn() } }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

const update = apiAutoPilot.updateAutoPilotStatus as jest.Mock;
const rule = (status: string, attributes = {}) => ({ id: 'r', name: 'rule-1', account_id: 'a', category: 'vertical_rightsize', status, attributes });
const open = (props: any) => {
  const onClose = jest.fn();
  const onChanged = jest.fn();
  render(<AutoOptimizeStatusDialog open onClose={onClose} onChanged={onChanged} {...props} />);
  return { onClose, onChanged };
};
const confirm = () => fireEvent.click(document.getElementById('confirm-toggle-autopilot') as HTMLElement);

describe('AutoOptimizeStatusDialog', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    update.mockResolvedValue({ data: {} });
  });

  it('selects the remembered Dry Run and enables in it', async () => {
    const { onChanged, onClose } = open({ rule: rule('Disabled', { dry_run: true }) });
    expect(await screen.findByLabelText(/Enable in Dry Run/)).toBeChecked();
    confirm();
    await waitFor(() => expect(update).toHaveBeenCalledWith('r', 'a', 'Dryrun', false));
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(onClose).toHaveBeenCalled();
  });

  it('takes a remembered dry run live only when live is picked', async () => {
    open({ rule: rule('Disabled', { dry_run: true }) });
    fireEvent.click(await screen.findByLabelText(/Enable live/));
    confirm();
    await waitFor(() => expect(update).toHaveBeenCalledWith('r', 'a', 'Active', true));
  });

  it('selects live for a rule with no remembered Dry Run', async () => {
    open({ rule: rule('Disabled') });
    expect(await screen.findByLabelText(/Enable live/)).toBeChecked();
  });

  it('says live changes wait for approval when they do', async () => {
    open({ rule: rule('Disabled', { require_approval: true }) });
    expect(await screen.findByText('Changes are applied after approval')).toBeInTheDocument();
  });

  it('does not promise approval on a remembered Dry Run that stores a stale value', async () => {
    open({ rule: rule('Disabled', { dry_run: true, require_approval: true }) });
    expect(await screen.findByText('Changes real workloads')).toBeInTheDocument();
    expect(screen.queryByText('Changes are applied after approval')).not.toBeInTheDocument();
  });

  it('warns that going live applies changes on a Dry Run rule that stores a stale value', async () => {
    open({ rule: rule('Dryrun', { require_approval: true }), goLive: true });
    expect(await screen.findByText('This rule will start changing real workloads on its next run.')).toBeInTheDocument();
  });

  it('asks before going live and sends the explicit request', async () => {
    open({ rule: rule('Dryrun'), goLive: true });
    expect(await screen.findByText('This rule will start changing real workloads on its next run.')).toBeInTheDocument();
    confirm();
    await waitFor(() => expect(update).toHaveBeenCalledWith('r', 'a', 'Active', true));
  });

  it('disables a running dry run', async () => {
    open({ rule: rule('Dryrun') });
    confirm();
    await waitFor(() => expect(update).toHaveBeenCalledWith('r', 'a', 'Disabled', false));
  });

  it('shows the server message and stays open on a refusal', async () => {
    update.mockResolvedValue({ data: { errors: [{ message: '"other" is already live on this workload. Disable it first.' }] } });
    const { onClose, onChanged } = open({ rule: rule('Dryrun'), goLive: true });
    confirm();
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('"other" is already live on this workload. Disable it first.'));
    expect(onClose).not.toHaveBeenCalled();
    expect(onChanged).not.toHaveBeenCalled();
  });
});
