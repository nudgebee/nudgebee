import { logsServedBy } from '@utils/logsServedBy';

/**
 * Why an account is not healthy, in one line, and where its health page is.
 *
 * Admin → Connections and the Setup page's account rows show an account as
 * Disconnected/Degraded; the account's health page (/agentHealth) is where the
 * reason has always been. This puts the same reason beside the status, so a
 * user does not have to know to open that page to find out what to fix (#41126).
 *
 * - Not connected: the text the health page's banner shows — the agent row's
 *   `status_message` when set (for a cloud account, the cost sync's own error,
 *   e.g. "failed to read BigQuery row: context canceled"), otherwise the banner's
 *   default. A cloud row with no message falls back to the first sync error.
 * - Connected but degraded: the components that make `checkConnections` read
 *   amber, named as the health page names them, each with its own error when the
 *   agent reported one. Kept to exactly those checks so the reason always explains
 *   the status pill it sits next to.
 *
 * Returns '' for a healthy account.
 */

const AGENT_CONNECTED = 'CONNECTED';
const NO_AGENT = 'No agent has connected yet';
const NO_SYNC = 'No sync has reported yet';
const AGENT_NOT_CONNECTED = 'The Agent is not connected';
const PROXY_AGENT_NOT_CONNECTED = 'The Proxy Agent is not connected';
// Same freshness rule as isConnectedUsingDate in ClusterStatusIndicator / agentHealth.
const STALE_AFTER_MS = 2 * 24 * 3600 * 1000;

// The cloud sync services, in the order the health page's table lists them.
const CLOUD_SERVICES = [
  { key: 'events', label: 'Events', at: 'end' },
  { key: 'spends', label: 'Spends', at: 'updated_at' },
  { key: 'resources', label: 'Resources', at: 'updated_at' },
  { key: 'recommendations', label: 'Recommendations', at: 'updated_at' },
];

const normalize = (value) => (typeof value === 'string' ? value.trim().toLowerCase() : '');

const isFresh = (at) => !!at && Date.now() - new Date(at).getTime() < STALE_AFTER_MS;

const describe = (label, error) => (error ? `${label}: ${error}` : `${label} disconnected`);

const parse = (value) => {
  if (typeof value !== 'string') return value || null;
  try {
    return JSON.parse(value);
  } catch {
    return null;
  }
};

const k8sDegradedParts = (cs) => {
  const providerStatus = cs.providerStatus;
  const servedByHealthyIntegration = (signal) => !!providerStatus?.[signal]?.integration_id && !!providerStatus[signal].connected;
  const parts = [];
  if (!cs.relayConnection) parts.push(describe('Relay'));
  if (!cs.prometheusConnection && !servedByHealthyIntegration('metrics')) {
    parts.push(describe('Prometheus', providerStatus?.metrics?.integration_id ? providerStatus.metrics.error : cs.prometheusConnectionError));
  }
  const logs = logsServedBy(cs);
  if (logs.by === 'clickhouse' ? !logs.connected : !cs.logsConnection && !servedByHealthyIntegration('logs')) {
    parts.push(describe('Logs', logs.error));
  }
  if (!cs.opencostConnection && !cs.opencostServerSide) parts.push(describe('OpenCost', cs.opencostConnectionError));
  if (!cs.nodeAgentConnection) parts.push(describe('Node Agent', cs.nodeAgentConnectionError));
  return parts;
};

const cloudDegradedParts = (cs) =>
  CLOUD_SERVICES.filter((s) => !isFresh(cs[s.key]?.[s.at])).map((s) => (cs[s.key]?.err ? `${s.label}: ${cs[s.key].err}` : `${s.label} not synced`));

const selfHostedDegradedParts = (cs) =>
  Object.values(cs.datasources || {})
    .filter((d) => d?.status !== 'healthy')
    .map((d) => (d?.error ? `${d.name || 'Datasource'}: ${d.error}` : `${d?.name || 'Datasource'} ${d?.status || 'unhealthy'}`));

/**
 * @param {{ cloudProvider?: string, agent?: object | null }} account the account's
 *   provider and its agent row (`accounts_list` → agents[0], or an
 *   `agents_list_health` row). No agent row at all is a reason in itself.
 * @returns {string}
 */
export const accountHealthReason = ({ cloudProvider, agent } = {}) => {
  const provider = normalize(cloudProvider);
  const isK8s = provider === 'k8s';
  const isSelfHosted = provider === 'selfhosted';
  if (!agent || !agent.status) return isK8s || isSelfHosted ? NO_AGENT : NO_SYNC;

  const cs = parse(agent.connection_status);
  if (agent.status !== AGENT_CONNECTED) {
    if (agent.status_message) return agent.status_message;
    if (isSelfHosted) return PROXY_AGENT_NOT_CONNECTED;
    if (!isK8s) {
      const err = CLOUD_SERVICES.map((s) => cs?.[s.key]?.err).find(Boolean);
      if (err) return err;
    }
    return AGENT_NOT_CONNECTED;
  }

  if (!cs) return isK8s ? 'The agent has not reported its components yet' : '';
  const parts = isK8s ? k8sDegradedParts(cs) : isSelfHosted ? selfHostedDegradedParts(cs) : cloudDegradedParts(cs);
  return parts.join('; ');
};

/**
 * The account's health page. Self-hosted accounts only have the Proxy Agent tab.
 * @param {string} accountId
 * @param {string} [cloudProvider]
 */
export const accountHealthHref = (accountId, cloudProvider) =>
  `/agentHealth?accountId=${encodeURIComponent(accountId)}#${normalize(cloudProvider) === 'selfhosted' ? 'proxy-agent' : 'agent'}`;
