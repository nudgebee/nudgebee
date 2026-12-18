import React from 'react';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import AutoOptimizeListingTable from '@components/autopilot/tables/AutoOptimizeListingTable';
import apiAutoPilot from '@api1/autoPilot';

let mockCanWrite = false;

jest.mock('next/router', () => ({ useRouter: () => ({ query: {} }) }));
jest.mock('@context/DataContext', () => ({ useData: () => ({ setAutoOptimizeNameRequest: jest.fn() }) }));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => mockCanWrite }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 10 } }));
jest.mock('@api1/autoPilot', () => ({
  __esModule: true,
  default: { listAutoPilot: jest.fn(), getAutoPilotIdsWaitingForApproval: jest.fn() },
}));
jest.mock('@components/autopilot/AutoPilotApprovalStatusListingModal', () => () => null);
jest.mock('@shared/buttons/DownloadButton', () => () => null);
// OSS's listing table still renders through CustomTable2 (same props), not CustomTable as in EE.
jest.mock('@shared/tables/CustomTable2', () => ({ headers, tableData }) => (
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

describe('AutoOptimizeListingTable dry run', () => {
  const rule = (status, attributes) => ({ id: 'r', name: 'rule-1', status, attributes, account_id: 'a', auto_optimize_resource_maps: [] });
  const cellFor = (header) => {
    const headers = screen.getAllByRole('columnheader').map((h) => h.textContent);
    return screen.getAllByRole('cell')[headers.indexOf(header)];
  };
  const renderRule = async (status, attributes) => {
    apiAutoPilot.listAutoPilot.mockResolvedValue({
      data: { auto_pilot_listing: [rule(status, attributes)], auto_pilot_aggregate: { aggregate: { count: 1 } } },
    });
    renderTable({ selectedAccountIds: ['a'] });
    await screen.findByText('rule-1');
  };

  beforeEach(() => {
    jest.clearAllMocks();
    mockCanWrite = false;
    apiAutoPilot.getAutoPilotIdsWaitingForApproval.mockResolvedValue(new Set());
  });

  it.each([
    ['Dryrun', undefined, 'Active', true],
    ['Disabled', { dry_run: true }, 'Disabled', true],
    ['Active', {}, 'Active', false],
    ['Disabled', {}, 'Disabled', false],
  ])('shows %s with %j as %s, Dry Run tag %s', async (status, attributes, shownStatus, tagged) => {
    await renderRule(status, attributes);
    const cell = within(cellFor('Status'));
    expect(cell.getByText(shownStatus)).toBeInTheDocument();
    expect(cell.queryAllByText('Dry Run')).toHaveLength(tagged ? 1 : 0);
  });

  it('offers Disable on a running dry run', async () => {
    mockCanWrite = true;
    await renderRule('Dryrun');
    fireEvent.click(within(cellFor('')).getByRole('button'));
    expect(await screen.findByText('Disable')).toBeInTheDocument();
    expect(screen.queryByText('Enable')).not.toBeInTheDocument();
  });

  it('offers Go live only on a running dry run', async () => {
    mockCanWrite = true;
    await renderRule('Dryrun');
    fireEvent.click(within(cellFor('')).getByRole('button'));
    expect(await screen.findByText('Go live')).toBeInTheDocument();
  });

  it('selects Dry Run when enabling a disabled dry run', async () => {
    mockCanWrite = true;
    await renderRule('Disabled', { dry_run: true });
    fireEvent.click(within(cellFor('')).getByRole('button'));
    fireEvent.click(await screen.findByText('Enable'));
    expect(await screen.findByLabelText(/Enable in Dry Run/)).toBeChecked();
  });

  it('sends the chosen Dry Run filter', async () => {
    await renderRule('Dryrun');
    fireEvent.click(screen.getByRole('button', { name: /^Dry Run/ }));
    fireEvent.click(await screen.findByText('Yes'));
    await waitFor(() => expect(lastQuery()).toMatchObject({ dryRun: 'true' }));
  });

  it('offers only the statuses a rule can have', async () => {
    await renderRule('Active', {});
    fireEvent.click(screen.getByRole('button', { name: /^Status/ }));
    expect(await screen.findByText('Disabled')).toBeInTheDocument();
    expect(screen.queryByText('Dryrun')).not.toBeInTheDocument();
    expect(screen.queryByText('Draft')).not.toBeInTheDocument();
  });
});
