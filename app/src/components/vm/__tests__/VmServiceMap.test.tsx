import { render, screen, waitFor, fireEvent } from '@testing-library/react';
import VmServiceMap from '@components/vm/VmServiceMap';
import { edgeLabel, withLatencyInSeconds } from '@components/vm/vmServiceMapData';
import apiVm from '@api1/vm';

jest.mock('@api1/vm', () => ({ __esModule: true, default: { getServiceMap: jest.fn() } }));
jest.mock('elkjs/lib/elk.bundled.js', () => ({
  __esModule: true,
  default: class {
    layout(g: any) {
      return Promise.resolve({ children: g.children.map((c: any, i: number) => ({ ...c, x: i * 400, y: 0 })) });
    }
  },
}));
// ReactFlow needs a measured canvas; render the props the map hands it instead.
jest.mock('reactflow', () => ({
  __esModule: true,
  default: (props: any) => (
    <div>
      {props.edges.map((e: any) => (
        <button
          key={e.id}
          data-testid='edge'
          data-bytes-sent={e.data.BytesSent}
          data-bytes-received={e.data.BytesReceived}
          onClick={(ev) => props.onEdgeClick(ev, e)}
        >
          {e.data.label}
        </button>
      ))}
      {props.nodes.map((n: any) => (
        <button key={n.id} data-testid='node' onClick={(ev) => props.onNodeClick(ev, n)}>
          {n.id}
        </button>
      ))}
    </div>
  ),
  ReactFlowProvider: ({ children }: any) => <>{children}</>,
  Controls: () => null,
  Background: () => null,
  BackgroundVariant: { Lines: 'lines' },
  useNodesState: (init: any) => {
    const React = require('react');
    const [n, setN] = React.useState(init);
    return [n, setN, jest.fn()];
  },
  useEdgesState: (init: any) => {
    const React = require('react');
    const [e, setE] = React.useState(init);
    return [e, setE, jest.fn()];
  },
}));
jest.mock('@components/k8s/details/CustomNode', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/k8s/details/CustomEdge', () => ({ __esModule: true, default: () => null }));

const app = (name: string, upstreams: any[] = [], downstreams: any[] = []) => ({
  Id: { kind: 'SystemdService', name, namespace: 'host-a' },
  Upstreams: upstreams,
  Downstreams: downstreams,
});
// The API reports latency in milliseconds (latency_ms).
const link = { Id: 'host-a:SystemdService:demo-api.service', Protocol: 'http', RequestCount: 432, FailureCount: 49, Latency: 82.64 };
const apps = [
  app('demo-web.service', [link]),
  app('demo-api.service', [], [{ ...link, Id: { kind: 'SystemdService', name: 'demo-web.service', namespace: 'host-a' } }]),
];

describe('edgeLabel', () => {
  it('shows protocol, requests, errors and latency', () => {
    expect(edgeLabel({ ...link, Latency: 0.08264 })).toBe('http · 432 req · 49 err · 82.64 ms');
  });
  it('says there is no traffic data when the API has none', () => {
    expect(edgeLabel({ Protocol: 'http' })).toBe('http · no traffic data');
    expect(edgeLabel({})).toBe('no traffic data');
  });
  it('converts latency from milliseconds to seconds', () => {
    expect(withLatencyInSeconds(apps[0]).Upstreams[0].Latency).toBeCloseTo(0.08264);
  });
});

describe('VmServiceMap', () => {
  beforeEach(() => (apiVm.getServiceMap as jest.Mock).mockResolvedValue(apps));

  it('hands the edge bytes per second, not the window total the API sends', async () => {
    (apiVm.getServiceMap as jest.Mock).mockResolvedValue([
      app('demo-web.service', [{ ...link, BytesSent: 9000, BytesReceived: 9120331 }]),
      app('demo-api.service', [], [{ ...link, Id: { kind: 'SystemdService', name: 'demo-web.service', namespace: 'host-a' } }]),
    ]);
    render(<VmServiceMap accountId='a1' />);
    const edge = await screen.findByTestId('edge');
    expect(edge).toHaveAttribute('data-bytes-sent', '10');
    expect(Number(edge.getAttribute('data-bytes-received'))).toBeCloseTo(9120331 / 900);
  });

  it('labels each edge with its requests, errors and latency', async () => {
    render(<VmServiceMap accountId='a1' />);
    expect(await screen.findByText('http · 432 req · 49 err · 82.64 ms')).toBeInTheDocument();
  });

  it('opens the connection details when an edge is clicked', async () => {
    render(<VmServiceMap accountId='a1' />);
    fireEvent.click(await screen.findByTestId('edge'));
    const details = await screen.findByTestId('vm-edge-details');
    expect(details).toHaveTextContent('demo-web.service (host-a)');
    expect(details).toHaveTextContent('432 req');
    expect(details).toHaveTextContent('49');
    expect(details).toHaveTextContent('82.64 ms');
  });

  it('opens the service details when a service is clicked', async () => {
    render(<VmServiceMap accountId='a1' />);
    await waitFor(() => expect(screen.getAllByTestId('node')).toHaveLength(2));
    fireEvent.click(screen.getAllByTestId('node')[0]);
    const details = await screen.findByTestId('vm-node-details');
    expect(details).toHaveTextContent('demo-api.service (host-a)');
    expect(details).toHaveTextContent('82.64 ms');
  });
});
