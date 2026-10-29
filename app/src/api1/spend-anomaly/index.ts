import { queryGraphQL } from '@lib/HttpService';
import { GraphQLReadError, throwOnGraphQLErrors } from '@lib/accessDenied';

const UPDATE_SPEND_ANOMALY_STATUS = `
mutation UpdateSpendAnomalyStatus($request: UpdateSpendAnomalyStatusRequest!) {
  anomaly_update_spend_status(request: $request) {
    anomaly_id
    status
    also_closed
  }
}`;

export interface UpdateSpendAnomalyStatusResult {
  anomalyId: string;
  status: string;
  alsoClosed: string[];
}

/**
 * Marks an open spend anomaly expected, with the person's reason. It resolves,
 * and the baseline for its account or service restarts from the day it began.
 * Throws with the server's message (a missing reason, an anomaly already
 * closed, no access) when it is refused.
 */
export async function markSpendAnomalyExpected(anomalyId: string, reason: string): Promise<UpdateSpendAnomalyStatusResult> {
  const response = await queryGraphQL(UPDATE_SPEND_ANOMALY_STATUS, 'UpdateSpendAnomalyStatus', {
    request: { anomaly_id: anomalyId, status: 'accepted', reason },
  });
  throwOnGraphQLErrors(response, 'Could not mark the anomaly expected');
  const result = response?.data?.data?.anomaly_update_spend_status;
  return {
    anomalyId: result?.anomaly_id ?? anomalyId,
    status: result?.status ?? 'accepted',
    alsoClosed: result?.also_closed ?? [],
  };
}

/** A spend anomaly the Spend tab marks: open, or marked expected in the last 14 days. */
export interface SpendAnomalyMarker {
  id: string;
  accountId: string;
  /** An account anomaly names the account; a service anomaly names the service. */
  scope: 'account' | 'service';
  name: string;
  marker: 'anomaly' | 'expected';
  /** "2026-09-14": the first day it was unusual. */
  startDate: string | null;
  acceptedAt: string | null;
  acceptReason: string | null;
  /** Its event, the page to triage it on; null when it has none. */
  eventId: string | null;
}

// A tenant has a handful; a full page means the answer was cut.
const MARKERS_LIMIT = 5000;

const SPEND_ANOMALY_MARKERS_QUERY = `
query SpendAnomalyMarkers($where: SpendAnomalyMarkersWhereRequest, $limit: Int) {
  anomaly_spend_markers_v2(where: $where, limit: $limit) {
    rows {
      id account_id anomaly_type name marker start_date accepted_at accept_reason event_id
    }
  }
}`;

export async function listSpendAnomalyMarkers({ accountIds }: { accountIds: string[] }): Promise<SpendAnomalyMarker[]> {
  if (!accountIds?.length) return [];
  const where = { account_id: accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds } };
  const response = await queryGraphQL(SPEND_ANOMALY_MARKERS_QUERY, 'SpendAnomalyMarkers', { where, limit: MARKERS_LIMIT });
  throwOnGraphQLErrors(response, 'Failed to load spend anomalies');
  const rows = response?.data?.data?.anomaly_spend_markers_v2?.rows;
  if (!Array.isArray(rows) || rows.length >= MARKERS_LIMIT) throw new GraphQLReadError('Failed to load spend anomalies', false);
  return rows.map((r: any) => ({
    id: r.id || '',
    accountId: r.account_id || '',
    scope: r.anomaly_type === 'CloudSpendAccount' ? 'account' : 'service',
    name: r.name || '',
    marker: r.marker === 'expected' ? 'expected' : 'anomaly',
    startDate: r.start_date || null,
    acceptedAt: r.accepted_at || null,
    acceptReason: r.accept_reason || null,
    eventId: r.event_id || null,
  }));
}
