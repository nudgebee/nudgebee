// Static list of navigable pages for the global header search box. Sub-pages
// under /troubleshoot, /optimise, /tickets, /user-management are hash-routed
// tabs (see each page's `filterOptions`/`tabOptions`), not real Next.js
// routes, so they're enumerated here by hand rather than derived from the
// router.
import { isOSSDeploymentMode } from '@hooks/useBCortexEnabled';

export interface NavSearchPage {
  group: string;
  label: string;
  path: string;
  // Overrides the fragment path GlobalPageSearch.jsx derives from `path` for the
  // row's `type` chip/searchText/acronym. Only needed when `path` carries a query
  // string (e.g. `?action=...`) ahead of its hash — the derived fragment would
  // otherwise interleave the query string into that display text.
  slug?: string;
}

// Short acronym derived from a nav-search row's slash-joined path (e.g.
// "aws/rds/summary" -> "ars", "user-management/users" -> "umu") — first
// letter of every hyphen-separated word across all path segments. Lets a
// user type the short form instead of the full path; callers fold this into
// `searchText` alongside the label so it's matched but never displayed.
export const pathAcronym = (path: string): string =>
  path
    .split('/')
    .flatMap((segment) => segment.split('-'))
    .filter(Boolean)
    .map((word) => word[0])
    .join('')
    .toLowerCase();

// Restricted edit distance (Damerau-Levenshtein / "optimal string alignment")
// — like Levenshtein but an adjacent-character swap costs 1 instead of 2, so
// a transposition typo like "rigth" for "right" still counts as a single
// edit. Used only as a last-resort fallback in fuzzyTokenMatches below, once
// a query token has already failed a plain substring check — the global
// search's option pool is small (~200 rows) so the O(len(a)*len(b)) cost per
// comparison is negligible.
const editDistance = (a: string, b: string): number => {
  const m = a.length;
  const n = b.length;
  if (m === 0) return n;
  if (n === 0) return m;
  const d = Array.from({ length: m + 1 }, () => Array.from({ length: n + 1 }, () => 0));
  for (let i = 0; i <= m; i++) d[i][0] = i;
  for (let j = 0; j <= n; j++) d[0][j] = j;
  for (let i = 1; i <= m; i++) {
    for (let j = 1; j <= n; j++) {
      const cost = a[i - 1] === b[j - 1] ? 0 : 1;
      d[i][j] = Math.min(d[i - 1][j] + 1, d[i][j - 1] + 1, d[i - 1][j - 1] + cost);
      if (i > 1 && j > 1 && a[i - 1] === b[j - 2] && a[i - 2] === b[j - 1]) {
        d[i][j] = Math.min(d[i][j], d[i - 2][j - 2] + cost);
      }
    }
  }
  return d[m][n];
};

// Splits a haystack string into its individual words (alphanumeric runs) so a
// typo'd query token can be fuzzy-matched against one word at a time rather
// than the whole string — comparing "servics" against "aws services summary"
// as one blob would never be within a small edit distance.
export const wordsOf = (str: string): string[] => str.split(/[^a-zA-Z0-9]+/).filter(Boolean);

// A query token is only attempted against fuzzy matching once it's long
// enough that a small edit distance still means something (a 1-2 char token
// is within distance 1 of huge swaths of unrelated words). 3 is as low as
// this goes without real collisions: distinct 3-letter acronyms in this
// corpus (ec2/ecs, gcp/gcs, sql/ssl) sit at edit-distance 1 from each other,
// so e.g. "ec2" can now also surface an ECS row — acceptable since fuzzy
// matches always sort in the lowest rank tier (see rankOf in
// GlobalPageSearch.jsx), below every exact/prefix/substring hit, so they
// only ever add a trailing suggestion, never bury the right one. Distance
// budget grows with token length so a longer misspelled word still matches.
export const MIN_FUZZY_TOKEN_LENGTH = 3;
export const fuzzyTokenMatches = (token: string, words: string[]): boolean => {
  const maxDistance = token.length <= 5 ? 1 : 2;
  return words.some((word) => {
    if (Math.abs(word.length - token.length) <= maxDistance && editDistance(token, word) <= maxDistance) {
      return true;
    }
    if (word.length <= token.length) {
      return false;
    }
    // The word-length check above rejects a token that's a near-complete
    // typed word but diverges from a *longer* haystack word only near or
    // after the token's own end (e.g. "secure" vs "security" — edit
    // distance 3 across the whole words, but 1 once "security"'s extra
    // length is set aside). Try a few candidate prefix lengths of `word`
    // around token.length rather than one fixed cut: exactly token.length
    // is right when the token simply stops short of the real word, but a
    // dropped/extra character *inside* the token (e.g. "sevic" missing the
    // "r" in "services") shifts where the two strings actually realign, so
    // a single fixed-width slice can't catch both.
    for (let prefixLen = token.length; prefixLen <= Math.min(word.length, token.length + maxDistance); prefixLen++) {
      if (editDistance(token, word.slice(0, prefixLen)) <= maxDistance) {
        return true;
      }
    }
    return false;
  });
};

export const navSearchPages: NavSearchPage[] = [
  { group: 'Troubleshoot', label: 'Troubleshoot All Events', path: '/troubleshoot#all-events/all' },
  { group: 'Troubleshoot', label: 'Troubleshoot Triage Inbox', path: '/troubleshoot#all-events/fingerprint' },
  { group: 'Troubleshoot', label: 'Troubleshoot Events group by type', path: '/troubleshoot#all-events/event-type' },
  { group: 'Troubleshoot', label: 'Troubleshoot Events group by app', path: '/troubleshoot#all-events/event-app' },
  { group: 'Troubleshoot', label: 'Troubleshoot Triage Rules', path: '/troubleshoot#all-events/triage-rules' },
  { group: 'Troubleshoot', label: 'Alert Tuning', path: '/troubleshoot#all-events/threshold-suggestions' },
  { group: 'Troubleshoot', label: 'Auto Investigated', path: '/troubleshoot#investigations/auto-investigated' },
  { group: 'Troubleshoot', label: 'Manual Investigated', path: '/troubleshoot#investigations/manual-investigated' },
  { group: 'Troubleshoot', label: 'Event Resolutions', path: '/troubleshoot#event-resolutions' },
  { group: 'Troubleshoot', label: 'Knowledge Graph', path: '/troubleshoot#kg' },
  { group: 'Troubleshoot', label: 'Analytics', path: '/troubleshoot#analytics' },

  // Fleet-wide summary across every provider's accounts (K8s, AWS, Azure, GCP,
  // CloudFoundry, self-hosted VMs). Was /kubernetes#overview while it only
  // listed clusters; that hash now redirects here.
  { group: 'Overview', label: 'Account Overview', path: '/overview#overview' },

  // A real route now, not a /kubernetes tab: a panel may query any connected
  // account, so the page moved out from under Kubernetes to the sidebar.
  { group: 'Dashboards', label: 'Custom Dashboards', path: '/dashboards#list' },
  { group: 'Dashboards', label: 'Application Grouping', path: '/dashboards#groups' },

  { group: 'Optimize', label: 'Optimize Spend', path: '/optimise#spend' },
  { group: 'Optimize', label: 'Optimize Summary', path: '/optimise#summary' },
  { group: 'Optimize', label: 'Optimize Cost', path: '/optimise#cost' },
  { group: 'Optimize', label: 'Optimize Configuration', path: '/optimise#configuration' },
  { group: 'Optimize', label: 'Security - Image Scan', path: '/optimise#security/image-scan' },
  { group: 'Optimize', label: 'Security - CIS Scan', path: '/optimise#security/cis-scan' },
  { group: 'Optimize', label: 'Security - VM Vulnerabilities', path: '/optimise#security/vm-vulnerabilities' },
  { group: 'Optimize', label: 'Security - Cloud Posture', path: '/optimise#security/cloud-posture' },
  { group: 'Optimize', label: 'Optimize Resolutions', path: '/optimise#resolutions' },
  { group: 'Optimize', label: 'Auto Optimize - Optimizations', path: '/optimise#auto-optimize/optimizations' },
  { group: 'Optimize', label: 'Auto Optimize - Approvals', path: '/optimise#auto-optimize/approvals' },
  // Gated in GlobalPageSearch.jsx by the same gate the tab itself uses: the
  // per-tenant LLM_ANALYSER feature flag, narrowed by hasReadAccess(selectedCluster?.value).
  { group: 'Optimize', label: 'LLM Analyser', path: '/optimise#llm-analyser' },
  { group: 'Optimize', label: 'LLM Analyser - Overview', path: '/optimise#llm-analyser/overview' },
  { group: 'Optimize', label: 'LLM Analyser - Conversations', path: '/optimise#llm-analyser/conversations' },
  { group: 'Optimize', label: 'LLM Analyser - Models', path: '/optimise#llm-analyser/models' },
  { group: 'Optimize', label: 'LLM Analyser - Agents', path: '/optimise#llm-analyser/agents' },
  { group: 'Optimize', label: 'LLM Analyser - Tools', path: '/optimise#llm-analyser/tools' },
  { group: 'Optimize', label: 'LLM Analyser - Users', path: '/optimise#llm-analyser/users' },
  { group: 'Optimize', label: 'LLM Analyser - Cost Report', path: '/optimise#llm-analyser/cost-report' },
  { group: 'Optimize', label: 'LLM Analyser - Critiques', path: '/optimise#llm-analyser/critiques' },

  // Its own page, one row per tab (sections = GROUPS in GatewayUsage.tsx). The whole
  // group is gated in GlobalPageSearch.jsx by the page's own gate; Users also by
  // canViewGatewayUserAccess, the same check that hides that tab.
  { group: 'AI Gateway', label: 'AI Gateway - Connect', path: '/ai-gateway#connect' },
  { group: 'AI Gateway', label: 'AI Gateway - Overview', path: '/ai-gateway#monitor' },
  { group: 'AI Gateway', label: 'AI Gateway - Models', path: '/ai-gateway#monitor/models' },
  { group: 'AI Gateway', label: 'AI Gateway - Users', path: '/ai-gateway#monitor/users' },
  { group: 'AI Gateway', label: 'AI Gateway - Keys', path: '/ai-gateway#monitor/keys' },
  { group: 'AI Gateway', label: 'AI Gateway - Requests', path: '/ai-gateway#activity' },
  { group: 'AI Gateway', label: 'AI Gateway - Sessions', path: '/ai-gateway#activity/sessions' },
  { group: 'AI Gateway', label: 'AI Gateway - Tools', path: '/ai-gateway#activity/tools' },
  { group: 'AI Gateway', label: 'AI Gateway - Governance', path: '/ai-gateway#governance' },

  // Infra → VM. The account in scope comes from the header cluster dropdown, and
  // the page adopts the first self-hosted account when the current selection is
  // not one — so these need no runtime account and stay plain rows rather than
  // accountScopedSearchFragments.
  { group: 'VM', label: 'VM Summary', path: '/vm#summary' },
  { group: 'VM', label: 'Virtual Machines', path: '/vm#instances' },
  { group: 'VM', label: 'VM Vulnerabilities', path: '/vm#vulnerabilities' },
  { group: 'VM', label: 'VM Packages', path: '/vm#packages' },
  { group: 'VM', label: 'VM Service Map', path: '/vm#service-map' },
  { group: 'VM', label: 'VM Traces', path: '/vm#traces' },
  { group: 'VM', label: 'VM Events', path: '/vm#alerts' },
  { group: 'VM', label: 'VM Metrics', path: '/vm#metrics' },
  { group: 'VM', label: 'VM Logs', path: '/vm#logs' },
  // No VM Agents row: that tab moved to Agent Health → Proxy Agent, which is
  // already indexed as an account-scoped fragment below.

  { group: 'Tickets', label: 'All Tickets', path: '/tickets#tickets' },
  { group: 'Tickets', label: 'All Tickets - Assigned to me', path: '/tickets#assigned-me' },

  // A section an extension registers (registerNavSection, id 'bees-sidenav'),
  // only for tenants with its feature flag; GlobalPageSearch.jsx hides these
  // rows otherwise (canAccessBees).
  { group: 'Bees', label: 'Bees', path: '/bees' },
  { group: 'Bees', label: 'Bee Catalog', path: '/bees/catalog' },
  { group: 'Bees', label: 'Bee Approvals', path: '/bees/approvals' },

  // Users, Groups, Ownership, Roles and Audit Log all consolidated into one
  // "Access & Users" top-level tab as sibling sub-tabs (AnchorComponent's
  // parent/child hash routing) — Users is the default sub-tab, so its path
  // carries no child fragment.
  // Admin landing dashboard — the default no-hash tab; still enumerated so it's
  // reachable from global search like every other tab.
  { group: 'Admin', label: 'Overview', path: '/user-management#overview' },
  { group: 'Admin', label: 'Users', path: '/user-management#access-users' },
  { group: 'Admin', label: 'Groups', path: '/user-management#access-users/groups' },
  { group: 'Admin', label: 'Ownership', path: '/user-management#access-users/ownership' },
  // Registered dynamically via registerUserManagementFilter in
  // src/ee/components/user-management/RolePermissions.jsx, not a static
  // baseFilters entry — folded into Access & Users as a sub-tab rather than
  // staying a top-level fragment. Gated in search by GlobalPageSearch.jsx's
  // own canAccessRoles check, mirroring that registration's shouldShow — the
  // tab is absent for a tenant without the CUSTOM_ROLES feature, so a search
  // row leading to it would dead-end.
  { group: 'Admin', label: 'Roles', path: '/user-management#access-users/roles' },
  { group: 'Admin', label: 'Audit Log', path: '/user-management#access-users/audit-log' },
  { group: 'Admin', label: 'Integrations', path: '/user-management#integrations' },
  { group: 'Admin', label: 'Notification Rules', path: '/user-management#notification-rules' },
  { group: 'Admin', label: 'Delivery history', path: '/user-management#notification-rules/delivery-history' },
  // Relocated from the Settings modal (see docs/ia-consolidation-plan.md,
  // PR 3) into one "AI & Tools" top-level tab, same sibling-sub-tab shape as
  // Access & Users above. Agents is the default sub-tab, so its path carries
  // no child fragment.
  { group: 'Admin', label: 'Agents', path: '/user-management#ai-tools' },
  { group: 'Admin', label: 'Tools & MCP', path: '/user-management#ai-tools/tools-mcp' },
  { group: 'Admin', label: 'Providers', path: '/user-management#ai-tools/providers' },
  { group: 'Admin', label: 'Gateway', path: '/user-management#ai-tools/gateway' },
  // EE-only sub-tabs (`eeOnly` in aiToolsConfig.js) are dropped from the Admin
  // page on OSS, so their search rows go too: a hit would land on an empty tab.
  ...(isOSSDeploymentMode()
    ? []
    : [
        { group: 'Admin', label: 'Security — Egress Filter', path: '/user-management#ai-tools/egress-filter' },
        { group: 'Admin', label: 'Security — Tool Approvals', path: '/user-management#ai-tools/egress-filter/tool-approvals' },
      ]),
  { group: 'Admin', label: 'Budgets & Limits', path: '/user-management#ai-tools/budgets-limits' },
  ...(isOSSDeploymentMode() ? [] : [{ group: 'Admin', label: 'Memory Policy', path: '/user-management#ai-tools/memory-policy' }]),
  ...(isOSSDeploymentMode() ? [] : [{ group: 'Admin', label: 'Investigation Depth', path: '/user-management#ai-tools/investigation-depth' }]),
  { group: 'Admin', label: 'Postmortem Format', path: '/user-management#ai-tools/rca-format' },
  // Relocated from an avatar-menu modal (see docs/ia-consolidation-plan.md) —
  // now a plain top-level Admin tab, gated the same way (tenants:Read).
  { group: 'Admin', label: 'Tenant Settings', path: '/user-management#tenant-settings' },
  // Tenant Settings' General/Label Mapping/Features strip is internal component
  // state (TenantSettings.jsx's own `activeTab`), not AnchorComponent's hash
  // routing, so landing directly on a sub-tab goes through the same `?action=`
  // query param the admin overview quick-links already use (useAdminAction in
  // TenantSettings.jsx). `slug` keeps the row's displayed path readable despite
  // that query string living ahead of the `#tenant-settings` hash.
  {
    group: 'Admin',
    label: 'Tenant Settings - Label Mapping',
    path: '/user-management?action=settings-labels#tenant-settings',
    slug: 'user-management/tenant-settings/label-mapping',
  },
  {
    group: 'Admin',
    label: 'Tenant Settings - Features',
    path: '/user-management?action=settings-features#tenant-settings',
    slug: 'user-management/tenant-settings/feature-flags',
  },
  // Billing tab removed from admin panel (PR #32989) — billingFilter.tsx is no
  // longer imported from src/ee/init.ts, so the tab never registers. Commented
  // out (not deleted) rather than added to navSearchIgnoredFragments below,
  // since this was a real row, not an intentionally-excluded one.
  // { group: 'Admin', label: 'Billing', path: '/user-management#billing' },
];

// Tabs of pages whose route needs an accountId the caller must resolve at
// render time, but — unlike the K8s/cloud detail pages below — aren't scoped
// to a single cloud provider (any connected account works), and carry the
// accountId as a `?accountId=` query param rather than a path segment. Each
// entry names its own `basePath` and `group`. `fragment` is appended after
// `{basePath}?accountId={accountId}#`. `label` is the hardcoded row title
// shown to the user; `slug` is the slash-joined path used for the row's `type`
// chip, its searchText, and its acronym; `group` picks the row's icon via
// NAV_SEARCH_GROUP_ICON in GlobalPageSearch.jsx. Adding a new basePath here
// also means adding it to ACCOUNT_SCOPED_QUERY_SEARCH_PATH_RE's alternation
// in GlobalPageSearch.jsx.
//
// /automation used to live here too. It is tenant-level now (#35113), so its
// rows are built from automationSearchFragments below instead — the shape is
// no longer shared.
export interface AccountScopedSearchFragment {
  label: string;
  slug: string;
  fragment: string;
  basePath: string;
  group: string;
}

export const accountScopedSearchFragments: AccountScopedSearchFragment[] = [
  { label: 'Agent', slug: 'agent-health/agent', fragment: 'agent', basePath: '/agentHealth', group: 'Agent Health' },
  { label: 'Observability', slug: 'agent-health/observability', fragment: 'observability', basePath: '/agentHealth', group: 'Agent Health' },
  { label: 'Proxy Agent', slug: 'agent-health/proxy-agent', fragment: 'proxy-agent', basePath: '/agentHealth', group: 'Agent Health' },
];

// Automation (/automation) tabs. Kept apart from accountScopedSearchFragments
// above because the row's href isn't a fixed shape: /automation is tenant-level
// (#35113), so the plain search rows are `/automation#{fragment}`, while an
// "@account" scoped pick becomes `/automation?account={accountId}#{fragment}` to
// pre-seed the listing's Account filter. `label` is the hardcoded row title
// shown to the user; `slug` is the slash-joined path used for the row's `type`
// chip, its searchText, and its acronym.
export interface AutomationSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const automationSearchFragments: AutomationSearchFragment[] = [
  { label: 'Automations', slug: 'automation/automations', fragment: 'automations' },
  { label: 'Task Runner', slug: 'automation/task-runner', fragment: 'task-runner' },
  { label: 'Executions', slug: 'automation/executions', fragment: 'executions' },
];

// Every cloud_provider enum value from accounts/integration.jsx's
// SECTIONS_CONFIG, minus its DISABLED_PROVIDERS (grayed-out there — search
// shouldn't offer a bypass route to them). Hand-synced: add a new provider
// here when it's added there.
export const integrationProviders: string[] = [
  // cloud
  'K8S',
  'AWS',
  'AZURE',
  'GCP',
  'SELFHOSTED',
  'CLOUDFOUNDRY',
  // messaging
  'SLACK',
  'MSTEAMS',
  'GOOGLE_CHAT',
  'DISCORD',
  'PAGERDUTY',
  'ZENDUTY',
  // ticket
  'JIRA',
  'SERVICENOW',
  'FRESHDESK',
  'GITHUB',
  'GITLAB',
  // webhooks
  'PAGERDUTY_WEBHOOK',
  'ZENDUTY_WEBHOOK',
  'PROMETHEUS_ALERTMANAGER_WEBHOOK',
  'DATADOG_WEBHOOK',
  'AZURE_MONITOR_WEBHOOK',
  'SERVICENOW_WEBHOOK',
  'NEWRELIC_WEBHOOK',
  'GRAFANA_WEBHOOK',
  'GCP_MONITORING_WEBHOOK',
  'DYNATRACE_WEBHOOK',
  'SOLARWINDS_WEBHOOK',
  'ELASTICSEARCH_WEBHOOK',
  'OPENOBSERVE_WEBHOOK',
  'WORKFLOW_WEBHOOK',
  'CUBEAPM_WEBHOOK',
  'SIGNOZ_WEBHOOK',
  'EVENT_WEBHOOK',
  'ORION_WEBHOOK',
  'SCIENCELOGIC_WEBHOOK',
  'SITE24X7_WEBHOOK',
  // database
  'POSTGRES',
  'MYSQL',
  'CLICKHOUSE',
  'MSSQL',
  'ORACLE',
  // observability
  'DATADOG',
  'DYNATRACE',
  'LOGGLY',
  'LOKI',
  'SIGNOZ',
  'OPENOBSERVE',
  'CUBEAPM',
  'OBSERVE',
  'AZURE_APP_INSIGHTS',
  'PROMETHEUS',
  'CHRONOSPHERE',
  'ORION',
  'SCIENCELOGIC',
  'SITE24X7',
  'OTEL',
  'JAEGER',
  'GRAFANA_TEMPO',
  'NEWRELIC',
  'SPLUNK_ENTERPRISE',
  'SOLARWINDS',
  'ES',
  'PINOT',
  // queue
  'RABBITMQ',
  // ci_cd
  'ARGOCD',
  // in-memory
  'REDIS',
  // docs
  'CONFLUENCE',
  // llm
  'LLM',
  'LLM_GATEWAY',
  'MCP',
  // server
  'SSH',
  'VM_AGENT',
];

// Kubernetes Details (/kubernetes/details/[KubernetesDetails]) tabs, kept
// separate from navSearchPages above because its route needs an accountId the
// caller must resolve at render time — see each tab's `tabOptions`/fragment in
// src/pages/kubernetes/details/[KubernetesDetails].jsx. `fragment` is appended
// after `/kubernetes/details/{accountId}#`. `label` is the hardcoded row title
// shown to the user; `slug` is the slash-joined path used for the row's `type`
// chip, its searchText, and its acronym.
export interface K8sDetailsSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const k8sDetailsSearchFragments: K8sDetailsSearchFragment[] = [
  { label: 'K8s Summary', slug: 'k8s/summary', fragment: 'summary' },

  { label: 'K8s Optimize Summary', slug: 'k8s/optimize/summary', fragment: 'optimize/summary' },
  { label: 'K8s Optimize - Right Sizing', slug: 'k8s/optimize/right-sizing', fragment: 'optimize/right-sizing' },
  { label: 'Auto Scaler', slug: 'k8s/optimize/auto-scaler', fragment: 'optimize/auto-scaler' },
  { label: 'Unused Volumes', slug: 'k8s/optimize/unused-volume', fragment: 'optimize/unused-volume' },
  { label: 'Best Practices', slug: 'k8s/optimize/best-practices', fragment: 'optimize/best-practices' },
  { label: 'Abandoned Apps', slug: 'k8s/optimize/abandoned-resources', fragment: 'optimize/abandoned-resources' },
  { label: 'PVC Rightsizing', slug: 'k8s/optimize/pv-rightsizing', fragment: 'optimize/pv-rightsizing' },
  { label: 'Replica Rightsizing', slug: 'k8s/optimize/replica-rightsizing', fragment: 'optimize/replica-rightsizing' },
  { label: 'Spot Recommendations', slug: 'k8s/optimize/spot-recommendation', fragment: 'optimize/spot-recommendation' },
  {
    label: 'K8s Optimize - Recommendation Resolution',
    slug: 'k8s/optimize/recommendation-resolution',
    fragment: 'optimize/recommendation-resolution',
  },

  { label: 'K8s Events Summary', slug: 'k8s/events/summary', fragment: 'events/summary' },
  { label: 'K8s Triage Inbox', slug: 'k8s/events/inbox', fragment: 'events/inbox' },
  { label: 'Events - By Type', slug: 'k8s/events/grouped-events', fragment: 'events/grouped-events' },
  { label: 'Pod Errors', slug: 'k8s/events/pod-errors', fragment: 'events/pod-errors' },
  { label: 'Node Errors', slug: 'k8s/events/node-errors', fragment: 'events/node-errors' },
  { label: 'Application Errors', slug: 'k8s/events/app-errors', fragment: 'events/app-errors' },
  { label: 'All Events', slug: 'k8s/events/all-events', fragment: 'events/all-events' },
  { label: 'Anomaly', slug: 'k8s/events/anomaly', fragment: 'events/anomaly' },
  { label: 'K8s Triage Rules', slug: 'k8s/events/triage-rules', fragment: 'events/triage-rules' },
  { label: 'Service Criticality', slug: 'k8s/events/service-criticality', fragment: 'events/service-criticality' },

  { label: 'Nodes', slug: 'k8s/apps-infra/nodes', fragment: 'kubernetes/nodes' },
  { label: 'Applications', slug: 'k8s/apps-infra/applications', fragment: 'kubernetes/applications' },
  { label: 'Pods', slug: 'k8s/apps-infra/pods', fragment: 'kubernetes/pods' },
  { label: 'Namespace', slug: 'k8s/apps-infra/namespaces', fragment: 'kubernetes/namespaces' },
  { label: 'K8s Services', slug: 'k8s/apps-infra/services', fragment: 'kubernetes/services' },
  { label: 'PVC', slug: 'k8s/apps-infra/pvc', fragment: 'kubernetes/pvc' },
  { label: 'PV', slug: 'k8s/apps-infra/pv', fragment: 'kubernetes/pv' },
  { label: 'Databases', slug: 'k8s/apps-infra/dbms', fragment: 'kubernetes/dbms' },
  { label: 'Queues', slug: 'k8s/apps-infra/queue', fragment: 'kubernetes/queue' },
  { label: 'CRDs', slug: 'k8s/apps-infra/crds', fragment: 'kubernetes/crds' },

  { label: 'Query Log', slug: 'k8s/monitoring/query-log', fragment: 'monitoring/logs' },
  { label: 'Log Groups', slug: 'k8s/monitoring/log-groups', fragment: 'monitoring/groups' },
  { label: 'Query Metrics', slug: 'k8s/monitoring/query', fragment: 'monitoring/query' },
  { label: 'Alert Manager', slug: 'k8s/monitoring/alert-manager', fragment: 'monitoring/alert-manager' },
  { label: 'Service Map', slug: 'k8s/monitoring/service-map', fragment: 'monitoring/service-map' },
  { label: 'Traces', slug: 'k8s/monitoring/traces', fragment: 'monitoring/traces' },
  { label: 'Trace Group', slug: 'k8s/monitoring/trace-grouping', fragment: 'monitoring/grouping' },
  { label: 'Cross-Zone Communication', slug: 'k8s/monitoring/cross-zone', fragment: 'monitoring/cross-zone' },
  { label: 'SLO', slug: 'k8s/monitoring/slo', fragment: 'monitoring/slo' },
  { label: 'Grafana', slug: 'k8s/monitoring/grafana', fragment: 'monitoring/grafana' },

  { label: 'Image Scan', slug: 'k8s/security/image-scan', fragment: 'security/image-scan' },
  { label: 'CIS Scan', slug: 'k8s/security/cis-scan', fragment: 'security/cis-scan' },
  { label: 'Sensitive Logs', slug: 'k8s/security/sensitive-log', fragment: 'security/sensitive-log' },
  { label: 'Cluster Upgrade', slug: 'k8s/security/cluster-upgrade', fragment: 'security/cluster-upgrade' },
  { label: 'Upgrade Planner', slug: 'k8s/security/upgrade-planner', fragment: 'security/upgrade-planner' },
  {
    label: 'Certificate Issues',
    slug: 'k8s/security/ssl-certificate-issues',
    fragment: 'security/ssl-certificate-issues',
  },
  { label: 'Helm Upgrade', slug: 'k8s/security/helm-upgrade', fragment: 'security/helm-upgrade' },
];

// AWS Cloud Account Details (/cloud-account/details/[CloudAccountDetails])
// tabs, kept separate for the same reason as k8sDetailsSearchFragments above
// — the route needs an accountId the caller must resolve at render time. See
// `baseOptions`/`awsOptions` in src/pages/cloud-account/details/[CloudAccountDetails].jsx.
// `fragment` is appended after `/cloud-account/details/{accountId}#`. The
// account-wide Security/Tools tabs are omitted — they're `disabled: true` in
// that page today. `label` is the hardcoded row title shown to the user;
// `slug` is the slash-joined path used for the row's `type` chip, its
// searchText, and its acronym.
export interface AwsDetailsSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const awsDetailsSearchFragments: AwsDetailsSearchFragment[] = [
  { label: 'AWS Summary', slug: 'aws/summary', fragment: 'summary' },

  { label: 'AWS Optimize - Right Sizing', slug: 'aws/optimize/right-sizing', fragment: 'optimize/right-sizing' },
  { label: 'AWS Optimize - Configuration', slug: 'aws/optimize/configuration', fragment: 'optimize/configuration' },
  { label: 'AWS Optimize - Security', slug: 'aws/optimize/security', fragment: 'optimize/security' },
  { label: 'AWS Optimize - Infra Upgrade', slug: 'aws/optimize/infra-upgrade', fragment: 'optimize/infra-upgrade' },
  {
    label: 'AWS Optimize - Recommendation Resolution',
    slug: 'aws/optimize/recommendation-resolution',
    fragment: 'optimize/recommendation-resolution',
  },

  { label: 'AWS Services', slug: 'aws/services', fragment: 'services' },

  { label: 'AWS Events', slug: 'aws/troubleshoot/events', fragment: 'events/events' },
  { label: 'AWS Triage Rules', slug: 'aws/troubleshoot/triage-rules', fragment: 'events/triage-rules' },
  {
    label: 'Alert Tuning',
    slug: 'aws/troubleshoot/threshold-suggestions',
    fragment: 'events/threshold-suggestions',
  },

  { label: 'Alert Manager', slug: 'aws/monitoring/alert-manager', fragment: 'monitoring/alert-manager' },
  { label: 'Cloud Logs', slug: 'aws/monitoring/cloud-logs', fragment: 'monitoring/cloud-logs' },
  { label: 'Cloud Metrics', slug: 'aws/monitoring/metrics', fragment: 'monitoring/metrics' },

  { label: 'EC2 Summary', slug: 'aws/ec2/summary', fragment: 'ec2/summary' },
  { label: 'EC2 Optimize', slug: 'aws/ec2/optimize', fragment: 'ec2/optimize' },
  { label: 'EC2 Events', slug: 'aws/ec2/events', fragment: 'ec2/events' },
  { label: 'EC2 Instances', slug: 'aws/ec2/instances', fragment: 'ec2/instances' },

  { label: 'RDS Summary', slug: 'aws/rds/summary', fragment: 'rds/summary' },
  { label: 'RDS Optimize', slug: 'aws/rds/optimize', fragment: 'rds/optimize' },
  { label: 'RDS Events', slug: 'aws/rds/events', fragment: 'rds/events' },
  { label: 'RDS Instances', slug: 'aws/rds/instances', fragment: 'rds/instances' },

  { label: 'S3 Summary', slug: 'aws/s3/summary', fragment: 's3/summary' },
  { label: 'S3 Optimize', slug: 'aws/s3/optimize', fragment: 's3/optimize' },
  { label: 'S3 Events', slug: 'aws/s3/events', fragment: 's3/events' },
  { label: 'S3 Instances', slug: 'aws/s3/instances', fragment: 's3/instances' },

  { label: 'ECS Summary', slug: 'aws/ecs/summary', fragment: 'ecs/summary' },
  { label: 'ECS Optimize', slug: 'aws/ecs/optimize', fragment: 'ecs/optimize' },
  { label: 'ECS Events', slug: 'aws/ecs/events', fragment: 'ecs/events' },
  { label: 'ECS Instances', slug: 'aws/ecs/instances', fragment: 'ecs/instances' },
];

// Azure Cloud Account Details tabs — same route/shape as awsDetailsSearchFragments
// above, see `baseOptions`/`azureOptions` in
// src/pages/cloud-account/details/[CloudAccountDetails].jsx. `label` is the
// hardcoded row title shown to the user; `slug` is the slash-joined path used
// for the row's `type` chip, its searchText, and its acronym.
export interface AzureDetailsSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const azureDetailsSearchFragments: AzureDetailsSearchFragment[] = [
  { label: 'Azure Summary', slug: 'azure/summary', fragment: 'summary' },

  { label: 'Azure Optimize - Right Sizing', slug: 'azure/optimize/right-sizing', fragment: 'optimize/right-sizing' },
  { label: 'Azure Optimize - Configuration', slug: 'azure/optimize/configuration', fragment: 'optimize/configuration' },
  { label: 'Azure Optimize - Security', slug: 'azure/optimize/security', fragment: 'optimize/security' },
  { label: 'Azure Optimize - Infra Upgrade', slug: 'azure/optimize/infra-upgrade', fragment: 'optimize/infra-upgrade' },
  {
    label: 'Azure Optimize - Recommendation Resolution',
    slug: 'azure/optimize/recommendation-resolution',
    fragment: 'optimize/recommendation-resolution',
  },

  { label: 'Azure Services', slug: 'azure/services', fragment: 'services' },

  { label: 'Azure Events', slug: 'azure/troubleshoot/events', fragment: 'events/events' },
  { label: 'Azure Triage Rules', slug: 'azure/troubleshoot/triage-rules', fragment: 'events/triage-rules' },
  {
    label: 'Alert Tuning',
    slug: 'azure/troubleshoot/threshold-suggestions',
    fragment: 'events/threshold-suggestions',
  },

  { label: 'Alert Manager', slug: 'azure/monitoring/alert-manager', fragment: 'monitoring/alert-manager' },
  { label: 'Cloud Logs', slug: 'azure/monitoring/cloud-logs', fragment: 'monitoring/cloud-logs' },
  { label: 'Cloud Metrics', slug: 'azure/monitoring/metrics', fragment: 'monitoring/metrics' },

  { label: 'VM Summary', slug: 'azure/vm/summary', fragment: 'vm/summary' },
  { label: 'VM Optimize', slug: 'azure/vm/optimize', fragment: 'vm/optimize' },
  { label: 'VM Events', slug: 'azure/vm/events', fragment: 'vm/events' },
  { label: 'VM Instances', slug: 'azure/vm/instances', fragment: 'vm/instances' },

  { label: 'SQL Summary', slug: 'azure/sql/summary', fragment: 'sql/summary' },
  { label: 'SQL Optimize', slug: 'azure/sql/optimize', fragment: 'sql/optimize' },
  { label: 'SQL Events', slug: 'azure/sql/events', fragment: 'sql/events' },
  { label: 'SQL Instances', slug: 'azure/sql/instances', fragment: 'sql/instances' },

  { label: 'SQL Summary', slug: 'azure/sql-mi/summary', fragment: 'sql-mi/summary' },
  { label: 'SQL Optimize', slug: 'azure/sql-mi/optimize', fragment: 'sql-mi/optimize' },
  { label: 'SQL Events', slug: 'azure/sql-mi/events', fragment: 'sql-mi/events' },
  { label: 'SQL Instances', slug: 'azure/sql-mi/instances', fragment: 'sql-mi/instances' },

  { label: 'Blob Summary', slug: 'azure/blob/summary', fragment: 'blob/summary' },
  { label: 'Blob Optimize', slug: 'azure/blob/optimize', fragment: 'blob/optimize' },
  { label: 'Blob Events', slug: 'azure/blob/events', fragment: 'blob/events' },
  { label: 'Blob Instances', slug: 'azure/blob/instances', fragment: 'blob/instances' },
];

// GCP Cloud Account Details tabs — same route/shape as awsDetailsSearchFragments
// above, see `baseOptions`/`gcpOptions` in
// src/pages/cloud-account/details/[CloudAccountDetails].jsx. `monitoring/traces`
// is GCP-only today (Cloud Trace integration, not yet wired for other providers).
// `label` is the hardcoded row title shown to the user; `slug` is the
// slash-joined path used for the row's `type` chip, its searchText, and its
// acronym.
export interface GcpDetailsSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const gcpDetailsSearchFragments: GcpDetailsSearchFragment[] = [
  { label: 'GCP Summary', slug: 'gcp/summary', fragment: 'summary' },

  { label: 'GCP Optimize - Right Sizing', slug: 'gcp/optimize/right-sizing', fragment: 'optimize/right-sizing' },
  { label: 'GCP Optimize - Configuration', slug: 'gcp/optimize/configuration', fragment: 'optimize/configuration' },
  { label: 'GCP Optimize - Security', slug: 'gcp/optimize/security', fragment: 'optimize/security' },
  { label: 'GCP Optimize - Infra Upgrade', slug: 'gcp/optimize/infra-upgrade', fragment: 'optimize/infra-upgrade' },
  {
    label: 'GCP Optimize - Recommendation Resolution',
    slug: 'gcp/optimize/recommendation-resolution',
    fragment: 'optimize/recommendation-resolution',
  },

  { label: 'GCP Services', slug: 'gcp/services', fragment: 'services' },

  { label: 'GCP Events', slug: 'gcp/troubleshoot/events', fragment: 'events/events' },
  { label: 'GCP Triage Rules', slug: 'gcp/troubleshoot/triage-rules', fragment: 'events/triage-rules' },
  {
    label: 'Alert Tuning',
    slug: 'gcp/troubleshoot/threshold-suggestions',
    fragment: 'events/threshold-suggestions',
  },

  { label: 'Alert Manager', slug: 'gcp/monitoring/alert-manager', fragment: 'monitoring/alert-manager' },
  { label: 'Cloud Logs', slug: 'gcp/monitoring/cloud-logs', fragment: 'monitoring/cloud-logs' },
  { label: 'Cloud Metrics', slug: 'gcp/monitoring/metrics', fragment: 'monitoring/metrics' },
  { label: 'Traces', slug: 'gcp/monitoring/traces', fragment: 'monitoring/traces' },

  { label: 'Compute Engine Summary', slug: 'gcp/compute-engine/summary', fragment: 'compute-engine/summary' },
  { label: 'Compute Engine Optimize', slug: 'gcp/compute-engine/optimize', fragment: 'compute-engine/optimize' },
  { label: 'Compute Engine Events', slug: 'gcp/compute-engine/events', fragment: 'compute-engine/events' },
  { label: 'Compute Engine Instances', slug: 'gcp/compute-engine/instances', fragment: 'compute-engine/instances' },

  { label: 'Cloud SQL Summary', slug: 'gcp/cloud-sql/summary', fragment: 'cloud-sql/summary' },
  { label: 'Cloud SQL Optimize', slug: 'gcp/cloud-sql/optimize', fragment: 'cloud-sql/optimize' },
  { label: 'Cloud SQL Events', slug: 'gcp/cloud-sql/events', fragment: 'cloud-sql/events' },
  { label: 'Cloud SQL Instances', slug: 'gcp/cloud-sql/instances', fragment: 'cloud-sql/instances' },

  { label: 'Cloud Storage Summary', slug: 'gcp/cloud-storage/summary', fragment: 'cloud-storage/summary' },
  { label: 'Cloud Storage Optimize', slug: 'gcp/cloud-storage/optimize', fragment: 'cloud-storage/optimize' },
  { label: 'Cloud Storage Events', slug: 'gcp/cloud-storage/events', fragment: 'cloud-storage/events' },
  { label: 'Cloud Storage Instances', slug: 'gcp/cloud-storage/instances', fragment: 'cloud-storage/instances' },
];

// CloudFoundry Cloud Account Details tabs — same route/shape as
// awsDetailsSearchFragments above, see `cfOptions` (and the shared `baseOptions`
// Summary tab, kept for CF too) in src/pages/cloud-account/details/
// [CloudAccountDetails].jsx. Unlike AWS/Azure/GCP, CF has no Optimize/Monitoring
// tabs (disabled there) and no Services tab (hidden there), so those are simply
// absent here rather than needing a navSearchIgnoredFragments entry. `label` is
// the hardcoded row title shown to the user; `slug` is the slash-joined path
// used for the row's `type` chip, its searchText, and its acronym.
export interface CloudFoundryDetailsSearchFragment {
  label: string;
  slug: string;
  fragment: string;
}

export const cloudFoundryDetailsSearchFragments: CloudFoundryDetailsSearchFragment[] = [
  { label: 'CloudFoundry Summary', slug: 'cloudfoundry/summary', fragment: 'summary' },
  { label: 'CloudFoundry Events', slug: 'cloudfoundry/troubleshoot/events', fragment: 'events/events' },
  { label: 'CloudFoundry Triage Rules', slug: 'cloudfoundry/troubleshoot/triage-rules', fragment: 'events/triage-rules' },
  { label: 'CloudFoundry Alert Tuning', slug: 'cloudfoundry/troubleshoot/alert-tuning', fragment: 'events/threshold-suggestions' },
  { label: 'CloudFoundry Applications', slug: 'cloudfoundry/cf-apps/instances', fragment: 'cf-apps/instances' },
  { label: 'CloudFoundry App Events', slug: 'cloudfoundry/cf-apps/events', fragment: 'cf-apps/events' },
  { label: 'CloudFoundry Organizations', slug: 'cloudfoundry/cf-organizations/instances', fragment: 'cf-organizations/instances' },
  { label: 'CloudFoundry Organization Events', slug: 'cloudfoundry/cf-organizations/events', fragment: 'cf-organizations/events' },
  { label: 'CloudFoundry Spaces', slug: 'cloudfoundry/cf-spaces/instances', fragment: 'cf-spaces/instances' },
  { label: 'CloudFoundry Space Events', slug: 'cloudfoundry/cf-spaces/events', fragment: 'cf-spaces/events' },
  { label: 'CloudFoundry Routes', slug: 'cloudfoundry/cf-routes/instances', fragment: 'cf-routes/instances' },
];

// Every b-Cortex tab (BCortexModal.jsx's *_SUB_TABS_CONFIG arrays, plus the
// flat Knowledge Graph top-level tab — Memory/Preferences/Knowledge/Insights
// aren't listed on their own since each already defaults to its first
// sub-tab). b-Cortex is a modal, not a route, so there's no page of its own
// to index — GlobalPageSearch.jsx opens these directly via the bCortexOpener
// seam (NubiBrainNav.jsx subscribes to it) rather than navigating anywhere.
// `memoryOnly`/`requiresFeedbackScope` mirror the matching
// field on that tab's own config in BCortexModal.jsx exactly, so
// GlobalPageSearch.jsx can gate a row the same way the modal gates the tab
// itself. Kept here rather than exported from the modal so this stays a
// read-only mirror of the registry, not a second copy the modal depends on;
// keep the two in sync by hand.
export interface BCortexSearchFragment {
  label: string;
  slug: string;
  tab: string;
  memoryOnly?: boolean;
  requiresFeedbackScope?: boolean;
}

export const bCortexSearchFragments: BCortexSearchFragment[] = [
  { label: 'Patterns', slug: 'bcortex/memory/patterns', tab: 'patterns' },
  { label: 'Decisions', slug: 'bcortex/memory/decisions', tab: 'decisions' },
  { label: 'Sessions', slug: 'bcortex/memory/sessions', tab: 'sessions' },
  { label: 'Soul', slug: 'bcortex/memory/soul', tab: 'soul' },
  { label: 'Privacy', slug: 'bcortex/memory/privacy', tab: 'privacy' },
  { label: 'Collective', slug: 'bcortex/memory/collective', tab: 'collective' },

  { label: 'Preferences - Inferred', slug: 'bcortex/preferences/inferred', tab: 'inferred' },
  { label: 'Preferences - Typed', slug: 'bcortex/preferences/typed', tab: 'typed' },

  { label: 'Knowledge Base', slug: 'bcortex/knowledge/knowledge-base', tab: 'knowledge-base' },
  { label: 'SOPs', slug: 'bcortex/knowledge/sops', tab: 'sops' },
  {
    label: 'Account Context',
    slug: 'bcortex/knowledge/account-context',
    tab: 'account-context',
  },
  { label: 'Alert Playbooks', slug: 'bcortex/knowledge/alert-playbooks', tab: 'alert-playbooks' },

  { label: 'Knowledge Graph', slug: 'bcortex/knowledge-graph', tab: 'knowledge-graph' },

  { label: 'Digests', slug: 'bcortex/insights/digests', tab: 'digests' },
  {
    label: 'Feedback',
    slug: 'bcortex/insights/feedback',
    tab: 'feedback',
    requiresFeedbackScope: true,
  },
  { label: 'My Usage', slug: 'bcortex/insights/my-usage', tab: 'my-usage' },
];

// Tabs/sub-tabs that exist in page source today but are NOT represented
// anywhere above. Every entry here needs its own reason so a reviewer can
// tell "known exclusion" apart from "someone forgot to register this" — see
// "Keeping Global Search in sync" in app/CLAUDE.md. Audited 2026-07-28;
// re-check this list whenever a page's tab structure changes.
export const navSearchIgnoredFragments: string[] = [
  // Cloud Account Details (AWS/Azure/GCP/CloudFoundry) — account-wide Security/Tools tabs
  // are `disabled: true` in baseOptions, src/pages/cloud-account/details/
  // [CloudAccountDetails].jsx (~line 176). Confirmed intentional.
  'aws/security',
  'aws/tools',
  'azure/security',
  'azure/tools',
  'gcp/security',
  'gcp/tools',
  'cloudfoundry/security',
  'cloudfoundry/tools',

  // NOTE: /kubernetes#overview is no longer listed here — the page moved to
  // /overview (Account Overview) and IS registered above; src/pages/kubernetes/
  // index.jsx redirects the old hash there. /kubernetes itself is a pure
  // redirector with no tabs of its own, so it has nothing to register.

  // /auto-pilot/task/{taskId} — src/pages/auto-pilot/task/[TaskDetails].jsx.
  // Needs a runtime taskId like the provider detail pages above, so it would
  // need its own `autoPilotTaskSearchFragments`-style array fed by a live task
  // listing (same shape as navSearchWorkflowItems/navSearchDashboardItems in
  // GlobalPageSearch.jsx), not a static path. NOT confirmed intentional.
  'auto-pilot/task#tasks',
  'auto-pilot/task#details',

  // /home — src/pages/home/index.jsx. No fragment/tabOptions of its own — just
  // shortcut cards linking into fragments already registered elsewhere — so
  // nothing to search for in the first place. Confirmed intentional.
  '/home',

  // /ask-nudgebee — src/pages/ask-nudgebee/index.jsx. No tabs of its own, and
  // already has a dedicated pinned "Ask AI" entry point built into
  // GlobalPageSearch.jsx (see the ask-nudgebee avatar/button there), separate
  // from the navSearchPages row list. Confirmed intentional.
  '/ask-nudgebee',
];
