import { render, screen } from '@testing-library/react';
import NoisyNeighbourSummary from '../NoisyNeighbourSummary';

const gib = 1024 ** 3;
const eventWith = (data) => ({
  cluster: 'k8s-dev',
  evidences: [
    {
      type: 'json',
      data: JSON.stringify({
        name: 'noisy_neighbours',
        data: { node_name: 'gke-node-svbv', memory_allocatable: 12 * gib, memory_requested: 6 * gib, neighbours: [], ...data },
      }),
    },
  ],
});

describe('NoisyNeighbourSummary', () => {
  it('shows usage against allocatable when it was measured', () => {
    render(<NoisyNeighbourSummary row={eventWith({ memory_used: 3 * gib })} />);
    expect(screen.getByText('In use')).toBeInTheDocument();
    expect(screen.getByText(/\(25%\)$/)).toBeInTheDocument();
  });

  // The enricher omits memory_used when no pod on the node reported usage. Printed
  // as "0 GiB (0%)" it read a node at 87% as idle (#40163).
  it('says usage was not reported instead of printing 0%', () => {
    render(<NoisyNeighbourSummary row={eventWith({})} />);
    expect(screen.getByText('In use')).toBeInTheDocument();
    expect(screen.getByText('not reported')).toBeInTheDocument();
    expect(screen.queryByText(/NaN/)).not.toBeInTheDocument();
  });
});
