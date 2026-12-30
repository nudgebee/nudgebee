package core

import (
	"context"
	"nudgebee/llm/attachments"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
	"time"

	"github.com/tmc/langchaingo/llms"
)

type ConversationStatus string

const (
	ConversationStatusInProgress           ConversationStatus = "IN_PROGRESS"
	ConversationStatusCompleted            ConversationStatus = "COMPLETED"
	ConversationStatusFailed               ConversationStatus = "FAILED"
	ConversationStatusKilled               ConversationStatus = "KILLED"
	ConversationStatusPending              ConversationStatus = "PENDING"
	ConversationStatusWaiting              ConversationStatus = "WAITING"
	ConversationStatusWaitingForClientTool ConversationStatus = "WAITING_FOR_CLIENT_TOOL"
	ConversationStatusTerminated           ConversationStatus = "TERMINATED"
	ConversationStatusQueued               ConversationStatus = "QUEUED"
)

// IsTerminalConversationStatus returns true if the conversation has reached a
// final state and should not be restarted or cleaned up by recovery jobs.
func IsTerminalConversationStatus(status ConversationStatus) bool {
	return status == ConversationStatusCompleted ||
		status == ConversationStatusFailed ||
		status == ConversationStatusKilled ||
		status == ConversationStatusTerminated
}

type AgentExecutionStatus string

const (
	AgentExecutionStatusInProgress           AgentExecutionStatus = "in_progress"
	AgentExecutionStatusSuccess              AgentExecutionStatus = "success"
	AgentExecutionStatusFail                 AgentExecutionStatus = "fail"
	AgentExecutionStatusTerminated           AgentExecutionStatus = "terminated"
	AgentExecutionStatusSkipped              AgentExecutionStatus = "skipped"
	AgentExecutionStatusWaiting              AgentExecutionStatus = "waiting"
	AgentExecutionStatusWaitingForClientTool AgentExecutionStatus = "waiting_for_client_tool"
)

type ConversationSource string

const (
	ConversationSourceUserInvestigation    ConversationSource = "UserInvestigation"
	ConversationSourcePrometheusQuery      ConversationSource = "PrometheusQuery"
	ConversationSourceLogQuery             ConversationSource = "LogQuery"
	ConversationSourceInvestigation        ConversationSource = "Investigation"
	ConversationSourceInstantNotification  ConversationSource = "InstantNotification"
	ConversationSourceWorkflowBuilder      ConversationSource = "WorkflowBuilder"
	ConversationSourceDashboardBuilder     ConversationSource = "DashboardBuilder"
	ConversationSourceUserInvestigationCLI ConversationSource = "UserInvestigationCli"
	ConversationSourceOptimize             ConversationSource = "Optimize"
	ConversationSourceAutomation           ConversationSource = "Automation"
	ConversationSourcePRLifecycle          ConversationSource = "pr_lifecycle"
	ConversationSourceRecommendation       ConversationSource = "recommendation"
	ConversationSourceTriageClassification ConversationSource = "triage_classification"
	// ConversationSourceTriagePolicyCheck is alert triage asking event_triage
	// whether the account's severity policy sets one new alert's level.
	ConversationSourceTriagePolicyCheck ConversationSource = "triage_policy_check"
	ConversationSourceIncidentAnalysis  ConversationSource = "incident_analysis"
)

// DO not use for API calls
type NBAgentRequest struct {
	KnowledgePolicy         KnowledgePolicy        `json:"-"`
	KnowledgePolicyResolved bool                   `json:"-"`
	Query                   string                 `json:"query" mapstructure:"required" validate:"required"`
	AccountId               string                 `json:"account_id" mapstructure:"required" validate:"required"`
	ConversationId          string                 `json:"conversation_id"`
	AgentId                 string                 `json:"agent_id"`
	ParentAgentId           string                 `json:"parent_agent_id"`
	MessageId               string                 `json:"message_id"`
	UserId                  string                 `json:"user_id"`
	ConversationContext     string                 `json:"conversation_context"`
	QueryContext            string                 `json:"query_context"`
	QueryConfig             toolcore.NBQueryConfig `json:"query_config"`
	EnableQueryRefinement   bool                   `json:"enable_query_refinement"`
	// AccountContext is the stable, account-wide GlobalContext. ReAct planners
	// place it in their account-scoped cacheable system prefix.
	AccountContext string `json:"account_context,omitempty"`
	// AccountPrompt is request/entry-point-specific additional guidance (for
	// example event-analysis instructions) and stays in the dynamic human turn.
	AccountPrompt      string                        `json:"account_prompt"`
	SessionId          string                        `json:"session_id"`
	ConversationSource ConversationSource            `json:"source"`
	EnableCritique     bool                          `json:"enable_critique"`
	ClientTools        []toolcore.NBToolCommand      `json:"client_tools"`
	Capabilities       toolcore.AgentCapabilities    `json:"capabilities"`
	PreviousState      string                        `json:"previous_state"`
	Images             []attachments.ImageAttachment `json:"images,omitempty"`
	// SkillsContext carries fully-rendered skill content (a `<skills>...</skills>` block)
	// for agents whose planner type is AgentPlannerTypeCustom AND whose Execute()
	// makes direct LLM calls (loganalysis, logs_default.generateFinalResponse,
	// resource_search, websearch). These agents bypass the executor's systemMessage
	// path so the lazy `load_skills` tool flow used by ReAct planners does not
	// reach them. The executor populates this field eagerly with the bodies of every
	// active KB mapped to (agent.GetName() ∪ InheritSkillsFromAgents), narrowed to
	// SelectedSkillIds when question-aware selection is enabled. The custom Execute()
	// reads this field and prepends the block to its LLM prompt.
	SkillsContext string `json:"skills_context,omitempty"`
	// AgentInstructions is the text this agent always gets: skills linked to it
	// with "always load" set (#40899). The executor
	// resolves it per agent run (resolveAgentInstructions); it is not forwarded
	// to sub-agents, which resolve their own.
	AgentInstructions string `json:"agent_instructions,omitempty"`
	// AlwaysLoadedKBIDs are the skills already in full in AgentInstructions.
	// Knowledge discovery leaves them out so the model doesn't see them twice;
	// a skill cut at the size cap is not listed, so search can find the rest.
	AlwaysLoadedKBIDs []string `json:"always_loaded_kb_ids,omitempty"`
	// InheritSkillsFromAgents lists ancestor agent names whose mapped KBs should be
	// surfaced to this agent in addition to its own. Custom-planner delegators
	// (metrics, traces, logs, logs_default) append their own name when invoking a
	// sub-agent so the sub-agent's lazy <skill-lists> + load_skills flow knows about
	// skills the user mapped to the parent — without this propagation those skills
	// would be silently invisible at the delegation boundary.
	InheritSkillsFromAgents []string `json:"inherit_skills_from_agents,omitempty"`
	// OriginalQuery captures the user's verbatim top-level question before any
	// rewriting by sub-agents (a sub-agent's command is mechanical — "fetch CPU for
	// pod foo" — and would destroy the relevance signal). It is set once at top-level
	// executor entry and propagated unchanged through delegation. Empty means this
	// is the top-level invocation; non-empty means we are running under a parent.
	OriginalQuery string `json:"original_query,omitempty"`
	// OriginalQueryFromUser says OriginalQuery is text a person typed, not a
	// prompt this system generated (an event investigation, an automation, a
	// notification). Set where OriginalQuery is, from the conversation's source,
	// and carried with it. A reader that takes constraints from OriginalQuery —
	// a time window, a limit — must check this first: a generated prompt contains
	// phrases like "last 2h" that are instructions to the model, not a request.
	OriginalQueryFromUser bool `json:"original_query_from_user,omitempty"`
	// SelectedSkillIds is retained for custom code-analysis and compatibility
	// paths. Account-wide runtime knowledge discovery does not use it.
	SelectedSkillIds []string `json:"selected_skill_ids,omitempty"`
	// IsResume marks the request as a resume of an already-active conversation
	// (client-tool-result, dead-worker recovery). When true, handleConversationRequest
	// skips the IN_PROGRESS guard at conversation.go:685 — the conversation is
	// expected to be IN_PROGRESS because markConversationActive flips it just
	// before this request enters the loop. Without this bypass, the resume worker
	// rejects its own work as "already in progress" (regression introduced by
	// #29973). New-turn requests must keep IsResume=false so legitimate races
	// (user submits while another turn is running) still surface as errors.
	IsResume bool `json:"is_resume,omitempty"`
	// TopLevelResume is internal: resume_v2 is resuming the turn's top-level
	// agent after a followup. Its OriginalQuery is already restored, so
	// seedOriginalQuery cannot be what marks it top level (#40085).
	TopLevelResume bool `json:"-" mapstructure:"-"`
	// IsQueuedDispatch is internal: the queue claim owns this fresh message.
	IsQueuedDispatch bool `json:"-" mapstructure:"-"`
	// CallerSource is internal: the source the caller sent for this turn,
	// before any fallback to the conversation's stored source, so a user's
	// follow-up on an alert conversation can be told from the alert itself.
	CallerSource ConversationSource `json:"-" mapstructure:"-"`
	// UserChatOrigin is internal: the chat endpoint judged this turn, when it
	// arrived, to be a person's own message (not an answer to a follow-up, a
	// dismissal or a pick of a fix). The turn's new message row is marked with
	// it (MessageOriginUserChat). Readers check the row, never this field: a
	// resumed turn rebuilds its request from the stored conversation.
	UserChatOrigin bool `json:"-" mapstructure:"-"`
	// RunProfile is internal: the profile of a governed run this request
	// creates (from a validated run claim), written on the new conversation.
	// Never decoded from a request body.
	RunProfile *RunProfile `json:"-" mapstructure:"-"`
	// KBPrestepContent holds relevant knowledge retrieved before planning. The
	// planner renders it into the human message, not the cacheable system prefix.
	KBPrestepContent string `json:"kb_prestep_content,omitempty"`
	// RAGExamples holds the agent's RAG examples retrieved for this query. They
	// vary per query, so the planner renders them into the human message, not
	// the cacheable system prefix.
	RAGExamples string `json:"rag_examples,omitempty"`
	// KBReferences holds references to knowledge base sources retrieved by the pre-step.
	KBReferences []AgentReference `json:"kb_references,omitempty"`
	// KBPrestepExecuted indicates whether pre-step RAG retrieval has already been performed
	// for this turn or propagated from a parent invocation, avoiding redundant embedding and RAG queries.
	KBPrestepExecuted bool `json:"kb_prestep_executed,omitempty"`
	// SkillListsMenu holds the compact `<skill-lists>` candidate index. Like
	// KBPrestepContent, it is rendered into the human message.
	SkillListsMenu string `json:"skill_lists_menu,omitempty"`
	// ChannelContext holds conversation observed in a messaging channel the
	// tenant opted into watching. It is third-party text that nobody addressed
	// to the agent, so it is kept in its own field rather than folded into
	// Query: once concatenated, no downstream component can tell the user's
	// request apart from what other people happened to say. The planner renders
	// it into the human message inside a fenced block, and the rule for treating
	// it as reference-only lives in the shared security rules, where it is
	// operator-controlled rather than sitting inside the untrusted content.
	ChannelContext string `json:"channel_context,omitempty"`
	// ChannelContextRefs carries the provenance of ChannelContext — channel plus
	// per-message author/preview/permalink. Persisted as a channel_context
	// conversation reference for the UI's citation; never rendered into the
	// prompt.
	ChannelContextRefs map[string]any `json:"channel_context_refs,omitempty"`
	// MemoryContext carries the composed memory slab (preferences, patterns,
	// decisions, collective, plus the <memory_index> audit footer).
	// Rendered as a reference-framed <user_memory> block in the human message.
	MemoryContext string `json:"memory_context,omitempty"`
	// UserStyle is the user's <user_style> block (tone, verbosity, format).
	// It is an instruction on how to answer, so it is rendered as its own
	// block right before <question> in the human message, never inside
	// <user_memory> (see renderUserStyleBlock).
	UserStyle string `json:"user_style,omitempty"`
	// ReplyRef is an opaque per-question correlator echoed back unchanged on
	// the /llm/response webhook — see ConversationApiRequest.ReplyRef. Never
	// read by any agent; carried only for sendReplyToNotificationServer.
	ReplyRef string `json:"reply_ref,omitempty"`
	// AskerRef: same mechanism as ReplyRef, see ConversationApiRequest.AskerRef.
	AskerRef string `json:"asker_ref,omitempty"`
	// Title, when set, names a new conversation instead of the query-derived or
	// LLM-generated title. For automated runs whose title other code reads.
	Title string `json:"title,omitempty"`
	// Platform names the app this conversation is answered in (see
	// PlatformSlack/PlatformMSTeams/PlatformGoogleChat/PlatformWeb). Empty means
	// unknown — resolvePlatform() then falls back to guessing from SessionId's
	// shape, same as before this field existed.
	Platform string `json:"platform,omitempty"`
	// PreRunWorkspaceFiles holds files to persist into the turn's workspace
	// after WithRunScope is attached.
	PreRunWorkspaceFiles []PreRunWorkspaceFile `json:"-"`
}

// PreRunWorkspaceFile is a file persisted into the turn's workspace after
// WithRunScope is attached, with optional prompt notes appended to
// request.Query depending on whether the save succeeded.
type PreRunWorkspaceFile struct {
	Path     string
	Content  string
	OnSaved  string
	OnFailed string
}

// DO not use for API calls
type NBAgentResponse struct {
	Response              []string                           `json:"response"`
	AgentName             string                             `json:"agent_name"`
	Query                 string                             `json:"query"`
	AgentStepResponse     []ToolInvocation                   `json:"agent_step_response"`
	AgentStepResponseData any                                `json:"agent_step_response_data"`
	ConversationId        string                             `json:"conversation_id"`
	SessionId             string                             `json:"session_id"`
	Status                ConversationStatus                 `json:"status"`
	AgentId               string                             `json:"agent_id"`
	MessageId             string                             `json:"message_id"`
	IsTerminal            bool                               `json:"is_terminal"`
	FollowupRequest       FollowupRequest                    `json:"followup"`
	QueryConfig           *toolcore.NBQueryConfig            `json:"query_config,omitempty"`
	References            []toolcore.NBToolResponseReference `json:"references,omitempty"`
}

type NBAgentPlannerToolActionCondition struct {
	Prompt           string   `json:"prompt,omitempty"`
	Expression       string   `json:"expression,omitempty"`
	ExpectedResponse string   `json:"expected_response,omitempty"`
	AllowedResponses []string `json:"allowed_responses,omitempty"`
}

type NBAgentPlannerToolAction struct {
	Tool      string `json:"tool"`
	ToolInput string `json:"tool_input"`
	// NativeToolInput preserves the provider's original function arguments for
	// exact ReAct4 history replay. ToolInput is the execution-safe form with
	// planner metadata such as _thought removed. Empty for ReAct3 and for
	// steps persisted before native per-call attribution existed.
	NativeToolInput string `json:"native_tool_input,omitempty"`
	Log             string `json:"log"`
	ToolID          string `json:"tool_id"`
	// DisplayID is a human-readable sequential identifier (e.g. "E1", "E2", "E3")
	// assigned by the ReAct3 planner as steps are generated, for use in citations
	// and the response formatter. Empty for planner types that do not run react_3
	// (tool / classification agents).
	DisplayID string `json:"display_id,omitempty"`
	// SourceToolID is the ToolID of the step whose result this action reused
	// from the turn cache. A cache hit takes the new action's ToolID but runs
	// nothing and writes no tool-call row, so a citation of this step has to
	// resolve to the row of the step that actually ran. Empty when the action ran.
	SourceToolID string                            `json:"source_tool_id,omitempty"`
	Dependency   []string                          `json:"dependency"`
	Condition    NBAgentPlannerToolActionCondition `json:"condition"`
	// TurnID groups the actions that the model emitted in a SINGLE completion
	// (a parallel tool-call batch). react_4 flattens each action into its own
	// step, so without this marker the rebuilt history splits one assistant turn
	// into N separate assistant messages. That reshaping is not cosmetic for
	// Gemini thinking models: they attach the reasoning signature to the FIRST
	// functionCall part of a turn only, so siblings replayed as standalone
	// messages arrive with no signature of their own and the request is rejected
	// ("...missing a thought_signature..., position 2"). Empty for steps
	// persisted before this field existed, which are then replayed one per
	// message exactly as before.
	TurnID string `json:"turn_id,omitempty"`
	// FollowupAnswer is the user's answer to a question this call's sub-agent
	// asked, set only for the call's resumed run and handed to the tool as
	// NbToolContext.FollowupAnswer. Not persisted: it belongs to one resume.
	FollowupAnswer string `json:"-"`
	// ExecutionBatchID groups tool calls that were emitted in one multi-action
	// planner turn. ExecutionMode records whether the shared executor actually
	// dispatched that batch through its parallel or sequential path; this is a
	// dispatch-strategy marker, not a claim that calls overlapped in wall-clock
	// time. A safety pre-flight can downgrade a model-emitted batch to sequential.
	ExecutionBatchID          string `json:"execution_batch_id,omitempty"`
	ExecutionMode             string `json:"execution_mode,omitempty"`
	ExecutionBatchSize        int    `json:"execution_batch_size,omitempty"`
	ExecutionParallelismLimit int    `json:"execution_parallelism_limit,omitempty"`
	SequentialFallbackReason  string `json:"sequential_fallback_reason,omitempty"`
	PlannerIteration          int    `json:"planner_iteration,omitempty"`
	// PlanStep is the id of the update_notebook_v2 plan step this call serves:
	// the model's reserved _plan_step argument, else the step in progress when
	// the call was made (#41443). Persisted in the tool-call row's metadata so
	// the UI can group calls under their step. Empty without a structured plan.
	PlanStep string `json:"plan_step,omitempty"`
	// PlanStepInferred is set when PlanStep came from the step in progress
	// rather than the model naming it, so link quality can be measured.
	PlanStepInferred bool `json:"plan_step_inferred,omitempty"`
	// ThoughtSignature is the provider's opaque record of the reasoning that
	// produced THIS tool call. Gemini 2.5/3.x thinking models return one with
	// each native function call and require it replayed verbatim whenever that
	// call reappears in history; on 3.x a replay without it fails the request
	// with HTTP 400 ("Function call is missing a thought_signature in
	// functionCall parts").
	//
	// It lives on the action rather than in planner-local state because react_4
	// rebuilds its native message list from the persisted steps on every Plan()
	// call — including after a suspend/resume — so anything not stored here is
	// gone by the next turn. Only the originating provider can produce it: it is
	// opaque, must never be synthesized, and is simply absent for planners and
	// providers that do not use native tool calling.
	ThoughtSignature []byte `json:"thought_signature,omitempty"`
	// MemoryRefs is the LLM's self-attribution: which injected memory
	// item(s) shaped THIS action. ReAct3 populates it when the model emits
	//   <action>...<memory_used><ref n="N" note="..."/></memory_used></action>
	// ReAct4 populates it from the reserved native `_memory_refs` argument.
	// The N is the 1-based [mN] position from the memory block's
	// <memory_index> footer. Persisted verbatim on the tool_calls row
	// (llm_conversation_tool_calls.memory_refs jsonb) so a query-time
	// JOIN back to llm_conversation_references (via metadata.position)
	// derives per-row `used=true` for the audit UI.
	MemoryRefs []NBAgentPlannerToolActionMemoryRef `json:"memory_refs,omitempty"`
}

// NBAgentPlannerToolActionMemoryRef is one LLM-emitted attribution of a
// memory row to an action. Position is the [mN] marker from the memory
// block (1-based). Note is the LLM's short reason. Both come straight
// from <memory_used><ref n="N" note="..."/> and are stored raw.
type NBAgentPlannerToolActionMemoryRef struct {
	Position int    `json:"position"`
	Note     string `json:"note,omitempty"`
}

type NBAgentPlannerToolActionStep struct {
	Action      NBAgentPlannerToolAction `json:"action"`
	Observation string                   `json:"observation"`
	Status      ToolStatus               `json:"status"`
	// ApprovalDenied marks an explicit user rejection, distinct from other tool failures.
	// ReAct4 uses it to review the final answer against the approval decision.
	ApprovalDenied bool `json:"approval_denied,omitempty"`
	IsTerminal     bool `json:"is_terminal"`
	// IsDuplicateCacheHit marks a step whose result came from the per-turn tool-call
	// cache (a repeated call). It is transient (in-memory, live turn only) and drives
	// a scratchpad-render-time "already executed — don't repeat" notice for the planner
	// WITHOUT polluting the stored Observation (so it never reaches the terminal
	// response, GetToolInvocations/UI, or the summarizer). Never set on terminal steps.
	IsDuplicateCacheHit bool `json:"-"`
	// NoProgressRepeatCount is how many CONSECUTIVE same-tool no-progress calls
	// have led up to and include this step in the current turn. "No progress" =
	// status=failure OR status=empty-result OR trivial observation OR byte-identical
	// to a prior same-tool observation under a different input. Consolidates the
	// three prior per-class counters (byte-identical, trivial-result, access-denied)
	// into ONE tool-agnostic signal — see countConsecutiveNoProgressForTool and
	// isNoProgressStep in executor_planner.go. Drives the noProgressNotice
	// scratchpad prefix when >= noProgressLoopThreshold. Transient and render-only,
	// like IsDuplicateCacheHit — never enters persisted step / UI / summarizer.
	NoProgressRepeatCount int                                `json:"-"`
	References            []toolcore.NBToolResponseReference `json:"references"`
	Followup              *FollowupRequest                   `json:"followup,omitempty"`
	// Metadata carries tool-execution telemetry (exit status, duration,
	// stderr, truncation) used by the prompt-assembly seams to append a
	// trailing `[exitStatus: N | executionDuration: Xms]` footer to the
	// observation text — without baking the footer into Observation itself
	// (which would also leak it to the UI render of the response column).
	Metadata *toolcore.NBToolResponseMetadata `json:"metadata,omitempty"`
	// CompressedObservation caches the LLM-generated summary for this step's observation.
	// Computed once when the step is first compressed, then reused across subsequent
	// scratchpad builds to avoid redundant LLM calls.
	CompressedObservation string `json:"compressed_observation,omitempty"`
	// SubAgentEvidence is a small, budget-bounded manifest of the concrete tool calls
	// the sub-agent behind this step actually ran. It is rendered verbatim after the
	// observation and — unlike Observation — is exempt from compression: the raw
	// observation may be summarized as the step ages, but this distilled manifest
	// survives so the orchestrator can always reconcile against the real artifacts.
	// It is intentionally excluded from the scratchpad's compression-activation byte
	// count so it never drags the window-pressure threshold. Empty for non-agent steps.
	SubAgentEvidence string `json:"sub_agent_evidence,omitempty"`
	// IsCircuitOpen mirrors toolcore.NBToolResponse.IsCircuitOpen: this step's
	// Status is ToolStatusFailure because the tool's circuit breaker
	// fast-failed the call, not because the tool itself failed. Consulted so
	// a circuit-open step doesn't count toward the consecutive-failed-iteration
	// abort counter or the summarizer's hasAnyFailure signal the same way a
	// genuine tool failure does.
	IsCircuitOpen bool `json:"is_circuit_open,omitempty"`
}

type ToolStatus string

const (
	ToolStatusSuccess          ToolStatus = "SUCCESS"
	ToolStatusFailure          ToolStatus = "FAILURE"
	ToolStatusEmptyResult      ToolStatus = "EMPTY_RESULT"
	ToolStatusWaitingForClient ToolStatus = "WAITING_FOR_CLIENT"
	ToolStatusWaiting          ToolStatus = "WAITING"
)

type NBAgentPlannerFinishAction struct {
	Data              string             `json:"data"`
	Log               string             `json:"log"`
	Status            ConversationStatus `json:"status"`
	IsTerminal        bool               `json:"is_terminal"`
	Followup          FollowupRequest    `json:"followup"`
	AdditionalDetails map[string]any     `json:"additional_details,omitempty"`
	Invocations       []ToolInvocation   `json:"invocations,omitempty"`
	// memoryUsed is the answer's <memory_used> positions, saved only when the
	// planner returns this answer; nil when the turn had no memory index, empty
	// when it had one and none was used.
	memoryUsed []int
}

type ToolInvocation struct {
	Call       llms.ToolCall
	Response   llms.ToolCallResponse
	Log        string
	References []toolcore.NBToolResponseReference
	// Failed is true when the step's tool reported failure, so a wrapper that
	// forwards Response.Content upward doesn't relabel an error as success.
	Failed bool
	// DisplayID is the step's citation id (E1, E2, …) as the planner showed it
	// to the model. SourceToolID is set when the step reused a cached result
	// (see NBAgentPlannerToolAction.SourceToolID).
	DisplayID    string `json:",omitempty"`
	SourceToolID string `json:",omitempty"`
}

type NBAgentPlanner interface {
	Plan(ctx context.Context, intermediateSteps []NBAgentPlannerToolActionStep, input string) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error)
	GetTools() []toolcore.NBTool
	Marshal() ([]byte, error)
	Unmarshal([]byte) error
}

type NBAgentNotebookProvider interface {
	GetNotebook() string
}

type MemoryFact struct {
	Content    string `json:"content"`
	Subject    string `json:"subject,omitempty"`
	IsPattern  bool   `json:"is_pattern"`
	IsWorkflow bool   `json:"is_workflow"`
	IsUpdate   bool   `json:"is_update"`
	Type       string `json:"type,omitempty"`
	OldContent string `json:"old_content,omitempty"`
	// UpdateID is the id of the Existing Knowledge team entry this fact
	// replaces.
	UpdateID string `json:"update_id,omitempty"`
	// Description is the human-readable sentence the consolidator surfaces
	// for inferred patterns ("you frequently investigate payments-api in
	// prod"). The extractor prompt emits this for is_pattern records so the
	// UI doesn't have to fall back to a templated render.
	Description string `json:"description,omitempty"`
	// Rationale captures the "why" for decision-type facts so the UI's
	// "you decided X because Y" subtitle is populated on auto-extracted
	// rows.
	Rationale string `json:"rationale,omitempty"`
	// EvidenceQuote is the user's own words that justify an inferred fact
	// (a short verbatim snippet from the turn). Stored as provenance so a
	// human can verify why the memory was inferred.
	EvidenceQuote string `json:"evidence_quote,omitempty"`
	// PatternKind is the snake_case category the extractor assigns to a
	// pattern record (e.g. frequent_namespace, diagnostic_playbook).
	// Required when IsPattern is true — without it the projection step
	// falls back to a single default kind and every pattern row collapses
	// to the same value, defeating the per-kind diversity cap downstream.
	PatternKind string `json:"pattern_kind,omitempty"`
	// DecisionType is the snake_case category for decision-type records
	// detected from conversation text (e.g. runbook_chosen, tool_selected,
	// recommendation_accepted). Click-wired writes (Approve/Decline,
	// thumbs up/down) flow through the dedicated decisions_record RPC
	// instead and don't ride this field.
	DecisionType string `json:"decision_type,omitempty"`
}

// AgentPlannerType names either a DECLARED intent — what an agent's
// GetPlannerType() returns to describe the kind of work it does — or the runtime
// ENGINE the executor resolves that intent to. Agents only ever declare an intent
// type; the engine type (AgentPlannerTypeReAct3) is produced by
// resolveEffectivePlannerType and must never be returned by GetPlannerType().
type AgentPlannerType string

// Declared intent types — an agent's GetPlannerType() returns exactly one of these.
// Several resolve to the same runtime engine (see resolveEffectivePlannerType):
// ReAct and Orchestrating both run as ReAct3. The distinction is intent, not
// implementation (e.g. Orchestrating = coordinates sub-agents; ReAct = leaf task
// executor), and it still drives tool-loading, prompt hints, and memory behavior.
const (
	AgentPlannerTypeTool           AgentPlannerType = "tools"
	AgentPlannerTypeReAct          AgentPlannerType = "react"
	AgentPlannerTypeOrchestrating  AgentPlannerType = "orchestrating"
	AgentPlannerTypeCustom         AgentPlannerType = "custom"
	AgentPlannerTypeConversational AgentPlannerType = "conversation"
	AgentPlannerTypeClassification AgentPlannerType = "classification"
)

// AgentKnowledgeMode controls how question-relevant account knowledge is
// presented to an agent. ReAct agents default to a compact candidate index and
// load individual candidates on demand. Custom agents must opt in because they
// build their own LLM messages and cannot call load_skills unless their Execute
// implementation provides a tool loop.
type AgentKnowledgeMode string

const (
	AgentKnowledgeDisabled   AgentKnowledgeMode = "disabled"
	AgentKnowledgeIndexOnly  AgentKnowledgeMode = "index_only"
	AgentKnowledgeAutoChunks AgentKnowledgeMode = "auto_chunks"
)

// NBAgentKnowledgeModeProvider is implemented by custom agents that directly
// consume bounded, question-relevant knowledge chunks in their LLM prompt.
// Custom delegators should remain disabled and let their underlying ReAct
// provider agent perform its own discovery for the delegated task.
type NBAgentKnowledgeModeProvider interface {
	GetKnowledgeMode() AgentKnowledgeMode
}

// AgentPlannerTypeReAct3 is the runtime ENGINE, not a declared type: no agent's
// GetPlannerType() returns it. resolveEffectivePlannerType maps the ReAct and
// Orchestrating intents to it. It exists as a value (rather than only the
// *NBReActPlanner3 concrete type) because prompt assembly and response formatting
// must select react-style behavior before the planner instance is created.
const AgentPlannerTypeReAct3 AgentPlannerType = "react_3"

// AgentPlannerTypeReAct4 is the provider-native tool-calling ENGINE (also not a
// declared type). Like ReAct3 it is produced at runtime, not returned by any
// agent's GetPlannerType(): a ReAct/Orchestrating agent resolves to ReAct4
// when LlmServerPlannerEngine is auto/react4 AND the resolved provider/model supports
// native tool calling (see SupportsNativeTools / useReAct4Engine); otherwise it
// falls back to ReAct3. See docs/planner_react_4.md.
const AgentPlannerTypeReAct4 AgentPlannerType = "react_4"

// NBAgentReAct4Provider is an opt-in marker. An agent implementing it with
// PrefersReAct4() == true runs under the ReAct4 native tool-calling planner
// regardless of LlmServerPlannerEngine — but never bypasses the capability
// gate: if the resolved provider/model lacks native tool support it still falls
// back to ReAct3 (fail-closed, see useReAct4Engine).
//
// It exists so a ReAct4 mirror of an agent can be registered under its own
// handle for side-by-side evaluation without flipping the global flag for every
// account. An implementing agent keeps declaring its normal planner type
// (Orchestrating/ReAct), so every gate keyed on the DECLARED type — query cap,
// memory extraction, response formatting, DisplayID assignment — behaves
// identically to the agent it mirrors. Only the planner engine differs.
type NBAgentReAct4Provider interface {
	PrefersReAct4() bool
}

type NBAgentPromptRagFormat string

const (
	NBAgentPromptRagFormatString NBAgentPromptRagFormat = "string"
	NBAgentPromptRagFormatJson   NBAgentPromptRagFormat = "json"
)

type NBAgentPromptRag struct {
	Module         string                 `json:"module"`
	Format         NBAgentPromptRagFormat `json:"format"`
	QuestionKey    string                 `json:"question_key,omitempty"`
	AnswerKey      string                 `json:"answer_key,omitempty"`
	ExplanationKey string                 `json:"explanation_key,omitempty"`
	Records        int                    `json:"records,omitempty"`
}

type NBAgentPromptExampleAnswerStep struct {
	Tool        string `json:"tool"`
	Input       string `json:"input"`
	Explanation string `json:"explanation,omitempty"`
}

type NBAgentPromptExample struct {
	Question    string                           `json:"question"`
	Answer      string                           `json:"answer,omitempty"`
	AnswerSteps []NBAgentPromptExampleAnswerStep `json:"answer_steps,omitempty"`
	Explanation string                           `json:"explanation,omitempty"`
}

type NBAgentPrompt struct {
	Role         string                 `json:"role,omitempty"`
	Instructions []string               `json:"instructions,omitempty"`
	Examples     []NBAgentPromptExample `json:"examples,omitempty"`
	Constraints  []string               `json:"constraints,omitempty"`
	ToolUsage    map[string][]string    `json:"tool_usage,omitempty"`
	OutputFormat string                 `json:"output_format,omitempty"`
	Schema       []string               `json:"schema,omitempty"`
	Rag          NBAgentPromptRag       `json:"rag,omitempty"`
	Variables    []string               `json:"variables,omitempty"`
}

type NBAgent interface {
	GetName() string
	GetNameAliases() []string
	GetDescription() string
	GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool
	GetSystemPrompt(ctx *security.RequestContext, query NBAgentRequest) NBAgentPrompt
	GetPlannerType() AgentPlannerType
}

// NBAgentCategoryProvider is an optional interface that lets an agent declare
// its model category (ModelTier). executeAgent stamps the category onto the
// request context so the agent's LLM calls resolve the category-specific
// model. An agent that does not implement it defaults to the Retrieval tier
// (see agentModelCategory).
type NBAgentCategoryProvider interface {
	GetModelCategory() llmruntime.ModelTier
}

// agentModelCategory returns the category an agent opted into, or a sensible
// default when it declared none. An explicit NBAgentCategoryProvider always
// wins (the "someone is overriding model_tier" case).
//
// Defaults when nothing is declared:
//   - Classification agents → Summary. A classification planner is a single-shot
//     analysis/extraction task (map an alert title to a service, pick one label),
//     which wants the Summary-tier model, not the cheap Retrieval floor.
//   - Everything else → Retrieval. Retrieval is the fleet floor: most agents are
//     read/query tools, so defaulting to Retrieval keeps them untagged while
//     still routing them off the (expensive) global model.
//
// Agents that need a different tier opt in explicitly — Summary (analysis/extract)
// or Reasoning (orchestrators). Global is no longer a per-agent routing target; it
// remains the inherited base/fallback every tier resolves to when its own model is
// unconfigured.
func agentModelCategory(agent NBAgent) llmruntime.ModelTier {
	if agent == nil {
		return llmruntime.ModelTierRetrieval
	}
	if p, ok := agent.(NBAgentCategoryProvider); ok {
		return p.GetModelCategory()
	}
	if agent.GetPlannerType() == AgentPlannerTypeClassification {
		return llmruntime.ModelTierSummary
	}
	return llmruntime.ModelTierRetrieval
}

// isSingleShotClassifier reports whether the agent is a single-shot
// classification agent (planner type Classification, or an NBSingleShotAgent).
// These agents — e.g. webhook_subject_name_extractor, event_triage — are invoked programmatically by internal
// callers (webhook handlers, etc.) with a throwaway conversation per call and
// never carry follow-up turns. The conversational-enrichment background tasks
// (acknowledgment, title/summary generation, conversation-context extraction,
// long-term memory extraction, response evaluation) never surface to a user or
// get reused for them, so running those only burns tokens, latency, and cost.
// Callers use this to skip that enrichment for internal classifier runs.
func isSingleShotClassifier(agent NBAgent) bool {
	if agent == nil {
		return false
	}
	if agent.GetPlannerType() == AgentPlannerTypeClassification {
		return true
	}
	s, ok := agent.(NBSingleShotAgent)
	return ok && s.SingleShot()
}

// isContextExtractionApplicable reports whether a conversation source should run
// asynchronous conversation context distillation (context_memories_extractions).
// Headless automated pipelines (alert investigations, PR lifecycle bots, workflow
// automations, and recommendation generators) never reuse conversational context.
func isContextExtractionApplicable(source ConversationSource) bool {
	switch source {
	case ConversationSourceInvestigation,
		ConversationSourceAutomation,
		ConversationSourcePRLifecycle,
		ConversationSourceRecommendation:
		return false
	default:
		return true
	}
}

// NBAgentCacheScopeProvider is an optional interface that allows agents to define
// their caching stability scope (e.g. Account or Global level vs Conversation).
type NBAgentCacheScopeProvider interface {
	GetCacheScope() llmruntime.CacheScope
}

// NBAgentRequestAwareToolProvider is an optional interface for agents whose
// toolset depends on the request — e.g. the remediation agent drops its
// execute tool when serving a recommendation-resolution request. The canonical
// GetSupportedTools stays the superset shown by listing surfaces.
type NBAgentRequestAwareToolProvider interface {
	GetSupportedToolsForRequest(ctx *security.RequestContext, request NBAgentRequest) []toolcore.NBTool
}

// SupportedToolsForRequest resolves an agent's toolset for a specific request,
// preferring the request-aware variant when the agent implements it. Both the
// planner (which tools the prompt advertises) and the dispatch-time auth check
// (which tools may actually run) resolve through this, so a request-mode
// restriction holds even if the model emits a tool outside the advertised set.
func SupportedToolsForRequest(ctx *security.RequestContext, agent NBAgent, request NBAgentRequest) []toolcore.NBTool {
	if provider, ok := agent.(NBAgentRequestAwareToolProvider); ok {
		return provider.GetSupportedToolsForRequest(ctx, request)
	}
	return agent.GetSupportedTools(ctx)
}

type NBAgentExecutorLlmResponseHandler interface {
	UpdateExecutorLlmResponse([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error)
}

type NBAgentExecutorToolResponseHandler interface {
	UpdateToolResponseForPlanner(NBAgentPlannerToolAction, string) string
}

type NBAgentResponseHandler interface {
	PostProcessResponse(ctx *security.RequestContext, request NBAgentRequest, response NBAgentResponse) NBAgentResponse
}

type NBCustomAgent interface {
	NBAgent
	Execute(ctx *security.RequestContext, query NBAgentRequest) (NBAgentResponse, error)
}

// NBAgentInternalProvider marks a system agent that only the platform runs, such
// as event_triage (#44040), which alert triage calls for each new alert. It is
// not something to chat with, route to or delegate to: ListAgents leaves it out,
// so the auto-router, suggestions, tool search, the help agent and the agent
// pickers never offer it. Settings that need it by name (knowledge-base
// mappings, a per-agent model) still reach it.
type NBAgentInternalProvider interface {
	InternalAgent() bool
}

// IsInternalAgent reports whether only the platform runs this agent.
func IsInternalAgent(agent NBAgent) bool {
	p, ok := agent.(NBAgentInternalProvider)
	return ok && p.InternalAgent()
}

// NBSingleShotAgent marks an agent that, like a Classification planner, is
// called programmatically with a throwaway conversation and answers once (see
// isSingleShotClassifier), for an agent whose planner type is not
// Classification.
type NBSingleShotAgent interface {
	SingleShot() bool
}

type NBAgentToolCallback interface {
	BeforeToolCall(toolcall NBAgentPlannerToolAction)
	AfterToolCallResponse(toolcall NBAgentPlannerToolAction, response toolcore.NBToolResponse)
}

// NBAgentIterationProvider allows an agent to declare its own maximum ReAct
// iteration count, overriding the global LLMServerAgentReActMaxIterations config.
// Implement this on short-lived tool-agents (e.g., query generators) to prevent
// runaway retry loops. The executor uses min(agent cap, global config).
type NBAgentIterationProvider interface {
	GetMaxIterations() int
}

// NBAgentTimeoutProvider allows an agent to declare a wall-clock timeout
// for its entire execution. The executor wraps the run context with this
// deadline before entering the main loop. Implement on agents with bounded
// latency SLAs (e.g., sub-agents invoked by orchestrators).
type NBAgentTimeoutProvider interface {
	GetTimeout() time.Duration
}

// NBAgentParentTerminalProvider is an explicit opt-in for agents whose terminal
// result is also the final result of the calling parent. Most ReAct agents mark
// their own final answer IsTerminal, but that only means the child has finished;
// ordinary agent-as-tool calls must return that answer as evidence and let the
// parent synthesize it with sibling results. Specialized agents such as the
// automation builder opt in because their finalized artifact must bubble through
// ancestor planners unchanged.
type NBAgentParentTerminalProvider interface {
	PropagateTerminalResponseToParent() bool
}

// ResolveAgentParentTerminal separates child completion from parent
// finalization. Parent termination is fail-closed: it requires both a terminal
// child response and an explicit provider opt-in.
func ResolveAgentParentTerminal(agent NBAgent, childTerminal bool) bool {
	if !childTerminal {
		return false
	}
	provider, ok := agent.(NBAgentParentTerminalProvider)
	return ok && provider.PropagateTerminalResponseToParent()
}

// NBAgentNotebookSectionProvider lets an agent opt out of the planner's
// notebook/working-memory section in the system prompt. Default (when not
// implemented) is true — notebook discipline is mandated for SRE-style
// investigations. Time-constrained imperative agents (e.g., tbench-style
// task runners) implement this returning false to suppress the section
// entirely instead of relying on contradictory guidance.
type NBAgentNotebookSectionProvider interface {
	GetNotebookEnabled() bool
}

// ResolveAgentNotebookEnabled returns whether the planner notebook section
// should be rendered for this agent. Defaults to true unless the agent
// implements NBAgentNotebookSectionProvider and returns false.
func ResolveAgentNotebookEnabled(agent NBAgent) bool {
	if p, ok := agent.(NBAgentNotebookSectionProvider); ok {
		return p.GetNotebookEnabled()
	}
	return true
}

// NBAgentAccountContextProvider controls whether stable account-wide Global
// Context is added to an agent's system prompt. Built-in agents include it by
// default. User-curated custom agents opt out because their stored prompt and
// explicitly selected tools are their context contract; a future custom-agent
// setting can opt back in through this same capability.
type NBAgentAccountContextProvider interface {
	GetAccountContextEnabled() bool
}

// ResolveAgentAccountContextEnabled preserves the existing enabled default for
// agents that do not declare an account-context preference.
func ResolveAgentAccountContextEnabled(agent NBAgent) bool {
	if p, ok := agent.(NBAgentAccountContextProvider); ok {
		return p.GetAccountContextEnabled()
	}
	return true
}

// NBAgentMemoryProvider controls whether conversation memory is retrieved and
// composed for an agent. Built-in agents retain memory by default. User-curated
// custom agents opt out because their stored prompt and explicitly selected
// tools are their context contract; a future custom-agent setting can opt back
// in through this same capability.
type NBAgentMemoryProvider interface {
	GetMemoryEnabled() bool
}

// ResolveAgentMemoryEnabled preserves the existing enabled default for agents
// that do not declare a memory preference.
func ResolveAgentMemoryEnabled(agent NBAgent) bool {
	if p, ok := agent.(NBAgentMemoryProvider); ok {
		return p.GetMemoryEnabled()
	}
	return true
}

// NBAgentThinkingLevelProvider allows an agent to request a provider-native
// reasoning level for its planner calls. An empty value preserves the resolved
// model/default configuration.
type NBAgentThinkingLevelProvider interface {
	GetThinkingLevel() string
}

func ResolveAgentThinkingLevel(agent NBAgent) string {
	if p, ok := agent.(NBAgentThinkingLevelProvider); ok {
		return p.GetThinkingLevel()
	}
	return ""
}

// AgentModule identifies the functional bucket an agent belongs to. Used by
// the Memory Architecture to scope per-module memory (Patterns, Collective),
// filter tool visibility, and route signal collectors. Agents that span
// buckets can return multiple modules via NBAgentModuleProvider.
//
// Note: this enum mixes two axes — domain (Observability, K8sOps, CloudOps,
// FinOps) and capability (Automation). Memory routing treats them uniformly,
// so the mix is intentional; future split into AgentDomain + AgentCapability
// is a separate refactor that would also reshape the agent_module column.
type AgentModule string

const (
	AgentModuleObservability AgentModule = "observability" // logs/metrics/traces/alerts/RCA
	AgentModuleK8sOps        AgentModule = "k8s_ops"       // kubectl/helm/argocd/eks/gke/aks
	AgentModuleCloudOps      AgentModule = "cloud_ops"     // aws/gcp/azure infrastructure
	AgentModuleFinOps        AgentModule = "finops"        // cost/billing/budget
	AgentModuleAutomation    AgentModule = "automation"    // workflows/runbooks/playbooks
	AgentModuleGeneric       AgentModule = "generic"       // default fallback
)

// NBAgentModuleProvider is an optional interface agents implement to declare
// which functional module(s) they belong to. Agents that don't implement it
// are treated as AgentModuleGeneric. The executor calls ResolveAgentModule()
// which handles the fallback.
type NBAgentModuleProvider interface {
	// GetAgentModules returns the module tags for the agent. Return multiple
	// entries for multi-domain agents (e.g., AWS debug can be SRE + FinOps);
	// the first entry is treated as primary for ranking weight.
	GetAgentModules() []AgentModule
}

// ResolveAgentModule returns the primary module for an agent. Resolution order:
//  1. If the agent implements NBAgentModuleProvider, its first module wins.
//  2. Otherwise, the central agent-module registry (see agent_modules.go) is
//     consulted by agent name.
//  3. Otherwise, AgentModuleGeneric.
//
// This is the single read point used by memory bridge and signal collectors.
func ResolveAgentModule(agent NBAgent) AgentModule {
	if p, ok := agent.(NBAgentModuleProvider); ok {
		mods := p.GetAgentModules()
		if len(mods) > 0 {
			return mods[0]
		}
	}
	if mods := lookupAgentModules(agent.GetName()); len(mods) > 0 {
		return mods[0]
	}
	return AgentModuleGeneric
}

// ResolveAgentModules returns all modules an agent is tagged with. Same
// resolution order as ResolveAgentModule.
func ResolveAgentModules(agent NBAgent) []AgentModule {
	if p, ok := agent.(NBAgentModuleProvider); ok {
		mods := p.GetAgentModules()
		if len(mods) > 0 {
			return mods
		}
	}
	if mods := lookupAgentModules(agent.GetName()); len(mods) > 0 {
		return mods
	}
	return []AgentModule{AgentModuleGeneric}
}

// NBAgentDirectSummarization allows an agent to bypass the ReAct planner's
// next LLM call and proceed directly to summarizing a tool's output. Only works if summary tool is supported
type NBAgentDirectSummarization interface {
	// ShouldSummarizeNow checks if the output from a tool is suitable
	// for immediate summarization.
	// toolName: The name of the tool that was just executed.
	// observation: The string output (observation) from the tool.
	// Returns: True if the planner should immediately summarize the result.
	ShouldSummarizeNow(toolName string, observation string) bool
}

var agentCacheInvalidators []func(accountId string, agentName string)

func RegisterAgentCacheInvalidator(fn func(accountId string, agentName string)) {
	agentCacheInvalidators = append(agentCacheInvalidators, fn)
}

func InvalidateAllAgentCaches(accountId string, agentName string) {
	for _, fn := range agentCacheInvalidators {
		fn(accountId, agentName)
	}
}
