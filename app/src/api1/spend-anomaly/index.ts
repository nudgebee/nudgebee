import { queryGraphQL } from '@lib/HttpService';
import { throwOnGraphQLErrors } from '@lib/accessDenied';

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
