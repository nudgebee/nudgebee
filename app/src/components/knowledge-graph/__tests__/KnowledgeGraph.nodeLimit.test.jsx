// #44642: kg_get_complete_graph refuses a selection over its server-side node
// limit with a 400 (code kg_node_limit_exceeded). The page shows its "too large"
// state with that limit — not the load error with Retry, which would fail again,
// and not "No nodes match your filters".

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import KnowledgeGraph, { graphNodeLimitRefusal } from '../KnowledgeGraph';
import apiKubernetes1 from '@api1/kubernetes1';
import { toast } from '@ui/Toast';

jest.mock('@api1/kubernetes1', () => ({
  __esModule: true,
  default: { knowledgeGraphFilterOptions: jest.fn(), knowledgeGraph: jest.fn(), knowledgeGraphGetNode: jest.fn(), knowledgeGraphGetEdge: jest.fn() },
}));
jest.mock('@api1/home', () => ({ __esModule: true, default: { getCloudAccounts: jest.fn(() => Promise.resolve([])) } }));
jest.mock('@lib/auth', () => ({ getCurrentTenant: () => ({ id: 't1' }), isTenantAdmin: () => false }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

// "key=value" + Enter adds a Label chip and reports the KG query built from it.
jest.mock('@components/k8s/common/LogQueryBuilderAutocomplete', () => {
  const MockQueryBuilder = ({ heading, queryItems, onQueryItemsChange, onQueryChange }) => (
    <input
      aria-label={`${heading || 'Label'} input`}
      onKeyDown={(e) => {
        if (e.key !== 'Enter') return;
        const [label, value] = e.target.value.split('=');
        const next = [...(queryItems || []), { id: `${label}-${value}`, label, operator: '=', value }];
        onQueryItemsChange(next);
        onQueryChange({ query: JSON.stringify(next.map((c) => ({ key: c.label, value: c.value }))) });
      }}
    />
  );
  return { __esModule: true, default: MockQueryBuilder, PropertyFilterHelp: () => null };
});

const EMPTY_GRAPH = { data: { data: { kg_get_complete_graph: { data: { nodes: [], edges: [] } } } } };
// What queryGraphQL resolves with when api-server answers 400: the gateway turns
// it into an errors entry carrying the upstream status and body.
const NODE_LIMIT_REFUSAL = {
  status: 200,
  data: {
    data: { kg_get_complete_graph: null },
    errors: [
      {
        message: 'More than 10000 nodes match. Narrow the filters to load or download the graph.',
        path: ['kg_get_complete_graph'],
        extensions: {
          upstream: {
            status: 400,
            body: {
              message: 'More than 10000 nodes match. Narrow the filters to load or download the graph.',
              code: 'kg_node_limit_exceeded',
              max_nodes: 10000,
            },
          },
        },
      },
    ],
  },
};
const GATEWAY_502 = { data: { errors: [{ message: 'parse_failed' }] }, status: 502 };

const applyButton = () => screen.getByTestId('kg-apply-filters-btn');

beforeEach(() => {
  jest.clearAllMocks();
  apiKubernetes1.knowledgeGraphFilterOptions.mockResolvedValue({ data: { data: { kg_get_filter_options: { data: {} } } } });
  apiKubernetes1.knowledgeGraph.mockResolvedValue(EMPTY_GRAPH);
});

const applyLabelFilter = async (value) => {
  fireEvent.keyDown(screen.getByLabelText('Label input'), { key: 'Enter', target: { value } });
  fireEvent.click(applyButton());
};

it('a selection over the server node limit shows the too-large state with that limit', async () => {
  render(<KnowledgeGraph />);
  await waitFor(() => expect(apiKubernetes1.knowledgeGraph).toHaveBeenCalledTimes(1));
  apiKubernetes1.knowledgeGraph.mockResolvedValueOnce(NODE_LIMIT_REFUSAL);

  await applyLabelFilter('app=web');

  await screen.findByText('Graph Too Large to Render');
  expect(screen.getByText(/more than 10,000/)).toBeInTheDocument();
  // The limit hit is the server's, not the 1,500-node drawing limit.
  expect(screen.getByText(/too many to load\./)).toBeInTheDocument();
  expect(screen.queryByText(/exceeds the limit of 1,500/)).not.toBeInTheDocument();
  expect(screen.queryByTestId('kg-load-error')).not.toBeInTheDocument();
  expect(screen.queryByTestId('kg-empty-filtered')).not.toBeInTheDocument();
  expect(toast.error).not.toHaveBeenCalled();
  // Nothing was loaded, so there is nothing to download either.
  expect(document.getElementById('kg-download-btn')).toBeDisabled();
});

it('the next selection that fits clears the refusal', async () => {
  render(<KnowledgeGraph />);
  await waitFor(() => expect(apiKubernetes1.knowledgeGraph).toHaveBeenCalledTimes(1));
  apiKubernetes1.knowledgeGraph.mockResolvedValueOnce(NODE_LIMIT_REFUSAL);
  await applyLabelFilter('app=web');
  await screen.findByText('Graph Too Large to Render');

  await applyLabelFilter('tier=db');

  await screen.findByTestId('kg-empty-filtered');
  expect(screen.queryByText('Graph Too Large to Render')).not.toBeInTheDocument();
});

describe('graphNodeLimitRefusal', () => {
  it('returns the limit for the node-limit refusal and 0 for anything else', () => {
    expect(graphNodeLimitRefusal(NODE_LIMIT_REFUSAL)).toBe(10000);
    expect(graphNodeLimitRefusal(GATEWAY_502)).toBe(0);
    expect(graphNodeLimitRefusal(EMPTY_GRAPH)).toBe(0);
    expect(graphNodeLimitRefusal(undefined)).toBe(0);
    // A 400 without the code is still a failure: the code is what marks a refusal.
    expect(graphNodeLimitRefusal({ data: { errors: [{ message: 'x', extensions: { upstream: { status: 400, body: {} } } }] } })).toBe(0);
  });
});
