import React from 'react';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import AutoOptimizeListingTable from '@components/autopilot/tables/AutoOptimizeListingTable';
import apiAutoPilot from '@api1/autoPilot';

jest.mock('next/router', () => ({ useRouter: () => ({ query: {} }) }));
jest.mock('@context/DataContext', () => ({ useData: () => ({ setAutoOptimizeNameRequest: jest.fn() }) }));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => false }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 10 } }));
jest.mock('@api1/autoPilot', () => ({
  __esModule: true,
  default: { listAutoPilot: jest.fn(), getAutoPilotIdsWaitingForApproval: jest.fn() },
}));
jest.mock('@components/autopilot/AutoPilotApprovalStatusListingModal', () => () => null);
jest.mock('@shared/buttons/DownloadButton', () => () => null);
jest.mock('@shared/tables/CustomTable', () => ({ headers, tableData }) => (
  <table>
    <thead>
      <tr>
        {headers.map((h, i) => (
          <th key={i}>{h?.name ?? h}</th>
        ))}
      </tr>
    </thead>
    <tbody>
      {tableData.map((row, r) => (
        <tr key={r}>
          {row.map((cell, c) => (
            <td key={c}>{cell.component}</td>
          ))}
        </tr>
      ))}
    </tbody>
  </table>
));

const accountOptions = [
  { label: 'cluster-a', value: 'a', group: 'K8S' },
  { label: 'cluster-b', value: 'b', group: 'K8S' },
];
const rowsResponse = (name, accountName) => ({
  data: {
    auto_pilot_listing: [{ id: name, name, status: 'Active', account_id: 'a', account_name: accountName, auto_optimize_resource_maps: [] }],
    auto_pilot_aggregate: { aggregate: { count: 1 } },
  },
});
const renderTable = (props) =>
  render(<AutoOptimizeListingTable accountOptions={accountOptions} onAccountChange={jest.fn()} selectedAccountIds={[]} {...props} />);
const lastQuery = () => apiAutoPilot.listAutoPilot.mock.calls.at(-1)[2];

describe('AutoOptimizeListingTable accounts', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiAutoPilot.listAutoPilot.mockResolvedValue(rowsResponse('rule-1', 'cluster-a'));
    apiAutoPilot.getAutoPilotIdsWaitingForApproval.mockResolvedValue(new Set());
  });

  it('queries one account and names it on the filter', async () => {
    renderTable({ selectedAccountIds: ['a'] });
    await screen.findByText('rule-1');
    expect(lastQuery()).toMatchObject({ accountId: 'a' });
    expect(lastQuery().accountIds).toBeUndefined();
    expect(screen.getByRole('button', { name: /^Account/ })).toHaveTextContent('cluster-a');
  });

  it('queries every selected account', async () => {
    renderTable({ selectedAccountIds: ['a', 'b'] });
    await screen.findByText('rule-1');
    expect(lastQuery()).toMatchObject({ accountIds: ['a', 'b'] });
    expect(lastQuery().accountId).toBeUndefined();
  });

  it('sends no account filter when none is selected', async () => {
    renderTable({ selectedAccountIds: [] });
    await screen.findByText('rule-1');
    expect(lastQuery().accountId).toBeUndefined();
    expect(lastQuery().accountIds).toBeUndefined();
    expect(screen.getByRole('button', { name: /^Account/ })).not.toHaveTextContent('cluster-a');
  });

  it('shows which account each rule belongs to', async () => {
    renderTable({ selectedAccountIds: ['a', 'b'] });
    await screen.findByText('rule-1');
    const headers = screen.getAllByRole('columnheader').map((h) => h.textContent);
    const cells = screen.getAllByRole('cell').map((c) => c.textContent);
    expect(cells[headers.indexOf('Account')]).toBe('cluster-a');
  });

  it('does not refetch when a parent re-renders with the same accounts', async () => {
    const { rerender } = renderTable({ selectedAccountIds: ['a', 'b'] });
    await screen.findByText('rule-1');
    rerender(<AutoOptimizeListingTable accountOptions={accountOptions} onAccountChange={jest.fn()} selectedAccountIds={['a', 'b']} />);
    expect(apiAutoPilot.listAutoPilot).toHaveBeenCalledTimes(1);
  });

  it('keeps the newest result when an older request finishes last', async () => {
    let finishOlder;
    apiAutoPilot.listAutoPilot.mockReturnValueOnce(new Promise((resolve) => (finishOlder = resolve)));
    apiAutoPilot.listAutoPilot.mockResolvedValueOnce(rowsResponse('newest', 'cluster-b'));
    const { rerender } = renderTable({ selectedAccountIds: ['a'] });
    rerender(<AutoOptimizeListingTable accountOptions={accountOptions} onAccountChange={jest.fn()} selectedAccountIds={['a', 'b']} />);
    await screen.findByText('newest');
    await act(async () => finishOlder(rowsResponse('older', 'cluster-a')));
    expect(screen.getByText('newest')).toBeInTheDocument();
    expect(screen.queryByText('older')).not.toBeInTheDocument();
  });

  it('passes the ticked accounts up as ids', async () => {
    const onAccountChange = jest.fn();
    renderTable({ selectedAccountIds: ['a'], onAccountChange });
    await screen.findByText('rule-1');
    fireEvent.click(screen.getByRole('button', { name: /^Account/ }));
    fireEvent.click(await screen.findByText('cluster-b'));
    await waitFor(() => expect(onAccountChange).toHaveBeenCalledWith(['a', 'b']));
  });
});
