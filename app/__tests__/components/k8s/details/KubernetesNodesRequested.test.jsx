import { nodeRequested } from '@components/k8s/details/KubernetesNodes';

jest.mock('next/router', () => ({ useRouter: () => ({ query: {}, push: jest.fn() }) }));

describe('nodeRequested', () => {
  it('reads the sum of pod requests the agent reports, not what the node can allocate', () => {
    const meta = { cpu_allocated: 2.5, memory_allocated: 4096, cpu_allocatable: 8, memory_allocatable: 31557 };
    expect(nodeRequested(meta, 'cpu_allocated')).toBe(2.5);
    expect(nodeRequested(meta, 'memory_allocated')).toBe(4096);
  });

  it('keeps a real 0 (nothing requested)', () => {
    expect(nodeRequested({ cpu_allocated: 0 }, 'cpu_allocated')).toBe(0);
    expect(nodeRequested({ memory_allocated: '0' }, 'memory_allocated')).toBe(0);
  });

  it('is null when the store reports no per-node requests (ScienceLogic SL1), so the bar shows "-" rather than 0%', () => {
    const sl1Node = { cpu_capacity: 8, cpu_allocatable: 8, memory_capacity: 31557, memory_allocatable: 31557 };
    expect(nodeRequested(sl1Node, 'cpu_allocated')).toBeNull();
    expect(nodeRequested(sl1Node, 'memory_allocated')).toBeNull();
    expect(nodeRequested(undefined, 'cpu_allocated')).toBeNull();
    expect(nodeRequested({ cpu_allocated: null }, 'cpu_allocated')).toBeNull();
    expect(nodeRequested({ cpu_allocated: '' }, 'cpu_allocated')).toBeNull();
    expect(nodeRequested({ cpu_allocated: 'n/a' }, 'cpu_allocated')).toBeNull();
  });
});
