// #42911: text typed into a Label/Attribute filter but not yet a chip must not survive
// Clear All (or the section's own Clear link), or the next typed text joins the old key.

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import KnowledgeGraph from '../KnowledgeGraph';
import apiKubernetes1 from '@api1/kubernetes1';

jest.mock('@api1/kubernetes1', () => ({
  __esModule: true,
  default: { knowledgeGraphFilterOptions: jest.fn(), knowledgeGraph: jest.fn(), knowledgeGraphGetNode: jest.fn(), knowledgeGraphGetEdge: jest.fn() },
}));
jest.mock('@api1/home', () => ({ __esModule: true, default: { getCloudAccounts: jest.fn(() => Promise.resolve([])) } }));
jest.mock('@lib/auth', () => ({ getCurrentTenant: () => ({ id: 't1' }), isTenantAdmin: () => false }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

// Stand-in for the chip builder. The input is uncontrolled, so — like the real component's
// inputValue / pendingChip state — half-typed text is owned by the builder, not the parent.
jest.mock('@components/k8s/common/LogQueryBuilderAutocomplete', () => {
  const MockQueryBuilder = ({ heading, queryItems, onQueryItemsChange }) => {
    const section = heading || 'Label';
    return (
      <div>
        <input
          aria-label={`${section} input`}
          onKeyDown={(e) => {
            if (e.key !== 'Enter') return;
            const [label, value] = e.target.value.split('=');
            onQueryItemsChange([...(queryItems || []), { id: `${label}-${value}`, label, operator: '=', value }]);
            e.target.value = '';
          }}
        />
      </div>
    );
  };
  return { __esModule: true, default: MockQueryBuilder, PropertyFilterHelp: () => null };
});

const input = (section) => screen.getByLabelText(`${section} input`);
const type = (section, text) => fireEvent.change(input(section), { target: { value: text } });
const addChip = (section, text) => {
  type(section, text);
  fireEvent.keyDown(input(section), { key: 'Enter' });
};

beforeEach(() => {
  jest.clearAllMocks();
  apiKubernetes1.knowledgeGraphFilterOptions.mockResolvedValue({ data: { data: { kg_get_filter_options: { data: {} } } } });
  apiKubernetes1.knowledgeGraph.mockResolvedValue({ data: { data: { kg_get_complete_graph: { data: { nodes: [], edges: [] } } } } });
});

const renderGraph = async () => {
  render(<KnowledgeGraph />);
  await waitFor(() => expect(apiKubernetes1.knowledgeGraph).toHaveBeenCalled());
};

it('Clear All empties half-typed Label and Attribute filters', async () => {
  await renderGraph();

  type('Label', 'app = ');
  type('Attribute', 'region = ');
  fireEvent.click(screen.getByTestId('kg-clear-filters-btn'));

  expect(input('Label')).toHaveValue('');
  expect(input('Attribute')).toHaveValue('');
});

it.each([
  ['Attribute', 'Label', 'Clear attributes'],
  ['Label', 'Attribute', 'Clear labels'],
])("the %s section's Clear link empties its half-typed text and leaves the other section alone", async (section, other, link) => {
  await renderGraph();

  addChip(section, 'instance_type=t3.micro');
  addChip(section, 'env=prod');
  type(section, 'region = ');
  type(other, 'team = ');
  fireEvent.click(screen.getByRole('button', { name: link }));

  expect(input(section)).toHaveValue('');
  expect(input(other)).toHaveValue('team = ');
});
