import { safeJSONParse } from 'src/utils/common';

// Integration health (#42309) as the Integrations list shows it.
//
// integration_health is computed by api-server from signals it already stores
// (MCP verdicts, the provider check cron, the agent's own reports): an overall
// verdict, the worst across the accounts the viewer can see, and one entry per
// scope — an account id, or '*' when the verdict is not per account. It is not
// the integration's status, which only says whether it is switched on.

const STATUS = {
  healthy: { label: 'Healthy', tone: 'success' },
  unhealthy: { label: 'Unhealthy', tone: 'critical' },
  unknown: { label: 'Unknown', tone: 'neutral' },
};

const statusOf = (entry) => (entry?.status && STATUS[entry.status] ? entry.status : 'unknown');

export function parseIntegrationHealth(raw) {
  if (!raw) return null;
  const parsed = typeof raw === 'string' ? safeJSONParse(raw) : raw;
  return parsed && typeof parsed === 'object' ? parsed : null;
}

/**
 * Summarise an integration's health for one table cell and its tooltip.
 *
 * Returns { status, label, tone, reason, checkedAt, scopes }, where scopes is
 * [{ key, name, status, label, reason, checkedAt }] sorted by name, with account
 * ids replaced by the linked account's name.
 */
export function summarizeIntegrationHealth(item) {
  const health = parseIntegrationHealth(item?.integration_health);
  const accountNames = {};
  for (const a of Array.isArray(item?.integrations_cloud_accounts) ? item.integrations_cloud_accounts : []) {
    if (a?.cloud_account_id) accountNames[a.cloud_account_id] = a.cloud_account_name || a.cloud_account_id;
  }

  const scopes = Object.entries(health?.scopes || {})
    .map(([key, entry]) => {
      const status = statusOf(entry);
      return {
        key,
        name: key === '*' ? 'All accounts' : accountNames[key] || key,
        status,
        label: STATUS[status].label,
        reason: entry?.reason || '',
        checkedAt: entry?.last_checked_at || null,
      };
    })
    .sort((a, b) => a.name.localeCompare(b.name));

  const status = statusOf(health?.overall);
  // The most recent check among the scopes that share the overall verdict.
  const checkedAt =
    scopes
      .filter((s) => s.status === status && s.checkedAt)
      .map((s) => s.checkedAt)
      .sort()
      .pop() || null;

  return {
    status,
    label: STATUS[status].label,
    tone: STATUS[status].tone,
    reason: health?.overall?.reason || '',
    checkedAt,
    scopes,
  };
}
