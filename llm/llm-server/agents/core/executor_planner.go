package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/tmc/langchaingo/agents"
	"github.com/tmc/langchaingo/callbacks"
	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/memory"
	"github.com/tmc/langchaingo/schema"
	"go.opentelemetry.io/otel/trace"
)

// MessageTerminationCacheNamespace is the namespace used for caching termination status.
const MessageTerminationCacheNamespace = "message_termination"

func init() {
	// Register the termination cache namespace with a default TTL from config
	common.CacheCreateNamespace(MessageTerminationCacheNamespace,
		common.CacheNamespaceWithExpiration(time.Duration(config.Config.LlmServerMessageTerminationCacheTTLSeconds)*time.Second),
		common.CacheNamespaceWithMaxEntries(1000),
	)
}

const plannerDummyTool = "planner"

const (
	executionModeParallelDispatch   = "parallel_dispatch"
	executionModeSequentialDispatch = "sequential_dispatch"
)

func plannerSupportsExecutionBatches(planner NBAgentPlanner) bool {
	switch planner.(type) {
	case *NBReActPlanner3, *NBReActPlanner4:
		return true
	default:
		return false
	}
}

func annotateExecutionBatch(actions []NBAgentPlannerToolAction, batchID, mode, fallbackReason string, parallelismLimit int) {
	for i := range actions {
		actions[i].ExecutionBatchID = batchID
		actions[i].ExecutionMode = mode
		actions[i].ExecutionBatchSize = len(actions)
		actions[i].SequentialFallbackReason = fallbackReason
		if mode == executionModeParallelDispatch {
			actions[i].ExecutionParallelismLimit = parallelismLimit
		}
	}
}

func annotatePlannerIteration(actions []NBAgentPlannerToolAction, iteration int) {
	for i := range actions {
		actions[i].PlannerIteration = iteration
	}
}

func unresolvedConfigForActionTool(tool toolcore.NBTool, configs map[string]string, availableConfigCount int) (string, bool) {
	if _, configurable := tool.(toolcore.NBToolConfig); !configurable {
		return "", false
	}
	if configs != nil && configs[tool.Name()] != "" {
		return tool.Name(), false
	}
	// Zero configurations produces a normal tool failure, while one is selected
	// automatically by followupForMultipleToolConfigs. Neither case can pause the
	// executor for user input, so it is safe to keep the surrounding batch parallel.
	return tool.Name(), availableConfigCount > 1
}

// parallelAuthorizationFallbackReason determines whether an action may pause
// this executor for write confirmation. Absence of a classifier means the tool
// has no parent-level authorization contract and is therefore safe for the
// batch scheduler; authorization is still enforced again by doAction. Once a
// tool opts into classification, however, an unknown result must fail closed.
func parallelAuthorizationFallbackReason(ctx *security.RequestContext, tool toolcore.NBTool, toolName, toolInput string) string {
	if tool == nil {
		return ""
	}
	if tool.GetType() != toolcore.NBToolTypeTool {
		return ""
	}

	if validator, ok := tool.(toolcore.ToolRequestInference); ok {
		reqType, err := validator.InferToolRequestType(ctx, toolName, toolInput)
		if err == nil && reqType != "" {
			if reqType == toolcore.ToolRequestTypeRead {
				return ""
			}
			return "potential_write"
		}
		if _, hasPromptInference := tool.(toolcore.ToolRequestInferencePrompt); hasPromptInference {
			return "llm_only_request_classification"
		}
		return "unknown_static_request_classification"
	}

	if _, hasPromptInference := tool.(toolcore.ToolRequestInferencePrompt); hasPromptInference {
		return "llm_only_request_classification"
	}
	return ""
}

// plannerToolNoData is the observation written when a tool succeeds (exit 0,
// status=Success) but produces empty stdout. Many CLI mutations are silent on
// success (e.g. `gh run rerun`, `kubectl apply`, `helm upgrade`, `aws s3 cp`),
// so an empty body is NOT a failure signal — it's the normal acceptance signal
// for write commands, or "no rows" for reads. The text is intentionally explicit
// to keep the summarizer / React loop from inferring failure from absence of stdout.
const plannerToolNoData = "Tool exited successfully with no output. For write/mutation operations this typically indicates the action was accepted; for read/query operations this indicates no matching results."

const (
	logErrGetMessage          = "plannerexecutor: unable to get conversation message"
	logInfoTerminated         = "plannerexecutor: conversation message terminated, stopping execution"
	logErrSaveAgentCall       = "plannerexecutor: failed to save agent call to DB"
	logErrUpdateAgentCall     = "plannerexecutor: failed to update agent call to DB"
	logErrUnableToGenerateFup = "plannerexecutor: unable to generate followup"
	logRequestType            = "request-type"
	strPlanId                 = "\n#PlanId: "
	strToolName               = "\n#ToolName: "
	strQuestion               = "\n#Question: "
	strAnswer                 = "\n#Answer: "
)

// checkMessageTerminationStatus checks if a conversation message has been terminated,
// using the project's cache abstraction to debounce database lookups.
func checkMessageTerminationStatus(messageId, accountId, conversationId string) (bool, error) {
	return CheckMessageTerminationStatus(messageId, accountId, conversationId)
}

// CheckMessageTerminationStatus checks if a conversation message has been
// terminated, using the project's cache abstraction to debounce database
// lookups.
func CheckMessageTerminationStatus(messageId, accountId, conversationId string) (bool, error) {
	if messageId == "" {
		return false, nil
	}
	// Try to get from cache first
	if val, ok := common.CacheGet(MessageTerminationCacheNamespace, messageId); ok {
		return string(val) == "true", nil
	}

	dao := GetConversationDao()
	if dao == nil {
		return false, nil
	}

	// Fetch from database on cache miss
	status := ConversationStatus("")
	message, err := dao.GetConversationMessage(messageId, accountId, conversationId)
	if errors.Is(err, sql.ErrNoRows) {
		// The metrics/traces sub-agents run under a delegated target's
		// account, not the message's; the conversation still identifies it.
		status, err = dao.GetConversationMessageStatus(messageId, conversationId)
	} else if err == nil {
		status = message.Status
	}
	if err != nil {
		return false, err
	}

	isTerminated := status == ConversationStatusTerminated || status == ConversationStatusKilled

	// Cache the result.
	// If terminated, we can cache it for longer as it's a final state.
	ttl := time.Duration(config.Config.LlmServerMessageTerminationCacheTTLSeconds) * time.Second
	if isTerminated {
		ttl = time.Duration(config.Config.LlmServerMessageTerminatedCacheTTLMinutes) * time.Minute
	}

	valStr := "false"
	if isTerminated {
		valStr = "true"
	}

	err = common.CacheSet(MessageTerminationCacheNamespace, messageId, []byte(valStr), common.CacheSetWithExpiration(ttl))
	if err != nil {
		slog.Warn("plannerexecutor: failed to update termination cache", "error", err, "messageId", messageId)
	}

	return isTerminated, nil
}

// promptStructuralMarkers are the delimiters used to separate fields in the
// planner context prompt. Tool observations and inputs are untrusted — if they
// contain these markers they can trick the LLM into misinterpreting the
// structure (indirect prompt injection). sanitizeToolOutput escapes them.
var promptStructuralMarkers = strings.NewReplacer(
	"#PlanId:", "#PlanId\u200B:",
	"#ToolName:", "#ToolName\u200B:",
	"#Question:", "#Question\u200B:",
	"#Answer:", "#Answer\u200B:",
)

// sanitizeToolOutput escapes structural markers inside untrusted tool output
// to prevent indirect prompt injection via crafted tool observations.
func sanitizeToolOutput(s string) string {
	return promptStructuralMarkers.Replace(s)
}

// normalizeToolInputForTool attempts to convert non-JSON tool input into JSON
// using the tool's InputSchema. Used by planners so the executor receives
// uniformly structured input regardless of how the LLM framed the action.
//
// If the input is already JSON, empty, or the tool has no schema properties,
// the original input is returned unchanged. Recognized non-JSON shapes:
//   - XML tags:          <id>abc</id><limit>1</limit>
//   - key=value pairs:   id=abc,status=FAILED  or  id=abc status=FAILED
//   - plain text + tool with EXACTLY ONE required string property → {"<field>": "<input>"}
//     (e.g. shell_execute→{command}, think→{reasoning}, docs→{query})
//
// The plain-text fallback used to hardcode "command" as the wrapping field,
// which was a legacy assumption from the pre-schema-render era. Now that
// tools can declare their real required field name (reasoning, query, ...),
// the wrap follows the schema's single required string field instead of
// assuming "command". Tools with zero or multiple required string fields
// don't get the wrap — plain text falls through to validation.
func normalizeToolInputForTool(tool toolcore.NBTool, input string) string {
	if input == "" || tool == nil {
		return input
	}
	if strings.HasPrefix(strings.TrimSpace(input), "{") {
		return input
	}

	schema := tool.InputSchema()
	if len(schema.Properties) == 0 {
		return input
	}

	args := map[string]any{}

	// Only scalar properties can be written as plain text. An object property
	// such as "target" must not capture a PromQL label or SQL column that
	// happens to share its name ('up{target="x"}', 'WHERE target=1').
	textProperty := func(name string) bool {
		prop, exists := schema.Properties[name]
		return exists && prop.Type != toolcore.ToolSchemaTypeObject
	}

	// Try XML tags: <id>value</id><limit>1</limit>
	if strings.Contains(input, "<") && strings.Contains(input, ">") {
		for propName := range schema.Properties {
			if !textProperty(propName) {
				continue
			}
			if val := common.XmlExtractTagContent(input, propName); val != "" {
				args[propName] = val
			}
		}
	}

	// Try key=value pairs: id=abc,status=FAILED or id=abc status=FAILED
	if len(args) == 0 && strings.Contains(input, "=") {
		for _, sep := range []string{",", " "} {
			parts := strings.Split(input, sep)
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if eqIdx := strings.Index(part, "="); eqIdx > 0 {
					key := strings.TrimSpace(part[:eqIdx])
					val := strings.TrimSpace(part[eqIdx+1:])
					if textProperty(key) && val != "" {
						args[key] = val
					}
				}
			}
		}
	}

	if len(args) > 0 {
		if jsonBytes, err := common.MarshalJson(args); err == nil {
			return string(jsonBytes)
		}
	}

	// Fallback: if the schema has EXACTLY ONE required string property AND
	// the input is plain text that didn't match any structured format,
	// wrap it under that field name. The LLM sometimes emits plain-text
	// input for ask_clarification / think / shell_execute / docs / etc.
	// Without this, the tool receives an empty required field.
	if field := singleRequiredStringField(schema); field != "" {
		wrapped := map[string]any{field: input}
		if jsonBytes, err := common.MarshalJson(wrapped); err == nil {
			return string(jsonBytes)
		}
	}

	return input
}

// singleRequiredStringField returns the sole required string field name in
// the schema, or "" if there are zero or more than one required string
// fields. Used by the plain-text wrap fallback in normalizeToolInputForTool
// so we can wrap under the tool's actual field (reasoning, command, query,
// args, ...) instead of assuming "command".
func singleRequiredStringField(schema toolcore.ToolSchema) string {
	var found string
	for _, name := range schema.Required {
		prop, ok := schema.Properties[name]
		if !ok {
			continue
		}
		if prop.Type != "" && prop.Type != toolcore.ToolSchemaTypeString {
			continue
		}
		if found != "" {
			// Second required string — no unambiguous choice, decline to wrap.
			return ""
		}
		found = name
	}
	return found
}

// normalizeToolInputByName locates a tool by name in the provided list and
// delegates to normalizeToolInputForTool. Returns the input unchanged if the
// tool is not found.
func normalizeToolInputByName(tools []toolcore.NBTool, toolName, input string) string {
	if input == "" {
		return input
	}
	for _, t := range tools {
		if matchesToolName(t, []string{toolName}) {
			return normalizeToolInputForTool(t, input)
		}
	}
	return input
}

// isInvalidToolName returns true for tool names that are clearly not real tools,
// e.g. "..." hallucinated by the LLM from truncated text in the context.
func isInvalidToolName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return true
	}
	for _, r := range trimmed {
		if r != '.' && r != '\u2026' {
			return false
		}
	}
	return true
}

type NBAgentPlannerExecutorResponse struct {
	Status            AgentExecutionStatus
	Response          string
	ResponseSummary   string
	IsTerminal        bool
	Invocations       []ToolInvocation
	Followup          FollowupRequest
	State             string
	AgentStepResponse any
	References        []toolcore.NBToolResponseReference
}

// newPlannerExecutor creates a new agent executor with an agent and the tools the agent can use.
func newPlannerExecutor(ctx *security.RequestContext, agentPlanner NBAgentPlanner, agent NBAgent, request NBAgentRequest, maxIterations int) *plannerExecutor {
	toolCallbackhandler := newPlannerExecutorCallbackHandler(ctx, request, agent)
	summaryToolName := ""
	if summaryToolPRovider, ok := agent.(NBAgentReActPlannerSummaryToolProvider); ok {
		summaryToolName = summaryToolPRovider.GetSummaryToolName()
	}
	// Preserve the original user query so sub-agents can use it for config selection.
	// The first executor (top-level) sets it; sub-agents inherit via QueryConfig propagation.
	if request.QueryConfig.OriginalUserQuery == "" {
		request.QueryConfig.OriginalUserQuery = request.Query
	}

	// Seed the in-memory discovered tools registry from QueryConfig so discoveries
	// survive multi-turn followups and multi-pod dispatch.
	if request.ConversationId != "" && len(request.QueryConfig.DiscoveredTools) > 0 {
		RecordDiscoveredTools(request.ConversationId, request.QueryConfig.DiscoveredTools)
	}

	return &plannerExecutor{
		ctx:                 ctx,
		agentPlanner:        agentPlanner,
		agent:               agent,
		agentRequest:        request,
		maxIterations:       maxIterations,
		memory:              memory.NewSimple(),
		toolCallbackHandler: toolCallbackhandler,
		stepKeys:            map[string]bool{},
		summaryToolName:     summaryToolName,
		toolCallCache:       turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}
}

type ActionNode struct {
	Action       NBAgentPlannerToolAction
	Dependencies map[string]struct{} // Set of toolIDs this node depends on
	Status       string              // "pending", "running", "completed", "failed"
	Result       NBAgentPlannerToolActionStep
}

type plannerExecutor struct {
	ctx                 *security.RequestContext
	agentPlanner        NBAgentPlanner
	agent               NBAgent
	agentRequest        NBAgentRequest
	memory              schema.Memory
	finish              *NBAgentPlannerFinishAction
	toolCallbackHandler NBAgentToolCallback
	maxIterations       int
	currentIteration    int
	steps               []NBAgentPlannerToolActionStep
	currentAction       []NBAgentPlannerToolAction
	stepKeys            map[string]bool
	batchSteps          []NBAgentPlannerToolActionStep // what the current sequential batch ran, until accumulateSteps folds it into steps
	retriedInPlaceAt    int                            // len(steps) when a failed step was last retried in place: that call ran after every step before this index
	summaryToolName     string
	toolCallCache       turnToolCallCache // Normalized cache for tool results, persists across plan regeneration within a turn
	// pausedOn holds, per paused tool call, the followup it paused on. Unmarshal
	// fills it before dropping the WAITING steps, so the resume pass can tell an
	// approval from a question, and this agent's question from a sub-agent's.
	pausedOn map[string]FollowupRequest
	// configMu guards agentRequest.QueryConfig's ToolConfigs and ToolConfigMetadata
	// maps. doIterationParallel runs several actions against this one executor, and
	// every one of them resolves its tool's config through the same maps.
	configMu sync.Mutex
	// readOnlyRefusals counts writes refused in a read-only run; parallel
	// actions refuse concurrently, hence the lock.
	readOnlyMu       sync.Mutex
	readOnlyRefusals int
	// replicaLimitRefusals counts scales refused by the account's replica
	// limit in this turn; guarded by readOnlyMu.
	replicaLimitRefusals int
	// stopReason says why a loop brake ended the run before it finished, for
	// the summary to tell the reader; empty when no brake fired (#40199).
	stopReason string
}

func (e *plannerExecutor) GetInputKeys() []string {
	return []string{"input"}
}

func (e *plannerExecutor) GetOutputKeys() []string {
	return []string{"output"}
}

func (e *plannerExecutor) GetMemory() schema.Memory {
	return e.memory
}

func (e *plannerExecutor) GetCallbackHandler() callbacks.Handler {
	return nil
}

// completeResumedPlan moves the executor to the next planner turn after all
// actions from a client-tool pause have been reconciled. It must not be called
// while an action is still waiting; those paths return before reaching it.
func (e *plannerExecutor) completeResumedPlan() {
	e.currentIteration++
	e.currentAction = nil
}

// accumulateSteps folds the steps produced by one iteration into e.steps,
// deduplicating by ToolID (a hash of tool+normalized input, so an identical
// retried command reuses the same ID). New ToolIDs are appended.
//
// A step whose ToolID is already recorded is normally the LLM re-proposing
// already-completed work and is dropped. The exception: when the prior step
// for that ToolID FAILED (or returned no data) and the retry now SUCCEEDS, the
// stale failure is replaced in place with the successful result. Without this,
// a created resource (e.g. a GitHub issue created on the second attempt after a
// transient config error) is stranded as a failure in e.steps and the
// summarizer reports it as failed with "Recommended Next Steps" to re-run.
//
// Returns true when at least one prior failed step was upgraded to success, so
// the caller can treat the iteration as progress rather than a duplicate-loop spin.
func (e *plannerExecutor) accumulateSteps(steps []NBAgentPlannerToolActionStep) bool {
	upgraded := false
	e.batchSteps = nil
	for _, step := range steps {
		if _, ok := e.stepKeys[step.Action.ToolID]; !ok {
			e.stepKeys[step.Action.ToolID] = true
			e.steps = append(e.steps, step)
			continue
		}
		if step.Status != ToolStatusSuccess {
			continue
		}
		for idx := range e.steps {
			if e.steps[idx].Action.ToolID == step.Action.ToolID &&
				(e.steps[idx].Status == ToolStatusFailure || e.steps[idx].Status == ToolStatusEmptyResult) {
				e.ctx.GetLogger().Info("plannerexecutor: replacing prior failed step with successful retry of identical command",
					"agent", e.agent.GetName(), "tool", step.Action.Tool, "toolId", step.Action.ToolID)
				e.steps[idx] = step
				e.retriedInPlaceAt = len(e.steps)
				upgraded = true
				break
			}
		}
	}
	return upgraded
}

// reuseCachedStep turns a turn-cache hit into a step for the new action. The
// step takes the new action's ToolID and DisplayID, because that is the call
// and the number the model sees; SourceToolID keeps the ToolID of the step
// that actually ran, since a cache hit writes no tool-call row of its own and a
// citation of it has to open that earlier row. A cached step that was itself a
// cache hit keeps the SourceToolID it already carries.
func reuseCachedStep(cached *NBAgentPlannerToolActionStep, action NBAgentPlannerToolAction) {
	if cached.Action.SourceToolID == "" {
		cached.Action.SourceToolID = cached.Action.ToolID
	}
	cached.Action.ToolID = action.ToolID
	cached.Action.DisplayID = action.DisplayID
}

func (e *plannerExecutor) Call(ctx context.Context, inputValues map[string]any, _ ...chains.ChainCallOption) (map[string]any, error) {
	defer func() {
		hits, misses, entries := e.toolCallCache.Stats()
		if hits > 0 || entries > 0 {
			e.ctx.GetLogger().Info("plannerexecutor: tool call cache summary",
				"hits", hits, "misses", misses, "entries", entries)
		}
	}()

	inputs, err := inputsToString(inputValues)
	if err != nil {
		return nil, err
	}
	nameToTool := getNameToTool(e.agentPlanner.GetTools())

	consecutiveFailedIters := 0
	consecutiveDuplicateIters := 0
	e.stopReason = ""
	// Whether the run ended on a cap rather than a finish; see the end.
	budgetStopped := false
	var budgetUsed, budgetLimit int64
	// A resumed run already at its turn cap runs no iteration at all.
	ranOutOfTurns := e.currentIteration >= e.maxIterations
	for i := e.currentIteration; i < e.maxIterations; i++ {
		if ctx.Err() != nil {
			e.ctx.GetLogger().Warn("plannerexecutor: context deadline exceeded, breaking loop", "agent", e.agent.GetName(), "iteration", i)
			break
		}
		// A run over the token budget its policy set calls no more tools and
		// answers with what it has, the same way as when it runs out of turns.
		if used, limit, spent := policyFor(e.ctx).BudgetSpent(e.ctx); spent {
			e.ctx.GetLogger().Warn("plannerexecutor: run token budget reached, stopping tools and answering with what it has",
				"agent", e.agent.GetName(), "iteration", i, "tokens_used", used, "token_budget", limit)
			budgetStopped, budgetUsed, budgetLimit = true, used, limit
			break
		}
		e.currentIteration = i

		var finish *NBAgentPlannerFinishAction
		iterStart := time.Now()
		e.ctx.GetLogger().Info("plannerexecutor: iteration starting", "agent", e.agent.GetName(), "iteration", i)
		prevStepCount := len(e.steps)
		steps, finish, err := e.doIteration(ctx, e.steps, nameToTool, inputs)
		e.ctx.GetLogger().Info("plannerexecutor: iteration complete", "iteration", i, "duration", time.Since(iterStart).String(), "steps", len(steps), "hasFinish", finish != nil)
		upgradedFailedStep := e.accumulateSteps(steps)

		// Duplicate-action loop detection: if the LLM returns non-empty steps
		// but none are new (all were reused from history via skip logic) and
		// there's no Finish, the planner is spinning on already-done work.
		// Break after 2 consecutive such iterations and fall through to
		// summarizeConversation. Observed with redis SLOWLOG GET: agent
		// keeps proposing same command despite having the result — wastes
		// 10 iterations × 10s otherwise (#28141).
		if finish == nil && len(steps) > 0 && !upgradedFailedStep && (len(e.steps) == prevStepCount || onlyRepeatedShellChanges(steps)) {
			consecutiveDuplicateIters++
			if consecutiveDuplicateIters >= 2 {
				e.ctx.GetLogger().Warn("plannerexecutor: breaking after 2 consecutive duplicate-action iterations (LLM looping on completed work)", "agent", e.agent.GetName(), "iteration", i)
				e.stopReason = stopReasonDuplicateActions
				break
			}
		} else {
			consecutiveDuplicateIters = 0
		}
		e.finish = finish
		if finish != nil {
			e.ctx.GetLogger().Debug("plannerexecutor: finishing execution", "status", finish.Status, "data", finish.Data)
			output := common.XmlExtractCDATA(finish.Data)
			// A run paused on a question has not answered yet.
			if finish.Status != ConversationStatusWaiting && finish.Status != ConversationStatusWaitingForClientTool {
				used, limit, _ := policyFor(e.ctx).BudgetSpent(e.ctx)
				output = policyFor(e.ctx).FinishAnswer(e.ctx, e.agent, output, used, limit, false, false, "")
			}
			return map[string]any{
				"output": output,
			}, err
		}

		if err != nil {
			// If we have accumulated steps, don't bail out — fall through to
			// summarizeConversation so the user gets a partial answer instead
			// of a raw error. This covers cases like the react loop exhausting
			// its inner iterations or returning ErrAgentNoReturn after max attempts.
			if len(e.steps) > 0 {
				e.ctx.GetLogger().Warn("plannerexecutor: iteration returned error but steps exist, falling through to summarization", "error", err, "stepsCount", len(e.steps))
				e.stopReason = stopReasonPlanFailed
				break
			}
			return nil, err
		}

		// Fast-fail: if the LLM returned no parseable actions OR only failures,
		// count consecutive bad iterations. Breaking after 2 prevents burning
		// 5+ iterations × 16s on a stuck model.
		if shouldCountFailedIteration(steps, config.Config.LlmServerNoProgressBrakeEnabled) {
			consecutiveFailedIters++
			if consecutiveFailedIters >= 2 {
				e.ctx.GetLogger().Warn("plannerexecutor: breaking after 2 consecutive iterations with no usable actions", "agent", e.agent.GetName(), "iteration", i)
				e.stopReason = stopReasonNoUsableActions
				break
			}
		} else {
			consecutiveFailedIters = 0
		}

		// No-progress brake (flag-gated, stats-based): the executor already counts
		// consecutive same-tool no-progress calls in NoProgressRepeatCount (which
		// unifies the prior byte-identical / trivial-result / access-denied counters
		// — see countConsecutiveNoProgressForTool). A static notice "demonstrably
		// does not break these loops." When the counter crosses the brake threshold
		// the model is fishing (re-formulating queries that keep coming back
		// empty / identical). Break and fall through to summarizeConversation with
		// what's been gathered. Keys on OUTCOMES, not command sameness.
		if config.Config.LlmServerNoProgressBrakeEnabled {
			brakeAt := config.Config.LlmServerNoProgressBrakeThreshold
			if brakeAt < 2 {
				brakeAt = 3
			}
			stuck := false
			for j := range steps {
				if stepIsStuck(&steps[j], brakeAt) {
					e.ctx.GetLogger().Warn("plannerexecutor: no-progress brake — breaking; tool stuck on repeated/trivial results (fishing)",
						"agent", e.agent.GetName(), "iteration", i, "tool", steps[j].Action.Tool,
						"noProgressCount", steps[j].NoProgressRepeatCount, "threshold", brakeAt)
					stuck = true
					break
				}
			}
			if stuck {
				e.stopReason = stopReasonNoProgress
				break
			}
		}
		// Reached only when no break above fired.
		ranOutOfTurns = i == e.maxIterations-1
	}

	result, err := e.summarizeConversation()
	if err == nil && result != nil && len(result) > 0 {
		e.recordUncritiquedSummary(inputs["input"], result)
		// The run policy sees every final answer, and may mark one a cap or a
		// loop brake cut short.
		if output, ok := result["output"].(string); ok {
			cutShort := budgetStopped || ranOutOfTurns || e.stopReason != ""
			if !budgetStopped {
				budgetUsed, budgetLimit, _ = policyFor(e.ctx).BudgetSpent(e.ctx)
			}
			result["output"] = policyFor(e.ctx).FinishAnswer(e.ctx, e.agent, output, budgetUsed, budgetLimit, cutShort, budgetStopped, e.stopReason)
		}
		return result, err
	} else if err != nil {
		e.ctx.GetLogger().Error("plannerexecutor: unable to summarize conversation", "error", err)
		return nil, err
	}

	return map[string]any{"output": agents.ErrNotFinished.Error()}, agents.ErrNotFinished
}

// isTopLevel reports whether this executor runs the conversation's own agent
// rather than a delegated sub-agent.
func (e *plannerExecutor) isTopLevel() bool {
	return e.agentRequest.ParentAgentId == "" || e.agentRequest.ParentAgentId == e.agentRequest.AgentId
}

// planContext carries the run's remaining step budget to the planner, which
// tells the model when it is nearly spent (finalIterationsNote) so it writes
// the final answer itself instead of being cut off by the cap. Every run gets
// it, critiqued or not: a chat or sub-agent that hits the cap otherwise ends
// without the model ever knowing it was about to (#40199).
func (e *plannerExecutor) planContext(ctx context.Context) context.Context {
	if e.maxIterations <= 0 {
		return ctx // no budget known: say nothing rather than "0 steps left"
	}
	left := max(e.maxIterations-e.currentIteration, 0)
	if left <= finalIterationsWarning {
		e.ctx.GetLogger().Info("plannerexecutor: step budget nearly spent, telling the planner",
			"agent", e.agent.GetName(), "iterationsLeft", left, "maxIterations", e.maxIterations)
	}
	return context.WithValue(ctx, llmruntime.ContextKeyIterationsLeft, left)
}

// critiqueApplies mirrors the planners' gate for critiquing a final answer:
// requested explicitly, or a top-level investigation, unless the agent opts out.
// Only those runs get the finish-now note and the fallback record: other runs
// lose nothing to the fallback summary, and agents with a small iteration cap
// would otherwise be told to stop almost at once.
func (e *plannerExecutor) critiqueApplies() bool {
	allowed := e.agentRequest.EnableCritique || (e.isTopLevel() && IsInvestigationRequestTask(e.agentRequest.Query))
	if agent, ok := e.agent.(NBAgentReActPlannerCritiqueSupport); ok {
		allowed = allowed && agent.CritiqueEnabled()
	}
	return allowed
}

// recordUncritiquedSummary marks an answer the fallback summary wrote for a run
// whose finish would have been critiqued: the run ended without a finish (the
// iteration cap, a brake or the agent timeout), so no critique ran. Without
// this the case is indistinguishable from an accepted answer (#40774).
func (e *plannerExecutor) recordUncritiquedSummary(input string, result map[string]any) {
	if !e.critiqueApplies() {
		return
	}
	planner := "react3"
	if _, ok := e.agentPlanner.(*NBReActPlanner4); ok {
		planner = "react4"
	}
	notebook := ""
	if p, ok := e.agentPlanner.(NBAgentNotebookProvider); ok {
		notebook = p.GetNotebook()
	}
	answer, _ := result["output"].(string)
	e.ctx.GetLogger().Warn("plannerexecutor: final answer came from the fallback summary and was not critiqued",
		"agent", e.agent.GetName(), "iteration", e.currentIteration, "maxIterations", e.maxIterations, "steps", len(e.steps))
	captureClaimStop(e.ctx, e.agentRequest, planner, e.agent.GetName(), claimStatusFallbackSummary, input, answer, notebook, e.steps)
}

// shouldCountFailedIteration reports whether an iteration should advance the
// consecutive-failure brake. Empty iterations retain the legacy behavior.
// Counting non-empty all-failure iterations is gated with the broader
// no-progress brake because ToolStatusFailure spans parser, validation,
// condition, scheduling, and execution failures across every agent.
func shouldCountFailedIteration(steps []NBAgentPlannerToolActionStep, countNonEmptyFailures bool) bool {
	if len(steps) == 0 {
		return true
	}
	if !countNonEmptyFailures {
		return false
	}
	for _, step := range steps {
		if step.Status != ToolStatusFailure || step.IsCircuitOpen {
			return false
		}
	}
	return true
}

// buildToolCallSummary renders the per-step status block fed into the
// summarizer prompt and returns whether any genuine FAILURE was observed.
//
// Status mapping:
//   - ToolStatusFailure     → "FAILED"            (counts as failure), unless
//     IsCircuitOpen is set → "TEMPORARILY_UNAVAILABLE" (NOT a failure — the
//     breaker fast-failed the call, the tool itself never ran)
//   - ToolStatusEmptyResult → "SUCCESS_NO_OUTPUT" (NOT a failure — exit 0
//     with empty stdout is the normal success signal for write/mutation
//     CLIs like `gh run rerun`, `kubectl apply`, `helm upgrade`,
//     `aws s3 cp`. For read commands it means "no rows".)
//   - ToolStatusWaiting / ToolStatusWaitingForClient → "WAITING" (the action
//     is pending user confirmation or client execution, not complete — must
//     not be reported to the summarizer as SUCCESS, mirroring the WAITING
//     skip in GetToolInvocations).
//   - everything else       → "SUCCESS"
//
// Treating SUCCESS_NO_OUTPUT as failure (the previous behavior) caused two
// bugs: (1) the React loop retried write/mutation commands, risking
// duplicate side-effects, and (2) the summarizer reported failure to users
// when the action had actually succeeded. See issue #29875.
func buildToolCallSummary(steps []NBAgentPlannerToolActionStep) (string, bool) {
	var b strings.Builder
	b.WriteString("\n\nTOOL CALL SUMMARY:\n")
	hasAnyFailure := false
	for i, step := range steps {
		status := "SUCCESS"
		switch {
		case step.Status == ToolStatusFailure && step.IsCircuitOpen:
			status = "TEMPORARILY_UNAVAILABLE"
		case step.Status == ToolStatusFailure:
			status = "FAILED"
			hasAnyFailure = true
		case step.Status == ToolStatusEmptyResult:
			status = "SUCCESS_NO_OUTPUT"
		case step.Status == ToolStatusWaiting, step.Status == ToolStatusWaitingForClient:
			status = "WAITING"
		}
		toolName := step.Action.Tool
		if toolName == "" {
			toolName = "(unknown)"
		}
		fmt.Fprintf(&b, "%d. %s — %s\n", i+1, toolName, status)
	}
	b.WriteString("\nIMPORTANT: If the last intended action (like updating/applying changes) was NOT executed because iterations ran out, clearly state that in your summary. Do NOT say 'I will do X' if X was not actually done.\n")
	return b.String(), hasAnyFailure
}

// sanitizeSummaryOutput strips a leaked <update_notebook> wrapper from the
// summarization fallback's response. summarizeConversation's own prompt asks
// for prose ("Summarize all the previous conversation..."), but a
// conversation that spent its whole iteration budget on notebook-only turns
// (every prior turn wrapped in <update_notebook>, no <final_answer> ever
// produced) conditions the model to keep answering in that same shape even
// when asked to summarize — observed live: benchmark run dd7bc6b21b45's
// 108_logs_nearby_lines rerun returned raw "<update_notebook>...
// </update_notebook>" markup (headers, tables, [NEXT] action items) as the
// user-facing answer verbatim. Unlike parseCompletion's containsTextToolCall
// check (which treats this shape as a retryable parse failure mid-loop),
// summarizeConversation is already the last-resort fallback — there is no
// further retry to fall back to — so the correct recovery here is to unwrap
// the notebook and surface its content, which is genuinely informative
// analysis text, rather than either the raw tags or a bare error.
func sanitizeSummaryOutput(content string) string {
	trimmed := strings.TrimSpace(content)
	inner := strings.TrimSpace(common.XmlExtractTagContent(trimmed, "update_notebook"))
	if inner == "" {
		return content
	}
	// Only unwrap when the notebook block IS the response (give or take
	// whitespace) — a genuine prose answer that happens to mention the tag
	// name in passing must not be mangled.
	withoutTags := strings.TrimSpace(strings.NewReplacer(
		"<update_notebook>", "", "</update_notebook>", "",
	).Replace(trimmed))
	if withoutTags != strings.TrimSpace(inner) {
		return content
	}
	return inner
}

func (e *plannerExecutor) summarizeConversation() (map[string]any, error) {
	// OTEL: Start Summarize Span
	_, span := e.ctx.GetTracer().Start(e.ctx.GetContext(), "Agent:Summarize")
	defer span.End()

	// Build tool call status summary for accurate summarization.
	toolSummaryStr, hasAnyFailure := buildToolCallSummary(e.steps)

	mclist := []llms.MessageContent{
		{
			Role:  llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{llms.TextContent{Text: e.agentRequest.Query}},
		},
	}
	for _, toolCall := range e.GetToolInvocations() {
		mc := llms.MessageContent{
			Role:  llms.ChatMessageTypeAI,
			Parts: []llms.ContentPart{llms.TextContent{Text: toolCall.Log}},
		}
		mclist = append(mclist, mc)
		mc = llms.MessageContent{
			Role:  llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{llms.TextContent{Text: toolCall.Response.Content}},
		}
		mclist = append(mclist, mc)
	}

	summarizationPrompt := fmt.Sprintf("Summarize all the previous conversation and return a response based on the question asked.\nIMPORTANT: Do not include any internal technical data flows, queries, prompts, architecture paths, or execution plans in your summary.\nIMPORTANT: If you ran out of steps before completing an action, clearly state what was NOT completed.\nIMPORTANT: A tool call labeled SUCCESS_NO_OUTPUT means the tool exited with status=success and empty stdout. For write/mutation commands (e.g. gh run rerun, kubectl apply, helm upgrade, aws s3 cp), this is the normal success signal — report the action as completed. Do NOT infer failure from absence of stdout.%s", toolSummaryStr)

	if hasAnyFailure {
		summarizationPrompt += "\n\nSome tool calls FAILED. Review the tool call summary above." +
			"\n- If the gathered data is sufficient to answer the question, provide a confident answer." +
			"\n- If critical data is missing and you cannot provide a reliable answer:" +
			"\n  1. Clearly state what could NOT be investigated and why." +
			"\n  2. Under a '**Recommended Next Steps**' section, provide specific CLI commands or manual steps the user can run to gather the missing information." +
			"\n  3. Do NOT fabricate findings for the missing data."
	}
	if e.stopReason != "" {
		summarizationPrompt += "\n\nIMPORTANT: This run was stopped early, before it finished, because " + e.stopReason + "." +
			" Begin the answer by saying that it stopped early and why, then give what was found and clearly state what was NOT completed."
	}
	// This summary is the final answer when the run stops on a cap, so it
	// carries the run policy's answer instructions too.
	if format := policyFor(e.ctx).AnswerInstructions(e.ctx, e.agent); format != "" {
		summarizationPrompt += "\n\n" + format
	}
	mclist = append(mclist, llms.MessageContent{
		Role:  llms.ChatMessageTypeHuman,
		Parts: []llms.ContentPart{llms.TextContent{Text: summarizationPrompt}},
	})
	// This call writes the agent's answer when it runs out of steps, without
	// the agent's system prompt — carry its always-on instructions (#40899) so
	// answer rules ("report latency in ms") still apply.
	if block := AgentInstructionsBlock(e.agentRequest); block != "" {
		mclist = append([]llms.MessageContent{llms.TextParts(llms.ChatMessageTypeSystem, block)}, mclist...)
	}

	// Use Lite model for summarization to improve performance.
	// WithoutCancel ensures summarization completes even if the parent context
	// (HTTP request or agent timeout) has expired — this is critical for the
	// deadline-exceeded partial-result path.
	summaryCtx := security.NewRequestContext(
		context.WithValue(context.WithoutCancel(e.ctx.GetContext()), llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary),
		e.ctx.GetSecurityContext(),
		e.ctx.GetLogger(),
		e.ctx.GetTracer(),
		e.ctx.GetMeter(),
	)
	response, err := llmruntime.GenerateAndTrackLLMContent(summaryCtx, e.agentRequest.UserId, e.agentRequest.AccountId, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.ParentAgentId, true, mclist, true, llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask))
	if err != nil {
		// Propagate rather than swallow: a caller that sees (nil, nil) here falls
		// through to the generic agents.ErrNotFinished ("agent not finished before
		// max iterations"), masking the actual cause (e.g. a provider 429) behind a
		// message that looks like an iteration-budget exhaustion even when, as in
		// benchmark run dd7bc6b21b45's 111_pod_names_contain_service, only 2 of 10
		// iterations were used.
		slog.Error("plannerexecutor: unable to generate llm contents", "error", err)
		return nil, err
	}
	if response != nil && len(response.Choices) > 0 {
		output := sanitizeSummaryOutput(response.Choices[0].Content)
		// Last answer, no retry behind it #39704: drop text tool calls & keep the answer around them;
		// a summary that is only a call would ship undone work as the answer, so it fails.
		if containsTextToolCall(output, nil) {
			rest := stripTextToolCalls(output)
			if len(rest) < minSummaryAnswerBytes || containsTextToolCall(rest, nil) {
				e.ctx.GetLogger().Warn("plannerexecutor: summary wrote a tool call as text; failing the run instead of returning it",
					"text", common.TruncateHead(output, textToolCallLogBytes))
				return nil, errSummaryTextToolCall
			}
			e.ctx.GetLogger().Warn("plannerexecutor: summary held a tool call written as text; returning the answer without it",
				"removedBytes", len(output)-len(rest))
			output = rest
		}
		return map[string]any{"output": output}, nil
	}
	return nil, nil
}

// Why a loop brake stopped the run, worded for the summary to pass on (#40199).
const (
	stopReasonDuplicateActions = "it repeated steps it had already completed twice in a row"
	stopReasonNoUsableActions  = "two steps in a row produced no usable action"
	stopReasonNoProgress       = "a tool kept returning errors, empty or identical results"
	stopReasonPlanFailed       = "it could not plan its next step"
)

// ponytail: length heuristic for "a real answer is left"; on test, call-only summaries leave
// <= 93 bytes & answers around a call >= 675. Revisit if a short real answer is failed.
const minSummaryAnswerBytes = 200

// errSummaryTextToolCall: the fallback summary was a text tool call. Users see
// runStoppedEarlyMessage (sanitizeErrorForUser); this text is for logs.
var errSummaryTextToolCall = errors.New("the investigation stopped before it finished: the model described its next steps instead of running them. Please retry")

// evaluateConditions checks if an action should be executed based on its conditions.
// It returns true if the action should be executed, false otherwise.
func (e *plannerExecutor) evaluateConditions(action NBAgentPlannerToolAction, availableSteps []NBAgentPlannerToolActionStep) (bool, error) {
	if action.Condition.Expression == "" && action.Condition.Prompt == "" && len(action.Condition.AllowedResponses) == 0 {
		return true, nil
	}

	previousOutputs := make(map[string]any)
	for _, depToolID := range action.Dependency {
		found := false
		for _, step := range availableSteps {
			if step.Action.ToolID == depToolID {
				// Attempt to unmarshal observation if it's JSON
				var jsonData any
				if err := common.UnmarshalJson([]byte(step.Observation), &jsonData); err == nil {
					previousOutputs[step.Action.ToolID] = jsonData // Use ToolID as key
				} else {
					previousOutputs[step.Action.ToolID] = step.Observation
				}
				found = true
				break
			}
		}
		if !found {
			// If a dependency's output is not found, it might mean the condition cannot be reliably evaluated.
			// Depending on strictness, this could be an error or treated as the condition not being met.
			// For now, let's log and proceed; govaluate will error if the variable is missing.
			e.ctx.GetLogger().Warn("plannerexecutor: dependency output not found for condition evaluation", "actionToolID", action.ToolID, "dependencyToolID", depToolID)
		}
	}

	// Evaluate ConditionExpression
	if action.Condition.Expression != "" {
		result, err := common.EvaluateExpression(previousOutputs, action.Condition.Expression)
		if err != nil {
			e.ctx.GetLogger().Warn("plannerexecutor: failed to evaluate condition expression, treating as false", "expression", action.Condition.Expression, "contextKeys", slices.Collect(maps.Keys(previousOutputs)), "error", err)
			// If evaluation fails (e.g., missing variable, type error), treat as condition not met.
			return false, err
		}

		boolResult, ok := result.(bool)
		if !ok {
			e.ctx.GetLogger().Error("plannerexecutor: condition expression did not return a boolean", "expression", action.Condition.Expression, "result", result)
			return false, fmt.Errorf("condition expression '%s' did not return a boolean", action.Condition.Expression)
		}
		if !boolResult {
			e.ctx.GetLogger().Info("plannerexecutor: condition expression evaluated to false, skipping action", "toolId", action.ToolID, "expression", action.Condition.Expression)
			return false, nil
		}
	}

	// Evaluate ConditionLLM
	if action.Condition.Prompt != "" || len(action.Condition.AllowedResponses) > 0 {
		var llmInputDataBuilder strings.Builder
		for i, depToolID := range action.Dependency {
			if output, exists := previousOutputs[depToolID]; exists {
				var outputStr string
				if strVal, ok := output.(string); ok {
					outputStr = strVal
				} else {
					jsonBytes, err := common.MarshalJson(output)
					if err == nil {
						outputStr = string(jsonBytes)
					} else {
						outputStr = fmt.Sprintf("%v", output)
					}
				}
				llmInputDataBuilder.WriteString(outputStr)
				if i < len(action.Dependency)-1 {
					llmInputDataBuilder.WriteString("\n---\n")
				}
			}
		}
		llmInputData := llmInputDataBuilder.String()

		if len(action.Condition.AllowedResponses) == 0 {
			action.Condition.AllowedResponses = []string{
				"true",
				"false",
			}
		}

		// Use a default prompt if none is provided but PossibleResponses is used
		promptToUse := action.Condition.Prompt
		if len(action.Condition.AllowedResponses) > 0 {
			promptToUse = promptToUse + "\n\nOutput Format - Analyze the following data and respond with one of the following values, do not include any explanation.: " + strings.Join(action.Condition.AllowedResponses, ", ")
		}

		formattedPrompt := promptToUse
		if strings.Contains(promptToUse, "{{input_data}}") {
			formattedPrompt = strings.ReplaceAll(promptToUse, "{{input_data}}", llmInputData)
		} else if llmInputData != "" {
			formattedPrompt = promptToUse + "\n\nData: " + llmInputData
		}

		// Condition evaluation resolves as normal flow — no model-tier tag.
		conditionCtx := security.NewRequestContext(
			e.ctx.GetContext(),
			e.ctx.GetSecurityContext(),
			e.ctx.GetLogger(),
			e.ctx.GetTracer(),
			e.ctx.GetMeter(),
		)
		llmResponse, err := llmruntime.GenerateAndTrackLLMContent(conditionCtx, e.agentRequest.UserId, e.agentRequest.AccountId, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AgentId, true, []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, formattedPrompt)}, true, llms.WithTemperature(0.0), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask))
		if err != nil || len(llmResponse.Choices) == 0 || llmResponse.Choices[0].Content == "" {
			e.ctx.GetLogger().Error("plannerexecutor: LLM call for condition failed or returned no content", "prompt", egressfilter.RedactForLog(formattedPrompt), "error", err)
			return false, fmt.Errorf("LLM condition call failed or returned no content: %w", err)
		}

		actualResponse := strings.TrimSpace(llmResponse.Choices[0].Content)
		expectedResponse := strings.TrimSpace(action.Condition.ExpectedResponse)
		possibleResponses := action.Condition.AllowedResponses

		// Check against PossibleResponses first if provided
		if len(possibleResponses) > 0 {
			if !slices.Contains(possibleResponses, actualResponse) {
				e.ctx.GetLogger().Info("plannerexecutor: LLM response not in possible responses, skipping action", "toolId", action.ToolID, "response", actualResponse, "possible", possibleResponses)
				return false, nil
			}
			// If response is in possible responses, proceed to check ExpectedResponse if it exists
		}

		// Check against ExpectedResponse if provided (and if PossibleResponses check passed or wasn't applicable)
		if expectedResponse != "" && actualResponse != expectedResponse {
			e.ctx.GetLogger().Info("plannerexecutor: LLM condition not met", "toolId", action.ToolID, "expected", expectedResponse, "actual", actualResponse)
			return false, nil // Condition not met if ExpectedResponse doesn't match
		}
		e.ctx.GetLogger().Info("plannerexecutor: LLM condition met", "toolId", action.ToolID)
	}

	return true, nil
}

func (e *plannerExecutor) doIteration(
	ctx context.Context,
	previousIterationSteps []NBAgentPlannerToolActionStep,
	nameToTool map[string]toolcore.NBTool,
	input map[string]string,
) (steps []NBAgentPlannerToolActionStep, finishAct *NBAgentPlannerFinishAction, err error) {
	// Shared validation and termination check
	if e == nil || e.ctx == nil {
		return nil, nil, fmt.Errorf("invalid executor or context")
	}
	if e.agentRequest.MessageId == "" || e.agentRequest.AccountId == "" || e.agentRequest.ConversationId == "" {
		e.ctx.GetLogger().Error("plannerexecutor: invalid agent request, missing required fields", "agentRequest", slog.AnyValue(e.agentRequest))
		return nil, nil, fmt.Errorf("invalid agent request")
	}
	isTerminated, err := checkMessageTerminationStatus(e.agentRequest.MessageId, e.agentRequest.AccountId, e.agentRequest.ConversationId)
	if err != nil {
		e.ctx.GetLogger().Warn(logErrGetMessage, "message", err.Error(), "messageId", e.agentRequest.MessageId)
		return nil, nil, err
	}
	if isTerminated {
		e.ctx.GetLogger().Info(logInfoTerminated, "messageId", e.agentRequest.MessageId)
		return nil, &NBAgentPlannerFinishAction{
			Data:   "Conversation terminated by user.",
			Status: ConversationStatusTerminated,
		}, nil
	}

	// Plan generation (centralized)
	var actions []NBAgentPlannerToolAction
	var finish *NBAgentPlannerFinishAction
	if len(e.currentAction) == 0 {
		// OTEL: Start Plan Span
		var span trace.Span
		_, span = e.ctx.GetTracer().Start(e.ctx.GetContext(), "Agent:Plan")
		e.ctx.GetLogger().Info("plannerexecutor: generating plan", "agent", e.agent.GetName(), "iteration", e.currentIteration)
		planStart := time.Now()
		actions, finish, err = e.agentPlanner.Plan(e.planContext(ctx), previousIterationSteps, input["input"])
		span.End() // End plan span immediately after planning
		e.ctx.GetLogger().Info("plannerexecutor: plan generation complete", "duration", time.Since(planStart).String(), "actions", len(actions), "hasFinish", finish != nil)

		if errors.Is(err, agents.ErrUnableToParseOutput) {
			formattedObservation := err.Error()
			dummyActionForError := NBAgentPlannerToolAction{ToolID: "parse_error_" + common.GenerateUUID(), Tool: "error_parser", ToolInput: "error_observation"}
			return []NBAgentPlannerToolActionStep{{Action: dummyActionForError, Observation: formattedObservation, Status: ToolStatusFailure}}, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		e.ctx.GetLogger().Info("plannerexecutor: plan generated", "agent", e.agent.GetName(), "actionsCount", len(actions), "isFinish", finish != nil)
	} else {
		actions = e.currentAction
		e.currentAction = []NBAgentPlannerToolAction{}
		e.ctx.GetLogger().Info("plannerexecutor: using current actions", "agent", e.agent.GetName(), "actionsCount", len(actions))
	}

	if len(actions) == 0 && finish == nil {
		return nil, nil, agents.ErrAgentNoReturn
	}
	if finish != nil {
		return nil, finish, nil
	}

	// Enable parallel execution when multiple actions are returned by a react_3
	// or react_4 planner and parallel execution is enabled in config. The write
	// pre-flight (below) must run for both — a native react_4 tool batch can
	// contain write actions just like a react_3 <actions> batch.
	_, isReAct3Planner := e.agentPlanner.(*NBReActPlanner3)
	isParallelCapablePlanner := plannerSupportsExecutionBatches(e.agentPlanner)
	if isParallelCapablePlanner {
		annotatePlannerIteration(actions, e.currentIteration+1)
	}
	isExecutionBatch := len(actions) > 1 && isParallelCapablePlanner
	batchID := ""
	parallelismLimit := config.Config.LLMServerAgentMaxParallel
	if parallelismLimit < 1 {
		parallelismLimit = 1
	}
	if isExecutionBatch {
		batchID = common.GenerateUUID()
	}
	if isExecutionBatch && !config.Config.PlannerParallelExecEnabled {
		annotateExecutionBatch(actions, batchID, executionModeSequentialDispatch, "parallel_execution_disabled", parallelismLimit)
		e.ctx.GetLogger().Info("plannerexecutor: parallel execution disabled, executing batch sequentially", "agent", e.agent.GetName(), "actionsCount", len(actions), "executionBatchId", batchID)
	}
	if isExecutionBatch && config.Config.PlannerParallelExecEnabled {
		// Pre-flight check: detect actions that might trigger followups (write approval
		// or config resolution). Only one followup can be active at a time, so if any
		// action in the batch could trigger one, fall back to sequential execution.
		//
		// Followup triggers (both only fire for NBToolTypeTool, not agent-type):
		//   1. Write approval: tool request classified as create/update/delete
		//   2. Config resolution: tool implements NBToolConfig with unresolved config
		//
		// Agent-type tools (NBToolTypeAgent) run their own sub-executor sequentially,
		// so followup collisions within a single agent can't happen. Safe to parallelize.
		needsSequential := false
		sequentialFallbackReason := ""
		for _, action := range actions {
			tool, ok := lookupToolForPlanner(nameToTool, e.agentRequest.AccountId, action.Tool)
			if !ok {
				continue
			}
			// Only NBToolTypeTool triggers followups at this executor level.
			// Agent-type tools handle followups inside their own sub-executor (ReAct loop).
			if tool.GetType() != toolcore.NBToolTypeTool {
				continue
			}
			// Check 1: Write approval. Tools without an authorization classifier
			// cannot pause at this executor level and remain parallel-eligible.
			// Tools that opt into classification fail closed when their static
			// classifier cannot decide and an LLM fallback would be required.
			if reason := parallelAuthorizationFallbackReason(e.ctx, tool, action.Tool, action.ToolInput); reason != "" {
				needsSequential = true
				sequentialFallbackReason = reason
				e.ctx.GetLogger().Info("plannerexecutor: pre-flight authorization requires sequential execution", "tool", action.Tool, "reason", reason)
				break
			}
			tool = configOwnerForAction(tool, e.agentRequest.AccountId, action.ToolInput)
			// Check 2: Config resolution — tool needs user to select from multiple configs.
			// If the tool implements NBToolConfig and config isn't already resolved,
			// it may trigger a config selection followup.
			// Only the action's actual tool can make this action wait for config.
			// Looking up an arbitrary configurable sibling from the agent causes
			// unrelated read-only batches (for example kubectl_execute alongside a
			// configured integration tool) to be downgraded even though doAction
			// executes them without any config followup.
			if _, configurable := tool.(toolcore.NBToolConfig); !configurable {
				continue
			}
			// A call on another account that names no integration may ask the
			// user to pick one of the target's (followupForTargetIntegration).
			if tools.IsTargetedIntegrationTool(e.ctx, tool) && tools.CallHasTarget(action.ToolInput, e.agentRequest.QueryConfig.DelegatedTarget, e.agentRequest.AccountId) {
				if tools.RequestedInstance(toolcore.NBToolCallRequest{Command: action.ToolInput}) == "" {
					needsSequential = true
					sequentialFallbackReason = "unresolved_target_integration"
					break
				}
				continue
			}
			if e.agentRequest.QueryConfig.ToolConfigs != nil && e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] != "" {
				continue
			}
			if strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
				if !shellTargetUnresolved(tool, action) {
					continue
				}
				needsSequential = true
				sequentialFallbackReason = "unresolved_shell_target"
				break
			}
			availableConfigs, err := toolcore.ListToolConfigs(e.ctx, e.agentRequest.AccountId, tool)
			if err != nil {
				needsSequential = true
				sequentialFallbackReason = "tool_config_lookup_failed"
				e.ctx.GetLogger().Warn("plannerexecutor: pre-flight could not inspect tool configs", "tool", action.Tool, "error", err)
				break
			}
			if configToolName, unresolved := unresolvedConfigForActionTool(tool, e.agentRequest.QueryConfig.ToolConfigs, len(availableConfigs)); unresolved {
				needsSequential = true
				sequentialFallbackReason = "unresolved_tool_config"
				e.ctx.GetLogger().Info("plannerexecutor: pre-flight detected unresolved tool config", "tool", action.Tool, "configTool", configToolName)
				break
			}
		}
		if needsSequential {
			annotateExecutionBatch(actions, batchID, executionModeSequentialDispatch, sequentialFallbackReason, parallelismLimit)
			e.ctx.GetLogger().Info("plannerexecutor: falling back to sequential execution — parallel batch may trigger followups", "agent", e.agent.GetName(), "actionsCount", len(actions))
			// First-turn fanout observability for React3. Diagnoses whether
			// the prompt change actually drove a wider turn-1 batch and
			// whether the executor downgraded it. Scoped to top-level agents
			// — sub-agent ReAct loops have their own iteration counter and
			// the metric isn't meaningful there.
			if isReAct3Planner && e.currentIteration == 0 && (e.agentRequest.ParentAgentId == "" || e.agentRequest.ParentAgentId == e.agentRequest.AgentId) {
				e.ctx.GetLogger().Info("plannerexecutor: react3 first-turn batch fell back to sequential",
					"agent", e.agent.GetName(),
					"batch_size", len(actions),
					"fell_back_to_sequential", true,
				)
			}
		} else {
			annotateExecutionBatch(actions, batchID, executionModeParallelDispatch, "", parallelismLimit)
			e.ctx.GetLogger().Info("plannerexecutor: executing actions in parallel", "agent", e.agent.GetName(), "actionsCount", len(actions), "executionBatchId", batchID, "parallelismLimit", parallelismLimit)
			if isReAct3Planner && e.currentIteration == 0 && (e.agentRequest.ParentAgentId == "" || e.agentRequest.ParentAgentId == e.agentRequest.AgentId) {
				e.ctx.GetLogger().Info("plannerexecutor: react3 first-turn batch parallel",
					"agent", e.agent.GetName(),
					"batch_size", len(actions),
					"fell_back_to_sequential", false,
				)
			}
			return e.doIterationParallel(ctx, previousIterationSteps, nameToTool, actions)
		}
	}
	e.ctx.GetLogger().Info("plannerexecutor: executing actions sequentially", "agent", e.agent.GetName(), "actionsCount", len(actions))
	return e.doIterationSequential(previousIterationSteps, nameToTool, actions)
}

func (e *plannerExecutor) doIterationSequential(
	previousIterationSteps []NBAgentPlannerToolActionStep,
	nameToTool map[string]toolcore.NBTool,
	actions []NBAgentPlannerToolAction,
) ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
	// Guard clause for empty actions
	if len(actions) == 0 {
		return nil, nil, agents.ErrAgentNoReturn
	}

	newStepsThisIteration := []NBAgentPlannerToolActionStep{}

	// Build success-only context for summary tools.
	// Summary tools parse the first "Answer:" they find, so including failed step
	// observations (e.g. "Tool not found - ...") causes them to unmarshal garbage.
	var successContextBuilder strings.Builder
	for _, s := range previousIterationSteps {
		if s.Status == ToolStatusSuccess || s.Status == ToolStatusEmptyResult {
			successContextBuilder.WriteString(strPlanId)
			successContextBuilder.WriteString(s.Action.ToolID)
			successContextBuilder.WriteString(strToolName)
			successContextBuilder.WriteString(s.Action.Tool)
			successContextBuilder.WriteString(strQuestion)
			successContextBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
			successContextBuilder.WriteString(strAnswer)
			successContextBuilder.WriteString(sanitizeToolOutput(s.Observation))
			successContextBuilder.WriteString("\n")
		}
	}
	successContext := successContextBuilder.String()

	for idx, action := range actions {
		// Gather all available steps for condition evaluation
		allAvailableStepsForCondition := append([]NBAgentPlannerToolActionStep{}, previousIterationSteps...)
		allAvailableStepsForCondition = append(allAvailableStepsForCondition, newStepsThisIteration...)

		e.ctx.GetLogger().Info("plannerexecutor: checking skip logic", "actionToolID", action.ToolID, "historyCount", len(allAvailableStepsForCondition))

		// CRITICAL: Check if this action already has a result in history (from a previous iteration or resumption)
		var alreadyCompletedStep *NBAgentPlannerToolActionStep
		for i := range allAvailableStepsForCondition {
			s := allAvailableStepsForCondition[i]
			e.ctx.GetLogger().Info("plannerexecutor: comparing with history", "historyToolID", s.Action.ToolID, "historyStatus", s.Status)
			if s.Action.ToolID == action.ToolID && s.Status == ToolStatusSuccess {
				alreadyCompletedStep = &s
				break
			}
		}

		if alreadyCompletedStep != nil {
			newStepsThisIteration = append(newStepsThisIteration, *alreadyCompletedStep)
			continue
		}

		shouldExecute, errEval := e.evaluateConditions(action, allAvailableStepsForCondition)
		if errEval != nil {
			newStepsThisIteration = append(newStepsThisIteration, e.recordFailedActionStep(action, "condition evaluation failed", errEval))
			continue
		}
		if !shouldExecute {
			e.ctx.GetLogger().Info("plannerexecutor: action skipped due to conditions not met", "toolId", action.ToolID, "tool", action.Tool)
			skippedStep := NBAgentPlannerToolActionStep{
				Action:      action,
				Observation: fmt.Sprintf("Action skipped due to unmet condition. Expression: '%s', LLM Prompt: '%s'", action.Condition.Expression, action.Condition.Prompt),
				Status:      ToolStatusFailure,
			}
			newStepsThisIteration = append(newStepsThisIteration, skippedStep)

			_, err := GetConversationDao().SaveCompletedConversationAgentCall(uuid.Nil, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AccountId, e.agentRequest.UserId, action.Tool, e.agentRequest.ParentAgentId, action.ToolInput, skippedStep.Action.Log, skippedStep.Observation, e.agentRequest.QueryContext, e.agentRequest.QueryConfig, AgentExecutionStatusSkipped, "skipped due to unmet condition")
			if err != nil {
				e.ctx.GetLogger().Error(logErrSaveAgentCall, "error", err.Error())
			}
			continue
		}

		// Build query context for this action
		var queryContextBuilder strings.Builder

		// Include previousIterationSteps only if its summary tool && deps are 0
		// this edge scenario, should not happen often
		// but in case user configures summary tool as first tool in the plan
		// we want to include previous context
		if action.Tool == e.summaryToolName && len(action.Dependency) == 0 {
			queryContextBuilder.WriteString(successContext)
			queryContextBuilder.WriteString("\n\n")
		}
		for _, d := range action.Dependency {
			foundContext := false
			for _, s := range newStepsThisIteration {
				if s.Action.ToolID == d {
					queryContextBuilder.WriteString(strPlanId)
					queryContextBuilder.WriteString(s.Action.ToolID)
					queryContextBuilder.WriteString(strToolName)
					queryContextBuilder.WriteString(s.Action.Tool)
					queryContextBuilder.WriteString(strQuestion)
					queryContextBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
					queryContextBuilder.WriteString(strAnswer)
					queryContextBuilder.WriteString(sanitizeToolOutput(s.Observation))
					queryContextBuilder.WriteString("\n")
					foundContext = true
					break
				}
			}
			if foundContext {
				continue
			}
			for _, s := range previousIterationSteps {
				if s.Action.ToolID == d {
					queryContextBuilder.WriteString(strPlanId)
					queryContextBuilder.WriteString(s.Action.ToolID)
					queryContextBuilder.WriteString(strToolName)
					queryContextBuilder.WriteString(s.Action.Tool)
					queryContextBuilder.WriteString(strQuestion)
					queryContextBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
					queryContextBuilder.WriteString(strAnswer)
					queryContextBuilder.WriteString(sanitizeToolOutput(s.Observation))
					queryContextBuilder.WriteString("\n")
					break
				}
			}
		}
		queryContext := queryContextBuilder.String()
		stepResponse, finishAct, errAct := e.doAction(nameToTool, action, queryContext)
		if finishAct != nil {
			if finishAct.Status == ConversationStatusWaiting || finishAct.Status == ConversationStatusWaitingForClientTool {
				// Resume re-runs currentAction, so keep only this action and the
				// ones after it. Earlier ones already ran and are in steps;
				// replaying one would repeat its tool_use id in the next prompt
				// (Anthropic rejects that) and duplicate its result.
				e.currentAction = actions[idx:]
			}
			if errAct == nil && stepResponse.Action.ToolID != "" {
				newStepsThisIteration = append(newStepsThisIteration, stepResponse)
			}
			return newStepsThisIteration, finishAct, nil
		}
		if errAct != nil {
			// Do not abort the iteration: record the failure as an observation
			// so the planner can reflect ([TOOL-FAILED]) instead of the raw
			// error surfacing as the final chat response.
			failed := e.recordFailedActionStep(action, "action execution failed", errAct)
			newStepsThisIteration = append(newStepsThisIteration, failed)
			e.batchSteps = append(e.batchSteps, failed)
			continue
		}
		newStepsThisIteration = append(newStepsThisIteration, stepResponse)
		e.batchSteps = append(e.batchSteps, stepResponse)

		if stepResponse.IsTerminal {
			e.ctx.GetLogger().Info("plannerexecutor: detected terminal response, returning early", "tool", action.Tool)
			return newStepsThisIteration, &NBAgentPlannerFinishAction{
				Data:        stepResponse.Observation,
				Status:      ConversationStatusCompleted,
				Invocations: e.GetToolInvocations(),
			}, nil
		}
	}

	return newStepsThisIteration, nil, nil
}

// Note: previously this file had a safeResultSend helper that wrapped the
// channel send in defer/recover() because cleanup() could close the channel
// while workers were still alive. That race has been eliminated — cleanup()
// now signals workers via a derived cancel and only closes resultsChan after
// producerWg.Wait() (see doIterationParallel), so plain `resultsChan <- n`
// from any worker is panic-safe.

// goParallelAction runs one parallel action in its own goroutine. Parallel actions don't go through a shared worker
// pool: a sub-agent action (an agent-type tool or delegate_agent) waits on its own parallel actions, so a bounded pool
// shared by parents and children deadlocks once waiting parents hold every worker (#43347). Each plan still runs at
// most LLMServerAgentMaxParallel actions at once. task recovers its own panics; the recover here is a last resort.
func goParallelAction(logger *slog.Logger, task func()) {
	common.PlannerActionsInFlight.Add(1)
	go func() {
		defer common.PlannerActionsInFlight.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				logger.Error("plannerexecutor: parallel action goroutine panicked", "panic", r, "stack", string(debug.Stack()))
			}
		}()
		task()
	}()
}

func (e *plannerExecutor) doIterationParallel(
	ctx context.Context,
	previousIterationSteps []NBAgentPlannerToolActionStep,
	nameToTool map[string]toolcore.NBTool,
	actions []NBAgentPlannerToolAction,
) (steps []NBAgentPlannerToolActionStep, finishAct *NBAgentPlannerFinishAction, err error) {
	// Guard clause for empty actions
	if len(actions) == 0 {
		return nil, nil, agents.ErrAgentNoReturn
	}

	// Build action graph
	nodes := make(map[string]*ActionNode)
	for _, action := range actions {
		node := &ActionNode{
			Action:       action,
			Dependencies: make(map[string]struct{}),
			Status:       "pending",
		}
		nodes[action.ToolID] = node
	}
	// Second pass: add dependencies ONLY if they are in the current batch
	for _, node := range nodes {
		for _, dep := range node.Action.Dependency {
			if _, exists := nodes[dep]; exists && dep != node.Action.ToolID {
				node.Dependencies[dep] = struct{}{}
			}
		}
	}

	var mu sync.Mutex
	newStepsThisIteration := []NBAgentPlannerToolActionStep{}
	// Clamp to a minimum of 1: a misconfigured value ≤ 0 would otherwise panic
	// (negative → makechan out of range) or deadlock the acquire below (0 →
	// unbuffered channel, no permit ever granted).
	maxParallel := config.Config.LLMServerAgentMaxParallel
	if maxParallel < 1 {
		maxParallel = 1
	}
	// A local per call, not a field: an action still running from an earlier call that returned early must release
	// its permit into that call's channel. Released into this call's channel instead, it took one of this call's
	// permits, and one of this call's actions then blocked forever releasing its own.
	semaphore := make(chan struct{}, maxParallel)
	resultsChan := make(chan *ActionNode, len(nodes))
	var followupFinish *NBAgentPlannerFinishAction     // retained for terminal/client-tool single followup
	var waitingFollowups []*NBAgentPlannerFinishAction // collects ALL waiting followups from parallel goroutines (#28141)
	var waitingActions []NBAgentPlannerToolAction      // actions paused for followup, preserved for resume
	completedSteps := make(map[string]NBAgentPlannerToolActionStep)

	// producerWg tracks every in-flight worker goroutine so cleanup() can wait
	// for them before closing resultsChan. Without this, close-from-receiver
	// races sends from late workers (the previous code papered over this with
	// defer/recover() on every send).
	//
	// workCtx is a child of ctx that cleanup() cancels to signal in-flight
	// workers to exit their entry-point ctx.Err() check early on failure or
	// terminal-response paths. The defer ensures it is always released.
	var producerWg sync.WaitGroup
	workCtx, workCancel := context.WithCancel(ctx)
	defer workCancel()

	// preResolveToolConfigs checks all ready-to-dispatch nodes and resolves tool configs
	// BEFORE any goroutines are spawned. This prevents duplicate followup messages when
	// multiple parallel tool calls need the same tool config (#28127).
	preResolveToolConfigs := func() *NBAgentPlannerFinishAction {
		// Snapshot the dispatchable set under mu. This runs while earlier workers are
		// still in flight, and those workers write node.Status under mu — reading it
		// unlocked is a data race. The snapshot is taken rather than holding the lock
		// across the loop because the config resolution below can block on IO, and
		// holding mu through that would stall every in-flight worker.
		mu.Lock()
		dispatchable := make([]*ActionNode, 0, len(nodes))
		for _, node := range nodes {
			if len(node.Dependencies) == 0 && node.Status == "pending" {
				dispatchable = append(dispatchable, node)
			}
		}
		mu.Unlock()

		checkedTools := map[string]bool{}
		for _, node := range dispatchable {
			toolName := node.Action.Tool

			// Fix (#28141): nameToTool keys are UPPERCASE (set in getNameToTool,
			// executor.go:918). Previously this lookup used the raw toolName and
			// always missed — the dedup loop became a silent no-op, allowing
			// parallel goroutines to race into GenerateFollowup and create
			// duplicate followup messages for the same tool.
			//
			// Also lookup dynamic/custom tools via lookupToolForPlanner when not
			// in static nameToTool (e.g. tools discovered at runtime via search_tools).
			tool, exists := lookupToolForPlanner(nameToTool, e.agentRequest.AccountId, toolName)
			if !exists {
				continue
			}
			tool = configOwnerForAction(tool, e.agentRequest.AccountId, node.Action.ToolInput)
			if checkedTools[tool.Name()] {
				continue
			}
			checkedTools[tool.Name()] = true
			if tool.GetType() != toolcore.NBToolTypeTool {
				continue
			}
			if _, hasConfig := tool.(toolcore.NBToolConfig); !hasConfig {
				continue
			}
			_, finish, err := e.followupForMultipleToolConfigs(tool, node.Action)
			if err != nil {
				e.ctx.GetLogger().Warn("plannerexecutor: pre-resolve tool config failed", "tool", toolName, "error", err)
				continue
			}
			if finish != nil {
				e.ctx.GetLogger().Info("plannerexecutor: tool config followup needed (pre-resolved)", "tool", toolName)
				// Collect ALL pending actions using this tool name so they're
				// preserved for resume after the user selects a config (#28141).
				// Without this, only the triggering node is saved in currentAction
				// and siblings are re-planned by the LLM on resume, wasting tokens.
				var sameToolActions []NBAgentPlannerToolAction
				mu.Lock()
				for _, n2 := range nodes {
					if n2.Status == "pending" && strings.EqualFold(n2.Action.Tool, toolName) {
						sameToolActions = append(sameToolActions, n2.Action)
					}
				}
				mu.Unlock()
				if len(sameToolActions) == 0 {
					sameToolActions = []NBAgentPlannerToolAction{node.Action}
				}
				e.currentAction = sameToolActions
				return finish
			}
		}
		return nil
	}

	// Helper to submit ready nodes
	submitReadyNodes := func() {
		// In-flight workers write node.Status under mu, so read it the same way. The
		// dispatchable set is resolved in one locked pass rather than locking per node:
		// those workers are contending for mu to publish their own results, so N
		// acquisitions here would interleave with theirs for no benefit. Nothing else
		// moves a node out of "pending" — workers only transition nodes they already
		// own — so this snapshot cannot go stale in a way that matters.
		mu.Lock()
		readyIDs := make(map[string]bool, len(nodes))
		for id, node := range nodes {
			if len(node.Dependencies) == 0 && node.Status == "pending" {
				readyIDs[id] = true
			}
		}
		mu.Unlock()

		for id, node := range nodes {
			if readyIDs[id] {
				if err := workCtx.Err(); err != nil {
					return
				}
				// Acquire permit, but respect context cancellation so a
				// parent cancel (e.g. "terminate conversation") is not
				// delayed by a saturated semaphore.
				select {
				case semaphore <- struct{}{}:
				case <-workCtx.Done():
					return
				}
				// select chooses pseudo-randomly when both cases are ready, so the
				// acquire can win against an already-cancelled context. Re-check and
				// hand the permit back rather than dispatching a worker that would
				// immediately skip itself.
				if workCtx.Err() != nil {
					<-semaphore
					return
				}
				// The lock is deliberately not held across the acquire above:
				// blocking on a permit while holding mu would deadlock, because the
				// workers holding those permits need mu to finish and release them.
				mu.Lock()
				node.Status = "ready"
				mu.Unlock()
				n := node
				e.ctx.GetLogger().Info("plannerexecutor: submitting tool for parallel execution", "tool", n.Action.Tool, "toolId", n.Action.ToolID)
				// Add to producerWg BEFORE starting the goroutine so cleanup() never sees a
				// moment where a goroutine is in flight but not yet counted.
				producerWg.Add(1)
				goParallelAction(e.ctx.GetLogger(), func() {
					defer producerWg.Done()
					defer func() { <-semaphore }() // release the permit when done
					// Registered last so it runs first on a panic: it reports the action
					// as failed before the permit and producerWg are released, because
					// cleanup() closes resultsChan once producerWg reaches zero.
					defer func() {
						if r := recover(); r != nil {
							e.ctx.GetLogger().Error("plannerexecutor: parallel action panicked", "tool", n.Action.Tool, "toolId", n.Action.ToolID, "panic", r, "stack", string(debug.Stack()))
							// mu is free here: the one section of this action that does real work
							// under mu unlocks it with defer, and the others only assign fields.
							mu.Lock()
							n.Result = NBAgentPlannerToolActionStep{
								Action:      n.Action,
								Observation: fmt.Sprintf("Action failed with an internal error: %v", r),
								Status:      ToolStatusFailure,
							}
							n.Status = "failed"
							mu.Unlock()
							resultsChan <- n
						}
					}()
					// Check for cancellation via workCtx so cleanup() can short-circuit
					// in-flight workers on early-exit paths (failure / terminal / followup).
					// workCtx derives from ctx, so parent cancellation also fires here.
					if workCtx.Err() != nil {
						mu.Lock()
						n.Status = "skipped"
						skippedStep := NBAgentPlannerToolActionStep{
							Action:      n.Action,
							Observation: "Action skipped due to context cancellation.",
							Status:      ToolStatusFailure,
						}
						n.Result = skippedStep
						mu.Unlock()
						resultsChan <- n
						return
					}
					// Build context from dependencies and gather available steps for condition evaluation
					var ctxBuilder strings.Builder
					allAvailableStepsForCondition := make([]NBAgentPlannerToolActionStep, 0, len(previousIterationSteps)+len(n.Action.Dependency))
					// Built in a closure that unlocks mu on the way out, so a panic here still leaves mu free
					// for the recover above to report the action.
					var previousContext string
					alreadyDone := func() bool {
						mu.Lock()
						defer mu.Unlock()
						// Include previousIterationSteps only if its summary tool && deps are 0
						// this edge scenario, should not happen often
						// but in case user configures summary tool as first tool in the plan
						// we want to include previous context
						if n.Action.Tool == e.summaryToolName && len(n.Action.Dependency) == 0 {
							for _, s := range previousIterationSteps {
								if s.Status == ToolStatusSuccess || s.Status == ToolStatusEmptyResult {
									ctxBuilder.WriteString(strPlanId)
									ctxBuilder.WriteString(s.Action.ToolID)
									ctxBuilder.WriteString(strToolName)
									ctxBuilder.WriteString(s.Action.Tool)
									ctxBuilder.WriteString(strQuestion)
									ctxBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
									ctxBuilder.WriteString(strAnswer)
									ctxBuilder.WriteString(sanitizeToolOutput(s.Observation))
									ctxBuilder.WriteByte('\n')
								}
							}
						}
						allAvailableStepsForCondition = append(allAvailableStepsForCondition, previousIterationSteps...)
						// Include completedSteps from current iteration, including failed/skipped actions
						for _, dep := range n.Action.Dependency {
							if step, ok := completedSteps[dep]; ok {
								statusMarker := ""
								if nodes[dep].Status == "failed" {
									statusMarker = "[FAILED] "
								}
								if nodes[dep].Status == "skipped" {
									statusMarker = "[SKIPPED] "
								}
								ctxBuilder.WriteString(strPlanId)
								ctxBuilder.WriteString(step.Action.ToolID)
								ctxBuilder.WriteString(strToolName)
								ctxBuilder.WriteString(step.Action.Tool)
								ctxBuilder.WriteString(strQuestion)
								ctxBuilder.WriteString(sanitizeToolOutput(step.Action.ToolInput))
								ctxBuilder.WriteString(strAnswer)
								ctxBuilder.WriteString(statusMarker)
								ctxBuilder.WriteString(sanitizeToolOutput(step.Observation))
								ctxBuilder.WriteByte('\n')
								// Always include, even if failed/skipped
								allAvailableStepsForCondition = append(allAvailableStepsForCondition, step)
							} else {
								// If not in current batch, check previous iterations
								for _, s := range previousIterationSteps {
									if s.Action.ToolID == dep {
										ctxBuilder.WriteString(strPlanId)
										ctxBuilder.WriteString(s.Action.ToolID)
										ctxBuilder.WriteString(strToolName)
										ctxBuilder.WriteString(s.Action.Tool)
										ctxBuilder.WriteString(strQuestion)
										ctxBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
										ctxBuilder.WriteString(strAnswer)
										ctxBuilder.WriteString(sanitizeToolOutput(s.Observation))
										ctxBuilder.WriteByte('\n')
										break
									}
								}
							}
						}
						previousContext = ctxBuilder.String()

						// CRITICAL: Check if this action already has a result in history
						var alreadyCompletedStep *NBAgentPlannerToolActionStep
						for i := range allAvailableStepsForCondition {
							s := allAvailableStepsForCondition[i]
							if s.Action.ToolID == n.Action.ToolID && s.Status == ToolStatusSuccess {
								alreadyCompletedStep = &s
								break
							}
						}
						if alreadyCompletedStep != nil {
							e.ctx.GetLogger().Info("plannerexecutor: skipping parallel tool as already completed", "toolId", n.Action.ToolID)
							n.Result = *alreadyCompletedStep
							n.Status = "completed"
							completedSteps[n.Action.ToolID] = n.Result
							return true
						}

						return false
					}()
					if alreadyDone {
						resultsChan <- n
						return
					}
					shouldExecute, evalErr := e.evaluateConditions(n.Action, allAvailableStepsForCondition)
					if evalErr != nil {
						failedStep := e.recordFailedActionStep(n.Action, "condition evaluation failed", evalErr)
						mu.Lock()
						n.Result = failedStep
						n.Status = "failed"
						mu.Unlock()
						resultsChan <- n
						return
					}
					if !shouldExecute {
						skippedStep := NBAgentPlannerToolActionStep{
							Action:      n.Action,
							Observation: fmt.Sprintf("Action skipped due to unmet condition. Expression: '%s', LLM Prompt: '%s'", n.Action.Condition.Expression, n.Action.Condition.Prompt),
							Status:      ToolStatusFailure,
						}
						mu.Lock()
						n.Result = skippedStep
						n.Status = "completed"
						mu.Unlock()
						resultsChan <- n
						return
					}
					step, finish, actErr := e.doAction(nameToTool, n.Action, previousContext)
					if actErr != nil {
						failedStep := e.recordFailedActionStep(n.Action, "action execution failed", actErr)
						mu.Lock()
						n.Result = failedStep
						n.Status = "failed"
						mu.Unlock()
						resultsChan <- n
						return
					}
					if finish != nil {
						if finish.Status == ConversationStatusWaiting || finish.Status == ConversationStatusWaitingForClientTool {
							// Collect ALL waiting followups from parallel sub-agents
							// instead of overwriting. Previously last-goroutine-wins
							// caused sibling followups to be lost from executor state,
							// breaking resume when multiple sub-agents need inputs (#28141).
							mu.Lock()
							waitingFollowups = append(waitingFollowups, finish)
							waitingActions = append(waitingActions, n.Action)
							mu.Unlock()
						} else if finish.Status != "" {
							// Terminal/completed/failed — single followupFinish for backward compat
							mu.Lock()
							followupFinish = finish
							mu.Unlock()
						}
						mu.Lock()
						n.Result = step
						n.Status = "completed"
						completedSteps[n.Action.ToolID] = step
						mu.Unlock()
						resultsChan <- n
						return
					}
					mu.Lock()
					n.Result = step
					n.Status = "completed"
					completedSteps[n.Action.ToolID] = step
					mu.Unlock()
					resultsChan <- n
				})
			}
		}
	}

	// Pre-resolve tool configs before dispatching any parallel goroutines.
	if finish := preResolveToolConfigs(); finish != nil {
		return nil, finish, nil
	}

	submitReadyNodes()

	completed := 0
	total := len(nodes)
	var cleanupOnce sync.Once
	// cleanup signals in-flight workers to stop early via workCancel(), then
	// waits for all producers to finish in a background goroutine before
	// closing resultsChan. The goroutine pattern allows the receiver loop to
	// return immediately on early-exit paths (failure / terminal / followup)
	// without blocking on slow LLM/relay calls. resultsChan is buffered to
	// len(nodes), so late workers can still send without blocking.
	cleanup := func() {
		cleanupOnce.Do(func() {
			workCancel()
			go func() {
				// Defensive recover: producerWg.Wait() cannot panic and close()
				// is gated by cleanupOnce so double-close is impossible. The
				// recover is here purely to satisfy the repo convention that
				// every background goroutine logs and survives a panic rather
				// than tearing down the process.
				defer func() {
					if r := recover(); r != nil {
						e.ctx.GetLogger().Error("plannerexecutor: cleanup goroutine panicked", "panic", r)
					}
				}()
				producerWg.Wait()
				close(resultsChan)
			}()
		})
	}

	for completed < total {
		select {
		case <-ctx.Done():
			// Context cancelled, mark all remaining as skipped and exit
			mu.Lock()
			for _, node := range nodes {
				if node.Status == "pending" || node.Status == "ready" {
					node.Status = "skipped"
					skippedStep := NBAgentPlannerToolActionStep{
						Action:      node.Action,
						Observation: "Action skipped due to context cancellation.",
						Status:      ToolStatusFailure,
					}
					node.Result = skippedStep
					completedSteps[node.Action.ToolID] = skippedStep
					newStepsThisIteration = append(newStepsThisIteration, skippedStep)
					completed++
				}
			}
			mu.Unlock()
			cleanup()
			return newStepsThisIteration, nil, ctx.Err()
		case n := <-resultsChan:
			completed++
			e.ctx.GetLogger().Info("plannerexecutor: parallel tool result received", "tool", n.Action.Tool, "toolId", n.Action.ToolID, "status", n.Status)
			// A "failed" node (auth rejection, condition-evaluation error,
			// input parsing, panic) carries a ToolStatusFailure step in
			// n.Result and flows through the normal handling below. It must
			// NOT abort the iteration: doing so discarded sibling results,
			// surfaced a bare "action <id> failed" error verbatim as the chat
			// response, and bypassed the ReAct [TOOL-FAILED] reflection path.
			// Call()'s consecutive-failed-iterations guard still bounds retries.
			newStepsThisIteration = append(newStepsThisIteration, n.Result)

			// A terminal response is an explicit parent-finalization contract (the
			// agent-as-tool wrappers suppress ordinary child completion). Preserve
			// the short-circuit for specialized tools such as automation_builder.
			if n.Result.IsTerminal {
				e.ctx.GetLogger().Info("plannerexecutor: detected terminal response in parallel execution, returning early", "tool", n.Action.Tool)
				mu.Lock()
				followupFinish = &NBAgentPlannerFinishAction{
					Data:        n.Result.Observation,
					Status:      ConversationStatusCompleted,
					Invocations: e.GetToolInvocations(),
				}
				mu.Unlock()
				cleanup()
				return newStepsThisIteration, followupFinish, nil
			}

			mu.Lock()
			completedSteps[n.Action.ToolID] = n.Result
			mu.Unlock()
			// Mark dependencies as resolved and resubmit ready nodes
			for _, depNode := range nodes {
				if _, exists := depNode.Dependencies[n.Action.ToolID]; exists {
					delete(depNode.Dependencies, n.Action.ToolID)
					e.ctx.GetLogger().Debug("plannerexecutor: cleared dependency", "targetToolId", depNode.Action.ToolID, "clearedDepId", n.Action.ToolID)
				}
			}
			// Pre-resolve tool configs for the next wave before dispatching
			if finish := preResolveToolConfigs(); finish != nil {
				cleanup()
				return newStepsThisIteration, finish, nil
			}
			submitReadyNodes()

			// If any goroutine returned WAITING, don't wait for siblings — no
			// progress is possible until the user responds. Siblings that are
			// still running will either complete (their results are preserved)
			// or also return WAITING (captured in waitingFollowups).
			// We let the outer loop finish to drain resultsChan; the post-loop
			// handler at the bottom of the function returns the collected set.
			mu.Lock()
			if followupFinish != nil && followupFinish.Status == ConversationStatusWaiting {
				// Legacy non-parallel callers may still set this directly.
				mu.Unlock()
				cleanup()
				return newStepsThisIteration, followupFinish, nil
			}
			mu.Unlock()

			// Deadlock detection: if no nodes are ready or running, but not all completed
			pendingCount := 0
			skippedNodes := make([]*ActionNode, 0, len(nodes))
			mu.Lock()
			for _, node := range nodes {
				if node.Status == "pending" && len(node.Dependencies) > 0 {
					pendingCount++
					skippedNodes = append(skippedNodes, node)
				}
			}
			if pendingCount > 0 {
				readyOrRunning := false
				for _, node := range nodes {
					if node.Status == "ready" || node.Status == "running" {
						readyOrRunning = true
						break
					}
				}
				if !readyOrRunning {
					// Instead of returning error, mark all as skipped and complete
					for _, node := range skippedNodes {
						skippedStep := NBAgentPlannerToolActionStep{
							Action:      node.Action,
							Observation: "Action skipped due to unsatisfiable dependencies.",
							Status:      ToolStatusFailure,
						}
						node.Result = skippedStep
						node.Status = "skipped"
						completedSteps[node.Action.ToolID] = skippedStep
						newStepsThisIteration = append(newStepsThisIteration, skippedStep)
						completed++
					}
					mu.Unlock()
					cleanup()
					break
				}
			}
			mu.Unlock()
		}
	}

	cleanup()

	// Multi-followup support (#28141): if any parallel sub-agents returned WAITING,
	// persist ALL their actions into e.currentAction so resume can re-enter each
	// one. Return the first followup as the API response; the rest are already
	// written to the DB as followup messages by GenerateFollowup inside each
	// goroutine, so the UI can display them.
	//
	// Client-tool aggregation: when multiple parallel actions are ClientToolWrappers
	// they all return Status=WAITING_FOR_CLIENT_TOOL with single-tool AdditionalDetails.
	// Without aggregation, only `waitingFollowups[0]`'s tool would surface to the
	// caller — the rest would be silently dropped, even though they were dispatched
	// and recorded as DB rows. Walk all `WaitingForClient` nodes and combine them
	// into AdditionalDetails["client_tools"] so the consumer at executor_planner.go
	// (the AgentStepResponse builder) hands the full set to chat_get.
	mu.Lock()
	if len(waitingFollowups) > 0 {
		e.currentAction = append([]NBAgentPlannerToolAction(nil), waitingActions...)
		e.ctx.GetLogger().Info("plannerexecutor: parallel iteration has waiting followups",
			"waiting", len(waitingFollowups),
			"completed", len(completedSteps),
			"agent", e.agent.GetName())
		first := waitingFollowups[0]
		var allClientTools []any
		for _, node := range nodes {
			if node.Result.Action.ToolID != "" && node.Result.Status == ToolStatusWaitingForClient {
				allClientTools = append(allClientTools, map[string]any{
					"tool_name":  node.Result.Action.Tool,
					"tool_input": node.Result.Action.ToolInput,
					"tool_id":    node.Result.Action.ToolID,
				})
			}
		}
		if len(allClientTools) > 1 {
			if first.AdditionalDetails == nil {
				first.AdditionalDetails = map[string]any{}
			}
			first.AdditionalDetails["client_tools"] = allClientTools
		}
		mu.Unlock()
		return newStepsThisIteration, first, nil
	}
	mu.Unlock()

	return newStepsThisIteration, nil, nil
}

// toolStatusToExitCode maps tool status to the footer integer: 1 failure, else 0
// (an empty-but-successful result is a success → 0).
func toolStatusToExitCode(status ToolStatus) int {
	switch status {
	case ToolStatusFailure:
		return 1
	default:
		return 0
	}
}

// isNoMatchEnvelope returns true when the tool emitted the canonical
// empty-result envelope shape: a JSON object that contains the
// `"no_matches":true` key/value, allowing tolerant whitespace between
// the key, colon, and value. The classifier needs this because tools
// that return an explicit `no_matches:true` JSON envelope (today:
// shell_execute / kubectl_execute / helm_execute via
// successResponseNoMatches; potentially others later) carry the
// semantic in their Data — but Data is non-empty, so without this
// recognition the classifier defaults to ToolStatusSuccess instead of
// ToolStatusEmptyResult, losing the empty-result signal the footer exposes.
//
// Substring-match deliberately — anchoring to start-of-string would
// miss envelopes that put `"stdout":""` first (Go's encoding/json
// orders map keys alphabetically, so `no_matches` lands before
// `stdout`; but any future tool that uses a different key order or
// nests the envelope inside an outer struct should still hit). False
// positives require a tool to genuinely contain the literal
// `"no_matches":true` in its output — vanishingly rare for normal
// command output and conservative on purpose.
func isNoMatchEnvelope(data string) bool {
	if data == "" {
		return false
	}
	// Tolerate one optional whitespace char between the `"` and `:`
	// (encoders that pretty-print or hand-built shapes).
	return strings.Contains(data, `"no_matches":true`) ||
		strings.Contains(data, `"no_matches": true`)
}

// stepIsStuck reports whether the executor's consecutive no-progress counter
// for this step has crossed the brake threshold — the model has driven this
// tool through enough failure / trivial / byte-identical outcomes in a row
// this turn that it's fishing, not progressing. Command-agnostic: keys on the
// unified NoProgressRepeatCount the executor already maintains, not on command
// sameness (the model re-formulates the query rather than repeating it).
func stepIsStuck(step *NBAgentPlannerToolActionStep, threshold int) bool {
	return step.NoProgressRepeatCount >= threshold
}

// formatToolMetadataFooter renders the trailing
// "[exitStatus: N | executionDuration: Xms]" marker the planner sees
// appended to every tool observation. Built from Metadata at prompt-render
// time (in the scratchpad seams), not stored — so the persisted observation
// column the UI reads remains byte-for-byte what the tool produced.
// Nil metadata returns "" so steps without telemetry (legacy rows, terminal
// payloads, waiting prompts) render unchanged.
// When Metadata.Truncated is set (truncateToolResponse cut the output before
// persistence), the footer says so and gives the pre-truncation byte length —
// previously this was computed and stored but never surfaced, so the planner
// had no way to know it was reasoning from a partial tool response.
func formatToolMetadataFooter(metadata *toolcore.NBToolResponseMetadata) string {
	if metadata == nil {
		return ""
	}
	ms := metadata.ExecutionDurationMs
	if ms < 0 {
		ms = 0
	}
	footer := fmt.Sprintf("\n[exitStatus: %d | executionDuration: %dms", metadata.ExitStatus, ms)
	if note := truncationNote(metadata); note != "" {
		footer += " | " + note
	}
	return footer + "]"
}

// truncationNote is the planner-visible marker for an output cut by
// truncateToolResponse; "" when the output was not truncated.
func truncationNote(metadata *toolcore.NBToolResponseMetadata) string {
	if metadata == nil || !metadata.Truncated {
		return ""
	}
	if strings.HasPrefix(metadata.SavedOutputNote, "[workspace file ") {
		// The full output was saved: point at the file named before the
		// observation instead of telling the model to re-query.
		return fmt.Sprintf("truncated: output cut from %d bytes, full output in the workspace file named above", metadata.OriginalLen)
	}
	return fmt.Sprintf("truncated: output cut from %d bytes, narrow the query for full detail", metadata.OriginalLen)
}

// renderObservationWithMetadata is the single entry point the prompt-assembly
// seams (ConstructScratchPad, planner_react_3.resolveToolResponse) use to
// materialize the planner-visible observation text. Centralizing it keeps the
// sites from drifting on footer format.
func renderObservationWithMetadata(observation string, metadata *toolcore.NBToolResponseMetadata) string {
	return withSavedOutputNote(observation, metadata) + formatToolMetadataFooter(metadata)
}

// truncateToolResponse caps a tool's observation at a configured byte budget
// before it enters the cache, DB, or scratchpad. Success outputs use
// LlmServerMaxToolOutputLen; failure outputs use the smaller
// LlmServerMaxToolErrorOutputLen (stack traces are repetitive — less data
// captures the useful bits). Empty/sentinel payloads are never touched.
// A limit of 0 disables truncation entirely (opt-out). Returns the (possibly
// untouched) data alongside the original byte length so the caller can stamp
// Metadata.Truncated / Metadata.OriginalLen without re-measuring.
func truncateToolResponse(ctx *security.RequestContext, data string, status ToolStatus, toolName string) (string, int) {
	originalLen := len(data)
	if data == "" || data == plannerToolNoData || data == "[]" {
		return data, originalLen
	}

	var maxLen int
	if status == ToolStatusFailure {
		maxLen = config.Config.LlmServerMaxToolErrorOutputLen
	} else {
		maxLen = config.Config.LlmServerMaxToolOutputLen
	}

	if maxLen <= 0 || len(data) <= maxLen {
		return data, originalLen
	}

	truncated := llmruntime.SmartTruncateToolOutput(data, maxLen)
	if ctx != nil {
		ctx.GetLogger().Info("plannerexecutor: tool output truncated at source",
			"tool", toolName,
			"status", string(status),
			"original_len", originalLen,
			"truncated_len", len(truncated),
			"max_len", maxLen)
	}
	return truncated, originalLen
}

// recordFailedActionStep converts an action-level error (auth rejection,
// condition-evaluation failure, input parsing, panic recovery) into a
// ToolStatusFailure step instead of an iteration-aborting error. The error
// text becomes the step observation so it reaches the planner scratchpad
// ([TOOL-FAILED]) for reflection, and the failed call is persisted so the
// cause is visible in the conversation tool-call history rather than being
// silently discarded.
func (e *plannerExecutor) recordFailedActionStep(action NBAgentPlannerToolAction, reason string, actionErr error) NBAgentPlannerToolActionStep {
	// %v instead of .Error(): nil-safe without a defensive branch — a panic
	// here would strand the parallel receiver loop waiting on resultsChan.
	observation := fmt.Sprintf("%s: %v", reason, actionErr)
	e.ctx.GetLogger().Error("plannerexecutor: action failed, recording failure observation", "tool", action.Tool, "toolId", action.ToolID, "reason", reason, "error", actionErr)
	_, err := GetConversationDao().SaveCompletedConversationAgentCall(uuid.Nil, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AccountId, e.agentRequest.UserId, action.Tool, e.agentRequest.ParentAgentId, action.ToolInput, action.Log, observation, e.agentRequest.QueryContext, e.agentRequest.QueryConfig, AgentExecutionStatusFail, reason)
	if err != nil {
		e.ctx.GetLogger().Error(logErrSaveAgentCall, "error", err.Error())
	}
	return NBAgentPlannerToolActionStep{
		Action:      action,
		Observation: observation,
		Status:      ToolStatusFailure,
	}
}

// shellTargetUnresolved reports whether a shell call may stop to ask which
// target to run on. A command that names its own target (`kubectl --context x`)
// never asks: followupForMultipleToolConfigs resolves it or refuses the call.
func shellTargetUnresolved(owner toolcore.NBTool, action NBAgentPlannerToolAction) bool {
	requested, err := actionRequestedTarget(owner, action)
	return err != nil || requested == ""
}

// isEmptyToolInput reports a tool input that carries no value: blank, or a JSON
// object whose every value is null or a blank string.
func isEmptyToolInput(input string) bool {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return true
	}
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return false
	}
	for _, v := range parsed {
		if v == nil {
			continue
		}
		if s, ok := v.(string); !ok || strings.TrimSpace(s) != "" {
			return false
		}
	}
	return true
}

// recordRefusedCall writes the tool-call row for a call refused before it ran
// (no target named in an unattended run, an ambiguous or unsupported target, a
// run-policy refusal). The planner sees the refusal as an observation; without
// the row the transcript showed nothing, so the model's retry looked like its
// first attempt.
//
// The row is final: SaveConversationToolCall does not update a row already in
// 'error'. A single-call tool id is a hash of tool and arguments, so if the
// identical call later runs in the same message its result is not saved over
// this row. Retries normally change the call (adding --context), so this is rare.
func (e *plannerExecutor) recordRefusedCall(step NBAgentPlannerToolActionStep) {
	if e.toolCallbackHandler == nil || step.Action.ToolID == "" {
		return
	}
	e.toolCallbackHandler.BeforeToolCall(step.Action)
	e.toolCallbackHandler.AfterToolCallResponse(step.Action, toolcore.NBToolResponse{
		Data:   step.Observation,
		Status: toolcore.NBToolResponseStatusError,
	})
}

// confirmationKeyForAction is the tool part of a write's approval key: the tool name, or its
// toolcore.ToolConfirmationScope key. approvalKey adds the account & the exact call.
func confirmationKeyForAction(tool toolcore.NBTool, action NBAgentPlannerToolAction) string {
	if scoped, ok := tool.(toolcore.ToolConfirmationScope); ok {
		if key := scoped.ConfirmationKey(action.ToolInput); key != "" {
			return key
		}
	}
	return action.Tool
}

func prepareDelegatedActionInput(tool toolcore.NBTool, target *toolcore.ExecutionTarget, originAccountID string, action NBAgentPlannerToolAction) (NBAgentPlannerToolAction, error) {
	if target == nil {
		return action, nil
	}
	if _, isClientTool := tool.(*toolcore.ClientToolWrapper); isClientTool {
		return action, nil // runs on the user's side, not against an account
	}
	if !toolcore.SupportsDelegatedTarget(tool) {
		// A target-blind tool would answer from the conversation's own account
		// while the child reports it as the target's. Refuse unless the tool
		// reads no account data or the target is the conversation's account.
		if target.AccountID != originAccountID && !toolcore.IsTargetNeutral(tool.Name()) {
			if toolcore.BuildsForTarget(tool.Name()) {
				input, err := tools.AddDelegatedTargetToBrief(action.ToolInput, target)
				if err != nil {
					return action, err
				}
				action.ToolInput = input
				return action, nil
			}
			return action, fmt.Errorf("%s cannot run against the %s %q: it only reads this conversation's own account, so its result would not describe %q. Use a tool that accepts the target, or state that this was not checked on %q", tool.Name(), target.Kind(), target.Name, target.Name, target.Name)
		}
		return action, nil
	}
	preparer, ok := tool.(toolcore.DelegatedTargetInputPreparer)
	if !ok {
		return action, nil // applies the target from the call context
	}
	input, err := preparer.PrepareDelegatedTargetInput(target, action.ToolInput)
	if err != nil {
		return action, err
	}
	action.ToolInput = input
	return action, nil
}

// lookupToolForPlanner resolves a tool from the static nameToTool map, falling back
// to dynamic tool lookup via toolcore.GetNBTool (handling aliases like "shell").
func lookupToolForPlanner(nameToTool map[string]toolcore.NBTool, accountId, toolName string) (toolcore.NBTool, bool) {
	trimmed := strings.TrimSpace(toolName)
	if tool, ok := nameToTool[strings.ToUpper(trimmed)]; ok && tool != nil {
		return tool, true
	}
	resolvedToolName := trimmed
	if strings.EqualFold(resolvedToolName, "shell") {
		resolvedToolName = toolcore.ToolExecuteShellCommand
	}
	if tool, found := toolcore.GetNBTool(accountId, resolvedToolName); found && tool != nil {
		return tool, true
	}
	return nil, false
}

// confirmationQuestionForAction returns the tool's approval text ("" for the
// default card), built from the repaired input that Call() will receive. The
// confirmation key stays on the original input; see the coercion in doAction.
func confirmationQuestionForAction(tool toolcore.NBTool, action NBAgentPlannerToolAction, accountId, userId string) string {
	prompterFor, okFor := tool.(toolcore.ToolConfirmationPromptFor)
	prompter, ok := tool.(toolcore.ToolConfirmationPrompt)
	if !okFor && !ok {
		return ""
	}
	input, _ := toolcore.CoerceScalarArrays(tool, action.ToolInput)
	if okFor {
		return strings.TrimSpace(prompterFor.ConfirmationQuestionFor(accountId, userId, input))
	}
	return strings.TrimSpace(prompter.ConfirmationQuestion(input))
}

// confirmationRejected reports a recorded "no" (or any non-approval) under key.
func confirmationRejected(confirmations map[string]string, key string) bool {
	_, found := confirmations[key]
	return found && !isToolConfirmationApproved(confirmations, key)
}

// subAgentApprovalDenied reports whether a resumed call paused on its
// sub-agent's approval card and the user declined it. The sub-agent records the
// denial on its own step; this marks the parent's step too, so the parent's
// answer is reviewed against the decision (#43894).
func (executor *plannerExecutor) subAgentApprovalDenied(pausedOn FollowupRequest, paused bool, confirmations map[string]string) bool {
	if !paused || pausedOn.FollowupType != FollowupTypeToolConfirmation || pausedOn.AgentId == uuid.Nil {
		return false
	}
	if own, err := uuid.Parse(executor.agentRequest.AgentId); err != nil || own == pausedOn.AgentId {
		return false
	}
	key := pausedOn.ConfirmationKey
	if key == "" {
		key = pausedOn.ToolName
	}
	return key != "" && confirmationRejected(confirmations, key)
}

// shellChangeAlreadyRan returns, for a repeat of the shell command that was the last thing to run and succeeded, a step
// that says so instead of running it again. Once anything else ran, a read included (`echo x > f` is classified as
// one), the change may no longer be in place, so the repeat runs, under an approval of its own (approvalKey).
func (e *plannerExecutor) shellChangeAlreadyRan(action NBAgentPlannerToolAction) (NBAgentPlannerToolActionStep, bool) {
	none := NBAgentPlannerToolActionStep{}
	if !strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
		return none, false
	}
	ran := slices.Concat(e.steps, e.batchSteps)
	for i, step := range slices.Backward(ran) {
		if step.Action.SourceToolID != "" {
			continue // reused an earlier result, ran nothing
		}
		if i < e.retriedInPlaceAt || !succeededShellStep(step) || !sameToolInput(step.Action.ToolInput, action.ToolInput) {
			return none, false
		}
		reuseCachedStep(&step, action)
		step.IsDuplicateCacheHit = !step.IsTerminal
		step.Observation = shellChangeRepeatedNote + step.Observation
		return step, true
	}
	return none, false
}

const shellChangeRepeatedNote = "Not run again: this exact command succeeded earlier in this answer and nothing else has run since. " +
	"Do not repeat it; go on with the next step or answer. Its result was:\n"

// shellChangeRuns counts how often this run's steps already ran a shell command successfully.
func (e *plannerExecutor) shellChangeRuns(action NBAgentPlannerToolAction) int {
	if !strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
		return 0
	}
	// The command alone: a step's input can carry the target picked for it, which the planned call does not.
	command := func(input string) string {
		return strings.TrimSpace(toolcore.ParseNBToolCallRequestFromInput(input).Command)
	}
	wanted := command(resolveToolInputMacros(action.ToolInput))
	return lo.CountBy(slices.Concat(e.steps, e.batchSteps), func(step NBAgentPlannerToolActionStep) bool {
		return step.Action.SourceToolID == "" && succeededShellStep(step) && command(step.Action.ToolInput) == wanted
	})
}

func succeededShellStep(step NBAgentPlannerToolActionStep) bool {
	return strings.EqualFold(step.Action.Tool, toolcore.ToolExecuteShellCommand) &&
		(step.Status == ToolStatusSuccess || step.Status == ToolStatusEmptyResult)
}

// sameToolInput compares two inputs exactly, except for the key order and layout of JSON.
func sameToolInput(a, b string) bool {
	if strings.TrimSpace(a) == strings.TrimSpace(b) {
		return true
	}
	jsonA, okA := tryNormalizeJSON(a)
	jsonB, okB := tryNormalizeJSON(b)
	return okA && okB && jsonA == jsonB
}

// onlyRepeatedShellChanges reports whether every step is a repeat shellChangeAlreadyRan held back.
func onlyRepeatedShellChanges(steps []NBAgentPlannerToolActionStep) bool {
	for _, step := range steps {
		if !step.IsDuplicateCacheHit || !strings.EqualFold(step.Action.Tool, toolcore.ToolExecuteShellCommand) {
			return false
		}
	}
	return len(steps) > 0
}

// isWriteRequest reports whether requestType changes something.
func isWriteRequest(requestType *toolcore.ToolRequestType) bool {
	if requestType == nil || *requestType == "" {
		return false
	}
	return *requestType != toolcore.ToolRequestTypeRead
}

// writeConfirmationRequired reports whether a write (create/update/delete) tool needs user confirmation.
// watch_resource is exempt: it's Create only for the access gate and mutates nothing (source is read-only).
//
// A tool may also exempt a specific invocation via toolcore.ToolConfirmationExempt
// — today only an automation whose author ticked ai_auto_approve. The exemption
// is confirmation-only: this function runs after the RBAC check, never instead
// of it, so an exempt tool is still refused to a user who may not run it.
func writeConfirmationRequired(tool toolcore.NBTool, requestType *toolcore.ToolRequestType, action NBAgentPlannerToolAction) bool {
	if requestType == nil {
		return false
	}
	switch *requestType {
	case toolcore.ToolRequestTypeCreate, toolcore.ToolRequestTypeUpdate, toolcore.ToolRequestTypeDelete:
		if strings.EqualFold(action.Tool, tools.ToolWatchResource) {
			return false
		}
		if exempt, ok := tool.(toolcore.ToolConfirmationExempt); ok && exempt.SkipWriteConfirmation(action.ToolInput) {
			return false
		}
		return true
	default:
		return false
	}
}

// unresolvedTargetMessage explains why a configured tool could not run. "None
// configured" and "several configured, none is the subject" lead somewhere
// different: the second should send the agent to reach the system where it
// runs, so it names the subject and the targets that do exist.
func unresolvedTargetMessage(ctx *security.RequestContext, tool toolcore.NBTool, accountId string, toolContext toolcore.NbToolContext) string {
	generic := fmt.Sprintf("Tool %s requires configuration but none was found", tool.Name())
	subject := subjectOfRequest(toolContext)
	if subject == "" && !security.IsGrantScopedRun(ctx) {
		return generic
	}
	configs, err := toolcore.ListToolConfigs(ctx, accountId, tool)
	if err != nil || len(configs) == 0 {
		return generic
	}
	// A bee's run is told when it may use none of them, else shown only those it may use.
	if denied := toolcore.NoUsableIntegrationMessage(ctx, toolContext.DataAccountID(), tool, configs); denied != "" {
		return denied
	}
	if configs, err = toolcore.UsableToolConfigs(ctx, toolContext.DataAccountID(), tool, configs); err != nil || subject == "" {
		return generic
	}
	names := make([]string, 0, len(configs))
	for _, c := range configs {
		names = append(names, c.Name)
	}
	return fmt.Sprintf("%s: none of the configured targets for %s (%s) is %s — name one explicitly, or reach it where it runs",
		toolcore.ErrNoMatchingConfig, tool.Name(), strings.Join(names, ", "), subject)
}

// missingToolConfig reports a configurable tool call with nothing to run
// against: no conversation default and no target named in the call. A call
// that names its own target resolves and access-checks it in Call; the
// pre-resolve step validated it with the same actionRequestedTarget and
// recorded no default, so a later call naming none does not inherit it.
func missingToolConfig(tool toolcore.NBTool, input string, config toolcore.ToolConfig) bool {
	if requested, _ := actionRequestedTarget(tool, NBAgentPlannerToolAction{Tool: tool.Name(), ToolInput: input}); requested != "" {
		return false
	}
	return config.Name == ""
}

// subjectOfRequest is the resource the question is about, as the event pipeline
// recorded it. Empty when the caller supplied none, e.g. a free-form chat.
func subjectOfRequest(toolContext toolcore.NbToolContext) string {
	workload := strings.TrimSpace(toolContext.QueryConfig.Workload)
	if workload == "" {
		return ""
	}
	if ns := strings.TrimSpace(toolContext.QueryConfig.Namespace); ns != "" {
		return "`" + ns + "/" + workload + "`"
	}
	return "`" + workload + "`"
}

// ensureToolConfigs returns a non-nil map so a resolved config can always be
// recorded, including on the paths that previously returned without noting
// which target they had settled on.
// resolvedToolConfig reads a tool's already-resolved config name under configMu.
// Callers on the parallel path must not read the map directly: a plain read racing a
// write from another action's resolution is the same fatal runtime error as two writes.
// Never call this while holding configMu — sync.Mutex is not reentrant.
func (e *plannerExecutor) resolvedToolConfig(toolName string) string {
	e.configMu.Lock()
	defer e.configMu.Unlock()
	return e.agentRequest.QueryConfig.ToolConfigs[toolName]
}

func ensureToolConfigs(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (e *plannerExecutor) doAction(nameToTool map[string]toolcore.NBTool, action NBAgentPlannerToolAction, queryContext string) (NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
	// Normalize tool name: trim whitespace that XML parsing may leave
	action.Tool = strings.TrimSpace(action.Tool)
	// Approval key uses the call as planned (pre macro/rewrite) -> same key resume looks up.
	planned := action
	// [[Time:…]] macros are what the shared time-handling rule tells every model
	// to write. react_3 expanded them in its own planner; react_4 handed them to
	// tools verbatim (events_execute then failed on a literal "[[Time:-24h]]").
	// Expanding here covers every planner and keeps cache keys date-resolved.
	action.ToolInput = common.SubstituteDateMacros(action.ToolInput)

	// --- Guard: Reject tool names that are clearly invalid (LLM hallucination of "..." from truncated context)
	if isInvalidToolName(action.Tool) {
		availableTools := make([]string, 0, len(nameToTool))
		for k := range nameToTool {
			availableTools = append(availableTools, k)
		}
		slices.Sort(availableTools)
		e.ctx.GetLogger().Warn("plannerexecutor: skipping invalid tool name", "tool", action.Tool, "toolId", action.ToolID)
		sanitizedName := strings.ReplaceAll(action.Tool, "]]>", "]] >")
		return NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: fmt.Sprintf("Invalid tool name '%s'. Available tools: %s", sanitizedName, strings.Join(availableTools, ", ")),
			Status:      ToolStatusFailure,
		}, nil, nil
	}

	// --- Guard: native args that aren't a JSON object don't run. Else callNbTool passes the raw
	// text as the command & an optional-only tool "succeeds" #39704. react_3 (no native args) skipped.
	if err := nativeArgumentsError(action.NativeToolInput); err != nil {
		e.ctx.GetLogger().Warn("plannerexecutor: native tool arguments are not a JSON object, not running the tool", "tool", action.Tool, "toolId", action.ToolID, "error", err)
		return NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: fmt.Sprintf("%s did not run: the arguments of this call were not a valid JSON object (%v). Call it again with complete JSON arguments if you still need it.", action.Tool, err),
			Status:      ToolStatusFailure,
		}, nil, nil
	}

	// --- Safety Check: Ensure we don't re-execute if we already have a success result in our own history
	for _, s := range e.steps {
		if s.Action.ToolID == action.ToolID && s.Status == ToolStatusSuccess {
			return s, nil, nil
		}
	}

	// --- Turn Cache Check: Prevent redundant calls with identical or near-identical inputs.
	// Uses normalized keys (collapsed whitespace, sorted JSON keys) to catch duplicates
	// across plan regeneration and critique cycles within the same conversation turn.
	// Skipped for tools whose result can change between calls (MCP: a page re-read
	// after a click must show the new page, #39635; shell: a file rewritten since, #48602).
	resultCanChange := toolcore.ResultCanChange(nameToTool[strings.ToUpper(action.Tool)])
	if resultCanChange {
		e.ctx.GetLogger().Debug("plannerexecutor: tool result can change, not using the turn cache",
			"tool", action.Tool, "toolId", action.ToolID)
	} else if cachedStep, found := e.toolCallCache.Get(action.Tool, action.ToolInput); found {
		e.ctx.GetLogger().Info("plannerexecutor: returning cached result for duplicate tool call",
			"tool", action.Tool, "toolId", action.ToolID, "phase", "pre-rewrite")
		reuseCachedStep(&cachedStep, action)
		cachedStep.IsDuplicateCacheHit = !cachedStep.IsTerminal
		return cachedStep, nil, nil
	}
	originalInput := action.ToolInput

	// --- Metrics: record start time
	start := time.Now()
	toolName := action.Tool
	accountID := e.agentRequest.AccountId
	// do not rewrite input for summary tool to preserve context
	// as summary tool is expected to handle large context and summarize it, rewritting increases risk of large input context, causing issue with output
	// other tools can have their input rewritten to fit within token limits and provide better context
	if !strings.EqualFold(e.summaryToolName, action.Tool) {
		rewrittenToolInput, err := e.rewriteToolInput(action, queryContext)
		if err != nil {
			// Log the error but proceed with the original input
			e.ctx.GetLogger().Error("plannerexecutor: failed to rewrite tool input, using original", "error", err)
			rewrittenToolInput = action.ToolInput
		}
		action.ToolInput = rewrittenToolInput

		// Post-rewrite cache check: different original inputs may produce the same
		// rewritten input. Check again to avoid redundant tool execution.
		if action.ToolInput != originalInput && !resultCanChange {
			if cachedStep, found := e.toolCallCache.Get(action.Tool, action.ToolInput); found {
				e.ctx.GetLogger().Info("plannerexecutor: returning cached result for duplicate tool call",
					"tool", action.Tool, "toolId", action.ToolID, "phase", "post-rewrite")
				reuseCachedStep(&cachedStep, action)
				// Also cache under original input for future pre-rewrite hits. Cache the
				// step BEFORE flagging it, so the stored entry stays a clean result.
				e.toolCallCache.Put(action.Tool, originalInput, cachedStep)
				cachedStep.IsDuplicateCacheHit = !cachedStep.IsTerminal
				return cachedStep, nil, nil
			}
		}
	}

	// special handling for planner tools
	if action.Tool == plannerDummyTool {
		output, err := GetConversationDao().GetConversationAgentOutput(action.ToolID, e.agentRequest.AccountId)
		if err != nil {
			slog.Warn("unable to get agent o/p, returning same data", "error", err.Error(), "toolId", action.ToolID, "accountId", e.agentRequest.AccountId)
		}
		var dummyStatus ToolStatus
		if output == "" || output == plannerToolNoData {
			dummyStatus = ToolStatusEmptyResult
		} else {
			dummyStatus = ToolStatusSuccess
		}
		return NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: output,
			Status:      dummyStatus,
		}, nil, nil
	}

	var tool toolcore.NBTool
	var ok bool

	// The run policy may limit a run to the tools its agent was given (its
	// planner's tool set): no client tool from the request, no registry or
	// custom-agent fallback for other names.
	ownToolsOnly := policyFor(e.ctx).OwnToolsOnly(e.ctx)

	// check if it's a client tool first
	for _, ct := range lo.Ternary(ownToolsOnly, nil, e.agentRequest.ClientTools) {
		if strings.EqualFold(ct.Name, action.Tool) {
			tool = toolcore.NewClientToolWrapper(ct)
			ok = true
			break
		}
	}

	// Use Lite model for LLM tool calls (summarization) to improve performance
	actionCtx := e.ctx
	if strings.EqualFold(action.Tool, "LLM") {
		actionCtx = security.NewRequestContext(
			context.WithValue(e.ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary),
			e.ctx.GetSecurityContext(),
			e.ctx.GetLogger(),
			e.ctx.GetTracer(),
			e.ctx.GetMeter(),
		)
	}

	if !ok {
		tool, ok = nameToTool[strings.ToUpper(action.Tool)]
	}
	if !ok && ownToolsOnly {
		tool, ok = nameToTool[strings.ToUpper(toolcore.ResolveNBToolAlias(action.Tool))]
	}

	// Handle common aliases and prioritize system tools over custom agents/tools
	if !ok && !ownToolsOnly {
		resolvedToolName := toolcore.ResolveNBToolAlias(action.Tool)
		if strings.EqualFold(resolvedToolName, "shell") {
			resolvedToolName = toolcore.ToolExecuteShellCommand
		}

		// check for registered system/custom tools FIRST
		tool2, found := toolcore.GetNBTool(e.agentRequest.AccountId, resolvedToolName)
		if found && tool2 != nil {
			tool = tool2
			ok = true
		} else {
			// fallback to custom agent with same name
			agent, found := GetCustomNbAgent(e.ctx, e.agentRequest.AccountId, resolvedToolName, AgentStatusEnabled)
			if found {
				tool = NewToolFromAgent(agent)
				ok = true
			}
		}
	}

	if !ok {
		// Notebook tool calls are a known LLM hallucination — the model
		// sometimes wraps <update_notebook> content in a tool call
		// instead of using the inline XML tag. The planner should have
		// already filtered this out; this is a last-resort safety net
		// so the executor doesn't fail with "tool not found".
		if isNotebookToolName(action.Tool) {
			e.ctx.GetLogger().Info("plannerexecutor: notebook tool call intercepted as no-op", "tool", action.Tool)
			common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, toolName, "success", accountID)
			common.MetricsToolLatencySeconds(toolcore.ToolImplTypeBuiltin, toolName, accountID, time.Since(start).Seconds())
			return NBAgentPlannerToolActionStep{
				Action:      action,
				Observation: "Notebook content noted. Use the <update_notebook> XML tag instead of a tool call for notebook updates. Continue with your investigation.",
				Status:      ToolStatusSuccess,
			}, nil, nil
		}

		// Log available client tools for debugging
		clientToolNames := []string{}
		for _, ct := range e.agentRequest.ClientTools {
			clientToolNames = append(clientToolNames, ct.Name)
		}
		// Convert iterator to slice for JSON serialization (Go 1.23+ maps.Keys returns iter.Seq)
		serverToolNames := slices.Collect(maps.Keys(nameToTool))
		e.ctx.GetLogger().Warn("plannerexecutor: tool not found", "tool", action.Tool, "available_client_tools", clientToolNames, "available_server_tools", serverToolNames)

		// update db state as action is skipped
		_, err := GetConversationDao().SaveCompletedConversationAgentCall(uuid.Nil, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AccountId, e.agentRequest.UserId, action.Tool, e.agentRequest.ParentAgentId, action.ToolInput, action.Log, "tool not found - "+action.Tool, e.agentRequest.QueryContext, e.agentRequest.QueryConfig, AgentExecutionStatusFail, "tool not found - "+action.Tool)
		if err != nil {
			e.ctx.GetLogger().Error("plannerexecutor: failed to save agent call to DB", "error", err.Error())
		}
		// Metrics: record fail (tool not resolved, so impl type is unknown — label as builtin)
		common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, toolName, "fail", accountID)
		common.MetricsToolLatencySeconds(toolcore.ToolImplTypeBuiltin, toolName, accountID, time.Since(start).Seconds())

		// Provide helpful observation with available tools list
		// Sanitize tool name to prevent CDATA breakout in scratchpad XML
		sanitizedToolName := strings.ReplaceAll(action.Tool, "]]>", "]] >")
		observation := fmt.Sprintf("Tool not found: '%s'\n\nAvailable server tools:\n- %s\n\nAvailable client tools:\n- %s",
			sanitizedToolName,
			strings.Join(serverToolNames, "\n- "),
			strings.Join(clientToolNames, "\n- "))
		if len(serverToolNames) == 0 && len(clientToolNames) == 0 {
			observation = fmt.Sprintf("Tool not found: '%s'. No tools are currently available.", sanitizedToolName)
		}

		return NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: observation,
			Status:      ToolStatusFailure,
		}, nil, nil
	}

	// A call with nothing in it cannot be judged as a read or a write, and the
	// unknown-type fallback would ask a person to approve an empty command
	// (#37692). Send it back to the model instead. Tools that never ask for
	// approval keep running: some read empty input as "list everything".
	if tool.GetType() == toolcore.NBToolTypeTool && toolcore.ApprovalMode(tool) != toolcore.ToolApprovalNever && len(tool.InputSchema().Required) > 0 && isEmptyToolInput(action.ToolInput) {
		e.ctx.GetLogger().Warn("plannerexecutor: tool called with empty input", "tool", action.Tool, "toolId", action.ToolID)
		common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), toolName, "fail_validation", accountID)
		step := NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: fmt.Sprintf("%s was called with empty input, so nothing was run. Call it again with %s filled in.", action.Tool, strings.Join(tool.InputSchema().Required, ", ")),
			Status:      ToolStatusFailure,
		}
		e.recordRefusedCall(step)
		return step, nil, nil
	}

	var targetErr error
	action, targetErr = prepareDelegatedActionInput(tool, e.agentRequest.QueryConfig.DelegatedTarget, e.agentRequest.AccountId, action)
	if targetErr != nil {
		step := NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: targetErr.Error(),
			Status:      ToolStatusFailure,
		}
		e.recordRefusedCall(step)
		return step, nil, nil
	}
	// validate user access
	implType := toolcore.ImplTypeFor(tool)
	// Where a write lands decides the account it must be allowed on, its
	// approval key and its card. Resolved for a write only, and again at the
	// approval gate: a config picked in between can change it.
	finish2, requestType, err2 := authorizeToolRequest(e.ctx, e.agent, e.agentRequest, action, func() []string {
		return writeAccountOf(e.agentRequest.AccountId, e.writeTargetOf(tool, action), config.Config.LlmServerTargetWriteAccess)
	})
	var refused *ToolRefusedError
	if errors.As(err2, &refused) {
		// Refused as a step, before the write-confirmation branch below, which
		// a call with no request type would skip.
		e.ctx.GetLogger().Info("plannerexecutor: run policy refused an unclassified tool call", "tool", action.Tool, "toolId", action.ToolID, "agent", e.agent.GetName())
		common.MetricsToolOperationsTotal(implType, toolName, "read_only_refused", accountID)
		step := NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: refused.Observation,
			Status:      ToolStatusFailure,
		}
		e.recordRefusedCall(step)
		return step, nil, nil
	}
	if err2 != nil {
		// Metrics: record fail
		common.MetricsToolOperationsTotal(implType, toolName, "fail", accountID)
		common.MetricsToolLatencySeconds(implType, toolName, accountID, time.Since(start).Seconds())
		return NBAgentPlannerToolActionStep{}, nil, err2
	}
	if finish2 != nil {
		// Metrics: record success (finish2 is a finish action, not an error)
		common.MetricsToolOperationsTotal(implType, toolName, "success", accountID)
		common.MetricsToolLatencySeconds(implType, toolName, accountID, time.Since(start).Seconds())
		return NBAgentPlannerToolActionStep{}, finish2, nil
	}
	if e.agentRequest.QueryConfig.DelegatedTarget != nil && requestType != nil && *requestType != toolcore.ToolRequestTypeRead {
		if validator, ok := tool.(toolcore.WriteTargetInputValidator); ok {
			if err := validator.ValidateWriteTargetInput(action.ToolInput); err != nil {
				step := NBAgentPlannerToolActionStep{Action: action, Observation: err.Error(), Status: ToolStatusFailure}
				e.recordRefusedCall(step)
				return step, nil, nil
			}
		}
	}

	toolResolveDur := time.Since(start)
	e.ctx.GetLogger().Info("plannerexecutor: tool resolved", "tool", action.Tool, "resolve_duration", toolResolveDur.String())
	e.ctx.GetLogger().Debug("plannerexecutor: identified request-type", logRequestType, requestType, "request", egressfilter.LazyRedact(action.ToolInput), "tool", action.Tool)

	// A read-only tenant refuses every write here, before asking which
	// integration to use, the run policy, an approval prompt or a recorded
	// approval is consulted. watch_resource only sets up a Nudgebee watch, so
	// it still runs.
	if isReadOnlyTenant(e.ctx) && tool.GetType() == toolcore.NBToolTypeTool && isWriteRequest(requestType) &&
		!strings.EqualFold(action.Tool, tools.ToolWatchResource) {
		e.ctx.GetLogger().Info("plannerexecutor: write refused, tenant AI is read-only", "tool", action.Tool, "toolId", action.ToolID, logRequestType, requestType)
		common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), tool.Name(), "read_only_refused", e.agentRequest.AccountId)
		step := NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: e.readOnlyTenantObservation(*requestType),
			Status:      ToolStatusFailure,
		}
		e.recordRefusedCall(step)
		return step, nil, nil
	}

	// Repeated shell reads run again (ResultCanChange), but not a change that was the last thing to run: its approval
	// was for one run.
	if isWriteRequest(requestType) {
		if ran, found := e.shellChangeAlreadyRan(action); found {
			e.ctx.GetLogger().Info("plannerexecutor: shell change already ran, not running it again", "tool", action.Tool, "toolId", action.ToolID)
			return ran, nil, nil
		}
	}

	// Shell targets resolve before execution/confirmation; preserve action identity for resume.
	if strings.EqualFold(tool.Name(), toolcore.ToolExecuteShellCommand) {
		owner := configOwnerForAction(tool, e.agentRequest.AccountId, action.ToolInput)
		if owner.Name() != tool.Name() {
			steps, finish, err := e.followupForMultipleToolConfigs(owner, action)
			if err != nil {
				return NBAgentPlannerToolActionStep{}, nil, err
			}
			if finish != nil || len(steps) > 0 {
				var step NBAgentPlannerToolActionStep
				if len(steps) > 0 {
					step = steps[0]
				}
				if finish == nil {
					e.recordRefusedCall(step)
				}
				return step, finish, nil
			}
			if requestType != nil && *requestType != toolcore.ToolRequestTypeRead {
				selected, resolveErr := e.shellWriteTarget(owner, action)
				if errors.Is(resolveErr, tools.ErrAmbiguousShellTarget) {
					step := NBAgentPlannerToolActionStep{Action: action, Observation: resolveErr.Error(), Status: ToolStatusFailure}
					e.recordRefusedCall(step)
					return step, nil, nil
				}
				if resolveErr != nil {
					return NBAgentPlannerToolActionStep{}, nil, resolveErr
				}
				if accessErr := tools.CheckShellTargetWriteAccess(e.ctx, selected); accessErr != nil {
					return NBAgentPlannerToolActionStep{}, nil, accessErr
				}
			}

		}
	}

	// A write that names another cluster/account lands there, so it needs
	// write access there, not only on the conversation's account.
	if scoped, ok := tool.(toolcore.PerCallTargetTool); ok && (requestType == nil || *requestType != toolcore.ToolRequestTypeRead) {
		selected, found, targetErr := e.perCallWriteTarget(tool, scoped, action)
		if targetErr != nil {
			return NBAgentPlannerToolActionStep{}, nil, targetErr
		}
		if found {
			if accessErr := tools.CheckShellTargetWriteAccess(e.ctx, selected); accessErr != nil {
				return NBAgentPlannerToolActionStep{}, nil, accessErr
			}
		}
	}

	// Likewise an integration tool's write on another account (same classifier
	// and approval as on the conversation's own) needs write access there.
	if tools.IsTargetedIntegrationTool(e.ctx, tool) && (requestType == nil || *requestType != toolcore.ToolRequestTypeRead) {
		callCtx := toolcore.NbToolContext{Ctx: e.ctx, AccountId: e.agentRequest.AccountId, QueryConfig: e.agentRequest.QueryConfig}
		_, account, targetErr := tools.ResolveObservabilityTarget(callCtx, toolcore.NBToolCallRequest{Command: action.ToolInput})
		if targetErr != nil {
			return NBAgentPlannerToolActionStep{}, nil, targetErr
		}
		if account != "" && account != e.agentRequest.AccountId && !e.ctx.GetSecurityContext().HasAccountAccess(account, security.SecurityAccessTypeCreate) {
			return NBAgentPlannerToolActionStep{}, nil, fmt.Errorf("%s: write access to the target account is required", tool.Name())
		}
	}

	// Which integration runs the call is settled before a write's approval, so
	// the approval card names it ("on k8s-prod · prod") and the user is not
	// asked for the integration after already approving.
	// Resolving a config on behalf of a tool that is not being called cannot work:
	// the follow-up builder matches on action.Tool, so no question can be produced.
	if toolResolvesOwnConfig(tool) {
		e.ctx.GetLogger().Debug("plannerexecutor: running config checks", "actionTool", action.Tool, "configTool", tool.Name())
		followupSteps, followupFinish, err := e.followupForMultipleToolConfigs(tool, action)
		if err != nil {
			e.ctx.GetLogger().Info("plannerexecutor: error in generating followup for multiple tool configs", "tool", tool.Name(), "error", err)
			return NBAgentPlannerToolActionStep{}, &NBAgentPlannerFinishAction{
				Data:   "Error in handling request: " + err.Error(),
				Status: ConversationStatusFailed,
			}, nil
		}
		// A step without a finish is a refusal (no target matches the subject,
		// or a read-only run that cannot ask): the call must not run. Only the
		// shell branch above honoured it; here it was dropped and the tool ran
		// with no target chosen.
		if followupFinish != nil || len(followupSteps) > 0 {
			e.ctx.GetLogger().Info("plannerexecutor: generated followup for multiple tool configs", "tool", tool.Name(), "followup", slog.AnyValue(followupFinish), "steps", len(followupSteps))
			var fupStep NBAgentPlannerToolActionStep
			if len(followupSteps) > 0 {
				fupStep = followupSteps[0]
			}
			if followupFinish == nil {
				e.recordRefusedCall(fupStep)
			}
			return fupStep, followupFinish, nil
		}
	}

	// Set when an approval rule waived this call's confirmation; recorded on
	// the step so the conversation shows it ran without asking.
	var approvedByRule map[string]any
	// The run policy decides first, before any recorded approval or approval
	// rule is consulted below: it may refuse the call, or let it run without
	// the approval prompt and the read-only refusal.
	verdict := ToolVerdict{}
	if tool.GetType() == toolcore.NBToolTypeTool && requestType != nil {
		verdict = policyFor(e.ctx).CheckTool(e.ctx, toolCallOf(e.agent, e.agentRequest, tool, action, *requestType))
	}
	switch verdict.Kind {
	case ToolCallRefuse, ToolCallRefuseReadOnly:
		observation := verdict.Observation
		refusals := 0
		if verdict.Kind == ToolCallRefuseReadOnly || observation == "" {
			refusals = e.countReadOnlyRefusal()
			observation = readOnlyRefusal(*requestType, refusals)
		}
		e.ctx.GetLogger().Info("plannerexecutor: run policy refused a tool call", "tool", action.Tool, "toolId", action.ToolID, logRequestType, requestType, "refusals", refusals)
		common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), tool.Name(), "read_only_refused", e.agentRequest.AccountId)
		return NBAgentPlannerToolActionStep{
			Action:      action,
			Observation: observation,
			Status:      ToolStatusFailure,
		}, nil, nil
	}
	// The account's replica limit holds before any approval is asked, used or
	// waived, so neither a card nor a rule nor a policy can carry a scale past it.
	if refusal := e.replicaLimitRefusal(tool, action); refusal != "" {
		e.ctx.GetLogger().Info("plannerexecutor: scale refused by the account's replica limit", "tool", action.Tool, "toolId", action.ToolID)
		common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), tool.Name(), "replica_limit_refused", e.agentRequest.AccountId)
		step := NBAgentPlannerToolActionStep{Action: action, Observation: refusal, Status: ToolStatusFailure}
		e.recordRefusedCall(step)
		return step, nil, nil
	}
	// Set when a person's recorded approval lets this write run: the call is
	// recorded under that approval before it runs (ApprovedWriteRecorder), and
	// reask asks the person again when that approval cannot be used for it.
	var approved *ApprovedWrite
	var reask func() ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error)
	// confirmation if tehre is write operation
	if tool.GetType() == toolcore.NBToolTypeTool && verdict.Kind != ToolCallRun && verdict.Kind != ToolCallDecideAtCall {
		if writeConfirmationRequired(tool, requestType, action) {
			// A write on another account is approved for that account; every
			// write's card says where it lands.
			target := e.writeTargetOf(tool, action)
			keyAction, keyErr := prepareDelegatedActionInput(tool, e.agentRequest.QueryConfig.DelegatedTarget, e.agentRequest.AccountId, planned)
			if keyErr != nil {
				keyAction = planned
			}
			confirmationKey := e.approvalKey(tool, keyAction, target)
			// Operator-readable card text, when the tool can provide it — the
			// default rendering shows the raw tool input, which for id-driven
			// tools describes nothing the approver can judge.
			destination := e.destinationOf(tool, action, target)
			// Show the tool's own resolved command, not the LLM's raw input,
			// when the tool implements it.
			displayAction := action
			if resolver, ok := tool.(toolcore.ApprovalInputTool); ok {
				displayAction.ToolInput = resolver.ApprovalInput(action.ToolInput)
			}
			question := confirmationQuestionForAction(tool, displayAction, e.agentRequest.AccountId, e.agentRequest.UserId)
			if question == "" && runsSkillCode(e.agentRequest.AccountId, e.agentRequest.ConversationId, action.Tool, action.ToolInput) {
				// Asked only because the conversation holds a skill's scripts:
				// "update resources on cluster X" would mislead.
				question = tools.SkillConversationQuestion(action.ToolInput)
			}
			confirmationQuestion := confirmationQuestionWithTarget(question, displayAction, *requestType, destination)
			if confirmationQuestion == "" && displayAction.ToolInput != action.ToolInput {
				// No destination resolved either, so confirmationQuestionWithTarget
				// returned "": the generic fallback below would otherwise rebuild
				// from the LLM's raw input and lose the resolved command.
				confirmationQuestion = genericConfirmationQuestion(displayAction, *requestType)
			}
			// The card a person approves this write on, and the approval it is
			// recorded under once they did.
			write := e.approvedWriteFor(tool, action, confirmationKey, target, destination)
			cardWrite := write
			cardQuestion := func() approvalCard {
				if ApprovalCardQuestion != nil {
					if q, fromPlan := ApprovalCardQuestion(e.ctx, cardWrite); q != "" {
						return approvalCard{question: q, fromPlan: fromPlan}
					}
				}
				return approvalCard{question: confirmationQuestion}
			}
			isFollowupFound := false
			if e.agentRequest.QueryConfig.ToolConfirmations != nil {
				if previousData, exists := e.agentRequest.QueryConfig.ToolConfirmations[confirmationKey]; exists {
					isFollowupFound = true
					previousData = strings.TrimSpace(previousData)
					if !slices.Contains([]string{"ok", "yes", "true"}, strings.ToLower(previousData)) {
						return NBAgentPlannerToolActionStep{
							Action:         action,
							Observation:    "User rejected approval for this action. It was not executed. Continue with other work or summarize.",
							Status:         ToolStatusFailure,
							ApprovalDenied: true,
						}, nil, nil
					}
					// An approval counts only from a signed-in person: a request
					// with no user (an unlinked Slack user, an API call without
					// x-user-id, a background run picking up an earlier "yes")
					// leaves no record of who approved the change.
					if !approvedByPerson(e.ctx) {
						e.ctx.GetLogger().Warn("plannerexecutor: approval refused, no signed-in person approved it", "tool", action.Tool, "toolId", action.ToolID, "confirmationKey", confirmationKey)
						return NBAgentPlannerToolActionStep{
							Action:      action,
							Observation: "This action was approved without a signed-in user, so it was not executed. A person must approve it from their own Nudgebee login (link your chat account if you approved from Slack or Teams). Continue with other work or summarize.",
							Status:      ToolStatusFailure,
						}, nil, nil
					}
					write.Ref = e.agentRequest.QueryConfig.ToolConfirmationRefs[confirmationKey]
					approved = &write
					askAction, askType, askTarget, crossAccount := action, *requestType, destination.followupTarget(), target != nil
					reask = func() ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
						return e.followupForToolOperationConfirmation(askAction, askType, confirmationKey, cardQuestion(), askTarget, crossAccount)
					}
				}
			}

			// No person can answer an approval in a read-only run (an automatic
			// alert investigation): refuse the write now rather than wait on a
			// prompt nobody sees, and tell the model how to carry on. An answer
			// already recorded above is used as before.
			if !isFollowupFound && IsUnattendedRun(e.ctx) {
				// A read-only run refuses the write itself and keeps its own
				// wording and repeat count. An automation refuses only because
				// nobody can answer the approval it would raise.
				readOnly := IsReadOnlyRun(e.ctx)
				observation, outcome := unattendedWriteRefusal(*requestType), "unattended_refused"
				if readOnly {
					refusals := e.countReadOnlyRefusal()
					observation, outcome = readOnlyRefusal(*requestType, refusals), "read_only_refused"
				}
				e.ctx.GetLogger().Info("plannerexecutor: approval cannot be answered in this run", "tool", action.Tool, "toolId", action.ToolID, logRequestType, requestType, "read_only", readOnly)
				common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), tool.Name(), outcome, e.agentRequest.AccountId)
				step := NBAgentPlannerToolActionStep{
					Action:      action,
					Observation: observation,
					Status:      ToolStatusFailure,
				}
				e.recordRefusedCall(step)
				return step, nil, nil
			}
			if agent := readOnlyAgentOf(e.ctx); !isFollowupFound && agent != "" {
				e.ctx.GetLogger().Info("plannerexecutor: write refused by read-only agent", "tool", action.Tool, "toolId", action.ToolID, logRequestType, requestType, "read_only_agent", agent)
				common.MetricsToolOperationsTotal(toolcore.ImplTypeFor(tool), tool.Name(), "read_only_refused", e.agentRequest.AccountId)
				step := NBAgentPlannerToolActionStep{
					Action:      action,
					Observation: readOnlyAgentRefusal(*requestType, agent),
					Status:      ToolStatusFailure,
				}
				e.recordRefusedCall(step)
				return step, nil, nil
			}

			// Read-only runs and agents refuse writes above, before any rule is consulted:
			// a rule only removes the prompt, it never permits a write in a run
			// that must not change anything.
			if !isFollowupFound && config.Config.LlmServerToolApprovalPolicyEnabled {
				// Match on displayAction's resolved input (see above), not action's:
				// manual confirmation keys keep the original input so historical
				// resumes don't re-prompt after scalar-array repair.
				policyInput, _ := toolcore.CoerceScalarArrays(tool, displayAction.ToolInput)
				policyTarget := e.toolApprovalTarget(tool, action)
				if match := matchToolApprovalRule(e, action, tool.Name(), policyInput, policyTarget); match != nil {
					isFollowupFound = true
					approvedByRule = policyApprovalMetadata(match)
					e.ctx.GetLogger().Info("plannerexecutor: confirmation waived by tool approval policy", "tool", action.Tool, "policy_rule", policyApprovalLogValue(match))
					// Recorded like a person's approval, under the rule's own decision for this call; a
					// write the recorder cannot take under it is asked of a person.
					write.Rule = &RuleApproval{RuleID: match.RuleID.String(), RuleName: match.RuleName, Revision: match.Revision, ToolCallID: action.ToolID}
					approved = &write
					askAction, askType, askTarget, crossAccount := action, *requestType, destination.followupTarget(), target != nil
					reask = func() ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
						return e.followupForToolOperationConfirmation(askAction, askType, confirmationKey, cardQuestion(), askTarget, crossAccount)
					}
				}
			}

			if !isFollowupFound {
				e.ctx.GetLogger().Info("plannerexecutor: generating followup for confirmation", logRequestType, requestType, "request", egressfilter.RedactForLog(action.ToolInput), "tool", action.Tool)
				followupSteps, followupFinish, err := e.followupForToolOperationConfirmation(action, *requestType, confirmationKey, cardQuestion(), destination.followupTarget(), target != nil)
				if err != nil {
					e.ctx.GetLogger().Info("plannerexecutor: error in generating followup for confirmation", logRequestType, requestType, "request", egressfilter.RedactForLog(action.ToolInput), "tool", action.Tool, "error", err)
					return NBAgentPlannerToolActionStep{}, nil, err
				}
				if followupFinish != nil {
					e.ctx.GetLogger().Info("plannerexecutor: generated followup for tool confirmation", "tool", action.Tool, "followup", slog.AnyValue(followupFinish))
					var fupStep NBAgentPlannerToolActionStep
					if len(followupSteps) > 0 {
						fupStep = followupSteps[0]
					}
					return fupStep, followupFinish, nil
				}
			}
		}
	}

	// Repair {"f":"x"} → {"f":["x"]} for string-array fields, for every tool
	// (not only the validation allowlist below). Must stay AFTER the
	// confirmation block: a resume re-derives the approval key from the
	// un-repaired input, so repairing earlier would re-prompt approved writes.
	if repaired, fields := toolcore.CoerceScalarArrays(tool, action.ToolInput); len(fields) > 0 {
		e.ctx.GetLogger().Warn("plannerexecutor: coerced scalar tool input to array",
			"tool", action.Tool, "toolId", action.ToolID, "fields", fields)
		action.ToolInput = repaired
	}

	// Allowlisted pre-exec schema validation: reject malformed input with a
	// self-correct observation before Call(). Leaf tools only (NBToolTypeTool).
	// Same allowlist that gates schema rendering (isToolSchemaAuthoritative) —
	// a tool whose schema is visible to the LLM is also enforced.
	if tool != nil && tool.GetType() == toolcore.NBToolTypeTool && isToolSchemaAuthoritative(action.Tool) {
		// Missing-required-fields short-circuit: when a tool implements
		// MissingFieldsResponder (e.g. think's narration guard), delegate the
		// message for THIS specific failure mode so the LLM gets tool-specific
		// coaching instead of a generic schema error. Non-missing errors
		// (types, enums, RequiredOneOf) fall through to ValidateToolInput.
		if responder, ok := tool.(toolcore.MissingFieldsResponder); ok {
			if missing := toolcore.MissingRequiredFields(tool, action.ToolInput); len(missing) > 0 {
				request := toolcore.ParseNBToolCallRequestFromInput(action.ToolInput)
				// Empty-Data guard: fall through to the generic validator
				// when the responder returned nil or an empty payload. Prevents
				// a silent "" observation reaching the LLM if a future
				// MissingFieldsResponder implementation forgets to populate
				// Data (the current implementer, think, always populates it —
				// this is defensive, not reactive).
				if custom := responder.OnMissingRequiredFields(request, missing); custom != nil && custom.Data != "" {
					e.ctx.GetLogger().Warn("plannerexecutor: tool input missing required fields (responder-emitted)",
						"tool", action.Tool, "toolId", action.ToolID, "missing", missing)
					common.MetricsToolOperationsTotal(implType, toolName, "fail_validation", accountID)
					// Deliberately NOT recording MetricsToolLatencySeconds here:
					// no Call() ran, so a near-zero latency sample would skew
					// the p50/p99 downward for tools like `think` and pollute
					// per-tool latency dashboards. The fail_validation metric
					// label on MetricsToolOperationsTotal is the split signal.
					return NBAgentPlannerToolActionStep{
						Action:      action,
						Observation: custom.Data,
						Status:      ToolStatusFailure,
					}, nil, nil
				}
			}
		}
		if validationErr := toolcore.ValidateToolInput(tool, action.ToolInput); validationErr != nil {
			e.ctx.GetLogger().Warn("plannerexecutor: tool input failed schema validation",
				"tool", action.Tool, "toolId", action.ToolID, "error", *validationErr)
			common.MetricsToolOperationsTotal(implType, toolName, "fail_validation", accountID)
			// Deliberately NOT recording MetricsToolLatencySeconds here — see
			// the responder branch above for the rationale.
			// ToolStatusFailure (not a new status): downstream consumers treat it
			// as THE failure sentinel; the fail_validation metric carries the split.
			return NBAgentPlannerToolActionStep{
				Action:      action,
				Observation: *validationErr,
				Status:      ToolStatusFailure,
			}, nil, nil
		}
	}

	if e.toolCallbackHandler != nil {
		e.toolCallbackHandler.BeforeToolCall(action)
	}

	// Summarizer fallback: agent-type summarizers called without explicit dependency
	// context (e.g. react_3 actions, which never declare Dependency) get the previous
	// step observations as their source material. Other sub-agents only see what the
	// action's own input and declared dependencies give them.
	if queryContext == "" && tool != nil && tool.GetType() == toolcore.NBToolTypeAgent && len(e.steps) > 0 && e.consumesPriorObservations(tool) {
		var ctxBuilder strings.Builder
		for _, s := range e.steps {
			if s.Status != ToolStatusSuccess || s.Observation == "" {
				continue
			}
			ctxBuilder.WriteString(strPlanId)
			ctxBuilder.WriteString(s.Action.ToolID)
			ctxBuilder.WriteString(strToolName)
			ctxBuilder.WriteString(s.Action.Tool)
			ctxBuilder.WriteString(strQuestion)
			ctxBuilder.WriteString(sanitizeToolOutput(s.Action.ToolInput))
			ctxBuilder.WriteString(strAnswer)
			ctxBuilder.WriteString(sanitizeToolOutput(s.Observation))
			ctxBuilder.WriteByte('\n')
		}
		if ctxBuilder.Len() > 0 {
			queryContext = ctxBuilder.String()
			e.ctx.GetLogger().Info("plannerexecutor: injected previous observations as summarizer fallback context", "tool", action.Tool, "context_len", len(queryContext))
		}
	}

	var observation toolcore.NBToolResponse
	var err error
	toolExecStart := time.Now()
	e.ctx.GetLogger().Info("plannerexecutor: tool execution starting", "tool", action.Tool, "toolId", action.ToolID)

	// Optimization: If the tool is LLM (summarizer), use a direct optimized path
	if strings.EqualFold(action.Tool, "LLM") {
		e.ctx.GetLogger().Info("plannerexecutor: using optimized direct path for LLM tool", "tool", action.Tool)
		summary, summaryErr := e.fastSummarizeTool(action, queryContext)
		if summaryErr == nil {
			observation = toolcore.NBToolResponse{
				Data:   summary,
				Status: toolcore.NBToolResponseStatusSuccess,
			}
		} else {
			err = summaryErr
		}
	} else {
		if verdict.Kind == ToolCallDecideAtCall {
			// The policy decides at the call, on where the call lands.
			account := e.agentRequest.AccountId
			if target := e.writeTargetOf(tool, action); target != nil && target.Target.AccountID != "" {
				account = target.Target.AccountID
			}
			actionCtx = withDecidedAtCall(actionCtx, &decidedAtCall{call: toolCallOf(e.agent, e.agentRequest, tool, action, lo.FromPtr(requestType)), account: account})
		}
		if approved != nil {
			// Recorded with the input the tool receives.
			approved.Input = action.ToolInput
			actionCtx = withApprovedWrite(actionCtx, approved)
		}
		observation, err = callNbTool(actionCtx, e.agentRequest, e.agent.GetName(), tool, action.ToolInput, nil, queryContext, action.ToolID, action.FollowupAnswer, lo.FromPtr(requestType))
		if err == nil && reask != nil && needsReask(observation) {
			// The approval was already used by another write, or which approval
			// it was is not known: this write gets its own.
			e.ctx.GetLogger().Info("plannerexecutor: asking again for an approved write's confirmation", "tool", action.Tool, "toolId", action.ToolID)
			followupSteps, followupFinish, ferr := reask()
			if ferr != nil {
				return NBAgentPlannerToolActionStep{}, nil, ferr
			}
			var fupStep NBAgentPlannerToolActionStep
			if len(followupSteps) > 0 {
				fupStep = followupSteps[0]
			}
			return fupStep, followupFinish, nil
		}
	}
	var dt []string
	if val, ok := observation.AdditionalDetails["discovered_tools"]; ok && val != nil {
		switch v := val.(type) {
		case []string:
			dt = v
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					dt = append(dt, strings.TrimSpace(s))
				}
			}
		}
	}
	if len(dt) > 0 {
		e.agentRequest.QueryConfig.DiscoveredTools = lo.Uniq(append(e.agentRequest.QueryConfig.DiscoveredTools, dt...))
	}

	toolExecDur := time.Since(toolExecStart)
	e.ctx.GetLogger().Info("plannerexecutor: tool executed", "tool", action.Tool, "toolId", action.ToolID, "exec_duration", toolExecDur.String(), "total_duration", time.Since(start).String())

	if err != nil {
		// Metrics: record fail
		common.MetricsToolOperationsTotal(implType, toolName, "fail", accountID)
		common.MetricsToolLatencySeconds(implType, toolName, accountID, time.Since(start).Seconds())
		return NBAgentPlannerToolActionStep{}, nil, err
	}

	// Classify status and cap tool output at the source BEFORE the callback
	// handler fires — the callback persists observation.Data to the tool-calls
	// table, so truncating later would leave untruncated rows in the DB.
	// Skip truncation for IsTerminal (final structured payload like workflow JSON)
	// and for Waiting statuses (followup question strings).
	var status ToolStatus
	if observation.Status == toolcore.NBToolResponseStatusError {
		status = ToolStatusFailure
	} else if observation.Data == "" || observation.Data == plannerToolNoData || observation.Data == "[]" || isNoMatchEnvelope(observation.Data) {
		status = ToolStatusEmptyResult
	} else {
		status = ToolStatusSuccess
	}
	if observation.Data == "" {
		observation.Data = plannerToolNoData
	}
	if !observation.IsTerminal &&
		observation.Status != toolcore.NBToolResponseStatusWaiting &&
		observation.Status != toolcore.NBToolResponseStatusWaitingForClient {
		var originalLen int
		full := observation.Data
		observation.Data, originalLen = truncateToolResponse(e.ctx, observation.Data, status, toolName)
		// Decided before the note below is appended: a cut output just over the
		// cap plus the note can be longer than the original.
		truncated := len(observation.Data) < originalLen
		var savedOutputNote string
		if status == ToolStatusSuccess && truncated {
			_, canReadFiles := nameToTool[strings.ToUpper(toolcore.ToolExecuteShellCommand)] // getNameToTool keys are upper-cased
			note, ref := saveTruncatedToolOutput(e.ctx, e.agentRequest.AccountId, e.agentRequest.ConversationId, toolName, full, observation.References, canReadFiles)
			savedOutputNote = note
			if ref != nil {
				// Clip: never write into spare capacity of a slice the tool may share.
				observation.References = append(slices.Clip(observation.References), *ref)
			}
		}
		// Populate Metadata for the prompt-assembly seam (footer is rendered
		// from this at scratchpad-build time, not appended to Data here).
		// Preserve any tool-set fields like Metadata.Stderr (kubectl).
		if observation.Metadata == nil {
			observation.Metadata = &toolcore.NBToolResponseMetadata{}
		}
		observation.Metadata.ExitStatus = toolStatusToExitCode(status)
		ms := toolExecDur.Milliseconds()
		if ms < 0 {
			ms = 0
		}
		observation.Metadata.ExecutionDurationMs = ms
		if truncated {
			observation.Metadata.Truncated = true
			observation.Metadata.OriginalLen = originalLen
			observation.Metadata.SavedOutputNote = savedOutputNote
		}
	}

	if e.toolCallbackHandler != nil {
		if approvedByRule != nil {
			if observation.AdditionalDetails == nil {
				observation.AdditionalDetails = map[string]any{}
			}
			observation.AdditionalDetails[toolcore.MetadataApprovedByRule] = approvedByRule
		}
		e.toolCallbackHandler.AfterToolCallResponse(action, observation)
	}

	if observation.Status == toolcore.NBToolResponseStatusWaiting || observation.Status == toolcore.NBToolResponseStatusWaitingForClient {
		// Metrics: record waiting
		common.MetricsToolOperationsTotal(implType, toolName, "waiting", accountID)
		common.MetricsToolLatencySeconds(implType, toolName, accountID, time.Since(start).Seconds())

		// check if it's a client tool and return specific waiting status
		if _, isClientTool := tool.(*toolcore.ClientToolWrapper); isClientTool || observation.Status == toolcore.NBToolResponseStatusWaitingForClient {
			e.ctx.GetLogger().Info("plannerexecutor: client tool call recorded, waiting for client execution", "tool", action.Tool)
			step := NBAgentPlannerToolActionStep{
				Action:      action,
				Observation: "Waiting for client execution",
				Status:      ToolStatusWaitingForClient,
			}
			finish := &NBAgentPlannerFinishAction{
				Status: ConversationStatusWaitingForClientTool,
				Data:   fmt.Sprintf("Waiting for client to execute tool: %s", action.Tool),
				AdditionalDetails: map[string]any{
					"tool_name":  action.Tool,
					"tool_input": action.ToolInput,
					"tool_id":    action.ToolID,
				},
			}
			return step, finish, nil
		}

		followUpRequest := observation.AdditionalDetails[nbToolCallAdditionalDatailsFollowupRequest].(FollowupRequest)
		if followUpRequest.AgentName == "" {
			followUpRequest.AgentName = e.agent.GetName()
		}
		if followUpRequest.AgentId == uuid.Nil {
			agentUUID, err := uuid.Parse(e.agentRequest.AgentId)
			if err == nil {
				followUpRequest.AgentId = agentUUID
			}
		}

		// CRITICAL: Ensure the followup is associated with the PARENT's tool ID (e.g. E1)
		// rather than the sub-agent's internal tool ID. This ensures that when the user
		// responds, the result is saved under the ID the planner is actually waiting for.
		followUpRequest.ToolId = action.ToolID

		step := NBAgentPlannerToolActionStep{
			Action:           action,
			Observation:      observation.Data,
			Status:           ToolStatusWaiting,
			Followup:         &followUpRequest,
			SubAgentEvidence: observation.SubAgentEvidence,
		}
		finish := &NBAgentPlannerFinishAction{
			Data:              observation.Data,
			Status:            ConversationStatusWaiting,
			Followup:          followUpRequest,
			AdditionalDetails: observation.AdditionalDetails,
		}
		return step, finish, nil
	}

	// Metrics: record outcome. Tools that report failure via
	// NBToolResponseStatusError + nil err (the MCP integration pattern)
	// were previously mis-attributed as "success" because we only
	// checked err. Use the classified status set above instead.
	metricStatus := "success"
	if observation.IsCircuitOpen {
		metricStatus = "circuit_open"
	} else if status == ToolStatusFailure && observation.IsBadInput {
		metricStatus = "fail_validation"
	} else if status == ToolStatusFailure {
		metricStatus = "fail"
	}
	common.MetricsToolOperationsTotal(implType, toolName, metricStatus, accountID)
	common.MetricsToolLatencySeconds(implType, toolName, accountID, time.Since(start).Seconds())

	result := NBAgentPlannerToolActionStep{
		Action:           action,
		Observation:      observation.Data,
		Status:           status,
		IsTerminal:       observation.IsTerminal,
		References:       observation.References,
		Metadata:         observation.Metadata,
		SubAgentEvidence: observation.SubAgentEvidence,
		IsCircuitOpen:    observation.IsCircuitOpen,
	}
	// Single generic loop-breaker: same tool returning "no progress" outcomes
	// consecutively. Replaces the previous per-error-class counters
	// (byte-identical, trivial-result, access-denied) — one detector covers
	// 403 / 503 / 429 / empty / byte-identical / anything new, using signals
	// the executor already computes (status + isTrivialObservation) plus a
	// byte-identical guard for the specific "status=success but stuck"
	// subclass (the DBInstanceIdentifier mis-typo pattern from the OG DB
	// audit). Rationale: per-class detectors don't scale — each new error
	// shape needs its own counter + notice + tests. This generic version
	// catches any current or future unproductive-response pattern by
	// construction. Tool-agnostic — same signal for shell / kubectl /
	// postgres / github / aws / gcp / az uniformly.
	if !observation.IsTerminal {
		if n := e.countConsecutiveNoProgressForTool(action, result); n >= noProgressLoopThreshold {
			result.NoProgressRepeatCount = n
			e.ctx.GetLogger().Warn("plannerexecutor: tool returned no-progress (error / empty / byte-identical to prior) consecutively this turn",
				"tool", action.Tool, "toolId", action.ToolID, "occurrences", result.NoProgressRepeatCount)
			common.MetricsToolOperationsTotal(implType, toolName, "no_progress_loop", accountID)
		}
	}

	// Cache successful results under both original and rewritten inputs
	if (status == ToolStatusSuccess || status == ToolStatusEmptyResult) && !resultCanChange {
		e.toolCallCache.Put(action.Tool, originalInput, result)
		if action.ToolInput != originalInput {
			e.toolCallCache.Put(action.Tool, action.ToolInput, result)
		}
	}

	return result, nil, nil
}

// isTrivialObservation reports whether an observation carries no findings — an empty
// body, the no-data sentinel, or an empty JSON container. Repeats of these are normal:
// a sweep across regions or namespaces where most come back empty produces the same
// `[]` over and over, and flagging that would train the planner to abandon a scan that
// is working correctly.
func isTrivialObservation(observation string) bool {
	switch strings.TrimSpace(observation) {
	case "", "[]", "{}", "null", plannerToolNoData:
		return true
	}
	return false
}

// isNoProgressStep reports whether a completed tool step advanced the
// investigation. "No progress" is intentionally broad — anything the model
// cannot productively act on:
//
//   - Explicit failure: status = ToolStatusFailure (any error class — 403,
//     404, 503, 429, invalid-flag, timeout — all covered).
//   - Structured empty: status = ToolStatusEmptyResult (the empty-envelope
//     path the executor uses when a tool returns success-with-no-rows).
//   - Trivial observation: `[]`, `{}`, `null`, "", the no-data sentinel —
//     covers the case where a tool returned success + exit 0 but the raw
//     output was empty (backup for callers that didn't tag EmptyResult).
//
// Deliberately does NOT parse error text for specific classes (denied /
// rate-limit / not-found). Per-class detection was the design that came
// before this consolidation and didn't scale — every new CLI error shape
// meant another counter, another notice, another test file. This uses only
// signals the executor already computes.
func isNoProgressStep(s NBAgentPlannerToolActionStep) bool {
	return s.Status == ToolStatusFailure ||
		s.Status == ToolStatusEmptyResult ||
		isTrivialObservation(s.Observation)
}

// countConsecutiveNoProgressForTool walks the turn's steps back-to-front
// counting consecutive same-tool no-progress outcomes. Steps for OTHER tools
// are skipped (don't break the chain — they're unrelated work). The first
// same-tool step that DID make progress breaks the chain.
//
// The current step is passed in explicitly (via `current`) because it hasn't
// been appended to e.steps yet at the call site — the caller decides whether
// to fire the notice based on the returned count INCLUDING the current step.
// Byte-identical-to-any-prior-same-tool-step also counts as no-progress
// (guards the OG DBInstanceIdentifier subclass: status=success but stuck).
//
// Once the walk crosses a genuine-progress step that happens to match the
// current observation (i.e. we're detecting a repeated-success loop), any
// steps ENTERED BEFORE THAT progress step only count if they ALSO match the
// observation. Without that guard an old failure that predated real progress
// gets retroactively absorbed into the chain, inflating the count and firing
// the loop-breaker on what is really just the second repeat of a good answer.
func (e *plannerExecutor) countConsecutiveNoProgressForTool(action NBAgentPlannerToolAction, current NBAgentPlannerToolActionStep) int {
	if !isNoProgressStep(current) && !e.matchesAnyPriorSameToolObservation(action, current.Observation) {
		return 0
	}
	n := 1 // current step
	// Flips once we've counted a "progress-but-duplicate" step; from then on
	// we only accept OLDER steps that share the same observation. Failures
	// or trivial-empties older than a matched progress step are unrelated
	// history and must not be counted.
	onlyMatchObservation := false
	for i := len(e.steps) - 1; i >= 0; i-- {
		s := e.steps[i]
		if s.Action.Tool != action.Tool {
			continue // other tool — skip, don't reset
		}
		matchesObs := !isTrivialObservation(current.Observation) && s.Observation == current.Observation
		if onlyMatchObservation {
			if matchesObs {
				n++
				continue
			}
			break
		}
		if isNoProgressStep(s) || matchesObs {
			n++
			if !isNoProgressStep(s) {
				// This step was genuine progress that happens to match the
				// current observation — future (older) steps must also match.
				onlyMatchObservation = true
			}
			continue
		}
		break // same-tool success — chain ends
	}
	return n
}

// matchesAnyPriorSameToolObservation is the byte-identical guard: returns
// true when `obs` (non-trivial) matches ANY prior same-tool step's
// observation under a DIFFERENT input, or for shell under any input: its
// repeats run again instead of coming from the turn cache. Preserves the OG DBInstanceIdentifier
// detection: status=success + non-trivial observation + repeats across
// rewritten commands = model is stuck on the same argument-level mistake.
func (e *plannerExecutor) matchesAnyPriorSameToolObservation(action NBAgentPlannerToolAction, obs string) bool {
	if isTrivialObservation(obs) {
		return false
	}
	shell := strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand)
	for _, s := range e.steps {
		if s.Action.Tool == action.Tool && (s.Action.ToolInput != action.ToolInput || shell) && s.Observation == obs {
			return true
		}
	}
	return false
}

// noProgressLoopThreshold is the CONSECUTIVE-count at which the notice
// starts firing. Set to 3 so the THIRD consecutive no-progress call is
// the first with the notice. Chosen empirically from the 7d prod loop
// distribution: the median problematic pattern hits 4-5 consecutive
// unproductive calls before the model breaks out on its own; firing at
// 3 catches the tail without noisy false positives on 1-2 turn legit
// checks ("prod + staging both empty" = 2 consecutive trivials and
// shouldn't fire).
const noProgressLoopThreshold = 3

// approvalCard is a write's approval card text, and whether the write is an option or step of a
// remediation plan (see ApprovalCardQuestion).
type approvalCard struct {
	question string
	fromPlan bool
}

func (e *plannerExecutor) followupForToolOperationConfirmation(action NBAgentPlannerToolAction, toolRequestType toolcore.ToolRequestType, confirmationKey string, card approvalCard, target *FollowupTarget, crossAccount bool) ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
	followupRequest, err := FollowupRequestForToolOperationConfirmation(e.ctx, e.agentRequest, e.agent, action, toolRequestType, confirmationKey, card.question)
	if err != nil {
		e.ctx.GetLogger().Error(logErrUnableToGenerateFup, "error", err)
		return nil, nil, err
	}
	followupRequest.Target, followupRequest.CrossAccount = target, crossAccount && target != nil
	if !card.fromPlan {
		followupRequest.Review = e.writeCardReview(action, followupRequest, confirmationKey)
	}
	followupId, err := GenerateFollowup(e.ctx, e.agentRequest, followupRequest)
	if err != nil {
		e.ctx.GetLogger().Error(logErrUnableToGenerateFup, "error", err)
		return nil, nil, err
	}
	steps := []NBAgentPlannerToolActionStep{
		{
			Action:      action,
			Observation: followupRequest.Question,
			Status:      ToolStatusWaiting,
			Followup:    &followupRequest,
		},
	}
	finish := &NBAgentPlannerFinishAction{
		Data:     followupRequest.Question,
		Status:   ConversationStatusWaiting,
		Followup: followupRequest,
		AdditionalDetails: map[string]any{
			"followupId": followupId,
		},
	}
	return steps, finish, nil
}

// selectConfigUsingLLM uses LLM to intelligently select the most appropriate config
// based on the user's original query and available configurations.
// Returns the selected config name, or empty string if the LLM is uncertain.
func (e *plannerExecutor) selectConfigUsingLLM(userQuery string, configs []toolcore.ToolConfig, toolName string) string {
	if len(configs) == 0 || userQuery == "" {
		return ""
	}

	// Build a description of available configs for the LLM
	// Include tags and non-sensitive config values to help match error logs
	var configDescriptions strings.Builder
	for i, config := range configs {
		fmt.Fprintf(&configDescriptions, "%d. **%s**", i+1, config.Name)

		// Add tags if available (e.g., environment, region, purpose)
		if len(config.Tags) > 0 {
			var tagParts []string
			for k, v := range config.Tags {
				tagParts = append(tagParts, fmt.Sprintf("%s: %s", k, v))
			}
			fmt.Fprintf(&configDescriptions, " (%s)", strings.Join(tagParts, ", "))
		}

		// Add non-sensitive config values (e.g., host, database, region)
		// Skip encrypted values for security
		var nonSensitiveValues []string
		for _, val := range config.Values {
			if !val.IsEncrypted && val.Value != "" {
				// Include values that help identify environment (host, database, region, etc.)
				// Skip sensitive fields like passwords, tokens, secrets, credentials, auth
				lowerName := strings.ToLower(val.Name)
				if !strings.Contains(lowerName, "password") &&
					!strings.Contains(lowerName, "secret") &&
					!strings.Contains(lowerName, "token") &&
					!strings.Contains(lowerName, "key") &&
					!strings.Contains(lowerName, "credential") &&
					!strings.Contains(lowerName, "auth") &&
					!strings.Contains(lowerName, "api_key") &&
					!strings.Contains(lowerName, "access") {
					nonSensitiveValues = append(nonSensitiveValues, fmt.Sprintf("%s=%s", val.Name, val.Value))
				}
			}
		}
		if len(nonSensitiveValues) > 0 {
			configDescriptions.WriteString(" [")
			configDescriptions.WriteString(strings.Join(nonSensitiveValues, ", "))
			configDescriptions.WriteString("]")
		}

		configDescriptions.WriteString("\n")
	}

	// Build context from previous tool executions
	const truncatedSuffix = " [truncated]"

	contextSteps := config.Config.LlmConfigAutoSelectionContextSteps
	maxObservationLength := config.Config.LlmConfigAutoSelectionMaxObservationLen
	var executionContext strings.Builder
	var contextInstruction string
	var headerText string
	var questionText string

	// Check if we have investigation context
	contextPart := ""
	if contextSteps > 0 && len(e.steps) > 0 {
		contextPart = " and investigation context"

		// Build investigation context
		executionContext.WriteString("\nPrevious investigation context:\n")

		stepsToProcess := e.steps
		if len(stepsToProcess) > contextSteps {
			stepsToProcess = stepsToProcess[len(stepsToProcess)-contextSteps:]
		}

		for _, step := range stepsToProcess {
			// Truncate long observations to keep context focused
			observation := step.Observation
			if len(observation) > maxObservationLength {
				observation = observation[:maxObservationLength] + truncatedSuffix
			}
			fmt.Fprintf(&executionContext, "- %s: %s\n", step.Action.Tool, observation)
		}

		contextInstruction = `- **Important**: Also, Use the investigation context to understand which environment/cluster is being investigated
- **Important**: Look for patterns like 'dev' or 'prod' in bot names, repo attempts, or deployment updates, even if indirect.
- If one environment has signals and others have none, prefer the signaled environment config.`
	} else {
		contextInstruction = ""
	}

	headerText = fmt.Sprintf("You are helping to select the appropriate configuration based on the user's input%s. The task is to identify the the correct configuration based on the context below.\n\n", contextPart)
	questionText = fmt.Sprintf("Based on the user's input%s, which configuration should be used?\n\n", contextPart)

	// Use the prompt template
	promptText := prompts.GetPrompt(
		e.ctx.GetContext(),
		prompts.PromptConfigAutoSelection,
		e.agentRequest.AccountId,
		headerText,
		userQuery,
		toolName,
		configDescriptions.String(),
		executionContext.String(),
		questionText,
		contextInstruction,
	)

	// Create LLM messages
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, promptText),
	}

	e.ctx.GetLogger().Debug("selectConfigUsingLLM: attempting LLM-based config selection",
		"tool", toolName,
		"query", userQuery,
		"configCount", len(configs))

	// Call LLM
	resp, err := llmruntime.GenerateAndTrackLLMContent(
		e.ctx,
		e.agentRequest.UserId,
		e.agentRequest.AccountId,
		e.agentRequest.ConversationId,
		e.agentRequest.MessageId,
		e.agentRequest.AgentId,
		true,
		messages,
		true, // cleanup markdown
	)

	if err != nil {
		e.ctx.GetLogger().Warn("selectConfigUsingLLM: LLM call failed", "error", err, "tool", toolName)
		return ""
	}

	if resp == nil || len(resp.Choices) == 0 {
		e.ctx.GetLogger().Warn("selectConfigUsingLLM: empty LLM response", "tool", toolName)
		return ""
	}

	// Extract and validate the response
	selectedConfig := strings.TrimSpace(resp.Choices[0].Content)
	selectedConfig = strings.Trim(selectedConfig, "\"'`") // Remove quotes if present

	// Check if LLM is uncertain
	if strings.ToUpper(selectedConfig) == "UNCERTAIN" {
		e.ctx.GetLogger().Debug("selectConfigUsingLLM: LLM indicated uncertainty", "tool", toolName)
		return ""
	}

	// Validate that the selected config exists
	for _, config := range configs {
		if config.Name == selectedConfig {
			e.ctx.GetLogger().Info("selectConfigUsingLLM: successfully selected config using LLM",
				"tool", toolName,
				"selectedConfig", selectedConfig,
				"query", userQuery)
			return selectedConfig
		}
	}

	// LLM returned a config that doesn't exist - log warning
	e.ctx.GetLogger().Warn("selectConfigUsingLLM: LLM returned non-existent config",
		"tool", toolName,
		"selectedConfig", selectedConfig,
		"availableConfigs", len(configs))
	return ""
}

func actionRequestedTarget(tool toolcore.NBTool, action NBAgentPlannerToolAction) (string, error) {
	if strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
		_, requested, err := tools.RequestedShellTargetFromInput(action.ToolInput)
		if errors.Is(err, tools.ErrAmbiguousShellTarget) {
			// For choosing a connection an ambiguous script names none; writes
			// are refused later by shellWriteTarget, reads run per invocation.
			return "", nil
		}
		return requested, err
	}
	if tool == nil {
		return "", nil
	}
	if scoped, ok := tool.(toolcore.PerCallTargetTool); ok {
		return scoped.RequestedTarget(action.ToolInput)
	}
	return "", nil
}

// followupForMultipleToolConfigs resolves which configured integration a tool should
// run against, and is serialised per executor.
//
// It reads and writes agentRequest.QueryConfig's maps down every branch while running
// concurrently for each action in a parallel batch, which killed the process outright:
// two gcloud_execute actions in one batch both took the single-config branch and wrote
// the same key, and the Go runtime aborts on a concurrent map write.
//
// The resolution body holds the lock rather than each write, because the "already
// resolved, nothing to do" early return below is only correct if a second caller for the
// same tool observes the first caller's decision. Serialising also stops two actions
// paying for the same LLM-based resolution. The cost is that two actions needing LLM
// resolution for different tools now wait for each other; that path is rare (it needs a
// tool with several configs and no prior choice) and the duplicate work it avoids is
// worth more than the overlap.
//
// Listing the candidates stays outside the lock: it is read-only, cached, and can hit the
// database, so serialising it would buy nothing and cost every action the same wait.
func (e *plannerExecutor) followupForMultipleToolConfigs(tool toolcore.NBTool, action NBAgentPlannerToolAction) ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
	if tool == nil {
		return nil, nil, fmt.Errorf("tool is nil")
	}
	// A delegated child with a concrete per-call target does not need the
	// conversation's config chooser. Resolve the same effective input used at
	// dispatch, including an inherited default, before considering followups.
	if e.agentRequest.QueryConfig.DelegatedTarget != nil {
		inputTool := tool
		if strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
			inputTool = tools.ShellTool{}
		}
		prepared, err := prepareDelegatedActionInput(inputTool, e.agentRequest.QueryConfig.DelegatedTarget, e.agentRequest.AccountId, action)
		if err != nil {
			return []NBAgentPlannerToolActionStep{
				{
					Action:      action,
					Observation: err.Error(),
					Status:      ToolStatusFailure,
				},
			}, nil, nil
		}
		if strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand) {
			owner, requested, err := tools.RequestedShellTargetFromInput(prepared.ToolInput)
			if errors.Is(err, tools.ErrAmbiguousShellTarget) {
				err = nil // same as actionRequestedTarget: not a reason to fail a read
			}
			if err != nil {
				return []NBAgentPlannerToolActionStep{
					{
						Action:      action,
						Observation: err.Error(),
						Status:      ToolStatusFailure,
					},
				}, nil, nil
			}
			if owner == tool.Name() && requested != "" {
				return nil, nil, nil
			}
		} else if scoped, ok := tool.(toolcore.PerCallTargetTool); ok {
			requested, err := scoped.RequestedTarget(prepared.ToolInput)
			if err != nil {
				return []NBAgentPlannerToolActionStep{
					{
						Action:      action,
						Observation: err.Error(),
						Status:      ToolStatusFailure,
					},
				}, nil, nil
			}
			if requested != "" {
				return nil, nil, nil
			}
		}
		action = prepared
	}

	// An integration tool's call about another account runs against one of
	// the target's integrations, picked by ResolveToolCallTarget; the
	// conversation's own integrations are not a choice for it.
	if tools.IsTargetedIntegrationTool(e.ctx, tool) && tools.CallHasTarget(action.ToolInput, e.agentRequest.QueryConfig.DelegatedTarget, e.agentRequest.AccountId) {
		return e.followupForTargetIntegration(tool, action)
	}

	// If the action explicitly named a target, resolve it with the tenant list
	// filtered by read access. An explicit target must never fall back to an account picker.
	if requested, reqErr := actionRequestedTarget(tool, action); reqErr != nil {
		return []NBAgentPlannerToolActionStep{
			{
				Action:      action,
				Observation: reqErr.Error(),
				Status:      ToolStatusFailure,
			},
		}, nil, nil
	} else if requested != "" {
		if _, resolveErr := tools.ResolveRequestedTarget(e.ctx, e.agentRequest.AccountId, tool.Name(), toolcore.ToolConfig{}, requested); resolveErr != nil {
			return []NBAgentPlannerToolActionStep{
				{
					Action:      action,
					Observation: resolveErr.Error(),
					Status:      ToolStatusFailure,
				},
			}, nil, nil
		}
		return nil, nil, nil
	}
	// Get available configs for the tool
	allConfigs, err := toolcore.ListToolConfigs(e.ctx, e.agentRequest.AccountId, tool)
	useAccount := e.agentRequest.AccountId
	if target := e.agentRequest.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		useAccount = target.AccountID
	}
	configs := allConfigs
	if err == nil {
		// A bee's run chooses only among the entries it may use.
		configs, err = toolcore.UsableToolConfigs(e.ctx, useAccount, tool, allConfigs)
	}
	shellTarget := strings.EqualFold(action.Tool, toolcore.ToolExecuteShellCommand)
	if shellTarget {
		configs, err = tools.ShellTargetConfigs(e.ctx, e.agentRequest.AccountId, tool)
	}
	if err != nil {
		e.ctx.GetLogger().Error("plannerexecutor: unable to list tool configs", "tool", tool.Name(), "error", err)
		return nil, nil, nil
	}

	// If there are no configs, return an error step so the agent can inform the user
	if len(configs) == 0 {
		if shellTarget {
			tenantTargets, err := tools.ListAccountTargets(e.ctx, e.agentRequest.AccountId, tool.Name())
			if err != nil {
				e.ctx.GetLogger().Error("plannerexecutor: unable to list tenant account targets", "tool", tool.Name(), "error", err)
				return []NBAgentPlannerToolActionStep{
					{
						Action:      action,
						Observation: fmt.Sprintf("Failed to list available accounts: %v", err),
						Status:      ToolStatusFailure,
					},
				}, nil, nil
			}
			if len(tenantTargets) > 0 {
				hint := e.resolvedToolConfig(tool.Name())
				if hint != "" {
					for _, t := range tenantTargets {
						if strings.EqualFold(t.Name, hint) {
							return nil, nil, nil
						}
					}
					return []NBAgentPlannerToolActionStep{
						{
							Action:      action,
							Observation: fmt.Sprintf("shell: selected %s configuration is unavailable or unauthorized", tool.Name()),
							Status:      ToolStatusFailure,
						},
					}, nil, nil
				}
				targetNames := make([]string, 0, len(tenantTargets))
				for _, t := range tenantTargets {
					targetNames = append(targetNames, t.Name)
				}
				slices.Sort(targetNames)
				noun, howTo := tools.ShellTargetHint(tool.Name())
				errMsg := fmt.Sprintf("No %s is set for this conversation, so name one: %s. Available %ss: %s.", noun, howTo, noun, strings.Join(targetNames, ", "))
				if _, _, err := tools.RequestedShellTargetFromInput(action.ToolInput); errors.Is(err, tools.ErrAmbiguousShellTarget) {
					// The script did name targets, but not in a form one approval
					// can cover (several values, a shell variable, inside $(...)).
					errMsg = fmt.Sprintf("No %s is set for this conversation, and this script names its %ss in a way that can't be tied to one (several values, a shell variable, or inside another command). Run each of those commands as its own call and %s. Available %ss: %s.", noun, noun, howTo, noun, strings.Join(targetNames, ", "))
				}
				return []NBAgentPlannerToolActionStep{
					{
						Action:      action,
						Observation: errMsg,
						Status:      ToolStatusFailure,
					},
				}, nil, nil
			}
		}
		errMsg := fmt.Sprintf("Tool %s requires configuration (e.g., an integration) but none has been set up for this account. Please configure the integration first.", tool.Name())
		if denied := toolcore.NoUsableIntegrationMessage(e.ctx, useAccount, tool, allConfigs); !shellTarget && denied != "" {
			errMsg = denied
		}
		return []NBAgentPlannerToolActionStep{
			{
				Action:      action,
				Observation: errMsg,
				Status:      ToolStatusFailure,
			},
		}, nil, nil
	}

	// Everything below reads or writes the shared QueryConfig maps.
	e.configMu.Lock()
	defer e.configMu.Unlock()

	if shellTarget {
		hint := e.agentRequest.QueryConfig.ToolConfigs[tool.Name()]
		if hint != "" {
			valid := false
			for _, c := range configs {
				if strings.EqualFold(c.Name, hint) {
					valid = true
				}
			}
			if !valid {
				return nil, nil, fmt.Errorf("shell: selected %s configuration is unavailable or unauthorized", tool.Name())
			}
		}
		if len(configs) == 1 && hint == "" {
			if e.agentRequest.QueryConfig.ToolConfigs == nil {
				e.agentRequest.QueryConfig.ToolConfigs = map[string]string{}
			}
			e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = configs[0].Name
			if err := GetConversationDao().UpdateConversationMessageConfig(e.agentRequest.MessageId, e.agentRequest.QueryConfig); err != nil {
				return nil, nil, err
			}
		}
	}

	// If there's exactly one config, no need to ask the user — it will be auto-selected.
	// Recorded so the transcript distinguishes "only one candidate existed" from a
	// choice that was actually made: a single configured database is still the wrong
	// one when the alert is about a database that has no integration at all.
	if len(configs) == 1 {
		e.agentRequest.QueryConfig.ToolConfigs = ensureToolConfigs(e.agentRequest.QueryConfig.ToolConfigs)
		e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = configs[0].Name
		recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "sole_config")
		return nil, nil, nil
	}

	// Config already specified, no need to ask
	if e.agentRequest.QueryConfig.ToolConfigs != nil {
		if val := e.agentRequest.QueryConfig.ToolConfigs[tool.Name()]; val != "" {
			return nil, nil, nil
		}
	}

	// Use the original user query for config selection. Sub-agents receive a
	// planner-rewritten query (e.g. "List all EC2 instances") which strips user
	// hints like "(dev-aws)". The original query is preserved in QueryConfig
	// and propagated automatically to sub-agents.
	originalUserQuery := e.agentRequest.QueryConfig.OriginalUserQuery
	if originalUserQuery == "" {
		originalUserQuery = e.agentRequest.Query
	}
	if originalUserQuery != e.agentRequest.Query {
		e.ctx.GetLogger().Info("plannerexecutor: using original user query for config selection",
			"tool", tool.Name(), "originalQuery", originalUserQuery, "agentQuery", e.agentRequest.Query)
	}

	// persistResolvedConfigAsync writes the resolved config to message_config in the
	// background so it survives mid-execution crashes and is available on resumption.
	// Deep-copies maps to avoid races with subsequent steps modifying the same QueryConfig.
	persistResolvedConfigAsync := func() {
		messageId := e.agentRequest.MessageId
		queryConfig := e.agentRequest.QueryConfig // value copy of struct

		// Deep-copy map fields to prevent concurrent map read/write with later steps
		if len(queryConfig.ToolConfigs) > 0 {
			tc := make(map[string]string, len(queryConfig.ToolConfigs))
			for k, v := range queryConfig.ToolConfigs {
				tc[k] = v
			}
			queryConfig.ToolConfigs = tc
		}
		if len(queryConfig.ToolConfigMetadata) > 0 {
			md := make(map[string]any, len(queryConfig.ToolConfigMetadata))
			for k, v := range queryConfig.ToolConfigMetadata {
				md[k] = v
			}
			queryConfig.ToolConfigMetadata = md
		}

		// Without a conversation store (no database) there is nothing to save
		// to, and a nil store in this goroutine would crash the process.
		dao := GetConversationDao()
		if dao == nil {
			slog.Warn("plannerexecutor: no conversation store; resolved config not persisted", "message_id", messageId)
			return
		}
		go func() {
			if err := dao.UpdateConversationMessageConfig(messageId, queryConfig); err != nil {
				slog.Warn("plannerexecutor: failed to persist resolved config", "error", err, "message_id", messageId)
			}
		}()
	}

	// Strategy 3.1: Let the tool narrow the candidate list based on query context
	// before any resolution strategies run. This is important for tools whose
	// ConfigSource returns a superset (e.g. ticket_master_v2 + ToolConfigSourceTicketAll
	// returns every ticket integration, but a query like "list jira tickets" should
	// only see Jira configs — including in the fallback follow-up prompt).
	if filterer, ok := tool.(toolcore.NBToolConfigsFilter); ok {
		toolContext := toolcore.NewNbToolContext(e.ctx, tool, e.agentRequest.AccountId, e.agentRequest.UserId, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AgentId, originalUserQuery, nil, e.agentRequest.QueryContext, e.agentRequest.QueryConfig, action.ToolID, string(e.agentRequest.ConversationSource))
		filtered := filterer.FilterConfigs(toolContext, configs)
		if len(filtered) > 0 && len(filtered) < len(configs) {
			e.ctx.GetLogger().Info("plannerexecutor: narrowed tool configs via FilterConfigs",
				"tool", tool.Name(), "before", len(configs), "after", len(filtered))
			configs = filtered
			// If narrowed to exactly one, auto-select it and skip the remaining
			// strategies + follow-up prompt entirely.
			if len(configs) == 1 {
				if e.agentRequest.QueryConfig.ToolConfigs == nil {
					e.agentRequest.QueryConfig.ToolConfigs = make(map[string]string)
				}
				e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = configs[0].Name
				recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "query_filter")
				e.ctx.GetLogger().Info("plannerexecutor: resolved tool config via FilterConfigs",
					"tool", tool.Name(), "config", configs[0].Name)
				persistResolvedConfigAsync()
				return nil, nil, nil
			}
		}
	}

	// Strategy 3.4: an integration tool's call names its connection with
	// `instance`. Exact names only, so it is as safe unattended as a pick.
	if tools.IsTargetedIntegrationTool(e.ctx, tool) {
		if named, ok := tools.IntegrationNamedIn(configs, toolcore.ParseNBToolCallRequestFromInput(action.ToolInput)); ok {
			if e.agentRequest.QueryConfig.ToolConfigs == nil {
				e.agentRequest.QueryConfig.ToolConfigs = make(map[string]string)
			}
			e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = named.Name
			recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "explicit_instance")
			e.ctx.GetLogger().Info("plannerexecutor: resolved tool config via the call's instance", "tool", tool.Name(), "config", named.Name)
			persistResolvedConfigAsync()
			return nil, nil, nil
		}
	}

	// Strategy 3.5: Check if the user explicitly named a config or ID in their query
	// This has highest priority because it's the most direct expression of user intent
	// Try with original user query first (has hints like "dev-aws"), then fall back to agent query
	for _, query := range uniqueQueries(originalUserQuery, e.agentRequest.Query) {
		matched := findConfigInQuery(query, configs)
		if matched != nil {
			if e.agentRequest.QueryConfig.ToolConfigs == nil {
				e.agentRequest.QueryConfig.ToolConfigs = make(map[string]string)
			}
			e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = matched.Name
			recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "explicit_name_match")
			e.ctx.GetLogger().Info("plannerexecutor: resolved tool config via explicit match in query",
				"tool", tool.Name(), "config", matched.Name, "matchedQuery", query)
			persistResolvedConfigAsync()
			return nil, nil, nil
		}
	}

	// If the tool can identify its own config, try to resolve it
	if configIdentifier, ok := tool.(toolcore.NBToolConfigIdentifier); ok {
		// Use the original user query for config identification — it contains natural-language
		// hints (e.g. "dev-pg") that IdentifyConfig's keyword matching can pick up.
		// Fall back to action.ToolInput for cases where the LLM-generated tool arguments
		// carry more specific info (e.g. explicit "instance" field in JSON args).
		toolContext := toolcore.NewNbToolContext(e.ctx, tool, e.agentRequest.AccountId, e.agentRequest.UserId, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AgentId, originalUserQuery, nil, e.agentRequest.QueryContext, e.agentRequest.QueryConfig, action.ToolID, string(e.agentRequest.ConversationSource))
		toolContext.SessionId = e.agentRequest.SessionId
		toolContext.OriginalQueryFromUser = e.agentRequest.OriginalQueryFromUser

		request := toolcore.NBToolCallRequest{Command: action.ToolInput}

		// An unattended run does not consult the tool's own identification. Its
		// first rung tests an explicit instance argument against the config's host,
		// but hosts hold addresses (10.14.128.5), not names, so it cannot match a
		// resource name; the rungs below it infer a target by scanning the query for
		// "dev"/"prod"/"qa", and for an investigation that query is a ~28k-character
		// generated prompt where 192 of 244 contain both. Named-config matching
		// earlier in this function still applies.
		var identifiedConfig toolcore.ToolConfig
		var err error
		if toolContext.HasLiveUser() {
			identifiedConfig, err = configIdentifier.IdentifyConfig(toolContext, request, configs)
		}
		if errors.Is(err, toolcore.ErrNoMatchingConfig) {
			// Configs exist but none is the system this question is about. Falling
			// through would hand the agent one of them; it would then answer with
			// real numbers from the wrong system and nothing downstream could tell.
			e.ctx.GetLogger().Info("plannerexecutor: no configured target matches the subject", "tool", tool.Name(), "error", err)
			return []NBAgentPlannerToolActionStep{
				{
					Action:      action,
					Observation: err.Error(),
					Status:      ToolStatusFailure,
				},
			}, nil, nil
		}
		if err != nil {
			e.ctx.GetLogger().Error("plannerexecutor: IdentifyConfig failed", "tool", tool.Name(), "error", err)
		}

		// Fallback: retry with action.ToolInput if original user query didn't resolve
		if toolContext.HasLiveUser() && identifiedConfig.Name == "" && action.ToolInput != "" && action.ToolInput != originalUserQuery {
			toolContext.Query = action.ToolInput
			identifiedConfig, err = configIdentifier.IdentifyConfig(toolContext, request, configs)
			if err != nil {
				e.ctx.GetLogger().Error("plannerexecutor: IdentifyConfig failed with tool input fallback", "tool", tool.Name(), "error", err)
			}
		}

		// Nothing named the target: not the subject, and not the tool's own
		// arguments. For an unattended run stop here rather than inferring one
		// from prose — a wrong target answers with real numbers from the wrong
		// system. A live user still gets the remaining strategies, and anyone
		// can name the target explicitly.
		if identifiedConfig.Name == "" && !toolContext.HasLiveUser() && subjectOfRequest(toolContext) != "" {
			return []NBAgentPlannerToolActionStep{
				{
					Action:      action,
					Observation: unresolvedTargetMessage(e.ctx, tool, e.agentRequest.AccountId, toolContext),
					Status:      ToolStatusFailure,
				},
			}, nil, nil
		}

		if identifiedConfig.Name != "" {
			if e.agentRequest.QueryConfig.ToolConfigs == nil {
				e.agentRequest.QueryConfig.ToolConfigs = make(map[string]string)
			}
			e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = identifiedConfig.Name

			// The tool's own IdentifyConfig resolved it. Which rung inside the tool
			// did so (the instance argument, a host pattern, or a keyword scan of
			// the query text) is not visible here — labelling it "keyword_matching"
			// hid exactly the distinction we need to measure.
			recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "tool_identify")

			e.ctx.GetLogger().Info("plannerexecutor: resolved tool config using IdentifyConfig", "tool", tool.Name(), "config", identifiedConfig.Name)
			persistResolvedConfigAsync()
			return nil, nil, nil
		}
	}

	// Strategy 4: Try LLM-based config selection for complex queries (if enabled)
	// This handles scenarios where keyword matching fails but the query still provides enough context
	if config.Config.LlmConfigAutoSelectionEnabled && originalUserQuery != "" {
		selectedConfigName := e.selectConfigUsingLLM(originalUserQuery, configs, tool.Name())
		if selectedConfigName != "" {
			// LLM successfully selected a config
			if e.agentRequest.QueryConfig.ToolConfigs == nil {
				e.agentRequest.QueryConfig.ToolConfigs = make(map[string]string)
			}
			e.agentRequest.QueryConfig.ToolConfigs[tool.Name()] = selectedConfigName

			recordConfigSelectionStrategy(&e.agentRequest.QueryConfig, tool.Name(), "llm_based")

			e.ctx.GetLogger().Info("plannerexecutor: resolved tool config using LLM-based selection",
				"tool", tool.Name(),
				"config", selectedConfigName,
				"strategy", "llm_based")
			persistResolvedConfigAsync()
			return nil, nil, nil
		}
	} else if !config.Config.LlmConfigAutoSelectionEnabled {
		e.ctx.GetLogger().Debug("plannerexecutor: LLM config auto-selection disabled via feature flag",
			"tool", tool.Name())
	}

	// Fallback to existing logic: ask the user to choose
	var followupRequest FollowupRequest
	if shellTarget {
		options := make([]string, 0, len(configs))
		for _, c := range configs {
			options = append(options, c.Name)
		}
		followupRequest = FollowupRequest{
			Question:     fmt.Sprintf("Select the account for %s:", tool.Name()),
			FollowupType: FollowupTypeToolConfig, FollowupOptions: options,
			AgentName: e.agent.GetName(), AgentId: uuid.MustParse(e.agentRequest.AgentId),
			ToolName: tool.Name(), ToolId: action.ToolID,
		}
	} else {
		followupRequest, err = FollowupRequestForMultipleToolConfigs(e.ctx, e.agentRequest, e.agent, action)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(followupRequest.Question) > 0 && IsUnattendedRun(e.ctx) {
		e.ctx.GetLogger().Info("plannerexecutor: configuration choice not asked, nobody to answer", "tool", tool.Name(), "options", len(followupRequest.FollowupOptions), "read_only", IsReadOnlyRun(e.ctx))
		return []NBAgentPlannerToolActionStep{{
			Action:      action,
			Observation: choiceNotAsked(e.ctx, "configuration of "+tool.Name(), followupRequest.FollowupOptions),
			Status:      ToolStatusFailure,
		}}, nil, nil
	}
	if len(followupRequest.Question) > 0 {
		followupId, err := GenerateFollowup(e.ctx, e.agentRequest, followupRequest)
		if err != nil {
			e.ctx.GetLogger().Error(logErrUnableToGenerateFup, "error", err)
			return nil, nil, err
		}
		steps := []NBAgentPlannerToolActionStep{
			{
				Action:      action,
				Observation: followupRequest.Question,
				Status:      ToolStatusWaiting,
				Followup:    &followupRequest,
			},
		}
		finish := &NBAgentPlannerFinishAction{
			Data:     followupRequest.Question,
			Status:   ConversationStatusWaiting,
			Followup: followupRequest,
			AdditionalDetails: map[string]any{
				"followupId": followupId,
			},
		}
		return steps, finish, nil
	}
	return nil, nil, nil
}

// followupForTargetIntegration asks the user to pick among another account's
// integrations when a call about that account names none and it has several:
// the same question the conversation's own account gets, for the target's
// integrations. One, none, a named one or an earlier pick is left to
// ResolveToolCallTarget, which also refuses a name shared by two.
func (e *plannerExecutor) followupForTargetIntegration(tool toolcore.NBTool, action NBAgentPlannerToolAction) ([]NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, error) {
	request := toolcore.NBToolCallRequest{Command: action.ToolInput}
	if tools.RequestedInstance(request) != "" {
		return nil, nil, nil
	}
	callCtx := toolcore.NbToolContext{Ctx: e.ctx, AccountId: e.agentRequest.AccountId, QueryConfig: e.agentRequest.QueryConfig}
	target, account, err := tools.ResolveObservabilityTarget(callCtx, request)
	if err != nil || target == nil || account == "" || account == e.agentRequest.AccountId {
		return nil, nil, nil // refused or not another account: the resolver says why
	}
	key := tools.TargetIntegrationChoiceKey(tool.Name(), account)
	if e.resolvedToolConfig(key) != "" {
		return nil, nil, nil
	}
	configs, err := toolcore.ListToolConfigs(e.ctx, account, tool)
	if err == nil {
		configs, err = toolcore.UsableToolConfigs(e.ctx, account, tool, configs)
	}
	if err != nil {
		return nil, nil, nil
	}
	names := tools.UniqueConfigNames(configs)
	if len(names) < 2 {
		return nil, nil, nil
	}
	if IsUnattendedRun(e.ctx) {
		e.ctx.GetLogger().Info("plannerexecutor: target integration choice not asked, nobody to answer", "tool", tool.Name(), "options", len(names), "read_only", IsReadOnlyRun(e.ctx))
		return []NBAgentPlannerToolActionStep{{
			Action:      action,
			Observation: choiceNotAsked(e.ctx, fmt.Sprintf("%s integration for %s %s", tool.Name(), target.Kind(), target.Name), names),
			Status:      ToolStatusFailure,
		}}, nil, nil
	}
	followupRequest := FollowupRequest{
		Question:        fmt.Sprintf("%s %s has several integrations for %s. Which one should be used?", target.Kind(), target.Name, tool.Name()),
		FollowupType:    FollowupTypeToolConfig,
		FollowupOptions: names,
		AgentName:       e.agent.GetName(),
		AgentId:         uuid.MustParse(e.agentRequest.AgentId),
		ToolName:        key,
		ToolId:          action.ToolID,
	}
	followupId, err := GenerateFollowup(e.ctx, e.agentRequest, followupRequest)
	if err != nil {
		e.ctx.GetLogger().Error(logErrUnableToGenerateFup, "error", err)
		return nil, nil, err
	}
	return []NBAgentPlannerToolActionStep{{
		Action:      action,
		Observation: followupRequest.Question,
		Status:      ToolStatusWaiting,
		Followup:    &followupRequest,
	}}, &NBAgentPlannerFinishAction{
		Data:              followupRequest.Question,
		Status:            ConversationStatusWaiting,
		Followup:          followupRequest,
		AdditionalDetails: map[string]any{"followupId": followupId},
	}, nil
}

// isToolConfigResolved checks whether any tool config or project selection was just
// resolved in ToolConfigs. The action.Tool might be different from the configurable tool
// (e.g. action.Tool="ask_clarification" but config stored under "ticket_master_v2"),
// so we check both the action's tool name and all keys in ToolConfigs.
func isToolConfigResolved(toolConfigs map[string]string, toolName string) bool {
	if len(toolConfigs) == 0 {
		return false
	}
	// Direct match: action's tool name
	if toolConfigs[toolName] != "" {
		return true
	}
	// Broader check: any tool_config entry exists (covers cases where
	// the action tool differs from the configurable tool, e.g. ask_clarification
	// was the stored action but the config was resolved for ticket_master_v2).
	for range toolConfigs {
		return true
	}
	return false
}

// approvedByPerson reports whether the request answering a write approval
// belongs to a person: a user id that is neither empty nor the system user.
func approvedByPerson(ctx *security.RequestContext) bool {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return false
	}
	userId := strings.TrimSpace(ctx.GetSecurityContext().GetUserId())
	return userId != "" && userId != security.GetSystemUserId()
}

// readOnlyTenantObservation is the refusal for a read-only tenant's write. A
// read-only run on that tenant keeps its own guidance and repeat count.
func (e *plannerExecutor) readOnlyTenantObservation(requestType toolcore.ToolRequestType) string {
	if IsReadOnlyRun(e.ctx) {
		return readOnlyRefusal(requestType, e.countReadOnlyRefusal())
	}
	return readOnlyTenantRefusal(requestType)
}

// countReadOnlyRefusal records one more write refused in this read-only run
// and returns the total so far.
func (e *plannerExecutor) countReadOnlyRefusal() int {
	e.readOnlyMu.Lock()
	defer e.readOnlyMu.Unlock()
	e.readOnlyRefusals++
	return e.readOnlyRefusals
}

// isToolConfirmationApproved reports whether a write-confirmation for toolName was
// answered affirmatively (ok/yes/true), mirroring the doAction gate; "no" returns false.
func isToolConfirmationApproved(confirmations map[string]string, toolName string) bool {
	v, ok := confirmations[toolName]
	if !ok {
		canonicalToolName := toolcore.ResolveNBToolAlias(toolName)
		for k, val := range confirmations {
			if strings.EqualFold(toolcore.ResolveNBToolAlias(k), canonicalToolName) {
				v = val
				ok = true
				break
			}
		}
	}
	if !ok {
		return false
	}
	return slices.Contains([]string{"ok", "yes", "true"}, strings.ToLower(strings.TrimSpace(v)))
}

// isChildAgentCompleted returns true iff the parent's tool_call row for
// (conversationId, parentAgentId, toolId) has a child_agent_id whose own
// llm_conversation_agent row has terminated (SUCCESS or FAILED). A FAILED
// child is also considered "completed" for re-dispatch avoidance — we want
// the parent to see the failure observation, not re-invoke the sub-agent
// which would create a fresh run and potentially a duplicate followup.
// Used during parent resume (#28141).
// childOutcome summarizes a sub-agent's terminal state for the parent's
// WAITING-tool-call fallback path (see the bubble-up site in executeAgentPlanner).
type childOutcome struct {
	// completed is true when the child reached a terminal state (success or fail).
	completed bool
	// status is the lowercase terminal status: "success" or "fail".
	// Empty when the child has no row or is not yet terminal.
	status string
	// response is the observation to surface to the parent. Never empty —
	// an empty response would cause the parent to re-dispatch the
	// sub-agent (observed as the duplicate-followup loop in #28141).
	response string
}

// getChildAgentOutcome consolidates the three previously-separate helpers
// (isChildAgentCompleted, childAgentTerminalStatus, getChildAgentResponse)
// into a single call site. Each helper did the same two DB lookups --
// GetConversationToolCallChildAgentId and ListConversationAgents --
// so invoking all three sequentially produced 6 queries where 2 suffice.
//
// The caller is executeAgentPlanner's WAITING-tool-call fallback that
// handles the case where the parent's tool_call is still WAITING but the
// sub-agent itself has terminated via its own followup resume.
func getChildAgentOutcome(conversationId, parentAgentId, toolId string) childOutcome {
	dao := GetConversationDao()
	childAgentId := dao.GetConversationToolCallChildAgentId(conversationId, parentAgentId, toolId)
	if childAgentId == "" {
		return childOutcome{response: "Sub-agent completed but no response recorded."}
	}
	childAgents, err := dao.ListConversationAgents("", childAgentId)
	if err != nil || len(childAgents) == 0 {
		return childOutcome{response: "Sub-agent completed but record could not be loaded."}
	}
	child := childAgents[0]
	status := strings.ToLower(string(child.Status))
	terminal := status == string(AgentExecutionStatusSuccess) || status == string(AgentExecutionStatusFail)

	// Build the response observation.
	resp := ""
	if child.Response != nil && *child.Response != "" {
		resp = *child.Response
	} else if status == string(AgentExecutionStatusFail) {
		resp = fmt.Sprintf("Sub-agent %q failed without a response.", child.AgentName)
	} else {
		resp = fmt.Sprintf("Sub-agent %q completed without producing a response.", child.AgentName)
	}

	out := childOutcome{completed: terminal, response: resp}
	if terminal {
		out.status = status
	}
	return out
}

// lookupChildOutcomeIfWaiting gates the getChildAgentOutcome DB fetch on the
// tool's WAITING status. Without this gate, the outcome fetch (two queries)
// ran for every tool during resumption — including COMPLETED and fresh tools
// that have no sub-agent to consult — needlessly increasing DB load.
// Returns (outcome, true) only when the tool is WAITING AND the child has
// reached a terminal state. In every other case returns ok=false so callers
// can fall through to normal dispatch.
func lookupChildOutcomeIfWaiting(conversationId, parentAgentId, toolId string, toolStatus toolcore.NBToolResponseStatus) (childOutcome, bool) {
	if !strings.EqualFold(string(toolStatus), string(toolcore.NBToolResponseStatusWaiting)) {
		return childOutcome{}, false
	}
	out := getChildAgentOutcome(conversationId, parentAgentId, toolId)
	if !out.completed {
		return childOutcome{}, false
	}
	return out, true
}

func (e *plannerExecutor) GetToolInvocations() []ToolInvocation {
	invocations := []ToolInvocation{}
	for _, step := range e.steps {
		// Skip WAITING stubs — their observation is the
		// confirmation/clarification prompt text, not a tool result.
		// Surfacing them to the summarizer LLM gets read as a tool failure
		// ("the tool's configuration could not be resolved"). Normally
		// Unmarshal strips these on resume; this is a safety net for any
		// path that calls GetToolInvocations mid-flight.
		if step.Status == ToolStatusWaiting {
			continue
		}
		call := step.Action
		response := step.Observation

		invocations = append(invocations, ToolInvocation{
			Call: llms.ToolCall{
				ID:   call.ToolID,
				Type: "function",
				FunctionCall: &llms.FunctionCall{
					Name:      call.Tool,
					Arguments: call.ToolInput,
				},
			},
			Response: llms.ToolCallResponse{
				ToolCallID: call.ToolID,
				Name:       call.Tool,
				Content:    response,
			},
			Log:          call.Log,
			References:   step.References,
			Failed:       step.Status == ToolStatusFailure,
			DisplayID:    call.DisplayID,
			SourceToolID: call.SourceToolID,
		})
	}

	return invocations
}

func (e *plannerExecutor) Marshal() ([]byte, error) {
	plannerState, err := e.agentPlanner.Marshal()
	if err != nil {
		e.ctx.GetLogger().Error("plannerexecutor: failed to marshal agent planner state", "error", err)
	}

	data := map[string]any{
		"steps":            e.steps,
		"maxIterations":    e.maxIterations,
		"currentIteration": e.currentIteration,
		"stepKeys":         e.stepKeys,
		"retriedInPlaceAt": e.retriedInPlaceAt,
		"currentAction":    e.currentAction,
		"plannerState":     plannerState,
	}
	jsonBytes, err := common.MarshalJson(data)
	if err != nil {
		return nil, err
	}
	return jsonBytes, nil
}

func (e *plannerExecutor) Unmarshal(previousState []byte) error {
	var dataMap map[string]any
	err := common.UnmarshalJson(previousState, &dataMap)
	if err != nil {
		return fmt.Errorf("failed to unmarshal planner executor data: %w", err)
	}

	if plannerStateRaw, ok := dataMap["plannerState"]; ok && plannerStateRaw != nil {
		var plannerStateBytes []byte
		if str, ok := plannerStateRaw.(string); ok {
			// common.MarshalJson base64 encodes the []byte
			var err error
			plannerStateBytes, err = base64.StdEncoding.DecodeString(str)
			if err != nil {
				e.ctx.GetLogger().Error("plannerexecutor: failed to decode base64 planner state", "error", err)
				// Fallback to raw bytes cast in case it wasn't actually base64
				plannerStateBytes = []byte(str)
			}
		} else if b, ok := plannerStateRaw.([]byte); ok {
			plannerStateBytes = b
		}

		if len(plannerStateBytes) > 0 {
			err := e.agentPlanner.Unmarshal(plannerStateBytes)
			if err != nil {
				e.ctx.GetLogger().Error("plannerexecutor: failed to unmarshal agent planner state", "error", err)
			}
		}
	}

	// Helper to get value from map with robust key lookup (case-insensitive, snake_case, and planner aliases)
	getVal := func(m map[string]any, key string) any {
		if v, ok := m[key]; ok {
			return v
		}
		lowerKey := strings.ToLower(key)
		if v, ok := m[lowerKey]; ok {
			return v
		}

		// Handle snake_case variants for common fields
		switch lowerKey {
		case "toolid":
			if v, ok := m["tool_id"]; ok {
				return v
			}
			if v, ok := m["id"]; ok { // Planner alias
				return v
			}
		case "toolinput":
			if v, ok := m["tool_input"]; ok {
				return v
			}
			if v, ok := m["query"]; ok { // Planner alias
				return v
			}
		case "log":
			if v, ok := m["reason"]; ok { // Planner alias
				return v
			}
			if v, ok := m["plan"]; ok { // Legacy planner alias
				return v
			}
		case "isterminal":
			if v, ok := m["is_terminal"]; ok {
				return v
			}
		case "expected_response":
			if v, ok := m["expected_response"]; ok {
				return v
			}
		case "allowed_responses":
			if v, ok := m["allowed_responses"]; ok {
				return v
			}
		case "followup":
			if v, ok := m["followup"]; ok {
				return v
			}
		}

		return nil
	}

	// Unmarshal steps
	if stepsData, ok := dataMap["steps"].([]any); ok {
		for _, stepData := range stepsData {
			stepMap, ok := stepData.(map[string]any)
			if !ok {
				return errors.New("invalid step data format")
			}

			// Handle both "Action" (legacy) and "action" (new)
			actionRaw := getVal(stepMap, "Action")
			actionData, ok := actionRaw.(map[string]any)
			if !ok {
				return errors.New("invalid step data format action")
			}

			// Ensure default values for optional fields if missing
			logValue := ""
			if logVal, ok := getVal(actionData, "Log").(string); ok {
				logValue = logVal
			}

			var dependencies []string
			if depVal, ok := getVal(actionData, "Dependency").([]any); ok {
				for _, d := range depVal {
					if depStr, ok := d.(string); ok {
						dependencies = append(dependencies, depStr)
					}
				}
			}

			// Unmarshal Condition
			var actionCondition NBAgentPlannerToolActionCondition
			condRaw := getVal(actionData, "Condition")
			if condRaw != nil {
				if condMap, ok := condRaw.(map[string]any); ok {
					if exprVal, exprOk := getVal(condMap, "Expression").(string); exprOk {
						actionCondition.Expression = exprVal
					}
					if promptVal, promptOk := getVal(condMap, "Prompt").(string); promptOk {
						actionCondition.Prompt = promptVal
					}
					if expectedRespVal, erOk := getVal(condMap, "ExpectedResponse").(string); erOk {
						actionCondition.ExpectedResponse = expectedRespVal
					}
					if allowedRespsVal, arOk := getVal(condMap, "AllowedResponses").([]any); arOk {
						for _, r := range allowedRespsVal {
							if respStr, rStrOk := r.(string); rStrOk {
								actionCondition.AllowedResponses = append(actionCondition.AllowedResponses, respStr)
							}
						}
					}
				}
			}

			action := NBAgentPlannerToolAction{
				ToolID:          toString(getVal(actionData, "ToolID")),
				Tool:            toString(getVal(actionData, "Tool")),
				ToolInput:       toString(getVal(actionData, "ToolInput")),
				NativeToolInput: toString(getVal(actionData, "native_tool_input")),
				Log:             logValue,
				Dependency:      dependencies,
				Condition:       actionCondition,
				// Restored explicitly: this reconstruction is field-by-field, so any
				// field omitted here is silently dropped on every resume. A resume is
				// not an edge case — it is the write-approval path.
				//
				// DisplayID keeps citations ([E3]) pointing at the same step after a
				// resume. TurnID and ThoughtSignature are load-bearing for react_4:
				// without the signature a replayed Gemini functionCall is rejected
				// outright ("missing a thought_signature"), and without the TurnID a
				// parallel batch is split into separate assistant messages, which
				// strips the signature from every sibling but the first. Losing
				// either turns an approved write into a dead conversation.
				// SourceToolID lets a citation of a cache-hit step resolve to the
				// row of the step that actually ran.
				DisplayID:    toString(getVal(actionData, "display_id")),
				SourceToolID: toString(getVal(actionData, "source_tool_id")),
				TurnID:       toString(getVal(actionData, "turn_id")),
			}
			// []byte marshals to a base64 STRING, so it has to be decoded back or the
			// signature survives serialization as unusable text.
			if sig, ok := getVal(actionData, "thought_signature").(string); ok && sig != "" {
				if decoded, decErr := base64.StdEncoding.DecodeString(sig); decErr == nil {
					action.ThoughtSignature = decoded
				} else {
					e.ctx.GetLogger().Warn("plannerexecutor: could not decode thought signature on resume — react_4 replay of this call will be rejected",
						"toolId", action.ToolID, "error", decErr)
				}
			}
			action.MemoryRefs = restoreMemoryRefs(getVal(actionData, "memory_refs"))

			status := ToolStatusSuccess // default
			if statusVal, ok := getVal(stepMap, "Status").(string); ok {
				status = ToolStatus(statusVal)
			}

			isTerminal := false
			if itVal, ok := getVal(stepMap, "IsTerminal").(bool); ok {
				isTerminal = itVal
			}

			var restoredFollowup *FollowupRequest
			if fupRaw := getVal(stepMap, "Followup"); fupRaw != nil {
				if fupMap, ok := fupRaw.(map[string]any); ok {
					fupBytes, _ := common.MarshalJson(fupMap)
					var fup FollowupRequest
					if err := common.UnmarshalJson(fupBytes, &fup); err == nil {
						restoredFollowup = &fup
					}
				}
			}

			var references []toolcore.NBToolResponseReference
			refsRaw := getVal(stepMap, "References")
			if refsData, ok := refsRaw.([]any); ok {
				for _, rd := range refsData {
					if refMap, ok := rd.(map[string]any); ok {
						references = append(references, toolcore.NBToolResponseReference{
							Text:        toString(getVal(refMap, "text")),
							Url:         toString(getVal(refMap, "url")),
							Type:        toString(getVal(refMap, "type")),
							Description: toString(getVal(refMap, "description")),
							Query:       toString(getVal(refMap, "query")),
						})
					}
				}
			}

			step := NBAgentPlannerToolActionStep{
				Action:      action,
				Observation: toString(getVal(stepMap, "Observation")),
				Status:      status,
				IsTerminal:  isTerminal,
				References:  references,
				Followup:    restoredFollowup,
				Metadata:    restoreStepMetadata(getVal(stepMap, "metadata")),
			}
			e.steps = append(e.steps, step)
		}
	}

	if currentActionData, ok := dataMap["currentAction"].([]any); ok {
		for _, actionData := range currentActionData {
			actionMap, ok := actionData.(map[string]any) // actionMap is an individual action from currentAction
			if !ok {
				return errors.New("invalid currentAction data format")
			}

			// Ensure default values for optional fields if missing
			logValue := ""
			if logVal, ok := getVal(actionMap, "Log").(string); ok {
				logValue = logVal
			}

			var dependencies []string
			if depVal, ok := getVal(actionMap, "Dependency").([]any); ok {
				for _, d := range depVal {
					if depStr, ok := d.(string); ok {
						dependencies = append(dependencies, depStr)
					}
				}
			}

			// Unmarshal Condition
			var actionCondition NBAgentPlannerToolActionCondition
			condRaw := getVal(actionMap, "Condition")
			if condRaw != nil {
				if condMap, ok := condRaw.(map[string]any); ok {
					if exprVal, exprOk := getVal(condMap, "Expression").(string); exprOk {
						actionCondition.Expression = exprVal
					}
					if promptVal, promptOk := getVal(condMap, "Prompt").(string); promptOk {
						actionCondition.Prompt = promptVal
					}
					if expectedRespVal, erOk := getVal(condMap, "ExpectedResponse").(string); erOk {
						actionCondition.ExpectedResponse = expectedRespVal
					}
					if allowedRespsVal, arOk := getVal(condMap, "AllowedResponses").([]any); arOk {
						for _, r := range allowedRespsVal {
							if respStr, rStrOk := r.(string); rStrOk {
								actionCondition.AllowedResponses = append(actionCondition.AllowedResponses, respStr)
							}
						}
					}
				}
			}

			action := NBAgentPlannerToolAction{
				ToolID:          toString(getVal(actionMap, "ToolID")),
				Tool:            toString(getVal(actionMap, "Tool")),
				ToolInput:       toString(getVal(actionMap, "ToolInput")),
				NativeToolInput: toString(getVal(actionMap, "native_tool_input")),
				Log:             logValue,
				Dependency:      dependencies,
				Condition:       actionCondition,
				DisplayID:       toString(getVal(actionMap, "display_id")),
				SourceToolID:    toString(getVal(actionMap, "source_tool_id")),
				TurnID:          toString(getVal(actionMap, "turn_id")),
			}
			// currentAction is the source of truth for a WAITING tool when resume
			// drops its placeholder step. Preserve the provider signature here just
			// as we do for completed steps; otherwise Gemini rejects the resumed
			// function-call replay before the planner can continue.
			if sig, ok := getVal(actionMap, "thought_signature").(string); ok && sig != "" {
				if decoded, decErr := base64.StdEncoding.DecodeString(sig); decErr == nil {
					action.ThoughtSignature = decoded
				} else {
					e.ctx.GetLogger().Warn("plannerexecutor: could not decode current action thought signature on resume",
						"toolId", action.ToolID, "error", decErr)
				}
			}
			action.MemoryRefs = restoreMemoryRefs(getVal(actionMap, "memory_refs"))
			e.currentAction = append(e.currentAction, action)
		}
	}

	if v, ok := parseIntFromMap(dataMap, "maxIterations"); ok {
		e.maxIterations = v
	}
	if v, ok := parseIntFromMap(dataMap, "retriedInPlaceAt"); ok {
		e.retriedInPlaceAt = v
	}
	if v, ok := parseIntFromMap(dataMap, "currentIteration"); ok {
		e.currentIteration = v
	}

	// Drop WAITING steps and their stepKeys entries. A WAITING step is the
	// stub created at a confirmation/clarification pause — its observation
	// is the prompt text, not a tool result. The matching action is also in
	// currentAction and will be re-run on resume, producing a real step.
	// Leaving the stub in place pollutes two things: the summarizer sees the
	// confirmation prompt as a tool response (causing hallucinated "tool
	// configuration failure" answers), and the iteration dedup logic counts
	// the stub plus the real step as two history entries for the same
	// ToolID, triggering the duplicate-action break before the planner emits
	// a finish.
	droppedWaitingIDs := map[string]struct{}{}
	if len(e.steps) > 0 {
		filteredSteps := e.steps[:0]
		for _, s := range e.steps {
			if s.Status == ToolStatusWaiting || s.Status == ToolStatusWaitingForClient {
				droppedWaitingIDs[s.Action.ToolID] = struct{}{}
				if e.pausedOn == nil {
					e.pausedOn = map[string]FollowupRequest{}
				}
				// A client-tool wait has no follow-up but did pause: only a call with no step never started.
				var followup FollowupRequest
				if s.Followup != nil {
					followup = *s.Followup
				}
				e.pausedOn[s.Action.ToolID] = followup
				continue
			}
			filteredSteps = append(filteredSteps, s)
		}
		e.steps = filteredSteps
		if len(droppedWaitingIDs) > 0 {
			e.ctx.GetLogger().Info("plannerexecutor: dropped WAITING steps on resume",
				"count", len(droppedWaitingIDs))
		}
	}

	// Restore stepKeys from serialized data or rebuild from restored steps.
	// Without this, stepKeys stays nil after unmarshal and any write panics
	// with "assignment to entry in nil map".
	if e.stepKeys == nil {
		e.stepKeys = make(map[string]bool)
	}
	if skData, ok := dataMap["stepKeys"].(map[string]any); ok {
		for k, v := range skData {
			if boolVal, ok := v.(bool); ok {
				e.stepKeys[k] = boolVal
			}
		}
	}
	// Belt-and-suspenders: ensure every restored step is in stepKeys
	for _, step := range e.steps {
		if step.Action.ToolID != "" {
			e.stepKeys[step.Action.ToolID] = true
		}
	}
	// stepKeys may have been seeded from the serialized "stepKeys" map with
	// entries for the WAITING actions we just stripped — clear those so the
	// resume restoration's doAction can append its real step into e.steps
	// (Call() at line ~336 only appends when the key isn't already present).
	for id := range droppedWaitingIDs {
		delete(e.stepKeys, id)
	}

	return nil
}

func restoreMemoryRefs(value any) []NBAgentPlannerToolActionMemoryRef {
	if value == nil {
		return nil
	}
	encoded, err := common.MarshalJson(value)
	if err != nil {
		return nil
	}
	var refs []NBAgentPlannerToolActionMemoryRef
	if err := common.UnmarshalJson(encoded, &refs); err != nil {
		return nil
	}
	return refs
}

func parseIntFromMap(m map[string]any, key string) (int, bool) {
	if v, ok := m[key]; ok {
		switch val := v.(type) {
		case float64:
			return int(val), true
		case int:
			return val, true
		}
	}
	return 0, false
}

func toString(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func inputsToString(inputValues map[string]any) (map[string]string, error) {
	inputs := make(map[string]string, len(inputValues))
	for key, value := range inputValues {
		valueStr, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%w: %s", agents.ErrExecutorInputNotString, key)
		}

		inputs[key] = valueStr
	}

	return inputs, nil
}

// nativeArgumentsError: nil for a JSON object or empty args (no-arg call). "null" is refused:
// it unmarshals into a nil map without error -> the tool would get the command "null".
func nativeArgumentsError(args string) error {
	if strings.TrimSpace(args) == "" {
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return err
	}
	if obj == nil {
		return errors.New("arguments are null")
	}
	return nil
}

// validateToolInput checks that every required field in the tool's InputSchema is
// present in the parsed request before invoking tool.Call(). "command" maps to
// request.Command; all other required fields are looked up in request.Arguments.
// Returns a non-nil response (error) when validation fails, nil when the input is valid.
func validateToolInput(tool toolcore.NBTool, request toolcore.NBToolCallRequest) *toolcore.NBToolResponse {
	schema := tool.InputSchema()
	if len(schema.Required) == 0 {
		return nil
	}
	var missing []string
	for _, field := range schema.Required {
		switch field {
		case "command":
			if strings.TrimSpace(request.Command) == "" {
				missing = append(missing, field)
			}
		default:
			v := request.Arguments[field]
			if v == nil {
				missing = append(missing, field)
			} else if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
				missing = append(missing, field)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// Give the tool a chance to emit a per-tool actionable message
	// (e.g. narration guard for think, "use that other tool name
	// directly" nudge for shell_execute) instead of the generic
	// missing-fields line. Schema stays honest — the LLM still sees
	// Required at call time — but the rejection is teachable.
	if responder, ok := tool.(toolcore.MissingFieldsResponder); ok {
		if custom := responder.OnMissingRequiredFields(request, missing); custom != nil {
			return custom
		}
	}
	var hints []string
	for _, name := range missing {
		hint := name
		if prop, ok := schema.Properties[name]; ok {
			if prop.Type != "" {
				hint += " (" + string(prop.Type) + ")"
			}
			if prop.Description != "" {
				hint += ": " + prop.Description
			}
		}
		hints = append(hints, hint)
	}
	// Universal recovery guidance appended to every missing-fields hint: any
	// tool can be dropped from the plan if the model has no work for it this
	// turn (parallel-action batches don't require every slot to be populated),
	// and any missing field can be corrected by populating it. Tool-specific
	// nuance (narration guard, wrong-field detection) belongs in the tool's
	// MissingFieldsResponder implementation — this line is the common
	// fallback that renders when no responder overrides.
	resp := toolcore.NBToolResponse{
		Status: toolcore.NBToolResponseStatusError,
		Data: fmt.Sprintf(
			"%s: missing required fields — %s. Populate the field(s) above, or drop this action from your batch if you had no work for %s this turn.",
			tool.Name(), strings.Join(hints, "; "), tool.Name(),
		),
	}
	return &resp
}

func callNbTool(nbRequestContext *security.RequestContext, agentRequest NBAgentRequest, parentAgentName string, tool toolcore.NBTool, input string, previousHistory []llms.MessageContent, queryContext string, toolId string, followupAnswer string, requestType toolcore.ToolRequestType) (resp toolcore.NBToolResponse, err error) {
	// Recover from panics and convert to proper error responses
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			err = fmt.Errorf("callNbTool panic recovered: %v", r)
			if nbRequestContext != nil && nbRequestContext.GetLogger() != nil {
				nbRequestContext.GetLogger().Error("plannerexecutor: tool call panic", "error", err, "tool", tool.Name(), "stack", string(stack))
			}
			// Convert panic to NBToolResponse with error status
			resp = toolcore.NBToolResponse{
				Status: toolcore.NBToolResponseStatusError,
				Data:   fmt.Sprintf("Tool execution failed: %v", r),
			}
		}
	}()

	// Validate inputs
	if nbRequestContext == nil {
		return toolcore.NBToolResponse{}, fmt.Errorf("nil request context")
	}

	if tool == nil {
		return toolcore.NBToolResponse{}, fmt.Errorf("nil tool")
	}

	// Validate required agent request fields
	if agentRequest.AccountId == "" || agentRequest.ConversationId == "" || agentRequest.MessageId == "" {
		nbRequestContext.GetLogger().Error("plannerexecutor: invalid agent request, missing required fields", "agentRequest", slog.AnyValue(agentRequest))
		return toolcore.NBToolResponse{}, fmt.Errorf("invalid agent request: missing required fields")
	}

	if queryContext == "" {
		queryContext = agentRequest.QueryContext
	}

	toolContext := toolcore.NewNbToolContext(nbRequestContext, tool, agentRequest.AccountId, agentRequest.UserId, agentRequest.ConversationId, agentRequest.MessageId, agentRequest.AgentId, input, previousHistory, queryContext, agentRequest.QueryConfig, toolId, string(agentRequest.ConversationSource))
	toolContext.AccountContext = agentRequest.AccountContext
	toolContext.AccountPrompt = agentRequest.AccountPrompt
	toolContext.SessionId = agentRequest.SessionId
	// Propagate the top-level user question across delegation. The planner
	// paraphrases the user's question into mechanical sub-step queries (e.g.
	// "Were there issues with X?" → "get logs for X"); without this propagation
	// sub-agents lose all signal of the original investigative intent and fall
	// back to routine defaults (small tail, no error filter), missing rare-error
	// clusters in long streams.
	toolContext.OriginalQuery = agentRequest.OriginalQuery
	toolContext.OriginalQueryFromUser = agentRequest.OriginalQueryFromUser
	toolContext.FollowupAnswer = followupAnswer
	toolContext.RequestType = requestType

	// Every delegated agent performs its own account-wide search using the original
	// question plus its delegated task. Agent mappings therefore do not need to be
	// propagated to control knowledge visibility.
	toolContext.KBPrestepContent = agentRequest.KBPrestepContent
	toolContext.KBReferences = agentRequest.KBReferences
	toolContext.KnowledgePolicy = string(agentRequest.KnowledgePolicy)
	toolContext.KnowledgePolicyResolved = agentRequest.KnowledgePolicyResolved

	// Check if this tool requires configuration
	if _, ok := tool.(toolcore.NBToolConfig); ok {
		// Check if we have a valid tool config
		// An integration tool's call about another account picks the target's
		// integration in ResolveToolCallTarget, below.
		targeted := tools.IsTargetedIntegrationTool(nbRequestContext, tool) && tools.CallHasTarget(input, agentRequest.QueryConfig.DelegatedTarget, agentRequest.AccountId)
		if !targeted && missingToolConfig(tool, input, toolContext.ToolConfig) {
			// "None configured" and "several configured, none is the subject"
			// are different answers and lead somewhere different: the second
			// should send the agent to reach the system where it runs. Ask the
			// tool which it is — the pre-resolve path that also asks discards
			// its steps, so this is the only place the answer reliably reaches
			// the agent.
			return toolcore.NBToolResponse{
				Status: toolcore.NBToolResponseStatusError,
				Data:   unresolvedTargetMessage(nbRequestContext, tool, agentRequest.AccountId, toolContext),
			}, nil
		}
	}

	request := toolcore.NBToolCallRequest{
		Command: input,
	}
	// handling around multi-tool support
	if _, ok := tool.(toolcore.NBMultiCommandTool); ok {
		err := common.UnmarshalJson([]byte(input), &request)
		if err != nil {
			nbRequestContext.GetLogger().Error("plannerexecutor: invalid input format for tool", "error", err, "data", egressfilter.RedactForLog(input), "tool", tool.Name())
			return toolcore.NBToolResponse{}, err
		}
	} else {
		// request is getting generated in new format of reqeust {"command":""}
		request1 := map[string]any{}
		err := common.UnmarshalJson([]byte(input), &request1)
		if err == nil {
			if cmd, ok := request1["command"].(string); ok && cmd != "" {
				request.Command = cmd
				if request.Arguments == nil {
					request.Arguments = map[string]any{}
				}
				for k, v := range request1 {
					if k == "command" {
						continue
					}
					request.Arguments[k] = v
				}
				// fallback, incase sometimes command is generates as map[string]any instead of serialized string
			} else if cmd, ok := request1["command"].(map[string]any); ok && cmd != nil {
				// A model sometimes wraps the value in its schema shape,
				// {"type":"string","value":"…"} — take the inner value; else
				// fall back to the serialized map (nudgebee-enterprise#38162).
				commandStr := ""
				typeStr, _ := cmd["type"].(string)
				if v, isStr := cmd["value"].(string); isStr && typeStr == "string" {
					commandStr = v
				} else if commandBytes, err := common.MarshalJson(cmd); err == nil {
					commandStr = string(commandBytes)
				}
				if commandStr != "" {
					request.Command = commandStr
					if request.Arguments == nil {
						request.Arguments = map[string]any{}
					}
					for k, v := range request1 {
						if k == "command" {
							continue
						}
						request.Arguments[k] = v
					}
				}
			} else if len(request1) > 0 {
				// Fallback: JSON has no "command" key but has other properties
				// (e.g. {"id": "...", "limit": 1}). Use all properties as Arguments.
				request.Arguments = request1
			}
		}
	}

	implType := toolcore.ImplTypeFor(tool)

	if resp := validateToolInput(tool, request); resp != nil {
		return *resp, nil
	}

	toolContext, targetErr := tools.ResolveToolCallTarget(toolContext, tool, request)
	if targetErr != nil {
		return toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError, Data: targetErr.Error()}, nil
	}

	// A run that acts only through its grants (a bee's) uses an integration
	// only with a grant for its type, checked on the integration the call
	// resolved. A call nothing classified counts as a change, unless it is an
	// MCP tool its server marks read-only.
	// CheckIntegrationUse decides whether the run is grant-checked on the account
	// (a bee, or a person without a built-in role there); anyone else passes.
	if toolcore.UsesIntegration(nbRequestContext, tool) {
		account := toolContext.AccountId
		if toolContext.TargetAccountId != "" {
			account = toolContext.TargetAccountId
		}
		write := requestType != toolcore.ToolRequestTypeRead
		if hinter, ok := tool.(toolcore.MCPReadOnlyHinter); ok && requestType == "" && hinter.MCPReadOnlyHint() {
			write = false
		}
		if useErr := security.CheckIntegrationUse(nbRequestContext, account, toolcore.BoundIntegrationType(tool, toolContext.ToolConfig), toolContext.ToolConfig.Id, write); useErr != nil {
			nbRequestContext.GetLogger().Info("plannerexecutor: integration use refused", "tool", tool.Name(), "account_id", account, "error", useErr)
			return toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError, Data: useErr.Error() + ". Do not retry this call; answer with what you have, or list what you could not check."}, nil
		}
	}

	// A read that resolved to another account is held to the tool's module grant
	// there too (the dispatch check saw only the conversation's account).
	if requestType == toolcore.ToolRequestTypeRead {
		if missing := TargetReadGrantMissing(nbRequestContext, tool, toolContext.AccountId, toolContext.TargetAccountId); missing != "" {
			nbRequestContext.GetLogger().Info("plannerexecutor: read on target refused", "tool", tool.Name(), "account_id", toolContext.TargetAccountId, "missing", missing)
			return toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError, Data: fmt.Sprintf("permission denied: this needs %s on account %s. Do not retry this call; answer with what you have, or list what you could not check.", missing, toolContext.TargetAccountId)}, nil
		}
	}

	// Circuit-breaker pre-check. A tool opts in by implementing
	// CircuitBreakerKeyer; tools that don't implement it never touch the
	// breaker. When the circuit is open we short-circuit before the
	// (relay) round-trip and surface a uniform circuit_open response so
	// the LLM sees a consistent "upstream temporarily unavailable"
	// signal regardless of tool type. doAction (the sole caller) records
	// the circuit_open outcome on the generic nb_llm_tool_operations
	// counter via NBToolResponse.IsCircuitOpen — not recorded here, to
	// avoid double-counting the same call.
	var breakerKey toolcore.CircuitBreakerKey
	breakerActive := false
	if keyer, ok := tool.(toolcore.CircuitBreakerKeyer); ok {
		breakerKey, breakerActive = keyer.CircuitBreakerKey(toolContext, request)
		if breakerActive && !toolcore.ToolCircuitBreaker().IsHealthy(implType, breakerKey) {
			nbRequestContext.GetLogger().Warn("plannerexecutor: skipping call — circuit open", "tool", tool.Name(), "account_id", breakerKey.AccountId, "instance_id", breakerKey.InstanceId, "impl_type", implType)
			return toolcore.NewCircuitOpenResponse(tool.Name(), toolcore.ToolCircuitBreaker().Threshold()), nil
		}
	}

	// A call the run policy decides at the call (ToolCallDecideAtCall) is
	// decided here, once, after every access check above and right before the tool runs, on the account the
	// call lands on. The mark is cleared so nothing the tool calls inherits it.
	if pending := decidedAtCallOf(nbRequestContext, tool); pending != nil {
		nbRequestContext = withDecidedAtCall(nbRequestContext, nil)
		toolContext.Ctx = withDecidedAtCall(toolContext.Ctx, nil)
		account := pending.account
		if toolContext.TargetAccountId != "" && toolContext.TargetAccountId != toolContext.AccountId {
			account = toolContext.TargetAccountId
		}
		pending.call.BoundIntegrationType = toolcore.BoundIntegrationType(tool, toolContext.ToolConfig)
		pending.call.BoundIntegrationID = toolContext.ToolConfig.Id
		pending.call.BoundIntegrationId = toolContext.ToolConfig.Id
		if start := policyFor(nbRequestContext).StartToolCall(nbRequestContext, pending.call, account); !start.Run {
			nbRequestContext.GetLogger().Info("plannerexecutor: run policy did not run the call", "tool", tool.Name(), "account_id", account)
			return toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError, Data: start.Observation}, nil
		}
	}

	// A write a person approved is recorded before it runs, and settled after.
	// The tool itself sees which approval its call runs under (CallApproval).
	if w := approvedWriteOf(toolContext.Ctx, tool); w != nil {
		toolContext.Ctx = WithCallApproval(withApprovedWrite(toolContext.Ctx, nil), *w)
	}
	var settleApproved func(toolcore.NBToolResponse, error)
	var notRun *toolcore.NBToolResponse
	nbRequestContext, notRun, settleApproved = claimApprovedWrite(nbRequestContext, tool)
	if notRun != nil {
		return *notRun, nil
	}

	t0 := time.Now()
	// OTEL: Start ToolExecution Span
	_, span := nbRequestContext.GetTracer().Start(nbRequestContext.GetContext(), fmt.Sprintf("Agent:ToolExecution:%s", tool.Name()))
	data, err := tool.Call(toolContext, request)
	span.End()
	// Record the target from the context the tool actually ran with. The agent
	// request's ToolConfigs map is resolved per agent and a parent orchestrator's
	// copy can be stale, so reading it there misses exactly the calls most at
	// risk — the ones resolved inside the tool rather than by the planner.
	data = tools.StampExecutedTarget(data, err, tool, toolContext, input)
	// Secrets in tool output (a pod's environment, a log line with a
	// connection string) must not reach the model, the stored conversation or
	// later commands built from them. Governed by the egress filter settings.
	data.Data = egressfilter.RedactToolOutput(nbRequestContext, parentAgentName, tool.Name(), data.Data)
	if settleApproved != nil {
		settleApproved(data, err)
	}
	latency := time.Since(t0).Seconds()
	nbRequestContext.GetLogger().Info("tool execution time", "tool", tool.Name(), "time", latency, "input", egressfilter.RedactForLog(input))
	// Record tool latency metric
	// Use context.Background() for metrics, as security.RequestContext does not expose context.Context
	common.MetricsToolLatencySeconds(implType, tool.Name(), agentRequest.AccountId, latency)

	// Circuit-breaker post-record. Only opt-in tools (breakerActive) get
	// recorded. The classifier decides whether the outcome counts: tools
	// with a clean transport/logic separation (MCP, custom_container)
	// can use the default "any non-nil err = infra" rule; tools wrapping
	// CLIs MUST implement CircuitBreakerFailureClassifier so the breaker
	// doesn't trip on logical errors like resource-not-found.
	if breakerActive {
		if toolcore.ClassifyAsInfraFailure(tool, err, data) {
			toolcore.ToolCircuitBreaker().RecordFailure(implType, breakerKey)
		} else {
			toolcore.ToolCircuitBreaker().RecordSuccess(implType, breakerKey)
		}
	}
	if err != nil {
		// Redacted before logging too: the model can read this service's logs.
		errText := egressfilter.RedactToolOutput(nbRequestContext, parentAgentName, tool.Name(), err.Error())
		nbRequestContext.GetLogger().Error("tool execution error", "error", errText, "tool", tool.Name())
		responseData := data.Data
		if responseData == "" {
			responseData = errText
		}
		if data.AdditionalDetails == nil {
			data.AdditionalDetails = map[string]any{}
		}

		// instead of returning error, set response sattus as error, so that llms can retry
		// we need to workout sceanrios where we want LLMs to retry && when we want to bypass retry all togeather
		return toolcore.NBToolResponse{
			Data:              responseData,
			Status:            toolcore.NBToolResponseStatusError,
			AdditionalDetails: data.AdditionalDetails,
		}, nil
	}
	return data, err
}

// resolveMaxIterations determines the iteration budget for an agent execution.
// Priority: agent-provided cap (NBAgentIterationProvider) > sub-agent cap > global config.
// The result is always the minimum of all applicable limits.
func resolveMaxIterations(agent NBAgent, request NBAgentRequest) int {
	maxIter := config.Config.LLMServerAgentReActMaxIterations

	// Agent-specific cap takes priority when it's lower than the global config.
	if iterProvider, ok := agent.(NBAgentIterationProvider); ok {
		if agentMax := iterProvider.GetMaxIterations(); agentMax > 0 && agentMax < maxIter {
			maxIter = agentMax
		}
	}

	// Cap sub-agent iterations separately from the parent planner. When react_3
	// bumps the global limit to 50, sub-agents without their own
	// NBAgentIterationProvider would otherwise inherit that full budget and
	// spiral (e.g. redis retrying 50 times on a dead connection).
	// A sub-agent is identified by ParentAgentId differing from its own AgentId.
	// AgentId may be empty if the DB save failed, but the agent is still a
	// sub-agent as long as ParentAgentId is set and differs.
	if request.ParentAgentId != "" && request.ParentAgentId != request.AgentId {
		subAgentMax := config.Config.LLMServerAgentReActSubAgentMaxIterations
		if subAgentMax > 0 && subAgentMax < maxIter {
			maxIter = subAgentMax
		}
	}

	return maxIter
}

func executeAgentPlanner(ctx *security.RequestContext, nbAgentPlanner NBAgentPlanner, agent NBAgent, request NBAgentRequest, previousState string) (plannerResponse NBAgentPlannerExecutorResponse, err error) {
	// Recover from panics in agent execution
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			ctx.GetLogger().Error("agentexecutor: panic recovered during agent execution", "agent", agent.GetName(), "panic", r, "stack", string(stack))
			plannerResponse = NBAgentPlannerExecutorResponse{
				Status:   AgentExecutionStatusFail,
				Response: fmt.Sprintf("Agent execution failed due to : %v", r),
			}
			err = fmt.Errorf("agent execution recovered: %v", r)
		}
	}()

	ctx.GetLogger().Info("agentexecutor: making Run call to agent", "agent", agent.GetName())
	maxIter := resolveMaxIterations(agent, request)
	// The run's investigation depth sets the default budget (#41806).
	maxIter = depthMaxIterations(ctx, agent, request, maxIter)
	// The run's policy may cap the agent lower still.
	if policyMax := policyFor(ctx).MaxTurns(ctx, agent); policyMax > 0 && policyMax < maxIter {
		maxIter = policyMax
	}
	ctx.GetLogger().Info("agentexecutor: resolved max iterations", "agent", agent.GetName(), "maxIterations", maxIter)
	executor := newPlannerExecutor(ctx, nbAgentPlanner, agent, request, maxIter)
	if previousState != "" {
		err := executor.Unmarshal([]byte(previousState))
		if err != nil {
			ctx.GetLogger().Error("agentexecutor: unable to unmarshal previous state", "error", err, "previousState", previousState)
			return NBAgentPlannerExecutorResponse{}, err
		}

		// CRITICAL: Propagate any NEW tool configurations or confirmations from the current request
		// into the restored executor state. This ensures that if the parent agent just resolved
		// a followup (e.g. tool config selection), the sub-agent actually uses it.
		executor.agentRequest.QueryConfig.MergeFrom(request.QueryConfig)
		ctx.GetLogger().Info("plannerexecutor: resuming from previous state",
			"currentActionCount", len(executor.currentAction),
			"stepsCount", len(executor.steps),
			"toolConfigs", executor.agentRequest.QueryConfig.ToolConfigs)

		// read tool followup o/p as observation
		if len(executor.currentAction) > 0 {
			// Resolved once for the whole resume pass: the confirmation checks below
			// must look under the same per-action key doAction recorded under, which
			// requires the tool instance (confirmationKeyOf).
			resumeNameToTool := getNameToTool(nbAgentPlanner.GetTools())
			// read all current actions as steps
			for i, action := range executor.currentAction {
				if tool, ok := lookupToolForPlanner(resumeNameToTool, executor.agentRequest.AccountId, action.Tool); ok {
					prepared, prepErr := prepareDelegatedActionInput(tool, executor.agentRequest.QueryConfig.DelegatedTarget, executor.agentRequest.AccountId, action)
					if prepErr != nil {
						executor.steps = append(executor.steps, NBAgentPlannerToolActionStep{Action: action, Observation: prepErr.Error(), Status: ToolStatusFailure})
						executor.stepKeys[action.ToolID] = true
						continue
					}
					action = prepared
					executor.currentAction[i] = prepared
				}
				// Check approval against the prepared, target-bound action.
				if confirmationRejected(request.QueryConfig.ToolConfirmations, executor.confirmationKeyOf(resumeNameToTool, action)) {
					ctx.GetLogger().Info("plannerexecutor: user rejected tool confirmation", "tool", action.Tool, "toolId", action.ToolID)
					executor.steps = append(executor.steps, NBAgentPlannerToolActionStep{
						Action:         action,
						Observation:    "User rejected approval for this action. It was not executed. Continue with other work or summarize.",
						Status:         ToolStatusFailure,
						ApprovalDenied: true,
					})
					executor.stepKeys[action.ToolID] = true
					continue
				}
				toolId := action.ToolID
				// No pausedOn entry -> never started (an earlier call in its batch paused); it runs now.
				pausedOn, paused := executor.pausedOn[toolId]
				subAgentDenied := executor.subAgentApprovalDenied(pausedOn, paused, request.QueryConfig.ToolConfirmations)
				response, status, err := GetConversationDao().GetConversationToolResponse(toolId, request.MessageId, request.ConversationId, request.AccountId)
				ctx.GetLogger().Info("plannerexecutor: resumption check", "toolId", toolId, "status", status, "err", err)
				if stepStatus, terminal := terminalClientToolStepStatus(status, err); terminal {
					step := NBAgentPlannerToolActionStep{
						Action:      action,
						Observation: response,
						Status:      stepStatus,
					}
					executor.steps = append(executor.steps, step)
					executor.stepKeys[action.ToolID] = true
					ctx.GetLogger().Info("plannerexecutor: recovered terminal client tool result from DB", "toolId", toolId, "status", status)
				} else if errors.Is(err, sql.ErrNoRows) && paused && !isToolConfigResolved(executor.agentRequest.QueryConfig.ToolConfigs, action.Tool) && !isToolConfirmationApproved(executor.agentRequest.QueryConfig.ToolConfirmations, executor.confirmationKeyOf(resumeNameToTool, action)) {
					// No row found in DB for this tool AND neither a config nor a write-confirmation
					// was resolved. This means the tool was waiting for a config selection that never
					// arrived. A confirmation-gated tool whose confirmation was just approved is NOT
					// this case — it re-executes in the branch below. Proceeding here would run with
					// empty/wrong credentials and silently produce "No Data". Fail fast instead.
					// Note: only the "no row" case is treated as a config failure; transient DB errors
					// fall through to the next branch so they remain retriable.
					// The confirmation key is logged alongside the keys actually
					// present: when this fires on a tool the user DID approve, the
					// cause is a key mismatch, not a missing config, and the
					// message above sends triage down the wrong path.
					ctx.GetLogger().Error("plannerexecutor: no tool record found in DB and config not resolved, failing fast to avoid running with wrong credentials",
						"tool", action.Tool, "toolId", toolId, "error", err,
						"expectedConfirmationKey", executor.confirmationKeyOf(resumeNameToTool, action),
						"presentConfirmationKeys", slices.Sorted(maps.Keys(executor.agentRequest.QueryConfig.ToolConfirmations)))
					step := NBAgentPlannerToolActionStep{
						Action:      action,
						Observation: fmt.Sprintf("Error: tool %q could not be executed because its configuration was not resolved. Please select a valid configuration and retry.", action.Tool),
						Status:      ToolStatusFailure,
					}
					executor.steps = append(executor.steps, step)
					executor.stepKeys[action.ToolID] = true
				} else if childOut, ok := lookupChildOutcomeIfWaiting(request.ConversationId, request.AgentId, toolId, status); ok {
					// Child-agent completion fallback (#28141): parent's tool_call for
					// this sub-agent is WAITING, but the sub-agent itself already
					// terminated (SUCCESS or FAILED) via its own followup resume. Use
					// the sub-agent's stored response as the observation; DO NOT
					// re-dispatch the tool. Without this branch, the parent falls
					// through to the executor.doAction path below, creates a new
					// sub-agent invocation, triggers another tool_config check, and
					// produces a duplicate followup message.
					//
					// Single DB fetch (via getChildAgentOutcome) replaces the 6 queries
					// the three split helpers used to issue.
					stepStatus := ToolStatusSuccess
					toolCallStatus := toolcore.NBToolResponseStatusSuccess
					if childOut.status == string(AgentExecutionStatusFail) {
						stepStatus = ToolStatusFailure
						toolCallStatus = toolcore.NBToolResponseStatusError
					}
					step := NBAgentPlannerToolActionStep{
						Action:         action,
						Observation:    childOut.response,
						Status:         stepStatus,
						ApprovalDenied: subAgentDenied,
					}
					executor.steps = append(executor.steps, step)
					executor.stepKeys[action.ToolID] = true
					// Update parent's tool_call row so future lookups see the terminal state.
					// Log on failure: if this persists, the tool_call stays WAITING in DB
					// and a future parent resume (after restart/crash) may re-dispatch
					// the already-completed sub-agent, producing a duplicate followup.
					// Execution of the current iteration is unaffected since executor.steps
					// has been updated in memory.
					if err := GetConversationDao().UpdateConversationToolResponse(toolId, request.MessageId, request.ConversationId, request.AccountId, childOut.response, toolCallStatus); err != nil {
						ctx.GetLogger().Error("plannerexecutor: failed to persist child response to parent tool_call",
							"error", err, "toolId", toolId, "tool", action.Tool)
					}
					ctx.GetLogger().Info("plannerexecutor: using completed child agent response for WAITING parent tool_call",
						"toolId", toolId, "tool", action.Tool, "childStatus", childOut.status)
				} else if (request.Query != "" || !paused) && (strings.EqualFold(string(status), string(toolcore.NBToolResponseStatusWaiting)) || (errors.Is(err, sql.ErrNoRows) && (!paused || isToolConfigResolved(executor.agentRequest.QueryConfig.ToolConfigs, action.Tool) || isToolConfirmationApproved(executor.agentRequest.QueryConfig.ToolConfirmations, executor.confirmationKeyOf(resumeNameToTool, action))))) {
					// [Changed for TicketV2] Tool is still waiting — execute it IMMEDIATELY so the planner starts with the result.
					// Previously, the user's response always replaced tool input. But for tool_config followups
					// (e.g., user selecting a Jira integration), the user's response is the config choice, not
					// the actual tool input. We now check if a config was just resolved and preserve the original
					// tool input in that case. For user-input followups (ask_clarification), behavior is unchanged.
					// Backward-compatible: isToolConfigResolved returns false when ToolConfigs is empty.
					//
					// Additional case (err != nil): When doAction returns early for a config followup
					// (integration/project selection), NO tool call is saved to DB. On resumption,
					// GetConversationToolResponse returns error (no rows) and status is empty. Without
					// this check, the action would be silently skipped and re-planning would be unpredictable.
					// By also entering this branch when the DB lookup failed AND a config was just resolved,
					// we ensure doAction runs again with the newly resolved config — triggering the next
					// config step (e.g., project selection after integration selection).
					isConfigResolved := isToolConfigResolved(request.QueryConfig.ToolConfigs, action.Tool)
					isConfirmationApproved := isToolConfirmationApproved(executor.agentRequest.QueryConfig.ToolConfirmations, executor.confirmationKeyOf(resumeNameToTool, action))
					// When the pause came from a sub-agent (delegate_agent, an agent
					// tool), the user's reply is not this tool's input: an approval is
					// recorded under the sub-agent's own tool key, so the check above
					// misses it, and a question's answer belongs to the sub-agent.
					// Replacing the input there broke tools whose input is a JSON
					// envelope. Only this case changes; every other resume is as before,
					// including one where this agent's own id cannot be read.
					ownAgentId, ownIdErr := uuid.Parse(executor.agentRequest.AgentId)
					pausedOnSubAgent := paused && ownIdErr == nil && pausedOn.AgentId != uuid.Nil && pausedOn.AgentId != ownAgentId
					if isConfigResolved || isConfirmationApproved {
						// The user's answer was a config/confirmation choice, not the tool input — keep the original command.
						ctx.GetLogger().Info("plannerexecutor: resuming tool after config/confirmation, keeping original input",
							"tool", action.Tool, "toolId", toolId, "isConfigResolved", isConfigResolved, "isConfirmationApproved", isConfirmationApproved, "dbLookupFailed", err != nil)
					} else if pausedOnSubAgent && (pausedOn.FollowupType == FollowupTypeToolConfirmation || pausedOn.FollowupType == FollowupTypeToolConfig) {
						// The sub-agent finds the decision in the confirmations and
						// configs propagated to it; the tool re-runs with its own input.
						ctx.GetLogger().Info("plannerexecutor: resuming tool after its sub-agent's approval or config choice, keeping original input",
							"tool", action.Tool, "toolId", toolId, "followupType", pausedOn.FollowupType, "subAgentId", pausedOn.AgentId.String())
					} else if !paused || (!pausedOnSubAgent && pausedOn.FollowupType == FollowupTypeToolConfirmation) {
						// Never started, or its own card is unanswered -> the reply isn't its input; the gate asks for it.
						ctx.GetLogger().Info("plannerexecutor: resuming tool that never started or whose own approval is unanswered, keeping original input",
							"tool", action.Tool, "toolId", toolId, "paused", paused)
					} else if pausedOnSubAgent {
						ctx.GetLogger().Info("plannerexecutor: resuming tool with the answer to its sub-agent's question",
							"tool", action.Tool, "toolId", toolId, "subAgentId", pausedOn.AgentId.String())
						action.FollowupAnswer = request.Query
					} else {
						ctx.GetLogger().Info("plannerexecutor: immediately resuming waiting tool",
							"tool", action.Tool, "toolId", toolId, "newInput", request.Query)
						action.ToolInput = request.Query
					}

					// Build query context (for resumption, we use the request's query context).
					stepResponse, finishAct, errAct := executor.doAction(resumeNameToTool, action, request.QueryContext)
					if errAct == nil && finishAct == nil {
						stepResponse.ApprovalDenied = subAgentDenied
						executor.steps = append(executor.steps, stepResponse)
						executor.stepKeys[action.ToolID] = true
						ctx.GetLogger().Info("plannerexecutor: successfully resumed waiting tool", "toolId", toolId, "subAgentApprovalDenied", subAgentDenied)

						// CRITICAL: If the tool returned a terminal response,
						// we should return it IMMEDIATELY as the final answer. This prevents the parent agent
						// from trying to 'helpfully' summarize the data.
						if stepResponse.IsTerminal {
							ctx.GetLogger().Info("plannerexecutor: detected terminal response, returning early", "tool", action.Tool)
							return NBAgentPlannerExecutorResponse{
								Response:    stepResponse.Observation,
								Status:      AgentExecutionStatusSuccess,
								Invocations: executor.GetToolInvocations(),
							}, nil
						}
					} else if finishAct != nil {
						// If it's still waiting or finished, we'll let the planner handle it or store it
						executor.finish = finishAct
						ctx.GetLogger().Info("plannerexecutor: resumed tool returned finish action", "status", finishAct.Status)

						// CRITICAL: If the status is still WAITING, it means the delegated agent is asking another question.
						// We must return immediately and NOT run the planner, otherwise the parent agent
						// will ignore the child's question and try to 'finish' the task itself.
						if strings.EqualFold(string(finishAct.Status), string(ConversationStatusWaiting)) {
							currentState, _ := executor.Marshal()
							return NBAgentPlannerExecutorResponse{
								Response:    common.XmlExtractCDATAOrDefault(finishAct.Data, finishAct.Data),
								Status:      AgentExecutionStatusWaiting,
								Followup:    finishAct.Followup,
								Invocations: executor.GetToolInvocations(),
								State:       string(currentState),
							}, nil
						}
					} else {
						// As in the main loop: the planner sees the failure instead of
						// re-planning as if the resumed call never happened.
						executor.steps = append(executor.steps, executor.recordFailedActionStep(action, "action execution failed", errAct))
						executor.stepKeys[action.ToolID] = true
					}
				}
			}
			// Reaching this point means the paused plan has been fully reconciled:
			// every current action now has a terminal observation (or a recorded
			// failure) and the next Call will ask the planner for a new plan. Advance
			// the iteration before clearing currentAction so client-tool resume cycles
			// are not all persisted as the iteration that originally paused.
			executor.completeResumedPlan()
		}
	}
	runCtx := context.WithoutCancel(ctx.GetContext())
	if tp, ok := agent.(NBAgentTimeoutProvider); ok {
		if d := tp.GetTimeout(); d > 0 {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithTimeout(runCtx, d)
			defer cancel()
			ctx.GetLogger().Info("agentexecutor: applying agent timeout", "agent", agent.GetName(), "timeout", d.String())
		}
	}
	// Bound the per-iteration query handed to the planner: oversized queries
	// (automation CI/cluster dumps, user-pasted logs) are offloaded to the
	// workspace and grep-retrievable rather than re-sent uncached every
	// iteration. No-op unless the query is oversized AND the agent is a
	// shell-capable orchestrator. request.Query itself is left untouched.
	plannerQuery := capOrchestratorQuery(ctx, agent, request)
	response, err := chains.Run(runCtx, executor, plannerQuery)
	if err != nil {
		// On timeout with accumulated steps, summarize partial results instead of losing them
		if errors.Is(err, context.DeadlineExceeded) && len(executor.steps) > 0 {
			ctx.GetLogger().Warn("agentexecutor: deadline exceeded, summarizing partial results",
				"agent", agent.GetName(), "steps_completed", len(executor.steps))
			result, sumErr := executor.summarizeConversation()
			// comma-ok on result["output"]: a summary map without a string
			// "output" key must not panic the timeout-recovery path.
			if summary, ok := result["output"].(string); sumErr == nil && ok {
				executor.recordUncritiquedSummary(plannerQuery, result)
				return NBAgentPlannerExecutorResponse{
					Status:      AgentExecutionStatusSuccess,
					Response:    summary,
					Invocations: executor.GetToolInvocations(),
				}, nil
			}
			ctx.GetLogger().Error("agentexecutor: failed to summarize partial results after timeout", "error", sumErr)
		}
		return NBAgentPlannerExecutorResponse{
			Status:   AgentExecutionStatusFail,
			Response: err.Error(),
		}, err
	}

	status := AgentExecutionStatusSuccess
	followup := FollowupRequest{}
	isTerminal := false
	if executor.finish != nil {
		isTerminal = executor.finish.IsTerminal
		if executor.finish.Status != "" {
			switch executor.finish.Status {
			case ConversationStatusInProgress, ConversationStatusPending:
				status = AgentExecutionStatusInProgress
			case ConversationStatusCompleted:
				status = AgentExecutionStatusSuccess
			case ConversationStatusFailed, ConversationStatusKilled:
				status = AgentExecutionStatusFail
			case ConversationStatusWaiting:
				status = AgentExecutionStatusWaiting
			case ConversationStatusWaitingForClientTool:
				status = AgentExecutionStatusWaitingForClientTool
			}
		}
		followup = executor.finish.Followup
	} else {
		// If no finish action but we have a response, check if the response looks like a wait
		if response == "" {
			status = AgentExecutionStatusFail
		}
	}

	toolInvocations := executor.GetToolInvocations()
	if executor.finish != nil && len(executor.finish.Invocations) > 0 {
		toolInvocations = append(toolInvocations, executor.finish.Invocations...)
	}

	state := ""
	if status == AgentExecutionStatusWaiting || status == AgentExecutionStatusWaitingForClientTool {
		currentState, _ := executor.Marshal()
		state = string(currentState)
	}

	summaryResponse := ""
	var agentStepResponse any
	if status == AgentExecutionStatusWaitingForClientTool && executor.finish != nil {
		if tools, ok := executor.finish.AdditionalDetails["client_tools"]; ok {
			agentStepResponse = tools
		} else {
			// Single tool fallback, wrap in array
			agentStepResponse = []any{executor.finish.AdditionalDetails}
		}
	}

	// summaryResponse is now generated asynchronously in the caller (executor.go)
	// to avoid blocking the main response and race conditions with DB updates.

	var allReferences []toolcore.NBToolResponseReference
	if executor.finish != nil {
		for _, inv := range executor.finish.Invocations {
			allReferences = append(allReferences, inv.References...)
		}
	}

	plannerResponse = NBAgentPlannerExecutorResponse{
		Response:          response,
		Status:            status,
		Followup:          followup,
		Invocations:       toolInvocations,
		State:             state,
		ResponseSummary:   summaryResponse,
		AgentStepResponse: agentStepResponse,
		IsTerminal:        isTerminal,
		References:        allReferences,
	}

	// Phase 2: Long-Term Memory Extraction
	// Single-shot internal classifiers (e.g. webhook_subject_name_extractor) run
	// on a throwaway conversation and produce a bare label, not an investigation
	// worth remembering — skip the memory_extractor / session-memory LLM calls.
	// Memory reads the turn the user sees, not each sub-agent's brief.
	topLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
	if topLevel && status == AgentExecutionStatusSuccess && len(response) > 0 && agent.GetName() != llmruntime.ToolLlm && !isSingleShotClassifier(agent) {
		bgCtx := security.NewRequestContext(
			context.Background(),
			ctx.GetSecurityContext(),
			ctx.GetLogger(), ctx.GetTracer(),
			ctx.GetMeter(),
		)
		submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
		defer cancel()

		notebook := ""
		if notebookProvider, ok := executor.agentPlanner.(NBAgentNotebookProvider); ok {
			notebook = notebookProvider.GetNotebook()
		}

		// Long-term memory captures durable learnings from investigations. A plain
		// retrieval / greeting (not an investigation AND with no notebook) yields
		// nothing worth remembering, so skip its memory_extractor LLM call — this
		// submission was previously unconditional and dominated per-query cost on
		// trivial lookups (e.g. "list pods"). The notebook clause is a safety net:
		// any turn that built a notebook was a real multi-step task, so it still
		// extracts even if the keyword classifier reads the query as retrieval.
		//
		// Classify on the user's question (OriginalQuery): on a resumed follow-up,
		// Query is only the reply. It falls back to Query when unset.
		queryForClassification := request.OriginalQuery
		if queryForClassification == "" {
			queryForClassification = request.Query
		}
		// IsExplicitMemoryRequest keeps "remember X" / preference-setting turns:
		// they aren't investigations and build no notebook, but are exactly what the
		// memory_extractor is meant to store as user_preference facts.
		worthRemembering := IsInvestigationRequestTask(queryForClassification) ||
			notebook != "" ||
			IsExplicitMemoryRequest(queryForClassification)
		if worthRemembering {
			ctx.GetLogger().Info("agentexecutor: triggering long-term memory extraction", "notebook_len", len(notebook), "has_notebook", notebook != "")

			toolCallCount, wroteMemory := len(toolInvocations), memoryWriteSucceeded(toolInvocations)
			err := conversationAsyncTaskWorkerPool.Submit(submissionCtx, func() {
				_ = extractLongTermMemory(bgCtx, agent, request, response, notebook, toolCallCount, wroteMemory)
			})
			if err != nil {
				ctx.GetLogger().Error("agentexecutor: failed to submit memory extraction task", "error", err)
			}
		} else {
			ctx.GetLogger().Info("agentexecutor: skipping long-term memory extraction (trivial query, no notebook)", "query_len", len(queryForClassification))
		}

		// Session working memory — refresh the typed blob the next turn's
		// Compose will inject under <session_working_memory>. Internal gating
		// (module on + tenant allowlist + session layer enabled + non-empty
		// SessionId) lives inside the extractor; submission is unconditional
		// so the gate can be flipped without redeploying.
		if serr := conversationAsyncTaskWorkerPool.Submit(submissionCtx, func() {
			extractSessionWorkingMemory(bgCtx, request, response, notebook)
		}); serr != nil {
			ctx.GetLogger().Error("agentexecutor: failed to submit session-extractor task", "error", serr)
		}

		invocations, wroteMemory := toolInvocations, memoryWriteSucceeded(toolInvocations)
		if serr := conversationAsyncTaskWorkerPool.Submit(submissionCtx, func() {
			SaveMemoriesFn(bgCtx, request, response, invocations, wroteMemory)
		}); serr != nil {
			ctx.GetLogger().Error("agentexecutor: failed to submit memory saver task", "error", serr)
		}
	} else {
		ctx.GetLogger().Info("agentexecutor: skipping memory extraction - conditions not met",
			"top_level", topLevel,
			"status", status,
			"is_success", status == AgentExecutionStatusSuccess,
			"response_len", len(response))
	}

	return plannerResponse, nil
}

// terminalClientToolStepStatus maps a persisted client-tool response to the
// planner status used after resume. Both success and error are terminal: an
// error must be restored as evidence for the next planner iteration instead of
// leaving the serialized WAITING_FOR_CLIENT stub in history and silently
// re-emitting the same deterministic tool ID.
func terminalClientToolStepStatus(status toolcore.NBToolResponseStatus, err error) (ToolStatus, bool) {
	if err != nil {
		return "", false
	}
	if strings.EqualFold(string(status), string(toolcore.NBToolResponseStatusSuccess)) {
		return ToolStatusSuccess, true
	}
	if strings.EqualFold(string(status), string(toolcore.NBToolResponseStatusError)) {
		return ToolStatusFailure, true
	}
	return "", false
}

func (e *plannerExecutor) rewriteToolInput(action NBAgentPlannerToolAction, queryContext string) (string, error) {
	// If there are no dependencies, no need to rewrite.
	if len(action.Dependency) == 0 {
		return action.ToolInput, nil
	}

	// OTEL: Start RewriteInput Span
	_, span := e.ctx.GetTracer().Start(e.ctx.GetContext(), "Agent:RewriteInput")
	defer span.End()

	promptTemplate, promptErr := prompts.GetPromptStrict(e.ctx.GetContext(), prompts.PromptAgentRewriteToolInput, e.agentRequest.AccountId)
	if promptErr != nil {
		return "", fmt.Errorf("rewriteToolInput: loading prompt: %w", promptErr)
	}

	// Using a simple string replacement for the template here for clarity.
	// In a real implementation, use a proper template engine if it gets more complex.
	prompt := strings.NewReplacer(
		"{{.toolName}}", action.Tool,
		"{{.queryContext}}", queryContext,
		"{{.toolInput}}", action.ToolInput,
	).Replace(promptTemplate)

	// Tool-input rewrite is a retrieval-oriented sub-operation; tag the context
	// so it resolves the Retrieval-tier model regardless of the host agent.
	rewriteCtx := security.NewRequestContext(
		context.WithValue(e.ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierRetrieval),
		e.ctx.GetSecurityContext(),
		e.ctx.GetLogger(),
		e.ctx.GetTracer(),
		e.ctx.GetMeter(),
	)

	llmResponse, err := llmruntime.GenerateAndTrackLLMContent(rewriteCtx, e.agentRequest.UserId, e.agentRequest.AccountId, e.agentRequest.ConversationId, e.agentRequest.MessageId, e.agentRequest.AgentId, true, []llms.MessageContent{llms.TextParts(llms.ChatMessageTypeHuman, prompt)}, true, llms.WithTemperature(0.0), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask))
	if err != nil || len(llmResponse.Choices) == 0 || llmResponse.Choices[0].Content == "" {
		e.ctx.GetLogger().Error("plannerexecutor: LLM call for rewriting tool input failed", "prompt", egressfilter.RedactForLog(prompt), "error", err)
		// Fallback to original input if rewriting fails
		return action.ToolInput, err
	}

	rewrittenInput := strings.TrimSpace(llmResponse.Choices[0].Content)
	e.ctx.GetLogger().Info("plannerexecutor: Rewrote tool input", "original", egressfilter.RedactForLog(action.ToolInput), "rewritten", egressfilter.RedactForLog(rewrittenInput))

	return rewrittenInput, nil
}

// consumesPriorObservations reports whether an agent-type tool reads QueryContext
// as the observations it should summarize or answer from: this agent's summary
// tool, or a tool whose agent implements PriorObservationsConsumer (LLM,
// clarification). Specialists (logs, metrics, traces, ...) do not; their
// QueryContext is scope, and the whole investigation history there is noise
// (and, for events_report, a format).
func (e *plannerExecutor) consumesPriorObservations(tool toolcore.NBTool) bool {
	if e.summaryToolName != "" && strings.EqualFold(tool.Name(), e.summaryToolName) {
		return true
	}
	if agentTool, ok := tool.(*nbAgentTool); ok {
		return agentTool.consumesPriorObservations(e.ctx)
	}
	_, ok := tool.(PriorObservationsConsumer)
	return ok
}

func (e *plannerExecutor) fastSummarizeTool(action NBAgentPlannerToolAction, queryContext string) (string, error) {
	// OTEL: Start FastSummarize Span
	_, span := e.ctx.GetTracer().Start(e.ctx.GetContext(), "Agent:FastSummarize")
	defer span.End()

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, groundedSummarySystemPrompt),
		llms.TextParts(llms.ChatMessageTypeHuman, fmt.Sprintf("<context>%s</context>", queryContext)),
		llms.TextParts(llms.ChatMessageTypeHuman, action.ToolInput),
	}

	// Use Lite model for summarization
	summaryCtx := security.NewRequestContext(
		context.WithValue(context.WithValue(e.ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary), llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeGlobal),
		e.ctx.GetSecurityContext(),
		e.ctx.GetLogger(),
		e.ctx.GetTracer(),
		e.ctx.GetMeter(),
	)

	// Generate a client-side UUID to pass to LLM content tracking.
	// This allows us to combine the DB Save and Update into a single call at the end.
	agentId := uuid.New()

	start := time.Now()
	completion, err := llmruntime.GenerateAndTrackLLMContent(
		summaryCtx,
		e.agentRequest.UserId,
		e.agentRequest.AccountId,
		e.agentRequest.ConversationId,
		e.agentRequest.MessageId,
		agentId.String(),
		true,
		messageContent,
		true, // cleanup markdown
	)
	latency := time.Since(start).Seconds()

	if err != nil {
		if _, dbErr := GetConversationDao().SaveCompletedConversationAgentCall(
			agentId,
			e.agentRequest.ConversationId,
			e.agentRequest.MessageId,
			e.agentRequest.AccountId,
			e.agentRequest.UserId,
			action.Tool,
			e.agentRequest.ParentAgentId,
			action.ToolInput,
			action.Log,
			err.Error(),
			e.agentRequest.QueryContext,
			e.agentRequest.QueryConfig,
			AgentExecutionStatusFail,
			err.Error(),
		); dbErr != nil {
			e.ctx.GetLogger().Warn("plannerexecutor: failed to save fast-summary error", "error", dbErr)
		}
		return "", err
	}

	content := ""
	if len(completion.Choices) > 0 {
		content = strings.TrimSpace(completion.Choices[0].Content)
	}

	if _, dbErr := GetConversationDao().SaveCompletedConversationAgentCall(
		agentId,
		e.agentRequest.ConversationId,
		e.agentRequest.MessageId,
		e.agentRequest.AccountId,
		e.agentRequest.UserId,
		action.Tool,
		e.agentRequest.ParentAgentId,
		action.ToolInput,
		action.Log,
		content,
		e.agentRequest.QueryContext,
		e.agentRequest.QueryConfig,
		AgentExecutionStatusSuccess,
		"",
	); dbErr != nil {
		e.ctx.GetLogger().Warn("plannerexecutor: failed to save fast-summary completion", "error", dbErr)
	}

	e.ctx.GetLogger().Info("plannerexecutor: fast-summary completed", "latency", latency, "content_len", len(content))
	return content, nil
}

// maxSummaryInputBytes caps the response text fed to the one-line summarizer.
// The summarizer emits a single 20-word sentence, so it only needs the gist;
// feeding the full response (e.g. a 200k-token log envelope) wasted enormous
// prefill for ~20 output tokens.
const maxSummaryInputBytes = 8192

func generateAsyncAgentSummary(ctx *security.RequestContext, request NBAgentRequest, response string, agentId string) {
	if agentId == "" || agentId == uuid.Nil.String() {
		return
	}

	// Generate 1 liner summary in a single sentence with up to 20 words.
	// The summary template is a bare instruction with no format verbs, so the
	// query and response are appended as content rather than passed as Sprintf
	// args — passing them dumped the full raw response into the prompt as a
	// "%!(EXTRA ...)" overflow, inflating summary inputs past 200k tokens. The
	// response is also capped, since a one-sentence summary needs only the gist.
	truncatedResponse := llmruntime.SmartTruncateToolOutput(response, maxSummaryInputBytes)
	// Fail safe rather than silently: this function has no error return, and summarizing
	// under an empty instruction yields a bare "User request: ..." blob that reads like a
	// real summary. Skipping the async summary is the honest outcome.
	summarySystemPrompt, summaryPromptErr := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptAgentResponseSummary, request.AccountId)
	if summaryPromptErr != nil {
		ctx.GetLogger().Error("plannerexecutor: response-summary prompt failed to load, skipping async summary", "error", summaryPromptErr)
		return
	}
	summaryPrompt := fmt.Sprintf("%s\n\nUser request: %s\n\nResponse to summarize:\n%s",
		summarySystemPrompt, request.Query, truncatedResponse)
	summaryMessages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, summaryPrompt),
	}

	// Use Lite model for summarization
	summaryCtx := security.NewRequestContext(
		context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierSummary),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)

	summaryCompletion, err := llmruntime.GenerateAndTrackLLMContent(summaryCtx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, "summary_agent", false, summaryMessages, true, llms.WithTemperature(0.2), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask))
	if err != nil {
		ctx.GetLogger().Error("agentexecutor: failed to generate summary for agent response", "error", err)
		return
	}

	if summaryCompletion != nil && len(summaryCompletion.Choices) > 0 && summaryCompletion.Choices[0].Content != "" {
		summaryResponse := strings.TrimSpace(summaryCompletion.Choices[0].Content)
		ctx.GetLogger().Info("agentexecutor: generated response summary", "agentId", agentId, "summary_len", len(summaryResponse))
		err = GetConversationDao().UpdateConversationAgentSummary(agentId, summaryResponse)
		if err != nil {
			ctx.GetLogger().Error("agentexecutor: failed to update agent summary in DB", "error", err)
		}
	} else {
		ctx.GetLogger().Warn("agentexecutor: summary generation returned no content")
	}
}

// findConfigInQuery checks if a config name or identifying value exists verbatim in the user query.
// It prioritizes Name matches over Value matches and enforces length constraints to avoid false positives.
func findConfigInQuery(query string, configs []toolcore.ToolConfig) *toolcore.ToolConfig {
	if query == "" {
		return nil
	}

	normalize := func(s string) string {
		f := func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				return unicode.ToLower(r)
			}
			return ' '
		}
		return strings.Join(strings.Fields(strings.Map(f, s)), " ")
	}

	cleanQuery := normalize(query)
	if cleanQuery == "" {
		return nil
	}

	var nameMatches []int
	var valueMatches []int

	for i := range configs {
		// 1. Check Name (Highest priority)
		cleanName := normalize(configs[i].Name)
		if cleanName != "" && strings.Contains(" "+cleanQuery+" ", " "+cleanName+" ") {
			nameMatches = append(nameMatches, i)
			continue
		}

		// 2. Check identifying Values (ID, Project ID, Cluster ID, etc.)
		for _, v := range configs[i].Values {
			lowName := strings.ToLower(v.Name)
			if lowName == "id" || lowName == "project_id" || lowName == "cluster_id" ||
				lowName == "account_id" || lowName == "account_number" || lowName == "cluster_name" {
				cleanVal := normalize(v.Value)
				// Stricter: ignore very short values (e.g. < 3 chars) to avoid false positives
				if len(cleanVal) >= 3 && strings.Contains(" "+cleanQuery+" ", " "+cleanVal+" ") {
					valueMatches = append(valueMatches, i)
					break
				}
			}
		}
	}

	// Use name matches if available, otherwise fall back to value matches
	var matchingIndices []int
	if len(nameMatches) > 0 {
		matchingIndices = nameMatches
	} else {
		matchingIndices = valueMatches
	}

	if len(matchingIndices) == 0 {
		return nil
	}
	if len(matchingIndices) == 1 {
		return &configs[matchingIndices[0]]
	}

	// Multiple matches: Pick the longest match as the most specific
	bestIndex := -1
	for _, idx := range matchingIndices {
		if bestIndex == -1 || len(configs[idx].Name) > len(configs[bestIndex].Name) {
			bestIndex = idx
		}
	}

	// Verify ambiguity: bestMatch must be a superset of all other matches in this tier
	bestMatch := &configs[bestIndex]
	cleanBestName := normalize(bestMatch.Name)
	for _, idx := range matchingIndices {
		if idx == bestIndex {
			continue
		}
		cleanOtherName := normalize(configs[idx].Name)

		// If names aren't hierarchical, check if bestMatch's name contains the other match's value
		isSuperset := cleanBestName != cleanOtherName && strings.Contains(" "+cleanBestName+" ", " "+cleanOtherName+" ")
		if !isSuperset {
			for _, v := range configs[idx].Values {
				lowName := strings.ToLower(v.Name)
				if lowName == "id" || lowName == "project_id" || lowName == "cluster_id" ||
					lowName == "account_id" || lowName == "account_number" {
					cleanVal := normalize(v.Value)
					if cleanVal != "" && strings.Contains(" "+cleanBestName+" ", " "+cleanVal+" ") {
						isSuperset = true
						break
					}
				}
			}
		}

		if !isSuperset {
			// Unrelated matches — not "absolutely sure"
			return nil
		}
	}

	return bestMatch
}

// uniqueQueries returns a deduplicated slice of non-empty queries, preserving order.
func uniqueQueries(queries ...string) []string {
	seen := make(map[string]struct{}, len(queries))
	result := make([]string, 0, len(queries))
	for _, q := range queries {
		if q == "" {
			continue
		}
		if _, exists := seen[q]; exists {
			continue
		}
		seen[q] = struct{}{}
		result = append(result, q)
	}
	return result
}

// configOwnerForAction preserves the shell action while selecting its configuration owner.
// shellWriteTarget returns the config a shell write will actually run against:
// the cluster kubectl --context names, otherwise the saved selection.
func (e *plannerExecutor) shellWriteTarget(owner toolcore.NBTool, action NBAgentPlannerToolAction) (toolcore.ToolConfig, error) {
	_, requested, err := tools.RequestedShellTargetFromInput(action.ToolInput)
	if err != nil {
		return toolcore.ToolConfig{}, err
	}
	saved, savedErr := toolcore.GetToolConfigByName(e.ctx, e.agentRequest.AccountId, owner, e.resolvedToolConfig(owner.Name()))
	if requested == "" {
		return saved, savedErr
	}
	return tools.ResolveRequestedTarget(e.ctx, e.agentRequest.AccountId, owner.Name(), saved, requested)
}

// perCallWriteTarget resolves the target a call explicitly names. found is
// false when the call names none (the saved config applies as before).
func (e *plannerExecutor) perCallWriteTarget(tool toolcore.NBTool, scoped toolcore.PerCallTargetTool, action NBAgentPlannerToolAction) (toolcore.ToolConfig, bool, error) {
	requested, err := scoped.RequestedTarget(action.ToolInput)
	if err != nil || requested == "" {
		return toolcore.ToolConfig{}, false, err
	}
	saved, _ := toolcore.GetToolConfigByName(e.ctx, e.agentRequest.AccountId, tool, e.resolvedToolConfig(tool.Name()))
	selected, err := tools.ResolveRequestedTarget(e.ctx, e.agentRequest.AccountId, tool.Name(), saved, requested)
	return selected, err == nil, err
}

// toolResolvesOwnConfig reports whether this tool declares configurable integrations
// of its own. Deliberately takes no agent: only the called tool's declaration counts.
func toolResolvesOwnConfig(tool toolcore.NBTool) bool {
	if tool == nil || tool.GetType() != toolcore.NBToolTypeTool {
		return false
	}
	_, hasConfig := tool.(toolcore.NBToolConfig)
	return hasConfig
}

func configOwnerForAction(tool toolcore.NBTool, accountID, input string) toolcore.NBTool {
	if !strings.EqualFold(tool.Name(), toolcore.ToolExecuteShellCommand) {
		return tool
	}
	if name := tools.ShellConfigToolName(input); name != "" {
		if owner, ok := toolcore.GetNBTool(accountID, name); ok {
			return owner
		}
	}
	return tool
}
