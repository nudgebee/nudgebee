package analytics

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"nudgebee/llm/agents/core"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
)

type TokenMetrics struct {
	AgentId              string          `json:"id"`
	AgentName            string          `json:"agent_name"`              // Human-readable agent name
	InputTokens          int             `json:"input_tokens"`            // Fresh input + cache reads. Cache writes are NOT included for Anthropic/Bedrock (see PromptTokens)
	OutputTokens         int             `json:"output_tokens"`           // Total output
	CachedInputTokens    int             `json:"cached_input_tokens"`     // Tokens served from cache
	NonCachedInputTokens int             `json:"non_cached_input_tokens"` // New input tokens (full input rate)
	CacheCreationTokens  int             `json:"cache_creation_tokens"`   // Tokens written to cache (Anthropic/Vertex)
	ThinkingTokens       int             `json:"thinking_tokens"`         // Hidden chain-of-thought (Gemini 2.5+)
	CacheHitRate         sql.NullFloat64 `json:"cache_hit_rate"`          // Cache hit rate percentage (0-100)
	PromptTokens         int             `json:"-"`                       // Whole prompt sent (input + cache writes for providers that keep writes outside input); hit-rate denominator
	Cost                 float64         `json:"cost"`
	ModelProviderName    sql.NullString  `json:"model_provider_name"`
	ModelName            sql.NullString  `json:"model_name"`
	ModelTier            string          `json:"model_tier"` // reasoning / retrieval / summary; empty when the call was not tier-tagged
	LLMConfigSource      string          `json:"llm_config_source"`
	Requests             int             `json:"requests"`          // calls in this group
	FailedRequests       int             `json:"failed_requests"`   // of which failed — a failure spends no tokens, so 0/0 rows are real work, not noise
	UnpricedRequests     int             `json:"unpriced_requests"` // calls that spent tokens on a model with no llm_model_pricing row
	MessageId            string          `json:"message_id"`
	ConversationId       string          `json:"conversation_id"`
}

func (chat *Store) fetchModelPricing(tenantId string) (map[string]llmruntime.ModelPricing, error) {
	return llmruntime.NewUsageStore(chat.dbManager).GetConversationCosts(nil, tenantId)
}

func (chat *Store) GetConversationTokenUsage(conversationId, accountId string) ([]TokenMetrics, error) {

	// Fetch Pricing Map upfront to avoid N+1 queries
	pricingMap, err := chat.fetchModelPricing(llmruntime.TenantForPricing(accountId))
	// A failed lookup says nothing about whether a price exists, so no call is flagged unpriced.
	pricingLoaded := err == nil
	if err != nil {
		slog.Error("Failed to fetch model pricing", "error", err)
		// Proceed with empty map, costs will be 0
		pricingMap = make(map[string]llmruntime.ModelPricing)
	}

	// Query the new llm_conversation_token_usage table at its native
	// per-API-call granularity (multiple rows per agent). Pricing is tiered
	// on each call's own prompt size (see CalculateTotalCost), so cost MUST
	// be computed per row before summing — SUMing tokens across many calls
	// first and pricing the aggregate once would push a large conversation's
	// combined volume over the long-ctx threshold even when no single call
	// did, wildly inflating cost. Group by agent_name instead of agent_id to
	// avoid duplicate agent names in UI when the same agent executes
	// multiple times (retries, fallbacks, multiple LLM calls).
	// NOTE: AgentId field removed from query - UI should use AgentName as identifier
	query := `
		SELECT
			COALESCE(t.agent_name, '') as AgentName,
			t.input_tokens as InputTokens,
			t.output_tokens as OutputTokens,
			COALESCE(t.cached_input_tokens, 0) as CachedInputTokens,
			COALESCE(t.cache_creation_tokens, 0) as CacheCreationTokens,
			COALESCE(t.thinking_tokens, 0) as ThinkingTokens,
			t.llm_model as ModelName,
			t.llm_provider as ModelProviderName,
			COALESCE(t.model_tier, '') as ModelTier,
			COALESCE(t.llm_config_source, '') as LLMConfigSource,
			COALESCE(t.request_status, '') as RequestStatus,
			COALESCE(t.message_id::text, '') as MessageId,
			t.conversation_id::text as ConversationId,
			t.cost_usd as CostUsd
		FROM llm_conversation_token_usage t
		INNER JOIN llm_conversations c ON c.id = t.conversation_id
		WHERE c.session_id = $1 AND c.account_id = $2::uuid;`

	rows, err := chat.dbManager.Db.Queryx(query, conversationId, accountId)

	if err != nil {
		slog.Error("executing query", "error", err)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("Failed to close rows", "error", err)
		}
	}()

	type rawCall struct {
		AgentName           string
		InputTokens         int
		OutputTokens        int
		CachedInputTokens   int
		CacheCreationTokens int
		ThinkingTokens      int
		ModelName           sql.NullString
		ModelProviderName   sql.NullString
		ModelTier           string
		LLMConfigSource     string
		RequestStatus       string
		MessageId           string
		ConversationId      string
		CostUsd             sql.NullFloat64
	}

	// A comparable struct rather than a delimiter-joined string: model names reach
	// us from provider APIs, so a separator appearing in one would silently merge
	// two distinct groups.
	type groupKeyT struct {
		AgentName, ModelName, ModelProviderName, ModelTier, LLMConfigSource, MessageId, ConversationId string
	}
	groups := make(map[groupKeyT]*TokenMetrics)
	var order []groupKeyT
	for rows.Next() {
		var call rawCall
		if err := rows.StructScan(&call); err != nil {
			slog.Error("Scan error", "error", err)
			return nil, err
		}

		nonCached := call.InputTokens - call.CachedInputTokens
		if nonCached < 0 {
			nonCached = 0
		}

		// Prefer the cost persisted at insert time (reconciles with every other
		// cost surface — see cost_usd column comment). Legacy rows written before
		// that column existed, or calls with no matching pricing entry at insert
		// time, fall back to a live recompute here.
		var cost float64
		priced := call.CostUsd.Valid
		if call.CostUsd.Valid {
			cost = call.CostUsd.Float64
		} else if call.ModelProviderName.Valid && call.ModelName.Valid {
			if pricing, ok := llmruntime.LookupPricing(pricingMap, call.ModelProviderName.String, call.ModelName.String); ok {
				priced = true
				cost = llmruntime.CalculateTotalCost(
					&pricing,
					nonCached,
					call.CachedInputTokens,
					call.CacheCreationTokens,
					call.OutputTokens,
					call.ThinkingTokens,
				)
			}
		}

		groupKey := groupKeyT{
			AgentName:         call.AgentName,
			ModelName:         call.ModelName.String,
			ModelProviderName: call.ModelProviderName.String,
			ModelTier:         call.ModelTier,
			LLMConfigSource:   call.LLMConfigSource,
			MessageId:         call.MessageId,
			ConversationId:    call.ConversationId,
		}
		stat := groups[groupKey]
		if stat == nil {
			stat = &TokenMetrics{
				AgentName:         call.AgentName,
				ModelName:         call.ModelName,
				ModelProviderName: call.ModelProviderName,
				ModelTier:         call.ModelTier,
				LLMConfigSource:   call.LLMConfigSource,
				MessageId:         call.MessageId,
				ConversationId:    call.ConversationId,
			}
			groups[groupKey] = stat
			order = append(order, groupKey)
		}
		stat.Requests++
		if call.RequestStatus == "failure" {
			stat.FailedRequests++
		}
		stat.InputTokens += call.InputTokens
		stat.OutputTokens += call.OutputTokens
		stat.CachedInputTokens += call.CachedInputTokens
		stat.NonCachedInputTokens += nonCached
		stat.CacheCreationTokens += call.CacheCreationTokens
		stat.PromptTokens += llmruntime.PromptTokens(call.ModelProviderName.String, call.InputTokens, call.CacheCreationTokens)
		stat.ThinkingTokens += call.ThinkingTokens
		stat.Cost += cost
		if pricingLoaded && !priced && call.InputTokens+call.OutputTokens > 0 {
			stat.UnpricedRequests++
		}
	}
	if err := rows.Err(); err != nil {
		slog.Error("rows iteration error", "error", err)
		return nil, err
	}

	agents := make([]TokenMetrics, len(order))
	for i, key := range order {
		stat := groups[key]
		if stat.PromptTokens > 0 {
			rate := (float64(stat.CachedInputTokens) / float64(stat.PromptTokens)) * 100
			stat.CacheHitRate = sql.NullFloat64{Float64: rate, Valid: true}
		}
		agents[i] = *stat
	}
	return agents, nil
}

// TokenUsageDetailedRecord represents a single API call record with all details
type TokenUsageDetailedRecord struct {
	ConversationID      string
	MessageID           string
	AgentID             sql.NullString
	AgentName           string
	LLMProvider         string
	LLMModel            string
	InputTokens         int
	OutputTokens        int
	CachedInputTokens   int
	CacheCreationTokens int
	ThinkingTokens      int
	TTFTMs              sql.NullInt64
	ITLMsAvg            sql.NullFloat64
	RequestStatus       string
	LatencySeconds      sql.NullFloat64
	CreatedAt           time.Time
	// Cost persisted at insert time. NULL on legacy rows (and on calls with no
	// pricing entry then), which fall back to a live recompute — same preference
	// as GetConversationTokenUsage and usage_analytics.perCallCostExpr.
	CostUsd sql.NullFloat64
}

// GetConversationTokenUsageDetailed returns all individual token usage records for detailed analysis
func (chat *Store) GetConversationTokenUsageDetailed(conversationId, accountId string) ([]TokenUsageDetailedRecord, error) {
	query := `
		SELECT
			t.conversation_id::text as ConversationID,
			COALESCE(t.message_id::text, '') as MessageID,
			t.agent_id::text as AgentID,
			t.agent_name as AgentName,
			t.llm_provider as LLMProvider,
			t.llm_model as LLMModel,
			t.input_tokens as InputTokens,
			t.output_tokens as OutputTokens,
			COALESCE(t.cached_input_tokens, 0) as CachedInputTokens,
			COALESCE(t.cache_creation_tokens, 0) as CacheCreationTokens,
			COALESCE(t.thinking_tokens, 0) as ThinkingTokens,
			t.request_status as RequestStatus,
			t.latency_seconds as LatencySeconds,
			t.ttft_ms as TTFTMs,
			t.itl_ms_avg as ITLMsAvg,
			t.created_at as CreatedAt,
			t.cost_usd as CostUsd
		FROM llm_conversation_token_usage t
		INNER JOIN llm_conversations c ON c.id = t.conversation_id
		WHERE c.session_id = $1 AND c.account_id = $2::uuid
		ORDER BY t.created_at ASC;`

	rows, err := chat.dbManager.Db.Queryx(query, conversationId, accountId)
	if err != nil {
		slog.Error("executing detailed token usage query", "error", err)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("Failed to close rows", "error", err)
		}
	}()

	records := []TokenUsageDetailedRecord{}
	for rows.Next() {
		var record TokenUsageDetailedRecord
		err := rows.StructScan(&record)
		if err != nil {
			slog.Error("Scan error", "error", err)
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		slog.Error("detailed token usage rows iteration error", "error", err)
		return nil, err
	}
	return records, nil
}

// ToolCallAgent links a tool call to the agent that issued it and when it ran, so
// each agent's reasoning calls can be time-split onto the specific tool call they
// produced. No db tags — sqlx's default mapper lowercases field names to match the
// lowercased column aliases, matching the other detailed-record queries in this file.
type ToolCallAgent struct {
	ToolCallID string
	AgentID    string
	CreatedAt  time.Time
}

// ErrConversationNotFound is returned when a conversation id has no conversation, and also
// when the conversation exists but the caller cannot read its account. The two cases must
// look the same, so the call cannot be used to probe for conversation ids across accounts.
var ErrConversationNotFound = errors.New("conversation not found")

// ErrConversationScopeRequired is returned when a request names neither a conversation_id
// nor a session_id with an account_id.
var ErrConversationScopeRequired = errors.New("conversation_id, or session_id and account_id, is required")

// ErrForbiddenAccount is returned when the caller cannot read the account_id they sent.
var ErrForbiddenAccount = errors.New("forbidden account_id")

// ConversationScope returns the account and session of the conversation conversationId
// (llm_conversations.id). A conversation id is unambiguous (a primary key), so the account
// comes from the stored conversation instead of the client. The caller must authorize on
// the returned account before using anything (see authorizeConversation).
//
// A session id is NOT a conversation id even though both are UUIDs and can hold the same
// value: an investigation started from a conversation uses that conversation's id as its
// session_id (api/event_analyzer.go, parentConversationId). A session sent here is read as
// the parent conversation, with no error, so callers must send a session as session_id with
// its account_id, never as conversation_id.
func (chat *Store) ConversationScope(conversationId string) (accountId, sessionId string, err error) {
	id, err := uuid.Parse(conversationId)
	if err != nil {
		return "", "", ErrConversationNotFound
	}
	var scope struct {
		AccountId string `db:"account_id"`
		SessionId string `db:"session_id"`
	}
	if err := chat.dbManager.Db.Get(&scope,
		`SELECT COALESCE(account_id::text, '') AS account_id, COALESCE(session_id, '') AS session_id FROM llm_conversations WHERE id = $1`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrConversationNotFound
		}
		return "", "", fmt.Errorf("ConversationScope: %w", err)
	}
	if scope.AccountId == "" || scope.SessionId == "" {
		return "", "", ErrConversationNotFound
	}
	return scope.AccountId, scope.SessionId, nil
}

// authorizeConversation resolves a conversation id to its account and session and then
// authorizes the caller on that account for module. Nothing from the conversation is
// returned to a caller that cannot read the account, and that case returns the same
// ErrConversationNotFound as a missing conversation.
func (chat *Store) authorizeConversation(ctx *security.RequestContext, conversationId, module string) (accountId, sessionId string, err error) {
	accountId, sessionId, err = chat.ConversationScope(conversationId)
	if err != nil {
		return "", "", err
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, module) {
		return "", "", ErrConversationNotFound
	}
	return accountId, sessionId, nil
}

// resolveConversationScope turns a request's identifiers into the account and session the
// queries run on. conversation_id (the conversation's own id) wins when set: the account is
// read from the stored conversation and the caller is authorized on it. Otherwise
// session_id and account_id are both required, the caller is authorized on account_id, and
// session_id is used as sent.
//
// A session hiding a conversation from the caller answers like a wrong id: the conversation
// id is not found, and session_id scopes to the nil account, where no query finds anything.
func (chat *Store) resolveConversationScope(ctx *security.RequestContext, conversationId, sessionId, accountId, module string) (string, string, error) {
	if conversationId != "" {
		accountId, sessionId, err := chat.authorizeConversation(ctx, conversationId, module)
		if err != nil {
			return "", "", err
		}
		visible, err := chat.sessionVisible(ctx, accountId, sessionId)
		if err != nil {
			return "", "", err
		}
		if !visible {
			return "", "", ErrConversationNotFound
		}
		return accountId, sessionId, nil
	}
	if sessionId == "" || accountId == "" {
		return "", "", ErrConversationScopeRequired
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, module) {
		return "", "", ErrForbiddenAccount
	}
	visible, err := chat.sessionVisible(ctx, accountId, sessionId)
	if err != nil {
		return "", "", err
	}
	if !visible {
		return uuid.Nil.String(), sessionId, nil
	}
	return accountId, sessionId, nil
}

// sessionVisible reports whether the caller may see every conversation of a session. These
// reports run on the session, so one hidden conversation in it hides the report.
func (chat *Store) sessionVisible(ctx *security.RequestContext, accountId, sessionId string) (bool, error) {
	vis := core.ConversationVisibilityFor(ctx.GetSecurityContext())
	if vis == nil {
		return true, nil
	}
	if uuid.Validate(accountId) != nil {
		return false, nil
	}
	clause, args := vis.Clause("c.id", "c.user_id", 3)
	query := "SELECT NOT EXISTS (SELECT 1 FROM llm_conversations c WHERE c.session_id = $1 AND c.account_id = $2::uuid AND NOT " + clause + ")"
	var visible bool
	if err := chat.dbManager.Db.Get(&visible, query, append([]any{sessionId, accountId}, args...)...); err != nil {
		return false, fmt.Errorf("sessionVisible: %w", err)
	}
	return visible, nil
}

// GetConversationToolCallAgents returns the tool_call_id, agent_id and created_at for
// each tool call in a conversation (looked up by session_id, matching the other
// usage-metric queries), ordered chronologically for time-based reasoning attribution.
func (chat *Store) GetConversationToolCallAgents(conversationId, accountId string) ([]ToolCallAgent, error) {
	query := `
		SELECT tc.id::text as ToolCallID, tc.agent_id::text as AgentID, tc.created_at as CreatedAt
		FROM llm_conversation_tool_calls tc
		INNER JOIN llm_conversations c ON c.id = tc.conversation_id
		WHERE c.session_id = $1 AND c.account_id = $2::uuid AND tc.agent_id IS NOT NULL
		  AND tc.metadata->>'parent_tool_call_id' IS NULL
		ORDER BY tc.created_at ASC;`

	rows, err := chat.dbManager.Db.Queryx(query, conversationId, accountId)
	if err != nil {
		slog.Error("executing tool call agents query", "error", err)
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("Failed to close rows", "error", err)
		}
	}()

	pairs := []ToolCallAgent{}
	for rows.Next() {
		var pair ToolCallAgent
		if err := rows.StructScan(&pair); err != nil {
			slog.Error("Scan error", "error", err)
			return nil, err
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Err(); err != nil {
		slog.Error("tool call agents rows iteration error", "error", err)
		return nil, err
	}
	return pairs, nil
}

// ToolCallsStats represents tool call statistics for a conversation
type ToolCallsStats struct {
	TotalToolCalls      int
	SuccessfulToolCalls int
	FailedToolCalls     int
	InProgressToolCalls int
}

type TimeBreakdown struct {
	WallTimeSeconds        float64
	AgentActiveTimeSeconds float64
	ToolTimeSeconds        float64
}

// MaxMeasuredDurationSeconds caps any single wall / agent / tool duration in
// the time rollup. These tables record no end-of-work timestamp, so a duration
// is (updated_at - created_at) — row mtime, which anything touching the row
// later re-stamps. Uncapped, one such row buries the sum: on dev the median
// root-agent duration is 42 seconds while a single re-touched row measured
// 4,460 hours. One hour is far above any real investigation and far below the
// re-stamp artifacts, so it discards the artifacts without truncating real work.
const MaxMeasuredDurationSeconds = 3600

// escapeLikePattern neutralises the LIKE metacharacters in a literal prefix so
// it matches only itself. Postgres LIKE uses backslash as the default escape
// character, so the backslash has to be escaped first.
func escapeLikePattern(literal string) string {
	replaced := strings.ReplaceAll(literal, `\`, `\\`)
	replaced = strings.ReplaceAll(replaced, "%", `\%`)
	return strings.ReplaceAll(replaced, "_", `\_`)
}

// ConversationTimeAggregatesFilter selects which conversations to roll up.
// AccountIDs scopes the rollup to the caller's accessible accounts (matches
// RPC RLS behavior for the existing GraphQL widgets); empty means "no
// accessible accounts" and short-circuits to a zero result. Empty Sources
// means "any source"; EventScoped narrows to conversations whose title
// contains a UUID, matching the auto-investigation tab in the UI.
// ExcludedTitles filters out infrastructure conversations that never represent
// real work, by exact title. ExcludedTitlePrefixes does the same for the ones
// that carry the event id in the title, so no exact string can match them —
// "Get the details of Event with id - <uuid>" is both infrastructure AND a
// UUID-bearing title, so without a prefix filter it passes EventScoped and gets
// counted as an investigation.
type ConversationTimeAggregatesFilter struct {
	AccountIDs            []string
	StartDate             time.Time
	EndDate               time.Time
	Sources               []string
	ExcludedTitles        []string
	ExcludedTitlePrefixes []string
	EventScoped           bool
	// TimeZone is the IANA zone the off-hours share is read in (the viewer's). Unknown to the database, or
	// empty, it is UTC.
	TimeZone string
	// TenantID is the caller's tenant: every account above is in it. The events read is pinned to it so it
	// stays on the (tenant, account, created_at) index.
	TenantID string
}

// ConversationTimeAggregates rolls up TimeBreakdown numbers across many
// conversations for dashboard widgets. CompletedCount drives per-investigation
// averaging; TotalCount is the unfiltered total in the same window so the UI
// can show progress vs. completion separately.
type ConversationTimeAggregates struct {
	CompletedCount              int     `json:"completed_count"`
	TotalCount                  int     `json:"total_count"`
	TotalWallTimeSeconds        float64 `json:"total_wall_time_seconds"`
	TotalAgentActiveTimeSeconds float64 `json:"total_agent_active_time_seconds"`
	TotalToolTimeSeconds        float64 `json:"total_tool_time_seconds"`

	// SopFoundCount is the completed conversations that had at least one SOP (a knowledge document marked as a
	// procedure) put in front of the agent, offered before the run or loaded during it. SopFollowedCount is the
	// part of those where the agent loaded the SOP itself with load_skills: the "procedures followed" the
	// investigation names (core.FollowedProcedureTitles). Same predicate as splitProcedureRefs.
	SopFoundCount    int `json:"sop_found_count"`
	SopFollowedCount int `json:"sop_followed_count"`
	// MedianSecondsToSop is the median, over the SopFoundCount conversations, of the time from the start of the
	// run that first recorded an SOP to that record. 0 when there is none.
	MedianSecondsToSop float64 `json:"median_seconds_to_sop"`
	// FirstRunMeasuredCount is the completed conversations whose first run finished with a response time;
	// MedianFirstRunSeconds is the median time that run took, from its first message to the last answer of the
	// same run (its investigation stages share one investigation_run_id).
	FirstRunMeasuredCount int     `json:"first_run_measured_count"`
	MedianFirstRunSeconds float64 `json:"median_first_run_seconds"`
	// HelpfulVotes / NotHelpfulVotes are the thumbs given on alert investigations (llm_conversation_feedback,
	// module investigate) on these accounts, last changed in the window: one vote per person and alert.
	HelpfulVotes    int `json:"helpful_votes"`
	NotHelpfulVotes int `json:"not_helpful_votes"`
	// FixProposedCount is the completed conversations whose alert's current remediation plan has at least one
	// action. PickupMeasuredCount is their alerts whose current analysis ran automatically, each once, and
	// MedianPickupSeconds the median time from the alert's arrival to the start of that run.
	FixProposedCount    int     `json:"fix_proposed_count"`
	PickupMeasuredCount int     `json:"pickup_measured_count"`
	MedianPickupSeconds float64 `json:"median_pickup_seconds"`
	// RootCauseMeasuredCount is the same alerts whose automatic investigation finished its root-cause stage, and
	// MedianRootCauseSeconds the median time from the alert's arrival to that.
	RootCauseMeasuredCount int     `json:"root_cause_measured_count"`
	MedianRootCauseSeconds float64 `json:"median_root_cause_seconds"`
	// Over the completed conversations: ChecksTotal is their top-level tool calls that read a data source (k8s,
	// cloud, logs, metrics, traces, code, databases), MedianChecks the median per conversation, and SourcesTwoPlus /
	// SourcesThreePlus the conversations that read at least two / three kinds of source. OffHoursCount is the ones
	// started outside 09:00-18:00 Monday to Friday in OffHoursTimeZone (the requested zone, or UTC).
	ChecksTotal      int     `json:"checks_total"`
	MedianChecks     float64 `json:"median_checks"`
	SourcesTwoPlus   int     `json:"sources_two_plus"`
	SourcesThreePlus int     `json:"sources_three_plus"`
	OffHoursCount    int     `json:"off_hours_count"`
	OffHoursTimeZone string  `json:"off_hours_time_zone"`
	// Noise reduction, on the accounts with an incident open during the window: AlertsReceived arrived in the
	// window, AlertsDuplicate of them were folded into another alert, AlertsLowPriority were other P2/P3 alerts
	// (an incident only when they fire with related alerts), and IncidentsOpened is the incidents opened in the
	// window, merged ones left out.
	AlertsReceived    int `json:"alerts_received"`
	AlertsDuplicate   int `json:"alerts_duplicate"`
	AlertsLowPriority int `json:"alerts_low_priority"`
	IncidentsOpened   int `json:"incidents_opened"`

	// Of the conversations started in the window (TotalCount): FailedCount ended in an error, InterruptedCount
	// were cut off (KILLED) and LapsedCount closed after a question went unanswered (TERMINATED). FailureReasons
	// are the most common errors of the failed ones, at most three.
	FailedCount      int             `json:"failed_count"`
	InterruptedCount int             `json:"interrupted_count"`
	LapsedCount      int             `json:"lapsed_count"`
	FailureReasons   []FailureReason `json:"failure_reasons"`
	// Investigation runs started in the window on these accounts, by how they started (one event_log_analysis
	// log_analysis row per run). Not limited to the conversation filters: a run is counted whatever its chat.
	RunsAutomatic int `json:"runs_automatic"`
	RunsOnView    int `json:"runs_on_view"`
	RunsRerun     int `json:"runs_rerun"`
	RunsRunbook   int `json:"runs_runbook"`
	RunsTotal     int `json:"runs_total"`
	// Fixes recorded in the window on these accounts' alerts (event_resolution): fix-plan steps run and the ones
	// that succeeded, the verdict on each step, and the pull requests the agent raised and the merged ones.
	FixStepsRun             int `json:"fix_steps_run"`
	FixStepsSucceeded       int `json:"fix_steps_succeeded"`
	FixVerdictFixed         int `json:"fix_verdict_fixed"`
	FixVerdictNotFixed      int `json:"fix_verdict_not_fixed"`
	FixVerdictUnclear       int `json:"fix_verdict_unclear"`
	FixVerdictClearedBefore int `json:"fix_verdict_cleared_before"`
	FixPRsRaised            int `json:"fix_prs_raised"`
	FixPRsMerged            int `json:"fix_prs_merged"`
}

// FailureReason is one error the failed investigations ended with, and how many did.
type FailureReason struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// GetConversationLifecycleStorageCost returns the total per-hour storage cost
// in USD accrued by conversation-scoped caches for the given session.
// Account/tenant/global-scoped caches are intentionally excluded — their
// storage cost belongs to the account/tenant budget rollup, not to any
// individual conversation. Storage time is bounded by invalidated_at if set,
// else min(now, expires_at) — matches the formula used by budget/usage.go.
//
// tenantId is required for defense-in-depth: session_id is unique per
// conversation but a tenant filter ensures cross-tenant isolation even if
// a session_id collision were ever to occur.
func (chat *Store) GetConversationLifecycleStorageCost(conversationId string, tenantId string) (float64, error) {
	if strings.TrimSpace(tenantId) == "" {
		return 0, fmt.Errorf("GetConversationLifecycleStorageCost: tenantId is required")
	}
	query := `
		SELECT COALESCE(SUM(
			(cl.cached_tokens / 1000000.0)
			* COALESCE(p.cost_per_million_cached_storage_per_hour, 0)
			* GREATEST(0, EXTRACT(EPOCH FROM (
				COALESCE(cl.invalidated_at, LEAST(now(), cl.expires_at)) - cl.created_at
			))) / 3600
		), 0) AS storage_cost
		FROM llm_cache_lifecycle cl
		INNER JOIN llm_conversations c ON c.id = cl.conversation_id
		LEFT JOIN llm_model_pricing p
			ON p.model_name = cl.llm_model AND p.provider_name = cl.llm_provider AND p.tenant_id IS NULL
		WHERE c.session_id = $1
		  AND c.tenant_id = $2
		  AND cl.scope = 'conversation';`

	var cost sql.NullFloat64
	if err := chat.dbManager.Db.Get(&cost, query, conversationId, tenantId); err != nil {
		return 0, fmt.Errorf("GetConversationLifecycleStorageCost: %w", err)
	}
	if !cost.Valid {
		return 0, nil
	}
	return cost.Float64, nil
}

// GetConversationToolCallsStats returns tool call statistics for a conversation
func (chat *Store) GetConversationToolCallsStats(conversationId, accountId string) (ToolCallsStats, error) {
	query := `
		SELECT
			COUNT(*) as total,
			COUNT(*) FILTER (WHERE tc.status = 'success') as successful,
			COUNT(*) FILTER (WHERE tc.status = 'fail') as failed,
			COUNT(*) FILTER (WHERE tc.status = 'in_progress') as in_progress
		FROM llm_conversation_tool_calls tc
		INNER JOIN llm_conversations c ON c.id = tc.conversation_id
		WHERE c.session_id = $1 AND c.account_id = $2::uuid AND tc.metadata->>'parent_tool_call_id' IS NULL;`

	var stats struct {
		Total      int `db:"total"`
		Successful int `db:"successful"`
		Failed     int `db:"failed"`
		InProgress int `db:"in_progress"`
	}

	err := chat.dbManager.Db.Get(&stats, query, conversationId, accountId)
	if err != nil {
		slog.Error("getting tool calls stats", "error", err)
		return ToolCallsStats{}, err
	}

	return ToolCallsStats{
		TotalToolCalls:      stats.Total,
		SuccessfulToolCalls: stats.Successful,
		FailedToolCalls:     stats.Failed,
		InProgressToolCalls: stats.InProgress,
	}, nil
}

// wallClockIdleGapSeconds is the longest quiet stretch still counted as part of a
// conversation's wall clock. A longer gap means the chat was left and reopened
// later (hours or days), and that idle time is not work: it would otherwise land
// in the UI's Overhead (wall - model - tool - wait) as 100h against 15m of
// activity.
const wallClockIdleGapSeconds = 30 * 60

// activityEventsSQL returns a query of (conversation_id, s, e) intervals of real work: model calls
// and tool-type tool calls. Message and agent rows are left out on purpose: a
// message's created_at is when it was queued, and the server stamps updated_at =
// now() on messages and agents it reaps (KILLED) or resets, so their intervals
// count queueing and clean-up delay as running time (a 22h message for 18s of
// work). A model call is recorded when it finishes, so it ends at created_at.
// Agent-type tool calls are left out because they enclose a sub-agent and carry
// its reap time. convFilter is a format string with one %s for the table's
// conversation_id column, e.g. "%s = c.id".
func activityEventsSQL(convFilter string) string {
	return fmt.Sprintf(`
		SELECT t.conversation_id, t.created_at - make_interval(secs => COALESCE(t.latency_seconds, 0)) AS s, t.created_at AS e
		FROM llm_conversation_token_usage t
		WHERE %s
		UNION ALL
		SELECT tc.conversation_id, tc.created_at AS s, tc.updated_at AS e
		FROM llm_conversation_tool_calls tc
		WHERE %s AND tc.tool_type = 'tool' AND tc.updated_at >= tc.created_at`,
		fmt.Sprintf(convFilter, "t.conversation_id"), fmt.Sprintf(convFilter, "tc.conversation_id"))
}

// conversationWallClockSQL returns a scalar subquery: the seconds between a
// conversation's first and last activity (see activityEventsSQL), minus every idle
// gap of wallClockIdleGapSeconds or more between consecutive events. convID is a
// SQL expression for the llm_conversations.id. NULL when the conversation has no
// activity, so callers pick their own fallback.
func conversationWallClockSQL(convID string) string {
	return fmt.Sprintf(`(
		SELECT EXTRACT(EPOCH FROM (MAX(w.e) - MIN(w.s)))
			- COALESCE(SUM(CASE WHEN w.gap >= make_interval(secs => %d) THEN EXTRACT(EPOCH FROM w.gap) END), 0)
		FROM (
			SELECT q.s, q.e,
				q.s - MAX(q.e) OVER (ORDER BY q.s ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS gap
			FROM (%s) q
		) w
	)`, wallClockIdleGapSeconds, activityEventsSQL("%s = "+convID))
}

// wallClockActiveSeconds is the Go counterpart of conversationWallClockSQL for
// callers that already hold the timestamps: the first-start to last-end span with
// idle gaps of wallClockIdleGapSeconds or more removed. spans are [start, end]
// pairs; a point event has start == end.
func wallClockActiveSeconds(spans [][2]time.Time) float64 {
	if len(spans) == 0 {
		return 0
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0].Before(spans[j][0]) })
	first, maxEnd := spans[0][0], spans[0][1]
	idle := 0.0
	for _, sp := range spans[1:] {
		if gap := sp[0].Sub(maxEnd).Seconds(); gap >= wallClockIdleGapSeconds {
			idle += gap
		}
		if sp[1].After(maxEnd) {
			maxEnd = sp[1]
		}
	}
	return math.Max(0, maxEnd.Sub(first).Seconds()-idle)
}

// GetConversationTimeBreakdown calculates time breakdown for a conversation
func (chat *Store) GetConversationTimeBreakdown(conversationId, accountId string) (TimeBreakdown, error) {
	query := `
		WITH conversation_ids AS (
			SELECT id FROM llm_conversations WHERE session_id = $1 AND account_id = $2::uuid
		),
		activity AS (__ACTIVITY_EVENTS__),
		-- Real work per conversation with long idle gaps removed (see
		-- conversationWallClockSQL). Same definition the conversation list uses.
		wall_time AS (
			SELECT COALESCE(SUM(COALESCE(__WALL_CLOCK_SECONDS__, 0)), 0) as seconds
			FROM llm_conversations c
			WHERE c.session_id = $1 AND c.account_id = $2::uuid
		),
		-- An agent row's updated_at is the reap time when the run was KILLED, so
		-- each row ends at its last real activity instead (never later than its own
		-- updated_at).
		agent_time AS (
			SELECT
				COALESCE(SUM(GREATEST(0, EXTRACT(EPOCH FROM (LEAST(a.updated_at, COALESCE(act.last_end, a.created_at)) - a.created_at)))), 0) as seconds
			FROM llm_conversation_agent a
			LEFT JOIN LATERAL (
				SELECT MAX(ev.e) AS last_end FROM activity ev
				WHERE ev.conversation_id = a.conversation_id AND ev.e >= a.created_at AND ev.s <= a.updated_at
			) act ON true
			WHERE a.conversation_id IN (SELECT id FROM conversation_ids)
				AND a.updated_at IS NOT NULL
				AND a.created_at IS NOT NULL
				AND (a.parent_agent_id IS NULL OR a.parent_agent_id = '00000000-0000-0000-0000-000000000000')
		),
		-- Union of tool-call intervals, not their sum: parallel calls overlap, so
		-- summing double-counts. Agent-type calls are left out: they enclose the
		-- tool-type calls their sub-agent makes and carry its reap time when the run
		-- was KILLED.
		tool_spans AS (
			SELECT created_at, updated_at,
				CASE WHEN created_at > MAX(updated_at) OVER (
						ORDER BY created_at, updated_at
						ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
					THEN 1 ELSE 0 END as is_new_span
			FROM llm_conversation_tool_calls
			WHERE conversation_id IN (SELECT id FROM conversation_ids)
				AND tool_type = 'tool'
				AND updated_at IS NOT NULL
				AND created_at IS NOT NULL
		),
		tool_islands AS (
			SELECT created_at, updated_at,
				SUM(is_new_span) OVER (ORDER BY created_at, updated_at) as island
			FROM tool_spans
		),
		tool_time AS (
			SELECT COALESCE(SUM(EXTRACT(EPOCH FROM (span_end - span_start))), 0) as seconds
			FROM (
				SELECT MIN(created_at) as span_start, MAX(updated_at) as span_end
				FROM tool_islands GROUP BY island
			) merged
		)
		SELECT
			COALESCE((SELECT seconds FROM wall_time), 0) as wall_time,
			COALESCE((SELECT seconds FROM agent_time), 0) as agent_time,
			COALESCE((SELECT seconds FROM tool_time), 0) as tool_time;`

	var result struct {
		WallTime  float64 `db:"wall_time"`
		AgentTime float64 `db:"agent_time"`
		ToolTime  float64 `db:"tool_time"`
	}

	query = strings.Replace(query, "__ACTIVITY_EVENTS__", activityEventsSQL("%s IN (SELECT id FROM conversation_ids)"), 1)
	query = strings.Replace(query, "__WALL_CLOCK_SECONDS__", conversationWallClockSQL("c.id"), 1)
	err := chat.dbManager.Db.Get(&result, query, conversationId, accountId)
	if err != nil {
		slog.Error("getting conversation time breakdown", "error", err)
		return TimeBreakdown{}, err
	}

	return TimeBreakdown{
		WallTimeSeconds:        result.WallTime,
		AgentActiveTimeSeconds: result.AgentTime,
		ToolTimeSeconds:        result.ToolTime,
	}, nil
}

// GetConversationTimeAggregates rolls up wall / agent-active / tool time over a
// date range across one or more accounts. Designed for dashboard widgets that
// previously computed (updated_at - created_at) averages on the frontend —
// moving the math here gives a single source of truth so future refinements
// (excluding user-input wait, complexity-aware baselines) only land in one
// place.
//
// The window is on created_at — when the work STARTED — not updated_at.
// updated_at is row mtime: a cleanup job, a resume, or a status backfill
// re-stamps it, which sweeps months-old conversations into a seven-day window
// and drags their equally stale durations in with them. On dev one conversation
// created in February and touched in August contributed 4,460 hours to a 7-day
// rollup, 98% of the total, which drove the frontend's time-saved widget
// negative. created_at cannot be re-stamped, so the population is stable.
//
// For the same reason every per-row duration below is capped at
// MaxMeasuredDurationSeconds: the only end-of-work timestamp these tables carry
// is updated_at, so a single re-touched row would otherwise dominate a SUM.
//
// All three time totals (wall / agent / tool) are scoped to COMPLETED
// conversations so that any future caller doing `time / completed_count`
// gets a true average over finished work — never inflated by in-progress
// rows. Use TotalCount when you need the raw window size including
// in-progress conversations.
func (chat *Store) GetConversationTimeAggregates(filter ConversationTimeAggregatesFilter) (ConversationTimeAggregates, error) {
	if len(filter.AccountIDs) == 0 {
		// No accessible accounts means no rows; return zero rather than running
		// an unbounded query.
		return ConversationTimeAggregates{}, nil
	}
	if filter.EndDate.Before(filter.StartDate) {
		return ConversationTimeAggregates{}, fmt.Errorf("GetConversationTimeAggregates: end_date must be >= start_date")
	}

	args := []any{pq.Array(filter.AccountIDs), filter.StartDate, filter.EndDate}
	argCounter := 4

	sourceClause := ""
	if len(filter.Sources) > 0 {
		sourceClause = fmt.Sprintf(" AND c.source = ANY($%d)", argCounter)
		args = append(args, pq.Array(filter.Sources))
		argCounter++
	}

	excludedTitleClause := ""
	if len(filter.ExcludedTitles) > 0 {
		excludedTitleClause = fmt.Sprintf(" AND (c.title IS NULL OR c.title <> ALL($%d))", argCounter)
		args = append(args, pq.Array(filter.ExcludedTitles))
		argCounter++
	}

	// LIKE patterns are built here rather than taken from the caller so a
	// prefix containing % or _ cannot silently widen the exclusion.
	if len(filter.ExcludedTitlePrefixes) > 0 {
		patterns := make([]string, 0, len(filter.ExcludedTitlePrefixes))
		for _, prefix := range filter.ExcludedTitlePrefixes {
			patterns = append(patterns, escapeLikePattern(prefix)+"%")
		}
		excludedTitleClause += fmt.Sprintf(" AND (c.title IS NULL OR c.title NOT LIKE ALL($%d))", argCounter)
		args = append(args, pq.Array(patterns))
	}

	eventScopedClause := ""
	if filter.EventScoped {
		eventScopedClause = ` AND c.title ~ '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'`
	}

	// The off-hours zone is the query's last parameter.
	args = append(args, filter.TimeZone)
	timeZoneArg := len(args)

	// The caller's tenant follows it.
	args = append(args, filter.TenantID)
	tenantArg := len(args)

	// All three time CTEs scope to COMPLETED conversations to keep the
	// numerator/denominator semantics consistent: any caller doing
	// `wall|agent|tool / completed_count` gets a true average over finished
	// work rather than one inflated by in-progress rows.
	//
	// account_id is cast to `uuid[]` on the parameter side (not the column
	// side) so the existing index on llm_conversations.account_id can serve
	// the lookup.
	query := fmt.Sprintf(`
		WITH filtered_conversations AS (
			SELECT c.id, c.status, c.created_at, c.updated_at, c.title
			FROM llm_conversations c
			WHERE c.account_id = ANY($1::uuid[])
				AND c.created_at >= $2
				AND c.created_at <= $3
				AND EXISTS (
					SELECT 1 FROM llm_conversation_messages m
					WHERE m.conversation_id = c.id
						AND m.message_type = 'generation'
						AND m.role = 'human'
				)%s%s%s
		),
		completed_conversations AS (
			SELECT id, created_at, updated_at, title
			FROM filtered_conversations
			WHERE status = 'COMPLETED'
		),
		wall_time AS (
			SELECT COALESCE(SUM(LEAST(EXTRACT(EPOCH FROM (updated_at - created_at)), %[4]d)), 0) AS seconds
			FROM completed_conversations
		),
		agent_time AS (
			SELECT COALESCE(SUM(LEAST(EXTRACT(EPOCH FROM (a.updated_at - a.created_at)), %[4]d)), 0) AS seconds
			FROM llm_conversation_agent a
			WHERE a.conversation_id IN (SELECT id FROM completed_conversations)
				AND a.updated_at IS NOT NULL
				AND a.created_at IS NOT NULL
				AND (a.parent_agent_id IS NULL OR a.parent_agent_id = '00000000-0000-0000-0000-000000000000')
		),
		tool_time AS (
			SELECT COALESCE(SUM(LEAST(EXTRACT(EPOCH FROM (tc.updated_at - tc.created_at)), %[4]d)), 0) AS seconds
			FROM llm_conversation_tool_calls tc
			WHERE tc.conversation_id IN (SELECT id FROM completed_conversations)
				AND tc.metadata->>'parent_tool_call_id' IS NULL
				AND tc.tool_type = 'tool'
				AND tc.updated_at IS NOT NULL
				AND tc.created_at IS NOT NULL
		),
		counts AS (
			SELECT
				(SELECT COUNT(*) FROM completed_conversations) AS completed_count,
				(SELECT COUNT(*) FROM filtered_conversations) AS total_count
		),
		-- SOP records: the predicate of core.splitProcedureRefs. via = load_skills is a load by the agent itself;
		-- anything else was offered to it (the knowledge pre-step).
		sop_refs AS (
			SELECT r.conversation_id, r.message_id, r.created_at, r.metadata->>'via' = 'load_skills' AS loaded
			FROM llm_conversation_references r
			WHERE r.conversation_id IN (SELECT id::text FROM completed_conversations)
				AND r.reference_type = 'knowledge_base'
				AND r.metadata->>'kind' IN ('kb_document', 'skill')
				AND r.metadata->>'purpose' = 'procedure'
				AND COALESCE(r.metadata->>'kb_id', '') <> ''
				AND COALESCE(r.metadata->>'document_id', '') <> ''
		),
		-- Each conversation's first SOP record, timed from the start of the run (its message) that recorded it.
		-- Both columns are written by the database's now(), so the subtraction needs no time-zone handling.
		sop_first AS (
			SELECT DISTINCT ON (s.conversation_id) s.conversation_id,
				EXTRACT(EPOCH FROM (s.created_at - m.created_at)) AS seconds
			FROM sop_refs s
			JOIN llm_conversation_messages m
				ON m.id = CASE WHEN s.message_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN s.message_id::uuid END
			ORDER BY s.conversation_id, s.created_at
		),
		sop AS (
			SELECT
				(SELECT COUNT(DISTINCT conversation_id) FROM sop_refs) AS found,
				(SELECT COUNT(DISTINCT conversation_id) FROM sop_refs WHERE loaded) AS followed,
				(SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY GREATEST(seconds, 0)) FROM sop_first) AS median_seconds
		),
		-- The first run of each conversation: its first message, and the stage messages of the same
		-- investigation run when it has one.
		first_message AS (
			SELECT DISTINCT ON (m.conversation_id) m.conversation_id, m.id, m.created_at, m.status,
				m.metadata->>'investigation_run_id' AS run_id
			FROM llm_conversation_messages m
			WHERE m.conversation_id IN (SELECT id FROM completed_conversations)
				AND m.message_type = 'generation'
				AND m.role = 'human'
			ORDER BY m.conversation_id, m.created_at, m.id
		),
		first_run AS (
			SELECT f.conversation_id, EXTRACT(EPOCH FROM (MAX(m.responded_at) - f.created_at)) AS seconds
			FROM first_message f
			JOIN llm_conversation_messages m
				ON m.conversation_id = f.conversation_id
				AND m.message_type = 'generation'
				AND m.role = 'human'
				AND (m.id = f.id OR (f.run_id IS NOT NULL AND m.metadata->>'investigation_run_id' = f.run_id))
			WHERE f.status = 'COMPLETED'
			GROUP BY f.conversation_id, f.created_at
			HAVING bool_and(m.responded_at IS NOT NULL)
		),
		run_time AS (
			SELECT COUNT(*) AS measured, percentile_cont(0.5) WITHIN GROUP (ORDER BY GREATEST(seconds, 0)) AS median_seconds
			FROM first_run
		),
		-- The alert an investigation ran for: its title names the event ("Event details - <event id>").
		conversation_event AS (
			SELECT id, substring(title FROM '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}')::uuid AS event_id
			FROM completed_conversations
			WHERE title ~ '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'
		),
		-- A fix was proposed when the alert's current remediation plan, the one the Remediation tab shows
		-- (event_analysis_mapping), has at least one action. Matched as text, not cast to jsonb, so one
		-- malformed row cannot fail the whole read.
		fix AS (
			SELECT COUNT(DISTINCT ce.id) AS proposed
			FROM conversation_event ce
			JOIN event_analysis_mapping mp ON mp.event_id = ce.event_id AND mp.analysis_type = 'remediation'
			JOIN event_log_analysis a ON a.id = mp.analysis_id
			WHERE a.status = 'COMPLETED'
				AND a.analysis ~ '"actions"\s*:\s*\[\s*\{'
		),
		-- Noise reduction, on the accounts with an incident open during the window: the alerts that arrived in the
		-- window against the incidents opened in it. Of the alerts, duplicates were folded into another alert, and a
		-- P2/P3 alert opens an incident only when it fires together with related alerts (triage openLoneIncident).
		-- Pinned to the caller's tenant (every requested account is in it) to stay on the (tenant, account,
		-- created_at) index; without one, the accounts' tenant.
		noise_alerts AS (
			SELECT
				COUNT(*) AS total,
				COUNT(*) FILTER (WHERE e.nb_status = 'DUPLICATE') AS duplicates,
				COUNT(*) FILTER (WHERE e.nb_status IS DISTINCT FROM 'DUPLICATE' AND e.computed_priority IN ('P2', 'P3')) AS low_priority
			FROM events e
			WHERE e.tenant = COALESCE(NULLIF($%[6]d::text, '')::uuid,
					(SELECT ca.tenant FROM cloud_accounts ca WHERE ca.id = ANY($1::uuid[]) ORDER BY ca.tenant LIMIT 1))
				AND e.cloud_account_id = ANY($1::uuid[])
				AND e.created_at >= $2
				AND e.created_at <= $3
				AND EXISTS (
					SELECT 1 FROM incidents i
					WHERE i.cloud_account_id = e.cloud_account_id AND i.status <> 'merged'
						AND i.started_at <= $3 AND (i.closed_at IS NULL OR i.closed_at >= $2)
				)
		),
		noise_incidents AS (
			SELECT COUNT(*) AS opened
			FROM incidents i
			WHERE i.cloud_account_id = ANY($1::uuid[])
				AND i.status <> 'merged'
				AND i.started_at >= $2
				AND i.started_at <= $3
		),
		-- Root cause ready: from the alert's arrival to its automatic investigation's finished root-cause stage (the
		-- mapped 'investigation' row), once per alert, on the same alerts as pick-up.
		root_cause AS (
			SELECT COUNT(*) AS measured, percentile_cont(0.5) WITHIN GROUP (ORDER BY seconds) AS median_seconds
			FROM (
				SELECT ce.event_id, MIN(EXTRACT(EPOCH FROM (COALESCE(i.updated_at, i.recorded_at) - e.created_at))) AS seconds
				FROM conversation_event ce
				JOIN event_analysis_mapping mp ON mp.event_id = ce.event_id AND mp.analysis_type = 'log_analysis'
				JOIN event_log_analysis a ON a.id = mp.analysis_id
				JOIN event_analysis_mapping mi ON mi.event_id = ce.event_id AND mi.analysis_type = 'investigation'
				JOIN event_log_analysis i ON i.id = mi.analysis_id
				JOIN events e ON e.id = ce.event_id
				WHERE a.trigger = 'automatic' AND i.status = 'COMPLETED'
				GROUP BY ce.event_id
			) rc
			WHERE seconds >= 0
		),
		-- Checks: an investigation's own top-level tool calls that read a data source, by source. The source is the
		-- tool, or for a shell command its program (after an optional VAR=$( wrapper; nbctl by its subcommand).
		-- Local work (python3, jq, cat, ls), notes, SOP loading and critique are not checks. A question handed to a
		-- source's agent (logs, metrics, traces, code_analyzer, github, postgres) is one check of that source.
		check_calls AS (
			SELECT tc.conversation_id,
				CASE
					WHEN tc.tool_name IN ('kubectl_execute') OR cmd.word IN ('kubectl', 'helm') THEN 'k8s'
					WHEN tc.tool_name IN ('aws_execute', 'gcloud_execute', 'azure_execute', 'resource_search_execute',
						'cloud_resource_search_execute', 'vm_execute', 'vm_list_execute', 'server_command_executor')
						OR cmd.word IN ('aws', 'gcloud', 'gsutil', 'bq', 'az') THEN 'cloud'
					WHEN tc.tool_name IN ('logs_execute_v2', 'fetch_logs_direct', 'logs') OR cmd.word = 'nbctl logs' THEN 'logs'
					WHEN tc.tool_name IN ('prometheus_execute', 'analyze_metric_series', 'metrics_list', 'metrics', 'metrics_label_values',
						'metrics_series_match', 'metrics_labels_list', 'datadog_metrics_execute', 'promql_query', 'search_metrics',
						'site24x7_metrics', 'sciencelogic_metrics', 'anomaly_execute')
						OR cmd.word = 'nbctl metrics' THEN 'metrics'
					WHEN tc.tool_name IN ('traces_execute', 'traces', 'datadog_traces_execute') OR cmd.word = 'nbctl traces' THEN 'traces'
					WHEN tc.tool_name IN ('code_analyzer', 'cli', 'file_view', 'rg', 'file_find', 'git', 'repo_clone', 'github_execute',
						'gh', 'glab', 'git_fetch', 'load_repo_context', 'github')
						OR cmd.word IN ('gh', 'git', 'glab') THEN 'code'
					WHEN tc.tool_name IN ('postgres_query_execute', 'postgres') OR cmd.word IN ('psql', 'mysql', 'redis-cli') THEN 'databases'
				END AS source
			FROM llm_conversation_tool_calls tc
			CROSS JOIN LATERAL (
				SELECT CASE WHEN tc.tool_name = 'shell_execute' THEN
					substring(tc.parameters FROM '"command"\s*:\s*"\s*(?:[A-Za-z_]+=\$\()?(nbctl\s+(?:logs|metrics|traces)|[a-z0-9_-]+)')
				END AS raw
			) w
			CROSS JOIN LATERAL (SELECT regexp_replace(w.raw, '\s+', ' ', 'g') AS word) cmd
			WHERE tc.conversation_id IN (SELECT id FROM completed_conversations)
				AND tc.metadata->>'parent_tool_call_id' IS NULL
		),
		checks_per_conversation AS (
			SELECT cc.id, COUNT(k.source) AS checks, COUNT(DISTINCT k.source) AS sources
			FROM completed_conversations cc
			LEFT JOIN check_calls k ON k.conversation_id = cc.id AND k.source IS NOT NULL
			GROUP BY cc.id
		),
		checks AS (
			SELECT
				COALESCE(SUM(checks), 0) AS total,
				percentile_cont(0.5) WITHIN GROUP (ORDER BY checks) AS median,
				COUNT(*) FILTER (WHERE sources >= 2) AS two_plus,
				COUNT(*) FILTER (WHERE sources >= 3) AS three_plus
			FROM checks_per_conversation
		),
		-- Off-hours: finished investigations that started outside 09:00-18:00 Monday to Friday in the viewer's zone.
		-- A zone the database does not know is read as UTC rather than failing the whole read.
		off_hours_zone AS (
			SELECT COALESCE((SELECT name FROM pg_timezone_names WHERE name = $%[5]d::text LIMIT 1), 'UTC') AS name
		),
		off_hours AS (
			SELECT COUNT(*) FILTER (WHERE EXTRACT(ISODOW FROM t) IN (6, 7) OR EXTRACT(HOUR FROM t) < 9 OR EXTRACT(HOUR FROM t) >= 18) AS count
			FROM (
				SELECT (cc.created_at AT TIME ZONE 'UTC') AT TIME ZONE (SELECT name FROM off_hours_zone) AS t
				FROM completed_conversations cc
			) local
		),
		-- Pick-up: from the alert's arrival to the start of its automatic run, once per alert. Alerts whose
		-- current analysis a person started (on view, re-run, runbook) are left out: that wait is the
		-- person's. A run that predates the event was reused from an earlier firing and is not this
		-- alert's wait.
		-- recorded_at is the run's start: every new run claims a new row (events.RunOfEvent reads it the same way).
		pickup AS (
			SELECT COUNT(*) AS measured, percentile_cont(0.5) WITHIN GROUP (ORDER BY seconds) AS median_seconds
			FROM (
				SELECT DISTINCT ce.event_id, EXTRACT(EPOCH FROM (a.recorded_at - e.created_at)) AS seconds
				FROM conversation_event ce
				JOIN event_analysis_mapping mp ON mp.event_id = ce.event_id AND mp.analysis_type = 'log_analysis'
				JOIN event_log_analysis a ON a.id = mp.analysis_id
				JOIN events e ON e.id = ce.event_id
				WHERE a.trigger = 'automatic'
			) p
			WHERE seconds >= 0
		),
		-- Started investigations that did not finish: FAILED (an error), KILLED (interrupted, the worker stopped
		-- mid-run) and TERMINATED (closed after a question it asked went unanswered). Still-running ones are neither.
		unfinished AS (
			SELECT
				COUNT(*) FILTER (WHERE status = 'FAILED') AS failed,
				COUNT(*) FILTER (WHERE status = 'KILLED') AS interrupted,
				COUNT(*) FILTER (WHERE status = 'TERMINATED') AS lapsed
			FROM filtered_conversations
		),
		-- The most common errors of the failed ones: the first line of the last run's answer, which is the error the
		-- chat shows.
		failure_reasons AS (
			SELECT reason, COUNT(*) AS count
			FROM (
				SELECT left(split_part(COALESCE(l.response, ''), E'\n', 1), 160) AS reason
				FROM filtered_conversations f
				JOIN LATERAL (
					SELECT m.response FROM llm_conversation_messages m
					WHERE m.conversation_id = f.id AND m.role = 'human' AND m.message_type = 'generation'
					ORDER BY m.created_at DESC LIMIT 1
				) l ON true
				WHERE f.status = 'FAILED'
			) r
			WHERE reason <> ''
			GROUP BY reason
			ORDER BY count DESC, reason
			LIMIT 3
		),
		-- How each investigation run started, one row per run (a re-run claims a new row and keeps the old one).
		-- Rows from before the trigger was recorded have none and are left out.
		runs AS (
			SELECT
				COUNT(*) FILTER (WHERE a.trigger = 'automatic') AS automatic,
				COUNT(*) FILTER (WHERE a.trigger = 'on_view') AS on_view,
				COUNT(*) FILTER (WHERE a.trigger = 'rerun') AS rerun,
				COUNT(*) FILTER (WHERE a.trigger = 'runbook') AS runbook,
				COUNT(*) AS total
			FROM event_log_analysis a
			WHERE a.cloud_account_id = ANY($1::uuid[])
				AND a.analysis_type = 'log_analysis'
				AND a.trigger IS NOT NULL
				AND a.recorded_at >= $2
				AND a.recorded_at <= $3
		),
		-- Fixes recorded on these accounts' alerts in the window (event_resolution, the Remediation tab's record):
		-- steps of a fix plan a person ran (declined ones were not run), the verdict the tab shows for each, and the
		-- pull requests the agent raised. A step that undid an earlier one is a rollback, never a fix: the verdict's
		-- own rule (remediation_verdict.go rollback).
		fix_records AS (
			SELECT r.type, r.status, r.resolver_type, r.pr_lifecycle_state, r.data,
				r.type = 'CommandExecution' AND r.data ? 'plan_version'
					AND NOT (lower(COALESCE(r.data->>'slot', '')) = 'rollback' OR COALESCE(r.data->>'step', '') LIKE '%%:rollback')
					AS plan_step
			FROM event_resolution r
			JOIN events e ON e.id = r.event_id
			WHERE e.cloud_account_id = ANY($1::uuid[])
				AND r.created_at >= $2
				AND r.created_at <= $3
				AND r.type IN ('CommandExecution', 'PullRequest')
		),
		fixes AS (
			SELECT
				COUNT(*) FILTER (WHERE plan_step AND status <> 'Declined') AS steps_run,
				COUNT(*) FILTER (WHERE plan_step AND status = 'Success') AS steps_succeeded,
				COUNT(*) FILTER (WHERE plan_step AND data->'followup'->>'verdict' = 'fixed') AS fixed,
				COUNT(*) FILTER (WHERE plan_step AND data->'followup'->>'verdict' = 'not_fixed') AS not_fixed,
				COUNT(*) FILTER (WHERE plan_step AND data->'followup'->>'verdict' = 'unclear') AS unclear,
				COUNT(*) FILTER (WHERE plan_step AND data->'followup'->>'verdict' = 'cleared_before_change') AS cleared_before,
				COUNT(*) FILTER (WHERE type = 'PullRequest' AND resolver_type = 'NBLLM') AS prs_raised,
				COUNT(*) FILTER (WHERE type = 'PullRequest' AND resolver_type = 'NBLLM' AND pr_lifecycle_state = 'merged') AS prs_merged
			FROM fix_records
		),
		feedback AS (
			SELECT
				COUNT(*) FILTER (WHERE f.useful) AS helpful,
				COUNT(*) FILTER (WHERE f.useful = false) AS not_helpful
			FROM llm_conversation_feedback f
			WHERE f.module = 'investigate'
				AND f.cloud_account_id = ANY($1::uuid[])
				AND f.updated_at >= $2
				AND f.updated_at <= $3
		)
		SELECT
			(SELECT completed_count FROM counts) AS completed_count,
			(SELECT total_count FROM counts) AS total_count,
			(SELECT seconds FROM wall_time) AS wall_time,
			(SELECT seconds FROM agent_time) AS agent_time,
			(SELECT seconds FROM tool_time) AS tool_time,
			(SELECT found FROM sop) AS sop_found,
			(SELECT followed FROM sop) AS sop_followed,
			COALESCE((SELECT median_seconds FROM sop), 0) AS median_seconds_to_sop,
			(SELECT measured FROM run_time) AS first_run_measured,
			COALESCE((SELECT median_seconds FROM run_time), 0) AS median_first_run_seconds,
			(SELECT helpful FROM feedback) AS helpful_votes,
			(SELECT not_helpful FROM feedback) AS not_helpful_votes,
			(SELECT proposed FROM fix) AS fix_proposed,
			(SELECT measured FROM pickup) AS pickup_measured,
			COALESCE((SELECT median_seconds FROM pickup), 0) AS median_pickup_seconds,
			(SELECT measured FROM root_cause) AS root_cause_measured,
			COALESCE((SELECT median_seconds FROM root_cause), 0) AS median_root_cause_seconds,
			(SELECT failed FROM unfinished) AS failed,
			(SELECT interrupted FROM unfinished) AS interrupted,
			(SELECT lapsed FROM unfinished) AS lapsed,
			COALESCE((SELECT json_agg(json_build_object('reason', reason, 'count', count) ORDER BY count DESC, reason) FROM failure_reasons), '[]')::text AS failure_reasons,
			(SELECT automatic FROM runs) AS runs_automatic,
			(SELECT on_view FROM runs) AS runs_on_view,
			(SELECT rerun FROM runs) AS runs_rerun,
			(SELECT runbook FROM runs) AS runs_runbook,
			(SELECT total FROM runs) AS runs_total,
			(SELECT steps_run FROM fixes) AS fix_steps_run,
			(SELECT steps_succeeded FROM fixes) AS fix_steps_succeeded,
			(SELECT fixed FROM fixes) AS fix_verdict_fixed,
			(SELECT not_fixed FROM fixes) AS fix_verdict_not_fixed,
			(SELECT unclear FROM fixes) AS fix_verdict_unclear,
			(SELECT cleared_before FROM fixes) AS fix_verdict_cleared_before,
			(SELECT prs_raised FROM fixes) AS fix_prs_raised,
			(SELECT prs_merged FROM fixes) AS fix_prs_merged,
			(SELECT total FROM checks) AS checks_total,
			COALESCE((SELECT median FROM checks), 0) AS median_checks,
			(SELECT two_plus FROM checks) AS sources_two_plus,
			(SELECT three_plus FROM checks) AS sources_three_plus,
			(SELECT count FROM off_hours) AS off_hours,
			(SELECT name FROM off_hours_zone) AS off_hours_zone,
			(SELECT total FROM noise_alerts) AS noise_alerts,
			(SELECT duplicates FROM noise_alerts) AS noise_duplicates,
			(SELECT low_priority FROM noise_alerts) AS noise_low_priority,
			(SELECT opened FROM noise_incidents) AS noise_incidents;`,
		sourceClause, excludedTitleClause, eventScopedClause, MaxMeasuredDurationSeconds, timeZoneArg, tenantArg)

	var result struct {
		CompletedCount int     `db:"completed_count"`
		TotalCount     int     `db:"total_count"`
		WallTime       float64 `db:"wall_time"`
		AgentTime      float64 `db:"agent_time"`
		ToolTime       float64 `db:"tool_time"`
		SopFound       int     `db:"sop_found"`
		SopFollowed    int     `db:"sop_followed"`
		SecondsToSop   float64 `db:"median_seconds_to_sop"`
		RunMeasured    int     `db:"first_run_measured"`
		RunSeconds     float64 `db:"median_first_run_seconds"`
		HelpfulVotes   int     `db:"helpful_votes"`
		NotHelpful     int     `db:"not_helpful_votes"`
		FixProposed    int     `db:"fix_proposed"`
		PickupMeasured int     `db:"pickup_measured"`
		PickupSeconds  float64 `db:"median_pickup_seconds"`
		RootCauseCount int     `db:"root_cause_measured"`
		RootCauseSecs  float64 `db:"median_root_cause_seconds"`
		ChecksTotal    int     `db:"checks_total"`
		MedianChecks   float64 `db:"median_checks"`
		SourcesTwo     int     `db:"sources_two_plus"`
		SourcesThree   int     `db:"sources_three_plus"`
		OffHours       int     `db:"off_hours"`
		OffHoursZone   string  `db:"off_hours_zone"`
		NoiseAlerts    int     `db:"noise_alerts"`
		NoiseDupes     int     `db:"noise_duplicates"`
		NoiseLow       int     `db:"noise_low_priority"`
		NoiseIncidents int     `db:"noise_incidents"`
		Failed         int     `db:"failed"`
		Interrupted    int     `db:"interrupted"`
		Lapsed         int     `db:"lapsed"`
		FailureReasons string  `db:"failure_reasons"`
		RunsAutomatic  int     `db:"runs_automatic"`
		RunsOnView     int     `db:"runs_on_view"`
		RunsRerun      int     `db:"runs_rerun"`
		RunsRunbook    int     `db:"runs_runbook"`
		RunsTotal      int     `db:"runs_total"`
		StepsRun       int     `db:"fix_steps_run"`
		StepsSucceeded int     `db:"fix_steps_succeeded"`
		Fixed          int     `db:"fix_verdict_fixed"`
		NotFixed       int     `db:"fix_verdict_not_fixed"`
		Unclear        int     `db:"fix_verdict_unclear"`
		ClearedBefore  int     `db:"fix_verdict_cleared_before"`
		PRsRaised      int     `db:"fix_prs_raised"`
		PRsMerged      int     `db:"fix_prs_merged"`
	}

	if err := chat.dbManager.Db.Get(&result, query, args...); err != nil {
		slog.Error("GetConversationTimeAggregates: query failed", "error", err, "account_ids", filter.AccountIDs)
		return ConversationTimeAggregates{}, fmt.Errorf("GetConversationTimeAggregates: %w", err)
	}

	var reasons []FailureReason
	if err := json.Unmarshal([]byte(result.FailureReasons), &reasons); err != nil {
		return ConversationTimeAggregates{}, fmt.Errorf("GetConversationTimeAggregates: failure reasons: %w", err)
	}

	return ConversationTimeAggregates{
		CompletedCount:              result.CompletedCount,
		TotalCount:                  result.TotalCount,
		TotalWallTimeSeconds:        result.WallTime,
		TotalAgentActiveTimeSeconds: result.AgentTime,
		TotalToolTimeSeconds:        result.ToolTime,
		SopFoundCount:               result.SopFound,
		SopFollowedCount:            result.SopFollowed,
		MedianSecondsToSop:          result.SecondsToSop,
		FirstRunMeasuredCount:       result.RunMeasured,
		MedianFirstRunSeconds:       result.RunSeconds,
		HelpfulVotes:                result.HelpfulVotes,
		NotHelpfulVotes:             result.NotHelpful,
		FixProposedCount:            result.FixProposed,
		PickupMeasuredCount:         result.PickupMeasured,
		MedianPickupSeconds:         result.PickupSeconds,
		RootCauseMeasuredCount:      result.RootCauseCount,
		MedianRootCauseSeconds:      result.RootCauseSecs,
		ChecksTotal:                 result.ChecksTotal,
		MedianChecks:                result.MedianChecks,
		SourcesTwoPlus:              result.SourcesTwo,
		SourcesThreePlus:            result.SourcesThree,
		OffHoursCount:               result.OffHours,
		OffHoursTimeZone:            result.OffHoursZone,
		AlertsReceived:              result.NoiseAlerts,
		AlertsDuplicate:             result.NoiseDupes,
		AlertsLowPriority:           result.NoiseLow,
		IncidentsOpened:             result.NoiseIncidents,
		FailedCount:                 result.Failed,
		InterruptedCount:            result.Interrupted,
		LapsedCount:                 result.Lapsed,
		FailureReasons:              reasons,
		RunsAutomatic:               result.RunsAutomatic,
		RunsOnView:                  result.RunsOnView,
		RunsRerun:                   result.RunsRerun,
		RunsRunbook:                 result.RunsRunbook,
		RunsTotal:                   result.RunsTotal,
		FixStepsRun:                 result.StepsRun,
		FixStepsSucceeded:           result.StepsSucceeded,
		FixVerdictFixed:             result.Fixed,
		FixVerdictNotFixed:          result.NotFixed,
		FixVerdictUnclear:           result.Unclear,
		FixVerdictClearedBefore:     result.ClearedBefore,
		FixPRsRaised:                result.PRsRaised,
		FixPRsMerged:                result.PRsMerged,
	}, nil
}
