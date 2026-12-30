import apiVm from '@api1/vm';
import k8sApi from '@api1/kubernetes';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  ...jest.requireActual('@lib/HttpService'),
  queryGraphQL: jest.fn(),
}));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: { getAgentHealth: jest.fn() } }));

const mockQuery = queryGraphQL as jest.Mock;
const mockHealth = k8sApi.getAgentHealth as jest.Mock;

// last_connected_at is when the proxy agent's session started; it does not move while
// the session stays up. "Last seen" must come from the relay's heartbeat when that is later.
describe('VM agents last seen', () => {
  beforeEach(() => {
    mockQuery.mockResolvedValue({
      data: { data: { integrations: { rows: [{ id: 'int-1', name: 'agent', status: 'ENABLED', created_at: '2026-11-01T00:00:00Z' }] } } },
    });
  });

  it('shows the relay heartbeat, not the session start, for a long-lived session', async () => {
    mockHealth.mockResolvedValue({
      data: [
        {
          cloud_account_id: 'acc-1',
          status: 'CONNECTED',
          last_connected_at: '2026-11-19T08:00:00Z',
          connection_status: { relayLastSeenAt: '2026-11-22T11:40:00Z' },
        },
      ],
    });
    const [agent] = await apiVm.fetchAgents('acc-1');
    expect(agent.connected).toBe(true);
    expect(agent.last_seen_at).toBe('2026-11-22T11:40:00Z');
  });

  it('keeps the session start when the heartbeat is older (a fresh session)', async () => {
    mockHealth.mockResolvedValue({
      data: [
        {
          cloud_account_id: 'acc-1',
          status: 'CONNECTED',
          last_connected_at: '2026-11-22T11:45:00Z',
          connection_status: { relayLastSeenAt: '2026-11-22T11:40:00Z' },
        },
      ],
    });
    const [agent] = await apiVm.fetchAgents('acc-1');
    expect(agent.last_seen_at).toBe('2026-11-22T11:45:00Z');
  });
});
