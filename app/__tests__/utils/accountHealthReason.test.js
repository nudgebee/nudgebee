import { accountHealthReason, accountHealthHref } from '@utils/accountHealthReason';
import { checkConnections } from '@shared/widgets/ClusterStatusIndicator';

const now = () => new Date().toISOString();
const daysAgo = (n) => new Date(Date.now() - n * 24 * 3600 * 1000).toISOString();

// A K8s agent's connection_status with every check checkConnections makes passing.
const healthyK8s = () => ({
  relayConnection: true,
  prometheusConnection: true,
  logsConnection: true,
  opencostConnection: true,
  nodeAgentConnection: true,
});

describe('accountHealthReason (#41126)', () => {
  describe('no agent row', () => {
    it('says no agent has connected for K8s and self-hosted', () => {
      expect(accountHealthReason({ cloudProvider: 'K8s' })).toBe('No agent has connected yet');
      expect(accountHealthReason({ cloudProvider: 'SelfHosted', agent: {} })).toBe('No agent has connected yet');
    });

    it('says no sync has reported for a cloud account', () => {
      expect(accountHealthReason({ cloudProvider: 'GCP', agent: null })).toBe('No sync has reported yet');
    });
  });

  describe('agent not connected', () => {
    it("uses the agent row's status_message, as the health page banner does", () => {
      const agent = { status: 'NOT_CONNECTED', status_message: 'failed to read BigQuery row: context canceled' };
      expect(accountHealthReason({ cloudProvider: 'GCP', agent })).toBe('failed to read BigQuery row: context canceled');
    });

    it("falls back to a cloud sync's own error when there is no status_message", () => {
      const agent = { status: 'NOT_CONNECTED', connection_status: { spends: { err: 'Access denied' } } };
      expect(accountHealthReason({ cloudProvider: 'AWS', agent })).toBe('Access denied');
    });

    it('parses a connection_status still in JSON string form', () => {
      const agent = { status: 'NOT_CONNECTED', connection_status: JSON.stringify({ events: { err: 'throttled' } }) };
      expect(accountHealthReason({ cloudProvider: 'Azure', agent })).toBe('throttled');
    });

    it("falls back to the health page banner's default text", () => {
      expect(accountHealthReason({ cloudProvider: 'K8s', agent: { status: 'NOT_CONNECTED' } })).toBe('The Agent is not connected');
      expect(accountHealthReason({ cloudProvider: 'AWS', agent: { status: 'NOT_CONNECTED' } })).toBe('The Agent is not connected');
      expect(accountHealthReason({ cloudProvider: 'SelfHosted', agent: { status: 'NOT_CONNECTED' } })).toBe('The Proxy Agent is not connected');
    });
  });

  describe('connected but degraded', () => {
    it('is empty for a healthy K8s agent', () => {
      const agent = { status: 'CONNECTED', connection_status: healthyK8s() };
      expect(checkConnections({ agent, cloud_provider: 'k8s' })).toBe(true);
      expect(accountHealthReason({ cloudProvider: 'K8s', agent })).toBe('');
    });

    it('names each failing K8s component with its own error, in the health page order', () => {
      const agent = {
        status: 'CONNECTED',
        connection_status: {
          ...healthyK8s(),
          prometheusConnection: false,
          prometheusConnectionError: 'dial tcp 10.0.0.1:9090: connection refused',
          nodeAgentConnection: false,
        },
      };
      expect(checkConnections({ agent, cloud_provider: 'k8s' })).toBe(false);
      expect(accountHealthReason({ cloudProvider: 'K8s', agent })).toBe(
        'Prometheus: dial tcp 10.0.0.1:9090: connection refused; Node Agent disconnected'
      );
    });

    it('does not blame Prometheus when a healthy integration serves metrics, mirroring checkConnections', () => {
      const agent = {
        status: 'CONNECTED',
        connection_status: {
          ...healthyK8s(),
          prometheusConnection: false,
          opencostConnection: false,
          opencostConnectionError: 'opencost unreachable',
          providerStatus: { metrics: { integration_id: 'int-1', connected: true } },
        },
      };
      expect(accountHealthReason({ cloudProvider: 'K8s', agent })).toBe('OpenCost: opencost unreachable');
    });

    it('treats server-side OpenCost as healthy', () => {
      const agent = { status: 'CONNECTED', connection_status: { ...healthyK8s(), opencostConnection: false, opencostServerSide: true } };
      expect(accountHealthReason({ cloudProvider: 'K8s', agent })).toBe('');
    });

    it('names stale cloud syncs, with their error when there is one', () => {
      const agent = {
        status: 'CONNECTED',
        connection_status: {
          events: { end: now() },
          spends: { updated_at: daysAgo(3), err: 'quota exceeded' },
          resources: { updated_at: now() },
          recommendations: {},
        },
      };
      expect(checkConnections({ agent, cloud_provider: 'aws' })).toBe(false);
      expect(accountHealthReason({ cloudProvider: 'AWS', agent })).toBe('Spends: quota exceeded; Recommendations not synced');
    });

    it('names unhealthy self-hosted datasources', () => {
      const agent = {
        status: 'CONNECTED',
        connection_status: {
          datasources: {
            a: { name: 'pg-main', status: 'healthy' },
            b: { name: 'loki', status: 'unhealthy', error: 'connection refused' },
          },
        },
      };
      expect(accountHealthReason({ cloudProvider: 'SelfHosted', agent })).toBe('loki: connection refused');
    });
  });
});

describe('accountHealthHref', () => {
  it('opens the Agent tab for K8s and cloud accounts', () => {
    expect(accountHealthHref('acc-1', 'K8s')).toBe('/agentHealth?accountId=acc-1#agent');
    expect(accountHealthHref('acc-2', 'GCP')).toBe('/agentHealth?accountId=acc-2#agent');
  });

  it('opens the Proxy Agent tab for self-hosted accounts, the only tab they have', () => {
    expect(accountHealthHref('vm-1', 'SelfHosted')).toBe('/agentHealth?accountId=vm-1#proxy-agent');
  });
});
