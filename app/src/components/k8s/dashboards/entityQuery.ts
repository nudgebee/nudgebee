/**
 * The query-engine surface a `nudgebee` panel can author.
 *
 * Columns and operators mirror `api-server/services/query/metadata.go` — the
 * engine validates against the same registry, so anything not declared here
 * would be rejected server-side. Keeping the list explicit (rather than
 * fetching it) is what lets the editor offer type-appropriate operators.
 */

import { fillBrandTokens } from '@hooks/useTenantBranding';
import { plainRegexValue, type PickedValues, type VariableFormat, type VariableValues } from './templating';

export type EntityColumnType = 'string' | 'number' | 'datetime' | 'boolean' | 'json';

/**
 * How a value reads once rendered, for the columns where the raw number is not
 * the answer — money, memory, cores, latency. Each maps to the same format
 * component the product's own listings use, so a savings figure in a panel and
 * a savings figure on the Optimize page look alike. Absent means plain text;
 * `datetime` columns are handled by their type and need nothing here.
 */
export type EntityColumnFormat = 'currency' | 'memory' | 'cpu' | 'duration' | 'number';

export interface EntityColumn {
  name: string;
  label: string;
  type: EntityColumnType;
  /**
   * False when the panel cannot filter on it. Only the traces tables set this:
   * their filters are compiled against the trace store's own schema, which does
   * not cover the aggregates a grouping row carries (see traceQuery.ts).
   */
  filterable?: boolean;
  /**
   * Filterable but not selectable — a column the store can filter on that the
   * response does not return. The grouping call answers with a FIXED field
   * list, so selecting or sorting by one of these would render a blank column.
   */
  filterOnly?: boolean;
  /**
   * Computed by the GROUP BY — count(*), sum(), max(). Mirrors `IsAggregated`
   * on the same column in `api-server/services/query/metadata.go`.
   *
   * A filter on one of these belongs in a HAVING: the engine refuses an
   * aggregate in a WHERE outright ("column X defined in where clause is
   * aggregated"), which is what a panel filtering on Event count used to hit.
   * `buildEntityQuery` routes them, so on the query-engine tables they stay
   * filterable.
   *
   * The traces tables have no HAVING surface — their filters go to the traces
   * service, not through `buildEntityQuery` — so theirs are marked but NOT
   * `filterable`. Marking one filterable there would rebuild the same bug.
   */
  aggregate?: boolean;
  /** Overrides plain-text rendering — see EntityColumnFormat. */
  format?: EntityColumnFormat;
}

export interface EntityTable {
  value: string;
  label: string;
  /** Which panel datasource may query it — the server enforces the same split. */
  datasource: 'nudgebee' | 'traces';
  /**
   * The dynamic-RBAC module a custom-role grant must name to read this table —
   * the mirror of `PermissionModule` on the same table in
   * `api-server/services/query/metadata.go`, which is what the engine actually
   * checks. Used to grey the table out and name the grant to ask for; see
   * panelAccess.ts.
   *
   * Required on every `nudgebee` table (a Go test pins the server side, and
   * entityQuery.test.ts pins this one). Absent on the trace tables: those are
   * read through the traces service rather than the query engine, so this
   * module is not what authorizes them.
   */
  permissionModule?: string;
  /** One line under the picker — what the table holds. */
  description: string;
  /** What a row IS, and when to reach for this table over the other. */
  detail: string;
  columns: EntityColumn[];
  /** Columns the dashboard's time range may be applied to. */
  timeColumns: string[];
  /**
   * Rows are standing state rather than things that happened: a recommendation
   * raised last month is as open today. A panel on such a table starts with the
   * time range off — the author can still switch it on.
   */
  standing?: boolean;
  /**
   * The shortest window, in days, a panel on this table is queried over. For a
   * table written once a day and a day or two behind, where the hour a
   * dashboard opens on holds no row at all. A shorter range is widened to this
   * many days, ending where the range ends — see panelQueryWindow.
   */
  minWindowDays?: number;
  /**
   * Each row is a state as of a period (a level such as open items or $/month),
   * not something that happened in it. Such values may never be added across
   * periods: a panel on this table must bucket `column` by `unit`, and a stat
   * shows the latest period. See entityPanelData.
   */
  snapshot?: { column: string; unit: BucketUnit };
  /** The tenant feature this table needs; the picker hides it without one. */
  feature?: string;
  defaultColumns: string[];
  defaultSort: string;
}

const EVENT_COLUMNS: EntityColumn[] = [
  { name: 'starts_at', label: 'Started at', type: 'datetime' },
  { name: 'ends_at', label: 'Ended at', type: 'datetime' },
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'title', label: 'Title', type: 'string' },
  { name: 'description', label: 'Description', type: 'string' },
  { name: 'priority', label: 'Priority', type: 'string' },
  { name: 'computed_priority', label: 'Computed priority', type: 'string' },
  { name: 'computed_score', label: 'Computed score', type: 'number', format: 'number' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'nb_status', label: '{brand} status', type: 'string' },
  { name: 'category', label: 'Category', type: 'string' },
  { name: 'finding_type', label: 'Finding type', type: 'string' },
  { name: 'source', label: 'Source', type: 'string' },
  { name: 'cluster', label: 'Cluster', type: 'string' },
  { name: 'subject_type', label: 'Subject type', type: 'string' },
  { name: 'subject_name', label: 'Subject name', type: 'string' },
  { name: 'subject_namespace', label: 'Namespace', type: 'string' },
  { name: 'subject_node', label: 'Node', type: 'string' },
  { name: 'subject_owner', label: 'Owner', type: 'string' },
  { name: 'resource_id', label: 'Resource id', type: 'string' },
  { name: 'aggregation_key', label: 'Aggregation key', type: 'string' },
  { name: 'fingerprint', label: 'Fingerprint', type: 'string' },
  { name: 'is_new_issue', label: 'Is new issue', type: 'boolean' },
  { name: 'urgency', label: 'Urgency', type: 'string' },
  { name: 'labels', label: 'Labels', type: 'json' },
  // The two a link column needs to reach /investigate. Rarely worth SHOWING —
  // hide them under the panel's Hidden columns and they still feed the link.
  { name: 'id', label: 'Event id', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const EVENT_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'title', label: 'Title', type: 'string' },
  { name: 'subject_name', label: 'Subject name', type: 'string' },
  { name: 'subject_namespace', label: 'Namespace', type: 'string' },
  { name: 'subject_type', label: 'Subject type', type: 'string' },
  { name: 'cluster', label: 'Cluster', type: 'string' },
  { name: 'priority', label: 'Priority', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'category', label: 'Category', type: 'string' },
  { name: 'event_count', label: 'Event count', type: 'number', format: 'number', aggregate: true },
  { name: 'count_priority_p0', label: 'P0 count', type: 'number', format: 'number', aggregate: true },
  { name: 'count_priority_p1', label: 'P1 count', type: 'number', format: 'number', aggregate: true },
  { name: 'count_priority_p2', label: 'P2 count', type: 'number', format: 'number', aggregate: true },
  { name: 'count_priority_p3', label: 'P3 count', type: 'number', format: 'number', aggregate: true },
  { name: 'count_new_issues', label: 'New issues', type: 'number', format: 'number', aggregate: true },
  { name: 'count_pod_issues', label: 'Pod issues', type: 'number', format: 'number', aggregate: true },
  { name: 'count_node_issues', label: 'Node issues', type: 'number', format: 'number', aggregate: true },
  { name: 'count_application_issues', label: 'Application issues', type: 'number', format: 'number', aggregate: true },
  { name: 'max_created_at', label: 'Last seen', type: 'datetime', aggregate: true },
  { name: 'min_created_at', label: 'First seen', type: 'datetime', aggregate: true },
  { name: 'starts_at', label: 'Started at', type: 'datetime' },
  { name: 'created_at', label: 'Created at', type: 'datetime' },
];

const RECOMMENDATION_COLUMNS: EntityColumn[] = [
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'rule_name', label: 'Rule', type: 'string' },
  { name: 'category', label: 'Category', type: 'string' },
  { name: 'severity', label: 'Severity', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'estimated_savings', label: 'Estimated savings', type: 'number', format: 'currency' },
  { name: 'resource_name', label: 'Resource', type: 'string' },
  { name: 'resource_type', label: 'Resource type', type: 'string' },
  { name: 'resource_cloud_service', label: 'Service', type: 'string' },
  { name: 'resource_cloud_provider', label: 'Cloud provider', type: 'string' },
  { name: 'resource_region', label: 'Region', type: 'string' },
  { name: 'resource_status', label: 'Resource status', type: 'string' },
  { name: 'resource_id', label: 'Resource id', type: 'string' },
  { name: 'is_dismissed', label: 'Is dismissed', type: 'boolean' },
  { name: 'dismissed_reason', label: 'Dismissed reason', type: 'string' },
  { name: 'snoozed_until', label: 'Snoozed until', type: 'datetime' },
  // Ranks a recommendation against its own history — the current one is
  // primary, superseded revisions are not. Filter on it to avoid counting the
  // same finding several times.
  { name: 'is_primary_recommendation', label: 'Is primary', type: 'boolean' },
  { name: 'finops_score', label: 'FinOps score', type: 'number', format: 'number' },
  { name: 'finops_band', label: 'FinOps band', type: 'string' },
  { name: 'safety_band', label: 'Safety band', type: 'string' },
  { name: 'note', label: 'Note', type: 'string' },
];

const RECOMMENDATION_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'rule_name', label: 'Rule', type: 'string' },
  { name: 'category', label: 'Category', type: 'string' },
  { name: 'severity', label: 'Severity', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'count', label: 'Recommendations', type: 'number', format: 'number', aggregate: true },
  { name: 'sum_estimated_savings', label: 'Total savings', type: 'number', format: 'currency', aggregate: true },
  { name: 'estimated_savings', label: 'Estimated savings', type: 'number', format: 'currency' },
  { name: 'account_name', label: 'Account', type: 'string' },
  { name: 'account_cloud_provider', label: 'Cloud provider', type: 'string' },
  { name: 'resource_name', label: 'Resource', type: 'string' },
  { name: 'resource_type', label: 'Resource type', type: 'string' },
  { name: 'resource_cloud_service', label: 'Service', type: 'string' },
  { name: 'resource_region', label: 'Region', type: 'string' },
  { name: 'safety_band', label: 'Safety band', type: 'string' },
  { name: 'timestamp', label: 'Timestamp', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
];

const SPEND_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'spend_date', label: 'Date', type: 'datetime' },
  { name: 'resource_service_name', label: 'Cloud service', type: 'string' },
  { name: 'resource_type', label: 'Resource type', type: 'string' },
  { name: 'resource_region', label: 'Region', type: 'string' },
  { name: 'resource_id', label: 'Resource id', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
  { name: 'spend_amount', label: 'Spend', type: 'number', format: 'currency', aggregate: true },
  { name: 'spend_count', label: 'Line items', type: 'number', format: 'number', aggregate: true },
  { name: 'resource_count', label: 'Resources', type: 'number', format: 'number', aggregate: true },
  { name: 'account_count', label: 'Accounts', type: 'number', format: 'number', aggregate: true },
  { name: 'currency_type', label: 'Currency', type: 'string' },
  // Rows the biller excludes from a total — credits, refunds, tax lines. Every
  // spend figure in the product filters these out; a panel that forgets to
  // over-reports the bill.
  { name: 'exclude_aggregate', label: 'Excluded from total', type: 'boolean' },
];

const CLUSTER_COLUMNS: EntityColumn[] = [
  { name: 'account_id', label: 'Cluster account', type: 'string' },
  { name: 'node_count', label: 'Nodes', type: 'number', format: 'number' },
  { name: 'node_spot_count', label: 'Spot nodes', type: 'number', format: 'number' },
  { name: 'node_cpu_capacity', label: 'CPU capacity', type: 'number', format: 'cpu' },
  { name: 'node_cpu_allocatable', label: 'CPU allocatable', type: 'number', format: 'cpu' },
  { name: 'node_memory_capacity', label: 'Memory capacity', type: 'number', format: 'memory' },
  { name: 'node_memory_allocatable', label: 'Memory allocatable', type: 'number', format: 'memory' },
  { name: 'workload_type_counts', label: 'Workloads by kind', type: 'json' },
  { name: 'pod_status_counts', label: 'Pods by status', type: 'json' },
];

const NODE_COLUMNS: EntityColumn[] = [
  { name: 'name', label: 'Node', type: 'string' },
  { name: 'is_active', label: 'Is active', type: 'boolean' },
  { name: 'node_type', label: 'Node type', type: 'string' },
  { name: 'node_flavor', label: 'Instance type', type: 'string' },
  { name: 'node_region', label: 'Region', type: 'string' },
  { name: 'node_zone', label: 'Zone', type: 'string' },
  { name: 'cpu_capacity', label: 'CPU capacity', type: 'number', format: 'cpu' },
  { name: 'cpu_allocatable', label: 'CPU allocatable', type: 'number', format: 'cpu' },
  { name: 'cpu_limits', label: 'CPU limits', type: 'number', format: 'cpu' },
  { name: 'memory_capacity', label: 'Memory capacity', type: 'number', format: 'memory' },
  { name: 'memory_allocatable', label: 'Memory allocatable', type: 'number', format: 'memory' },
  { name: 'memory_limits', label: 'Memory limits', type: 'number', format: 'memory' },
  { name: 'pod_count', label: 'Pods', type: 'number', format: 'number' },
  { name: 'cost', label: 'Cost', type: 'number', format: 'currency' },
  { name: 'node_creation_time', label: 'Created at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'cloud_account_id', label: 'Cluster account', type: 'string' },
  { name: 'cloud_resource_id', label: 'Cloud resource id', type: 'string' },
  { name: 'internal_ip', label: 'Internal IP', type: 'string' },
  { name: 'external_ip', label: 'External IP', type: 'string' },
  { name: 'labels', label: 'Labels', type: 'json' },
  { name: 'taints', label: 'Taints', type: 'json' },
  { name: 'conditions', label: 'Conditions', type: 'json' },
];

const TICKET_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'severity', label: 'Severity', type: 'string' },
  { name: 'assignee', label: 'Assignee', type: 'string' },
  { name: 'created_by', label: 'Created by', type: 'string' },
  { name: 'platform', label: 'Platform', type: 'string' },
  { name: 'ticket_type', label: 'Ticket type', type: 'string' },
  { name: 'title', label: 'Title', type: 'string' },
  { name: 'reference_id', label: 'Reference', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
  { name: 'count', label: 'Tickets', type: 'number', format: 'number', aggregate: true },
];

const ANOMALY_COLUMNS: EntityColumn[] = [
  { name: 'evaluated_at', label: 'Evaluated at', type: 'datetime' },
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'anomaly_type', label: 'Anomaly type', type: 'string' },
  { name: 'name', label: 'Subject', type: 'string' },
  { name: 'namespace', label: 'Namespace', type: 'string' },
  { name: 'is_anomaly', label: 'Is anomaly', type: 'boolean' },
  // Strings on the engine, not numbers — a metric anomaly and a spend anomaly
  // carry different units, so they are stored as written rather than coerced.
  { name: 'current_value', label: 'Current value', type: 'string' },
  { name: 'reference_value', label: 'Expected value', type: 'string' },
  { name: 'config_id', label: 'Detector', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
  { name: 'insights', label: 'Insights', type: 'json' },
];

const ANOMALY_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'anomaly_type', label: 'Anomaly type', type: 'string' },
  { name: 'name', label: 'Subject', type: 'string' },
  { name: 'namespace', label: 'Namespace', type: 'string' },
  { name: 'is_anomaly', label: 'Is anomaly', type: 'boolean' },
  { name: 'count', label: 'Occurrences', type: 'number', aggregate: true },
  { name: 'evaluated_at', label: 'Evaluated at', type: 'datetime' },
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'config_id', label: 'Detector', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const CIS_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'rule_name', label: 'Rule', type: 'string' },
  { name: 'rule_description', label: 'Description', type: 'string' },
  { name: 'rule_id', label: 'Rule id', type: 'string' },
  { name: 'severity', label: 'Severity', type: 'string' },
  { name: 'severity_weight', label: 'Severity weight', type: 'number', format: 'number' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'count', label: 'Findings', type: 'number', format: 'number', aggregate: true },
  { name: 'updated_at', label: 'Last checked', type: 'datetime', aggregate: true },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const VULNERABILITY_COLUMNS: EntityColumn[] = [
  { name: 'created_at', label: 'Created at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'severity', label: 'Severity', type: 'string' },
  { name: 'severity_weight', label: 'Severity weight', type: 'number', format: 'number' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'is_active', label: 'Is active', type: 'boolean' },
  { name: 'image', label: 'Image', type: 'string' },
  { name: 'vulnerability_id', label: 'CVE', type: 'string' },
  { name: 'package_id', label: 'Package', type: 'string' },
  { name: 'workload_name', label: 'Workload', type: 'string' },
  { name: 'workload_type', label: 'Workload type', type: 'string' },
  { name: 'namespace', label: 'Namespace', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const AUTOPILOT_TASK_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'auto_pilot_category', label: 'Category', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'count', label: 'Tasks', type: 'number', format: 'number', aggregate: true },
  { name: 'scheduled_time', label: 'Scheduled for', type: 'datetime' },
  { name: 'auto_pilot_id', label: 'Autopilot id', type: 'string' },
  { name: 'auto_pilot_account_id', label: 'Autopilot account', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const APPROVAL_COLUMNS: EntityColumn[] = [
  { name: 'created_at', label: 'Requested at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'auto_pilot_type', label: 'Action type', type: 'string' },
  { name: 'approval_status_description', label: 'Decision', type: 'string' },
  { name: 'reviewer_display_name', label: 'Reviewer', type: 'string' },
  { name: 'reviewer_comments', label: 'Comments', type: 'string' },
  { name: 'autopilot_id', label: 'Autopilot id', type: 'string' },
  { name: 'policy_id', label: 'Policy', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const AUDIT_COLUMNS: EntityColumn[] = [
  { name: 'event_time', label: 'When', type: 'datetime' },
  { name: 'username', label: 'User', type: 'string' },
  { name: 'event_category', label: 'Category', type: 'string' },
  { name: 'event_type', label: 'Type', type: 'string' },
  { name: 'event_action', label: 'Action', type: 'string' },
  { name: 'event_status', label: 'Status', type: 'string' },
  { name: 'event_target', label: 'Target', type: 'string' },
  { name: 'event_actor', label: 'Actor', type: 'string' },
  { name: 'transaction_id', label: 'Transaction', type: 'string' },
  { name: 'account_id', label: 'Account id', type: 'string' },
  { name: 'event_attr', label: 'Attributes', type: 'json' },
];

const AGENT_HEALTH_COLUMNS: EntityColumn[] = [
  { name: 'type', label: 'Agent type', type: 'string' },
  { name: 'version', label: 'Version', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'status_message', label: 'Status message', type: 'string' },
  { name: 'last_connected_at', label: 'Last seen', type: 'datetime' },
  { name: 'created_at', label: 'Registered at', type: 'datetime' },
  { name: 'k8s_version', label: 'K8s version', type: 'string' },
  { name: 'k8s_provider', label: 'K8s provider', type: 'string' },
  { name: 'cloud_account_id', label: 'Account id', type: 'string' },
  { name: 'connection_status', label: 'Connection status', type: 'json' },
];

const AI_CONVERSATION_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'source', label: 'Source', type: 'string' },
  { name: 'status', label: 'Status', type: 'string' },
  { name: 'title', label: 'Title', type: 'string' },
  { name: 'count', label: 'Investigations', type: 'number', format: 'number', aggregate: true },
  { name: 'created_at', label: 'Started at', type: 'datetime' },
  { name: 'updated_at', label: 'Updated at', type: 'datetime' },
  { name: 'account_id', label: 'Account id', type: 'string' },
];

const TRACE_COLUMNS: EntityColumn[] = [
  { name: 'timestamp', label: 'Timestamp', type: 'datetime' },
  { name: 'trace_id', label: 'Trace id', type: 'string', filterable: true },
  { name: 'span_id', label: 'Span id', type: 'string' },
  { name: 'parent_span_id', label: 'Parent span id', type: 'string' },
  { name: 'span_name', label: 'Span name', type: 'string', filterable: true },
  { name: 'workload_name', label: 'Workload', type: 'string', filterable: true },
  { name: 'workload_namespace', label: 'Namespace', type: 'string', filterable: true },
  { name: 'destination_name', label: 'Destination', type: 'string', filterable: true },
  { name: 'destination_workload_name', label: 'Destination workload', type: 'string', filterable: true },
  { name: 'destination_workload_namespace', label: 'Destination namespace', type: 'string', filterable: true },
  { name: 'duration_ns', label: 'Duration (ns)', type: 'number', filterable: true, format: 'duration' },
  { name: 'status_code', label: 'Status code', type: 'string', filterable: true },
  { name: 'http_status_code', label: 'HTTP status', type: 'string', filterable: true },
  { name: 'resource', label: 'Resource', type: 'string', filterable: true },
  { name: 'trace_source', label: 'Trace source', type: 'string', filterable: true },
];

// `traces_grouping_v3` returns a FIXED field list — unlike spans, the selection
// is not ours to choose, so every column here must appear in that response.
const TRACE_GROUPING_COLUMNS: EntityColumn[] = [
  { name: 'workload_name', label: 'Workload', type: 'string', filterable: true },
  { name: 'workload_namespace', label: 'Namespace', type: 'string', filterable: true },
  { name: 'span_name', label: 'Span name', type: 'string', filterable: true },
  { name: 'resource', label: 'Resource', type: 'string', filterable: true },
  { name: 'destination_workload_name', label: 'Destination workload', type: 'string', filterable: true },
  { name: 'destination_workload_namespace', label: 'Destination namespace', type: 'string', filterable: true },
  { name: 'destination_workload_zone', label: 'Destination zone', type: 'string', filterable: true },
  { name: 'http_status_code', label: 'HTTP status', type: 'string', filterable: true },
  { name: 'count', label: 'Requests', type: 'number', format: 'number', aggregate: true },
  { name: 'error_count', label: 'Errors', type: 'number', format: 'number', aggregate: true },
  { name: 'duration_ns', label: 'Duration (ns)', type: 'number', format: 'duration', filterable: true },
  { name: 'p95_latency', label: 'p95 latency', type: 'number', format: 'duration', aggregate: true },
  { name: 'p99_latency', label: 'p99 latency', type: 'number', format: 'duration', aggregate: true },
  { name: 'max_latency', label: 'Max latency', type: 'number', format: 'duration', aggregate: true },
  // Filter-only: the grouping query filters SPANS before it groups them, so
  // these narrow the rows even though the response never carries them.
  { name: 'status_code', label: 'Status code', type: 'string', filterable: true, filterOnly: true },
  { name: 'trace_source', label: 'Trace source', type: 'string', filterable: true, filterOnly: true },
  { name: 'trace_id', label: 'Trace id', type: 'string', filterable: true, filterOnly: true },
];

/**
 * Events go through the query engine (whose registry holds ~111 tables, most of
 * which have no business in a dashboard — the server enforces the same
 * allowlist). Traces go through the traces service instead: see traceQuery.ts.
 */
export const ENTITY_TABLES: EntityTable[] = [
  {
    value: 'events_v2',
    datasource: 'nudgebee',
    permissionModule: 'events',
    label: 'Events',
    description: 'One row per event occurrence.',
    detail:
      'Every event {brand} has recorded — alerts, K8s findings and detections — one row each, newest first. Each row names what it happened to ' +
      '(subject type, name, namespace, node), how it was rated (priority, computed score, status) and when it started and ended. Use this to read ' +
      'the individual events behind an incident; use Event groups to count them.',
    columns: EVENT_COLUMNS,
    timeColumns: ['starts_at', 'created_at', 'ends_at'],
    defaultColumns: ['starts_at', 'title', 'priority', 'subject_type', 'subject_name', 'status'],
    defaultSort: 'starts_at',
  },
  {
    value: 'event_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'events',
    label: 'Event groups',
    // events_v2 is a row table — the engine will not take an arbitrary GROUP BY
    // on it, so counts come from this pre-aggregated twin instead.
    description: 'One row per recurring issue, with counts.',
    detail:
      'Repeat occurrences of the same issue collapsed into one row, carrying the counts: how many events in total, how many at each priority, and ' +
      'how many are new. Also when the issue was first and last seen. Use this for "how many" and "what is noisiest" — the engine cannot group the ' +
      'Events table on the fly, so counting there is not possible.',
    columns: EVENT_GROUPING_COLUMNS,
    timeColumns: ['starts_at', 'created_at', 'max_created_at'],
    defaultColumns: ['title', 'subject_name', 'subject_namespace', 'priority', 'event_count'],
    defaultSort: 'event_count',
  },
  {
    value: 'recommendations_v2',
    datasource: 'nudgebee',
    permissionModule: 'recommendations',
    label: 'Recommendations',
    description: 'One row per recommendation.',
    detail:
      'Every recommendation {brand} has raised — right-sizing, idle resources, configuration and security findings — one row each. Each row names ' +
      'the resource it is about (name, type, cloud service, region), how it was rated (category, severity, status, safety band) and what it is ' +
      'worth (estimated savings). Filter on Is primary to count a finding once rather than once per revision.',
    columns: RECOMMENDATION_COLUMNS,
    timeColumns: ['created_at', 'updated_at'],
    standing: true,
    defaultColumns: ['created_at', 'rule_name', 'category', 'resource_name', 'estimated_savings', 'status'],
    defaultSort: 'created_at',
  },
  {
    value: 'recommendation_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'recommendations',
    label: 'Recommendation groups',
    // Same reason as Event groups: recommendations_v2 is a row table and the
    // engine will not take an arbitrary GROUP BY on it.
    description: 'One row per rule, with counts and savings.',
    detail:
      'Recommendations collapsed by rule, carrying how many there are and what they add up to. This is the table for "where is the money" and ' +
      '"which rule fires most" — the engine cannot group the Recommendations table on the fly, so totals are not possible there.',
    columns: RECOMMENDATION_GROUPING_COLUMNS,
    timeColumns: ['timestamp', 'updated_at'],
    standing: true,
    defaultColumns: ['rule_name', 'category', 'count', 'sum_estimated_savings', 'account_name'],
    defaultSort: 'sum_estimated_savings',
  },
  {
    value: 'spend_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'spend',
    label: 'Cloud spend',
    description: 'One row per spend dimension, with the amount billed.',
    detail:
      'What the cloud actually charged, grouped by whichever of service, resource type, region, resource or day you select, with the amount, the ' +
      'number of resources behind it and the currency. Recommendations say what COULD be saved; this says what was spent. Filter Excluded from ' +
      'total to false — credits and tax lines are stored alongside real charges and every spend figure in the product leaves them out.',
    columns: SPEND_GROUPING_COLUMNS,
    timeColumns: ['spend_date'],
    // Billed by the day and landing late: most accounts' newest spend row is a
    // day or two old, so anything under a week misses whole accounts.
    minWindowDays: 7,
    defaultColumns: ['resource_service_name', 'spend_amount', 'resource_count', 'currency_type'],
    defaultSort: 'spend_amount',
  },
  {
    value: 'k8s_cluster_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'accounts',
    label: 'Clusters',
    description: 'One row per cluster: capacity, workloads and pod states.',
    detail:
      'Every connected cluster with its node count, spot share, CPU and memory capacity and allocatable, plus workload counts by kind and pod ' +
      'counts by status. The fleet-level answer to "how big is this and is it healthy" — the nodes behind it are in Nodes.',
    columns: CLUSTER_COLUMNS,
    // A snapshot of what is running right now: it carries no timestamp, so a
    // dashboard's time picker has nothing to filter it on.
    timeColumns: [],
    defaultColumns: ['account_id', 'node_count', 'node_spot_count', 'node_cpu_capacity', 'node_memory_capacity', 'pod_status_counts'],
    defaultSort: 'node_count',
  },
  {
    value: 'k8s_nodes_v2',
    datasource: 'nudgebee',
    permissionModule: 'k8s',
    label: 'Nodes',
    description: 'One row per node.',
    detail:
      'Individual nodes: instance type, region and zone, spot or on-demand, CPU and memory capacity against what is reserved, how many pods are on ' +
      'it and what it costs. Use this for capacity and node right-sizing; use Clusters for the fleet summary.',
    columns: NODE_COLUMNS,
    timeColumns: ['node_creation_time', 'updated_at'],
    defaultColumns: ['name', 'node_type', 'node_flavor', 'cpu_capacity', 'memory_capacity', 'pod_count'],
    defaultSort: 'pod_count',
  },
  {
    value: 'ticket_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'tickets',
    label: 'Ticket groups',
    description: 'Ticket counts by status, severity or assignee.',
    detail:
      'Tickets raised from {brand} collapsed by whichever of status, severity, assignee, platform or type you select. This is the backlog and ' +
      'inflow view — how much work is open, who holds it and where it was filed.',
    columns: TICKET_GROUPING_COLUMNS,
    timeColumns: ['created_at'],
    defaultColumns: ['status', 'severity', 'assignee', 'count'],
    defaultSort: 'count',
  },
  {
    value: 'anomaly_grouping_v2',
    datasource: 'nudgebee',
    permissionModule: 'anomalies',
    label: 'Anomaly groups',
    description: 'Anomaly counts by type, subject or namespace.',
    detail:
      'Detected anomalies — metric and spend — collapsed by type, subject or namespace, with how many times each fired. The ranked feed for "what ' +
      'is behaving unusually across the estate"; the individual detections are in Anomalies.',
    columns: ANOMALY_GROUPING_COLUMNS,
    timeColumns: ['evaluated_at', 'created_at', 'updated_at'],
    defaultColumns: ['anomaly_type', 'namespace', 'name', 'count'],
    defaultSort: 'count',
  },
  {
    value: 'anomaly_v2',
    datasource: 'nudgebee',
    permissionModule: 'anomalies',
    label: 'Anomalies',
    description: 'One row per detection, with observed vs expected.',
    detail:
      'Each anomaly as detected: what it is about, which detector fired, what the value was and what was expected. Use this to read the detections ' +
      'behind a spike; use Anomaly groups to rank them.',
    columns: ANOMALY_COLUMNS,
    timeColumns: ['evaluated_at', 'created_at', 'updated_at'],
    defaultColumns: ['evaluated_at', 'anomaly_type', 'namespace', 'name', 'current_value', 'reference_value'],
    defaultSort: 'evaluated_at',
  },
  {
    value: 'recommendation_security_cis_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'recommendations',
    label: 'CIS compliance',
    description: 'One row per benchmark rule, with how many resources fail it.',
    detail:
      'CIS benchmark results grouped by rule: what the rule checks, how severe it is, whether it passes and how many resources are behind that ' +
      'verdict. The compliance-posture table; container CVEs are in Vulnerabilities.',
    columns: CIS_GROUPING_COLUMNS,
    // `Last checked` is a max() over the group, so the engine cannot filter on
    // it — it is readable as a column, not as a time range.
    timeColumns: [],
    defaultColumns: ['rule_name', 'severity', 'status', 'count'],
    defaultSort: 'count',
  },
  {
    value: 'recommendation_security_v2',
    datasource: 'nudgebee',
    permissionModule: 'recommendations',
    label: 'Vulnerabilities',
    description: 'One row per CVE found in a running image.',
    detail:
      'Container image vulnerabilities as scanned: the CVE, the package, the image and the workload and namespace running it. Filter Is active to ' +
      'true to exclude findings on images that are no longer deployed.',
    columns: VULNERABILITY_COLUMNS,
    timeColumns: ['created_at', 'updated_at'],
    defaultColumns: ['created_at', 'severity', 'workload_name', 'namespace', 'image', 'vulnerability_id'],
    defaultSort: 'created_at',
  },
  {
    value: 'auto_pilot_task_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'autooptimize',
    label: 'Autopilot task groups',
    description: 'Autopilot task counts by state and category.',
    detail:
      'What automation actually did, collapsed by category and state — how many tasks ran, how many are queued and how many failed. The coverage ' +
      'view behind "how much of this is automated".',
    columns: AUTOPILOT_TASK_GROUPING_COLUMNS,
    timeColumns: ['scheduled_time'],
    defaultColumns: ['auto_pilot_category', 'status', 'count'],
    defaultSort: 'count',
  },
  {
    value: 'auto_pilot_approvals_v2',
    datasource: 'nudgebee',
    permissionModule: 'autooptimize',
    label: 'Autopilot approvals',
    description: 'One row per action waiting on, or decided by, a human.',
    detail:
      'The human-in-the-loop queue: which automated action was proposed, under which policy, who reviewed it and what they decided. A panel shows ' +
      'the queue and its age — approving is still done on the Autopilot page.',
    columns: APPROVAL_COLUMNS,
    timeColumns: ['created_at', 'updated_at'],
    defaultColumns: ['created_at', 'auto_pilot_type', 'status', 'reviewer_display_name'],
    defaultSort: 'created_at',
  },
  {
    value: 'audits_v2',
    datasource: 'nudgebee',
    permissionModule: 'audits',
    label: 'Audit log',
    description: 'One row per configuration or access change.',
    detail:
      'Who changed what, when, and whether it succeeded — integrations, users, roles, policies. Readable only by a tenant admin or a role holding ' +
      'the audits grant, which the engine enforces per viewer rather than per dashboard.',
    columns: AUDIT_COLUMNS,
    timeColumns: ['event_time'],
    defaultColumns: ['event_time', 'username', 'event_category', 'event_action', 'event_target', 'event_status'],
    defaultSort: 'event_time',
  },
  {
    value: 'get_agent_health_v2',
    datasource: 'nudgebee',
    permissionModule: 'accounts',
    label: 'Agent health',
    description: 'One row per collector agent, with when it last checked in.',
    detail:
      'The agents feeding {brand}: their type, version, cluster version and when each last connected. A stale Last seen is why a dashboard has ' +
      'gone quiet, and it is the first thing to check before believing an empty panel.',
    columns: AGENT_HEALTH_COLUMNS,
    timeColumns: ['last_connected_at', 'created_at'],
    defaultColumns: ['type', 'version', 'status', 'k8s_version', 'last_connected_at'],
    defaultSort: 'last_connected_at',
  },
  {
    value: 'llm_conversation_groupings_v2',
    datasource: 'nudgebee',
    permissionModule: 'ai_conversations',
    label: 'AI investigations',
    description: 'Investigation counts by source and status.',
    detail:
      'AI investigations and RCAs collapsed by where they came from (an alert, a user, a workflow) and how they ended. The throughput view for ' +
      '"how much is the AI actually doing, and does it finish".',
    columns: AI_CONVERSATION_GROUPING_COLUMNS,
    timeColumns: ['created_at', 'updated_at'],
    defaultColumns: ['source', 'status', 'count'],
    defaultSort: 'count',
  },
  {
    value: 'traces_groupings_v2',
    datasource: 'traces',
    label: 'Trace groups',
    description: 'One row per service call, with latency.',
    detail:
      'Spans collapsed by caller and destination, carrying request count, error count and p50 / p95 / p99 latency. This is the table for "what is ' +
      'slow" and "what is failing" — the individual spans are in Spans, but latency percentiles only exist here.',
    columns: TRACE_GROUPING_COLUMNS,
    timeColumns: ['timestamp'],
    defaultColumns: ['workload_name', 'span_name', 'count', 'error_count', 'p99_latency'],
    defaultSort: 'count',
  },
  {
    value: 'traces_v2',
    datasource: 'traces',
    label: 'Spans',
    description: 'One row per span.',
    detail:
      'Individual spans, newest first: which service and workload emitted it, what it called, how long it took and how it ended. Use this to read ' +
      'the calls behind a slow endpoint; use Trace groups to rank them.',
    columns: TRACE_COLUMNS,
    timeColumns: ['timestamp'],
    defaultColumns: ['timestamp', 'workload_name', 'span_name', 'duration_ns', 'status_code'],
    defaultSort: 'timestamp',
  },
];

/**
 * `ENTITY_TABLES` is a module-level constant, so its user-facing copy carries a
 * `{brand}` placeholder instead of a literal product name — interpolating at
 * declaration would evaluate before /api/public/app_config resolves and latch
 * the house brand for a white-label tenant. `tablesFor` and `findTable` are the
 * only ways the render paths reach a table, so the substitution happens here.
 */
function brandTable(table: EntityTable): EntityTable {
  return {
    ...table,
    description: fillBrandTokens(table.description),
    detail: fillBrandTokens(table.detail),
    columns: table.columns.map((c) => ({ ...c, label: fillBrandTokens(c.label) })),
  };
}

/** The tables a panel of this datasource may query. */
/**
 * Adds a table defined outside this module (an enterprise module's own data,
 * registered on the server with query.RegisterTable) to the ones panels can
 * query. Call it once, at module load.
 */
export function registerEntityTable(table: EntityTable): void {
  if (!ENTITY_TABLES.some((t) => t.value === table.value)) ENTITY_TABLES.push(table);
}

export function tablesFor(datasource: string): EntityTable[] {
  return ENTITY_TABLES.filter((t) => t.datasource === datasource).map(brandTable);
}

/**
 * Operators the SQL generator actually implements, per column type.
 *
 * Deliberately NOT the full `BinaryWhereClauseType` list: `_icontains` and
 * friends exist only in the operator CATALOG, which serves the log providers
 * (Loki / Elasticsearch chips). The entity path has no case for them and fails
 * the query with "binary clause type not supported", so offering them here
 * would build panels that only break at render.
 *
 * The regex pair is what makes an OR on one column possible — `central|edge` —
 * since rows are AND-ed. The server holds the pattern to the subset Postgres
 * and ClickHouse read the same way (query/sql_regex.go) and names anything
 * outside it, so a pattern cannot mean one thing on an events panel and
 * another on a traces panel.
 *
 * `operatorsFor` narrows this per table — see the traces carve-out there.
 */
const OPERATORS_BY_TYPE: Record<EntityColumnType, { value: string; label: string }[]> = {
  string: [
    { value: '_eq', label: 'is' },
    { value: '_neq', label: 'is not' },
    { value: '_in', label: 'is one of' },
    { value: '_not_in', label: 'is none of' },
    { value: '_ilike', label: 'matches pattern (%…%)' },
    { value: '_nlike', label: 'does not match pattern' },
    { value: '_regex', label: 'matches regex' },
    { value: '_nregex', label: 'does not match regex' },
    { value: '_is_null', label: 'is empty' },
  ],
  number: [
    { value: '_eq', label: '=' },
    { value: '_neq', label: '≠' },
    { value: '_gt', label: '>' },
    { value: '_gte', label: '≥' },
    { value: '_lt', label: '<' },
    { value: '_lte', label: '≤' },
  ],
  datetime: [
    { value: '_gte', label: 'after' },
    { value: '_lte', label: 'before' },
    { value: '_is_null', label: 'is empty' },
  ],
  boolean: [{ value: '_eq', label: 'is' }],
  json: [
    { value: '_has_key', label: 'has key' },
    { value: '_contains', label: 'contains' },
  ],
};

/** Operators that take a comma-separated list rather than a single value. */
const LIST_OPERATORS = new Set(['_in', '_not_in']);
/** Operators that take no value at all. */
const NO_VALUE_OPERATORS = new Set(['_is_null']);
/** Operators whose value is a regular expression rather than a literal. */
const REGEX_OPERATORS = new Set(['_regex', '_nregex']);

export interface EntityFilter {
  column: string;
  operator: string;
  value: string;
}

/** The periods a time column can be bucketed into; the server accepts only these. */
export type BucketUnit = 'hour' | 'day' | 'week' | 'month';
export const BUCKET_UNITS: BucketUnit[] = ['hour', 'day', 'week', 'month'];

export interface EntityQueryDraft {
  table: string;
  columns: string[];
  filters: EntityFilter[];
  timeColumn: string;
  /**
   * Buckets `timeColumn` by this period ('' = no bucket): one row per period
   * and group, for a stat or a chart. Stored as the column's `date_unit`
   * expression, so it survives a save and reopen.
   */
  bucket: BucketUnit | '';
  /** False leaves the panel unfiltered by the dashboard's time picker. */
  applyTimeRange: boolean;
  sortColumn: string;
  sortDesc: boolean;
  limit: number;
}

/** The stored shape — a query-engine QueryRequest, minus account and time. */
export interface EntityQuery {
  table: string;
  columns: { name: string; expr?: string; args?: string[] }[];
  where?: Record<string, unknown>;
  /**
   * Filters on the GROUP BY's own output (count, sum, max). Named `having` to
   * land on `QueryRequest.Having`, which the panel query is unmarshalled
   * straight into server-side — so this needed no backend change.
   */
  having?: Record<string, unknown>;
  order_by?: { column: string; order: string }[];
  limit?: number;
}

export function findTable(value: string): EntityTable {
  return brandTable(ENTITY_TABLES.find((t) => t.value === value) || ENTITY_TABLES[0]);
}

export function findColumn(table: EntityTable, name: string): EntityColumn | undefined {
  return table.columns.find((c) => c.name === name);
}

/**
 * Columns a filter row may name. Everything is filterable on the query-engine
 * tables; the traces tables mark only what the span store can filter on — a
 * grouping's aggregates (count, p99) belong in a HAVING the builder has no
 * surface for.
 */
export function filterableColumns(table: EntityTable): EntityColumn[] {
  const anyDeclared = table.columns.some((c) => c.filterable);
  return anyDeclared ? table.columns.filter((c) => c.filterable) : table.columns;
}

export function operatorsFor(table: EntityTable, columnName: string) {
  const column = findColumn(table, columnName);
  const operators = OPERATORS_BY_TYPE[column?.type || 'string'];
  // "is empty" compiles to IS NULL, and a span store's columns are not
  // nullable — every ClickHouse trace column is a plain String, so the filter
  // would return nothing at all rather than the rows with no value. Offering it
  // on traces is offering a filter that silently empties the panel.
  if (table.datasource === 'traces') return operators.filter((o) => o.value !== '_is_null');
  return operators;
}

/** Columns a panel may SELECT or sort by — everything but the filter-only ones. */
export function selectableColumns(table: EntityTable): EntityColumn[] {
  return table.columns.filter((c) => !c.filterOnly);
}

export function operatorTakesValue(operator: string): boolean {
  return !NO_VALUE_OPERATORS.has(operator);
}

export function operatorTakesList(operator: string): boolean {
  return LIST_OPERATORS.has(operator);
}

export function operatorTakesRegex(operator: string): boolean {
  return REGEX_OPERATORS.has(operator);
}

/**
 * A working query for a table, or for a datasource's first table when given
 * one — `defaultDraft('traces')` is how a new traces panel starts.
 */
export function defaultDraft(tableOrDatasource = ENTITY_TABLES[0].value): EntityQueryDraft {
  const forDatasource = tablesFor(tableOrDatasource)[0];
  const table = forDatasource || findTable(tableOrDatasource);
  return {
    table: table.value,
    columns: [...table.defaultColumns],
    filters: [],
    // Some tables carry no filterable timestamp at all — a current-state
    // snapshot, or a grouping whose only date column is a max() the engine
    // cannot put in a WHERE. Those open with the time range OFF rather than
    // with a switch that is on and filtering against nothing. So does a table
    // of standing state: on the dashboard's default hour, "open recommendations"
    // would be the handful raised in that hour.
    timeColumn: table.snapshot?.column || table.timeColumns[0] || '',
    // A table of levels is always read per period; see EntityTable.snapshot.
    bucket: table.snapshot?.unit || '',
    applyTimeRange: table.timeColumns.length > 0 && !table.standing,
    sortColumn: table.defaultSort,
    sortDesc: true,
    limit: 100,
  };
}

/**
 * Compiles the editor's draft into the stored query.
 *
 * The account filter and the time range are deliberately NOT included: the
 * server appends both from the panel's scope and the dashboard's picker, so a
 * saved query stays portable across accounts and time ranges. Only the time
 * COLUMN travels, on the panel target.
 */
export function buildEntityQuery(draft: EntityQueryDraft): EntityQuery {
  const table = findTable(draft.table);
  const columns = draft.columns.filter((name) => findColumn(table, name));
  // A bucketed time column leads the select, as `date_unit` so the engine groups by the period.
  const bucket = draft.bucket && findColumn(table, draft.timeColumn) ? draft.timeColumn : '';
  const query: EntityQuery = {
    table: table.value,
    columns: [
      ...(bucket ? [{ name: bucket, expr: 'date_unit', args: [draft.bucket] }] : []),
      ...columns.filter((name) => name !== bucket).map((name) => ({ name })),
    ],
    // A bucketed query is a series: the most it can carry, so a long range is not cut short.
    limit: bucket ? MAX_ENTITY_LIMIT : draft.limit > 0 ? draft.limit : 100,
  };

  const rows = draft.filters.filter((f) => f.column && f.operator && (operatorTakesValue(f.operator) ? f.value.trim() !== '' : true));
  const clause = (f: EntityFilter) => ({ _binary: { [f.column]: { [f.operator]: coerceFilterValue(table, f) } } });
  // A count(*) cannot be compared in a WHERE — SQL evaluates it after the
  // grouping, and the engine rejects the query rather than guessing. Splitting
  // here is what lets "Requests is greater than 100" mean what it says.
  const where = rows.filter((f) => !findColumn(table, f.column)?.aggregate).map(clause);
  const having = rows.filter((f) => findColumn(table, f.column)?.aggregate).map(clause);
  if (where.length > 0) query.where = { _and: where };
  if (having.length > 0) query.having = { _and: having };

  if (bucket) {
    // Newest period first, so a capped result drops the OLDEST periods, never the
    // latest one a stat reads; the chart puts them back in order.
    query.order_by = [{ column: bucket, order: 'desc' }];
  } else if (draft.sortColumn) {
    query.order_by = [{ column: draft.sortColumn, order: draft.sortDesc ? 'desc' : 'asc' }];
  }
  return query;
}

/** The server's cap on one entity query's rows (dashboard/entity_query.go maxEntityQueryLimit). */
export const MAX_ENTITY_LIMIT = 500;

/**
 * Coerces the typed-in value to what the operator expects. `_in` takes a list,
 * numeric columns take numbers, `_is_null` takes a boolean — the engine
 * compares against the column's real type, so a string "5" would not match an
 * integer column.
 */
export function coerceFilterValue(table: EntityTable, filter: EntityFilter): unknown {
  if (NO_VALUE_OPERATORS.has(filter.operator)) return true;
  const column = findColumn(table, filter.column);
  const raw = filter.value.trim();

  if (LIST_OPERATORS.has(filter.operator)) {
    const parts = raw
      .split(',')
      .map((p) => p.trim())
      .filter(Boolean);
    return column?.type === 'number' ? parts.map(Number) : parts;
  }
  if (column?.type === 'number') {
    const n = Number(raw);
    return Number.isFinite(n) ? n : raw;
  }
  if (column?.type === 'boolean') return raw.toLowerCase() === 'true';
  return raw;
}

/**
 * Substitutes the dashboard's variables into a stored query's filter VALUES.
 *
 * The other datasources get this for free: their query is a string, and
 * `renderTemplate` runs over it before the fetch. An entity panel's query is a
 * JSON object, so `$namespace` in a filter value used to travel to the engine
 * verbatim and match nothing — even though the builder's placeholder offers it.
 *
 * Only values are touched. Column names and operators are not authored by hand
 * and must not be substitutable.
 *
 * Returns the STORED shape rather than `EntityQuery` — it is handed straight to
 * the execute action, whose `query` field is the opaque engine request.
 */
/**
 * A `_binary` column's operator map, or an empty one when the stored query does
 * not hold an object there. Dashboards are stored JSON that predates the current
 * shape and can be hand-edited on import, so a column carrying `null` — or a
 * string, or an array — is reachable, and it must not take the render down.
 */
/** The dropdown a filter value stands for, when the value is that variable and nothing else. */
function pickedVariable(value: unknown, variables: VariableValues): PickedValues | undefined {
  if (typeof value !== 'string') return undefined;
  const name = value.match(/^\$(?:\{(\w+)\}|(\w+))$/);
  const picked = name ? variables[name[1] || name[2]] : undefined;
  return typeof picked === 'object' ? picked : undefined;
}

function asOperators(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  return value as Record<string, unknown>;
}

export function renderEntityQuery(
  stored: unknown,
  render: (value: string, format?: VariableFormat) => string,
  variables: VariableValues = {}
): Record<string, unknown> {
  const query = (stored || {}) as EntityQuery;

  const renderValue = (value: unknown, operator: string): unknown => {
    const format = REGEX_OPERATORS.has(operator) ? 'regex' : 'raw';
    if (typeof value === 'string') return render(value, format);
    // `_in` / `_not_in` carry a list; a number or the boolean `_is_null` takes
    // no template.
    if (Array.isArray(value)) return value.map((v) => (typeof v === 'string' ? render(v, format) : v));
    return value;
  };

  /**
   * A filter whose value is a dropdown takes the shape its picks need, as the
   * engine reads a value here and not query text: All is no filter at all, and
   * several picks on `is` become `is one of`. Empty means drop the filter.
   */
  const renderFilter = (operator: string, value: unknown): [string, unknown][] => {
    const items: unknown[] = Array.isArray(value) ? value : [value];
    const picks = items.map((item) => pickedVariable(item, variables));
    if (!picks.some(Boolean)) return [[operator, renderValue(value, operator)]];
    if (picks.some((p) => p?.all && !p.allValue)) return [];
    const list = items.flatMap((item, i) => {
      const picked = picks[i];
      if (!picked) return [typeof item === 'string' ? render(item, 'raw') : item];
      return picked.all ? [picked.allValue] : picked.values;
    });
    if (REGEX_OPERATORS.has(operator)) {
      return [[operator, picks[0]?.all ? list[0] : list.map((v) => plainRegexValue(String(v))).join('|')]];
    }
    if (LIST_OPERATORS.has(operator)) return [[operator, list]];
    if (list.length === 1) return [[operator, list[0]]];
    if (operator === '_eq') return [['_in', list]];
    if (operator === '_neq') return [['_not_in', list]];
    return [[operator, renderValue(value, operator)]];
  };

  const renderClauses = (clause: Record<string, unknown> | undefined) => {
    const and = (clause as any)?._and;
    if (!Array.isArray(and)) return clause;
    const rendered = and.map((c: any) => ({
      ...c,
      _binary: Object.fromEntries(
        Object.entries((c?._binary || {}) as Record<string, unknown>).flatMap(([column, operators]) => {
          // Guarded one level deeper than the container: a stored query with
          // `_binary: { column: null }` would otherwise throw out of
          // Object.entries and take the whole dashboard's render with it.
          const filters = Object.entries(asOperators(operators));
          const kept = filters.flatMap(([operator, value]) => renderFilter(operator, value));
          return filters.length > 0 && kept.length === 0 ? [] : [[column, Object.fromEntries(kept)]];
        })
      ),
    }));
    const kept = rendered.filter((c: any, i: number) => Object.keys(c._binary).length > 0 || Object.keys(and[i]?._binary || {}).length === 0);
    if (kept.length > 0 || and.length === 0) return { ...clause, _and: kept };
    // Every filter was a dropdown left on All, and an empty `_and` is not a query shape the engine documents.
    const { _and: _dropped, ...rest } = clause as Record<string, unknown>;
    return Object.keys(rest).length > 0 ? rest : undefined;
  };

  return {
    ...query,
    ...(query.where ? { where: renderClauses(query.where) as Record<string, unknown> } : {}),
    ...(query.having ? { having: renderClauses(query.having) as Record<string, unknown> } : {}),
  };
}

/**
 * Reads a stored query back into the editor's draft, so reopening a panel shows
 * the filters that were saved rather than an empty builder.
 *
 * `timeColumn` is the target's stored time column, which travels beside the
 * query rather than in it. Given — even empty — it decides the time-range
 * switch: on exactly when a column was stored. Left out, the table's default
 * stands, which is all a caller reading the query's shape needs.
 */
export function draftFromQuery(stored: unknown, timeColumn?: string): EntityQueryDraft {
  const query = (stored || {}) as EntityQuery;
  const table = findTable(query.table || ENTITY_TABLES[0].value);
  const base = defaultDraft(table.value);
  if (!query.table) return base;

  const columns = (query.columns || []).map((c) => c.name).filter((name) => findColumn(table, name));
  const bucketed = (query.columns || []).find((c) => c.expr === 'date_unit' && findColumn(table, c.name));
  const unit = bucketed?.args?.[0];
  // Both halves, since an aggregate filter was stored under `having`. They come
  // back in where-then-having order rather than the order they were authored in
  // — the stored form does not keep it.
  const clauses = [...((query.where as any)?._and || []), ...((query.having as any)?._and || [])] as {
    _binary?: Record<string, Record<string, unknown>>;
  }[];
  const filters: EntityFilter[] = [];
  for (const clause of clauses) {
    for (const [column, byOperator] of Object.entries(clause._binary || {})) {
      for (const [operator, value] of Object.entries(byOperator)) {
        filters.push({ column, operator, value: Array.isArray(value) ? value.join(', ') : String(value) });
      }
    }
  }

  return {
    ...base,
    // The stored column as it is, so an edit elsewhere in the builder writes back what was there.
    ...(timeColumn === undefined ? {} : { applyTimeRange: timeColumn !== '', timeColumn: timeColumn || base.timeColumn }),
    // The bucket names its own column, whatever the panel's time range uses.
    ...(bucketed && BUCKET_UNITS.includes(unit as BucketUnit) ? { bucket: unit as BucketUnit, timeColumn: bucketed.name } : {}),
    table: table.value,
    columns: columns.length > 0 ? columns : base.columns,
    filters,
    sortColumn: (!bucketed && query.order_by?.[0]?.column) || base.sortColumn,
    sortDesc: (query.order_by?.[0]?.order || 'desc') === 'desc',
    limit: query.limit || base.limit,
  };
}
