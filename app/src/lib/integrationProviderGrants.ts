// Per-integration-type grants on the synthetic module `integrations.<type>`,
// where <type> is the stored integration type lowercased (integrations.type,
// the `integration_name` the write actions carry). One module, two meanings:
//
//   Write — MANAGE (#40997): add, edit, enable/disable and delete the
//     integrations of one observability provider (e.g. Datadog) without
//     managing every integration in the tenant. Offered for observability
//     providers only.
//   Read / Execute — USE (#41037): what a run that acts only through its
//     custom-role grants (an AI agent's run, automations) may do through an
//     integration of the type: Read uses it read-only, Execute also makes
//     changes (and covers read-only use). Checked by the run, not the gateway:
//     llm-server and runbook-server SecurityContext.MayUseIntegration. Write
//     does not imply use, and use does not imply Write.
//
// MANAGE grants cover only PROVIDER_GRANT_ACTIONS; listing and the other
// integration reads stay on the tenant-wide `integrations:Read`, which the role
// editor ticks alongside a Write box.
//
// The gateway admits PROVIDER_GRANT_ACTIONS for a holder of ANY provider grant;
// the API server decides the provider (api-server/services/api/
// actions_integration_authz.go, observabilityIntegrationTypes), against the
// stored type when the request names an existing integration by id. The Go
// list and OBSERVABILITY_INTEGRATION_PROVIDERS are pinned to each other by
// TestObservabilityIntegrationTypesMatchApp, which reads every
// `{ section: '…', type: '…' }` literal in this file — so the use-only list
// below is written `{ type, label }` and stays out of that match.
//
// Not a token scope: the API server never sees an API key's scopes, so a key
// limited to one provider would be enforced at the gateway alone. The token
// catalog does not list these modules and actionAllowedByTokenScopes does not
// match them.

import type { CatalogEntry } from '@lib/permissionCatalog';
import { getCloudProviderLabel } from 'src/utils/common';

// `section` is the provider id on the Integrations → Observability tab
// (SECTIONS_CONFIG in components/accounts/integration.jsx); `type` is what the
// API server stores. They differ for OTEL, whose stored type is otel_clickhouse.
export const OBSERVABILITY_INTEGRATION_PROVIDERS: ReadonlyArray<{ section: string; type: string }> = [
  { section: 'DATADOG', type: 'datadog' },
  { section: 'DYNATRACE', type: 'dynatrace' },
  { section: 'LAST9', type: 'last9' },
  { section: 'LOGGLY', type: 'loggly' },
  { section: 'LOKI', type: 'loki' },
  { section: 'SIGNOZ', type: 'signoz' },
  { section: 'OPENOBSERVE', type: 'openobserve' },
  { section: 'CUBEAPM', type: 'cubeapm' },
  { section: 'OBSERVE', type: 'observe' },
  { section: 'AZURE_APP_INSIGHTS', type: 'azure_app_insights' },
  { section: 'PROMETHEUS', type: 'prometheus' },
  { section: 'CHRONOSPHERE', type: 'chronosphere' },
  { section: 'ORION', type: 'orion' },
  { section: 'SCIENCELOGIC', type: 'sciencelogic' },
  { section: 'SITE24X7', type: 'site24x7' },
  { section: 'OTEL', type: 'otel_clickhouse' },
  { section: 'JAEGER', type: 'jaeger' },
  { section: 'NEWRELIC', type: 'newrelic' },
  { section: 'SPLUNK_OBSERVABILITY_PLATFORM', type: 'splunk_observability_platform' },
  { section: 'SPLUNK_ENTERPRISE', type: 'splunk_enterprise' },
  { section: 'SOLARWINDS', type: 'solarwinds' },
  { section: 'GRAFANA_TEMPO', type: 'grafana_tempo' },
  { section: 'ES', type: 'es' },
  { section: 'PINOT', type: 'pinot' },
  { section: 'HIVE', type: 'hive' },
];

export const PROVIDER_GRANT_MODULE_PREFIX = 'integrations.';

// The actions a provider grant covers: the 3 writes, plus the reads behind
// the add/edit form that the gateway now also admits for a provider-only
// holder (integrations_get_schema, integrations_check_connection,
// integrations_check_connection_config) — the API server decides whether the
// specific grant (tenant-wide, or scoped to one entry, or to any entry of the
// type) actually covers the request. Keep in lockstep with providerGrantActions
// in actions_integration_authz.go.
export const PROVIDER_GRANT_ACTIONS = new Set<string>([
  'integrations_create_config',
  'integrations_delete_config',
  'integrations_update_status',
  'integrations_get_schema',
  'integrations_check_connection',
  'integrations_check_connection_config',
]);

// What a provider-only role needs besides its provider (Write) grants: the
// integration list (actionHasIntegrationListGrant, below) and anything not in
// PROVIDER_GRANT_ACTIONS.
export const PROVIDER_GRANT_REQUIRES = 'integrations:Read';

const PROVIDER_BY_TYPE = new Map(OBSERVABILITY_INTEGRATION_PROVIDERS.map((p) => [p.type, p]));

// Integration types a run can USE that have no MANAGE grant: what llm-server
// tools resolve (the ConfigType of integration-configured tools,
// TicketAllIntegrationTypes, "mcp" for every MCP server) and what
// runbook-server steps name (ticketPlatforms, integration-typed task fields).
// Observability providers are usable too (llm-server checkObservabilityUse), so
// the use rows are both lists together. integrationProviderGrants.test.ts pins
// this list to those server sources.
export const USE_ONLY_INTEGRATION_TYPES: ReadonlyArray<{ type: string; label: string }> = [
  { type: 'argocd', label: 'ArgoCD' },
  { type: 'clickhouse', label: 'ClickHouse' },
  { type: 'freshdesk', label: 'Freshdesk' },
  { type: 'github', label: 'GitHub' },
  { type: 'gitlab', label: 'GitLab' },
  { type: 'jira', label: 'Jira' },
  // One type for every MCP server: the run checks "mcp", not the server.
  { type: 'mcp', label: 'MCP servers' },
  { type: 'mongodb_proxy', label: 'MongoDB' },
  { type: 'mssql', label: 'SQL Server' },
  { type: 'mysql', label: 'MySQL' },
  { type: 'oracle', label: 'Oracle' },
  { type: 'pagerduty', label: 'PagerDuty' },
  { type: 'postgresql', label: 'PostgreSQL' },
  { type: 'rabbitmq', label: 'RabbitMQ' },
  { type: 'redis', label: 'Redis' },
  { type: 'servicenow', label: 'ServiceNow' },
  { type: 'ssh', label: 'SSH' },
  { type: 'zenduty', label: 'ZenDuty' },
];

// Every type a role can grant use of → its display name.
const LABEL_BY_TYPE = new Map<string, string>([
  ...OBSERVABILITY_INTEGRATION_PROVIDERS.map((p): [string, string] => [p.type, getCloudProviderLabel(p.section)]),
  ...USE_ONLY_INTEGRATION_TYPES.map((t): [string, string] => [t.type, t.label]),
]);

// The MANAGE grant module for an integration type, or null when the type has
// no provider grant (webhooks, ticketing, cloud accounts, …).
export function providerGrantModule(integrationType: string | null | undefined): string | null {
  const type = String(integrationType ?? '').toLowerCase();
  return PROVIDER_BY_TYPE.has(type) ? PROVIDER_GRANT_MODULE_PREFIX + type : null;
}

// Account-scoped AND integration-scoped grants are baked into the session as
// `scoped:<module>:<Class>` keys (api-server ScopedPermissionPrefix /
// GetScopedPermissionKeys / GetScopedIntegrationPermissionKeys). Keep this
// value in lockstep with that Go constant and with rpcGateway.ts's own copy.
const SCOPED_PERMISSION_PREFIX = 'scoped:';

// Whether `module` is an observability provider's grant module — the only
// modules whose Write the gateway honours. Strips a leading `scoped:` first:
// the gateway cannot tell an integration-scoped grant (narrows the write to
// one entry — the API server decides which, by id) from an account-scoped one
// (stays inert for this module, same as an unscoped grant does today) just
// from the module name, so it admits either and leaves the real decision to
// canManageIntegrationProvider.
export function isProviderGrantModule(module: string): boolean {
  const bare = module.startsWith(SCOPED_PERMISSION_PREFIX) ? module.slice(SCOPED_PERMISSION_PREFIX.length) : module;
  return bare.startsWith(PROVIDER_GRANT_MODULE_PREFIX) && PROVIDER_BY_TYPE.has(bare.slice(PROVIDER_GRANT_MODULE_PREFIX.length));
}

// Display name for an integration grant module (`integrations.es` →
// "Elasticsearch", `integrations.mcp` → "MCP servers"), or null for any other
// module.
export function integrationGrantLabel(module: string): string | null {
  if (!module.startsWith(PROVIDER_GRANT_MODULE_PREFIX)) return null;
  return LABEL_BY_TYPE.get(module.slice(PROVIDER_GRANT_MODULE_PREFIX.length)) ?? null;
}

// Gateway half of the check: does the caller hold any provider grant that could
// cover this action? The API server then decides which provider. Use grants
// (Read / Execute) admit nothing here.
export function actionHasProviderGrant(actionName: string, permissions: string[]): boolean {
  if (!PROVIDER_GRANT_ACTIONS.has(actionName)) return false;
  return permissions.some((p) => p.endsWith(':Write') && isProviderGrantModule(p.slice(0, -':Write'.length)));
}

// The read-only "browse the catalog" actions classified to the bare
// `integrations` module (actionHasCustomGrant checks that exact key, so a
// type-level or entry-level integrations.<type> grant — no matching bare
// key — admits nothing there). Their handlers (admin_get_integrations_v2 /
// _grouping_v2) carry a ScopedRowFilter that restricts the rows to exactly
// such a grant's types/entries, so admitting the ACTION here just lets the
// request reach the handler that already does the real, precise filtering —
// same shape as actionHasProviderGrant for the write side.
const INTEGRATION_LIST_ACTIONS = new Set<string>(['integrations_list', 'integrations_aggregate']);

// Unlike isProviderGrantModule, this is deliberately NOT limited to
// PROVIDER_BY_TYPE (observability providers): a use-only type (github, jira,
// postgresql, …) still names a type-level or entry-level grant, which is
// exactly what the backend's GrantedIntegrationTypes/ScopedIntegrationIds
// (api-server SecurityContext) also don't restrict by.
function hasAnyIntegrationModuleGrant(permissions: string[]): boolean {
  return permissions.some((p) => {
    const bare = p.startsWith(SCOPED_PERMISSION_PREFIX) ? p.slice(SCOPED_PERMISSION_PREFIX.length) : p;
    return bare.startsWith(PROVIDER_GRANT_MODULE_PREFIX);
  });
}

export function actionHasIntegrationListGrant(actionName: string, permissions: string[]): boolean {
  if (!INTEGRATION_LIST_ACTIONS.has(actionName)) return false;
  return hasAnyIntegrationModuleGrant(permissions);
}

// Distinct display labels for every type the holder has a type-level or
// entry-level grant on (bare or scoped:) — for telling a grants-only holder
// which integrations they can see, on a page (the Integrations catalog,
// accounts/integration.jsx) that itself has no per-provider permission
// awareness: it shows every provider's tiles uniformly to whoever can reach
// it at all, so without this the holder has no way to tell which of those
// tiles their own grant actually covers.
export function grantedIntegrationTypeLabels(permissions: string[]): string[] {
  const labels = new Set<string>();
  for (const p of permissions) {
    const bare = p.startsWith(SCOPED_PERMISSION_PREFIX) ? p.slice(SCOPED_PERMISSION_PREFIX.length) : p;
    const label = integrationGrantLabel(bare.split(':')[0]);
    if (label) labels.add(label);
  }
  return [...labels].sort((a, b) => a.localeCompare(b));
}

// The USE boxes' tooltip. No RPC action is classified to them, so there is no
// action list to show; this says what the box does instead.
function useNotes(label: string): CatalogEntry['notes'] {
  return {
    Read: `An AI agent or automation running as this role may read through ${label} integrations. Checked when the run uses one.`,
    Execute: `An AI agent or automation running as this role may make changes through ${label} integrations (includes Read data). Checked when the run uses one.`,
  };
}

// Role-editor rows for the integration grants, one per type, sorted by name:
// Read and Execute (use) for every type, Write (manage) for observability
// providers only. Manage does not imply use, so the rows' classes are not
// coupled; only Write brings integrations:Read along.
export function providerGrantCatalogEntries(actionComments: Record<string, string | undefined> = {}): CatalogEntry[] {
  const manageActions = [...PROVIDER_GRANT_ACTIONS].sort().map((name) => ({ name, description: actionComments[name]?.trim() || name }));
  return [...LABEL_BY_TYPE.entries()]
    .sort(([, a], [, b]) => a.localeCompare(b))
    .map(([type, label]): CatalogEntry => {
      const manageable = PROVIDER_BY_TYPE.has(type);
      return {
        module: PROVIDER_GRANT_MODULE_PREFIX + type,
        scope: 'provider',
        classes: manageable ? ['Read', 'Write', 'Execute'] : ['Read', 'Execute'],
        actions: manageable ? { Write: manageActions } : {},
        notes: useNotes(label),
        independentClasses: true,
        ...(manageable ? { requires: { Write: PROVIDER_GRANT_REQUIRES } } : {}),
      };
    });
}
