import { queryGraphQL, gqlStringify, unwrapGraphQL } from '@lib/HttpService';
import { isAccessDenied } from '@lib/accessDenied';
import { eventLabelsClause, eventSearchClause } from '@lib/eventSearch';
import { activeInRangeClause } from '@lib/eventRange';

import { getStartOfDay, getEndOfDay, getStartOfMonth, getEndOfMonth, getYesterday, formatDateTime } from '@lib/datetime';
import { getBudgetExpectedMonthlyExpense } from '@lib/budget';
import { parseHttpResponseBodyMessage, safeJSONParse, ALERT_STATUS_OPTIONS, deriveGroupAlertStatus } from 'src/utils/common';
import getMockData from '@api1/mock';
import apiSpendWindows, { primarySpendWindow } from '@api1/spend-windows';
import observability from '@api1/observability';
import recommendationApi from '@api1/recommendation';
import { optimizeSummaryTotals } from '@api1/recommendation/optimizeSummaryTotals';
import { getClusterData } from '@context/DataContext';

// Range step for a PromQL window when the caller has no opinion — the same table
// the relay-server applies on the agent path, so a chart is as dense on a
// Prometheus connected without an agent as it is behind one.
function promqlDefaultStepSeconds(startMs: number, endMs: number) {
  const seconds = Math.max(1, (endMs - startMs) / 1000);
  let resolution: number;
  if (seconds <= 3600) resolution = 250;
  else if (seconds <= 86400) resolution = Math.ceil(seconds / 60);
  else if (seconds <= 7 * 86400) resolution = Math.ceil(seconds / 300);
  else resolution = 3000;
  return Math.max(1, Math.round(seconds / resolution));
}

// '1d' | '1w' | '30d' — the bucket sizes getClusterMetrices2 charts by.
function promStepToSeconds(step: string) {
  const match = /^(\d+)([smhdw])$/.exec(step);
  if (!match) return undefined;
  const unit: Record<string, number> = { s: 1, m: 60, h: 3600, d: 86400, w: 7 * 86400 };
  return parseInt(match[1], 10) * unit[match[2]];
}

// `parseFloat(v) || null` collapses a valid 0 reading to null; a metric value of
// 0 is real data, so only missing or non-numeric values map to null.
function parseMetric(value: string | null | undefined): number | null {
  if (value == null) return null;
  const parsed = parseFloat(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function parseInsightJsonFields(rows: any[]) {
  if (!rows) return rows;
  return rows.map((row: any) => ({
    ...row,
    applications: typeof row.applications === 'string' ? JSON.parse(row.applications) : row.applications,
    rule: typeof row.rule === 'string' ? JSON.parse(row.rule) : row.rule,
  }));
}

// Splits a comma list of Nubi ranks ("P0,P1", the urgent band) into trimmed, non-empty values.
const splitRanks = (value: unknown): string[] =>
  String(value)
    .split(',')
    .map((v) => v.trim())
    .filter(Boolean);

export const LIST_k8_CLUSTER_DATA = `
query listK8ClusterData {
  k8s_cluster_groupings: k8s_cluster_groupings_v2 {
    rows{
      account_id
      node_count
      node_cpu_capacity
      node_cpu_allocatable
      node_memory_capacity
      node_memory_allocatable
      node_spot_count
      workload_type_counts
      pod_status_counts
    }
  }

  cloud_accounts: accounts_list(where:{cloud_provider:{_eq:"K8s"}, status:{_eq:"active"}}){
    rows {
      id
      account_name
      agents
    }
  }
}`;

export const LIST_k8_CLUSTER_YEARLY_SAVING = `
query listK8ClusterYearlySaving($accountId1: String){
  recommendation_aggregate: recommendation_groupings_v2(where: {account_id: {_eq: $accountId1}, status:{_in:["Open", "Assigned"]}}){
    rows{
      count
      sum_estimated_savings
    }
  }
}`;
export const GET_k8_CLUSTER_GROUPINGS = `
query get_k8_cluster_groupings($accountId1: String) {
  k8s_cluster_groupings: k8s_cluster_groupings_v2(where:{account_id:{_eq: $accountId1}}){
    rows{
      account_id
      node_count
      node_cpu_capacity
      node_cpu_allocatable
      node_memory_capacity
      node_memory_allocatable
      node_spot_count
      pod_status_counts
      workload_type_counts
    }
  }
}`;

export const GET_k8_EVENT_GROUPINGS = `
query get_k8_event_groupings($accountId1: String, $todayStartDate: Datetime) {
  events: event_groupings_v2(group_by: ["tenant_id", "account_id", "aggregation_key"], where: {account_id: {_eq: $accountId1}, created_at:{_gte: $todayStartDate}}) {
    rows{
      aggregation_key
      event_count
    }
  }
}`;

export const K8S_CLUSTER_DATA_TREND = `
query listK8ClusterTrend($accountId:String!,$startDate:Datetime,$endDate:Datetime, $dateUnit:String!){ 
  cloudaccount_k8s_aggregate: k8s_metrics_groupings_v2(where:{account_id:{_eq:$accountId}, timestamp:{_between:{_gte:$startDate, _lte:$endDate}}}, column_transformations: [{name: "timestamp", expr: "date_unit", args:[$dateUnit]}]){
    rows{
      tenant_id
      account_id
      timestamp
      total_cpu_allocatable: avg_cpu_request
      avg_cpu_used_node: avg_cpu_used
      avg_memory_used_node:avg_memory_used
      total_memory_allocatable: avg_memory_request
      cost
    }
  }
}`;

export const K8S_CLUSTER_COST_GROUPINGS = `
query listK8ClusterTrend($accountId:String!,$startDate:Datetime!,$endDate:Datetime!, $dateUnit:String!){
  spend_groupings: spend_groupings_v2(where: {exclude_aggregate:{_eq: true}, account_id: {_eq: $accountId}, spend_date: {_between: {_gte: $startDate, _lt: $endDate}}}, order_by: [{column: "spend_date", order: asc}], column_transformations:[{name: "spend_date", expr: "date_unit", args: [$dateUnit]}]){
    rows{
      tenant_id
      account_id
      spend_date
      spend_amount  
    }
  }
}
`;

export const LIST_k8_ISSUES_NAME = `
query list_k8_issues_name($limit:Int, $offset:Int) {
  events: events_list(where: __WHERE__, order_by: [{column:"starts_at",  order:desc}], limit: $limit, offset: $offset) {
    rows{
      title
      subject_name
      id
      resource_id
      starts_at  
    }
  }
}`;

export const LIST_k8_POD_EXCEPTION = `
query list_k8_pod_exceptions($limit:Int,$aggregationKey: [String!], $startDate: Datetime, $endDate: Datetime) {
  events: events_list(order_by: [{column: "starts_at", order: desc}],
     where: {_and:[__WHERE__,
      {starts_at: {_gte: $startDate, _lte: $endDate}},
      {aggregation_key: {_in: $aggregationKey}}
    ]},
      limit:$limit) {
    rows {
      cloud_account_id: account_id
      subject_type
      subject_name
      subject_namespace
      starts_at
      id
      cluster
      title
      finding_type
      evidences
    }
  }
}`;

export const LIST_k8_NODE_EXCEPTION = `
query list_k8_node_exceptions($limit:Int,$subjectType: [String!], $startDate: Datetime, $endDate: Datetime) {
  events: events_list(order_by: [{column: "starts_at", order: desc}],
     where: {_and:[__WHERE__,
      {starts_at: {_gte: $startDate, _lte: $endDate}},
      {subject_type: {_in: $subjectType}}
    ]},
    limit:$limit) {
    rows {
      cloud_account_id: account_id
      subject_type
      subject_name
      subject_namespace
      cluster
      starts_at
      title
      id
      finding_type
      evidences
    }
  }
}`;

export const LIST_k8_NODES = `
query k8s_nodes_list($limit:Int, $offset:Int) {
  k8s_nodes: k8s_nodes_v2(where: __WHERE__, limit: $limit, offset: $offset, order_by: [{column: "node_creation_time", order: desc}]){
    rows {
      name
      is_active
      node_creation_time
      updated_at
      conditions
      node_type
      node_flavor
      node_region
      node_zone
      memory_capacity
      cpu_capacity
      memory_allocatable
      cpu_allocatable
      memory_limits
      cpu_limits
      cloud_resource_id
      external_ip
      internal_ip
      labels
      taints
      cost
      meta
      pod_count
    }
  }
  k8s_nodes_aggregate: k8s_nodes_groupings_v2(where: __WHERE__) {
    rows {
      count
    }
  }
}`;

export const GET_K8S_RESOURCE_COST = `
query get_k8s_resource_cost {
  cloud_resource_details_v2(where: __WHERE__, limit: 1){
    rows {
      resource_cost
    }
  }
}`;

export const LIST_k8_NAMESPACES = `
query k8s_namespace_list($limit: Int, $offset: Int) {
  k8s_namespaces_aggregate: k8s_namespace_groupings_v2(where: {_and: [__WHERE__]}) {
    rows {
      count
    }
  }
  k8s_namespaces: k8s_namespaces_v2(where: __WHERE__, order_by: [{column: "pod_count", order: desc}], limit: $limit, offset: $offset) {
    rows{
      name
      workload_count
      pod_count
      creation_time
    }
  }
}
`;

export const LIST_k8_WORKLOADS = `
query k8s_workloads_list($limit:Int, $offset:Int) {
  k8s_workloads_aggregate: k8s_workload_groupings_v2(where: {_and:[__WHERE__]}){
    rows{
      count
    }
  }
  k8s_workloads:k8s_workloads_v2(where: __WHERE__,  limit:$limit, offset:$offset, order_by: __ORDER_BY__){
    rows{
      namespace
      name
      kind
      is_active
      creation_time
      total_pods
      ready_pods
      cloud_resource_id: resource_id
      cloud_account_id: account_id
      tenant_id
      meta
    }
  }
}
`;

export const LIST_k8_PODS = `
query k8s_pods_list($limit:Int, $offset:Int) {
  k8s_pods_aggregate: k8s_pod_groupings_v2(where: {_and:[__WHERE__]}){
    rows{
      count
    }
  }
  k8s_pods: k8s_pods_v2(where: __WHERE__,  limit:$limit, offset:$offset, order_by: [{column: "creation_time", order: desc}]){
    rows{
      id: resource_id
      namespace
      name
      status
      container_status
      is_active
      node_name
      workload_name
      workload_type
      timestamp: creation_time
      restart_count
    }
  }
}`;

export const LIST_k8_WORKLOAD_NAMESPACES = `
query k8s_workload_namespace_list($accountId: String!) {
  k8s_namespaces: k8s_namespaces_v2(where: {account_id: {_eq: $accountId}, is_active: {_eq: true}}, order_by: [{column: "name", order: asc}]){
    rows{
      namespace_name: name
    }
  }
}`;

export const LIST_NAMESPACES = `
query ListNamespaces($limit: Int) {
  k8s_namespaces_v2(where: __WHERE__, order_by: [{column: "name", order: asc}], limit: $limit){
    rows{
      namespace_name: name
      account_id
    }
  }
}`;

export const LIST_k8_POD_GROUPING = `
query k8s_pod_groupings($limit:Int) {
  k8s_pod_groupings: k8s_metrics_groupings_v2(where:__WHERE__, limit:$limit){
    rows{
      account_id
      tenant_id
      timestamp
      pod_cost: cost
      avg_cpu_used
      avg_cpu_request
      avg_memory_used
      avg_memory_request
    }
  }
}`;

export const RESOLVE_EVENT_RECORD = `
query ResolveEventRecord($id:String!) {
  events: events_list(where: {id: {_eq:$id}}) {
    rows {
      evidences
      id
      subject_name
      starts_at
      ends_at
      created_at
      subject_namespace
      cluster
      subject_node
      subject_owner
      subject_owner_kind
      subject_type
      title
      priority
      description
      aggregation_key
      service_key
      cloud_resource_id: resource_id
      cloud_account_id: account_id
      status
      fingerprint
      source
      labels
      urgency
      nb_status
      snoozed_until
      computed_priority
      computed_score
      score_factors
      score_confidence
      incident_leader_id
      incident_member_count
    }
  }
}
`;

// Lifecycle fields only — for showing another event's state without loading its evidences.
export const EVENT_UPDATE_STATUS = `
mutation EventUpdateStatus($event_id: String!, $status: String!, $reason_code: String!, $reason_text: String, $evidence_url: String) {
  event_update_status(event_id: $event_id, status: $status, reason_code: $reason_code, reason_text: $reason_text, evidence_url: $evidence_url) {
    success
    prev_status
    new_status
  }
}
`;
export const EVENT_GET_STATUS_CHANGE = `
mutation EventGetStatusChange($event_ids: [String!]!) {
  event_get_status_change(event_ids: $event_ids) {
    event_id
    changed_by_name
    status
    changed_at
    reason_code
    reason_text
    evidence_url
  }
}
`;
export const EVENT_SIMILAR_AND_INSIGHTS = `
query eventsSimilarAndInsightData($id:String!,$account_id: String!,$aggregation_key: String!, $service_key: String!, $sdate_1_days:Datetime!,$sdate_7_days:Datetime!,$endDate: Datetime!) {
  similar_issue_in_7_days: event_groupings_v2(where: {account_id: {_eq: $account_id}, starts_at: {_gte: $sdate_7_days, _lte: $endDate}, aggregation_key: {_eq: $aggregation_key}, id: {_neq:$id}}) {
    rows {
      event_count
    }
  }
  similar_issue_on_same_service_in_7days: event_groupings_v2(where: {account_id: {_eq: $account_id}, service_key: {_eq: $service_key}, aggregation_key: {_eq: $aggregation_key}, id: {_neq: $id}, starts_at: {_gte: $sdate_7_days, _lte: $endDate}}) {
    rows {
      event_count
    }
  }
  similar_issue_on_same_service_in_1days: event_groupings_v2(where: {account_id: {_eq: $account_id}, service_key: {_eq: $service_key}, aggregation_key: {_eq: $aggregation_key}, id: {_neq: $id}, starts_at: {_gte: $sdate_1_days, _lte: $endDate}}) {
    rows {
      event_count
    }
  }
  corelatedDeployment: event_groupings_v2(where: {account_id: {_eq: $account_id}, service_key: {_eq: $service_key}, aggregation_key: {_eq: "ConfigurationChange/KubernetesResource/Change"}, starts_at: {_gte: $sdate_1_days, _lte: $endDate}}) {
    rows {
      event_count
    }
  }
}`;

export const K8S_POD_WORKLOAD_TYPE = `
query ListK8PodWorkloadType {
  k8s_pods: k8s_pod_groupings_v2(where:__WHERE__){
    rows{
   		workload_type   
    }
  }
}
`;

export const LIST_K8S_WORKLOAD_NAMES = `
query ListK8sWorkloadNames {
  k8s_workloads: k8s_workload_groupings_v2(where:__WHERE__){
    rows{
      name
    }
  }
}
`;

export const K8S_WORKLOAD_WORKLOAD_TYPE = `
query ListK8WorkloadWorkloadType {
  k8s_workloads: k8s_workload_groupings_v2(where:__WHERE__){
    rows{
 		  workload_type:kind
    }
  }
}
`;

export const K8S_POD_DETAILS = `
query getPodDetails {
  cloud_resourses: cloud_resource_v2(where: __WHERE__, limit: 1) {
    rows {
      id
      meta
      last_seen
      is_active
      first_seen
      tags
      account
      name
      created_at
      service_name
      account_name
    }
  }
}
`;

export const K8S_EVENT_SUBJECT_RESOURCES = `
query getEventSubjectResources {
  cloud_resourses: cloud_resource_v2(where: __WHERE__, limit: 5) {
    rows {
      id
      name
      type
    }
  }
}
`;

export const K8S_METRICS_GROUPINGS = `
query MetricsGroupings($limit:Int!, $dateUnit: String!) {
  cloud_resource_metrics_groupings: metric_groupings_v2(where:__WHERE__, column_transformations: [{name: "timestamp", expr: "date_unit", args:[$dateUnit]}], limit: $limit){
    rows{
      tenant_id
      account_id
      timestamp
      metric
      avg_value
    }
  }
}
`;

// Each column is a separate metric the backend reads from cloud_resource_metrics
// (one row per metric per timestamp), so requesting fewer reads proportionally fewer rows.
const K8S_METRIC_COLUMNS = [
  'cost',
  'avg_efficiency',
  'max_efficiency',
  'avg_cpu_used',
  'max_cpu_used',
  'avg_memory_used',
  'max_memory_used',
  'avg_cpu_request',
  'max_cpu_request',
  'avg_memory_request',
  'max_memory_request',
  'avg_cpu_efficiency',
  'max_cpu_efficiency',
  'avg_ram_efficiency',
  'max_ram_efficiency',
  'sum_ingress',
  'sum_egress',
];

export const K8S_POD_GROUPINGS = `
query PodGroupings($limit:Int!, $dateUnit: String!) {
  k8s_pod_groupings: k8s_metrics_groupings_v2(where:__WHERE__, limit:$limit, column_transformations: [{name: "timestamp", expr: "date_unit", args:[$dateUnit]}]){
    rows {
      tenant_id
      __METRIC_COLUMNS__
      __ADDITIONAL_COLUMNS__
    }
  }
}
`;

export const GET_K8s_INSIGHTS = `
query GetK8sInsights {
  insights_list(where:__WHERE__) {
    rows {
      id
      title
      type
      unique_id
      resource_id
      status
      source
      account_id
    }
  }
}
`;

export const SINGLE_CONFIG_AUTO_PILOT = `
mutation singleConfigAuotPilot($data: autooptimize_create!) {
  autopilot_insert_one: autooptimize_create(arg1: $data) {
    id
  }
}
`;

export const AGENT_HEALTH = `
query GetAgentHealth {
  agent: agents_list_health( where:__WHERE__) {
    rows {
      cloud_account_id
      type
      version
      status_message
      status
      last_connected_at
      k8s_version
      k8s_provider
      connection_status
    }
  }
}`;

const RELAY_FORWARD_REQUEST = `
mutation RelayForwardRequest($body: jsonb!, $no_sinks: Boolean, $cache: Boolean, $track_history: Boolean) {
  relay_forward_request(body: $body, no_sinks: $no_sinks, cache: $cache, track_history: $track_history) {
    data
  }
}`;

const TRIGGER_CLOUD_ACCOUNT_SYNC = `
mutation TriggerCloudAccountSync($account_id: String!) {
  accounts_sync(account_id: $account_id) {
    success
    message
  }
}`;

export const REPLICA_RIGHT_SIZING_SINGLE_WORKLOAD = `
query getMetricFromML($account:String!,$deployment:String!,$namespace:String!) {
  get_metrics_from_ml: ml_get_metrics(account: $account, deployment: $deployment, namespace: $namespace) {
    data
  }
}`;

export const GET_CURRENT_REPLICA_BY_IDS = `
query GetCurrentReplicaByResourceIds {
  cloud_resourses: cloud_resource_v2(where: __WHERE__) {
    rows {
      meta
      id
      name
    }
  }
}
`;

export const GET_KNOWLEDGE_BASE = `
query GetKnowledgeBase($rulename: String!) {
  knowledge_base_v2(where: {rule_name: {_eq: $rulename}}) {
    rows {
      impact
      diagnosis
      description
      mitigation
      rule_name
    }
  }
}
`;

export const GET_NAMESPACES = `
query GetK8sNamespaces {
  k8s_namespaces: k8s_namespaces_v2(where: {is_active: {_eq: true}}, order_by: [{column: "name", order: asc}]) {
    rows {
      namespace_name: name
      cloud_account_id: account_id    
    }
  }
}
`;

export const LIST_ALL_WORKLOADS = `
query ListAllWorkloads {
  k8s_workloads: k8s_workloads_v2(where: __WHERE__, order_by: [{column: "name", order: asc}], limit: 500){
    rows{
      namespace
      name
      kind
      is_active
      creation_time
      cloud_resource_id: resource_id    
    }
  }
}
`;

export const GET_CLUSTER_EVENTS = `
query getClusterEvents($accountId1: String!, $todayEnd: Datetime, $yesterdayStart: Datetime, $yesterdayEnd: Datetime) {
  pod_event_count_today: event_groupings_v2(where: {account_id: {_eq: $accountId1}, subject_type: {_eq: "pod"}, created_at: {_lte: $todayEnd, _gt: $yesterdayEnd}}) {
    rows {
      event_count
    }
  }
  pod_event_count_yesterday: event_groupings_v2(where: {account_id: {_eq: $accountId1}, subject_type: {_eq: "pod"}, created_at: {_lte: $yesterdayEnd, _gt: $yesterdayStart}}) {
    rows {
      event_count
    }
  }
  node_event_count_today: event_groupings_v2(where: {account_id: {_eq: $accountId1}, subject_type: {_eq: "node"}, created_at: {_lte: $todayEnd, _gt: $yesterdayEnd}}) {
    rows {
      event_count
    }
  }
  node_event_count_yesterday: event_groupings_v2(where: {account_id: {_eq: $accountId1}, subject_type: {_eq: "node"}, created_at: {_lte: $yesterdayEnd, _gt: $yesterdayStart}}) {
    rows {
      event_count
    }
  }
}
`;

export const GENEREATE_AI_RECOMMENDATION = `
query GenerateAIRecommendation($eventId: String!, $accountId: String!, $recommendationType: String!, $regenerate: Boolean) {
  generate_ai_recommendation: ai_get_recommendation(account_id: $accountId, event_id: $eventId, recommendation_type: $recommendationType, regenerate: $regenerate) {
    data
  }
}
`;

export const AI_REMEDIATION_GENERATE = `
query AiRemediationGenerate($accountId: String!, $eventId: String, $context: String!, $availableArtifacts: [String!], $alertRule: jsonb) {
  ai_remediation_generate(account_id: $accountId, event_id: $eventId, context: $context, available_artifacts: $availableArtifacts, alert_rule: $alertRule) {
    data
  }
}
`;

export const AI_REMEDIATION_GET = `
query AiRemediationGet($accountId: String!, $eventId: String) {
  ai_remediation_get(account_id: $accountId, event_id: $eventId) {
    data
  }
}
`;

// Learned alert playbooks (#44035): an account's list, one playbook (by an event of its alert or by its key), and a
// person's change to one finding, data-guide note or check.
export const AI_LIST_ALERT_PLAYBOOKS = `
query AiListAlertPlaybooks($accountId: String!) {
  ai_list_alert_playbooks(account_id: $accountId) {
    data
  }
}
`;

export const AI_GET_ALERT_PLAYBOOK = `
query AiGetAlertPlaybook($accountId: String!, $eventId: String, $key: String) {
  ai_get_alert_playbook(account_id: $accountId, event_id: $eventId, key: $key) {
    data
  }
}
`;

export const AI_UPDATE_ALERT_PLAYBOOK_ITEM = `
mutation AiUpdateAlertPlaybookItem($accountId: String!, $eventId: String, $key: String, $part: String, $itemId: String!, $op: String!, $text: String, $verify: String, $reason: String, $version: Int!) {
  ai_update_alert_playbook_item(account_id: $accountId, event_id: $eventId, key: $key, part: $part, item_id: $itemId, op: $op, text: $text, verify: $verify, reason: $reason, version: $version) {
    data
  }
}
`;

// Asks the assistant for a plan in the background (remediation loop, #40734): `plan` when there is none,
// `recheck` when the plan is out of date, `replan` with the person's reasons and note. Queued; returns at once.
export const AI_GENERATE_REMEDIATION_PLAN = `
mutation AiGenerateRemediationPlan($accountId: String!, $eventId: String!, $mode: String!, $reasons: [String!], $note: String) {
  ai_generate_remediation_plan(account_id: $accountId, event_id: $eventId, mode: $mode, reasons: $reasons, note: $note) {
    data
  }
}
`;

// A person confirms the remediation loop's "Likely fixed" verdict of a run and resolves the event (#40734).
export const EVENTS_APPLY_REMEDIATION_RESOLVE = `
mutation EventsApplyRemediationResolve($accountId: String!, $eventId: String!, $runId: String!) {
  events_apply_remediation_resolve(account_id: $accountId, event_id: $eventId, run_id: $runId) {
    events {
      event_id
      prev_status
      new_status
    }
  }
}
`;

export const AI_REMEDIATION_EXECUTE = `
mutation AiRemediationExecute($accountId: String!, $eventId: String, $command: String!, $configName: String, $slot: String, $executeCommand: String, $action: String, $acknowledgeUnknown: Boolean, $planVersion: String, $reason: String) {
  ai_remediation_execute(account_id: $accountId, event_id: $eventId, command: $command, config_name: $configName, slot: $slot, execute_command: $executeCommand, action: $action, acknowledge_unknown: $acknowledgeUnknown, plan_version: $planVersion, reason: $reason) {
    data
  }
}
`;

export const NB_LATEST_VERSIONS = `
query NBVersions{
  nudgebee_list_versions{
      agent_version_latest
  }
}
`;

export const ISSUE_EVENT_COUNT = `
query IssueEventCount {
  event_groupings_v2(where: __WHERE__, column_transformations: {expr: "distinct", name: "subject_type"}) {
    rows {
      __COLS__
    }
  }
}
`;

export const priorityFilter = [
  { value: 'HIGH', label: 'High' },
  { value: 'MEDIUM', label: 'Medium' },
  { value: 'DEBUG', label: 'Debug' },
  { value: 'LOW', label: 'Low' },
  { value: 'INFO', label: 'Info' },
];

export const statusFilter = ALERT_STATUS_OPTIONS.map(({ value, label }) => ({ value, label }));

export const GET_RESOURCE_ATTRIBUTES = `
query GetResourceAttributes {
  cloud_resource_attributes: cloud_resource_attributes_v2(where: __WHERE__) {
    rows {
      id
      name
      value
    }
  }
}`;

export const UPSERT_RESOURCE_ATTRIBUTES = `
mutation UpsertResourceAttributes($objects: [cloud_resource_attribute_item!]!) {
  cloud_resource_attributes_upsert(objects: $objects) {
    affected_rows
  }
}`;

function buildEventFilterParams(query: any) {
  const filterParams: any = {};
  const and: any[] = [];
  query = Object.fromEntries(Object.entries(query).filter(([_key, value]) => value !== '__ALL__'));
  if (query?.account_id) {
    if (Array.isArray(query['account_id'])) {
      filterParams['account_id'] = { _in: query['account_id'] };
    } else {
      filterParams['account_id'] = { _eq: query['account_id'] };
    }
  }
  if (query?.subject_namespace) {
    if (Array.isArray(query['subject_namespace'])) {
      filterParams['subject_namespace'] = { _in: query['subject_namespace'] };
    } else {
      filterParams['subject_namespace'] = { _eq: query['subject_namespace'] };
    }
  }
  if (query?.subject_type) {
    if (Array.isArray(query['subject_type'])) {
      filterParams['subject_type'] = { _in: query['subject_type'] };
    } else {
      filterParams['subject_type'] = { _eq: query['subject_type'] };
    }
  }
  const exactSubjectNameSearch = query?.exact_subject_name_search || false;
  if (query?.subject_name && !exactSubjectNameSearch) {
    if (Array.isArray(query['subject_name'])) {
      const subjectNames: any[] = [];
      for (const subjectName of query['subject_name']) {
        if (subjectName) {
          subjectNames.push({ subject_name: { _ilike: `${subjectName}%` } });
        }
      }
      and.push({ _or: subjectNames });
    } else {
      filterParams['subject_name'] = { _like: query['subject_name'] + '%' };
    }
  } else if (query?.subject_name && exactSubjectNameSearch) {
    if (Array.isArray(query['subject_name'])) {
      const subjectNames: any[] = [];
      for (const subjectName of query['subject_name']) {
        if (subjectName) {
          subjectNames.push({ subject_name: { _eq: `${subjectName}` } });
        }
      }
      and.push({ _or: subjectNames });
    } else {
      filterParams['subject_name'] = { _eq: query['subject_name'] };
    }
  }
  if (query?.cluster) {
    if (Array.isArray(query['cluster'])) {
      filterParams['cluster'] = { _in: query['cluster'] };
    } else {
      filterParams['cluster'] = { _eq: query['cluster'] };
    }
  }
  if (query?.title) {
    if (Array.isArray(query['title'])) {
      filterParams['title'] = { _in: query['title'] };
    } else {
      filterParams['title'] = { _eq: query['title'] };
    }
  }
  if (query?.finding_type) {
    if (Array.isArray(query['finding_type'])) {
      filterParams['finding_type'] = { _in: query['finding_type'] };
    } else {
      filterParams['finding_type'] = { _eq: query['finding_type'] };
    }
  }
  if (query?.finding_id) {
    if (Array.isArray(query['finding_id'])) {
      filterParams['finding_id'] = { _in: query['finding_id'] };
    } else {
      filterParams['finding_id'] = { _eq: query['finding_id'] };
    }
  }
  if (query?.aggregation_key) {
    if (Array.isArray(query['aggregation_key'])) {
      filterParams['aggregation_key'] = { _in: query['aggregation_key'] };
    } else {
      filterParams['aggregation_key'] = { _eq: query['aggregation_key'] };
    }
  }
  if (query?.incident_leader_id) {
    filterParams['incident_leader_id'] = { _eq: query['incident_leader_id'] };
  }
  // Fold incident children out of the list: only leaders and ungrouped events
  // remain, each group represented by its leader row (#34655).
  if (query?.hide_incident_children) {
    filterParams['incident_leader_id'] = { _is_null: true };
  }
  if (Array.isArray(query?.aggregation_key_nin) && query['aggregation_key_nin'].length) {
    filterParams['aggregation_key'] = { ...(filterParams['aggregation_key'] || {}), _not_in: query['aggregation_key_nin'] };
  }
  if (query['fingerprint'] && Array.isArray(query['fingerprint'])) {
    filterParams['fingerprint'] = { _in: query['fingerprint'] };
  } else if (query['fingerprint']) {
    filterParams['fingerprint'] = { _eq: query['fingerprint'] };
  }
  if (query?.priority) {
    if (Array.isArray(query['priority'])) {
      filterParams['priority'] = { _in: query['priority'] };
    } else {
      filterParams['priority'] = { _eq: query['priority'] };
    }
  }
  // Nubi's rank, filtered independently of the source severity above so the
  // briefing's "HIGH → P3" style drill-downs can constrain both at once.
  if (query?.computed_priority) {
    if (Array.isArray(query['computed_priority'])) {
      filterParams['computed_priority'] = { _in: query['computed_priority'] };
    } else if (String(query['computed_priority']).includes(',')) {
      // "P0,P1" is the urgent band the Troubleshoot analytics drill-down opens.
      filterParams['computed_priority'] = { _in: splitRanks(query['computed_priority']) };
    } else {
      filterParams['computed_priority'] = { _eq: query['computed_priority'] };
    }
  }
  if (query?.status) {
    if (Array.isArray(query['status'])) {
      filterParams['status'] = { _in: query['status'] };
    } else {
      filterParams['status'] = { _eq: query['status'] };
    }
  }
  if (query?.resource_id) {
    if (Array.isArray(query['resource_id'])) {
      filterParams['resource_id'] = { _in: query['resource_id'] };
    } else {
      filterParams['resource_id'] = { _eq: query['resource_id'] };
    }
  }
  if (query?.searchByLabel) {
    filterParams['labels'] = { _contains: query.searchByLabel };
  }
  const labelsClause = eventLabelsClause(query?.labelFilter);
  if (labelsClause) {
    and.push(labelsClause);
  }
  const searchClause = eventSearchClause(query?.messageSearch);
  if (searchClause) {
    // Use `and` so we don't clobber an existing exact-match `title` filter
    // set by a drilldown defaultQuery.
    and.push(searchClause);
  }
  if (query?.resource_ids) {
    filterParams['resource_id'] = { _in: query.resource_ids };
  }
  if (query?.source) {
    if (Array.isArray(query.source)) {
      filterParams['source'] = { _in: query.source };
    } else {
      filterParams['source'] = { _eq: query.source };
    }
  }
  if (query?.nb_status) {
    if (Array.isArray(query['nb_status'])) {
      filterParams['nb_status'] = { _in: query['nb_status'] };
    } else {
      filterParams['nb_status'] = { _eq: query['nb_status'] };
    }
  }
  if (Array.isArray(query?.eventIds)) {
    filterParams['id'] = { _in: query.eventIds };
  }
  if (query?.is_new_issue !== undefined) {
    filterParams['is_new_issue'] = { _eq: query.is_new_issue };
  }

  const endDate = query.end_date || query.endDate || getEndOfMonth(new Date());
  const startDate = query.start_date || query.startDate || getStartOfMonth(new Date());

  if (query.active_in_range) {
    // Also alerts that started before the range and are still firing (activeInRangeClause).
    and.push(activeInRangeClause(startDate, endDate));
  } else {
    and.push({ created_at: { _gte: startDate.toISOString() } });
    and.push({ created_at: { _lte: endDate.toISOString() } });
  }
  filterParams['_and'] = and;
  if (query.timeFilter === false) {
    delete filterParams['_and'];
  }

  return filterParams;
}

function filterDemoPods(pods: any[], query: any): any[] {
  return pods.filter((pod: any) => {
    const ns = query.namespaceName || query.namespace_name || query.namespace;
    if (ns && pod.namespace !== ns) return false;
    const wl = query.workloadName || query.workload_name;
    if (wl && pod.workload_name !== wl) return false;
    const wt = query.workloadType || query.workload_type;
    if (wt && pod.workload_type !== wt) return false;
    if (query.status && pod.status !== query.status) return false;
    const isActive = query.isActive === true || query.isActive === 'true';
    const isInactive = query.isActive === false || query.isActive === 'false';
    if (isActive && !pod.is_active) return false;
    if (isInactive && pod.is_active) return false;
    const name = query.podName || query.pod_name || query.name;
    if (name && !pod.name?.toLowerCase().includes(name.toLowerCase())) return false;
    return true;
  });
}

function filterDemoWorkloads(workloads: any[], query: any): any[] {
  return workloads.filter((wl: any) => {
    const ns = query.namespaceName || query.namespace_name || query.namespace;
    if (ns && wl.namespace !== ns) return false;
    const name = query.workloadName || query.workload_name;
    if (name && !wl.name?.toLowerCase().includes(name.toLowerCase())) return false;
    const kind = query.workloadType || query.workload_type || query.kind;
    if (kind && wl.kind !== kind) return false;
    return true;
  });
}

function filterDemoNamespaces(namespaces: any[], query: any): any[] {
  if (!query?.name) return namespaces;
  return namespaces.filter((ns: any) => ns.name?.toLowerCase().includes(query.name.toLowerCase()));
}

function filterDemoNodes(nodes: any[], nodeName: string): any[] {
  if (!nodeName) return nodes;
  return nodes.filter((node: any) => node.name?.toLowerCase().includes(nodeName.toLowerCase()));
}

function toSeverityTier(p: string): string {
  const v = (p ?? '').toString().toUpperCase();
  if (v === 'HIGH') return 'HIGH';
  if (v === 'MEDIUM') return 'MEDIUM';
  if (v === 'LOW') return 'LOW';
  return 'INFO'; // DEBUG, INFO, and unknowns all render as the same "I" icon
}

function filterDemoEvents(events: any[], query: any): any[] {
  return events.filter((event: any) => {
    if (query?.priority) {
      const priorities = Array.isArray(query.priority) ? query.priority : [query.priority];
      const eventTier = toSeverityTier(event.priority);
      if (!priorities.some((p: string) => toSeverityTier(p) === eventTier)) return false;
    }
    if (query?.status) {
      const statuses = Array.isArray(query.status) ? query.status : [query.status];
      if (!statuses.includes(event.status)) return false;
    }
    if (query?.nb_status) {
      const nbStatuses = Array.isArray(query.nb_status) ? query.nb_status : [query.nb_status];
      if (!nbStatuses.includes(event.nb_status)) return false;
    }
    if (query?.subject_namespace && query.subject_namespace !== '__ALL__') {
      const namespaces = Array.isArray(query.subject_namespace) ? query.subject_namespace : [query.subject_namespace];
      if (!namespaces.includes(event.subject_namespace)) return false;
    }
    if (query?.source) {
      const sources = Array.isArray(query.source) ? query.source : [query.source];
      if (!sources.includes(event.source)) return false;
    }
    if (query?.finding_type) {
      if (event.finding_type !== query.finding_type) return false;
    }
    return true;
  });
}

// The overview renders two tiles per cluster that both need this rollup
// (ClusterViewCard for MTD / last month / forecast, KubernetesSaving for the
// savings potential). Share one request per account while it is pending so the
// page sends N calls for N clusters, not 2N. Nothing is cached past settle.
const yearlySavingInFlight = new Map<string, Promise<any>>();

async function fetchK8sClusterYearlySaving(accountId: string) {
  try {
    // Spend comes from spend_windows_v2 (the same month, comparison and
    // projection as every other spend screen). A spend failure leaves the
    // spend figures empty without taking the savings figure down with it.
    const [response, spend] = await Promise.all([
      queryGraphQL(LIST_k8_CLUSTER_YEARLY_SAVING, 'listK8ClusterYearlySaving', { accountId1: accountId }),
      apiSpendWindows
        .listSpendWindows({ accountIds: [accountId] })
        .then(primarySpendWindow)
        .catch(() => undefined),
    ]);
    return {
      data: {
        yearly_recommendation_saving: (response?.data?.data?.recommendation_aggregate?.rows?.[0]?.sum_estimated_savings || 0) * 12,
        current_month_projected_spend: spend?.projectedMonthEnd ?? null,
        previous_cost: spend ? spend.lmFullSpend : null,
        mtd_cost: spend?.dataThrough ? spend.mtdSpend : null,
      },
    };
  } catch (error) {
    return error;
  }
}

const apiKubernetes = {
  async getLatestVersions() {
    try {
      const response = await queryGraphQL(NB_LATEST_VERSIONS, 'NBVersions', {});
      return {
        data: response?.data?.data,
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  async listK8sWorkloadWorkloadType({ accountId }: { accountId?: string }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            k8s_workloads: [],
          },
        };
      }
      const where: any = {};
      if (accountId) {
        where['account_id'] = { _eq: accountId };
      }
      const query = K8S_WORKLOAD_WORKLOAD_TYPE.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(query, 'ListK8WorkloadWorkloadType', {});
      return {
        data: {
          k8s_workloads: response?.data?.data?.k8s_workloads?.rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async listK8sPodWorkloadType({ accountId }: { accountId?: string }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            k8s_pods: [],
          },
        };
      }
      const where: any = {};
      if (accountId) {
        where['account_id'] = { _eq: accountId };
      }
      where['_and'] = [{ workload_type: { _is_null: false } }, { workload_type: { _neq: '' } }];
      const query = K8S_POD_WORKLOAD_TYPE.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(query, 'ListK8PodWorkloadType', {});
      return {
        data: {
          k8s_pods: response?.data?.data?.k8s_pods?.rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sWorkloadNames({ accountId, namespace }: { accountId?: string; namespace?: string }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            workloadNames: [],
          },
        };
      }
      const where: any = {};
      if (accountId) {
        where['account_id'] = { _eq: accountId };
      }
      if (namespace) {
        where['namespace'] = { _eq: namespace };
      }
      where['_and'] = [{ name: { _is_null: false } }, { name: { _neq: '' } }, { is_active: { _eq: true } }];
      const query = LIST_K8S_WORKLOAD_NAMES.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(query, 'ListK8sWorkloadNames', {});
      const rows = response?.data?.data?.k8s_workloads?.rows || [];
      return {
        data: {
          workloadNames: rows.map((r: any) => r.name),
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getAgentHealth({ accountId, type }: { accountId?: string; type?: string }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            data: [],
          },
        };
      }
      const where: any = {};
      if (accountId) {
        where['cloud_account_id'] = { _eq: accountId };
      }
      if (type && type.toLowerCase() !== 'k8s') {
        const lowerCaseType = type.toLowerCase();
        const typeMap: { [key: string]: string } = {
          aws: 'AWS',
          gcp: 'GCP',
          azure: 'Azure',
        };
        where['type'] = { _eq: typeMap[lowerCaseType] || type };
      } else if (type?.toLowerCase() === 'k8s') {
        where['type'] = { _eq: 'k8s' };
      }
      const query = AGENT_HEALTH.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(query, 'GetAgentHealth', {});
      const rows = response?.data?.data?.agent?.rows || [];
      const data = rows.map((row: any) => ({
        ...row,
        connection_status: typeof row.connection_status === 'string' ? safeJSONParse(row.connection_status) || {} : row.connection_status || {},
      }));
      return {
        data,
        error: response?.data?.errors,
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  // The Status filter's options: every status the cluster's pods are actually in
  // right now, taken from the same per-cluster counts the Summary donut renders,
  // plus the four phases so they stay selectable when no pod is in them.
  //
  // Sourced from the counts rather than SELECT DISTINCT over the pods: the
  // distinct has to look at every pod row the account has ever had (one dev
  // account holds 333k), while the counts are restricted to live pods and are
  // already computed for the Summary.
  async listK8sPodStatusType({ accountId }: { accountId?: string }) {
    const phases = ['Failed', 'Pending', 'Running', 'Succeeded'];
    try {
      if (accountId === 'demo' || !accountId) {
        return { data: { k8s_pods: phases.map((status) => ({ status })) } };
      }
      const response = await queryGraphQL(GET_k8_CLUSTER_GROUPINGS, 'get_k8_cluster_groupings', {
        accountId1: accountId,
      });
      const counts = response?.data?.data?.k8s_cluster_groupings?.rows?.[0]?.pod_status_counts;
      const present = Object.entries(typeof counts === 'string' ? JSON.parse(counts || '{}') : counts || {})
        .filter(([, count]) => Number(count) > 0)
        .map(([status]) => status);
      return {
        data: {
          k8s_pods: Array.from(new Set([...present, ...phases])).map((status) => ({ status })),
        },
      };
    } catch {
      return { data: { k8s_pods: phases.map((status) => ({ status })) } };
    }
  },
  async resolveEventRecord(id: string, accountId?: string) {
    if (accountId === 'demo') {
      const troubleshootingDemo = await getMockData('k8s-investigation');
      return troubleshootingDemo['52c4e53d-47d2-4e76-8a05-dfa8c83447c'];
    }
    try {
      const response = await queryGraphQL(RESOLVE_EVENT_RECORD, 'ResolveEventRecord', {
        id: id,
      });
      const rows = (response?.data?.data?.events?.rows || []).map((row: any) => ({
        ...row,
        evidences: typeof row.evidences === 'string' ? JSON.parse(row.evidences) : row.evidences,
        labels: typeof row.labels === 'string' ? JSON.parse(row.labels) : row.labels,
      }));
      return {
        data: { events: rows },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getEventsSimilarDataAndInsights(
    aggregation_key: string,
    service_key: string,
    id: string,
    end_date: string | null = null,
    account_id = '',
    signal?: AbortSignal
  ) {
    try {
      // The event's start is UTC and may be written without a zone, so it is read as UTC here.
      const end = end_date ? new Date(/([Zz]|[+-]\d{2}:?\d{2})$/.test(end_date) ? end_date : `${end_date}Z`) : new Date();
      if (isNaN(end.getTime())) {
        throw new Error('Invalid date format');
      }
      const DAY_MS = 24 * 60 * 60 * 1000;

      const response = await queryGraphQL(
        EVENT_SIMILAR_AND_INSIGHTS,
        'eventsSimilarAndInsightData',
        {
          id: id,
          // Without the account, the counts covered every account in the tenant: two accounts
          // watching one cluster have the same service key, and their alerts were added together.
          account_id,
          aggregation_key: aggregation_key,
          service_key: service_key,
          // Anchored on the event, not on now: with `endDate` set to the event's
          // start and these set from today, the range inverted on any event older
          // than the window and the count silently came back 0.
          // Sent as ISO strings: queryGraphQL shifts a Date object by the browser's UTC offset, which
          // moved both windows by that offset (a day's count of 67 read 53 for a viewer at UTC+5:30).
          sdate_1_days: new Date(end.getTime() - DAY_MS).toISOString(),
          sdate_7_days: new Date(end.getTime() - 7 * DAY_MS).toISOString(),
          endDate: end.toISOString(),
        },
        undefined,
        signal
      );
      const d = response?.data?.data;
      return {
        data: {
          similar_issue_in_7_days: { aggregate: { count: d?.similar_issue_in_7_days?.rows?.[0]?.event_count || 0 } },
          similar_issue_on_same_service_in_7days: { aggregate: { count: d?.similar_issue_on_same_service_in_7days?.rows?.[0]?.event_count || 0 } },
          similar_issue_on_same_service_in_1days: { aggregate: { count: d?.similar_issue_on_same_service_in_1days?.rows?.[0]?.event_count || 0 } },
          corelatedDeployment: { aggregate: { count: d?.corelatedDeployment?.rows?.[0]?.event_count || 0 } },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async listk8ClusterData() {
    try {
      const accountGroups: Record<string, any> = {};

      const response = await queryGraphQL(LIST_k8_CLUSTER_DATA, 'listK8ClusterData', {});
      const cloudAccounts = response?.data?.data?.cloud_accounts?.rows || [];
      const k8sClusterGroupings = response?.data?.data?.k8s_cluster_groupings?.rows || [];
      k8sClusterGroupings.forEach((group: any) => {
        accountGroups[group.account_id] = group;
      });
      cloudAccounts.forEach((acc: any) => {
        const account = acc;
        const accountGroup = accountGroups[acc.id] || {};
        acc.account_id = acc.id;
        acc.account_name = account?.account_name;
        acc.node_count = accountGroup.node_count ?? 0;
        acc.spot_node_count = accountGroup.node_spot_count ?? 0;
        acc.ondemand_node_count = acc.node_count - acc.spot_node_count;
        acc.pod_status_counts = accountGroup.pod_status_counts ? JSON.parse(accountGroup.pod_status_counts) : {};
        acc.workload_type_counts = accountGroup.workload_type_counts ? JSON.parse(accountGroup.workload_type_counts) : {};
        const parsedAgents = typeof acc.agents === 'string' ? safeJSONParse(acc.agents) : acc.agents;
        const firstAgent = Array.isArray(parsedAgents) && parsedAgents[0] ? parsedAgents[0] : null;
        acc.agent = firstAgent
          ? {
              ...firstAgent,
              connection_status:
                typeof firstAgent.connection_status === 'string'
                  ? safeJSONParse(firstAgent.connection_status) || {}
                  : firstAgent.connection_status || {},
            }
          : {};
      });
      return {
        cloudaccount_k8s_aggregate: cloudAccounts,
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  async listk8ClusterEventsData(accountId: string) {
    if (accountId === 'demo') return null;
    try {
      const response = await queryGraphQL(GET_CLUSTER_EVENTS, 'getClusterEvents', {
        todayEnd: getEndOfDay(new Date()),
        yesterdayStart: getStartOfDay(getYesterday(new Date())),
        yesterdayEnd: getEndOfDay(getYesterday(new Date())),
        accountId1: accountId,
      });
      return {
        pod_issue_count: response?.data?.data?.pod_event_count_today?.rows?.[0]?.event_count || 0,
        old_pod_issue_count: response?.data?.data?.pod_event_count_yesterday?.rows?.[0]?.event_count || 0,
        node_issue_count: response?.data?.data?.node_event_count_today?.rows?.[0]?.event_count || 0,
        old_node_issue_count: response?.data?.data?.node_event_count_yesterday?.rows?.[0]?.event_count || 0,
      };
    } catch (error) {
      return error;
    }
  },
  async listk8ClustersYearlySaving(accountId: string) {
    if (accountId === 'demo') return null;
    let pending = yearlySavingInFlight.get(accountId);
    if (!pending) {
      pending = fetchK8sClusterYearlySaving(accountId).finally(() => yearlySavingInFlight.delete(accountId));
      yearlySavingInFlight.set(accountId, pending);
    }
    return pending;
  },

  async getk8ClusterData(accountId: string) {
    const currentDate = new Date();
    if (accountId == 'demo') {
      const dashboardDemo = await getMockData('k8s-dashboard');
      return {
        data: {
          cluster_data: dashboardDemo.cluster_data.data.cloudaccount_k8s_aggregate?.map((d: any) => {
            d.node_count = dashboardDemo.cluster_data.data.all_node_count?.aggregate?.count || 0;
            d.spot_node_count = dashboardDemo.cluster_data.data.spot_node_count?.aggregate?.count || 0;
            d.ondemand_node_count = d.node_count - d.spot_node_count;
            d.pod_count = dashboardDemo.cluster_data.data.pod_count?.aggregate?.count || 0;
            d.failed_pod_count = dashboardDemo.cluster_data.data.failed_pod_count?.aggregate?.count || 0;
            d.total_memory_allocated = d?.avg_memory_used_node || 0;
            d.total_memory_capacity = dashboardDemo.cluster_data.data.all_node_count?.aggregate?.sum?.memory_capacity || 0;
            d.total_cpu_allocated = d?.avg_cpu_used_node || 0;
            d.total_cpu_capacity = dashboardDemo.cluster_data.data.all_node_count?.aggregate?.sum?.cpu_capacity || 0;
            d.replicaSet = dashboardDemo.cluster_data.data.workload_replicaSet?.aggregate?.count || 0;
            d.statefulSet = dashboardDemo.cluster_data.data.workload_statefulSet?.aggregate?.count || 0;
            d.daemonSet = dashboardDemo.cluster_data.data.workload_daemonSet?.aggregate?.count || 0;
            d.deployment = dashboardDemo.cluster_data.data.workload_deployement?.aggregate?.count || 0;
            d.job = dashboardDemo.cluster_data.data.workload_job?.aggregate?.count || 0;
            d.event = dashboardDemo.cluster_data.data.events;

            return d;
          })?.[0],
          last_month_spend: dashboardDemo.cluster_data.data.lm_spends_aggregate?.aggregate?.sum?.amount || 0,
          current_month_spend: dashboardDemo.cluster_data.data.spends_aggregate?.aggregate?.sum?.amount || 0,
          current_month_projected_spend: getBudgetExpectedMonthlyExpense(
            dashboardDemo.cluster_data.data.spends_aggregate?.aggregate?.sum?.amount || 0
          ),
          recommended_saving: dashboardDemo.cluster_data.data.recommendation_aggregate?.aggregate?.sum?.estimated_savings || 0,
          yearly_recommendation_saving: (dashboardDemo.cluster_data.data.recommendation_aggregate?.aggregate?.sum?.estimated_savings || 0) * 12,
          total_recommendations: dashboardDemo.cluster_data.data.recommendation_aggregate?.count || 0,
        },
      };
    }

    try {
      const [clusterRes, recommendationRes, spendRes, eventRes] = await Promise.all([
        queryGraphQL(GET_k8_CLUSTER_GROUPINGS, 'get_k8_cluster_groupings', {
          accountId1: accountId,
        }),
        recommendationApi
          .optimizeSummaryInfographic(accountId)
          .catch((error: Error) => ({ data: null, errors: [{ message: error?.message || 'Failed to load Recommendations' }] })),
        apiSpendWindows
          .listSpendWindows({ accountIds: [accountId] })
          .then((rows) => ({ spend: primarySpendWindow(rows) }))
          .catch((error: Error) => ({ spend: null, data: { errors: [{ message: error?.message || 'Failed to load Cost' }] } })),
        queryGraphQL(GET_k8_EVENT_GROUPINGS, 'get_k8_event_groupings', {
          accountId1: accountId,
          todayStartDate: getStartOfDay(currentDate),
        }),
      ]);

      // Each of the four queries is independently permission-gated (e.g. the
      // recommendation aggregate needs recommendation:Read). Rather than blanking
      // the whole dashboard when one is denied, build the summary from whatever
      // succeeded and report the failed sections so the page can render partial
      // data and name exactly which permission/section failed.
      const sections = [
        { section: 'Recommendations', res: { data: { errors: recommendationRes?.errors } } },
        { section: 'Cost', res: spendRes },
        { section: 'Events', res: eventRes },
        { section: 'Cluster', res: clusterRes },
      ];
      const errors = sections
        .filter((s) => s.res?.data?.errors?.length)
        .map((s) => ({ section: s.section, message: s.res.data.errors[0]?.message || `Failed to load ${s.section}` }));

      const cluster = clusterRes?.data?.data?.k8s_cluster_groupings?.rows?.[0];
      const optimizations = optimizeSummaryTotals(recommendationRes?.data);
      const spend = spendRes?.spend;
      const nodeCount = cluster?.node_count ?? 0;
      const spotCount = cluster?.node_spot_count ?? 0;

      return {
        data: {
          cluster_data: {
            node_count: nodeCount,
            spot_node_count: spotCount,
            ondemand_node_count: nodeCount - spotCount,
            pod_status_counts: cluster?.pod_status_counts ? JSON.parse(cluster.pod_status_counts) : {},
            workload_type_counts: cluster?.workload_type_counts ? JSON.parse(cluster.workload_type_counts) : {},
            event: eventRes?.data?.data?.events?.rows,
          },
          last_month_spend: spend ? spend.lmFullSpend : null,
          current_month_spend: spend?.dataThrough ? spend.mtdSpend : null,
          current_month_projected_spend: spend?.projectedMonthEnd ?? null,
          data_through: spend?.dataThrough ?? null,
          recommended_saving: optimizations.monthlySavings,
          yearly_recommendation_saving: optimizations.monthlySavings * 12,
          total_recommendations: optimizations.count,
        },
        ...(errors.length ? { errors } : {}),
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getk8ClusterTrendData(accountId: string, start_date: Date | null = null, end_date: Date | null = null, dateUnit = 'day') {
    if (accountId == 'demo') {
      const dashboardDemo = await getMockData('k8s-dashboard');
      return {
        data: dashboardDemo.listK8ClusterTrend.data,
      };
    }
    try {
      const response = await queryGraphQL(K8S_CLUSTER_DATA_TREND, 'listK8ClusterTrend', {
        accountId: accountId,
        startDate: start_date || getStartOfMonth(new Date()),
        endDate: end_date || getEndOfDay(new Date()),
        dateUnit: dateUnit,
      });
      return {
        data: {
          cloudaccount_k8s_aggregate: response?.data?.data?.cloudaccount_k8s_aggregate?.rows ?? [],
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sClusterCostTrendData(accountId: string, start_date: Date | null = null, end_date: Date | null = null, dateUnit = 'day') {
    if (accountId == 'demo') {
      const dashboardDemo = await getMockData('k8s-dashboard');
      return {
        data: dashboardDemo.spend_groupings.data,
      };
    }
    try {
      const response = await queryGraphQL(K8S_CLUSTER_COST_GROUPINGS, 'listK8ClusterTrend', {
        accountId: accountId,
        startDate: start_date || getStartOfMonth(new Date()),
        endDate: end_date || getEndOfDay(new Date()),
        dateUnit: dateUnit,
      });
      return {
        data: {
          spend_groupings: response?.data?.data?.spend_groupings?.rows || [],
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  // Members of a same-subject incident group (#34655): the events whose
  // same_incident link points at this leader.
  async getIncidentGroupMembers(leaderId: string, accountId: string) {
    const INCIDENT_GROUP_MEMBERS = `
 query incident_group_members {
  events: events_list(where: {incident_leader_id: {_eq: "${leaderId}"}, account_id: {_eq: "${accountId}"}}, order_by: [{column: "starts_at", order: asc}], limit: 50) {
    rows {
      id
      title
      aggregation_key
      source
      starts_at
    }
  }
}`;
    const response = await queryGraphQL(INCIDENT_GROUP_MEMBERS, 'incident_group_members', {});
    return response?.data?.data?.events?.rows || [];
  },

  async getK8sEvents(
    limit = 10,
    offset = 0,
    query: any = {},
    cols: Array<string> = [
      'subject_type',
      'subject_name',
      'subject_namespace',
      'starts_at',
      'title',
      'finding_type',
      'cluster',
      'labels',
      'status',
      'aggregation_key',
      'priority',
      'computed_score',
      'computed_priority',
      'score_factors',
      'score_confidence',
    ]
  ) {
    if (query?.account_id == 'demo') {
      const eventDemoData: any = await getMockData('k8s-events');
      const sliceEvents = (data: any) => {
        const filtered = filterDemoEvents(data.events || [], query);
        return {
          ...data,
          events: filtered.slice(Number(offset), Number(offset) + Number(limit)),
          events_aggregate: { aggregate: { count: filtered.length } },
        };
      };
      if (query?.subject_type == 'pod' && query?.aggregation_key == 'pod_oom_killer_enricher') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.pod_oom_killer_enricher.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key == 'image_pull_backoff_reporter') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.image_pull_backoff_reporter.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key == 'KubePodCrashLooping') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.KubePodCrashLooping.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key == 'PodMemoryReachingLimit') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.PodMemoryReachingLimit.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key == 'Kubernetes Warning Event') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.KubernetesWarningEvent.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key == 'KubeDeploymentReplicasMismatch') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.KubeDeploymentReplicasMismatch.list_k8_issues_data.data),
        };
      } else if (query?.subject_name == 'notifications-7b465bc6f7-s5zht') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['notifications-7b465bc6f7-s5zht'].data),
        };
      } else if (query?.subject_name == 'notifications-6bcd9698d6-fzv4f') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['notifications-6bcd9698d6-fzv4f'].data),
        };
      } else if (query?.subject_name == 'auto-pilot-worker-6c7f696dcd-2jsl4') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['auto-pilot-worker-6c7f696dcd-2jsl4'].data),
        };
      } else if (query?.subject_name == 'webapp-c59f5bf8c-p9n2h') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['webapp-c59f5bf8c-p9n2h'].data),
        };
      } else if (query?.subject_name == 'auto-pilot-worker-7f85c49979-vlp9g') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['auto-pilot-worker-7f85c49979-vlp9g'].data),
        };
      } else if (query?.subject_name == 'notifications-785b9868d-g64n4') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['notifications-785b9868d-g64n4'].data),
        };
      } else if (query?.subject_name == 'webapp-c59f5bf8c-8pbwm') {
        return {
          data: sliceEvents(eventDemoData.ApplicationLevelErrors['webapp-c59f5bf8c-8pbwm'].data),
        };
      } else if (query?.subject_type == 'pod') {
        return {
          data: sliceEvents(eventDemoData.PodErrors.AllPodEvents.list_k8_issues_data.data),
        };
      } else if (query?.subject_type == 'node') {
        return {
          data: sliceEvents(eventDemoData.NodeErrors.list_k8_issues_data.data),
        };
      } else if (query?.aggregation_key?.includes('ApplicationAPIFailures')) {
        return {
          data: sliceEvents(eventDemoData.ApplicationErrors.ApiErrors.data),
        };
      } else if (query?.aggregation_key?.includes('HighErrorCriticalLogs')) {
        return {
          data: sliceEvents(eventDemoData.ApplicationErrors.LogErrors.data),
        };
      } else if (Array.isArray(query?.aggregation_key)) {
        return {
          data: sliceEvents(eventDemoData.ApplicationErrors.AllErrors.list_k8_issues_data.data),
        };
      }
      return {
        data: sliceEvents(eventDemoData.AllEvents.list_k8_issues_data.data),
      };
    }

    try {
      const filterParams = buildEventFilterParams(query);

      // Build order_by clause
      const sortColumn = query?.sort_by || 'created_at';
      const sortOrder = query?.sort_order || 'desc';
      const orderByClause = `[{column: "${sortColumn}", order: ${sortOrder}}]`;

      // Conditionally include expensive JOIN columns only when needed
      const needsIssueTypeFields = query?.is_new_issue !== undefined;
      const issueTypeFields = needsIssueTypeFields
        ? `
      is_new_issue
      fingerprint_first_seen_at`
        : '';

      let LIST_k8_ISSUES = `
 query list_k8_issues_data($limit:Int, $offset:Int) {
  events_aggregate: event_groupings_v2(where: __WHERE__) {
    rows{
      count: event_count
    }
  }
  events: events_list(where: __WHERE__, order_by: __ORDER_BY__, limit: $limit, offset: $offset) {
    rows{
      account_id
      subject_type
      subject_name
      subject_namespace
      created_at
      updated_at
      starts_at
      title
      finding_type
      cluster
      labels
      status
      nb_status
      snoozed_until
      aggregation_key
      priority
      id
      resource_id
      fingerprint
      source
      urgency
      computed_score
      computed_priority
      score_factors
      score_confidence
      incident_leader_id
      incident_member_count
      is_investigated${issueTypeFields}
    }
  }
}`;

      if (query?.onlyData) {
        LIST_k8_ISSUES = `
  query list_k8_issues_data($limit:Int, $offset:Int) {
   events: events_list(where: __WHERE__, order_by: __ORDER_BY__, limit: $limit, offset: $offset) {
     rows{
       account_id
       subject_type
       subject_name
       subject_namespace
       created_at
       updated_at
       starts_at
       title
       finding_type
       cluster
       labels
       status
       nb_status
       snoozed_until
       aggregation_key
       priority
       id
       resource_id
       finding_id
       fingerprint
       subject_owner
       source
       computed_score
       computed_priority
       score_factors
       score_confidence
       incident_leader_id
       incident_member_count
       is_investigated${issueTypeFields}
     }
   }
 }`;
      }
      let queryStr = LIST_k8_ISSUES;

      queryStr = queryStr.replaceAll('__WHERE__', gqlStringify(filterParams));
      queryStr = queryStr.replaceAll('__ORDER_BY__', orderByClause);
      queryStr = queryStr.replaceAll('__COLS__', cols.join(' '));
      const response = await queryGraphQL(queryStr, 'list_k8_issues_data', {
        limit: limit,
        offset: offset,
      });
      response?.data?.data?.events?.rows?.forEach((item: any) => {
        if (item.evidences && item.evidences.length > 0) {
          try {
            const events = item.evidences;
            if (events && events.length > 0) {
              for (const e of events) {
                if (e.data && e.data.includes('restart count:')) {
                  item.restart_count = e.data.split('restart count:')[1].trim();
                  break;
                }
              }
            }
          } catch {
            //ignore
          }
        }
      });
      return {
        data: {
          events: response?.data?.data?.events?.rows,
          events_aggregate: {
            aggregate: {
              count: response?.data?.data?.events_aggregate?.rows?.[0]?.count,
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sEventsCount(query: any = {}) {
    if (query?.account_id == 'demo') {
      const eventDemoData: any = await getMockData('k8s-events');
      let selectedData: any;
      if (query?.subject_type == 'pod' && query?.aggregation_key == 'pod_oom_killer_enricher') {
        selectedData = eventDemoData.PodErrors.pod_oom_killer_enricher.list_k8_issues_data.data;
      } else if (query?.aggregation_key == 'image_pull_backoff_reporter') {
        selectedData = eventDemoData.PodErrors.image_pull_backoff_reporter.list_k8_issues_data.data;
      } else if (query?.aggregation_key == 'KubePodCrashLooping') {
        selectedData = eventDemoData.PodErrors.KubePodCrashLooping.list_k8_issues_data.data;
      } else if (query?.aggregation_key == 'PodMemoryReachingLimit') {
        selectedData = eventDemoData.PodErrors.PodMemoryReachingLimit.list_k8_issues_data.data;
      } else if (query?.aggregation_key == 'Kubernetes Warning Event') {
        selectedData = eventDemoData.PodErrors.KubernetesWarningEvent.list_k8_issues_data.data;
      } else if (query?.aggregation_key == 'KubeDeploymentReplicasMismatch') {
        selectedData = eventDemoData.PodErrors.KubeDeploymentReplicasMismatch.list_k8_issues_data.data;
      } else if (query?.subject_name == 'notifications-7b465bc6f7-s5zht') {
        selectedData = eventDemoData.ApplicationLevelErrors['notifications-7b465bc6f7-s5zht'].data;
      } else if (query?.subject_name == 'notifications-6bcd9698d6-fzv4f') {
        selectedData = eventDemoData.ApplicationLevelErrors['notifications-6bcd9698d6-fzv4f'].data;
      } else if (query?.subject_name == 'auto-pilot-worker-6c7f696dcd-2jsl4') {
        selectedData = eventDemoData.ApplicationLevelErrors['auto-pilot-worker-6c7f696dcd-2jsl4'].data;
      } else if (query?.subject_name == 'webapp-c59f5bf8c-p9n2h') {
        selectedData = eventDemoData.ApplicationLevelErrors['webapp-c59f5bf8c-p9n2h'].data;
      } else if (query?.subject_name == 'auto-pilot-worker-7f85c49979-vlp9g') {
        selectedData = eventDemoData.ApplicationLevelErrors['auto-pilot-worker-7f85c49979-vlp9g'].data;
      } else if (query?.subject_name == 'notifications-785b9868d-g64n4') {
        selectedData = eventDemoData.ApplicationLevelErrors['notifications-785b9868d-g64n4'].data;
      } else if (query?.subject_name == 'webapp-c59f5bf8c-8pbwm') {
        selectedData = eventDemoData.ApplicationLevelErrors['webapp-c59f5bf8c-8pbwm'].data;
      } else if (query?.subject_type == 'pod') {
        selectedData = eventDemoData.PodErrors.AllPodEvents.list_k8_issues_data.data;
      } else if (query?.subject_type == 'node') {
        selectedData = eventDemoData.NodeErrors.list_k8_issues_data.data;
      } else if (query?.aggregation_key?.includes('ApplicationAPIFailures')) {
        selectedData = eventDemoData.ApplicationErrors.ApiErrors.data;
      } else if (query?.aggregation_key?.includes('HighErrorCriticalLogs')) {
        selectedData = eventDemoData.ApplicationErrors.LogErrors.data;
      } else if (Array.isArray(query?.aggregation_key)) {
        selectedData = eventDemoData.ApplicationErrors.AllErrors.list_k8_issues_data.data;
      } else {
        selectedData = eventDemoData.AllEvents.list_k8_issues_data.data;
      }
      const filtered = filterDemoEvents(selectedData?.events || [], query);
      return { count: filtered.length };
    }
    try {
      const filterParams = buildEventFilterParams(query);

      const COUNT_QUERY = `
query list_k8_issues_count {
  events_aggregate: event_groupings_v2(where: __WHERE__) {
    rows{
      count: event_count
    }
  }
}`;
      let queryStr = COUNT_QUERY.replaceAll('__WHERE__', gqlStringify(filterParams));
      const response = await queryGraphQL(queryStr, 'list_k8_issues_count', {});
      return {
        count: response?.data?.data?.events_aggregate?.rows?.[0]?.count ?? 0,
      };
    } catch (error) {
      console.log('Error fetching events count', error);
      return { count: 0 };
    }
  },
  async getK8sEventsName(limit = 10, offset = 0, query: any = {}) {
    try {
      const filterParams: any = {};
      query = Object.fromEntries(Object.entries(query).filter(([_key, value]) => value !== '__ALL__'));
      if (query?.account_id) {
        if (Array.isArray(query['account_id'])) {
          filterParams['account_id'] = { _in: query['account_id'] };
        } else {
          filterParams['account_id'] = { _eq: query['account_id'] };
        }
      }
      if (query?.subject_type) {
        if (Array.isArray(query['subject_type'])) {
          filterParams['subject_type'] = { _in: query['subject_type'] };
        } else {
          filterParams['subject_type'] = { _eq: query['subject_type'] };
        }
      }

      if (query?.finding_type) {
        if (Array.isArray(query['finding_type'])) {
          filterParams['finding_type'] = { _in: query['finding_type'] };
        } else {
          filterParams['finding_type'] = { _eq: query['finding_type'] };
        }
      }
      if (query?.aggregation_key) {
        if (Array.isArray(query['aggregation_key'])) {
          filterParams['aggregation_key'] = { _in: query['aggregation_key'] };
        } else {
          filterParams['aggregation_key'] = { _eq: query['aggregation_key'] };
        }
      }
      if (query?.subject_name) {
        if (Array.isArray(query['subject_name'])) {
          filterParams['subject_name'] = { _in: query['subject_name'] };
        } else {
          filterParams['subject_name'] = { _eq: query['subject_name'] };
        }
      }
      if (query?.subject_namespace) {
        if (Array.isArray(query['subject_namespace'])) {
          filterParams['subject_namespace'] = { _in: query['subject_namespace'] };
        } else {
          filterParams['subject_namespace'] = { _eq: query['subject_namespace'] };
        }
      }
      const endDate = query.end_date || query.endDate || getEndOfMonth(new Date());
      const startDate = query.start_date || query.startDate || getStartOfMonth(new Date());

      filterParams['_and'] = [{ starts_at: { _gte: startDate.toISOString() } }, { starts_at: { _lte: endDate.toISOString() } }];

      const response = await queryGraphQL(
        LIST_k8_ISSUES_NAME.replaceAll('__WHERE__', gqlStringify(filterParams, ['priority', 'status'])),
        'list_k8_issues_name',
        {
          limit: limit,
          offset: offset,
        }
      );
      response?.data?.data?.events?.rows?.forEach((item: any) => {
        if (item.evidences && item.evidences.length > 0) {
          try {
            const events = item.evidences;
            if (events && events.length > 0) {
              for (const e of events) {
                if (e.data.includes('restart count:')) {
                  item.restart_count = e.data.split('restart count:')[1].trim();
                  break;
                }
              }
            }
          } catch {
            //ignore
          }
        }
      });
      return {
        data: {
          events: response?.data?.data?.events?.rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sEventGroupings(
    limit = 10,
    offset = 0,
    query: {
      account_id?: string | string[];
      subject_namespace?: string | string[];
      subject_type?: string;
      subject_name?: string | string[];
      subject_owner?: string | string[];
      finding_type?: string;
      aggregation_key?: string | Array<string>;
      aggregation_key_nin?: string[];
      priority?: string;
      priority_nin?: string[];
      status?: string;
      start_date?: Date;
      end_date?: Date;
      // Also keep alerts that started before the range and are still firing (activeInRangeClause).
      // For lists of what was going on and their counts; never for firings per period.
      active_in_range?: boolean;
      resource_ids?: string[];
      onlyGroupingCount?: boolean;
      fingerprint?: string;
      source?: string[];
      nb_priority?: string;
      latest_priority?: string;
      nb_status?: string | string[];
      is_new_issue?: boolean;
      search?: string;
      // Label / resource-tag filter text ("application-name=Citrix"), see eventLabelsClause.
      labelFilter?: string;
      // The alerts of one incident (Triage Inbox incident row, expanded).
      incident_id?: string;
      // Triage Inbox grouped view: drop rows filed under another alert's group.
      // 'fold' when incident rows are folded too (an incident row is never dropped).
      hide_grouped_children?: 'fold' | 'group';
      // The row's priority, not the newest event's: an incident row ranks by its lead alert.
      priority_by_row?: boolean;
    } = {
      account_id: 'demo',
      onlyGroupingCount: false,
    },
    groupBy = ['tenant_id', 'account_id', 'created_at'],
    cols: Array<string> = ['tenant_id', 'account_id', 'created_at', 'event_count'],
    orderBy = { name: '', order: '' },
    // A grouped datetime column without a transformation comes back truncated to the
    // day (query engine default); pass e.g. date_unit/second to keep the time.
    // Applied to the list query only; ignored when onlyGroupingCount is set.
    columnTransformations: Array<{ name: string; expr: string; args?: string[] }> = []
  ) {
    if (query?.account_id == 'demo') {
      const eventDemoData: any = await getMockData('k8s-events');
      const eventsgrouping: any = await getMockData('k8s-events-grouping');
      const sliceGroupings = (data: any) => {
        let allGroupings = data.event_groupings || [];
        if (query?.status) {
          const statuses = Array.isArray(query.status) ? query.status : [query.status];
          allGroupings = allGroupings.filter((g: any) => statuses.includes(deriveGroupAlertStatus(g.distinct_status)));
        }
        if (query?.priority) {
          const priorities = Array.isArray(query.priority) ? query.priority : [query.priority];
          allGroupings = allGroupings.filter((g: any) => {
            const dp = g.distinct_priority;
            let derivedPriority: string;
            if (!dp) derivedPriority = 'INFO';
            else if (dp.indexOf('HIGH') >= 0) derivedPriority = 'HIGH';
            else if (dp.indexOf('MEDIUM') >= 0) derivedPriority = 'MEDIUM';
            else if (dp.indexOf('LOW') >= 0) derivedPriority = 'LOW';
            else if (dp.indexOf('DEBUG') >= 0) derivedPriority = 'DEBUG';
            else derivedPriority = 'INFO';
            return priorities.includes(derivedPriority);
          });
        }
        return {
          ...data,
          event_groupings: allGroupings.slice(Number(offset), Number(offset) + Number(limit)),
          event_groupings_aggregate: { aggregate: { count: allGroupings.length } },
        };
      };

      if (groupBy.includes('subject_name')) {
        return { data: sliceGroupings(eventsgrouping.subject_name.data) };
      }
      if (groupBy.includes('aggregation_key')) {
        return { data: sliceGroupings(eventsgrouping.aggregation_key.data) };
      }
      if (query?.subject_type == 'pod' && query?.aggregation_key == 'pod_oom_killer_enricher') {
        return {
          data: sliceGroupings(eventDemoData.PodErrors.pod_oom_killer_enricher.k8s_event_groupings.data),
        };
      } else if (query?.subject_type == 'pod' && query?.aggregation_key == 'image_pull_backoff_reporter') {
        return {
          data: sliceGroupings(eventDemoData.PodErrors.image_pull_backoff_reporter.k8s_event_groupings.data),
        };
      } else if (query?.subject_type == 'pod' && query?.aggregation_key == 'KubePodCrashLooping') {
        return {
          data: sliceGroupings(eventDemoData.PodErrors.KubePodCrashLooping.k8s_event_groupings.data),
        };
      } else if (query?.subject_type == 'deployment' && query?.aggregation_key == 'KubeDeploymentReplicasMismatch') {
        return {
          data: sliceGroupings(eventDemoData.PodErrors.KubeDeploymentReplicasMismatch.k8s_event_groupings.data),
        };
      } else if (query?.subject_type == 'pod') {
        return {
          data: sliceGroupings(eventDemoData.PodErrors.AllPodEvents.k8s_event_groupings.data),
        };
      } else if (query?.subject_type == 'node') {
        return {
          data: sliceGroupings(eventDemoData.NodeErrors.k8s_event_groupings.data),
        };
      } else if (query?.aggregation_key == 'HighErrorCriticalLogs') {
        return {
          data: sliceGroupings(eventDemoData.ApplicationErrors.AllErrors.k8s_event_groupings.data),
        };
      }
      return {
        data: sliceGroupings(eventDemoData.AllEvents.k8s_event_groupings.data),
      };
    }
    try {
      const filterParams: any = {};
      if (query?.account_id) {
        if (Array.isArray(query.account_id) && query.account_id.length) {
          filterParams['account_id'] = { _in: query.account_id };
        } else if (typeof query.account_id === 'string') {
          filterParams['account_id'] = { _eq: query.account_id };
        }
      }
      if (Array.isArray(query?.['subject_namespace'])) {
        filterParams['subject_namespace'] = { _in: query['subject_namespace'] };
      } else if (query?.['subject_namespace']) {
        filterParams['subject_namespace'] = { _eq: query['subject_namespace'] };
      }
      if (query?.['subject_type']) {
        filterParams['subject_type'] = { _eq: query['subject_type'] };
      }
      if (Array.isArray(query?.['subject_name'])) {
        filterParams['subject_name'] = { _in: query['subject_name'] };
      } else if (query?.['subject_name']) {
        filterParams['subject_name'] = { _like: query['subject_name'] + '%' };
      }
      if (Array.isArray(query?.['subject_owner'])) {
        filterParams['subject_owner'] = { _in: query['subject_owner'] };
      } else if (query?.['subject_owner']) {
        filterParams['subject_owner'] = { _eq: query['subject_owner'] };
      }
      if (query?.['finding_type']) {
        filterParams['finding_type'] = { _eq: query['finding_type'] };
      }
      if (query?.['aggregation_key'] && Array.isArray(query['aggregation_key']) && query['aggregation_key'].length) {
        filterParams['aggregation_key'] = { _in: query['aggregation_key'] };
      } else if (query?.['aggregation_key'] && typeof query['aggregation_key'] === 'string') {
        filterParams['aggregation_key'] = { _eq: query['aggregation_key'] };
      }
      if (Array.isArray(query?.['aggregation_key_nin']) && query['aggregation_key_nin'].length) {
        filterParams['aggregation_key'] = { ...(filterParams['aggregation_key'] || {}), _not_in: query['aggregation_key_nin'] };
      }
      if (query?.['priority']) {
        filterParams['priority'] = { _eq: query['priority'] };
      } else if (query?.['priority_nin']?.length) {
        filterParams['priority'] = { _not_in: query['priority_nin'] };
      }
      if (query?.['status']) {
        filterParams['status'] = { _eq: query['status'] };
      }
      if (query['resource_ids']?.length) {
        filterParams['resource_id'] = { _in: query['resource_ids'] };
      }
      if (query['incident_id']) {
        filterParams['incident_id'] = { _eq: query['incident_id'] };
      }
      if (query['fingerprint'] && Array.isArray(query['fingerprint']) && query['fingerprint'].length) {
        filterParams['fingerprint'] = { _in: query['fingerprint'] };
      } else if (query['fingerprint'] && !Array.isArray(query['fingerprint'])) {
        filterParams['fingerprint'] = { _eq: query['fingerprint'] };
      }
      if (query['source'] && Array.isArray(query['source']) && query['source'].length) {
        filterParams['source'] = { _in: query['source'] };
      } else if (query['source'] && !Array.isArray(query['source'])) {
        filterParams['source'] = { _eq: query['source'] };
      }
      // The rank of a group is the rank of its newest event (the one its row
      // shows), and so is its source severity. A filter on either must match
      // that one value. Matching any event in the group instead puts a group
      // that was re-scored into every rank it passed through, and the filtered
      // lists then add up to more rows than the unfiltered one.
      const havingParams: any = {};
      if (query['nb_priority']) {
        // "P0,P1" (the urgent band) matches either rank; a single rank matches exactly.
        const ranks = splitRanks(query['nb_priority']);
        havingParams[query['priority_by_row'] ? 'row_priority' : 'latest_computed_priority'] =
          ranks.length > 1 ? { _in: ranks } : { _eq: query['nb_priority'] };
      }
      if (query['latest_priority']) {
        havingParams['latest_priority'] = { _eq: query['latest_priority'] };
      }
      if (query['hide_grouped_children']) {
        havingParams[query['hide_grouped_children'] === 'fold' ? 'fold_hidden_child' : 'group_hidden_child'] = { _eq: false };
      }
      const havingCols = Object.keys(havingParams);
      if (query['nb_status']) {
        if (Array.isArray(query['nb_status'])) {
          filterParams['nb_status'] = { _in: query['nb_status'] };
        } else {
          filterParams['nb_status'] = { _eq: query['nb_status'] };
        }
      }
      if (query.is_new_issue !== undefined) {
        filterParams['is_new_issue'] = { _eq: query.is_new_issue };
      }
      const endDate = query.end_date;
      const startDate = query.start_date;
      const clauses = [
        eventSearchClause(query.search),
        eventLabelsClause(query.labelFilter),
        startDate && endDate && query.active_in_range ? activeInRangeClause(startDate, endDate) : null,
      ].filter(Boolean);
      if (clauses.length) {
        filterParams['_and'] = clauses;
      }

      if (startDate && endDate && !query.active_in_range) {
        filterParams['created_at'] = {
          _between: {
            _gte: startDate.toISOString(),
            _lte: endDate.toISOString(),
          },
        };
      }

      let LIST_K8_EVENTS_GROUPINGS = `
query k8s_event_groupings($limit:Int,$offset:Int){
  event_groupings: event_groupings_v2(where:__WHERE__,__HAVING__ group_by:__GROUP_BY__, limit:$limit,offset:$offset,order_by:__ORDER_BY__ __COLUMN_TRANSFORMATIONS__){
    rows{
      __COLS__
    }
  }

  event_groupings_aggregate: event_groupings_v2(where:__WHERE__,__HAVING__ group_by:__COUNT_GROUP_BY__, column_transformations:[{name: "event_count", expr: "distinct", args: __GROUP_BY__}], columns:__COUNT_COLS__){
    rows{
      event_count
    }
  }
}
`;
      if (query.onlyGroupingCount) {
        LIST_K8_EVENTS_GROUPINGS = `
query k8s_event_groupings($limit:Int,$offset:Int){
  event_groupings: event_groupings_v2(where:__WHERE__,__HAVING__ group_by:__GROUP_BY__, limit:$limit,offset:$offset,order_by:__ORDER_BY__, column_transformations:[{name: "created_at", expr: "date_unit", args: ["day"]}]){
    rows{
      __COLS__
    }
  }
}
`;
      }
      let formattedQuery = LIST_K8_EVENTS_GROUPINGS.replaceAll('__WHERE__', gqlStringify(filterParams));
      formattedQuery = formattedQuery.replaceAll('__HAVING__', havingCols.length ? ` having:${gqlStringify(havingParams)},` : '');
      // The total counts the groups. With a having it has to count the groups
      // that pass it, which the engine answers when the count is grouped by the
      // filtered columns: one row, since each is pinned to a single value.
      formattedQuery = formattedQuery.replaceAll('__COUNT_GROUP_BY__', gqlStringify(havingCols));
      formattedQuery = formattedQuery.replaceAll('__COUNT_COLS__', gqlStringify([...havingCols, 'event_count']));
      formattedQuery = formattedQuery.replaceAll('__GROUP_BY__', gqlStringify(groupBy));
      formattedQuery = formattedQuery.replaceAll('__COLS__', cols.join(' '));
      formattedQuery = formattedQuery.replaceAll(
        '__COLUMN_TRANSFORMATIONS__',
        columnTransformations.length ? `, column_transformations:${gqlStringify(columnTransformations)}` : ''
      );
      if (orderBy.name) {
        formattedQuery = formattedQuery.replaceAll(
          '__ORDER_BY__',
          gqlStringify([{ column: orderBy.name, order: orderBy.order ?? 'asc' }], ['order'])
        );
      } else {
        formattedQuery = formattedQuery.replaceAll('__ORDER_BY__', `[]`);
      }
      const response = await queryGraphQL(formattedQuery, 'k8s_event_groupings', {
        limit: limit,
        offset: offset,
      });
      const aggregateRows = response?.data?.data?.event_groupings_aggregate?.rows;
      return {
        data: {
          event_groupings: response?.data?.data?.event_groupings?.rows,
          event_groupings_aggregate: {
            aggregate: {
              // A total filtered by a having has no row when no group passes it.
              count: aggregateRows?.[0]?.event_count ?? (havingCols.length && aggregateRows ? 0 : undefined),
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  // Label keys of the alerts in a window, with how many alerts carry each: the
  // keys the label/tag filter offers. The backend reads one
  // account or every accessible one, so a multi-account pick is one request per
  // account, merged. Every alert in the window is read and the backend refuses
  // windows over 31 days, so callers keep the window short.
  async getEventLabelKeys(query: { account_id?: string[]; start_date: Date; end_date: Date }, limit = 500) {
    const gql = `
      query GetEventLabelKeys($request: EventFilterValuesRequest!) {
        event_get_filter_values(request: $request) {
          filters { values { value count } error }
        }
      }
    `;
    const accountIds: (string | null)[] = query.account_id?.length ? query.account_id : [null];
    const responses = await Promise.all(
      accountIds.map((accountId) =>
        queryGraphQL(gql, 'GetEventLabelKeys', {
          request: {
            account_id: accountId,
            filter_types: ['label_key'],
            start_time: query.start_date.toISOString(),
            end_time: query.end_date.toISOString(),
            limit,
          },
        })
      )
    );
    const counts = new Map<string, number>();
    for (const response of responses) {
      const filter = response?.data?.data?.event_get_filter_values?.filters?.[0];
      const error = response?.data?.errors?.[0]?.message || filter?.error;
      if (error) {
        throw new Error(error);
      }
      for (const { value, count } of filter?.values ?? []) {
        counts.set(value, (counts.get(value) ?? 0) + Number(count ?? 0));
      }
    }
    return [...counts].map(([key, count]) => ({ key, count }));
  },

  // Values of one label over the alerts in view, most frequent first, with how many
  // alerts carry each: the suggestions of the tag filter. json_key groups on one key
  // of the labels column; alerts without the label come back as a null value.
  async getEventLabelValueCounts(query: { account_id?: string[]; start_date: Date; end_date: Date; labelKey: string }, limit = 50) {
    const where: any = {
      _and: [{ created_at: { _gte: query.start_date.toISOString() } }, { created_at: { _lte: query.end_date.toISOString() } }],
    };
    if (query.account_id?.length) {
      where.account_id = { _in: query.account_id };
    }
    const gql = `
query event_label_values($limit:Int){
  values: event_groupings_v2(where:${gqlStringify(where)}, group_by:["labels"], column_transformations:${gqlStringify([
      { name: 'labels', expr: 'json_key', args: [query.labelKey] },
    ])}, order_by:${gqlStringify([{ column: 'event_count', order: 'desc' }], ['order'])}, limit:$limit){
    rows{
      labels
      event_count
    }
  }
}
`;
    const response = await queryGraphQL(gql, 'event_label_values', { limit: limit + 1 });
    const rows: Array<{ labels: string | null; event_count: number }> = response?.data?.data?.values?.rows ?? [];
    return rows
      .filter((row) => row.labels !== null && row.labels !== '')
      .slice(0, limit)
      .map((row) => ({ value: row.labels as string, count: Number(row.event_count) }));
  },

  async getK8sNamespaceNames(accountId: string) {
    if (accountId === 'demo') {
      return {
        data: {
          namespaces: [],
        },
      };
    }
    const response = await queryGraphQL(LIST_k8_WORKLOAD_NAMESPACES, 'k8s_workload_namespace_list', {
      accountId: accountId,
    });

    const data = response?.data?.data?.k8s_namespaces?.rows?.map((item: any) => {
      return item.namespace_name;
    });

    return {
      data: {
        namespaces: [...new Set(data)],
      },
    };
  },

  async getK8sNamespaces(limit = 50, offset = 0, query: { accountId?: string; name?: string } = {}) {
    if (query?.accountId === 'demo') {
      const namespaceDemo: any = await getMockData('k8s-namespaces');
      const allNamespaces = namespaceDemo.k8s_namespace_list.data.k8s_namespaces || [];
      const filtered = filterDemoNamespaces(allNamespaces, query);
      return {
        data: {
          k8s_namespaces: filtered.slice(Number(offset), Number(offset) + Number(limit)),
          k8s_namespaces_aggregate: { aggregate: { count: filtered.length } },
        },
      };
    }

    query = query || {};

    const where = [];
    if (query.accountId) {
      where.push({ account_id: { _eq: query.accountId }, is_active: { _eq: true } });
    }
    if (query.name) {
      where.push({ name: { _ilike: query.name + '%' } });
    }

    const formattedQuery = LIST_k8_NAMESPACES.replaceAll('__WHERE__', gqlStringify({ _and: where }));

    const response = await queryGraphQL(formattedQuery, 'k8s_namespace_list', {
      limit: limit,
      offset: offset,
    });

    const namespaces = response?.data?.data?.k8s_namespaces?.rows || [];

    return {
      data: {
        k8s_namespaces: namespaces,
        k8s_namespaces_aggregate: {
          aggregate: {
            count: response?.data?.data?.k8s_namespaces_aggregate?.rows[0]?.count,
          },
        },
      },
    };
  },
  async getK8sPods(
    limit = 10,
    offset = 0,
    query: {
      cloud_account_id?: string;
      account_Id?: string;
      accountId?: string;
      namespace?: string;
      namespaceName?: string;
      namespace_name?: string;
      workloadName?: string;
      workload_name?: string;
      node_name?: string;
      nodeName?: string;
      is_active?: boolean;
      isActive?: boolean;
      workload_type?: string;
      status?: string;
      workloadType?: string;
      pod_name?: string;
      podName?: string;
      name?: string;
      startDate?: Date;
      endDate?: Date;
      labels?: string | string[];
    } = {},
    withCount = true
  ) {
    if (query?.cloud_account_id === 'demo' || query?.account_Id === 'demo' || query?.accountId === 'demo') {
      const podsDemo: any = await getMockData('k8s-pods');
      const allPods = podsDemo.k8s_pod_list.data.k8s_pods || [];
      const filtered = filterDemoPods(allPods, query);
      return {
        data: {
          k8s_pods: filtered.slice(Number(offset), Number(offset) + Number(limit)),
          k8s_pods_aggregate: { aggregate: { count: filtered.length } },
        },
      };
    }

    query = query || {};
    const where = [];
    if (query.accountId || query.account_Id || query.cloud_account_id) {
      where.push({ account_id: { _eq: query.accountId || query.account_Id || query.cloud_account_id } });
    }
    if (query.namespaceName || query.namespace_name || query.namespace) {
      where.push({ namespace: { _eq: query.namespaceName || query.namespace_name || query.namespace } });
    }
    if (query.workloadName || query.workload_name) {
      where.push({ workload_name: { _eq: query.workloadName || query.workload_name } });
    }
    if (query.nodeName || query.node_name) {
      where.push({ node_name: { _eq: query.nodeName || query.node_name } });
    }
    if (query.workloadType || query.workload_type) {
      where.push({ workload_type: { _eq: query.workloadType || query.workload_type } });
    }
    if (query.isActive === true) {
      where.push({ is_active: { _eq: true } });
    } else if (query.isActive === false) {
      where.push({ is_active: { _eq: false } });
    }
    if (query.status) {
      // display_status, not status: `status` is the phase, so filtering for
      // CrashLoopBackOff never matched (the phase is Running) and filtering for
      // Failed did not return crashlooping pods either. display_status is what
      // the Status/State column shows.
      where.push({ display_status: { _eq: query.status } });
    }
    if (query.podName || query.pod_name || query.name) {
      where.push({ name: { _ilike: '%' + (query.podName || query.pod_name || query.name) + '%' } });
    }
    if (query.startDate) {
      const startDate = new Date(query.startDate);
      where.push({ creation_time: { _gte: startDate.toISOString() } });
    }
    if (query.endDate) {
      const endDate = new Date(query.endDate);
      where.push({ creation_time: { _lte: endDate.toISOString() } });
    }
    if (Array.isArray(query.labels)) {
      const orConditions = [];
      for (const label of query.labels) {
        if (label) {
          orConditions.push({ labels: { _eq: label } });
        }
      }
      if (orConditions.length > 0) {
        where.push({ _or: orConditions });
      }
    } else if (query.labels) {
      where.push({ labels: { _eq: query.labels } });
    }
    let LIST_POD_QUERY = LIST_k8_PODS;
    if (!withCount) {
      LIST_POD_QUERY = `
      query k8s_pods_list($limit:Int, $offset:Int) {
        k8s_pods: k8s_pods_v2(where: __WHERE__,  limit:$limit, offset:$offset, order_by: [{column: "creation_time", order: desc}]){
          rows{
            id: resource_id
            namespace
            name
            status
            container_status
            is_active
            node_name
            workload_name
            workload_type
            timestamp: creation_time
            restart_count
          }
        }
      }`;
    }
    const formattedQuery = LIST_POD_QUERY.replaceAll('__WHERE__', gqlStringify({ _and: where }));

    const response = await queryGraphQL(formattedQuery, 'k8s_pods_list', {
      limit: limit,
      offset: offset,
    });

    return {
      data: {
        k8s_pods: response?.data?.data?.k8s_pods?.rows?.map((item: any) => {
          if (typeof item.restart_count === 'string') {
            try {
              item.restart_count = JSON.parse(item.restart_count);
            } catch {
              // do nothing
              item.restart_count = [];
            }
          }
          return item;
        }),
        k8s_pods_aggregate: {
          aggregate: {
            count: response?.data?.data?.k8s_pods_aggregate?.rows?.[0]?.count,
          },
        },
      },
    };
  },
  async getK8sWorkload(limit = 10, offset = 0, query: any = {}, orderBy = { name: '', order: '' }, withCount = true) {
    if (query?.cloud_account_id === 'demo' || query?.account_id === 'demo' || query?.accountId === 'demo') {
      const appsDemo: any = await getMockData('k8s-applications');
      const allWorkloads = appsDemo.k8s_workloads_list.data.k8s_workloads || [];
      const filtered = filterDemoWorkloads(allWorkloads, query);
      return {
        data: {
          k8s_workloads: filtered.slice(Number(offset), Number(offset) + Number(limit)),
          k8s_workloads_aggregate: { aggregate: { count: filtered.length } },
        },
      };
    }

    query = query || {};
    const where = [];
    if (query.accountId || query.account_id || query.cloud_account_id) {
      where.push({ account_id: { _eq: query.accountId || query.account_id } });
    }
    if (query.namespaceName || query.namespace_name || query.namespace) {
      where.push({ namespace: { _eq: query.namespaceName || query.namespace_name } });
    }

    if (query.namespaceList) {
      where.push({ namespace: { _in: query.namespaceList } });
    }
    if (query.workloadName || query.workload_name || query.name) {
      const workloadNameValue = query.workloadName || query.workload_name;
      // Use exact match if exactNameMatch is true, otherwise use partial match (ilike)
      if (query.exactNameMatch) {
        where.push({ name: { _eq: workloadNameValue } });
      } else {
        where.push({ name: { _ilike: '%' + workloadNameValue + '%' } });
      }
    }
    if (query.workloadType || query.workload_type || query.kind) {
      where.push({ kind: { _eq: query.workloadType || query.workload_type } });
    } else {
      where.push({ kind: { _neq: 'ReplicaSet' } });
    }
    if (query?.resource_ids && query?.resource_ids.length > 0) {
      where.push({ resource_id: { _in: query.resource_ids } });
    }
    let isActive = query.isActive || query.is_active;
    if (isActive === undefined || isActive === null) {
      isActive = true;
    }
    where.push({ is_active: { _eq: isActive } });
    if (Array.isArray(query.labels)) {
      const orConditions = [];
      for (const label of query.labels) {
        if (label) {
          orConditions.push({ labels: { _eq: label } });
        }
      }
      if (orConditions.length > 0) {
        where.push({ _or: orConditions });
      }
    } else if (query.labels) {
      where.push({ labels: { _eq: query.labels } });
    }
    let LIST_WORKLOAD_QUERY = LIST_k8_WORKLOADS;
    if (!withCount) {
      LIST_WORKLOAD_QUERY = `query k8s_workloads_list($limit:Int, $offset:Int) {
        k8s_workloads:k8s_workloads_v2(where: __WHERE__,  limit:$limit, offset:$offset, order_by: __ORDER_BY__){
          rows{
            namespace
            name
            kind
            is_active
            creation_time
            total_pods
            ready_pods
            cloud_resource_id: resource_id
            cloud_account_id: account_id
            tenant_id
            meta
          }
        }
      }
      `;
    }
    let formattedQuery = LIST_WORKLOAD_QUERY.replaceAll('__WHERE__', gqlStringify({ _and: where }));

    if (orderBy.name) {
      let orderByName = orderBy.name;
      if (orderBy.name == 'Replicas') {
        orderByName = 'ready_pods';
      }
      formattedQuery = formattedQuery.replaceAll('__ORDER_BY__', gqlStringify([{ column: orderByName, order: orderBy.order ?? 'asc' }], ['order']));
    } else {
      formattedQuery = formattedQuery.replaceAll('__ORDER_BY__', gqlStringify([{ column: 'creation_time', order: 'desc' }], ['order']));
    }
    const response = await queryGraphQL(formattedQuery, 'k8s_workloads_list', {
      limit: limit,
      offset: offset,
    });

    return {
      data: {
        k8s_workloads: response?.data?.data?.k8s_workloads?.rows?.map((item: any) => {
          if (typeof item.meta === 'string') {
            try {
              item.meta = JSON.parse(item.meta);
            } catch (e) {
              console.log('Error parsing meta', e);
            }
          }
          return item;
        }),
        k8s_workloads_aggregate: {
          aggregate: {
            count: response?.data?.data?.k8s_workloads_aggregate?.rows?.[0]?.count,
          },
        },
      },
    };
  },
  async getK8sNodes({
    accountId,
    isActive = true,
    nodeName = '',
    limit = 10,
    offset = 0,
  }: {
    accountId: string;
    isActive: boolean | null;
    nodeName: string;
    limit: number;
    offset: number;
  }) {
    if (accountId === 'demo') {
      const nodesDemo: any = await getMockData('k8s-nodes');
      const allNodes = nodesDemo.node_list.data.k8s_nodes || [];
      const filtered = filterDemoNodes(allNodes, nodeName);
      return {
        data: {
          k8s_nodes: filtered.slice(Number(offset), Number(offset) + Number(limit)),
          k8s_nodes_aggregate: { aggregate: { count: filtered.length } },
        },
      };
    }
    try {
      const query: any = {};
      if (accountId) {
        query['cloud_account_id'] = { _eq: accountId };
      }

      if (isActive != null || isActive != undefined) {
        if (isActive) {
          query['_or'] = [{ is_active: { _eq: true } }, { is_active: { _is_null: true } }];
        } else {
          query['is_active'] = { _in: [isActive] };
        }
      }
      if (nodeName) {
        query['name'] = { _ilike: `%${nodeName}%` };
      }

      const response = await queryGraphQL(LIST_k8_NODES.replaceAll('__WHERE__', gqlStringify(query)), 'k8s_nodes_list', {
        limit: limit,
        offset: offset,
      });

      const nodesRows = (response?.data?.data?.k8s_nodes?.rows || []).map((node: any) => ({
        ...node,
        conditions: typeof node.conditions === 'string' ? safeJSONParse(node.conditions) : node.conditions,
        labels: typeof node.labels === 'string' ? safeJSONParse(node.labels) : node.labels,
        // `taints` is a flat comma-separated string ("key=value:Effect,..."), NOT JSON — the agent
        // emits it that way and the node-details renderer splits it itself. Do NOT run safeJSONParse
        // here: it returns null for any non-{/[ string, which silently blanks the Taints section.
        taints: node.taints,
        meta: typeof node.meta === 'string' ? safeJSONParse(node.meta) : node.meta,
      }));
      const aggregateRows = response?.data?.data?.k8s_nodes_aggregate?.rows;
      return {
        data: {
          k8s_nodes: nodesRows,
          k8s_nodes_aggregate: { aggregate: { count: aggregateRows?.[0]?.count || 0 } },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  /**
   * Runs PromQL through the account's metrics provider (`metrics_list`) rather than the
   * relay, so a Prometheus connected without an agent answers too; hands back the relay's
   * `{key: {series_list_result: [{metric, timestamps, values}]}}` shape the chart code
   * was written against. `null` when the request itself failed.
   */
  async promqlSeriesListByKey(
    accountId: string,
    queries: { key: string; query: string }[],
    startMs: number,
    endMs: number,
    stepSeconds?: number
  ): Promise<Record<string, { series_list_result: any[] }> | null> {
    const queryMap: Record<string, string> = {};
    for (const q of queries) queryMap[q.key] = q.query;
    const response = await observability.metricsQuery({
      account_id: accountId,
      queries: queryMap,
      instant: false,
      start_time: startMs,
      end_time: endMs,
      step_interval: stepSeconds || promqlDefaultStepSeconds(startMs, endMs),
    });
    const results = response?.data?.data?.metrics_list?.results;
    if (!Array.isArray(results)) return null;
    const byKey: Record<string, { series_list_result: any[] }> = {};
    for (const r of results) byKey[r.query_key] = { series_list_result: r.payload || [] };
    return byKey;
  },
  async getK8sPodGroupings(limit = 10, query: any = {}, groupBy: string[] = ['tenant_id', 'account_id', 'timestamp'], datasource = 'auto') {
    if (query?.account_id === 'demo' || query?.accountId === 'demo') {
      const podGroupingsDemo: any = await getMockData('k8s-pod-groupings');
      return {
        data: podGroupingsDemo.pod_cpu_memory.data,
      };
    }

    datasource = datasource || 'auto';

    if (!groupBy) {
      groupBy = ['tenant_id', 'account_id', 'timestamp'];
    }
    if (!groupBy.includes('tenant_id')) {
      groupBy.push('tenant_id');
    }
    if (!groupBy.includes('account_id')) {
      groupBy.push('account_id');
    }

    const last7Days = getStartOfDay(new Date());
    last7Days.setDate(last7Days.getDate() - 7);
    query = query || {};
    query.startDate = query.startDate || getStartOfDay(last7Days);
    query.endDate = query.endDate || getEndOfDay(new Date());

    const time1 = new Date(query.startDate).getTime();
    const time2 = new Date(query.endDate).getTime();
    const differenceInMilliseconds = Math.abs(time2 - time1);
    const differenceInHours = differenceInMilliseconds / (1000 * 60 * 60);
    let thresholdHours = 24.1;

    const clusterData = getClusterData(query.accountId);
    if (clusterData != null) {
      if (clusterData?.agent?.connection_status?.prometheusRetentionTime) {
        let retentionTime = clusterData.agent?.connection_status?.prometheusRetentionTime;
        if (typeof retentionTime === 'string') {
          retentionTime = parseInt(retentionTime);
        }
        thresholdHours = retentionTime * 24 + 0.1;
      }
    }
    if (datasource == 'nb' || (datasource == 'auto' && differenceInHours > thresholdHours)) {
      const where: any = {};
      if (query.accountId || query.account_Id) {
        where.account_id = { _eq: query.accountId || query.account_Id };
      }
      if (query.namespaceName || query.namespace_name) {
        where.namespace_name = { _eq: query.namespaceName || query.namespace_name };
      }
      if (query.workloadName || query.workload_name) {
        where.workload_name = { _eq: query.workloadName || query.workload_name };
      }
      if (query.nodeName || query.node_name) {
        where.node_name = { _eq: query.nodeName || query.node_name };
      }
      if (query.podName || query.pod_name) {
        where.pod_name = { _eq: query.podName || query.pod_name };
      }
      where.timestamp = { _between: { _gt: query.startDate.toISOString(), _lt: query.endDate.toISOString() } };

      let formattedQuery = LIST_k8_POD_GROUPING.replaceAll('__WHERE__', gqlStringify(where));
      formattedQuery = formattedQuery.replaceAll('__GROUP_BY__', gqlStringify(`{${groupBy.join(',')}}`));

      const response = await queryGraphQL(formattedQuery, 'k8s_pod_groupings', {
        limit: limit,
      });

      return {
        data: {
          k8s_pod_groupings: response?.data?.data?.k8s_pod_groupings?.rows,
        },
      };
    }
    // Cost is not a Prometheus metric, and this function never pretended otherwise:
    // the branch that used to live here built ~30 PromQL queries for CPU, memory,
    // requests, limits and disk, then set `pod_cost: ''` on every row it produced.
    // Its only caller is the cost chart in KubernetesTable, which reads `pod_cost`
    // and `timestamp` — so all those queries fed a flat 0.00 line, and every real
    // number on that chart comes from the Hasura rows returned above.
    //
    // Deleted rather than migrated to utilisation keys: there is no key for cost, and
    // adding one would not help, because the chart's numbers already come from the
    // other branch. A range short enough to miss that branch simply has no cost data,
    // which an empty series says honestly and a row of zeroes does not.
    return {
      data: {
        k8s_pod_groupings: [],
      },
    };
  },
  async getK8sPodGroupings2(limit = 10, query: any = {}, groupBy: string[] = ['tenant_id', 'account_id', 'timestamp'], datasource = 'auto') {
    if (query?.account_id === 'demo' || query?.accountId === 'demo') {
      const podGroupingsDemo: any = await getMockData('k8s-pod-groupings');
      return {
        data: podGroupingsDemo.pod_cpu_memory.data,
      };
    }

    datasource = datasource || 'auto';

    if (!groupBy) {
      groupBy = ['tenant_id', 'account_id', 'timestamp'];
    }
    if (!groupBy.includes('tenant_id')) {
      groupBy.push('tenant_id');
    }
    if (!groupBy.includes('account_id')) {
      groupBy.push('account_id');
    }

    const last7Days = getStartOfDay(new Date());
    last7Days.setDate(last7Days.getDate() - 7);
    query = query || {};
    query.startDate = query.startDate || getStartOfDay(last7Days);
    query.endDate = query.endDate || getEndOfDay(new Date());

    const time1 = new Date(query.startDate).getTime();
    const time2 = new Date(query.endDate).getTime();
    const differenceInMilliseconds = Math.abs(time2 - time1);
    const differenceInHours = differenceInMilliseconds / (1000 * 60 * 60);
    let thresholdHours = 24.1;

    const clusterData = getClusterData(query.accountId);
    if (clusterData != null) {
      if (clusterData?.agent?.connection_status?.prometheusRetentionTime) {
        let retentionTime = clusterData.agent?.connection_status?.prometheusRetentionTime;
        if (typeof retentionTime === 'string') {
          retentionTime = parseInt(retentionTime);
        }
        thresholdHours = retentionTime * 24 + 0.1;
      }
    }
    if (datasource == 'nb' || (datasource == 'auto' && differenceInHours > thresholdHours)) {
      const where: any = {};
      if (query.accountId || query.account_Id) {
        where.account_id = { _eq: query.accountId || query.account_Id };
      }
      if (query.namespaceName || query.namespace_name) {
        where.namespace_name = { _eq: query.namespaceName || query.namespace_name };
      }
      if (query.workloadName || query.workload_name) {
        where.workload_name = { _eq: query.workloadName || query.workload_name };
      }
      if (query.nodeName || query.node_name) {
        where.node_name = { _eq: query.nodeName || query.node_name };
      }
      if (query.podName || query.pod_name) {
        where.pod_name = { _eq: query.podName || query.pod_name };
      }
      where.timestamp = { _between: { _gt: query.startDate.toISOString(), _lt: query.endDate.toISOString() } };

      let formattedQuery = LIST_k8_POD_GROUPING.replaceAll('__WHERE__', gqlStringify(where));
      formattedQuery = formattedQuery.replaceAll('__GROUP_BY__', gqlStringify(`{${groupBy.join(',')}}`));

      const response = await queryGraphQL(formattedQuery, 'k8s_pod_groupings', {
        limit: limit,
      });

      return {
        data: {
          k8s_pod_groupings: response?.data?.data?.k8s_pod_groupings?.rows,
        },
      };
    }
    const METRICS_QUERY_UTILISATION = `
    query MetricsQueryUtilisation($jsonFilter: jsonb!, $accountId: String!, $startTime: Float!, $endTime: Float!) {
      metrics_aggregate_utilisation(request: {account_id: $accountId, request: $jsonFilter, end_time: $endTime, start_time: $startTime}) {
        results
      }
    }    
    `;
    const data: any = {};
    if ((query.pod_name || query.podName) && (query.namespaceName || query.namespace_name)) {
      data.kind = 'pod';
      data.workload_namespace = query.namespaceName || query.namespace_name;
      data.workload_name = query.pod_name || query.podName || query.workload_name;
      // Forwarded here too, not only on the workload branch below: asking about one
      // container of one pod otherwise widened to every container in that pod.
      if (query.containerName || query.container_name) data.container_name = query.containerName || query.container_name;
    } else if ((query.workloadName || query.workload_name) && (query.namespaceName || query.namespace_name)) {
      data.kind = query.workloadType;
      data.workload_namespace = query.namespaceName || query.namespace_name;
      data.workload_name = query.workloadName || query.workload_name;
      // Scopes usage to one container of the workload's pods when asked.
      if (query.containerName || query.container_name) data.container_name = query.containerName || query.container_name;
    } else if (query.namespaceName || query.namespace_name) {
      data.kind = 'namespace';
      data.workload_namespace = query.namespaceName || query.namespace_name;
    } else if (query.nodeName || query.nodeIp || query.internalIp) {
      data.kind = 'node';
      data.node_name = query.nodeName;
      data.node_ip = query.nodeIp;
      data.internal_ip = query.internalIp;
    }
    data.metrics = query.metrics;

    const response = await queryGraphQL(METRICS_QUERY_UTILISATION, 'MetricsQueryUtilisation', {
      accountId: query.accountId || query.account_id,
      startTime: time1,
      endTime: time2,
      jsonFilter: data,
    });
    const metricsResults = response?.data?.data?.metrics_aggregate_utilisation?.results || [];
    const getDataByKey = (key: string) => {
      const found = metricsResults.find((item: any) => item.query_key === key);
      return found?.payload?.[0]?.values || [];
    };

    const memUsageVals = getDataByKey('memory_usage'); // key from your API
    const memRequestVals = getDataByKey('memory_request'); // key from your API
    const memLimitVals = getDataByKey('memory_limit'); // key from your API

    const cpuUsageVals = getDataByKey('cpu_usage'); // key from your API
    const cpuRequestVals = getDataByKey('cpu_request'); // key from your API
    const cpuLimitVals = getDataByKey('cpu_limit'); // key from your API
    // Per-pod companions, present only when they were asked for and the
    // provider knows them (Prometheus does; the others return nothing).
    const podCountVals = getDataByKey('pod_count');
    const cpuMaxPodVals = getDataByKey('cpu_usage_max_pod');
    const memMaxPodVals = getDataByKey('memory_usage_max_pod');
    const timestamps = metricsResults.find((item: any) => item.payload?.[0]?.timestamps)?.payload[0].timestamps || [];
    const result = timestamps.map((timestamp: number, index: number) => {
      return {
        timestamp: formatDateTime(timestamp),
        avg_cpu_used: parseMetric(cpuUsageVals[index]),
        avg_cpu_request: parseMetric(cpuRequestVals[index]),
        avg_cpu_limit: parseMetric(cpuLimitVals[index]),
        avg_memory_used: parseMetric(memUsageVals[index]),
        avg_memory_request: parseMetric(memRequestVals[index]),
        avg_memory_limit: parseMetric(memLimitVals[index]),
        pod_count: parseMetric(podCountVals[index]),
        max_pod_cpu_used: parseMetric(cpuMaxPodVals[index]),
        max_pod_memory_used: parseMetric(memMaxPodVals[index]),
        disk_total: null,
        disk_used: null,
        pod_cost: '',
        account_id: query.accountId || query.account_Id,
      };
    });

    const promQueries: Record<string, string> = {};
    metricsResults.forEach((item: any) => {
      if (item.query_key && item.query) {
        promQueries[item.query_key] = item.query;
      }
    });

    return {
      data: {
        k8s_pod_groupings: result,
        promQueries,
      },
    };
  },
  async getPodDetails(id: string) {
    try {
      const formattedQuery = K8S_POD_DETAILS.replaceAll('__WHERE__', gqlStringify({ id: { _eq: id } }));
      const response = await queryGraphQL(formattedQuery, 'getPodDetails', {});
      const row = response?.data?.data?.cloud_resourses?.rows?.[0];
      const data = row
        ? {
            cloud_resourses: [
              {
                ...row,
                meta: typeof row.meta === 'string' ? safeJSONParse(row.meta) : row.meta,
                tags: typeof row.tags === 'string' ? safeJSONParse(row.tags) : row.tags,
                cloud_account: { account_name: row.account_name },
              },
            ],
          }
        : { cloud_resourses: [] };
      return {
        data,
        // Lets callers tell "no pod found" apart from "denied the read" -- both
        // otherwise resolve to the same empty cloud_resourses.
        accessDenied: isAccessDenied(response),
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  // Candidate targets for an event's subject link: the resource the event is
  // linked to (api-server points a pod event at its OWNING WORKLOAD, see
  // event/service.go linkK8sCloudResource) and the subject pod itself, which the
  // event never carries an id for. Fetched in one round trip via _or.
  async getEventSubjectResources({
    resourceId,
    podName,
    namespace,
    accountId,
  }: {
    resourceId?: string;
    podName?: string;
    namespace?: string;
    accountId?: string;
  }) {
    const or: any[] = [];
    if (resourceId) {
      or.push({ id: { _eq: resourceId } });
    }
    if (podName && accountId) {
      const podMatch: any = { name: { _eq: podName }, type: { _eq: 'Pod' }, account: { _eq: accountId } };
      if (namespace) {
        podMatch.namespace = { _eq: namespace };
      }
      or.push(podMatch);
    }
    if (or.length === 0) {
      return [];
    }
    try {
      const formattedQuery = K8S_EVENT_SUBJECT_RESOURCES.replaceAll('__WHERE__', gqlStringify({ _or: or }));
      const response = await queryGraphQL(formattedQuery, 'getEventSubjectResources', {});
      return response?.data?.data?.cloud_resourses?.rows || [];
    } catch (error) {
      console.error(error);
      return [];
    }
  },
  async getClusterMetrices2({
    accountId,
    metric,
    startDate,
    endDate,
    dateUnit = 'day',
  }: {
    accountId?: string;
    resourceId?: string;
    metric?: string[];
    startDate?: Date;
    endDate?: Date;
    groupBy?: string[];
    limit: number;
    dateUnit: string;
  }) {
    if (accountId === 'demo' && metric && metric.includes('networkTransferBytes')) {
      const dashboardDemo = await getMockData('k8s-dashboard');
      return {
        data: dashboardDemo.network_groupings.data,
      };
    } else if (accountId === 'demo') {
      return {
        data: [],
      };
    }
    if (!accountId) {
      return {
        data: [],
      };
    }
    // The same defaults the PromQL implementation applied: a caller that omits the
    // range gets the last seven days rather than an empty chart.
    if (!startDate) {
      startDate = new Date();
      startDate.setDate(startDate.getDate() - 7);
    }
    if (!endDate) {
      endDate = new Date();
    }

    let steps = '1d';
    if (dateUnit == 'week') {
      steps = '1w';
    } else if (dateUnit == 'month') {
      steps = '30d';
    }
    try {
      // One request, by key, naming no provider — api-server resolves the account's
      // backend and builds the native query.
      //
      // `step` sizes the window the network keys count bytes over, which is the
      // bucket these tiles chart. `step_interval` asks for the point spacing, and is
      // sent because that is what it means — but measured against the agent-backed
      // Prometheus path it changes nothing: a 7-day range returns ~1,965 points
      // whether it is omitted, 1h or 24h. The series therefore arrives at the
      // provider's own resolution, exactly as it did before this migration, and the
      // chart buckets it the same way it always has.
      const keyFor: Record<string, string[]> = {
        networkReceiveBytes: ['network_receive_bytes_increase'],
        networkTransferBytes: ['network_transmit_bytes_increase'],
        cpu: ['cpu_usage_trend', 'cpu_total'],
        memory: ['mem_usage_trend', 'mem_total'],
      };
      const wanted = new Set<string>();
      if (metric?.includes('networkReceiveBytes')) keyFor.networkReceiveBytes.forEach((k) => wanted.add(k));
      if (metric?.includes('networkTransferBytes')) keyFor.networkTransferBytes.forEach((k) => wanted.add(k));
      if (metric?.includes('cpu')) keyFor.cpu.forEach((k) => wanted.add(k));
      if (metric?.includes('memory')) keyFor.memory.forEach((k) => wanted.add(k));

      const CLUSTER_METRICS_UTILISATION = `
    query MetricsQueryUtilisation($jsonFilter: jsonb!, $accountId: String!, $startTime: Float!, $endTime: Float!, $step: Int, $stepInterval: Int) {
      metrics_aggregate_utilisation(request: {account_id: $accountId, request: $jsonFilter, end_time: $endTime, start_time: $startTime, step: $step, step_interval: $stepInterval}) {
        results
      }
    }
    `;

      const bucketSeconds = promStepToSeconds(steps);
      const response = await queryGraphQL(CLUSTER_METRICS_UTILISATION, 'MetricsQueryUtilisation', {
        accountId,
        startTime: startDate.getTime(),
        endTime: endDate.getTime(),
        step: bucketSeconds,
        stepInterval: bucketSeconds,
        jsonFilter: { metrics: Array.from(wanted) },
      });

      const results = response?.data?.data?.metrics_aggregate_utilisation?.results || [];
      const timestamps = new Set<number>();
      const valuesFor = (key: string) => {
        const series = results.find((r: any) => r.query_key === key)?.payload?.[0];
        const values = new Map<number, number>();
        if (!series?.timestamps) return values;
        series.timestamps.forEach((timestamp: number, index: number) => {
          const value = parseFloat(series.values?.[index]);
          if (Number.isFinite(timestamp) && Number.isFinite(value)) {
            timestamps.add(timestamp);
            values.set(timestamp, value);
          }
        });
        return values;
      };
      const rx = valuesFor('network_receive_bytes_increase');
      const tx = valuesFor('network_transmit_bytes_increase');
      const cpuUsed = valuesFor('cpu_usage_trend');
      const cpuTotal = valuesFor('cpu_total');
      const memUsed = valuesFor('mem_usage_trend');
      const memTotal = valuesFor('mem_total');

      // Providers can return different timestamps for each series, even for usage and capacity.
      const result = [...timestamps]
        .sort((a, b) => a - b)
        .flatMap((timestamp) => {
          const row = { timestamp: formatDateTime(timestamp), account_id: accountId };
          const response = [];
          if (metric?.includes('networkTransferBytes') && tx.has(timestamp)) {
            response.push({ ...row, metric: 'networkTransferBytes', avg_value: tx.get(timestamp) });
          }
          if (metric?.includes('networkReceiveBytes') && rx.has(timestamp)) {
            response.push({ ...row, metric: 'networkReceiveBytes', avg_value: rx.get(timestamp) });
          }
          if (metric?.includes('cpu') && (cpuUsed.has(timestamp) || cpuTotal.has(timestamp))) {
            response.push({ ...row, avg_cpu_used_node: cpuUsed.get(timestamp) ?? null, total_cpu_allocatable: cpuTotal.get(timestamp) ?? null });
          }
          if (metric?.includes('memory') && (memUsed.has(timestamp) || memTotal.has(timestamp))) {
            response.push({
              ...row,
              avg_memory_used_node: memUsed.get(timestamp) ?? null,
              total_memory_allocatable: memTotal.get(timestamp) ?? null,
            });
          }
          return response;
        });
      return {
        data: {
          cloud_resource_metrics_groupings: result,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getMetrices({
    accountId,
    resourceId,
    metric,
    startDate,
    endDate,
    groupBy = ['tenant_id', 'account_id', 'timestamp'],
    limit = 100,
    dateUnit = 'day',
  }: {
    accountId?: string;
    resourceId?: string;
    metric?: string[];
    startDate?: Date;
    endDate?: Date;
    groupBy?: string[];
    limit: number;
    dateUnit: string;
  }) {
    if (accountId === 'demo' && metric && metric.includes('networkTransferBytes')) {
      const dashboardDemo = await getMockData('k8s-dashboard');
      return {
        data: dashboardDemo.network_groupings.data,
      };
    } else if (accountId === 'demo') {
      return {
        data: [],
      };
    }
    try {
      const where: any = {};
      if (accountId) {
        where['account_id'] = { _eq: accountId };
      }
      if (resourceId) {
        where['resource_id'] = { _eq: resourceId };
      }
      if (metric) {
        where['metric'] = { _in: metric };
      }
      if (startDate && endDate) {
        where['timestamp'] = { _between: { _gte: startDate.toISOString(), _lte: endDate.toISOString() } };
      } else if (startDate) {
        where['timestamp'] = { _gte: startDate.toISOString() };
      } else if (endDate) {
        where['timestamp'] = { _lte: endDate.toISOString() };
      }

      let query = K8S_METRICS_GROUPINGS.replaceAll('__WHERE__', gqlStringify(where));
      query = query.replaceAll('__GROUPBY__', gqlStringify(`{${groupBy.join(',')}}`));
      const response = await queryGraphQL(query, 'MetricsGroupings', {
        limit: limit || 100,
        dateUnit: dateUnit || 'day',
      });
      return {
        data: {
          cloud_resource_metrics_groupings: response?.data?.data?.cloud_resource_metrics_groupings?.rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sMetrices({
    accountId,
    workloadFqdn,
    workloadType,
    podFqdn,
    resourceId,
    namespaceName,
    nodeName,
    startDate,
    endDate,
    isTrend = false,
    limit = 100,
    dateUnit = 'day',
    columns,
  }: {
    accountId?: string;
    workloadFqdn?: string | string[];
    workloadType?: string[];
    podFqdn?: string[];
    resourceId?: string | string[];
    namespaceName?: string | string[];
    nodeName?: string | string[];
    startDate?: Date;
    endDate?: Date;
    isTrend?: boolean;
    limit: number;
    dateUnit: string;
    columns?: string[];
  }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            k8s_pod_groupings: [],
          },
        };
      }
      const where: any = {};
      const groupBy = ['tenant_id'];

      if (accountId) {
        where['account_id'] = { _eq: accountId };
        groupBy.push('account_id');
      }
      if (resourceId) {
        if (Array.isArray(resourceId)) {
          where['resource_id'] = { _in: resourceId };
        } else {
          where['resource_id'] = { _eq: resourceId };
        }
        groupBy.push('resource_id');
      }
      if (workloadFqdn) {
        if (Array.isArray(workloadFqdn)) {
          where['workload_fqdn'] = { _in: workloadFqdn };
        } else {
          where['workload_fqdn'] = { _eq: workloadFqdn };
        }
        groupBy.push('namespace_name');
        groupBy.push('workload_name');
      }
      if (podFqdn) {
        if (Array.isArray(podFqdn)) {
          where['pod_fqdn'] = { _in: podFqdn };
        } else {
          where['pod_fqdn'] = { _eq: podFqdn };
        }
        groupBy.push('namespace_name');
        groupBy.push('pod_name');
      }
      if (workloadType) {
        if (Array.isArray(workloadType)) {
          where['workload_type'] = { _in: workloadType };
        } else {
          where['workload_type'] = { _eq: workloadType };
        }
        groupBy.push('workload_type');
      }
      if (namespaceName) {
        if (Array.isArray(namespaceName)) {
          where['namespace_name'] = { _in: namespaceName };
        } else {
          where['namespace_name'] = { _eq: namespaceName };
        }
        groupBy.push('namespace_name');
      }
      if (nodeName) {
        if (Array.isArray(nodeName)) {
          where['node_name'] = { _in: nodeName };
        } else {
          where['node_name'] = { _eq: nodeName };
        }
        groupBy.push('node_name');
      }

      if (isTrend) {
        groupBy.push('timestamp');
      }

      const last7Days = getStartOfDay(new Date());
      last7Days.setDate(last7Days.getDate() - 7);
      startDate = startDate || getStartOfDay(last7Days);
      endDate = endDate || getEndOfDay(new Date());

      if (startDate && endDate) {
        where['timestamp'] = { _between: { _gte: startDate.toISOString(), _lte: endDate.toISOString() } };
      } else if (startDate) {
        where['timestamp'] = { _gte: startDate.toISOString() };
      } else if (endDate) {
        where['timestamp'] = { _lte: endDate.toISOString() };
      }

      const metricColumns = Array.isArray(columns) && columns.length ? K8S_METRIC_COLUMNS.filter((c) => columns.includes(c)) : K8S_METRIC_COLUMNS;
      let query = K8S_POD_GROUPINGS.replaceAll('__WHERE__', gqlStringify(where));
      query = query.replaceAll('__METRIC_COLUMNS__', metricColumns.join(' '));
      query = query.replaceAll('__GROUPBY__', gqlStringify(`{${groupBy.join(',')}}`));
      query = query.replaceAll('__ADDITIONAL_COLUMNS__', `${groupBy.join(' ')}`);
      const response = await queryGraphQL(query, 'PodGroupings', {
        limit: limit || 100,
        dateUnit: dateUnit || 'day',
      });
      return {
        data: {
          k8s_pod_groupings: response?.data?.data?.k8s_pod_groupings?.rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getInsights(accountId: string[], source: string[], resource_ids: string[]) {
    try {
      const where: any = { status: { _neq: 'CLOSED' } };
      if (accountId && accountId.length > 0) {
        where['account_id'] = { _in: accountId };
      }

      if (source) {
        where['source'] = { _in: source };
      }
      if (resource_ids.length > 0) {
        where['resource_id'] = { _in: resource_ids };
      }
      const query = GET_K8s_INSIGHTS.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(query, 'GetK8sInsights');
      return {
        data: parseInsightJsonFields(response?.data?.data?.insights_list?.rows),
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async singleConfigAuotPilot(data?: any) {
    const response = await queryGraphQL(SINGLE_CONFIG_AUTO_PILOT, 'singleConfigAuotPilot', {
      data: data,
    });
    return {
      data: response?.data?.data?.autopilot_insert_one?.id,
      errors: response?.data?.errors,
    };
  },

  async getReplicaRightSizingData(account: string, namespace: string, deployment: string) {
    if (account === 'demo') {
      return {
        data: null,
        error: null,
      };
    }
    const response = await queryGraphQL(REPLICA_RIGHT_SIZING_SINGLE_WORKLOAD, 'getMetricFromML', {
      account: account,
      deployment: deployment,
      namespace: namespace,
    });
    return {
      data: response?.data?.data?.get_metrics_from_ml,
      error: response?.data?.error,
    };
  },
  async listCurrentReplicaByResourceIds(ids: string[]) {
    const formattedQuery = GET_CURRENT_REPLICA_BY_IDS.replaceAll('__WHERE__', gqlStringify({ id: { _in: ids } }));
    const response = await queryGraphQL(formattedQuery, 'GetCurrentReplicaByResourceIds', {});
    const rows = (response?.data?.data?.cloud_resourses?.rows || []).map((row: any) => {
      const meta = typeof row.meta === 'string' ? safeJSONParse(row.meta) : row.meta;
      return {
        ...row,
        total_pods: meta?.total_pods,
        namespace: meta?.namespace,
      };
    });
    return {
      data: rows,
      errors: response?.data?.errors,
    };
  },
  /**
   * Get event filter values using consolidated API
   * Fetches multiple filter types in a single request for better performance
   */
  async getEventFilterValues(params: {
    accountId?: string;
    filterTypes: string[];
    startTime?: string;
    endTime?: string;
    timeColumn?: 'created_at' | 'starts_at';
    limit?: number;
  }) {
    if (params.accountId === 'demo') {
      return {
        data: { event_get_filter_values: { filters: [], account_id: null } },
      };
    }

    const query = `
      query GetEventFilterValues($request: EventFilterValuesRequest!) {
        event_get_filter_values(request: $request) {
          filters {
            filter_type
            values {
              value
            }
            total
          }
          account_id
        }
      }
    `;

    try {
      const response = await queryGraphQL(query, 'GetEventFilterValues', {
        request: {
          account_id: params.accountId || null,
          filter_types: params.filterTypes,
          start_time: params.startTime || null,
          end_time: params.endTime || null,
          time_column: params.timeColumn || null,
          limit: params.limit || null,
        },
      });
      return {
        data: response?.data?.data?.event_get_filter_values,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.log('failed to get event filter values', error);
      return { data: null, errors: [error] };
    }
  },
  async getKnowledgeBase(ruleName: string) {
    try {
      const response = await queryGraphQL(GET_KNOWLEDGE_BASE, 'GetKnowledgeBase', {
        rulename: ruleName,
      });
      return {
        data: response?.data?.data?.knowledge_base_v2?.rows,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.log('Failed to fetch knowledgeb base', error);
      return error;
    }
  },
  async getAllK8sNamespaces() {
    try {
      const response = await queryGraphQL(GET_NAMESPACES, 'GetK8sNamespaces', {});
      return {
        data: response?.data?.data?.k8s_namespaces?.rows,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.log('failed to fetch namespaces', error);
      return error;
    }
  },
  async getAllK8sWorkload(query: any = {}) {
    if (query.accountId == 'demo' || query.account_id == 'demo' || query.cloud_account_id == 'demo') {
      return {
        data: [],
      };
    }
    query = query || {};
    const where = [];
    if (query.accountId || query.account_id || query.cloud_account_id) {
      where.push({ account_id: { _eq: query.accountId || query.account_id || query.cloud_account_id } });
    }
    if (query.namespaceName || query.namespace_name || query.namespace) {
      if (Array.isArray(query.namespaceName || query.namespace_name || query.namespace)) {
        where.push({ namespace: { _in: query.namespaceName || query.namespace_name || query.namespace } });
      } else {
        where.push({ namespace: { _eq: query.namespaceName || query.namespace_name || query.namespace } });
      }
    }
    if (query.workloadName || query.workload_name || query.name) {
      where.push({ name: { _ilike: '%' + (query.workloadName || query.workload_name) + '%' } });
    }
    if (query.workloadType || query.workload_type || query.kind) {
      if (Array.isArray(query.workloadType) || Array.isArray(query.workload_type) || Array.isArray(query.kind)) {
        where.push({ kind: { _in: query.workloadType || query.workload_type || query.kind } });
      } else {
        where.push({ kind: { _eq: query.workloadType || query.workload_type || query.kind } });
      }
    } else {
      where.push({ kind: { _neq: 'ReplicaSet' } });
    }
    if (query.resource_ids) {
      where.push({ resource_id: { _in: query.resource_ids } });
    }

    let isActive = query.isActive || query.is_active;
    if (isActive === undefined || isActive === null) {
      isActive = true;
    }
    if ('allow_in_active_pod' in query && query.allow_in_active_pod) {
      // Do nothing, as we're allowing inactive pods
    } else {
      where.push({ is_active: { _eq: isActive } });
    }

    const formattedQuery = LIST_ALL_WORKLOADS.replaceAll('__WHERE__', gqlStringify({ _and: where }));

    const response = await queryGraphQL(formattedQuery, 'ListAllWorkloads', {});

    return {
      data: response?.data?.data?.k8s_workloads?.rows,
    };
  },
  async generateAiRecommendation(accountId: string, eventId: string, recommendationType: string, regenerate?: boolean) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(GENEREATE_AI_RECOMMENDATION, 'GenerateAIRecommendation', {
      accountId: accountId,
      eventId: eventId,
      recommendationType: recommendationType,
      regenerate: regenerate || false,
    });
    return response?.data?.data?.generate_ai_recommendation?.data || parseHttpResponseBodyMessage(response?.data);
  },
  async generateRemediation(
    accountId: string,
    eventId: string,
    context: string,
    availableArtifacts: string[] = [],
    // The event's alert rule and which changes the plan may propose to it.
    alertRule: Record<string, unknown> | null = null
  ) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(AI_REMEDIATION_GENERATE, 'AiRemediationGenerate', {
      accountId,
      eventId,
      context,
      availableArtifacts,
      alertRule,
    });
    return response?.data?.data?.ai_remediation_generate?.data;
  },
  async askRemediationPlan({
    accountId,
    eventId,
    mode,
    reasons = [],
    note = '',
  }: {
    accountId: string;
    eventId: string;
    mode: 'plan' | 'recheck' | 'replan';
    reasons?: string[];
    note?: string;
  }) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(AI_GENERATE_REMEDIATION_PLAN, 'AiGenerateRemediationPlan', {
      accountId,
      eventId,
      mode,
      reasons: reasons.length ? reasons : null,
      note: note || null,
    });
    // Throws with the server's reason (e.g. the 24 h plan cap), so the tab can show it.
    return unwrapGraphQL(response, 'Could not ask for the fix.')?.ai_generate_remediation_plan?.data;
  },
  // Resolves the event in the person's name, labelled with the run's verdict; throws with the server's reason.
  async confirmRemediationResolve({ accountId, eventId, runId }: { accountId: string; eventId: string; runId: string }) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(EVENTS_APPLY_REMEDIATION_RESOLVE, 'EventsApplyRemediationResolve', { accountId, eventId, runId });
    return unwrapGraphQL(response, 'Could not resolve the event.')?.events_apply_remediation_resolve;
  },
  async listAlertPlaybooks(accountId: string) {
    if (!accountId || accountId === 'demo') return { playbooks: [], can_edit: false };
    const response = await queryGraphQL(AI_LIST_ALERT_PLAYBOOKS, 'AiListAlertPlaybooks', { accountId });
    return unwrapGraphQL(response, 'Could not read the playbooks.')?.ai_list_alert_playbooks?.data;
  },
  // ref: { eventId } (adds what that event changed) or { key }.
  async getAlertPlaybook(accountId: string, ref: { eventId?: string; key?: string }) {
    if (accountId === 'demo' || (!ref?.eventId && !ref?.key)) return null;
    const response = await queryGraphQL(AI_GET_ALERT_PLAYBOOK, 'AiGetAlertPlaybook', { accountId, eventId: ref.eventId, key: ref.key });
    return unwrapGraphQL(response, 'Could not read the playbook.')?.ai_get_alert_playbook?.data;
  },
  // part: 'findings' | 'data_guide' | 'checks' | 'fixes'; op: 'edit' (text, and verify for a finding), 'mark_wrong' (reason) or
  // 'undo'. version is the playbook version the person read; the server refuses a change against a newer one.
  async updateAlertPlaybookItem({
    accountId,
    eventId,
    playbookKey,
    part,
    itemId,
    op,
    text,
    verify,
    reason,
    version,
  }: {
    accountId: string;
    eventId?: string;
    playbookKey?: string;
    part: 'findings' | 'data_guide' | 'checks';
    itemId: string;
    op: 'edit' | 'mark_wrong' | 'undo';
    text?: string;
    verify?: string;
    reason?: string;
    version: number;
  }) {
    const response = await queryGraphQL(AI_UPDATE_ALERT_PLAYBOOK_ITEM, 'AiUpdateAlertPlaybookItem', {
      accountId,
      eventId,
      key: playbookKey,
      part,
      itemId,
      op,
      text,
      verify,
      reason,
      version,
    });
    return unwrapGraphQL(response, 'Could not change the playbook.')?.ai_update_alert_playbook_item?.data;
  },
  async getRemediation(accountId: string, eventId: string) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(AI_REMEDIATION_GET, 'AiRemediationGet', {
      accountId,
      eventId,
    });
    return response?.data?.data?.ai_remediation_get?.data;
  },
  async executeRemediationCommand(
    accountId: string,
    command: string,
    eventId?: string,
    configName?: string,
    slot?: string,
    // The action's execute command, sent on a verify run so the server can attach the result to the
    // attempt it checked rather than filing it as an attempt of its own.
    executeCommand?: string,
    // The plan action, sent with slot "manual" or "decline" to name a step.
    action?: string,
    // acknowledgeUnknown: the person confirmed that the last run of this command, whose outcome is unknown,
    // may have run. planVersion: the plan version the person reviewed; every decision carries it.
    // reason: the person's optional reason for declining.
    opts: { acknowledgeUnknown?: boolean; planVersion?: string; reason?: string } = {}
  ) {
    if (accountId === 'demo') return null;
    const response = await queryGraphQL(AI_REMEDIATION_EXECUTE, 'AiRemediationExecute', {
      accountId,
      eventId: eventId || null,
      command,
      configName: configName || null,
      slot: slot || null,
      executeCommand: executeCommand || null,
      action: action || null,
      acknowledgeUnknown: opts.acknowledgeUnknown || null,
      planVersion: opts.planVersion || null,
      reason: opts.reason || null,
    });
    // Throws with the server's reason on a rejected request (a 400), so the panel can show it.
    return unwrapGraphQL(response, 'Remediation request failed.')?.ai_remediation_execute?.data;
  },
  async scanImage({ accountId, namespace, workloadName }: { accountId: string; namespace: string; workloadName: string }) {
    if (accountId === 'demo') return null;
    const SCAN_IMAGE = `
      mutation ScanImage($accountId: String!, $namespace: String!, $workload: String!){
        security_scan_image(object:{
          account_id:$accountId,
          namespace:$namespace,
          workload:$workload
        }){
          data
        }
      }
    `;
    const response = await queryGraphQL(SCAN_IMAGE, 'ScanImage', {
      accountId: accountId,
      namespace: namespace,
      workload: workloadName,
    });
    return response;
  },
  async getIssueEventCounts(
    query: any = {},
    cols: Array<string> = [
      'subject_type',
      'subject_name',
      'subject_namespace',
      'starts_at',
      'title',
      'finding_type',
      'cluster',
      'evidences',
      'status',
      'aggregation_key',
      'priority',
    ]
  ) {
    try {
      const filterParams: any = {};
      query = Object.fromEntries(Object.entries(query).filter(([_key, value]) => value !== '__ALL__'));
      if (query?.account_id) {
        if (Array.isArray(query['account_id'])) {
          filterParams['account_id'] = { _in: query['account_id'] };
        } else {
          filterParams['account_id'] = { _eq: query['account_id'] };
        }
      }
      if (query?.subject_namespace) {
        if (Array.isArray(query['subject_namespace'])) {
          filterParams['subject_namespace'] = { _in: query['subject_namespace'] };
        } else {
          filterParams['subject_namespace'] = { _eq: query['subject_namespace'] };
        }
      }
      if (query?.subject_type) {
        if (Array.isArray(query['subject_type'])) {
          filterParams['subject_type'] = { _in: query['subject_type'] };
        } else {
          filterParams['subject_type'] = { _eq: query['subject_type'] };
        }
      }
      if (query?.subject_name) {
        if (Array.isArray(query['subject_name'])) {
          filterParams['subject_name'] = { _in: query['subject_name'] };
        } else {
          filterParams['subject_name'] = { _like: query['subject_name'] + '%' };
        }
      }
      if (query?.cluster) {
        if (Array.isArray(query['cluster'])) {
          filterParams['cluster'] = { _in: query['cluster'] };
        } else {
          filterParams['cluster'] = { _eq: query['cluster'] };
        }
      }
      if (query?.title) {
        if (Array.isArray(query['title'])) {
          filterParams['title'] = { _in: query['title'] };
        } else {
          filterParams['title'] = { _eq: query['title'] };
        }
      }
      if (query?.finding_type) {
        if (Array.isArray(query['finding_type'])) {
          filterParams['finding_type'] = { _in: query['finding_type'] };
        } else {
          filterParams['finding_type'] = { _eq: query['finding_type'] };
        }
      }
      if (query?.aggregation_key) {
        if (Array.isArray(query['aggregation_key'])) {
          filterParams['aggregation_key'] = { _in: query['aggregation_key'] };
        } else {
          filterParams['aggregation_key'] = { _eq: query['aggregation_key'] };
        }
      }
      if (query?.priority) {
        if (Array.isArray(query['priority'])) {
          filterParams['priority'] = { _in: query['priority'] };
        } else {
          filterParams['priority'] = { _eq: query['priority'] };
        }
      }
      if (query?.status) {
        if (Array.isArray(query['status'])) {
          filterParams['status'] = { _in: query['status'] };
        } else {
          filterParams['status'] = { _eq: query['status'] };
        }
      }
      if (query?.resource_id) {
        if (Array.isArray(query['resource_id'])) {
          filterParams['resource_id'] = { _in: query['resource_id'] };
        } else {
          filterParams['resource_id'] = { _eq: query['resource_id'] };
        }
      }
      if (query?.resource_ids) {
        filterParams['resource_id'] = { _in: query.resource_ids };
      }

      const endDate = query.end_date || query.endDate || getEndOfMonth(new Date());
      const startDate = query.start_date || query.startDate || getStartOfMonth(new Date());

      filterParams['_and'] = [{ starts_at: { _gte: startDate.toISOString() } }, { starts_at: { _lte: endDate.toISOString() } }];

      let queryStr = ISSUE_EVENT_COUNT;

      queryStr = queryStr.replaceAll('__WHERE__', gqlStringify(filterParams));
      queryStr = queryStr.replaceAll('__COLS__', cols.join(' '));
      const response = await queryGraphQL(queryStr, 'IssueEventCount', {});
      return response?.data?.data?.event_groupings_v2?.rows ?? [];
    } catch (error) {
      console.log('Your Error is for IssueEventCount', error);
      return error;
    }
  },
  async getK8sNamespacesList(accountId: string | string[]) {
    if (accountId === 'demo') {
      return {
        data: {
          namespaces: [],
        },
      };
    }
    const query: any = {};
    query.is_active = { _eq: true };
    if (Array.isArray(accountId)) {
      query.account_id = { _in: accountId };
    } else {
      query.account_id = { _eq: accountId };
    }
    const response = await queryGraphQL(LIST_NAMESPACES.replaceAll('__WHERE__', gqlStringify(query)), 'ListNamespaces', {
      limit: 1000,
    });
    const data = response?.data?.data?.k8s_namespaces_v2?.rows || [];
    return data;
  },
  async getK8sResourceCost(query: any) {
    const where: any = {};

    if (query?.cloudProvider) {
      where.cloud_provider = { _eq: query.cloudProvider };
    }
    if (query?.resourceType) {
      where.resource_type = { _eq: query.resourceType };
    }
    if (query?.resourceRegion) {
      where.resource_region = { _eq: query.resourceRegion };
    }

    const response = await queryGraphQL(GET_K8S_RESOURCE_COST.replaceAll('__WHERE__', gqlStringify(where)), 'get_k8s_resource_cost');
    return {
      data: response?.data?.data,
      error: response?.data?.errors,
    };
  },
  async getNodeInfographics(query: any) {
    if (query.accountId === 'demo') {
      return {
        data: {
          data: {
            full_nodes: {
              aggregate: { count: 0 },
              nodes: [],
            },
          },
        },
        error: null,
      };
    }
    const where1: any = {};
    where1.cloud_account_id = { _eq: query.accountId };
    where1.is_active = { _eq: true };

    const GET_NODE_INFOGRAPHICS = `
    query NodeInfographics {
      full_nodes_aggregate: k8s_nodes_groupings_v2(where: __WHERE1__) {
        rows {
          count
        }
      }
      full_nodes: k8s_nodes_v2(where: __WHERE1__) {
        rows {
          meta
          node_type
          node_flavor
        }
      }
    }
    `;
    const response = await queryGraphQL(GET_NODE_INFOGRAPHICS.replaceAll('__WHERE1__', gqlStringify(where1)), 'NodeInfographics');
    const rawData = response?.data?.data;
    const count = rawData?.full_nodes_aggregate?.rows?.[0]?.count || 0;
    const nodes = (rawData?.full_nodes?.rows || []).map((node: any) => ({
      ...node,
      meta: typeof node.meta === 'string' ? safeJSONParse(node.meta) : node.meta,
    }));
    return {
      data: {
        data: {
          data: {
            full_nodes: {
              aggregate: { count },
              nodes,
            },
          },
        },
      },
      error: response?.data?.errors,
    };
  },
  async generateRCA(eventId: string, accountId: string, generate = false, regenerate = false) {
    try {
      if (accountId === 'demo') return null;
      const query = `
        query getRcaForEvent($account_id:String!, $event_id:String!, $generate: Boolean!, $regenerate: Boolean!) {
          ai_get_rca(account_id: $account_id, event_id: $event_id, generate: $generate, regenerate: $regenerate) {
            data
          }
        }
 `;
      const response = await queryGraphQL(query, 'getRcaForEvent', {
        account_id: accountId,
        event_id: eventId,
        generate: generate,
        regenerate: regenerate,
      });
      return response?.data?.data?.ai_get_rca?.data || null; // Return null if no data
    } catch (error) {
      console.error('Error generating RCA:', error);
      return null; // Return null in case of error
    }
  },
  async listFrameworkResources(accountId: string, frameworks: string[], status = '') {
    try {
      if (accountId === 'demo') return [];
      const CLOUD_RESOURCE_ATTRIBUTES = `
        query CloudResourceAttributes {
            cloud_resource_attributes: cloud_resource_attributes_v2(where: __WHERE__){
              rows {
                name
                value
                resource_uuid
                resource_arn
                resource_name
                resource_type
                resource_meta
                resource_status
                resource_created_at
                resource_updated_at
              }
            }
          }
    `;
      const query: any = {};
      query.account_id = { _eq: accountId };
      query.name = { _ilike: 'framework%' };
      if (frameworks) {
        query.value = { _in: frameworks };
      }
      const response = await queryGraphQL(CLOUD_RESOURCE_ATTRIBUTES.replace('__WHERE__', gqlStringify(query)), 'CloudResourceAttributes', {});
      const rows = response?.data?.data?.cloud_resource_attributes?.rows || [];
      // Transform to match original nested structure for backward compatibility
      const transformed = rows
        .filter((row: any) => {
          if (status) {
            const isActive = row.resource_status === 'active' || row.resource_status === 'Active';
            return status === 'Active' ? isActive : !isActive;
          }
          return true;
        })
        .map((row: any) => {
          const meta = typeof row.resource_meta === 'string' ? safeJSONParse(row.resource_meta) : row.resource_meta;
          return {
            name: row.name,
            value: row.value,
            cloud_resourse: {
              id: row.resource_uuid,
              arn: row.resource_arn,
              name: row.resource_name,
              type: row.resource_type,
              namespace: meta?.namespace,
              created_at: row.resource_created_at,
              updated_at: row.resource_updated_at,
              status: row.resource_status,
            },
          };
        });
      return transformed;
    } catch (error) {
      console.error('Error checking cloud_resource_attributes:', error);
      return []; // Return empty array in case of error
    }
  },
  async tracesServiceMap(data: any) {
    const SERVICE_MAP_VIA_TRACES = `
    mutation ServiceMapViaTraces {
      traces_get_service_map(request: __WHERE__) {
        data {
          labels
          applications {
            Id {
              kind
              name
              namespace
            }
            Instances {
              Id {
                kind
                name
                namespace
              }
              IsFailed
            }
            Downstreams {
              Id
              RequestCount
              FailureCount
              BytesReceived
              BytesSent
              DrillDown {
                error_types
                failed_trace_ids
                filter_hints {
                  protocol
                  span_attribute_filters
                  source_service
                  target_service
                }
                http_status_codes
                operations
                sample_trace_ids
                time_range {
                  end_time
                  start_time
                }
              }
              Latency
              Protocol
              Stats
              Status
              Weight
            }
            Upstreams {
              Id
              DrillDown {
                filter_hints {
                  target_service
                  span_attribute_filters
                  source_service
                  protocol
                }
                time_range {
                  end_time
                  start_time
                }
                failed_trace_ids
                sample_trace_ids
                error_types
                http_status_codes
                operations
              }
              RequestCount
              BytesReceived
              BytesSent
              FailureCount
              Latency
              Protocol
              Stats
              Status
              Weight
            }
            Category {
              category
            }
            CPUThrottlingTime
            DesiredInstances
            FailedInstances
            HealthReason
            Indicators
            IsHealthy
            Labels
            OOMKills
            Restarts
            Status
            Type
            VolumeSize
            VolumeUsed
          }
        }
      }
    }
    `;
    if (data.accountId === 'demo') return null;
    const query: any = {};
    query.account_id = data.accountId;
    if (data.namespace) {
      query.workload_namespace = data.namespace;
    }
    if (data.workloadName) {
      query.workload_name = data.workloadName;
    }
    if (data.start_time) {
      query.start_time = data.start_time;
    }
    if (data.end_time) {
      query.end_time = data.end_time;
    }
    if (Array.isArray(data.label_filter) && data.label_filter.length > 0) {
      query.label_filter = data.label_filter;
    }
    const response = await queryGraphQL(SERVICE_MAP_VIA_TRACES.replace('__WHERE__', gqlStringify(query)), 'ServiceMapViaTraces', {});
    return response;
  },

  async getResourceAttributes(resourceId: string) {
    try {
      const formattedQuery = GET_RESOURCE_ATTRIBUTES.replaceAll('__WHERE__', gqlStringify({ resource_id: { _eq: resourceId } }));
      const response = await queryGraphQL(formattedQuery, 'GetResourceAttributes', {});
      return response?.data?.data?.cloud_resource_attributes?.rows || [];
    } catch (error) {
      console.error('Error fetching resource attributes:', error);
      return [];
    }
  },

  async triggerCloudSync(accountId: string) {
    try {
      if (accountId === 'demo') {
        return { data: null, errors: null };
      }
      const response = await queryGraphQL(TRIGGER_CLOUD_ACCOUNT_SYNC, 'TriggerCloudAccountSync', {
        account_id: accountId,
      });
      return { data: response?.data?.data?.accounts_sync, errors: response?.data?.errors };
    } catch (error) {
      console.error('Error triggering cloud sync:', error);
      throw error;
    }
  },

  async relayForwardRequest(input: { body: Record<string, any>; no_sinks?: boolean; cache?: boolean; track_history?: boolean }) {
    if (input.body?.account_id === 'demo') {
      const relayDemo = await getMockData('k8s-relay');
      const actionName = input.body.action_name;
      const actionParams = input.body.action_params;
      if (actionName === 'service_map') {
        return { data: relayDemo['service_map']?.data, errors: null };
      } else if (actionName === 'query_loki') {
        return { data: relayDemo['log_query']?.data, errors: null };
      } else if (actionName === 'prometheus_enricher' && actionParams?.promql_query?.includes('container_log_messages_total')) {
        return { data: relayDemo['log_groups']?.data, errors: null };
      } else if (actionName === 'prometheus_enricher' && actionParams?.promql_query?.includes('container_sensitive_log_messages_total')) {
        return { data: relayDemo['container_sensitive_log_messages_total']?.data, errors: null };
      } else if (actionName === 'prometheus_enricher') {
        return { data: relayDemo['prometheus_enricher']?.data, errors: null };
      } else if (actionName === 'prometheus_labels') {
        return { data: relayDemo['prometheus_labels']?.data, errors: null };
      } else if (actionName === 'get_silences') {
        return { data: relayDemo['get_silences']?.data, errors: null };
      } else if (actionName === 'get_resource' && actionParams?.resource_type === 'services') {
        return { data: relayDemo['k8s_services']?.data, errors: null };
      } else if (actionName === 'get_resource' && actionParams?.resource_type === 'persistentvolumeclaims') {
        return { data: relayDemo['k8s_persistentvolumeclaims']?.data, errors: null };
      } else if (actionName === 'get_resource' && actionParams?.resource_type === 'persistentvolumes') {
        return { data: relayDemo['k8s_persistentvolumes']?.data, errors: null };
      } else if (actionName === 'get_resource' && actionParams?.resource_type === 'nodepools') {
        return { data: relayDemo['k8s_nodepools']?.data, errors: null };
      } else if (
        actionName === 'get_resource' &&
        (actionParams?.resource_type === 'ec2nodeclasses' || actionParams?.resource_type === 'aksnodeclasses')
      ) {
        return { data: relayDemo['k8s_ec2nodeclasses']?.data, errors: null };
      } else if (actionName === 'logs_enricher') {
        return { data: relayDemo['logs_enricher']?.data, errors: null };
      } else if (actionName === 'get_resource_yaml') {
        return { data: relayDemo['get_resource_yaml']?.data, errors: null };
      } else if (
        actionName === 'query_loki_labels' ||
        actionName === 'query_esindex_field' ||
        actionName === 'query_es_indices' ||
        actionName === 'query_grafana_loki_label_values' ||
        actionName === 'query_es'
      ) {
        return { data: relayDemo['query_autocomplete']?.data, errors: null };
      } else {
        return { data: null, errors: null };
      }
    }
    const response = await queryGraphQL(RELAY_FORWARD_REQUEST, 'RelayForwardRequest', {
      body: input.body,
      no_sinks: input.no_sinks,
      cache: input.cache,
      track_history: input.track_history,
    });
    return {
      data: response?.data?.data?.relay_forward_request?.data,
      errors: response?.data?.errors,
    };
  },

  async updateEventStatus(eventId: string, status: string, details: { reasonCode: string; reasonText?: string; evidenceUrl?: string }) {
    const response = await queryGraphQL(EVENT_UPDATE_STATUS, 'EventUpdateStatus', {
      event_id: eventId,
      status,
      reason_code: details.reasonCode,
      reason_text: details.reasonText,
      evidence_url: details.evidenceUrl,
    });
    return response?.data?.data?.event_update_status;
  },

  async getEventStatusChanges(eventIds: string[]) {
    if (!eventIds.length) return [];
    const response = await queryGraphQL(EVENT_GET_STATUS_CHANGE, 'EventGetStatusChange', {
      event_ids: eventIds,
    });
    return response?.data?.data?.event_get_status_change || [];
  },

  async upsertResourceAttributes(resourceId: string, accountId: string, attributes: { name: string; value: string }[]) {
    try {
      if (accountId === 'demo') {
        return { data: null, errors: null };
      }
      const objects = attributes.map((attr) => ({
        resource_id: resourceId,
        account_id: accountId,
        name: attr.name,
        value: attr.value,
        labels: '{}',
      }));
      const response = await queryGraphQL(UPSERT_RESOURCE_ATTRIBUTES, 'UpsertResourceAttributes', { objects });
      return response;
    } catch (error) {
      console.error('Error upserting resource attributes:', error);
      throw error;
    }
  },
};

export default apiKubernetes;
