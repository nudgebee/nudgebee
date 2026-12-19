// The Dependencies section's Account and Type filters, driven through the real
// FilterDropdown: its multi-select hands back option objects, which a filter
// comparing plain values must unwrap, or picking an option breaks the list.

import { fireEvent, render, screen, within } from '@testing-library/react';
import ManualDependenciesSection from '../ManualDependenciesSection';
import apiKnowledgeGraph from '@api1/knowledge-graph';

jest.mock('@api1/knowledge-graph', () => ({
  __esModule: true,
  default: { listManualDependencies: jest.fn() },
}));
jest.mock('@lib/auth', () => ({ getCurrentTenant: () => ({ id: 'tenant-1' }) }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));
// Text pulls in the markdown viewer, whose ES-module dependency this test
// environment cannot load; the table only needs the value shown.
jest.mock('@shared/format/Text', () => ({ __esModule: true, default: ({ value }) => <span>{value}</span> }));

const dep = (id, src, dst, rel, srcAcct, dstAcct) => ({
  id,
  source_node_type: 'Service',
  source_name: src,
  dest_node_type: 'Service',
  dest_name: dst,
  relationship_type: rel,
  resolution_status: srcAcct && dstAcct ? 'resolved' : 'source_unmatched',
  resolved_source_account_id: srcAcct,
  resolved_dest_account_id: dstAcct,
});

const ROWS = [
  dep(1, 'switch', 'vm-1', 'CONNECTED_TO', 'tenant-1', 'acc-vms'),
  dep(2, 'vm-1', 'vm-2', 'CALLS', 'acc-vms', 'acc-vms'),
  dep(3, 'api', 'db', 'CALLS', undefined, undefined),
];

const cloudAccounts = [{ id: 'acc-vms', account_name: 'vms', cloud_provider: 'Azure' }];

const shownSources = () => ['switch', 'vm-1', 'api'].filter((name) => screen.queryByText(new RegExp(`^Service: ${name}$`)));

const pick = (filterLabel, optionLabel) => {
  const section = document.getElementById('manual-dependencies-section');
  // The toolbar trigger comes before the table's column header of the same name.
  fireEvent.click(within(section).getAllByText(filterLabel, { exact: true })[0]);
  fireEvent.click(screen.getByRole('option', { name: new RegExp(optionLabel) }));
  fireEvent.keyDown(document.activeElement, { key: 'Escape' });
};

beforeEach(() => {
  apiKnowledgeGraph.listManualDependencies.mockResolvedValue({
    data: { data: { kg_list_manual_dependencies: { data: ROWS } } },
  });
});

const renderSection = async () => {
  render(<ManualDependenciesSection open schema={[]} cloudAccounts={cloudAccounts} />);
  await screen.findByText(/^Service: switch$/);
};

it('filters on the account a chosen side resolved to', async () => {
  await renderSection();
  expect(shownSources()).toEqual(['switch', 'vm-1', 'api']);

  pick('Account', '^Source: Outside connected accounts');
  expect(shownSources()).toEqual(['switch']);
});

it('matches a destination account only on the destination side', async () => {
  await renderSection();
  pick('Account', '^Destination: vms · Azure');
  // Both rows end in the vms account; the unresolved one has no account at all.
  expect(shownSources()).toEqual(['switch', 'vm-1']);
});

it('filters on relationship type and says when nothing matches', async () => {
  await renderSection();
  pick('Type', '^CONNECTED_TO');
  expect(shownSources()).toEqual(['switch']);

  pick('Account', '^Source: vms · Azure');
  expect(shownSources()).toEqual([]);
  expect(screen.getByText('No dependencies match these filters.')).toBeInTheDocument();
});
