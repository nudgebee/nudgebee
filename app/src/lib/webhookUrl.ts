/**
 * Inbound-webhook receiver URL for a webhook integration row.
 *
 * The endpoint segment follows the `/api/webhooks/{endpoint}` route convention:
 * an integration's endpoint is its name with the `_webhook` suffix dropped and
 * underscores turned into hyphens (`pagerduty_webhook` -> `pagerduty`,
 * `prometheus_alertmanager_webhook` -> `prometheus-alertmanager`). That is the
 * same mapping `webhookConfig` in IntegrationDynamicFormModal spells out
 * per-integration, so deriving it here keeps the table's URL identical to the
 * one the Add/Edit modal shows after a webhook is created — without a second
 * copy of that map to drift.
 */

type ConfigValue = { name?: string; value?: string };

// The shared secret that identifies a webhook, pulled from the row's config
// values. Webhook tokens are returned in the listing unmasked (unlike provider
// credentials), which is what lets us build the URL client-side.
export const getWebhookToken = (configValues: ConfigValue[] | undefined | null): string => {
  if (!Array.isArray(configValues)) return '';
  return configValues.find((c) => c?.name === 'token')?.value || '';
};

export const buildWebhookUrl = (integrationName: string | undefined | null, token: string): string => {
  if (!integrationName || !integrationName.endsWith('_webhook') || !token) return '';
  // Origin is only known in the browser; skip during SSR (the row re-renders on the client).
  if (typeof window === 'undefined') return '';
  const endpoint = integrationName.replace(/_webhook$/, '').replace(/_/g, '-');
  // Encode the token: the receiver reads it with url.Query().Get("token"), which
  // decodes `+` to a space — so a token with URL-special chars must be encoded to
  // survive the round trip. Tokens are hex today (a no-op here), so this stays
  // byte-identical to the URL the modal shows while guarding the general case.
  return `${window.location.origin}/api/webhooks/${endpoint}?token=${encodeURIComponent(token)}`;
};

export const buildWebhookBaseUrl = (integrationName: string | undefined | null): string => {
  if (!integrationName || !integrationName.endsWith('_webhook')) return '';
  if (typeof window === 'undefined') return '';
  const endpoint = integrationName.replace(/_webhook$/, '').replace(/_/g, '-');
  return `${window.location.origin}/api/webhooks/${endpoint}`;
};

// What a sender that can set headers is given to send the token as
// `Authorization: Bearer` (the receiver reads it there, extractWebhookToken):
// - 'token':  the sender has its own Bearer field and takes the bare token;
// - 'header': the value of a header the user names `Authorization`;
// - 'json':   a JSON object of headers (Datadog's Custom Headers).
export type HeaderAuthFormat = 'token' | 'header' | 'json';

export const buildHeaderAuthValue = (format: HeaderAuthFormat, token: string): string => {
  if (format === 'token') return token;
  if (format === 'json') return JSON.stringify({ Authorization: `Bearer ${token}` });
  return `Bearer ${token}`;
};

// A curl POST of a JSON body to a webhook URL with the token in the
// Authorization header, for a sender the user writes (a script, a CI job).
export const buildWebhookCurlExample = (url: string, token: string, body: string): string => {
  return `curl -X POST '${url}' \\
  -H 'Authorization: Bearer ${token}' \\
  -H 'Content-Type: application/json' \\
  -d '${body}'`;
};

// Alertmanager receiver that sends the token as `Authorization: Bearer` rather
// than in the URL: Alertmanager logs the full webhook URL on every failed
// delivery, but never http_config.authorization. A receiver alone receives
// nothing, so the snippet also carries the child route; `continue: true` keeps
// the user's existing receivers getting the same alerts.
export const buildAlertmanagerReceiverSnippet = (url: string, token: string): string => {
  return `route:
  routes:
    # Add as the first child of your existing route.
    - receiver: 'nudgebee'
      continue: true

receivers:
  - name: 'nudgebee'
    webhook_configs:
      - url: '${url}'
        send_resolved: true
        http_config:
          authorization:
            type: Bearer
            credentials: '${token}'`;
};

// Python for a ScienceLogic SL1 Run Book "Snippet" action. The same Snippet goes on
// two actions: one aligned to an Active Events automation policy (STATUS "firing")
// and one to a Cleared Events policy (STATUS "resolved"). Every value is a run-book
// variable, so it is the same for every event. The token travels in the
// Authorization header. Contract: api-server/services/integrations/sciencelogic_webhook.go.
export const buildScienceLogicSnippet = (url: string, token: string): string => {
  return `import requests

STATUS = "firing"  # "resolved" in the action on the Cleared Events policy
URL = "${url}"
TOKEN = "${token}"


def v(key):
    value = EM7_VALUES.get(key)
    return "" if value is None else str(value).strip()


body = {
    "status": STATUS,
    "event_id": v("%e"),
    "policy_id": v("%3"),
    "policy_name": v("%_event_policy_name"),
    "policy_external_id": v("%E"),
    "organization_id": v("%o"),
    "organization": v("%O"),
    "entity_type": v("%1"),
    "entity_id": v("%x"),
    "entity_name": v("%X"),
    "sub_entity_id": v("%y"),
    "sub_entity_name": v("%Y"),
    "ip": v("%a"),
    "severity": v("%s"),
    "severity_text": v("%S"),
    "message": v("%M"),
    "url": v("%H"),
    "counter": v("%c"),
    "first_seen": v("%D"),
    "last_seen": v("%d"),
    "cleared_at": v("%5"),
    "cleared_by": v("%4"),
}
r = requests.post(URL, json=body, headers={"Authorization": "Bearer " + TOKEN}, timeout=15)
EM7_RESULT = "HTTP %s %s" % (r.status_code, r.text[:300])`;
};
