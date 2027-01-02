import React from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import AutoPilotApprovalsListing from '../tables/AutoPilotApprovalsTable';
import apiAutoPilot from '@api1/autoPilot';

jest.mock('@api1/autoPilot', () => ({
  __esModule: true,
  default: { getAutoOptimizeNames: jest.fn(), getAutoPilotApprovals: jest.fn(), getApprovalTaskOutcomes: jest.fn() },
}));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => true }));
jest.mock('@components/autopilot/AutoOptimizeRunReviewModal', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => <span /> }));
jest.mock('@shared/buttons/DownloadButton', () => ({ __esModule: true, default: () => null }));
jest.mock('@ui/FilterDropdown', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/tables/CustomTable', () => ({
  __esModule: true,
  default: ({ tableData }: { tableData: { text?: React.ReactNode }[][] }) => (
    <div>
      {tableData.map((row, i) => (
        <div key={i} data-testid='changes'>
          {row[1]?.text}
        </div>
      ))}
    </div>
  ),
}));

const api = apiAutoPilot as unknown as Record<string, jest.Mock>;

const approval = (status: string, attributes: Record<string, unknown>) => ({ id: status, autopilot_id: 'automation', status, attributes });

const renderedChanges = async (count: number) => {
  render(<AutoPilotApprovalsListing accountId='account' type='auto_optimize' />);
  await waitFor(() => expect(screen.getAllByTestId('changes')).toHaveLength(count));
  return screen.getAllByTestId('changes').map((cell) => cell.textContent);
};

describe('AutoPilotApprovalsListing', () => {
  beforeEach(() => {
    Object.values(api).forEach((fn) => fn.mockReset());
    api.getAutoOptimizeNames.mockResolvedValue({ data: [{ id: 'automation', name: 'demo rightsizing' }] });
  });

  it('waits for an account before requesting auto optimize names', async () => {
    api.getAutoPilotApprovals.mockResolvedValue({ data: { auto_pilot_approvals: [] } });
    api.getApprovalTaskOutcomes.mockResolvedValue([]);
    const { rerender } = render(<AutoPilotApprovalsListing accountId='' type='auto_optimize' />);
    expect(api.getAutoOptimizeNames).not.toHaveBeenCalled();

    rerender(<AutoPilotApprovalsListing accountId='account' type='auto_optimize' />);
    await waitFor(() => expect(api.getAutoPilotApprovals).toHaveBeenCalled());
    expect(api.getAutoOptimizeNames).toHaveBeenCalledTimes(1);
    expect(api.getAutoOptimizeNames).toHaveBeenCalledWith({ accountId: 'account' });
  });

  it('shows what an approved run did, and the plan for rows that ran nothing', async () => {
    api.getAutoPilotApprovals.mockResolvedValue({
      data: {
        auto_pilot_approvals: [
          approval('APPROVED', { task_ids: ['email', 'currency'], skipped_task_ids: ['cart'] }),
          approval('REJECTED', { task_ids: ['a', 'b', 'c'] }),
        ],
      },
    });
    api.getApprovalTaskOutcomes.mockResolvedValue([
      { id: 'email', status: 'Complete' },
      { id: 'currency', status: 'Skipped' },
      { id: 'cart', status: 'Skipped' },
    ]);

    expect(await renderedChanges(2)).toEqual(['1 applied, 2 skipped', '3']);
    expect(api.getApprovalTaskOutcomes).toHaveBeenCalledWith(['email', 'currency', 'cart']);
  });

  it('claims only the plan when the outcome could not be read', async () => {
    api.getAutoPilotApprovals.mockResolvedValue({ data: { auto_pilot_approvals: [approval('APPROVED', { task_ids: ['email', 'currency'] })] } });
    api.getApprovalTaskOutcomes.mockRejectedValue(new Error('unavailable'));

    expect(await renderedChanges(1)).toEqual(['2 planned']);
  });
});
