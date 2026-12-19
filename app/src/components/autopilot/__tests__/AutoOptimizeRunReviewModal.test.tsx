import React from 'react';
import { render, screen, waitFor, within } from '@testing-library/react';
import AutoOptimizeRunReviewModal from '../AutoOptimizeRunReviewModal';
import apiAutoPilot from '@api1/autoPilot';

jest.mock('@api1/autoPilot', () => ({ __esModule: true, default: { getApprovalTasks: jest.fn(), decideAutoOptimizeApproval: jest.fn() } }));
jest.mock('@api1/memory', () => ({ decisionsRecord: jest.fn() }));
jest.mock('@ui/Toast', () => ({ toast: { error: jest.fn(), success: jest.fn() } }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => <span /> }));
jest.mock('@shared/tables/CustomTable', () => ({
  __esModule: true,
  default: ({ tableData }: { tableData: { text?: React.ReactNode; component?: React.ReactNode }[][] }) => (
    <div data-testid='planned'>
      {tableData.map((row, i) => (
        <div key={i}>
          <div>{row[0]?.text}</div>
          <div>{row[1]?.component}</div>
        </div>
      ))}
    </div>
  ),
}));

const getApprovalTasks = apiAutoPilot.getApprovalTasks as jest.Mock;

const task = (id: string, name: string, status: string, reason?: string) => ({
  id,
  status,
  reason,
  resource_filter: { namespace: 'demo', type: 'Deployment', name },
  meta: {},
});

const renderModal = (attributes: { task_ids: string[]; skipped_task_ids?: string[] }) =>
  render(
    <AutoOptimizeRunReviewModal
      open
      approval={{ id: 'approval', autopilot_id: 'automation', created_at: '2026-11-06T00:00:00Z', attributes }}
      automationName='demo rightsizing'
      accountId='account'
      onClose={jest.fn()}
    />
  );

describe('AutoOptimizeRunReviewModal', () => {
  beforeEach(() => getApprovalTasks.mockReset());

  it('lists only the change that can apply, and the skipped one with its reason', async () => {
    const reason = '[CPU Min Change] [Container: server] CPU change skipped';
    getApprovalTasks.mockResolvedValue([task('email', 'email', 'Pending_Approval'), task('currency', 'currency', 'Skipped', reason)]);
    renderModal({ task_ids: ['email'], skipped_task_ids: ['currency'] });

    await waitFor(() => expect(screen.getByText('1 skipped')).toBeInTheDocument());
    expect(getApprovalTasks).toHaveBeenCalledWith(['email', 'currency']);

    const planned = screen.getByTestId('planned');
    expect(within(planned).getByText('demo/Deployment/email')).toBeInTheDocument();
    expect(within(planned).queryByText(/currency/)).not.toBeInTheDocument();
    expect(screen.getByText(`demo/Deployment/currency: ${reason}`)).toBeInTheDocument();
    expect(screen.getByText(/applies these 1 change\(s\)/)).toBeInTheDocument();
  });

  const plannedTask = (planned_changes: unknown[], meta = {}) => ({
    ...task('email', 'email', 'Pending_Approval'),
    meta,
    attributes: { planned_changes },
  });
  const rowOf = (label: string) => screen.getByText(label).parentElement as HTMLElement;

  it('shows the value the run would apply, not the raw recommendation', async () => {
    const meta = {
      recommendation: {
        server: [{ resource: 'cpu', allocated: { request: 0.5, limit: null }, recommended: { request: 0.25, limit: null } }],
      },
    };
    getApprovalTasks.mockResolvedValue([
      plannedTask(
        [
          {
            container: 'server',
            resource: 'cpu',
            request: { current: 0.5, outcome: 'apply', value: '300m' },
            limit: { outcome: 'unchanged' },
          },
        ],
        meta
      ),
    ]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('CPU Request')).toBeInTheDocument());
    expect(within(rowOf('CPU Request')).getByText('500m')).toBeInTheDocument();
    expect(within(rowOf('CPU Request')).getByText('300m')).toBeInTheDocument();
    expect(screen.queryByText('250m')).not.toBeInTheDocument();
    expect(screen.queryByText('CPU Limit')).not.toBeInTheDocument();
  });

  it('keeps a refused resource as skipped with its reason beside one that applies', async () => {
    const reason = 'The recommended change (4.00%) is below the minimum threshold of 10.00%';
    getApprovalTasks.mockResolvedValue([
      plannedTask([
        {
          container: 'server',
          resource: 'cpu',
          request: { current: 0.5, outcome: 'skip' },
          limit: { current: 1, outcome: 'skip' },
          reason,
        },
        {
          container: 'server',
          resource: 'memory',
          request: { current: 268435456, outcome: 'apply', value: '320Mi' },
          limit: { outcome: 'unchanged' },
        },
      ]),
    ]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('CPU Request')).toBeInTheDocument());
    const cpu = rowOf('CPU Request');
    expect(within(cpu).getByText('Skipped')).toBeInTheDocument();
    expect(within(cpu).getByText('500m')).toBeInTheDocument();
    expect(within(cpu).queryByText('→')).not.toBeInTheDocument();
    expect(screen.getAllByText(reason)).toHaveLength(1);

    const memory = rowOf('Memory Request');
    expect(within(memory).getByText('→')).toBeInTheDocument();
    expect(within(memory).getByText('256')).toBeInTheDocument();
    expect(within(memory).getByText('320')).toBeInTheDocument();
    expect(within(memory).queryByText('Skipped')).not.toBeInTheDocument();
  });

  it('labels an unknown with the value it would get, or none when there is no value', async () => {
    getApprovalTasks.mockResolvedValue([
      plannedTask([
        {
          container: 'server',
          resource: 'cpu',
          request: { outcome: 'apply', value: '210m', undecided: true },
          limit: { outcome: 'unchanged' },
        },
        {
          container: 'server',
          resource: 'memory',
          request: { outcome: 'apply', undecided: true },
          limit: { outcome: 'unchanged' },
        },
      ]),
    ]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('CPU Request')).toBeInTheDocument());
    expect(within(rowOf('CPU Request')).getByText('210m')).toBeInTheDocument();
    expect(within(rowOf('CPU Request')).getByText('Decided at apply')).toBeInTheDocument();
    expect(within(rowOf('Memory Request')).getByText('Decided at apply')).toBeInTheDocument();
    expect(within(rowOf('Memory Request')).queryByText('→')).not.toBeInTheDocument();
  });

  it('says a rollout removes the CPU limit and an in-place resize keeps it', async () => {
    getApprovalTasks.mockResolvedValue([
      plannedTask([
        {
          container: 'server',
          resource: 'cpu',
          request: { current: 0.5, outcome: 'apply', value: '250m' },
          limit: { current: 1, outcome: 'remove', undecided: true },
        },
      ]),
    ]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('CPU Limit')).toBeInTheDocument());
    const limit = rowOf('CPU Limit');
    expect(within(limit).getByText('1000m')).toBeInTheDocument();
    expect(within(limit).getByText('none')).toBeInTheDocument();
    expect(within(limit).getByText('Decided at apply')).toBeInTheDocument();
    expect(screen.getByText('Removed on a rollout, kept on an in-place resize')).toBeInTheDocument();
  });

  it('shows a settled limit removal or an unchanged limit with no label', async () => {
    getApprovalTasks.mockResolvedValue([
      plannedTask([
        {
          container: 'server',
          resource: 'cpu',
          request: { current: 0.5, outcome: 'apply', value: '250m' },
          limit: { current: 1, outcome: 'remove' },
        },
        {
          container: 'server',
          resource: 'memory',
          request: { current: 268435456, outcome: 'apply', value: '320Mi' },
          limit: { current: 536870912, outcome: 'unchanged' },
        },
      ]),
    ]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('CPU Limit')).toBeInTheDocument());
    expect(within(rowOf('CPU Limit')).getByText('none')).toBeInTheDocument();
    expect(within(rowOf('Memory Limit')).getByText('unchanged')).toBeInTheDocument();
    expect(screen.queryByText('Decided at apply')).not.toBeInTheDocument();
    expect(screen.queryByText(/kept on an in-place resize/)).not.toBeInTheDocument();
  });

  it('names the container when a task plans more than one', async () => {
    const change = (container: string) => ({
      container,
      resource: 'cpu',
      request: { current: 0.5, outcome: 'apply', value: '250m' },
      limit: { outcome: 'unchanged' },
    });
    getApprovalTasks.mockResolvedValue([plannedTask([change('server'), change('sidecar')])]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('server · CPU Request')).toBeInTheDocument());
    expect(screen.getByText('sidecar · CPU Request')).toBeInTheDocument();
  });

  it('falls back to the recommendation for a task planned before the plan was saved', async () => {
    const meta = {
      recommendation: {
        server: [{ resource: 'cpu', allocated: { request: 0.5, limit: null }, recommended: { request: 0.25, limit: null } }],
      },
    };
    getApprovalTasks.mockResolvedValue([{ ...task('email', 'email', 'Pending_Approval'), meta }]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('Cpu Request')).toBeInTheDocument());
    expect(screen.getByText('250m')).toBeInTheDocument();
  });

  it('shows no skipped line when planning skipped nothing', async () => {
    getApprovalTasks.mockResolvedValue([task('email', 'email', 'Pending_Approval')]);
    renderModal({ task_ids: ['email'] });

    await waitFor(() => expect(screen.getByText('demo/Deployment/email')).toBeInTheDocument());
    expect(screen.queryByText(/skipped$/)).not.toBeInTheDocument();
  });
});
