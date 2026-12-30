package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"nudgebee/llm/attachments"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/knowledge"
	"nudgebee/llm/llms/classify"
	"nudgebee/llm/llms/googleai"
	llmruntime "nudgebee/llm/llms/runtime"
	nbprompts "nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	toolcore "nudgebee/llm/tools/core"

	"log/slog"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/prompts"
)

// Maximum length for database varchar columns (standard is 255)
const maxDBColumnLength = 250 // Using 250 to leave some safety margin

func guessAgentStatusFromResponse(plannerResponse NBAgentPlannerExecutorResponse) AgentExecutionStatus {
	if plannerResponse.Status == AgentExecutionStatusFail || plannerResponse.Status == AgentExecutionStatusWaiting || plannerResponse.Status == AgentExecutionStatusSkipped {
		return plannerResponse.Status
	}

	response := plannerResponse.Response

	if len(response) == 0 {
		return AgentExecutionStatusFail
	}
	response = strings.TrimSpace(response)
	response = strings.ToLower(response)

	if response == "[]" || response == "{}" || response == "null" || response == "none" || response == "no action" {
		return AgentExecutionStatusFail
	}

	if strings.HasSuffix(response, "agent not finished") || strings.HasSuffix(response, "agent:noaction") || strings.HasSuffix(response, "error:") {
		return AgentExecutionStatusFail
	}

	// A structured answer is judged by its shape, not its prose: a complete
	// payload that quotes a log line ("unable to fetch …") is not a failure.
	if structured, failed := toolcore.StructuredResponseFailed(response); structured {
		if failed {
			return AgentExecutionStatusFail
		}
		return AgentExecutionStatusSuccess
	}

	if strings.Contains(response, `"error"`) || strings.Contains(response, "bedrock runtime") || strings.HasSuffix(response, "none is not a valid tool") {
		return AgentExecutionStatusFail
	}

	if strings.Contains(response, "unable to fetch") || strings.Contains(response, "unfortunately") {
		return AgentExecutionStatusFail
	}

	if strings.Contains(response, toolcore.ErrUnableToFetchData.Error()) || strings.Contains(response, llmruntime.ErrLlmUnableToGenerateSentinel.Error()) {
		return AgentExecutionStatusFail
	}

	// egressfilter blocks are persisted with the user-safe message as the
	// agent's response text (no "error: agent unable to process request"
	// prefix, deliberately — see ErrLlmUnableToGenerate). Without this
	// check, a blocked turn would classify as Success and a parent planner
	// would happily build on a non-answer.
	if strings.Contains(response, egressfilter.BlockedMessageMarker) {
		return AgentExecutionStatusFail
	}

	return AgentExecutionStatusSuccess
}

// normalizeAgentStatus maps an agent's status to the stored value, so the metric
// and the row cannot disagree: custom agents report "FAILED"/"WAITING".
func normalizeAgentStatus(status AgentExecutionStatus) AgentExecutionStatus {
	switch {
	case strings.EqualFold(string(status), string(AgentExecutionStatusWaiting)) || strings.EqualFold(string(status), string(ConversationStatusWaiting)):
		return AgentExecutionStatusWaiting
	case strings.EqualFold(string(status), string(AgentExecutionStatusWaitingForClientTool)) || strings.EqualFold(string(status), string(ConversationStatusWaitingForClientTool)):
		return AgentExecutionStatusWaitingForClientTool
	case strings.EqualFold(string(status), string(AgentExecutionStatusFail)) || strings.EqualFold(string(status), string(ConversationStatusFailed)):
		return AgentExecutionStatusFail
	default:
		return AgentExecutionStatusSuccess
	}
}

// sanitizeErrorForUser checks for sensitive or low-level errors and returns a user-friendly message.
func sanitizeErrorForUser(err error) string {
	if err == nil {
		return ""
	}
	if msg, ok := llmruntime.LLMFailureMessage(err); ok {
		return msg
	}
	errStr := err.Error()

	// This is an actionable account misconfiguration, but the raw error also
	// contains internal account and agent identifiers.
	if strings.Contains(strings.ToLower(errStr), "no llm configuration found") {
		return "This account has no default AI provider configured, so requests can't be processed. Ask an account admin to open Integrations → LLM Providers and mark one as the default."
	}
	// Check for common DB connection/timeout errors
	// This list can be expanded based on observed errors
	sensitivePatterns := []string{
		"i/o timeout",
		"connection refused",
		"read tcp",
		"write tcp",
		"dial tcp",
		"sql:",
		"pq:",
	}

	for _, pattern := range sensitivePatterns {
		if strings.Contains(strings.ToLower(errStr), pattern) {
			return "An internal system error occurred while processing your request. Please try again later."
		}
	}

	// Planner errors carry internals ("react4: llm generate: ...") #39704. The classifier
	// matches substrings ("connection", "500"), so only provider errors reach it.
	switch {
	case errors.Is(err, ErrParseFailure) || errors.Is(err, errSummaryTextToolCall):
		return runStoppedEarlyMessage
	case errors.Is(err, llmruntime.ErrLlmUnableToGenerateSentinel) || errors.Is(err, llmruntime.ErrLLMRateLimited) ||
		errors.Is(err, llmruntime.ErrLLMRequestTooLarge) || errors.Is(err, llmruntime.ErrLLMServiceUnavailable):
		if safe := llmruntime.ClassifyUserFacingLLMError(err); safe != nil {
			return safe.Error()
		}
		return providerErrorMessage
	}

	return errStr
}

// User-facing text: unusable model reply / unclassified provider error.
const (
	runStoppedEarlyMessage = "The investigation stopped before it finished because the AI model returned a reply that could not be used. Please try again."
	providerErrorMessage   = "The investigation stopped because the AI service returned an error. Please try again, or contact your administrator if it keeps happening."
)

// applyAgentModelTier returns a context whose ContextKeyModelTier reflects the
// agent's declared model category — defaulting to Retrieval when the agent
// declares none (see agentModelCategory).
//
// Always stamping the value matters because sub-agents are invoked with the
// parent's context (see factory_agent.go), which may already carry the parent
// investigation's Reasoning tier. A naive "set only when declared" would let a
// category-less tool agent (kubectl, logs, postgres, …) inherit that tier and
// silently run on the expensive Reasoning-tier (pro) model. Stamping every
// agent — Retrieval by default — confines the pro tier to the orchestrators
// that explicitly opt into Reasoning.
func applyAgentModelTier(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	// A zero-value security.RequestContext has a nil internal context.Context
	// (e.g., tests that build planner stubs with `&security.RequestContext{}`).
	// Guard so context.WithValue never gets a nil parent — mirrors the same
	// defensive check in modelTierFromContext (llm_config.go).
	goCtx := ctx.GetContext()
	if goCtx == nil {
		goCtx = context.Background()
	}
	return security.NewRequestContext(
		context.WithValue(goCtx, llmruntime.ContextKeyModelTier, resolveModelTier(ctx, agent, request)),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)
}

// resolveModelTier returns the model tier stamped for this turn. By default it is
// the agent's declared category (agentModelCategory). When query model-downshift is
// enabled, a TOP-LEVEL plain-retrieval turn on a Reasoning-tier orchestrator is
// downshifted Reasoning → Summary: a query needs tool orchestration + formatting,
// not deep causal reasoning, so it runs on the cheaper/faster Summary-tier model.
// It keys off isTopLevelPlainRetrievalTurn — the SAME signal as the lean prompt
// variant — so tier + prompt variant + (model-keyed) cache slot stay consistent.
// Investigations and sub-agents (isTopLevelPlainRetrievalTurn == false, or a non-
// Reasoning base) keep their tier, so this only ever shifts the top-level query case.
// A turn that carries ANY explicit model configuration (hasExplicitModelConfig) is
// never downshifted: the flag optimizes the default resolution path only, and a
// user-chosen provider/model, per-tier pick, or config pin must resolve exactly as
// chosen — same principle as tierPinFor (llm_config.go).
// This shared executor policy runs before engine selection, so ReAct3 and ReAct4
// resolve their models (and ReAct4 native-tool capability) using the same tier.
func resolveModelTier(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest) llmruntime.ModelTier {
	base := agentModelCategory(agent)
	if config.Config.LlmServerOrchestratorQueryModelDownshiftEnabled &&
		base == llmruntime.ModelTierReasoning &&
		isTopLevelPlainRetrievalTurn(request) &&
		!hasExplicitModelConfig(ctx) {
		return llmruntime.ModelTierSummary
	}
	return base
}

// hasExplicitModelConfig reports whether the request or conversation carries a
// user-chosen model configuration: a blanket provider+model override, per-tier
// picks, or a config-source pin. All four keys are stamped on the request context
// by conversation.go before the executor runs — including the conversation-sticky
// pin, which falls back to the stored conversation row there.
func hasExplicitModelConfig(ctx *security.RequestContext) bool {
	if ctx == nil {
		return false
	}
	goCtx := ctx.GetContext()
	if goCtx == nil {
		return false
	}
	if p, _ := goCtx.Value(llmruntime.ContextKeyLlmProviderOverride).(string); p != "" {
		return true
	}
	if m, _ := goCtx.Value(llmruntime.ContextKeyLlmModelOverride).(string); m != "" {
		return true
	}
	if v, ok := goCtx.Value(llmruntime.ContextKeyLlmTierModelOverrides).(llmruntime.ConversationTierOverrides); ok && v.HasAny() {
		return true
	}
	if s, _ := goCtx.Value(llmruntime.ContextKeyLlmConfigSourceOverride).(string); s != "" {
		return true
	}
	return false
}

// promptVariantForRequest returns the prompt/cache variant for a turn. Only a
// TOP-LEVEL plain-retrieval (query) turn gets a non-default variant; investigations,
// sub-agents, and degenerate queries resolve to "" (full/default prompt + its cache
// slot). Query turns use promptVariantLean, which drops investigation-only
// overlays and the RCA answer-format spec while retaining a distinct cache slot.
// Classification uses isTopLevelPlainRetrievalTurn — the same canonical signal that
// drives the model-tier downshift — so prompt variant, cache slot, and tier agree.
func promptVariantForRequest(request NBAgentRequest) string {
	if !isTopLevelPlainRetrievalTurn(request) {
		return ""
	}
	return llmruntime.PromptVariantLean
}

// isTopLevelPlainRetrievalTurn reports whether this is a TOP-LEVEL, non-investigation
// ("query" / plain-retrieval) turn. It is the single classification that drives BOTH
// the lean prompt variant (promptVariantForRequest) and the query model downshift
// (resolveModelTier), each behind its own flag — so tier, prompt variant, and cache
// slot always agree on the same signal. Uses OriginalQuery (the user's verbatim
// top-level question, falling back to Query) so a delegated sub-agent brief never
// drives the shape; sub-agents and investigation turns are false. A degenerate/empty
// query is false (keep the full prompt + Reasoning tier rather than stripping either
// on an unknown query).
func isTopLevelPlainRetrievalTurn(request NBAgentRequest) bool {
	isTopLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
	if !isTopLevel {
		return false
	}
	query := request.OriginalQuery
	if query == "" {
		query = request.Query
	}
	if query == "" {
		return false
	}
	if IsInvestigationRequestTask(query) || request.ConversationSource == ConversationSourceInvestigation {
		return false
	}
	return true
}

// applyPromptVariant stamps ContextKeyPromptVariant with the turn's prompt shape.
// It ALWAYS (re)stamps — mirroring applyAgentModelTier — so a sub-agent invoked
// with the parent's context does not INHERIT the parent's "lean" variant: a
// top-level plain-retrieval turn resolves to promptVariantLean, and everything
// else (sub-agents, investigations, feature disabled) resolves to "" (full),
// which keeps the prompt and cache key byte-identical to the pre-change behavior.
func applyPromptVariant(ctx *security.RequestContext, request NBAgentRequest) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	goCtx := ctx.GetContext()
	if goCtx == nil {
		goCtx = context.Background()
	}
	return security.NewRequestContext(
		context.WithValue(goCtx, llmruntime.ContextKeyPromptVariant, promptVariantForRequest(request)),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)
}

// classifyTaskType labels a TOP-LEVEL turn as taskTypeQuery (plain retrieval) or
// taskTypeInvestigation (RCA), or "" for a sub-agent / degenerate request. It is
// the flag-free classification behind promptVariantForRequest (same top-level +
// IsInvestigationRequestTask signal), split out so it can be persisted on every
// token-usage row regardless of whether the lean-prompt / tier-downshift flags are
// on — that is what makes query-vs-investigation segmentation and classifier-miss
// audits possible in post-run review.
func classifyTaskType(request NBAgentRequest) string {
	isTopLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
	if !isTopLevel {
		return ""
	}
	query := request.OriginalQuery
	if query == "" {
		query = request.Query
	}
	if query == "" {
		return ""
	}
	if IsInvestigationRequestTask(query) || request.ConversationSource == ConversationSourceInvestigation {
		return llmruntime.TaskTypeInvestigation
	}
	return llmruntime.TaskTypeQuery
}

// applyTaskTypeAttribution stamps ContextKeyTaskType so the token-usage writer can
// persist the turn classification. Sibling of applyPromptVariant; ALWAYS (re)stamps
// so a sub-agent invoked with the parent's context resolves to "" (unclassified)
// rather than inheriting the parent's label.
func applyTaskTypeAttribution(ctx *security.RequestContext, request NBAgentRequest) *security.RequestContext {
	if ctx == nil {
		return nil
	}
	goCtx := ctx.GetContext()
	if goCtx == nil {
		goCtx = context.Background()
	}
	return security.NewRequestContext(
		context.WithValue(goCtx, llmruntime.ContextKeyTaskType, classifyTaskType(request)),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)
}

// chatTurnTypeTask asks a model what IsInvestigationRequestTask decides with keywords.
// Its answer is only logged next to the rules' label, never used (#44078).
var chatTurnTypeTask = classify.ClassificationTask{
	Name: "chat_turn_type",
	Instructions: "A user typed this message to an SRE assistant. Decide whether the user wants a problem investigated: " +
		"finding out why something is broken, failing, slow, unhealthy or behaving unexpectedly, or checking whether something is wrong. " +
		"Anything else is a plain request: fetching data or logs, counting, explaining a concept, looking up a document or runbook, " +
		"running or changing something, or small talk.",
	Options: []classify.ClassificationOption{
		{Label: llmruntime.TaskTypeInvestigation, Description: "The user wants a problem diagnosed or a root cause found, or wants to know whether something is wrong."},
		{Label: llmruntime.TaskTypeQuery, Description: "The user wants data fetched, a concept or document explained, an action performed, or a chat reply."},
	},
}

// Swappable so tests can run the comparison synchronously and stub the classifier.
var (
	runTaskTypeCompare = func(f func()) { go f() }
	classifyTurnType   = classify.Classify
)

// compareTaskType, when LLM_DECISION_MODE_CHAT_TURN_TYPE=on, classifies a first-run top-level user
// chat turn in the background and logs it next to the rules' taskType. Log-only: "on" decides nothing here.
func compareTaskType(ctx *security.RequestContext, request NBAgentRequest, taskType string) {
	mode := strings.ToLower(strings.TrimSpace(config.Config.GetString("llm_decision_mode_chat_turn_type", "")))
	if taskType == "" || request.TopLevelResume || mode != "on" ||
		(request.ConversationSource != ConversationSourceUserInvestigation && request.ConversationSource != ConversationSourceUserInvestigationCLI) {
		return
	}
	query := request.OriginalQuery
	if query == "" {
		query = request.Query
	}
	call := classify.ClassificationCall{UserId: request.UserId, AccountId: request.AccountId,
		ConversationId: request.ConversationId, MessageId: request.MessageId, AgentId: request.AgentId}
	bg := llmruntime.DetachedRequestContext(ctx)
	runTaskTypeCompare(func() {
		defer func() {
			if r := recover(); r != nil {
				bg.GetLogger().Error("agentexecutor: chat turn type comparison panicked", "panic", r)
			}
		}()
		d, err := classifyTurnType(bg, call, chatTurnTypeTask, query)
		attrs := []any{"rules_label", taskType, "classify_label", d.Label(), "valid", d.Valid, "agree", d.Valid && d.Label() == taskType,
			"backend", d.Backend, "fell_back", d.FellBack, "decision_answer", d.DecisionAnswer, "latency_ms", d.Latency.Milliseconds(),
			"conversation_id", request.ConversationId, "message_id", request.MessageId}
		if d.Confidence != nil {
			attrs = append(attrs, "confidence", *d.Confidence)
		}
		if err != nil {
			attrs = append(attrs, "error", err.Error())
		}
		bg.GetLogger().Info("chat_turn_type_compare", attrs...)
	})
}

// orchestratorSkillScopeName returns the canonical orchestrator name whose KB
// mappings a mode-variant handle should ALSO resolve, or "" for a non-variant name.
// Orchestrators are registered under one canonical name (<cloud>_orchestrator) and
// several @-invocable mode handles (<cloud>_orchestrator_lean / _direct / _native /
// _delegating). The organic default runs under the canonical name (so KBs mapped to it
// resolve), but a handle's GetName()+aliases do NOT include the canonical name — so a
// skill mapped to <cloud>_orchestrator is invisible when the orchestrator runs/tests
// under any of its handles. Scoping handles back to their canonical base makes skill
// mappings work uniformly across every planner mode and cloud (k8s/aws/gcp/azure/…).
// Additive only: fetchAgentKBs dedups, so returning the base is harmless when unmapped.
func orchestratorSkillScopeName(agentName string) string {
	if i := strings.Index(agentName, "_orchestrator_"); i != -1 {
		return agentName[:i+len("_orchestrator")]
	}
	return ""
}

func executeAgent(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest) (NBAgentResponse, error) {
	// --- Metrics: record start time
	start := time.Now()
	accountID := request.AccountId
	agentName := agent.GetName()
	// Record agent operation start (status = "start")
	common.MetricsAgentOperationsTotal(agentName, "start", accountID)
	ctx.GetLogger().Info("agentexecutor: executing ExecuteAgent from Agent Executor", "for agent", agentName)
	err := common.ValidateStruct(request)
	if err != nil {
		ctx.GetLogger().Info("agentexecutor: validation failed", "error", err)
		// Metrics: record fail
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{}, common.ErrorBadRequest("agentexecutor: unable to complete request, Please try again later")
	}
	if len(request.Query) == 0 {
		// Metrics: record fail
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{}, errors.New("agentexecutor: not enough data")
	}

	// Check if the conversation message has been terminated
	isTerminated, err := checkMessageTerminationStatus(request.MessageId, request.AccountId, request.ConversationId)
	if err != nil {
		ctx.GetLogger().Warn("agentexecutor: unable to get conversation message", "message", request.MessageId)
		// Metrics: record fail
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{}, err
	}

	if isTerminated {
		ctx.GetLogger().Info("agentexecutor: conversation message terminated, stopping execution", "messageId", request.MessageId)
		// Metrics: record fail
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{
			Response:       []string{"Conversation terminated by user."},
			AgentName:      agentName,
			ConversationId: request.ConversationId,
			Status:         ConversationStatusTerminated,
			MessageId:      request.MessageId,
		}, errors.New("conversation terminated")
	}

	request.Query = stripRoutedAgentMention(request.Query)

	// Stamp the agent's declared model category onto the context so every LLM
	// call it makes resolves the category-specific model. Sub-operations may
	// override per call. See applyAgentModelTier for why a category-less agent
	// must RESET (not inherit) the tier.
	ctx = applyAgentModelTier(ctx, agent, request)

	// Stamp the prompt variant (lean vs full) for this turn so the prompt build
	// (planner) and the cache key read one source of truth and never drift.
	// No-op unless the query-lean prompt is enabled AND this is a top-level
	// plain-retrieval turn — sub-agents and investigations keep the full prompt.
	ctx = applyPromptVariant(ctx, request)

	// Stamp the turn classification (query / investigation / "") so the token-usage
	// writer can persist task_type for post-run tier/quality segmentation. Flag-free
	// and side-effect-free — attribution only, does not change model or prompt.
	ctx = applyTaskTypeAttribution(ctx, request)

	// Log-only comparison of the keyword turn type with classify.Classify (#44078); off by default.
	compareTaskType(ctx, request, llmruntime.TaskTypeFromContext(ctx))

	// An agent bound to an extension runs only in that extension's runs; the
	// run's policy then sets up (or refuses) the run.
	err = CheckAgentInRun(agent, RunProfileOf(ctx))
	if err == nil {
		ctx, request, err = policyFor(ctx).StartAgent(ctx, agent, request)
	}
	if err != nil {
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{}, err
	}
	if p, ok := agent.(NBAgentReadOnlyProvider); ok && p.ReadOnly() && request.QueryConfig.ReadOnlyAgent == "" {
		request.QueryConfig.ReadOnlyAgent = agentName
	}
	if name := request.QueryConfig.ReadOnlyAgent; name != "" {
		ctx = withReadOnlyAgent(ctx, name)
	}
	if tenantReadOnly(ctx, accountID) {
		ctx = withReadOnlyTenant(ctx)
	}

	// get history and use it as context - PARALLELIZED
	var messageHistoryFomatter []prompts.MessageFormatter
	var historyErr error
	var existingAgentId uuid.UUID

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		historyStart := time.Now()
		messageHistoryFomatter, historyErr = getExistingHistory(request, ctx)
		ctx.GetLogger().Info("agentexecutor: history loaded", "duration", time.Since(historyStart).String())
	}()

	go func() {
		defer wg.Done()
		if request.AgentId == "" && request.PreviousState != "" {
			existingAgents, err := GetConversationDao().ListConversationAgents(request.MessageId, "")
			if err == nil {
				for _, a := range existingAgents {
					if strings.EqualFold(a.AgentName, agent.GetName()) && (strings.EqualFold(string(a.Status), string(AgentExecutionStatusWaiting)) || strings.EqualFold(string(a.Status), string(AgentExecutionStatusWaitingForClientTool))) {
						existingAgentId = a.ID
						break
					}
				}
			}
		}
	}()

	wg.Wait()

	if historyErr != nil {
		// Metrics: record fail
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return NBAgentResponse{}, historyErr
	}

	// Build conversation context for the agent: message history + distilled context.
	// When ConversationContextEnabled, conversation.go sets request.ConversationContext
	// to the distilled context JSON (LlmUnifiedExtraction from redistillation).
	// We parse it, format the human-readable summary, and prepend it to the message
	// history so the planner sees both long-term facts and recent conversation turns.
	historyStr := messageFormatterToString(messageHistoryFomatter)
	// convFacts collects the fact contents already present in the per-conversation
	// context so that the LTM notebook can suppress redundant entries at injection time.
	var convFacts []string
	if config.Config.ConversationContextEnabled && request.ConversationContext != "" {
		var unified LlmUnifiedExtraction
		if err := common.UnmarshalJson([]byte(request.ConversationContext), &unified); err == nil {
			for _, f := range unified.MemoryFacts {
				if f.Content != "" {
					convFacts = append(convFacts, f.Content)
				}
			}
			if summary := unified.String(); summary != "" {
				historyStr = "## Conversation Memory\n" + summary + "\n**When the user's query does not specify a resource or entity, default to the Current Subject above.**\n\n## Previous Messages\n" + historyStr
			}
		}
	}
	request.ConversationContext = historyStr
	// Tell the egressfilter which text is prior-conversation history so a
	// secret already surfaced on an earlier message isn't recounted against
	// this message when the planner re-sends that history on every LLM call.
	// Reporting-only: block / redact still scan the full outbound payload.
	ctx.SetContext(egressfilter.EnsureReportBaseline(ctx.GetContext(), historyStr, request.Query))
	// saving the agent to Db
	var agentId uuid.UUID
	var previousAgentState string
	originalAgentId := request.AgentId
	if request.AgentId == "" {
		if existingAgentId != uuid.Nil {
			agentId = existingAgentId
			request.AgentId = existingAgentId.String()
			// For existing agents, we need to resolve parent ID
			parentAgentId, previousState := GetConversationDao().GetConversationAgentParentAgentIdAndPreviousState(agentId.String())
			request.ParentAgentId = parentAgentId
			if parentAgentId == "" || parentAgentId == uuid.Nil.String() {
				request.ParentAgentId = request.AgentId
			}
			request.PreviousState = previousState
			previousAgentState = previousState
		} else {
			agentIdUuid, err := GetConversationDao().SaveConversationAgentCall(request.ConversationId, request.MessageId, request.AccountId, request.UserId, agent.GetName(), request.ParentAgentId, request.Query, "", "", request.QueryContext, request.QueryConfig)
			if err != nil {
				ctx.GetLogger().Error("agentexecutor: failed to save agent call to DB, agent token tracking will be unavailable", "error", err)
				// Keep AgentId empty so downstream code (trackTokenUsage) knows no record exists
				// rather than using uuid.Nil which would cause FK violations
			} else {
				request.AgentId = agentIdUuid.String()
				agentId = agentIdUuid
			}
			if request.ParentAgentId == "" || request.ParentAgentId == uuid.Nil.String() {
				if agentIdUuid != uuid.Nil {
					request.ParentAgentId = agentIdUuid.String()
				}
			}
		}

		// If a previous state was provided via request (resumption), use it
		if request.PreviousState != "" {
			previousAgentState = request.PreviousState
		}
	} else {
		agentId, err = uuid.Parse(request.AgentId)
		if err != nil {
			ctx.GetLogger().Error("agentexecutor: unable to parse agent id", "error", err)
			return NBAgentResponse{}, err
		}
		parentAgentId, previousState := GetConversationDao().GetConversationAgentParentAgentIdAndPreviousState(agentId.String())
		request.ParentAgentId = parentAgentId
		if parentAgentId == "" || parentAgentId == uuid.Nil.String() {
			request.ParentAgentId = request.AgentId
		}
		previousAgentState = previousState
		request.PreviousState = previousState
	}

	// Attach the model that will actually serve this agent's LLM calls, so
	// prompt resolution (model-specific files, model-scoped DB config,
	// model-targeted experiments) matches it. Without this, prompt loads fall
	// back to the deployment-wide LLM_MODEL env var, which per-account model
	// configuration, pinned sources, and conversation overrides can all disagree
	// with. Resolution failure keeps the env fallback — same behavior as before.
	// Rebind ctx locally instead of ctx.SetContext: sub-agents in a parallel
	// action batch share the caller's RequestContext pointer, so an in-place
	// mutation would race and leak one agent's model into its siblings.
	if ctx != nil {
		if res, err := llmruntime.ResolveLLMConfig(ctx, request.AccountId, agent.GetName(), request.ConversationId); err == nil && res != nil && res.Model != "" {
			ctx = security.NewRequestContext(
				nbprompts.WithRequestModel(ctx.GetContext(), res.Model),
				ctx.GetSecurityContext(),
				ctx.GetLogger(),
				ctx.GetTracer(),
				ctx.GetMeter(),
			)
		}
	}

	// Images attached but no configured model (main or lite) can process them:
	// don't let the agent loose on tool-calling investigation driven by a query
	// it can't actually ground in the image content — answer directly instead.
	// Checked once here and reused below; ExtractImageContext would otherwise
	// redundantly reach the same conclusion internally and no-op.
	imagesUnsupportedByModel := false
	if len(request.Images) > 0 {
		provider, model := resolveEffectiveVisionProvider(ctx, request.AccountId, agent.GetName(), request.ConversationId)
		if _, ok := resolveVisionCapableTier(request.AccountId, provider, model); !ok {
			imagesUnsupportedByModel = true
		}
	}

	// Extract actionable context from attached images before planning.
	// This enriches vague queries like "can you investigate" with concrete details
	// (service names, error codes, metric values) visible in the screenshots.
	if len(request.Images) > 0 && !imagesUnsupportedByModel {
		request.Query = ExtractImageContext(ctx, request)
	}

	// setting the parent agent id
	policy := request.KnowledgePolicy
	if !request.KnowledgePolicyResolved {
		var policyErr error
		policy, policyErr = resolveKnowledgePolicy(ctx, request.AccountId)
		if policyErr != nil {
			return NBAgentResponse{}, policyErr
		}
	}
	applyKnowledgePolicy(&request, policy)
	if err := validateKnowledgePolicyForAgent(policy, agent); err != nil {
		return NBAgentResponse{}, err
	}
	// Get base system prompt (includes GC for k8s_debugger)
	promptStart := time.Now()
	basePrompt := agent.GetSystemPrompt(ctx, request)
	ctx.GetLogger().Info("agentexecutor: system prompt generated", "duration", time.Since(promptStart).String())

	var initialNotebook string
	var kbResult kbAssemblyResult

	// Inject a `<skill-lists>` block (names + descriptions only — no bodies, so the
	// prompt overhead is minimal) into the agent's system prompt. ReAct planners
	// read it via the lazy load_skills tool: the LLM picks which skills
	// to actually fetch based on the question.
	//
	// ownSkillNames is the agent's canonical name plus its back-compat aliases.
	// KB mappings are keyed by the name in effect when the mapping was created, so a
	// renamed agent (k8s_debug → k8s_orchestrator) must query its aliases too or it
	// never sees runbooks users mapped under the old name. These are always retained.
	//
	// skillAgentNames additionally appends inherited ancestor names, set by
	// custom-planner delegators (metrics → prometheus, logs → log_default,
	// log_default → query_generator, ...) so a sub-agent's lazy <skill-lists> can
	// also see KBs the user mapped to its custom-planner parent.
	ownSkillNames := append([]string{agent.GetName()}, agent.GetNameAliases()...)
	// Mode-variant orchestrator handles (@k8s_orchestrator_lean, @aws_orchestrator_direct,
	// …) also resolve KBs mapped to their canonical <cloud>_orchestrator, so a skill works
	// under every planner mode/cloud — not only the organic default (which runs under the
	// canonical name). See orchestratorSkillScopeName.
	if base := orchestratorSkillScopeName(agentName); base != "" {
		ownSkillNames = append(ownSkillNames, base)
	}
	// KBs the user mapped to "All agents" are carried by a wildcard mapping row, so
	// every agent resolves them by looking the sentinel up alongside its own names.
	// Appended last so ownSkillNames[0] stays the canonical name for logging.
	ownSkillNames = knowledge.WithKBAgentWildcard(ownSkillNames)

	// Text this agent always gets (skills linked with "always load"),
	// resolved here for every planner type and for this request's account. Not
	// forwarded: a delegated provider resolves its own, with the delegator's
	// name in InheritSkillsFromAgents (#40899).
	request.AgentInstructions, request.AlwaysLoadedKBIDs = resolveAgentInstructions(ctx, request.AccountId, ownSkillNames, request.InheritSkillsFromAgents)
	applyAIDryRunPolicy(ctx, &request)
	applyReadOnlyTenantRule(ctx, &request)

	knowledgeMode := AgentKnowledgeDisabled
	switch agent.GetPlannerType() {
	case AgentPlannerTypeReAct, AgentPlannerTypeOrchestrating:
		knowledgeMode = AgentKnowledgeIndexOnly
	case AgentPlannerTypeCustom:
		if provider, ok := agent.(NBAgentKnowledgeModeProvider); ok {
			knowledgeMode = provider.GetKnowledgeMode()
		}
	}

	// Preserve the user's original question across delegation. Knowledge discovery
	// combines it with each agent's delegated task, so every agent gets a fresh,
	// task-specific account-wide search without losing the user's intent.
	isTopLevelInvocation := seedOriginalQuery(&request)
	// turnRequest is the request as the turn's question sees it, for knowledge
	// discovery and memory. On a followup resume Query is the user's answer
	// ("yes") until refine restores it below, and resumeFollowupLocked already
	// restored OriginalQuery (#40085). Retrieving on the answer changed the
	// opening human message (KB and memory blocks) and lost its prompt cache.
	turnRequest := request
	if isResumedTopLevelInvocation(request) {
		isTopLevelInvocation = true
		turnRequest.Query = request.OriginalQuery
	}
	// Used up here; it must not travel with anything built from this request.
	request.TopLevelResume = false

	kbChan := make(chan kbAssemblyResult, 1)
	go func(prompt NBAgentPrompt) {
		discover := knowledgeMode != AgentKnowledgeDisabled && shouldDiscoverKnowledge(policy, turnRequest)
		ctx.GetLogger().Info("knowledge: discovery decision", "policy", policy, "discover", discover, "agent", agent.GetName())
		if !discover {
			kbChan <- kbAssemblyResult{prompt: prompt}
			return
		}
		// Mapped KBs are attribution fallbacks for legacy documents. Discovery
		// itself is account-wide and relevance-ranked, never mapping-gated.
		mappingStarted := time.Now()
		kbs := fetchAgentKBs(ctx, turnRequest.AccountId, ownSkillNames, turnRequest.InheritSkillsFromAgents, nil)
		ctx.GetLogger().Info("knowledge: mappings resolved", "duration", time.Since(mappingStarted).String(), "count", len(kbs))
		discovery := retrieveRelevantKB(ctx, turnRequest, kbs)
		if knowledgeMode == AgentKnowledgeAutoChunks {
			kbChan <- kbAssemblyResult{prompt: prompt, prestepBlock: strings.TrimSpace(discovery.content), kbRefs: discovery.references}
			return
		}
		kbChan <- kbAssemblyResult{prompt: prompt, menu: discovery.menu}
	}(basePrompt)

	// When the Memory Module is enabled for this tenant, it is the sole memory
	// source for the prompt. The legacy similarity-based notebook is skipped
	// entirely — no concatenation, no double-injection. When the module is off
	// (or the tenant is not allowlisted) the legacy notebook remains primary.
	tenantID := ctx.GetSecurityContext().GetTenantId()
	memoryModuleActive := IsMemoryV2ActiveFn(tenantID)
	memoryEnabled := ResolveAgentMemoryEnabled(agent)

	memChan := make(chan string, 1)
	memV2Chan := make(chan MemoryPromptParts, 1)
	// Memory is composed once, at the top-level invocation; sub-agents skip the
	// per-agent recompose (mirrors the eager KB retrieval above, which is already
	// top-level-only) — each recompose re-ran the 3-layer memory Compose (~3-5s).
	// isTopLevelInvocation keys off OriginalQuery, which tool-invoked sub-agents like
	// the async "LLM" title generator never inherit, so also treat any request with a
	// distinct parent agent as a sub-agent (the canonical test in promptVariantForRequest).
	isSubAgentInvocation := !isTopLevelInvocation ||
		(request.ParentAgentId != "" && request.ParentAgentId != request.AgentId)
	if isSubAgentInvocation || !memoryEnabled {
		// Empty sends keep the collectors below unblocked.
		memChan <- ""
		memV2Chan <- MemoryPromptParts{}
	} else if memoryModuleActive {
		memChan <- ""
		go composeMemoryV2Into(ctx, memV2Chan, turnRequest, agent)
	} else {
		go buildMemoryNotebookInto(ctx, memChan, turnRequest, agent, convFacts)
		memV2Chan <- MemoryPromptParts{}
	}

	// Collect results
	kbStart := time.Now()
	kbResult = <-kbChan
	if memoryModuleActive && memoryEnabled {
		// Reference context, not working state: seeding the notebook handed
		// every injected memory the authority of the agent's own prior
		// findings. The planner frames it as <user_memory>; the notebook
		// starts empty. Style is rendered as its own block before <question>.
		parts := waitForMemoryParts(ctx, memV2Chan)
		request.MemoryContext = parts.Memory
		request.UserStyle = parts.Style
	} else {
		initialNotebook = waitForMemoryNotebook(ctx, memChan)
	}
	ctx.GetLogger().Info("agentexecutor: KB and memory retrieval complete", "duration", time.Since(kbStart).String(), "memory_module_active", memoryModuleActive, "agent_memory_enabled", memoryEnabled)

	if len(kbResult.prompt.Instructions) > 0 {
		basePrompt = kbResult.prompt
	}
	// Carry the candidate menu or retrieved content on the request so the planner
	// renders it into the human message, outside the cacheable system prefix.
	request.SkillListsMenu = kbResult.menu
	request.KBPrestepContent = kbResult.prestepBlock
	request.KBReferences = kbResult.kbRefs

	// Persist pre-step KB references so the UI's "Skills used" surface shows
	// which KBs the pre-step retrieval pulled in — the same way it shows lazy
	// load_skills calls. SaveAgentReferences de-duplicates, so a KB the planner
	// later loads explicitly is not double-counted.
	if agentId != uuid.Nil && len(kbResult.kbRefs) > 0 {
		if err := GetConversationDao().SaveAgentReferences(request.AccountId, request.ConversationId, request.MessageId, agentId.String(), kbResult.kbRefs); err != nil {
			ctx.GetLogger().Warn("agentexecutor: failed to save KB pre-step references", "error", err)
		}
	}

	// Compute the effective planner type for prompt rendering. Orchestrating and
	// ReAct agents always run as react_3 at runtime, so their prompt uses react-style formatting.
	effectivePlannerType := resolveEffectivePlannerType(agent.GetPlannerType())
	var systemPrompt NBAgentPrompt
	systemPrompt, request = moveRAGExamplesToHumanMessage(basePrompt, request, effectivePlannerType)
	systemMessage, sysFmtErr := GetPromptTemplateWithRunbookSteps(systemPrompt, request, effectivePlannerType, isReActStylePlanner(effectivePlannerType) && knowledge.RunbookStepsEnabled(ctx.GetLogger(), ctx.GetSecurityContext().GetTenantId(), request.AccountId)).Format(map[string]any{"history": messageFormatterToString(messageHistoryFomatter)})
	// Surface template-render failures: a Format error here yields an empty system prompt, which Bedrock Converse rejects with a 400 (issue #30120).
	if sysFmtErr != nil {
		ctx.GetLogger().Warn("agentexecutor: system prompt template render failed; system message will be empty", "error", sysFmtErr, "agent", agent.GetName())
	}

	// check if the query needs to be refined or we need to generate initial followup
	// Only handle followups when resuming an existing agent (caller provided AgentId or
	// we found a WAITING agent for this message). For freshly-created agents there is
	// no prior followup to process, and calling HandleFollowupResponse with the new
	// agent's ID causes a spurious "agentid is not found" error.
	isResumingAgent := existingAgentId != uuid.Nil || originalAgentId != ""
	refinementStart := time.Now()
	ctx.GetLogger().Info("agentexecutor: handling refinement/followups", "query", egressfilter.RedactForLog(request.Query), "agentId", agentId, "isResuming", isResumingAgent)
	var refinementFollowupResponse NBAgentResponse
	var refinementErr error
	if isResumingAgent {
		request, refinementFollowupResponse, refinementErr = refineAgentQuestionAndHandleFollowups(ctx, request, agent, messageFormatterToString(messageHistoryFomatter), agentId)
		if refinementErr != nil {
			ctx.GetLogger().Error("agentexecutor: unable to do query refinement, using original question", "error", refinementErr)
		}
	}
	if len(refinementFollowupResponse.Response) > 0 {
		ctx.GetLogger().Info("agentexecutor: returning refinement followup response", "response", refinementFollowupResponse.Response[0])
		// Metrics: record success for followup response
		common.MetricsAgentOperationsTotal(agentName, "success", accountID)
		common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())
		return refinementFollowupResponse, nil
	}

	ctx.GetLogger().Info("agentexecutor: executing agent planner", "agent", agent.GetName(), "query_len", len(request.Query), "hasState", request.PreviousState != "", "refinement_duration", time.Since(refinementStart).String(), "total_setup_duration", time.Since(start).String())

	var response NBAgentPlannerExecutorResponse
	if imagesUnsupportedByModel {
		response = NBAgentPlannerExecutorResponse{
			Status:     AgentExecutionStatusSuccess,
			Response:   "The current model doesn't support image attachments, so I can't view the image(s) you attached. Please describe what's shown — error messages, resource names, metric values, or the issue you're seeing — and I'll help investigate.",
			IsTerminal: true,
		}
	} else if customAgent, ok := agent.(NBCustomAgent); ok && agent.GetPlannerType() == AgentPlannerTypeCustom {
		// Restore state for stateful custom agents (e.g., WorkflowBuilder multi-stage flow)
		if previousAgentState != "" {
			type statefulAgent interface {
				UnmarshalState([]byte) error
			}
			if stateful, ok := customAgent.(statefulAgent); ok {
				if unmarshalErr := stateful.UnmarshalState([]byte(previousAgentState)); unmarshalErr != nil {
					ctx.GetLogger().Error("agentexecutor: failed to restore custom agent state", "error", unmarshalErr)
				} else {
					ctx.GetLogger().Info("agentexecutor: restored custom agent state", "stateLen", len(previousAgentState))
				}
			}
		}

		// Custom agents embed dynamic content (query, logs, errors) directly in their system
		// messages, so provider-level prompt caching would create wasteful cache entries that
		// are never reused. Disable caching for the entire Execute() subtree. Individual custom
		// agents that have a specific LLM call with a stable system prompt can override this
		// by creating a sub-context with ContextKeyDisableCaching set to false.
		noCacheCtx := security.NewRequestContext(
			context.WithValue(ctx.GetContext(), llmruntime.ContextKeyDisableCaching, true),
			ctx.GetSecurityContext(),
			ctx.GetLogger(),
			ctx.GetTracer(),
			ctx.GetMeter(),
		)
		customResp, err := customAgent.Execute(noCacheCtx, request)
		response = NBAgentPlannerExecutorResponse{
			Response:          strings.Join(customResp.Response, "\n"),
			Status:            AgentExecutionStatus(customResp.Status),
			Invocations:       customResp.AgentStepResponse,
			AgentStepResponse: customResp.AgentStepResponseData,
			References:        customResp.References,
			IsTerminal:        customResp.IsTerminal,
			Followup:          customResp.FollowupRequest,
		}

		// Serialize state for stateful custom agents so it persists across turns
		type marshalableAgent interface {
			MarshalState() ([]byte, error)
		}
		if marshaler, ok := customAgent.(marshalableAgent); ok {
			if stateBytes, marshalErr := marshaler.MarshalState(); marshalErr == nil {
				response.State = string(stateBytes)
			} else {
				ctx.GetLogger().Error("agentexecutor: failed to serialize custom agent state", "error", marshalErr)
			}
		}

		if err != nil {
			// Mark the agent record as failed so it doesn't stay orphaned as in_progress
			if agentId != uuid.Nil {
				dbErr := GetConversationDao().UpdateConversationAgentResponse(agentId.String(), err.Error(), AgentExecutionStatusFail, "", "", "", "")
				if dbErr != nil {
					ctx.GetLogger().Error("agentexecutor: failed to update custom agent status on error", "error", dbErr)
				}
			}
			// Even on error, we might have some response data to return
			if len(customResp.Response) > 0 {
				return customResp, err
			}
			return NBAgentResponse{}, err
		}
	} else {
		var nbAgentPlanner NBAgentPlanner
		nbAgentPlanner, err = createAgentPlanner(ctx, agent, request, systemMessage, messageHistoryFomatter, initialNotebook)
		if err != nil {
			// Try to update DB, but don't let a DB error mask the original error
			dbErr := GetConversationDao().UpdateConversationAgentResponse(agentId.String(), err.Error(), AgentExecutionStatusFail, "", "unable to create plan", "", "")
			if dbErr != nil {
				ctx.GetLogger().Error("agentexecutor: Failed to save agent call", "error", dbErr)
			}
			// Metrics: record fail
			common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
			common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())

			// Return sanitized error to user
			return NBAgentResponse{}, errors.New(sanitizeErrorForUser(err))
		}

		response, err = executeAgentPlanner(ctx, nbAgentPlanner, agent, request, previousAgentState)
		if err != nil {
			ctx.GetLogger().Info("agentexecutor: run call to agent completed with error", "agent", agent.GetName(), "status", response.Status, "error", err)
		}
	}
	// Metrics: record operation result and latency
	agentStatus := response.Status
	if agentStatus == "" {
		agentStatus = guessAgentStatusFromResponse(response)
		ctx.GetLogger().Info("agentexecutor: agent set no status, inferred from response", "agent", agent.GetName(), "inferredStatus", agentStatus)
	}
	finalDbStatus := normalizeAgentStatus(agentStatus)

	ctx.GetLogger().Info("agentexecutor: operation metrics", "agent", agent.GetName(), "status", finalDbStatus, "duration_seconds", time.Since(start).Seconds())
	switch finalDbStatus {
	case AgentExecutionStatusFail:
		common.MetricsAgentOperationsTotal(agentName, "fail", accountID)
	case AgentExecutionStatusWaiting:
		common.MetricsAgentOperationsTotal(agentName, "waiting", accountID)
	default:
		common.MetricsAgentOperationsTotal(agentName, "success", accountID)
	}
	common.MetricsAgentLatencySeconds(agentName, accountID, time.Since(start).Seconds())

	ctx.GetLogger().Info("agentexecutor: finalized status mapping", "finalStatus", finalDbStatus, "originalStatus", agentStatus)

	// Ensure all fields fit within database column constraints
	limitedSummary := limitStringLength(response.ResponseSummary, maxDBColumnLength)

	agentStepResponseJson := ""
	if response.AgentStepResponse != nil {
		asb, _ := common.MarshalJson(response.AgentStepResponse)
		agentStepResponseJson = string(asb)
	}

	// Merge skill references into the response before the DB save so that the
	// agent record's JSON "references" column includes them alongside tool refs.
	mergedReferences := dedupeSkillReferences(response.References)

	referencesJson := ""
	if mergedReferences != nil {
		rb, _ := common.MarshalJson(mergedReferences)
		referencesJson = string(rb)
	}

	// Point the answer's step citations at the tool-call rows before it is
	// stored; this agent row is final once written.
	citationAgentID := ""
	if agentId != uuid.Nil {
		citationAgentID = agentId.String()
	}
	response.Response = linkStepCitations(ctx, citationRowFinder(), request.ConversationId, citationAgentID, request.MessageId, agentName, accountID, response.Response, response.Invocations)

	dbErr := GetConversationDao().UpdateConversationAgentResponse(agentId.String(), response.Response, finalDbStatus, response.State, limitedSummary, agentStepResponseJson, referencesJson)
	if dbErr != nil {
		ctx.GetLogger().Error("agentexecutor: unable to save agent call", "error", dbErr)
	}

	// Phase 2: Async Summary Generation for success responses
	// Moved here from executeAgentPlanner to avoid race conditions with the main DB update
	// and to ensure the main response is returned to the user as quickly as possible.
	isSummaryTask := strings.EqualFold(agent.GetName(), llmruntime.ToolLlm) && request.ParentAgentId != "" && request.ParentAgentId != uuid.Nil.String()
	// A single-shot classifier's answer is read by a program, never shown as a
	// step, so it gets no one-line summary either.
	if dbErr == nil && finalDbStatus == AgentExecutionStatusSuccess && !isSummaryTask && !isSingleShotClassifier(agent) && (agent.GetPlannerType() == AgentPlannerTypeCustom || isReActStylePlanner(agent.GetPlannerType())) && len(response.Response) > 50 && agentId != uuid.Nil {
		// Generate 1 liner summary asynchronously
		bgCtx := security.NewRequestContext(
			context.Background(),
			ctx.GetSecurityContext(),
			ctx.GetLogger(), ctx.GetTracer(),
			ctx.GetMeter(),
		)

		submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
		defer cancel()
		err := conversationAsyncTaskWorkerPool.Submit(submissionCtx, func() {
			generateAsyncAgentSummary(bgCtx, request, response.Response, agentId.String())
		})
		if err != nil {
			ctx.GetLogger().Error("agentexecutor: failed to submit agent summary task", "error", err)
		}
	}

	// Handle response if it has followup with a question
	if response.Followup.Question != "" && (agentStatus == AgentExecutionStatusWaiting || strings.EqualFold(string(agentStatus), string(AgentExecutionStatusWaiting))) {
		// CRITICAL: Ensure the followup request points to THIS agent (the parent)
		// so that the next user turn correctly resumes this agent instead of jumping to the child.
		raisedBy := response.Followup.AgentId
		response.Followup.AgentId = agentId
		response.Followup.AgentName = agent.GetName()

		syncAgentFollowupMessage(ctx, GetConversationDao(), request, agent.GetName(), response.Followup, raisedBy)
	}

	var conversationStatus ConversationStatus
	switch {
	case strings.EqualFold(string(agentStatus), string(AgentExecutionStatusWaiting)) ||
		strings.EqualFold(string(agentStatus), string(ConversationStatusWaiting)):
		conversationStatus = ConversationStatusWaiting
	case strings.EqualFold(string(agentStatus), string(AgentExecutionStatusWaitingForClientTool)) ||
		strings.EqualFold(string(agentStatus), string(ConversationStatusWaitingForClientTool)):
		conversationStatus = ConversationStatusWaitingForClientTool
	case strings.EqualFold(string(agentStatus), string(AgentExecutionStatusFail)) ||
		strings.EqualFold(string(agentStatus), string(ConversationStatusFailed)):
		conversationStatus = ConversationStatusFailed
	default:
		conversationStatus = ConversationStatusCompleted
	}
	ctx.GetLogger().Info("agentexecutor: finalized conversation status", "status", conversationStatus)

	agentResponse := NBAgentResponse{
		Response:              []string{response.Response},
		AgentName:             agent.GetName(),
		Query:                 request.Query,
		AgentStepResponse:     response.Invocations,
		AgentStepResponseData: response.AgentStepResponse,
		ConversationId:        request.ConversationId,
		Status:                conversationStatus,
		AgentId:               agentId.String(),
		MessageId:             request.MessageId,
		IsTerminal:            response.IsTerminal,
		FollowupRequest:       response.Followup,
		QueryConfig:           &request.QueryConfig,
		References:            mergedReferences,
	}

	// Generate image descriptions asynchronously for follow-up context.
	// Fires for completed and waiting turns so history replay has image context on resume.
	if len(request.Images) > 0 &&
		agentResponse.Status != ConversationStatusFailed &&
		agentResponse.Status != ConversationStatusTerminated {
		GenerateImageDescriptionsAsync(ctx, request)
	}

	// Run the LLM response formatter only when a turn touched enough distinct
	// agents that step-reference guidance and citation normalization pay off.
	//
	// Threshold raised from >1 (2+ agents) to >4 (5+ agents) on 2026-08-04
	// after a 7d prod review found: the formatter is a fresh LLM call
	// (~500ms + ~$0.005) whose measurable unique contribution is step-ID
	// citation rewriting (~28.6% of runs) and header/prose polish. On 2/3/4-
	// agent turns the citation guide adds little (few tool sources to link),
	// the prose polish has historically drifted into chatty/emoji tone that
	// violates the professional persona (memory item on tone-drift), AND the
	// formatter runs a fresh LLM call with only its own system prompt — it
	// does NOT reference account-level persona/tone customization, so any
	// tenant with a custom voice gets overridden on every formatted response.
	//
	// Raising the threshold to 5+ agents drops ~417 marginal runs/wk
	// (~68% reduction: 2-agent 146 + 3-agent 162 + 4-agent 109) while
	// keeping formatter on the ~199/wk heavy-fanout narratives (5+ distinct
	// tool/agent sources) where the step-ref guide is genuinely
	// load-bearing.
	//
	// Follow-up review 2-3 days after deploy: sample formatted vs
	// un-formatted responses at 5+/4-/1-agent slices — decide whether to
	// raise further, keep, or replace the LLM formatter with a deterministic
	// header/citation normalization pass (which would remove the persona-
	// conflict problem entirely). Companion header-source fix in PR #35608
	// removes the primary reason we needed formatter to run broadly
	// (un-normalized `(5-Whys)` header on single-agent turns).
	if agentResponse.Status == ConversationStatusCompleted && (request.ParentAgentId == "" || request.ParentAgentId == request.AgentId || request.ParentAgentId == uuid.Nil.String()) {
		const formatterMinDistinctAgents = 4 // formatter fires when count > this (i.e. 5+ agents)
		distinctAgents := make(map[string]bool)
		for _, invocation := range agentResponse.AgentStepResponse {
			if invocation.Call.FunctionCall != nil && invocation.Call.FunctionCall.Name != "" && !strings.EqualFold(invocation.Call.FunctionCall.Name, "llm") && !strings.EqualFold(invocation.Call.FunctionCall.Name, "planner") && !strings.Contains(invocation.Call.FunctionCall.Name, "debug") {
				if _, ok := GetNBAgent(ctx, invocation.Call.FunctionCall.Name, request.AccountId, AgentStatusEnabled); ok {
					distinctAgents[strings.ToLower(invocation.Call.FunctionCall.Name)] = true
				}
				if len(distinctAgents) > formatterMinDistinctAgents {
					break
				}
			}
		}

		if len(distinctAgents) > formatterMinDistinctAgents {
			// Pass the effective (runtime) planner type: orchestrating/react agents
			// run as react_3 and assign sequential DisplayIDs, so the formatter must
			// build the step-reference guide for them too — not just declared-react_3 agents.
			agentResponse = FormatAgentResponse(ctx, request, agentResponse, resolveEffectivePlannerType(agent.GetPlannerType()))
			// The formatter writes citations from its step guide as E-numbers.
			if len(agentResponse.Response) > 0 {
				agentResponse.Response[0] = linkStepCitations(ctx, citationRowFinder(), request.ConversationId, citationAgentID, request.MessageId, agentName, accountID, agentResponse.Response[0], agentResponse.AgentStepResponse)
			}
		}
	}

	return agentResponse, err
}

// syncAgentFollowupMessage persists followUpRequest for the agent: it updates
// the agent's still-active followup message in place when one exists, and
// otherwise creates a new followup message.
//
// The update branch overwrites a config the planner already wrote, so it must
// pass the whole FollowupRequest and let the DAO serialize it. A hand-rolled
// partial map here dropped confirmationKey: the user's approval was then
// recorded under the bare tool name, which a per-action-scoped tool
// (toolcore.ToolConfirmationScope — the recommendation write tools) can never
// match on resume, so every approved apply died on the "config not resolved"
// fail-fast gate in executeAgentPlanner.
// The dao is a parameter rather than a GetConversationDao() call inside: tests
// covering this would otherwise have to swap the package-global, which races
// with the fire-and-forget goroutines other tests leave running (caught by
// -race in CI).
func syncAgentFollowupMessage(ctx *security.RequestContext, dao IConversationDao, request NBAgentRequest, agentName string, followUpRequest FollowupRequest, raisedBy uuid.UUID) {
	agents, err := dao.ListConversationAgents("", followUpRequest.AgentId.String())
	if err == nil && len(agents) > 0 {
		existingAgent := agents[0]
		if existingAgent.FollowupMessageID != uuid.Nil {
			// Agent already has a followup message - check if it's currently waiting
			fmsg, fErr := dao.GetConversationMessage(existingAgent.FollowupMessageID.String(), request.AccountId, request.ConversationId)
			if fErr == nil && fmsg.Status != ConversationStatusCompleted {
				// A sub-agent's question passing up: the sub-agent already saved it with
				// its own tool call id. Overwriting it with this agent's call id makes the
				// user's answer land on this agent's call instead of the sub-agent's (#33492).
				if raisedBy != uuid.Nil && raisedBy != followUpRequest.AgentId {
					ctx.GetLogger().Info("followup: sub-agent already saved this followup, keeping its config",
						"agentId", followUpRequest.AgentId.String(),
						"raisedBy", raisedBy.String(),
						"followupMessageId", existingAgent.FollowupMessageID)
					return
				}
				ctx.GetLogger().Info("followup: agent already has an active followup message, updating config",
					"agentId", followUpRequest.AgentId.String(),
					"followupMessageId", existingAgent.FollowupMessageID)
				if updateErr := dao.UpdateConversationMessageFollowupConfig(existingAgent.FollowupMessageID.String(), followUpRequest); updateErr != nil {
					ctx.GetLogger().Error("followup: failed to update followup config", "error", updateErr)
				}
				return
			}
		}
	}

	ctx.GetLogger().Info("agentexecutor: generating new followup message", "agent", agentName, "type", followUpRequest.FollowupType)
	if _, err := GenerateFollowup(ctx, request, followUpRequest); err != nil {
		ctx.GetLogger().Error("agentexecutor: unable to generate followup", "error", err)
	}
}

func refineAgentQuestionAndHandleFollowups(ctx *security.RequestContext, request NBAgentRequest, agent NBAgent, history string, agentId uuid.UUID) (NBAgentRequest, NBAgentResponse, error) {
	ctx.GetLogger().Info("followup: handling followup response", "agentId", request.AgentId, "query", egressfilter.RedactForLog(request.Query))
	followupMessage, err := HandleFollowupResponse(ctx, request)
	if err != nil {
		ctx.GetLogger().Error("agentexecutor: unable to handle followup response", "error", err)
		return request, NBAgentResponse{}, err
	}

	if followupMessage.ID != uuid.Nil {
		ctx.GetLogger().Info("followup: identified followup response", "msgId", followupMessage.ID, "userResponse", followupMessage.Response)
		previousQuery := ""

		followupMessageType := string(FollowupTypeSingleSelect)
		toolName := ""
		confirmationKey := ""
		existingToolConfigs := map[string]string{}
		existingToolConfirmations := map[string]string{}
		if request.QueryConfig.ToolConfigs != nil {
			for k, v := range request.QueryConfig.ToolConfigs {
				existingToolConfigs[k] = v
			}
		}
		if request.QueryConfig.ToolConfirmations != nil {
			for k, v := range request.QueryConfig.ToolConfirmations {
				existingToolConfirmations[k] = v
			}
		}
		existingConfirmationRefs := maps.Clone(request.QueryConfig.ToolConfirmationRefs)
		if followupMessage.MessageContext != nil {
			previousQuestion := NBAgentRequest{}
			err := common.UnmarshalJson([]byte(*followupMessage.MessageContext), &previousQuestion)
			if err != nil {
				ctx.GetLogger().Error("agentexecutor: unable to unmarshal followup message context", "error", err)
			}
			if previousQuestion.Query != "" {
				previousQuery = previousQuestion.Query
			}
			// Restore state and context for stateful agents
			if request.PreviousState == "" && previousQuestion.PreviousState != "" {
				request.PreviousState = previousQuestion.PreviousState
				ctx.GetLogger().Info("followup: restored previous agent state from context", "stateLen", len(request.PreviousState))
			}
			if request.QueryContext == "" && previousQuestion.QueryContext != "" {
				request.QueryContext = previousQuestion.QueryContext
			}
			if request.ParentAgentId == "" && previousQuestion.ParentAgentId != "" {
				request.ParentAgentId = previousQuestion.ParentAgentId
			}
			// The followup context snapshots this specific agent invocation.
			// Keep its target across legacy resumes without making it a sticky
			// conversation-level setting via MergeFrom/message_config.
			if request.QueryConfig.DelegatedTarget == nil {
				request.QueryConfig.DelegatedTarget = previousQuestion.QueryConfig.DelegatedTarget
			}

			for k, v := range previousQuestion.QueryConfig.ToolConfigs {
				existingToolConfigs[k] = v
			}
			for k, v := range previousQuestion.QueryConfig.ToolConfirmations {
				existingToolConfirmations[k] = v
			}
			for k, v := range previousQuestion.QueryConfig.ToolConfirmationRefs {
				existingConfirmationRefs = recordConfirmationRef(existingConfirmationRefs, k, v)
			}
			// Merge other config fields from previous question
			request.QueryConfig.MergeFrom(previousQuestion.QueryConfig)
		}

		if followupMessage.MessageConfig != nil {
			followupConfig := map[string]any{}
			err := common.UnmarshalJson([]byte(*followupMessage.MessageConfig), &followupConfig)
			if err != nil {
				ctx.GetLogger().Error("agentexecutor: unable to unmarshal followup message context", "error", err)
			}
			if followupConfig["followupType"] != nil {
				followupMessageType = followupConfig["followupType"].(string)
			}
			if followupConfig["toolName"] != nil {
				toolName = followupConfig["toolName"].(string)
			}
			// Per-action confirmations record under the key the doAction gate
			// computed (tool + input scope), carried on the followup; absent —
			// the historical per-tool key (the tool name).
			if key, ok := followupConfig["confirmationKey"].(string); ok && key != "" {
				confirmationKey = key
			}
		}

		updateRequestMessageConfig := false
		if followupMessageType == string(FollowupTypeToolConfig) {
			existingToolConfigs[toolName] = followupMessage.Response
			recordConfigSelectionStrategy(&request.QueryConfig, toolName, "followup")
			request.Query = previousQuery
			updateRequestMessageConfig = true
		} else if followupMessageType == string(FollowupTypeToolConfirmation) {
			if confirmationKey == "" {
				confirmationKey = toolName
			}
			existingToolConfirmations[confirmationKey] = followupMessage.Response
			// Which approval this is, and who gave it: an approved write in an alert's
			// conversation is recorded under it (ApprovedWriteRecorder).
			existingConfirmationRefs = recordConfirmationRef(existingConfirmationRefs, confirmationKey, toolcore.ToolConfirmationRef{
				MessageId: followupMessage.ID.String(), ApprovedBy: requestUserId(ctx),
			})
			request.Query = previousQuery
			updateRequestMessageConfig = true
		} else {
			// For standard followups (text, select), the followup response IS the new query/intent
			if followupMessage.Response != "" {
				request.Query = followupMessage.Response
			}
		}

		request.QueryConfig.ToolConfigs = existingToolConfigs
		request.QueryConfig.ToolConfirmations = existingToolConfirmations
		request.QueryConfig.ToolConfirmationRefs = existingConfirmationRefs
		if updateRequestMessageConfig {
			err := GetConversationDao().UpdateConversationMessageConfig(request.MessageId, request.QueryConfig)
			if err != nil {
				ctx.GetLogger().Error("agentexecutor: unable to update conversation message config", "error", err)
			}
		}
	}

	return request, NBAgentResponse{}, nil
}

// InvestigationReportForHistory is the latest completed investigation report of the alert whose conversation
// conversationId is, bounded, and its event id; "" when there is none or the alert's investigation stages are kept
// in the history (remediation loop off). Installed by the api package. A var so tests can stub it.
var InvestigationReportForHistory func(ctx *security.RequestContext, accountId, conversationId string) (eventId, report string)

// investigationReportPreamble introduces the investigation report in a turn's history: NudgeBee's, not a person's.
func investigationReportPreamble(eventId string) string {
	return "NudgeBee's investigation of event " + eventId + " (the latest investigated firing of this alert), for reference; not a message from a person."
}

// olderHistoryOmittedNote stands in for the messages before the history window.
const olderHistoryOmittedNote = "[Earlier messages in this conversation are not shown; only the most recent ones follow. This note is from NudgeBee, not a message from a person.]"

func getExistingHistory(request NBAgentRequest, ctx *security.RequestContext) ([]prompts.MessageFormatter, error) {
	if request.QueryConfig.SkipConversationHistory {
		return []prompts.MessageFormatter{}, nil
	}
	dao := GetConversationDao()
	if dao == nil {
		return []prompts.MessageFormatter{}, nil
	}
	// One row past the window says whether older messages exist; it is dropped.
	window := config.Config.ConversationHistoryWindowSize
	limit := window
	if window > 0 {
		limit = window + 1
	}
	chatHistory, err := dao.LoadConversationMessages(request.AccountId, request.ConversationId, "", "", limit)
	if err != nil {
		ctx.GetLogger().Error("agentexecutor: unable to load chat history", "error", err)
		return nil, err
	}
	olderOmitted := window > 0 && len(chatHistory) > window
	if olderOmitted {
		chatHistory = chatHistory[:window] // newest first: the extra row is the oldest
	}
	slices.Reverse(chatHistory)

	// Collect message IDs from human messages to load attachment descriptions
	var messageIDs []string
	for _, chat := range chatHistory {
		if chat["id"] != request.MessageId && chat["role"] == string(llms.ChatMessageTypeHuman) {
			messageIDs = append(messageIDs, chat["id"])
		}
	}

	// Load attachment descriptions for all history messages (best-effort)
	var attachmentDescs map[string][]attachments.AttachmentDescription
	if len(messageIDs) > 0 {
		if dao := attachments.GetAttachmentDAO(); dao != nil {
			attachmentDescs, err = dao.LoadAttachmentDescriptions(messageIDs, request.AccountId)
			if err != nil {
				ctx.GetLogger().Warn("agentexecutor: failed to load attachment descriptions for history", "error", err)
				// Non-fatal: continue without image context
			}
		}
	}

	// collect existing history
	messageHistoryFomatter := []prompts.MessageFormatter{}
	// An alert investigation's stage turns are not in the history (LoadConversationMessages); its latest report,
	// bounded, stands in for them, first so the prefix stays the same until a newer investigation completes.
	if InvestigationReportForHistory != nil {
		if eventId, report := InvestigationReportForHistory(ctx, request.AccountId, request.ConversationId); report != "" {
			messageHistoryFomatter = append(messageHistoryFomatter,
				prompts.NewHumanMessagePromptTemplate(escapeTemplateSyntax(investigationReportPreamble(eventId)), []string{}),
				prompts.NewAIMessagePromptTemplate(escapeTemplateSyntax(report), []string{}))
		}
	}
	// Tell the planner the history is a window, so it doesn't read the first
	// message shown as the start of the conversation (#40199). Not a claim that
	// a summary exists: the distilled memory can be missing or stale.
	if olderOmitted {
		messageHistoryFomatter = append(messageHistoryFomatter,
			prompts.NewHumanMessagePromptTemplate(escapeTemplateSyntax(olderHistoryOmittedNote), []string{}))
	}
	// Rows after the current turn's message belong to this turn (its followups).
	inCurrentTurn := false
	// Handle formatting of the message history
	for _, chat := range chatHistory {
		if chat["id"] == request.MessageId {
			inCurrentTurn = true
			continue
		}

		mType := MessageType(chat["message_type"])
		switch mType {
		case MessageTypeGeneration:
			if chat["role"] == string(llms.ChatMessageTypeHuman) {
				escapedContent := escapeTemplateSyntax(chat["content"])

				// Append image context from prior turns
				if descs, ok := attachmentDescs[chat["id"]]; ok && len(descs) > 0 {
					escapedContent += "\n" + escapeTemplateSyntax(formatAttachmentDescriptions(descs))
				}

				messageHistoryFomatter = append(messageHistoryFomatter, prompts.NewHumanMessagePromptTemplate(escapedContent, []string{}))

				if chat["response"] != "" {
					escapedResponse := escapeTemplateSyntax(chat["response"])
					messageHistoryFomatter = append(messageHistoryFomatter, prompts.NewAIMessagePromptTemplate(escapedResponse, []string{}))
				}
			}
		case MessageTypeFollowup:
			// This turn's own approval reaches the planner as the action's result
			// (it runs, or reports "User rejected approval"). Replaying it here
			// changed the opening human message after every approval, which lost
			// that message's prompt cache (#40085).
			if inCurrentTurn && followupTypeOf(chat["message_config"]) == FollowupTypeToolConfirmation {
				continue
			}
			// For followups, 'content' is the AI question, 'response' is user answer
			if chat["content"] != "" {
				aiQuestion := escapeTemplateSyntax(chat["content"])
				messageHistoryFomatter = append(messageHistoryFomatter, prompts.NewAIMessagePromptTemplate(aiQuestion, []string{}))
			}
			if chat["response"] != "" {
				userAnswer := escapeTemplateSyntax(chat["response"])
				messageHistoryFomatter = append(messageHistoryFomatter, prompts.NewHumanMessagePromptTemplate(userAnswer, []string{}))
			}
		}
	}
	return messageHistoryFomatter, nil
}

// followupTypeOf reads followupType from a followup message's message_config.
func followupTypeOf(messageConfig string) FollowupType {
	if messageConfig == "" {
		return ""
	}
	var cfg struct {
		FollowupType FollowupType `json:"followupType"`
	}
	if err := json.Unmarshal([]byte(messageConfig), &cfg); err != nil {
		return ""
	}
	return cfg.FollowupType
}

// formatAttachmentDescriptions builds a text summary of image attachments for history replay.
func formatAttachmentDescriptions(descs []attachments.AttachmentDescription) string {
	var descriptions []string
	for _, d := range descs {
		if d.Description != nil && *d.Description != "" {
			descriptions = append(descriptions, *d.Description)
		}
	}
	if len(descriptions) > 0 {
		return fmt.Sprintf("[User attached %d image(s): %s]", len(descs), strings.Join(descriptions, "; "))
	}
	return fmt.Sprintf("[User attached %d image(s)]", len(descs))
}

// NBClassificationAgent is an agent that provides options for classification.
type NBClassificationAgent interface {
	NBAgent
	GetOptions() []string
}

// NBMultiOptionClassificationAgent is a classification agent whose answer may name
// more than one option (comma-separated). Optional: a classification agent that does
// not implement it stays single-select, which is the safe default — an agent whose
// caller can only consume one answer must keep rejecting a multi-option one.
type NBMultiOptionClassificationAgent interface {
	NBClassificationAgent
	AllowsMultipleOptions() bool
}

// stripRoutedAgentMention removes the routed-to @agent mention from a query. By
// default only the FIRST mention is dropped so a "@a @b q" run keeps "@b q" for
// the agent; set DropExtraAgentMentions to strip every leading mention ("q").
func stripRoutedAgentMention(query string) string {
	if config.Config.DropExtraAgentMentions {
		return common.StripLeadingAgentMention(query)
	}
	return common.StripFirstAgentMention(query)
}

// isResumedTopLevelInvocation reports the turn's top-level agent resuming after a
// followup with its original question restored (so seedOriginalQuery reports
// false for it).
func isResumedTopLevelInvocation(request NBAgentRequest) bool {
	return request.TopLevelResume && request.OriginalQuery != ""
}

// resolveEffectivePlannerType maps an agent's *declared* planner type to the
// planner that actually runs it. Orchestrating and ReAct agents both execute
// via the ReAct3 planner (see createAgentPlanner), so they resolve to
// AgentPlannerTypeReAct3; every other type runs as declared. Callers that need
// to reason about runtime behavior (prompt style, DisplayID assignment, response
// formatting) must use this rather than GetPlannerType() directly.
// moveRAGExamplesToHumanMessage retrieves the RAG examples into
// request.RAGExamples and drops them from the system prompt for the ReAct
// planners (ReAct3 and ReAct4 both run with effective type ReAct3), which render
// them into the human message. They vary per query, so in the system prompt they
// would make it differ on every query. Other planner types are unchanged.
func moveRAGExamplesToHumanMessage(p NBAgentPrompt, request NBAgentRequest, effectivePlannerType AgentPlannerType) (NBAgentPrompt, NBAgentRequest) {
	if effectivePlannerType != AgentPlannerTypeReAct3 {
		return p, request
	}
	request.RAGExamples = strings.TrimSpace(renderRAGExamples(p, request, effectivePlannerType))
	p.Rag = NBAgentPromptRag{}
	return p, request
}

func resolveEffectivePlannerType(declared AgentPlannerType) AgentPlannerType {
	if declared == AgentPlannerTypeOrchestrating || declared == AgentPlannerTypeReAct {
		return AgentPlannerTypeReAct3
	}
	return declared
}

// useReAct4Engine decides whether a ReAct/Orchestrating agent should run under
// the provider-native tool-calling planner (ReAct4) instead of ReAct3. It
// resolves the agent's provider/model and defers the rule to shouldUseReAct4.
//
// The flag is checked first so the (potentially DB-backed) provider resolution
// is skipped entirely when ReAct4 is disabled — the common case. See
// docs/planner_react_4.md.
func useReAct4Engine(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest) bool {
	// An agent may pin itself to ReAct4 (NBAgentReAct4Provider) so a mirror
	// handle can be evaluated in a deployed environment without flipping the
	// global flag. No agent implements this by default, so the flag remains the
	// only path for every existing agent.
	forced := false
	if p, ok := agent.(NBAgentReAct4Provider); ok {
		forced = p.PrefersReAct4()
	}
	engine := config.Config.LlmServerPlannerEngine
	if engine == "" {
		engine = PlannerEngineAuto
	}
	if strings.EqualFold(engine, PlannerEngineReAct3) && !forced {
		return false
	}
	declared := agent.GetPlannerType()
	if declared != AgentPlannerTypeReAct && declared != AgentPlannerTypeOrchestrating {
		return false
	}
	provider := llmruntime.GetLLMProvider(ctx, request.AccountId, agent.GetName(), true, request.ConversationId)
	model := llmruntime.GetLLMModelName(ctx, request.AccountId, provider, agent.GetName(), true, request.ConversationId)
	return shouldUseReAct4(declared, engine, forced, provider, model)
}

func createAgentPlanner(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest, systemMessage string, messageHistoryFomatter []prompts.MessageFormatter, initialNotebook string) (NBAgentPlanner, error) {
	var nbAgentPlanner NBAgentPlanner
	var err error

	if agent.GetPlannerType() == AgentPlannerTypeTool {
		nbAgentPlanner, err = NewPromptAgent(ctx, request, agent, systemMessage, messageHistoryFomatter)
	} else if agent.GetPlannerType() == AgentPlannerTypeReAct || agent.GetPlannerType() == AgentPlannerTypeReAct3 || agent.GetPlannerType() == AgentPlannerTypeOrchestrating {
		// Orchestrating, ReAct and ReAct3 execute as react_3 by default, or as
		// react_4 (provider-native tool calling) when LlmServerPlannerEngine is
		// auto/react4 AND the resolved provider/model supports native tools
		// (useReAct4Engine). An explicit "react3" override forces ReAct3.
		// See docs/planner_react_4.md.
		//
		// react_4 receives the react_3-style agent systemMessage (built via the
		// same GetPromptTemplate, which carries no XML action grammar — that
		// lives in reActCreatePrompt3's base, which react_4 bypasses) and
		// prepends its own react_4 base (planner_react_4_base.txt) inside
		// NewReActAgent4. effectivePlannerType stays react_3 so the react-style
		// response formatter/citation gates keep working unchanged.
		if useReAct4Engine(ctx, agent, request) {
			ctx.GetLogger().Info("createAgentPlanner: using react_4 native tool-calling planner",
				"agent", agent.GetName(), "declared_type", agent.GetPlannerType())
			nbAgentPlanner, err = NewReActAgent4(ctx, request, agent, systemMessage, messageHistoryFomatter, initialNotebook)
		} else {
			nbAgentPlanner, err = NewReActAgent3(ctx, request, agent, systemMessage, messageHistoryFomatter, initialNotebook)
		}
	} else if agent.GetPlannerType() == AgentPlannerTypeClassification {
		classificationAgent, ok := agent.(NBClassificationAgent)
		if !ok {
			return nil, errors.New("agent is not of type NBClassificationAgent for classification planner")
		}
		multi := false
		if multiAgent, ok := agent.(NBMultiOptionClassificationAgent); ok {
			multi = multiAgent.AllowsMultipleOptions()
		}
		nbAgentPlanner, err = NewClassificationPlanner(ctx, request, agent, WithAgentInstructions(request, systemMessage), classificationAgent.GetOptions(), multi)
	} else if agent.GetPlannerType() == AgentPlannerTypeCustom {
		customAgent, ok := agent.(NBCustomAgent)
		if !ok {
			return nil, errors.New("agentexecutor: agent is not of type NBCustomAgent")
		}
		// Same rationale as the direct execution path: disable caching so that
		// dynamic system-message content inside Execute() does not create stale
		// Google AI / Anthropic cache entries.
		noCacheCtx := security.NewRequestContext(
			context.WithValue(ctx.GetContext(), llmruntime.ContextKeyDisableCaching, true),
			ctx.GetSecurityContext(),
			ctx.GetLogger(),
			ctx.GetTracer(),
			ctx.GetMeter(),
		)
		nbAgentPlanner, err = NewCustomAgent(noCacheCtx, request, customAgent, messageHistoryFomatter)
	}
	return nbAgentPlanner, err
}

// escapeTemplateSyntax replaces Go template delimiters {{ and }}
// with template actions that output the literal delimiters,
// preventing the template engine from parsing them as actions.
func escapeTemplateSyntax(content string) string {
	// Replace "{{" with a template action outputting "{{"
	content = strings.ReplaceAll(content, "{{", `{ {`)
	// Replace "}}" with a template action outputting "}}"
	content = strings.ReplaceAll(content, "}}", `} }`)
	return content
}

func messageFormatterToString(messageFormatters []prompts.MessageFormatter) string {
	var ts strings.Builder
	for _, msg := range messageFormatters {
		messages, err := msg.FormatMessages(map[string]any{})
		if err != nil {
			slog.Error("agentexecutor: unable to format message", "error", err)
			continue
		}
		for _, m := range messages {
			fmt.Fprintf(&ts, "- %s: %s\n", m.GetType(), m.GetContent())
		}
	}
	history := ts.String()

	// Hard safety limit: If history is still massive (e.g. > 256KB), truncate the oldest parts.
	// This complements the per-message preflight cap.
	const maxHistoryBytes = 256 * 1024 // 256 KB
	if len(history) > maxHistoryBytes {
		slog.Warn("agentexecutor: history string exceeds safety limit, truncating oldest parts", "size", len(history), "limit", maxHistoryBytes)
		// Keep the last maxHistoryBytes bytes, ensuring we don't break a UTF-8 character
		startIdx := len(history) - maxHistoryBytes
		for startIdx < len(history) && !utf8.RuneStart(history[startIdx]) {
			startIdx++
		}
		history = "[... older history truncated for stability ...]\n" + history[startIdx:]
	}

	return history
}

func getNameToTool(t []toolcore.NBTool) map[string]toolcore.NBTool {
	if len(t) == 0 {
		return nil
	}

	nameToTool := make(map[string]toolcore.NBTool, len(t))
	for _, tool := range t {
		if tool == nil {
			continue
		}
		nameToTool[strings.ToUpper(tool.Name())] = tool
		// Include aliases so the planner can resolve tools by either their
		// canonical name or any registered alias (e.g., "kubectl" → "kubectl_execute").
		if aliased, ok := tool.(interface{ GetNameAliases() []string }); ok {
			for _, alias := range aliased.GetNameAliases() {
				if alias == "" {
					continue
				}
				nameToTool[strings.ToUpper(alias)] = tool
			}
		}
		for _, alias := range toolcore.GetNBToolAliases(tool.Name()) {
			if alias == "" {
				continue
			}
			nameToTool[strings.ToUpper(alias)] = tool
		}
	}
	return nameToTool
}

// recordConfigSelectionStrategy records metadata about how a tool config was selected
func recordConfigSelectionStrategy(queryConfig *toolcore.NBQueryConfig, toolName, strategy string) {
	if queryConfig.IsEmpty() {
		slog.Warn("recordConfigSelectionStrategy: queryConfig is empty", "toolName", toolName, "strategy", strategy)
		return
	}

	if queryConfig.ToolConfigMetadata == nil {
		queryConfig.ToolConfigMetadata = make(map[string]any)
	}

	queryConfig.ToolConfigMetadata[toolName] = map[string]any{
		"strategy":  strategy,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	slog.Info("recordConfigSelectionStrategy: metadata recorded",
		"toolName", toolName,
		"strategy", strategy,
		"metadata", queryConfig.ToolConfigMetadata[toolName])
}

// ValidateNativeToolSchemas converts the given tools to provider-native tool
// definitions and validates them against the strictest provider schema converter
// (Google AI), returning the first conversion error. No API call is made.
//
// Exists so a build-time audit can assert every registered tool renders to a
// provider-valid schema. Under ReAct3 tool schemas were rendered into the prompt
// as XML text that nothing validated; under native tool calling they become
// provider-validated API objects, so a latent malformed schema turns into a hard
// 400 that fails EVERY request for any agent carrying that tool.
func ValidateNativeToolSchemas(tools []toolcore.NBTool) error {
	return googleai.ValidateTools(nbToolsToLlmTools(tools))
}

func nbToolsToLlmTools(tools []toolcore.NBTool) []llms.Tool {
	llmTools := []llms.Tool{}
	for _, t := range tools {

		properties := map[string]any{}
		for k, p := range toolcore.ModelInputSchema(t).Properties {
			prop := map[string]any{}
			// string(p.Type), not p.Type: ToolSchemaType is a NAMED string type, and
			// provider schema converters type-assert this value as a plain `string`
			// (googleai.go convertSchemaRecursive: `ty.(string)`). A named type fails
			// that assertion even though its underlying kind is string, producing
			// "tool [N], property [X]: expected string for type" and failing the whole
			// GenerateContent call before any tool runs.
			propType := string(p.Type)
			if propType == "" {
				// Default untyped properties (e.g. from client/MCP tools) to string.
				propType = "string"
			}
			prop["type"] = propType
			if p.Description != "" {
				prop["description"] = p.Description
			}
			if len(p.Enum) > 0 {
				prop["enum"] = p.Enum
			}
			if len(p.Items) > 0 {
				prop["items"] = p.Items
			} else if propType == "array" || p.Type == toolcore.ToolSchemaTypeArray {
				// Providers REQUIRE `items` on an array schema — Gemini rejects the
				// whole request with "properties[x].items: missing field" (400
				// INVALID_ARGUMENT). Because a native tool-calling planner advertises
				// the agent's ENTIRE toolset in one request, a single array property
				// that omits Items breaks every call for that agent, not just its own
				// tool. Default to string items so one under-specified declaration
				// cannot take down the request; tools with non-string arrays should
				// still declare Items explicitly.
				prop["items"] = map[string]any{"type": "string"}
			}
			properties[k] = prop
		}

		rawRequired := toolcore.ModelInputSchema(t).Required
		// Providers like OpenAI and Python-based LLM validators reject "required": null
		// with "400: Invalid schema for function '...': None is not of type 'array'",
		// and reject any required property not declared in properties.
		// Allocate an empty slice and prune any dangling/undeclared required fields.
		required := make([]string, 0, len(rawRequired))
		for _, r := range rawRequired {
			if _, exists := properties[r]; exists {
				required = append(required, r)
			}
		}

		parameters := map[string]any{
			"type":       "object",
			"required":   required,
			"properties": properties,
		}

		llmTools = append(llmTools, llms.Tool{
			Type: "function",
			Function: &llms.FunctionDefinition{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  parameters,
			},
		})
	}

	return llmTools
}

// dedupeSkillReferences removes duplicate entries from a reference slice for
// Type="skill" rows only, keyed by Url (which carries the KB id). First
// occurrence wins. Non-skill reference types are always preserved verbatim.
//
// This is needed because in a delegation chain (e.g. logs → logs_default), both
// the parent custom-planner agent and the sub-agent's executor independently
// load and emit references for skills inherited through InheritSkillsFromAgents.
// Without dedup the aggregated response would list the same skill twice in the
// UI for every level of the chain.
func dedupeSkillReferences(refs []toolcore.NBToolResponseReference) []toolcore.NBToolResponseReference {
	if len(refs) == 0 {
		return refs
	}
	seen := make(map[string]struct{}, len(refs))
	out := make([]toolcore.NBToolResponseReference, 0, len(refs))
	for _, r := range refs {
		if r.Type == "skill" && r.Url != "" {
			if _, dup := seen[r.Url]; dup {
				continue
			}
			seen[r.Url] = struct{}{}
		}
		out = append(out, r)
	}
	return out
}

func containsSQLQuery(input string) bool {
	regex := `(?i)\b(SELECT\s+.*?\s+FROM|INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM|CREATE\s+TABLE|DROP\s+TABLE|ALTER\s+TABLE)\b`
	re := regexp.MustCompile(regex)
	return re.MatchString(input)
}

// limitStringLength ensures a string doesn't exceed the maximum allowed length for DB fields
// If truncation is needed, it adds an ellipsis to indicate text was omitted
func limitStringLength(s string, maxLength int) string {
	if len(s) <= maxLength {
		return s
	}

	const ellipsis = "..."
	// Leave space for the ellipsis
	return s[:maxLength-len(ellipsis)] + ellipsis
}

// composeMemoryV2Into sends the memory-v2 prompt block on ch. It runs on its own
// goroutine, where a panic would take down the process (no caller can recover
// it), so a panic is logged and an empty block is sent instead: the collector in
// executeAgent waits on ch, and the turn carries on without memory.
func composeMemoryV2Into(ctx *security.RequestContext, ch chan<- MemoryPromptParts, request NBAgentRequest, agent NBAgent) {
	defer func() {
		if r := recover(); r != nil {
			ctx.GetLogger().Error("executor: memory-v2 compose panicked", "panic", r, "stack", string(debug.Stack()))
			ch <- MemoryPromptParts{}
		}
	}()
	ch <- ComposeMemoryV2BlockFn(ctx, request, agent)
}

// defaultMemoryComposeTimeout bounds the wait for the memory block when the
// setting is unset or nonsensical. Mirrors llm_memory_compose_timeout_ms.
const defaultMemoryComposeTimeout = 30 * time.Second

// memoryWaitDeadline is how long a turn waits for either memory builder. Unset
// or nonsensical falls back to the default: waiting forever is the defect being
// fixed, so it is not an option the config can ask for.
func memoryWaitDeadline() time.Duration {
	timeout := time.Duration(config.Config.MemoryComposeTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultMemoryComposeTimeout
	}
	return timeout
}

// waitForMemory returns what the builder produced, or the zero value once it
// outstays the deadline or the caller goes away: the turn is then answered
// without that memory instead of waiting on it, which is what used to hold a
// turn open indefinitely. Each channel is buffered, so a late builder still has
// somewhere to land and no goroutine is leaked.
func waitForMemory[T any](ctx *security.RequestContext, ch <-chan T, lateMsg string) T {
	timeout := memoryWaitDeadline()
	started := time.Now()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var zero T
	select {
	case v := <-ch:
		return v
	case <-ctx.GetContext().Done():
		// The caller has gone; no point holding this goroutine for the
		// remainder of the deadline.
		return zero
	case <-timer.C:
		ctx.GetLogger().Warn(lateMsg, "timeout", timeout.String(), "waited", time.Since(started).String())
		return zero
	}
}

func waitForMemoryParts(ctx *security.RequestContext, ch <-chan MemoryPromptParts) MemoryPromptParts {
	return waitForMemory(ctx, ch, "agentexecutor: memory compose outstayed its deadline; answering without memory")
}

func waitForMemoryNotebook(ctx *security.RequestContext, ch <-chan string) string {
	return waitForMemory(ctx, ch, "agentexecutor: memory notebook outstayed its deadline; answering without it")
}

// buildMemoryNotebookInto sends the legacy memory notebook on ch, with the same
// panic handling as composeMemoryV2Into.
func buildMemoryNotebookInto(ctx *security.RequestContext, ch chan<- string, request NBAgentRequest, agent NBAgent, conversationFacts []string) {
	defer func() {
		if r := recover(); r != nil {
			ctx.GetLogger().Error("executor: memory notebook panicked", "panic", r, "stack", string(debug.Stack()))
			ch <- ""
		}
	}()
	ch <- retrieveAndBuildMemoryNotebook(ctx, request, agent, conversationFacts)
}
