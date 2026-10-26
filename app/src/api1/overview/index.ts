import { gqlStringify, queryGraphQL } from '@lib/HttpService';
import { getEndOfDay, getLast7Days } from '@lib/datetime';
import { OPEN_STATUSES, VM_VULNERABILITY_RULE } from '@api1/vm';
import apiSpendWindows, { primarySpendWindow, spendWindowsByAccount } from '@api1/spend-windows';

/**
 * Fleet-wide account rollups for the Account Overview page (`/overview`).
 *
 * The K8s cards on that page keep their own per-cluster fan-out (four calls per
 * cluster, see components/k8s/common/*), but everything added here is batched:
 * one query returns a row per account because the query engine auto-groups an
 * Aggregate table by every non-aggregated column in the selection set (see
 * generateGroupClause in api-server/services/query/sql.go). A per-account
 * fan-out across AWS + Azure + GCP + VM would be dozens of round trips on a
 * page that is already request-heavy.
 *
 * Cloud and VM are two separate documents rather than one, deliberately: both
 * would read `recommendation_groupings_v2` with different selection sets, and
 * the gateway resolves a selection set by FIELD name and not by alias — the
 * second alias of a repeated field silently inherits the first one's columns.
 */

/** Alert sources that count as an "alert" on a cloud account, per provider. */
const CLOUD_ALERT_SOURCES = ['AWS_CloudWatch_Alarm', 'AWS_EventBridge', 'azure_monitor_webhook', 'gcp_monitoring_alert'];

export interface CloudAccountOverviewSummary {
  accountId: string;
  currency: string;
  /** Last final billing day; null before any day of this month is final. */
  dataThrough: string | null;
  mtdSpend: number;
  lastMonthSpend: number;
  ytdSpend: number;
  projectedMonthEnd: number | null;
  resourceCount: number;
  recommendationCount: number;
  /** Sum of open recommendations' estimated (monthly) savings. */
  estimatedSavings: number;
  /** Provider alerts raised in the last 7 days. */
  alertCount: number;
}

export interface VmAccountOverviewSummary {
  accountId: string;
  vmCount: number;
  /** Open package-vulnerability findings keyed by severity. */
  severities: Record<string, number>;
  vulnerabilityCount: number;
}

const CLOUD_ACCOUNTS_OVERVIEW = `
query CloudAccountsOverview {
  recommendations: recommendation_groupings_v2(where: __WHERE_REC__, columns: ["account_id", "count", "sum_estimated_savings"]){
    rows{ account_id count sum_estimated_savings }
  }
  resources: cloud_resource_groupings_v2(where: __WHERE_RES__){
    rows{ account_id count }
  }
  alerts: event_groupings_v2(where: __WHERE_EVT__){
    rows{ account_id event_count }
  }
}`;

const VM_ACCOUNTS_OVERVIEW = `
query VmAccountsOverview {
  resources: cloud_resource_groupings_v2(where: __WHERE_RES__){
    rows{ account_id count }
  }
  vulnerabilities: recommendation_groupings_v2(where: __WHERE_VULN__, columns: ["account_id", "severity", "count"]){
    rows{ account_id severity count }
  }
}`;

const emptyCloudSummary = (accountId: string): CloudAccountOverviewSummary => ({
  accountId,
  currency: '',
  dataThrough: null,
  mtdSpend: 0,
  lastMonthSpend: 0,
  ytdSpend: 0,
  projectedMonthEnd: null,
  resourceCount: 0,
  recommendationCount: 0,
  estimatedSavings: 0,
  alertCount: 0,
});

const apiOverview = {
  /**
   * One summary row per AWS / Azure / GCP / CloudFoundry account. Accounts with
   * no data at all still get a zeroed entry so a card renders rather than
   * disappearing.
   */
  async listCloudAccountSummaries(accountIds: string[]): Promise<Record<string, CloudAccountOverviewSummary>> {
    if (!accountIds?.length) {
      return {};
    }
    const iso = (d: Date | string) => (d instanceof Date ? d.toISOString() : d);
    const query = CLOUD_ACCOUNTS_OVERVIEW.replace(
      '__WHERE_REC__',
      gqlStringify({ account_id: { _in: accountIds }, status: { _in: ['Open', 'Assigned'] } })
    )
      .replace('__WHERE_RES__', gqlStringify({ account_id: { _in: accountIds }, status: { _eq: 'Active' } }))
      .replace(
        '__WHERE_EVT__',
        gqlStringify({
          account_id: { _in: accountIds },
          source: { _in: CLOUD_ALERT_SOURCES },
          _and: [{ starts_at: { _gte: iso(getLast7Days()) } }, { starts_at: { _lte: iso(getEndOfDay()) } }],
        })
      );

    // Spend is read from spend_windows_v2 so the cards show the same month,
    // comparison and projection as every other spend screen.
    const [response, spendWindows] = await Promise.all([
      queryGraphQL(query, 'CloudAccountsOverview', {}),
      apiSpendWindows.listSpendWindows({ accountIds, withYtd: true }),
    ]);
    // Fail loudly: a GraphQL error or empty envelope would otherwise fold into
    // the zeroed defaults below and render as "$0 spend, 0 resources".
    if (!response?.data?.data || response?.data?.errors?.length) {
      throw new Error(response?.data?.errors?.[0]?.message || 'Failed to load cloud account summaries');
    }
    const data = response.data.data;
    const summaries: Record<string, CloudAccountOverviewSummary> = {};
    accountIds.forEach((id) => {
      summaries[id] = emptyCloudSummary(id);
    });
    const forAccount = (id: string) => (id && summaries[id] ? summaries[id] : null);

    // A card shows one currency: the one the account spends most in.
    Object.entries(spendWindowsByAccount(spendWindows)).forEach(([id, rows]) => {
      const summary = forAccount(id);
      const w = primarySpendWindow(rows);
      if (!summary || !w) return;
      summary.currency = w.currency;
      summary.dataThrough = w.dataThrough;
      summary.mtdSpend = w.mtdSpend;
      summary.lastMonthSpend = w.lmFullSpend;
      summary.ytdSpend = w.ytdSpend || 0;
      summary.projectedMonthEnd = w.projectedMonthEnd;
    });
    (data?.recommendations?.rows || []).forEach((row: any) => {
      const summary = forAccount(row?.account_id);
      if (!summary) return;
      summary.recommendationCount += row?.count || 0;
      summary.estimatedSavings += row?.sum_estimated_savings || 0;
    });
    (data?.resources?.rows || []).forEach((row: any) => {
      const summary = forAccount(row?.account_id);
      if (!summary) return;
      summary.resourceCount += row?.count || 0;
    });
    (data?.alerts?.rows || []).forEach((row: any) => {
      const summary = forAccount(row?.account_id);
      if (!summary) return;
      summary.alertCount += row?.event_count || 0;
    });

    return summaries;
  },

  /** One summary row per self-hosted (VM) account. */
  async listVmAccountSummaries(accountIds: string[]): Promise<Record<string, VmAccountOverviewSummary>> {
    if (!accountIds?.length) {
      return {};
    }
    const query = VM_ACCOUNTS_OVERVIEW.replace('__WHERE_RES__', gqlStringify({ account_id: { _in: accountIds } })).replace(
      '__WHERE_VULN__',
      gqlStringify({ account_id: { _in: accountIds }, rule_name: { _eq: VM_VULNERABILITY_RULE }, status: { _in: OPEN_STATUSES } })
    );

    const response = await queryGraphQL(query, 'VmAccountsOverview', {});
    if (!response?.data?.data || response?.data?.errors?.length) {
      throw new Error(response?.data?.errors?.[0]?.message || 'Failed to load VM account summaries');
    }
    const data = response.data.data;
    const summaries: Record<string, VmAccountOverviewSummary> = {};
    accountIds.forEach((id) => {
      summaries[id] = { accountId: id, vmCount: 0, severities: {}, vulnerabilityCount: 0 };
    });

    (data?.resources?.rows || []).forEach((row: any) => {
      const summary = summaries[row?.account_id];
      if (!summary) return;
      summary.vmCount += row?.count || 0;
    });
    (data?.vulnerabilities?.rows || []).forEach((row: any) => {
      const summary = summaries[row?.account_id];
      if (!summary) return;
      const severity = row?.severity || 'Unknown';
      const count = row?.count || 0;
      summary.severities[severity] = (summary.severities[severity] || 0) + count;
      summary.vulnerabilityCount += count;
    });

    return summaries;
  },
};

export default apiOverview;
