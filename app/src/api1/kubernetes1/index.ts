import { escapeLikePattern, gqlStringify, queryGraphQL } from '@lib/HttpService';
import getMockData from '@api1/mock';
import cache from '@lib/cache';
import observability from '@api1/observability';
import { safeJSONParse, EXCLUDED_TRIAGE_AGGREGATION_KEYS } from 'src/utils/common';
import { memoryLimitedContainers } from '@components/k8s/common/cpuForecast';

// Event rule names are read for pickers and re-read often; five minutes keeps a
// newly created or renamed rule from being invisible for long without making the
// picker re-query on every render.
const EVENT_RULE_NAMES_TTL_SEC = 5 * 60;

export const GET_EVENT_RULES = `
query GetEventRules($limit: Int, $offset: Int) {
  event_rules_v2(where: __WHERE__, order_by: [{column: "updated_at", order: desc}], limit: $limit, offset: $offset) {
    rows {
      category
      alert
      annotations
      created_at
      duration
      enabled
      expr
      id
      is_editable
      labels
      severity
      source
      group
      name
      namespace
    }
  }
  event_rules_aggregate: event_rules_groupings_v2(where: __WHERE__) {
    rows {
      count
    }
  }
}
`;

export const GET_ALL_EVENT_RULE_NAMES = `
query GetAllEventRuleNames {
  event_rules_v2(where: __WHERE__) {
    rows {
      alert
    }
  }
}
`;

export const CREATE_ALERT_MANAGER = `
mutation CreateAlertManager {
  create_alert_manager_rule: alertmanager_create_rule(request: __REQUEST__) {
    response
  }
}
`;

export const UPDATE_ALERT_MANAGER = `
mutation UpdateAlertManagerRule {
  update_alert_manager_rule: alertmanager_update_rule(request: __REQUEST__) {
    response
  }
}
`;

export const GET_DISTINCT_DATA = `
query GetDistinctCategorySourceSeverity {
  distinct_category: event_rules_groupings_v2(columns: ["category"], column_transformations: [{expr: "distinct", name: "category"}], where: __WHERE__) {
    rows {
      category
    }
  }
  distinct_source: event_rules_groupings_v2(columns: ["source"], column_transformations: [{expr: "distinct", name: "source"}], where: __WHERE__) {
    rows {
      source
    }
  }
  distinct_severity: event_rules_groupings_v2(columns: ["severity"], column_transformations: [{expr: "distinct", name: "severity"}], where: __WHERE__) {
    rows {
      severity
    }
  }
}
`;

export const DISABLE_ALERT_MANAGER = `
mutation DisableAlertManagerRule {
  disable_alert_manager_rule: alertmanager_disable_rule(request: __REQUEST__) {
    response
  }
}
`;

export const GET_EVENT_RULE_CAPABILITIES = `
query GetEventRuleCapabilities {
  capabilities: eventrules_get_capabilities(request: __REQUEST__)
}
`;

export const UPDATE_EVENT_RULE_MUTE = `
mutation UpdateEventRuleMute {
  mute: eventrules_update_mute(request: __REQUEST__)
}
`;

export const GET_EVENT_ALERT_CONTROLS = `
query GetEventAlertControls {
  controls: eventrules_get_event_alert_controls(request: __REQUEST__)
}
`;

export const UPDATE_EVENT_MUTE = `
mutation UpdateEventMute {
  controls: eventrules_update_event_mute(request: __REQUEST__)
}
`;

export const APPLY_RULE_CHANGE = `
mutation ApplyRuleChange {
  result: eventrules_apply_rule_change(request: __REQUEST__)
}
`;

export interface EventRuleCapability {
  available: boolean;
  reason?: string;
  warning?: string;
}

export interface EventRuleCapabilities {
  rule_id: string;
  alert: string;
  source: string;
  target: string;
  enabled?: boolean;
  muted: boolean;
  // Workloads muted on their own from the investigation screen.
  muted_workloads?: number;
  operations: {
    edit_definition: EventRuleCapability;
    update_threshold: EventRuleCapability;
    update_duration: EventRuleCapability;
    disable_at_source: EventRuleCapability;
    mute: EventRuleCapability;
    pr: EventRuleCapability;
  };
}

export type EventMuteScopeName = 'workload' | 'rule';

export interface EventMuteScope {
  scope: EventMuteScopeName;
  namespace?: string;
  owner?: string;
  matched_7d: number;
  workloads_7d: number;
  muted: boolean;
  expires_at?: string | null;
}

export interface EventSuppression {
  rule_id: string;
  name: string;
  is_mute: boolean;
  mute_scope?: EventMuteScopeName;
  expires_at?: string | null;
}

// What the investigation screen can do about an event's alert.
export interface EventAlertControls {
  event_id: string;
  alert: string;
  source: string;
  rule: EventRuleCapabilities | null;
  rule_location?: { namespace: string; name: string; managed_by?: string };
  // The rule's expression and `for` when they can be changed from here.
  rule_definition?: { expr: string; duration: string; expr_normalized: string };
  scopes: EventMuteScope[];
  suppressions: EventSuppression[];
}

// The first GraphQL error message, so a rejected rule change shows the server's reason.
export const firstGraphQLError = (res: any): string | undefined =>
  res?.data?.errors?.[0]?.message || res?.data?.data?.errors?.[0]?.message || res?.response?.data?.errors?.[0]?.message;

export const LIST_ACC = `
query ListAcc($limit: Int, $offset: Int) {
  accounts_list(where: __WHERE__, order_by: [{column: "created_at", order: desc}] limit: $limit, offset: $offset) {
    rows {
      account_name
      account_number
      id
      created_at
      created_by
      created_by_name
      status
      account_env
      data
      cloud_account_attrs
      agents
    }
  }
  accounts_aggregate(where: __WHERE__){
    rows{
      count
    }
  }
}
`;

export const LIST_AWS_ACC = `
query ListAWSAcc {
  cloud_accounts: accounts_list(where: {cloud_provider: {_eq: "AWS"}}) {
    rows {
      account_name
      id
      created_at
      created_by
      created_by_name
      status
      account_number
    }
    status
    account_number
    account_access
  }
}
`;

export const LIST_GCP_ACC = `
query ListGCPAcc {
  cloud_accounts: accounts_list(where: {cloud_provider: {_eq: "GCP"}}) {
    rows {
      account_name
      id
      created_at
      created_by
      created_by_name
      account_number
      status
      cloud_account_attrs
    }
  }
}
`;

export const LIST_K8s_ACC_AGENT = `
query AccountAgentHealth {
  agent: agents_list_health(where: __WHERE__) {
    rows {
      cloud_account_id
      last_connected_at
      k8s_version
      version
      status
    }
  }
}
`;

// A cloud account's agent row is written by cloud-collector, not by an installed
// agent. connection_status is needed to tell whether the cost sync has reported
// yet — see listCloudAccountFirstSync.
export const LIST_CLOUD_ACC_FIRST_SYNC = `
query CloudAccountFirstSync {
  agent: agents_list_health(where: __WHERE__) {
    rows {
      cloud_account_id
      status
      status_message
      connection_status
    }
  }
}
`;

export const SLO_CREATE = `
mutation SLOCreate($data: SLOCreateRequest!) {
  slo_config_create(request: $data) {
    data {
      success
    }
  }
}
`;

export const WORKLOAD_SPEC = `
query WorkloadSpec {
  k8s_workloads_v2(where: __WHERE__, limit: 1) {
    rows {
      name
      meta
    }
  }
}
`;

// Its own query, not columns on the workload list: a column the deployed api-server
// lacks fails the whole request, and the list is not worth risking for a badge.
export const WORKLOAD_HPA = `
query WorkloadHpa {
  k8s_workloads_v2(where: __WHERE__, limit: 1) {
    rows {
      hpa
      hpa_status
    }
  }
}
`;

export const SLO_LIST = `
mutation SLOConfigList($data: SLOListRequest!) {
  slo_config_list(request: $data) {
    data {
      subject_kind
      namespace
      workload_name
      cloud_account_id
      config {
        enabled
        goal
        id
        name
        threshold
        container
      }
    }
  }
}
`;

export const SLO_UPDATE = `
mutation SLOUpdate($data: SLOUpdateRequest!) {
  slo_config_update(request: $data) {
    data {
      success
    }
  }
}
`;

export const SLO_DELETE = `
mutation SLODelete($data: SLODeleteRequest!) {
  slo_config_delete(request: $data) {
    data {
      success
    }
  }
}
`;

export const FORECAST = `
mutation Forecast($data: ForecastGenerateRequest!) {
  forecast_generate(request: $data) {
    data {
      status
      reason
      condition
      threshold_pct
      current_pct
      slope_pct_per_day
      eta_hours
      level
      per_pod_limit
      suggested_limit
      limit_unit
      container
      oom_restarts_6h
      evaluated_at
      daily {
        date
        value_pct
        per_pod_usage
        per_pod_limit
        projected
      }
    }
  }
}
`;

export const SLO_REPORT = `
query SLOReport {
  slo_report_v2(where: __WHERE__, order_by: [{column: "updated_at", order: desc}]) {
    rows {
      slo_config
      id
      error_budget_burn_rate
      cloud_account_id
      workload_name
      workload_namespace
      status
      events_count
      good_events_count
      bad_events_count
      config_id
      created_at
      updated_at
    }
  }
}
`;

export const AWS_CLOUD_FORMATION_URL = `
mutation AWSCloudFormation($object: AWSCloudFormationInput!) {
  aws_cloud_formation(object: $object) {
    url
    bucket_name
    external_id
    auto_detection_enabled
  }
}
`;

export const AWS_EVENTBRIDGE_ONBOARD = `
mutation AwsEventBridgeOnboard($object: AwsEventBridgeOnboardInput!) {
  aws_get_onboard_eventbridge_url(object: $object) {
    url
    external_id
  }
}
`;

export const CLOUD_UPDATE_CLOUDFORMATION_PERMISSIONS = `
mutation CloudUpdateCloudformationPermissions($object: CloudUpdateCloudformationPermissionsInput!) {
  cloud_update_cloudformation_permissions(object: $object) {
    url
    stack_name
    template_version
    latest_version
    needs_update
  }
}
`;

export const AZURE_EVENTGRID_ONBOARD = `
mutation AzureEventGridOnboard($object: AzureEventGridOnboardInput!) {
  azure_get_onboard_eventgrid_url(object: $object) {
    url
    external_id
    webhook_url
  }
}
`;

export const GET_SLO_CONFIGS = `
query GetSLOConfigs {
  slo_config_v2(where: __WHERE__) {
    rows {
      window
      workload_name
      workload_namespace
      goal
      cloud_account_id
      enabled
      id
      name
      threshold
      created_at
      updated_at
      last_forecast
      container
    }
  }
}
`;

export const K8s_WORKLOAD_KIND_COUNT = `
query K8sWorkloadKindCount($account_id: String) {
  workload_counts: k8s_workload_groupings_v2(where: {account_id: {_eq: $account_id}, is_active: {_eq: true}  __WHERE__}) {
    rows {
      count
      deployment_count
      statefulset_count
      daemonset_count
      replicaset_count
      job_count
      cronjob_count
      rollout_count
    }
  }
}
`;

export const K8s_EVENT_AGGREGATE = `
query EventAggregate {
  event_groupings_v2(where: __WHERE__) {
    rows {
      __COLS__
    }
  }
}
`;

export const K8s_WORKLOAD_MTD = `
query WorkloadGroupings {
  k8s_metrics_groupings_v2(where: __WHERE__, column_transformations: [{name: "timestamp", expr: "date_unit", args: ["day"]}]) {
    rows {
      cost
    }
  }
}
`;

export const TRIGGER_ANOMALY_EXECUTE = `
mutation TriggerAnomalyExecute($request: TriggerAnomalyExecuteRequest!) {
  anomaly_execute(request: $request) {
    status
    message
  }
}
`;

const FLIGHT_CHECK_QUERY = `
query FlightCheck($where: RecommendationWhereRequest) {
  recommendation: recommendations_list(where: $where) {
    rows {
      recommendation
      created_at
      updated_at
    }
  }
}`;

async function fetchFlightCheck(accountId: string, planId: string, ruleName: string) {
  try {
    if (accountId === 'demo') {
      return { data: { data: { recommendation: [] } } };
    }
    const where = {
      account_object_id: { _eq: planId },
      account_id: { _eq: accountId },
      rule_name: { _eq: ruleName },
    };
    const response = await queryGraphQL(FLIGHT_CHECK_QUERY, 'FlightCheck', { where });
    const rows = (response?.data?.data?.recommendation?.rows || []).map((row: any) => ({
      ...row,
      recommendation: typeof row.recommendation === 'string' ? safeJSONParse(row.recommendation) : row.recommendation,
    }));
    return { data: { data: { recommendation: rows } } };
  } catch {
    return { data: { data: { recommendation: [] } } };
  }
}

const KG_GET_NODE = `
mutation KgGetNode {
  kg_get_node(request: __WHERE__) {
    data
  }
}
`;

const KG_GET_EDGE = `
mutation KgGetEdge {
  kg_get_edge(request: __WHERE__) {
    data
  }
}
`;

const apiKubernetes1 = {
  async triggerAnomalyExecute(accountId: string) {
    if (accountId === 'demo') return null;
    try {
      const response = await queryGraphQL(TRIGGER_ANOMALY_EXECUTE, 'TriggerAnomalyExecute', {
        request: {
          account_id: accountId,
        },
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  async getSLOReport(sloReportParams: any) {
    // Callers have passed the account under both spellings; reading only
    // `account_id` silently dropped the filter, so a tenant with the same
    // workload name in two clusters got whichever row sorted first.
    const accountId = sloReportParams?.account_id ?? sloReportParams?.accountId;
    if (accountId === 'demo') return null;
    const query: any = {};
    if (sloReportParams?.workload_namespace) {
      if (Array.isArray(sloReportParams?.workload_namespace)) {
        query['workload_namespace'] = { _in: sloReportParams.workload_namespace };
      } else {
        query['workload_namespace'] = { _eq: sloReportParams.workload_namespace };
      }
    }
    if (sloReportParams?.workload_name) {
      if (Array.isArray(sloReportParams?.workload_name)) {
        query['workload_name'] = { _in: sloReportParams.workload_name };
      } else {
        query['workload_name'] = { _eq: sloReportParams.workload_name };
      }
    }
    if (sloReportParams?.end_date && sloReportParams?.start_date) {
      query['_and'] = [{ timestamp: { _gte: sloReportParams.start_date } }, { timestamp: { _lt: sloReportParams.end_date } }];
    }
    if (sloReportParams?.config_id) {
      query['config_id'] = { _eq: sloReportParams.config_id };
    }
    if (accountId) {
      query['cloud_account_id'] = { _eq: accountId };
    }
    if (sloReportParams?.status) {
      query['status'] = { _eq: sloReportParams.status };
    }
    try {
      const response = await queryGraphQL(SLO_REPORT.replaceAll('__WHERE__', gqlStringify(query)), 'SLOReport');
      if (response?.data?.data?.slo_report_v2?.rows) {
        response.data.data.slo_report = response.data.data.slo_report_v2.rows.map((item: any) => ({
          ...item,
          slo_config: typeof item.slo_config === 'string' ? JSON.parse(item.slo_config) : item.slo_config,
        }));
      }
      return response;
    } catch (error) {
      console.warn('failed to get slo report-', error);
    }
  },
  async getSLOConfig(query: any) {
    try {
      const response = await queryGraphQL(SLO_LIST, 'SLOConfigList', {
        data: query,
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  async createSLOConfig(data: any) {
    try {
      const response = await queryGraphQL(SLO_CREATE, 'SLOCreate', {
        data: data,
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  async updateSLOConfig(data: any) {
    try {
      const response = await queryGraphQL(SLO_UPDATE, 'SLOUpdate', {
        data: data,
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  async deleteSLOConfig(data: any) {
    const response = await queryGraphQL(SLO_DELETE, 'SLODelete', {
      data: data,
    });
    return response;
  },
  /** The workload's containers that set a memory limit, read from the workload inventory's spec. */
  async getMemoryLimitedContainers(accountId: string, namespace: string, name: string): Promise<string[]> {
    const where = gqlStringify({
      _and: [{ account_id: { _eq: accountId } }, { namespace: { _eq: namespace } }, { name: { _eq: name } }, { is_active: { _eq: true } }],
    });
    const response = await queryGraphQL(WORKLOAD_SPEC.replaceAll('__WHERE__', where), 'WorkloadSpec', {});
    const rows = response?.data?.data?.k8s_workloads_v2?.rows ?? [];
    return rows.length > 0 ? memoryLimitedContainers(rows[0].meta) : [];
  },
  /** One workload's HPA for its badge. A failed read or a missing row reads unknown, never as no HPA. */
  async getWorkloadHpa(accountId: string, resourceId: string) {
    if (accountId === 'demo') return null;
    if (!resourceId) return { status: 'unknown' };
    const where = gqlStringify({ account_id: { _eq: accountId }, resource_id: { _eq: resourceId } });
    const response = await queryGraphQL(WORKLOAD_HPA.replaceAll('__WHERE__', where), 'WorkloadHpa', {});
    const row = response?.data?.data?.k8s_workloads_v2?.rows?.[0];
    return row ? { ...row.hpa, status: row.hpa_status } : { status: 'unknown' };
  },
  /** Check now: the forecast of one workload metric preset against a threshold. Creates no event. */
  async generateForecast(data: {
    account_id: string;
    workload_namespace: string;
    workload_name: string;
    metric: string;
    threshold: number;
    container?: string;
  }) {
    const response = await queryGraphQL(FORECAST, 'Forecast', { data });
    const result = response?.data?.data?.forecast_generate?.data;
    if (!result) {
      throw new Error(response?.data?.errors?.[0]?.message || 'Could not run the forecast');
    }
    return result;
  },
  async getEventRules(query: any, limit: number, offset: number) {
    if (query.accountId === 'demo') {
      const demoData = await getMockData('event-rules');
      return demoData.GetEventRules;
    }
    try {
      const filterParams: any = {};
      if (query?.accountId && query.accountId !== 'undefined') {
        filterParams['account_id'] = { _eq: query.accountId };
      }
      if (query?.category) {
        filterParams['category'] = { _eq: query.category };
      }
      if (query?.source) {
        filterParams['source'] = { _eq: query.source };
      }
      if (query?.severity) {
        filterParams['severity'] = { _eq: query.severity };
      }
      if (query?.status) {
        filterParams['enabled'] = { _eq: query.status == 'Enabled' };
      }
      if (query?.searchByName) {
        // Match the typed name literally — escape %, _ and \ so a search like "%" does
        // not become the ILIKE wildcard that matches every alert (#40558).
        filterParams['alert'] = { _ilike: '%' + escapeLikePattern(query.searchByName) + '%' };
      }
      const response = await queryGraphQL(GET_EVENT_RULES.replaceAll('__WHERE__', gqlStringify(filterParams)), 'GetEventRules', {
        limit: limit,
        offset: offset,
      });
      const rawData = response?.data?.data;
      return {
        data: {
          event_rules: rawData?.event_rules_v2?.rows,
          event_rules_aggregate: {
            aggregate: {
              count: rawData?.event_rules_aggregate?.rows?.[0]?.count,
            },
          },
        },
      };
    } catch (error) {
      return error;
    }
  },
  async getAllEventRuleNames(query: any) {
    if (query.accountId === 'demo') {
      const demoData = await getMockData('event-rules');
      return demoData.GetEventRules;
    }
    const cacheResponse = cache.get(`${query.accountId}.listAllEventRuleNames`);
    if (!cacheResponse) {
      try {
        const filterParams: any = {};
        if (query?.accountId && query.accountId !== 'undefined') {
          filterParams['account_id'] = { _eq: query.accountId };
        }
        const response = await queryGraphQL(GET_ALL_EVENT_RULE_NAMES.replaceAll('__WHERE__', gqlStringify(filterParams)), 'GetAllEventRuleNames');
        const transformedData = {
          event_rules: response?.data?.data?.event_rules_v2?.rows || [],
        };
        // cache.set defaults ttlSec to 0, which cache.ts turns into a ONE YEAR
        // expiry, and nothing invalidates this key when a rule is created,
        // renamed or deleted — so the picker kept serving the rule names it
        // first saw. Five minutes matches the other event-rule reads here.
        cache.set(
          `${query.accountId}.listAllEventRuleNames`,
          {
            data: transformedData,
          },
          EVENT_RULE_NAMES_TTL_SEC
        );
        return {
          data: transformedData,
        };
      } catch (error) {
        console.warn('failed to fetch event rules-', error);
        return [];
      }
    } else {
      return cacheResponse;
    }
  },
  async createAlertManager(data: any) {
    try {
      const response = await queryGraphQL(CREATE_ALERT_MANAGER.replace('__REQUEST__', gqlStringify(data)), 'CreateAlertManager', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async updateAlertManager(data: any) {
    try {
      const response = await queryGraphQL(UPDATE_ALERT_MANAGER.replace('__REQUEST__', gqlStringify(data)), 'UpdateAlertManagerRule', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async getDistinctData(accountId: string) {
    if (accountId === 'demo') {
      const demoData = await getMockData('event-rules');
      return demoData.GetDistinctCategorySourceSeverity.data;
    }

    if (!accountId || accountId === 'undefined') {
      return { data: { distinct_category: [], distinct_source: [], distinct_severity: [] } };
    }

    try {
      const where: any = { account_id: { _eq: accountId } };
      const response = await queryGraphQL(GET_DISTINCT_DATA.replaceAll('__WHERE__', gqlStringify(where)), 'GetDistinctCategorySourceSeverity');
      const rawData = response?.data?.data;
      return {
        data: {
          distinct_category: rawData?.distinct_category?.rows,
          distinct_source: rawData?.distinct_source?.rows,
          distinct_severity: rawData?.distinct_severity?.rows,
        },
      };
    } catch (error) {
      return error;
    }
  },
  // Which rule changes Nudgebee can really make, keyed by rule id. An empty map
  // (request failed) hides every write control rather than offering fake ones.
  async getEventRuleCapabilities(ruleIds: string[]): Promise<Record<string, EventRuleCapabilities>> {
    if (!ruleIds.length) {
      return {};
    }
    try {
      const response = await queryGraphQL(
        GET_EVENT_RULE_CAPABILITIES.replace('__REQUEST__', gqlStringify({ rule_ids: ruleIds })),
        'GetEventRuleCapabilities',
        {}
      );
      const list: EventRuleCapabilities[] = response?.data?.data?.capabilities?.capabilities || [];
      return Object.fromEntries(list.map((c) => [c.rule_id, c]));
    } catch (error) {
      console.warn('failed to fetch alert rule capabilities', error);
      return {};
    }
  },
  async updateEventRuleMute(data: { rule_id: string; account_id: string; muted: boolean }) {
    try {
      const response = await queryGraphQL(UPDATE_EVENT_RULE_MUTE.replace('__REQUEST__', gqlStringify(data)), 'UpdateEventRuleMute', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async getEventAlertControls(data: { event_id: string; account_id: string }): Promise<EventAlertControls | null> {
    try {
      const response = await queryGraphQL(GET_EVENT_ALERT_CONTROLS.replace('__REQUEST__', gqlStringify(data)), 'GetEventAlertControls', {});
      return response?.data?.data?.controls || null;
    } catch (error) {
      console.warn('failed to fetch event alert controls', error);
      return null;
    }
  },
  async updateEventMute(data: { event_id: string; account_id: string; scope: EventMuteScopeName; duration_hours: number; muted: boolean }) {
    try {
      const response = await queryGraphQL(UPDATE_EVENT_MUTE.replace('__REQUEST__', gqlStringify(data)), 'UpdateEventMute', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async applyRuleChange(data: {
    rule_id: string;
    account_id: string;
    expr?: string;
    duration?: string;
    expected_expr: string;
    expected_duration?: string;
  }) {
    try {
      const response = await queryGraphQL(APPLY_RULE_CHANGE.replace('__REQUEST__', gqlStringify(data)), 'ApplyRuleChange', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async disableAlertManager(data: any) {
    try {
      const response = await queryGraphQL(DISABLE_ALERT_MANAGER.replace('__REQUEST__', gqlStringify(data)), 'DisableAlertManagerRule', {});
      return {
        data: response?.data,
      };
    } catch (error) {
      return error;
    }
  },
  async listAcc({
    nameSearch,
    statusSearch,
    cloudProvider,
    limit,
    offset,
  }: { nameSearch?: string; statusSearch?: string; cloudProvider?: string; limit?: number; offset?: number } = {}) {
    try {
      const where: any = { cloud_provider: { _eq: 'K8s' } };
      if (cloudProvider) {
        where.cloud_provider = { _eq: cloudProvider };
      }
      if (nameSearch) {
        where.account_name = { _ilike: `%${nameSearch}%` };
      }
      if (statusSearch) {
        where.status = { _eq: statusSearch };
      }

      const queryStr = LIST_ACC.replaceAll('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(queryStr, 'ListAcc', {
        limit: limit || 100,
        offset: offset || 0,
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  /**
   * `agentType` filters the agent rows: 'k8s' for cluster agents, 'proxy' for the
   * foragers behind a self-hosted VM account. Pass null to take whatever agent an
   * account has — a caller holding a mixed set of account ids can't name one type,
   * and each account only ever carries agents of its own kind anyway.
   */
  async listK8sAccAgentHealth(cloudAccountId?: string | string[], agentType: string | null = 'k8s') {
    try {
      const where: Record<string, unknown> = agentType ? { type: { _eq: agentType } } : {};
      if (Array.isArray(cloudAccountId) && cloudAccountId.length > 0) {
        where.cloud_account_id = { _in: cloudAccountId };
      } else if (cloudAccountId) {
        where.cloud_account_id = { _eq: cloudAccountId };
      }
      const queryStr = LIST_K8s_ACC_AGENT.replace('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(queryStr, 'AccountAgentHealth');
      if (response?.data?.data?.agent?.rows) {
        response.data.data.agent = response.data.data.agent.rows;
      }
      return response;
    } catch (error) {
      return error;
    }
  },
  /**
   * The cloud-collector's view of freshly created cloud accounts. `provider` is
   * the agent type it writes: 'AWS', 'Azure' or 'GCP'. Returns [] on any failure
   * so a poller simply tries again.
   */
  async listCloudAccountFirstSync(cloudAccountIds: string[], provider: string) {
    try {
      const where = { type: { _eq: provider }, cloud_account_id: { _in: cloudAccountIds } };
      const queryStr = LIST_CLOUD_ACC_FIRST_SYNC.replace('__WHERE__', gqlStringify(where));
      const response = await queryGraphQL(queryStr, 'CloudAccountFirstSync');
      if (response?.data?.errors?.length) {
        console.error('listCloudAccountFirstSync failed', { cloudAccountIds, errors: response.data.errors });
      }
      return response?.data?.data?.agent?.rows || [];
    } catch (error) {
      console.error('listCloudAccountFirstSync failed', { cloudAccountIds, error });
      return [];
    }
  },
  async getAWSCloudFormationURL(query: any) {
    try {
      const response = await queryGraphQL(AWS_CLOUD_FORMATION_URL, 'AWSCloudFormation', {
        object: query,
      });
      return response;
    } catch (error) {
      return error;
    }
  },
  async getAwsEventBridgeOnboardURL(accountId: string) {
    try {
      if (accountId === 'demo') return null;
      const response = await queryGraphQL(AWS_EVENTBRIDGE_ONBOARD, 'AwsEventBridgeOnboard', {
        object: { account_id: accountId },
      });
      return response;
    } catch (error) {
      console.error('failed to get aws eventbridge onboard url-', error);
      return error;
    }
  },
  async getCloudUpdateCloudformationPermissions(accountId: string) {
    try {
      if (accountId === 'demo') return null;
      const response = await queryGraphQL(CLOUD_UPDATE_CLOUDFORMATION_PERMISSIONS, 'CloudUpdateCloudformationPermissions', {
        object: { account_id: accountId },
      });
      return response;
    } catch (error) {
      console.error('failed to get cloud update cloudformation permissions-', error);
      return error;
    }
  },
  async getAzureARMTemplateURL(accountId: string) {
    try {
      if (accountId === 'demo') return null;
      const response = await queryGraphQL(AZURE_EVENTGRID_ONBOARD, 'AzureEventGridOnboard', {
        object: { account_id: accountId },
      });
      return response;
    } catch (error) {
      console.error('failed to get azure arm template url-', error);
      return error;
    }
  },
  async listAWSAcc() {
    try {
      const response = await queryGraphQL(LIST_AWS_ACC, 'ListAWSAcc');
      if (response?.data?.data?.cloud_accounts?.rows) {
        response.data.data.cloud_accounts = response.data.data.cloud_accounts.rows.map((item: any) => ({
          ...item,
          user: { display_name: item.created_by_name },
        }));
      }
      return response;
    } catch (error) {
      return error;
    }
  },
  async listGCPAcc() {
    try {
      const response = await queryGraphQL(LIST_GCP_ACC, 'ListGCPAcc');
      if (response?.data?.data?.cloud_accounts?.rows) {
        response.data.data.cloud_accounts = response.data.data.cloud_accounts.rows.map((item: any) => ({
          ...item,
          user: { display_name: item.created_by_name },
        }));
      }
      return response;
    } catch (error) {
      return error;
    }
  },
  async listSLOConfigs(queryParams: any) {
    try {
      if (queryParams?.cloud_account_id === 'demo') {
        const sloDemoData = await getMockData('slo');
        return sloDemoData.slo_config;
      }

      const query: any = {};
      if (queryParams?.cloud_account_id) {
        query.cloud_account_id = { _eq: queryParams.cloud_account_id };
      }
      if (queryParams?.namespace) {
        if (Array.isArray(queryParams?.namespace)) {
          query.workload_namespace = { _in: queryParams.namespace };
        } else {
          query.workload_namespace = { _eq: queryParams.namespace };
        }
      }
      if (queryParams?.workload_name) {
        if (Array.isArray(queryParams?.workload_name)) {
          query.workload_name = { _in: queryParams.workload_name };
        } else {
          query.workload_name = { _eq: queryParams.workload_name };
        }
      }
      if (queryParams?.created_after) {
        query.created_at = { _gte: queryParams.created_after };
      }
      query.enabled = { _eq: true };
      const response = await queryGraphQL(GET_SLO_CONFIGS.replaceAll('__WHERE__', gqlStringify(query)), 'GetSLOConfigs');
      if (response?.data?.data?.slo_config_v2?.rows) {
        response.data.data.slo_config = response.data.data.slo_config_v2.rows;
      }
      return response;
    } catch (error) {
      return error;
    }
  },
  async consumePrometheusQueries(requestBody: any) {
    const response = await observability.metricsQuery(requestBody);
    return response;
  },
  async getWorkloadEventCounts(workloadFqdn: string[], start_date: string, end_date: string, accountId: string) {
    if (accountId === 'demo') return null;
    const subjectNameConditions: { service_key: { _eq: string } }[] = [];
    const namespaceSet: Set<string> = new Set();

    workloadFqdn.forEach((obj: string) => {
      const [namespaceName, workloadName, workloadKind] = obj.split('.');

      namespaceSet.add(namespaceName);
      subjectNameConditions.push({ service_key: { _eq: `${namespaceName}/${workloadKind}/${workloadName}` } });
    });

    const namespaces: string[] = Array.from(namespaceSet);

    const EVENT_WORKLOAD_COUNT = `
    query EventWorkloadCount {
      event_groupings_v2(
        where: __WHERE__
      ) {
        rows {
          count: event_count
          service_key
          subject_namespace
        }
      }
    }
  `;
    const query: any = {};
    query.account_id = { _eq: accountId };
    query.priority = { _eq: 'HIGH' };
    query.finding_type = { _eq: 'issue' };
    query._and = [{ starts_at: { _gte: start_date } }, { starts_at: { _lte: end_date } }, { _or: subjectNameConditions }];
    query.subject_namespace = { _in: namespaces };
    const response = await queryGraphQL(EVENT_WORKLOAD_COUNT.replace('__WHERE__', gqlStringify(query)), 'EventWorkloadCount', {});
    return response;
  },
  async getWorkloadRecommendationCounts(accountObjectIds: string[], accountId: string) {
    if (accountId === 'demo') return null;
    const RECOMMENDATION_WORKLOAD_COUNT = `
    query RecommendationWorkloadCount {
      recommendation_groupings_v2(
        where: __WHERE__
      ) {
        rows {
          count
          account_object_id
        }
      }
    }
  `;
    const query: any = {};
    query.account_id = { _eq: accountId };
    query.status = { _in: ['Open', 'InProgress'] };
    // requests-unset pod recs live under Configuration but still count as
    // rightsizing work for the workload badge
    query._or = [{ category: { _eq: 'RightSizing' } }, { rule_name: { _eq: 'pod_right_sizing' } }];
    query.account_object_id = { _in: accountObjectIds.map((aOId) => aOId.replaceAll('___', '/').replace(/(?<![_])__(?![_])/g, '-')) };
    const response = await queryGraphQL(RECOMMENDATION_WORKLOAD_COUNT.replace('__WHERE__', gqlStringify(query)), 'RecommendationWorkloadCount', {});
    return response;
  },
  async listK8sWorkloadKindCount(accountId: string, namespace: string, resource_ids: string[]) {
    if (accountId === 'demo') return null;
    let where = namespace ? `, namespace: { _eq: "${namespace}" }` : ``;
    if (resource_ids) {
      where += `, resource_id : {_in: [${resource_ids.map((i) => `"${i}"`)}]}`;
    }
    const response = await queryGraphQL(K8s_WORKLOAD_KIND_COUNT.replaceAll('__WHERE__', where), 'K8sWorkloadKindCount', {
      account_id: accountId,
    });
    return response;
  },
  async getEventAggregate(data: any, columns: string[]) {
    if (data.account_id === 'demo') {
      return {
        data: {
          data: {
            event_groupings_v2: {
              rows: [{ event_count: 42, count_application_issues: 8 }],
            },
          },
        },
      };
    }
    const query: any = {};
    query.account_id = { _eq: data.account_id };

    if (data.namespace) {
      query.subject_namespace = { _eq: data.namespace };
    }
    if (data.startDate && data.endDate) {
      query['_and'] = [{ starts_at: { _gte: data.startDate.toISOString() } }, { starts_at: { _lte: data.endDate.toISOString() } }];
    }
    if (Array.isArray(data.aggregationKey)) {
      query.aggregation_key = { _in: data.aggregationKey };
    } else if (data.aggregationKey) {
      query.aggregation_key = { _eq: data.aggregationKey };
    }

    if (data.resource_ids) {
      query.resource_id = { _in: data.resource_ids };
    }
    const response = await queryGraphQL(
      K8s_EVENT_AGGREGATE.replaceAll('__COLS__', columns.join(' ')).replaceAll('__WHERE__', gqlStringify(query)),
      'EventAggregate',
      {}
    );
    return response;
  },
  async getWorkloadMTDAggregate(data: any) {
    if (data.account_id === 'demo') return null;
    const query: any = {};
    query.account_id = { _eq: data.account_id };

    if (data.namespace) {
      query.namespace_name = { _eq: data.namespace };
    }
    if (data.startDate && data.endDate) {
      query.timestamp = { _between: { _gt: data.startDate.toISOString(), _lt: data.endDate.toISOString() } };
    }

    if (data.workloads) {
      query.resource_id = { _in: data.workloads };
    }

    const response = await queryGraphQL(K8s_WORKLOAD_MTD.replaceAll('__WHERE__', gqlStringify(query)), 'WorkloadGroupings', {});
    return response;
  },
  async getIndividualEventTypeCount(accountId: string, startDate: string, endDate: string) {
    if (accountId == 'demo') {
      const response = await getMockData('eventTypesCount');
      return response;
    }
    const GET_INIDIVIDUAL_EVENT_TYPE_COUNT = `   
      query GetCountOfEventType($accountId: String!, $startDate: Datetime!, $endDate: Datetime!) {
        pod_error_count: event_groupings_v2(where: {account_id:{_eq: $accountId},subject_type:{_eq:"pod"},finding_type:{_eq:"issue"}, status:{_eq: "FIRING"}, _and: [{starts_at: {_gte: $startDate}}, {starts_at: {_lte: $endDate}}]}) {
          rows{
            count: event_count
          }
        }
        node_error_count: event_groupings_v2(where: {account_id:{_eq: $accountId},subject_type:{_eq:"node"},finding_type:{_eq:"issue"}, status:{_eq: "FIRING"}, _and: [{starts_at: {_gte: $startDate}}, {starts_at: {_lte: $endDate}}]}) {
          rows{
            count: event_count
          }
        }
        application_error_count: event_groupings_v2(where: {account_id:{_eq: $accountId},finding_type:{_eq:"issue"},aggregation_key:{_in:["HighErrorCriticalLogs","ApplicationAPIFailures"]}, status:{_eq: "FIRING"}, _and: [{starts_at: {_gte: $startDate}}, {starts_at: {_lte: $endDate}}]}) {
          rows{
            count: event_count
          }
        }
        event_count: event_groupings_v2(where: {account_id:{_eq: $accountId},finding_type:{_eq:"issue"}, status:{_eq: "FIRING"}, _and: [{starts_at: {_gte: $startDate}}, {starts_at: {_lte: $endDate}}]}) {
          rows{
            count: event_count
          }
        }
      }
    `;
    const response = await queryGraphQL(GET_INIDIVIDUAL_EVENT_TYPE_COUNT, 'GetCountOfEventType', {
      accountId: accountId,
      startDate: startDate,
      endDate: endDate,
    });
    return response;
  },
  async getIndividualAggregationKeyCount(data: any) {
    if (data.account_id == 'demo') {
      const response = await getMockData('individualAggregationKeyCount');
      return response;
    }
    const GET_INIDIVIDUAL_AGGREGATION_KEY_COUNT = `   
    query AggregationKeyCountForTabs {
      event_groupings_v2(where: __WHERE__) {
        rows {
          count: event_count
          aggregation_key
        }
      }
    }
    `;
    const query: any = {};
    query['account_id'] = { _eq: data['account_id'] };
    if (data['subject_type']) {
      query['subject_type'] = { _eq: data['subject_type'] };
    }
    if (data?.finding_type) {
      query['finding_type'] = { _eq: data['finding_type'] };
    }
    if (data?.aggregation_key) {
      if (Array.isArray(data['aggregation_key'])) {
        query['aggregation_key'] = { _in: data['aggregation_key'] };
      } else {
        query['aggregation_key'] = { _eq: data['aggregation_key'] };
      }
    }
    if (data?.status) {
      query['status'] = { _eq: data['status'] };
    }
    if (data?.start_date || data?.end_date) {
      const and: any[] = query['_and'] || [];
      if (data?.start_date) and.push({ starts_at: { _gte: data['start_date'] } });
      if (data?.end_date) and.push({ starts_at: { _lte: data['end_date'] } });
      query['_and'] = and;
    }

    const response = await queryGraphQL(
      GET_INIDIVIDUAL_AGGREGATION_KEY_COUNT.replace('__WHERE__', gqlStringify(query)),
      'AggregationKeyCountForTabs',
      {}
    );
    return response;
  },
  async listInsights(accountId: string | string[]) {
    try {
      const insights: any = {};
      const accountIds = Array.isArray(accountId) ? accountId : [accountId];
      for (const id of accountIds) {
        if (id == 'demo') {
          const response = await getMockData('home');
          return { demo: response['GetInsights'].data.insights_aggregate.data };
        }
        const LIST_K8s_INSIGHTS = `
          query ListK8sInsights {
            insights_list(where:__WHERE__) {
              rows {
                applications
                source
                tenant_id
                title
                unique_id
                type
                rule
              }
            }
          }
        `;
        insights[id] = [];
        const where: any = {};
        where.account_id = { _eq: id };
        where.status = { _eq: 'Open' };
        const query = LIST_K8s_INSIGHTS.replaceAll('__WHERE__', gqlStringify(where));
        const response = await queryGraphQL(query, 'ListK8sInsights');
        insights[id] = (response?.data?.data?.insights_list?.rows ?? []).map((item: any) => ({
          ...item,
          tenant: item.tenant_id,
          rule: typeof item.rule === 'string' ? safeJSONParse(item.rule) : item.rule,
        }));
      }
      return insights;
    } catch (error) {
      return error;
    }
  },
  async getSLOObservation(data: any) {
    const SLO_OBSERVATION = `
    query SloReportObservationV2 {
      slo_report_observation_v2(where: __WHERE__) {
        rows {
          config_name
          total_bad_events
          total_events
          total_good_events
          workload_name
          workload_namespace
          status
        }
      }
    }
    `;
    if (data.accountId === 'demo') {
      return null;
    }
    const query: any = {};
    query.account_id = { _eq: data.accountId };
    if (data.timestamp) {
      query.timestamp = { _gte: data.timestamp };
    }
    if (data.workloads) {
      if (Array.isArray(data.workloads)) {
        query.workload_name = { _in: data.workloads };
      } else {
        query.workload_name = { _eq: data.workloads };
      }
    }
    if (data.namespaces) {
      if (Array.isArray(data.namespaces)) {
        query.workload_namespace = { _in: data.namespaces };
      } else {
        query.workload_namespace = { _eq: data.namespaces };
      }
    }
    const response = await queryGraphQL(SLO_OBSERVATION.replace('__WHERE__', gqlStringify(query)), 'SloReportObservationV2', {});
    return response;
  },
  async listK8sVersions() {
    const LIST_K8s_VERSIONS = `
    query ListK8sVersions {
      k8s_list_versions {
        version
        release_date
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_K8s_VERSIONS, 'ListK8sVersions', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async listK8sAnomaliesData(data: any) {
    if (data.accountId == 'demo') {
      const demoData = await getMockData('k8s-anomaly');
      return { data: { data: demoData } };
    }
    const LIST_K8s_ANOMALIES_DATA = `
    query ListK8sAnomaliesData(
      $offset: Int,
      $limit: Int
    ) {
      anomaly_grouping_v2(where: __WHERE__){
        rows {
          count
        }
      }
      anomalies_list_v2(where: __WHERE__, offset: $offset, limit: $limit, order_by: {column: "evaluated_at", order: desc}) {
        rows {
          anomaly_type
          updated_at
          config_id
          current_value
          evaluated_at
          is_anomaly
          name
          namespace
          reference_value
          account_id
          id
          insights {
            timestamp
            value
            baseline_value
            deviation_absolute
            deviation_percent
            severity
            anomaly_score
            comparison_window
          }
        }
      }
    }
    `;
    const query: any = {};
    query.account_id = { _eq: data.accountId };
    query.is_anomaly = { _eq: true };
    if (data.namespace) {
      query.namespace = { _eq: data.namespace };
    }
    if (data.workload) {
      query.name = { _eq: data.workload };
    }
    if (data.anomalyType) {
      query.anomaly_type = { _eq: data.anomalyType };
    }
    const response = await queryGraphQL(LIST_K8s_ANOMALIES_DATA.replaceAll('__WHERE__', gqlStringify(query)), 'ListK8sAnomaliesData', {
      offset: data.offset ?? 0,
      limit: data.limit ?? 10,
    });
    return response;
  },
  async listK8sAnomalies(data: any) {
    if (data.accountId == 'demo') {
      const demoData = await getMockData('k8s-anomaly');
      return { data: { data: demoData } };
    }
    const LIST_K8s_ANOMALIES = `
    query ListK8sAnomalies(
      $offset: Int,
      $limit: Int
    ) {
      anomalies_list(where: __WHERE__, offset: $offset, limit: $limit) {
        rows {
          anomaly_type
          name
          namespace
          anomaly_count
          evaluated_at
        }
      }
    }
    `;
    const query: any = {};
    query.account_id = { _eq: data.accountId };
    if (data.namespace) {
      query.namespace = { _eq: data.namespace };
    }
    if (data.workload) {
      query.name = { _eq: data.workload };
    }
    if (data.anomalyType) {
      query.anomaly_type = { _eq: data.anomalyType };
    }
    const response = await queryGraphQL(LIST_K8s_ANOMALIES.replaceAll('__WHERE__', gqlStringify(query)), 'ListK8sAnomalies', {
      offset: data.offset ?? 0,
      limit: data.limit ?? 10,
    });
    return response;
  },
  async listK8sAnomaliesCount(data: any) {
    if (data.accountId == 'demo') {
      const demoData = await getMockData('k8s-anomaly');
      return { data: { data: demoData } };
    }
    const ANOMALIES_COUNT = `
    query K8sAnomaliesCount {
      anomalies_list(where: __WHERE__) {
        rows {
          count
        }
      }
    }
    `;
    const query: any = {};
    query.account_id = { _eq: data.accountId };
    if (data.namespace) {
      query.namespace = { _eq: data.namespace };
    }
    if (data.workload) {
      query.name = { _eq: data.workload };
    }
    if (data.anomalyType) {
      query.anomaly_type = { _eq: data.anomalyType };
    }
    const response = await queryGraphQL(ANOMALIES_COUNT.replaceAll('__WHERE__', gqlStringify(query)), 'K8sAnomaliesCount', {});
    return response;
  },
  async listDistinctAnomalyTypes() {
    const query = `
    query ListDistinctK8sAnomalyTypes {
      anomaly_type_v2 {
        rows {
          value
        }
      }
    }`;

    try {
      const response = await queryGraphQL(query, 'ListDistinctK8sAnomalyTypes', {});
      return { anomaly_type: response.data.data?.anomaly_type_v2?.rows || [] };
    } catch {
      return { anomaly_type: [] };
    }
  },
  async listAnomalyTemplate() {
    const LIST_ANOMALY_TEMPLATE = `
    mutation ListAnomalyTemplate {
      anomaly_template_list(request: {account_id: ""}) {
        data {
          anomaly_type
          buffer_percentage
          change_operator
          description
          title
        }
      }
    }    
    `;
    try {
      const response = await queryGraphQL(LIST_ANOMALY_TEMPLATE, 'ListAnomalyTemplate', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async listActionPlaybookActions(data: any) {
    const LIST_ACTION_PLAYBOOK_ACTION = `
    mutation ListAgentPlaybookAction {
      alertmanager_list_actions(request: __REQUEST__) {
        actions
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_ACTION_PLAYBOOK_ACTION.replace('__REQUEST__', gqlStringify(data)), 'ListAgentPlaybookAction', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async getAgentPlaybookOfEvent(data: any) {
    const GET_AGENT_PLAYBOOK_EVENT = `
    query GetAgentPlaybookOfEvent {
      agents_list_playbooks(where: __WHERE__) {
        rows {
          id
          trigger_params
          alert_name
          action_params
        }
      }
    }
    `;
    if (data.accountId === 'demo') return null;
    const where: any = {};
    where.cloud_account_id = { _eq: data.accountId };
    if (Array.isArray(data.alertName)) {
      where.alert_name = { _in: data.alertName };
    } else {
      where.alert_name = { _eq: data.alertName };
    }
    try {
      const response = await queryGraphQL(GET_AGENT_PLAYBOOK_EVENT.replace('__WHERE__', gqlStringify(where)), 'GetAgentPlaybookOfEvent', {});
      if (response?.data?.data?.agents_list_playbooks?.rows) {
        response.data.data.agent_playbook = response.data.data.agents_list_playbooks.rows;
      }
      return response;
    } catch (error) {
      return error;
    }
  },
  async applicationProfileConvert(data: any) {
    const APPLICATION_PROFILE_CONVERT = `
    mutation ApplicationProfileConvert {
      applications_convert_profile(request: __WHERE__) {
        data {
          svg_profile
        }
      }
    }
    `;
    if (data.accountId === 'demo') return null;
    const query: any = {};
    query.account_id = data.accountId;
    query.base64_profile = data.base64_profile;
    try {
      const response = await queryGraphQL(APPLICATION_PROFILE_CONVERT.replace('__WHERE__', gqlStringify(query)), 'ApplicationProfileConvert', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async applicationProfile(data: any) {
    const APPLICATION_PROFILE = `
    mutation ApplicationProfile {
      applications_execute_profile(request: __WHERE__) {
        data {
          status
          base64_profile
          error_message
          profile_task_id
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(APPLICATION_PROFILE.replace('__WHERE__', gqlStringify(data)), 'ApplicationProfile', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async applicationProfileStatus(data: any) {
    const GET_APPLICATION_PROFILE = `
    mutation GetApplicationProfile {
      applications_get_profile_status(request: __WHERE__) {
        data {
          status
          base64_profile
          error_message
          profile_task_id
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(GET_APPLICATION_PROFILE.replace('__WHERE__', gqlStringify(data)), 'GetApplicationProfile', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  async applicationProfileHistory(data: any) {
    const APPLICATION_PROFILE_HISTORY = `
    query ApplicationProfileHistory {
      applications_list_profiles(where: __WHERE__, order_by: {order: desc, column: "updated_at"}) {
        rows {
          pod_name
          workload_name
          namespace
          profile
          created_at
          updated_at
          profile_duration
          profile_language
          output_type
          profile_type
        }
      }
    }
    `;
    if (data.accountId === 'demo') return null;
    const query: any = {};
    query.cloud_account_id = { _eq: data.accountId };
    query.namespace = { _eq: data.namespace };
    if (data.workloadName) {
      query.workload_name = { _eq: data.workloadName };
    }
    if (data.podName) {
      query.pod_name = { _eq: data.podName };
    }

    try {
      const response = await queryGraphQL(APPLICATION_PROFILE_HISTORY.replace('__WHERE__', gqlStringify(query)), 'ApplicationProfileHistory', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  getUpgradePlans: async function (accountId: string) {
    if (accountId === 'demo') return null;
    try {
      const query = `query FetchUpgradePlans($accountId: String! ) {
        upgrade_plan: upgrade_plan_fetch_all(account_id: $accountId) {
          id
          created_at
          updated_at
          current_version
          target_version
          owner
          k8s_provider
          account_id
          tenant_id
          status
          steps
        }
      }
  `;
      const response = await queryGraphQL(query, 'FetchUpgradePlans', { accountId: accountId });
      return response.data;
    } catch (err) {
      console.error('failed to get upgrade plans ', err);
      throw err;
    }
  },
  generateUpgradePlan: async function (accountId: string) {
    if (accountId === 'demo') return null;
    try {
      const query = `mutation GenerateUpgradePlan($accountId: String! ) {
        upgrade_plan_create_one(account_id: $accountId, steps: []) {
          current_version
          target_version
          steps
        }
      }
  `;
      const response = await queryGraphQL(query, 'GenerateUpgradePlan', { accountId: accountId });
      return response.data;
    } catch (err) {
      return err;
    }
  },
  setUpgradePlanTaskStatus: async function (accountId: string, planId: string, stepId: string, taskId: string, status: string) {
    if (accountId === 'demo') return null;
    try {
      const query = `mutation SetUpgradePlanTaskStatus($accountId: String!, $planId: String!, $stepId: String!, $taskId: String!, $status: String) {
        upgradeplans_upsert_task(account_id: $accountId, plan_id: $planId, step_id: $stepId, task_id: $taskId, status: $status) {
          id
          status
        }
      }
`;
      let statusValue = '';
      switch (status.toLowerCase()) {
        case 'pending':
          statusValue = 'Pending';
          break;
        case 'skipped':
          statusValue = 'Skipped';
          break;
        case 'completed':
          statusValue = 'Completed';
          break;
        case 'failed':
          statusValue = 'Failed';
          break;
        default:
          throw new Error('Invalid status value');
      }
      const response = await queryGraphQL(query, 'SetUpgradePlanTaskStatus', {
        accountId: accountId,
        planId: planId,
        stepId: stepId,
        taskId: taskId,
        status: statusValue,
      });
      return response.data;
    } catch (err) {
      return err;
    }
  },
  setUpgradePlanTaskOwner: async function (accountId: string, planId: string, stepId: string, taskId: string, owner: string) {
    if (accountId === 'demo') return null;
    try {
      const query = `mutation SetUpgradePlanTaskOwner($accountId: String!, $planId: String!, $stepId: String!, $taskId: String!, $owner: String) {
        upgradeplans_upsert_task(account_id: $accountId, plan_id: $planId, step_id: $stepId, task_id: $taskId, owner: $owner) {
          id
          owner
        }
      }
`;
      const response = await queryGraphQL(query, 'SetUpgradePlanTaskOwner', {
        accountId: accountId,
        planId: planId,
        stepId: stepId,
        taskId: taskId,
        owner: owner,
      });
      return response.data;
    } catch (err) {
      return err;
    }
  },
  getUpgradePlanTaskAudits: async function (taskId: string) {
    try {
      const where: any = { task_id: { _eq: taskId } };
      const query = `query getUpgradePlanTaskAudits {
        upgrade_plan_audit_v2(where: __WHERE__, order_by: [{column: "created_at", order: desc}]) {
          rows {
            id
            action
            actioned_by
            new_value
            old_value
            step_id
            task_id
            plan_id
            field
            tenant_id
            created_at
            user_actioned_by
          }
        }
      }`;

      const response = await queryGraphQL(query.replaceAll('__WHERE__', gqlStringify(where)), 'getUpgradePlanTaskAudits');
      if (response?.data?.data?.upgrade_plan_audit_v2?.rows) {
        response.data.data.upgrade_plan_audit = response.data.data.upgrade_plan_audit_v2.rows.map((item: any) => ({
          ...item,
          userActionedBy: item.user_actioned_by
            ? typeof item.user_actioned_by === 'string'
              ? JSON.parse(item.user_actioned_by)
              : item.user_actioned_by
            : null,
        }));
      }
      return response.data;
    } catch (err) {
      return err;
    }
  },
  getClusterHealth: async function (accountId: string, resourceType: string) {
    if (accountId === 'demo') return null;
    try {
      const query = `query CheckClusterHealth($accountId: String!, $resourceType: String!) {
        clusters_check_health(account_id: $accountId, resource_type: $resourceType) {
          account_id
          nodes
          persistentVolumes
          services
          workloads
          load_balancers
          node_groups
          helm_compatibility
        }
      }`;

      const response = await queryGraphQL(query, 'CheckClusterHealth', { accountId: accountId, resourceType: resourceType });
      return {
        res: response?.data?.data?.clusters_check_health,
        error: response?.data?.errors,
      };
    } catch (err) {
      return err;
    }
  },
  metricsList: async function (accountId: string) {
    if (accountId === 'demo') return null;
    const METRICS_LIST = `
    mutation MetricsList($accountId: String!) {
      metrics_list_names(request: {account_id: $accountId}) {
        metric
        attributes
      }
    }
    `;
    try {
      const response = await queryGraphQL(METRICS_LIST, 'MetricsList', {
        accountId,
      });
      return response;
    } catch (err) {
      return err;
    }
  },
  executeClusterUpgradePlannerCommand: async function (
    accountId: string,
    command: string,
    commandType: string,
    planId: string,
    stepId: string,
    taskId: string
  ) {
    if (accountId === 'demo')
      return {
        data: {
          data: null,
          errors: [{ message: 'Command execution is not supported for Demo account.' }],
        },
      };
    const EXECUTE_CLUSTER_UPGRADE_PLANNER_COMMAND = `
    mutation upgradeExecuteCommand($accountId:String!, $command: String!, $commandType:String!, $planId:String!, $stepId:String!, $taskId:String! ) {
      upgrade_execute_command(account_id: $accountId, command: $command, command_type: $commandType, plan_id: $planId, step_id: $stepId, task_id: $taskId) {
        error
        output
        success
      }
    }

`;
    try {
      const response = await queryGraphQL(EXECUTE_CLUSTER_UPGRADE_PLANNER_COMMAND, 'upgradeExecuteCommand', {
        accountId: accountId,
        command: command,
        commandType: commandType,
        planId: planId,
        stepId: stepId,
        taskId: taskId,
      });
      return response;
    } catch (err) {
      return err;
    }
  },
  executeUpgradePreFlightCheck: async function (accountId: string, planId: string) {
    if (accountId === 'demo') return null;
    const EXECUTE_UPGRADE_PRE_FLIGHT_CHECK = `
    mutation upgradePreFlightCheck($accountId:String!, $planId:String!) {
      upgrade_pre_flight_check(account_id: $accountId, plan_id: $planId) {
        id
        plan_id
        account_id
        status
        health_check
      }
    }
`;
    try {
      return await queryGraphQL(EXECUTE_UPGRADE_PRE_FLIGHT_CHECK, 'upgradePreFlightCheck', {
        accountId: accountId,
        planId: planId,
      });
    } catch (err) {
      return err;
    }
  },
  getPreFlightCheck: async function (accountId: string, planId: string) {
    return fetchFlightCheck(accountId, planId, 'pre_flight');
  },
  executeUpgradePostFlightCheck: async function (accountId: string, planId: string) {
    if (accountId === 'demo') return null;
    const EXECUTE_UPGRADE_POST_FLIGHT_CHECK = `
    mutation upgradePostFlightCheck($accountId:String!, $planId:String!) {
      upgrade_post_flight_check(account_id: $accountId, plan_id: $planId) {
        id
        plan_id
        account_id
        status
        health_check
        comparison
        pre_flight_summary
      }
    }
  `;
    try {
      return await queryGraphQL(EXECUTE_UPGRADE_POST_FLIGHT_CHECK, 'upgradePostFlightCheck', {
        accountId: accountId,
        planId: planId,
      });
    } catch (err) {
      return err;
    }
  },
  getPostFlightCheck: async function (accountId: string, planId: string) {
    return fetchFlightCheck(accountId, planId, 'post_flight');
  },
  getTimelineData: async function (eventId: string) {
    const GET_EVENT_TIMELINE = `
    mutation GetEventTimeline {
      event_get_timeline(event_id: "__WHERE__") {
        timeline {
          action
          ref_id
          ref_type
          summary
          timestamp
        }
        event_id
      }
    }
    `;
    try {
      return await queryGraphQL(GET_EVENT_TIMELINE.replace('__WHERE__', eventId), 'GetEventTimeline', {});
    } catch (err) {
      return err;
    }
  },
  getImpactData: async function (eventId: string) {
    const GET_EVENT_IMPACT = `
    mutation GetEventImpact($eventId: String!) {
      event_get_impact(event_id: $eventId) {
        event_id
        resolved
        seed { node_id name namespace type }
        impacted { name node_type namespace environment hops_away relationship alerting active_alerts { event_id title priority source starts_at } }
        depends_on { name node_type namespace hops_away relationship }
        infrastructure_impacted { name node_type namespace hops_away relationship alerting active_alerts { event_id title priority source starts_at } }
        correlated_count
        dependent_count
        production_dependents
        infrastructure_count
        coverage_confidence
        truncated
        assembly {
          root_identity
          truncated
          window { lead_in_s core_s impact_s }
          same_incident { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
          cause {
            config_changes { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
            upstream { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
          }
          impact { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
          chronic { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
          same_node { event_id title subject aggregation_key priority sources occurrence_count relation starts_at dt_seconds evidence { expected_in_window observed_in_window } }
        }
      }
    }
    `;
    try {
      return await queryGraphQL(GET_EVENT_IMPACT, 'GetEventImpact', { eventId });
    } catch (err) {
      return err;
    }
  },
  updateEvent: async function (data: any) {
    const UPDATE_EVENT = `
    mutation EventUpdate($eventId: String!, $urgency: String!) {
      event_update(request: {event_id: $eventId, urgency: $urgency}) {
        urgency
      }
    }
`;

    try {
      return await queryGraphQL(UPDATE_EVENT, 'EventUpdate', {
        eventId: data.eventId,
        urgency: data.urgency,
      });
    } catch (err) {
      return err;
    }
  },
  logGroup: async function (data: any) {
    if (data?.account_id === 'demo') {
      const mockData = await getMockData('k8s-log-groups');
      return { data: { data: mockData } };
    }
    const LOG_GROUP_REQUEST = `
    query LogGroup {
      log_group(request: __WHERE__) {
        groups {
          sample
          namespace
          workload
          container
          container_id
          pattern_hash
          level
          count
          timestamps
          values
        }
      }
    }
    `;
    try {
      return await queryGraphQL(LOG_GROUP_REQUEST.replace('__WHERE__', gqlStringify(data)), 'LogGroup', {});
    } catch (err) {
      return err;
    }
  },
  knowledgeGraph: async function (data: any, signal?: AbortSignal) {
    // Pass `request` as a GraphQL variable rather than inlining it. Label/
    // attribute keys like `app.kubernetes.io/name` are not valid GraphQL Name
    // tokens, so gqlStringify-ing them into an inline object literal makes the
    // gateway's parser reject the whole query (#40696). Variable values are
    // carried as JSON and never tokenized as query text, so arbitrary keys
    // survive. `request` is always an object (possibly empty), so the non-null
    // `!` never trips the gateway's missing-required-variable guard.
    const KNOWLEDGE_GRAPH = `
    mutation KnowledgeGraph($request: kg_get_complete_graph_input!) {
      kg_get_complete_graph(request: $request) {
        data {
          edges
          generated_at
          nodes
          tenant_id
        }
      }
    }
    `;
    const request: any = {};
    if (data?.accountIds?.length > 0) {
      request['account_ids'] = data.accountIds;
    }
    if (data?.nodeIds?.length > 0) {
      request['node_ids'] = data.nodeIds;
    }
    if (data?.nodeTypes?.length > 0) {
      request['node_types'] = data.nodeTypes;
    }
    if (data?.specificTypes?.length > 0) {
      request['specific_types'] = data.specificTypes;
    }
    if (data?.attributes) {
      request['attributes'] = data?.attributes;
    }
    if (data?.labels) {
      request['labels'] = data?.labels;
    }
    if (data?.levels) {
      request['levels'] = data.levels;
    }
    return queryGraphQL(KNOWLEDGE_GRAPH, 'KnowledgeGraph', { request }, undefined, signal);
  },
  knowledgeGraphFilterOptions: async function (data?: { accountIds?: string[]; nodeTypes?: string[]; specificTypes?: string[] }) {
    const KNOWLEDGE_GRAPH_FILTER_OPTIONS = `
    query KgFilterOptions {
      kg_get_filter_options(request: __WHERE__) {
        data {
          account_ids
          attribute_keys
          label_keys
          node_types
          last_sync_time
          node_keys
          node_ids
          node_account_idx
          node_specific_type_idx
          node_cluster_idx
          node_bucket_idx
          specific_type_dict
          cluster_dict
          display_name_node_idx
          display_names
          filter_buckets
          label_key_buckets
          attribute_key_buckets
          node_count
        }
      }
    }
    `;
    const request: { account_ids?: string[]; node_types?: string[]; specific_types?: string[] } = {};
    if (data?.accountIds?.length) request.account_ids = data.accountIds;
    if (data?.nodeTypes?.length) request.node_types = data.nodeTypes;
    if (data?.specificTypes?.length) request.specific_types = data.specificTypes;
    try {
      return await queryGraphQL(KNOWLEDGE_GRAPH_FILTER_OPTIONS.replace('__WHERE__', gqlStringify(request)), 'KgFilterOptions', {});
    } catch (err) {
      throw err;
    }
  },
  knowledgeGraphGetNode: async function (nodeId: string) {
    return await queryGraphQL(KG_GET_NODE.replace('__WHERE__', gqlStringify({ node_id: nodeId })), 'KgGetNode', {});
  },
  // The endpoints are sent alongside the id because Pod edges are synthesized at
  // read time and stored nowhere: their uuid5 id can't be reversed to the pod it
  // was built from, so the server needs the endpoints to resolve one (#41504).
  knowledgeGraphGetEdge: async function (edgeId: string, sourceNodeId?: string, destNodeId?: string) {
    const request: Record<string, string> = { edge_id: edgeId };
    if (sourceNodeId) request.source_node_id = sourceNodeId;
    if (destNodeId) request.dest_node_id = destNodeId;
    return await queryGraphQL(KG_GET_EDGE.replace('__WHERE__', gqlStringify(request)), 'KgGetEdge', {});
  },
  knowledgeGraphCloudAccounts: async function () {
    const QUERY = `
    query KgGetCloudAccounts {
      cloud_accounts: accounts_list(where: {status: {_eq: "active"}}) {
        rows {
          id
          account_name
          account_number
          cloud_provider
          created_at
        }
      }
    }
    `;
    return await queryGraphQL(QUERY, 'KgGetCloudAccounts', {});
  },
  knowledgeGraphTenantFilter: async function () {
    const QUERY = `
    query KgGetTenantFilter {
      kg_get_tenant_filter {
        exists
        id
        account_ids
        flow_sources
        enabled
      }
    }
    `;
    return await queryGraphQL(QUERY, 'KgGetTenantFilter', {});
  },
  knowledgeGraphUpsertTenantFilter: async function (data: { accountIds: string[]; flowSources: string[] }) {
    const MUTATION = `
    mutation KgUpsertTenantFilter {
      kg_upsert_tenant_filter(request: __WHERE__) {
        id
        removed_accounts
        removed_flow_sources
        message
      }
    }
    `;
    const request = {
      account_ids: data.accountIds,
      flow_sources: data.flowSources,
    };
    return await queryGraphQL(MUTATION.replace('__WHERE__', gqlStringify(request)), 'KgUpsertTenantFilter', {});
  },
  knowledgeGraphFilterOptionLabelValues: async function (data: {
    filterType: string;
    filterKey: string;
    accountIds?: string[];
    nodeTypes?: string[];
    nodeIds?: string[];
    labels?: Record<string, string>;
    attributes?: Record<string, string>;
    labelKeys?: string[];
    attributeKeys?: string[];
  }) {
    // Request goes through a GraphQL variable so arbitrary-keyed scope filters
    // (e.g. a `labels` map keyed by `app.kubernetes.io/name`) are not inlined
    // as object-literal keys the parser rejects — same fix as knowledgeGraph
    // above (#40696). `request` always carries filter_type/filter_key, so it
    // is never empty and the non-null `!` is safe.
    const KNOWLEDGE_GRAPH_FILTER_LABEL_VALUES = `
    query KgFilterOptionLabelValues($request: kg_get_filter_values_input!) {
      kg_get_filter_values(request: $request) {
        data {
          filter_key
          filter_type
          values
          value_providers
        }
      }
    }
    `;
    const request: any = {};
    request.filter_type = data.filterType;
    request.filter_key = data.filterKey;
    // Scope the returned values to the user's currently-applied filters so the
    // dropdown only offers values present within the active filter context.
    if (data.accountIds?.length) request.account_ids = data.accountIds;
    if (data.nodeTypes?.length) request.node_types = data.nodeTypes;
    if (data.nodeIds?.length) request.node_ids = data.nodeIds;
    if (data.labels && Object.keys(data.labels).length) request.labels = data.labels;
    if (data.attributes && Object.keys(data.attributes).length) request.attributes = data.attributes;
    if (data.labelKeys?.length) request.label_keys = data.labelKeys;
    if (data.attributeKeys?.length) request.attribute_keys = data.attributeKeys;
    return queryGraphQL(KNOWLEDGE_GRAPH_FILTER_LABEL_VALUES, 'KgFilterOptionLabelValues', { request });
  },
  // Single round-trip powering the always-on columns (A/B/C) of the Nubi briefing
  // strip. Every block reads event_groupings_v2 over the same display window so
  // the numbers reconcile against each other and against the Events list below.
  //
  // Two counting units are deliberately mixed and must not be confused:
  //   - EVENTS (raw count(*))                 — "events ingested", the correlation splits
  //   - ISSUES (distinct account+fingerprint) — everything the user acts on
  // Blocks that count issues carry the distinct transformation. The key is
  // (account_id, fingerprint), not fingerprint alone: the same fingerprint can
  // land under two accounts (e.g. one cluster onboarded twice), and each copy is
  // separately triaged/ticketed — so it is two issues, and this matches the
  // Events tab's "Unique" view row-for-row.
  briefingAggregates: async function (data: { startDate: string; endDate: string; bandStartDate: string; accountId?: string[] | string }) {
    const DISTINCT_ISSUES = '[{name: "event_count", expr: "distinct", args: ["account_id", "fingerprint"]}]';
    const BRIEFING_AGGREGATES = `
    query NubiBriefingAggregates {
      window_totals: event_groupings_v2(where: __WHERE__) {
        rows {
          event_count
        }
      }

      window_issues: event_groupings_v2(
        where: __WHERE__, group_by: [], column_transformations: ${DISTINCT_ISSUES}, columns: ["event_count"]
      ) {
        rows {
          event_count
        }
      }

      # P0-only on purpose. The briefing reads exactly one number off this block
      # (the P0 trailing count); grouping the whole 30-day band by rank made the
      # engine sort every issue in the band to disk to produce four rows we throw
      # away, and it was the slowest query in the briefing by an order of
      # magnitude. It counts issues that had a P0 event in the band, whatever
      # they are ranked now: a history figure, deliberately not the newest-event
      # rank the tiles use.
      by_rank_30d: event_groupings_v2(
        where: __WHERE_BAND__, group_by: ["computed_priority"], column_transformations: ${DISTINCT_ISSUES}, columns: ["computed_priority", "event_count"]
      ) {
        rows {
          computed_priority
          event_count
        }
      }

      # Issues by the source severity and the rank of their NEWEST event. Triage
      # re-scores an issue while it keeps firing, so its events carry several
      # ranks (and severities); grouping by the events' own values counted the
      # issue once under each, and the ranks added up to more issues than exist.
      # Grouping by the latest_* aggregates puts every issue in exactly one row.
      # The rank tiles are the per-rank sums of these same rows (see
      # useBriefingData), so the tiles and the comparison count the same issues.
      disagreement: event_groupings_v2(
        where: __WHERE__, group_by: ["latest_priority", "latest_computed_priority"], column_transformations: ${DISTINCT_ISSUES}, columns: ["latest_priority", "latest_computed_priority", "event_count"]
      ) {
        rows {
          latest_priority
          latest_computed_priority
          event_count
        }
      }

      by_signal_class: event_groupings_v2(
        where: __WHERE__, group_by: ["aggregation_key"], columns: ["aggregation_key", "event_count"], order_by: [{column: "event_count", order: desc}], limit: 20
      ) {
        rows {
          aggregation_key
          event_count
        }
      }

      firing_now: event_groupings_v2(
        where: __WHERE_FIRING__, group_by: [], column_transformations: ${DISTINCT_ISSUES}, columns: ["event_count"]
      ) {
        rows {
          event_count
        }
      }
    }
    `;

    // Same display filter the four legacy KPI cards and the Events list apply —
    // low-signal config-change records never reach the briefing. Backend
    // triaging is unaffected. See EXCLUDED_TRIAGE_AGGREGATION_KEYS.
    const excludeKeys = { aggregation_key: { _not_in: EXCLUDED_TRIAGE_AGGREGATION_KEYS } };
    const accountIds = Array.isArray(data.accountId) ? data.accountId.filter(Boolean) : data.accountId ? [data.accountId] : [];
    const accountFilter = accountIds.length > 0 ? { account_id: { _in: accountIds } } : {};

    const windowRange = [{ created_at: { _gte: data.startDate } }, { created_at: { _lte: data.endDate } }];
    // The P0 recent-history line always looks back 30 days from the end of the
    // display window, independent of how wide that window is — a lookback
    // derived from the window itself would compare a number to itself. That is
    // why by_rank_30d doesn't reuse __WHERE__.
    const bandRange = [{ created_at: { _gte: data.bandStartDate } }, { created_at: { _lte: data.endDate } }];

    const base: any = { ...accountFilter, ...excludeKeys };
    const request = { _and: windowRange, ...base };
    const requestBand = { _and: bandRange, computed_priority: { _eq: 'P0' }, ...base };
    const requestFiring = { _and: windowRange, status: { _eq: 'FIRING' }, ...base };

    try {
      return await queryGraphQL(
        BRIEFING_AGGREGATES.replaceAll('__WHERE__', gqlStringify(request))
          .replaceAll('__WHERE_BAND__', gqlStringify(requestBand))
          .replace('__WHERE_FIRING__', gqlStringify(requestFiring)),
        'NubiBriefingAggregates',
        {}
      );
    } catch (err) {
      console.error('Error in briefingAggregates:', err);
      throw err;
    }
  },
  // Aggregates for the Troubleshoot > Analytics tab.
  //
  // The briefing above the tab answers "what did Nubi do to this window" — a
  // snapshot. This answers "are we improving" and "what keeps coming back",
  // which need a previous window to compare against and per-chain recurrence.
  //
  // Every count is DISTINCT (account_id, fingerprint), not raw rows: the issue
  // unit is one fingerprint in one account (one alert firing 1,797 times is one
  // issue, not 1,797; the same fingerprint under two accounts is two issues).
  // This keeps the tab agreeing with the briefing directly above and with the
  // Events tab's "Unique" view. `chains` below stays fingerprint-only on purpose
  // — see its comment.
  analyticsAggregates: async function (data: {
    startDate: string;
    endDate: string;
    prevStartDate: string;
    prevEndDate: string;
    accountId?: string[] | string;
  }) {
    const DISTINCT_ISSUES = '[{name: "event_count", expr: "distinct", args: ["account_id", "fingerprint"]}]';
    // date_unit -> date_trunc(day, created_at) in the query engine
    // (query/sql.go generateColumnExpression).
    const DAILY =
      '[{name: "created_at", expr: "date_unit", args: ["day"]}, {name: "event_count", expr: "distinct", args: ["account_id", "fingerprint"]}]';

    // window_issues is the whole-window distinct count and is NOT the sum of
    // daily_volume: a fingerprint that fires on Monday and again on Thursday is
    // one issue but lands in two day buckets, so summing the buckets over-counts.
    //
    // chains groups by fingerprint ONLY — never by computed_priority or
    // subject_name. Both vary within a single chain (triage rescores over time; a
    // chain spans every pod that hit the same problem), so grouping by them
    // splits one issue into several rows that are visibly the same issue with
    // different labels. Priority comes from latest_computed_priority (the most
    // recent verdict) and the workload count from count_subject_name.
    //
    // by_rank and prev_by_rank follow the same rule: an issue is counted under
    // the rank of its newest event in the window, once, not under every rank its
    // events carried.
    //
    // chains is capped: it feeds the "what keeps coming back" list, which only
    // ever shows the worst offenders, and an uncapped per-fingerprint scan on a
    // large tenant is a very different query. The cap is deliberately larger
    // than the list so the client can filter to recurring-only and still fill it.
    const ANALYTICS_AGGREGATES = `
    query TroubleshootAnalyticsAggregates {
      window_issues: event_groupings_v2(
        where: __WHERE__, group_by: [], column_transformations: ${DISTINCT_ISSUES}, columns: ["event_count", "count_analysed_issues", "minutes_to_first_analysis"]
      ) {
        rows {
          event_count
          count_analysed_issues
          minutes_to_first_analysis
        }
      }

      eligible_issues: event_groupings_v2(
        where: __WHERE_ELIGIBLE__, group_by: [], column_transformations: ${DISTINCT_ISSUES}, columns: ["event_count", "count_analysed_issues"]
      ) {
        rows {
          event_count
          count_analysed_issues
        }
      }

      prev_issues: event_groupings_v2(
        where: __WHERE_PREV__, group_by: [], column_transformations: ${DISTINCT_ISSUES}, columns: ["event_count"]
      ) {
        rows {
          event_count
        }
      }

      by_rank: event_groupings_v2(
        where: __WHERE__, group_by: ["latest_computed_priority"], column_transformations: ${DISTINCT_ISSUES}, columns: ["latest_computed_priority", "event_count"]
      ) {
        rows {
          latest_computed_priority
          event_count
        }
      }

      prev_by_rank: event_groupings_v2(
        where: __WHERE_PREV__, group_by: ["latest_computed_priority"], column_transformations: ${DISTINCT_ISSUES}, columns: ["latest_computed_priority", "event_count"]
      ) {
        rows {
          latest_computed_priority
          event_count
        }
      }

      daily_volume: event_groupings_v2(
        where: __WHERE__, group_by: ["created_at"], column_transformations: ${DAILY}, columns: ["created_at", "event_count"]
      ) {
        rows {
          created_at
          event_count
        }
      }

      chains: event_groupings_v2(
        where: __WHERE__,
        group_by: ["fingerprint", "aggregation_key"],
        columns: ["fingerprint", "aggregation_key", "latest_computed_priority", "count_subject_name", "distinct_subject_name", "fingerprint_event_count", "fingerprint_first_seen_at", "event_count"],
        order_by: [{column: "fingerprint_event_count", order: desc}],
        limit: 200
      ) {
        rows {
          fingerprint
          aggregation_key
          latest_computed_priority
          count_subject_name
          distinct_subject_name
          fingerprint_event_count
          fingerprint_first_seen_at
          event_count
        }
      }
    }
    `;

    // Same display filter the briefing and the Events list apply, so the tab's
    // totals reconcile with the briefing rendered directly above it.
    const excludeKeys = { aggregation_key: { _not_in: EXCLUDED_TRIAGE_AGGREGATION_KEYS } };
    const accountIds = Array.isArray(data.accountId) ? data.accountId.filter(Boolean) : data.accountId ? [data.accountId] : [];
    const accountFilter = accountIds.length > 0 ? { account_id: { _in: accountIds } } : {};
    const base: any = { ...accountFilter, ...excludeKeys };

    const request = { _and: [{ created_at: { _gte: data.startDate } }, { created_at: { _lte: data.endDate } }], ...base };
    // The comparison window is the same length immediately before this one, so
    // "up 12%" means up against a like-for-like period rather than an arbitrary
    // fixed lookback.
    const requestPrev = { _and: [{ created_at: { _gte: data.prevStartDate } }, { created_at: { _lt: data.prevEndDate } }], ...base };

    // Mirrors the auto-analysis gate in api-server's ProcessEvent: non-duplicate,
    // source priority HIGH/CRITICAL, minus the two aggregation keys it skips
    // outright. Coverage over ALL problems answers a question nobody asked — we
    // never attempt most of them — so the tile divides by what we actually try
    // to explain. If the gate changes, this filter has to change with it; that
    // coupling is the cost of reporting a number the gate defines.
    const requestEligible = {
      ...request,
      priority: { _in: ['HIGH', 'CRITICAL'] },
      nb_status: { _neq: 'DUPLICATE' },
      aggregation_key: { _not_in: [...EXCLUDED_TRIAGE_AGGREGATION_KEYS, 'HighErrorCriticalLogs', 'Anomaly'] },
    };

    try {
      return await queryGraphQL(
        ANALYTICS_AGGREGATES.replaceAll('__WHERE__', gqlStringify(request))
          .replaceAll('__WHERE_PREV__', gqlStringify(requestPrev))
          .replaceAll('__WHERE_ELIGIBLE__', gqlStringify(requestEligible)),
        'TroubleshootAnalyticsAggregates',
        {}
      );
    } catch (err) {
      console.error('Error in analyticsAggregates:', err);
      throw err;
    }
  },
  /**
   * DORA delivery metrics for Troubleshoot > Analytics (#300).
   *
   * What counts as a deploy, a failed deploy and a recovery is defined once, in
   * the event_groupings_v2 columns is_rollout / count_failed_changes /
   * minutes_to_resolve (api-server query/metadata.go). This only narrows rows
   * to Kubernetes workload changes and to the urgent issues the tab already
   * treats as eligible, and windows both on starts_at — when the change or the
   * outage happened, not when we ingested it.
   */
  doraAggregates: async function (data: { startDate: string; endDate: string; accountId?: string[] | string }) {
    const DISTINCT_WORKLOADS = '[{name: "event_count", expr: "distinct", args: ["account_id", "service_key"]}]';
    const DORA_AGGREGATES = `
    query TroubleshootDoraAggregates {
      deploys: event_groupings_v2(where: __WHERE_DEPLOYS__, group_by: [], columns: ["event_count", "count_failed_changes"]) {
        rows {
          event_count
          count_failed_changes
        }
      }

      deployed_workloads: event_groupings_v2(
        where: __WHERE_DEPLOYS__, group_by: [], column_transformations: ${DISTINCT_WORKLOADS}, columns: ["event_count"]
      ) {
        rows {
          event_count
        }
      }

      recovery: event_groupings_v2(where: __WHERE_RECOVERY__, group_by: [], columns: ["minutes_to_resolve", "count_resolved_issues"]) {
        rows {
          minutes_to_resolve
          count_resolved_issues
        }
      }
    }
    `;

    const accountIds = Array.isArray(data.accountId) ? data.accountId.filter(Boolean) : data.accountId ? [data.accountId] : [];
    const base: any = {
      ...(accountIds.length > 0 ? { account_id: { _in: accountIds } } : {}),
      _and: [{ starts_at: { _gte: data.startDate } }, { starts_at: { _lte: data.endDate } }],
    };
    // Same change definition the Deployment History card reads, limited to the
    // workload kinds the collector resolves service_key for. A row with no
    // service_key names no workload: it could never be marked failed, and every
    // such row would collapse into one "workload" in deployed_workloads.
    const deploys = {
      ...base,
      service_key: { _neq: '' },
      finding_type: { _eq: 'configuration_change' },
      aggregation_key: { _eq: 'ConfigurationChange/KubernetesResource/Change' },
      subject_type: { _in: ['deployment', 'statefulset', 'daemonset', 'rollout'] },
      is_rollout: { _eq: true },
    };
    // Urgent issues only, matching the severities that can fail a change.
    const recovery = { ...base, finding_type: { _eq: 'issue' }, priority: { _in: ['HIGH', 'CRITICAL'] } };

    try {
      return await queryGraphQL(
        DORA_AGGREGATES.replace(/__WHERE_DEPLOYS__/g, gqlStringify(deploys)).replace(/__WHERE_RECOVERY__/g, gqlStringify(recovery)),
        'TroubleshootDoraAggregates',
        {}
      );
    } catch (err) {
      console.error('Error in doraAggregates:', err);
      throw err;
    }
  },
  utilisationApi: async function (query: any) {
    const METRICS_QUERY_UTILISATION = `
    query MetricsQueryUtilisation($jsonFilter: jsonb!, $accountId: String!, $startTime: Float!, $endTime: Float!) {
      metrics_aggregate_utilisation(request: {account_id: $accountId, request: $jsonFilter, end_time: $endTime, start_time: $startTime}) {
        results
      }
    }    
    `;
    if (query.accountId === 'demo' || query.account_id === 'demo') return [];
    const data: any = {};
    const time1 = query.startDate;
    const time2 = query.endDate;
    const namespace = query.namespaceName || query.namespace_name;
    const workloadName = query.workloadName || query.workload_name;

    // 1. Pods (Most specific)
    if (query.pod_name && namespace) {
      data.kind = 'pod';
      data.workload_namespace = namespace;
      data.workload_name = query.pod_name;
    }
    // 2. PVCs (Specific resource)
    else if (query.pvcName && namespace) {
      data.kind = 'pvc';
      data.workload_namespace = namespace;
      data.pvc_name = query.pvcName;
    }
    // 3. Workloads (Deployments, StatefulSets, etc.)
    else if (workloadName && namespace) {
      data.kind = query.workloadType || 'workload';
      data.workload_namespace = namespace;
      data.workload_name = workloadName;
    }
    // 4. Namespaces (General)
    else if (namespace) {
      data.kind = 'namespace';
      data.workload_namespace = namespace;
    }
    // 5. Infrastructure (Nodes - usually non-namespaced)
    else if (query.nodeName || query.nodeIp || query.internalIp) {
      data.kind = query.kind || 'node';
      data.node_name = query.nodeName;
      data.node_ip = query.nodeIp;
      data.internal_ip = query.internalIp;
    } else if (query.kind) {
      data.kind = query.kind;
      data.workload_name = workloadName;
      data.container_name = query?.containerName;
    }
    data.metrics = query.metrics;
    data.instant = query.instant ?? false;
    data.regex = query?.regex || false;

    try {
      const response = await queryGraphQL(METRICS_QUERY_UTILISATION, 'MetricsQueryUtilisation', {
        accountId: query.accountId || query.account_id,
        startTime: time1,
        endTime: time2,
        jsonFilter: data,
      });
      const metricsResults = response?.data?.data?.metrics_aggregate_utilisation?.results || [];
      return metricsResults;
    } catch (err) {
      return err;
    }
  },
};

export default apiKubernetes1;
