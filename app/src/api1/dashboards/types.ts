/**
 * `redis`, `rabbitmq`, `postgresql` and `kubectl` are command datasources: they
 * run a read-only command through the relay and tabulate its output. They return
 * a snapshot rather than a series, so those panels are always tables and ignore
 * the time range.
 *
 * The first three are also the integration type looked up for the account, which
 * is why it is `postgresql` rather than `postgres`. `kubectl` has no integration
 * — it runs against the account's own agent, so it is offered on Kubernetes
 * accounts only.
 */
export type PanelDatasource = 'metrics' | 'logs' | 'traces' | 'nudgebee' | 'redis' | 'rabbitmq' | 'postgresql' | 'kubectl';
export type PanelType = 'timeseries' | 'stat' | 'gauge' | 'table' | 'bar' | 'pie' | 'histogram' | 'text';

export const COMMAND_DATASOURCES: PanelDatasource[] = ['redis', 'rabbitmq', 'postgresql', 'kubectl'];

/**
 * What a kubectl panel's accounts must be: `AccountOption.kind`, which says what
 * an account MANAGES — not `cloud_provider`, which says who runs it. A `vm`
 * fleet also reaches an agent, and that agent has no kubectl.
 */
export const KUBERNETES_ACCOUNT_KIND = 'kubernetes';

/** Panels on this datasource may only be scoped to Kubernetes accounts. */
export function isKubernetesOnlyDatasource(datasource: PanelDatasource): boolean {
  return datasource === 'kubectl';
}

export function isCommandDatasource(datasource: PanelDatasource): boolean {
  return COMMAND_DATASOURCES.includes(datasource);
}

/** Datasources that run against one of the account's integrations — kubectl runs on its agent instead. */
export function isIntegrationDatasource(datasource: PanelDatasource): boolean {
  return datasource === 'redis' || datasource === 'rabbitmq' || datasource === 'postgresql';
}

/**
 * Datasources answered by the internal query engine. `nudgebee` reads the event
 * tables and `traces` the span tables — same builder, same action, different
 * allowlist (which the server enforces from the datasource, not the table).
 */
export const ENTITY_DATASOURCES: PanelDatasource[] = ['nudgebee', 'traces'];

export function isEntityDatasource(datasource: PanelDatasource): boolean {
  return ENTITY_DATASOURCES.includes(datasource);
}

export interface PanelTarget {
  ref_id: string;
  /** Raw provider expression (PromQL / Lucene / …) for metrics, logs, traces. */
  expr?: string;
  /** Internal query-engine request for `nudgebee` panels. */
  query?: Record<string, unknown>;
  /**
   * Column the dashboard's time range applies to on a `nudgebee` panel. A row
   * query has no inherent time axis, so without this the panel ignores the time
   * picker. Empty means no time filter.
   */
  time_column?: string;
  /**
   * Series naming, e.g. `{{route}}`. Set by dashboard import, and editable in
   * the panel editor once a metrics panel has more than one query — the point
   * at which its lines need telling apart.
   */
  legend_format?: string;
  hide?: boolean;
}

export interface GridPos {
  x: number;
  y: number;
  /** Width in 12ths of the dashboard, mirroring the Grafana panel model. */
  w: number;
  h: number;
}

/**
 * Where a row of a table panel can take you. An object rather than a bare URL
 * string so link behaviour can grow — a tooltip, a condition, a target — without
 * changing the shape of the column that carries it.
 */
export interface PanelColumnLink {
  /**
   * An IN-APP path with `{{column}}` placeholders filled from the row, e.g.
   * `/investigate?id={{id}}&accountId={{account_id}}`. A panel is authored by
   * one user and rendered by every viewer, so the path is restricted to a
   * relative one — see isSafeLinkUrl, and the matching check in the server's
   * ValidateDefinition.
   */
  url: string;
}

/**
 * One column's display settings, and the single place they go.
 *
 * Every attribute is optional and additive: formatting, truncation, alignment
 * and whatever comes next are one more key here, never a new parallel array
 * keyed by column name — which is what `link_columns` / `hidden_columns` were,
 * and why they are gone (upgradeDefinition folds them forward on read).
 *
 * An entry with `name` configures a column the QUERY returns. An entry without
 * one describes a column the panel ADDS, which is why it needs a `title`.
 */
export interface PanelColumn {
  /** Query column this configures. Absent = a column the panel adds. */
  name?: string;
  /** Header text. On an added column it is also every cell's text. */
  title?: string;
  /** Absent means visible. Hidden columns are still queried — a link built from an id needs it. */
  visibility?: 'hidden';
  /**
   * Overrides how the value renders. `nudgebee` panels get this from the query
   * builder's column registry already, so it is for the cases the registry
   * cannot know — a cost column out of a Postgres panel, say.
   */
  format?: 'currency' | 'memory' | 'cpu' | 'duration' | 'number' | 'time' | 'text';
  /** Makes the cell a link. */
  link?: PanelColumnLink;
}

/** `options` on a panel that renders as a table. */
export interface PanelTableOptions {
  columns?: PanelColumn[];
  /**
   * Superseded by `columns`. Still read so an OLD EXPORT can be imported —
   * the server folds them forward on read, but an import arrives as raw JSON
   * that has never been through it. Never written.
   */
  link_columns?: { column?: string; title?: string; url: string }[];
  hidden_columns?: string[];
}

/**
 * One author-configured drill-down offered when a point on a timeseries panel is
 * clicked — the chart counterpart of a table column's `link`.
 */
export interface PanelDataLink {
  /** Menu label for the link, e.g. "Open logs". */
  title: string;
  /**
   * An IN-APP path with `{{token}}` placeholders filled from the clicked point:
   * a series label (`{{pod}}`, `{{namespace}}`), the account (`{{__account_id}}`),
   * the panel's range (`{{__from}}` / `{{__to}}`) or the clicked instant
   * (`{{__time}}`). Relative only — see isSafeLinkUrl, and the matching check in
   * the server's validateDataLinks.
   */
  url: string;
}

/** `options` on a panel that renders as a timeseries chart. */
export interface PanelChartOptions {
  /** Drill-down links offered on a point click. See PanelDataLink. */
  data_links?: PanelDataLink[];
}

/**
 * The colours a threshold step may take.
 *
 * A NAME, not a value: a stored panel is rendered by every viewer in whatever
 * theme they are on, so it carries the intent and the renderer resolves the
 * design-system token — see panelThresholds.ts.
 */
export type PanelThresholdColor = 'red' | 'amber' | 'green' | 'blue';

/** How a threshold compares: the value is above, at or above, below, or at or below it. */
export type PanelThresholdOp = 'gt' | 'gte' | 'lt' | 'lte';

/**
 * Which number a threshold step is about, on a panel scoped to several accounts.
 *
 * - `shown` — the number the panel shows: the accounts' total, or one account's
 *   figure when the view is narrowed to it. What every step meant before this
 *   field existed, so an absent value reads as this.
 * - `every` — each account's own figure, checked on its own; covers accounts a
 *   type-scoped panel picks up later.
 * - `account` — one account's figure, named by `account_id`.
 */
export type PanelThresholdAppliesTo = 'shown' | 'every' | 'account';

/**
 * One step of a panel's threshold scale: a colour for a value on one side of a
 * line.
 *
 * Absolute only. A percentage step is read against a field's min and max, which
 * a panel holding one aggregated number does not have — and a gauge's scale IS
 * 0 to 100, so an absolute step already reads as a percentage there.
 *
 * There is no base step either: a value no step matches draws exactly as it
 * always did, so a colour for that range would be stored config nothing ever
 * renders.
 */
export interface PanelThresholdStep {
  value: number;
  color: PanelThresholdColor;
  /** Absent means `gte` — Grafana's model, and every step written before this field. */
  op?: PanelThresholdOp;
  /** Absent means `shown`. */
  applies_to?: PanelThresholdAppliesTo;
  /** The account an `account` step is about. Ignored for the other two. */
  account_id?: string;
  /**
   * How long the value must STAY past the line, in seconds, before the step
   * fires — "≥ 70 for 5 minutes". A whole number of minutes, two to sixty.
   * Absent means the step fires on the latest sample alone, which is what every
   * step written before this field did. Judged only on a time-series panel; a
   * stat or gauge judges one sample, so a step carrying a hold is not drawn
   * there and the editor offers to remove the hold.
   */
  for?: number;
}

/**
 * `options` on a panel that evaluates thresholds — `stat` and `gauge`, which
 * show ONE number, and `timeseries`, which judges every drawn line on its own.
 */
export interface PanelThresholdOptions {
  /** Stored in whatever order they were authored; the renderer sorts. */
  thresholds?: PanelThresholdStep[];
}

/**
 * How a stat or gauge folds several accounts' figures into the one it shows.
 *
 * `sum` adds them — right for the `sum(...)` / `count(...)` a stat is usually
 * written as. `avg` takes their mean — right for a ratio or a percentage, which
 * is what a gauge's 0–100 dial reads, and which four clusters' figures added up
 * would overshoot by roughly four times. Absent means the panel type's default:
 * `avg` on a gauge, `sum` on a stat. A weighted average, when it comes, is a
 * third value here rather than a new field.
 */
export type PanelCombine = 'sum' | 'avg';

/** `options` on a `stat` or `gauge` panel: how its accounts are combined. */
export interface PanelCombineOptions {
  combine?: PanelCombine;
}

/**
 * `options` on a traces or `nudgebee` table panel: which columns its "Filter by
 * column" menu offers a viewer.
 */
export interface PanelFilterOptions {
  /**
   * Column names, in the order the menu lists them. Absent means every column
   * the panel's table can be filtered by — what every panel offered before the
   * author could choose. A name the table does not have is ignored.
   */
  filter_columns?: string[];
}

export interface Panel {
  id: number;
  title: string;
  description?: string;
  type: PanelType;
  datasource: PanelDatasource;
  /**
   * Accounts live on the PANEL, not the dashboard: every observability backend
   * resolves its provider integration from an account id, and one dashboard is
   * expected to compare several accounts side by side.
   *
   * Exactly one of `account_type` / `account_ids` is set on a non-text panel —
   * the backend rejects both-or-neither. `account_type` means "every account of
   * this provider", resolved at render against the accounts the viewer can see.
   */
  account_type?: string;
  account_ids?: string[];
  /**
   * Which observability backend this panel's expression is written for, on a
   * metrics/logs/traces panel — `prometheus`, `ES`, `datadog`, …
   *
   * A panel holds ONE expression in ONE query language, but each account
   * resolves its own provider server-side, so a panel spanning a Prometheus
   * account and an Elasticsearch one can only ever be valid for one of them.
   * Naming it here sends the provider on the query instead of letting each
   * account fall back to its own default.
   *
   * Empty means "each account's own default" — what every panel written before
   * this field did, and still does.
   */
  provider?: string;
  /**
   * The Elasticsearch index (or wildcard pattern) this panel queries, when its
   * `provider` is ES.
   *
   * Empty means each account's own configured index — the per-account mapping,
   * else the integration's top-level one — which is what every panel resolved
   * before this field. Only meaningful alongside `provider`.
   */
  provider_index?: string;
  /**
   * The AWS region a CloudWatch metrics panel reads, for resources outside the
   * account's own region. Empty means each account's own region. Only meaningful
   * on a metrics panel that queries CloudWatch.
   */
  region?: string;
  /**
   * Which of the account's integrations a postgresql / redis / rabbitmq panel
   * runs against, when it has several. Only on a panel scoped to exactly one
   * account — the backend rejects it anywhere else. Empty means the account's
   * automatic choice.
   */
  integration_id?: string;
  grid_pos: GridPos;
  targets?: PanelTarget[];
  unit?: string;
  /** Backs the `text` panel type. */
  content?: string;
  options?: PanelTableOptions & PanelChartOptions & PanelThresholdOptions & PanelCombineOptions & PanelFilterOptions & Record<string, unknown>;
}

/**
 * A dashboard-wide dropdown. A `query` variable (the default) offers the values
 * of `label_key` across the series `query` returns; a `custom` one offers `values`.
 */
export interface DashboardVariable {
  name: string;
  label?: string;
  type?: 'query' | 'custom' | 'nudgebee';
  query?: string;
  label_key?: string;
  values?: string[];
  /** A `nudgebee` variable offers what this column of this table holds. */
  table?: string;
  column?: string;
  /** Lets a viewer pick several values at once. */
  multi?: boolean;
  /** Sent as written when nothing is picked, in place of `.*`. */
  all_value?: string;
}

export interface DashboardDefinition {
  panels: Panel[];
  variables?: DashboardVariable[];
  time_from?: string;
  refresh?: string;
}

export interface Dashboard {
  id: string;
  tenant_id?: string;
  slug?: string;
  title: string;
  description?: string;
  definition: DashboardDefinition;
  schema_version?: number;
  tags?: string[];
  status?: string;
  is_builtin?: boolean;
  created_by?: string;
  updated_by?: string;
  created_at?: string;
  updated_at?: string;
  version?: number;
  /** Display name of `updated_by`. Returned by get and save, not by list. */
  updated_by_name?: string;
  /** First of this dashboard's panel accounts the caller cannot read, if any. Returned by list and get. */
  restricted_accounts?: string[];
}

/** What a listing that only links to dashboards reads — see listDashboardsBrief. */
export type DashboardSummary = Pick<Dashboard, 'id' | 'title' | 'description' | 'tags'>;

export interface DashboardBinding {
  id?: string;
  dashboard_id?: string;
  scope_type: 'workload' | 'pod' | 'node' | 'namespace' | 'cluster' | 'cloud_resource' | 'service';
  match_kind: 'app_type' | 'name_regex' | 'label_selector' | 'resource_type' | 'all';
  match_value: Record<string, unknown>;
  priority: number;
}

export interface DashboardVersion {
  version: number;
  message?: string;
  created_by?: string;
  created_at?: string;
}

export interface DashboardSaveRequest {
  id?: string;
  title: string;
  description?: string;
  definition: DashboardDefinition;
  tags?: string[];
  status?: string;
  message?: string;
  bindings?: DashboardBinding[];
  /**
   * The `version` this copy was read at. An update whose copy is no longer the
   * latest is refused with a 409 rather than overwriting the newer save.
   */
  expected_version?: number;
}

export interface DashboardListRequest {
  search?: string;
  limit?: number;
  offset?: number;
}

export interface DashboardResolveRequest {
  account_id: string;
  scope_type: string;
  name?: string;
  namespace?: string;
  app_type?: string;
}

export interface DashboardDeleteResult {
  id: string;
  deleted: boolean;
}

export interface PanelQueryRequest {
  account_id: string;
  datasource: PanelDatasource;
  /** The panel's command — arguments only; the credentialed prefix is server-side. */
  command: string;
  /** The panel's pinned integration; omitted for the account's automatic one. */
  integration_id?: string;
}

export interface PanelIntegrationsRequest {
  account_id: string;
  datasource: PanelDatasource;
}

/** One integration a command panel can run against. */
export interface PanelIntegrationOption {
  id: string;
  name: string;
  source: string;
  /** `vm_agent` or `k8s`. */
  connection_mode: string;
  /** What an unpinned panel on this account runs against. */
  automatic: boolean;
}

export interface EntityQueryRequest {
  account_ids: string[];
  /** Decides which tables the query may name — events, or traces. */
  datasource: PanelDatasource;
  /** A query-engine QueryRequest, exactly as stored on the panel target. */
  query: Record<string, unknown>;
  time_column?: string;
  start_time?: number;
  end_time?: number;
}

export interface PanelQueryResult {
  columns: string[];
  rows: string[][];
  /** Set when the server capped the row count. */
  truncated?: boolean;
}

export const EMPTY_DEFINITION: DashboardDefinition = { panels: [] };

/**
 * One selectable account for a panel. `cloud_provider` comes straight off
 * GetCloudAccounts (K8S / AWS / GCP / AZURE …) and is what the panel editor's
 * Account type filter is built from — the set is derived from the connected
 * accounts, never hardcoded, so a new provider needs no frontend change.
 */
export interface AccountOption {
  label: string;
  value: string;
  cloud_provider: string;
  /**
   * `cloud_accounts.status`, straight off `accounts_list`. Anything other than
   * `active` is a disabled account.
   *
   * Carried because nothing downstream filters on it: `get_cloud_accounts_v2`
   * returns disabled accounts alongside live ones, and the observability read
   * path never checks the column — a disabled account whose agent row still
   * exists resolves a provider and looks perfectly healthy. Optional because it
   * is additive: a caller that has not been updated treats every account as
   * live, which is exactly what happened before this field.
   */
  status?: string;
  /**
   * What the account manages — `kubernetes`, `cloud` or `vm` — straight off
   * `accounts_list`'s `account_type`.
   *
   * Deliberately NOT named `account_type`: on a Panel that field holds the
   * PROVIDER ("K8S"), and having the two mean different things under one name
   * is how a scope ends up pointing at the wrong accounts.
   *
   * Optional because it is additive — a caller that has not been updated simply
   * cannot pre-select by kind, rather than pre-selecting wrongly.
   */
  kind?: string;
}
