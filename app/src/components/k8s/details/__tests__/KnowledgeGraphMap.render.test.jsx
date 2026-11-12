import { render, screen } from '@testing-library/react';
import KnowledgeGraphMap from '@components/k8s/details/KnowledgeGraphMap';

// The canvas itself is irrelevant here; what matters is that the component gets
// past "Computing layout..." to the point of mounting it, and what it asks it to fit.
let lastFlowProps = null;
jest.mock('reactflow', () => {
  const actual = jest.requireActual('reactflow');
  const Stub = () => null;
  const Flow = (props) => {
    lastFlowProps = props;
    return <div data-testid='kg-flow' />;
  };
  return { __esModule: true, ...actual, default: Flow, Controls: Stub, Background: Stub, MiniMap: Stub };
});

// ELK resolves asynchronously, which is exactly what flips the component from its
// loading render to its graph render.
jest.mock('elkjs/lib/elk.bundled.js', () => ({
  __esModule: true,
  default: class {
    layout(graph) {
      return Promise.resolve({ ...graph, children: graph.children.map((c, i) => ({ ...c, x: i * 250, y: 0 })) });
    }
  },
}));

// Two hosts and the switch both hang off — the shape a self-hosted VM "host down" event carries.
const NODES = [
  { id: 'n-app', node_type: 'ComputeInstance', specific_type: 'SelfHostedVM', properties: { name: 'app-vm-01' } },
  { id: 'n-db', node_type: 'ComputeInstance', specific_type: 'SelfHostedVM', properties: { name: 'db-vm-02' } },
  { id: 'n-sw', node_type: 'CloudResource', specific_type: 'NetworkSwitch', properties: { name: 'core-switch' } },
  { id: 'n-far', node_type: 'Service', properties: { name: 'unrelated-svc' } },
];
const EDGES = [
  { source_node_id: 'n-app', dest_node_id: 'n-db', relationship_type: 'CALLS' },
  { source_node_id: 'n-sw', dest_node_id: 'n-db', relationship_type: 'CONNECTED_TO' },
  { source_node_id: 'n-sw', dest_node_id: 'n-app', relationship_type: 'CONNECTED_TO' },
  { source_node_id: 'n-far', dest_node_id: 'n-app', relationship_type: 'CALLS' },
];

describe('KnowledgeGraphMap', () => {
  beforeEach(() => {
    lastFlowProps = null;
  });

  // Regression: a hook declared after the early returns made the post-layout render
  // run one more hook than the loading render, React threw #310 and the Investigate
  // page's Service Dependencies card came up blank on every event.
  it('renders the graph once layout finishes instead of throwing', async () => {
    const consoleError = jest.spyOn(console, 'error').mockImplementation(() => {});
    render(<KnowledgeGraphMap nodes={NODES} edges={EDGES} targetService='db-vm-02' />);

    expect(screen.getByText('Computing layout...')).toBeInTheDocument();
    expect(await screen.findByTestId('kg-flow')).toBeInTheDocument();
    expect(consoleError).not.toHaveBeenCalledWith(expect.stringMatching(/change in the order of Hooks|Rendered more hooks/));
    consoleError.mockRestore();
  });

  it('fits the initial view to the target and its direct neighbours only', async () => {
    render(<KnowledgeGraphMap nodes={NODES} edges={EDGES} targetService='db-vm-02' />);
    await screen.findByTestId('kg-flow');

    const focused = lastFlowProps.fitViewOptions.nodes.map((n) => n.id).sort();
    expect(focused).toEqual(['n-app', 'n-db', 'n-sw']);
  });

  it('shows the empty state when there are no nodes', async () => {
    render(<KnowledgeGraphMap nodes={[]} edges={[]} targetService='' />);
    expect(await screen.findByText('No service dependency data available')).toBeInTheDocument();
  });
});
