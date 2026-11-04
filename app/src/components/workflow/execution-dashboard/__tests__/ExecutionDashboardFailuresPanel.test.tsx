import React from 'react';
import { render, screen, waitFor, within } from '@testing-library/react';
import ExecutionDashboard from '../ExecutionDashboard';

const DELETED_ID = '62e0dd53-5d50-47d8-8543-395d8cf1f322';

jest.mock('next/router', () => ({
  useRouter: () => ({ isReady: true, query: {}, pathname: '/automation', asPath: '/automation', replace: jest.fn() }),
}));
jest.mock('@lib/auth', () => ({ getUserSession: () => ({ roles: [] }), getCurrentTenant: () => ({ id: 'tenant-1' }) }));
jest.mock('@api1/home', () => ({ __esModule: true, default: { getCloudAccounts: jest.fn(() => Promise.resolve([])) } }));
jest.mock('@api1/user', () => ({
  __esModule: true,
  default: { getUserPreferencesTablePageSize: () => 20, listUsers: jest.fn(() => Promise.resolve({ data: [] })) },
}));
jest.mock('@shared/widgets/CustomDateTimeRangePicker', () => ({ __esModule: true, default: () => null }));
jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: {
    listAccountExecutions: jest.fn(() =>
      Promise.resolve({
        data: {
          executions_list: {
            total_count: 1,
            executions: [
              {
                id: 'run-orphan',
                account_id: 'acc-1',
                workflow_id: '62e0dd53-5d50-47d8-8543-395d8cf1f322',
                status: 'FAILED',
                start_time: '2026-10-16T09:30:00Z',
                close_time: '2026-10-16T09:30:02Z',
              },
            ],
          },
        },
      })
    ),
    // 3 FAILED runs (the Failed tile) plus 1 timed out; the ranking covers the 3.
    aggregateExecutions: jest.fn(() =>
      Promise.resolve({
        data: {
          executions_aggregate: {
            total: 130,
            succeeded: 123,
            failed: 4,
            running: 0,
            timed_out: 1,
            terminated: 0,
            canceled: 3,
            counts_are_approximate: true,
            top_failed: [
              { workflow_id: 'dry-run-', failure_count: 2 },
              { workflow_id: '62e0dd53-5d50-47d8-8543-395d8cf1f322', failure_count: 1 },
            ],
            top_failed_is_approximate: false,
          },
        },
      })
    ),
    listWorkflows: jest.fn(() => Promise.resolve({ data: { workflow_list: { workflows: [] } } })),
  },
}));

describe('ExecutionDashboard "Where the failures are" (#41481)', () => {
  it('shares are of the Failed tile count, and a deleted automation reads as deleted', async () => {
    render(<ExecutionDashboard />);

    const orphanRow = await screen.findByTestId(`execution-dashboard-most-failed-${DELETED_ID}`);
    expect(orphanRow).toHaveTextContent('Deleted automation');
    expect(orphanRow).toHaveTextContent('33.3%');
    expect(screen.getByTestId('execution-dashboard-most-failed-dry-run-')).toHaveTextContent('66.7%');

    // The table names the run the same way and does not link to a builder page that no longer exists.
    await waitFor(() => expect(within(screen.getByRole('table')).getByText('Deleted automation')).toBeInTheDocument());
    expect(screen.queryByText(DELETED_ID)).toBeNull();
    expect(document.querySelector(`a[href^="/automation/${DELETED_ID}"]`)).toBeNull();
  });
});
