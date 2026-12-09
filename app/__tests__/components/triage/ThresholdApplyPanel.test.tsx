import React from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import '@testing-library/jest-dom';
import ThresholdApplyPanel from '@components/triage/ThresholdApplyPanel';
import apiTriage from '@api1/triage';

jest.mock('@api1/triage', () => ({
  __esModule: true,
  default: {
    getThresholdApplyOptions: jest.fn(),
    applyThresholdSuggestion: jest.fn(),
    revertThresholdSuggestion: jest.fn(),
  },
}));
jest.mock('@api1/tickets', () => ({ __esModule: true, default: { listTicketConfigsForCreate: jest.fn() } }));
jest.mock('@utils/colors');

const row = (over = {}): any => ({
  alert_rule_key: 'k1',
  cloud_account_id: 'a1',
  alert_name: 'HighLatency',
  operator: '>',
  current_threshold: 0.5,
  suggested_threshold: 2,
  applied_threshold: 2,
  previous_threshold: 0.5,
  applied_at: '2026-10-15T06:50:12Z',
  computed_at: '2026-10-14T06:50:12Z',
  apply_method: 'pr',
  metric_stats: { recommendation_type: 'tune_threshold' },
  ...over,
});

const panel = async (over = {}) => {
  render(<ThresholdApplyPanel data={row(over)} />);
  await waitFor(() => expect(apiTriage.getThresholdApplyOptions).toHaveBeenCalled());
  return screen.getByTestId('threshold-apply-panel');
};

describe('ThresholdApplyPanel PR outcome', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    (apiTriage.getThresholdApplyOptions as jest.Mock).mockResolvedValue({ options: [] });
  });

  it('shows a failed PR as failed, with the reason, and never as applied', async () => {
    const box = await panel({ apply_status: 'pending', resolution_status: 'Failed', resolution_message: 'no such branch' });
    expect(box).toHaveTextContent('PR Failed');
    expect(box).toHaveTextContent('PR failed: no such branch');
    expect(box).not.toHaveTextContent('Applied');
    expect(box).not.toHaveTextContent('PR Pending');
  });

  it('shows an in-progress PR as pending, with the value as a proposal', async () => {
    const box = await panel({ apply_status: 'pending', resolution_status: 'InProgress' });
    expect(box).toHaveTextContent('PR Pending');
    expect(box).toHaveTextContent('Proposed > 2 (was > 0.5)');
    expect(box).not.toHaveTextContent('Applied');
  });

  it('links a raised PR and does not call it applied', async () => {
    const box = await panel({ apply_status: 'pending', resolution_status: 'InProgress', pr_url: 'https://github.com/o/r/pull/7' });
    expect(screen.getByText('PR #7').closest('a')).toHaveAttribute('href', 'https://github.com/o/r/pull/7');
    expect(box).not.toHaveTextContent('Applied');
  });

  it('says when no PR was needed', async () => {
    const box = await panel({ apply_status: 'pending', resolution_status: 'Success' });
    expect(box).toHaveTextContent('No PR Needed');
    expect(box).not.toHaveTextContent('Applied');
    expect(box).not.toHaveTextContent('Proposed');
  });

  it('does not guess at a PR whose record is gone', async () => {
    const box = await panel({ apply_status: 'pending' });
    expect(box).toHaveTextContent('PR Outcome Unknown');
    expect(box).not.toHaveTextContent('Applied');
    expect(box).not.toHaveTextContent('PR Pending');
  });

  it('keeps direct apply and revert as they were', async () => {
    const applied = await panel({ apply_status: 'applied', apply_method: 'direct' });
    expect(applied).toHaveTextContent('Applied > 2 (was > 0.5)');
  });

  it('keeps reverted as it was', async () => {
    const reverted = await panel({ apply_status: 'reverted', apply_method: 'direct' });
    expect(reverted).toHaveTextContent('Reverted to > 0.5');
  });
});
