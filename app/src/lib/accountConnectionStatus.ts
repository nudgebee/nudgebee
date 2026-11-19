import { safeJSONParse } from 'src/utils/common';

// What the Connection column says about whether Nudgebee can still reach an
// account. The Status column is the user's enable/disable switch, so an account
// whose credentials the provider rejected still reads "active" there (#44702).
//
// Both signals come from the account's agent row:
//
//  - connection_status.events.auth_failures — counted by cloud-collector only
//    when the provider rejected the credential (its isAuthFailure deliberately
//    ignores 429s, 5xx and timeouts), and gone again after the next poll that
//    succeeds, because that poll replaces the whole `events` key.
//  - status — NOT_CONNECTED once a sync has genuinely failed. Who writes it
//    differs by account kind, and both are verdicts this column only reads:
//      * cluster and self-hosted accounts: AgentCheckAndUpdateStatus in
//        api-server, which retires an agent whose last_connected_at AND
//        relayLastSeenAt are both older than its threshold.
//      * cloud accounts: the cost sync alone. That same cron excludes AWS,
//        Azure and GCP non-proxy agents, and the resources and events jobs
//        report CONNECTED even when they fail (updateOrCreateAgentStatus in
//        cloud-collector, and the note on CloudFirstSync).
//
// So last_connected_at and last_synced_at are deliberately unused here: a
// failed cycle stamps them too, and where their age is the right question the
// backend has already asked it and stored the answer in status.

/** The status cloud-collector, the relay and the api-server cron write on failure. */
export const AGENT_NOT_CONNECTED = 'NOT_CONNECTED';

/** Tones are ds/Label's Status axis; this column never needs 'info' or 'neutral'. */
export interface AccountConnectionStatus {
  text: string;
  tone: 'success' | 'warning' | 'critical';
  tooltip: string;
}

interface AgentEventsStatus {
  auth_failures?: number;
  err?: string;
}

interface AgentSpendsStatus {
  err?: string;
}

interface AgentConnectionStatus {
  events?: AgentEventsStatus;
  spends?: AgentSpendsStatus;
}

/** The agent fields both account pages already receive. */
export interface AccountAgent {
  status?: string | null;
  status_message?: string | null;
  connection_status?: unknown;
}

const parseConnectionStatus = (value: unknown): AgentConnectionStatus => {
  if (typeof value === 'string') {
    return safeJSONParse(value) || {};
  }
  return value && typeof value === 'object' ? (value as AgentConnectionStatus) : {};
};

/** The agents of one account, which the list sends as JSON or as a parsed array. */
const parseAgents = (agents: unknown): AccountAgent[] => {
  const parsed = typeof agents === 'string' ? safeJSONParse(agents) : agents;
  return Array.isArray(parsed) ? parsed.filter((agent): agent is AccountAgent => !!agent && typeof agent === 'object') : [];
};

/**
 * Whether Nudgebee can still reach the account, from its agent rows, or null
 * when nothing has reported yet — an account mid-onboarding has nothing to say,
 * and claiming either health for it would be a guess.
 *
 * An account can carry more than one agent row, and one rejected credential
 * breaks collection for all of them, so the worst verdict wins.
 */
export function accountConnectionStatus(agents: unknown): AccountConnectionStatus | null {
  const rows = parseAgents(agents);
  if (rows.length === 0) {
    return null;
  }

  for (const agent of rows) {
    const events = parseConnectionStatus(agent.connection_status).events;
    if ((events?.auth_failures ?? 0) > 0) {
      const reason = events?.err ? ` The provider said: ${events.err}` : '';
      return {
        text: 'credentials rejected',
        tone: 'critical',
        tooltip: `The provider rejected Nudgebee's credentials for this account, so collection has stopped.${reason} Rotate the credential to reconnect it.`,
      };
    }
  }

  for (const agent of rows) {
    if (agent.status === AGENT_NOT_CONNECTED) {
      const reason = agent.status_message || parseConnectionStatus(agent.connection_status).spends?.err || '';
      return {
        text: 'not connected',
        tone: 'warning',
        tooltip: reason ? `The last report from this account failed: ${reason}` : 'This account has stopped reporting to Nudgebee.',
      };
    }
  }

  // A row written before anything reported carries no status, and reading that
  // as healthy is the one wrong answer here: it paints the account green on no
  // evidence, which is the bug this column exists to end.
  if (!rows.some((agent) => !!agent.status)) {
    return null;
  }

  return {
    text: 'connected',
    tone: 'success',
    tooltip: 'No credential or connection failure reported for this account.',
  };
}
