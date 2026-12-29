package conversation

import "time"

// GetConversationDeltaRequest carries the inputs for ai_get_conversation_v3.
//
// One of ConversationId / SessionId must be set. Since is the cursor for delta
// fetches; nil/zero value means "return everything for this conversation"
// (initial load).
type GetConversationDeltaRequest struct {
	AccountId      string     `json:"account_id"`
	ConversationId string     `json:"conversation_id,omitempty"`
	SessionId      string     `json:"session_id,omitempty"`
	Since          *time.Time `json:"since,omitempty"`
	// ToolCallIds, when set, returns the whole runs (generation messages with
	// their agents and tool calls) that contain these tool calls, whichever
	// conversation they are in now and whether or not they are in the first-load
	// window. The conversation is resolved from the tool calls, so
	// ConversationId/SessionId may be empty; account and tenant checks still apply.
	// One read covers one conversation: when the ids span several, only the
	// runs in the first (by conversation id) are returned. The UI sends one id.
	ToolCallIds []string `json:"tool_call_ids,omitempty"`
	// Before, when set, reads one older page instead of the newest runs: the
	// newest initialLoadMessageLimit runs created before it, with their agents and
	// tool calls. Send the OlderRunsBefore of the previous load. Not combined with
	// Since or ToolCallIds.
	Before *time.Time `json:"before,omitempty"`
}

// GetConversationDeltaResponse is the flat-array response shape. Frontend
// merges arrays into local state keyed by id and rebuilds the message → agent
// → tool_call tree client-side.
type GetConversationDeltaResponse struct {
	Conversation *ConversationShell `json:"conversation"`
	Messages     []Message          `json:"messages"`
	Agents       []Agent            `json:"agents"`
	ToolCalls    []ToolCall         `json:"tool_calls"`
	// Cursor is max(updated_at) across all rows in this response. Frontend
	// stores it and sends it back as `since` on the next poll. An older page
	// (Before) covers only its own rows, so its Cursor is not a poll cursor.
	Cursor time.Time `json:"cursor"`
	// OlderRunsOmitted is true when the first load or an older page left out
	// older runs (see initialLoadMessageLimit).
	OlderRunsOmitted bool `json:"older_runs_omitted"`
	// OlderRunsBefore, set with OlderRunsOmitted, is the created_at of the
	// oldest run returned; send it as Before to read the next older page.
	OlderRunsBefore *time.Time `json:"older_runs_before,omitempty"`
}

type ConversationShell struct {
	Id              string    `json:"id" db:"id"`
	SessionId       string    `json:"session_id" db:"session_id"`
	AccountId       string    `json:"account_id" db:"account_id"`
	TenantId        string    `json:"tenant_id" db:"tenant_id"`
	UserId          *string   `json:"user_id" db:"user_id"`
	UserDisplayName *string   `json:"user_display_name" db:"user_display_name"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
	Source          *string   `json:"source" db:"source"`
	Context         *string   `json:"context" db:"context"`
	Status          *string   `json:"status" db:"status"`
	Title           *string   `json:"title" db:"title"`
}

type Message struct {
	Id              string    `json:"id" db:"id"`
	UserId          *string   `json:"user_id" db:"user_id"`
	UserDisplayName *string   `json:"user_display_name" db:"user_display_name"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
	Message         string    `json:"message" db:"message"`
	MessageType     *string   `json:"message_type" db:"message_type"`
	Response        *string   `json:"response" db:"response"`
	Role            *string   `json:"role" db:"role"`
	Status          *string   `json:"status" db:"status"`
	ParentAgentId   *string   `json:"parent_agent_id" db:"parent_agent_id"`
	MessageConfig   *string   `json:"message_config" db:"message_config"`
	AckMessage      *string   `json:"ack_message" db:"ack_message"`

	// Metadata is the per-message jsonb attachment slot — generic, namespace-
	// keyed (e.g. `{"egressfilter": [...]}` for the outbound credential gate,
	// `{"pii_tokenization": ...}` for the PII track once it ships). Always
	// passed through verbatim as a raw JSON string so the frontend can
	// dispatch on whichever top-level keys it understands; nil when the row
	// has no metadata. See migration V761 + llm-server docs/llm-egress-filter.md.
	Metadata *string `json:"metadata" db:"metadata"`

	// Seconds this turn was parked on a followup waiting for a human answer —
	// already inside [CreatedAt, UpdatedAt]. 0 when nobody was asked. See
	// messagesQuery for how it's computed.
	FollowupWaitSeconds float64 `json:"followup_wait_seconds" db:"followup_wait_seconds"`

	// AttachmentsRaw is the json_agg blob scanned from the messagesQuery
	// subquery (never NULL — COALESCE'd to '[]'). It is unmarshalled into
	// Attachments in fetchMessages and excluded from the API response.
	AttachmentsRaw []byte `json:"-" db:"attachments"`
	// Attachments are the message's image attachments (base64 inline). Data
	// is nil/empty for attachments whose bytes were dropped by retention
	// purge — the client renders an "expired" placeholder in that case.
	Attachments []MessageAttachment `json:"attachments" db:"-"`
}

// MessageAttachment mirrors the json_build_object shape produced by the
// attachments subquery in messagesQuery.
type MessageAttachment struct {
	Id          string    `json:"id"`
	MimeType    string    `json:"mime_type"`
	SizeBytes   int64     `json:"size_bytes"`
	Description *string   `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Data        *string   `json:"data"` // base64; nil once retention-purged
}

type Agent struct {
	Id              string    `json:"id" db:"id"`
	MessageId       string    `json:"message_id" db:"message_id"`
	AgentName       *string   `json:"agent_name" db:"agent_name"`
	Response        *string   `json:"response" db:"response"`
	ResponseSummary *string   `json:"response_summary" db:"response_summary"`
	Query           *string   `json:"query" db:"query"`
	Thought         *string   `json:"thought" db:"thought"`
	ParentAgentId   *string   `json:"parent_agent_id" db:"parent_agent_id"`
	Status          *string   `json:"status" db:"status"`
	References      *string   `json:"references" db:"references"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`
	// PlanState is the structured plan JSON of the synthetic "notebook" row
	// (update_notebook_v2, #41443); nil for every other agent, whose state
	// column holds internal planner state that never leaves the server.
	PlanState *string `json:"plan_state" db:"plan_state"`
}

type ToolCall struct {
	Id           string    `json:"id" db:"id"`
	AgentId      string    `json:"agent_id" db:"agent_id"`
	ToolName     string    `json:"tool_name" db:"tool_name"`
	Parameters   *string   `json:"parameters" db:"parameters"`
	Response     *string   `json:"response" db:"response"`
	Thought      *string   `json:"thought" db:"thought"`
	ToolType     *string   `json:"tool_type" db:"tool_type"`
	ChildAgentId *string   `json:"child_agent_id" db:"child_agent_id"`
	References   *string   `json:"references" db:"references"`
	ToolId       *string   `json:"tool_id" db:"tool_id"`
	Status       *string   `json:"status" db:"status"`
	Metadata     *string   `json:"metadata" db:"metadata"`
	CreatedAt    time.Time `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time `json:"updated_at" db:"updated_at"`
}
