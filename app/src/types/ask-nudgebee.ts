// Shared TypeScript interfaces for the ask-nudgebee API module

export interface ModelConfig {
  llm_provider: string;
  llm_model_name: string;
  // Pins the request to one configured slot (endpoint / api-key / api-version /
  // region), so every call in the request tree lands on the same place instead of
  // resolving per-tier. Format: {layer}:{scope}[:{name}] — e.g. 'env:tier:summary'
  // or 'db:<integration-uuid>'. Supplied by ai_list_models as llm_config_source;
  // clients should echo the value back rather than composing it.
  llm_config_source?: string;
  // Scopes the turn to an event, so an automation the model triggers gets
  // tagged back to it and shows up in that event's automation history.
  event_id?: string;
}

export interface ConversationAttachment {
  id: string;
  mime_type: string;
  size_bytes: number;
  description: string;
  created_at: string;
  data: string;
}

// V3 flat payload shapes returned by ai_get_conversation_v3

export interface ConversationV3Shell {
  id: string;
  session_id: string;
  account_id: string;
  tenant_id: string;
  user_id: string;
  user_display_name: string | null;
  created_at: string;
  updated_at: string;
  source: string;
  context: string | null;
  status: string;
  title: string | null;
}

export interface ConversationV3Message {
  id: string;
  user_id: string;
  user_display_name: string | null;
  created_at: string;
  updated_at: string;
  message: string;
  message_type: string;
  response: string | null;
  role: string;
  status: string;
  parent_agent_id: string | null;
  message_config: string | null;
  ack_message: string | null;
  // Raw JSON string from the per-message `metadata` jsonb slot — namespace-keyed
  // by subsystem (`egressfilter`, `confidence`, …). Consumers parse it and
  // dispatch on the top-level keys they understand; null when the row has none.
  metadata: string | null;
  attachments: ConversationAttachment[];
}

export interface ConversationV3Agent {
  id: string;
  message_id: string;
  agent_name: string;
  response: string | null;
  response_summary: string | null;
  query: string | null;
  thought: string | null;
  parent_agent_id: string | null;
  status: string;
  references: string | null;
  /** Structured plan JSON, only on the synthetic `notebook` agent (#41443). */
  plan_state: string | null;
  created_at: string;
  updated_at: string;
}

export interface ConversationV3ToolCall {
  id: string;
  agent_id: string;
  tool_name: string;
  parameters: string | null;
  response: string | null;
  thought: string | null;
  tool_type: string;
  child_agent_id: string | null;
  references: string | null;
  tool_id: string | null;
  status: string;
  metadata: string | null;
  created_at: string;
  updated_at: string;
}

// Request interfaces

export interface GenerateQueryRequest {
  account_id: string;
  query: string;
  // Optional log-provider override (e.g. "loki") for ai_generate_log_query — the
  // user's "Log Provider:" dropdown selection, when it differs from the
  // account's default. Ignored by the other AI query-generation actions.
  log_provider?: string;
  // Optional Elasticsearch index for ai_generate_log_query and
  // ai_generate_metrics_query — the user's "Select an Index" dropdown
  // selection on the logs and metrics tabs. ES field sets are per-index, so this
  // both scopes the fields the generator is shown and pins the index the
  // generated query resolves against. Ignored by backends with no index concept.
  index?: string;
  // Optional row limit for ai_generate_log_query — the logs tab's "Limit"
  // dropdown. Caps the limit written into the generated query (a smaller count
  // stated in the question is kept), so the bar shows a limit the run applies.
  limit?: number;
}

export interface InvestigateRequest {
  queue_only?: boolean;
  account_id: string;
  query: string;
  session_id?: string;
  conversation_id?: string;
  agent_id?: string;
  message_id?: string;
  config?: ModelConfig;
  source?: string;
  images?: string[];
  // A pick of one of an alert's fix options (remediation loop): the server checks it and writes the message.
  remediation_pick?: RemediationPick;
}

// RemediationPick is a structured pick of a fix option: the event whose fixes were shown, their plan_version, the
// option (from 1) and how it is carried out (run: the assistant runs it after an approval; pr: a pull request).
export interface RemediationPick {
  event_id: string;
  plan_version: string;
  option: number;
  kind: 'run' | 'pr';
}

export interface FollowupRequest {
  account_id: string;
  // Required when answering; omitted (or ignored) when resolving via `resolution` instead.
  query?: string;
  conversation_id: string;
  agent_id: string;
  message_id: string;
  // Resolves the pending follow-up without answering it. Only 'dismiss' is supported —
  // soft-skips the question and ends the conversation with a structured marker. A hard
  // terminate already exists as a separate action (see useLLMInvestigationControl's stop).
  resolution?: 'dismiss';
  // Optional user-supplied note recorded with a 'dismiss' resolution, or (remediation loop) with an answer to an
  // approval of a change on an alert. Ignored otherwise.
  reason?: string;
}

export type ConversationActiveFilter = 'All' | 'Mine' | 'Saved' | 'Waiting';

export interface ConversationHistoryRequest {
  // One account (`_eq`) or several (`_in`), e.g. the Ask page's all-accounts chat list.
  account_id: string | string[];
  skipTotalCount?: boolean;
  latestLastRecordedAt?: string;
  source?: string | string[];
  activeFilter?: ConversationActiveFilter;
  status?: string;
  user_username?: string;
  user_username_neq?: string;
  source_not_in?: string[];
  searchText?: string;
  limit?: number;
  offset?: number;
}

export interface ConversationHistoryForInvestigationRequest {
  account_id: string | string[];
  latestLastRecordedAt?: string;
  startUpdatedAt?: string;
  endUpdatedAt?: string;
  status?: string;
  user_id?: string;
  source?: string | string[];
  session_id?: string;
  title?: string;
  extractEventIdsFromTitle?: boolean;
  event_status?: string;
  limit?: number;
  offset?: number;
}

export interface ConversationComparisonRequest {
  startDate: string;
  endDate: string;
  previousStartDate: string;
  previousEndDate: string;
  source?: string | string[];
  extractEventIdsFromTitle?: boolean;
}

// Request for the caller's own feedback, scoped server-side to the
// authenticated user — see getOwnFeedbackForSessionId.
export interface OwnFeedbackForSessionRequest {
  cloud_account_id: string;
  session_id: string | string[];
}

export interface AiFeedbackCreateRequest {
  session_id?: string;
  conversation_id?: string;
  module?: string;
  question?: string;
  llm_response?: string;
  user_corrected_response?: string;
  useful?: boolean;
  additional_notes?: string;
  cloud_account_id?: string;
}

export interface ListAiFeedbackRequest {
  module?: string;
  useful?: boolean;
  question?: string;
  user_id?: string;
  cloud_account_id?: string;
  start_time?: string | number;
  end_time?: string | number;
}

export interface SaveConversationRequest {
  conversation_id: string;
  account_id?: string;
}

export interface DeleteConversationRequest {
  conversation_id: string;
  account_id?: string;
}

export interface DeleteSavedConversationRequest {
  conversation_id: string;
  account_id?: string;
}

export interface ListAgentsRequest {
  accountId: string | number;
  /** Also return organisation agents this account switched off (management lists only). */
  includeSwitchedOff?: boolean;
  /** Also return agents only the platform runs, such as event_triage (the per-agent model setting only). */
  includeInternal?: boolean;
}

export interface ListToolsRequest {
  accountId: string | number;
  /** Only entries of this type; omitted returns tools and agents. */
  nbToolType?: 'tool' | 'agent';
  /** Also return organisation tools this account switched off (management lists only). */
  includeSwitchedOff?: boolean;
}

// Agent/tool definitions are open-ended objects; only account_id is required.
// Remaining fields are passed through to the backend verbatim via gqlStringify.

export interface AgentDefinition {
  account_id: string;
  [key: string]: unknown;
}

export interface ToolDefinition {
  account_id: string;
  [key: string]: unknown;
}

export interface ConversationSuggestionsRequest {
  account_id: string;
  [key: string]: unknown;
}

export interface CreateRagDataRequest {
  account_id: string;
  [key: string]: unknown;
}

export interface CreateAgentExtensionRequest {
  account_id: string;
  agent_id?: string;
  additional_instructions?: string;
  config?: Record<string, unknown>;
  tools?: string[];
  [key: string]: unknown;
}

export interface UpdateAgentExtensionRequest {
  account_id: string;
  agent_id?: string;
  additional_instructions?: string;
  config?: Record<string, unknown>;
  tools?: string[];
  [key: string]: unknown;
}

export interface GetWorkspaceFileRequest {
  account_id: string;
  conversation_id?: string;
  path?: string;
  download?: boolean;
}

export interface StopInvestigateRequest {
  accountId: string;
  conversationId: string;
}

export interface DeleteQueuedMessageRequest {
  accountId: string;
  conversationId: string;
  messageId: string;
}

export interface UpdateQueuedMessageRequest {
  accountId: string;
  conversationId: string;
  messageId: string;
  message: string;
}

export interface ForceExecuteQueuedMessageRequest {
  accountId: string;
  conversationId: string;
  messageId: string;
}
