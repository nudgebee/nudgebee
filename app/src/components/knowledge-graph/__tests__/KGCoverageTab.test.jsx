// Guards the destructive half of the Coverage tab: unticking an account
// deactivates every node/edge it owns immediately (FilterRepository
// .softDeleteRemovedAccounts), and only the next hourly rebuild brings them back.
// These tests pin the warning to what the save ACTUALLY sends — the bug worth
// preventing is a banner that promises a removal the backend never makes.

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import KGCoverageTab from '../KGCoverageTab';
import apiKnowledgeGraph from '@api1/knowledge-graph';

jest.mock('@api1/knowledge-graph', () => ({
  __esModule: true,
  default: { getCloudAccounts: jest.fn(), getTenantFilter: jest.fn(), upsertTenantFilter: jest.fn() },
}));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

const ACCOUNTS = [
  { id: 'a1', account_name: 'Prod AWS', account_number: '111', cloud_provider: 'aws', created_at: '2026-02-01T00:00:00Z' },
  { id: 'a2', account_name: 'Staging GCP', account_number: '222', cloud_provider: 'gcp', created_at: '2026-01-01T00:00:00Z' },
];

// `account_ids: []` / `flow_sources: []` is the common real state — the hourly
// cron pre-creates the default row that way, and both sides read it as "all".
// `switched_on_flow_sources` comes back resolved: with nothing saved, the
// backend's defaults (AWS VPC flow logs on, Azure off).
const mockLoad = (filter = { account_ids: [], flow_sources: [], switched_on_flow_sources: ['aws-vpc-flow'] }) => {
  apiKnowledgeGraph.getCloudAccounts.mockResolvedValue({ data: { data: { cloud_accounts: { rows: ACCOUNTS } } } });
  apiKnowledgeGraph.getTenantFilter.mockResolvedValue({ data: { data: { kg_get_tenant_filter: filter } } });
  apiKnowledgeGraph.upsertTenantFilter.mockResolvedValue({
    data: { data: { kg_upsert_tenant_filter: { removed_accounts: [], removed_flow_sources: [] } } },
  });
};

const renderTab = async () => {
  render(<KGCoverageTab open onClose={jest.fn()} onSaved={jest.fn()} />);
  await screen.findByRole('checkbox', { name: /Prod AWS/ });
};

beforeEach(() => {
  jest.clearAllMocks();
  mockLoad();
});

it('shows no warning until the selection actually removes something', async () => {
  await renderTab();
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
});

it('warns which account loses its nodes, and confirms before saving', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Prod AWS/ }));

  const warning = screen.getByRole('alert');
  expect(warning).toHaveTextContent(/Saving will remove data from the graph/);
  expect(warning).toHaveTextContent(/Prod AWS/);
  expect(warning).not.toHaveTextContent(/Staging GCP/);
  expect(warning).toHaveTextContent(/next hourly rebuild/);
  // One account takes the singular verb and pronoun (#40705).
  expect(warning).toHaveTextContent('1 cloud account (Prod AWS) loses every node and edge it owns');

  // The destructive save must not go through on the first click.
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(apiKnowledgeGraph.upsertTenantFilter).not.toHaveBeenCalled();

  await screen.findByText('Remove coverage from the Knowledge Graph?');
  fireEvent.click(screen.getByRole('button', { name: 'Remove and save' }));
  await waitFor(() =>
    expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalledWith({
      accountIds: ['a2'],
      flowSources: [],
      switchedOnFlowSources: ['aws-vpc-flow'],
    })
  );
});

it('abandons the removal when the confirm is cancelled', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Prod AWS/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await screen.findByText('Remove coverage from the Knowledge Graph?');

  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await waitFor(() => expect(screen.queryByText('Remove coverage from the Knowledge Graph?')).not.toBeInTheDocument());
  expect(apiKnowledgeGraph.upsertTenantFilter).not.toHaveBeenCalled();
});

it('warns about a removed flow source too, since the same Save drops its edges', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /eBPF/ }));

  const warning = screen.getByRole('alert');
  expect(warning).toHaveTextContent(/eBPF/);
  expect(warning).toHaveTextContent(/loses every edge it created/);
});

it('saves straight through when coverage is only added', async () => {
  mockLoad({ account_ids: ['a1'], flow_sources: [] });
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Staging GCP/ }));

  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(screen.queryByText('Remove coverage from the Knowledge Graph?')).not.toBeInTheDocument();
  // Full selection collapses to [] so accounts added later stay covered.
  await waitFor(() =>
    expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalledWith({ accountIds: [], flowSources: [], switchedOnFlowSources: [] })
  );
});

it('does not claim a removal when every account is unticked, because empty means all', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Prod AWS/ }));
  fireEvent.click(screen.getByRole('checkbox', { name: /Staging GCP/ }));

  const warning = screen.getByRole('alert');
  expect(warning).toHaveTextContent(/saves as “all” rather than “none”/);
  expect(warning).not.toHaveTextContent(/Saving will remove data from the graph/);

  // No removals to confirm: the payload resolves back to full coverage.
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(screen.queryByText('Remove coverage from the Knowledge Graph?')).not.toBeInTheDocument();
  await waitFor(() =>
    expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalledWith({ accountIds: [], flowSources: [], switchedOnFlowSources: ['aws-vpc-flow'] })
  );
});

it('stays silent when the settings fail to load, instead of warning about an unpopulated form', async () => {
  apiKnowledgeGraph.getCloudAccounts.mockRejectedValue(new Error('boom'));
  apiKnowledgeGraph.getTenantFilter.mockRejectedValue(new Error('boom'));
  render(<KGCoverageTab open onClose={jest.fn()} onSaved={jest.fn()} />);

  // The load ended (no spinner) but nothing populated — the empty-selection
  // notice would be nonsense here, so it must not render.
  await waitFor(() => expect(screen.queryByText('Loading…')).not.toBeInTheDocument());
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
});

it('re-ticks everything after an all-unticked save, because that is what was stored', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Prod AWS/ }));
  fireEvent.click(screen.getByRole('checkbox', { name: /Staging GCP/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));

  await waitFor(() => expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalled());
  // [] was stored as "all", so leaving the boxes unticked would show "nothing
  // on" over a graph that covers everything — the #32328 mismatch.
  await waitFor(() => expect(screen.getByRole('checkbox', { name: /Prod AWS/ })).toBeChecked());
  expect(screen.getByRole('checkbox', { name: /Staging GCP/ })).toBeChecked();
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
});

// #43285: a saved selection that predates the Cosmos source leaves it unticked,
// so the tenant can see it is off and turn it on; an "all" selection ticks it.
it('offers Azure Cosmos DB logs as a source, ticked only when the saved selection includes it', async () => {
  mockLoad({ account_ids: [], flow_sources: ['ebpf', 'traces'] });
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure Cosmos DB logs/ })).not.toBeChecked();
});

it('ticks Azure Cosmos DB logs when every source is selected', async () => {
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure Cosmos DB logs/ })).toBeChecked();
});

// #43479: and for Azure PostgreSQL.
it('offers Azure PostgreSQL logs, unticked for a saved selection that predates it', async () => {
  mockLoad({ account_ids: [], flow_sources: ['ebpf', 'azure-mysql-dataplane'] });
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure PostgreSQL logs/ })).not.toBeChecked();
  expect(screen.getByRole('checkbox', { name: /Azure MySQL logs/ })).toBeChecked();
});

// #43478: and for Azure MySQL.
it('offers Azure MySQL logs, unticked for a saved selection that predates it', async () => {
  mockLoad({ account_ids: [], flow_sources: ['ebpf', 'azure-sql-dataplane'] });
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure MySQL logs/ })).not.toBeChecked();
  expect(screen.getByRole('checkbox', { name: /Azure SQL logs/ })).toBeChecked();
});

// #43477: and for Azure SQL.
it('offers Azure SQL logs, unticked for a saved selection that predates it', async () => {
  mockLoad({ account_ids: [], flow_sources: ['ebpf', 'azure-storage-dataplane'] });
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure SQL logs/ })).not.toBeChecked();
  expect(screen.getByRole('checkbox', { name: /Azure Storage logs/ })).toBeChecked();
});

// #43474: same rule for the Storage source.
it('offers Azure Storage logs, unticked for a saved selection that predates it', async () => {
  mockLoad({ account_ids: [], flow_sources: ['ebpf', 'azure-cosmos-dataplane'] });
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /Azure Storage logs/ })).not.toBeChecked();
  expect(screen.getByRole('checkbox', { name: /Azure Cosmos DB logs/ })).toBeChecked();
});

it('shows the flow-log switches as the backend resolved them', async () => {
  await renderTab();
  expect(screen.getByRole('checkbox', { name: /AWS VPC flow logs/ })).toBeChecked();
  expect(screen.getByRole('checkbox', { name: /Azure VNet flow logs/ })).not.toBeChecked();
});

it('switches Azure flow logs on without a removal warning', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /Azure VNet flow logs/ }));
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  await waitFor(() =>
    expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalledWith({
      accountIds: [],
      flowSources: [],
      switchedOnFlowSources: ['aws-vpc-flow', 'azure-vnet-flow'],
    })
  );
});

// Unlike the coverage lists, no ticked flow-log box means "none": switching AWS
// off drops its edges on save, so it gets the same warning and confirm.
it('warns and confirms before switching AWS flow logs off', async () => {
  await renderTab();
  fireEvent.click(screen.getByRole('checkbox', { name: /AWS VPC flow logs/ }));
  expect(screen.getByRole('alert')).toHaveTextContent('1 flow source (AWS VPC flow logs) loses every edge it created');
  expect(screen.getByRole('alert')).not.toHaveTextContent(/means .all./);

  fireEvent.click(screen.getByRole('button', { name: 'Save' }));
  expect(apiKnowledgeGraph.upsertTenantFilter).not.toHaveBeenCalled();
  await screen.findByText('Remove coverage from the Knowledge Graph?');
  fireEvent.click(screen.getByRole('button', { name: 'Remove and save' }));
  await waitFor(() =>
    expect(apiKnowledgeGraph.upsertTenantFilter).toHaveBeenCalledWith({ accountIds: [], flowSources: [], switchedOnFlowSources: [] })
  );
});

// #43881: queryGraphQL resolves (it does not throw) on an HTTP 500 or a network
// failure, with no `errors` array and no payload. Read as "nothing saved", that
// ticked every box over the tenant's real filter with Save enabled.
describe('when a read fails without an errors array', () => {
  const HTTP_500 = { data: '', status: 500 };
  const NETWORK_FAILURE = {};

  it.each([
    ['the saved filter answers HTTP 500', 'getTenantFilter', HTTP_500],
    ['the saved filter read hits a network failure', 'getTenantFilter', NETWORK_FAILURE],
    ['the accounts read answers HTTP 500', 'getCloudAccounts', HTTP_500],
  ])('%s: shows the load error, ticks nothing and cannot save', async (_, read, failedResponse) => {
    mockLoad({ account_ids: ['a1'], flow_sources: ['ebpf'], switched_on_flow_sources: ['aws-vpc-flow'] });
    apiKnowledgeGraph[read].mockResolvedValueOnce(failedResponse);
    render(<KGCoverageTab open onClose={jest.fn()} onSaved={jest.fn()} />);

    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to load Knowledge Graph settings');
    expect(screen.queryAllByRole('checkbox').filter((c) => c.checked)).toEqual([]);
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(apiKnowledgeGraph.upsertTenantFilter).not.toHaveBeenCalled();
  });

  it('Retry shows the saved partial selection once the read succeeds', async () => {
    mockLoad({ account_ids: ['a1'], flow_sources: ['ebpf'], switched_on_flow_sources: ['aws-vpc-flow'] });
    apiKnowledgeGraph.getTenantFilter.mockResolvedValueOnce(HTTP_500);
    render(<KGCoverageTab open onClose={jest.fn()} onSaved={jest.fn()} />);
    await screen.findByRole('alert');

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));

    expect(await screen.findByRole('checkbox', { name: /Prod AWS/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /Staging GCP/ })).not.toBeChecked();
    expect(screen.getByRole('checkbox', { name: /eBPF/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /Traces/ })).not.toBeChecked();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save' })).not.toBeDisabled();
  });

  it('a tenant with nothing saved still ticks every box', async () => {
    mockLoad({ exists: false, account_ids: [], flow_sources: [], switched_on_flow_sources: ['aws-vpc-flow'] });
    await renderTab();

    expect(screen.getByRole('checkbox', { name: /Prod AWS/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /Staging GCP/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /eBPF/ })).toBeChecked();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});
