import { gqlStringify, queryGraphQL } from '@lib/HttpService';
import { getUserSession } from '@lib/auth';
import type {
  AgentDefinition,
  AiFeedbackCreateRequest,
  ConversationComparisonRequest,
  ConversationHistoryForInvestigationRequest,
  ConversationHistoryRequest,
  ConversationSuggestionsRequest,
  ConversationV3Agent,
  ConversationV3Message,
  ConversationV3Shell,
  ConversationV3ToolCall,
  CreateAgentExtensionRequest,
  CreateRagDataRequest,
  DeleteConversationRequest,
  DeleteQueuedMessageRequest,
  DeleteSavedConversationRequest,
  ForceExecuteQueuedMessageRequest,
  FollowupRequest,
  GenerateQueryRequest,
  GetWorkspaceFileRequest,
  InvestigateRequest,
  ListAiFeedbackRequest,
  ListAgentsRequest,
  ListToolsRequest,
  OwnFeedbackForSessionRequest,
  SaveConversationRequest,
  StopInvestigateRequest,
  ToolDefinition,
  UpdateAgentExtensionRequest,
  UpdateQueuedMessageRequest,
} from '../../types/ask-nudgebee';

const EVENT_DETAILS_RETRIEVAL_TITLE = 'Event details retrieval by ID';

// Per-env watch flag: /v1/watches mounts only when LLM_SERVER_WATCH_ENABLED is on; a 404 latches it off for the page session.
let watchFeatureDisabled = false;

// --- Organisation custom agents / tools (#41073) ---------------------------
// Same shape as the organisation knowledge-base calls: { data, errors } with a
// readable message from the backend in errors[0].message.
type OrgItemResult<T> = { data: T | null; errors: { message: string }[] };

const orgItemErrorMessage = (response: any, fallback: string): string =>
  response?.data?.errors?.[0]?.extensions?.internal?.response?.body?.errors?.[0]?.message ||
  (response?.data?.errors?.[0]?.message !== 'internal error' && response?.data?.errors?.[0]?.message) ||
  fallback;

const runOrgItemAction = async <T>(action: string, operation: string, gql: string, request: Record<string, unknown>, fallback: string) => {
  try {
    const response = await queryGraphQL(gql, operation, { request });
    if (response?.data?.errors?.length > 0) {
      return { data: null, errors: [{ message: orgItemErrorMessage(response, fallback) }] } as OrgItemResult<T>;
    }
    const result = response?.data?.data?.[action];
    if (result) {
      if (result.errors?.length > 0) {
        return { data: null, errors: result.errors } as OrgItemResult<T>;
      }
      return { data: result.data as T, errors: [] } as OrgItemResult<T>;
    }
    return { data: null, errors: [{ message: fallback }] } as OrgItemResult<T>;
  } catch (error) {
    console.error(`failed to run ${action}-`, error);
    return { data: null, errors: [{ message: fallback }] } as OrgItemResult<T>;
  }
};

const updateOrgItemVisibility = (action: string, id: string, visibility: string, accountIds: string[], targetAccountId: string) =>
  runOrgItemAction(
    action,
    'UpdateOrgItemVisibility',
    `mutation UpdateOrgItemVisibility($request: UpdateOrgItemVisibilityRequest!) {
      ${action}(request: $request) {
        data
        errors {
          message
        }
      }
    }`,
    { id, visibility, account_ids: accountIds, target_account_id: targetAccountId },
    'Failed to change who can use it'
  );

const setOrgItemAccountOverride = async (action: string, accountId: string, id: string, enabled: boolean) => {
  if (accountId === 'demo') {
    return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
  }
  return runOrgItemAction(
    action,
    'UpdateOrgItemAccountOverride',
    `mutation UpdateOrgItemAccountOverride($request: UpdateOrgItemAccountOverrideRequest!) {
      ${action}(request: $request) {
        data
        errors {
          message
        }
      }
    }`,
    { id, account_id: accountId, enabled },
    'Failed to switch it for this account'
  );
};

const listOrgItemAccountOverrides = async (action: string, id: string) => {
  const result = await runOrgItemAction<{ account_id: string; account_name: string; enabled: boolean }[]>(
    action,
    'ListOrgItemAccountOverrides',
    `query ListOrgItemAccountOverrides($request: ListOrgItemAccountOverridesRequest!) {
      ${action}(request: $request) {
        data {
          account_id
          account_name
          enabled
        }
        errors {
          message
        }
      }
    }`,
    { id },
    'Failed to load account switches'
  );
  return { data: result.data || [], errors: result.errors };
};

// --- ai_get_conversation_v3 helpers ----------------------------------------
// The new action returns flat arrays; consumers want the legacy nested shape
// (llm_conversations[].llm_conversation_messages[].llm_conversation_agents[]
// .llm_conversation_tool_calls[]). We split the work into:
//   1. _callConversationV3 — raw GraphQL call, returns the action payload.
//   2. _assembleConversationLegacyEnvelope — builds the nested tree from
//      Maps of merged state.
// Single-shot path uses (1) then builds Maps from the raw payload and calls (2).
// The stateful fetcher (createConversationFetcher) keeps Maps across calls so
// each delta poll merges into the existing tree without re-fetching unchanged
// rows.

const GET_LLM_CONVERSATION_V3_QUERY = `
  query AiGetConversationV3($request: AiGetConversationV3Request!) {
    ai_get_conversation_v3(request: $request) {
      conversation {
        id
        session_id
        account_id
        tenant_id
        user_id
        user_display_name
        created_at
        updated_at
        source
        context
        status
        title
      }
      messages {
        id
        user_id
        user_display_name
        created_at
        updated_at
        message
        message_type
        response
        role
        status
        parent_agent_id
        message_config
        ack_message
        metadata
        followup_wait_seconds
        attachments {
          id
          mime_type
          size_bytes
          description
          created_at
          data
        }
      }
      agents {
        id
        message_id
        agent_name
        response
        response_summary
        query
        thought
        parent_agent_id
        status
        references
        plan_state
        created_at
        updated_at
      }
      tool_calls {
        id
        agent_id
        tool_name
        parameters
        response
        thought
        tool_type
        child_agent_id
        references
        tool_id
        status
        metadata
        created_at
        updated_at
      }
      cursor
      older_runs_omitted
      older_runs_before
    }
  }
`;

type ConversationV3RawPayload = {
  conversation: ConversationV3Shell | null;
  messages: ConversationV3Message[];
  agents: ConversationV3Agent[];
  tool_calls: ConversationV3ToolCall[];
  cursor: string | null;
  older_runs_omitted?: boolean;
  older_runs_before?: string | null;
};

async function _callConversationV3(opts: {
  accountId: string;
  conversationId?: string;
  sessionId?: string;
  since?: string | null;
  toolCallIds?: string[];
  before?: string | null;
  signal?: AbortSignal;
}): Promise<{ rawResponse: any; payload: ConversationV3RawPayload | null }> {
  const request: any = { account_id: opts.accountId };
  if (opts.toolCallIds?.length) request.tool_call_ids = opts.toolCallIds;
  if (opts.conversationId) request.conversation_id = opts.conversationId;
  if (opts.sessionId) request.session_id = opts.sessionId;
  if (opts.since) request.since = opts.since;
  if (opts.before) request.before = opts.before;
  const rawResponse = await queryGraphQL(GET_LLM_CONVERSATION_V3_QUERY, 'AiGetConversationV3', { request }, undefined, opts.signal);
  const payload = rawResponse?.data?.data?.ai_get_conversation_v3 ?? null;
  return { rawResponse, payload };
}

const _sortByCreated = (a: { created_at: string }, b: { created_at: string }) =>
  a.created_at < b.created_at ? -1 : a.created_at > b.created_at ? 1 : 0;

// Build the legacy `llm_conversations[0]` shape from merged state Maps. Used by
// both the single-shot wrapper (Maps populated from a single response) and the
// stateful fetcher (Maps populated incrementally across poll deltas).
function _assembleConversationLegacyEnvelope(
  rawResponse: any,
  shell: ConversationV3Shell | null,
  messages: Map<string, ConversationV3Message>,
  agents: Map<string, ConversationV3Agent>,
  toolCalls: Map<string, ConversationV3ToolCall>
) {
  if (!rawResponse?.data?.data) return rawResponse;
  if (!shell) {
    rawResponse.data.data.llm_conversations = [];
    return rawResponse;
  }

  const agentsByMessage = new Map<string, ConversationV3Agent[]>();
  agents.forEach((a) => {
    const list = agentsByMessage.get(a.message_id) ?? [];
    list.push(a);
    agentsByMessage.set(a.message_id, list);
  });

  const toolsByAgent = new Map<string, ConversationV3ToolCall[]>();
  toolCalls.forEach((t) => {
    const list = toolsByAgent.get(t.agent_id) ?? [];
    list.push(t);
    toolsByAgent.set(t.agent_id, list);
  });

  const llmConversationMessages = Array.from(messages.values())
    .sort(_sortByCreated)
    .map((msg) => ({
      ...msg,
      user: msg.user_display_name ? { display_name: msg.user_display_name } : undefined,
      llm_conversation_agents: (agentsByMessage.get(msg.id) ?? []).sort(_sortByCreated).map((agent) => ({
        ...agent,
        llm_conversation_tool_calls: (toolsByAgent.get(agent.id) ?? []).sort(_sortByCreated),
      })),
    }));

  rawResponse.data.data.llm_conversations = [
    {
      id: shell.id,
      session_id: shell.session_id,
      account_id: shell.account_id,
      created_at: shell.created_at,
      updated_at: shell.updated_at,
      source: shell.source,
      context: shell.context,
      status: shell.status,
      user_id: shell.user_id,
      title: shell.title,
      user: { display_name: shell.user_display_name },
      llm_conversation_messages: llmConversationMessages,
    },
  ];
  return rawResponse;
}

// The whole runs that hold these tool calls, as the legacy envelope (llm_conversations[0]), whichever
// conversation they are in now — for a citation into a run the first load left out, or one archived.
export async function getConversationRunsByToolCalls(opts: { accountId: string; toolCallIds: string[]; signal?: AbortSignal }) {
  const { rawResponse, payload } = await _callConversationV3({ accountId: opts.accountId, toolCallIds: opts.toolCallIds, signal: opts.signal });
  const byId = <T extends { id: string }>(rows: T[] | undefined) => new Map((rows ?? []).map((r) => [r.id, r] as [string, T]));
  return _assembleConversationLegacyEnvelope(
    rawResponse,
    payload?.conversation ?? null,
    byId(payload?.messages),
    byId(payload?.agents),
    byId(payload?.tool_calls)
  );
}

// True when a cached conversation's last turn failed (every agent status contains 'fail'/'error') — a stale failure callers regenerate instead of re-serving; success/in-progress stay cached.
export function isFailedCachedConversation(conversations: any[]): boolean {
  const messages = conversations?.[0]?.llm_conversation_messages ?? [];
  const lastMessage = messages[messages.length - 1];
  const agents = lastMessage?.llm_conversation_agents ?? [];
  return (
    agents.length > 0 &&
    agents.every((a: any) => {
      const s = typeof a?.status === 'string' ? a.status.toLowerCase() : '';
      return s.includes('fail') || s.includes('error');
    })
  );
}

// Stateful fetcher: maintains shell + Maps + cursor across calls so each call
// is a delta fetch over the previous state. The first call (cursor null) loads
// everything; subsequent calls request only rows updated since the last cursor
// and merge into local state by id.
//
// Auto-resets when the bound (accountId, conversationId, sessionId) identity
// changes, so reusing one fetcher across sessions is safe.
//
// NOT thread-safe — concurrent fetch() calls can race the state mutation.
// The polling consumers in this codebase wait for the previous response before
// firing the next call, so this is fine in practice.
//
// loadOlder() reads the next page of older runs (the first load holds only the
// newest) into the same state and resolves to the envelope; null when there is
// nothing older to read or the state moved on while it was reading. It throws
// when the read fails. It may run alongside fetch().
export type ConversationFetcher = {
  fetch: (opts: { accountId: string; conversationId?: string; sessionId?: string; signal?: AbortSignal }) => Promise<any>;
  loadOlder: (opts?: { signal?: AbortSignal }) => Promise<any>;
  reset: () => void;
};

const ACTIVE_MESSAGE_STATUSES = ['IN_PROGRESS', 'WAITING', 'WAITING_FOR_CLIENT_TOOL', 'QUEUED'];

export function createConversationFetcher(): ConversationFetcher {
  let bound: { accountId?: string; conversationId?: string; sessionId?: string } = {};
  let generation = 0;
  let cursor: string | null = null;
  let shell: ConversationV3Shell | null = null;
  // The server left out older runs (it caps a load); carried on every envelope, with
  // olderRunsBefore, the server's cursor for the next older page (null: none to read).
  let olderRunsOmitted = false;
  let olderRunsBefore: string | null = null;
  // Once loadOlder has read a page, what is loaded reaches further back than any
  // newest-runs snapshot, so a snapshot no longer changes the two above.
  let readOlderPage = false;
  // Messages that came only from an older page. A newest-runs snapshot cannot hold
  // them, so the full reconcile below neither runs for them nor drops them as stale.
  // A poll that returns one makes it an ordinary row again.
  const olderPageMessageIds = new Set<string>();
  // Bumped by reset() only: `generation` moves on every fetch, so loadOlder cannot use it.
  let resets = 0;
  const messages = new Map<string, ConversationV3Message>();
  const agents = new Map<string, ConversationV3Agent>();
  const toolCalls = new Map<string, ConversationV3ToolCall>();

  const clearOlderRuns = () => {
    olderRunsOmitted = false;
    olderRunsBefore = null;
    readOlderPage = false;
    olderPageMessageIds.clear();
  };

  const reset = () => {
    generation += 1;
    resets += 1;
    bound = {};
    cursor = null;
    shell = null;
    clearOlderRuns();
    messages.clear();
    agents.clear();
    toolCalls.clear();
  };

  // A newest-runs load (first load or full snapshot) names the older runs it left out.
  // The first cursor is kept: every run newer than it is loaded, and polls keep it so.
  const adoptOlderRuns = (p: ConversationV3RawPayload) => {
    if (readOlderPage || !p.older_runs_omitted) return;
    olderRunsOmitted = true;
    if (!olderRunsBefore) olderRunsBefore = p.older_runs_before ?? null;
  };

  const merge = (p: ConversationV3RawPayload, fromOlderPage = false) => {
    p.messages.forEach((m) => {
      if (!fromOlderPage) olderPageMessageIds.delete(m.id);
      else if (!messages.has(m.id)) olderPageMessageIds.add(m.id);
      messages.set(m.id, m);
    });
    p.agents.forEach((a) => agents.set(a.id, a));
    p.tool_calls.forEach((t) => toolCalls.set(t.id, t));
  };

  const envelope = (rawResponse: any) => {
    if (rawResponse?.data?.data) {
      rawResponse.data.data.older_runs_omitted = olderRunsOmitted;
      rawResponse.data.data.older_runs_before = olderRunsBefore;
    }
    return _assembleConversationLegacyEnvelope(rawResponse, shell, messages, agents, toolCalls);
  };

  const fetch = async (opts: { accountId: string; conversationId?: string; sessionId?: string; signal?: AbortSignal }) => {
    const sameTarget = bound.accountId === opts.accountId && bound.conversationId === opts.conversationId && bound.sessionId === opts.sessionId;
    if (!sameTarget) {
      reset();
      bound = { accountId: opts.accountId, conversationId: opts.conversationId, sessionId: opts.sessionId };
    }

    const requestGeneration = ++generation;
    let { rawResponse, payload } = await _callConversationV3({ ...opts, since: cursor });
    if (requestGeneration !== generation) return rawResponse;
    const wasDelta = Boolean(cursor);
    if (payload) {
      adoptOlderRuns(payload);
      if (payload.conversation) shell = payload.conversation;
      merge(payload);
      // Parallel delta queries can miss an update behind their shared cursor.
      // Reconcile a terminal shell with cached active rows from a full snapshot
      // so a missed completion cannot keep the composer running indefinitely.
      if (
        wasDelta &&
        ['COMPLETED', 'FAILED', 'KILLED', 'TERMINATED'].includes(shell?.status || '') &&
        [...messages.values()].some((m) => ACTIVE_MESSAGE_STATUSES.includes(m.status) && !olderPageMessageIds.has(m.id))
      ) {
        const full = await _callConversationV3({ ...opts, since: null });
        if (requestGeneration !== generation || !full.payload?.conversation) return full.rawResponse;
        rawResponse = full.rawResponse;
        payload = full.payload;
        // The snapshot is only the newest runs (the server caps a first load), so it is merged over
        // what is loaded rather than replacing it: clearing would drop the older turns this tab shows.
        // A different conversation behind the same session (one regenerated or archived) is replaced.
        if (shell?.id !== payload.conversation?.id) {
          messages.clear();
          agents.clear();
          toolCalls.clear();
          clearOlderRuns();
        }
        adoptOlderRuns(payload);
        shell = payload.conversation;
        const snapshotIds = new Set(payload.messages.map((m) => m.id));
        // A cached row still marked active that the snapshot left out is stale: the shell is terminal.
        [...messages.values()].forEach((m) => {
          if (!snapshotIds.has(m.id) && !olderPageMessageIds.has(m.id) && ACTIVE_MESSAGE_STATUSES.includes(m.status)) {
            messages.delete(m.id);
          }
        });
        merge(payload);
      }
      if (payload.cursor) cursor = payload.cursor;
    }
    return envelope(rawResponse);
  };

  const loadOlder = async (opts: { signal?: AbortSignal } = {}) => {
    const before = olderRunsBefore;
    const conversationId = shell?.id;
    const accountId = bound.accountId;
    if (!before || !conversationId || !accountId) return null;
    const startedAt = resets;
    // By conversation id: the session may name a newer conversation by now (an alert's is rotated).
    // The delta cursor is left alone: a page is not a poll.
    const { rawResponse, payload } = await _callConversationV3({ accountId, conversationId, before, signal: opts.signal });
    // Reset, another conversation behind the session, or this page already read by another call.
    if (startedAt !== resets || shell?.id !== conversationId || olderRunsBefore !== before) return null;
    const errors = rawResponse?.data?.errors;
    if (errors?.length || !payload?.conversation) throw new Error(errors?.[0]?.message || 'Could not load earlier runs');
    merge(payload, true);
    readOlderPage = true;
    olderRunsOmitted = Boolean(payload.older_runs_omitted);
    olderRunsBefore = payload.older_runs_omitted ? payload.older_runs_before ?? null : null;
    return envelope(rawResponse);
  };

  return { fetch, loadOlder, reset };
}

const api = {
  async askNudgebeeAiGenerateMetricsQuery(data: GenerateQueryRequest) {
    if (data.account_id === 'demo') return null;
    const ASK_AI_GENERATE_METRICS_QUERY = `
        mutation AskNudgebeeAiGenerateMetricsQuery {
          ai_generate_metrics_query(request: __REQUEST__) {
            data {
              agent_step_response
              response
              query
              chain_name
              conversation_id
              session_id
            }
          }
        }
        `;
    const query: any = {};
    query.account_id = data.account_id;
    query.query = data.query;
    query.async = true;
    // Only meaningful when the account's metrics provider is Elasticsearch, where the
    // generator resolves the query against this index instead of the account default.
    if (data.index) query.index = data.index;
    const response = await queryGraphQL(
      ASK_AI_GENERATE_METRICS_QUERY.replace('__REQUEST__', gqlStringify(query)),
      'AskNudgebeeAiGenerateMetricsQuery',
      {}
    );
    return response;
  },
  async askAiGenerateLogQuery(data: GenerateQueryRequest) {
    if (data.account_id === 'demo') return null;
    const ASK_AI_GENERATE_LOG_QUERY = `
        mutation AskAiGenerateLogQuery {
          ai_generate_log_query(request: __REQUEST__) {
            data {
              agent_step_response
              response
              query
              chain_name
              conversation_id
              session_id
            }
          }
        }
        `;
    const query: any = {};
    query.account_id = data.account_id;
    query.query = data.query;
    query.async = true;
    if (data.log_provider) {
      query.log_provider = data.log_provider;
    }
    if (data.index) {
      query.index = data.index;
    }
    if (data.limit) {
      query.limit = data.limit;
    }
    const response = await queryGraphQL(ASK_AI_GENERATE_LOG_QUERY.replace('__REQUEST__', gqlStringify(query)), 'AskAiGenerateLogQuery', {});
    return response;
  },
  async createAiFeedback(data: AiFeedbackCreateRequest) {
    const CREATE_AI_FEEDBACK = `
        mutation CreateAiFeedback($data: AiFeedbackCreateRequest!) {
          ai_feedback_create(request: $data) {
            data {
              success
            }
          }
        }
        `;
    try {
      const response = await queryGraphQL(CREATE_AI_FEEDBACK, 'CreateAiFeedback', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to create ai feedback-', error);
      return null;
    }
  },
  async listAiFeedback(queryRequest: ListAiFeedbackRequest = {}) {
    if (queryRequest?.cloud_account_id === 'demo') return null;
    const LIST_AI_FEEDBACK = `
        query ListAiFeedback {
          llm_conversation_feedback: ai_list_conversation_feedback(where: __WHERE__, order_by: [{column: "created_at", order: desc}]) {
            rows {
              id
              created_at
              session_id
              module
              question
              llm_response
              user_corrected_response
              useful
              additional_notes
              conversation_id
              user_id
              cloud_account_id
            }
          }
        }
        `;
    try {
      let query: any = {};
      if (queryRequest.module) {
        query.module = { _eq: queryRequest.module };
      }
      if (queryRequest.useful !== undefined) {
        query.useful = { _eq: queryRequest.useful };
      }
      if (queryRequest.question) {
        query.question = { _ilike: '%' + queryRequest.question + '%' };
      }
      if (queryRequest.user_id) {
        query.user_id = { _eq: queryRequest.user_id };
      }
      if (queryRequest.cloud_account_id) {
        query.cloud_account_id = { _eq: queryRequest.cloud_account_id };
      }
      if (queryRequest.start_time || queryRequest.end_time) {
        const dateConditions = [];
        if (queryRequest.start_time) dateConditions.push({ created_at: { _gte: new Date(queryRequest.start_time).toISOString() } });
        if (queryRequest.end_time) dateConditions.push({ created_at: { _lte: new Date(queryRequest.end_time).toISOString() } });
        query._and = dateConditions;
      }

      const gqlQuery = LIST_AI_FEEDBACK.replace('__WHERE__', gqlStringify(query));

      const response = await queryGraphQL(gqlQuery, 'ListAiFeedback', {});
      return response;
    } catch (error) {
      console.error('failed to list ai feedback-', error);
      return null;
    }
  },
  async aiGenerateInvestigate(data: InvestigateRequest) {
    if (data.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const AI_TRIGGER_INVESTIGATE_RESPONSE = `
        mutation AiTriggerInvestigateResponse {
          ai_execute_investigation(request: __REQUEST__) {
            data {
              agent_step_response
              response
              query
              chain_name
              message_id
              conversation_id
              status
            }
            errors
          }
        }
        `;
    const query: any = {};
    query.account_id = data.account_id;
    query.query = data.query;
    if (data.queue_only) {
      query.queue_only = true;
    }
    if (data.session_id) {
      query.session_id = data.session_id;
    }
    if (data.conversation_id) {
      query.conversation_id = data.conversation_id;
    }
    if (data.agent_id) {
      query.agent_id = data.agent_id;
    }
    if (data.message_id) {
      query.message_id = data.message_id;
    }
    if (data.config) {
      query.config = data.config;
    }
    if (data.source) {
      query.source = data.source;
    }
    if (data.images?.length) {
      query.images = data.images;
    }
    if (data.remediation_pick) {
      query.remediation_pick = data.remediation_pick;
    }
    // Always send explicitly: a conversation can be continued here after
    // starting in Slack/Teams/Google Chat, where session_id keeps that
    // platform's shape — so the backend's own guess from session_id would
    // keep reporting the old platform. Sending "web" here wins over that
    // guess (see NBAgentRequest.Platform).
    query.platform = 'web';
    query.async = true;
    const response = await queryGraphQL(
      AI_TRIGGER_INVESTIGATE_RESPONSE.replace('__REQUEST__', gqlStringify(query)),
      'AiTriggerInvestigateResponse',
      {}
    );
    return response;
  },
  async aiFollowupResponse(data: FollowupRequest) {
    if (data.account_id === 'demo') return null;
    const AI_FOLLOWUP_RESPONSE = `
        mutation AiFollowupResponse {
          ai_get_followup_response(request: __REQUEST__) {
            data {
              response
            }
          }
        }
        `;
    const query: any = {};
    query.account_id = data.account_id;
    // query is non-null on the GraphQL side (String!) — a resolution-only call (no answer
    // text) must still send an empty string, never omit the key or send undefined.
    query.query = data.query || '';
    query.conversation_id = data.conversation_id;
    query.agent_id = data.agent_id;
    query.message_id = data.message_id;
    // See the matching comment in aiGenerateInvestigate — a follow-up here can
    // belong to a conversation that started on Slack/Teams/Google Chat.
    query.platform = 'web';
    query.async = true;
    if (data.resolution) {
      query.resolution = data.resolution;
    }
    if (data.reason) {
      query.reason = data.reason;
    }

    const response = await queryGraphQL(AI_FOLLOWUP_RESPONSE.replace('__REQUEST__', gqlStringify(query)), 'AiFollowupResponse', {});
    return response;
  },
  async llmConversationHistory(data: ConversationHistoryRequest) {
    if (data.account_id === 'demo') return null;
    // total_count maps to COUNT(*) OVER() in the derived view; for unbounded
    // listings (e.g. the sidebar) it forces a full per-row sweep before LIMIT,
    // so callers that paginate via "did we get a full page?" should opt out.
    const includeTotalCount = !data.skipTotalCount;
    const GET_LLM_CONVERSATION_HISTORY = `
          query LlMConversationHistory($where: LlmConversationListWhereRequest, $limit: Int, $offset: Int) {
            ai_list_conversations(where: $where, order_by: [{column: "updated_at", order: desc}], limit: $limit, offset: $offset) {
              rows {
                id
                updated_at
                status
                user_id
                session_id
                created_at
                source
                title
                account_id
                user_display_name
                user_username
                for_status
                is_saved${includeTotalCount ? '\n                total_count' : ''}
              }
            }
          }
        `;

    const where: any = {};
    where.account_id = Array.isArray(data.account_id) ? { _in: data.account_id } : { _eq: data.account_id };
    if (data.latestLastRecordedAt) {
      where.updated_at = { _gt: data.latestLastRecordedAt };
    }

    if (Array.isArray(data.source)) {
      where.source = { _in: data.source };
    } else if (data.source) {
      where.source = { _eq: data.source };
    }
    if (data.activeFilter == 'Mine') {
      where.user_username = { _eq: getUserSession().user.email };
    } else if (data.activeFilter == 'Saved') {
      where.is_saved = { _eq: true };
    } else if (data.activeFilter == 'Waiting') {
      where.status = { _eq: 'WAITING' };
    }
    if (data.status) {
      where.status = { _eq: data.status };
    }
    if (data.user_username) {
      where.user_username = { _eq: data.user_username };
    }
    if (data.user_username_neq) {
      where.user_username = { _neq: data.user_username_neq };
    }
    if (data.source_not_in) {
      where.source = { ...where.source, _not_in: data.source_not_in };
    }
    if (data.searchText) {
      where._or = [{ message_search: { _ilike: `%${data.searchText}%` } }, { title: { _ilike: `%${data.searchText}%` } }];
    }

    const response = await queryGraphQL(GET_LLM_CONVERSATION_HISTORY, 'LlMConversationHistory', {
      where,
      limit: data.limit,
      offset: data.offset,
    });

    // Transform v2 response to maintain backward compatibility
    const rows = response?.data?.data?.ai_list_conversations?.rows || [];
    const totalCount = includeTotalCount && rows.length > 0 ? rows[0].total_count : 0;
    if (response?.data?.data) {
      response.data.data.llm_conversations = rows.map((row: any) => {
        const forStatus = typeof row.for_status === 'string' ? JSON.parse(row.for_status) : row.for_status;
        return {
          id: row.id,
          updated_at: row.updated_at,
          status: row.status,
          user_id: row.user_id,
          session_id: row.session_id,
          created_at: row.created_at,
          source: row.source,
          title: row.title,
          account_id: row.account_id,
          user: { display_name: row.user_display_name, username: row.user_username },
          for_status: forStatus ? [forStatus] : [],
          llm_conversation_saveds: row.is_saved ? [{ conversation_id: row.id }] : [],
        };
      });
      if (includeTotalCount) {
        response.data.data.llm_conversations_aggregate = { aggregate: { count: totalCount } };
      }
    }

    return response;
  },
  // getLlmConversation is a thin wrapper over the v3 delta-fetch action.
  // Calling without `since` does a full fetch (cursor = epoch backend-side):
  // 4 flat indexed queries instead of one 3-level nested SubPlan tree, no
  // JSON-built-in-DB. Response envelope is stable for existing consumers.
  async getLlmConversation({
    conversationId,
    accountId,
    sessionId,
    signal,
  }: {
    conversationId?: string;
    accountId?: string;
    sessionId?: string;
    signal?: AbortSignal;
  }) {
    if (accountId === 'demo') return null;
    if (!accountId) {
      throw new Error('getLlmConversation: accountId is required');
    }
    return api.getLlmConversationV3({ accountId, conversationId, sessionId, signal });
  },
  // Single-shot v3 fetch. For polling consumers that need delta semantics
  // across calls, use createConversationFetcher() instead.
  async getLlmConversationV3({
    accountId,
    conversationId,
    sessionId,
    since,
    signal,
  }: {
    accountId: string;
    conversationId?: string;
    sessionId?: string;
    since?: string | null;
    signal?: AbortSignal;
  }) {
    if (accountId === 'demo') return null;
    const { rawResponse, payload } = await _callConversationV3({ accountId, conversationId, sessionId, since, signal });
    const messages = new Map<string, ConversationV3Message>();
    const agents = new Map<string, ConversationV3Agent>();
    const toolCalls = new Map<string, ConversationV3ToolCall>();
    if (payload) {
      payload.messages.forEach((m) => messages.set(m.id, m));
      payload.agents.forEach((a) => agents.set(a.id, a));
      payload.tool_calls.forEach((t) => toolCalls.set(t.id, t));
    }
    return _assembleConversationLegacyEnvelope(rawResponse, payload?.conversation ?? null, messages, agents, toolCalls);
  },
  async getLlmConversationPolling({
    accountId,
    sessionId,
    conversationId,
    signal,
  }: {
    accountId?: string;
    sessionId?: string;
    conversationId?: string;
    signal?: AbortSignal;
  }) {
    if (accountId === 'demo') return null;
    const GET_LLM_CONVERSATION_POLLING = `
        query GetLlmConversationPolling($where: LlmConversationDetailWhereRequest) {
          ai_get_conversation_detail_polling(where: $where) {
            rows {
              id
              session_id
              account_id
              created_at
              updated_at
              source
              context
              status
              user_id
              title
              user_display_name
              messages
            }
          }
        }
        `;
    const where: any = {};
    if (accountId) {
      where.account_id = { _eq: accountId };
    }
    if (sessionId) {
      where.session_id = { _eq: sessionId };
    }
    if (conversationId) {
      where.id = { _eq: conversationId };
    }
    const response = await queryGraphQL(GET_LLM_CONVERSATION_POLLING, 'GetLlmConversationPolling', { where }, undefined, signal);

    const rows = response?.data?.data?.ai_get_conversation_detail_polling?.rows || [];
    if (response?.data?.data) {
      response.data.data.llm_conversations = rows.map((row: any) => {
        const rawMessages = typeof row.messages === 'string' ? JSON.parse(row.messages) : row.messages || [];
        const messages = rawMessages.map((msg: any) => ({
          ...msg,
          user: msg.user_display_name ? { display_name: msg.user_display_name } : undefined,
        }));
        return {
          id: row.id,
          session_id: row.session_id,
          account_id: row.account_id,
          created_at: row.created_at,
          updated_at: row.updated_at,
          source: row.source,
          context: row.context,
          status: row.status,
          user_id: row.user_id,
          title: row.title,
          user: { display_name: row.user_display_name },
          llm_conversation_messages: messages,
        };
      });
    }

    return response;
  },
  // The caller's own feedback for a set of responses — scoped server-side to
  // the authenticated user, so on a shared conversation a teammate's vote on
  // the same response never shows up as "your" vote (unlike listAiFeedback,
  // which intentionally returns every user's feedback for the admin Feedback
  // tab).
  async getOwnFeedbackForSessionId(data: OwnFeedbackForSessionRequest) {
    if (data.cloud_account_id === 'demo') return null;
    const GET_OWN_FEEDBACK_FOR_SESSION_ID = `
        query ListOwnConversationFeedback($data: ListOwnConversationFeedbackRequest!) {
          ai_list_own_conversation_feedback(request: $data) {
            rows {
              session_id
              useful
              additional_notes
            }
          }
        }
        `;
    const sessionIds = (Array.isArray(data.session_id) ? data.session_id : [data.session_id]).filter(Boolean);
    const response = await queryGraphQL(GET_OWN_FEEDBACK_FOR_SESSION_ID, 'ListOwnConversationFeedback', {
      data: { cloud_account_id: data.cloud_account_id, session_id: sessionIds },
    });
    return response;
  },
  async saveConversation(data: SaveConversationRequest) {
    const SAVE_CONVERSATION = `
    mutation SaveConversation($data: SaveLLMConversationRequest!) {
      ai_create_saved_conversation(request: $data) {
        data {
          success
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(SAVE_CONVERSATION, 'SaveConversation', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to save conversation-', error);
      return null;
    }
  },
  /** The server's step limits ({ max_turns, sub_agent_max_turns }) a custom agent's max steps can lower. */
  async getAgentDefaults(accountId: string) {
    if (accountId === 'demo') return null;
    const GET_AGENT_DEFAULTS = `
    query GetAgentDefaults {
      ai_get_agent_defaults(request: __WHERE__) {
        data
      }
    }
    `;
    try {
      const response = await queryGraphQL(
        GET_AGENT_DEFAULTS.replaceAll('__WHERE__', gqlStringify({ account_id: accountId || '' })),
        'GetAgentDefaults',
        {}
      );
      return response?.data?.data?.ai_get_agent_defaults?.data ?? null;
    } catch (error) {
      console.error('failed to fetch agent defaults', error);
      return null;
    }
  },
  async listAgents(data: ListAgentsRequest) {
    if (data.accountId === 'demo') return null;
    const LIST_AGENTS = `
    query ListAgents {
      ai_list_agents(request: __WHERE__) {
        data
      }
    }
    `;
    const query: any = {};
    query.account_id = data.accountId;
    if (data.includeSwitchedOff) query.include_switched_off = true;
    if (data.includeInternal) query.include_internal = true;
    try {
      const response = await queryGraphQL(LIST_AGENTS.replaceAll('__WHERE__', gqlStringify(query)), 'ListAgents', {});
      // An agent that belongs to an extension (a Worker Bee's) runs only inside
      // that extension's runs, so no agent list or picker offers it.
      const agents = response?.data?.data?.ai_list_agents?.data;
      if (Array.isArray(agents)) {
        response.data.data.ai_list_agents.data = agents.filter((agent: any) => !agent?.config?.requires_extension);
      }
      return response;
    } catch (error) {
      console.error('failed to fetch agent list-', error);
      return null;
    }
  },
  async listTools(data: ListToolsRequest) {
    if (data.accountId == 'demo') {
      return { data: { data: { ai_list_tools: { data: [] } } } };
    }
    const LIST_TOOLS = `
    query ListTools {
      ai_list_tools(request: __WHERE__) {
        data
      }
    }
    `;
    const query: any = {};
    query.account_id = data.accountId;
    if (data.nbToolType) query.nb_tool_type = data.nbToolType;
    if (data.includeSwitchedOff) query.include_switched_off = true;
    try {
      const response = await queryGraphQL(LIST_TOOLS.replaceAll('__WHERE__', gqlStringify(query)), 'ListTools', {});
      return response;
    } catch (error) {
      console.error('failed to fetch tool list-', error);
      return null;
    }
  },
  async createAgent(data: AgentDefinition) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const CREATE_AGENT = `
    mutation AiCreateAgent {
      ai_create_agent(request: __WHERE__) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(CREATE_AGENT.replaceAll('__WHERE__', gqlStringify(data)), 'AiCreateAgent', {});
      return response;
    } catch (error) {
      console.error('failed to create agent-', error);
      return null;
    }
  },
  async createTool(data: ToolDefinition) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const CREATE_TOOL = `
    mutation AiCreateTool {
      ai_create_tool(request: __WHERE__) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(CREATE_TOOL.replaceAll('__WHERE__', gqlStringify(data)), 'AiCreateTool', {});
      return response;
    } catch (error) {
      console.error('failed to create tool-', error);
      return null;
    }
  },
  async deleteConversation(data: DeleteConversationRequest) {
    const DELETE_CONVERSATION = `
    mutation DeleteConversation($data: DeleteLlmConversationByIdRequest!) {
      ai_delete_llm_conversation_by_id(request: $data) {
        data {
          success
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(DELETE_CONVERSATION, 'DeleteConversation', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to delete conversation-', error);
      return null;
    }
  },
  async deleteSavedConversation(data: DeleteSavedConversationRequest) {
    const DELETE_SAVED_CONVERSATION = `
    mutation DeleteSavedConversation($data: DeleteLLMConversationRequest!) {
      ai_delete_saved_conversation(request: $data) {
        data {
          success
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(DELETE_SAVED_CONVERSATION, 'DeleteSavedConversation', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to delete saved conversation-', error);
      return null;
    }
  },
  async updateAgent(data: AgentDefinition) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const UPDATE_AGENT = `
    mutation AiUpdateAgent {
      ai_update_agent(request: __WHERE__) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(UPDATE_AGENT.replaceAll('__WHERE__', gqlStringify(data)), 'AiUpdateAgent', {});
      return response;
    } catch (error) {
      console.error('failed to update agent-', error);
      return null;
    }
  },
  async updateTool(data: ToolDefinition) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const UPDATE_TOOL = `
    mutation AiUpdateTool {
      ai_update_tool(request: __WHERE__) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(UPDATE_TOOL.replaceAll('__WHERE__', gqlStringify(data)), 'AiUpdateTool', {});
      return response;
    } catch (error) {
      console.error('failed to update tool-', error);
      return null;
    }
  },
  async getConversationSuggestions(data: ConversationSuggestionsRequest) {
    if (data?.account_id === 'demo') return null;
    const GET_CONVERSATION_SUGGESTIONS = `
    mutation GetConversationSuggestions($data: AIGetConversationSuggestionRequest!) {
      ai_list_conversation_suggestions(request: $data) {
        data
      }
    }
    `;
    try {
      const response = await queryGraphQL(GET_CONVERSATION_SUGGESTIONS, 'GetConversationSuggestions', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to get conversation suggestions-', error);
      return null;
    }
  },
  async createRagData(data: CreateRagDataRequest) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const CREATE_RAG_DATA = `
      mutation AiCreateRagData($data: CreateAgentRagInput!) {
        ai_create_rag(request: $data) {
         data
        }
      }
    `;

    try {
      const response = await queryGraphQL(CREATE_RAG_DATA, 'AiCreateRagData', {
        data: data,
      });
      return response;
    } catch (error) {
      console.error('failed to create rag data-', error);
      return null;
    }
  },
  async aiStopInvestigate(data: StopInvestigateRequest) {
    if (data.accountId === 'demo') return null;
    const AI_STOP_INVESTIGATE = `
        mutation AiStopInvestigation($accountId: String!, $conversationId: String!) {
          ai_cancel_investigation(request: {account_id: $accountId, conversation_id: $conversationId}) {
            data
          }
        }
    `;
    const response = await queryGraphQL(AI_STOP_INVESTIGATE, 'AiStopInvestigation', {
      accountId: data.accountId,
      conversationId: data.conversationId,
    });
    return response;
  },
  // Pass `conversationId` (the conversation's own id) when known: it is sent alone and the backend reads
  // account + session from the conversation. Otherwise `sessionId` + `accountId` identify it.
  async getConversationUsageMetrics(accountId: string, sessionId?: string | null, conversationId?: string | null) {
    if (accountId === 'demo') return null;
    const query = `mutation GetConversationUsageMetrics($conversationId: String, $sessionId: String, $accountId: String) {
      ai_get_conversation_usage_metrics(request: {conversation_id: $conversationId, session_id: $sessionId, account_id: $accountId}) {
        data
      }
    }
    `;
    const response = await queryGraphQL(
      query,
      'GetConversationUsageMetrics',
      conversationId ? { conversationId, sessionId: null, accountId: null } : { conversationId: null, sessionId: sessionId ?? null, accountId }
    );

    return response?.data?.data?.ai_get_conversation_usage_metrics?.data;
  },
  // accountIds omitted or empty rolls up across every account the caller can read.
  async getConversationTimeAggregates(data: {
    accountIds?: string[];
    startDate: string;
    endDate: string;
    sources?: string[];
    eventScoped?: boolean;
    timeZone?: string;
  }) {
    if (data.accountIds?.includes('demo')) return null;
    const query = `mutation GetConversationTimeAggregates(
      $accountIds: [String!]
      $startDate: String!
      $endDate: String!
      $sources: [String!]
      $eventScoped: Boolean
      $timeZone: String
    ) {
      ai_get_conversation_time_aggregates(request: {
        account_ids: $accountIds,
        start_date: $startDate,
        end_date: $endDate,
        sources: $sources,
        event_scoped: $eventScoped,
        time_zone: $timeZone
      }) {
        data
      }
    }
    `;
    const response = await queryGraphQL(query, 'GetConversationTimeAggregates', {
      accountIds: data.accountIds ?? null,
      startDate: data.startDate,
      endDate: data.endDate,
      sources: data.sources ?? null,
      eventScoped: data.eventScoped ?? null,
      timeZone: data.timeZone ?? null,
    });

    return response?.data?.data?.ai_get_conversation_time_aggregates?.data;
  },
  async deleteAgent(accountId: string, agentName: string) {
    if (accountId === 'demo') return null;
    const DELETE_AGENT = `mutation AiDeleteAgent($accountId:String!, $name:String!) {
      ai_delete_agent(request: {account_id: $accountId, name: $name}) {
        data
        errors
      }
    }`;
    try {
      const response = await queryGraphQL(DELETE_AGENT, 'AiDeleteAgent', { accountId: accountId, name: agentName });
      return response;
    } catch (error) {
      console.error('failed to delete agent-', error);
      return null;
    }
  },
  async deleteTool(accountId: string, toolName: string) {
    if (accountId === 'demo') return null;
    const DELETE_TOOL = `mutation AiDeleteTool($accountId:String!, $name:String!) {
      ai_delete_tool(request: {account_id: $accountId, name: $name}) {
        data
        errors
      }
    }`;
    try {
      const response = await queryGraphQL(DELETE_TOOL, 'AiDeleteTool', { accountId: accountId, name: toolName });
      return response;
    } catch (error) {
      console.error('failed to delete tool-', error);
      return null;
    }
  },
  /**
   * Change who can use a custom agent (tenant admins only): the organisation,
   * selected accounts, or back to one account (visibility 'account' with
   * targetAccountId).
   */
  async updateAgentVisibility(id: string, visibility: string, accountIds: string[] = [], targetAccountId = '') {
    return updateOrgItemVisibility('ai_update_agent_visibility', id, visibility, accountIds, targetAccountId);
  },
  /** Switch an organisation agent on or off for one account only. */
  async setAgentAccountOverride(accountId: string, id: string, enabled: boolean) {
    return setOrgItemAccountOverride('ai_update_agent_account_override', accountId, id, enabled);
  },
  /** The per-account switches of an organisation agent (tenant admins). */
  async listAgentAccountOverrides(id: string) {
    return listOrgItemAccountOverrides('ai_list_agent_account_overrides', id);
  },
  /** Tool equivalent of updateAgentVisibility. */
  async updateToolVisibility(id: string, visibility: string, accountIds: string[] = [], targetAccountId = '') {
    return updateOrgItemVisibility('ai_update_tool_visibility', id, visibility, accountIds, targetAccountId);
  },
  /** Switch an organisation tool on or off for one account only. */
  async setToolAccountOverride(accountId: string, id: string, enabled: boolean) {
    return setOrgItemAccountOverride('ai_update_tool_account_override', accountId, id, enabled);
  },
  /** The per-account switches of an organisation tool (tenant admins). */
  async listToolAccountOverrides(id: string) {
    return listOrgItemAccountOverrides('ai_list_tool_account_overrides', id);
  },
  async createAgentExtension(data: CreateAgentExtensionRequest) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const CREATE_AGENT_EXTENSION = `
    mutation AiCreateAgentExtension {
      ai_create_agent_extension(request: __REQUEST__) {
        data
        err
      }
    }
    `;
    try {
      const response = await queryGraphQL(CREATE_AGENT_EXTENSION.replace('__REQUEST__', gqlStringify(data)), 'AiCreateAgentExtension', {});
      return response;
    } catch (error) {
      console.error('failed to create agent extension-', error);
      return null;
    }
  },
  async updateAgentExtension(data: UpdateAgentExtensionRequest) {
    if (data?.account_id === 'demo') {
      return {
        data: {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        },
      };
    }
    const UPDATE_AGENT_EXTENSION = `
    mutation AiUpdateAgentExtension {
      ai_update_agent_extension(request: __REQUEST__) {
        data
        err
      }
    }
    `;
    try {
      const response = await queryGraphQL(UPDATE_AGENT_EXTENSION.replace('__REQUEST__', gqlStringify(data)), 'AiUpdateAgentExtension', {});
      return response;
    } catch (error) {
      console.error('failed to update agent extension-', error);
      return null;
    }
  },
  async listAgentExtensions(accountId: string) {
    if (accountId == 'demo') {
      return {
        data: [],
      };
    }
    const LIST_AGENT_EXTENSIONS = `
    query ListAgentExtensions($where: LlmAgentsInstallationWhereRequest) {
      ai_list_agent_installations(where: $where) {
        rows {
          additional_instructions
          agent_id
          config
          created_at
          created_by
          id
          tools
          account_id
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_AGENT_EXTENSIONS, 'ListAgentExtensions', {
        where: { account_id: { _eq: accountId } },
      });
      const rows = response.data?.data?.ai_list_agent_installations?.rows || [];
      return {
        data: rows.map((r: any) => ({
          ...r,
          config: typeof r.config === 'string' ? JSON.parse(r.config) : r.config,
          tools: typeof r.tools === 'string' ? JSON.parse(r.tools) : r.tools,
        })),
        errors: response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list agent extensions-', error);
      return { data: [], errors: [error] };
    }
  },
  async llmConversationHistoryForInvestigation(data: ConversationHistoryForInvestigationRequest) {
    if (data.account_id === 'demo') return null;
    const GET_LLM_CONVERSATION_HISTORY = `
          query LlMConversationHistory($where: LlmConversationListWhereRequest, $limit: Int, $offset: Int) {
            ai_list_conversations(where: $where, order_by: [{column: "updated_at", order: desc}], limit: $limit, offset: $offset) {
              rows {
                id
                updated_at
                account_id
                status
                user_id
                session_id
                created_at
                source
                title
                user_display_name
                user_username
                total_count
              }
            }
          }
        `;

    const where: any = {};
    if (data.account_id) {
      if (Array.isArray(data.account_id) && data.account_id.length) {
        where.account_id = { _in: data.account_id };
      } else if (typeof data.account_id === 'string') {
        where.account_id = { _eq: data.account_id };
      }
    }
    if (data.latestLastRecordedAt) {
      where.updated_at = { _gt: data.latestLastRecordedAt };
    }
    if (data.startUpdatedAt || data.endUpdatedAt) {
      const andConditions: any[] = [];
      if (data.startUpdatedAt) andConditions.push({ updated_at: { _gte: data.startUpdatedAt } });
      if (data.endUpdatedAt) andConditions.push({ updated_at: { _lte: data.endUpdatedAt } });
      where._and = andConditions;
    }
    if (data.status) {
      where.status = { _eq: data.status };
    }
    if (data.user_id) {
      where.user_id = { _eq: data.user_id };
    }

    if (Array.isArray(data.source)) {
      where.source = { _in: data.source };
    } else if (data.source) {
      where.source = { _eq: data.source };
    }
    if (data.session_id) {
      where.session_id = { _eq: data.session_id };
    }
    where.title = { _neq: EVENT_DETAILS_RETRIEVAL_TITLE };
    if (data.title) {
      where._or = [{ message_search: { _ilike: `%${data.title}%` } }, { title: { _ilike: `%${data.title}%` } }];
    }
    if (data.extractEventIdsFromTitle) {
      where.extract_event_ids_from_title = { _eq: true };
    }
    if (data.event_status) {
      where.event_status = { _eq: data.event_status };
    }

    const response = await queryGraphQL(GET_LLM_CONVERSATION_HISTORY, 'LlMConversationHistory', {
      where,
      limit: data.limit,
      offset: data.offset,
    });

    // Transform v2 response to maintain backward compatibility
    const rows = response?.data?.data?.ai_list_conversations?.rows || [];
    const totalCount = rows.length > 0 ? rows[0].total_count : 0;
    if (response?.data?.data) {
      response.data.data.llm_conversations = rows.map((row: any) => ({
        id: row.id,
        updated_at: row.updated_at,
        account_id: row.account_id,
        status: row.status,
        user_id: row.user_id,
        session_id: row.session_id,
        created_at: row.created_at,
        source: row.source,
        title: row.title,
        user: { display_name: row.user_display_name, username: row.user_username },
      }));
      response.data.data.llm_conversations_aggregate = { aggregate: { count: totalCount } };
    }

    return response;
  },
  async llmConversationCount(data: { account_id: string; status?: string }) {
    if (data.account_id === 'demo') return 0;
    const GET_LLM_CONVERSATION_COUNT = `
      query LlmConversationCount($where: LlmConversationListWhereRequest) {
        ai_list_conversations(where: $where, limit: 1) {
          rows {
            total_count
          }
        }
      }
    `;

    const where: any = { account_id: { _eq: data.account_id } };
    if (data.status) {
      where.status = { _eq: data.status };
    }

    const response = await queryGraphQL(GET_LLM_CONVERSATION_COUNT, 'LlmConversationCount', { where });
    const rows = response?.data?.data?.ai_list_conversations?.rows || [];
    return rows.length > 0 ? rows[0].total_count : 0;
  },
  llmConversationComparsion: async function (data: ConversationComparisonRequest) {
    const LLM_CONVERSATION_GROUPINGS = `
    query LLMConversationGroupings($where: LlmConversationGroupingsWhereRequest) {
      ai_aggregate_conversations(where: $where) {
        rows {
          count
        }
      }
    }
    `;

    const currentWhere: any = {};
    const previousWhere: any = {};

    currentWhere._and = [{ created_at: { _gte: data.startDate } }, { created_at: { _lte: data.endDate } }];
    previousWhere._and = [{ created_at: { _gte: data.previousStartDate } }, { created_at: { _lte: data.previousEndDate } }];

    if (Array.isArray(data.source)) {
      currentWhere.source = { _in: data.source };
      previousWhere.source = { _in: data.source };
    } else if (data.source) {
      currentWhere.source = { _eq: data.source };
      previousWhere.source = { _eq: data.source };
    }
    currentWhere.title = { _neq: EVENT_DETAILS_RETRIEVAL_TITLE };
    previousWhere.title = { _neq: EVENT_DETAILS_RETRIEVAL_TITLE };

    if (data.extractEventIdsFromTitle) {
      currentWhere.extract_event_ids_from_title = { _eq: true };
      previousWhere.extract_event_ids_from_title = { _eq: true };
    }

    try {
      const [currentRes, previousRes] = await Promise.all([
        queryGraphQL(LLM_CONVERSATION_GROUPINGS, 'LLMConversationGroupings', { where: currentWhere }),
        queryGraphQL(LLM_CONVERSATION_GROUPINGS, 'LLMConversationGroupings', { where: previousWhere }),
      ]);

      const currentCount = currentRes?.data?.data?.ai_aggregate_conversations?.rows?.[0]?.count ?? 0;
      const previousCount = previousRes?.data?.data?.ai_aggregate_conversations?.rows?.[0]?.count ?? 0;

      return {
        data: {
          data: {
            current: { aggregate: { count: currentCount } },
            previous: { aggregate: { count: previousCount } },
          },
        },
      };
    } catch (err) {
      console.error('Error in LLMConversationComparison:', err);
      throw err;
    }
  },
  async listMemory(accountId: string, conversationId?: string, messageId?: string, memoryType?: string, query?: string, messageIds?: string[]) {
    if (accountId === 'demo') return null;
    const LIST_MEMORY = `
    query ListMemory($request: ListAIMemoryRequest!) {
      ai_list_memory(request: $request) {
        data {
          id
          account_id
          conversation_id
          message_id
          content
          memory_type
          created_at
        }
        errors {
          message
          code
        }
      }
    }
    `;
    try {
      const request: any = {
        account_id: accountId,
        limit: 100,
        offset: 0,
      };
      if (conversationId) {
        request.conversation_id = conversationId;
      }
      if (messageIds?.length) {
        request.message_ids = messageIds;
      } else if (messageId) {
        request.message_id = messageId;
      }
      if (memoryType) {
        request.memory_type = memoryType;
      }
      if (query) {
        request.query = query;
      }
      const response = await queryGraphQL(LIST_MEMORY, 'ListMemory', {
        request: request,
      });
      return {
        data: response.data?.data?.ai_list_memory?.data || [],
        errors: response.data?.data?.ai_list_memory?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list memory-', error);
      return { data: [], errors: [error] };
    }
  },
  async listReferences({
    accountId,
    messageId,
    messageIds,
    conversationId,
  }: {
    accountId: string;
    messageId?: string;
    messageIds?: string[];
    conversationId?: string;
  }) {
    if (accountId === 'demo') return null;
    const LIST_REFERENCES = `
    query AiListReferences($request: ListAIReferencesRequest!) {
      ai_list_references(request: $request) {
        data {
          id
          account_id
          conversation_id
          message_id
          agent_id
          reference_id
          type
          content
          metadata
          used
          used_by_agent
          created_at
        }
        errors {
          message
          code
        }
      }
    }
    `;
    try {
      const request: any = {
        account_id: accountId,
        limit: 100,
        offset: 0,
      };
      if (conversationId) {
        request.conversation_id = conversationId;
      }
      if (messageIds?.length) {
        request.message_ids = messageIds;
      } else if (messageId) {
        request.message_id = messageId;
      }
      const response = await queryGraphQL(LIST_REFERENCES, 'AiListReferences', {
        request: request,
      });
      return {
        data: response.data?.data?.ai_list_references?.data || [],
        errors: response.data?.data?.ai_list_references?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list references-', error);
      return { data: [], errors: [error] };
    }
  },
  // Per-conversation critique rows (llm_conversation_agent_critiques)
  async listConversationCritiques({ accountId, conversationId, messageId }: { accountId: string; conversationId?: string; messageId?: string }) {
    if (accountId === 'demo') return null;
    const CRITIQUES_LIST = `
    query CritiquesList($where: LlmConversationAgentCritiquesWhereRequest) {
      critiques_list(where: $where) {
        rows {
          id
          conversation_id
          message_id
          account_id
          agent_name
          critiqued_content
          input
          critique_type
          feedback
          decision
          created_at
        }
      }
    }
    `;
    try {
      const where: any = { account_id: { _eq: accountId } };
      if (conversationId) {
        where.conversation_id = { _eq: conversationId };
      }
      if (messageId) {
        where.message_id = { _eq: messageId };
      }
      const response = await queryGraphQL(CRITIQUES_LIST, 'CritiquesList', { where });
      return {
        data: response?.data?.data?.critiques_list?.rows || [],
        errors: response?.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list critiques-', error);
      return { data: [], errors: [error] };
    }
  },
  async deleteMemory(accountId: string, memoryId: string) {
    if (accountId === 'demo')
      return {
        data: null,
        errors: [{ message: 'Demo account does not have access.' }],
      };
    const DELETE_MEMORY = `
    mutation DeleteMemory($request: DeleteMemoryRequest!) {
      ai_delete_memory(request: $request) {
        data
        errors {
          message
        }
      }
    }
    `;
    try {
      const response = await queryGraphQL(DELETE_MEMORY, 'DeleteMemory', {
        request: {
          account_id: accountId,
          id: memoryId,
        },
      });
      return {
        data: response.data?.data?.ai_delete_memory?.data,
        errors: response.data?.data?.ai_delete_memory?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to delete memory-', error);
      return { data: null, errors: [error] };
    }
  },
  // Models of the tenant's organisation-wide LLM configs and its tenant default:
  // the existing-model fallbacks a config saved with no accounts may use.
  async listTenantModels() {
    const LIST_TENANT_MODELS = `
    query ListTenantModels {
      ai_list_tenant_models {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_TENANT_MODELS, 'ListTenantModels', {});
      return {
        data: response?.data?.data?.ai_list_tenant_models?.data,
        errors: response?.data?.data?.ai_list_tenant_models?.errors || response?.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list tenant models-', error);
      return { data: null, errors: [error] };
    }
  },
  async listModels(accountId: string) {
    // The demo account has no real backend to query — skip the network call,
    // but keep the same { data, errors } shape every other path returns.
    // A bare null here reads as "fetch failed" to callers (they check
    // `!res?.data`), which used to throw and spam the dev error overlay.
    if (accountId === 'demo') return { data: {}, errors: [] };
    const LIST_MODELS = `
    query ListModels($request: AIListModelsRequest!) {
      ai_list_models(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_MODELS, 'ListModels', {
        request: {
          account_id: accountId,
        },
      });
      return {
        data: response.data?.data?.ai_list_models?.data || {},
        errors: response.data?.data?.ai_list_models?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list models-', error);
      return { data: {}, errors: [error] };
    }
  },
  // Model pricing. Rows come back as built-in (shipped defaults, shared by
  // every tenant) plus this tenant's own overrides, distinguished by
  // is_built_in — the tenant is resolved server-side from the session, never
  // sent from here.
  async listModelPricing() {
    const LIST_MODEL_PRICING = `
    query ListModelPricing($request: AIListModelPricingRequest!) {
      ai_list_model_pricing(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      // No account: prices are tenant-scoped and the tenant comes from the
      // session server-side.
      const response = await queryGraphQL(LIST_MODEL_PRICING, 'ListModelPricing', { request: {} });
      return {
        data: response.data?.data?.ai_list_model_pricing?.data || {},
        errors: response.data?.data?.ai_list_model_pricing?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list model pricing-', error);
      return { data: {}, errors: [error] };
    }
  },
  // Eval-tested model catalog for one provider: the reviewed list built into
  // llm-server (not a live query of the provider), with Bedrock names expanded
  // for the config's region. decision=false selects the main-tier list.
  async listEvalTestedModels({ provider, region }: { provider: string; region?: string }) {
    const LIST_EVAL_TESTED_MODELS = `
    query ListEvalTestedModels($request: AIListEvalTestedModelsRequest!) {
      ai_list_eval_tested_models(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(LIST_EVAL_TESTED_MODELS, 'ListEvalTestedModels', {
        request: { provider, region: region || '', decision: false },
      });
      return {
        data: response.data?.data?.ai_list_eval_tested_models?.data || {},
        errors: response.data?.data?.ai_list_eval_tested_models?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to list eval-tested models-', error);
      return { data: {}, errors: [error] };
    }
  },
  // Writes this tenant's own rates. Restricted to tenant admins server-side;
  // the UI hides the controls for everyone else but does not rely on that.
  async upsertModelPricing(prices: Record<string, unknown>[]) {
    const UPSERT_MODEL_PRICING = `
    mutation UpsertModelPricing($request: AIUpsertModelPricingRequest!) {
      ai_upsert_model_pricing(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(UPSERT_MODEL_PRICING, 'UpsertModelPricing', { request: { prices } });
      return {
        data: response.data?.data?.ai_upsert_model_pricing?.data || {},
        errors: response.data?.data?.ai_upsert_model_pricing?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to save model pricing-', error);
      return { data: {}, errors: [error] };
    }
  },
  // Drops this tenant's override so the model bills at the built-in rate again.
  // The tenant is taken from the session server-side, never from these args.
  async deleteModelPricing(providerName: string, modelName: string) {
    const DELETE_MODEL_PRICING = `
    mutation DeleteModelPricing($request: AIDeleteModelPricingRequest!) {
      ai_delete_model_pricing(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(DELETE_MODEL_PRICING, 'DeleteModelPricing', {
        request: { provider_name: providerName, model_name: modelName },
      });
      return {
        data: response.data?.data?.ai_delete_model_pricing?.data || {},
        errors: response.data?.data?.ai_delete_model_pricing?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to delete model pricing-', error);
      return { data: {}, errors: [error] };
    }
  },
  async getModelConfig(accountId: string, conversationId?: string, signal?: AbortSignal) {
    if (accountId === 'demo') return null;
    const GET_MODEL_CONFIG = `
    query GetModelConfig($request: AIGetModelConfigRequest!) {
      ai_get_model_config(request: $request) {
        data
        errors
      }
    }
    `;
    try {
      const request: any = { account_id: accountId };
      if (conversationId) {
        request.conversation_id = conversationId;
      }
      const response = await queryGraphQL(
        GET_MODEL_CONFIG,
        'GetModelConfig',
        {
          request: request,
        },
        undefined,
        signal
      );
      return {
        data: response.data?.data?.ai_get_model_config?.data || {},
        errors: response.data?.data?.ai_get_model_config?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to get model config-', error);
      return { data: {}, errors: [error] };
    }
  },
  async getWorkspaceFile(data: GetWorkspaceFileRequest) {
    if (data.account_id === 'demo') return null;
    const GET_WORKSPACE_FILE = `
    query GetWorkspaceFile($request: AiGetWorspaceFile!) {
      ai_get_workspace_file(request: $request)
    }
    `;
    try {
      const response = await queryGraphQL(GET_WORKSPACE_FILE, 'GetWorkspaceFile', {
        request: {
          account_id: data.account_id,
          conversation_id: data.conversation_id,
          path: data.path,
          download: data.download,
        },
      });

      const responseData = response.data?.data?.ai_get_workspace_file !== undefined ? response.data.data.ai_get_workspace_file : null;

      return {
        data: responseData,
        errors: response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to get workspace file-', error);
      return { data: null, errors: [error] };
    }
  },
  async getRcaFormat(accountId: string) {
    if (accountId === 'demo') return null;
    const GET_RCA_FORMAT = `
    query GetRcaFormat($request: AIGetRcaFormatRequest!) {
      ai_get_rcaformat(request: $request) {
        data {
          is_default
          format
          default_format
        }
        errors
      }
    }
    `;
    const request = { account_id: accountId };
    try {
      const response = await queryGraphQL(GET_RCA_FORMAT, 'GetRcaFormat', { request });
      return {
        data: response.data?.data?.ai_get_rcaformat?.data || null,
        errors: response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to fetch RCA format-', error);
      return { data: null, errors: [error] };
    }
  },
  async updateRcaFormat(data: { account_id: string; format: string }) {
    if (data.account_id === 'demo')
      return {
        data: null,
        errors: [{ message: 'Demo account does not have access.' }],
      };
    const UPDATE_RCA_FORMAT = `
    mutation UpdateRcaFormat($request: AISaveRcaFormatRequest!) {
      ai_upsert_rcaformat(request: $request) {
        data {
          is_default
          format
        }
        errors
      }
    }
    `;
    try {
      const response = await queryGraphQL(UPDATE_RCA_FORMAT, 'UpdateRcaFormat', { request: data });
      return {
        data: response.data?.data?.ai_upsert_rcaformat?.data || null,
        errors: response.data?.data?.ai_upsert_rcaformat?.errors || response.data?.errors || [],
      };
    } catch (error) {
      console.error('failed to update RCA format-', error);
      return { data: null, errors: [error] };
    }
  },

  // ---------------------------------------------------------------------------
  // Watch tasks (#28294)
  // Lists / cancels background watches scoped to a single conversation. The
  // list is shown in the Watches tab inside LLMConversationWithTabs; cancel is
  // a direct Hasura UPDATE since the v1 watch path is idempotent and has no
  // server-side side effects beyond the row state change.
  // ---------------------------------------------------------------------------
  // Watch reads + cancel both go through Hasura actions (not raw table
  // queries) so the same calls work under RPC_BYPASS_HASURA=true — the
  // bypass router can route registered actions to llm-server but has no
  // path for arbitrary table queries. The previous raw `llm_watch_tasks`
  // and `update_llm_watch_tasks` queries are obsolete; server-side
  // tenant scoping is now enforced in llm-server's HTTP handlers
  // (api/watches.go) rather than Hasura row permissions.
  async listWatchesByConversation({ conversationId }: { conversationId: string }) {
    if (watchFeatureDisabled) return [];
    const LIST_WATCHES_BY_CONVERSATION = `
      query AILlmWatchList($conversationId: String!) {
        ai_list_watches_by_conversation(request: { conversation_id: $conversationId }) {
          data {
            watches {
              id
              status
              source_kind
              watch_target
              predicate_kind
              predicate_expr
              predicate_negate
              poll_interval_sec
              max_duration_sec
              poll_count
              failure_count
              next_poll_at
              last_poll_at
              last_poll_result
              final_result
              error
              expires_at
              created_at
              updated_at
              origin
            }
          }
          err
        }
      }
    `;
    try {
      const response = await queryGraphQL(LIST_WATCHES_BY_CONVERSATION, 'AILlmWatchList', { conversationId });
      const errs: { extensions?: { upstream?: { status?: number } } }[] = response?.data?.errors ?? [];
      if (errs.some((e) => e?.extensions?.upstream?.status === 404)) {
        // Latch client-side only: the module var is shared per-process on the server.
        if (typeof window !== 'undefined') watchFeatureDisabled = true;
        return [];
      }
      return response?.data?.data?.ai_list_watches_by_conversation?.data?.watches || [];
    } catch {
      return [];
    }
  },

  async cancelWatch({ watchId }: { watchId: string }) {
    // The non-terminal-only guard (PENDING/ACTIVE → CANCELLED) used to
    // live in the Hasura update permission. It now lives in
    // watch.Manager.Cancel's SQL, and the HTTP handler reads the row
    // back to compute affected_rows. The UI keeps the same
    // affected_rows + returning shape so the WatchesTab component's
    // success/already-terminal branching does not have to change.
    const CANCEL_WATCH = `
      mutation AILlmWatchCancel($watchId: String!) {
        ai_cancel_watch(request: { watch_id: $watchId }) {
          data {
            affected_rows
            watch_id
            status
          }
          err
        }
      }
    `;
    const response = await queryGraphQL(CANCEL_WATCH, 'AILlmWatchCancel', { watchId });
    const data = response?.data?.data?.ai_cancel_watch?.data;
    if (!data) {
      return { affected_rows: 0, returning: [] };
    }
    return {
      affected_rows: data.affected_rows ?? 0,
      // Synthesise the old `returning` array shape from the new
      // {watch_id, status} pair so the WatchesTab component does not
      // need to switch on response shape.
      returning: data.watch_id ? [{ id: data.watch_id, status: data.status }] : [],
    };
  },

  async deleteQueuedMessage(data: DeleteQueuedMessageRequest) {
    const DELETE_QUEUED_MESSAGE = `
      mutation AiDeleteQueuedMessage($request: AiDeleteQueuedMessageRequest!) {
        ai_delete_conversation_queued_message(request: $request) {
          data
          errors
        }
      }
    `;
    const response = await queryGraphQL(DELETE_QUEUED_MESSAGE, 'AiDeleteQueuedMessage', {
      request: {
        account_id: data.accountId,
        conversation_id: data.conversationId,
        message_id: data.messageId,
      },
    });
    const result = response?.data?.data?.ai_delete_conversation_queued_message;
    const errors = response?.data?.errors?.length ? response.data.errors : result?.errors;
    if ((Array.isArray(errors) && errors.length > 0) || !result?.data) {
      throw Object.assign(new Error(errors?.[0]?.message || 'Queued message operation failed. Refresh and try again.'), {
        upstreamStatus: response?.data?.errors?.[0]?.extensions?.upstream?.status,
      });
    }
    return response;
  },

  async updateQueuedMessage(data: UpdateQueuedMessageRequest) {
    const UPDATE_QUEUED_MESSAGE = `
      mutation AiUpdateQueuedMessage($request: AiUpdateQueuedMessageRequest!) {
        ai_update_conversation_queued_message(request: $request) {
          data
          errors
        }
      }
    `;
    try {
      const response = await queryGraphQL(UPDATE_QUEUED_MESSAGE, 'AiUpdateQueuedMessage', {
        request: {
          account_id: data.accountId,
          conversation_id: data.conversationId,
          message_id: data.messageId,
          message: data.message,
        },
      });
      const result = response?.data?.data?.ai_update_conversation_queued_message;
      const errors = response?.data?.errors?.length ? response.data.errors : result?.errors;
      if ((Array.isArray(errors) && errors.length > 0) || !result?.data) {
        throw Object.assign(new Error(errors?.[0]?.message || 'Queued message operation failed. Refresh and try again.'), {
          upstreamStatus: response?.data?.errors?.[0]?.extensions?.upstream?.status,
        });
      }
      return response;
    } catch (error) {
      console.error('failed to update queued message', error);
      throw error;
    }
  },

  async forceExecuteQueuedMessage(data: ForceExecuteQueuedMessageRequest) {
    const FORCE_EXECUTE_QUEUED_MESSAGE = `
      mutation AiForceExecuteQueuedMessage($request: AiForceExecuteQueuedMessageRequest!) {
        ai_execute_queued_message(request: $request) {
          data
          errors
        }
      }
    `;
    try {
      const response = await queryGraphQL(FORCE_EXECUTE_QUEUED_MESSAGE, 'AiForceExecuteQueuedMessage', {
        request: {
          account_id: data.accountId,
          conversation_id: data.conversationId,
          message_id: data.messageId,
        },
      });
      const result = response?.data?.data?.ai_execute_queued_message;
      const errors = response?.data?.errors?.length ? response.data.errors : result?.errors;
      if ((Array.isArray(errors) && errors.length > 0) || !result?.data) {
        throw new Error(errors?.[0]?.message || 'Queued message operation failed. Refresh and try again.');
      }
      return response;
    } catch (error) {
      console.error('failed to force execute queued message', error);
      throw error;
    }
  },
};

export default api;
