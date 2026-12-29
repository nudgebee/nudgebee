package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/attachments"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/llms/googleai"
	llmruntime "nudgebee/llm/llms/runtime"
	nbprompts "nudgebee/llm/prompts"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/prompts"
)

const react4ThoughtArgument = "_thought"
const react4MemoryRefsArgument = "_memory_refs"

// NBReActPlanner4 is the provider-native tool-calling planner (ReAct4). It
// implements the same NBAgentPlanner contract as NBReActPlanner3 — the executor
// (executor_planner.go) drives the outer loop, dispatches actions via doAction,
// and feeds accumulated NBAgentPlannerToolActionStep back into Plan(). The only
// divergence from ReAct3 is the model I/O:
//
//   - Tools are advertised to the provider as native tool definitions
//     (llms.WithTools(nbToolsToLlmTools(tools))) instead of rendered as XML in
//     the prompt.
//   - The model's tool calls come back as completion.Choices[0].ToolCalls; a
//     turn with zero tool calls is terminal (assistant text = final answer).
//   - The intermediateSteps are rendered back as native assistant(tool_use) /
//     tool(tool_result) message turns instead of a reconstructed text scratchpad.
//
// Because the neutral NBAgentPlannerToolActionStep is what the executor persists
// and replays, native message history is reconstructed per-call from those steps
// — so step persistence and suspend/resume ride on the existing executor
// machinery unchanged. See docs/planner_react_4.md.
//
// Reconstructed tool_result content is window-gated compressed (renderStepsToMessages,
// reusing the react_3 scratchpad primitives), and final answers pass through the
// same critique/refine gate as react_3 (Plan's refine loop).
type NBReActPlanner4 struct {
	ctx     *security.RequestContext
	request NBAgentRequest
	nbAgent NBAgent
	tools   []toolcore.NBTool
	// llmTools is the provider-native conversion of tools, computed once at
	// construction. The tool set is static for the planner's lifetime, so caching
	// avoids re-running the NBTool->llms.Tool conversion (map allocs + schema
	// parsing) on every Plan iteration.
	llmTools      []llms.Tool
	systemMessage string
	history       string // rendered prior-conversation turns (from extraMessages)

	// userContextBlock and evidenceIndex mirror reActCreatePrompt3's human-message
	// context. They are resolved ONCE at construction, not per humanText() call:
	// react_3 builds its human message a single time (PartialVariables on the
	// prompt template), whereas react_4 re-renders it on every Plan() iteration —
	// so computing them inline would turn a once-per-turn DB read
	// (fetchEvidenceIndex) into a per-iteration one.
	userContextBlock string
	// executionTargetsBlock lists the clusters/accounts calls can target;
	// computed once per planner, like userContextBlock.
	executionTargetsBlock string
	evidenceIndex         string
	orchestratorMode      bool
	humanPrompt           prompts.PromptTemplate

	// Notebook is the durable investigation state. It is derived at the start of
	// every Plan() from the update_notebook steps in intermediateSteps (see
	// refreshNotebookFromSteps) and feeds persistence, critique and memory
	// extraction. The human message shows only the turn-start snapshot
	// (turnStartNotebook); in-turn updates stay in the replayed history. It is
	// also serialized in Marshal so it survives a suspend/resume round-trip.
	Notebook string
	// notebookAgentID identifies the synthetic llm_conversation_agent row used
	// to expose the evolving notebook in the UI. notebookUpdateCount is carried
	// with it so suspend/resume updates the same row and preserves its breadcrumb.
	notebookAgentID     string
	notebookUpdateCount int
	persistedNotebook   string
	// notebookV2 is set when the run uses the structured update_notebook_v2 plan
	// (resolveNotebookV2Enabled). plan is recomputed from the turn's steps on
	// every Plan() call (planFromSteps) and never stored as its own state.
	// persistedPlanState is the plan JSON last written for the UI.
	notebookV2         bool
	plan               []toolcore.PlanStep
	persistedPlanState string
	// planReasked records plan requirements already enforced with a re-ask, so
	// each is sent back at most once (transient; a resume may re-ask once more).
	planReasked map[string]bool
	// notebookReplaceKey identifies the full-replacement update_notebook call
	// already applied to Notebook, so later Plan calls build on it instead of
	// resetting to it and re-appending the entries that followed.
	notebookReplaceKey string

	stepCount int
	// planCallCount is transient and identifies the first Plan invocation for
	// this planner instance even when restored history already contains steps.
	planCallCount int
	// turnStartedAt is the timestamp rendered into the human message. It is
	// captured once per turn (and saved across a mid-turn suspend/resume) rather
	// than on every Plan() call: the human message sits right after the system prompt, so a
	// per-second clock there changed the prompt prefix on every tool step and
	// defeated provider prefix caching for the whole tool loop (#39633). react_3
	// already renders its human message once per turn. Time math is unaffected:
	// the model is told to use [[Time:...]] macros, resolved at tool execution.
	turnStartedAt time.Time
	// turnStartNotebook is the notebook rendered into the human message: the
	// state at the start of the turn, saved across a suspend/resume. In-turn
	// update_notebook calls stay in the replayed history instead of rewriting
	// this block, because the human message sits right after the system prompt
	// and any change there cuts the provider's prefix cache for the whole tool
	// history (#39633). nil until first captured.
	turnStartNotebook *string

	// enableCritique is the per-request critique override (request.EnableCritique).
	// maxRefinementAttempts bounds the refine loop. Both are derived at
	// construction, not conversation state, so they are re-set on resume and need
	// no serialization.
	enableCritique        bool
	maxRefinementAttempts int

	// refinementData carries every (rejected answer, critique feedback) pair the
	// turn has accumulated so the redirect survives across executor iterations —
	// when a refinement produces a tool call, Plan() returns to the executor and
	// the next call rebuilds messages from intermediateSteps, which do NOT contain
	// the rejected answer or feedback. buildMessages replays these pairs so the
	// model keeps the critique redirect in view (matches react_3's refinementData).
	//
	// It is turn-scoped but persisted: a struct field (so it survives across
	// iterations, since the executor reuses one planner instance per turn) AND
	// marshaled, so a refinement that triggers a write tool call and suspends the
	// turn for approval does not lose the critique redirect on resume. Plan()
	// clears it at the start of a fresh turn (empty intermediateSteps), so a turn
	// that exhausted its refinement budget still cannot disable critique for the
	// rest of the conversation. The attempt count is derived from its length.
	refinementData []refinementRecord
}

// refinementRecord is one rejected-answer / critique-feedback pair (see
// NBReActPlanner4.refinementData). StepIndex is len(intermediateSteps) at the
// moment the refinement was recorded, so buildMessages can splice the redirect
// back into its true chronological position — before any tool step the redirect
// went on to trigger, not after it. Fields are exported so refinementData
// survives a mid-turn suspend/resume via Marshal/Unmarshal.
type refinementRecord struct {
	Answer    string
	Feedback  string
	StepIndex int
	// PlanGate marks a redirect from the open-plan finish check rather than the
	// critiquer: its Feedback is shown verbatim and it does not use up the
	// critique budget (see critiqueAttempts / planGateRejections).
	PlanGate bool `json:",omitempty"`
	// ApprovalDenied: the turn had a declined approval when this was recorded.
	ApprovalDenied bool `json:",omitempty"`
}

// NewReActAgent4 initializes the ReAct4 planner. It resolves the agent's tool
// set the same way NewReActAgent3 does (GetSupportedTools + client tools) and
// additionally injects the update_notebook control tool when the agent runs with
// a notebook, so the model can maintain investigation state via a native tool
// call. See docs/planner_react_4.md.
func NewReActAgent4(ctx *security.RequestContext, request NBAgentRequest, nbAgent NBAgent, systemMessage string, extraMessages []prompts.MessageFormatter, initialNotebook string) (*NBReActPlanner4, error) {
	notebookV2 := resolveNotebookV2Enabled(request, nbAgent)
	tools, agentAdditionalPrompt := resolveReact4Tools(ctx, request, nbAgent, systemMessage)
	tools = ToolsForPrompt(ctx, request.AccountId, tools)
	isTopLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
	llmTools := withReact4ThoughtSchemas(nbToolsToLlmTools(tools))
	if notebookV2 {
		llmTools = withReact4PlanStepSchemas(llmTools)
	}
	if isTopLevel && !config.Config.MemoryRefsInAnswer && hasMemoryIndex(request.MemoryContext) {
		llmTools = withReact4MemoryAttributionSchemas(llmTools)
	}

	// First-name greeting personalisation, top-level turns only (sub-agents don't
	// greet) — same gate reActCreatePrompt3 applies.
	userContextBlock := ""
	if isTopLevel {
		userContextBlock = renderUserContextBlock(ctx)
	}
	orchMode, _ := resolveOrchestratorRoleModes(request)
	evidenceIndex := ""
	if isTopLevel {
		evidenceIndex = fetchEvidenceIndex(ctx, request)
	}

	return &NBReActPlanner4{
		userContextBlock:      userContextBlock,
		executionTargetsBlock: renderExecutionTargetsBlock(ctx, request, tools),
		evidenceIndex:         evidenceIndex,
		orchestratorMode:      orchMode,
		humanPrompt:           newReact4HumanPromptTemplate(),
		ctx:                   ctx,
		request:               request,
		nbAgent:               nbAgent,
		tools:                 tools,
		llmTools:              llmTools,
		systemMessage:         composeReact4SystemMessage(ctx, request, nbAgent, systemMessage, agentAdditionalPrompt, tools),
		history:               messageFormatterToString(extraMessages),
		Notebook:              initialNotebook,
		notebookV2:            notebookV2,
		stepCount:             0,
		enableCritique:        request.EnableCritique,
		maxRefinementAttempts: depthRefinementBudget(ctx, 2),
	}, nil
}

// resolveReact4Tools builds the ReAct4 tool set with the SAME resolution steps
// reActCreatePrompt3 applies for ReAct3 — client tools, account-configured
// tools, default-tool injection (load_skills/shell/watch), and capability
// filtering — so a ReAct4 agent runs with the identical tool surface as its
// ReAct3 counterpart. It additionally injects the update_notebook control tool
// (after FilterTools, so capability filtering never drops it). Returns the tool
// list and the agent's always-on instructions (request.AgentInstructions,
// surfaced separately so the caller can place it in the system message). See
// docs/planner_react_4.md.
func resolveReact4Tools(ctx *security.RequestContext, request NBAgentRequest, nbAgent NBAgent, systemMessage string) ([]toolcore.NBTool, string) {
	// Defensive copy: GetSupportedTools may return a slice backed by a shared
	// array (e.g. custom_agent's per-instance tool cache). The append operations
	// below would otherwise mutate that shared backing array. reActCreatePrompt3
	// copies for the same reason.
	// Request-aware, as ReAct3 and the dispatch-time auth check resolve it: an
	// agent's mode can narrow its tools (remediation's strict check drops its cloud
	// CLI), and offering the unnarrowed set had the model call tools dispatch then
	// rejected (aws_execute in remediation's planning turn).
	supported := SupportedToolsForRequest(ctx, nbAgent, request)
	tools := make([]toolcore.NBTool, len(supported))
	copy(tools, supported)

	// Client tools take priority in the list, mirroring reActCreatePrompt3.
	if len(request.ClientTools) > 0 {
		clientTools := make([]toolcore.NBTool, 0, len(request.ClientTools))
		for _, ct := range request.ClientTools {
			clientTools = append(clientTools, toolcore.NewClientToolWrapper(ct))
		}
		tools = append(clientTools, tools...)
	}

	// Account-configured tools. The always-on text is resolved once per agent
	// run by the executor into request.AgentInstructions (#40899).
	_, configuredTools, _ := AgentAdditionalInstructionsAndToolsAndConfigs(ctx, request.AccountId, nbAgent.GetName())
	for _, ct := range configuredTools {
		if t, ok := toolcore.GetNBTool(request.AccountId, ct); ok {
			tools = append(tools, t)
		} else {
			ctx.GetLogger().Warn("react4: configured tool not found, skipping", "tool", ct)
		}
	}

	// Default-tool injection (load_skills when the agent has KB mappings, plus
	// shell / watch tools). SkillListsMenu is appended for the <skill-lists>
	// detection that gates load_skills — same call react_3 makes.
	tools = FilterAndInjectDefaultTools(request.AccountId, nbAgent, systemMessage+request.SkillListsMenu, tools, request.Capabilities, request.KnowledgePolicy)

	// Capability-based filtering (parity with reActCreatePrompt3's final FilterTools).
	tools = FilterTools(tools, request.Capabilities)
	tools = strictCheckTools(ctx, nbAgent, request, tools)

	// The update_notebook control tool is added AFTER FilterTools so capability
	// filtering never removes it. In ReAct3 the notebook was an inline XML tag;
	// in ReAct4 it is a native tool call.
	if ResolveAgentNotebookEnabled(nbAgent) {
		notebookTool := toolcore.NotebookToolName
		if resolveNotebookV2Enabled(request, nbAgent) {
			notebookTool = toolcore.NotebookV2ToolName
		}
		tools = ensureNotebookTool(ctx, request.AccountId, tools, notebookTool)
	}

	return tools, request.AgentInstructions
}

// composeReact4SystemMessage assembles the ReAct4 system prefix: the react_4
// base prompt (native-tool operating instructions, notebook discipline, shared
// rules — no XML action grammar), then the account-configured
// <additional_agent_prompt>, then the agent's domain prompt. reActCreatePrompt3's
// react_3 base is XML-specific and deliberately bypassed. All three parts are
// stable per (agent, account) so the cached system prefix is preserved.
func composeReact4SystemMessage(ctx *security.RequestContext, request NBAgentRequest, nbAgent NBAgent, agentPrompt, additionalAgentPrompt string, tools []toolcore.NBTool) string {
	var parts []string
	if base := renderReact4Base(ctx, request, nbAgent, tools); strings.TrimSpace(base) != "" {
		parts = append(parts, base)
	}
	if ResolveAgentAccountContextEnabled(nbAgent) {
		if accountContext := renderAccountContextBlock(request.AccountContext); accountContext != "" {
			parts = append(parts, accountContext)
		}
	}
	if strings.TrimSpace(additionalAgentPrompt) != "" {
		parts = append(parts, fmt.Sprintf("<additional_agent_prompt>\n%s\n</additional_agent_prompt>", additionalAgentPrompt))
	}
	if strings.TrimSpace(agentPrompt) != "" {
		parts = append(parts, agentPrompt)
	}
	return strings.Join(parts, "\n\n")
}

// ensureNotebookTool appends the registered update_notebook tool to tools when
// no notebook-family tool is already present. Instantiated via the tool registry
// because agents/core cannot import the tools package (import cycle).
func ensureNotebookTool(ctx *security.RequestContext, accountId string, tools []toolcore.NBTool, toolName string) []toolcore.NBTool {
	for _, t := range tools {
		if isNotebookToolName(t.Name()) {
			return tools
		}
	}
	if nb, ok := toolcore.GetNBTool(accountId, toolName); ok {
		return append(tools, nb)
	}
	ctx.GetLogger().Warn("react4: notebook tool not registered; notebook tool call will be unavailable", "tool", toolName)
	return tools
}

// renderReact4Base renders the provider-native planner contract. Built-in agents
// receive the same role gates and shared fragments as react_3. Database-backed
// custom agents receive the compact custom base plus only the generally applicable
// time and security fragments; their stored instructions define everything else.
// Returns "" on any load/render error; the caller falls back to the agent prompt.
func renderReact4Base(ctx *security.RequestContext, request NBAgentRequest, agent NBAgent, tools []toolcore.NBTool) string {
	basePromptName := react4BasePromptName(agent)
	base, baseErr := nbprompts.GetPromptStrict(ctx.GetContext(), basePromptName, request.AccountId)
	if baseErr != nil || strings.TrimSpace(base) == "" {
		ctx.GetLogger().Error("react4: failed to load base prompt; using agent prompt only", "error", baseErr)
		return ""
	}

	notebookEnabled := ResolveAgentNotebookEnabled(agent)
	hypothesisModeEnabled := resolveHypothesisModeEnabled(request, agent)
	orchestratorMode, executorMode := resolveOrchestratorRoleModes(request)
	promptVariant := llmruntime.PromptVariantFromCtx(ctx)
	if promptVariant == llmruntime.PromptVariantLean {
		notebookEnabled = false
		hypothesisModeEnabled = false
		orchestratorMode = false
	}
	isInvestigation := promptVariant != llmruntime.PromptVariantLean

	// Fragment lookups use an empty account ID (include-only), matching react_3.
	// Custom agents deliberately skip built-in-only fragments rather than paying
	// their DB/cache lookup cost merely to omit their text from the template.
	timeHandlingRules, timeErr := nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptTimeHandlingRules, "")
	securityRules, securityErr := nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptSecurityRules, "")
	var contextManagementRules, dataProtectionRules, codeAnalysisRules, memoryConsumptionRules string
	var builtInFragErr error
	if basePromptName == nbprompts.PromptReact4Base {
		var err1, err2, err3, err4 error
		contextManagementRules, err1 = nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptContextContinuity, "")
		dataProtectionRules, err2 = nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptDataProtectionRules, "")
		codeAnalysisRules, err3 = nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptCodeAnalysisRules, "")
		memoryConsumptionRules, err4 = nbprompts.GetPromptStrict(ctx.GetContext(), nbprompts.PromptMemoryConsumptionRules, "")
		builtInFragErr = errors.Join(err1, err2, err3, err4)
	}
	if fragErr := errors.Join(timeErr, securityErr, builtInFragErr); fragErr != nil {
		ctx.GetLogger().Error("react4: failed to load shared-rule fragment; using agent prompt only", "error", fragErr)
		return ""
	}

	isTopLevel := request.ParentAgentId == "" || request.ParentAgentId == request.AgentId
	vars := []string{
		"notebook_enabled", "notebook_v2_enabled", "hypothesis_mode_enabled", "is_top_level", "orchestrator_mode", "executor_mode",
		"delegate_agent_enabled", "is_investigation", "grounding_enabled",
		"context_management_rules", "time_handling_rules", "data_protection_rules",
		"code_analysis_rules", "security_rules", "memory_consumption_rules", "async_completion_rules",
	}
	tmpl := prompts.NewPromptTemplate(base, vars)
	out, err := tmpl.Format(map[string]any{
		"grounding_enabled":       resolveOrchestratorGroundingEnabled(request, agent),
		"notebook_enabled":        notebookEnabled,
		"notebook_v2_enabled":     notebookEnabled && resolveNotebookV2Enabled(request, agent),
		"hypothesis_mode_enabled": hypothesisModeEnabled,
		"is_investigation":        isInvestigation,
		// Gates the DELEGATION section. react_4 shipped with the delegate_agent
		// TOOL available but no guidance on when to use it, so the model kept
		// multi-step discovery inline: on one comparison case the orchestrator made
		// 31 LLM calls under react_4 versus 9 under react_3, and orchestrator calls
		// carry the full accumulated context. Same gate react_3 uses.
		"delegate_agent_enabled":   HasDelegateAgentTool(tools),
		"is_top_level":             isTopLevel,
		"orchestrator_mode":        orchestratorMode,
		"executor_mode":            executorMode,
		"context_management_rules": contextManagementRules,
		"time_handling_rules":      timeHandlingRules,
		"data_protection_rules":    dataProtectionRules,
		"code_analysis_rules":      codeAnalysisRules,
		"security_rules":           securityRules,
		"memory_consumption_rules": memoryConsumptionRules,
		"async_completion_rules":   asyncCompletionRules(agent),
	})
	if err != nil {
		ctx.GetLogger().Error("react4: failed to render base prompt; using agent prompt only", "error", err)
		return ""
	}
	return out
}

// react4BasePromptName keeps database-backed custom agents isolated from the
// built-in orchestration, infrastructure, delegation, and hypothesis guidance.
// It mirrors react3BasePromptName; all built-in agents retain react_4_base.
func react4BasePromptName(agent NBAgent) string {
	if _, ok := agent.(*nbCustomAgent); ok {
		return nbprompts.PromptReact4CustomBase
	}
	return nbprompts.PromptReact4Base
}

func (o *NBReActPlanner4) GetTools() []toolcore.NBTool { return o.tools }

// toolResultCanChange reports whether the planner's tool named name declares
// that its result can change between identical calls (toolcore.ResultCanChange).
func (o *NBReActPlanner4) toolResultCanChange(name string) bool {
	for _, t := range o.tools {
		if t != nil && strings.EqualFold(t.Name(), name) {
			return toolcore.ResultCanChange(t)
		}
	}
	return false
}

// agentName is a nil-safe accessor for logging. nbAgent is always set in
// production, but parseCompletion and the critique paths are exercised directly
// by unit tests that build a bare planner — the same reason the ctx accesses are
// guarded. Centralised so call sites cannot drift back to a raw
// o.nbAgent.GetName(), which is how two of these ended up unguarded.
func (o *NBReActPlanner4) agentName() string {
	if o.nbAgent == nil {
		return ""
	}
	return o.nbAgent.GetName()
}

// GetNotebook satisfies NBAgentNotebookProvider.
func (o *NBReActPlanner4) GetNotebook() string { return o.Notebook }

// react4PersistentState is the planner state carried across a suspend/resume
// boundary. stepCount is re-seeded from intermediateSteps in Plan(), and the
// critique budget/override are re-derived at construction, so neither is stored;
// refinementData is stored so a refinement that triggered a write-approval
// suspend keeps its critique redirect on resume.
type react4PersistentState struct {
	Notebook            string             `json:"notebook"`
	NotebookAgentID     string             `json:"notebook_agent_id,omitempty"`
	NotebookUpdateCount int                `json:"notebook_update_count,omitempty"`
	PersistedNotebook   string             `json:"persisted_notebook,omitempty"`
	RefinementData      []refinementRecord `json:"refinement_data,omitempty"`
	NotebookReplaceKey  string             `json:"notebook_replace_key,omitempty"`
	// TurnStartedAt and TurnStartNotebook keep the human message identical
	// across a mid-turn suspend/resume, so the resumed prompt still extends the
	// pre-suspend one.
	TurnStartedAt     time.Time `json:"turn_started_at,omitzero"`
	TurnStartNotebook *string   `json:"turn_start_notebook,omitempty"`
}

func (o *NBReActPlanner4) Marshal() ([]byte, error) {
	return common.MarshalJson(react4PersistentState{
		Notebook:            o.Notebook,
		NotebookAgentID:     o.notebookAgentID,
		NotebookUpdateCount: o.notebookUpdateCount,
		PersistedNotebook:   o.persistedNotebook,
		RefinementData:      o.refinementData,
		NotebookReplaceKey:  o.notebookReplaceKey,
		TurnStartedAt:       o.turnStartedAt,
		TurnStartNotebook:   o.turnStartNotebook,
	})
}

func (o *NBReActPlanner4) Unmarshal(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var state react4PersistentState
	if err := common.UnmarshalJson(data, &state); err != nil {
		return fmt.Errorf("react4: unmarshal planner state: %w", err)
	}
	o.Notebook = state.Notebook
	o.notebookAgentID = state.NotebookAgentID
	o.notebookUpdateCount = state.NotebookUpdateCount
	o.persistedNotebook = state.PersistedNotebook
	o.refinementData = state.RefinementData
	o.notebookReplaceKey = state.NotebookReplaceKey
	o.turnStartedAt = state.TurnStartedAt
	o.turnStartNotebook = state.TurnStartNotebook
	return nil
}

// Plan runs one native-tool-calling iteration: refresh the notebook from prior
// steps, build the native message list, call the model with tool definitions,
// and translate the returned tool calls (or the final text) into the executor's
// neutral action/finish contract.
//
// When the turn produces a final answer (no tool calls), the answer is passed
// through the critique gate: if the critiquer rejects it and refinement budget
// remains, the rejected answer + feedback are recorded in refinementData and the
// model re-prompted — the react_4 analog of react_3's critique/refine pass. A
// refine turn that instead calls more tools returns those actions to the
// executor, so refinement can deepen the investigation, not just reword; because
// refinementData is replayed by buildMessages, the redirect survives that
// round-trip (the rejected answer + feedback are not in intermediateSteps). The
// budget (maxRefinementAttempts) is counted across the whole turn via
// len(refinementData), not reset per iteration.
func (o *NBReActPlanner4) Plan(
	ctx context.Context,
	intermediateSteps []NBAgentPlannerToolActionStep,
	input string,
) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	actions, finish, err := o.planTurn(ctx, intermediateSteps, input)
	// Only the answer the planner returns is attributed, not one it rejected.
	if err == nil && finish != nil && finish.memoryUsed != nil {
		o.saveMemoryUsed(finish.memoryUsed)
	}
	return actions, finish, err
}

func (o *NBReActPlanner4) planTurn(
	ctx context.Context,
	intermediateSteps []NBAgentPlannerToolActionStep,
	input string,
) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	o.resetTurnStateOnFreshTurn(intermediateSteps)
	// Resume safety: stepCount is not marshaled, so a resumed conversation starts
	// a fresh planner with stepCount == 0. Re-seed it from the prior step count so
	// new DisplayIDs (E<n>) and synthesized tool-call IDs continue past the
	// pre-suspension steps instead of colliding with them. The highest
	// DisplayID wins over the step count: a failed step replaced in place by its
	// successful retry carries a newer number without growing the list, and
	// re-using that number would show the model two results with the same E<n>.
	o.stepCount = nextStepCountSeed(intermediateSteps)
	if o.notebookV2 {
		o.refreshPlanFromSteps(intermediateSteps)
	} else {
		o.refreshNotebookFromSteps(intermediateSteps)
	}
	firstPlanCallOfTurn := o.beginPlanCall()

	clarificationContinuationPending := needsClarificationContinuation(intermediateSteps)
	plannerInput := input
	if clarificationContinuationPending {
		plannerInput = clarificationContinuationInput(o.request.QueryConfig.OriginalUserQuery, input)
	}
	messages := o.buildMessages(plannerInput, intermediateSteps)
	messages = attachments.AppendImagesToLastHumanMessage(messages, o.request.Images)
	if note, ok := finalIterationsNote(ctx); ok {
		messages = appendNoteToLastMessage(messages, note)
	}
	if o.notebookV2 {
		if note := planNote(o.plan, intermediateSteps, o.planSignals(ctx)); note != "" {
			messages = appendNoteToLastMessage(messages, note)
		}
	}
	clarificationContinuationRetried := false
	textToolCallRetried := false
	placeholderRetried := false

	for {
		// Only advertise tools when there is at least one: several providers
		// (OpenAI, Anthropic, Gemini) reject a request that carries an empty tools
		// array with a 400, so pass WithTools only when llmTools is non-empty.
		opts := []llms.CallOption{llms.WithTemperature(0.0)}
		thinkingLevel := ""
		if o.orchestratorDeepThinking(firstPlanCallOfTurn) {
			agentName := o.agentName()
			provider := llmruntime.GetLLMProvider(o.ctx, o.request.AccountId, agentName, true, o.request.ConversationId)
			model := llmruntime.GetLLMModelName(o.ctx, o.request.AccountId, provider, agentName, true, o.request.ConversationId)
			thinkingLevel = resolveOrchestratorThinkingLevel(model)
		}
		// Agent-level policy remains the final authority, matching ReAct3.
		if level := ResolveAgentThinkingLevel(o.nbAgent); level != "" {
			thinkingLevel = level
		}
		if thinkingLevel != "" {
			opts = append(opts, llmruntime.WithThinkingLevel(thinkingLevel))
		}
		if len(o.llmTools) > 0 {
			opts = append(opts, llms.WithTools(o.llmTools))
		}
		// Replay the reasoning signatures for every prior tool call in this
		// turn's reconstructed history. Without them a thinking model rejects
		// the whole request once any tool step exists (see thoughtSignatureOption).
		if sigOpt := thoughtSignatureOption(intermediateSteps); sigOpt != nil {
			opts = append(opts, sigOpt)
		}
		agentCtx := o.resolveAgentContext()
		result, err := llmruntime.GenerateAndTrackLLMContent(
			agentCtx, o.request.UserId, o.request.AccountId, o.request.ConversationId,
			o.request.MessageId, o.request.AgentId, false, messages, true,
			opts...,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("react4: llm generate: %w", err)
		}
		if result == nil || len(result.Choices) == 0 {
			// Treated as a parse failure so the executor's failed-step /
			// consecutive-failure handling engages, matching react_3.
			return nil, nil, fmt.Errorf("react4: empty completion (no choices): %w", ErrParseFailure)
		}

		stepCountBeforeParse := o.stepCount
		actions, finish, perr := o.parseCompletion(result.Choices[0])
		if perr == nil && finish == nil && o.agentName() == "elastic_search_metrics" {
			o.useFirstExplicitMetricsQuery(actions, intermediateSteps)
		}
		// A tool call written as text gets one corrective re-prompt here. The
		// executor has no retry for ErrParseFailure — it stops the loop and
		// summarizes — so without this the run ends with the work undone.
		if errors.Is(perr, errReact4TextToolCall) {
			// The rejected text is logged because it is persisted nowhere else:
			// without it a false positive or a new leaked shape is invisible.
			leaked := common.TruncateHead(result.Choices[0].Content, textToolCallLogBytes)
			if !textToolCallRetried {
				textToolCallRetried = true
				messages = append(messages, textToolCallRetryMessages(result.Choices[0].Content)...)
				o.ctx.GetLogger().Warn("react4: model wrote a tool call as text; re-prompting once",
					"agent", o.agentName(), "text", leaked)
				continue
			}
			o.ctx.GetLogger().Warn("react4: model wrote a tool call as text again after the re-prompt; giving up",
				"agent", o.agentName(), "text", leaked)
		}
		// A final answer that is only "..." (#44202): ask once for the full
		// answer, then fall back to this turn's last real answer. Accepting it
		// would show the user "..." as the whole reply.
		if errors.Is(perr, errReact4PlaceholderAnswer) {
			if !placeholderRetried {
				placeholderRetried = true
				messages = append(messages, placeholderRetryMessages(result.Choices[0].Content)...)
				o.ctx.GetLogger().Warn("react4: final answer was only a placeholder; re-prompting once", "agent", o.agentName())
				continue
			}
			if prev := o.lastRealRefinedAnswer(); prev != "" {
				o.ctx.GetLogger().Warn("react4: final answer was a placeholder again; using this turn's previous answer",
					"agent", o.agentName(), "refinementsUsed", o.critiqueAttempts())
				o.refinementData = nil
				return nil, &NBAgentPlannerFinishAction{Data: prev, Log: prev, IsTerminal: true}, nil
			}
			o.ctx.GetLogger().Warn("react4: final answer was a placeholder again; giving up", "agent", o.agentName())
		}
		// A plan requirement the response ignored (#41443): the calls are
		// dropped and the model asked once to record the plan alongside them.
		// The note is appended to the tail, so the cached prefix holds.
		if perr == nil && finish == nil && o.notebookV2 {
			if key, req := planRequirement(o.plan, intermediateSteps, o.planSignals(ctx)); req != "" && !o.planReasked[key] && !actionsUpdatePlan(actions) {
				if o.planReasked == nil {
					o.planReasked = map[string]bool{}
				}
				o.planReasked[key] = true
				o.stepCount = stepCountBeforeParse
				messages = appendNoteToLastMessage(messages, "Required before these calls: "+req)
				o.ctx.GetLogger().Info("react4: plan requirement re-asked", "agent", o.agentName(), "requirement", key)
				continue
			}
		}
		// Tool calls to dispatch, or a hard parse error: hand straight back to
		// the executor. Only a final answer (finish != nil) is critiqued.
		if perr != nil || finish == nil {
			return actions, finish, perr
		}
		if clarificationContinuationPending && !clarificationContinuationRetried {
			clarificationContinuationRetried = true
			messages = append(messages, clarificationContinuationMessages(finish.Data)...)
			o.ctx.GetLogger().Info("react4: rejected first terminal answer after clarification without subsequent evidence",
				"agent", o.agentName())
			continue
		}

		// Open-plan finish check (#41443): deterministic, no model call, and ahead
		// of the critique so the critiquer never has to spot an untested
		// hypothesis. Recorded like a critique redirect so it survives a tool call
		// and a resume; after maxPlanGateRejections the answer is accepted with
		// the open steps named.
		if o.notebookV2 {
			if feedback := planGateFeedback(o.plan); feedback != "" {
				if o.planGateRejections() < maxPlanGateRejections {
					o.refinementData = append(o.refinementData, refinementRecord{
						Answer: finish.Data, Feedback: feedback, StepIndex: len(intermediateSteps), PlanGate: true,
					})
					o.ctx.GetLogger().Info("react4: plan gate sent the answer back",
						"agent", o.agentName(), "open_steps", len(openPlanSteps(o.plan)), "plan_steps", len(o.plan),
						"rejection", o.planGateRejections())
					messages = append(messages, o.redirectMessages(o.refinementData[len(o.refinementData)-1])...)
					continue
				}
				finish.Data += unresolvedPlanLine(o.plan)
				o.ctx.GetLogger().Info("react4: plan gate budget used; answering with open steps",
					"agent", o.agentName(), "open_steps", len(openPlanSteps(o.plan)), "plan_steps", len(o.plan))
			}
		}

		critiqueAllowed := o.shouldCritique(intermediateSteps)
		if !critiqueAllowed || o.critiqueAttempts() >= o.maxRefinementAttempts {
			if critiqueAllowed && o.maxRefinementAttempts > 0 && o.critiqueAttempts() >= o.maxRefinementAttempts {
				captureClaimBudgetStop(o.ctx, o.request, "react4", o.agentName(), plannerInput, finish.Data, o.Notebook, intermediateSteps)
			}
			// Quick depth: count the skipped critique instead of dropping the run
			// from the critique numbers.
			if critiqueAllowed && o.maxRefinementAttempts == 0 {
				MetricsCritiqueDecision(o.agentName(), "skipped_depth", 0)
			}
			// Log the gate inputs on the skip path, exactly as react_3 does
			// ("reactagent3: skipping critique"). Without this the accept and
			// the never-ran cases are indistinguishable in logs — a silently
			// disabled critiquer looks identical to one that approved every
			// answer, which is how a whole suite of un-critiqued answers can
			// pass unnoticed.
			o.ctx.GetLogger().Info("react4: skipping critique",
				"enableCritique", o.enableCritique,
				"isTopLevel", o.isTopLevel(),
				"isInvestigation", IsInvestigationRequestTask(o.request.Query),
				"approvalDenied", hasApprovalDenied(intermediateSteps),
				"refinementsUsed", o.critiqueAttempts(),
				"maxRefinements", o.maxRefinementAttempts,
				"agent", o.agentName())
			// Answer accepted (or budget exhausted): drop the turn's refinement
			// carry so a stale redirect can't leak into a later answer.
			o.refinementData = nil
			return nil, finish, nil
		}

		// Continuing this exact request lets the critiques reuse its prompt
		// cache and see earlier refinement rounds; nil keeps the standalone path.
		var conv *critiqueConversation
		if config.Config.CritiqueContinuationEnabled {
			answer := result.Choices[0].Content
			if strings.TrimSpace(answer) == "" {
				answer = finish.Data
			}
			conv = newCritiqueConversation(agentCtx, o.request.AccountId, messages, answer, opts, intermediateSteps, o.compressionActive(intermediateSteps))
		}
		decision, feedback := o.runCritique(plannerInput, o.flattenTranscript(intermediateSteps), finish.Data, intermediateSteps, conv)
		if !strings.EqualFold(decision, "refine") || strings.TrimSpace(feedback) == "" {
			o.ctx.GetLogger().Info("react4: critique accepted answer",
				"decision", decision, "attempts", o.critiqueAttempts(), "agent", o.agentName())
			o.refinementData = nil
			return nil, finish, nil
		}

		// Record the rejection so it survives across executor iterations (see
		// refinementData); stepIndex anchors it after the steps that already
		// exist so buildMessages can order it before any tool step the redirect
		// triggers next. Also append it to this call's local messages so an
		// in-loop retry that stays in final-answer territory sees the redirect
		// immediately.
		approvalDenied := hasApprovalDenied(intermediateSteps)
		o.refinementData = append(o.refinementData, refinementRecord{
			Answer:         finish.Data,
			Feedback:       feedback,
			StepIndex:      len(intermediateSteps),
			ApprovalDenied: approvalDenied,
		})
		o.ctx.GetLogger().Info("react4: critique requested refinement", "attempt", o.critiqueAttempts())
		if err := saveCritiqueCard(o.request, feedback); err != nil {
			o.ctx.GetLogger().Error("react4: failed to save critique card", "error", err)
		}
		messages = append(messages, o.refinementMessages(finish.Data, feedback, approvalDenied)...)
	}
}

// resolveAgentContext derives a RequestContext carrying the agent's declared
// CacheScope and Capabilities. It mirrors reActCreatePrompt3's cache-scope
// resolution: if ClientTools are present (per-chat dynamic tools injected into
// the prompt), the scope is downgraded to Conversation so they cannot share an
// Account-scope cache across sessions.
func (o *NBReActPlanner4) resolveAgentContext() *security.RequestContext {
	cacheScope := llmruntime.CacheScopeConversation
	if cacheProvider, ok := o.nbAgent.(NBAgentCacheScopeProvider); ok {
		cacheScope = cacheProvider.GetCacheScope()
	}
	if len(o.request.ClientTools) > 0 && cacheScope != llmruntime.CacheScopeConversation {
		if o.ctx != nil && o.ctx.GetLogger() != nil {
			o.ctx.GetLogger().Debug("react4: downgrading cache scope to conversation due to client tools",
				"agent", o.nbAgent.GetName(), "from", cacheScope)
		}
		cacheScope = llmruntime.CacheScopeConversation
	}
	baseCtx := context.Background()
	if o.ctx != nil && o.ctx.GetContext() != nil {
		baseCtx = o.ctx.GetContext()
	}
	if o.ctx == nil {
		return security.NewRequestContext(
			context.WithValue(
				context.WithValue(baseCtx, llmruntime.ContextKeyCacheScope, cacheScope),
				llmruntime.ContextKeyCapabilities, o.request.Capabilities,
			),
			nil, nil, nil, nil,
		)
	}
	return security.NewRequestContext(
		context.WithValue(
			context.WithValue(baseCtx, llmruntime.ContextKeyCacheScope, cacheScope),
			llmruntime.ContextKeyCapabilities, o.request.Capabilities,
		),
		o.ctx.GetSecurityContext(),
		o.ctx.GetLogger(),
		o.ctx.GetTracer(),
		o.ctx.GetMeter(),
	)
}

// needsClarificationContinuation reports whether the latest substantive step is
// a successful ask_clarification result. On resume that result contains the
// user's answer, but it is not evidence that the requested inspection happened.
// ReAct4 previously accepted an immediate final answer at this point and could
// claim it had inspected resources while executing zero post-clarification
// tools. Notebook control steps are ignored because they add no external
// evidence; any other later step clears the guard.
func needsClarificationContinuation(steps []NBAgentPlannerToolActionStep) bool {
	for i := len(steps) - 1; i >= 0; i-- {
		step := &steps[i]
		if isNotebookToolName(step.Action.Tool) {
			continue
		}
		return strings.EqualFold(step.Action.Tool, "ask_clarification") && step.Status == ToolStatusSuccess
	}
	return false
}

func clarificationContinuationInput(originalQuery, clarificationResponse string) string {
	originalQuery = strings.TrimSpace(originalQuery)
	clarificationResponse = strings.TrimSpace(clarificationResponse)
	if originalQuery == "" || strings.EqualFold(originalQuery, clarificationResponse) {
		return clarificationResponse
	}
	return "Original task:\n" + originalQuery + "\n\nUser's clarification response:\n" + clarificationResponse
}

func clarificationContinuationMessages(rejectedAnswer string) []llms.MessageContent {
	return []llms.MessageContent{
		{
			Role:  llms.ChatMessageTypeAI,
			Parts: []llms.ContentPart{llms.TextContent{Text: rejectedAnswer}},
		},
		{
			Role: llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{llms.TextContent{Text: "The user has answered your clarification, but no investigation tool has run since that answer. " +
				"Do not claim that you inspected or verified anything without evidence. Continue the original task now: call the appropriate native tool(s) if the answer supplied the missing target. " +
				"If no tool is actually needed, answer directly and explicitly avoid claiming an inspection occurred."}},
		},
	}
}

// refinementMessages renders one rejected-answer / feedback pair as the
// assistant(answer) + human(feedback) turns that carry the critique redirect.
func (o *NBReActPlanner4) refinementMessages(answer, feedback string, approvalDenied bool) []llms.MessageContent {
	return []llms.MessageContent{
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: answer}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: react4RefinementMessage(feedback, approvalDenied)}}},
	}
}

// redirectMessages renders one recorded redirect: plan-gate feedback verbatim,
// critique feedback through react4RefinementMessage.
func (o *NBReActPlanner4) redirectMessages(rd refinementRecord) []llms.MessageContent {
	if !rd.PlanGate {
		return o.refinementMessages(rd.Answer, rd.Feedback, rd.ApprovalDenied)
	}
	return []llms.MessageContent{
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: rd.Answer}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: rd.Feedback}}},
	}
}

// critiqueAttempts counts critique redirects this turn; planGateRejections
// counts open-plan redirects. They have separate budgets.
func (o *NBReActPlanner4) critiqueAttempts() int {
	n := 0
	for _, rd := range o.refinementData {
		if !rd.PlanGate {
			n++
		}
	}
	return n
}

func (o *NBReActPlanner4) planGateRejections() int {
	return len(o.refinementData) - o.critiqueAttempts()
}

// containsActionGrammar reports a react_3 XML or <function=name> call written as text, not prose naming the tags.
func containsActionGrammar(text string) bool {
	for _, tag := range []string{"thought_action", "action", "tool_name", "tool_input", "actions"} {
		if strings.Contains(text, "<"+tag+">") || strings.Contains(text, "</"+tag+">") {
			return true
		}
	}
	return strings.Contains(text, "<function=") && slices.ContainsFunc(functionCallRe.FindAllString(text, -1), isFunctionCall)
}

// qwen3_coder calls Nemotron leaks as text (#38236); inline code matches first, so a quoted call is prose, not a call.
var (
	functionCallRe  = regexp.MustCompile("(?s)`[^`\n]*`|<function=[^>\\s]+>.*?(</function>|<parameter=)")
	functionBlockRe = regexp.MustCompile("(?s)`[^`\n]*`|<function=[^>\\s]+>.*?</function>")
)

func isFunctionCall(match string) bool { return match[0] != '`' }

// stripFunctionCalls removes closed <function=> blocks outside inline code and the stray </tool_call> vLLM leaves behind.
func stripFunctionCalls(text string) string {
	text = functionBlockRe.ReplaceAllStringFunc(text, func(m string) string {
		if isFunctionCall(m) {
			return ""
		}
		return m
	})
	return strings.ReplaceAll(text, "</tool_call>", "")
}

// geminiTextToolCallMarker is the prefix Gemini writes when it serializes a
// function call into text instead of emitting a native call, e.g.
// "call:default_api:qa_browser_click{element:link Troubleshoot,...}".
const geminiTextToolCallMarker = "call:default_api:"

// hermesToolCallMarker opens a Hermes-template call (Qwen, most open-weight models); vLLM
// leaves a fenced or malformed body as text #39704.
const hermesToolCallMarker = "<tool_call>"

// errReact4TextToolCall marks a turn whose text carries a tool call that was
// never dispatched. Plan re-prompts once on it before surfacing the wrapped
// ErrParseFailure to the executor.
var errReact4TextToolCall = errors.New("tool call written as text instead of a native tool call")

// errReact4PlaceholderAnswer marks a final answer with no content, only "..."
// (#44202). Plan re-prompts once on it before surfacing the wrapped
// ErrParseFailure to the executor.
var errReact4PlaceholderAnswer = errors.New("final answer is only a placeholder")

// isPlaceholderAnswer reports whether answer holds nothing but dots, ellipses
// and whitespace. Kept that narrow on purpose: any other short reply ("OK",
// "No", an emoji) can be a real answer.
func isPlaceholderAnswer(answer string) bool {
	return strings.TrimSpace(answer) != "" && strings.Trim(answer, ".…\t\n\r ") == ""
}

// placeholderRetryMessages asks for the full answer after a "..." reply.
func placeholderRetryMessages(reply string) []llms.MessageContent {
	return []llms.MessageContent{
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: reply}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "Your previous reply was only \"...\", " +
			"not an answer. The user sees only your final reply: write the complete final answer now, in full."}}},
	}
}

// lastRealRefinedAnswer is the most recent answer this turn that a review sent
// back for revision and that holds real content; "" when there is none.
func (o *NBReActPlanner4) lastRealRefinedAnswer() string {
	for i := len(o.refinementData) - 1; i >= 0; i-- {
		if a := o.refinementData[i].Answer; strings.TrimSpace(a) != "" && !isPlaceholderAnswer(a) {
			return a
		}
	}
	return ""
}

// textToolCallLogBytes caps how much of a rejected text tool call is logged:
// enough to see its shape, not a whole answer.
const textToolCallLogBytes = 300

// containsTextToolCall reports whether text is an attempted tool call written
// as prose instead of a native call. Used only when the turn produced NO native
// tool call: nothing was dispatched, so treating the text as the final answer
// ships a raw command to the user and ends the run with the work undone.
//
// Each model leaks its own shape — react_3's XML grammar, qwen's
// "<update_notebook>...</update_notebook>", Gemini's
// "call:default_api:<tool>{...}" — so instead of one matcher per shape this
// treats any registered tool name used as a tag or followed directly by call
// syntax ("name{", "name(") as a call. The Gemini/Hermes markers & JSON call
// objects match on their own, since the leaked name may not be a registered
// tool. A bare mention of a tool name in prose ("I used update_notebook to...")
// is not a call.
func containsTextToolCall(text string, tools []toolcore.NBTool) bool {
	if containsActionGrammar(text) || strings.Contains(text, geminiTextToolCallMarker) ||
		strings.Contains(text, hermesToolCallMarker) || containsJSONToolCall(text) {
		return true
	}
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		name := tool.Name()
		if name == "" {
			continue
		}
		if strings.Contains(text, "<"+name+">") || strings.Contains(text, "</"+name+">") ||
			containsCallSyntax(text, name) {
			return true
		}
	}
	return false
}

// containsCallSyntax reports whether name appears as a whole identifier
// immediately followed by "{" or "(".
func containsCallSyntax(text, name string) bool {
	for offset := 0; ; {
		i := strings.Index(text[offset:], name)
		if i < 0 {
			return false
		}
		start := offset + i
		end := start + len(name)
		if (start == 0 || !isIdentByte(text[start-1])) &&
			end < len(text) && (text[end] == '{' || text[end] == '(') {
			return true
		}
		offset = start + 1
	}
}

// Keys of a JSON-serialized tool call across model families: {<name key>: "<tool>", <arg key>: {...}}.
var (
	jsonToolNameKeys = []string{"name", "tool", "tool_name", "action", "function"}
	jsonToolArgKeys  = []string{"arguments", "args", "parameters", "input", "tool_input", "action_input"}
)

// containsJSONToolCall: a JSON object at any depth with a string name key & object args, any
// key order, any registered-or-not tool (#39704). Non-object args (quoted data) & JSON Schema
// args (a tool definition shown in an answer) don't count.
func containsJSONToolCall(text string) bool {
	return len(jsonToolCallSpans(text)) > 0
}

// jsonToolCallSpans returns the [start, end) of each top-level JSON value in text holding a call.
func jsonToolCallSpans(text string) [][2]int {
	var spans [][2]int
	// ponytail: retries Decode at each '{' after a failed parse, so a long
	// malformed answer costs O(n*braces); only runs on no-tool-call turns.
	for i := strings.IndexByte(text, '{'); i >= 0; {
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		var v any
		next := i + 1
		if dec.Decode(&v) == nil {
			next = i + int(dec.InputOffset())
			if isJSONToolCall(v) {
				spans = append(spans, [2]int{i, next})
			}
		}
		j := strings.IndexByte(text[next:], '{')
		if j < 0 {
			return spans
		}
		i = next + j
	}
	return spans
}

// What a removed call leaves behind: a Hermes block, an empty fence, a "metrics = json.dumps()" line.
var (
	hermesBlockRe   = regexp.MustCompile(`(?s)<tool_call>.*?(</tool_call>|$)`)
	emptyFenceRe    = regexp.MustCompile("(?m)^[ \t]*```[A-Za-z]*\\s*```[ \t]*$")
	callResidueLine = regexp.MustCompile(`(?m)^[ \t]*[A-Za-z_][A-Za-z0-9_]*[ \t]*=[ \t]*(json\.(dumps|loads)\(['"]?['"]?\)?)?[ \t]*$`)
)

// stripTextToolCalls removes Hermes, <function=> & JSON calls from text, keeping the prose around them.
func stripTextToolCalls(text string) string {
	text = hermesBlockRe.ReplaceAllString(text, "")
	text = stripFunctionCalls(text)
	var b strings.Builder
	last := 0
	for _, span := range jsonToolCallSpans(text) {
		b.WriteString(text[last:span[0]])
		last = span[1]
	}
	b.WriteString(text[last:])
	text = emptyFenceRe.ReplaceAllString(b.String(), "")
	text = callResidueLine.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

func isJSONToolCall(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if hasJSONKey(v, jsonToolNameKeys, func(x any) bool { s, ok := x.(string); return ok && s != "" }) &&
			hasJSONKey(v, jsonToolArgKeys, func(x any) bool { m, ok := x.(map[string]any); return ok && !isJSONSchemaObject(m) }) {
			return true
		}
		for _, child := range v {
			if isJSONToolCall(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if isJSONToolCall(child) {
				return true
			}
		}
	}
	return false
}

// isJSONSchemaObject reports whether m is an object schema, as in OpenAI or
// Gemini function definitions (Gemini spells the type "OBJECT").
func isJSONSchemaObject(m map[string]any) bool {
	typ, _ := m["type"].(string)
	_, hasProps := m["properties"].(map[string]any)
	return strings.EqualFold(typ, "object") && hasProps
}

func hasJSONKey(m map[string]any, keys []string, ok func(any) bool) bool {
	for _, k := range keys {
		if v, found := m[k]; found && ok(v) {
			return true
		}
	}
	return false
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// textToolCallRetryMessages re-prompts a turn that wrote a tool call as text.
// The leaked text is replayed as the assistant turn so the model sees exactly
// what it did, followed by the correction.
func textToolCallRetryMessages(leaked string) []llms.MessageContent {
	return []llms.MessageContent{
		{
			Role:  llms.ChatMessageTypeAI,
			Parts: []llms.ContentPart{llms.TextContent{Text: leaked}},
		},
		{
			Role: llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{llms.TextContent{Text: "Your previous reply wrote a tool call as text, so no tool ran. " +
				"To use a tool, invoke it through native function calling — never write its name and arguments in your reply. " +
				"If you already have enough evidence, reply with the final answer only."}},
		},
	}
}

// normalizeNativeToolThought keeps only user-displayable intent from the text
// accompanying a provider-native tool call. Models can emit a valid native call
// and also repeat react_3's XML action protocol in Content when XML examples
// remain in prior history or model training. The native call is authoritative;
// persisting or replaying the duplicate XML leaks implementation syntax into the
// UI and teaches the model to repeat it on every subsequent turn.
func normalizeNativeToolThought(text string) string {
	text = strings.TrimSpace(text)
	if !containsActionGrammar(text) {
		return text
	}
	if thought := strings.TrimSpace(common.XmlExtractTagContent(text, "thought")); thought != "" {
		return stripLegacyActionGrammar(thought)
	}
	return stripLegacyActionGrammar(text)
}

// withReact4ThoughtSchemas adds planner-only display intent to every native
// function schema. Native tool APIs do not require assistant prose alongside a
// function call, so prompt wording alone cannot guarantee Action.Log is filled.
// The reserved argument is removed before validation/execution by
// extractReact4Thought; the provider-original JSON is retained for replay.
func withReact4ThoughtSchemas(tools []llms.Tool) []llms.Tool {
	out := make([]llms.Tool, len(tools))
	for i, tool := range tools {
		out[i] = tool
		if tool.Function == nil {
			continue
		}

		definition := *tool.Function
		parameters, ok := definition.Parameters.(map[string]any)
		if !ok {
			out[i].Function = &definition
			continue
		}
		parametersCopy := make(map[string]any, len(parameters))
		for key, value := range parameters {
			parametersCopy[key] = value
		}
		properties, _ := parameters["properties"].(map[string]any)
		propertiesCopy := make(map[string]any, len(properties)+1)
		for key, value := range properties {
			propertiesCopy[key] = value
		}
		propertiesCopy[react4ThoughtArgument] = map[string]any{
			"type":        "string",
			"description": "One short user-displayable sentence explaining why this tool call is needed. Do not include hidden chain-of-thought or XML.",
		}
		parametersCopy["properties"] = propertiesCopy

		requiredCopy := react4SchemaRequiredFields(parameters["required"])
		if !slices.Contains(requiredCopy, react4ThoughtArgument) {
			requiredCopy = append(requiredCopy, react4ThoughtArgument)
		}
		parametersCopy["required"] = requiredCopy
		definition.Parameters = parametersCopy
		out[i].Function = &definition
	}
	return out
}

// react4SchemaRequiredFields normalizes both programmatically constructed
// schemas ([]string) and JSON-decoded schemas ([]any). Keeping this conversion
// at the decorator boundary prevents reserved planner fields from accidentally
// replacing a tool's original required arguments if the schema source changes.
func react4SchemaRequiredFields(value any) []string {
	switch fields := value.(type) {
	case []string:
		return slices.Clone(fields)
	case []any:
		required := make([]string, 0, len(fields))
		for _, field := range fields {
			if name, ok := field.(string); ok {
				required = append(required, name)
			}
		}
		return required
	default:
		return nil
	}
}

// extractReact4Thought separates planner metadata from executable tool input.
// Malformed/non-string metadata is still removed so an implementation tool
// never receives an argument that is absent from its own input schema.
func extractReact4Thought(input string) (string, string) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return input, ""
	}
	rawThought, ok := args[react4ThoughtArgument]
	if !ok {
		return input, ""
	}
	delete(args, react4ThoughtArgument)
	clean, err := json.Marshal(args)
	if err != nil {
		return input, ""
	}
	var thought string
	if err := json.Unmarshal(rawThought, &thought); err == nil {
		thought = normalizeNativeToolThought(thought)
	}
	return string(clean), thought
}

func withReact4MemoryAttributionSchemas(tools []llms.Tool) []llms.Tool {
	out := make([]llms.Tool, len(tools))
	for i, tool := range tools {
		out[i] = tool
		if tool.Function == nil {
			continue
		}
		definition := *tool.Function
		parameters, ok := definition.Parameters.(map[string]any)
		if !ok {
			out[i].Function = &definition
			continue
		}
		parametersCopy := make(map[string]any, len(parameters))
		for key, value := range parameters {
			parametersCopy[key] = value
		}
		properties, _ := parameters["properties"].(map[string]any)
		propertiesCopy := make(map[string]any, len(properties)+1)
		for key, value := range properties {
			propertiesCopy[key] = value
		}
		propertiesCopy[react4MemoryRefsArgument] = map[string]any{
			"type":        "array",
			"description": "Memory items from <memory_index> actually applied to this call. Use [] when none were applied.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"position": map[string]any{"type": "integer", "description": "The integer N from [mN]."},
					"note":     map[string]any{"type": "string", "description": "Short reason the memory changed this call."},
				},
				"required": []string{"position"},
			},
		}
		parametersCopy["properties"] = propertiesCopy
		requiredCopy := react4SchemaRequiredFields(parameters["required"])
		if !slices.Contains(requiredCopy, react4MemoryRefsArgument) {
			requiredCopy = append(requiredCopy, react4MemoryRefsArgument)
		}
		parametersCopy["required"] = requiredCopy
		definition.Parameters = parametersCopy
		out[i].Function = &definition
	}
	return out
}

func extractReact4MemoryAttribution(input string) (string, []NBAgentPlannerToolActionMemoryRef) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return input, nil
	}
	rawRefs, ok := args[react4MemoryRefsArgument]
	if !ok {
		return input, nil
	}
	delete(args, react4MemoryRefsArgument)
	clean, err := json.Marshal(args)
	if err != nil {
		return input, nil
	}
	var candidates []NBAgentPlannerToolActionMemoryRef
	if err := json.Unmarshal(rawRefs, &candidates); err != nil {
		return string(clean), nil
	}
	refs := make([]NBAgentPlannerToolActionMemoryRef, 0, len(candidates))
	seen := make(map[int]struct{}, len(candidates))
	for _, ref := range candidates {
		if ref.Position <= 0 {
			continue
		}
		if _, duplicate := seen[ref.Position]; duplicate {
			continue
		}
		seen[ref.Position] = struct{}{}
		ref.Note = strings.TrimSpace(ref.Note)
		refs = append(refs, ref)
	}
	return string(clean), refs
}

func hasMemoryIndex(memoryContext string) bool {
	return strings.Contains(memoryContext, "<memory_index>") && strings.Contains(memoryContext, "</memory_index>")
}

// react4MemoryContext retains the memory slab/index but replaces ReAct3's XML
// action examples: a <memory_used> line ending the final answer, or, with
// llm_memory_refs_in_answer off, the native per-call argument.
func react4MemoryContext(memoryContext string) string {
	const endTag = "</memory_index>"
	end := strings.Index(memoryContext, endTag)
	if end < 0 {
		return memoryContext
	}
	base := strings.TrimSpace(memoryContext[:end+len(endTag)])
	if config.Config.MemoryRefsInAnswer {
		return base + `

When you give your final answer, end it with one line
<memory_used>m2, m5</memory_used> listing the items from <memory_index> that
changed your answer or the functions you called. Write <memory_used></memory_used>
when none did. Do not cite memory that was only considered or was overridden by
the current <question>, and do not mention memory anywhere else in the answer.`
	}
	return base + `

For every native function call, set the required _memory_refs argument to the
memory items from <memory_index> that were actually applied to that call. Use
an empty array when none were applied. Each item has the shape
{"position": N, "note": "short reason"}, where N is the integer from [mN].
Applied means the memory value changed the selected function or its executable
arguments. Do not cite memory that was only considered or was overridden by the
current <question>. Attribution is per sibling function call.`
}

var (
	memoryUsedPattern = regexp.MustCompile(`(?is)[ \t]*<memory_used>(.*?)</memory_used>`)
	// A reply cut off inside the line: drop the unclosed tail.
	memoryUsedUnclosed = regexp.MustCompile(`(?is)\s*<memory_used>[^<]*$`)
	memoryUsedRef      = regexp.MustCompile(`(?i)\bm?(\d+)\b`)
)

// extractMemoryUsed removes the <memory_used> line from a final answer and
// returns the [mN] positions it lists.
func extractMemoryUsed(text string) (string, []int, bool) {
	text = memoryUsedUnclosed.ReplaceAllString(text, "")
	all := memoryUsedPattern.FindAllStringSubmatch(text, -1)
	if all == nil {
		return strings.TrimSpace(text), nil, false
	}
	// The line ends the answer, so the last one counts; every copy is removed.
	var used []int
	for _, ref := range memoryUsedRef.FindAllStringSubmatch(all[len(all)-1][1], -1) {
		if n, err := strconv.Atoi(ref[1]); err == nil && n > 0 && !slices.Contains(used, n) {
			used = append(used, n)
		}
	}
	cleaned := strings.TrimSpace(memoryUsedPattern.ReplaceAllString(text, ""))
	return cleaned, used, true
}

// saveMemoryUsed records the answer's memory attribution on the message,
// under this agent, since each agent numbers its memory from [m1].
func (o *NBReActPlanner4) saveMemoryUsed(used []int) {
	if o.request.MessageId == "" {
		return
	}
	if err := GetConversationDao().SaveMemoryUsed(o.request.MessageId, o.request.AgentId, used); err != nil {
		o.ctx.GetLogger().Warn("react4: could not save memory_used", "error", err)
	}
	if len(used) == 0 {
		return
	}
	if err := RecordMemoryUseFn(o.request.MessageId, o.request.AgentId, used); err != nil {
		o.ctx.GetLogger().Warn("react4: could not record memory use", "error", err)
	}
}

func stripLegacyActionGrammar(text string) string {
	text = stripFunctionCalls(text)
	for _, tag := range []string{"thought_action", "actions", "action"} {
		text = stripXMLBlocks(text, tag)
		text = strings.ReplaceAll(text, "</"+tag+">", "")
	}
	text = strings.TrimSpace(text)
	if containsActionGrammar(text) {
		return ""
	}
	return text
}

func stripXMLBlocks(text, tag string) string {
	open, close := "<"+tag+">", "</"+tag+">"
	for {
		start := strings.Index(text, open)
		if start < 0 {
			return text
		}
		relEnd := strings.Index(text[start+len(open):], close)
		if relEnd < 0 {
			return text[:start]
		}
		end := start + len(open) + relEnd + len(close)
		text = text[:start] + text[end:]
	}
}

func react4RefinementMessage(feedback string, approvalDenied bool) string {
	msg := "Your previous answer was reviewed and needs improvement before it can be returned to the user. " +
		"Feedback:\n" + feedback + "\n\n"
	if approvalDenied {
		// A send-back after a decline must not read as "find another way":
		// live, one tried to run the automation the user had declined to resume (#43894).
		msg += "The user declined an approval in this turn. That decision is final: do not retry the declined action, " +
			"and do not try another change to reach the same goal. Say that it was declined and not done. "
	}
	return msg + "Revise your answer to address this feedback. If you need more evidence, call the appropriate tool(s); " +
		"otherwise reply with the improved final answer as plain text. " + refinedAnswerStandsAlone
}

// refinedAnswerStandsAlone keeps the review out of the revised answer: the user
// never saw the rejected answer, so "my prior answer said X, corrected to Y"
// reads as a contradiction of something they were never shown (#39803).
const refinedAnswerStandsAlone = "The user never saw the previous answer or this review: write the revised answer as a fresh, " +
	"self-contained final answer, and do not mention a previous answer, the review, or that anything was corrected."

// parseCompletion translates a single provider choice into actions or a finish.
// Zero tool calls with non-empty text is the terminal (final answer); zero tool
// calls with empty text is a blocked/empty turn surfaced as an error so the
// executor's consecutive-failure handling can summarize instead of terminating
// on a blank answer.
// thoughtSignaturesFromChoice reads the provider's per-tool-call reasoning
// signatures off a completion. The slice is POSITIONAL: entry i belongs to
// choice.ToolCalls[i]. Nil for providers that do not emit them (every
// non-Gemini provider today), which is why the value is always treated as
// optional rather than required.
func thoughtSignaturesFromChoice(choice *llms.ContentChoice) [][]byte {
	if choice == nil || len(choice.GenerationInfo) == 0 {
		return nil
	}
	signatures, _ := choice.GenerationInfo[googleai.GenerationInfoThoughtSignatures].([][]byte)
	return signatures
}

// thoughtSignatureOption supplies the reasoning signature for every tool call
// being replayed in this request, keyed by tool-call id. Returns nil when there
// is nothing to send, so the caller can skip adding an option entirely.
//
// It MUTATES CallOptions.Metadata instead of calling llms.WithMetadata, which
// assigns the map wholesale and would silently drop CachedContentName and
// ThinkingLevel set by the caching and thinking layers — the same reason
// llm_cache.go builds its option this way.
func thoughtSignatureOption(steps []NBAgentPlannerToolActionStep) llms.CallOption {
	signatures := make(map[string][]byte, len(steps))
	for i := range steps {
		action := &steps[i].Action
		if action.ToolID != "" && len(action.ThoughtSignature) > 0 {
			signatures[action.ToolID] = action.ThoughtSignature
		}
	}
	if len(signatures) == 0 {
		return nil
	}
	return func(o *llms.CallOptions) {
		if o.Metadata == nil {
			o.Metadata = make(map[string]any)
		}
		o.Metadata[googleai.MetadataThoughtSignatures] = signatures
	}
}

func (o *NBReActPlanner4) parseCompletion(choice *llms.ContentChoice) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	thought := strings.TrimSpace(choice.Content)

	if len(choice.ToolCalls) == 0 {
		if thought == "" {
			// Blocked/empty turn — surface as a parse failure (not a blank final
			// answer) so the executor retries / summarizes, matching react_3.
			return nil, nil, fmt.Errorf("react4: empty completion with no tool calls (stop_reason=%q): %w", choice.StopReason, ErrParseFailure)
		}
		// Action grammar with no native tool call means the model tried to invoke a
		// tool via react_3's TEXT protocol. Nothing was dispatched, so returning this
		// as the final answer would ship raw XML to the user AND silently skip the
		// tool — the worst failure shape available. Surface it as a parse failure so
		// the executor retries, matching how react_3 treats an unusable turn. The
		// risk is real enough to guard: this model already emits react_3 XML
		// unprompted, and FINAL ANSWER FORMAT now teaches it one XML block, which it
		// may over-generalize to actions.
		if containsTextToolCall(choice.Content, o.tools) {
			return nil, nil, fmt.Errorf("react4: %w (no tool ran): %w", errReact4TextToolCall, ErrParseFailure)
		}
		// Check action grammar before unwrapping a final answer: a mixed response
		// must not hide an attempted tool call that never executed.
		// Defensive XML unwrap. react_4's prompt carries no XML answer grammar, but
		// the model still emits react_3's <final_answer><thought>…</thought>
		// <content>…</content></final_answer> shape in practice — residual pattern
		// from training, prior-turn history, or account/memory-injected examples.
		// react_3 always parsed it (processFinalAnswer: <content> -> Data,
		// <thought> -> Log), so users never saw the wrapper. Taking choice.Content
		// raw leaked the tags AND the internal monologue into the answer, which
		// surfaced in the UI as replies opening with "The user is asking for…".
		// The same leak happens without the wrapper (a bare leading <thought>
		// block) and with an unclosed one, so splitFinalAnswer handles all three;
		// plain-text answers (the expected react_4 shape) pass through untouched.
		content := choice.Content
		var memoryUsed []int
		if config.Config.MemoryRefsInAnswer {
			// Taken from the raw reply, before any unwrap, so no answer shape
			// hides the line. A turn with memory records [] when the line is
			// missing.
			var used []int
			content, used, _ = extractMemoryUsed(content)
			if strings.TrimSpace(content) == "" {
				return nil, nil, fmt.Errorf("react4: final answer holds only the memory_used line: %w", ErrParseFailure)
			}
			if hasMemoryIndex(o.request.MemoryContext) {
				memoryUsed = used
				if memoryUsed == nil {
					memoryUsed = []int{}
				}
			}
		}
		answer, notes := splitFinalAnswer(content)
		if isPlaceholderAnswer(answer) {
			return nil, nil, fmt.Errorf("react4: %w: %w", errReact4PlaceholderAnswer, ErrParseFailure)
		}
		if notes == "" {
			notes = content
		}
		return nil, &NBAgentPlannerFinishAction{
			Data:       answer,
			Log:        notes,
			IsTerminal: true,
			memoryUsed: memoryUsed,
		}, nil
	}

	thought = normalizeNativeToolThought(choice.Content)

	// Positionally aligned with choice.ToolCalls (the provider has no id to key
	// on at that point), so it must be indexed by the RANGE index, not by the
	// index of the action being appended — this loop skips entries.
	signatures := thoughtSignaturesFromChoice(choice)

	// One id per completion: every action below came from the same assistant
	// turn and must be replayed inside a single assistant message (see TurnID).
	turnID := fmt.Sprintf("t%d-%d", o.stepCount, len(choice.ToolCalls))

	// The thought is whatever prose accompanied the tool call, and it is the ONLY
	// record of why a step happened — it lands on the persisted tool_calls row and
	// is shown beside the step in the UI. react_3's XML grammar forced a <thought>
	// on every action; native tool calling does not, and a model that answers with
	// a bare tool_use leaves the whole investigation unexplainable (measured: 100%
	// of react_4 tool calls persisted an empty thought across three A/B sessions,
	// versus 0% for react_3). The prompt now requires a one-line intent; log when
	// it is missing so adherence is measurable rather than assumed. Nothing is
	// synthesized here on purpose — a fabricated rationale would read as the
	// model's reasoning while being ours.
	// nil-guarded: parseCompletion is exercised directly by unit tests that build
	// a bare planner with no request context or agent.
	if thought == "" && o.ctx != nil {
		o.ctx.GetLogger().Warn("react4: tool call turn carried no intent — step will persist with an empty thought",
			"agent", o.agentName(), "tool_calls", len(choice.ToolCalls), "turn_id", turnID)
	}

	actions := make([]NBAgentPlannerToolAction, 0, len(choice.ToolCalls))
	for i, tc := range choice.ToolCalls {
		if tc.FunctionCall == nil {
			continue
		}
		name := tc.FunctionCall.Name
		nativeArgs := tc.FunctionCall.Arguments
		args, actionThought := extractReact4Thought(nativeArgs)
		args, memoryRefs := extractReact4MemoryAttribution(args)
		args, planStep := extractReact4PlanStep(args)
		// Keep the model's original arguments for replay and stable synthesized IDs,
		// but execute with the same expanded time macros as ReAct3.
		executionArgs := resolveToolInputMacros(args)
		if actionThought == "" {
			actionThought = thought
		}
		id := tc.ID
		o.stepCount++
		if id == "" {
			// Some providers omit the id (Gemini always does); synthesize a
			// deterministic one so the tool_use/tool_result pairing in
			// reconstructed history stays intact.
			//
			// A SINGLE-call turn gets a deterministic id (hash of tool+args), so a
			// repeat collides with its earlier self and accumulateSteps — which keys
			// on ToolID — drops it, exactly as react_3 behaves. A running counter
			// here made every repeat unique and silently disabled both that dedup
			// and the duplicate-action brake (which fires only when an iteration
			// adds NO new steps): react_4 showed 11-19% duplicate calls against
			// react_3's ~0%, its step list inflated to 81 reported vs 21 persisted,
			// and the brake never engaged across a whole comparison run.
			//
			// A PARALLEL batch keeps a turn-unique suffix instead, and must NOT be
			// deduped. Gemini signs only the first functionCall part of a turn, so
			// if dedup drops that signature-bearing sibling, the survivors replay as
			// a group whose first part is unsigned and the request is rejected
			// ("...missing a thought_signature..., position 2"). Batches are rare —
			// one in an entire comparison run — so nearly all the dedup benefit
			// comes from the single-call path anyway.
			//
			// A tool whose result can change (every MCP tool) gets a step-unique
			// id even in a single-call turn: re-reading a page after a click is a
			// new call, not a repeat of the earlier read, and must run (#39635).
			switch {
			case len(choice.ToolCalls) > 1:
				id = fmt.Sprintf("%s-E%d-%d", generateToolId(name, args), o.stepCount, i)
			case o.toolResultCanChange(name):
				id = fmt.Sprintf("%s-E%d", generateToolId(name, args), o.stepCount)
			default:
				id = generateToolId(name, args)
			}
		}
		var signature []byte
		if i < len(signatures) {
			signature = signatures[i]
		}
		actions = append(actions, NBAgentPlannerToolAction{
			Tool:             name,
			ToolInput:        executionArgs,
			NativeToolInput:  nativeArgs,
			ToolID:           id,
			Log:              actionThought,
			DisplayID:        fmt.Sprintf("E%d", o.stepCount),
			TurnID:           turnID,
			ThoughtSignature: signature,
			MemoryRefs:       memoryRefs,
			PlanStep:         planStep,
		})
	}

	if len(actions) == 0 {
		// Every call had a nil FunctionCall — nothing dispatchable. Wrap the
		// parse sentinel so the executor treats it as a retryable failed step
		// rather than a hard abort (react_3 parity).
		return nil, nil, fmt.Errorf("react4: completion had tool calls but no function payloads: %w", ErrParseFailure)
	}
	if o.notebookV2 {
		attributePlanSteps(o.plan, actions)
	}
	return actions, nil, nil
}

// buildMessages assembles the native message list: a stable system message, a
// dynamic human message (context + notebook + question), and the reconstructed
// tool-call history with any critique redirects spliced back into chronological
// order. The human message carries the notebook as it was at turn start;
// update_notebook calls made during the turn are replayed in the history like
// any other tool call, so the prompt only ever grows at the end (#39633).
//
// Refinement redirects (rejected answer + feedback) are not in intermediateSteps,
// so they are replayed here from refinementData. Each is inserted at its recorded
// stepIndex — before the tool step it triggered — so a refine→tool-call turn does
// not render the triggered tool call before the feedback that caused it, which
// would invert cause and effect for the model.
func (o *NBReActPlanner4) buildMessages(input string, steps []NBAgentPlannerToolActionStep) []llms.MessageContent {
	messages := make([]llms.MessageContent, 0, len(steps)*2+len(o.refinementData)*2+2)

	if strings.TrimSpace(o.systemMessage) != "" {
		messages = append(messages, llms.MessageContent{
			Role:  llms.ChatMessageTypeSystem,
			Parts: []llms.ContentPart{llms.TextContent{Text: o.systemMessage}},
		})
	}

	messages = append(messages, llms.MessageContent{
		Role:  llms.ChatMessageTypeHuman,
		Parts: []llms.ContentPart{llms.TextContent{Text: o.humanText(input)}},
	})

	compressionActive := o.compressionActive(steps)
	totalSteps := len(steps)
	maxObs := getMaxObservationChars()

	// Walk the step indices, flushing any refinement redirects anchored at each
	// index before rendering that step. refinementData is append-ordered, so its
	// stepIndex values are non-decreasing and a single forward cursor suffices.
	// The i == len(steps) iteration flushes redirects recorded after the last
	// step (the common single-turn case, where no tool call followed).
	refIdx := 0
	flushRedirects := func(upTo int) {
		for refIdx < len(o.refinementData) && o.refinementData[refIdx].StepIndex <= upTo {
			rd := o.refinementData[refIdx]
			messages = append(messages, o.redirectMessages(rd)...)
			refIdx++
		}
	}
	// Advance a TURN at a time, not a step at a time: a parallel batch has to stay
	// inside one assistant message (see TurnID). A redirect anchored strictly
	// inside a batch is flushed ahead of it rather than splitting the batch.
	claimed := make([]bool, len(steps))
	for i := range steps {
		if claimed[i] {
			continue
		}
		flushRedirects(i)
		group := turnGroup(steps, i, claimed)
		messages = append(messages, o.renderTurn(steps, group, totalSteps, compressionActive, maxObs)...)
	}
	// Flush redirects recorded after the last step (the common single-turn case,
	// where no tool call followed the rejected answer).
	flushRedirects(len(steps))
	return messages
}

const react4HumanPromptTemplate = `The current date and time is {{.today}}.
{{if .kb_prestep_content}}
{{.kb_prestep_content}}
{{end}}{{if .rag_examples}}
{{.rag_examples}}
{{end}}{{if .skill_lists_menu}}
{{.skill_lists_menu}}
{{end}}{{if .global_preferences_block}}
{{.global_preferences_block}}
{{end}}{{if .user_context_block}}
{{.user_context_block}}
{{end}}{{if .execution_targets_block}}
{{.execution_targets_block}}
{{end}}{{if .is_top_level}}{{if .conversation_context}}
<conversation_context>
{{.conversation_context}}
</conversation_context>
{{end}}{{if .history}}
<history>
{{.history}}
</history>
{{end}}{{if .evidence_index}}
{{.evidence_index}}
{{end}}{{if .memory_context_block}}
{{.memory_context_block}}
{{end}}{{if .channel_context_block}}
{{.channel_context_block}}
{{end}}{{if .platform_context_block}}
{{.platform_context_block}}
{{end}}{{if .user_style_block}}
{{.user_style_block}}
{{end}}{{end}}{{if .notebook}}
<notebook>
{{.notebook}}
</notebook>
{{end}}
<question>{{.input}}</question>`

// newReact4HumanPromptTemplate constructs the pre-parsed human prompt template
// once at planner construction to avoid parsing overhead on every iteration.
func newReact4HumanPromptTemplate() prompts.PromptTemplate {
	vars := []string{
		"today", "kb_prestep_content", "rag_examples", "skill_lists_menu", "global_preferences_block",
		"user_context_block", "execution_targets_block", "is_top_level", "orchestrator_mode", "conversation_context", "history",
		"evidence_index", "memory_context_block", "channel_context_block", "platform_context_block", "user_style_block", "notebook", "input",
	}
	return prompts.NewPromptTemplate(react4HumanPromptTemplate, vars)
}

// humanText renders the dynamic per-turn human message using template evaluation.
// Kept out of the system message so the cached system prefix stays stable across turns.
func (o *NBReActPlanner4) humanText(input string) string {
	tmpl := o.humanPrompt
	if tmpl.Template == "" {
		tmpl = newReact4HumanPromptTemplate()
	}

	isTopLevel := o.isTopLevel()
	var memoryContextBlock, channelContextBlock, platformContextBlock, userStyleBlock string
	if isTopLevel {
		memoryContextBlock = strings.TrimSpace(renderMemoryContextBlock(react4MemoryContext(o.request.MemoryContext)))
		channelContextBlock = strings.TrimSpace(renderChannelContextBlock(o.request.ChannelContext))
		platformContextBlock = strings.TrimSpace(renderPlatformContextBlock(resolvePlatform(o.request)))
		userStyleBlock = strings.TrimSpace(renderUserStyleBlock(o.request.UserStyle))
	}

	out, err := tmpl.Format(map[string]any{
		"today":                    o.turnStartTime().Format("Monday, January 2, 2006, 15:04:05 UTC"),
		"kb_prestep_content":       strings.TrimSpace(o.request.KBPrestepContent),
		"rag_examples":             strings.TrimSpace(o.request.RAGExamples),
		"skill_lists_menu":         strings.TrimSpace(o.request.SkillListsMenu),
		"global_preferences_block": strings.TrimSpace(renderGlobalPreferencesBlock(o.request.AccountPrompt)),
		"user_context_block":       strings.TrimSpace(o.userContextBlock),
		"execution_targets_block":  strings.TrimSpace(o.executionTargetsBlock),
		"is_top_level":             isTopLevel,
		"orchestrator_mode":        o.orchestratorMode,
		"conversation_context":     strings.TrimSpace(o.request.ConversationContext),
		"history":                  strings.TrimSpace(o.history),
		"evidence_index":           strings.TrimSpace(o.evidenceIndex),
		"memory_context_block":     memoryContextBlock,
		"channel_context_block":    channelContextBlock,
		"platform_context_block":   platformContextBlock,
		"user_style_block":         userStyleBlock,
		"notebook":                 strings.TrimSpace(o.turnStartNotebookText()),
		"input":                    input,
	})
	if err != nil {
		if o.ctx != nil && o.ctx.GetLogger() != nil {
			o.ctx.GetLogger().Error("react4: failed to format human message template", "error", err)
		}
		return fmt.Sprintf("<question>%s</question>", input)
	}
	return out
}

// resetTurnStateOnFreshTurn clears per-turn state restored by Unmarshal when a
// new turn starts (no steps yet). Refinement carry from a prior turn would
// resurrect a stale rejected-answer redirect and consume this turn's critique
// budget; a prior turn's start time and notebook snapshot would show stale
// values in the human message; a prior turn's applied-replacement key could
// match a new call without a tool ID. Mid-turn (steps present, including a
// resume after write approval) all of it is preserved.
func (o *NBReActPlanner4) resetTurnStateOnFreshTurn(steps []NBAgentPlannerToolActionStep) {
	if len(steps) > 0 {
		return
	}
	o.refinementData = nil
	o.turnStartedAt = time.Time{}
	o.turnStartNotebook = nil
	o.notebookReplaceKey = ""
}

// turnStartTime returns the UTC time this planner instance first rendered its
// human message, capturing it on first use. See turnStartedAt.
func (o *NBReActPlanner4) turnStartTime() time.Time {
	if o.turnStartedAt.IsZero() {
		o.turnStartedAt = time.Now().UTC()
	}
	return o.turnStartedAt
}

// turnStartNotebookText returns the notebook as it was when this planner first
// rendered its human message, capturing it on first use. See turnStartNotebook.
func (o *NBReActPlanner4) turnStartNotebookText() string {
	if o.turnStartNotebook == nil {
		nb := o.Notebook
		o.turnStartNotebook = &nb
	}
	return *o.turnStartNotebook
}

// renderStepsToMessages reconstructs the native tool-calling history from the
// executor's neutral steps. Each step becomes one assistant turn carrying the
// tool_use (with its original id/args) followed by one tool turn carrying the
// matching tool_result — preserving the id pairing every provider requires.
// update_notebook results are replayed as a short acknowledgement; the content
// is already in the call's arguments.
//
// Tool-result content is window-gated compressed with the same policy react_3
// applies to its text scratchpad: once the total observation bytes approach the
// resolved model window, the last recentStepsFullContext steps keep full
// (hard-capped) observations and older ones are summarized/truncated via the
// shared SummarizeObservation (which caches on step.CompressedObservation).
// steps is indexed (not ranged by value) so that cache write-back persists.
func (o *NBReActPlanner4) renderStepsToMessages(steps []NBAgentPlannerToolActionStep) []llms.MessageContent {
	compressionActive := o.compressionActive(steps)
	totalSteps := len(steps)
	maxObs := getMaxObservationChars()

	messages := make([]llms.MessageContent, 0, len(steps)*2)
	claimed := make([]bool, len(steps))
	for i := range steps {
		if claimed[i] {
			continue
		}
		group := turnGroup(steps, i, claimed)
		messages = append(messages, o.renderTurn(steps, group, totalSteps, compressionActive, maxObs)...)
	}
	return messages
}

// turnGroup returns the indices of every step belonging to the same assistant
// turn as steps[i] — the run of steps sharing its TurnID — and marks them
// claimed. A step with no TurnID (persisted before the field existed) is a turn
// of one, preserving the original one-message-per-step rendering.
//
// It scans the WHOLE remaining slice rather than a consecutive run because
// parallel execution appends results in COMPLETION order, so siblings dispatched
// together can land non-adjacent. A consecutive-only scan split them back into
// standalone assistant messages, and Gemini signs only the first functionCall
// part of a turn — which is how the "missing a thought_signature ... position 2"
// rejections came back on the one comparison case that used a parallel batch.
func turnGroup(steps []NBAgentPlannerToolActionStep, i int, claimed []bool) []int {
	claimed[i] = true
	group := []int{i}
	id := steps[i].Action.TurnID
	if id == "" {
		return group
	}
	for j := i + 1; j < len(steps); j++ {
		if !claimed[j] && steps[j].Action.TurnID == id {
			claimed[j] = true
			group = append(group, j)
		}
	}
	return group
}

// renderTurn renders one assistant turn: a single assistant message carrying the
// turn's thought and ALL of its tool calls, followed by one tool message per
// call. Splitting these into separate assistant messages is what made Gemini
// reject replays of parallel batches, since only the first functionCall part of
// a turn carries a thought signature.
//
// update_notebook steps are replayed like any other call: the human message only
// carries the notebook as it was at the start of the turn, so in-turn updates
// must stay in history, which keeps the prompt append-only (#39633).
func (o *NBReActPlanner4) renderTurn(steps []NBAgentPlannerToolActionStep, group []int, totalSteps int, compressionActive bool, maxObs int) []llms.MessageContent {
	assistantParts := make([]llms.ContentPart, 0, len(group)+1)
	results := make([]llms.MessageContent, 0, len(group))

	// Every member is replayed exactly as emitted, notebook calls included.
	// Besides keeping the prompt append-only, this keeps Gemini's positional
	// thought signature attached to the call it belongs to: Gemini signs only
	// part 0, and that part may be the update_notebook call.
	for _, idx := range group {
		step := &steps[idx]
		// The thought is shared by the whole batch (parseCompletion copies the
		// same Log onto every sibling), so emit it once, ahead of the calls.
		if len(assistantParts) == 0 {
			if thought := normalizeNativeToolThought(step.Action.Log); thought != "" {
				assistantParts = append(assistantParts, llms.TextContent{Text: thought})
			}
		}
		replayInput := step.Action.NativeToolInput
		if replayInput == "" {
			replayInput = step.Action.ToolInput
		}
		// One non-JSON replayed call 400s the whole request (vLLM "Extra data") -> every later turn
		// fails #39704. doAction never ran such a call, and its observation says so.
		if nativeArgumentsError(replayInput) != nil {
			replayInput = "{}"
		}
		assistantParts = append(assistantParts, llms.ToolCall{
			ID:   step.Action.ToolID,
			Type: "function",
			FunctionCall: &llms.FunctionCall{
				Name:      step.Action.Tool,
				Arguments: replayInput,
			},
		})
		results = append(results, llms.MessageContent{
			Role: llms.ChatMessageTypeTool,
			Parts: []llms.ContentPart{llms.ToolCallResponse{
				ToolCallID: step.Action.ToolID,
				Name:       step.Action.Tool,
				Content:    withDisplayIDPrefix(step.Action.DisplayID, o.renderObservation(step, idx, totalSteps, compressionActive, maxObs)),
			}},
		})
	}

	if len(results) == 0 {
		return nil
	}
	return append([]llms.MessageContent{{Role: llms.ChatMessageTypeAI, Parts: assistantParts}}, results...)
}

// compressionActive reports whether the accumulated observation bytes have grown
// large enough (relative to the resolved model window) to warrant compressing
// older tool results — the same window-gated trigger react_3 uses. Falls back to
// the char budget when the window can't be resolved (scratchpadBudget handles
// that).
func (o *NBReActPlanner4) compressionActive(steps []NBAgentPlannerToolActionStep) bool {
	var totalObsBytes int
	for i := range steps {
		totalObsBytes += len(steps[i].Observation) + len(steps[i].SubAgentEvidence)
	}
	activationChars, _ := scratchpadBudget(resolveMaxContextTokens(o.ctx, o.request.AccountId, o.agentName(), o.request.ConversationId))
	return activationChars > 0 && totalObsBytes > activationChars
}

// isStepRecent decides whether a step keeps its full observation. When
// compression is inactive every step is "recent"; otherwise only the last
// recentStepsFullContext steps are. Pure so it is unit-testable without a live
// model window.
func isStepRecent(stepIndex, totalSteps int, compressionActive bool) bool {
	return !compressionActive || (totalSteps-stepIndex) < recentStepsFullContext
}

// renderObservation returns the tool-result content for a step: recent steps are
// hard-capped (UTF-8-safe) to the per-observation ceiling; older steps (only
// when compression is active) are summarized/truncated via SummarizeObservation,
// which caches the result on the step. SubAgentEvidence is appended uncompressed
// so the distilled manifest always survives, mirroring react_3. The names of the
// workspace files the step saved are appended last (savedFilesNote).
func (o *NBReActPlanner4) renderObservation(step *NBAgentPlannerToolActionStep, stepIndex, totalSteps int, compressionActive bool, maxObs int) string {
	// A successful notebook update's content is already in the replayed call's
	// arguments; echoing it again would double its cost in context.
	if step.Action.Tool == toolcore.NotebookV2ToolName && step.Status == ToolStatusSuccess {
		return planUpdatedReplay
	}
	if isNotebookToolName(step.Action.Tool) && step.Status == ToolStatusSuccess {
		if _, appendEntry := extractNotebookUpdate(step.Action.ToolInput); appendEntry {
			return notebookAppendedReplay
		}
		return notebookReplacedReplay
	}
	var obs string
	if isStepRecent(stepIndex, totalSteps, compressionActive) {
		obs = TruncateMiddle(step.Observation, maxObs/2, maxObs/2)
	} else {
		obs = SummarizeObservation(o.ctx, step, o.request, step.Observation)
	}
	if step.Action.Tool == "es_metrics_query" && step.Action.NativeToolInput != "" && step.Action.NativeToolInput != step.Action.ToolInput {
		obs = "Execution note: the metrics tool used these arguments instead of the model's function call: " + TruncateMiddle(step.Action.ToolInput, 2048, 512) + "\nResult: " + obs
	}
	if note := truncationNote(step.Metadata); note != "" {
		obs += "\n[" + note + "]"
	}
	// Render-only, as on ReAct3 (scratchpad.go): the same tool keeps coming back
	// with nothing new, so say so before the planner tries another variation. A
	// turn-cache hit carries the count of the call it repeats, so it gets none.
	if step.NoProgressRepeatCount > 0 && !step.IsDuplicateCacheHit {
		obs = noProgressNotice(step.Action.Tool, step.NoProgressRepeatCount) + obs
	}
	if ev := strings.TrimSpace(step.SubAgentEvidence); ev != "" {
		obs = obs + "\n\n" + ev
	}
	obs = withSavedOutputNote(obs, step.Metadata)
	return obs + savedFilesNote(step, obs, o.tools)
}

// Replayed results for successful update_notebook calls (see renderObservation).
const (
	notebookReplacedReplay = "Notebook updated. The content of this call is now the full notebook."
	notebookAppendedReplay = "Notebook entry appended."
	// The current plan is shown in the per-call note (planNote), not here.
	planUpdatedReplay = "Plan updated."
)

// refreshNotebookFromSteps applies every successful update_notebook step since
// the latest full replacement, in order, so several updates in one batch all
// land. Replacement remains the default. An append request adds a
// server-framed journal entry; its stable marker prevents replay after
// persistence retries or suspend/resume from duplicating the entry.
func (o *NBReActPlanner4) refreshNotebookFromSteps(steps []NBAgentPlannerToolActionStep) {
	lastReplace, last := -1, -1
	for i := range steps {
		content, appendEntry, ok := successfulNotebookUpdate(&steps[i])
		if !ok || content == "" {
			continue
		}
		last = i
		if !appendEntry {
			lastReplace = i
		}
	}
	if last < 0 {
		return
	}

	notebook := o.Notebook
	from := 0
	if lastReplace >= 0 {
		content, _, _ := successfulNotebookUpdate(&steps[lastReplace])
		// A replacement already applied by an earlier Plan call is the base the
		// current notebook was built on; resetting to it would drop the entries
		// appended after it.
		if key := notebookStepKey(steps[lastReplace].Action, lastReplace, content); key != o.notebookReplaceKey {
			notebook = content
			o.notebookReplaceKey = key
		}
		from = lastReplace + 1
	}
	for i := from; i <= last; i++ {
		content, appendEntry, ok := successfulNotebookUpdate(&steps[i])
		if !ok || content == "" || !appendEntry {
			continue
		}
		notebook = appendNotebookJournalEntry(notebook, content, steps[i].Action, i)
	}

	if notebook != o.Notebook {
		o.Notebook = notebook
		o.notebookUpdateCount++
	}
	if notebook != o.persistedNotebook && o.persistNotebook(notebook, last, analyzeNotebook(notebook)) {
		o.persistedNotebook = notebook
	}
}

// refreshPlanFromSteps is refreshNotebookFromSteps for update_notebook_v2: it
// rebuilds the plan from the turn's steps, renders it into Notebook for the
// string consumers, and persists both the markdown and the plan JSON (the UI
// reads the latter). With no plan step yet this turn, Notebook keeps the
// carried previous turn's notebook, exactly as v1 does.
func (o *NBReActPlanner4) refreshPlanFromSteps(steps []NBAgentPlannerToolActionStep) {
	o.plan = planFromSteps(steps)
	if len(o.plan) == 0 {
		return
	}
	last := 0
	for i := range steps {
		if steps[i].Action.Tool == toolcore.NotebookV2ToolName {
			last = i
		}
	}
	notebook := renderPlanMarkdown(o.plan)
	if notebook != o.Notebook {
		o.Notebook = notebook
		o.notebookUpdateCount++
	}
	if notebook != o.persistedNotebook {
		if !o.persistNotebook(notebook, last, planStats(o.plan)) {
			return
		}
		o.persistedNotebook = notebook
	}
	// Written separately so a failed state write is retried on the next call
	// without rewriting the unchanged notebook text.
	state := planStateJSON(o.plan)
	if state == o.persistedPlanState || o.notebookAgentID == "" {
		return
	}
	if err := updateConversationNotebookState(GetConversationDao(), o.notebookAgentID, state); err != nil {
		if o.ctx != nil {
			o.ctx.GetLogger().Error("react4: failed to save plan state", "error", err, "notebook_agent_id", o.notebookAgentID)
		}
		return
	}
	o.persistedPlanState = state
}

// successfulNotebookUpdate returns the content and mode of a successful
// update_notebook step; ok is false for any other step.
func successfulNotebookUpdate(step *NBAgentPlannerToolActionStep) (content string, appendEntry, ok bool) {
	if !isNotebookToolName(step.Action.Tool) || step.Action.Tool == toolcore.NotebookV2ToolName || step.Status != ToolStatusSuccess {
		return "", false, false
	}
	content, appendEntry = extractNotebookUpdate(step.Action.ToolInput)
	return content, appendEntry, true
}

// notebookStepKey identifies one update_notebook call: its tool-call ID, or
// its position and content when the provider supplied no ID.
func notebookStepKey(action NBAgentPlannerToolAction, stepIndex int, content string) string {
	if action.ToolID != "" {
		return action.ToolID
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", action.PlannerIteration, stepIndex, content)))
	return fmt.Sprintf("%x", sum[:8])
}

// appendNotebookJournalEntry returns notebook with the entry appended, or
// notebook unchanged when the entry's marker is already present.
func appendNotebookJournalEntry(notebook, content string, action NBAgentPlannerToolAction, stepIndex int) string {
	marker := fmt.Sprintf("<!-- notebook-entry:%s -->", notebookStepKey(action, stepIndex, content))
	if strings.Contains(notebook, marker) {
		return notebook
	}

	iteration := action.PlannerIteration
	if iteration <= 0 {
		iteration = stepIndex + 1
	}
	entry := fmt.Sprintf(
		"## Journal entry — %s · Iteration %d\n%s\n\n%s",
		time.Now().UTC().Format(time.RFC3339), iteration, marker, strings.TrimSpace(content),
	)
	if strings.TrimSpace(notebook) == "" {
		return entry
	}
	return strings.TrimRight(notebook, "\n") + "\n\n" + entry
}

// persistNotebook mirrors ReAct3's notebook visibility contract without
// changing its execution path: create one synthetic notebook agent row on the
// first successful update, then patch that row for later replacements. Errors
// are observability-only and never fail planning.
func (o *NBReActPlanner4) persistNotebook(content string, turnIdx int, stats notebookStats) bool {
	if o.request.ConversationId == "" || o.request.MessageId == "" {
		return false
	}
	conversationDAO := GetConversationDao()
	if conversationDAO == nil {
		return false
	}

	var logger *slog.Logger
	if o.ctx != nil {
		logger = o.ctx.GetLogger()
	}
	breadcrumb := fmt.Sprintf(
		"turn=%d updates=%d done=%d doing=%d next=%d todo=%d blocked=%d skip=%d plan=%t findings=%t",
		turnIdx, o.notebookUpdateCount,
		stats.DoneCount, stats.DoingCount, stats.NextCount, stats.TodoCount,
		stats.BlockedCount, stats.SkipCount,
		stats.HasPlanSection, stats.HasFindings,
	)

	if o.notebookAgentID == "" {
		agentID, err := conversationDAO.SaveCompletedConversationAgentCall(
			uuid.Nil,
			o.request.ConversationId,
			o.request.MessageId,
			o.request.AccountId,
			o.request.UserId,
			notebookDummyAgent,
			o.request.ParentAgentId,
			o.request.Query,
			"",
			content,
			o.request.ConversationContext,
			o.request.QueryConfig,
			AgentExecutionStatusSuccess,
			breadcrumb,
		)
		if err != nil {
			if logger != nil {
				logger.Error("react4: failed to save notebook agent record", "error", err, "turn_idx", turnIdx)
			}
			return false
		}
		o.notebookAgentID = agentID.String()
		if logger != nil {
			logger.Info("react4: notebook record created", "notebook_agent_id", o.notebookAgentID, "turn_idx", turnIdx)
		}
		return true
	}

	if err := updateConversationNotebook(conversationDAO, o.notebookAgentID, content, breadcrumb); err != nil {
		if logger != nil {
			logger.Error("react4: failed to update notebook agent record", "error", err, "notebook_agent_id", o.notebookAgentID, "turn_idx", turnIdx)
		}
		return false
	}
	return true
}

func extractNotebookUpdate(args string) (content string, appendEntry bool) {
	args = strings.TrimSpace(args)
	if args == "" {
		return "", false
	}
	parsed := map[string]any{}
	if err := common.UnmarshalJson([]byte(args), &parsed); err == nil {
		if c, ok := parsed["content"].(string); ok && strings.TrimSpace(c) != "" {
			appendEntry, _ = parsed["append"].(bool)
			return c, appendEntry
		}
	}
	return args, false
}

const react4CritiqueMaxRetries = 2

// isTopLevel reports whether this planner runs the top-level agent (not a
// sub-agent). Critique only applies at the top level, mirroring react_3.
func (o *NBReActPlanner4) isTopLevel() bool {
	return o.request.ParentAgentId == "" || o.request.ParentAgentId == o.request.AgentId
}

func (o *NBReActPlanner4) beginPlanCall() bool {
	first := o.planCallCount == 0
	o.planCallCount++
	return first
}

// orchestratorDeepThinking scopes the shared elevate-only override to the first
// top-level planning call and post-critique refinement passes. Tool-driven
// mid-loop calls and executor sub-agents keep their normal model resolution.
func (o *NBReActPlanner4) orchestratorDeepThinking(firstPlanCallOfTurn bool) bool {
	return config.Config.LlmServerOrchestratorThinkingLevel != "" &&
		o.isTopLevel() && (firstPlanCallOfTurn || len(o.refinementData) > 0)
}

// shouldCritique mirrors react_3's gate and also reviews answers after an explicit
// approval denial. A CritiqueSupport agent can still veto critique for its agent.
func (o *NBReActPlanner4) shouldCritique(steps []NBAgentPlannerToolActionStep) bool {
	allowed := o.enableCritique || (o.isTopLevel() && IsInvestigationRequestTask(o.request.Query)) || hasApprovalDenied(steps)
	if agent, ok := o.nbAgent.(NBAgentReActPlannerCritiqueSupport); ok {
		allowed = allowed && agent.CritiqueEnabled()
	}
	return allowed
}

func hasApprovalDenied(steps []NBAgentPlannerToolActionStep) bool {
	return slices.ContainsFunc(steps, func(step NBAgentPlannerToolActionStep) bool { return step.ApprovalDenied })
}

// flattenTranscript renders the native step history into the plain-text
// scratchpad the critiquer prompt expects (react_4 has no XML scratchpad).
// Notebook steps are skipped — notebook state is passed separately via the
// {{.notebook}} var.
func (o *NBReActPlanner4) flattenTranscript(steps []NBAgentPlannerToolActionStep) string {
	var b strings.Builder
	n := 0
	for i := range steps {
		s := &steps[i]
		if isNotebookToolName(s.Action.Tool) {
			continue
		}
		n++
		if thought := strings.TrimSpace(s.Action.Log); thought != "" {
			fmt.Fprintf(&b, "Thought: %s\n", thought)
		}
		fmt.Fprintf(&b, "Step %d — %s(%s)\nObservation: %s\n\n", n, s.Action.Tool, s.Action.ToolInput, s.Observation)
	}
	return b.String()
}

// startAnswerCritique starts the answer critiquer so it runs alongside the claim
// audit. Tests that script model replies in call order swap in a synchronous call.
var startAnswerCritique = func(critique func()) { go critique() }

// runCritique asks the critiquer whether the final answer is acceptable,
// returning (decision, feedback); an empty decision means accept. It mirrors
// NBReActPlanner3.runCritique, including the react_answer row the Critiques
// page counts (#44822). The "Critique Feedback" card is written by Plan when it
// acts on a refine.
func (o *NBReActPlanner4) runCritique(input, scratchpad, finalAnswer string, intermediateSteps []NBAgentPlannerToolActionStep, conv *critiqueConversation) (resultDecision, resultFeedback string) {
	// The claim audit never reads the critiquer's verdict, only combines with it,
	// so the critiquer runs while the audit does instead of before it.
	var decision, feedback string
	done := make(chan struct{})
	// Never return while the critiquer still runs, even if the audit panics.
	defer func() { <-done }()
	startAnswerCritique(func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				// Same fail-safe as a failed critique call: accept the answer.
				o.ctx.GetLogger().Error("react4: critique panicked, accepting answer", "panic", r, "stack", string(debug.Stack()))
				decision, feedback = "", ""
			}
		}()
		decision, feedback = o.answerCritique(input, scratchpad, finalAnswer, intermediateSteps, conv)
		o.saveAnswerCritique(input, finalAnswer, feedback, decision)
	})
	return runClaimCritique(o.ctx, o.request, "react4", o.nbAgent.GetName(), func() (string, string) {
		<-done
		return decision, feedback
	}, input, finalAnswer, o.Notebook, intermediateSteps, o.critiqueAttempts()+1 >= o.maxRefinementAttempts, conv)
}

// saveAnswerCritique stores the answer critiquer's verdict as a react_answer
// row. A critique that gave no verdict is not stored, and a failed write never
// changes the verdict.
func (o *NBReActPlanner4) saveAnswerCritique(input, finalAnswer, feedback, decision string) {
	if decision == "" {
		return
	}
	logger := o.ctx.GetLogger()
	defer func() {
		if r := recover(); r != nil {
			logger.Error("react4: saving critique panicked", "panic", r)
		}
	}()
	dao := GetConversationDao()
	if dao == nil {
		logger.Error("react4: failed to save critique", "error", "conversation DAO unavailable")
		return
	}
	var feedbackPtr *string
	if feedback != "" {
		feedbackPtr = &feedback
	}
	if err := dao.SaveCritique(&ConversationCritique{
		ConversationID:   o.request.ConversationId,
		MessageID:        o.request.MessageId,
		AccountID:        o.request.AccountId,
		AgentName:        o.nbAgent.GetName(),
		CritiqueType:     "react_answer",
		Input:            input,
		CritiquedContent: finalAnswer,
		Feedback:         feedbackPtr,
		Decision:         decision,
	}); err != nil {
		logger.Error("react4: failed to save critique", "error", err)
	}
}

// answerCritique runs the answer critiquer. Empty decision means the critique
// failed and the answer is accepted.
func (o *NBReActPlanner4) answerCritique(input, scratchpad, finalAnswer string, intermediateSteps []NBAgentPlannerToolActionStep, conv *critiqueConversation) (resultDecision, resultFeedback string) {
	logger := o.ctx.GetLogger()

	questionType := "query"
	if IsInvestigationRequestTask(o.request.Query) {
		questionType = "investigation"
	}

	// Fail-safe (mirrors reactagent3): critiquing under an empty instruction would
	// accept or reject on no basis at all, so a missing prompt accepts the answer
	// rather than letting it silently decide quality.
	critiquerPrompt, critiquerErr := nbprompts.GetPromptStrict(o.ctx.GetContext(), nbprompts.PromptReactCritiquer, o.request.AccountId)
	if critiquerErr != nil {
		logger.Error("react4: critiquer prompt failed to load, accepting answer", "error", critiquerErr)
		return "", ""
	}
	critiquePrompt := prompts.NewPromptTemplate(
		critiquerPrompt,
		reactCritiquerInputVariables,
	)
	critiqueVars := map[string]any{
		"input":                        input,
		"scratchpad":                   scratchpad,
		"final_answer":                 finalAnswer,
		"today":                        time.Now().Format(time.RFC1123),
		"notebook":                     o.Notebook,
		"question_type":                questionType,
		"tool_names":                   reActPromptToolNames(o.tools),
		"tool_descriptions":            reActPromptToolDescriptions(o.tools),
		"tools_invoked":                extractToolsInvoked(intermediateSteps),
		"hypothesis_mode_enabled":      resolveHypothesisModeEnabled(o.request, o.nbAgent),
		"sdg_grounding_enabled":        config.Config.LlmServerSDGGroundingContractEnabled && HasServiceDependencyGraphTool(o.tools),
		"premise_verification_enabled": resolvePremiseVerificationEnabled(o.request, o.nbAgent),
	}
	if conv != nil {
		if decision, feedback, ok := o.continuationCritique(conv, critiquePrompt, critiqueVars); ok {
			return decision, feedback
		}
	}
	critiquePromptStr, promptErr := critiquePrompt.Format(critiqueVars)
	if promptErr != nil {
		logger.Error("react4: failed to format critique prompt, accepting answer", "error", promptErr)
		return "", ""
	}

	// Critique is reasoning-heavy; tag the context so it resolves the
	// Reasoning-tier model regardless of the host agent's category.
	critiqueCtx := security.NewRequestContext(
		context.WithValue(o.ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierReasoning),
		o.ctx.GetSecurityContext(), o.ctx.GetLogger(), o.ctx.GetTracer(), o.ctx.GetMeter(),
	)

	critiqueMessages := []llms.MessageContent{{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: critiquePromptStr}}}}
	critiqueResult, critiqueErr := llmruntime.GenerateAndTrackLLMContent(critiqueCtx, o.request.UserId, o.request.AccountId, o.request.ConversationId, o.request.MessageId, o.request.AgentId, false, critiqueMessages, true, llms.WithTemperature(0.0))
	if critiqueErr != nil {
		logger.Error("react4: critique llm call failed, accepting answer", "error", critiqueErr)
		return "", ""
	}
	if critiqueResult == nil || len(critiqueResult.Choices) == 0 || strings.TrimSpace(critiqueResult.Choices[0].Content) == "" {
		logger.Warn("react4: critique response empty, accepting answer")
		return "", ""
	}

	decision := common.XmlExtractTagContent(critiqueResult.Choices[0].Content, "decision")
	if decision == "" {
		instruction := "The previous critique response was empty or malformed. Please reply with XML containing exactly a <decision> tag with value 'accept' or 'refine', and a <feedback> tag with concise feedback."
		for retry := 0; retry < react4CritiqueMaxRetries; retry++ {
			retryMessages := []llms.MessageContent{
				{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: instruction}}},
				{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: critiquePromptStr}}},
			}
			retryCritique, retryErr := llmruntime.GenerateAndTrackLLMContent(critiqueCtx, o.request.UserId, o.request.AccountId, o.request.ConversationId, o.request.MessageId, o.request.AgentId, false, retryMessages, true, llms.WithTemperature(0.0))
			if retryErr != nil {
				continue
			}
			if retryCritique != nil && len(retryCritique.Choices) > 0 {
				if d := common.XmlExtractTagContent(retryCritique.Choices[0].Content, "decision"); d != "" {
					critiqueResult = retryCritique
					decision = d
					break
				}
			}
		}
	}
	if decision == "" {
		logger.Error("react4: critique failed after retries, accepting answer")
		return "", ""
	}

	return decision, common.XmlExtractTagContent(critiqueResult.Choices[0].Content, "feedback")
}

// critiqueScratchpadPointer replaces the inlined transcript in the critiquer
// prompt: in a continuation the transcript is the conversation itself.
const critiqueScratchpadPointer = "(The tool calls and their results are earlier in this conversation; cite them by the evidence index below. Do not call tools.)"

// continuationCritique runs the answer critique as a continuation of the
// planner's request, with the same rules as the standalone critiquer. ok=false
// means the caller should run the standalone critique instead.
func (o *NBReActPlanner4) continuationCritique(conv *critiqueConversation, tmpl prompts.PromptTemplate, vars map[string]any) (decision, feedback string, ok bool) {
	logger := o.ctx.GetLogger()
	cvars := make(map[string]any, len(vars))
	for k, v := range vars {
		cvars[k] = v
	}
	cvars["scratchpad"] = critiqueScratchpadPointer
	cvars["tool_descriptions"] = "(declared in this conversation)"
	rendered, err := tmpl.Format(cvars)
	if err != nil {
		logger.Warn("react4: continuation critique prompt failed to render, using standalone critique", "error", err)
		return "", "", false
	}
	response, err := conv.generate(conv.ctx, o.request, llms.TextParts(llms.ChatMessageTypeHuman, conv.instruction(rendered)))
	if err != nil {
		logger.Warn("react4: continuation critique failed, using standalone critique", "error", err)
		return "", "", false
	}
	if response == nil || len(response.Choices) == 0 || response.Choices[0] == nil {
		logger.Warn("react4: continuation critique returned no choice, using standalone critique")
		return "", "", false
	}
	content := response.Choices[0].Content
	decision = common.XmlExtractTagContent(content, "decision")
	if decision == "" {
		logger.Warn("react4: continuation critique had no decision, using standalone critique")
		return "", "", false
	}
	return decision, common.XmlExtractTagContent(content, "feedback"), true
}

// planSignals gathers what the plan note and requirement need from the planner.
func (o *NBReActPlanner4) planSignals(ctx context.Context) planSignals {
	sig := planSignals{investigation: isInvestigationRun(o.request), roundsLeft: -1, redirectStep: -1}
	if left, ok := ctx.Value(llmruntime.ContextKeyIterationsLeft).(int); ok {
		sig.roundsLeft = left
	}
	agentTools := map[string]bool{}
	for _, t := range o.tools {
		if t != nil && t.GetType() == toolcore.NBToolTypeAgent {
			agentTools[t.Name()] = true
		}
	}
	sig.isSubAgent = func(tool string) bool { return agentTools[tool] || tool == "delegate_agent" }
	for i := len(o.refinementData) - 1; i >= 0; i-- {
		if !o.refinementData[i].PlanGate {
			sig.redirectStep = o.refinementData[i].StepIndex
			break
		}
	}
	sig.finalReviewDone = o.critiqueAttempts() > 0 && o.critiqueAttempts() >= o.maxRefinementAttempts
	return sig
}

func actionsUpdatePlan(actions []NBAgentPlannerToolAction) bool {
	for _, a := range actions {
		if a.Tool == toolcore.NotebookV2ToolName {
			return true
		}
	}
	return false
}
