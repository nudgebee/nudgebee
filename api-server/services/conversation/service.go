package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/query"
	"nudgebee/services/security"
)

// epoch is the cursor value used when the caller didn't provide `since` —
// causes the delta queries to return everything for the conversation.
var epoch = time.Unix(0, 0).UTC()

// initialLoadMessageLimit bounds the first load (no `since`) to the newest
// generation messages and their agents/tool_calls. An alert's conversation
// takes a new run on every firing, and loading all of them at once produced a
// 165 MB response that OOM-killed the app pod. Older runs stay in the DB and are
// read the same number at a time (`before`); delta polls (with `since`) are not
// windowed.
const initialLoadMessageLimit = 50

// GetConversationDelta returns a conversation shell plus messages/agents/tool_calls
// updated strictly after `req.Since`. When `req.Since` is nil it acts as a full
// fetch (cursor = epoch), suitable for initial page load.
//
// The shell query resolves the conversation_id and serves as the access guard
// (filtering by account_id). The 3 delta queries then run in parallel against
// independent pooled connections — each is bounded by conversation_id and
// `updated_at > $cursor`, so all 3 return small result sets.
//
// We deliberately do NOT wrap these in a REPEATABLE READ transaction. The
// snapshot-consistency hazard (a tool_call referencing an agent the client
// hasn't seen yet) is masked by the client's idempotent merge-by-id: if a row
// arrives without its parent in the same response, the parent shows up on the
// next poll and the merge resolves itself. The parallel-query latency win is
// worth it on high-latency DB connections — 6 sequential round-trips collapse
// into 2 RT waves (shell, then parallel deltas).
func GetConversationDelta(rc *security.RequestContext, req GetConversationDeltaRequest) (*GetConversationDeltaResponse, error) {
	if req.AccountId == "" {
		return nil, errors.New("account_id is required")
	}
	if req.ConversationId == "" && req.SessionId == "" && len(req.ToolCallIds) == 0 {
		return nil, errors.New("one of conversation_id, session_id or tool_call_ids is required")
	}
	if req.Before != nil && (req.Since != nil || len(req.ToolCallIds) > 0) {
		return nil, errors.New("before cannot be combined with since or tool_call_ids")
	}
	tenantId := rc.GetSecurityContext().GetTenantId()
	// Fail-fast: every query below filters by tenant_id, so an empty value
	// would silently drop the tenant predicate and let any matching account_id
	// through. Block before we touch the DB.
	if tenantId == "" {
		return nil, errors.New("unauthorized: tenant_id missing from request context")
	}
	// Read is authorized by a built-in account role OR an ai_conversations:Read
	// (or Write) custom grant — the latter lets a pure custom-role user view a
	// conversation tenant-wide, matching the query-engine PermissionModule skip
	// on the llm_conversation_* tables.
	if !rc.GetSecurityContext().CanReadAccountData(req.AccountId, "ai_conversations") {
		return nil, errors.New("unauthorized")
	}

	since := epoch
	if req.Since != nil {
		since = *req.Since
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	ctx := rc.GetContext()

	// Runs by tool call: resolve the conversation and run ids from the tool
	// calls, then read that conversation by id so the shell query below applies
	// the same tenant, account and visibility checks.
	var runIds []string
	if len(req.ToolCallIds) > 0 {
		conversationId, ids, err := fetchRunsOfToolCalls(ctx, dbms.Db, req.ToolCallIds)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch runs of tool calls: %w", err)
		}
		if conversationId == "" {
			return emptyDelta(since), nil
		}
		req.ConversationId, req.SessionId, runIds = conversationId, "", ids
		since = epoch
	}

	// 1. Resolve the shell first (gives us conversation_id and acts as the
	//    tenant+account access guard).
	var vis *shellVisibility
	if sc := rc.GetSecurityContext(); config.Config.FeatureConversationTargetVisibilityEnabled && !sc.IsTenantWideReader("ai_conversations") {
		vis = &shellVisibility{accountIds: sc.ReadableAccountIds("ai_conversations"), userId: sc.GetUserId()}
	}
	shell, err := fetchShell(ctx, dbms.Db, tenantId, req, vis)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch shell: %w", err)
	}
	if shell == nil {
		// No conversation matched the (tenant, account, conversation_id|session_id)
		// tuple — it was never persisted yet (e.g. an event-analysis shell INSERT
		// that's still queued in the worker), or it belongs to another account.
		// Return empty (not nil) slices: nil slices marshal to JSON `null`, which
		// violates the action's non-null list output type ("expecting not null
		// value for field tool_calls"); `[]` reads as "0 rows so far", which is
		// also the correct answer during the create-then-poll window — so the UI
		// poller doesn't flash a transient FAILED state.
		return emptyDelta(since), nil
	}

	// First load or older page only: start the window at the oldest of the
	// newest initialLoadMessageLimit generation messages, counting only those
	// created before `before` on a page (epoch = no window).
	from := epoch
	var before *time.Time
	if req.Before != nil {
		// created_at is a timestamp without time zone holding UTC, and Postgres
		// drops a parameter's offset when it reads one; send the UTC wall clock.
		b := req.Before.UTC()
		before = &b
	}
	if req.Since == nil && runIds == nil {
		from, err = fetchWindowStart(ctx, dbms.Db, shell.Id, initialLoadMessageLimit, before)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch window start: %w", err)
		}
	}

	// 2. Run the 3 delta queries in parallel. Every query joins the root
	//    llm_conversations table and filters by tenant_id — defense-in-depth
	//    against a leak if upstream auth changes break the HasAccountAccess
	//    guard. errgroup cancels the others on the first error so we don't
	//    waste round-trips when one fails.
	g, gctx := errgroup.WithContext(ctx)
	var (
		messages  []Message
		agents    []Agent
		toolCalls []ToolCall
	)
	g.Go(func() error {
		m, err := fetchMessages(gctx, dbms.Db, tenantId, shell.Id, since, from, before, runIds)
		if err != nil {
			return fmt.Errorf("failed to fetch messages: %w", err)
		}
		messages = m
		return nil
	})
	g.Go(func() error {
		a, err := fetchAgents(gctx, dbms.Db, tenantId, shell.Id, since, from, before, runIds)
		if err != nil {
			return fmt.Errorf("failed to fetch agents: %w", err)
		}
		agents = a
		return nil
	})
	g.Go(func() error {
		t, err := fetchToolCalls(gctx, dbms.Db, tenantId, shell.Id, since, from, before, runIds)
		if err != nil {
			return fmt.Errorf("failed to fetch tool calls: %w", err)
		}
		toolCalls = t
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}

	resp := &GetConversationDeltaResponse{
		Conversation: shell,
		Messages:     messages,
		Agents:       agents,
		ToolCalls:    toolCalls,
		Cursor:       computeCursor(since, shell.UpdatedAt, messages, agents, toolCalls),
		// A runs-by-tool-call read is not a window of the conversation.
		OlderRunsOmitted: !from.Equal(epoch),
	}
	if resp.OlderRunsOmitted {
		resp.OlderRunsBefore = &from
	}
	return resp, nil
}

// emptyDelta is the response for a conversation that does not exist (yet) or
// is not the caller's. Empty (not nil) slices: nil marshals to JSON `null`,
// which violates the action's non-null list output type; `[]` reads as "0
// rows so far", so the UI poller doesn't flash a transient FAILED state.
func emptyDelta(since time.Time) *GetConversationDeltaResponse {
	return &GetConversationDeltaResponse{
		Messages:  []Message{},
		Agents:    []Agent{},
		ToolCalls: []ToolCall{},
		Cursor:    since,
	}
}

// runsOfToolCallsQuery returns the conversation and generation message (run)
// of each tool call. It has no tenant filter: the caller reads the resolved
// conversation through the tenant- and account-checked shell query.
const runsOfToolCallsQuery = `
SELECT DISTINCT m.conversation_id::text AS conversation_id, m.id::text AS message_id
FROM llm_conversation_tool_calls t
JOIN llm_conversation_agent a ON a.id = t.agent_id
JOIN llm_conversation_messages m ON m.id = a.message_id
WHERE t.id = ANY($1::uuid[])
ORDER BY m.conversation_id::text, m.id::text
`

// maxToolCallIds bounds a runs-by-tool-call read.
const maxToolCallIds = 20

// fetchRunsOfToolCalls returns the conversation of the first tool call found
// and the runs in it that contain any of the tool calls; "" when none is
// found. Ids that are not UUIDs are ignored.
func fetchRunsOfToolCalls(ctx context.Context, db *sqlx.DB, toolCallIds []string) (string, []string, error) {
	ids := make([]string, 0, len(toolCallIds))
	for _, id := range toolCallIds {
		if _, err := uuid.Parse(id); err == nil && len(ids) < maxToolCallIds {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", nil, nil
	}
	var rows []struct {
		ConversationId string `db:"conversation_id"`
		MessageId      string `db:"message_id"`
	}
	if err := db.SelectContext(ctx, &rows, runsOfToolCallsQuery, pq.Array(ids)); err != nil {
		return "", nil, err
	}
	if len(rows) == 0 {
		return "", nil, nil
	}
	conversationId := rows[0].ConversationId
	runs := []string{}
	for _, r := range rows {
		if r.ConversationId == conversationId {
			runs = append(runs, r.MessageId)
		}
	}
	return conversationId, runs, nil
}

const shellQuery = `
SELECT
    c.id::text                AS id,
    c.session_id              AS session_id,
    c.account_id::text        AS account_id,
    c.tenant_id::text         AS tenant_id,
    c.user_id::text           AS user_id,
    u.display_name            AS user_display_name,
    c.created_at              AS created_at,
    c.updated_at              AS updated_at,
    c.source                  AS source,
    c.context                 AS context,
    c.status                  AS status,
    c.title                   AS title
FROM llm_conversations c
LEFT JOIN users u ON u.id = c.user_id
WHERE c.tenant_id = $1::uuid
  AND c.account_id = $2
  AND ($3::uuid IS NULL OR c.id = $3::uuid)
  AND ($4::text IS NULL OR c.session_id = $4::text)
` + shellQueryTail

const shellQueryTail = `ORDER BY c.updated_at DESC
LIMIT 1
`

// shellVisibility restricts the shell to conversations the caller may see when
// they are not a tenant-wide reader: their own, or ones that touched no
// account or integration outside their readable accounts.
type shellVisibility struct {
	accountIds []string
	userId     string
}

// shellQueryVisible is shellQuery plus the shellVisibility predicate: $5 is
// the caller's readable account ids, $6 their user id (empty when unknown).
var shellQueryVisible = strings.TrimSuffix(shellQuery, shellQueryTail) +
	"  AND (($6::text <> '' AND c.user_id::text = $6::text) OR NOT " +
	query.ConversationUnreadableTargetSQL("c.id", func(col string) string {
		return col + "::text = ANY($5::text[])"
	}) + ")\n" + shellQueryTail

func fetchShell(ctx context.Context, db *sqlx.DB, tenantId string, req GetConversationDeltaRequest, vis *shellVisibility) (*ConversationShell, error) {
	var convId, sessionId interface{}
	if req.ConversationId != "" {
		convId = req.ConversationId
	}
	if req.SessionId != "" {
		sessionId = req.SessionId
	}

	var shell ConversationShell
	var err error
	if vis != nil {
		// A nil slice binds as NULL, and ANY(NULL) matches nothing, which would
		// hide no target at all; an empty array keeps every target unreadable.
		accountIds := vis.accountIds
		if accountIds == nil {
			accountIds = []string{}
		}
		err = db.GetContext(ctx, &shell, shellQueryVisible, tenantId, req.AccountId, convId, sessionId, pq.Array(accountIds), vis.userId)
	} else {
		err = db.GetContext(ctx, &shell, shellQuery, tenantId, req.AccountId, convId, sessionId)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &shell, nil
}

// Each delta query joins the root llm_conversations table and filters by
// tenant_id — even though shell.Id has already been vetted by the shell query,
// the explicit filter in SQL is the defense-in-depth review feedback asked for.
// llm_conversations is keyed by primary-key on id, so the extra join is one
// row lookup per query — negligible.
//
// followup_wait CTE: per-turn wait, merged as intervals not summed — parallel sub-agents can
// post overlapping followups (#28141). A CTE avoids an O(n²) correlated subquery; the cast is
// CASE-guarded since message_context is empty text, not NULL, on non-followup rows.
const messagesQuery = `
WITH followup_wait AS (
    SELECT gen_message_id, SUM(EXTRACT(EPOCH FROM (span_end - span_start))) AS seconds
    FROM (
        SELECT gen_message_id, island,
               MIN(created_at) AS span_start, MAX(responded_at) AS span_end
        FROM (
            SELECT gen_message_id, created_at, responded_at,
                SUM(is_new_span) OVER (
                    PARTITION BY gen_message_id ORDER BY created_at, responded_at
                ) AS island
            FROM (
                SELECT gen_message_id, created_at, responded_at,
                    CASE WHEN created_at > MAX(responded_at) OVER (
                            PARTITION BY gen_message_id
                            ORDER BY created_at, responded_at
                            ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
                        THEN 1 ELSE 0 END AS is_new_span
                FROM (
                    SELECT f.created_at, f.responded_at,
                        (CASE WHEN f.message_context IS NULL OR f.message_context = '' THEN NULL
                              ELSE f.message_context::jsonb ->> 'message_id' END) AS gen_message_id
                    FROM llm_conversation_messages f
                    WHERE f.conversation_id = $2::uuid
                      AND f.message_type = 'followup'
                      AND f.responded_at IS NOT NULL
                ) keyed
                WHERE gen_message_id IS NOT NULL
            ) spans
        ) islands
        GROUP BY gen_message_id, island
    ) merged
    GROUP BY gen_message_id
)
SELECT
    m.id::text                  AS id,
    m.user_id::text             AS user_id,
    mu.display_name             AS user_display_name,
    m.created_at                AS created_at,
    m.updated_at                AS updated_at,
    m.message                   AS message,
    m.message_type              AS message_type,
    m.response                  AS response,
    m.role                      AS role,
    m.status                    AS status,
    m.parent_agent_id::text     AS parent_agent_id,
    m.message_config            AS message_config,
    m.ack_message               AS ack_message,
    -- Generic per-message jsonb attachment slot — namespace-keyed so multiple
    -- subsystems (egressfilter, future PII tokenization) can each write under
    -- their own top-level key. Returned as text so the SDL stays a String;
    -- frontend JSON.parses on the fields it understands. Nullable when no
    -- subsystem wrote anything for the row.
    m.metadata::text            AS metadata,
    -- Correlated json_agg subquery (not a LEFT JOIN — avoids message-row
    -- fan-out). Scoped by message_id + conversation_id; m is already
    -- tenant-vetted by the c.tenant_id filter below, so no extra account
    -- plumbing is needed. COALESCE so the column is never NULL.
    COALESCE((
        SELECT json_agg(json_build_object(
            'id', a.id::text,
            'mime_type', a.mime_type,
            'size_bytes', a.size_bytes,
            'description', a.description,
            'created_at', a.created_at,
            'data', a.data
        ) ORDER BY a.created_at)
        FROM llm_conversation_attachment_refs r
        JOIN llm_conversation_attachments a ON a.id = r.attachment_id
        WHERE r.message_id = m.id
          AND r.conversation_id = m.conversation_id
    ), '[]') AS attachments,
    -- NULL when this row has no matching followup_wait entry: a 'followup'
    -- row itself (nothing ever correlates to a followup's own id) or a
    -- 'generation' row nobody was asked about. COALESCE'd to 0.
    COALESCE(fw.seconds, 0) AS followup_wait_seconds
FROM llm_conversation_messages m
JOIN llm_conversations c ON c.id = m.conversation_id
LEFT JOIN users mu ON mu.id = m.user_id
LEFT JOIN followup_wait fw ON fw.gen_message_id = m.id::text
WHERE c.tenant_id = $1::uuid
  AND m.conversation_id = $2::uuid
  AND m.message_type IN ('generation', 'followup')
  AND m.updated_at > $3
  AND m.created_at >= $4
  AND ($5::uuid[] IS NULL OR m.id = ANY($5::uuid[]))
  AND ($6::timestamp IS NULL OR m.created_at < $6::timestamp)
ORDER BY m.created_at ASC
`

// windowStartQuery returns the created_at of the newest $2 generation messages
// (runs) created before $3 (NULL = any), newest first; the caller asks for one
// more than it keeps, so a full extra row says older runs exist.
const windowStartQuery = `
SELECT created_at
FROM llm_conversation_messages
WHERE conversation_id = $1::uuid
  AND message_type = 'generation'
  AND ($3::timestamp IS NULL OR created_at < $3::timestamp)
ORDER BY created_at DESC
LIMIT $2
`

// fetchWindowStart returns the created_at of the oldest of the newest `limit`
// runs created before `before` (nil = any), or epoch (no window) when there are
// no more than `limit` of them.
func fetchWindowStart(ctx context.Context, db *sqlx.DB, conversationId string, limit int, before *time.Time) (time.Time, error) {
	if limit <= 0 {
		return epoch, nil
	}
	var newest []time.Time
	if err := db.SelectContext(ctx, &newest, windowStartQuery, conversationId, limit+1, beforeArg(before)); err != nil {
		return epoch, err
	}
	if len(newest) <= limit {
		return epoch, nil
	}
	return newest[limit-1], nil
}

// runIdsArg is the $5 run filter of the delta queries: NULL (every run) for a
// nil slice.
func runIdsArg(runIds []string) any {
	if runIds == nil {
		return nil
	}
	return pq.Array(runIds)
}

// beforeArg is the exclusive upper bound on a run's created_at: NULL (no bound)
// for nil.
func beforeArg(before *time.Time) any {
	if before == nil {
		return nil
	}
	return *before
}

func fetchMessages(ctx context.Context, db *sqlx.DB, tenantId, conversationId string, since, from time.Time, before *time.Time, runIds []string) ([]Message, error) {
	messages := []Message{}
	if err := db.SelectContext(ctx, &messages, messagesQuery, tenantId, conversationId, since, from, runIdsArg(runIds), beforeArg(before)); err != nil {
		return nil, err
	}
	// json_agg can't be struct-scanned by sqlx; unmarshal the raw blob.
	// COALESCE in the query guarantees AttachmentsRaw is at least "[]", which
	// Unmarshal handles correctly into an empty slice.
	for i := range messages {
		if err := json.Unmarshal(messages[i].AttachmentsRaw, &messages[i].Attachments); err != nil {
			return nil, fmt.Errorf("fetchMessages: decode attachments for message %s: %w", messages[i].Id, err)
		}
	}
	return messages, nil
}

// agents and tool_calls don't carry conversation_id today, so we hop via
// llm_conversation_messages. Indexes used:
//   - idx_llm_conv_messages_conversation_id  (V646)
//   - idx_llm_conv_agent_message_updated     (V731)
//   - idx_llm_conv_tool_calls_agent_updated  (V731)
//
// If conversation_id is later denormalized onto these tables, both queries
// become a single-table lookup with no join. The llm_conversations join is
// for tenant_id defense-in-depth and resolves via primary key, so it's
// effectively free.
const agentsQuery = `
SELECT
    a.id::text              AS id,
    a.message_id::text      AS message_id,
    a.agent_name            AS agent_name,
    a.response              AS response,
    a.response_summary      AS response_summary,
    a.query                 AS query,
    a.thought               AS thought,
    a.parent_agent_id::text AS parent_agent_id,
    a.status                AS status,
    a.references            AS references,
    CASE WHEN a.agent_name = 'notebook' THEN a.state END AS plan_state,
    a.created_at            AS created_at,
    a.updated_at            AS updated_at
FROM llm_conversation_agent a
JOIN llm_conversation_messages m ON m.id = a.message_id
JOIN llm_conversations c ON c.id = m.conversation_id
WHERE c.tenant_id = $1::uuid
  AND m.conversation_id = $2::uuid
  AND a.updated_at > $3
  AND m.created_at >= $4
  AND ($5::uuid[] IS NULL OR m.id = ANY($5::uuid[]))
  AND ($6::timestamp IS NULL OR m.created_at < $6::timestamp)
ORDER BY a.created_at ASC
`

func fetchAgents(ctx context.Context, db *sqlx.DB, tenantId, conversationId string, since, from time.Time, before *time.Time, runIds []string) ([]Agent, error) {
	agents := []Agent{}
	if err := db.SelectContext(ctx, &agents, agentsQuery, tenantId, conversationId, since, from, runIdsArg(runIds), beforeArg(before)); err != nil {
		return nil, err
	}
	return agents, nil
}

const toolCallsQuery = `
SELECT
    t.id::text             AS id,
    t.agent_id::text       AS agent_id,
    t.tool_name            AS tool_name,
    t.parameters           AS parameters,
    t.response             AS response,
    t.thought              AS thought,
    t.tool_type            AS tool_type,
    t.child_agent_id::text AS child_agent_id,
    t.references           AS references,
    t.tool_id              AS tool_id,
    t.status               AS status,
    t.metadata::text       AS metadata,
    t.created_at           AS created_at,
    t.updated_at           AS updated_at
FROM llm_conversation_tool_calls t
JOIN llm_conversation_agent a ON a.id = t.agent_id
JOIN llm_conversation_messages m ON m.id = a.message_id
JOIN llm_conversations c ON c.id = m.conversation_id
WHERE c.tenant_id = $1::uuid
  AND m.conversation_id = $2::uuid
  AND t.updated_at > $3
  AND m.created_at >= $4
  AND ($5::uuid[] IS NULL OR m.id = ANY($5::uuid[]))
  AND ($6::timestamp IS NULL OR m.created_at < $6::timestamp)
ORDER BY t.created_at ASC
`

func fetchToolCalls(ctx context.Context, db *sqlx.DB, tenantId, conversationId string, since, from time.Time, before *time.Time, runIds []string) ([]ToolCall, error) {
	toolCalls := []ToolCall{}
	if err := db.SelectContext(ctx, &toolCalls, toolCallsQuery, tenantId, conversationId, since, from, runIdsArg(runIds), beforeArg(before)); err != nil {
		return nil, err
	}
	return toolCalls, nil
}

// computeCursor returns max(updated_at) across the shell + all returned rows.
// On a fully-empty delta (no changes since `since`) it returns `since` so the
// client's cursor stays put.
func computeCursor(since, shellUpdated time.Time, messages []Message, agents []Agent, toolCalls []ToolCall) time.Time {
	cursor := since
	if shellUpdated.After(cursor) {
		cursor = shellUpdated
	}
	for _, m := range messages {
		if m.UpdatedAt.After(cursor) {
			cursor = m.UpdatedAt
		}
	}
	for _, a := range agents {
		if a.UpdatedAt.After(cursor) {
			cursor = a.UpdatedAt
		}
	}
	for _, t := range toolCalls {
		if t.UpdatedAt.After(cursor) {
			cursor = t.UpdatedAt
		}
	}
	return cursor
}
