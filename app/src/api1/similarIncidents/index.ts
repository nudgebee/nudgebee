/**
 * Similar past incidents below a completed root-cause report (#42424).
 *
 * Wired to backend (llm-server, /v1/analyze/event/similar-incidents):
 *   events_get_similar_incidents       the stored search for an event, and whether it is stale
 *   events_generate_similar_incidents  start a search; returns at once, then poll the get action
 */
import { queryGraphQL } from '@lib/HttpService';

export type SimilarIncidentsStatus = 'running' | 'done' | 'failed';

/** Why `stale` is set: an abandoned run, a failed one, a result for an earlier root cause, or one past 7 days. */
export type SimilarIncidentsStaleReason = 'abandoned' | 'failed' | 'investigation_changed' | 'expired';

export interface SimilarIncidentMatch {
  kind: 'event' | 'page';
  /** An event's start (ISO), or a page's date as the page states it. */
  date: string;
  title: string;
  cause: string;
  fix: string;
  url: string;
  page_scope?: 'document' | 'chunk';
}

export interface SimilarIncidentsResult {
  verdict: 'matched' | 'none';
  sources: { events: 'ok'; rca_pages: 'ok' | 'not_configured' | 'failed' };
  matches: SimilarIncidentMatch[];
}

export interface SimilarIncidentsRow {
  event_id: string;
  analysis_id: string;
  status: SimilarIncidentsStatus;
  started_at: string;
  /** Set once a run has finished; kept, with result, while a refresh runs or after it fails. */
  computed_at?: string;
  result?: SimilarIncidentsResult;
}

/** `{enabled: false}` alone while the account's EVENT_SIMILAR_INCIDENTS flag is off. */
export interface SimilarIncidentsResponse {
  enabled: boolean;
  row?: SimilarIncidentsRow | null;
  stale?: boolean;
  stale_reason?: SimilarIncidentsStaleReason;
}

interface ActionResponse<T> {
  data: T | null;
  errors: unknown[];
}

async function call<T = unknown>(action: string, request: Record<string, unknown>): Promise<ActionResponse<T>> {
  const query = `
    query SimilarIncidents_${action}($request: ${action}_request!) {
      ${action}(request: $request) {
        data
        errors
      }
    }
  `;
  try {
    const response = await queryGraphQL(query, `SimilarIncidents_${action}`, { request });
    const root = response?.data?.data?.[action];
    return {
      data: (root?.data as T) ?? null,
      errors: root?.errors ?? response?.data?.errors ?? [],
    };
  } catch (error) {
    return { data: null, errors: [error] };
  }
}

type SimilarIncidentsRequest = { accountId: string; eventId: string };

export const getSimilarIncidents = ({ accountId, eventId }: SimilarIncidentsRequest) =>
  call<SimilarIncidentsResponse>('events_get_similar_incidents', { account_id: accountId, event_id: eventId });

/**
 * Start a search. Answers as soon as the run is claimed, with the row as claimed (status running) —
 * or as found, when a fresh result or a run started by someone else already exists. Poll
 * getSimilarIncidents for the outcome.
 */
export const generateSimilarIncidents = ({ accountId, eventId }: SimilarIncidentsRequest) =>
  call<SimilarIncidentsResponse>('events_generate_similar_incidents', { account_id: accountId, event_id: eventId });
