import React from 'react';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import '@testing-library/jest-dom';
import { ReactFlowProvider } from 'reactflow';
import ApprovalSkipPanel, { APPROVAL_SKIP_REASONS, describeApprovalSkipChange, ranWithoutApprovalText } from '../ApprovalSkipPanel';
import ActionNode from '@components/workflow/nodes/ActionNode';
import apiWorkflow from '@api1/workflow';
import { hasDeleteAccess, hasFeatureAccessForAccount, isSuperAdmin, isTenantAdmin } from '@lib/auth';
import { toast } from '@ui/Toast';

jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: { checkApprovalSkip: jest.fn(), updateApprovalSkip: jest.fn() },
}));
jest.mock('@lib/auth', () => ({
  isTenantAdmin: jest.fn(() => false),
  isSuperAdmin: jest.fn(() => false),
  hasDeleteAccess: jest.fn(() => true),
  hasFeatureAccessForAccount: jest.fn(() => Promise.resolve(true)),
}));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

const api = apiWorkflow as unknown as { checkApprovalSkip: jest.Mock; updateApprovalSkip: jest.Mock };

const mark = {
  task_id: 'approve',
  gated_task_id: 'scale',
  answer: 'approve',
  undo: 'Scale back to 3 replicas.',
  clean_runs: 3,
  allowed_by: 'u-1',
  allowed_by_name: 'Asha Rao',
  allowed_at: '2026-11-12T10:00:00Z',
};

const change = {
  step_id: 'scale',
  kind: 'Deployment',
  namespace: 'shop',
  name: 'checkout',
  direction: 'up',
  change_to: 5,
  limit: 10,
  pull_request: false,
};

const check = (over: Record<string, any> = {}) => ({
  data: { task_id: 'approve', clean_runs: 3, required_runs: 3, eligible: true, reasons: [], skip: null, change, ...over },
});

const failed = (message: string) => ({ data: null, errors: [{ message }] });

/** Renders the panel and waits for the account's flag to resolve on. */
const renderPanel = async (props: Record<string, any> = {}) => {
  const onSkipChange = jest.fn();
  const utils = render(<ApprovalSkipPanel accountId='acc-1' workflowId='wf-1' taskId='approve' onSkipChange={onSkipChange} {...props} />);
  await screen.findByText('Run without approval');
  return { ...utils, onSkipChange };
};

/** Checks, writes an undo note, and opens the confirmation. */
const openConfirm = async () => {
  fireEvent.click(screen.getByRole('button', { name: 'Check' }));
  fireEvent.change(await screen.findByTestId('approval-skip-undo-input'), { target: { value: '  Scale back to 3 replicas.  ' } });
  fireEvent.click(screen.getByRole('button', { name: 'Mark' }));
  return screen.findByTestId('approval-skip-confirm');
};

beforeEach(() => {
  jest.clearAllMocks();
  (hasDeleteAccess as jest.Mock).mockReturnValue(true);
  (isTenantAdmin as jest.Mock).mockReturnValue(false);
  (isSuperAdmin as jest.Mock).mockReturnValue(false);
  (hasFeatureAccessForAccount as jest.Mock).mockResolvedValue(true);
});

describe('ApprovalSkipPanel', () => {
  it('does not check on open, then shows the clean runs and every reason in plain words', async () => {
    api.checkApprovalSkip.mockResolvedValue(check({ clean_runs: 1, eligible: false, reasons: ['too_few_clean_runs', 'draft_differs'] }));
    await renderPanel();
    expect(api.checkApprovalSkip).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    expect(await screen.findByText('1 of 3 clean runs')).toBeInTheDocument();
    expect(api.checkApprovalSkip).toHaveBeenCalledWith('acc-1', 'wf-1', 'approve');
    expect(screen.getByTestId('approval-skip-reason-too_few_clean_runs')).toHaveTextContent('Only runs still kept in the run history count.');
    expect(screen.getByTestId('approval-skip-reason-draft_differs')).toHaveTextContent('Publish it first.');
    expect(screen.queryByRole('button', { name: 'Mark' })).toBeNull();
  });

  it('has a sentence for every reason code the server sends', () => {
    const codes = [
      'feature_off',
      'agent_automation',
      'not_published',
      'draft_differs',
      'not_approval_step',
      'nested_step',
      'options_not_fixed',
      'no_change_step',
      'several_change_steps',
      'other_change',
      'templated_steps',
      'condition_not_simple',
      'delete_step',
      'not_limited_step',
      'matrix',
      'templated_target',
      'other_account',
      'no_limit',
      'too_few_clean_runs',
    ];
    expect(Object.keys(APPROVAL_SKIP_REASONS).sort()).toEqual([...codes].sort());
  });

  it('marks an eligible step only once an undo note is written', async () => {
    api.checkApprovalSkip.mockResolvedValue(check());
    api.updateApprovalSkip.mockResolvedValue({ data: mark });
    const { onSkipChange } = await renderPanel();

    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    const markBtn = await screen.findByRole('button', { name: 'Mark' });
    expect(markBtn).toBeDisabled();

    fireEvent.change(screen.getByTestId('approval-skip-undo-input'), { target: { value: '  Scale back to 3 replicas.  ' } });
    expect(markBtn).toBeEnabled();
    fireEvent.click(markBtn);
    expect(api.updateApprovalSkip).not.toHaveBeenCalled();
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Mark' }));

    await waitFor(() => expect(onSkipChange).toHaveBeenCalledWith('approve', mark));
    expect(api.updateApprovalSkip).toHaveBeenCalledWith('acc-1', 'wf-1', 'approve', true, 'Scale back to 3 replicas.');
  });

  it('refuses an undo note over 1000 characters', async () => {
    api.checkApprovalSkip.mockResolvedValue(check());
    await renderPanel();
    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    const markBtn = await screen.findByRole('button', { name: 'Mark' });
    fireEvent.change(screen.getByTestId('approval-skip-undo-input'), { target: { value: 'x'.repeat(1001) } });
    expect(markBtn).toBeDisabled();
    expect(screen.getByText('At most 1000 characters.')).toBeInTheDocument();
  });

  it('shows a mark with who allowed it, the undo note, and removes it', async () => {
    api.updateApprovalSkip.mockResolvedValue({ data: null });
    const { onSkipChange } = await renderPanel({ skip: mark });

    expect(screen.getByText('Runs without approval, allowed by Asha Rao on 12 Nov 2026')).toBeInTheDocument();
    expect(screen.getByText('Scale back to 3 replicas.')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(onSkipChange).toHaveBeenCalledWith('approve', null));
    expect(api.updateApprovalSkip).toHaveBeenCalledWith('acc-1', 'wf-1', 'approve', false);
  });

  it('drops a mark the check finds gone', async () => {
    api.checkApprovalSkip.mockResolvedValue(check({ eligible: false, reasons: ['draft_differs'], skip: null }));
    const { onSkipChange } = await renderPanel({ skip: mark });
    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    await waitFor(() => expect(onSkipChange).toHaveBeenCalledWith('approve', null));
  });

  it('shows the section to a non-admin but lets them do nothing', async () => {
    (hasDeleteAccess as jest.Mock).mockReturnValue(false);
    await renderPanel({ skip: mark });
    expect(screen.getByText('Run without approval')).toBeInTheDocument();
    expect(screen.getByText('Only an account admin can check or change this.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Check' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Remove' })).toBeDisabled();
  });

  it('lets a tenant admin act on any account', async () => {
    (hasDeleteAccess as jest.Mock).mockReturnValue(false);
    (isTenantAdmin as jest.Mock).mockReturnValue(true);
    await renderPanel();
    expect(screen.getByRole('button', { name: 'Check' })).toBeEnabled();
  });

  it('says the feature is not enabled when the flag is off, and nothing else', async () => {
    api.checkApprovalSkip.mockResolvedValue(check({ clean_runs: 0, eligible: false, reasons: ['feature_off'] }));
    await renderPanel();
    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    expect(await screen.findByTestId('approval-skip-feature-off')).toHaveTextContent('Not enabled for this account');
    expect(screen.queryByText(/clean runs/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Mark' })).toBeNull();
  });

  it('asks before marking, saying what will change with nobody approving, and the undo note', async () => {
    api.checkApprovalSkip.mockResolvedValue(check());
    await renderPanel();
    const confirm = await openConfirm();
    expect(confirm).toHaveTextContent('scale will scale Deployment shop/checkout up to 5 replicas (never above 10) with no person approving.');
    expect(confirm).toHaveTextContent('To undo the change: Scale back to 3 replicas.');

    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByTestId('approval-skip-confirm')).toBeNull());
    expect(api.updateApprovalSkip).not.toHaveBeenCalled();
  });

  it('shows nothing when the feature is off for the account', async () => {
    (hasFeatureAccessForAccount as jest.Mock).mockResolvedValue(false);
    const { container } = render(<ApprovalSkipPanel accountId='acc-1' workflowId='wf-1' taskId='approve' />);
    await waitFor(() => expect(hasFeatureAccessForAccount).toHaveBeenCalledWith('AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL', 'acc-1'));
    expect(container).toBeEmptyDOMElement();
    expect(api.checkApprovalSkip).not.toHaveBeenCalled();
  });

  it('still shows a mark when the feature is off, so it can be removed', async () => {
    (hasFeatureAccessForAccount as jest.Mock).mockResolvedValue(false);
    render(<ApprovalSkipPanel accountId='acc-1' workflowId='wf-1' taskId='approve' skip={mark} />);
    expect(screen.getByRole('button', { name: 'Remove' })).toBeEnabled();
  });

  it('drops a check and its undo note when the workflow is saved or published', async () => {
    api.checkApprovalSkip.mockResolvedValue(check());
    const { rerender } = await renderPanel({ definitionVersion: 'v1' });
    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    fireEvent.change(await screen.findByTestId('approval-skip-undo-input'), { target: { value: 'Scale back.' } });

    rerender(<ApprovalSkipPanel accountId='acc-1' workflowId='wf-1' taskId='approve' definitionVersion='v2' />);
    expect(screen.queryByTestId('approval-skip-result')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Mark' })).toBeNull();
  });

  it('says so when a check fails', async () => {
    api.checkApprovalSkip.mockResolvedValue(failed('workflow not found'));
    await renderPanel();
    fireEvent.click(screen.getByRole('button', { name: 'Check' }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('workflow not found'));
    expect(screen.queryByTestId('approval-skip-result')).toBeNull();
  });

  it('says so when marking fails, and keeps the check', async () => {
    api.checkApprovalSkip.mockResolvedValue(check());
    api.updateApprovalSkip.mockResolvedValue(failed('the step changed since it was checked'));
    const { onSkipChange } = await renderPanel();
    await openConfirm();
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Mark' }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('the step changed since it was checked'));
    expect(onSkipChange).not.toHaveBeenCalled();
    expect(screen.getByTestId('approval-skip-result')).toBeInTheDocument();
  });

  it('says so when removing fails, and keeps the mark', async () => {
    api.updateApprovalSkip.mockResolvedValue(failed('permission denied'));
    const { onSkipChange } = await renderPanel({ skip: mark });
    fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('permission denied'));
    expect(onSkipChange).not.toHaveBeenCalled();
    expect(screen.getByTestId('approval-skip-marked')).toBeInTheDocument();
  });
});

describe('describeApprovalSkipChange', () => {
  it('names the step, what it scales, by or to how much, and its limit', () => {
    expect(describeApprovalSkipChange({ ...change, direction: 'down', change_to: null, change_by: 1, limit: 2, pull_request: true } as any)).toBe(
      'scale will open a pull request to scale Deployment shop/checkout down by 1 replica (never below 2) with no person approving.'
    );
    expect(describeApprovalSkipChange(null)).toBe('The step after this approval will make its change with no person approving.');
  });
});

describe('approval node pill', () => {
  const renderNode = (data: Record<string, any>) =>
    render(
      <ReactFlowProvider>
        <ActionNode
          id='approve'
          data={{ label: 'Approval', taskConfig: { id: 'approve', type: 'core.approval' }, ...data }}
          isConnectable
          selected={false}
        />
      </ReactFlowProvider>
    );

  it('reads "Runs without approval" on a marked approval node only', () => {
    const { unmount } = renderNode({ runsWithoutApproval: true });
    expect(screen.getByText('Runs without approval')).toBeInTheDocument();
    unmount();
    renderNode({});
    expect(screen.queryByText('Runs without approval')).toBeNull();
  });
});

describe('ranWithoutApprovalText', () => {
  it('reads who allowed it and when, only for an approval that answered itself', () => {
    const output = { status: 'approve', approver: '', ran_without_approval: true, allowed_by_name: 'Asha Rao', allowed_at: '2026-11-12T10:00:00Z' };
    expect(ranWithoutApprovalText(output)).toBe('Ran without approval, allowed by Asha Rao on 12 Nov 2026');
    expect(ranWithoutApprovalText(JSON.stringify(output))).toBe('Ran without approval, allowed by Asha Rao on 12 Nov 2026');
    expect(ranWithoutApprovalText({ status: 'approve', approver: 'asha@example.com' })).toBeNull();
    expect(ranWithoutApprovalText(null)).toBeNull();
  });
});
