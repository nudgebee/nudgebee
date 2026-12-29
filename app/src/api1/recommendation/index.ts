import { queryGraphQL, splitAndParallelQuery, gqlStringify, escapeLikePattern } from '@lib/HttpService';
import { GraphQLReadError, throwOnGraphQLErrors } from '@lib/accessDenied';
import { getGraphqlErrorMessage, mapUpstreamError } from '@lib/errorMessages';
export const RECOMMENDATION_STATUS = ['Open', 'Archive', 'Closed', 'Dismissed', 'Assigned', 'InProgress'];
export const RECOMMENDATION_SERVERITY = ['Critical', 'High', 'Medium', 'Low', 'Info'];
import ticketsApi from '@api1/tickets';
import { recommendationDetails } from './data';
import getMockData from '@api1/mock';
import { safeJSONParse } from 'src/utils/common';
import cache from '@lib/cache';

// Slim projection used by the Optimization → Summary tab. Excludes large JSON
// blobs (resource_meta, finops_score_breakdown) and unused fields
// (resource_cloud_service, finops_band) that the summary transformer never reads.
// Distinct from LIST_k8_RECOMMENDATION_SUMMARY below, which returns aggregate
// counts + spend totals for infographics.
export const LIST_k8_OPTIMISE_SUMMARY_RECOMMENDATIONS = `
query list_k8_recommendation_summary($limit:Int, $offset:Int) {
  recommendation: recommendations_list(where: __WHERE__, limit: $limit, offset:$offset, order_by: __ORDER_BY__) {
    rows{
      id
      account_id
      account_object_id
      resource_id
      resource_name
      resource_type
      resource_k8s_namespace
      severity
      category
      rule_name
      status
      recommendation
      estimated_savings
      finops_score
      created_at
      updated_at
    }
  }
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__){
    rows{
      count
    }
  }
}`;

const OPTIMISE_SUMMARY_RECS_CACHE_KEY = 'optimise_summary_recommendations';
const OPTIMISE_SUMMARY_RECS_TTL_SEC = 10 * 60; // 10 minutes — recommendations refresh on a ~6h cron

export interface RecommendationFacetFilters {
  safetyBand?: string[];
  savingsGte?: number;
  savingsLt?: number;
  updatedAtGte?: string;
  updatedAtLt?: string;
  /** First-raised bounds. Unlike updated_at, which the finops-score cron bumps
   *  every ~6h, created_at is a finding's real age. */
  createdAtGte?: string;
  createdAtLt?: string;
}

export function applyFacetFilters(
  gqlQuery: any,
  { safetyBand, savingsGte, savingsLt, updatedAtGte, updatedAtLt, createdAtGte, createdAtLt }: RecommendationFacetFilters
) {
  if (safetyBand && safetyBand.length > 0) {
    if (safetyBand.includes('unknown')) {
      // Rows never assessed carry no safety_band key in the breakdown JSONB;
      // the UI renders those as unknown, so the unknown filter matches NULL too.
      gqlQuery['_or'] = [{ safety_band: { _in: safetyBand } }, { safety_band: { _is_null: true } }];
    } else {
      gqlQuery['safety_band'] = { _in: safetyBand };
    }
  }
  const savings: any = {};
  if (savingsGte !== undefined) savings['_gte'] = savingsGte;
  if (savingsLt !== undefined) savings['_lt'] = savingsLt;
  if (Object.keys(savings).length > 0) gqlQuery['estimated_savings'] = savings;
  const updatedAt: any = {};
  if (updatedAtGte) updatedAt['_gte'] = updatedAtGte;
  if (updatedAtLt) updatedAt['_lt'] = updatedAtLt;
  if (Object.keys(updatedAt).length > 0) gqlQuery['updated_at'] = updatedAt;
  const createdAt: any = {};
  if (createdAtGte) createdAt['_gte'] = createdAtGte;
  if (createdAtLt) createdAt['_lt'] = createdAtLt;
  if (Object.keys(createdAt).length > 0) gqlQuery['created_at'] = createdAt;
}

export function invalidateOptimisationSummaryRecommendations() {
  cache.delWithSuffix(OPTIMISE_SUMMARY_RECS_CACHE_KEY);
}

// severity_weight must stay in the selection even though no consumer renders
// it: the query engine resolves an order_by column against the SELECT list, so
// callers ordering by severity_weight get an error - and an empty table - the
// moment it is dropped.
export const LIST_k8_RECOMMENDATIONS = `
query list_k8_recommendation($limit:Int, $offset:Int) {
  recommendation: recommendations_list(where: __WHERE__, limit: $limit, offset:$offset,order_by: __ORDER_BY__) {
    rows{
      resource_k8s_namespace
      resource_meta
      resource_name
      resource_type
      resource_region
      resource_id
      resource_cloud_service
      severity
      severity_weight
      category
      rule_name
      recommendation
      estimated_savings
      account_object_id
      status
      snoozed_until
      dismissed_reason
      updated_at
      created_at
      id
      account_id
      finops_score
      finops_band
      finops_score_breakdown
      safety_band
    }
  }
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__){
    rows{
      count
    }
  }
}`;

export const LIST_k8_RECOMMENDATION_SUMMARY = `
query k8s_recommendation_summary {
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__){
    rows{
      count
      sum_estimated_savings
    }
  }
  recommendation_expense_aggregate:recommendation_groupings_v2(where: __WHERE2__){
    rows{
      count
      sum_estimated_savings
    }
  }
}`;

export const LIST_k8_RECOMMENDATION_SUMMARY_BY_RULENAME = `
query k8s_recommendation_summary {
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__){
    rows{
      count
      sum_estimated_savings
      rule_name
      category
      severity
    }
  }
}`;

// Tenant-wide (not capped to any curated list) spend-by-account ranking — used
// to find the single account carrying the most $ at stake, decoupled from
// whatever subset of recommendations a curated list happens to have pulled.
export const LIST_k8_RECOMMENDATION_SUMMARY_BY_ACCOUNT = `
query k8s_recommendation_summary_by_account($limit: Int) {
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__, group_by: ["account_id"], order_by: [{column: "sum_estimated_savings", order: desc}], limit: $limit) {
    rows {
      account_id
      sum_estimated_savings
      count
    }
  }
}`;

export const LIST_k8_RECOMMENDATION_SAFETY_GROUPS = `
query k8s_recommendation_safety_groups {
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__){
    rows{
      count
      safety_band
      sum_estimated_savings
    }
  }
}`;

export const LIST_k8_SECURITY_RECOMMENDATIONS = `
query list_k8_recommendation($limit:Int, $offset:Int) {
  recommendation: recommendation_security_v2(where: __WHERE__, limit: $limit, offset:$offset,order_by: [{column:"severity_weight", order: desc}]) {
    rows{
      account_id
      severity
      recommendation
      image
      created_at
      id
      namespace
      workload_name
      workload_type
      package_id
      status
    }
  }
  recommendation_aggregate: recommendation_security_groupings_v2(where: __WHERE__){
    rows{
      count
    }
  }
}`;

export const getCisTicketReferenceId = (accountId: string, ruleId: string) => `${accountId}:Security:k8s-cis-1.23:${ruleId}`;

// account_id clause accepting one id or a list — the cross-account Security tab
// on /optimise always sends the explicit list of visible accounts so the
// account-first indexes keep serving the security queries.
const accountIdClause = (accountId: string | string[]) => (Array.isArray(accountId) ? { _in: accountId } : { _eq: accountId });

/**
 * Security rules that belong to a Kubernetes or VM sub-tab rather than to cloud
 * posture. `CIS` is kube-bench (KubeBenchRuleName in parser_stubs.go — uppercase,
 * and unrelated to the cloud `CIS…` families), so it is excluded here even though
 * the CIS Scan tab does not surface it yet.
 */
export const K8S_SECURITY_RULE_NAMES = ['image_scan', 'image_scan_summary', 'k8s-cis-1.23', 'CIS', 'vm_package_vulnerability'];

export const LIST_k8_SECURITY_CIS_RECOMMENDATIONS = `
query list_k8_recommendation($limit:Int, $offset:Int) {
  recommendation: recommendation_security_cis_groupings_v2(where: __WHERE__, limit: $limit, offset:$offset,order_by: [{column:"severity_weight", order: desc}]) {
    rows{
      account_id
      severity
      severity_weight
      rule_id
      rule_name      
      rule_description
      count
      updated_at
    }
  }
}`;

export const LIST_AUTO_OPTIMIZE = `
query listAutoOptimize {
  autooptimize_list(where:__WHERE__) {
    rows {
      id
      category
      status
      notification
      auto_optimize_resource_maps
    }
  }
}
`;

export const ETL_APPLY_RECOMMENDATION = `
mutation ApplyRecommendation($account_id: String!, $recommendation_id: String!, $data: jsonb, $provider: String, $provider_config: ProviderConfig) {
  recommendations_apply(object: {account_id: $account_id, recommendation_id: $recommendation_id, data: $data, provider: $provider, provider_config: $provider_config }) {
    data
  }
}
`;

export const ETL_APPLY_EVENT_RECOMMENDATION = `
mutation ApplyRecommendation($account_id: String!, $event_id: String!, $data: jsonb, $provider: String, $provider_config: ProviderConfig) {
  events_update_resolution(object: {account_id: $account_id, event_id: $event_id, data: $data, provider: $provider, provider_config: $provider_config }) {
    data
  }
}
`;

export type RollbackCheck = { allowed: boolean; reason: string };
export const ROLLBACK_CHECK_SHARED_MS = 30000;
const rollbackChecks = new Map<string, { at: number; answer: Promise<RollbackCheck | null> }>();

export const EVENTS_CHECK_ROLLBACK = `
query EventsCheckRollback($account_id: String!, $event_id: String!, $change_event_id: String) {
  events_check_rollback(account_id: $account_id, event_id: $event_id, change_event_id: $change_event_id) {
    allowed
    reason
  }
}
`;

export const ETL_CREATE_TICKET_RESOLUTION = `
mutation CreateTicketResolution($account_id: String!, $recommendation_id: String!, $ticket_id: String!, $ticket_key: String) {
  recommendations_create_ticket_resolution(object: {account_id: $account_id, recommendation_id: $recommendation_id, ticket_id: $ticket_id, ticket_key: $ticket_key }) {
    status
  }
}
`;

export const ETL_UPDATE_RECOMMENDATION_DISMISSAL = `
mutation UpdateRecommendationDismissal($account_id: String!, $recommendation_id: String!, $dismissed: Boolean!, $reason: String, $snoozed_until: String) {
  recommendations_update_dismissal(object: {account_id: $account_id, recommendation_id: $recommendation_id, dismissed: $dismissed, reason: $reason, snoozed_until: $snoozed_until }) {
    status
    applied
    message
  }
}
`;

export const ETL_RETRY_RECOMMENDATION_RESOLUTION = `
mutation RetryRecommendationResolution($account_id: String!, $resolution_id: String!) {
  recommendation_resolution_retry(object: {account_id: $account_id, resolution_id: $resolution_id }) {
    status
    message
  }
}
`;

export const GET_SECURITY_RECOMMENDATION_LISTING_APPS = `
query get_security_recommendation {
  recommendation_security_groupings_v2(where:__WHERE__, order_by:[{column: "count_image", order: desc}, {column: "count_severity_critical", order: desc},{column: "count_severity_high", order: desc},{column: "count_severity_medium", order: desc},{column: "count_severity_low", order: desc}]) {
    rows {
      count_severity_low
      count_image
      account_id
      tenant_id
      count_severity_high
      count_severity_critical
      count_severity_medium
      count_severity_info
      workload_name
      namespace
    }
  }
}
`;
export const LIST_k8_RECOMMENDATIONS_AGGREGATE = `
query ListK8sRecommendationAggregate {
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__) {
    rows {
      count
    }
  }
}`;

export const GET_SECURITY_RECOMMENDATION_LISTING_IMAGES = `query get_security_recommendation {
  recommendation_security_groupings_v2(where:__WHERE__, order_by:[ {column: "count_severity_critical", order: desc},{column: "count_severity_high", order: desc},{column: "count_severity_medium", order: desc},{column: "count_severity_low", order: desc}]) {
    rows {
      count_severity_low
      account_id
      tenant_id
      count_severity_high
      count_severity_critical
      count_severity_medium
      count_severity_info
      image
      package_id
      created_at
      max_scan_status
    }
  }
}`;

export const GET_SECURITY_RECOMMENDATION_LISTING_CVE = `
query get_security_recommendation {
  recommendation_security_groupings_v2(where:__WHERE__, order_by: {column: "severity_weight", order: desc}) {
    rows {
      account_id
      tenant_id
      vulnerability_id
      severity
      count_image
      count_workload_name
      severity_weight
      count
    }
  }
}`;

// Every other place this CVE appears — the blast radius shown in the finding
// panel's "Also affects" tab. Grouped by the resource that carries it, so one
// row is one image on one workload.
export const GET_SECURITY_FINDINGS_BY_VULNERABILITY = `
query get_security_recommendation($limit: Int) {
  recommendation_security_groupings_v2(where:__WHERE__, group_by: ["account_id", "namespace", "workload_name", "image"], order_by: [{column: "count", order: desc}], limit: $limit) {
    rows {
      account_id
      namespace
      workload_name
      image
      count
    }
  }
}
`;

// The same CIS rule on every other cluster in scope — the rule-level analogue of
// a CVE's blast radius, and the reason a cross-account Security tab can answer
// "is this one cluster or all of them?".
export const GET_CIS_RULE_ACROSS_ACCOUNTS = `
query list_k8_recommendation {
  recommendation: recommendation_security_cis_groupings_v2(where: __WHERE__, group_by: ["account_id"], order_by: [{column: "count", order: desc}]) {
    rows {
      account_id
      count
    }
  }
}
`;

// Cloud posture checks rolled up by rule. The cloud page lists these flat, one
// row per resource; across accounts that is thousands of rows for ~99 distinct
// checks, so the cross-account view groups and drills down instead.
/**
 * Open Security findings per rule, for the sub-tab count badges.
 *
 * One grouped aggregate rather than four aliased ones: `rule_name` already
 * determines which sub-tab a finding belongs to, so a single group_by answers
 * all four counts and the caller buckets the ~100 rows locally. Four separate
 * COUNTs would make the query engine scan the same rows four times to produce
 * strictly less information.
 */
export const GET_SECURITY_TAB_COUNTS = `
query security_tab_counts {
  recommendation: recommendation_groupings_v2(where: __WHERE__, group_by: ["rule_name"]) {
    rows {
      rule_name
      count
    }
  }
}
`;

export const GET_CLOUD_POSTURE_RULES = `
query cloud_posture_rules {
  recommendation: recommendation_groupings_v2(where: __WHERE__, group_by: ["rule_name", "severity", "account_id"]) {
    rows {
      rule_name
      severity
      account_id
      count
    }
  }
}
`;

// The resources failing one cloud posture check, across the accounts in view.
//
// severity_weight is selected as well as ordered on, and must be: the query
// engine emits the bare column name in ORDER BY, which Postgres resolves
// against the SELECT alias — ordering by an unselected column fails the whole
// statement. Same reason api1/vm selects it.
export const GET_CLOUD_POSTURE_RESOURCES = `
query cloud_posture_resources($limit: Int, $offset: Int) {
  recommendation: recommendations_list(where: __WHERE__, limit: $limit, offset: $offset, order_by: [{column: "severity_weight", order: desc}]) {
    rows {
      id
      account_id
      severity
      severity_weight
      status
      resource_name
      resource_id
      recommendation
      updated_at
    }
  }
  recommendation_aggregate: recommendation_groupings_v2(where: __WHERE__) {
    rows {
      count
    }
  }
}
`;

export const GET_SECURITY_SEVERITY_GROUPING = `
query get_security_severity_groupings {
  recommendation_security_groupings_v2(where:__WHERE__) {
    rows {
      account_id
      tenant_id
      count_severity_high
      count_severity_medium
      count_severity_low
      count_severity_critical
      count_workload_name
      count_image
      count_vulnerability_id
    }
  }
}
`;

export const K8S_OPTIMIZE_SUMMARY_INFOGRAPHICS = `
query K8sOptimizeSummaryInfographics($accountId: String) {
  workload_rightsize: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["RightSizing"]}, rule_name: {_in: ["pod_right_sizing"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  replica_rightsize: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["RightSizing"]}, rule_name: {_in: ["replica_right_sizing"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  pv_rightsize: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["RightSizing"]}, rule_name: {_in: ["pv_rightsize"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  spot_instance: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["K8sSpotRecommendation"]}, rule_name: {_in: ["Spot instance recommendation"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  unused_pvc: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["RightSizing"]}, rule_name: {_in: ["unused_pvc"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  abandoned_resource: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["RightSizing"]}, rule_name: {_in: ["abandoned_resource"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
      sum_estimated_savings
    }
  }
  count_recommendations: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
    }
  }
  count_optimize_recommendations: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["K8sSpotRecommendation","RightSizing"]},status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
    }
  }
  count_unset_request_recommendations: recommendation_groupings_v2(where: {account_id: {_eq: $accountId}, category: {_in: ["Configuration"]}, rule_name: {_in: ["pod_right_sizing"]}, status: {_in: ["Open", "InProgress"]}}) {
    rows {
      count
    }
  }
}
`;

export const NODE_RECOMMENDATION = `
mutation NodeRecommendation($account: String!, $graviton: Boolean!, $instance_groups: [String!]!, $tenant_id: String!, $number_of_recommendations: Int) {
  ml_generate_node_recommendations(account: $account, graviton: $graviton, preferred_instance_groups: $instance_groups, tenant: $tenant_id, number_of_recommendations: $number_of_recommendations) {
    data
  }
}
`;

async function getK8sRecommendationMockData({
  _accountId,
  category,
  ruleName,
  limit = 10,
  offset = 0,
}: {
  _accountId?: string;
  category?: string;
  ruleName?: string | string[];
  severity?: string | string[];
  status?: string[];
  resourceNamespace?: string;
  resourceWorkloadType?: string;
  orderBy?: string;
  orderAsc?: boolean;
  limit?: number;
  offset?: number;
}) {
  const sliceRecommendations = (data: any) => {
    const all = data?.recommendation ?? [];
    const totalCount = data?.recommendation_aggregate?.aggregate?.count ?? all.length;
    return {
      ...data,
      recommendation: all.slice(Number(offset), Number(offset) + Number(limit)),
      recommendation_aggregate: { aggregate: { count: totalCount } },
    };
  };
  const recommendationDemo = await getMockData('recommendations');
  if (category === 'InfraUpgrade' && ruleName === 'k8s_api_deprecated') {
    return {
      data: sliceRecommendations(recommendationDemo.k8s_api_deleted.data),
    };
  } else if (category === 'InfraUpgrade' && ruleName === 'helm_chart_upgrade') {
    return {
      data: sliceRecommendations(recommendationDemo.HelmUpgrade.data),
    };
  } else if (category === 'RightSizing' && ruleName === 'pod_right_sizing') {
    return {
      data: sliceRecommendations(recommendationDemo.RightSizing.list_k8_recommendation.data),
    };
  } else if (category === 'RightSizing' && ruleName === 'unused_pvc') {
    return {
      data: sliceRecommendations(recommendationDemo.UnusedVolume.list_k8_recommendation.data),
    };
  } else if (category === 'Configuration' && ruleName === 'certificate_expiry') {
    return {
      data: sliceRecommendations(recommendationDemo.CertificateExpiry.data),
    };
  } else if (category === 'Configuration') {
    return {
      data: sliceRecommendations(recommendationDemo.BestPractices.list_k8_recommendation.data),
    };
  } else if (category === 'RightSizing' && ruleName === 'abandoned_resource') {
    return {
      data: sliceRecommendations(recommendationDemo.AbandonedApplications.list_k8_recommendation.data),
    };
  } else if (category === 'RightSizing' && ruleName === 'pv_rightsize') {
    return {
      data: sliceRecommendations(recommendationDemo.PVRightSizing.list_k8_recommendation.data),
    };
  } else if (category === 'RightSizing' && ruleName === 'replica_right_sizing') {
    return {
      data: sliceRecommendations(recommendationDemo.ReplicaRightSizing.list_k8_recommendation.data),
    };
  } else if (category === 'K8sSpotRecommendation') {
    return {
      data: sliceRecommendations(recommendationDemo.SpotRecommendation.list_k8_recommendation.data),
    };
  } else if (category === 'Security' && ruleName === 'k8s-cis-1.23') {
    return {
      data: recommendationDemo.CIS,
    };
  } else if (category === 'Security' && ruleName === 'image_scan') {
    return {
      data: {
        recommendation: recommendationDemo.image_scan.data.recommendation?.rows,
        recommendation_aggregate: recommendationDemo.image_scan.data.recommendation_aggregate?.rows[0],
      },
    };
  }
}

async function getK8sRecommendationSummaryMockData({
  _accountId,
  category,
  ruleName,
  _severity,
  _status = ['Open', 'Assigned'],
  _resourceWorkloadType,
  _resourceNamespace,
}: {
  _accountId: string;
  category?: string;
  ruleName?: string | string[];
  _severity?: string | string[];
  _status?: string[];
  _resourceWorkloadType?: string;
  _resourceNamespace?: string;
}) {
  const recommendationDemo = await getMockData('recommendations');
  if (category === 'InfraUpgrade' && ruleName === 'k8s_api_deleted') {
    return {
      data: recommendationDemo.k8s_api_deleted.k8s_recommendation_summary,
    };
  } else if (category === 'InfraUpgrade' && ruleName === 'helm_chart_upgrade') {
    return {
      data: recommendationDemo.HelmUpgrade.k8s_recommendation_summary,
    };
  } else if (category === 'RightSizing' && ruleName === 'pod_right_sizing') {
    return {
      data: recommendationDemo.RightSizing.k8s_recommendation_summary.data,
    };
  } else if (category === 'RightSizing' && ruleName === 'unused_pvc') {
    return {
      data: recommendationDemo.UnusedVolume.k8s_recommendation_summary.data,
    };
  } else if (category === 'Configuration' && ruleName === 'certificate_expiry') {
    const certCount = recommendationDemo.CertificateExpiry.data?.recommendation?.length ?? 0;
    return {
      data: {
        recommendation_aggregate: { aggregate: { count: certCount, sum: { estimated_savings: 0 } } },
      },
    };
  } else if (category === 'Configuration') {
    return {
      data: recommendationDemo.BestPractices.k8s_recommendation_summary.data,
    };
  } else if (category === 'RightSizing' && ruleName === 'abandoned_resource') {
    return {
      data: recommendationDemo.AbandonedApplications.k8s_recommendation_summary.data,
    };
  } else if (category === 'RightSizing' && ruleName === 'pv_rightsize') {
    return {
      data: recommendationDemo.PVRightSizing.k8s_recommendation_summary.data,
    };
  } else if (category === 'RightSizing' && ruleName === 'replica_right_sizing') {
    return {
      data: recommendationDemo.ReplicaRightSizing.k8s_recommendation_summary.data,
    };
  } else if (category === 'K8sSpotRecommendation') {
    return {
      data: recommendationDemo.SpotRecommendation.k8s_recommendation_summary.data,
    };
  }
}

const apiRecommendations = {
  async getAutoOptimize(query: any) {
    if (query?.accountId === 'demo') {
      const demoData: any = await getMockData('k8s-auto-optimize');
      const allDemoAutoPilots: any[] = demoData?.auto_pilot ?? [];
      const categories = query.category ? (Array.isArray(query.category) ? query.category : [query.category]) : null;
      const filtered = categories ? allDemoAutoPilots.filter((ap: any) => categories.includes(ap.category)) : allDemoAutoPilots;
      return { data: { auto_pilot: filtered } };
    }
    try {
      const gqlQuery: any = {};
      if (query.accountId) {
        gqlQuery['account_id'] = { _eq: query.accountId };
      }
      if (query.category) {
        if (Array.isArray(query.category)) {
          gqlQuery['category'] = { _in: query.category };
        } else {
          gqlQuery['category'] = { _eq: query.category };
        }
      }
      if (query.status) {
        gqlQuery['status'] = { _eq: query.status };
      }
      const response = await queryGraphQL(LIST_AUTO_OPTIMIZE.replaceAll('__WHERE__', gqlStringify(gqlQuery)), 'listAutoOptimize', {});
      const autoPilotRows = response?.data?.data?.autooptimize_list?.rows?.map((item: any) => ({
        ...item,
        auto_optimize_resource_maps:
          typeof item.auto_optimize_resource_maps === 'string' ? JSON.parse(item.auto_optimize_resource_maps) : item.auto_optimize_resource_maps,
        notification: typeof item.notification === 'string' ? JSON.parse(item.notification) : item.notification,
      }));
      return {
        data: {
          auto_pilot: autoPilotRows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  async getK8sRecommendation({
    accountId,
    category,
    ruleName,
    excludeRuleName,
    severity,
    status = ['Open', 'Assigned'],
    resourceNamespace,
    resourceWorkloadType,
    resourceWorkloadName,
    accountObjectId,
    search,
    recommendation,
    resourceMeta,
    orderBy = 'estimated_savings',
    orderAsc = false,
    limit = 10,
    offset = 0,
    fetchTicket = false,
    serviceName = '',
    version = 0,
    resource_ids,
    recommendationId,
    safetyBand,
    savingsGte,
    savingsLt,
    updatedAtGte,
    updatedAtLt,
    createdAtGte,
    createdAtLt,
  }: {
    accountId?: string | string[];
    category?: string;
    ruleName?: string | string[];
    excludeRuleName?: string[];
    severity?: string | string[];
    status?: string[];
    resourceNamespace?: string;
    resourceWorkloadType?: string;
    resourceWorkloadName?: string;
    accountObjectId?: string;
    /** Free-text search: matches account_object_id OR resource_name. Configuration
     *  findings key account_object_id on opaque ids (CIS test numbers, cert ids),
     *  so matching only that field misses the name the table displays. */
    search?: string;
    recommendation?: any;
    resourceMeta?: any;
    orderBy?: any;
    orderAsc?: boolean;
    limit?: number;
    offset?: number;
    fetchTicket?: boolean;
    serviceName?: string;
    version?: number;
    resource_ids?: string[];
    recommendationId?: string;
  } & RecommendationFacetFilters) {
    try {
      if (accountId === 'demo') {
        return await getK8sRecommendationMockData({
          _accountId: accountId,
          category,
          ruleName,
          severity,
          status,
          resourceNamespace,
          resourceWorkloadType,
          orderBy,
          orderAsc,
          limit,
          offset,
        });
      }

      const gqlQuery: any = {};
      if (recommendationId) {
        gqlQuery['id'] = { _eq: recommendationId };
      }
      if (Array.isArray(accountId)) {
        gqlQuery['account_id'] = { _in: accountId };
      } else if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (accountObjectId) {
        gqlQuery['account_object_id'] = { _ilike: '%' + accountObjectId + '%' };
      }
      if (search && search.trim()) {
        // `search` matches account_object_id or the active resource's name, as two
        // indexed lookups (api-server query/recommendation_search.go). The old _or on
        // resource_name made the server join every recommendation before filtering.
        // Trimmed so a whitespace-only term doesn't become a near-wildcard '%  %' match;
        // escaped so a typed % or _ is matched literally.
        gqlQuery['search'] = { _ilike: '%' + escapeLikePattern(search.trim()) + '%' };
      }
      if (Array.isArray(category)) {
        gqlQuery['category'] = { _in: category };
      } else if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (Array.isArray(ruleName)) {
        gqlQuery['rule_name'] = { _in: ruleName };
      } else if (ruleName) {
        gqlQuery['rule_name'] = { _eq: ruleName };
      } else if (excludeRuleName && excludeRuleName.length > 0) {
        // Only when no explicit rule is requested: the api-server pushes an `_in`
        // on rule_name into its subquery and drops the column's other operators,
        // so `_in` and `_not_in` cannot be combined. An explicit rule is already
        // narrower than the exclusion, so skipping it here loses nothing.
        gqlQuery['rule_name'] = { _not_in: excludeRuleName };
      }
      if (Array.isArray(severity)) {
        gqlQuery['severity'] = { _in: severity };
      } else if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      if (recommendation) {
        gqlQuery['recommendation'] = { _contains: JSON.stringify(recommendation) };
      }
      if (resourceMeta) {
        gqlQuery['resource_meta'] = { _contains: JSON.stringify(resourceMeta) };
      }
      if (resourceNamespace) {
        gqlQuery['resource_k8s_namespace'] = { _eq: resourceNamespace };
      }

      if (resourceWorkloadType) {
        gqlQuery['resource_type'] = { _eq: resourceWorkloadType };
      }
      if (resourceWorkloadName) {
        gqlQuery['resource_name'] = { _ilike: resourceWorkloadName + '%' };
      }
      if (serviceName) {
        gqlQuery['resource_cloud_service'] = { _eq: serviceName };
      }
      if (version > 0) {
        gqlQuery['_and'] = [
          {
            _or: [
              {
                deleted_version: {
                  _eq: version,
                },
              },
              {
                deprecated_version: {
                  _eq: version,
                },
              },
            ],
          },
        ];
      }
      if (resource_ids) {
        gqlQuery['resource_id'] = { _in: resource_ids };
      }
      applyFacetFilters(gqlQuery, { safetyBand, savingsGte, savingsLt, updatedAtGte, updatedAtLt, createdAtGte, createdAtLt });
      let query = LIST_k8_RECOMMENDATIONS;
      if (typeof orderBy === 'string') {
        query = query.replaceAll('__ORDER_BY__', `{column: "${orderBy}", order: ${orderAsc ? 'asc' : 'desc_nulls_last'} }`);
      } else if (Object.keys(orderBy).length !== 0) {
        query = query.replaceAll('__ORDER_BY__', `{column: "${orderBy.name}", order: ${orderBy.order} }`);
      } else {
        query = query.replaceAll('__ORDER_BY__', '[{column: "estimated_savings", order:desc}, {column: "severity", order:desc}]');
      }
      query = query.replaceAll('__WHERE__', gqlStringify(gqlQuery, []));

      const response = await queryGraphQL(query, 'list_k8_recommendation', {
        limit: limit,
        offset: offset,
      });

      // data update so that rest of things work same
      response?.data?.data?.recommendation?.rows?.forEach((item: any) => {
        if (item.recommendation) {
          const recommendation = safeJSONParse(item.recommendation);
          if (recommendation) {
            item.recommendation = recommendation;
            if (item.estimated_savings != null && category == 'InfraUpgrade') {
              item.recommendation.estimated_savings = item.estimated_savings;
            }
          }
        }
        item.cloud_resourse = {
          name: item.resource_name,
          id: item.resource_id,
          type: item.resource_type,
          meta: item.resource_meta ? JSON.parse(item.resource_meta) : {},
        };
      });

      if (fetchTicket) {
        const recommendationIds = response?.data?.data?.recommendation?.rows?.map((item: any) => item.id) || [];
        if (recommendationIds.length > 0) {
          const tickets: any = await ticketsApi.listTicketsSummary({ reference_id: recommendationIds });
          const ticketReferenceMap = new Map();
          tickets?.data?.tickets.forEach((element: any) => {
            ticketReferenceMap.set(element.reference_id, element);
          });

          response.data.data.recommendation.rows.forEach((item: any) => {
            item.ticket = ticketReferenceMap.get(item.id);
            return item;
          });

          // Fetch active PR resolutions for listed recommendations
          const resolutionMap: any = await this.listActiveResolutionsByRecommendationIds(recommendationIds);
          response.data.data.recommendation.rows.forEach((item: any) => {
            item.resolution = resolutionMap.get(item.id) || null;
            return item;
          });
        }
      }
      return {
        data: {
          recommendation: response?.data?.data?.recommendation?.rows,
          recommendation_aggregate: {
            aggregate: {
              count: response?.data?.data?.recommendation_aggregate?.rows[0]?.count,
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  // Slim, cached fetcher dedicated to the Optimization → Summary tab.
  // Returns only the fields used by transformApiToInsight, with a 10-min TTL cache.
  // Invalidated by invalidateOptimisationSummaryRecommendations() when state mutates.
  async getOptimisationSummaryRecommendations({
    category,
    excludeRuleName,
    status = ['Open', 'InProgress'],
    orderBy = 'finops_score',
    orderAsc = false,
    limit = 100,
    refresh = false,
  }: {
    category?: string[];
    excludeRuleName?: string[];
    status?: string[];
    orderBy?: string;
    orderAsc?: boolean;
    limit?: number;
    refresh?: boolean;
  }) {
    const cacheSuffix = {
      category: (category || []).join(','),
      excludeRuleName: (excludeRuleName || []).join(','),
      status: status.join(','),
      orderBy,
      orderAsc,
      limit,
    };
    if (!refresh) {
      const cached = cache.getWithSuffix(OPTIMISE_SUMMARY_RECS_CACHE_KEY, null, cacheSuffix);
      if (cached) return cached;
    }

    const where: any = {};
    if (category && category.length > 0) where['category'] = { _in: category };
    if (excludeRuleName && excludeRuleName.length > 0) where['rule_name'] = { _not_in: excludeRuleName };
    if (status && status.length > 0) where['status'] = { _in: status };

    let query = LIST_k8_OPTIMISE_SUMMARY_RECOMMENDATIONS;
    query = query.replaceAll('__ORDER_BY__', `{column: "${orderBy}", order: ${orderAsc ? 'asc' : 'desc_nulls_last'} }`);
    query = query.replaceAll('__WHERE__', gqlStringify(where, []));

    try {
      const response = await queryGraphQL(query, 'list_k8_recommendation_summary', { limit, offset: 0 });
      const rows = response?.data?.data?.recommendation?.rows ?? [];
      rows.forEach((item: any) => {
        if (typeof item.recommendation === 'string') {
          const parsed = safeJSONParse(item.recommendation);
          if (parsed) item.recommendation = parsed;
        }
      });
      // True count across the full `where` match, independent of `limit` — the
      // Summary tab's curated list only ever pulls the top N rows, so callers
      // that need "N of TOTAL" framing (e.g. the headline briefing) can't infer
      // the total from rows.length once the result set exceeds `limit`.
      const totalCount = response?.data?.data?.recommendation_aggregate?.rows?.[0]?.count ?? rows.length;
      const result = { data: { recommendation: rows, recommendation_aggregate: { aggregate: { count: totalCount } } } };
      cache.setWithSuffix(OPTIMISE_SUMMARY_RECS_CACHE_KEY, result, cacheSuffix, OPTIMISE_SUMMARY_RECS_TTL_SEC);
      return result;
    } catch (error) {
      console.error('getOptimisationSummaryRecommendations error', error);
      return { data: { recommendation: [] } };
    }
  },

  async getK8sRecommendationSummary({
    accountId,
    accountObjectId,
    category,
    ruleName,
    severity,
    status = ['Open', 'Assigned'],
    recommendation,
    resourceWorkloadType,
    resourceNamespace,
    serviceName = '',
    resource_ids,
    version = 0,
  }: {
    accountId: string;
    accountObjectId?: string;
    category?: string;
    ruleName?: string | string[];
    severity?: string;
    status?: string[];
    recommendation?: any;
    resourceWorkloadType?: string;
    resourceNamespace?: string;
    resourceMeta?: any;
    serviceName?: string;
    resource_ids?: string[];
    version?: number;
  }) {
    if (accountId === 'demo') {
      return await getK8sRecommendationSummaryMockData({
        _accountId: accountId,
        category,
        ruleName,
        _severity: severity,
        _status: status,
        _resourceWorkloadType: resourceWorkloadType,
        _resourceNamespace: resourceNamespace,
      });
    }

    try {
      const gqlQuery: any = {};
      if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (accountObjectId) {
        gqlQuery['account_object_id'] = { _ilike: '%' + accountObjectId + '%' };
      }
      if (Array.isArray(category)) {
        gqlQuery['category'] = { _in: category };
      } else if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (Array.isArray(ruleName)) {
        gqlQuery['rule_name'] = { _in: ruleName };
      } else if (ruleName) {
        gqlQuery['rule_name'] = { _eq: ruleName };
      }
      if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      if (recommendation) {
        gqlQuery['recommendation'] = { _contains: JSON.stringify(recommendation) };
      }
      if (resourceWorkloadType) {
        gqlQuery['resource_type'] = { _eq: resourceWorkloadType };
      }
      if (resourceNamespace) {
        gqlQuery['resource_k8s_namespace'] = { _eq: resourceNamespace };
      }
      if (serviceName) {
        gqlQuery['resource_cloud_service'] = { _eq: serviceName };
      }
      if (resource_ids) {
        gqlQuery['resource_id'] = { _in: resource_ids };
      }
      if (version > 0) {
        gqlQuery['_and'] = [
          {
            _or: [
              {
                deleted_version: {
                  _eq: version,
                },
              },
              {
                deprecated_version: {
                  _eq: version,
                },
              },
            ],
          },
        ];
      }
      const where2: any = {
        ...(accountId ? { account_id: { _eq: accountId } } : {}),
        category: { _eq: 'RightSizing' },
        rule_name: { _eq: 'pod_right_sizing' },
        status: { _in: ['Open', 'InProgress'] },
        estimated_savings: { _lt: 0 },
      };
      const query = LIST_k8_RECOMMENDATION_SUMMARY.replace('__WHERE2__', gqlStringify(where2)).replace('__WHERE__', gqlStringify(gqlQuery));

      const response = await queryGraphQL(query, 'k8s_recommendation_summary', {});

      return {
        data: {
          recommendation_aggregate: {
            aggregate: {
              count: response?.data?.data?.recommendation_aggregate?.rows?.[0]?.count,
              sum: {
                estimated_savings: response?.data?.data?.recommendation_aggregate?.rows?.[0]?.sum_estimated_savings,
              },
            },
          },
          recommendation_expense_aggregate: {
            aggregate: {
              count: response?.data?.data?.recommendation_expense_aggregate?.rows?.[0]?.count,
              sum: {
                estimated_savings: response?.data?.data?.recommendation_expense_aggregate?.rows?.[0]?.sum_estimated_savings,
              },
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async getK8sRecommendationSummaryByRuleName({
    accountId,
    accountObjectId,
    search,
    category,
    ruleName,
    excludeRuleName,
    severity,
    status = ['Open', 'Assigned'],
    recommendation,
    resourceWorkloadType,
    resourceNamespace,
    serviceName = '',
    resource_ids,
    version = 0,
    safetyBand,
    savingsGte,
    savingsLt,
    updatedAtGte,
    updatedAtLt,
    createdAtGte,
    createdAtLt,
  }: {
    accountId: string | string[];
    accountObjectId?: string;
    /** Free-text search: matches account_object_id OR resource_name (see getK8sRecommendation). */
    search?: string;
    category?: string;
    ruleName?: string | string[];
    excludeRuleName?: string[];
    severity?: string | string[];
    status?: string[];
    recommendation?: any;
    resourceWorkloadType?: string;
    resourceNamespace?: string;
    resourceMeta?: any;
    serviceName?: string;
    resource_ids?: string[];
    version?: number;
  } & RecommendationFacetFilters) {
    if (accountId === 'demo') {
      return await getK8sRecommendationSummaryMockData({
        _accountId: accountId,
        category,
        ruleName,
        _severity: severity,
        _status: status,
        _resourceWorkloadType: resourceWorkloadType,
        _resourceNamespace: resourceNamespace,
      });
    }

    try {
      const gqlQuery: any = {};
      if (Array.isArray(accountId)) {
        gqlQuery['account_id'] = { _in: accountId };
      } else if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (accountObjectId) {
        gqlQuery['account_object_id'] = { _ilike: '%' + accountObjectId + '%' };
      }
      if (search && search.trim()) {
        // `search` matches account_object_id or the active resource's name, as two
        // indexed lookups (api-server query/recommendation_search.go). The old _or on
        // resource_name made the server join every recommendation before filtering.
        // Trimmed so a whitespace-only term doesn't become a near-wildcard '%  %' match;
        // escaped so a typed % or _ is matched literally.
        gqlQuery['search'] = { _ilike: '%' + escapeLikePattern(search.trim()) + '%' };
      }
      if (Array.isArray(category)) {
        gqlQuery['category'] = { _in: category };
      } else if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (Array.isArray(ruleName)) {
        gqlQuery['rule_name'] = { _in: ruleName };
      } else if (ruleName) {
        gqlQuery['rule_name'] = { _eq: ruleName };
      } else if (excludeRuleName && excludeRuleName.length > 0) {
        // See getK8sRecommendation: `_in` and `_not_in` cannot coexist on rule_name.
        gqlQuery['rule_name'] = { _not_in: excludeRuleName };
      }
      if (Array.isArray(severity)) {
        gqlQuery['severity'] = { _in: severity };
      } else if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      if (recommendation) {
        gqlQuery['recommendation'] = { _contains: JSON.stringify(recommendation) };
      }
      if (resourceWorkloadType) {
        gqlQuery['resource_type'] = { _eq: resourceWorkloadType };
      }
      if (resourceNamespace) {
        gqlQuery['resource_k8s_namespace'] = { _eq: resourceNamespace };
      }
      if (Array.isArray(serviceName)) {
        gqlQuery['resource_cloud_service'] = { _in: serviceName };
      } else if (serviceName) {
        gqlQuery['resource_cloud_service'] = { _eq: serviceName };
      }
      if (resource_ids) {
        gqlQuery['resource_id'] = { _in: resource_ids };
      }
      if (version > 0) {
        gqlQuery['_and'] = [
          {
            _or: [
              {
                deleted_version: {
                  _eq: version,
                },
              },
              {
                deprecated_version: {
                  _eq: version,
                },
              },
            ],
          },
        ];
      }
      applyFacetFilters(gqlQuery, { safetyBand, savingsGte, savingsLt, updatedAtGte, updatedAtLt, createdAtGte, createdAtLt });
      const query = LIST_k8_RECOMMENDATION_SUMMARY_BY_RULENAME.replace('__WHERE__', gqlStringify(gqlQuery));

      const response = await queryGraphQL(query, 'k8s_recommendation_summary', {});
      return response?.data?.data?.recommendation_aggregate?.rows || [];
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  // Tenant-wide $-at-stake ranking by account, for a cross-account "worst
  // account" callout. Deliberately takes no accountId — call it only when
  // viewing all accounts; once a single account is selected there is nothing
  // to rank against.
  async getK8sRecommendationSummaryByAccount({
    accountId,
    category,
    excludeRuleName,
    status = ['Open', 'Assigned'],
    limit = 1,
  }: {
    /** Narrows the ranking to a subset of accounts — mirrors the `_in` scoping
     *  on getK8sRecommendationSummaryByRuleName. Omitted ⇒ every account. */
    accountId?: string | string[];
    category?: string | string[];
    excludeRuleName?: string[];
    status?: string[];
    limit?: number;
  }): Promise<{ account_id: string; sum_estimated_savings: number; count: number }[]> {
    try {
      const gqlQuery: any = {};
      if (Array.isArray(accountId)) {
        gqlQuery['account_id'] = { _in: accountId };
      } else if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (Array.isArray(category)) {
        gqlQuery['category'] = { _in: category };
      } else if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (excludeRuleName && excludeRuleName.length > 0) {
        gqlQuery['rule_name'] = { _not_in: excludeRuleName };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      const query = LIST_k8_RECOMMENDATION_SUMMARY_BY_ACCOUNT.replace('__WHERE__', gqlStringify(gqlQuery));
      const response = await queryGraphQL(query, 'k8s_recommendation_summary_by_account', { limit });
      return response?.data?.data?.recommendation_aggregate?.rows || [];
    } catch (error) {
      console.error('getK8sRecommendationSummaryByAccount error', error);
      return [];
    }
  },

  // Per-safety-band counts for the Safety filter chips. Same scoping params as
  // the rule-name summary above, minus safetyBand itself (a facet's own counts
  // must not shrink when that facet is selected).
  async getK8sRecommendationSafetyGroups({
    accountId,
    accountObjectId,
    search,
    category,
    ruleName,
    excludeRuleName,
    severity,
    status = ['Open', 'Assigned'],
    savingsGte,
    savingsLt,
    updatedAtGte,
    updatedAtLt,
    createdAtGte,
    createdAtLt,
  }: {
    accountId: string | string[];
    accountObjectId?: string;
    /** Free-text search: matches account_object_id OR resource_name (see getK8sRecommendation). */
    search?: string;
    category?: string | string[];
    ruleName?: string | string[];
    excludeRuleName?: string[];
    severity?: string | string[];
    status?: string[];
  } & Omit<RecommendationFacetFilters, 'safetyBand'>): Promise<{ count: number; safety_band: string | null; sum_estimated_savings: number }[]> {
    if (accountId === 'demo') {
      return [];
    }
    try {
      const gqlQuery: any = {};
      if (Array.isArray(accountId)) {
        gqlQuery['account_id'] = { _in: accountId };
      } else if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (accountObjectId) {
        gqlQuery['account_object_id'] = { _ilike: '%' + accountObjectId + '%' };
      }
      if (search && search.trim()) {
        // Same `search` as getK8sRecommendation, so the safety chips count the
        // rows the table lists. Trimmed so a whitespace-only term doesn't become a
        // near-wildcard '%  %' match; escaped so a typed % or _ is matched literally.
        gqlQuery['search'] = { _ilike: '%' + escapeLikePattern(search.trim()) + '%' };
      }
      if (Array.isArray(category)) {
        gqlQuery['category'] = { _in: category };
      } else if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (Array.isArray(ruleName) && ruleName.length > 0) {
        gqlQuery['rule_name'] = { _in: ruleName };
      } else if (ruleName && !Array.isArray(ruleName)) {
        gqlQuery['rule_name'] = { _eq: ruleName };
      } else if (excludeRuleName && excludeRuleName.length > 0) {
        // See getK8sRecommendation: `_in` and `_not_in` cannot coexist on rule_name.
        gqlQuery['rule_name'] = { _not_in: excludeRuleName };
      }
      if (Array.isArray(severity)) {
        gqlQuery['severity'] = { _in: severity };
      } else if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      applyFacetFilters(gqlQuery, { savingsGte, savingsLt, updatedAtGte, updatedAtLt, createdAtGte, createdAtLt });
      const query = LIST_k8_RECOMMENDATION_SAFETY_GROUPS.replace('__WHERE__', gqlStringify(gqlQuery));
      const response = await queryGraphQL(query, 'k8s_recommendation_safety_groups', {});
      return response?.data?.data?.recommendation_aggregate?.rows || [];
    } catch (error) {
      // Rethrown rather than falling back to []: zero counts mute every Safety
      // chip behind a "No open recommendations" tooltip, which reads as a real
      // empty result. The caller distinguishes failure and renders countless.
      console.error('Failed to fetch recommendation safety groups:', error);
      throw error;
    }
  },

  async getK8sSecurityCISRecommendationGroups({
    accountId,
    severity,
    orderBy = 'severity_weight',
    orderAsc = false,
    status = '',
    fetchTicket = false,
  }: {
    accountId?: string | string[];
    severity?: string;
    orderBy?: string;
    orderAsc?: boolean;
    status?: string;
    fetchTicket?: boolean;
  }) {
    try {
      if (accountId === 'demo') {
        return await getK8sRecommendationMockData({
          _accountId: accountId,
          category: 'Security',
          ruleName: 'k8s-cis-1.23',
          severity,
          status: ['Open', 'Assigned'],
          resourceNamespace: '',
          resourceWorkloadType: '',
          orderBy,
          orderAsc,
          limit: 1000,
          offset: 0,
        });
      }

      const gqlQuery: any = {};
      if (accountId?.length) {
        gqlQuery['account_id'] = accountIdClause(accountId);
      }
      if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status) {
        gqlQuery['status'] = { _eq: status };
      }
      const query = LIST_k8_SECURITY_CIS_RECOMMENDATIONS.replaceAll('__WHERE__', gqlStringify(gqlQuery, []));

      const response = await queryGraphQL(query, 'list_k8_recommendation', {
        limit: 1000,
        offset: 0,
      });

      const rows = response?.data?.data?.recommendation?.rows ?? [];

      if (fetchTicket && rows.length > 0) {
        const referenceIds = rows.map((item: any) => getCisTicketReferenceId(item.account_id, item.rule_id));
        const tickets: any = await ticketsApi.listTicketsSummary({ reference_id: referenceIds });
        const ticketReferenceMap = new Map();
        tickets?.data?.tickets?.forEach((element: any) => {
          ticketReferenceMap.set(element.reference_id, element);
        });
        rows.forEach((item: any) => {
          item.ticket = ticketReferenceMap.get(getCisTicketReferenceId(item.account_id, item.rule_id));
        });
      }

      return {
        data: {
          recommendation: rows,
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  async getK8sSecurityRecommendation({
    accountId,
    severity,
    status = ['Open', 'Assigned'],
    ruleName = 'image_scan',
    resourceNamespace,
    resourceWorkload,
    image,
    orderBy = 'severity',
    orderAsc = false,
    limit = 10,
    offset = 0,
    fetchTicket = false,
    vulnerabilityId,
    package_id,
  }: {
    accountId?: string | string[];
    severity?: string | string[];
    status?: string[];
    ruleName?: string | string[];
    resourceNamespace?: string;
    resourceWorkload?: string;
    image?: string;
    orderBy?: string;
    orderAsc?: boolean;
    limit?: number;
    offset?: number;
    fetchTicket?: boolean;
    vulnerabilityId?: string;
    package_id: string;
  }) {
    try {
      if (accountId === 'demo') {
        return await getK8sRecommendationMockData({
          _accountId: accountId,
          category: 'Security',
          ruleName: ruleName,
          severity,
          status,
          resourceNamespace,
          resourceWorkloadType: resourceWorkload,
          orderBy,
          orderAsc,
          limit,
          offset,
        });
      }

      const gqlQuery: any = {};
      if (accountId?.length) {
        gqlQuery['account_id'] = accountIdClause(accountId);
      }
      if (image) {
        gqlQuery['image'] = { _like: '%' + image + '%' };
      }
      if (severity) {
        if (Array.isArray(severity)) {
          gqlQuery['severity'] = { _in: severity };
        } else {
          gqlQuery['severity'] = { _eq: severity };
        }
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      if (resourceNamespace) {
        gqlQuery['namespace'] = { _eq: resourceNamespace };
      }
      if (resourceWorkload) {
        gqlQuery['workload_name'] = { _eq: resourceWorkload };
      }
      if (vulnerabilityId) {
        gqlQuery['vulnerability_id'] = { _eq: vulnerabilityId };
      }
      if (package_id) {
        gqlQuery['package_id'] = { _eq: package_id };
      }

      const query = LIST_k8_SECURITY_RECOMMENDATIONS.replaceAll('__WHERE__', gqlStringify(gqlQuery, []));

      const response = await queryGraphQL(query, 'list_k8_recommendation', {
        limit: limit,
        offset: offset,
      });

      if (fetchTicket) {
        const recommendationIds = response?.data?.data?.recommendation?.rows?.map((item: any) => item.id) ?? [];
        if (recommendationIds.length > 0) {
          const tickets: any = await ticketsApi.listTicketsSummary({ reference_id: recommendationIds });
          const ticketReferenceMap = new Map();
          tickets?.data?.tickets.forEach((element: any) => {
            ticketReferenceMap.set(element.reference_id, element);
          });

          response.data.data.recommendation.rows.forEach((item: any) => {
            item.ticket = ticketReferenceMap.get(item.id);
            return item;
          });

          // Fetch active PR resolutions for security recommendations
          const resolutionMap: any = await this.listActiveResolutionsByRecommendationIds(recommendationIds);
          response.data.data.recommendation.rows.forEach((item: any) => {
            item.resolution = resolutionMap.get(item.id) || null;
            return item;
          });
        }
      }

      return {
        data: {
          recommendation: response?.data?.data?.recommendation?.rows,
          recommendation_aggregate: response?.data?.data?.recommendation_aggregate?.rows[0],
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },

  async listRecommendationNamesapces({
    accountId,
    status,
    category,
    ruleName,
  }: {
    accountId: string;
    status: string | string[];
    category: string;
    ruleName: string;
  }): Promise<string[]> {
    if (accountId === 'demo') {
      return [];
    }
    const statusFilter = Array.isArray(status)
      ? status.length > 0
        ? `, status: {_in: ${JSON.stringify(status)}}`
        : ''
      : status
      ? `, status: {_eq: "${status}"}`
      : '';

    if (
      (category === 'RightSizing' && (ruleName === 'pv_rightsize' || ruleName === 'abandoned_resource' || ruleName === 'replica_right_sizing')) ||
      category === 'K8sSpotRecommendation'
    ) {
      const ruleFilter = ruleName ? `, rule_name: {_eq: "${ruleName}"}` : '';
      const NAMESAPCES = `
      query list_namespaces {
        recommendation: recommendation_groupings_v2(where: {account_id: {_eq: "${accountId}"}, category: {_eq: "${category}"}${statusFilter}${ruleFilter}}, column_transformations: [{expr: "distinct", name: "resource_k8s_namespace"}]) {
          rows {
            resource_k8s_namespace
          }
        }
      }
    `;
      const response = await queryGraphQL(NAMESAPCES, 'list_namespaces', {});
      return [
        ...new Set(response?.data?.data?.recommendation?.rows?.map((item: any) => item.resource_k8s_namespace).filter(Boolean) ?? []),
      ] as string[];
    } else if (category === 'Security') {
      const NAMESAPCES = `
      query list_namespaces {
        recommendation: recommendation_security_groupings_v2(where: {account_id:{_eq:"${accountId}"}${statusFilter}}, column_transformations: [{expr: "distinct", name: "namespace"}]) {
          rows{
            namespace
          }
        }
      }
    `;
      const response = await queryGraphQL(NAMESAPCES, 'list_namespaces', {});
      return [...new Set(response?.data?.data?.recommendation?.rows?.map((item: any) => item.namespace) ?? [])] as string[];
    } else if (category === 'Configuration') {
      // Get namespaces from both resource_k8s_namespace field and from recommendation JSON
      const withRuleName = !!ruleName;
      // A single status keeps the variable form; a list is inlined as `_in`.
      const statusEq = Array.isArray(status) ? (status.length === 1 ? status[0] : undefined) : status;
      const statusIn = Array.isArray(status) && status.length > 1 ? `, status: {_in: ${JSON.stringify(status)}}` : '';
      const withStatus = !!statusEq;
      const NAMESAPCES = `
      query list_namespaces($accountId: String!${withStatus ? ', $status: String!' : ''}${withRuleName ? ', $ruleName: String!' : ''}) {
        recommendation: recommendations_list(where: {
          account_id: {_eq: $accountId},
          category: {_eq: "Configuration"}${withStatus ? ', status: {_eq: $status}' : ''}${statusIn}${
        withRuleName ? ', rule_name: {_eq: $ruleName}' : ''
      }
        }) {
          rows{
            resource_k8s_namespace
            recommendation
          }
        }
      }
    `;
      const variables: { accountId: string; status?: string; ruleName?: string } = {
        accountId,
      };
      if (withStatus) {
        variables.status = statusEq;
      }
      if (withRuleName) {
        variables.ruleName = ruleName;
      }

      const response = await queryGraphQL(NAMESAPCES, 'list_namespaces', variables);
      const namespaces = new Set<string>();

      response?.data?.data?.recommendation?.rows?.forEach((item: any) => {
        // Add namespace from resource_k8s_namespace field
        if (item.resource_k8s_namespace) {
          namespaces.add(item.resource_k8s_namespace);
        }

        // Parse recommendation JSON to extract additional namespaces
        if (item.recommendation) {
          try {
            const rec = typeof item.recommendation === 'string' ? JSON.parse(item.recommendation) : item.recommendation;
            if (Array.isArray(rec)) {
              rec.forEach((r: any) => {
                if (r?.namespace) {
                  namespaces.add(r.namespace);
                }
              });
            } else if (rec?.namespace) {
              namespaces.add(rec.namespace);
            }
          } catch (e) {
            console.log('error', e);
            // Ignore JSON parse errors
          }
        }
      });

      return Array.from(namespaces).filter((n) => n);
    }

    return [];
  },

  async listRecommendationWorkloads({
    accountId,
    status,
    category,
    _ruleName,
    namespaceName,
  }: {
    accountId: string;
    status: string;
    category: string;
    _ruleName: string;
    namespaceName: string;
  }): Promise<string[]> {
    if (accountId === 'demo' || !namespaceName) {
      return [];
    }

    status = status ?? 'Open';
    if (category === 'Security') {
      const NAMESAPCES = `
      query list_workloads {
        recommendation: recommendation_security_groupings_v2(where: {account_id:{_eq:"${accountId}"}, namespace:{_eq:"${namespaceName}"},status:{_in:["${status}"]}}, column_transformations: [{expr: "distinct", name: "workload_name"}]) {
          rows{
            workload_name
          }
        }
      }
    `;
      const response = await queryGraphQL(NAMESAPCES, 'list_workloads', {});
      return [...new Set(response?.data?.data?.recommendation?.rows?.map((item: any) => item.workload_name) ?? [])] as string[];
    }

    return [];
  },

  async applyRecommendation(
    accountId: string,
    recommendationId: string,
    data?: any,
    provider?: string,
    provider_config?: any,
    recommendationSource?: string
  ) {
    if (accountId === 'demo') {
      return {
        data: null,
        errors: [{ message: 'Apply recommendation is not supported for Demo account.' }],
      };
    }
    if (recommendationSource === 'event') {
      const response = await queryGraphQL(ETL_APPLY_EVENT_RECOMMENDATION, 'ApplyRecommendation', {
        account_id: accountId,
        event_id: recommendationId,
        data: data,
        provider: provider,
        provider_config: provider_config,
      });
      invalidateOptimisationSummaryRecommendations();
      // Whatever was just applied changed what is live, so no answer shared before it still holds.
      [...rollbackChecks.keys()].filter((key) => key.startsWith(`${accountId}|${recommendationId}|`)).forEach((key) => rollbackChecks.delete(key));
      return {
        data: response?.data?.data?.events_update_resolution?.data,
        errors: response?.data?.errors,
      };
    }
    const response = await queryGraphQL(ETL_APPLY_RECOMMENDATION, 'ApplyRecommendation', {
      account_id: accountId,
      recommendation_id: recommendationId,
      data: data,
      provider: provider,
      provider_config: provider_config,
    });
    invalidateOptimisationSummaryRecommendations();
    return {
      data: response?.data?.data?.recommendations_apply?.data,
      errors: response?.data?.errors,
    };
  },

  // Asks the server whether rolling back a recorded change would be refused right now — the same
  // steps the apply runs before it dispatches anything. Returns null when the question could not
  // be answered (a transport failure, or a server that predates the action); the apply still
  // refuses on the click, so "unknown" must never read as "blocked".
  //
  // The Remediation row, each history row and the dialog opened right after all ask about the same
  // change, and the server reads every later change to answer, so one answer is shared for
  // ROLLBACK_CHECK_SHARED_MS. Seconds, not the page's lifetime: the question is whether the workload
  // changed since, and a dialog opened later has to ask again.
  async checkEventRollback(accountId: string, eventId: string, changeEventId?: string): Promise<RollbackCheck | null> {
    if (!accountId || !eventId || accountId === 'demo') return null;
    // '' and the event's own id both mean the change attached to the event itself.
    const change = changeEventId && changeEventId !== eventId ? changeEventId : '';
    const key = `${accountId}|${eventId}|${change}`;
    const now = Date.now();
    const shared = rollbackChecks.get(key);
    if (shared && now - shared.at < ROLLBACK_CHECK_SHARED_MS) return shared.answer;
    // Answers past the window are dropped whenever a new one is kept, so a long session holds only
    // the changes asked about in the last window, not every one it ever looked at.
    rollbackChecks.forEach((entry, entryKey) => {
      if (now - entry.at >= ROLLBACK_CHECK_SHARED_MS) rollbackChecks.delete(entryKey);
    });

    const answer: Promise<RollbackCheck | null> = queryGraphQL(EVENTS_CHECK_ROLLBACK, 'EventsCheckRollback', {
      account_id: accountId,
      event_id: eventId,
      change_event_id: change,
    })
      .then((response: any) => {
        const check = response?.data?.data?.events_check_rollback;
        return typeof check?.allowed === 'boolean' ? { allowed: check.allowed, reason: check.reason || '' } : null;
      })
      .catch(() => null)
      .then((result: RollbackCheck | null) => {
        // An unanswered question is not an answer worth sharing: the next asker tries again.
        if (!result && rollbackChecks.get(key)?.answer === answer) rollbackChecks.delete(key);
        return result;
      });
    rollbackChecks.set(key, { at: now, answer });
    return answer;
  },

  async createTicketResolution(accountId: string, recommendationId: string, ticketId: string, ticketKey?: string) {
    if (accountId === 'demo') {
      return { data: null, errors: null };
    }
    const response = await queryGraphQL(ETL_CREATE_TICKET_RESOLUTION, 'CreateTicketResolution', {
      account_id: accountId,
      recommendation_id: recommendationId,
      ticket_id: ticketId,
      ticket_key: ticketKey || ticketId,
    });
    return {
      data: response?.data?.data?.recommendations_create_ticket_resolution,
      errors: response?.data?.errors,
    };
  },

  async updateRecommendationDismissal(
    accountId: string,
    recommendationId: string,
    options: { dismissed: boolean; reason?: string; snoozedUntil?: string }
  ) {
    if (accountId === 'demo') {
      return { data: null, errors: [{ message: 'Dismissing recommendations is not supported for Demo account.' }] };
    }
    const response = await queryGraphQL(ETL_UPDATE_RECOMMENDATION_DISMISSAL, 'UpdateRecommendationDismissal', {
      account_id: accountId,
      recommendation_id: recommendationId,
      dismissed: options.dismissed,
      reason: options.reason || '',
      snoozed_until: options.snoozedUntil || '',
    });
    invalidateOptimisationSummaryRecommendations();
    return {
      data: response?.data?.data?.recommendations_update_dismissal,
      errors: response?.data?.errors,
    };
  },

  async retryRecommendationResolution(accountId: string, resolutionId: string) {
    const response = await queryGraphQL(ETL_RETRY_RECOMMENDATION_RESOLUTION, 'RetryRecommendationResolution', {
      account_id: accountId,
      resolution_id: resolutionId,
    });
    return {
      data: response?.data?.data?.recommendation_resolution_retry,
      errors: response?.data?.errors,
    };
  },

  async listRecommendationResolution(recommendationId: string, limit = 0, offset = 0) {
    const GET_RESOLUTION = `
      query GetResolution($where: RecommendationResolutionWhereRequest, $whereAgg: RecommendationResolutionGroupingsWhereRequest, $limit: Int, $offset: Int) {
        recommendation_resolution: recommendation_resolution_v2(where: $where, limit: $limit, offset: $offset, order_by: [{column: "updated_at", order: desc}]) {
          rows {
            created_at
            updated_at
            data
            id
            resolver_id
            resolver_type
            resolver_display_name
            status
            status_message
            type
            type_reference_id
          }
        }
        recommendation_resolution_aggregate: recommendation_resolution_groupings_v2(where: $whereAgg) {
          rows {
            count
          }
        }
      }
    `;
    const params: any = {
      where: { recommendation_id: { _eq: recommendationId } },
      whereAgg: { recommendation_id: { _eq: recommendationId } },
    };
    if (limit) {
      params.limit = limit;
    }
    if (offset) {
      params.offset = offset;
    }
    const response = await queryGraphQL(GET_RESOLUTION, 'GetResolution', params);
    const rows = response?.data?.data?.recommendation_resolution?.rows || [];
    const aggRows = response?.data?.data?.recommendation_resolution_aggregate?.rows;
    return {
      data: {
        recommendation_resolution: rows.map((r: any) => ({ ...r, data: typeof r.data === 'string' ? safeJSONParse(r.data) : r.data })),
        recommendation_resolution_aggregate: { aggregate: { count: aggRows?.[0]?.count || 0 } },
      },
      errors: response?.data?.errors,
    };
  },

  async listEventResolutions(eventId: string) {
    const GET_EVENT_RESOLUTIONS = `
      query GetEventResolutions($where: EventResolutionWhereRequest) {
        event_resolution: event_resolution_v2(where: $where, order_by: [{column: "updated_at", order: desc}]) {
          rows {
            id
            event_id
            type
            status
            data
            status_message
            type_reference_id
            resolver_type
            resolver_display_name
            pr_lifecycle_state
            last_pr_check_at
            created_at
            updated_at
          }
        }
      }
    `;
    const response = await queryGraphQL(GET_EVENT_RESOLUTIONS, 'GetEventResolutions', {
      where: { event_id: { _eq: eventId } },
    });
    const rows = response?.data?.data?.event_resolution?.rows || [];
    return rows.map((r: any) => ({ ...r, data: typeof r.data === 'string' ? safeJSONParse(r.data) : r.data }));
  },

  async listAllEventResolutions(data: any) {
    const GET_ALL_EVENT_RESOLUTIONS = `
    query AllEventResolutions($where: EventResolutionWhereRequest, $whereAgg: EventResolutionGroupingsWhereRequest, $limit:Int, $offset:Int) {
      event_resolution: event_resolution_v2(where: $where, limit: $limit, offset: $offset, order_by: [{column: "updated_at", order: desc}]) {
        rows {
          id
          event_id
          type
          status
          status_message
          data
          type_reference_id
          resolver_type
          resolver_display_name
          created_at
          updated_at
          event_subject_name
          event_subject_namespace
          event_cloud_account_id
          event_priority
          event_category
          conversation_session_id
          conversation_title
        }
      }
      event_resolution_aggregate: event_resolution_groupings_v2(where: $whereAgg) {
        rows {
          count
        }
      }
    }
    `;
    const where: any = {};
    const whereAgg: any = {};
    if (data.accountId) {
      if (Array.isArray(data.accountId) && data.accountId.length) {
        where.event_cloud_account_id = { _in: data.accountId };
        whereAgg.event_cloud_account_id = { _in: data.accountId };
      } else if (typeof data.accountId === 'string') {
        where.event_cloud_account_id = { _eq: data.accountId };
        whereAgg.event_cloud_account_id = { _eq: data.accountId };
      }
    }
    if (data.status) {
      where.status = { _eq: data.status };
      whereAgg.status = { _eq: data.status };
    }
    if (data.type) {
      where.type = { _eq: data.type };
      whereAgg.type = { _eq: data.type };
    }
    if (data.resolverType) {
      where.resolver_type = { _eq: data.resolverType };
      whereAgg.resolver_type = { _eq: data.resolverType };
    }
    // rec_severity exists on BOTH the listing view and the aggregate — narrowing
    // one without the other would page over a total the filter never applied to.
    if (data.severity?.length) {
      where.rec_severity = { _in: data.severity };
      whereAgg.rec_severity = { _in: data.severity };
    }
    const response = await queryGraphQL(GET_ALL_EVENT_RESOLUTIONS, 'AllEventResolutions', {
      where,
      whereAgg,
      limit: data.limit,
      offset: data.offset,
    });
    const rows = response?.data?.data?.event_resolution?.rows || [];
    const aggRows = response?.data?.data?.event_resolution_aggregate?.rows;
    return {
      data: {
        data: {
          event_resolution: rows.map((r: any) => ({
            ...r,
            data: typeof r.data === 'string' ? safeJSONParse(r.data) : r.data,
            resolver_user: { display_name: r.resolver_display_name },
            event: {
              subject_name: r.event_subject_name,
              subject_namespace: r.event_subject_namespace,
              cloud_account_id: r.event_cloud_account_id,
              priority: r.event_priority,
              category: r.event_category,
            },
          })),
          event_resolution_aggregate: { aggregate: { count: aggRows?.[0]?.count || 0 } },
        },
      },
    };
  },

  async createRecommendationJob(accountId: string, jobName: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    const ETL_APPLY_RECOMMENDATION = `
    mutation TriggerRecommendation($account_id: String!, $job_name: String!) {
      recommendation_job_create(account_id: $account_id, job_name: $job_name) {
        data
      }
    }
    `;

    const response = await queryGraphQL(ETL_APPLY_RECOMMENDATION, 'TriggerRecommendation', {
      account_id: accountId,
      job_name: jobName,
    });
    const failure = getGraphqlErrorMessage(response, 'Could not start the scan.');
    if (failure) throw new Error(failure);
    const job = response?.data?.data?.recommendation_job_create;
    // queryGraphQL also resolves when the request failed before reaching the gateway.
    if (!job) throw new Error(mapUpstreamError(response?.status, 'Could not reach the server. Please try again.'));
    return { data: job.data, errors: null };
  },

  /**
   * The latest whole-account pod and PVC rightsizing scan of the account, one row per
   * kind, as api-server returns them (see RightsizingScanStatus). Throws when the
   * request fails, so the caller can fall back to its own last-scan date.
   */
  async listRightsizingScans(accountId: string) {
    if (accountId === 'demo') return [];
    const LIST_RIGHTSIZING_SCANS = `
    query ListRightsizingScans($accountId: String!) {
      recommendations_list_rightsizing_scans(object: { account_id: $accountId }) {
        data
      }
    }
    `;
    const response = await queryGraphQL(LIST_RIGHTSIZING_SCANS, 'ListRightsizingScans', { accountId });
    const failure = getGraphqlErrorMessage(response, 'Could not read the scan status.');
    if (failure) throw new Error(failure);
    const result = response?.data?.data?.recommendations_list_rightsizing_scans;
    if (!result) throw new Error(mapUpstreamError(response?.status, 'Could not read the scan status.'));
    return result.data || [];
  },

  async listRecommendationFilter(accountId: string, output: any, query: any) {
    if (accountId === 'demo') return null;
    let RECOMMENDATION_FILTERS = `
    query ListRecommendationFilters {
      recommendation: recommendation_groupings_v2(where: __WHERE__) {
        rows {
          __OUTPUT__        
        }
      }
    }
    `;
    const where: any = {};
    where.account_id = { _eq: accountId };
    if (query.category) {
      where.category = { _eq: query.category };
    }
    if (query.serviceName) {
      where['resource_cloud_service'] = { _eq: query.serviceName };
    }
    if (query.ruleName) {
      if (Array.isArray(query.ruleName)) {
        where['rule_name'] = { _in: query.ruleName };
      } else {
        where['rule_name'] = { _eq: query.ruleName };
      }
    }
    if (output.includes('rule_name')) {
      RECOMMENDATION_FILTERS = RECOMMENDATION_FILTERS.replaceAll('__OUTPUT__', 'rule_name').replaceAll('__WHERE2__', 'rule_name');
    }
    if (output.includes('resource_cloud_service')) {
      RECOMMENDATION_FILTERS = RECOMMENDATION_FILTERS.replaceAll('__OUTPUT__', 'resource_cloud_service').replaceAll(
        '__WHERE2__',
        'resource_cloud_service'
      );
    }
    const response = await queryGraphQL(RECOMMENDATION_FILTERS.replaceAll('__WHERE__', gqlStringify(where, [])), 'ListRecommendationFilters', {});
    return {
      data: {
        data: {
          recommendation: response?.data?.data?.recommendation?.rows,
        },
      },
    };
  },
  /**
   * PR resolutions for the given recommendations, newest first.
   *
   * Returns the rows rather than a recommendation-keyed map because a scheduled
   * optimizer re-applies the same recommendation on every run, producing one
   * resolution per run. Callers that know which run they are rendering (the
   * Auto Optimize tasks listing) must match on the resolution id they recorded;
   * collapsing to one row per recommendation here would relabel historical runs
   * with the newest run's outcome.
   */
  async listPRResolutionsByRecommendationIds(recommendationIds: string[]) {
    if (!recommendationIds || recommendationIds.length === 0) {
      return [];
    }
    const GET_PR_RESOLUTIONS = `
      query GetPRResolutions($where: RecommendationResolutionWhereRequest) {
        recommendation_resolution: recommendation_resolution_v2(where: $where, order_by: [{column: "updated_at", order: desc}]) {
          rows {
            id
            recommendation_id
            type_reference_id
            status
            status_message
            type
            updated_at
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(GET_PR_RESOLUTIONS, 'GetPRResolutions', {
        where: {
          recommendation_id: { _in: recommendationIds },
          type: { _eq: 'PullRequest' },
        },
      });
      return response?.data?.data?.recommendation_resolution?.rows || [];
    } catch (error) {
      console.error('Error fetching PR resolutions:', error);
      return [];
    }
  },
  /**
   * Latest PR resolution per recommendation, whether it is still running or has
   * already failed. Failed rows are included deliberately: PR creation is
   * asynchronous, so a failure is the only record that the attempt happened, and
   * excluding it renders as "no resolution at all". Callers that gate an action
   * on a resolution being live must therefore test `status === 'InProgress'`
   * rather than mere presence.
   */
  async listActiveResolutionsByRecommendationIds(recommendationIds: string[]) {
    if (!recommendationIds || recommendationIds.length === 0) {
      return new Map();
    }
    const GET_ACTIVE_RESOLUTIONS = `
      query GetActiveResolutions($where: RecommendationResolutionWhereRequest) {
        recommendation_resolution: recommendation_resolution_v2(where: $where, order_by: [{column: "updated_at", order: desc}]) {
          rows {
            id
            recommendation_id
            type_reference_id
            status
            status_message
            type
            updated_at
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(GET_ACTIVE_RESOLUTIONS, 'GetActiveResolutions', {
        where: {
          recommendation_id: { _in: recommendationIds },
          status: { _in: ['InProgress', 'Failed'] },
          type: { _eq: 'PullRequest' },
        },
      });
      const resolutions = response?.data?.data?.recommendation_resolution?.rows || [];
      const resolutionMap = new Map();
      for (const resolution of resolutions) {
        if (!resolutionMap.has(resolution.recommendation_id)) {
          resolutionMap.set(resolution.recommendation_id, resolution);
        }
      }
      return resolutionMap;
    } catch (error) {
      console.error('Error fetching active resolutions:', error);
      return new Map();
    }
  },
  /**
   * Latest still-running resolution of any kind (pull request, ticket, deployment
   * change, command, automation) per recommendation — what the "fix in progress"
   * marker names.
   */
  async listInProgressResolutionsByRecommendationIds(recommendationIds: string[]) {
    if (!recommendationIds || recommendationIds.length === 0) {
      return new Map();
    }
    const GET_IN_PROGRESS_RESOLUTIONS = `
      query GetInProgressResolutions($where: RecommendationResolutionWhereRequest) {
        recommendation_resolution: recommendation_resolution_v2(where: $where, order_by: [{column: "updated_at", order: desc}]) {
          rows {
            id
            recommendation_id
            type_reference_id
            status
            type
            updated_at
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(GET_IN_PROGRESS_RESOLUTIONS, 'GetInProgressResolutions', {
        where: {
          recommendation_id: { _in: recommendationIds },
          status: { _eq: 'InProgress' },
        },
      });
      const resolutions = response?.data?.data?.recommendation_resolution?.rows || [];
      const resolutionMap = new Map();
      for (const resolution of resolutions) {
        if (!resolutionMap.has(resolution.recommendation_id)) {
          resolutionMap.set(resolution.recommendation_id, resolution);
        }
      }
      return resolutionMap;
    } catch (error) {
      console.error('Error fetching in-progress resolutions:', error);
      return new Map();
    }
  },
  async listAppSecurityRecommendation(accountId: string | string[], query: any) {
    if (accountId == 'demo') {
      const recommendationDemo = await getMockData('recommendations');
      return recommendationDemo.K8sSecurity.app;
    }
    const where: any = {};
    where.account_id = accountIdClause(accountId);
    if (query.namespace) {
      where.namespace = { _eq: query.namespace };
    }
    if (query.workload_name) {
      where.workload_name = { _eq: query.workload_name };
    }
    if (query.severity?.length) {
      where.severity = Array.isArray(query.severity) ? { _in: query.severity } : { _eq: query.severity };
    }
    if (query.status) {
      where.status = { _eq: query.status };
    }
    const response = await queryGraphQL(
      GET_SECURITY_RECOMMENDATION_LISTING_APPS.replaceAll('__WHERE__', gqlStringify(where)),
      'get_security_recommendation'
    );
    return response?.data?.data;
  },
  async listImageSecurityRecommendation(accountId: string | string[], query: any) {
    if (accountId == 'demo') {
      const recommendationDemo = await getMockData('recommendations');
      return recommendationDemo.K8sSecurity.images;
    }
    const where: any = {};
    where.account_id = accountIdClause(accountId);

    if (query.namespace) {
      where.namespace = { _eq: query.namespace };
    }
    if (query.workload_name) {
      where.workload_name = { _eq: query.workload_name };
    }
    if (query.severity?.length) {
      where.severity = Array.isArray(query.severity) ? { _in: query.severity } : { _eq: query.severity };
    }
    if (query.status) {
      where.status = { _eq: query.status };
    }

    if (query.image) {
      where.image = { _ilike: `%${query.image}%` };
    }

    if (query.package_id) {
      where.package_id = { _eq: query.package_id };
    }

    const response = await queryGraphQL(
      GET_SECURITY_RECOMMENDATION_LISTING_IMAGES.replaceAll('__WHERE__', gqlStringify(where)),
      'get_security_recommendation'
    );
    return response?.data?.data;
  },
  async listCVESecurityRecommendation(accountId: string | string[], query: any) {
    if (accountId == 'demo') {
      const recommendationDemo = await getMockData('recommendations');
      return recommendationDemo.K8sSecurity.CVE;
    }
    const where: any = {};
    where.account_id = accountIdClause(accountId);

    if (query.namespace) {
      where.namespace = { _eq: query.namespace };
    }
    if (query.workload_name) {
      where.workload_name = { _eq: query.workload_name };
    }
    if (query.severity?.length) {
      where.severity = Array.isArray(query.severity) ? { _in: query.severity } : { _eq: query.severity };
    }
    if (query.status) {
      where.status = { _eq: query.status };
    }

    const response = await queryGraphQL(
      GET_SECURITY_RECOMMENDATION_LISTING_CVE.replaceAll('__WHERE__', gqlStringify(where)),
      'get_security_recommendation'
    );
    return response?.data?.data;
  },
  /**
   * Other images/workloads carrying the same CVE. Scoped to the accounts already
   * in view so the query keeps using the account-first security indexes, and
   * capped — the panel shows a blast radius, not a full inventory.
   */
  async listFindingsByVulnerability({
    accountId,
    vulnerabilityId,
    status = 'Open',
    limit = 50,
  }: {
    accountId: string | string[];
    vulnerabilityId: string;
    status?: string;
    limit?: number;
  }) {
    if (!vulnerabilityId || accountId === 'demo') {
      return [];
    }
    const where: any = {
      account_id: accountIdClause(accountId),
      vulnerability_id: { _eq: vulnerabilityId },
      status: { _eq: status },
    };
    const response = await queryGraphQL(
      GET_SECURITY_FINDINGS_BY_VULNERABILITY.replaceAll('__WHERE__', gqlStringify(where)),
      'get_security_recommendation',
      { limit }
    );
    return response?.data?.data?.recommendation_security_groupings_v2?.rows || [];
  },

  /**
   * Per-account failure counts for one CIS rule. Scoped to the accounts already
   * in view, so it inherits the CIS listing's cost rather than scanning wider.
   */
  async listCisRuleAcrossAccounts({ accountId, ruleId, status = 'Open' }: { accountId: string | string[]; ruleId: string; status?: string }) {
    if (!ruleId || accountId === 'demo') {
      return [];
    }
    const where: any = { account_id: accountIdClause(accountId), rule_id: { _eq: ruleId } };
    if (status) {
      where.status = { _eq: status };
    }
    const response = await queryGraphQL(GET_CIS_RULE_ACROSS_ACCOUNTS.replaceAll('__WHERE__', gqlStringify(where)), 'list_k8_recommendation', {});
    return response?.data?.data?.recommendation?.rows || [];
  },

  /**
   * Findings in one category, grouped into (rule, severity, account) rows for a
   * rule-level rollup. Callers fold these into one row per rule.
   *
   * The aggregate is covered by the (tenant_id, status, category, rule_name)
   * index, so a category whose flat list runs to thousands of rows still costs
   * one grouped query.
   */
  async listRecommendationRuleRollup({
    accountId,
    category,
    status = ['Open', 'InProgress'],
    excludeRuleNames,
    safetyBand,
    updatedAtGte,
    updatedAtLt,
  }: {
    accountId: string | string[];
    category: string;
    status?: string[];
    excludeRuleNames?: string[];
    safetyBand?: string[];
    updatedAtGte?: string;
    updatedAtLt?: string;
  }) {
    if (!accountId || (Array.isArray(accountId) && accountId.length === 0) || accountId === 'demo') {
      return [];
    }
    const where: any = {
      account_id: accountIdClause(accountId),
      category: { _eq: category },
      status: { _in: status },
    };
    if (excludeRuleNames?.length) {
      where.rule_name = { _not_in: excludeRuleNames };
    }
    applyFacetFilters(where, { safetyBand, updatedAtGte, updatedAtLt });
    const response = await queryGraphQL(GET_CLOUD_POSTURE_RULES.replaceAll('__WHERE__', gqlStringify(where)), 'cloud_posture_rules', {});
    return response?.data?.data?.recommendation?.rows || [];
  },

  /**
   * Open-finding counts for the four Security sub-tabs.
   *
   * Scoped to every account the caller can see rather than to one type per
   * sub-tab: `rule_name` already separates the surfaces (only k8s accounts carry
   * `image_scan`, only VM accounts carry `vm_package_vulnerability`), so the
   * account list is doing permission work, not routing work. Keeping it means
   * the badges never count findings in an account a custom role cannot open.
   */
  async getSecurityTabCounts({
    accountIds,
    status = ['Open', 'InProgress'],
  }: {
    accountIds: string[];
    status?: string[];
  }): Promise<{ imageScan: number; cisScan: number; vmVulnerabilities: number; cloudPosture: number }> {
    const counts = { imageScan: 0, cisScan: 0, vmVulnerabilities: 0, cloudPosture: 0 };
    if (!accountIds.length) return counts;

    const where = { account_id: accountIdClause(accountIds), category: { _eq: 'Security' }, status: { _in: status } };

    try {
      const response = await queryGraphQL(GET_SECURITY_TAB_COUNTS.replaceAll('__WHERE__', gqlStringify(where)), 'security_tab_counts', {});
      for (const row of response?.data?.data?.recommendation?.rows || []) {
        const rule = row?.rule_name;
        const n = Number(row?.count) || 0;
        // Only the CVE rows. `image_scan_summary` is a different grain — one row
        // per image carrying its scan outcome — so adding it would count each
        // scanned image once more on top of its own findings.
        if (rule === 'image_scan') counts.imageScan += n;
        else if (rule === 'k8s-cis-1.23' || rule === 'CIS') counts.cisScan += n;
        else if (rule === 'vm_package_vulnerability') counts.vmVulnerabilities += n;
        // Everything else is cloud posture — the same "not a k8s/vm scanner"
        // rule listCloudPostureRules uses, because the cloud vocabulary is
        // open-ended and an allowlist would silently drop new providers.
        else if (!K8S_SECURITY_RULE_NAMES.includes(rule)) counts.cloudPosture += n;
      }
      return counts;
    } catch (error) {
      // A missing badge is better than a broken tab strip.
      console.error('Failed to fetch security tab counts:', error);
      return counts;
    }
  },

  /**
   * Cloud security posture checks for the accounts in view, grouped by rule.
   *
   * Excludes the Kubernetes scanners, which have their own sub-tabs, by naming
   * them rather than by guessing from the rule prefix — the cloud vocabulary is
   * open-ended (21 rules are `azure_defender_assessment_<uuid>`), so a prefix
   * allowlist would silently drop whole providers as they are added.
   */
  async listCloudPostureRules({ accountId, status = ['Open', 'InProgress'] }: { accountId: string | string[]; status?: string[] }) {
    return apiRecommendations.listRecommendationRuleRollup({
      accountId,
      category: 'Security',
      status,
      excludeRuleNames: K8S_SECURITY_RULE_NAMES,
    });
  },

  /** Resources failing one cloud posture check, for the panel's resource tab. */
  async listCloudPostureResources({
    accountId,
    ruleName,
    status = ['Open', 'InProgress'],
    limit = 10,
    offset = 0,
    fetchTicket = false,
  }: {
    accountId: string | string[];
    ruleName: string;
    status?: string[];
    limit?: number;
    offset?: number;
    fetchTicket?: boolean;
  }) {
    if (!ruleName || !accountId || accountId === 'demo') {
      return { rows: [], total: 0 };
    }
    const where: any = {
      account_id: accountIdClause(accountId),
      category: { _eq: 'Security' },
      rule_name: { _eq: ruleName },
      status: { _in: status },
    };
    const response = await queryGraphQL(GET_CLOUD_POSTURE_RESOURCES.replaceAll('__WHERE__', gqlStringify(where)), 'cloud_posture_resources', {
      limit,
      offset,
    });
    const rows = response?.data?.data?.recommendation?.rows || [];
    if (fetchTicket && rows.length > 0) {
      const resourceIds = rows.map((item: any) => item.id);
      const tickets: any = await ticketsApi.listTicketsSummary({ reference_id: resourceIds });
      const ticketReferenceMap = new Map();
      tickets?.data?.tickets?.forEach((element: any) => {
        ticketReferenceMap.set(element.reference_id, element);
      });
      rows.forEach((item: any) => {
        item.ticket = ticketReferenceMap.get(item.id);
      });
    }
    return {
      rows,
      total: response?.data?.data?.recommendation_aggregate?.rows?.[0]?.count || 0,
    };
  },

  async getSecuritySeverityGrouping(query: any) {
    if (query.accountId == 'demo') {
      const recommendationDemo = await getMockData('recommendations');
      return recommendationDemo.K8sSecurity.infographics;
    }
    const where: any = {};
    where.account_id = accountIdClause(query.accountId);

    if (query.status) {
      where.status = { _eq: query.status };
    }
    if (query.namespace) {
      where['namespace'] = { _eq: query.namespace };
    }
    if (query.workload) {
      where['workload_name'] = { _eq: query.workload };
    }
    if (query.severity?.length) {
      where['severity'] = Array.isArray(query.severity) ? { _in: query.severity } : { _eq: query.severity };
    }
    const response = await queryGraphQL(
      GET_SECURITY_SEVERITY_GROUPING.replaceAll('__WHERE__', gqlStringify(where)),
      'get_security_severity_groupings'
    );
    return response?.data?.data;
  },

  getRecommendationDetails(category: string, ruleName: string): any {
    const categoryData = (recommendationDetails as any)[category] || {};
    if (categoryData[ruleName]) {
      return categoryData[ruleName];
    }
    // Fallback: search across all categories in case the rule is categorized differently
    // between the collector and frontend definitions
    for (const cat of Object.keys(recommendationDetails)) {
      const data = (recommendationDetails as any)[cat];
      if (data[ruleName]) {
        return data[ruleName];
      }
    }
    return null;
  },
  async getK8sRecommendationAggregate({
    accountId,
    category,
    ruleName,
    severity,
    status = ['Open', 'Assigned'],
    resourceNamespace,
    resourceWorkloadType,
    accountObjectId,
    recommendation,
    resourceMeta,
    serviceName = '',
    resource_ids,
  }: {
    accountId?: string;
    category?: string;
    ruleName?: string | string[];
    severity?: string;
    status?: string[];
    resourceNamespace?: string;
    resourceWorkloadType?: string;
    accountObjectId?: string;
    recommendation?: any;
    resourceMeta?: any;
    orderBy?: string;
    orderAsc?: boolean;
    limit?: number;
    offset?: number;
    fetchTicket?: boolean;
    serviceName?: string;
    resource_ids?: string[];
  }) {
    try {
      if (accountId === 'demo') {
        return {
          data: {
            recommendation_aggregate: {
              aggregate: {
                count: 0,
              },
            },
          },
        };
      }
      const gqlQuery: any = {};
      if (accountId) {
        gqlQuery['account_id'] = { _eq: accountId };
      }
      if (accountObjectId) {
        gqlQuery['account_object_id'] = { _ilike: '%' + accountObjectId + '%' };
      }
      if (category) {
        gqlQuery['category'] = { _eq: category };
      }
      if (Array.isArray(ruleName)) {
        gqlQuery['rule_name'] = { _in: ruleName };
      } else {
        gqlQuery['rule_name'] = { _eq: ruleName };
      }
      if (severity) {
        gqlQuery['severity'] = { _eq: severity };
      }
      if (status && status.length > 0) {
        gqlQuery['status'] = { _in: status };
      }
      if (recommendation) {
        gqlQuery['recommendation'] = { _contains: JSON.stringify(recommendation) };
      }
      if (resourceMeta) {
        gqlQuery['resourse_meta'] = { _contains: JSON.stringify(resourceMeta) };
      }
      if (resourceNamespace) {
        gqlQuery['resource_k8s_namespace'] = { _eq: resourceNamespace };
      }

      if (resourceWorkloadType) {
        gqlQuery['resourse_type'] = { _eq: resourceWorkloadType };
      }
      if (serviceName) {
        gqlQuery['resource_cloud_service'] = { _eq: serviceName };
      }
      if (resource_ids) {
        gqlQuery['resource_id'] = { _in: resource_ids };
      }

      const query = LIST_k8_RECOMMENDATIONS_AGGREGATE.replaceAll('__WHERE__', gqlStringify(gqlQuery, []));

      const response = await queryGraphQL(query, 'ListK8sRecommendationAggregate', {});
      return {
        data: {
          recommendation_aggregate: {
            aggregate: {
              count: response?.data?.data?.recommendation_aggregate?.rows[0]?.count,
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  async optimizeSummaryInfographic(accountId: string) {
    if (accountId == 'demo') {
      const response = await getMockData('optimizeSummaryInfographics');
      return response;
    }
    const response = await splitAndParallelQuery(K8S_OPTIMIZE_SUMMARY_INFOGRAPHICS, 'K8sOptimizeSummaryInfographics', {
      accountId,
    });
    return {
      data: {
        workload_rightsize: {
          aggregate: {
            count: response?.data?.data?.workload_rightsize?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.workload_rightsize?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        replica_rightsize: {
          aggregate: {
            count: response?.data?.data?.replica_rightsize?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.replica_rightsize?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        pv_rightsize: {
          aggregate: {
            count: response?.data?.data?.pv_rightsize?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.pv_rightsize?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        abandoned_resource: {
          aggregate: {
            count: response?.data?.data?.abandoned_resource?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.abandoned_resource?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        spot_instance: {
          aggregate: {
            count: response?.data?.data?.spot_instance?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.spot_instance?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        unused_pvc: {
          aggregate: {
            count: response?.data?.data?.unused_pvc?.rows[0]?.count,
            sum: {
              estimated_savings: response?.data?.data?.unused_pvc?.rows[0]?.sum_estimated_savings,
            },
          },
        },
        count_recommendations: response?.data?.data?.count_recommendations?.rows[0]?.count,
        // requests-unset pod recs live under Configuration but stay part of the
        // optimize headline count
        count_optimize_recommendations:
          (response?.data?.data?.count_optimize_recommendations?.rows?.[0]?.count ?? 0) +
          (response?.data?.data?.count_unset_request_recommendations?.rows?.[0]?.count ?? 0),
      },
      errors: response?.data?.errors,
    };
  },

  async getIndividualRecommendationRuleTypeCount(accountId: string) {
    if (accountId == 'demo') {
      const response = await getMockData('recommendationTabCounts');
      return response;
    }
    const GET_INIDIVIDUAL_RECOMMENDATION_RULE_TYPE_COUNT = `
    query GetCountOfIndividualRecommendationType($accountId: String!) {
      recommendation_groupings_v2(where: {status: {_in: ["Open", "InProgress"]}, account_id: {_eq: $accountId}}, group_by: ["category", "rule_name"]) {
        rows {
          category
          count
          rule_name
        }
      }
    }
    `;
    const response = await queryGraphQL(GET_INIDIVIDUAL_RECOMMENDATION_RULE_TYPE_COUNT, 'GetCountOfIndividualRecommendationType', {
      accountId: accountId,
    });
    return response;
  },
  async getRecommendationResolution(data: any) {
    const GET_RECOMMENDATION_RESOLUTION = `
    query RecommendationResolution($where: RecommendationResolutionWhereRequest, $whereAgg: RecommendationResolutionGroupingsWhereRequest, $limit:Int, $offset:Int) {
      recommendation_resolution: recommendation_resolution_v2(where: $where, limit: $limit, offset: $offset, order_by: [{column: "updated_at", order: desc}]) {
        rows {
          id
          recommendation_id
          account_id
          status
          status_message
          resolver_type
          resolver_display_name
          type_reference_id
          data
          rec_recommendation
          rec_rule_name
          rec_severity
          rec_estimated_savings
          rec_resource_name
          rec_resource_meta
          rec_status
          rec_category
          rec_recommendation_action
          created_at
          updated_at
          type
        }
      }
      recommendation_resolution_aggregate: recommendation_resolution_groupings_v2(where: $whereAgg) {
        rows {
          count
        }
      }
    }
    `;
    if (data.accountId === 'demo') {
      return {
        data: {
          data: {
            recommendation_resolution: [],
            recommendation_resolution_aggregate: { aggregate: { count: 0 } },
          },
        },
      };
    }
    const where: any = {};
    const whereAgg: any = {};
    // accountId may be a single id (per-account views → _eq) or an array of ids
    // (cross-account Resolutions tab → _in). Omitted/empty ⇒ all accounts (tenant-scoped).
    if (data.accountId) {
      if (Array.isArray(data.accountId)) {
        if (data.accountId.length > 0) {
          where.account_id = { _in: data.accountId };
          whereAgg.account_id = { _in: data.accountId };
        }
      } else {
        where.account_id = { _eq: data.accountId };
        whereAgg.account_id = { _eq: data.accountId };
      }
    }
    if (Array.isArray(data.status)) {
      if (data.status.length > 0) {
        where.status = { _in: data.status };
        whereAgg.status = { _in: data.status };
      }
    } else if (data.status) {
      where.status = { _eq: data.status };
      whereAgg.status = { _eq: data.status };
    }
    if (data.type) {
      where.type = { _eq: data.type };
      whereAgg.type = { _eq: data.type };
    }
    if (data.resolverType) {
      where.resolver_type = { _eq: data.resolverType };
      whereAgg.resolver_type = { _eq: data.resolverType };
    }

    if (data.recommendationId) {
      where.recommendation_id = { _eq: data.recommendationId };
      whereAgg.recommendation_id = { _eq: data.recommendationId };
    }
    // Severity scopes the listing and its aggregate alike — mirrors
    // getRecommendationResolutionStatusCounts, which already filters the cards
    // by rec_severity. Without this the Severity chip updated the cards but
    // never the list.
    if (data.severity?.length) {
      where.rec_severity = { _in: data.severity };
      whereAgg.rec_severity = { _in: data.severity };
    }
    const response = await queryGraphQL(GET_RECOMMENDATION_RESOLUTION, 'RecommendationResolution', {
      where,
      whereAgg,
      limit: data.limit,
      offset: data.offset,
    });
    const rows = response?.data?.data?.recommendation_resolution?.rows || [];
    const aggRows = response?.data?.data?.recommendation_resolution_aggregate?.rows;
    return {
      data: {
        data: {
          recommendation_resolution: rows.map((r: any) => ({
            ...r,
            data: typeof r.data === 'string' ? safeJSONParse(r.data) : r.data,
            recommendation_id: r.recommendation_id,
            recommendation: {
              recommendation: r.rec_recommendation,
              rule_name: r.rec_rule_name,
              severity: r.rec_severity,
              estimated_savings: r.rec_estimated_savings,
              // The recommendation's OWN status, distinct from the resolution's.
              // A Success resolution sitting on a still-Open recommendation is the
              // disconnect in #35490, and is invisible unless both are carried.
              status: r.rec_status,
              category: r.rec_category,
              recommendation_action: r.rec_recommendation_action,
              cloud_resourse: {
                name: r.rec_resource_name,
                meta: typeof r.rec_resource_meta === 'string' ? safeJSONParse(r.rec_resource_meta) : r.rec_resource_meta,
              },
            },
          })),
          recommendation_resolution_aggregate: { aggregate: { count: aggRows?.[0]?.count || 0 } },
        },
      },
    };
  },
  /**
   * Resolution counts per lifecycle status, for the Resolutions tab's stat cards.
   *
   * Deliberately ignores the status filter the listing applies: the cards show
   * the split across every status and are how a reader discovers there are
   * failures at all, so narrowing by the selected one would collapse them to a
   * single card restating the row count. One grouped query on the same aggregate
   * the listing already counts with.
   */
  async getRecommendationResolutionStatusCounts({
    accountId,
    type,
    resolverType,
    recommendationId,
    severity,
  }: {
    accountId?: string | string[];
    type?: string;
    resolverType?: string;
    recommendationId?: string;
    severity?: string[];
  } = {}): Promise<Record<string, number>> {
    if (accountId === 'demo') {
      return {};
    }
    const query = `
    query RecommendationResolutionStatusCounts($where: RecommendationResolutionGroupingsWhereRequest) {
      recommendation_resolution: recommendation_resolution_groupings_v2(where: $where, group_by: ["status"]) {
        rows {
          status
          count
        }
      }
    }
    `;
    const where: any = {};
    // Mirrors getRecommendationResolution's scoping: an array of ids on the
    // cross-account tab, a single id per-account, omitted ⇒ every account.
    if (Array.isArray(accountId)) {
      if (accountId.length > 0) {
        where.account_id = { _in: accountId };
      }
    } else if (accountId) {
      where.account_id = { _eq: accountId };
    }
    if (type) {
      where.type = { _eq: type };
    }
    if (resolverType) {
      where.resolver_type = { _eq: resolverType };
    }
    if (recommendationId) {
      where.recommendation_id = { _eq: recommendationId };
    }
    // Severity scopes the cards too — they describe the listing's scope minus
    // the one dimension they exist to split.
    if (severity?.length) {
      where.rec_severity = { _in: severity };
    }

    const response = await queryGraphQL(query, 'RecommendationResolutionStatusCounts', { where });
    const rows = response?.data?.data?.recommendation_resolution?.rows || [];
    return rows.reduce((counts: Record<string, number>, row: any) => {
      if (row?.status) {
        counts[row.status] = (counts[row.status] || 0) + (Number(row.count) || 0);
      }
      return counts;
    }, {});
  },
  /**
   * Open savings grouped by account, safety band, category and severity, in one
   * read, over the Cost scope the server defines (cost_view). Throws on failure
   * and on a truncated answer, so a band built from it never shows a short
   * total. Rows per account are bounded by bands (4) × categories × severities (5).
   */
  async getRecommendationSavingsBreakdown({
    accountId,
    limit,
  }: {
    accountId?: string | string[];
    limit: number;
  }): Promise<
    { account_id: string; safety_band: string | null; category: string; severity: string; count: number; sum_estimated_savings: number }[]
  > {
    const where: any = { cost_view: { _eq: true } };
    if (Array.isArray(accountId)) where.account_id = { _in: accountId };
    else if (accountId) where.account_id = { _eq: accountId };
    const query = `
    query RecommendationSavingsBreakdown($where: RecommendationGroupingWhereRequest, $limit: Int) {
      recommendation_aggregate: recommendation_groupings_v2(where: $where, group_by: ["account_id", "safety_band", "category", "severity"], limit: $limit) {
        rows { account_id safety_band category severity count sum_estimated_savings }
        has_more
      }
    }`;
    const response = await queryGraphQL(query, 'RecommendationSavingsBreakdown', { where, limit });
    throwOnGraphQLErrors(response, 'Failed to load savings');
    const result = response?.data?.data?.recommendation_aggregate;
    if (!Array.isArray(result?.rows) || result.has_more) throw new GraphQLReadError('Failed to load savings', false);
    return result.rows.map((r: any) => ({
      account_id: r.account_id,
      safety_band: r.safety_band ?? null,
      category: r.category,
      severity: r.severity,
      count: Number(r.count) || 0,
      sum_estimated_savings: Number(r.sum_estimated_savings) || 0,
    }));
  },
  /**
   * Resolution counts per status, each paired with the monthly savings of the
   * recommendations behind them, for the Optimise Summary's tiles. Kept apart
   * from getRecommendationResolutionStatusCounts so the Resolutions tab doesn't
   * pay for the savings roll-up it never shows. Same account scoping, including
   * an empty array meaning every account, so callers wanting "none" must
   * short-circuit first.
   */
  async getRecommendationResolutionStatusTotals({ accountId }: { accountId?: string | string[] } = {}): Promise<
    Record<string, { count: number; savings: number }>
  > {
    if (accountId === 'demo') {
      return {};
    }
    const query = `
    query RecommendationResolutionStatusTotals($where: RecommendationResolutionGroupingsWhereRequest) {
      recommendation_resolution: recommendation_resolution_groupings_v2(where: $where, group_by: ["status"]) {
        rows {
          status
          count
          sum_rec_estimated_savings
        }
      }
    }
    `;
    const where: any = {};
    if (Array.isArray(accountId)) {
      if (accountId.length > 0) {
        where.account_id = { _in: accountId };
      }
    } else if (accountId) {
      where.account_id = { _eq: accountId };
    }
    const response = await queryGraphQL(query, 'RecommendationResolutionStatusTotals', { where });
    throwOnGraphQLErrors(response, 'Failed to load resolutions');
    const rows = response?.data?.data?.recommendation_resolution?.rows;
    if (!Array.isArray(rows)) throw new GraphQLReadError('Failed to load resolutions', false);
    return rows.reduce((totals: Record<string, { count: number; savings: number }>, row: any) => {
      if (row?.status) {
        const prev = totals[row.status] || { count: 0, savings: 0 };
        totals[row.status] = {
          count: prev.count + (Number(row.count) || 0),
          savings: prev.savings + (Number(row.sum_rec_estimated_savings) || 0),
        };
      }
      return totals;
    }, {});
  },
  async getDistinctResolverTypes(filter = 'resolver_type') {
    const query = `
    query getDistinctResolverTypes($where: RecommendationResolutionGroupingsWhereRequest) {
      recommendation_resolution: recommendation_resolution_groupings_v2(where: $where, group_by: ["${filter}"]) {
        rows {
          ${filter}
        }
      }
    }
    `;

    const response = await queryGraphQL(query, 'getDistinctResolverTypes', { where: {} });
    const rows = response?.data?.data?.recommendation_resolution?.rows || [];
    return {
      data: {
        data: {
          recommendation_resolution: rows,
        },
      },
    };
  },
  // Returns the distinct (category, rule_name) pairs that actually exist in the
  // tenant's optimization recommendation data. Used to populate filter dropdowns
  // (e.g. the Optimization Trigger config) directly from real data instead of a
  // hardcoded list that silently drifts as new rules are added on the backend.
  // `accountIds` narrows the rules to those seen on these accounts; empty = whole tenant.
  async getDistinctOptimizationRules(accountIds: string[] = []): Promise<{ category: string; rule_name: string }[]> {
    const where: Record<string, any> = { category: { _in: ['RightSizing', 'InfraUpgrade', 'Configuration', 'K8sSpotRecommendation'] } };
    if (accountIds.length > 0) {
      where.account_id = { _in: accountIds };
    }
    const query = `
    query GetDistinctOptimizationRules {
      recommendation_groupings_v2(where: ${gqlStringify(where)}, group_by: ["category", "rule_name"]) {
        rows {
          category
          rule_name
        }
      }
    }
    `;

    const response = await queryGraphQL(query, 'GetDistinctOptimizationRules');
    const rows = response?.data?.data?.recommendation_groupings_v2?.rows || [];
    return rows.filter(
      (row: any): row is { category: string; rule_name: string } => typeof row?.category === 'string' && typeof row?.rule_name === 'string'
    );
  },
  async exportRecommendations(params: any) {
    const mutation = `
    mutation ExportRecommendations($request: ExportRecommendationRequest!) {
      recommendation_export(request: $request) {
        file_data
        filename
        content_type
        record_count
      }
    }
    `;
    if (params.accountId === 'demo') return null;

    const variables = {
      request: {
        account_id: params.accountId,
        category: params.category,
        rule_name: params.ruleName,
        namespace: params.namespace || null,
        workload_type: params.workloadType || null,
        workload_name: params.workloadName || null,
        status: params.status || null,
        format: params.format || 'xlsx',
      },
    };

    const response = await queryGraphQL(mutation, 'ExportRecommendations', variables);
    return response;
  },
};

export default apiRecommendations;
