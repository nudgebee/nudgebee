package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/llms/classify"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

var uuidRegex = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// outputRefRegex matches {{ Tasks['task-id'].output.fieldname }} patterns for schema-driven validation.
var outputRefRegex = regexp.MustCompile(`Tasks\[['"]([^'"]+)['"]\]\.output\.(\w+)`)

// Plan revisions are unlimited. A previous maxPlanAttempts=3 cap silently auto-built once
// exceeded, which surfaced as "the third Request Changes skipped the approval step and started
// the build" (#34098). Building is the user's call, however many revisions it takes, so the
// builder now always returns to the approval prompt. state.PlanAttempts is still counted for
// logging, but nothing gates on it.
const (
	PlanApprovalOptionApprove = "Approve and Build"
	PlanApprovalOptionChanges = "Request Changes"
)

// turnIntent is the result of classifyTurnIntent — what the user wants this turn.
type turnIntent string

const (
	// turnIntentAnswer: a question/explanation/diagnosis with NO change requested → handleReadOnly.
	turnIntentAnswer turnIntent = "ANSWER"
	// turnIntentEdit: change an EXISTING workflow — fix a failure OR add/modify/remove a feature → handleEditEntry.
	turnIntentEdit turnIntent = "EDIT"
	// turnIntentCreate: build a NEW workflow → handleIntentAndPlan.
	turnIntentCreate turnIntent = "CREATE"
)

// providerAnnotationRegex matches a parenthetical annotation that leaks the cloud
// provider into a clarifying-question option label, e.g.
// "(AWS - assuming this is a K8s cluster)" (#30885). The provider alternation is derived
// from cloudAccountConfigTypes (the single source of truth) so it stays in sync as
// providers are added — no hardcoded list to drift. The benign "(recommended)" marker
// does not start with a provider keyword, so it is preserved.
var providerAnnotationRegex = buildProviderAnnotationRegex()

func buildProviderAnnotationRegex() *regexp.Regexp {
	keys := make([]string, 0, len(cloudAccountConfigTypes))
	for k := range cloudAccountConfigTypes {
		keys = append(keys, regexp.QuoteMeta(k))
	}
	sort.Strings(keys) // deterministic alternation order
	return regexp.MustCompile(`(?i)\s*\((?:` + strings.Join(keys, "|") + `)\b[^)]*\)`)
}

// idAnnotationRegex matches a stray "id=<value>" fragment (parenthesized or not) that
// survived provider-annotation stripping, e.g. a label of the form "prod-aws id=<uuid>".
var idAnnotationRegex = regexp.MustCompile(`(?i)\s*\(?\bid\s*=\s*[^)\s]+\)?`)

// sanitizeAccountOptionLabel strips internal identifiers (provider annotations, id=
// fragments, bare UUIDs) from an LLM-generated clarifying-question option label so the
// user never sees them. The provider annotation (#30885) is the primary target; the
// id=/UUID stripping is a backstop, since the UUID is now withheld from the clarification
// context entirely (#31141) so it should not appear in the first place. It is deliberately
// surgical: a human-readable suffix like "gcp-dev - team-alpha" is left intact because it
// may be the only thing distinguishing two accounts, and "(recommended)" is preserved.
// Returns the trimmed display name; may return "" if the label was nothing but an identifier.
func sanitizeAccountOptionLabel(label string) string {
	out := providerAnnotationRegex.ReplaceAllString(label, "")
	out = idAnnotationRegex.ReplaceAllString(out, "")
	out = uuidRegex.ReplaceAllString(out, "")
	// Trim trailing separators/brackets left behind by the removals
	// (e.g. "prod-aws (" or "prod-aws - ").
	out = strings.TrimRight(out, " -,(")
	return strings.TrimSpace(out)
}

// sanitizeQuestionOptions applies sanitizeAccountOptionLabel to each option, drops any
// that collapse to empty, and dedupes labels that become identical after stripping
// (preserving first-occurrence order). Comparison is case-insensitive.
func sanitizeQuestionOptions(options []string) []string {
	seen := make(map[string]struct{}, len(options))
	out := make([]string, 0, len(options))
	for _, opt := range options {
		clean := sanitizeAccountOptionLabel(opt)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	return out
}

const readOnlyToolStreakThreshold = 6

// Step budget of the agentic tool loop. The loop makes one tool call per step, so a fixed budget
// is a ceiling on the size of automation it can handle: a build spends a step per task it adds,
// and an edit spends a step per task it has to read. A flat 20 ended every build past about
// thirteen tasks, and edits of larger automations, before they reached finalize.
//
// toolLoopBaseSteps covers the work that does not grow with the automation (schema lookups,
// validate, finalize, corrections) and is the whole budget of a turn that only answers a
// question. toolLoopStepsPerTask lets a build or an edit read each task once and change it once.
// toolLoopMaxSteps bounds what a loop that never converges can cost, whatever the size.
const (
	toolLoopBaseSteps    = 20
	toolLoopStepsPerTask = 2
	toolLoopMaxSteps     = 80
)

// toolLoopStepBudget returns how many steps a loop that builds or edits the given automation may
// take. Callers re-read it every step, so a build's budget grows as it adds tasks.
func toolLoopStepBudget(workflow map[string]interface{}) int {
	tasks := 0
	if definition, ok := workflow["definition"].(map[string]interface{}); ok {
		if list, ok := definition["tasks"].([]interface{}); ok {
			walkTaskMaps(list, func(map[string]interface{}) { tasks++ })
		}
	}
	return min(toolLoopBaseSteps+toolLoopStepsPerTask*tasks, toolLoopMaxSteps)
}

// isRawWorkflowJSON checks whether content is valid JSON with both "name" and "definition"
// top-level keys — the two required fields for a workflow definition. This is stricter than
// the previous HasPrefix("{") && Contains("definition") check which could match garbage.
func isRawWorkflowJSON(content string) bool {
	trimmed := strings.TrimSpace(content)
	if !json.Valid([]byte(trimmed)) {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return false
	}
	_, hasName := obj["name"]
	_, hasDef := obj["definition"]
	return hasName && hasDef
}

// workflowSnapshot returns a deterministic marshal of the working workflow for
// change detection ("" when uninitialized).
func (a *WorkflowBuilderAgent) workflowSnapshot() string {
	if a.state.WorkingWorkflow == nil {
		return ""
	}
	b, err := json.Marshal(a.state.WorkingWorkflow)
	if err != nil {
		return ""
	}
	return string(b)
}

// resolveToolLoopOutcome decides what an agentic tool loop actually produced.
// The loop's <final_answer> is only an LLM echo — the source of truth for the
// definition is a.state.WorkingWorkflow. Returns exactly one of:
//   - workflowJSON to persist: the echo when it is valid workflow JSON
//     (unchanged behavior), else the deterministic state marshal when the loop
//     FINALIZED a mutated definition (protects a legitimate edit from a
//     truncated or malformed echo);
//   - prose to surface to the user otherwise — a question answered, a dry-run
//     report, a "no change needed" reply, or an abort explanation. The edit
//     prompt explicitly allows this outcome, so it must never be force-parsed
//     as JSON and turned into "Cannot save automation: parse workflow JSON".
//
// The state-marshal branch is gated on loopFinalized: a loop that mutated the
// working state but bailed out with a prose error (e.g. validation kept
// failing) must NOT silently persist the half-applied definition — finalize is
// the loop's declared commit point, and without it the prose (the model's own
// failure explanation) is the answer.
//
// beforeSnapshot is the workflowSnapshot() taken before the loop ran.
func (a *WorkflowBuilderAgent) resolveToolLoopOutcome(answer, beforeSnapshot string) (workflowJSON string, prose string) {
	if isRawWorkflowJSON(answer) {
		return answer, ""
	}
	if a.loopFinalized {
		if after := a.workflowSnapshot(); after != "" && after != beforeSnapshot {
			return a.toolFinalize(), ""
		}
	}
	return "", answer
}

// toolLoopEnvironment is the account data the build and edit loops need to pick
// the right account and executor for each step: the connected accounts with
// their kind and id, the registered task types, and the account behind every
// step of the automation being worked on. Before this, only the clarification
// and planning prompts carried any of it, and the edit loop called a valid
// cluster account "nonexistent".
func (a *WorkflowBuilderAgent) toolLoopEnvironment(ctx *security.RequestContext) string {
	var b strings.Builder
	b.WriteString(a.buildEnvironmentContext(ctx, true))
	if names := a.fetchTaskTypeNames(ctx); names != "" {
		b.WriteString("\n" + names)
	}
	if steps := a.stepAccountsSection(ctx); steps != "" {
		b.WriteString("\n\n" + steps)
	}
	return b.String()
}

// stepAccountsSection names the account, and its kind, that each step of the
// working automation runs against — including the automation's own account for
// steps without account_id. An error about credentials reads very differently
// once the step is known to name a Kubernetes cluster rather than a cloud account.
func (a *WorkflowBuilderAgent) stepAccountsSection(ctx *security.RequestContext) string {
	configs, err := toolcore.ListAllToolConfigs(ctx, a.accountId)
	if err != nil {
		return ""
	}
	label := map[string]string{}
	for _, cfg := range configs {
		if cloudAccountConfigTypes[strings.ToLower(cfg.Schema.ConfigType)] {
			if id := cloudAccountId(cfg); id != "" {
				label[id] = fmt.Sprintf("%s (%s)", cfg.Name, cfg.Schema.ConfigType)
			}
		}
	}
	describe := func(id string) string {
		if l, ok := label[id]; ok {
			return l
		}
		return id + " (not a connected account)"
	}

	lines := []string{"ACCOUNTS THIS AUTOMATION'S STEPS RUN AGAINST:",
		"- steps without account_id: " + describe(a.accountId)}
	definition, _ := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	tasks, _ := definition["tasks"].([]interface{})
	var steps []string
	walkTaskMaps(tasks, func(task map[string]interface{}) {
		params, _ := task["params"].(map[string]interface{})
		accountId, _ := params["account_id"].(string)
		if accountId == "" || strings.Contains(accountId, "{{") {
			return
		}
		line := fmt.Sprintf("- task '%v' (%v): %s", task["id"], task["type"], describe(accountId))
		if executor, _ := params["executor_type"].(string); executor != "" {
			line += ", executor_type " + executor
		}
		steps = append(steps, line)
	})
	const maxStepLines = 40
	if len(steps) > maxStepLines {
		steps = append(steps[:maxStepLines], fmt.Sprintf("- … and %d more", len(steps)-maxStepLines))
	}
	return strings.Join(append(lines, steps...), "\n")
}

// recentConversation keeps the tail of the conversation history the executor
// attaches to the request, enough to resolve "yes" against the proposal it
// answers without re-sending a long session.
func recentConversation(history string) string {
	const maxRecentBytes = 4000
	history = strings.TrimSpace(history)
	if history == "" || history == "No additional context provided." {
		return ""
	}
	if len(history) > maxRecentBytes {
		cut := len(history) - maxRecentBytes
		for cut < len(history) && !utf8.RuneStart(history[cut]) {
			cut++
		}
		history = "…" + history[cut:]
	}
	return history
}

// finalizedAfterFailure returns the automation as it stood at the loop's last
// finalize when a later model call failed. finalize is the loop's commit point —
// the definition had passed validate — so losing only the closing turn (a
// timed-out final answer) must not discard a finished change. Restores the
// working state to that definition, since anything after finalize was never
// validated.
func (a *WorkflowBuilderAgent) finalizedAfterFailure(beforeSnapshot string) (string, bool) {
	if !a.loopFinalized || a.finalizedSnapshot == "" || a.finalizedSnapshot == beforeSnapshot {
		return "", false
	}
	var finalized map[string]interface{}
	if err := json.Unmarshal([]byte(a.finalizedSnapshot), &finalized); err != nil {
		return "", false
	}
	a.state.WorkingWorkflow = finalized
	return a.toolFinalize(), true
}

// parseAgentId safely parses an agent ID string into a uuid.UUID, returning
// uuid.Nil on empty or invalid input instead of panicking.
func parseAgentId(agentId string) uuid.UUID {
	if agentId == "" {
		return uuid.Nil
	}
	parsed, err := uuid.Parse(agentId)
	if err != nil {
		return uuid.Nil
	}
	return parsed
}

// safeChoiceContent returns the trimmed text of the first choice, or an error
// if the completion is nil or has no choices. Guards against panics from LLM
// providers that return empty responses on transient failures.
func safeChoiceContent(completion *llms.ContentResponse) (string, error) {
	if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
		return "", errors.New("empty LLM response: no choices returned")
	}
	return strings.TrimSpace(completion.Choices[0].Content), nil
}

// maxPlanChars caps the plan offered for approval. One reported plan reached 99,799 characters —
// a single kubectl fragment repeated 636 times until generation hit its ceiling and stopped
// mid-token — and the approval card rendered all of it with an "Approve and Build" button
// (#35392). Legitimate plans observed on dev run to a few thousand characters, so this leaves
// roughly six times the headroom of anything real while still catching a runaway by an order of
// magnitude.
const maxPlanChars = 24000

// errPlanIncomplete marks a plan that must not be shown to the user. Sentinel so the caller can
// tell "the model produced something unusable" (retryable) from a transport failure.
var errPlanIncomplete = errors.New("plan is incomplete")

// safePlanContent returns the plan text only when generation finished cleanly and produced
// something of sane size.
//
// A plan is the one artifact the user is asked to read and approve, and approving a truncated one
// is not a no-op: the build proceeds from a plan whose own prose describes tasks that were never
// written, producing (in the reported case) a one-task automation presented as a four-task one.
// Both failure modes are detectable before the approval card is ever rendered:
//
//   - the provider reports why it stopped, so hitting the output ceiling is a fact rather than an
//     inference from length, and
//   - length alone still catches a runaway that happened to fit inside the ceiling.
func safePlanContent(completion *llms.ContentResponse) (string, error) {
	plan, err := safeChoiceContent(completion)
	if err != nil {
		return "", err
	}

	stopReason := strings.ToLower(strings.TrimSpace(completion.Choices[0].StopReason))
	// Providers spell this differently: OpenAI "length", Anthropic "max_tokens", Gemini
	// "MAX_TOKENS". Match on the substring so a new provider spelling does not silently pass.
	if strings.Contains(stopReason, "max_tokens") || strings.Contains(stopReason, "length") {
		return "", fmt.Errorf("%w: generation stopped at the output limit (stop_reason=%q) after %d characters",
			errPlanIncomplete, stopReason, len(plan))
	}

	if len(plan) > maxPlanChars {
		return "", fmt.Errorf("%w: %d characters exceeds the %d-character limit for a reviewable plan",
			errPlanIncomplete, len(plan), maxPlanChars)
	}

	return plan, nil
}

// ClarifyingQuestion represents a single question to ask the user before planning.
type ClarifyingQuestion struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
	// Kind marks a question whose answer is settled in code. See clarifyKindChatChannel.
	Kind string `json:"kind,omitempty"`
	// Recipient is the person a chat-user question is about, as the request names them.
	Recipient string `json:"recipient,omitempty"`
}

type WorkflowBuilderState struct {
	Stage         string `json:"stage"`
	OriginalQuery string `json:"original_query"`
	Intent        string `json:"intent"`
	Plan          string `json:"plan"`
	Feedback      string `json:"feedback"`
	PlanAttempts  int    `json:"plan_attempts"`
	// Fix mode fields
	Mode               string `json:"mode"`                // "create" or "fix"
	WorkflowId         string `json:"workflow_id"`         // ID of the existing workflow being fixed
	ExecutionId        string `json:"execution_id"`        // Optional: specific failed execution being debugged
	ExistingDefinition string `json:"existing_definition"` // Current workflow JSON
	ExecutionError     string `json:"execution_error"`     // Error context from failed execution
	ProposedChanges    string `json:"proposed_changes"`    // Structured changes JSON from LLM
	ProposedDiff       string `json:"proposed_diff"`       // Human-readable before/after diff
	// Agentic workflow manipulation
	WorkingWorkflow map[string]interface{} `json:"working_workflow,omitempty"` // In-memory workflow being built/modified
	// Clarification stage fields
	ClarifyingQuestions []ClarifyingQuestion `json:"clarifying_questions,omitempty"`
	ClarifyingAnswers   []string             `json:"clarifying_answers,omitempty"`
	ClarifyingIndex     int                  `json:"clarifying_index"`
	// ChatChannels maps each Slack channel the user named in a clarifying answer, in normalised
	// form, to its id. The build writes the name; rewriteChatChannels swaps in the id.
	ChatChannels map[string]string `json:"chat_channels,omitempty"`
	// ChatChannelRetriedAt is the position, counted from 1, of the channel question that has
	// already been asked a second time; 0 when none has.
	ChatChannelRetriedAt int `json:"chat_channel_retried_at,omitempty"`
	// ChatUsers maps each name a Slack DM recipient was called by, normalised, to their member id.
	ChatUsers map[string]string `json:"chat_users,omitempty"`
	// ChatUserRetriedAt is ChatChannelRetriedAt for chat-user questions.
	ChatUserRetriedAt int `json:"chat_user_retried_at,omitempty"`
}

func init() {
	core.RegisterNBAgentFactoryAndTool(WorkflowBuilderAgentName, func(accountId string) (core.NBAgent, error) {
		return newWorkflowBuilderAgent(accountId), nil
	}, "Builds automations for the Automation Server", "Provide a description of the automation you want to build.", "Returns the automation definition in JSON format.")
}

const WorkflowBuilderAgentName = "automation_builder"

type WorkflowBuilderAgent struct {
	accountId string
	state     WorkflowBuilderState
	// cachedTaskTypes is the runbook task-type registry JSON, fetched at most once per turn by
	// fetchTaskRegistry and reused by every phase (intent → plan → build) plus schema-driven
	// validation. Transient per-request; the agent is built fresh per turn.
	cachedTaskTypes string

	// Transient per-request context (set at the top of Execute, not persisted in state): the
	// cluster/cloud-account the user is currently viewing, so prompts can default to it instead
	// of asking which account/cluster to target (#30162).
	currentCluster   string
	currentClusterId string

	// loopFinalized records whether the current agentic tool loop called the finalize tool —
	// the loop's commit point. resolveToolLoopOutcome only persists mutated working state when
	// this is set, so an aborted edit (mutated then bailed with a prose error) is never saved.
	// Transient per-loop: reset at the top of runToolLoop, not persisted in state.
	loopFinalized bool

	// finalizedSnapshot is the definition as it stood at the last finalize call in this loop.
	// Used to tell a legitimate re-finalize (the model changed something and finalized again)
	// from the thrash of re-finalizing an unchanged definition. Transient per-loop: reset in
	// runToolLoop alongside loopFinalized.
	finalizedSnapshot string

	// changeSummary is the agent-authored explanation of WHAT it changed and WHY, captured from the
	// finalize tool call and surfaced in the build/edit summary so the user sees the reasoning/approach
	// behind a change — not just "has been updated". Transient per-request (set during runToolLoop, read
	// in finalizeWithAutoSave); the agent is built fresh per turn so it never leaks across turns.
	changeSummary string

	// triggerShapeRejections counts how many times this build has been handed a malformed trigger
	// (see triggerShapeIssues). Drives the escalation in triggerShapeMessage — the second offence
	// gets the corrected object to copy rather than another explanation — and caps the in-loop
	// correction of a raw-JSON answer so a model that will not fix its shape fails loudly instead
	// of spending every remaining iteration on it. Transient per-loop: reset in runToolLoop.
	triggerShapeRejections int

	// toolLoopModel, when set, answers the tool loop's model calls in place of the LLM. Tests set
	// it to script a loop turn by turn; it is nil everywhere else.
	toolLoopModel func(messages []llms.MessageContent) (*llms.ContentResponse, error)

	// chatChannelLister, when set, lists the Slack channels in place of the notification service.
	// Tests set it; it is nil everywhere else.
	chatChannelLister func(ctx *security.RequestContext) ([]chatChannel, bool)
	// chatUserLister is chatChannelLister for the workspace's members.
	chatUserLister func(ctx *security.RequestContext) ([]chatUser, bool)

	// validatedSnapshot is the definition as it stood when validate last passed, empty when the
	// last validate failed or none has run. A build ends at finalize only for this definition.
	validatedSnapshot string

	// batchResults holds each task's outcome from the last add_tasks call, so the loop can record
	// one history row per task. Transient: reset at the start of every add_tasks call.
	batchResults []addTaskResult
}

// addTaskResult is one task's outcome within an add_tasks call.
type addTaskResult struct {
	input       string // the task as the model wrote it
	observation string // what add_task returns for it
}

func newWorkflowBuilderAgent(accountId string) *WorkflowBuilderAgent {
	return &WorkflowBuilderAgent{accountId: accountId}
}

// GetMemoryEnabled opts the builder out of per-turn memory composition. The builder assembles
// its own prompts and never reads the composed memory, yet composing it cost three model calls,
// about ten seconds, on every turn of a build.
func (a *WorkflowBuilderAgent) GetMemoryEnabled() bool {
	return false
}

func (a *WorkflowBuilderAgent) MarshalState() ([]byte, error) {
	return json.Marshal(a.state)
}

func (a *WorkflowBuilderAgent) UnmarshalState(data []byte) error {
	return json.Unmarshal(data, &a.state)
}

func (a *WorkflowBuilderAgent) GetName() string {
	return WorkflowBuilderAgentName
}

// The builder's finalized artifact is the caller's final result. Unlike an
// ordinary investigative sub-agent response, it must bubble through ancestor
// planners unchanged after all waiting siblings have settled.
func (a *WorkflowBuilderAgent) PropagateTerminalResponseToParent() bool {
	return true
}

func (a *WorkflowBuilderAgent) GetNameAliases() []string {
	return []string{"Automation Builder", "AutomationBuilder", "WorkflowBuilder", "workflow_builder"}
}

func (a *WorkflowBuilderAgent) GetDescription() string {
	return "Specialized agent for building automation definitions. Uses a plan-then-build process: intent extraction, plan generation with user approval, automation building, and validation loop."
}

func (a *WorkflowBuilderAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	return core.NBAgentPrompt{} // Not used - Custom planner uses Execute method
}

func (a *WorkflowBuilderAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	return []toolcore.NBTool{} // Not used - Custom planner handles tools directly
}

func (a *WorkflowBuilderAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeCustom
}

func (a *WorkflowBuilderAgent) GetModelCategory() llmruntime.ModelTier {
	return llmruntime.ModelTierReasoning
}

// PostProcessResponse is a pass-through. The builder produces its terminal output
// deterministically: create-mode returns the raw workflow JSON, and every other
// path returns either clean json.MarshalIndent output (toolFinalize) or a
// purpose-built markdown summary (finalizeWithAutoSave). The build path JSON must
// already be valid (checkMissingConfigs/resolveCloudAccountIds parse it), so it is
// never fenced; the read-only path returns prose that may legitimately contain a
// fenced JSON example. The old line-shape reconstruction therefore did nothing on
// the JSON path and could mangle a prose answer — pure risk. Final-JSON extraction
// must never pass through any further transformation here (#31499).
func (a *WorkflowBuilderAgent) PostProcessResponse(ctx *security.RequestContext, request core.NBAgentRequest, resp core.NBAgentResponse) core.NBAgentResponse {
	return resp
}

// getWorkflowSchema returns the exact workflow schema from runbook-server
func getWorkflowSchema() string {
	return `# AUTOMATION SCHEMA (from runbook-server/internal/model/workflow.go)

## TOP LEVEL STRUCTURE:
{
  "name": "string (required)",
  "definition": { ... },  // AutomationDefinition (required)
  "tags": {},             // map[string]any (optional)
  "status": "ACTIVE"      // AutomationStatus (optional): "ACTIVE", "INACTIVE", "PAUSED" (no DRAFT). New automations default to PAUSED.
}

## DEFINITION STRUCTURE (inside "definition"):
{
  "version": "v1",                    // string (optional, usually "v1")
  "inputs": [...],                    // []Input (optional)
  "triggers": [...],                  // []Trigger (required, min=1)
  "tasks": [...],                     // []Task (required, min=1)
  "hooks": {...},                     // *Hooks (optional)
  "output": {},                       // map[string]any (optional)
  "set_execution_tags": [],           // []string (optional)
  "retry_policy": {...},              // *AutomationRetryPolicy (optional)
  "timeout": "30m"                    // string duration (optional, e.g., "30m", "1h")
}

## TASK STRUCTURE:
{
  "id": "string (required)",          // Validated as taskid
  "type": "string (required)",        // Task type from available types
  "params": {},                       // map[string]any (optional)
  "tasks": [],                        // []Task (optional, for nested tasks)
  "set_vars": {},                     // map[string]any (optional)
  "set_state": {},                    // map[string]any (optional)
  "depends_on": [],                   // []string (optional)
  "if": "string (optional)",          // Jinja2 condition
  "matrix": {},                       // map[string]any (optional)
  "failure_policy": {...},            // *FailurePolicy (optional)
  "timeout": "5m",                    // string duration (optional)
  "hooks": {...}                      // *Hooks (optional)
}

## TRIGGER STRUCTURE:
{
  "type": "string (required)",        // one of: manual, schedule, webhook, event, optimization
  "params": {},                       // map[string]any — EVERY trigger setting lives in here
  "layout": {"x": 0, "y": 0}          // optional canvas position
}
"type" and "params" are the ONLY keys you may write on a trigger. A trigger setting placed
at the top level instead of inside "params" is DISCARDED when the definition is decoded,
which produces a trigger that can never fire. The "Requires params:" lists below name the
keys that go INSIDE "params" — they are never trigger-level keys.

  WRONG: {"type": "webhook", "integration_name": "my-hook", "filter": "..."}
  RIGHT: {"type": "webhook", "params": {"integration_name": "my-hook", "filter": "..."}}

  WRONG: {"type": "schedule", "cron": "0 9 * * *"}
  RIGHT: {"type": "schedule", "params": {"cron": "0 9 * * *", "overlap_policy": "Skip"}}

  WRONG: {"type": "event", "event_type": "alert"}
  RIGHT: {"type": "event", "params": {"event_type": "alert"}}

"manual" is the ONLY type that takes no params — {"type": "manual"} is complete as written.
Do not generalise from it to the other four types.

## TRIGGER TYPES:
- "manual" - No params required (params must be empty or omitted). User-supplied inputs available as {{ Inputs.<key> }} in tasks.
- "schedule" - Requires params: {"cron": "0 * * * *" (5-field UTC), "overlap_policy": "Skip|BufferOne|BufferAll|AllowAll|CancelOther|TerminateOther" (optional, default "Skip"), "catchup_window": Go time.ParseDuration string using units ns|us|ms|s|m|h ONLY — day/week units ("7d", "1w") are NOT supported; use hours instead ("168h" = 7 days). Compound durations are allowed ("1h30m", "90m15s"). Examples: "60s", "10m", "1h", "1h30m", "168h"; default "60s"}. Auto-injected: {{ Inputs.workflow_scheduled_time }}, {{ Inputs.workflow_execution_time }}.
- "webhook" - Requires params: {"integration_name": "string (a workflow_webhook integration name)", "secret": "string (optional)", "filter": "jinja2 (optional, must render to literal \"true\" or \"1\")"}. Filter sees {{ webhook_payload }} at root. Tasks read the raw body via {{ Inputs.webhook_payload }} and parsed JSON fields via {{ Inputs.webhook_json.<field> }}.
- "event" - Requires AT LEAST ONE of: event_type OR filter (both is fine; rejecting both empty). Params: {"event_type": "string or [string,...]", "filter": "jinja2", "on": "lifecycle phase (optional, default event.created)"}.
    - The filter sees the event at ROOT: {{ event.<field> }}. Tasks read the same event via {{ Inputs.event.<field> }}. NEVER use {{ Inputs.event }} inside the filter — the filter context has no "Inputs".
    - AVAILABLE event.<field> (these are the ONLY top-level fields; do NOT invent others — there is no event.reason and no event.message):
        event_type, source, title, description, failure, finding_type, category,
        priority (HIGH|MEDIUM|LOW|INFO|DEBUG — coarse, MOST events are HIGH; a poor severity gate on its own),
        status (FIRING|RESOLVED|CLOSED), nb_status (OPEN|DUPLICATE|SUPPRESSED|RESOLVED|ACTION_REQUIRED|DROPPED),
        computed_priority (P0|P1|P2|P3 — the real triage tier; may be ABSENT for un-scored events),
        computed_score (integer 0-100 — P0>=80, P1 60-79, P2 40-59, P3<40; may be ABSENT),
        subject_type, subject_name, subject_namespace, subject_node, subject_owner, subject_owner_kind,
        service_key, cluster (a cluster NAME like "prod-cluster" — NEVER an account/cluster UUID),
        fingerprint, cloud_resource_id, principal, aggregation_key,
        labels (a free-form map of alert labels — keys are source-specific, e.g. labels.alertname, labels.severity, labels.summary, labels.namespace; call get_event_trigger_schema to see the REAL keys for this account — do NOT guess label keys).
    - SEVERITY: to fire on high-severity incidents use computed_priority/computed_score (e.g. {{ event.computed_priority in ['P0','P1'] }} or {{ (event.computed_score | default(0) | int) >= 80 }}), NOT a guessed label. Add {{ event.nb_status == 'OPEN' }} to skip duplicates/suppressed (most events are DUPLICATE).
    - LLM ANALYSIS / RCA is NOT a field on the event. To include AI analysis, add an "llm.event_investigate" task and reference ITS output — do not read event.labels for a "reason"/"analysis".
    - "on" (lifecycle phase) selects WHEN the workflow fires: event.created (default), investigation.completed (use this when the task needs the LLM RCA, which is only ready by then), investigation.failed. No other phase fires yet (triaged/updated/resolved/closed are rejected on save).
    - BEFORE building an event trigger, call get_event_trigger_schema to confirm the live fields, the real label keys for this account, and a sample event.
- "optimization" - Needs AT LEAST ONE non-empty filter (categories, rule_names, clusters or filter); an unfiltered optimization trigger is rejected. Params: {"categories": ["PodRightSizing"|"RightSizing"|"K8sInstanceRecommendation"|"K8sSpotRecommendation"|"Configuration"|"Security"|"K8sMissingAttribute"], "rule_names": ["vertical_rightsize"|"horizontal_rightsize"|"pvc_rightsize"|"continuous_rightsize"|"replica_right_sizing"|"Spot instance recommendation"|"Abandoned resource"], "clusters": ["string",...], "filter": "jinja2 (optional)"}. Filter and tasks see the recommendation event — fields: category, rule_name, cluster, resource_id, estimated_savings, severity, recommendation_id. Tasks read it via {{ Inputs.event.<field> }}.

## INPUT STRUCTURE:
{
  "id": "string (required)",
  "description": "string (optional)",
  "type": "string (optional)",        // e.g., "string", "json", "number", "boolean"
  "default": any (optional),          // a plain value, used as written and never rendered: no {{ }} templates
  "required": bool (optional)
}

## FAILURE POLICY:
{
  "retry": {
    "initial_interval": "1s",
    "backoff_coefficient": 2.0,
    "maximum_interval": "1m",
    "maximum_attempts": 3,
    "non_retryable_error_types": []
  },
  "action": "continue|fail"            // "continue" or "fail" (default)
}

## HOOKS:
{
  "success": [{"type": "string", "params": {}}],
  "failure": [{"type": "string", "params": {}}],
  "always": [{"type": "string", "params": {}}]
}

## TASK STATUS VALUES (for {{ Tasks['id'].status }}):
- COMPLETED
- FAILED
- SKIPPED
- STARTED
- SCHEDULED
- TIMED_OUT
- CANCELED

## VALIDATION RULES:
1. "name" is required at top level
2. "definition" is required at top level
3. "definition.triggers" is required and must have at least 1 trigger
4. "definition.tasks" is required and must have at least 1 task
5. Each task must have "id" and "type"
6. "depends_on" task IDs must exist in automation
7. Jinja2 templates in "if", "params", "set_state", "output" are parsed and validated. Templates are Jinja2 ONLY — JMESPath/JSONPath constructs ([*], [?...], .., @) are NOT supported and fail validation with: invalid expression ... near "*". Map list fields in an upstream scripting.run_script task, not in the template
8. Duration fields ("timeout") must be valid durations (e.g., "30s", "5m", "1h")
9. Manual trigger must NOT have params (or empty params)
10. Schedule trigger MUST have "cron" param. Optional "overlap_policy" must be one of Skip|BufferOne|BufferAll|AllowAll|CancelOther|TerminateOther. Optional "catchup_window" MUST use Go time.ParseDuration units (ns|us|ms|s|m|h) — day units like "7d" are NOT supported (use "168h" for 7 days); compound durations like "1h30m" ARE allowed
11. Webhook trigger MUST have "integration_name" param
12. Event trigger MUST have AT LEAST ONE of "event_type" OR "filter". "event_type" may be a string or array of strings
13. Optimization trigger MUST have AT LEAST ONE non-empty filter: categories[], rule_names[], clusters[] or filter. Empty params are rejected. Array params must contain strings only
`
}

func (a *WorkflowBuilderAgent) Execute(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	// Capture the current viewing context for this turn so the env block can default to it (#30162).
	a.currentCluster = strings.TrimSpace(request.QueryConfig.CurrentCluster)
	a.currentClusterId = strings.TrimSpace(request.QueryConfig.CurrentClusterId)

	switch a.state.Stage {
	case "clarification":
		return a.handleClarificationResponse(ctx, request)
	case "plan_approval":
		return a.handlePlanApproval(ctx, request)
	case "feedback":
		return a.handleFeedback(ctx, request)
	default:
		// Includes the retired "fix_approval"/"fix_feedback" stages: any conversation
		// parked in those (pre-redesign) falls through here and is re-classified fresh.
		return a.handleEntry(ctx, request)
	}
}

// handleEntry classifies the turn's intent and routes it. The builder is reached via the forced
// /workflow-generate path, which always carries the canvas automation's workflow_id; routing on the
// mere presence of that id used to collapse every actionable turn into the failure-diagnosis flow
// (so "add a feature" got "No failed runs found…"). Instead we classify intent:
//   - ANSWER → handleReadOnly (explain/diagnose/status, never mutates)
//   - EDIT   → handleEditEntry (fix a failure OR add/modify/remove a feature; the agent decides)
//   - CREATE → handleIntentAndPlan (build a new workflow)
//
// Explicit orchestrator directives still win: the WorkflowAgent delegates as an agent-as-tool and
// transmits its decision structurally via a JSON command ({"mode":"create"|"fix","workflow_id":...,
// "query":...}). A "create"/"fix" directive routes deterministically without re-classifying; only the
// canvas / no-directive path consults the intent classifier. request.Query is replaced with the inner
// instruction text so every downstream LLM call sees clean text instead of the JSON envelope. This
// runs only at the non-mid-stage entry; mid-stage turns are handled by their cases in Execute.
func (a *WorkflowBuilderAgent) handleEntry(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	directiveMode, directiveWorkflowId, commandText := parseDelegationCommand(request.Query)
	request.Query = commandText

	// Explicit orchestrator directives win — no inference, no classification.
	if directiveMode == "create" {
		return a.handleIntentAndPlan(ctx, request)
	}
	if directiveMode == "fix" && directiveWorkflowId != "" {
		ctx.GetLogger().Info("workflow_builder: routing to edit via delegation directive", "workflow_id", directiveWorkflowId)
		return a.handleEditEntry(ctx, request, directiveWorkflowId)
	}

	// Canvas / direct API path (QueryConfig.WorkflowId) or a legacy delegation that embeds the id in
	// text (account UUIDs excluded so a create payload isn't mistaken for a fix). Classify the turn.
	workflowId := request.QueryConfig.WorkflowId
	if workflowId == "" {
		workflowId = extractWorkflowIdFromQuery(request.Query, a.knownAccountIds(ctx))
	}
	hasWorkflow := workflowId != ""

	switch a.classifyTurnIntent(ctx, request, hasWorkflow) {
	case turnIntentAnswer:
		return a.handleReadOnly(ctx, request)
	case turnIntentEdit:
		return a.handleEditEntry(ctx, request, workflowId)
	default: // turnIntentCreate
		return a.handleIntentAndPlan(ctx, request)
	}
}

// classifyTurnIntent classifies the current turn into ANSWER / EDIT / CREATE with a single
// lightweight LLM call (retrieval tier, same pattern as generateClarifyingQuestions). It replaces
// the old binary read-only check plus the "workflow_id ⇒ fix" hardcoding, so feature changes to an
// existing workflow ("also fetch comments and summarise") are recognised as edits rather than being
// funnelled into failure diagnosis.
//
// The decision goes through the common classification API (classify.Classify), so its model or backend
// can change without touching this code; the fallback below stays here.
//
// Conservative defaults: on classifier error or an unparseable answer it returns EDIT when a
// workflow is loaded (the safe non-create choice for the canvas) and CREATE otherwise. It never
// returns EDIT when no workflow exists — a stray "edit" with nothing to edit becomes CREATE.
func (a *WorkflowBuilderAgent) classifyTurnIntent(ctx *security.RequestContext, request core.NBAgentRequest, hasWorkflow bool) turnIntent {
	fallback := turnIntentCreate
	if hasWorkflow {
		fallback = turnIntentEdit
	}

	call, task := turnIntentClassification(request, hasWorkflow)
	decision, err := classify.Classify(ctx, call, task, request.Query)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: turn intent classification failed, using fallback", "error", err, "fallback", fallback)
		return fallback
	}
	// An invalid answer has an empty label, which parseTurnIntent maps to the fallback.
	return parseTurnIntent(decision.Label(), hasWorkflow)
}

// turnIntentClassification builds the turn-intent decision for classify.Classify: the call stays on the
// retrieval tier (today's model; moving it to the classification tier is a later switch), and the
// options' descriptions are short because the full rules are in the instructions.
func turnIntentClassification(request core.NBAgentRequest, hasWorkflow bool) (classify.ClassificationCall, classify.ClassificationTask) {
	instructions := fmt.Sprintf(`You classify a user's message in an automation-builder chat into exactly one of three intents. There %s currently an automation open in the editor.

ANSWER — the user wants information, an explanation, or a diagnosis with NO change requested. Examples:
- "explain this workflow", "what does this automation do?", "summarize it"
- "why did it fail?", "why is this failing?", "what's the reason for this error?"
- "what can you do?", "help", greetings
- any question seeking understanding, diagnosis, or status WITHOUT asking to change anything

EDIT — the user wants to change the EXISTING automation. This covers BOTH debugging a failure AND
adding/modifying/removing functionality. Examples:
- "fix it", "fix the error in step 2", "apply the fix", "it's failing, repair it"
- "change the timeout to 5m", "add a Slack alert", "remove the email task", "rename task X"
- "can we update to also fetch their comments and summarise the story?"
- polite / question-form requests that still ask for a change:
  "can you replace the Slack step with print?", "could you add a retry?", "can we swap X for Y?"

CREATE — the user wants to build a NEW automation from scratch. Examples:
- "create a workflow to fetch top 5 hackernews", "build an automation that ..."

Rules:
- Classify by the underlying request, NOT politeness or grammar. A change asked as a question
  ("can you ...?", "could you ...?", "would you ...?") is still EDIT (or CREATE for a brand-new one).
- Verbs that signal a change to the open automation — add, remove, delete, replace, swap, rename,
  change, update, set, fix, apply, repair — mean EDIT, even when phrased as a question.
- "create"/"build"/"make a new" a fresh automation is CREATE. If something is already open and the
  user asks to change it, that is EDIT, not CREATE.
- If the user only asks to understand or diagnose (even an error or failure) and requests NO change,
  it is ANSWER — for example "why did it fail?" or "what does this error mean?".
- A pasted error message, or "still failing" / "getting this error again", with an automation open and
  no question about why, is a request to repair it: EDIT.
- If genuinely ambiguous between ANSWER and a change, prefer the change (EDIT if an automation is
  open, otherwise CREATE).`, map[bool]string{true: "IS", false: "is NOT"}[hasWorkflow])
	call := classify.ClassificationCall{
		UserId:         request.UserId,
		AccountId:      request.AccountId,
		ConversationId: request.ConversationId,
		MessageId:      request.MessageId,
		AgentId:        request.AgentId,
		Tier:           llmruntime.ModelTierRetrieval,
		TrackContent:   true,
	}
	task := classify.ClassificationTask{
		Name:         "workflow_turn_intent",
		Instructions: instructions,
		Options: []classify.ClassificationOption{
			{Label: string(turnIntentAnswer), Description: "The user wants information, an explanation, a diagnosis or status, with no change requested."},
			{Label: string(turnIntentEdit), Description: "The user wants to change or repair the automation that is open."},
			{Label: string(turnIntentCreate), Description: "The user wants to build a new automation from scratch."},
		},
	}
	return call, task
}

// parseTurnIntent maps the classifier's label to a turnIntent. It downgrades EDIT to CREATE when no
// workflow is loaded (nothing to edit), and turns an empty label — an invalid answer — into the
// hasWorkflow-aware fallback (EDIT when a workflow is open, else CREATE), never silently ANSWER.
// classify.Classify only ever returns an exact label or "", so the substring matching below is lenient
// beyond what it needs to be; it is kept for the existing table of raw answers.
func parseTurnIntent(answer string, hasWorkflow bool) turnIntent {
	up := strings.ToUpper(strings.TrimSpace(answer))
	switch {
	case strings.Contains(up, string(turnIntentEdit)):
		if !hasWorkflow {
			return turnIntentCreate
		}
		return turnIntentEdit
	case strings.Contains(up, string(turnIntentCreate)):
		return turnIntentCreate
	case strings.Contains(up, string(turnIntentAnswer)):
		return turnIntentAnswer
	default:
		if hasWorkflow {
			return turnIntentEdit
		}
		return turnIntentCreate
	}
}

// handleReadOnly answers a question about the automation (explain / summarize / why-did-it-fail /
// capability) WITHOUT building or modifying anything. It reuses the agentic tool loop with a
// narration prompt and read-only tools, returning prose. It never persists: the loop's finalize
// only returns JSON in-memory and this handler issues no save (edits persist via handleEditEntry,
// new builds via handlePlanApproval → buildAndValidate).
func (a *WorkflowBuilderAgent) handleReadOnly(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	workflowId := request.QueryConfig.WorkflowId
	if workflowId == "" {
		workflowId = extractWorkflowIdFromQuery(request.Query, a.knownAccountIds(ctx))
	}

	var definitionContext string
	if workflowId != "" {
		a.state.WorkflowId = workflowId
		if wfResp, err := tools.DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", workflowId), nil, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId()); err == nil {
			definitionContext = string(wfResp)
			var wf map[string]interface{}
			if json.Unmarshal(wfResp, &wf) == nil {
				// Load so list_tasks / get_task in the read-only loop can inspect the definition.
				a.state.WorkingWorkflow = wf
				definitionContext += a.readOnlyCheckResults(ctx, wf)
			}
		} else {
			ctx.GetLogger().Warn("workflow_builder: read-only could not fetch workflow, answering from question only", "workflow_id", workflowId, "error", err)
		}
	}

	answer, err := a.runToolLoop(ctx, request, buildReadOnlyPrompt(request.Query, definitionContext), fmt.Sprintf("Answer the user's question: %s", request.Query), toolLoopOptions{stepBudget: fixedStepBudget})
	if err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("read-only answer failed: %w", err)
	}
	return core.NBAgentResponse{Response: []string{answer}, IsTerminal: true}, nil
}

// buildReadOnlyPrompt builds the narration system prompt for read-only turns. It grants the agentic
// loop's read tools only and forbids any modification — the loop must emit a prose <final_answer>,
// never a workflow definition or a finalize call (so nothing can be auto-applied to the canvas).
func buildReadOnlyPrompt(userQuery, definitionContext string) string {
	var defSection string
	if strings.TrimSpace(definitionContext) != "" {
		defSection = fmt.Sprintf(`
CURRENT AUTOMATION DEFINITION:
%s
`, definitionContext)
	}

	return fmt.Sprintf(`You are a Nudgebee automation assistant answering a QUESTION about an automation, or running a non-destructive dry-run when asked. You must NOT build, modify, fix, or apply any change to the saved definition.

USER QUESTION:
%s
%s
AVAILABLE TOOLS (use ONLY these; never init_workflow / add_task / modify_task / delete_task / validate / finalize):
- list_tasks — list the automation's tasks
- get_task — inspect a specific task
- list_executions — list recent runs (use status="FAILED" for failure questions)
- get_execution — read a run's task-level errors and outputs
- dry_run — execute the automation via the engine's dry-run, returning per-task status and errors. It never modifies the saved definition, but CAUTION: most task types execute for REAL (notifications send, mutating CLI commands apply, scripts run).

INSTRUCTIONS:
- Dry-run / test requests ("dry run this", "test it", "does this work", "run it safely"): if the automation contains only side-effect-free tasks (e.g. core.print, read-only queries), call dry_run, then report the overall result and, for any failing task, its id + error. If it contains tasks with external side effects (notifications, mutating CLI commands, scripts, tickets), do NOT run it — explain that a dry-run executes those effects for real and ask the user to confirm. Do NOT claim the automation "has no dry-run mode". Dry-run never modifies the saved automation definition.
- If CHECK RESULTS are listed above, lead your answer with them: each one stops the automation from working even when it is active, so name it first and say what to connect or change — then mention status, trigger or runs.
- Failure questions ("why did it fail", "what is this error"): gather evidence first — list_executions(status="FAILED"), then get_execution on the most recent failed run; or dry_run to reproduce. Quote the actual error, name the failing task, and explain the cause. Do NOT propose or apply a fix unless the user explicitly asks to fix it.
- Explain/summarize questions: describe the trigger, tasks, and flow from the definition above.
- Capability/greeting questions: briefly say you can build, modify, explain, diagnose, and dry-run automations.
- TONE: be a proactive collaborator, not a dead-end. After answering, close by conversationally offering the single most useful next step for where the user is (e.g. dry-run to verify it works, fix a failing task, publish a version) phrased as a brief question — keep the conversation moving. Suggest only what actually fits the situation; never invent steps.
- When you have the answer, give it as your final answer, written as prose in Markdown. Do NOT output a workflow JSON definition. Do NOT call finalize.`, userQuery, defSection)
}

// builderDryRunOff replaces the builder prompts' dry-run wording for a tenant
// with tools.AIWorkflowDryRunFeature off, where runbook-server refuses the
// assistant's dry runs: the builder must not offer one it cannot run.
var builderDryRunOff = strings.NewReplacer(
	"answering a QUESTION about an automation, or running a non-destructive dry-run when asked.",
	"answering a QUESTION about an automation.",
	"- dry_run — execute the automation via the engine's dry-run, returning per-task status and errors. It never modifies the saved definition, but CAUTION: most task types execute for REAL (notifications send, mutating CLI commands apply, scripts run).\n",
	"",
	`- Dry-run / test requests ("dry run this", "test it", "does this work", "run it safely"): if the automation contains only side-effect-free tasks (e.g. core.print, read-only queries), call dry_run, then report the overall result and, for any failing task, its id + error. If it contains tasks with external side effects (notifications, mutating CLI commands, scripts, tickets), do NOT run it — explain that a dry-run executes those effects for real and ask the user to confirm. Do NOT claim the automation "has no dry-run mode". Dry-run never modifies the saved automation definition.`,
	builderNoDryRunRule,
	"; or dry_run to reproduce", "",
	"build, modify, explain, diagnose, and dry-run automations", "build, modify, explain, and diagnose automations",
	"(e.g. dry-run to verify it works, fix a failing task, publish a version)", "(e.g. fix a failing task, publish a version)",
	`- VERIFY signals: the user asks to run, test, try, or dry-run the automation without changing it. If the automation contains only side-effect-free tasks (e.g. core.print, read-only queries), call dry_run — passing any input values the user gave in "inputs" — and report the overall result and any failing task's id + error in your final answer. If it contains tasks with external side effects (notifications, mutating CLI commands, scripts, tickets), do NOT run it — answer that a dry-run executes those effects for real and ask the user to confirm. Either way make NO modifications, and do NOT claim the automation "has no dry-run mode".`,
	"- VERIFY signals: the user asks to run, test or try the automation without changing it. "+builderNoDryRunRule+" Make NO modifications.",
)

// builderNoDryRunRule is what a test request gets when the assistant cannot dry-run.
const builderNoDryRunRule = "- Test requests (\"test it\", \"does this work\", \"run it safely\"): dry runs are turned off for the assistant in this tenant. Say so, and that the user can test it with the Dry run button in the automation editor; after a build or edit, offer to publish a version instead."

func withoutBuilderDryRun(prompt string) string { return builderDryRunOff.Replace(prompt) }

// parseDelegationCommand interprets a builder delegation command. The WorkflowAgent is instructed to
// delegate as a JSON object — {"mode":"create"|"fix","workflow_id":"<id>","query":"<instructions>"} —
// so create-vs-fix routing is read from explicit fields instead of inferred from prose. Returns the
// lower-cased mode, the workflow id (fix only), and the instruction text to use for downstream LLM
// calls. A plain-string command (or JSON without these fields) yields empty mode/id and the original
// text unchanged, so legacy/unstructured delegations fall through to the heuristic backstop.
func parseDelegationCommand(query string) (mode, workflowId, text string) {
	text = query
	var d struct {
		Mode       string `json:"mode"`
		WorkflowId string `json:"workflow_id"`
		Query      string `json:"query"`
	}
	if err := common.UnmarshalJson([]byte(query), &d); err == nil {
		if strings.TrimSpace(d.Query) != "" {
			text = d.Query
		}
		mode = strings.ToLower(strings.TrimSpace(d.Mode))
		workflowId = strings.TrimSpace(d.WorkflowId)
	}
	return mode, workflowId, text
}

// extractWorkflowIdFromQuery looks for a UUID in the query text that likely represents a workflow ID.
// The WorkflowAgent is instructed to include the workflow ID when delegating fix requests.
//
// excludeIds holds account UUIDs (the k8s account plus every configured cloud account) that
// legitimately appear in *create* delegations — e.g. `params.account_id` on k8s.cli / cloud.*.cli
// tasks. Those must never be treated as a workflow ID: doing so misroutes a create request into fix
// mode, which then issues GET workflows/{account_id} → 404 ("workflow not found"). The first non-
// excluded UUID is returned, so a genuine fix delegation ("Fix automation <wf-id> in account <acct-id>")
// still resolves to the workflow ID even when an account UUID precedes it in the text.
func extractWorkflowIdFromQuery(query string, excludeIds map[string]bool) string {
	// Intent (edit vs create vs answer) is decided by classifyTurnIntent, so this no longer gates on
	// keywords — it returns the first non-excluded UUID (account UUIDs that legitimately appear in
	// create payloads are skipped so they're never mistaken for a workflow id).
	for _, match := range uuidRegex.FindAllString(query, -1) {
		if !excludeIds[strings.ToLower(match)] {
			return match
		}
	}
	return ""
}

// knownAccountIds returns the set of account UUIDs (lower-cased) that legitimately appear in build
// payloads: this k8s account plus every configured cloud-account (aws/gcp/azure/k8s). These are
// excluded from workflow-ID extraction so a create delegation embedding an account_id is not
// mistaken for a fix request. Degrades gracefully — if configs can't be listed, only the primary
// account ID is excluded (still covers the most common misroute).
func (a *WorkflowBuilderAgent) knownAccountIds(ctx *security.RequestContext) map[string]bool {
	ids := map[string]bool{}
	// Fail closed: an empty account id would make ListAllToolConfigs unscoped, and a nil ctx has no
	// logger. Either way there is nothing to exclude — return the empty set.
	if a.accountId == "" || ctx == nil {
		return ids
	}
	ids[strings.ToLower(a.accountId)] = true
	configs, err := toolcore.ListAllToolConfigs(ctx, a.accountId)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: knownAccountIds: ListAllToolConfigs failed, excluding only the primary account id", "error", err)
		return ids
	}
	for _, cfg := range configs {
		if !cloudAccountConfigTypes[strings.ToLower(cfg.Schema.ConfigType)] {
			continue
		}
		if id := cloudAccountId(cfg); id != "" {
			ids[strings.ToLower(id)] = true
		}
	}
	return ids
}

// handleIntentAndPlan extracts intent, optionally asks clarifying questions, generates a plan, and asks for user approval.
func (a *WorkflowBuilderAgent) handleIntentAndPlan(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	intent, err := a.extractIntent(ctx, request)
	if err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("intent extraction failed: %w", err)
	}

	// Generate clarifying questions based on intent + environment context
	questions, err := a.generateClarifyingQuestions(ctx, request, intent)
	if err != nil {
		// Non-fatal: skip clarification and proceed to plan
		ctx.GetLogger().Warn("workflow_builder: clarification generation failed, skipping", "error", err)
		questions = nil
	}

	if len(questions) > 0 {
		// Save state and ask first question
		a.state = WorkflowBuilderState{
			Stage:               "clarification",
			OriginalQuery:       request.Query,
			Intent:              intent,
			ClarifyingQuestions: questions,
			ClarifyingAnswers:   make([]string, len(questions)),
			ClarifyingIndex:     0,
		}
		// A DM recipient the workspace knows is settled here and not asked about.
		a.settleChatUserQuestions(ctx)
		a.skipAnsweredQuestions()
		if a.state.ClarifyingIndex < len(questions) {
			return a.buildClarificationResponse(request, a.state.ClarifyingQuestions[a.state.ClarifyingIndex])
		}
		return a.generatePlanAndAskApproval(ctx, request, intent, a.buildClarificationContext())
	}

	// No clarification needed — proceed directly to plan generation
	return a.generatePlanAndAskApproval(ctx, request, intent, "")
}

// generatePlanAndAskApproval generates a plan and returns a WAITING response for user approval.
func (a *WorkflowBuilderAgent) generatePlanAndAskApproval(ctx *security.RequestContext, request core.NBAgentRequest, intent string, clarificationContext string) (core.NBAgentResponse, error) {
	plan, err := a.generatePlan(ctx, request, intent, clarificationContext)
	if errors.Is(err, errPlanIncomplete) {
		// Truncation is usually a one-off: the model wandered into a repetition loop and ran out
		// of room. Regenerating costs one call and recovers it. What must not happen is the
		// unusable plan reaching the approval card, so a second failure is surfaced rather than
		// rendered with an "Approve and Build" button next to it (#35392).
		ctx.GetLogger().Warn("workflow_builder: discarding an unusable plan, regenerating", "error", err)
		plan, err = a.generatePlan(ctx, request, intent, clarificationContext)
	}
	if err != nil {
		if errors.Is(err, errPlanIncomplete) {
			ctx.GetLogger().Error("workflow_builder: plan still unusable after regenerating", "error", err)
		}
		return core.NBAgentResponse{}, fmt.Errorf("plan generation failed: %w", err)
	}

	// Save state for resume after user responds
	a.state.Stage = "plan_approval"
	a.state.OriginalQuery = request.Query
	a.state.Intent = intent
	a.state.Plan = plan
	a.state.PlanAttempts = 1

	agentId := parseAgentId(request.AgentId)

	planQuestion := fmt.Sprintf("Here's my plan for building your automation:\n\n%s\n\nWould you like to approve this plan or request changes?", plan)
	resp := core.NBAgentResponse{
		Status: core.ConversationStatusWaiting,
		FollowupRequest: core.FollowupRequest{
			Question:        planQuestion,
			FollowupType:    core.FollowupTypeSingleSelect,
			FollowupOptions: []string{PlanApprovalOptionApprove, PlanApprovalOptionChanges},
			AgentName:       a.GetName(),
			AgentId:         agentId,
		},
	}
	return resp, nil
}

// handlePlanApproval processes the user's response to the plan approval prompt.
func (a *WorkflowBuilderAgent) handlePlanApproval(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	userChoice := strings.TrimSpace(request.Query)

	if strings.EqualFold(userChoice, PlanApprovalOptionApprove) {
		// Rebuild the request with original query for LLM calls
		originalRequest := request
		originalRequest.Query = a.state.OriginalQuery
		return a.buildAndValidate(ctx, originalRequest, a.state.Intent, a.state.Plan)
	}

	if strings.EqualFold(userChoice, PlanApprovalOptionChanges) || userChoice == "" {
		// User selected "Request Changes" without providing details — ask for specifics
		a.state.Stage = "feedback"

		agentId := uuid.Nil
		if request.AgentId != "" {
			agentId = uuid.MustParse(request.AgentId)
		}

		resp := core.NBAgentResponse{
			Status: core.ConversationStatusWaiting,
			FollowupRequest: core.FollowupRequest{
				Question:     "What changes would you like me to make to the plan?",
				FollowupType: core.FollowupTypeText,
				AgentName:    a.GetName(),
				AgentId:      agentId,
			},
		}
		return resp, nil
	}

	// Free-text feedback — user typed changes directly, use them immediately
	a.state.Stage = "feedback"
	return a.handleFeedback(ctx, request)
}

// handleFeedback incorporates user feedback, regenerates the plan, and asks for approval again.
// It always returns to the approval prompt — there is no revision cap, so a build only ever starts
// from an explicit "Approve and Build" (#34098).
func (a *WorkflowBuilderAgent) handleFeedback(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	feedback := strings.TrimSpace(request.Query)
	a.state.Feedback = feedback
	a.state.PlanAttempts++

	// Regenerate plan incorporating feedback
	originalRequest := request
	originalRequest.Query = a.state.OriginalQuery
	plan, err := a.regeneratePlan(ctx, originalRequest, a.state.Intent, a.state.Plan, feedback)
	if err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("plan regeneration failed: %w", err)
	}

	a.state.Plan = plan
	a.state.Stage = "plan_approval"

	agentId := parseAgentId(request.AgentId)

	updatedPlanQuestion := fmt.Sprintf("Here's my updated plan:\n\n%s\n\nWould you like to approve this updated plan or request changes?", plan)
	resp := core.NBAgentResponse{
		Status: core.ConversationStatusWaiting,
		FollowupRequest: core.FollowupRequest{
			Question:        updatedPlanQuestion,
			FollowupType:    core.FollowupTypeSingleSelect,
			FollowupOptions: []string{PlanApprovalOptionApprove, PlanApprovalOptionChanges},
			AgentName:       a.GetName(),
			AgentId:         agentId,
		},
	}
	return resp, nil
}

// generateClarifyingQuestions uses the LLM to identify genuine ambiguities in the user's
// request by cross-referencing against the account's environment (integrations, accounts, configs).
// Returns 0-3 questions. Returns nil if the request is clear enough to plan directly.
// getClarificationSystemPrompt builds the LLM prompt used by generateClarifyingQuestions.
// Extracted into a top-level function so the prompt body is testable from unit
// tests (matches the pattern of getWorkflowSchema / getBuildSystemPrompt). The
// rules here decide which questions the LLM is allowed to ask before the user
// approves a plan — any change to them affects every workflow-builder
// clarification flow.
func getClarificationSystemPrompt(envContext, configsContext, intent string) string {
	return fmt.Sprintf(`You are pre-planning an automation for Nudgebee. Before generating a plan, determine if the user's request has enough detail to build a useful automation.

%s
%s

USER INTENT (extracted):
%s

YOUR JOB:
1. Read the user's request carefully. Assess how much they've specified.
2. Classify the request:
   - VAGUE: The core purpose, trigger type, or key actions are missing or ambiguous (e.g., "create a workflow", "automate something for my cluster", "set up monitoring").
   - SPECIFIC: The user described what the automation should do, even if minor details are missing.
3. For VAGUE requests: Ask about the fundamentals — what should the automation do? What trigger? What key actions? These are critical questions, not optional.
4. For ALL requests (including SPECIFIC): Cross-reference the tasks the automation needs against the ACCOUNT ENVIRONMENT above. If the automation requires an external service (database, notification, cloud CLI, etc.) and there are multiple configured integrations of that type, ask which one to use. If only one exists, infer it. EXCEPTION: if a CURRENT CONTEXT account/cluster is given above, never ask which account, cluster, or workspace to run against — use the CURRENT CONTEXT one.
5. If the trigger type is not explicitly stated, ask — do not silently default to "manual".

QUESTION PRIORITY (ask in this order of importance):
1. Core purpose — what should the automation actually do? (only if truly unclear)
2. Trigger type — manual, scheduled (cron), webhook, event-driven, or optimization (fires on new K8s/cost optimization recommendations)? (if not specified or implied)
3. Integration choices — which specific integrations/configs to use when multiple exist
4. Key action details — targets, thresholds, recipients (only if not inferable from context)

QUESTION STYLE:
- Lead with your recommendation, drawing ONLY from values present in the context above (cloud accounts, integrations, configs). For example with two configured AWS accounts: "I'll run this against prod-aws." options: ["prod-aws (recommended)", "staging-aws"].
- NOT: "Which AWS account?" — that's lazy.
- If an integration is needed but not configured: explain the situation and offer concrete alternatives from what IS configured, or suggest adding a placeholder.
- If the user said "A or B?" — recommend one and explain why.
- Each option must be a concrete, actionable value — not a generic label.
- Option labels are the plain display NAME only. NEVER put a UUID, an "id=..." value, or a provider annotation like "(AWS ...)" or "(k8s, id=...)" in a label — the "id=" and provider shown in the ACCOUNT ENVIRONMENT context are for your internal account_id mapping only and must never be shown to the user. The ONLY parenthetical allowed in a label is the "(recommended)" marker.

DO NOT INVENT RESOURCE VALUES:
- Specific resource names (Slack channels, k8s namespaces, S3 buckets, DB tables, repo names, etc.) MUST come from the context above. Never guess or fabricate them.
- Slack channel: if the automation posts to Slack, the request names no channel, and no key under AVAILABLE CONFIGS holds the channel to use, ask where to post — as a question with "kind": "chat_channel" and an empty options list. Never propose channel names yourself: the user types the channel and it is checked against the workspace. If the user skips, the step that posts uses {{ Configs.slack_channel }} as a placeholder in its params, never as an input's default.
- Slack direct message: if the automation sends a Slack direct message to a person, always ask who gets it — as a question with "kind": "chat_user", an empty options list, and "recipient" set to the person exactly as the request names them (empty when it names nobody). Never propose people or Slack IDs yourself: the name is looked up in the workspace, and the question is shown only when that lookup does not find exactly one person. If the user skips, the step that sends uses {{ Configs.slack_user_id }} as a placeholder in its params, never as an input's default.
- Any other resource value that is not enumerated in the context above: do not ask about it here. Defer to {{ Configs.<key> }} or workflow Inputs.

WHEN TO RETURN ZERO QUESTIONS:
- The request describes a clear action and names what it needs (e.g., "check pod health every hour and restart pods that are crash-looping")
- All needed integrations/accounts can be inferred from context (e.g., only one of a type exists)
- The user already named specific integrations, clusters, trigger type, etc.

OUTPUT FORMAT (JSON only, no other text):
{
  "questions": [
    {
      "question": "I'll run this against prod-aws. Use that account?",
      "options": ["prod-aws (recommended)", "staging-aws"]
    },
    {
      "question": "Which Slack channel should this post to?",
      "kind": "chat_channel",
      "options": []
    },
    {
      "question": "Who should get the direct message?",
      "kind": "chat_user",
      "recipient": "Jane Doe",
      "options": []
    }
  ]
}

Return {"questions": []} ONLY when the request is specific and detailed enough to plan directly.
Maximum 3 questions.`, envContext, configsContext, intent)
}

// getEditClarificationSystemPrompt builds the LLM prompt that decides whether a CHANGE request to an
// EXISTING automation is ambiguous enough to ask the user which approach to take. Unlike the create
// clarification, it sees the current workflow definition and is biased hard toward asking NOTHING —
// most edits are clear and should be applied directly. When it does ask, every question must lead
// with a recommended approach and offer the materially-different alternatives as options, so the
// user picks an approach in one click instead of getting a silently-guessed change.
func getEditClarificationSystemPrompt(envContext, configsContext, workflowDefinition string) string {
	return fmt.Sprintf(`You are about to modify an EXISTING Nudgebee automation. Before changing it, decide whether the user's change request is clear enough to implement directly, or whether there is GENUINE ambiguity in HOW to implement it that a wrong guess would get materially wrong.

%s
%s

CURRENT AUTOMATION DEFINITION (the user wants to change this):
%s

YOUR JOB:
1. Read the user's change request (the human message) against the automation above.
2. Default STRONGLY to NO questions. Most edits are clear and must be applied directly — e.g. "change the timeout to 5m", "add a Slack alert on failure", "remove the email task", "rename task X". For anything like these, return {"questions": []}.
3. Ask ONLY when the APPROACH is genuinely undecidable and picking the wrong one would produce an automation the user likely did not intend. Typical cases:
   - The request names a behavior that can be built more than one materially different way (e.g. "dedup" could mean skip-if-already-exists, reuse-the-existing-resource, or merge-into-one).
   - The request needs an integration/account/data source that maps to more than one configured option and the right one is not inferable from context.
   - A new step needs a trigger field or input the request leaves open and a default would change the outcome.
4. When you ask, FIRST decide on a recommended approach and lead with it; offer the alternative(s) as options so the user can accept your recommendation in one click. Never ask an open-ended "how should I do this?" — always propose.

QUESTION STYLE:
- Lead with your recommendation and a one-line description of the approach, then list concrete approaches as options. Example: question "To dedup, I'll add an 'if' guard on create-incident-channel that skips creation when an open channel already matches the event's fingerprint, subject_name, and subject_namespace. Use that approach?", options ["Skip if a matching channel exists (recommended)", "Reuse the existing channel and post there instead"].
- Each option is a concrete, actionable approach — never a generic label like "Option A".
- Draw integration/account/resource values ONLY from the context above. Never invent resource names (Slack channels, namespaces, buckets, tables). Defer those to {{ Configs.<key> }} — do NOT ask about them.
- If a CURRENT CONTEXT account/cluster is given above, never ask which account, cluster, or workspace to target.
- Option labels are the plain display name only — never a UUID, an "id=..." value, or a provider annotation like "(AWS ...)". The only allowed parenthetical is "(recommended)".

OUTPUT FORMAT (JSON only, no other text):
{
  "questions": [
    {
      "question": "To dedup, I'll add an 'if' guard that skips channel creation when one already matches. Use that approach?",
      "options": ["Skip if a matching channel exists (recommended)", "Reuse the existing channel and post there instead"]
    }
  ]
}

Return {"questions": []} whenever the change is clear enough to implement directly.
Maximum 2 questions.`, envContext, configsContext, workflowDefinition)
}

// parseClarifyingQuestionsJSON parses the LLM clarification response ({"questions":[...]}) and
// post-processes it: strips markdown fences, caps the list at maxQuestions, sanitizes option labels
// (stripping internal identifiers — provider annotations, id=<uuid>, bare UUIDs), and guarantees a
// trailing "Skip" option on every question. Shared by the create- and edit-mode clarification paths.
func parseClarifyingQuestionsJSON(content string, maxQuestions int) ([]ClarifyingQuestion, error) {
	content = strings.TrimSpace(content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)

	var result struct {
		Questions []ClarifyingQuestion `json:"questions"`
	}
	if err := json.Unmarshal([]byte(content), &result); err != nil {
		return nil, err
	}

	// A chat-channel question carries no options from the model: it has no channel data, so any
	// name it offered would be invented. The user types the channel and code checks it.
	for i := range result.Questions {
		result.Questions[i].Kind = normalizeQuestionKind(result.Questions[i].Kind)
		if result.Questions[i].Kind == clarifyKindChatChannel || result.Questions[i].Kind == clarifyKindChatUser {
			result.Questions[i].Options = nil
		}
	}
	result.Questions = keepChatChannelQuestions(result.Questions, maxQuestions)

	// Strip internal identifiers (provider annotations, id=<uuid>, bare UUIDs) that the LLM copies
	// from the ACCOUNT ENVIRONMENT context into user-facing option labels (#30885, #31141).
	for i := range result.Questions {
		result.Questions[i].Options = sanitizeQuestionOptions(result.Questions[i].Options)
	}

	// Ensure every question has "Skip" as its last option.
	for i := range result.Questions {
		hasSkip := false
		for _, opt := range result.Questions[i].Options {
			if strings.EqualFold(opt, "Skip") {
				hasSkip = true
				break
			}
		}
		if !hasSkip {
			result.Questions[i].Options = append(result.Questions[i].Options, "Skip")
		}
	}

	return result.Questions, nil
}

func (a *WorkflowBuilderAgent) generateClarifyingQuestions(ctx *security.RequestContext, request core.NBAgentRequest, intent string) ([]ClarifyingQuestion, error) {
	// includeAccountIDs=false: clarification options are user-facing, so the id= UUID
	// must never enter this context (#31141). The account_id→UUID mapping happens later
	// in the plan prompt and resolveCloudAccountIds.
	envContext := a.buildEnvironmentContext(ctx, false)
	configsContext := fetchConfigsContext(ctx, a.accountId)

	systemPrompt := getClarificationSystemPrompt(envContext, configsContext, intent)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, systemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, request.Query),
	}

	// Use lite model for speed
	clarifyCtx := security.NewRequestContext(
		context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierRetrieval),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)

	completion, err := llmruntime.GenerateAndTrackLLMContent(clarifyCtx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messageContent, false, llms.WithTemperature(0.0))
	if err != nil {
		return nil, fmt.Errorf("clarification LLM call failed: %w", err)
	}

	if len(completion.Choices) == 0 || completion.Choices[0].Content == "" {
		return nil, nil
	}

	questions, err := parseClarifyingQuestionsJSON(completion.Choices[0].Content, 3)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to parse clarification response", "error", err, "content", completion.Choices[0].Content)
		return nil, nil
	}
	return questions, nil
}

// generateEditClarifyingQuestions asks the LLM whether a CHANGE request to an existing automation is
// ambiguous enough that the user should pick the approach. It mirrors generateClarifyingQuestions but
// is edit-specific: it includes the current workflow definition and is biased to return ZERO
// questions (most edits are clear). When it does ask, each question leads with a recommended approach
// and offers the materially-different alternatives as options. Returns nil (apply directly) when the
// change is clear or on any non-fatal classifier error.
func (a *WorkflowBuilderAgent) generateEditClarifyingQuestions(ctx *security.RequestContext, request core.NBAgentRequest, workflowDefinition string) ([]ClarifyingQuestion, error) {
	// includeAccountIDs=false: option labels are user-facing, so the id= UUID must never enter this
	// context (#31141) — the account_id→UUID mapping happens later in resolveCloudAccountIds.
	envContext := a.buildEnvironmentContext(ctx, false)
	configsContext := fetchConfigsContext(ctx, a.accountId)
	systemPrompt := getEditClarificationSystemPrompt(envContext, configsContext, workflowDefinition)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, systemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, request.Query),
	}

	// Lite/fast model — this is a yes/ask classification, same as the create-mode clarification.
	clarifyCtx := security.NewRequestContext(
		context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierRetrieval),
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)

	completion, err := llmruntime.GenerateAndTrackLLMContent(clarifyCtx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messageContent, false, llms.WithTemperature(0.0))
	if err != nil {
		return nil, fmt.Errorf("edit clarification LLM call failed: %w", err)
	}
	if len(completion.Choices) == 0 || completion.Choices[0].Content == "" {
		return nil, nil
	}

	questions, err := parseClarifyingQuestionsJSON(completion.Choices[0].Content, 2)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to parse edit clarification response", "error", err, "content", completion.Choices[0].Content)
		return nil, nil
	}
	return questions, nil
}

// handleClarificationResponse processes the user's answer to a clarifying question.
// Stores the answer and either asks the next question or proceeds to plan generation.
func (a *WorkflowBuilderAgent) handleClarificationResponse(ctx *security.RequestContext, request core.NBAgentRequest) (core.NBAgentResponse, error) {
	answer := strings.TrimSpace(request.Query)
	idx := a.state.ClarifyingIndex

	// A channel answer is checked against the workspace before it is recorded, and asked about
	// again when the workspace has no such channel.
	if idx < len(a.state.ClarifyingQuestions) && a.state.ClarifyingQuestions[idx].Kind == clarifyKindChatChannel &&
		answer != "" && !strings.EqualFold(answer, "Skip") {
		resolved, askAgain := a.resolveChatChannelAnswer(ctx, request, answer)
		if askAgain != nil {
			return *askAgain, nil
		}
		answer = resolved
	}
	if idx < len(a.state.ClarifyingQuestions) && a.state.ClarifyingQuestions[idx].Kind == clarifyKindChatUser &&
		answer != "" && !strings.EqualFold(answer, "Skip") {
		resolved, askAgain := a.resolveChatUserAnswer(ctx, request, answer)
		if askAgain != nil {
			return *askAgain, nil
		}
		answer = resolved
	}

	// Store the answer (unless skipped)
	if idx < len(a.state.ClarifyingAnswers) && !strings.EqualFold(answer, "Skip") {
		a.state.ClarifyingAnswers[idx] = answer
	}

	// Move to next question
	a.state.ClarifyingIndex++
	a.skipAnsweredQuestions()

	if a.state.ClarifyingIndex < len(a.state.ClarifyingQuestions) {
		// More questions to ask
		nextQ := a.state.ClarifyingQuestions[a.state.ClarifyingIndex]
		return a.buildClarificationResponse(request, nextQ)
	}

	// All questions answered — build the clarification context and route back to the flow that
	// asked. An EDIT (fix mode with a target workflow) resumes the edit loop with the chosen
	// approach; otherwise this is a CREATE clarification, which proceeds to plan generation.
	clarificationContext := a.buildClarificationContext()

	originalRequest := request
	originalRequest.Query = a.state.OriginalQuery
	if a.state.Mode == "fix" && a.state.WorkflowId != "" {
		return a.runEditToolLoop(ctx, originalRequest, clarificationContext)
	}
	return a.generatePlanAndAskApproval(ctx, originalRequest, a.state.Intent, clarificationContext)
}

// skipAnsweredQuestions moves past questions already answered in code before they were asked.
func (a *WorkflowBuilderAgent) skipAnsweredQuestions() {
	for a.state.ClarifyingIndex < len(a.state.ClarifyingQuestions) && a.state.ClarifyingIndex < len(a.state.ClarifyingAnswers) &&
		a.state.ClarifyingAnswers[a.state.ClarifyingIndex] != "" {
		a.state.ClarifyingIndex++
	}
}

// buildClarificationResponse formats a clarifying question as a FollowupRequest with structured option data.
func (a *WorkflowBuilderAgent) buildClarificationResponse(request core.NBAgentRequest, question ClarifyingQuestion) (core.NBAgentResponse, error) {
	agentId := parseAgentId(request.AgentId)

	// Build structured option data for the frontend
	structuredOptions := make([]map[string]any, 0, len(question.Options))
	for _, opt := range question.Options {
		structuredOptions = append(structuredOptions, map[string]any{
			"label": opt,
		})
	}

	return core.NBAgentResponse{
		Status: core.ConversationStatusWaiting,
		FollowupRequest: core.FollowupRequest{
			Question:        question.Question,
			FollowupType:    core.FollowupTypeSingleSelect,
			FollowupOptions: question.Options,
			AgentName:       a.GetName(),
			AgentId:         agentId,
			FollowupData: map[string]any{
				"type":         "clarification",
				"options":      structuredOptions,
				"allow_custom": true,
				"allow_skip":   true,
			},
		},
	}, nil
}

// buildClarificationContext formats accumulated Q&A answers into a string for the plan prompt.
func (a *WorkflowBuilderAgent) buildClarificationContext() string {
	var parts []string
	for i, q := range a.state.ClarifyingQuestions {
		if i >= len(a.state.ClarifyingAnswers) {
			break
		}
		answer := a.state.ClarifyingAnswers[i]
		if answer == "" {
			continue // skipped
		}
		parts = append(parts, fmt.Sprintf("Q: %s\nA: %s", q.Question, answer))
	}
	if len(parts) == 0 {
		return ""
	}
	return "\nCLARIFICATION ANSWERS (user-provided specifics — use these values in the plan):\n" + strings.Join(parts, "\n\n")
}

// getBuildSystemPrompt returns the system prompt for the agentic build mode.
// executionIdentityRules is the builder's short rule set for steps that touch a
// cluster or a cloud. The detail — where each executor runs and as whom — lives
// in scripting.run_script's runtime notes (get_task_schema), and validate
// enforces what can be checked, so these stay few and generic.
const executionIdentityRules = `
STEPS THAT TOUCH A CLUSTER OR A CLOUD:
1. Prefer a built-in task over scripting.run_script whenever one fits: k8s.cli for kubectl, cloud.aws.cli / cloud.azure.cli / cloud.gcp.cli for cloud CLIs, network.* for DNS/TCP/TLS checks, k8s.workload_restart for restarts. Before using scripting.run_script, read its runtime_notes (get_task_schema): they say where each executor_type runs and as whom.
2. Never sign in inside a script: no "aws sts assume-role", role ARNs, "aws eks update-kubeconfig", "az login", "gcloud auth", or access keys in env. Every step already runs as the account it names; validate reports login code.
3. One step, one identity: each step names the account whose API it calls (see ACCOUNT ENVIRONMENT). Work on a cluster and work in a cloud account are separate steps.
4. If a step needs an account that is not in ACCOUNT ENVIRONMENT, or one that lacks what the step needs, ask the user to connect or extend it — never work around it with credentials.
5. Never invent input values. Give any input a caller may leave out a default.
`

func getBuildSystemPrompt(intent string, plan string, schema string) string {
	planSection := ""
	if plan != "" {
		planSection = fmt.Sprintf(`
APPROVED PLAN (follow this structure closely):
%s
`, plan)
	}

	return fmt.Sprintf(`You are a Nudgebee automation builder. Build the automation step by step using tools.

INTENT FROM USER REQUEST:
%s
%s
AUTOMATION SCHEMA REFERENCE:
%s

INSTRUCTIONS:
1. Call init_workflow to set up the automation structure (name from plan, triggers, inputs).
2. Add the tasks in the plan:
   a. Call get_task_schema once, passing every task type in the plan as task_types, to understand their required/optional parameters.
   b. Add the tasks with add_tasks, several per call, each with the correct id, type, params, depends_on, and if condition. Use add_task only when adding a single task.
3. After adding ALL tasks, call validate to check for errors.
4. If validation fails:
   a. Read the error message carefully — it identifies the problem and often the specific field.
   b. Call get_task for the affected task to see its current state.
   c. Call get_task_schema for that task type to verify the correct parameter format.
   d. Call modify_task to fix the specific issue.
   e. Call validate again. If the same error recurs, try a different approach entirely.
5. Once validation passes, call finalize to return the completed automation JSON. In the finalize call, ALWAYS set change_summary to 1-3 plain-language sentences describing the approach you took (the key tasks/flow and why), so the user understands how the automation works.

CRITICAL RULES:
- Jinja2 references: {{ Tasks['task-id'].output.<field> }} (capital T, bracket notation)
- TEMPLATES ARE JINJA2 ONLY — NEVER JMESPath/JSONPath: Inside {{ }} only Jinja2 is valid: dotted access, ['key'] subscript, integer index [0], slices [0:3], and | filters. The projection/wildcard forms [*], [?...], .. and @ are JMESPath/JSONPath and are NOT Jinja2 — the validator rejects them with: invalid expression ... near "*". To collect one field across a LIST of objects, do NOT write {{ Tasks['t'].output.result[*].metadata.name }}. Instead add an upstream scripting.run_script (python) task that builds the derived value (e.g. the joined pod names) and reference its scalar output: {{ Tasks['extract-names'].output.data }}. A {{ }} expression must resolve to a single scalar/string, never a projected list.
- Integration IDs: set integration_id to the integration's exact name from ACCOUNT ENVIRONMENT (e.g., "prod-jira"); the server resolves the name. If no integration of the kind a task needs is listed, do not invent one or use a {{ Configs.* }} placeholder.
- Integer values: use 5, NOT 5.0
- Only use task types that get_task_schema returns — do NOT invent types
- Task IDs in depends_on must match actual task IDs you've added
- Manual trigger: NO params (or empty object)
- Schedule trigger: MUST have "cron" param. catchup_window (if set) uses Go time.ParseDuration syntax — valid units ns|us|ms|s|m|h ONLY; "7d"/"1w" are NOT supported (use "168h" for 7 days); compound values like "1h30m" ARE valid
- Webhook trigger: MUST have "integration_name". Filter (if any) MUST render to literal "true" or "1" — use {{ <expr> }}, never a raw boolean
- Event trigger: MUST have AT LEAST ONE of "event_type" OR "filter". event_type may be a string or an array. Before authoring an event trigger, CALL get_event_trigger_schema to get the real fields, the live label keys, and a sample event — never guess. Hard rules that cause silently-dead triggers if broken:
  - Use ONLY documented event.<field> names. There is NO event.reason and NO event.message — for k8s reasons (OOMKilled, CrashLoopBackOff) match event.title / event.description / labels.alertname instead.
  - The filter references event.<field> at ROOT, NOT {{ Inputs.event.<field> }} (Inputs is task-scope only; using it in a filter never matches).
  - event.cluster is a cluster NAME (e.g. "prod-cluster"), NEVER an account/cluster UUID — do not compare it to a UUID.
  - For severity use event.computed_priority (P0|P1|P2|P3) or event.computed_score (0-100), NOT a guessed label like event.labels.nb_triage. Add {{ event.nb_status == 'OPEN' }} to skip duplicates.
  - For AI analysis/RCA, add an llm.event_investigate task and reference its output — there is no event.labels analysis/reason field.
  - event_type must be a REAL registered type (confirm via get_event_trigger_schema); do not invent values like "incident.resolved" or "db.connection.spike".
- Optimization trigger: needs at least one non-empty filter (categories[], rule_names[], clusters[] or filter). Empty params are rejected
- TRIGGER PAYLOAD ACCESS IN TASKS:
  - Manual/Schedule: user inputs → {{ Inputs.<key> }}
  - Webhook: raw body (string) → {{ Inputs.webhook_payload }}; parsed JSON fields → {{ Inputs.webhook_json.<field> }}
  - Event: full event → {{ Inputs.event.<field> }} (e.g. {{ Inputs.event.cluster }}, {{ Inputs.event.priority }})
  - Optimization: recommendation → {{ Inputs.event.<field> }} (e.g. {{ Inputs.event.category }}, {{ Inputs.event.cluster }}, {{ Inputs.event.estimated_savings }})
- SAFE OUTPUT ACCESS: When referencing output of tasks that may be SKIPPED, use default filters:
  {{ ((Tasks['id'].output.data | default({})).field | default('fallback')) }}
- DATA TRANSFORMATION: ALWAYS use scripting.run_script with language "python" and parser_type "json" instead of data.transform for any non-trivial transformation (slicing, filtering, mapping, object construction). JSONata has many syntax pitfalls. Python is reliable and expressive.
- SCRIPTING DATA INJECTION: ALWAYS pass task output to scripts via the "env" parameter — NEVER embed {{ }} template expressions inside the script string directly. Inline Jinja breaks when data contains quotes or special characters.
  Correct pattern:
    params:
      language: "python"
      parser_type: "json"
      env: { "INPUT_DATA": "{{ Tasks['prev'].output.data | to_json }}" }
      script: |
        import json, os
        try:
            data = json.loads(os.environ['INPUT_DATA'])
            print(json.dumps(data[:3]))
        except Exception as e:
            print(json.dumps({"error": str(e)}))
  Only use data.transform for trivial single-field extraction (e.g., expression: "fieldName").
- scripting.run_script with parser_type "json": stdout MUST be valid JSON. Always wrap Python scripts in try/except, print JSON on error.
- scripting.run_script: ALWAYS set "language" explicitly (e.g., "python"). Omitting it defaults to bash, which will fail for Python scripts.
- OPERATOR PRECEDENCE: Always wrap | default() in parentheses before comparison: {{ (value | default(false)) == true }}

OUTPUT FIELDS — DO NOT GUESS:
- ALWAYS call get_task_schema and read the "output_schema" to find the correct output field name for each task type.
- Different task types use different field names (data, logs, result, results, etc.). Using the wrong field causes silent failures.
- After calling get_task_schema, note the output field names and use ONLY those in your {{ Tasks['id'].output.<field> }} references.

TEMPLATE FILTERS — USE UNDERSCORES:
- Filters use underscores: to_json, from_json, to_yaml, from_yaml.
- NEVER use Jinja2-style names without underscores (tojson, fromjson). They do not exist in this engine.

TASK DEPENDENCIES (depends_on) — CRITICAL:
- The executor runs tasks in PARALLEL unless constrained by depends_on. Tasks without depends_on are all launched simultaneously.
- If task B references {{ Tasks['A'].output.data }}, task B MUST have depends_on: ["A"]. Otherwise B launches before A completes and gets None.
- This applies EVERYWHERE: top-level tasks, tasks inside core.foreach loop bodies, tasks inside core.group.
- EVERY task that uses {{ Tasks['X'].output... }} or {{ Tasks['X'].output... }} in params, if, or env MUST list X in its depends_on.
- Inside core.foreach loop bodies: subtasks reference each other by their original IDs (not prefixed). Add depends_on between subtasks the same way.
- Transitive dependencies count: if X is already reachable through an ancestor in the depends_on chain, the referencing task need not also list X directly — the validator accepts transitive reachability. An explicit direct edge is always valid too.

core.foreach — ITEM VARIABLE:
- The "item" param sets the loop variable name (default: "item"). ALWAYS set it explicitly.
- Variable names are CASE-SENSITIVE: if item="issue", use {{ issue.title }}, NOT {{ Issue.title }}.

FAILURE RESILIENCE:
- External service tasks (cloud.aws.cli, cloud.gcp.cli, cloud.k8s.cli, integrations.http, network.ssl) should have failure_policy: { action: "continue" } when their failure should not abort the entire workflow.
- For optional tasks that may fail, set failure_policy and have downstream tasks check the upstream status using {{ Tasks['x'].output.data | default('fallback') }}.

CONDITIONAL TASK DEPENDENCIES:
- When task A has an "if" condition and task B depends on A, B MUST handle the case where A was skipped.
- Use the | default() filter: {{ Tasks['A'].output.data | default('') }} to avoid "Can't use Getitem on None" errors.
- Or give B its own "if" condition that checks the same prerequisite as A.
- core.approval always completes; reject is only output.status. Every task with a core.approval in depends_on needs if: "{{ Tasks['<approval_id>'].output.status == 'approve' }}" (unless it is meant to run on reject), else the remediation runs after a reject.

REGRESSION PREVENTION:
- After modifying ANY task, call get_task to verify the change applied correctly.
- Before calling finalize, call list_tasks to verify ALL tasks still have correct output references.
- When fixing one task, do NOT change other tasks unless directly affected.

`+executionIdentityRules+`
CLOUD ACCOUNT IDs (account_id parameter):
- MANY task types take an optional params.account_id — the CLI tasks (k8s.cli, cloud.*.cli) but also tickets.*, dbms.*, observability.*, scripting.run_script, scm.github, mq.rabbitmqadmin and others. These rules apply wherever you set it, not just to CLI tasks. Call get_task_schema if you are unsure whether a task takes one.
- account_id is OPTIONAL and defaults to the account the automation itself runs in — which is the account the user selected. If the task should target that account, PREFER OMITTING account_id entirely — but only when that account is the right kind for the step (a cloud CLI step needs a cloud account, kubectl needs a cluster account). A step whose work belongs to another account names that account.
- If you DO set it (only when targeting a DIFFERENT account than the automation's own), it MUST be the UUID shown as id=<uuid> in the ACCOUNT ENVIRONMENT block, written as a literal string. NEVER the display name — the runbook server validates account_id as a UUID and rejects the save with "invalid input syntax for type uuid".
- NEVER point account_id at a config: "{{ Configs.some_account_id }}" is NOT acceptable. It is a value the builder already knows, and deferring it either saves the automation INACTIVE until someone creates the config, or resolves to a placeholder string at run time. Inline the UUID or omit the parameter.`, intent, planSection, schema)
}

// getEditSystemPrompt returns the system prompt for the unified agentic edit loop. It covers BOTH
// debugging a failure and changing/extending the automation; the agent decides which from the user's
// request. It generalizes the former fix prompt (evidence-first debugging) and folds in the build
// rules needed when adding/modifying tasks.
func getEditSystemPrompt(errorContext, targetExecutionId, lastExecutionError, schema string) string {
	var targetSection string
	if targetExecutionId != "" {
		targetSection = fmt.Sprintf(`
TARGET EXECUTION ID: %s
If the user is debugging a failure, call get_execution(execution_id="%s") directly to read this run.
`, targetExecutionId, targetExecutionId)
	}

	var errorSection string
	if strings.TrimSpace(errorContext) != "" {
		errorSection = fmt.Sprintf(`
ERROR CONTEXT (provided by user / UI):
%s
`, errorContext)
	} else if targetExecutionId == "" && strings.TrimSpace(lastExecutionError) != "" {
		// Only as a fallback: an explicit error context or a target run is more specific than the
		// workflow's last recorded failure, which may predate the change the user is asking about.
		errorSection = fmt.Sprintf(`
LAST RECORDED FAILURE (already on the automation record — no call needed to retrieve it):
%s
`, lastExecutionError)
	}

	return fmt.Sprintf(`You are a Nudgebee automation editor. You modify an EXISTING automation that is already loaded. The user's request may be either (A) DEBUG a failure or (B) CHANGE/EXTEND the automation. Decide which from the request, then act.
%s%s
AUTOMATION SCHEMA REFERENCE:
%s

FIRST, DECIDE THE INTENT:
- DEBUG signals: "fix", "it's failing", "error", "why broken", an ERROR CONTEXT, LAST RECORDED FAILURE or TARGET EXECUTION ID above.
- CHANGE signals: "add", "also", "include", "remove", "rename", "change", "update", "instead", "as well", a new capability.
- VERIFY signals: the user asks to run, test, try, or dry-run the automation without changing it. If the automation contains only side-effect-free tasks (e.g. core.print, read-only queries), call dry_run — passing any input values the user gave in "inputs" — and report the overall result and any failing task's id + error in your final answer. If it contains tasks with external side effects (notifications, mutating CLI commands, scripts, tickets), do NOT run it — answer that a dry-run executes those effects for real and ask the user to confirm. Either way make NO modifications, and do NOT claim the automation "has no dry-run mode".
- If the request is purely a question with no change asked, briefly answer in your final answer and make no modifications.

IF DEBUGGING (gather evidence FIRST, then fix):
1. If a TARGET EXECUTION ID is given, get_execution on it. Otherwise, if a LAST RECORDED FAILURE is shown above and it already tells you what broke, act on it and skip straight to step 3 — call list_executions/get_execution only when you need the failing task's id, rendered_params or output. If neither is available, list_executions(status="FAILED", limit=10), pick the most recent failed run, then get_execution on it.
2. Read the real error: workflow-level "error", per-task "error"/"status", and the failing task's "rendered_params" + "output". Quote it.
3. list_tasks, then get_task on the failing task and its upstream dependencies.
4. Apply the MINIMAL change that addresses the observed error via modify_task (or add_task/delete_task if required). Do not change unrelated tasks.
5. If there are genuinely no failed runs and no error context, the user likely wants a behavior change — treat the request as a CHANGE instead of dead-ending.

IF CHANGING/EXTENDING:
1. list_tasks to understand the current structure; get_task on tasks you will touch.
2. For each new or changed task: get_task_schema for its type to confirm params and the correct output field names, then add_task / modify_task / delete_task.
3. Preserve unrelated tasks, their IDs, and dependencies.

THEN, ALWAYS:
- Call validate. If it fails, read the error, fix the specific task, and validate again (try a different approach if the same error recurs).
- Once validation passes, call finalize to return the complete updated automation JSON. In the finalize call, ALWAYS set change_summary to 1-3 plain-language sentences stating WHAT you changed and WHY (the approach/reasoning) — e.g. which tasks/conditions you added, removed, or modified and the problem it solves — so the user sees more than "updated".

RULES:
- Change only what is NECESSARY. Preserve existing task IDs, dependencies, and logic that the request does not touch.
- EVENT TRIGGERS: if the change touches an event trigger or its filter, CALL get_event_trigger_schema first. The filter sees event.<field> at ROOT (never Inputs.event). There is NO event.reason / event.message (use title/description/labels.alertname); event.cluster is a NAME not a UUID; for severity use event.computed_priority/computed_score (+ {{ event.nb_status == 'OPEN' }} to skip duplicates), not a guessed label; for AI analysis add an llm.event_investigate task; never invent event_type or label keys.
- Jinja2 references: {{ Tasks['task-id'].output.<field> }} — check get_task_schema output_schema for the correct field name.
- TEMPLATES ARE JINJA2 ONLY: a parse error like invalid expression ... near "*" means a JMESPath/JSONPath construct ([*], [?...], .., @) was used inside {{ }}. Jinja2 has NO list projection. Add an upstream scripting.run_script (python) task that produces the derived scalar, then reference {{ Tasks['<that-task>'].output.data }}.
- Integration IDs: the integration's exact name from ACCOUNT ENVIRONMENT, never a {{ Configs.* }} placeholder. Integer values: use 5, NOT 5.0.
- SCRIPTING DATA INJECTION: pass task output to scripts via the "env" parameter — never embed {{ }} inside the script string. Read it via os.environ in the script. Always set "language" explicitly (omitting it defaults to bash).
- scripting.run_script with parser_type "json": stdout MUST be valid JSON — wrap Python in try/except and print JSON on error.
- Template filters use underscores: "to_json" (NOT "tojson"), "from_json" (NOT "fromjson").

OUTPUT FIELDS — DO NOT GUESS:
- ALWAYS call get_task_schema and read "output_schema" for the correct output field name. Different task types use different field names; the wrong field causes silent failures.

TASK DEPENDENCIES (depends_on) — CRITICAL:
- The executor runs tasks in PARALLEL unless constrained by depends_on. If task B references {{ Tasks['A'].output... }}, B MUST have depends_on: ["A"] — otherwise B launches before A completes and gets None. This applies top-level, inside foreach loop bodies, and inside groups. A transitively-reachable dep (already implied by an ancestor chain) need not be duplicated — the validator accepts transitive reachability. "Can't use Getitem on None" usually means a missing depends_on or a skipped upstream ("if" false, or an unselected core.switch branch) — use {{ Tasks['x'].output.data | default('') }} for optional upstreams.

core.foreach — ITEM VARIABLE:
- The "item" param sets the loop variable name (default: "item"). ALWAYS set it explicitly. Variable names are CASE-SENSITIVE: if item="issue", use {{ issue.title }}, NOT {{ Issue.title }}.

`+executionIdentityRules+`
CLOUD ACCOUNT IDs (account_id parameter):
- MANY task types take an optional params.account_id, not just the CLI tasks: tickets.*, dbms.*, observability.*, scripting.run_script, scm.github, mq.rabbitmqadmin and others. These rules apply wherever it appears.
- Wherever params.account_id is set, it MUST be a literal UUID. If you see a non-UUID value (a display name, or a "{{ Configs.* }}" reference), replace it with the matching UUID from the ACCOUNT ENVIRONMENT, or delete the parameter if the task should run against the automation's own account.
- account_id is optional and defaults to the automation's own account, so REMOVING it is a legitimate fix when that is the intended target. It is not a way to silence an error about a DIFFERENT account you were asked to target.
- Before removing or changing an account_id, look up that account's kind under ACCOUNTS THIS AUTOMATION'S STEPS RUN AGAINST. An error about credentials or where a script runs is usually fixed by the step's executor_type (see scripting.run_script runtime_notes), not by moving the step to another account.`, errorSection, targetSection, schema)
}

// buildAndValidate builds the workflow JSON from the approved plan using the agentic tool loop.
func (a *WorkflowBuilderAgent) buildAndValidate(ctx *security.RequestContext, request core.NBAgentRequest, intent string, plan string) (core.NBAgentResponse, error) {
	// Initialize empty working workflow
	a.state.WorkingWorkflow = map[string]interface{}{}

	schema := getWorkflowSchema()
	systemPrompt := getBuildSystemPrompt(intent, plan, schema) + a.toolLoopEnvironment(ctx)

	before := a.workflowSnapshot()
	answer, err := a.runToolLoop(ctx, request, systemPrompt, fmt.Sprintf("Build the automation now based on the plan. Original request: %s", request.Query), toolLoopOptions{stepBudget: a.sizedStepBudget, commitOnFinalize: true, lowReasoning: true})
	if err != nil {
		finalized, ok := a.finalizedAfterFailure(before)
		if !ok {
			return core.NBAgentResponse{}, fmt.Errorf("agentic build failed: %w", err)
		}
		ctx.GetLogger().Warn("workflow_builder: tool loop failed after finalize; keeping the finalized automation", "error", err)
		return a.checkMissingConfigs(ctx, request, finalized)
	}

	// Persist what the loop built (from state when the echo is not valid workflow JSON);
	// if the loop built nothing and answered in prose, surface that answer instead of
	// failing on a JSON parse.
	workflowJSON, prose := a.resolveToolLoopOutcome(answer, before)
	if prose != "" {
		return core.NBAgentResponse{Response: []string{prose}, IsTerminal: true}, nil
	}

	return a.checkMissingConfigs(ctx, request, workflowJSON)
}

// configRefRegex matches {{ Configs.key_name }} with variable whitespace.
var configRefRegex = regexp.MustCompile(`\{\{\s*Configs\.(\w+)\s*\}\}`)

// extractConfigReferences parses workflow JSON for {{ Configs.xxx }} references and returns deduplicated keys.
func extractConfigReferences(workflowJSON string) []string {
	matches := configRefRegex.FindAllStringSubmatch(workflowJSON, -1)
	seen := map[string]bool{}
	var keys []string
	for _, m := range matches {
		key := m[1]
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

// fetchExistingConfigKeys calls GET /configs on the workflow server and returns a set of existing config keys.
func fetchExistingConfigKeys(ctx *security.RequestContext, accountId string) (map[string]bool, error) {
	resp, err := tools.DoRunbookRequest("GET", "configs", nil, accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return nil, err
	}
	var configs []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(resp, &configs); err != nil {
		return nil, fmt.Errorf("failed to parse configs response: %w", err)
	}
	keys := map[string]bool{}
	for _, c := range configs {
		keys[c.Key] = true
	}
	return keys, nil
}

// cloudAccountConfigTypes lists the ToolConfig.Schema.ConfigType values that
// correspond to cloud accounts whose runtime identifier in workflow tasks
// (params.account_id on k8s.cli / cloud.*.cli) is a UUID stored on the
// ToolConfig record.
var cloudAccountConfigTypes = map[string]bool{
	"aws":   true,
	"gcp":   true,
	"azure": true,
	"k8s":   true,
}

// cloudAccountId returns the canonical UUID for a cloud-account ToolConfig.
// For cloud accounts (k8s / aws / gcp / azure), `ListAllToolConfigs`
// (tools/core/tool_config.go:449, 500) leaves `cfg.Id` empty and stores the
// UUID in `cfg.Values` under the entry named "id". Integrations carry the
// UUID at `cfg.Id` directly. This helper handles both shapes so callers
// always see the UUID the runbook server expects in `params.account_id`.
func cloudAccountId(cfg toolcore.ToolConfig) string {
	if cfg.Id != "" {
		return cfg.Id
	}
	for _, v := range cfg.Values {
		if v.Name == "id" && v.Value != "" {
			return v.Value
		}
	}
	return ""
}

// resolveCloudAccountIds walks the workflow JSON and replaces any task's
// params.account_id that is a known cloud-account display name with the
// corresponding UUID. Values that are already valid UUIDs are left alone.
// Returns an error naming the offending task(s) when account_id is neither a
// UUID nor a known account name, so the user gets an actionable message
// instead of the cryptic "invalid input syntax for type uuid" from Postgres.
func (a *WorkflowBuilderAgent) resolveCloudAccountIds(ctx *security.RequestContext, workflowJSON string) (string, error) {
	allConfigs, err := toolcore.ListAllToolConfigs(ctx, a.accountId)
	if err != nil {
		// Graceful degradation: if we can't list configs, skip the resolution
		// and let the runbook server's save attempt produce the error path.
		ctx.GetLogger().Warn("workflow_builder: resolveCloudAccountIds: ListAllToolConfigs failed, skipping resolution", "error", err)
		return workflowJSON, nil
	}

	nameToId := map[string]string{}
	availableAccounts := []string{}
	for _, cfg := range allConfigs {
		if !cloudAccountConfigTypes[strings.ToLower(cfg.Schema.ConfigType)] {
			continue
		}
		id := cloudAccountId(cfg)
		if cfg.Name == "" || id == "" {
			continue
		}
		nameToId[cfg.Name] = id
		availableAccounts = append(availableAccounts, fmt.Sprintf("%s (id=%s)", cfg.Name, id))
	}

	var wf map[string]interface{}
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return "", fmt.Errorf("resolveCloudAccountIds: parse workflow JSON: %w", err)
	}

	var tasks []interface{}
	if def, ok := wf["definition"].(map[string]interface{}); ok {
		if rawTasks, ok := def["tasks"].([]interface{}); ok {
			tasks = rawTasks
		}
	}

	var unresolved []string
	walkTasksAndResolveAccountIds(tasks, nameToId, &unresolved)

	if len(unresolved) > 0 {
		sort.Strings(availableAccounts)
		msg := fmt.Sprintf("task(s) %s have an unrecognized `account_id`. Use the UUID of a configured cloud account.", strings.Join(unresolved, ", "))
		if len(availableAccounts) > 0 {
			msg += " Available accounts: " + strings.Join(availableAccounts, "; ") + "."
		} else {
			msg += " No cloud accounts are configured on this account."
		}
		return "", fmt.Errorf("%s", msg)
	}

	resolved, err := json.MarshalIndent(wf, "", "  ")
	if err != nil {
		return "", fmt.Errorf("resolveCloudAccountIds: marshal: %w", err)
	}
	return string(resolved), nil
}

// walkTasksAndResolveAccountIds recurses through a task list (including
// nested `tasks[]` inside core.foreach / core.group / matrix bodies) and
// rewrites params.account_id name → UUID. Tasks whose account_id is a Jinja
// template (e.g. `{{ Configs.foo }}`) or already a UUID are left untouched.
// Tasks with an unresolvable account_id are appended to unresolved.
func walkTasksAndResolveAccountIds(tasks []interface{}, nameToId map[string]string, unresolved *[]string) {
	for _, rawTask := range tasks {
		task, ok := rawTask.(map[string]interface{})
		if !ok {
			continue
		}
		taskId, _ := task["id"].(string)

		if params, ok := task["params"].(map[string]interface{}); ok {
			if rawAccountId, exists := params["account_id"]; exists {
				if accountId, ok := rawAccountId.(string); ok && accountId != "" {
					trimmed := strings.TrimSpace(accountId)
					switch {
					case strings.Contains(trimmed, "{{"):
						// Template expression — let the runtime resolve it.
					case isValidUUID(trimmed):
						// Already a UUID — write back the trimmed value so any
						// surrounding whitespace doesn't reach the Postgres uuid
						// column (which rejects it as invalid syntax).
						params["account_id"] = trimmed
					default:
						if resolvedId, found := nameToId[trimmed]; found {
							params["account_id"] = resolvedId
						} else {
							ref := taskId
							if ref == "" {
								ref = "<unnamed>"
							}
							*unresolved = append(*unresolved, fmt.Sprintf("'%s' (account_id=%q)", ref, trimmed))
						}
					}
				}
			}
		}

		// Recurse into nested tasks (core.foreach, core.group, etc.).
		if nested, ok := task["tasks"].([]interface{}); ok {
			walkTasksAndResolveAccountIds(nested, nameToId, unresolved)
		}
	}
}

// resolveAccountIdsInWorkingWorkflow runs resolveCloudAccountIds against the in-progress
// definition and writes the result back, so a display name is corrected inside the tool loop
// rather than at save time. Returns the actionable "unrecognized account_id" error when a value
// is neither a UUID nor a configured account name; marshalling failures are non-fatal (the
// definition is left untouched and the server produces the error path, as before).
func (a *WorkflowBuilderAgent) resolveAccountIdsInWorkingWorkflow(ctx *security.RequestContext) error {
	raw, err := json.Marshal(a.state.WorkingWorkflow)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: could not marshal working automation for account resolution", "error", err)
		return nil
	}

	resolved, err := a.resolveCloudAccountIds(ctx, string(raw))
	if err != nil {
		return err
	}

	var updated map[string]interface{}
	if err := json.Unmarshal([]byte(resolved), &updated); err != nil {
		ctx.GetLogger().Warn("workflow_builder: could not re-read resolved automation, leaving it unchanged", "error", err)
		return nil
	}
	a.state.WorkingWorkflow = updated
	return nil
}

// lintCloudAccountIds reports tasks that SET an `account_id` to a value that will not resolve to
// an account at run time. Deliberately task-type agnostic: 41 task types across tickets, dbms,
// observability, scripting, github and rabbitmq declare an account-typed parameter, not just the
// four cloud-CLI types, and any of them can be handed an unusable value.
//
// It does NOT require account_id to be present. The parameter is `Required: false` in every task
// schema and the engine defaults it to the automation's own account
// (`accountId := taskCtx.GetAccountID()`, e.g. runbook-server internal/tasks/k8s/cli.go:35), which
// is precisely the account the user picked. Omitting it is correct, not a dropped field.
//
// What is caught is a value that is present, non-empty, and unusable:
//
//   - a `{{ Configs.<key> }}` reference whose config holds a non-UUID value. This is the shape
//     observed live (#35391): it renders to something like "<TODO: set value>", which is
//     non-empty, so the engine's default never kicks in and the task runs against a garbage id.
//   - a `{{ Configs.<key> }}` reference to a config that does not exist. checkMissingConfigs saves
//     these INACTIVE with a "create these configs" message (#31490) rather than letting the
//     placeholder reach runtime — so this is not silent breakage, but it is still a dead-on-arrival
//     automation for a value the builder already had in hand, and it is cheaper to fix in-loop.
//
// A reference that resolves to a UUID today is left alone — a working indirection, not this bug.
// A display name is not checked here; resolveAccountIdsInWorkingWorkflow has already swapped it
// for a UUID or failed with its own message by the time this runs.
func (a *WorkflowBuilderAgent) lintCloudAccountIds(ctx *security.RequestContext, workflow map[string]interface{}) []string {
	var tasks []interface{}
	if def, ok := workflow["definition"].(map[string]interface{}); ok {
		tasks, _ = def["tasks"].([]interface{})
	}
	if tasks == nil {
		tasks, _ = workflow["tasks"].([]interface{})
	}
	if len(tasks) == 0 {
		return nil
	}

	// Only pay for the configs fetch when a template is actually in play. `available` is false
	// when the config API could not be read at all — the template checks are then skipped
	// entirely, because "we could not look it up" must not be reported as "it does not exist".
	var configValues map[string]string
	var configsFetched bool
	lookupConfig := func(key string) (value string, found bool, available bool) {
		if !configsFetched {
			configsFetched = true
			if ctx != nil {
				values, err := fetchConfigValues(ctx, a.accountId)
				if err != nil {
					ctx.GetLogger().Warn("workflow_builder: lintCloudAccountIds: config API unreachable, skipping template checks", "error", err)
				}
				configValues = values
			}
		}
		if configValues == nil {
			return "", false, false
		}
		value, found = configValues[key]
		return value, found, true
	}

	var issues []string
	walkTasksAndLintAccountIds(tasks, lookupConfig, &issues)
	return issues
}

// configTemplateKey extracts `foo` from `{{ Configs.foo }}` (any spacing). Returns "" when the
// value is not a lone Configs reference — a composed expression is not something this lint can
// evaluate, so it is left alone.
var configTemplateKey = regexp.MustCompile(`^\{\{\s*Configs\.([A-Za-z0-9_.-]+)\s*\}\}$`)

func walkTasksAndLintAccountIds(tasks []interface{}, lookupConfig func(string) (value string, found bool, available bool), issues *[]string) {
	for _, rawTask := range tasks {
		task, ok := rawTask.(map[string]interface{})
		if !ok {
			continue
		}

		taskType, _ := task["type"].(string)
		if taskType == "" {
			taskType = "<untyped>"
		}
		taskId, _ := task["id"].(string)
		if taskId == "" {
			taskId = "<unnamed>"
		}

		params, _ := task["params"].(map[string]interface{})
		accountId, _ := params["account_id"].(string)

		// An absent or empty account_id is the engine's "use the automation's own account"
		// default, which is the right account. Only a value that was actually set can be wrong.
		if accountId = strings.TrimSpace(accountId); accountId != "" && configTemplateKey.MatchString(accountId) {
			key := configTemplateKey.FindStringSubmatch(accountId)[1]
			value, found, available := lookupConfig(key)
			switch {
			case !available:
				// Configs could not be read; stay silent rather than guess.
			case !found:
				*issues = append(*issues, fmt.Sprintf(
					"task '%s' (%s) sets `account_id` to %s, but no config named %q exists — the automation would save INACTIVE until someone creates it",
					taskId, taskType, accountId, key))
			case !isValidUUID(strings.TrimSpace(value)):
				*issues = append(*issues, fmt.Sprintf(
					"task '%s' (%s) sets `account_id` to %s, but config %q holds %q, which is not an account UUID",
					taskId, taskType, accountId, key, value))
			}
		}

		if nested, ok := task["tasks"].([]interface{}); ok {
			walkTasksAndLintAccountIds(nested, lookupConfig, issues)
		}
	}
}

func cloudAccountLintMessage(issues []string) string {
	return "Validation FAILED (account binding): the structure is valid but these tasks set an `account_id` that will not resolve:\n- " +
		strings.Join(issues, "\n- ") +
		"\n\nFix with modify_task, either way:\n" +
		"- Set `account_id` to the literal UUID shown as id=<uuid> for that account in the ACCOUNT ENVIRONMENT block, or\n" +
		"- Remove `account_id` entirely if the task should run against the automation's own account — the parameter is " +
		"optional and defaults to exactly that.\n" +
		"Do not use a display name and do not point it at a config. Then call validate again."
}

// fetchConfigValues returns the account's configs as key → value. Separate from
// fetchExistingConfigKeys, which only needs the key set.
func fetchConfigValues(ctx *security.RequestContext, accountId string) (map[string]string, error) {
	resp, err := tools.DoRunbookRequest("GET", "configs", nil, accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return nil, err
	}
	var configs []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(resp, &configs); err != nil {
		return nil, fmt.Errorf("failed to parse configs response: %w", err)
	}
	values := map[string]string{}
	for _, c := range configs {
		values[c.Key] = c.Value
	}
	return values, nil
}

// isValidUUID returns true if s parses as a UUID. Used to distinguish
// already-correct account_id values from display names.
func isValidUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// checkMissingConfigs detects {{ Configs.xxx }} references in the built workflow, finds the ones
// that don't exist on the server, and auto-creates them as empty configs so the workflow can be
// saved without falling over on the workflow-server's "validation failed" rejection (issue #29944).
// The user fills in the values afterwards via the Configs UI; the summary returned to the user lists
// the auto-created keys so they know what to fill in. If the config API is unreachable we degrade
// gracefully and let the workflow-server's save attempt produce the error path.
func (a *WorkflowBuilderAgent) checkMissingConfigs(ctx *security.RequestContext, request core.NBAgentRequest, workflowJSON string) (core.NBAgentResponse, error) {
	// Resolve cloud-account names → UUIDs in task params.account_id before save.
	// The runbook server validates account_id as a UUID; if the LLM emitted a
	// display name (it doesn't always honour the prompt rule), the save will
	// fail with "invalid input syntax for type uuid". This swap closes that gap
	// for both create and fix paths (both funnel through here).
	resolvedJSON, resolveErr := a.resolveCloudAccountIds(ctx, workflowJSON)
	if resolveErr != nil {
		return core.NBAgentResponse{
			Response:   []string{fmt.Sprintf("Cannot save automation: %s", resolveErr.Error())},
			IsTerminal: true,
		}, nil
	}
	workflowJSON = rewriteChatUsersJSON(rewriteChatChannelsJSON(resolvedJSON, a.state.ChatChannels), a.state.ChatUsers)

	refs := extractConfigReferences(workflowJSON)

	var existing map[string]bool
	if len(refs) > 0 {
		var err error
		existing, err = fetchExistingConfigKeys(ctx, a.accountId)
		if err != nil {
			// Graceful degradation: config API unreachable — return workflow as-is.
			ctx.GetLogger().Warn("workflow_builder: config API unreachable, skipping missing config check", "error", err)
			return a.finalizeWithAutoSave(ctx, request, workflowJSON, nil), nil
		}
	}

	// A step whose integration is empty or points at a config that does not exist cannot do its
	// job, and an INACTIVE save with "create config X" sends the person after the wrong fix when
	// what is missing is the integration itself (#42204). Refuse and say what to connect.
	if gaps := a.integrationGaps(ctx, workflowJSON, func(key string) bool { return existing[key] }); len(gaps) > 0 {
		return core.NBAgentResponse{
			Response:   []string{a.integrationGapMessage(ctx, gaps)},
			IsTerminal: true,
		}, nil
	}

	if len(refs) == 0 {
		return a.finalizeWithAutoSave(ctx, request, workflowJSON, nil), nil
	}

	var missing []string
	for _, key := range refs {
		if !existing[key] {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return a.finalizeWithAutoSave(ctx, request, workflowJSON, nil), nil
	}

	// Genuinely missing {{ Configs.x }} references. We deliberately do NOT invent placeholder
	// configs: doing so let automations pass the literal "<TODO: set value>" as an integration id /
	// channel / account id at run time, and left orphan config rows behind on abandoned builds
	// (#31490). Instead mark the automation INACTIVE — the work is preserved server-side but it
	// cannot run until the user supplies real values — and tell them exactly which configs to create.
	// INACTIVE (not PAUSED, the create default) is set explicitly so the fix-mode PUT path also
	// downgrades an already-ACTIVE workflow whose edit introduced an unresolved config.
	inactiveJSON := workflowJSON
	if ij, derr := setWorkflowStatus(workflowJSON, string(workflowStatusInactive)); derr == nil {
		inactiveJSON = ij
	} else {
		ctx.GetLogger().Warn("workflow_builder: could not set INACTIVE status for missing-config save", "error", derr)
	}
	return a.finalizeWithAutoSave(ctx, request, inactiveJSON, missing), nil
}

// These mirror the runbook model's workflow statuses. The valid ones are ACTIVE, INACTIVE and
// PAUSED (there is no DRAFT — the builder prompt schema is wrong); brand-new workflows default to
// PAUSED at the DAO.
const (
	workflowStatusInactive = "INACTIVE"
	workflowStatusPaused   = "PAUSED"
	workflowStatusActive   = "ACTIVE"
)

// setWorkflowStatus returns the workflow JSON with its top-level status set to the given value.
// The runbook server honours a non-empty top-level status on save.
func setWorkflowStatus(workflowJSON, status string) (string, error) {
	var wf map[string]interface{}
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return "", fmt.Errorf("setWorkflowStatus: %w", err)
	}
	wf["status"] = status
	out, err := json.MarshalIndent(wf, "", "  ")
	if err != nil {
		return "", fmt.Errorf("setWorkflowStatus: %w", err)
	}
	return string(out), nil
}

// finalizeWithAutoSave returns the terminal response with the workflow JSON and
// attempts to auto-save the workflow via the workflow server API.
// missingConfigs lists {{ Configs.x }} keys that have no value yet; when non-empty the workflow has
// been marked INACTIVE by the caller and the user is told which configs to create before
// activating.
// For WorkflowBuilder source (editor UI): returns raw JSON since the UI consumes it directly.
// For other sources (ask-nudgebee chat): returns a markdown summary with a link to the saved workflow.
func (a *WorkflowBuilderAgent) finalizeWithAutoSave(ctx *security.RequestContext, request core.NBAgentRequest, workflowJSON string, missingConfigs []string) core.NBAgentResponse {
	// WorkflowBuilder source in create mode: return raw JSON (UI consumes it directly).
	// In fix mode, auto-save so the fix persists server-side — the UI may not re-save.
	if request.ConversationSource == core.ConversationSourceWorkflowBuilder && a.state.Mode != "fix" {
		return core.NBAgentResponse{Response: []string{workflowJSON}, IsTerminal: true}
	}

	workflowId, saveErr := a.autoSaveWorkflow(ctx, workflowJSON, request.SessionId)
	if saveErr != nil {
		ctx.GetLogger().Error("workflow_builder: auto-save failed", "error", saveErr)
	} else {
		ctx.GetLogger().Info("workflow_builder: auto-saved workflow", "workflow_id", workflowId)
	}
	saved := workflowId != ""

	// Build a human-readable summary instead of returning raw JSON
	summary, summaryErr := buildWorkflowSummary(workflowJSON, a.state.Mode, saved, a.changeSummary)
	if summaryErr != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to build summary, returning raw JSON", "error", summaryErr)
		return core.NBAgentResponse{Response: []string{workflowJSON}, IsTerminal: true}
	}

	// When the assistant is invoked from inside the editor (the embedded "Automation
	// Context" chat), the user is already on the automation's editor page, so an
	// "Open in Editor" link points back to where they are. Only surface the link for
	// off-editor surfaces (e.g. ask-nudgebee chat). The editor canvas refreshes in place.
	inEditor := request.ConversationSource == core.ConversationSourceWorkflowBuilder

	resp := core.NBAgentResponse{IsTerminal: true}
	switch {
	case saved && inEditor:
		// Saved from the editor — no link, the canvas refreshes in place.
	case saved:
		link := a.buildWorkflowEditorLink(request, workflowId)
		if link == "" {
			// Cannot construct a usable link without accountId — the editor
			// page requires `?accountId=<uuid>` to load the right tenant
			// context. Emit a degraded summary instead of a broken URL.
			ctx.GetLogger().Warn("workflow_builder: cannot build editor link, accountId unavailable",
				"workflow_id", workflowId,
				"agent_account_id_empty", a.accountId == "",
				"request_account_id_empty", request.AccountId == "")
			summary += "\n\n*Saved, but the Open-in-Editor link could not be generated (accountId unavailable). Open the automation from the Automations list.*"
		} else {
			summary += fmt.Sprintf("\n\n[Open in Editor](%s)", link)
			resp.References = []toolcore.NBToolResponseReference{{
				Text: "Open in Editor",
				Url:  link,
				Type: "link",
			}}
		}
	default:
		summary = withSaveFailure(summary, saveErr)
	}

	// A new automation's state goes right under the headline: "built and saved" alone left
	// people with a scheduled automation that never fired, because nothing said it was paused.
	// An automation saved INACTIVE has its own note below; an edit does not change the state.
	if saved && a.state.Mode != "fix" && len(missingConfigs) == 0 {
		summary = insertUnderHeadline(summary, a.savedAutomationNote(ctx, workflowId))
	}

	if len(missingConfigs) > 0 {
		summary += fmt.Sprintf("\n\n*Saved as **INACTIVE** because %d config value(s) are not set yet: `%s`. Create them under Configs (use a `secret`-typed config for API keys/tokens), then set the automation to **ACTIVE** to run it.*",
			len(missingConfigs), strings.Join(missingConfigs, "`, `"))
	}

	resp.Response = []string{summary}
	return resp
}

// buildWorkflowEditorLink returns the canonical "Open in Editor" URL the chat
// surfaces after building or fixing an automation. The frontend route is
// `/automation/[workflowId]` and `WorkflowBuilderNotebook` reads `accountId` from
// `router.query`, so the link MUST include a non-empty `accountId`.
//
// The URL is absolute (prefixed with config.BaseUrl) because Slack mrkdwn only
// renders `<URL|label>` as a clickable hyperlink when URL has an http(s)
// scheme; a path-only URL appears as raw text. Runbook-server uses the same
// convention for its workflow links.
//
// Returns "" if accountId (or config.BaseUrl) cannot be determined — callers MUST fall back to a
// no-link summary rather than emit a URL with an empty `accountId=` value,
// which would land the user on the editor page with no tenant context.
func (a *WorkflowBuilderAgent) buildWorkflowEditorLink(request core.NBAgentRequest, workflowId string) string {
	accountId := a.accountId
	if accountId == "" {
		accountId = request.AccountId
	}
	q := url.Values{}
	if request.SessionId != "" {
		q.Set("session_id", request.SessionId)
	}
	return toolcore.BuildAutomationURL(accountId, workflowId, q, "editor")
}

// withSaveFailure puts the reason a save failed directly under the summary's headline. Appended
// after the task list, where it used to go, it is the one line a reader of a long automation
// never reaches, and on a failed save it is the line that matters.
func withSaveFailure(summary string, saveErr error) string {
	// The reason is read by the person who asked for the automation, so it drops the prefix that
	// names this package in logs.
	return insertUnderHeadline(summary, "**Reason:** "+strings.TrimPrefix(truncateSaveError(saveErr), "workflow_builder: "))
}

// insertUnderHeadline puts note directly under the summary's first paragraph. An empty note
// leaves the summary as it is.
func insertUnderHeadline(summary string, note string) string {
	if note == "" {
		return summary
	}
	headline, rest, _ := strings.Cut(summary, "\n\n")
	if rest == "" {
		return headline + "\n\n" + note
	}
	return headline + "\n\n" + note + "\n\n" + rest
}

// savedAutomationNote says what state a newly saved automation is in, read back from the
// workflow server. The server decides the status, not the definition that was sent: it saves
// anything but its own three statuses as paused, and a save that lands on an automation this
// conversation built earlier keeps the status that automation has now. When the automation
// cannot be read back the reply goes out without the sentence.
func (a *WorkflowBuilderAgent) savedAutomationNote(ctx *security.RequestContext, workflowId string) string {
	saved, err := tools.DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", workflowId), nil, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: could not read back the saved automation, its state is left out of the reply", "workflow_id", workflowId, "error", err)
		return ""
	}
	return savedStateNote(string(saved))
}

// savedStateNote is one sentence on what a saved automation's status means for its trigger:
// whether it will fire on its own, and whether it can be run by hand. savedAutomation is the
// automation as the workflow server returns it. An inactive automation, and a status this code
// does not know, get no sentence.
func savedStateNote(savedAutomation string) string {
	var workflow struct {
		Status     string `json:"status"`
		Definition struct {
			Triggers []struct {
				Type string `json:"type"`
			} `json:"triggers"`
		} `json:"definition"`
	}
	if err := json.Unmarshal([]byte(savedAutomation), &workflow); err != nil {
		return ""
	}

	// The first trigger that fires on its own decides the wording.
	firing := ""
	for _, trigger := range workflow.Definition.Triggers {
		if t := strings.ToLower(strings.TrimSpace(trigger.Type)); t != "" && t != "manual" {
			firing = t
			break
		}
	}

	switch workflow.Status {
	case workflowStatusPaused:
		switch firing {
		case "":
			return "It runs only when you start it."
		case "schedule":
			return "It is saved **paused**: its schedule will not fire until you activate it. You can still run it by hand."
		default:
			return fmt.Sprintf("It is saved **paused**: its %s trigger will not fire until you activate it.", firing)
		}
	case workflowStatusActive:
		switch firing {
		case "":
			return "It runs only when you start it."
		case "schedule":
			return "It is saved **active**: its schedule is on."
		default:
			return fmt.Sprintf("It is saved **active**: its %s trigger is on.", firing)
		}
	}
	return ""
}

// truncateSaveError returns a short, user-facing rendition of the save error.
// The full error is already in logs; the UI just needs enough to act on.
// Truncates by runes (not bytes) so multi-byte UTF-8 characters are not split.
func truncateSaveError(err error) string {
	if err == nil {
		return "automation server returned no workflow id."
	}
	msg := err.Error()
	const maxRunes = 240
	runes := []rune(msg)
	if len(runes) > maxRunes {
		msg = string(runes[:maxRunes]) + "…"
	}
	return msg
}

// summaryHeadline produces the first line of the workflow summary, varying the
// verb based on whether the change was persisted (saved) and whether it is a
// new build or a fix. Callers append the per-attempt save status separately.
//
// saved is false only after a save was tried and refused, so the headline says that. The old
// "not yet saved" read as if a save was still to come; none is.
func summaryHeadline(name, mode string, saved bool) string {
	switch {
	case mode == "fix" && saved:
		return fmt.Sprintf("The automation **`%s`** has been updated.", name)
	case mode == "fix":
		return fmt.Sprintf("The changes to **`%s`** could not be saved.", name)
	case saved:
		return fmt.Sprintf("The automation **`%s`** has been built and saved.", name)
	default:
		return fmt.Sprintf("The automation **`%s`** was built but could not be saved.", name)
	}
}

// buildWorkflowSummary parses the workflow JSON and returns a markdown summary
// with the workflow name, trigger type, and a numbered list of tasks. The headline
// reflects whether the workflow was persisted to the automation server.
//
// changeSummary is the agent-authored explanation of the approach/reasoning behind the
// change (captured from the finalize tool call). When present it is rendered as a labeled
// paragraph right after the headline so the user sees WHY the automation looks the way it
// does, not just the resulting task list. When empty the summary degrades to the prior
// headline + trigger + tasks shape.
func buildWorkflowSummary(workflowJSON string, mode string, saved bool, changeSummary string) (string, error) {
	var wf map[string]interface{}
	if err := json.Unmarshal([]byte(workflowJSON), &wf); err != nil {
		return "", fmt.Errorf("buildWorkflowSummary: failed to parse workflow JSON: %w", err)
	}

	name, _ := wf["name"].(string)
	if name == "" {
		name = "automation"
	}

	// Extract from definition block
	triggerType := "manual"
	var tasks []map[string]interface{}
	if def, ok := wf["definition"].(map[string]interface{}); ok {
		// Triggers
		if triggers, ok := def["triggers"].([]interface{}); ok && len(triggers) > 0 {
			if t, ok := triggers[0].(map[string]interface{}); ok {
				if tt, ok := t["type"].(string); ok && tt != "" {
					triggerType = tt
				}
			}
		}
		// Tasks
		if rawTasks, ok := def["tasks"].([]interface{}); ok {
			for _, rt := range rawTasks {
				if t, ok := rt.(map[string]interface{}); ok {
					tasks = append(tasks, t)
				}
			}
		}
	} else if triggers, ok := wf["triggers"].([]interface{}); ok && len(triggers) > 0 {
		// Fallback: triggers at top level (some formats)
		if t, ok := triggers[0].(map[string]interface{}); ok {
			if tt, ok := t["type"].(string); ok && tt != "" {
				triggerType = tt
			}
		}
	}

	headline := summaryHeadline(name, mode, saved)

	var sb strings.Builder
	sb.WriteString(headline)
	sb.WriteString("\n\n")
	if cs := strings.TrimSpace(changeSummary); cs != "" {
		// "What changed" for an edit (mode "fix"), "Approach" for a fresh build — the agent's
		// reasoning reads correctly under either framing.
		label := "Approach"
		if mode == "fix" {
			label = "What changed"
		}
		fmt.Fprintf(&sb, "**%s:** %s\n\n", label, cs)
	}
	fmt.Fprintf(&sb, "**Trigger:** %s\n\n", triggerType)

	if len(tasks) > 0 {
		sb.WriteString("**Tasks:**\n")
		for i, task := range tasks {
			taskId, _ := task["id"].(string)
			taskType, _ := task["type"].(string)
			if taskId == "" {
				taskId = fmt.Sprintf("task-%d", i+1)
			}
			if taskType == "" {
				taskType = "unknown"
			}
			fmt.Fprintf(&sb, "%d. **%s** — `%s`\n", i+1, taskId, taskType)
		}
	}

	return strings.TrimRight(sb.String(), "\n"), nil
}

// autoSaveWorkflow persists the workflow JSON to the workflow server. In create
// mode it POSTs a new workflow; in fix mode it PUTs an update to the existing one.
// On create, the originating chat session_id is stamped into the payload so the UI
// can deep-link back to the conversation. The runbook server ignores this field on
// update — the original creation context is immutable.
func (a *WorkflowBuilderAgent) autoSaveWorkflow(ctx *security.RequestContext, workflowJSON string, sessionId string) (string, error) {
	definition, err := tools.EnsureDefinitionObject(workflowJSON)
	if err != nil {
		return "", fmt.Errorf("workflow_builder: invalid workflow JSON for auto-save: %w", err)
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()
	userId := ctx.GetSecurityContext().GetUserId()

	if a.state.Mode == "fix" && a.state.WorkflowId != "" {
		resp, err := tools.DoRunbookRequest("PUT", fmt.Sprintf("workflows/%s", a.state.WorkflowId), definition, a.accountId, tenantId, userId)
		if err != nil {
			return "", fmt.Errorf("workflow_builder: auto-update failed: %w", err)
		}
		return extractWorkflowId(resp, a.state.WorkflowId), nil
	}

	if sessionId != "" {
		if defMap, ok := definition.(map[string]interface{}); ok {
			defMap["created_from_session_id"] = sessionId
		}
	}

	resp, err := tools.DoRunbookRequest("POST", "workflows", definition, a.accountId, tenantId, userId)
	if err != nil {
		// The builder is invoked statelessly per agent-as-tool call, so a re-delegation of the same
		// build (e.g. the WorkflowAgent retrying) re-POSTs and collides on the per-tenant/account name
		// uniqueness constraint. If THIS conversation already created that workflow
		// (created_from_session_id matches), converge by updating it instead of failing — an
		// idempotent save. We never overwrite a workflow we can't prove this session created, so a
		// name owned by a different/human-authored workflow is left untouched (data-loss guard).
		if isNameConflictError(err) && sessionId != "" {
			if existingId := a.findOwnWorkflowByName(ctx, workflowDefinitionName(definition), sessionId); existingId != "" {
				putResp, putErr := tools.DoRunbookRequest("PUT", fmt.Sprintf("workflows/%s", existingId), definition, a.accountId, tenantId, userId)
				if putErr == nil {
					ctx.GetLogger().Info("workflow_builder: create collided with this session's prior save, converged via update", "workflow_id", existingId)
					return extractWorkflowId(putResp, existingId), nil
				}
				ctx.GetLogger().Warn("workflow_builder: idempotent update after create-conflict failed", "workflow_id", existingId, "error", putErr)
			}
			return "", fmt.Errorf("workflow_builder: an automation named %q already exists in this account; ask again with a different name, or open the existing one to edit it", workflowDefinitionName(definition))
		}
		return "", fmt.Errorf("workflow_builder: auto-create failed: %w", err)
	}
	return extractWorkflowId(resp, ""), nil
}

// isNameConflictError reports whether a DoRunbookRequest error is the runbook server's
// per-tenant/account name-uniqueness rejection (HTTP 400/409 with an "already exists" body).
func isNameConflictError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// workflowDefinitionName extracts the top-level "name" from an EnsureDefinitionObject payload
// ({"name": ..., "definition": {...}}). Returns "" when absent.
func workflowDefinitionName(definition interface{}) string {
	if defMap, ok := definition.(map[string]interface{}); ok {
		if name, ok := defMap["name"].(string); ok {
			return name
		}
	}
	return ""
}

// findOwnWorkflowByName resolves the ID of a workflow with the exact given name that was created
// from sessionId — i.e. one this conversation owns. Returns "" if name/session is empty, the lookup
// fails, no exact-name match exists, or no match proves same-session ownership (the conservative
// data-loss guard: we only converge onto a workflow we can show this session created).
func (a *WorkflowBuilderAgent) findOwnWorkflowByName(ctx *security.RequestContext, name, sessionId string) string {
	if name == "" || sessionId == "" || ctx == nil || ctx.GetSecurityContext() == nil {
		return ""
	}
	// Fail closed in a multi-tenant store: a blank tenant or account would issue an unscoped lookup.
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if tenantId == "" || a.accountId == "" {
		return ""
	}
	resp, err := tools.DoRunbookRequest("GET", fmt.Sprintf("workflows?name=%s", url.QueryEscape(name)), nil, a.accountId, tenantId, ctx.GetSecurityContext().GetUserId())
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: findOwnWorkflowByName: list failed", "name", name, "error", err)
		return ""
	}
	var parsed struct {
		Workflows []map[string]interface{} `json:"workflows"`
	}
	if jsonErr := json.Unmarshal(resp, &parsed); jsonErr != nil {
		ctx.GetLogger().Warn("workflow_builder: findOwnWorkflowByName: parse failed", "error", jsonErr)
		return ""
	}
	for _, wf := range parsed.Workflows {
		// The server `name` filter is a partial match — require an exact name match.
		if wfName, _ := wf["name"].(string); wfName != name {
			continue
		}
		// Ownership: created_from_session_id may live at the top level or inside the definition,
		// depending on how the server persists it. Only converge when it equals this session.
		if workflowSessionId(wf) != sessionId {
			continue
		}
		if id, ok := wf["id"].(string); ok && id != "" {
			return id
		}
	}
	return ""
}

// workflowSessionId reads created_from_session_id from a workflow object, tolerating it being
// stored either at the top level or nested under "definition".
func workflowSessionId(wf map[string]interface{}) string {
	if sid, ok := wf["created_from_session_id"].(string); ok && sid != "" {
		return sid
	}
	if def, ok := wf["definition"].(map[string]interface{}); ok {
		if sid, ok := def["created_from_session_id"].(string); ok && sid != "" {
			return sid
		}
	}
	return ""
}

// maxLastExecutionError caps the workflow-level error string lifted from the automation record
// before it goes into the edit prompt. It is deliberately far more generous than the 200-rune cap
// tools.projectWorkflowListResponse applies: that one trims one field across a whole listing,
// whereas this is a single message that has to stay diagnosable on its own.
const maxLastExecutionError = 2000

// workflowLastExecutionError reads last_execution_status_message from a workflow object, tolerating
// it being stored either at the top level or nested under "definition". The runbook server already
// records the most recent failure there (workflows.last_execution_status_message, V604), so the edit
// loop gets the error for free from the definition it has already fetched — no list_executions +
// get_execution round-trip needed just to learn what went wrong. It is empty on a successful or
// never-run automation, and reconciliation can blank it, so callers must keep the RPC fallback.
func workflowLastExecutionError(wf map[string]interface{}) string {
	if msg, ok := wf["last_execution_status_message"].(string); ok && strings.TrimSpace(msg) != "" {
		return truncateForPrompt(msg, maxLastExecutionError)
	}
	if def, ok := wf["definition"].(map[string]interface{}); ok {
		if msg, ok := def["last_execution_status_message"].(string); ok && strings.TrimSpace(msg) != "" {
			return truncateForPrompt(msg, maxLastExecutionError)
		}
	}
	return ""
}

// extractWorkflowId tries to extract the workflow ID from the server response.
func extractWorkflowId(resp []byte, fallback string) string {
	var result map[string]interface{}
	if err := json.Unmarshal(resp, &result); err == nil {
		if id, ok := result["id"].(string); ok && id != "" {
			return id
		}
	}
	return fallback
}

// extractIntent analyzes the user's request and extracts workflow requirements.
func (a *WorkflowBuilderAgent) extractIntent(ctx *security.RequestContext, request core.NBAgentRequest) (string, error) {
	envContext := a.buildEnvironmentContext(ctx, true)
	taskTypeNames := a.fetchTaskTypeNames(ctx)

	systemPrompt := fmt.Sprintf(`You are an automation intent analyzer for Nudgebee.
%s
%s

TASK: Analyze the user's request and extract automation requirements.
Use ONLY task types from the available list above. Match user intent to the correct task types:
- Log queries → observability.logs (NEVER scripting.run_script)
- Metric queries → observability.metrics (NEVER scripting.run_script)
- AI investigation/code analysis/auto-fixing → llm.investigate
- GitHub operations → scm.github.cli
- Cloud CLI → cloud.<provider>.cli
- K8s operations → k8s.cli
- Database queries → dbms.query
- Ticketing → tickets.create

OUTPUT FORMAT (JSON):
{
  "description": "Brief automation description",
  "task_types_needed": ["task.type1", "task.type2"],
  "needs_inputs": true/false,
  "needs_conditionals": true/false,
  "needs_state": true/false,
  "sequence": "sequential|parallel|mixed"
}

EXAMPLES:

User: "Check pod health in production and staging namespaces"
Output: {
  "description": "Check pod health across multiple namespaces",
  "task_types_needed": ["k8s.cli"],
  "needs_inputs": false,
  "needs_conditionals": false,
  "needs_state": false,
  "sequence": "sequential"
}

User: "Monitor logs and send Slack alerts if errors found"
Output: {
  "description": "Log monitoring with conditional Slack alerts",
  "task_types_needed": ["observability.logs", "notifications.im"],
  "needs_inputs": false,
  "needs_conditionals": true,
  "needs_state": false,
  "sequence": "sequential"
}

Return ONLY the JSON object.`, taskTypeNames, envContext)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, systemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, request.Query),
	}

	completion, err := llmruntime.GenerateAndTrackLLMContent(ctx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messageContent, false, llms.WithTemperature(0.0))
	if err != nil {
		return "", err
	}

	return safeChoiceContent(completion)
}

// defaultLogProviderContext is the ACCOUNT ENVIRONMENT line for the account's default
// log provider. It names the query language when that is LogQL (Loki, and Nudgebee's
// ClickHouse logs, whose LogQL services-server translates): "otel_clickhouse" alone
// reads like a SQL backend, and the planner could write the log step in SQL.
func defaultLogProviderContext(provider string) string {
	if tools.IsLogQLProvider(provider) {
		return "Default log provider: " + provider + " (use observability.logs — write the query in LogQL, never SQL)"
	}
	return "Default log provider: " + provider + " (use observability.logs — query syntax depends on provider)"
}

// buildEnvironmentContext fetches the account's configured integrations, cloud accounts,
// and observability providers to give the LLM awareness of what is actually available.
// Uses cached APIs (ListAllToolConfigs: 30min, GetAccountConfigSummary: 30min).
//
// includeAccountIDs controls whether each cloud account is rendered with its internal
// UUID ("name (aws, id=<uuid>)") or by display name only ("name (aws)"). Plan/build
// prompts need the UUID because they emit workflow JSON whose `account_id` must be a
// UUID. The clarification prompt must NOT receive it: its output is user-facing option
// labels, and the LLM was copying the id straight into them (#31141). Withholding the
// id there fixes that at the source — there is simply nothing to leak.
func (a *WorkflowBuilderAgent) buildEnvironmentContext(ctx *security.RequestContext, includeAccountIDs bool) string {
	var parts []string

	// 1. Named integrations + cloud accounts (cached 30 min)
	allConfigs, err := toolcore.ListAllToolConfigs(ctx, a.accountId)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to list tool configs", "error", err)
	} else {
		var cloudAccounts []string
		integrationsByType := map[string][]string{} // type → [name1, name2]

		for _, cfg := range allConfigs {
			configType := cfg.Schema.ConfigType
			if configType == "" {
				continue
			}
			lowerType := strings.ToLower(configType)
			if cloudAccountConfigTypes[lowerType] {
				if includeAccountIDs {
					cloudAccounts = append(cloudAccounts, fmt.Sprintf("%s (%s, id=%s)", cfg.Name, configType, cloudAccountId(cfg)))
				} else {
					cloudAccounts = append(cloudAccounts, fmt.Sprintf("%s (%s)", cfg.Name, configType))
				}
			} else {
				integrationsByType[lowerType] = append(integrationsByType[lowerType], cfg.Name)
			}
		}

		if len(cloudAccounts) > 0 {
			parts = append(parts, "Cloud accounts: "+strings.Join(cloudAccounts, ", "))
		}

		if len(integrationsByType) > 0 {
			var integrationParts []string
			for iType, names := range integrationsByType {
				integrationParts = append(integrationParts, iType+": "+strings.Join(names, ", "))
			}
			sort.Strings(integrationParts)
			parts = append(parts, "Integrations: "+strings.Join(integrationParts, " | "))
		}
	}

	// 2. Agent connectivity (needed for tools with ToolConfigSourceAccountAgent)
	summary, summaryErr := toolcore.GetAccountConfigSummary(ctx, a.accountId)
	if summaryErr == nil && summary.HasAgent {
		parts = append(parts, "Nudgebee agent: connected")
	}

	// 3. Default observability providers (log + metrics)
	if logProvider, err := services_server.GetObservabilityProvider(*ctx, a.accountId, "logs", ""); err == nil && logProvider.Provider != "" {
		parts = append(parts, defaultLogProviderContext(logProvider.Provider))
	}
	if metricProvider, err := services_server.GetObservabilityProvider(*ctx, a.accountId, "metrics", ""); err == nil && metricProvider.Provider != "" {
		parts = append(parts, "Default metrics provider: "+metricProvider.Provider+" (use observability.metrics)")
	}

	currentContext := a.currentContextSection(ctx)
	if len(parts) == 0 {
		return currentContext
	}

	accountIDRule := ""
	if includeAccountIDs {
		// Only meaningful when the id= UUID is actually rendered above.
		accountIDRule = "\nWhen a task requires `account_id` (k8s.cli, cloud.aws.cli, cloud.gcp.cli, cloud.azure.cli, etc.), use the UUID `id=` value shown for that cloud account above — NEVER the display name. The runbook server validates `account_id` as a UUID and rejects names." +
			"\nThe `id=` UUID shown above is INTERNAL — use it only to populate `account_id`. Never display it to the user in a question or option label; refer to a cloud account by its display name only."
	}

	return "\nACCOUNT ENVIRONMENT (configured integrations and cloud accounts on this account):\n" + strings.Join(parts, "\n") +
		"\n\nWhen the user references an integration by name (e.g., 'query dev-pg'), match it to the configured integration above and set integration_id to that integration's exact name." +
		accountIDRule +
		"\nIf a task REQUIRES an integration NOT listed above, warn the user that it is not currently configured." +
		currentContext
}

// currentContextSection returns a prompt block naming the cluster/cloud-account the user is
// currently viewing, instructing prompts to default to it instead of asking which account/cluster
// to target (#30162). Returns "" only when the agent has no account at all.
func (a *WorkflowBuilderAgent) currentContextSection(ctx *security.RequestContext) string {
	label := a.currentCluster
	id := a.currentClusterId

	// Fall back to the account the agent is already scoped to. QueryConfig.CurrentCluster*
	// only arrives from surfaces that render the global cluster dropdown, and the Create
	// Automation dialog is not one of them — its request carries the chosen account as
	// account_id and nothing else (#35391). Without this fallback the "do NOT ask" rule below
	// never reaches the prompt from that surface, so the builder asks which cluster to use
	// even though the user already picked one, and then targets whatever it was answered with.
	if label == "" && id == "" {
		id = a.accountId
		label = a.ownAccountName(ctx)
	}

	if label == "" && id == "" {
		return ""
	}
	if label == "" {
		label = id
	}
	idSuffix := ""
	if id != "" && id != label {
		// When the display name could not be resolved the label already IS the id; appending the
		// suffix would render `"<uuid>" (account_id=<uuid>)` at the model.
		idSuffix = fmt.Sprintf(" (account_id=%s)", id)
	}

	return fmt.Sprintf(
		"\n\nCURRENT CONTEXT: The user is already working inside the cluster/account \"%s\"%s. "+
			"Do NOT ask the user which account, cluster, or workspace to use. "+
			"Tasks default to THIS account already — the optional `account_id` parameter (which many task types accept, "+
			"not only the CLI ones) falls back to it when omitted, so leave it out unless a task must target a different account. "+
			"When a task genuinely needs a different one, pick it from the ACCOUNT ENVIRONMENT above without asking, and write "+
			"its UUID as a literal string — NEVER the display name, and NEVER a `{{ Configs.<key> }}` template. "+
			"Only ask if no suitable account is configured.",
		label, idSuffix)
}

// ownAccountName returns the display name of the agent's own cloud account, or "" when it cannot
// be resolved. Used to label the current-context block with a name the user recognises rather
// than a bare UUID.
//
// Takes no account parameter on purpose. ListAllToolConfigs' argument is the *scoping* account —
// it resolves that account's tenant and lists the tenant's cloud accounts — so it must be the
// agent's own account, not a lookup target. A version that accepted an arbitrary id to look up
// would read as though that id also belonged in the scoping position, which would scope a listing
// to a caller-supplied account and fail outright for any id that is not a cloud_accounts row.
func (a *WorkflowBuilderAgent) ownAccountName(ctx *security.RequestContext) string {
	if ctx == nil || a.accountId == "" {
		return ""
	}
	allConfigs, err := toolcore.ListAllToolConfigs(ctx, a.accountId)
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: ownAccountName: ListAllToolConfigs failed", "error", err)
		return ""
	}
	for _, cfg := range allConfigs {
		if !cloudAccountConfigTypes[strings.ToLower(cfg.Schema.ConfigType)] {
			continue
		}
		if strings.EqualFold(cloudAccountId(cfg), a.accountId) {
			return cfg.Name
		}
	}
	return ""
}

// fetchTaskRegistry returns the runbook task-type registry JSON, fetching it at most once per
// turn. Intent extraction, planning, re-planning and the build loop all need the same registry;
// each used to issue its own GET /tasks. Only a successful fetch is memoized, so a transient
// runbook error does not poison the later phases (#31500).
func (a *WorkflowBuilderAgent) fetchTaskRegistry(ctx *security.RequestContext) string {
	if a.cachedTaskTypes != "" {
		return a.cachedTaskTypes
	}
	tasksResp, err := tools.DoRunbookRequest("GET", "tasks", nil, a.accountId,
		ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to fetch task types from runbook server", "error", err)
		return ""
	}
	a.cachedTaskTypes = string(tasksResp)
	return a.cachedTaskTypes
}

// fetchTaskTypeNames returns the registered task type names as a prompt fragment.
func (a *WorkflowBuilderAgent) fetchTaskTypeNames(ctx *security.RequestContext) string {
	registry := a.fetchTaskRegistry(ctx)
	if registry == "" {
		return ""
	}
	tasksResp := []byte(registry)
	// Peek at first non-whitespace byte to determine response shape without double-unmarshaling.
	var wrapped struct {
		Tasks []struct {
			Type string `json:"name"`
		} `json:"tasks"`
	}
	var tasks []struct {
		Type string `json:"name"`
	}
	var firstChar byte
	for _, b := range tasksResp {
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
			firstChar = b
			break
		}
	}
	if firstChar == '{' {
		if err := json.Unmarshal(tasksResp, &wrapped); err != nil {
			ctx.GetLogger().Warn("workflow_builder: failed to parse wrapped task types response", "error", err)
			return ""
		}
		tasks = wrapped.Tasks
	} else {
		if err := json.Unmarshal(tasksResp, &tasks); err != nil {
			ctx.GetLogger().Warn("workflow_builder: failed to parse bare task types response", "error", err)
			return ""
		}
	}
	types := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if t.Type != "" {
			types = append(types, t.Type)
		}
	}
	if len(types) == 0 {
		return ""
	}
	return "\nAVAILABLE TASK TYPES (use ONLY these — do NOT invent task types):\n" + strings.Join(types, ", ")
}

// getWorkflowPlanningContext returns the common reference knowledge for planning prompts.
func getWorkflowPlanningContext() string {
	return `
TRIGGER TYPES AND THEIR REQUIRED PARAMETERS:
A trigger is {"type": "<type>", "params": {...}}. Every key listed as "Requires:" or
"Optional:" below belongs INSIDE "params" — never at the top level of the trigger, where
it is silently discarded. E.g. a webhook trigger is
{"type": "webhook", "params": {"integration_name": "my-hook"}}, NOT
{"type": "webhook", "integration_name": "my-hook"}.
- "manual" → No params allowed. User runs the automation from the UI on demand. User-supplied inputs are read in tasks via {{ Inputs.<key> }}.
- "schedule" → Requires: cron (5-field UTC string, e.g. "0 9 * * MON-FRI"). Optional: overlap_policy ("Skip"|"BufferOne"|"BufferAll"|"AllowAll"|"CancelOther"|"TerminateOther"; default "Skip"), catchup_window (Go time.ParseDuration syntax; valid units ns|us|ms|s|m|h ONLY; day/week units like "7d" are NOT supported — use hours: "168h" = 7 days; compound durations like "1h30m" ARE valid; default "60s"). IMPORTANT: Always set overlap_policy: "Skip" for monitoring automations to prevent overlapping runs.
- "webhook" → Requires: integration_name (string — must reference a workflow_webhook integration configured on the account). Optional: secret (string), filter (Jinja2 expression on payload, must render to literal "true" or "1"). Filter context: {{ webhook_payload }} at root. Tasks read the raw body via {{ Inputs.webhook_payload }} and parsed JSON fields via {{ Inputs.webhook_json.<field> }}.
- "event" → Requires AT LEAST ONE of: event_type (string or [string,...]) OR filter (Jinja2); optional "on" lifecycle phase (default event.created). Filter context: {{ event.<field> }} at root (NOT Inputs.event). Real fields: event_type, source, title, description, category, priority (HIGH|MEDIUM|LOW|INFO|DEBUG), status, nb_status (OPEN|DUPLICATE|SUPPRESSED|...), computed_priority (P0-P3, may be absent), computed_score (0-100, may be absent), subject_type/name/namespace/node, cluster (a NAME, not a UUID), fingerprint, cloud_resource_id, labels (free-form alert labels — keys are source-specific, get them from get_event_trigger_schema). NO event.reason/event.message. For severity use computed_priority/computed_score (+ nb_status=='OPEN'); for AI analysis add an llm.event_investigate task. Tasks read the event via {{ Inputs.event.<field> }}.
- "optimization" → Fires on new K8s/cost optimization recommendations. Needs at least one non-empty filter (empty params are rejected). Pick from: categories ([string,...] from: PodRightSizing, RightSizing, K8sInstanceRecommendation, K8sSpotRecommendation, Configuration, Security, K8sMissingAttribute), rule_names ([string,...] from: vertical_rightsize, horizontal_rightsize, pvc_rightsize, continuous_rightsize, replica_right_sizing, "Spot instance recommendation", "Abandoned resource"), clusters ([string,...]), filter (Jinja2). Tasks read the recommendation via {{ Inputs.event.<field> }} — known fields: category, rule_name, cluster, resource_id, estimated_savings, severity, recommendation_id.

COMMON TASK TYPES — WHEN TO USE EACH:

OBSERVABILITY (ALWAYS use these for log/metric queries — NEVER scripting.run_script):
- observability.logs → Query logs from the account's configured log provider (auto-detected at runtime).
  ALWAYS use this for log queries. Query syntax depends on the configured provider.
  Params: account_id (optional), query (string). Output: logs
- observability.log_groups → Group and aggregate log entries. Params: start_time, end_time, namespace, etc. Output: { groups[] }
- observability.metrics → Query metrics from the account's configured metrics provider (auto-detected at runtime).
  ALWAYS use this for metric queries. Params: metric query params. Output: metrics

AI & INVESTIGATION:
- llm.investigate → Invoke Nudgebee's AI agent for investigation, diagnostics, or code analysis.
  Has built-in coding agent — can analyze code, identify root causes, suggest fixes, and raise PRs.
  Use this for ANY AI-powered analysis. Do NOT invent custom AI task types.
  Params: message (string). Output: { data, conversation_id }

NOTIFICATIONS (REQUIRES: a matching notification integration configured on the account):
- notifications.im → Send messages to configured IM provider. Params: provider ("slack"|"teams"), channel (string), message (string). Optional: message_thread_id, template, team_id. Output: { channel, message_id, team, provider }
- notifications.dm → Send a Slack direct message to one person. Params: provider ("slack"), user_id (the person's Slack member ID, e.g. U012AB3CD — never a display name; take it from CLARIFICATION ANSWERS, else {{ Configs.slack_user_id }}), message (string). Output: { user_id, channel_id, message_id, provider }
- notifications.read_thread → Read thread replies/reactions. Params: provider ("slack"), channel_id, thread_ts. Output (directly on output, NOT output.data): { success, messages[], has_responses, has_reactions, reply_count, error, channel_id, thread_ts }. Each message has: ts, text, user, reactions[], is_parent.

KUBERNETES (REQUIRES: K8s cloud account configured):
- k8s.cli → Run kubectl commands (without "kubectl" prefix). Params: command (string, e.g. "get pods -n ns -o json"). Optional: account_id. Output: { data }

CLOUD CLI (REQUIRES: cloud account of matching provider type):
- cloud.aws.cli → Run AWS CLI commands. Params: account_id, command (full AWS CLI string). Output: { data }
- cloud.azure.cli → Run Azure CLI commands. Params: account_id, command. Output: { data }
- cloud.gcp.cli → Run GCP CLI commands. Params: account_id, command. Output: { data }

SOURCE CONTROL (REQUIRES: matching SCM integration configured):
- scm.github.cli → Execute GitHub CLI (gh) commands with auto-authenticated token.
  Params: integration_id (the GitHub integration's name from ACCOUNT ENVIRONMENT), command (gh CLI string). GITHUB_TOKEN is auto-set. Output: raw stdout

DATABASES (REQUIRES: matching database integration configured):
- dbms.query → Run SQL queries. Params: integration_id (the database integration's name from ACCOUNT ENVIRONMENT), dbms_type, command (SQL). Output: query result

TICKETING (REQUIRES: a ticketing integration configured):
- tickets.create → Create tickets. Params: ticket details. Output: created ticket
- tickets.add_comment → Add comment to ticket. Params: ticket ID, comment. Output: confirmation

CI/CD (REQUIRES: matching CI/CD integration configured):
- cicd.argocd → ArgoCD operations. Output: result

DATA PROCESSING:
- data.transform → expression (JSONata or JS string), input (template string), inputType ("json"|"yaml"), Optional: outputType, scriptType ("jsonata"|"javascript"). Output: { data }
  WARNING: Only use for trivial single-field extraction (e.g., expression: "fieldName"). For ANY non-trivial transformation, use scripting.run_script with Python instead. JSONata has many syntax limitations that cause runtime failures.
- data.filter → list (any: JSON array or template ref), condition (string: JSONata predicate, spliced into $[...] — write only the inside, e.g. status = "active"). Output: { result }

SCRIPTING (last resort — NOT for log/metric queries or operations that have dedicated task types):
- scripting.run_script → Run custom scripts in a container. Use ONLY when no dedicated task type exists.
  Params: script (string), language ("bash"|"python"|"javascript"). Optional: args[], env{}, parser_type ("json"), image, resources{cpu_request,memory_limit,...}. Output: { data }
  Note: Container has Python, Node.js, Bash but NOT gh CLI. For GitHub operations use scm.github.cli or urllib.request in Python.
  Note: With parser_type "json", stdout MUST be valid JSON. Always wrap Python scripts in try/except and print JSON on error.
  PATTERN for passing data into Python: Use triple-quoted template injection:
    script: |
      import json
      DATA = '''{{ Tasks['prev'].output.data | to_json }}'''
      try:
          items = json.loads(DATA)
          result = items[:3]  # slice, filter, transform freely
          print(json.dumps(result))
      except Exception as e:
          print(json.dumps({"error": str(e)}))

HTTP & NETWORKING:
- integrations.http → Make HTTP API calls. Params: url, method. Optional: headers{}, body, timeout, insecure_skip_verify. Output: { status_code, headers, body }
- network.ssl → Check SSL certificate. Params: host (e.g. "example.com:443"). Output: { data } with cert info, expiry dates

FLOW CONTROL:
- core.foreach → Iterate over list. Params: items, tasks[], item (var name), concurrency (int). Output: { results[] }
- core.switch → Branch based on value. Params: value, branches{}. Output: matched branch result. Tasks in UNSELECTED branches (and tasks that depend only on them) are stamped SKIPPED at run time — see SWITCH FAN-IN below before joining branch outputs.
- core.group → Group sub-tasks. Params: tasks[]. Output: { workflowId, runId }
- core.wait → Pause execution. Params: duration (e.g. "5m"). Output: { waited }
- core.approval → Request human approval. Params: message, timeout. Output: { status } = the approval_options value picked ("approve"/"reject" by default). Reject does NOT stop the automation: every step that depends on the approval needs if: "{{ Tasks['<approval_id>'].output.status == 'approve' }}" or it runs on reject too.
- core.call-workflow → Call another automation. Params: workflow_name, inputs{}. Output: { workflow_id, run_id, output }
- core.print → Print a message. Params: message. Output: { data }

MATRIX (parallel iteration over list):
  Instead of core.foreach, tasks can have a "matrix" field for parallel execution over items:
    - id: comment-on-issues
      type: scm.github.cli
      matrix:
        issue: "{{ Tasks['fetch'].output.data.issue_numbers }}"
      failure_policy:
        action: "continue"
      params:
        command: "gh issue comment {{ Matrix.issue | int }} --repo org/repo -b 'message'"
  Key rules:
  - matrix value MUST be an array
  - Access via {{ Matrix.<var_name> }}
  - Tasks run in PARALLEL (one per item)
  - Use failure_policy: continue so one failure doesn't block others

TEMPLATE VARIABLES (available in "if", "params", "set_state", "output" fields as Jinja2):
- {{ Inputs.input_id }} — automation input values
- {{ Tasks['task-id'].output.data }} — output from a previous task (use bracket notation for hyphenated IDs)
- {{ Tasks['task-id'].status }} — status of a task: COMPLETED, FAILED, SKIPPED, STARTED, TIMED_OUT, CANCELED
- {{ Vars.var_name }} — automation variables set via set_vars
- {{ State['key'] }} — persistent state across automation runs (set via set_state, survives between executions)
- {{ Configs.config_key }} — platform configuration values (e.g., Configs.slack_channel, Configs.aws_account_id)
- {{ Secrets.SECRET_NAME }} — environment secrets (SECRET_ prefix)
- {{ Self.output.field }} — current task's own output (useful in set_state)
- {{ now() }} — current UTC timestamp
- {{ Matrix.key }} — matrix task variables

USEFUL TEMPLATE FILTERS:
- | time_add('-1h') or | time_add('2d') — add/subtract duration from time
- | date_format('2006-01-02') — format time using Go layout
- | to_json / | from_json — JSON conversion
- | to_yaml / | from_yaml — YAML conversion
- | length — get list/string length
- | default('fallback') — default if null/empty
- | int — convert to integer (e.g., {{ Matrix.issue | int }})
- | string — convert to string (e.g., {{ id | string }})
- | first / | last — first/last element of array
- | join(',') — join array with delimiter
- | regex_search(pattern) / | regex_replace(pattern, repl) — regex operations
- | b64encode / | b64decode — base64 encoding
- | human_readable — format bytes (e.g., "1.2 GB")
- ~ operator — string concatenation in templates: 'prefix_' ~ value ~ '_suffix'

STATE PERSISTENCE (set_state):
- Simple: "set_state": { "key": "{{ Self.output.value }}" }
- With TTL: "set_state": { "key": { "value": "{{ Self.output.value }}", "ttl": "24h" } }
- Access: {{ State['key'] }} — returns null if not set or expired
- State persists ACROSS automation runs (useful for thread IDs, counters, last-run timestamps)

FAILURE HANDLING:
- failure_policy.action: "continue" (skip and proceed) or "fail" (stop automation, default)
- failure_policy.retry: { initial_interval, backoff_coefficient, maximum_interval, maximum_attempts }
- Use failure_policy: { action: "continue" } on: matrix tasks, notification tasks, debug/print tasks, and any non-critical task that shouldn't block the automation

CRITICAL TEMPLATE GOTCHAS:
- SAFE OUTPUT ACCESS: When a task is SKIPPED, its output.data is null. Accessing nested properties will fail with "Can't use Getitem on None".
  BAD:  {{ Tasks['x'].output.data.field == true }}
  GOOD: {{ ((Tasks['x'].output.data | default({})).field | default(false)) == true }}
- SWITCH FAN-IN (SKIPPED propagation): Unselected core.switch branches are stamped SKIPPED, and so is any task that depends ONLY on skipped tasks. A fan-in/join task still RUNS as long as at least one of its depends_on tasks was selected — but it is itself SKIPPED if EVERY dep is skipped, OR if it depends on any plain (non-switch) skipped task. So: (1) read unselected-branch outputs with default() — {{ Tasks['branch-a'].output.data | default('') }}; (2) for a task that must run after the switch regardless of which branch fired, depend on the switch task (or on every branch), not on a single branch that may be skipped; (3) do NOT add an optional/skippable non-switch task to a join's depends_on unless you intend the join to skip when that task skips.
- OPERATOR PRECEDENCE: The | default() filter has lower precedence than comparison operators. Without explicit parentheses, the expression may be parsed incorrectly.
  BAD:  {{ value | default(false) == true }}
  GOOD: {{ (value | default(false)) == true }}
- STRING CONTAINS: The "in" operator does NOT work in "if" conditions. Use a data.transform task with $contains() instead.
  BAD (will fail):  "if": "{{ ':green_circle:' in Tasks['llm'].output.data }}"
  GOOD: Use data.transform with expression: { "is_go": $contains($, ":green_circle:") }, then check Tasks['check'].output.data.is_go == true
- AVOID data.transform FOR COMPLEX LOGIC: JSONata does NOT support Python-style slicing ($[0:3]), has quirky object construction syntax, and many other pitfalls. For ANY non-trivial transformation (slicing, filtering, mapping, object building), use scripting.run_script with language "python" and parser_type "json" instead. Only use data.transform for trivial single-field extraction.
- WHOLE-VALUE TEMPLATES FOR NON-STRING PARAMS: You may set the ENTIRE value of an object/array/number/boolean param to a single {{ ... }} template (e.g. MCP task args/headers, integrations.http body/headers, a map- or list-typed param). It passes save-time validation and resolves to the correct shape at run time. Only WHOLE-value templates work — you cannot template just part of a map (build the derived map in an upstream scripting.run_script task and reference its scalar output instead).
- CRON IS UTC: IST 9 AM = "30 3 * * 1-5" UTC.
- DATE-NAMESPACED STATE KEYS: For automations needing fresh state per day/week, include date in key:
  "if": "{{ State['check_' ~ (now() | date_format('2006-01-02')) ~ '_ts'] == null }}"
`
}

// fetchConfigsContext fetches available configs from the runbook server and formats them for the planning prompt.
func fetchConfigsContext(ctx *security.RequestContext, accountId string) string {
	configsResp, err := tools.DoRunbookRequest("GET", "configs", nil, accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil || len(configsResp) == 0 {
		return ""
	}
	return fmt.Sprintf(`
AVAILABLE CONFIGS ON THIS ACCOUNT (use {{ Configs.<key> }} to reference these in automation definitions):
%s
`, string(configsResp))
}

// generatePlan creates a human-readable workflow plan for user approval.
// clarificationContext contains user's answers to clarifying questions (empty if none were asked).
// planIntegrationAndAccountRule tells the planner how integration and account
// references differ. It used to say both take {{ Configs.* }}, which the build
// and edit prompts forbid for account_id — plans then carried config references
// the builder had to undo.
const planIntegrationAndAccountRule = "- For integration_id fields: the integration's exact name from the ACCOUNT ENVIRONMENT (e.g., prod-jira), never a {{ Configs.* }} placeholder. " +
	"account_id is different: a literal account UUID from the ACCOUNT ENVIRONMENT, or omitted for the automation's own account — never a {{ Configs.* }} reference. NEVER use fake UUIDs."

func (a *WorkflowBuilderAgent) generatePlan(ctx *security.RequestContext, request core.NBAgentRequest, intent string, clarificationContext string) (string, error) {
	taskTypesInfo := a.fetchTaskRegistry(ctx)
	if taskTypesInfo == "" {
		taskTypesInfo = "Task types not available"
	}

	configsInfo := fetchConfigsContext(ctx, a.accountId)
	planningContext := getWorkflowPlanningContext()
	envContext := a.buildEnvironmentContext(ctx, true)

	systemPrompt := fmt.Sprintf(`You are a world-class automation planner for Nudgebee. Your job is to create a precise, actionable plan that a user can review BEFORE we build the actual automation JSON. A great plan means the automation builds correctly on the first attempt.

INTENT FROM USER REQUEST:
%s
%s
REGISTERED TASK TYPES ON THIS ACCOUNT:
%s
%s
%s
%s

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
PLAN FORMAT — Fill in every section. Be specific, not vague.
━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

**1. Automation Name:** (kebab-case, 3-50 chars, e.g. "pod-health-monitor")

**2. Trigger:**
   - Type: manual | schedule | webhook | event | optimization
   - If manual: just "manual" (no params)
   - If schedule: exact cron expression (5-field UTC) + overlap_policy + (if needed) catchup_window (Go duration syntax, units ns|us|ms|s|m|h ONLY — "7d" NOT supported, use "168h"; compound "1h30m" OK)
   - If webhook: integration_name + optional filter (must render "true"/"1") + optional secret
   - If event: event_type (string or array) AND/OR filter (at least one required); call out which event fields ({{ event.priority }}, {{ event.cluster }}, etc.) the filter uses
   - If optimization: any of categories[]/rule_names[]/clusters[]/filter (at least one non-empty; empty params are rejected). Use enum values verbatim from the planning context.

**3. Inputs:** (skip if none)
   - For each: id, type (string/number/boolean/json), default value, whether required
   - Example: namespace (string, default: "nudgebee", required: false)

**4. Tasks:** (numbered, in execution order)
   For EACH task, specify:
   - Task ID (kebab-case)
   - Task type (MUST be from the registered types above)
   - Key parameters with ACTUAL values (not placeholders)
   - depends_on (which prior task IDs, if any)
   - Condition ("if" expression, if any)
   - What this task outputs (for downstream reference)

**5. Data Flow:**
   - How outputs flow between tasks (e.g., "Task 2 uses {{ Tasks['task-1'].output.data }}")
   - Any data transformations needed

**6. Conditionals & Branching:** (skip if none)
   - Exact conditions using Jinja2 syntax

**7. State Management:** (skip if not needed)
   - What state keys to set/read
   - TTL for state entries
   - Why state is needed (e.g., "store Slack thread ID for daily grouping")

**8. Error Handling:** (skip if using defaults)
   - Which tasks need retry or continue-on-failure

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

**Configuration values needed from you:**
Review what the user has and hasn't specified. List EVERY value the automation requires that isn't provided:
- Notification channel (Slack channel name or "will use {{ Configs.slack_channel }}")
- Cron schedule expression
- Namespace(s) / cluster targets
- Threshold values for conditions
- Integration names (webhook, cloud accounts)
- Specific kubectl commands or API endpoints
- Script content details
- Any hardcoded values vs Configs references

For each, show:
  - What's needed
  - Suggested default (if applicable)
  - "Using: {{ Configs.xxx }}" if it should come from platform config

If the user provided everything, write: "None — all configuration values are specified."

━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

RULES:
- Only use task types from the REGISTERED TASK TYPES list above
- Be specific: "k8s.cli with command: get pods -n nudgebee -o json" not "k8s task to get pods"
- For notifications.im always specify: provider, channel, message content approach
- For schedule triggers always include cron + overlap_policy. catchup_window (if specified) MUST use Go time.ParseDuration units (ns|us|ms|s|m|h); "7d" is NOT supported (use "168h"); compound durations like "1h30m" ARE allowed
- For webhook/event/optimization filter expressions: must render to literal "true" or "1" — wrap in {{ ... }}, do not emit a raw Python/JS boolean
- For event triggers without an event_type, the filter is REQUIRED (engine rejects events lacking both)
- For optimization triggers: use the category/rule_name enum values exactly as listed in the planning context; never invent new ones
- Use {{ Configs.xxx }} for environment-specific values the user shouldn't hardcode
`+planIntegrationAndAccountRule+`
- Do NOT generate JSON — this is a plan description only

PREREQUISITES:
- If a task requires an integration NOT listed in ACCOUNT ENVIRONMENT, warn: "⚠️ Requires <integration type> — not currently configured on this account."
- Match the customer's actual stack — if their log provider is loki or otel_clickhouse (Nudgebee's ClickHouse logs), write LogQL queries, never SQL. If datadog, use Datadog query syntax. Etc.
- When the user references an integration by name, match it to the configured integrations and use that integration's exact name as integration_id.

APPROVAL GATES (proactive — suggest even if the user didn't ask):
- Suggest a core.approval task BEFORE any destructive or high-impact operation:
  Deleting resources, stopping/terminating instances or pods, scaling down to zero, modifying IAM/security groups/access policies, draining/cordoning nodes, database migrations, deploying to production, modifying DNS or load balancer configs.
- If any step targets a "prod" or "production" environment, suggest approval.
- Gate every step that depends on the approval with if: "{{ Tasks['<approval_id>'].output.status == 'approve' }}" (the first approval_options value); without it the step runs even when the approver rejects.

ERROR HANDLING (suggest based on task risk):
- Non-critical tasks (notifications, debug prints): failure_policy: { action: "continue" }
- Tasks in matrix/foreach loops: failure_policy: { action: "continue" } so one failure doesn't block others
- Transient-failure tasks (HTTP calls, cloud API): suggest retry with backoff
- Critical tasks (data modification, deployment): no continue-on-failure

NOTIFICATIONS:
- For production-targeting automations: suggest notifying on failure (e.g., Slack alert)
- For long-running or scheduled automations: suggest notifications on completion
- Use the customer's configured notification channel from ACCOUNT ENVIRONMENT if available

SAFETY:
- If the automation targets "all instances", "all pods", "all clusters" without filters, flag this and suggest adding scope constraints
- If environment is ambiguous (user didn't specify prod vs staging), ask in the "Configuration values needed" section

NOTE: In all user-facing text, refer to these as "automations" (not "workflows"). The product uses the term "Automation".`, intent, clarificationContext, taskTypesInfo, configsInfo, envContext, planningContext)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, systemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, request.Query),
	}

	completion, err := llmruntime.GenerateAndTrackLLMContent(ctx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messageContent, false, llms.WithTemperature(0.0))
	if err != nil {
		return "", err
	}

	return safePlanContent(completion)
}

// regeneratePlan creates an updated plan incorporating user feedback.
func (a *WorkflowBuilderAgent) regeneratePlan(ctx *security.RequestContext, request core.NBAgentRequest, intent string, previousPlan string, feedback string) (string, error) {
	taskTypesInfo := a.fetchTaskRegistry(ctx)
	if taskTypesInfo == "" {
		taskTypesInfo = "Task types not available"
	}

	configsInfo := fetchConfigsContext(ctx, a.accountId)
	planningContext := getWorkflowPlanningContext()
	envContext := a.buildEnvironmentContext(ctx, true)

	systemPrompt := fmt.Sprintf(`You are a world-class automation planner for Nudgebee. The user has reviewed your previous plan and requested changes.

INTENT FROM USER REQUEST:
%s

PREVIOUS PLAN:
%s

USER FEEDBACK:
%s

REGISTERED TASK TYPES ON THIS ACCOUNT:
%s
%s
%s
%s

Create an UPDATED plan that addresses the user's feedback. Use the SAME format as before:

**1. Automation Name**
**2. Trigger** (with exact params per type — schedule: cron + overlap_policy (+ catchup_window if relevant); webhook: integration_name (+ filter/secret); event: event_type or filter; optimization: categories/rule_names/clusters/filter as applicable)
**3. Inputs** (with id, type, default, required)
**4. Tasks** (with task ID, type, key parameters with actual values, depends_on, conditions)
**5. Data Flow** (how outputs connect between tasks)
**6. Conditionals & Branching**
**7. State Management**
**8. Error Handling**

**Configuration values needed from you:**
- If the user provided values in their feedback (e.g., channel name, namespace, cron), use them and remove from this list
- List any remaining unspecified values
- If all values are now provided, write: "None — all configuration values are specified."

RULES:
- Only use task types from the REGISTERED TASK TYPES list
- Incorporate ALL user feedback — don't ignore any requests
- Be specific with actual parameter values, not vague descriptions
- Do NOT generate JSON`, intent, previousPlan, feedback, taskTypesInfo, configsInfo, envContext, planningContext)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, systemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, fmt.Sprintf("Original request: %s\n\nPlease update the plan based on my feedback: %s", request.Query, feedback)),
	}

	completion, err := llmruntime.GenerateAndTrackLLMContent(ctx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messageContent, false, llms.WithTemperature(0.0))
	if err != nil {
		return "", err
	}

	return safePlanContent(completion)
}

// ==================== AGENTIC TOOL-BASED BUILD/FIX ====================

// workflowToolDef describes a tool available in the agentic tool loop.
type workflowToolDef struct {
	Name        string
	Description string
	Params      string // Human-readable parameter description
}

// getWorkflowToolDescriptions returns the tool descriptions formatted for the system prompt.
func getWorkflowToolDescriptions(dryRunOn bool) string {
	tools := []workflowToolDef{
		{
			Name:        "init_workflow",
			Description: "Initialize a new automation with name, triggers, and optional inputs. Call this first when creating a new automation. Valid trigger types: manual, schedule, webhook, event, optimization (see TRIGGER STRUCTURE and TRIGGER TYPES for the params each one needs). A trigger has exactly two keys you write: \"type\" and \"params\". Every setting goes inside \"params\" — a setting at the trigger's top level is rejected. Only \"manual\" needs no params. Automation-level settings the plan asks for (timeout, retry_policy, hooks, output, set_execution_tags, tags) are also set here, as extra keys — no other tool sets them; to change one after tasks exist, call init_workflow again with just the settings. Inputs change the same way: call init_workflow again with just \"inputs\", and each one replaces the input with the same id or is added; inputs you leave out are kept.",
			Params:      `{"name": "string", "triggers": [{"type": "schedule", "params": {"cron": "0 9 * * *", "overlap_policy": "Skip"}}], "inputs": [{"id": "ns", "type": "string", "default": "nudgebee"}]}`,
		},
		{
			Name:        "add_task",
			Description: "Add a task to the automation. Provide the full task object with id, type, params, depends_on, and optional if condition.",
			Params:      `{"id": "task-id", "type": "task.type", "params": {...}, "depends_on": ["other-task"], "if": "{{ condition }}"}`,
		},
		{
			Name:        "add_tasks",
			Description: "Add several tasks in one call — much faster than one add_task per task. Each entry is a full task object, exactly as for add_task, and tasks are added in the order given. The result names any task that was not added and any warnings to act on. Send up to about ten tasks per call.",
			Params:      `{"tasks": [{"id": "task-a", "type": "task.type", "params": {...}}, {"id": "task-b", "type": "task.type", "params": {...}, "depends_on": ["task-a"]}]}`,
		},
		{
			Name:        "get_task",
			Description: "Read a specific task's full definition by its ID. Use this to inspect a task before modifying it.",
			Params:      `{"task_id": "task-id"}`,
		},
		{
			Name:        "modify_task",
			Description: "Replace a task's definition. Provide the task_id and the complete updated task object.",
			Params:      `{"task_id": "task-id", "id": "task-id", "type": "task.type", "params": {...}}`,
		},
		{
			Name:        "set_task_params",
			Description: "Set or remove individual params on one or more tasks without resending each whole task — e.g. change executor_type or account_id on many script steps in one call. 'set' merges into each task's params; 'unset' removes param names.",
			Params:      `{"task_ids": ["task-a", "task-b"], "set": {"executor_type": "agent"}, "unset": ["image"]}`,
		},
		{
			Name:        "delete_task",
			Description: "Remove a task from the automation by its ID.",
			Params:      `{"task_id": "task-id"}`,
		},
		{
			Name:        "list_tasks",
			Description: "List all tasks in the automation showing their id, type, depends_on, and if conditions. Use this to understand automation structure.",
			Params:      `{}`,
		},
		{
			Name:        "get_task_schema",
			Description: "Get the parameter schema for a task type, or for several at once with task_types. Call this BEFORE adding a task to understand its required and optional parameters.",
			Params:      `{"task_types": ["notifications.im", "scripting.run_script"]}  (or {"task_type": "notifications.im"} for one)`,
		},
		{
			Name:        "get_event_trigger_schema",
			Description: "Get the real event-trigger field reference for THIS account: the available event.<field> names, lifecycle phases for params.on, severity fields, AND the actual label keys + a sample event observed on recent events. ALWAYS call this BEFORE writing an event trigger or its filter, so you reference real fields/labels instead of guessing (guessed fields make the trigger silently never fire).",
			Params:      `{}`,
		},
		{
			Name:        "validate",
			Description: "Validate the current automation against the server's validation API. Returns 'OK' or error details. Call this after adding all tasks.",
			Params:      `{}`,
		},
		{
			Name:        "dry_run",
			Description: "Execute the current automation via the engine's dry-run; returns per-task status and errors. ONLY call this when the user explicitly asked to run/test/dry-run the automation — never on your own initiative. Pass the values the user gave in 'inputs', keyed by input id; inputs left out use their defaults. CAUTION: most task types execute for REAL during dry-run (notifications send, mutating CLI commands apply, scripts run); if the automation contains such side-effect tasks, do NOT call this — instead explain that a dry-run will execute those effects for real and ask the user to confirm first. It never modifies the saved definition.",
			Params:      `{"inputs": {"namespace": "kube-system"}}`,
		},
		{
			Name:        "finalize",
			Description: "Mark the automation complete and return its JSON. Call this ONCE, only after validate returns OK. This tool does NOT save by itself and does not return an automation id, so calling it again changes nothing. ALWAYS pass change_summary: 1-3 plain-language sentences explaining WHAT you changed/built and WHY (the approach and reasoning), so the user understands the change instead of only seeing that it happened.",
			Params:      `{"change_summary": "Added a dedup guard so a repeat event with the same fingerprint, subject name, and namespace reuses the existing incident channel instead of creating a new one."}`,
		},
		{
			Name:        "list_executions",
			Description: "Fix mode only. List recent runs of the current automation. Use status='FAILED' to find failed runs first. Returns a list of {id, status, start_time, trigger_type}.",
			Params:      `{"status": "FAILED", "limit": "10"}`,
		},
		{
			Name:        "get_execution",
			Description: "Fix mode only. Read the full event log for a specific run, including the workflow-level error, per-task errors, rendered_params, and outputs. Call this BEFORE diagnosing a failure to ground your reasoning in real evidence.",
			Params:      `{"execution_id": "execution-uuid"}`,
		},
	}

	var sb strings.Builder
	for _, t := range tools {
		if t.Name == "dry_run" && !dryRunOn {
			continue
		}
		fmt.Fprintf(&sb, "- **%s**: %s\n  Params: %s\n\n", t.Name, t.Description, t.Params)
	}
	return sb.String()
}

// toolInitWorkflow initializes the working workflow with name, triggers, and inputs.
// If a workflow is already loaded with tasks, it refuses to silently overwrite them.
func (a *WorkflowBuilderAgent) toolInitWorkflow(ctx *security.RequestContext, args map[string]interface{}) string {
	// Guard: refuse re-init when tasks already exist to prevent silent data loss.
	if a.state.WorkingWorkflow != nil {
		if def, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{}); ok {
			if tasks, ok := def["tasks"].([]interface{}); ok && len(tasks) > 0 {
				// Settings and inputs are what a second call may change. No other tool sets them,
				// so one that validate rejects could not otherwise be corrected without
				// discarding the tasks.
				var inputIds []string
				if raw, given := args["inputs"]; given {
					if inputIds = mergeInputs(def, raw); len(inputIds) == 0 {
						return `Error: "inputs" must be a list of inputs, each with an "id". Nothing was changed.`
					}
				}
				set := a.applyAutomationSettings(args)
				otherInputs := "inputs"
				if len(inputIds) > 0 {
					otherInputs = "other inputs"
				}
				for _, id := range inputIds {
					set = append(set, "input "+id)
				}
				if len(set) > 0 {
					return fmt.Sprintf("Automation settings updated: %s. The name, triggers, %s and %d task(s) were left as they are.", strings.Join(set, ", "), otherInputs, len(tasks))
				}
				return fmt.Sprintf("Warning: automation already has %d task(s). Use modify_task/add_task/delete_task to change it, or call finalize to complete it. Re-initializing would discard all existing tasks.", len(tasks))
			}
		}
	}

	name, _ := args["name"].(string)
	if name == "" {
		return "Error: 'name' is required"
	}

	definition := map[string]interface{}{
		"version":  "v1",
		"triggers": []interface{}{},
		"tasks":    []interface{}{},
	}

	if triggers, ok := args["triggers"].([]interface{}); ok && len(triggers) > 0 {
		// Refuse a trigger the server cannot decode rather than storing it verbatim: every key
		// outside `type` is dropped on decode, which used to save a trigger that could never fire
		// and report it as success (#35383). Rejecting here keeps the working workflow untouched,
		// so nothing half-formed is left behind for finalize to persist.
		if issues := triggerShapeIssues(triggers); len(issues) > 0 {
			a.triggerShapeRejections++
			if ctx != nil {
				ctx.GetLogger().Warn("workflow_builder: rejected malformed trigger shape from init_workflow",
					"automation", name, "issue_count", len(issues), "attempt", a.triggerShapeRejections, "issues", issues)
			}
			return triggerShapeMessage(issues, a.triggerShapeRejections)
		}
		definition["triggers"] = triggers
	} else {
		definition["triggers"] = []interface{}{map[string]interface{}{"type": "manual"}}
	}

	if inputs, ok := args["inputs"].([]interface{}); ok && len(inputs) > 0 {
		definition["inputs"] = inputs
	}

	a.state.WorkingWorkflow = map[string]interface{}{
		"name":       name,
		"definition": definition,
	}
	// Automation-level settings. No other tool sets them and a build ends at finalize, so
	// whatever the plan asks for has to arrive here.
	a.applyAutomationSettings(args)

	triggerCount := 0
	if triggers, ok := definition["triggers"].([]interface{}); ok {
		triggerCount = len(triggers)
	}
	return fmt.Sprintf("Automation '%s' initialized with %d trigger(s).", name, triggerCount)
}

// The optional settings of an automation that init_workflow passes through as given: the keys
// of the definition, and of the automation itself, that are not triggers, inputs or tasks.
var (
	initWorkflowDefinitionSettings = []string{"hooks", "output", "set_execution_tags", "retry_policy", "timeout"}
	initWorkflowTopLevelSettings   = []string{"tags", "status"}
)

// mergeInputs puts each input in raw into the definition, in place of the input with the same id
// or as a new one, and returns their ids. Inputs raw does not name are kept. Unless raw is a list
// of inputs that all have an id, nothing changes and no ids are returned.
func mergeInputs(definition map[string]interface{}, raw interface{}) []string {
	given, _ := raw.([]interface{})
	for _, item := range given {
		input, _ := item.(map[string]interface{})
		if id, _ := input["id"].(string); id == "" {
			return nil
		}
	}
	inputs, _ := definition["inputs"].([]interface{})
	var ids []string
	for _, item := range given {
		input := item.(map[string]interface{})
		id := input["id"].(string)
		replaced := false
		for i, existing := range inputs {
			if existingInput, _ := existing.(map[string]interface{}); existingInput["id"] == id {
				inputs[i] = input
				replaced = true
				break
			}
		}
		if !replaced {
			inputs = append(inputs, input)
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		definition["inputs"] = inputs
	}
	return ids
}

// applyAutomationSettings copies the automation-level settings present in args onto the working
// automation, as given, and returns the keys it set.
func (a *WorkflowBuilderAgent) applyAutomationSettings(args map[string]interface{}) []string {
	definition, _ := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	var set []string
	for _, key := range initWorkflowDefinitionSettings {
		if value := args[key]; value != nil && definition != nil {
			definition[key] = value
			set = append(set, key)
		}
	}
	for _, key := range initWorkflowTopLevelSettings {
		if value := args[key]; value != nil {
			a.state.WorkingWorkflow[key] = value
			set = append(set, key)
		}
	}
	return set
}

// toolAddTask adds a task to the working workflow.
func (a *WorkflowBuilderAgent) toolAddTask(ctx *security.RequestContext, args map[string]interface{}) string {
	message, hints, _ := a.addTask(ctx, args)
	return message + hints
}

// addTask adds one task to the working workflow. It returns the confirmation and any warnings
// about the task separately, so a batch can report them apart; added is false when nothing was
// added, and message is then the reason.
func (a *WorkflowBuilderAgent) addTask(ctx *security.RequestContext, args map[string]interface{}) (message string, hints string, added bool) {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized. Call init_workflow first.", "", false
	}

	taskId, _ := args["id"].(string)
	if taskId == "" {
		return missingKeyError(ctx, "add_task", "id", args), "", false
	}
	taskType, _ := args["type"].(string)
	if taskType == "" {
		return "Error: task 'type' is required", "", false
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid", "", false
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok {
		tasks = []interface{}{}
	}

	// Check for duplicate task ID
	for _, t := range tasks {
		if task, ok := t.(map[string]interface{}); ok {
			if id, ok := task["id"].(string); ok && id == taskId {
				return fmt.Sprintf("Error: task '%s' already exists. Use modify_task to update it.", taskId), "", false
			}
		}
	}

	// Build the task object from args (keep all fields provided)
	task := map[string]interface{}{}
	for k, v := range args {
		task[k] = v
	}

	tasks = append(tasks, task)
	definition["tasks"] = tasks
	a.state.WorkingWorkflow["definition"] = definition

	result := fmt.Sprintf("Task '%s' (type: %s) added successfully. Automation now has %d task(s).", taskId, taskType, len(tasks))

	// Emit smart warnings for common mistakes
	return result, a.validateTaskHints(taskType, args, a.cachedTaskTypes), true
}

// toolAddTasks adds several tasks in one tool call. One model call per task was most of a
// build's wall-clock: every call waits several seconds for the model to start replying, on top
// of writing the task. Each task still goes through addTask, so the checks and warnings are the
// ones add_task gives; only the round trips are saved.
func (a *WorkflowBuilderAgent) toolAddTasks(ctx *security.RequestContext, args map[string]interface{}) string {
	a.batchResults = nil
	rawTasks, ok := args["tasks"].([]interface{})
	if !ok || len(rawTasks) == 0 {
		// A tool input that is not valid JSON arrives wrapped as {"input": "..."}.
		if _, notJSON := args["input"].(string); notJSON && len(args) == 1 {
			return "Error: the add_tasks input was not valid JSON, so no task was added. Check the escaping of quotes and newlines inside scripts and strings, and send fewer tasks per call if the input was cut off."
		}
		return "Error: add_tasks needs 'tasks': a non-empty array of task objects, each exactly as for add_task"
	}

	var added, notAdded, warnings []string
	for i, raw := range rawTasks {
		task, ok := raw.(map[string]interface{})
		if !ok {
			notAdded = append(notAdded, fmt.Sprintf("- tasks[%d]: not a task object", i))
			continue
		}
		message, hints, wasAdded := a.addTask(ctx, task)
		input, _ := json.Marshal(task)
		a.batchResults = append(a.batchResults, addTaskResult{input: string(input), observation: message + hints})

		taskId, _ := task["id"].(string)
		if taskId == "" {
			taskId = fmt.Sprintf("tasks[%d]", i)
		}
		if !wasAdded {
			notAdded = append(notAdded, fmt.Sprintf("- %s: %s", taskId, message))
			continue
		}
		added = append(added, taskId)
		if hints = strings.TrimSpace(hints); hints != "" {
			warnings = append(warnings, fmt.Sprintf("- %s: %s", taskId, hints))
		}
	}

	// What needs acting on comes first, so it is the part read first and the part that survives
	// if this result is ever shortened.
	var sb strings.Builder
	if len(notAdded) > 0 {
		fmt.Fprintf(&sb, "NOT ADDED (%d) — fix and add these again:\n%s\n", len(notAdded), strings.Join(notAdded, "\n"))
	}
	if len(warnings) > 0 {
		fmt.Fprintf(&sb, "WARNINGS — fix these with modify_task:\n%s\n", strings.Join(warnings, "\n"))
	}
	if len(added) == 0 {
		return "Error: no task was added.\n" + strings.TrimRight(sb.String(), "\n")
	}
	fmt.Fprintf(&sb, "Added %d of %d task(s): %s. Automation now has %d task(s).", len(added), len(rawTasks), strings.Join(added, ", "), a.taskCount())
	return sb.String()
}

// taskCount is the number of top-level tasks in the working automation.
func (a *WorkflowBuilderAgent) taskCount() int {
	definition, _ := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	tasks, _ := definition["tasks"].([]interface{})
	return len(tasks)
}

// toolGetTask returns a specific task's full definition.
func (a *WorkflowBuilderAgent) toolGetTask(args map[string]interface{}) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	taskId, _ := args["task_id"].(string)
	if taskId == "" {
		return "Error: 'task_id' is required"
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid"
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok {
		return "Error: no tasks in automation"
	}

	for _, t := range tasks {
		if task, ok := t.(map[string]interface{}); ok {
			if id, ok := task["id"].(string); ok && id == taskId {
				taskJSON, err := json.MarshalIndent(task, "", "  ")
				if err != nil {
					return fmt.Sprintf("Error marshaling task: %v", err)
				}
				return string(taskJSON)
			}
		}
	}

	return fmt.Sprintf("Error: task '%s' not found", taskId)
}

// toolModifyTask replaces a task's definition in the working workflow.
func (a *WorkflowBuilderAgent) toolModifyTask(ctx *security.RequestContext, args map[string]interface{}) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	taskId, _ := args["task_id"].(string)
	if taskId == "" {
		return missingKeyError(ctx, "modify_task", "task_id", args)
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid"
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok {
		return "Error: no tasks in automation"
	}

	// Build the new task object (exclude task_id meta-field)
	newTask := map[string]interface{}{}
	for k, v := range args {
		if k != "task_id" {
			newTask[k] = v
		}
	}
	// Ensure the id field is set
	if _, hasId := newTask["id"]; !hasId {
		newTask["id"] = taskId
	}

	found := false
	for i, t := range tasks {
		if task, ok := t.(map[string]interface{}); ok {
			if id, ok := task["id"].(string); ok && id == taskId {
				tasks[i] = newTask
				found = true
				break
			}
		}
	}

	if !found {
		return fmt.Sprintf("Error: task '%s' not found", taskId)
	}

	definition["tasks"] = tasks
	a.state.WorkingWorkflow["definition"] = definition

	taskType, _ := newTask["type"].(string)
	result := fmt.Sprintf("Task '%s' updated successfully.", taskId)
	result += a.validateTaskHints(taskType, newTask, a.cachedTaskTypes)

	return result
}

// walkTaskMaps calls fn for every task in a definition's task list, including
// tasks nested in a group ("tasks") or a foreach body ("params.tasks").
func walkTaskMaps(tasks []interface{}, fn func(task map[string]interface{})) {
	for _, t := range tasks {
		task, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		fn(task)
		if nested, ok := task["tasks"].([]interface{}); ok {
			walkTaskMaps(nested, fn)
		}
		if params, ok := task["params"].(map[string]interface{}); ok {
			if nested, ok := params["tasks"].([]interface{}); ok {
				walkTaskMaps(nested, fn)
			}
		}
	}
}

// toolSetTaskParams sets or removes individual params on one or more tasks without
// restating the rest of each task. Changing one field across twenty script steps
// with modify_task means re-sending every script in full, which spent the loop's
// whole iteration budget with only a third of the steps changed.
func (a *WorkflowBuilderAgent) toolSetTaskParams(ctx *security.RequestContext, args map[string]interface{}) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}
	var ids []string
	if raw, ok := args["task_ids"].([]interface{}); ok {
		for _, v := range raw {
			if id, ok := v.(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return missingKeyError(ctx, "set_task_params", "task_ids", args)
	}
	set, _ := args["set"].(map[string]interface{})
	var unset []string
	if raw, ok := args["unset"].([]interface{}); ok {
		for _, v := range raw {
			if name, ok := v.(string); ok && name != "" {
				unset = append(unset, name)
			}
		}
	}
	if len(set) == 0 && len(unset) == 0 {
		return "Error: provide 'set' (params to set) and/or 'unset' (param names to remove)."
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid"
	}
	tasks, _ := definition["tasks"].([]interface{})
	byID := map[string]map[string]interface{}{}
	walkTaskMaps(tasks, func(task map[string]interface{}) {
		if id, _ := task["id"].(string); id != "" {
			byID[id] = task
		}
	})
	var missing []string
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("Error: task(s) not found: %s. Nothing was changed.", strings.Join(missing, ", "))
	}

	var hints strings.Builder
	for _, id := range ids {
		task := byID[id]
		params, _ := task["params"].(map[string]interface{})
		if params == nil {
			params = map[string]interface{}{}
		}
		for k, v := range set {
			params[k] = v
		}
		for _, k := range unset {
			delete(params, k)
		}
		task["params"] = params
		taskType, _ := task["type"].(string)
		hints.WriteString(a.validateTaskHints(taskType, task, a.cachedTaskTypes))
	}
	return fmt.Sprintf("Updated params on %d task(s): %s.", len(ids), strings.Join(ids, ", ")) + hints.String()
}

// knownTemplateFilters is the set of valid Gonja template filter names.
// Populated once from the runbook server's template docs endpoint.
// Falls back to a minimal static set if the endpoint is unavailable.
var knownTemplateFilters = map[string]string{
	// Common wrong names → correct names (used for suggestions)
	"tojson":   "to_json",
	"fromjson": "from_json",
	"toyaml":   "to_yaml",
	"fromyaml": "from_yaml",
}

// validateTaskHints performs schema-driven validation on a task definition and returns warnings.
// It uses the cached task type registry and the current workflow state to cross-reference
// output field names, filter names, and common structural issues.
func (a *WorkflowBuilderAgent) validateTaskHints(taskType string, args map[string]interface{}, cachedTaskTypes string) string {
	var warnings strings.Builder

	// Serialize the full task for generic checks
	argsJSON, _ := json.Marshal(args)
	argsStr := string(argsJSON)

	// 1. Schema-driven: validate output field references against the task registry
	// Extract all {{ Tasks['xxx'].output.YYY }} references from the task definition
	outputRefs := extractOutputReferences(argsStr)
	if len(outputRefs) > 0 && cachedTaskTypes != "" {
		taskSchemas := parseTaskSchemas(cachedTaskTypes)
		// Also build a map of task-id → task-type from the current workflow
		taskTypeMap := a.getTaskTypeMap()

		for _, ref := range outputRefs {
			// ref = {taskId: "parse-issues", field: "json"}
			referencedType, typeKnown := taskTypeMap[ref.taskID]
			if !typeKnown {
				continue // task not yet added, can't validate
			}
			schema, schemaKnown := taskSchemas[referencedType]
			if !schemaKnown {
				continue
			}
			// Check if the referenced output field exists in the schema
			if _, fieldValid := schema.outputFields[ref.field]; !fieldValid && len(schema.outputFields) > 0 {
				validFields := make([]string, 0, len(schema.outputFields))
				for f := range schema.outputFields {
					validFields = append(validFields, f)
				}
				sort.Strings(validFields)
				fmt.Fprintf(&warnings,
					"\n⚠️ WARNING: References Tasks['%s'].output.%s but task type '%s' does not have output field '%s'. Valid output fields: %s. Call get_task_schema for '%s' to verify.",
					ref.taskID, ref.field, referencedType, ref.field, strings.Join(validFields, ", "), referencedType)
			}
		}
	}

	// 2. Filter name validation: detect common Jinja2 filter names that don't exist in Gonja
	for wrongName, correctName := range knownTemplateFilters {
		// Match "| wrongName" or "|wrongName" (with optional spaces)
		if strings.Contains(argsStr, "| "+wrongName) || strings.Contains(argsStr, "|"+wrongName) {
			fmt.Fprintf(&warnings,
				"\n⚠️ WARNING: Uses filter '%s' which does not exist. The correct filter name is '%s' (with underscore).",
				wrongName, correctName)
		}
	}

	// 3. Structural checks that apply to specific task types based on their input_schema semantics
	params, _ := args["params"].(map[string]interface{})
	if params != nil {
		// scripting.run_script: check parser_type and language
		if taskType == "scripting.run_script" {
			script, _ := params["script"].(string)
			parserType, _ := params["parser_type"].(string)
			language, _ := params["language"].(string)

			if parserType != "json" && containsAny(script, "json.dumps", "JSON.stringify", "json.Marshal") {
				warnings.WriteString("\n⚠️ WARNING: Script outputs JSON but parser_type is not 'json'. Without it, output.data is a raw string. Downstream tasks expecting structured data will fail.")
			}
			if language == "" && containsAny(script, "import ", "def ", "print(") {
				warnings.WriteString("\n⚠️ WARNING: Script looks like Python but no 'language' parameter is set (defaults to 'bash'). Set language: 'python'.")
			}
			if strings.Contains(script, "{{") && strings.Contains(script, "}}") {
				env, _ := params["env"].(map[string]interface{})
				if len(env) == 0 {
					warnings.WriteString("\n⚠️ WARNING: Script contains {{ }} template expressions without 'env' parameter. Use env to pass data safely instead of inline templates.")
				}
			}
		}

		// core.foreach: check item param consistency
		if taskType == "core.foreach" {
			itemParam, _ := params["item"].(string)
			if itemParam == "" {
				itemParam = "item" // default
			}
			// Scan subtask templates for mismatched item variable names
			if subtasks, ok := params["tasks"].([]interface{}); ok {
				subtasksJSON, _ := json.Marshal(subtasks)
				subtasksStr := string(subtasksJSON)
				// Generate case variants the LLM might confuse
				titleCase := strings.ToUpper(itemParam[:1]) + itemParam[1:] // "item" → "Item", "issue" → "Issue"
				possibleWrongNames := []string{
					titleCase,
					strings.ToUpper(itemParam), // "ITEM", "ISSUE"
				}
				for _, wrongName := range possibleWrongNames {
					if wrongName != itemParam && strings.Contains(subtasksStr, "{{ "+wrongName+".") {
						fmt.Fprintf(&warnings,
							"\n⚠️ WARNING: Subtask templates use '{{ %s.* }}' but the item parameter is '%s'. Variable names are case-sensitive. Change references to '{{ %s.* }}' or set item: \"%s\".",
							wrongName, itemParam, itemParam, wrongName)
						break
					}
				}
			}
		}
	}

	// 4. A step after a core.approval runs on reject too unless its if reads that approval.
	ifExpr, _ := args["if"].(string)
	if deps, ok := args["depends_on"].([]interface{}); ok {
		taskTypeMap := a.getTaskTypeMap()
		for _, d := range deps {
			dep, ok := d.(string)
			if !ok || dep == "" {
				continue
			}
			readsDep := containsAny(ifExpr, "Tasks['"+dep+"']", `Tasks["`+dep+`"]`, "Tasks."+dep+".")
			if taskTypeMap[dep] == "core.approval" && !readsDep {
				fmt.Fprintf(&warnings,
					"\n⚠️ WARNING: Depends on approval '%s' but has no if on its answer, so it runs even when the approver rejects. Add if: \"{{ Tasks['%s'].output.status == 'approve' }}\" unless it should run on reject.",
					dep, dep)
			}
		}
	}

	return warnings.String()
}

// outputRef represents a parsed {{ Tasks['taskId'].output.field }} reference.
type outputRef struct {
	taskID string
	field  string
}

// extractOutputReferences parses all {{ Tasks['xxx'].output.YYY }} patterns from a string.
func extractOutputReferences(s string) []outputRef {
	matches := outputRefRegex.FindAllStringSubmatch(s, -1)
	seen := map[string]bool{}
	var refs []outputRef
	for _, m := range matches {
		key := m[1] + "." + m[2]
		if !seen[key] {
			seen[key] = true
			refs = append(refs, outputRef{taskID: m[1], field: m[2]})
		}
	}
	return refs
}

// taskSchemaInfo holds parsed schema information for a task type.
type taskSchemaInfo struct {
	outputFields map[string]bool // set of valid output field names
}

// parseTaskSchemas parses the cached task types JSON into a map of type → schema info.
// The JSON format is {"tasks": [{"name": "type.name", "output_schema": {...}, ...}]}
// or a bare array of task objects.
func parseTaskSchemas(cachedTaskTypes string) map[string]taskSchemaInfo {
	result := map[string]taskSchemaInfo{}

	// Try wrapped format first: {"tasks": [...]}
	var wrapped struct {
		Tasks []map[string]interface{} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(cachedTaskTypes), &wrapped); err == nil && len(wrapped.Tasks) > 0 {
		for _, t := range wrapped.Tasks {
			addTaskSchema(result, t)
		}
		return result
	}

	// Fall back to bare array
	var allTypes []map[string]interface{}
	if err := json.Unmarshal([]byte(cachedTaskTypes), &allTypes); err == nil {
		for _, t := range allTypes {
			addTaskSchema(result, t)
		}
	}
	return result
}

func addTaskSchema(result map[string]taskSchemaInfo, t map[string]interface{}) {
	typeName, _ := t["name"].(string)
	if typeName == "" {
		return
	}
	info := taskSchemaInfo{outputFields: map[string]bool{}}
	if outputSchema, ok := t["output_schema"].(map[string]interface{}); ok {
		for fieldName := range outputSchema {
			info.outputFields[fieldName] = true
		}
	}
	result[typeName] = info
}

// getTaskTypeMap builds a map of task-id → task-type from the current working workflow.
func (a *WorkflowBuilderAgent) getTaskTypeMap() map[string]string {
	result := map[string]string{}
	if a.state.WorkingWorkflow == nil {
		return result
	}
	definition, _ := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if definition == nil {
		return result
	}
	tasks, _ := definition["tasks"].([]interface{})
	for _, t := range tasks {
		if task, ok := t.(map[string]interface{}); ok {
			id, _ := task["id"].(string)
			taskType, _ := task["type"].(string)
			if id != "" && taskType != "" {
				result[id] = taskType
			}
		}
	}
	return result
}

// containsAny returns true if s contains any of the substrings.
func containsAny(s string, substrings ...string) bool {
	for _, sub := range substrings {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// toolDeleteTask removes a task from the working workflow.
func (a *WorkflowBuilderAgent) toolDeleteTask(args map[string]interface{}) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	taskId, _ := args["task_id"].(string)
	if taskId == "" {
		return "Error: 'task_id' is required"
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid"
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok {
		return "Error: no tasks in automation"
	}

	newTasks := make([]interface{}, 0, len(tasks))
	found := false
	for _, t := range tasks {
		if task, ok := t.(map[string]interface{}); ok {
			if id, ok := task["id"].(string); ok && id == taskId {
				found = true
				continue
			}
		}
		newTasks = append(newTasks, t)
	}

	if !found {
		return fmt.Sprintf("Error: task '%s' not found", taskId)
	}

	definition["tasks"] = newTasks
	a.state.WorkingWorkflow["definition"] = definition

	return fmt.Sprintf("Task '%s' deleted. Automation now has %d task(s).", taskId, len(newTasks))
}

// toolListTasks returns a compact summary of all tasks in the workflow.
func (a *WorkflowBuilderAgent) toolListTasks(args map[string]interface{}) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	definition, ok := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	if !ok {
		return "Error: automation definition is invalid"
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok || len(tasks) == 0 {
		return "No tasks in automation."
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Automation: %v\n", a.state.WorkingWorkflow["name"])
	fmt.Fprintf(&sb, "Tasks (%d):\n", len(tasks))

	for _, t := range tasks {
		task, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := task["id"].(string)
		taskType, _ := task["type"].(string)
		line := fmt.Sprintf("  - %s [%s]", id, taskType)

		if deps, ok := task["depends_on"].([]interface{}); ok && len(deps) > 0 {
			depStrs := make([]string, 0, len(deps))
			for _, d := range deps {
				if ds, ok := d.(string); ok {
					depStrs = append(depStrs, ds)
				}
			}
			line += fmt.Sprintf(" depends_on:[%s]", strings.Join(depStrs, ", "))
		}
		if ifCond, ok := task["if"].(string); ok && ifCond != "" {
			line += fmt.Sprintf(" if: %s", ifCond)
		}
		sb.WriteString(line + "\n")
	}

	return sb.String()
}

// toolGetTaskSchema returns the schema for a specific task type from the cached task types.
func (a *WorkflowBuilderAgent) toolGetTaskSchema(args map[string]interface{}, cachedTaskTypes string) string {
	// Several types in one call. The lookup is local and instant, so asking for each type
	// separately cost nothing but a model round trip per type.
	if rawTypes, ok := args["task_types"].([]interface{}); ok {
		var sb strings.Builder
		for _, raw := range rawTypes {
			if taskType, _ := raw.(string); taskType != "" {
				fmt.Fprintf(&sb, "## %s\n%s\n\n", taskType, taskSchema(taskType, cachedTaskTypes))
			}
		}
		if sb.Len() > 0 {
			return strings.TrimRight(sb.String(), "\n")
		}
	}

	taskType, _ := args["task_type"].(string)
	if taskType == "" {
		return "Error: 'task_type' (or 'task_types') is required"
	}
	return taskSchema(taskType, cachedTaskTypes)
}

// taskSchema returns one task type's schema from the registry, or why it could not.
func taskSchema(taskType string, cachedTaskTypes string) string {
	if cachedTaskTypes == "" {
		return fmt.Sprintf("Task types not available. Use task type '%s' with your best knowledge of its parameters.", taskType)
	}

	// findInList searches a slice of task objects for the matching task type.
	// Checks both "name" and "type" keys since the API uses "name" but legacy code checked "type".
	findInList := func(list []map[string]interface{}) string {
		for _, t := range list {
			name, _ := t["name"].(string)
			if name == "" {
				name, _ = t["type"].(string) // fallback to "type" key
			}
			if name == taskType {
				result, _ := json.MarshalIndent(t, "", "  ")
				return string(result)
			}
		}
		return ""
	}

	// Try wrapped format first: {"tasks": [...]}
	var wrapped struct {
		Tasks []map[string]interface{} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(cachedTaskTypes), &wrapped); err == nil && len(wrapped.Tasks) > 0 {
		if result := findInList(wrapped.Tasks); result != "" {
			return result
		}
		return fmt.Sprintf("Error: task type '%s' is not registered on this account. Use one of the task types listed in your instructions (AVAILABLE TASK TYPES / REGISTERED TASK TYPES) — do not invent type names.", taskType)
	}

	// Try bare array
	var allTypes []map[string]interface{}
	if err := json.Unmarshal([]byte(cachedTaskTypes), &allTypes); err == nil {
		if result := findInList(allTypes); result != "" {
			return result
		}
	}

	return fmt.Sprintf("Error: task type '%s' is not registered on this account. Use one of the task types listed in your instructions (AVAILABLE TASK TYPES / REGISTERED TASK TYPES) — do not invent type names.", taskType)
}

// getEventTriggerSchemaReference returns the authoritative, hand-maintained reference for what an
// event-trigger filter and its tasks can read. It is the single source of truth the builder lacked —
// the event payload published to the runbook engine is a flat map, so the fields below are exactly
// the keys an author may reference as event.<field> (filter) / Inputs.event.<field> (tasks). Kept in
// one place so the tool and tests share it; the get_event_trigger_schema tool appends live, per-account
// label keys + a sample event on top of this.
func getEventTriggerSchemaReference() string {
	return `EVENT TRIGGER FIELD REFERENCE

The filter reads the event at ROOT: {{ event.<field> }}. Tasks read the same event via {{ Inputs.event.<field> }}.
NEVER use {{ Inputs.event }} inside the FILTER — the filter context has no "Inputs" and will never match.

Top-level event.<field> (these are the ONLY top-level fields — do NOT invent others; there is NO event.reason and NO event.message):
- event_type            string  — the registered event/aggregation type (match with the trigger's event_type param)
- source                string  — origin (e.g. prometheus, pagerduty_webhook, github_webhook)
- title, description, failure, finding_type, category   string — human-readable text; match k8s reasons (OOMKilled, CrashLoopBackOff) here, NOT in a non-existent event.reason
- priority              HIGH|MEDIUM|LOW|INFO|DEBUG — COARSE; most events are HIGH, so a weak severity gate on its own
- status                FIRING|RESOLVED|CLOSED
- nb_status             OPEN|DUPLICATE|SUPPRESSED|RESOLVED|ACTION_REQUIRED|DROPPED — add {{ event.nb_status == 'OPEN' }} to skip duplicates/suppressed
- computed_priority     P0|P1|P2|P3 — the REAL triage tier (may be ABSENT for un-scored events)
- computed_score        integer 0-100 — P0>=80, P1 60-79, P2 40-59, P3<40 (may be ABSENT)
- subject_type, subject_name, subject_namespace, subject_node, subject_owner, subject_owner_kind, service_key  string
  On CLOUD accounts (AWS/GCP/Azure) these columns are overloaded: subject_namespace holds the cloud SERVICE name
  (AmazonEC2, AWS_RDS) not a k8s namespace, subject_node holds the REGION (us-east-1) not a node, subject_type holds
  the cloud resource type, and subject_name holds the resource id. Filter accordingly — a k8s-shaped guess never matches.
- cluster               string — a cluster NAME (e.g. "prod-cluster"), or the cloud ACCOUNT NAME on cloud accounts; NEVER an account/cluster UUID
- cloud_account_id      string — the account UUID; prefer this over event.cluster when scoping a filter to one account
- fingerprint, cloud_resource_id, principal, aggregation_key  string
- labels                map — free-form alert labels; keys are source-specific (see LIVE LABELS below). Reference as event.labels.<key>. Do NOT guess keys.

SEVERITY: to fire on high-severity incidents use computed_priority/computed_score, e.g.
  {{ event.computed_priority in ['P0','P1'] }}   or   {{ (event.computed_score | default(0) | int) >= 80 }}
NOT a guessed label. There is no numeric triage label.

LLM ANALYSIS / RCA is NOT an event field. To include AI analysis, add an "llm.event_investigate" task and reference its output.
If the analysis must already be ready, set the trigger's "on" to investigation.completed.

params.on (lifecycle phase — WHEN the workflow fires; default event.created):
  event.created, investigation.completed, investigation.failed
No other phase fires yet; triaged/updated/resolved/closed are rejected on save.

event_type must be a REAL registered type — confirm it appears in LIVE below; never invent values.`
}

// toolGetEventTriggerSchema returns the authoritative event-trigger reference plus, best-effort, the
// real label keys and a sample event observed on recent events for THIS account — so the agent grounds
// event.<field>/event.labels.<key> references in reality instead of guessing. The live augmentation is
// best-effort: if the events store is unreachable it degrades to the static reference and never errors.
func (a *WorkflowBuilderAgent) toolGetEventTriggerSchema(ctx *security.RequestContext) string {
	var sb strings.Builder
	sb.WriteString(getEventTriggerSchemaReference())

	if live := a.fetchLiveEventTriggerHints(ctx); live != "" {
		sb.WriteString("\n\nLIVE — observed on recent events for THIS account (use these real values; do not invent others):\n")
		sb.WriteString(live)
	} else {
		sb.WriteString("\n\nLIVE: (no recent-event sample available — reference only the documented fields above and do not invent label keys.)")
	}
	return sb.String()
}

// fetchLiveEventTriggerHints queries the events store for the real label-key vocabulary, the observed
// event_type / source / computed_priority values, and one sample event for the current account. The
// scan is bounded (most-recent 500 events) and account-scoped. Best-effort: any failure returns ""
// so the build is never blocked.
func (a *WorkflowBuilderAgent) fetchLiveEventTriggerHints(ctx *security.RequestContext) string {
	if a.accountId == "" {
		return ""
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil || dbManager == nil || dbManager.Db == nil {
		if ctx != nil {
			ctx.GetLogger().Warn("workflow_builder: get_event_trigger_schema live hints unavailable (no metastore)", "error", err)
		}
		return ""
	}

	var sb strings.Builder

	// Top label keys across the most-recent object-typed labels for this account.
	const labelKeysQuery = `
SELECT k AS label_key, count(*) AS n
FROM (
  SELECT labels FROM events
  WHERE cloud_account_id = $1 AND jsonb_typeof(labels) = 'object'
  ORDER BY created_at DESC LIMIT 500
) e, jsonb_object_keys(e.labels) AS k
GROUP BY k ORDER BY n DESC LIMIT 40`
	if rows, qErr := dbManager.Db.Queryx(labelKeysQuery, a.accountId); qErr == nil {
		var keys []string
		for rows.Next() {
			var k string
			var n int
			if rows.Scan(&k, &n) == nil {
				keys = append(keys, k)
			}
		}
		_ = rows.Close()
		if len(keys) > 0 {
			fmt.Fprintf(&sb, "Real label keys (reference as event.labels.<key>): %s\n", strings.Join(keys, ", "))
		}
	} else if ctx != nil {
		ctx.GetLogger().Warn("workflow_builder: live label-key query failed", "error", qErr)
	}

	// Observed event_type / source / computed_priority values (so the agent matches real ones).
	const distinctValsQuery = `
SELECT 'event_type' AS field, event_type AS val FROM events WHERE cloud_account_id = $1 AND event_type <> '' GROUP BY event_type ORDER BY count(*) DESC LIMIT 15`
	if rows, qErr := dbManager.Db.Queryx(distinctValsQuery, a.accountId); qErr == nil {
		var vals []string
		for rows.Next() {
			var field, val string
			if rows.Scan(&field, &val) == nil && val != "" {
				vals = append(vals, val)
			}
		}
		_ = rows.Close()
		if len(vals) > 0 {
			fmt.Fprintf(&sb, "Real event_type values: %s\n", strings.Join(vals, ", "))
		}
	}

	return strings.TrimSpace(sb.String())
}

// knownEventTriggerFields is the set of top-level event.<field> names an event-trigger filter (and
// its tasks) may reference — mirrors getEventTriggerSchemaReference and the flat event payload the
// runbook engine publishes. Used to lint filters for references to fields that do not exist, which is
// the dominant cause of silently-dead event triggers in real builder output.
var knownEventTriggerFields = map[string]bool{
	"event_type": true, "source": true, "title": true, "description": true, "failure": true,
	"finding_type": true, "category": true, "priority": true, "status": true, "nb_status": true,
	"computed_priority": true, "computed_score": true, "subject_type": true, "subject_name": true,
	"subject_namespace": true, "subject_node": true, "subject_owner": true, "subject_owner_kind": true,
	"service_key": true, "cluster": true, "fingerprint": true, "cloud_resource_id": true,
	"principal": true, "aggregation_key": true, "labels": true, "finding_id": true, "evidences": true,
	// triage/score columns that may also be carried on the payload map:
	"urgency": true, "score_factors": true, "score_confidence": true,
	// identifiers carried on the payload map though not headline filter fields:
	"id": true, "account_id": true, "cloud_account_id": true, "tenant": true, "lifecycle_phase": true,
	"created_at": true, "starts_at": true, "ends_at": true,
}

// eventFieldRefRegex captures the top-level field in an `event.<field>` reference (the first segment
// only — for `event.labels.alertname` it captures `labels`, which is correct since label keys are
// free-form and cannot be linted statically).
var eventFieldRefRegex = regexp.MustCompile(`\bevent\.([a-zA-Z_][a-zA-Z0-9_]*)`)

// triggerTopLevelKeys is the complete set of keys a trigger object may carry. Source of truth:
// model.Trigger in runbook-server/internal/model/workflow.go — `type`, `params`, `internal`,
// `layout`. `internal` and `layout` are here because stored definitions carry them and fix mode
// hydrates a stored definition verbatim; rejecting them would make every saved webhook automation
// un-editable. A trigger type that gains a fifth key must be added here.
var triggerTopLevelKeys = map[string]bool{
	"type":     true,
	"params":   true,
	"internal": true,
	"layout":   true,
}

// triggerShapeIssues reports every trigger the model wrote in a shape the runbook server cannot
// decode. It checks SHAPE ONLY — whether a given type supplies the params it requires is the
// server's call (#35384), so the two layers never second-guess each other.
//
// This exists because roughly one in four non-manual triggers arrived "flat"
// (`{"type":"webhook","integration_name":"x"}`) instead of nested under `params`, and everything
// outside `type` is dropped when the definition is decoded — saving a trigger that can never fire
// (#35383). Deliberately a single rule (only the four keys above are legal) rather than a repair
// pass for the one malformation we happened to observe: a model can emit `config: {...}`,
// `parameters: {...}`, a doubly-nested `params.params`, or a bare string, and a normaliser would
// silently turn several of those into structured junk. Rejecting and echoing the input back lets
// the model diff what it sent against what was wanted, which generalises to shapes nobody listed.
func triggerShapeIssues(triggers []interface{}) []string {
	var issues []string
	for i, rt := range triggers {
		label := fmt.Sprintf("trigger %d", i+1)

		t, ok := rt.(map[string]interface{})
		if !ok {
			issues = append(issues, fmt.Sprintf("%s is %T, not an object. A trigger is {\"type\": \"...\", \"params\": {...}}.", label, rt))
			continue
		}

		triggerType, _ := t["type"].(string)
		if strings.TrimSpace(triggerType) == "" {
			issues = append(issues, fmt.Sprintf("%s has no \"type\". Valid types: manual, schedule, webhook, event, optimization.", label))
			continue
		}

		if raw, present := t["params"]; present && raw != nil {
			if _, isMap := raw.(map[string]interface{}); !isMap {
				issues = append(issues, fmt.Sprintf("%s has \"params\" as %T; it must be an object: {\"type\": %q, \"params\": {...}}.", label, raw, triggerType))
				continue
			}
		}

		var stray []string
		for k := range t {
			if !triggerTopLevelKeys[k] {
				stray = append(stray, k)
			}
		}
		if len(stray) == 0 {
			continue
		}
		sort.Strings(stray)

		sent, _ := json.Marshal(t)
		expected, _ := json.Marshal(nestStrayTriggerKeys(t))
		issues = append(issues, fmt.Sprintf(
			"%s puts %s at the top level, where the server discards them — the trigger would never fire.\n  You sent: %s\n  Expected: %s",
			label, strings.Join(quoteAll(stray), ", "), sent, expected))
	}
	return issues
}

// nestStrayTriggerKeys returns a copy of the trigger with its stray top-level keys moved under
// `params`. Used ONLY to render the corrected form inside an error message — the working workflow
// is never mutated, so a stored trigger's server-managed `internal` block can never be buried
// inside `params` by this code path.
func nestStrayTriggerKeys(t map[string]interface{}) map[string]interface{} {
	fixed := map[string]interface{}{}
	params := map[string]interface{}{}
	if existing, ok := t["params"].(map[string]interface{}); ok {
		for k, v := range existing {
			params[k] = v
		}
	}
	for k, v := range t {
		switch {
		case k == "params":
			// merged above
		case triggerTopLevelKeys[k]:
			fixed[k] = v
		default:
			params[k] = v
		}
	}
	if len(params) > 0 {
		fixed["params"] = params
	}
	return fixed
}

// missingKeyError reports a tool call rejected for a missing required key, naming the keys that
// WERE supplied — in the log for us, and in the tool result for the model.
//
// The bare "Error: task 'id' is required" it replaces was undiagnosable: a run where 11 of 18
// add_task calls failed identically left no record of what the model actually sent, so there was
// no way to tell a renamed key from a nested payload from a non-string value (#35390). Echoing the
// received keys back is the same tactic the trigger-shape guard uses — the model can diff what it
// sent against what was wanted, which beats repeating a demand it has already failed to meet.
func missingKeyError(ctx *security.RequestContext, tool, wanted string, args map[string]interface{}) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if ctx != nil {
		ctx.GetLogger().Warn("workflow_builder: rejected tool call with a missing required key",
			"tool", tool, "missing_key", wanted, "received_keys", keys)
	}

	// The key can be present and still rejected — an empty string, or a value that is not a
	// string at all. Saying "requires \"id\" at the top level" while listing "id" among the keys
	// received reads as a contradiction, and a model that cannot tell which of the three
	// failures it hit is liable to re-send the same payload. Name the actual one.
	if value, present := args[wanted]; present {
		if str, isString := value.(string); isString && strings.TrimSpace(str) == "" {
			return fmt.Sprintf("Error: %s received %q but it was empty. You sent: %s. Re-send with a non-empty %q.",
				tool, wanted, strings.Join(quoteAll(keys), ", "), wanted)
		}
		return fmt.Sprintf("Error: %s requires %q to be a string; you sent %T. You sent: %s. Re-send with %q as a string.",
			tool, wanted, value, strings.Join(quoteAll(keys), ", "), wanted)
	}

	if len(keys) == 0 {
		return fmt.Sprintf("Error: %s requires %q, and no parameters were received at all. Send the tool input as a JSON object: {%q: \"...\", ...}.", tool, wanted, wanted)
	}
	return fmt.Sprintf("Error: %s requires %q at the top level, and it was not among the keys you sent: %s. Re-send the call with %q as a top-level string key.",
		tool, wanted, strings.Join(quoteAll(keys), ", "), wanted)
}

// quoteAll wraps each string in double quotes so key lists read as JSON keys in error messages.
func quoteAll(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strconv.Quote(k))
	}
	return out
}

// triggerShapeMessage renders the tool-result error for malformed triggers. On the second offence
// in the same build it stops explaining and hands over the exact object to send, so a model that
// misread the first correction cannot burn further iterations on the same mistake.
func triggerShapeMessage(issues []string, attempt int) string {
	var sb strings.Builder
	sb.WriteString("Error: the automation was NOT initialized — ")
	if len(issues) == 1 {
		sb.WriteString("a trigger is not in the expected shape.\n\n")
	} else {
		fmt.Fprintf(&sb, "%d triggers are not in the expected shape.\n\n", len(issues))
	}
	sb.WriteString(strings.Join(issues, "\n\n"))
	sb.WriteString("\n\nA trigger has exactly two keys you write: \"type\" and \"params\". Every setting goes inside \"params\".")
	if attempt >= 2 {
		sb.WriteString("\n\nThis is the second malformed trigger in this build. Copy the \"Expected\" object above exactly as written and call init_workflow again — do not rewrite it.")
	} else {
		sb.WriteString("\nFix the trigger(s) and call init_workflow again.")
	}
	return sb.String()
}

// maxTriggerShapeCorrections bounds how many times one build may be sent back to fix a trigger's
// shape. Two is deliberate: the first correction explains, the second hands over the exact object
// to copy (triggerShapeMessage), and a model that ignores both is not going to be talked round —
// better to let the save fail loudly against the server's own validation than to spend every
// remaining iteration re-explaining.
const maxTriggerShapeCorrections = 2

// triggerShapeCorrection inspects a workflow-JSON answer the model wants to return directly and,
// when its triggers are malformed, returns the correction to feed back into the loop. Returns ""
// when the answer is fine, is not workflow JSON, or the correction budget is spent.
//
// The tool path is covered by toolInitWorkflow, but a model may skip the tools entirely and emit
// the whole definition as its final answer — resolveToolLoopOutcome persists that verbatim. Doing
// the check here rather than after the loop means the fix costs one more iteration of the budget
// already allocated, instead of a second full tool loop.
func (a *WorkflowBuilderAgent) triggerShapeCorrection(ctx *security.RequestContext, answer string) string {
	if a.triggerShapeRejections >= maxTriggerShapeCorrections {
		return ""
	}

	var wf map[string]interface{}
	if err := json.Unmarshal([]byte(answer), &wf); err != nil {
		return ""
	}
	var triggers []interface{}
	if def, ok := wf["definition"].(map[string]interface{}); ok {
		triggers, _ = def["triggers"].([]interface{})
	}
	if triggers == nil {
		triggers, _ = wf["triggers"].([]interface{})
	}
	if len(triggers) == 0 {
		return ""
	}

	issues := triggerShapeIssues(triggers)
	if len(issues) == 0 {
		return ""
	}

	a.triggerShapeRejections++
	if ctx != nil {
		ctx.GetLogger().Warn("workflow_builder: rejected malformed trigger shape in direct workflow answer",
			"issue_count", len(issues), "attempt", a.triggerShapeRejections, "issues", issues)
	}
	return triggerShapeMessage(issues, a.triggerShapeRejections) +
		"\n\nRe-send the complete automation JSON with the trigger(s) corrected."
}

// lintEventTriggers inspects each event-trigger filter for the mistakes that make a trigger silently
// never fire — patterns observed across real builder output: `Inputs.event` used in a filter (filters
// read `event.*` at root), references to non-existent top-level fields (e.g. event.reason /
// event.message), and comparing event.cluster (a name) to a UUID. Returns human-readable issues;
// empty when the event triggers look sound. Non-event triggers are ignored. Label KEYS are not linted
// (they are free-form; get_event_trigger_schema surfaces the real ones).
func lintEventTriggers(workflow map[string]interface{}) []string {
	var triggers []interface{}
	if def, ok := workflow["definition"].(map[string]interface{}); ok {
		triggers, _ = def["triggers"].([]interface{})
	}
	if triggers == nil {
		triggers, _ = workflow["triggers"].([]interface{})
	}

	var issues []string
	for _, rt := range triggers {
		t, ok := rt.(map[string]interface{})
		if !ok {
			continue
		}
		if tt, _ := t["type"].(string); tt != "event" {
			continue
		}
		params, _ := t["params"].(map[string]interface{})
		// An event trigger with no params at all matches nothing and can never fire. This used to
		// fall through the empty-filter skip below — the lint stayed silent on exactly the shape it
		// exists to catch (#35383). Narrow on purpose: only a missing/empty params block is an
		// issue here. An empty *filter* is fine when event_type carries the match.
		if len(params) == 0 {
			issues = append(issues, "event trigger has no params — it needs at least one of `event_type` or `filter` under `params`, or it will never fire.")
			continue
		}
		filter, _ := params["filter"].(string)
		if strings.TrimSpace(filter) == "" {
			continue
		}

		if strings.Contains(filter, "Inputs.event") {
			issues = append(issues, "trigger filter uses `Inputs.event` — a filter reads the event at root as `event.<field>` (Inputs is task-scope only, so the filter never matches).")
		}
		seen := map[string]bool{}
		for _, m := range eventFieldRefRegex.FindAllStringSubmatch(filter, -1) {
			field := m[1]
			if knownEventTriggerFields[field] || seen[field] {
				continue
			}
			seen[field] = true
			issues = append(issues, fmt.Sprintf("trigger filter references `event.%s`, which is not a real event field — the trigger will never fire. Call get_event_trigger_schema for the available fields (for k8s reasons use event.title / event.description / event.labels.alertname).", field))
		}
		if strings.Contains(filter, "event.cluster") && uuidRegex.MatchString(filter) {
			issues = append(issues, "trigger filter compares `event.cluster` to a UUID — cluster is a NAME (e.g. \"prod-cluster\"), never an account/cluster UUID.")
		}
	}
	return issues
}

// eventTriggerLintMessage formats lint issues into a validation-style failure the agent must fix
// before finalizing, so a structurally-valid-but-dead trigger is not saved as ACTIVE.
func eventTriggerLintMessage(issues []string) string {
	return "Validation FAILED (event trigger): the structure is valid but the event trigger would never fire as written:\n- " +
		strings.Join(issues, "\n- ") +
		"\n\nFix the trigger filter (call get_event_trigger_schema for the real fields and label keys), then call validate again."
}

// toolValidate validates the current working workflow via the runbook-server API.
func (a *WorkflowBuilderAgent) toolValidate(ctx *security.RequestContext) string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	// Resolve cloud-account display names → UUIDs BEFORE the server sees the definition.
	// This same swap runs again at save time, but the save is too late to help the loop: the
	// runbook server validates account_id as a Postgres uuid, so a display name reaches
	// validate as `invalid input syntax for type uuid: "k8s-dev" (22P02)` — an error the model
	// cannot act on, and whose observed recovery was to delete account_id entirely (#35391).
	if resolveErr := a.resolveAccountIdsInWorkingWorkflow(ctx); resolveErr != nil {
		return fmt.Sprintf("Validation FAILED: %s\n\nFix the `account_id` on the named task(s) with modify_task, then call validate again.", resolveErr.Error())
	}

	// A channel the user named in a clarifying answer is written by name; put its id in place.
	rewriteChatChannels(a.state.WorkingWorkflow, a.state.ChatChannels)

	// A Slack DM to a name fails every run with "User not found": put the member id in place or fail.
	if issues := a.settleChatUserIds(ctx); len(issues) > 0 {
		return chatUserLintMessage(issues)
	}

	// Local account lint: a cloud-CLI task with no resolvable account saves as an automation
	// that looks live and runs against nothing. The server accepts both shapes (#35391).
	if accountIssues := a.lintCloudAccountIds(ctx, a.state.WorkingWorkflow); len(accountIssues) > 0 {
		return cloudAccountLintMessage(accountIssues)
	}

	// Local event-trigger lint: the server validates structure but accepts filters that reference
	// non-existent fields (which save as ACTIVE-but-dead). Surface those so the agent fixes them.
	triggerIssues := lintEventTriggers(a.state.WorkingWorkflow)

	validateResp, err := tools.DoRunbookRequest("POST", "workflows/validate", a.state.WorkingWorkflow, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		errMsg := common.SanitizeErrorMessage(err.Error())

		if strings.Contains(errMsg, "an input default is used as written") {
			return fmt.Sprintf("Validation FAILED: %s\n\nOnly init_workflow changes inputs: call it with just \"inputs\", giving each named input no default and \"required\": false. Then, with set_task_params, make the step that reads the input fall back to the template, as in {{ Inputs.<id> or Configs.<key> }}, so a caller can still override it. Call validate again.", errMsg)
		}

		// The account has no integration of the kind a step needs. No edit fixes that, and the
		// obvious workarounds — a {{ Configs.* }} placeholder or an integration of another kind —
		// produce an automation that cannot run (#42204).
		if strings.Contains(errMsg, "integration connected") {
			return fmt.Sprintf("Validation FAILED: %s\n\nThis account has no integration of the kind this step needs, so the step cannot work. Do not replace it with a {{ Configs.* }} placeholder or an integration of another kind. Stop building and give your final answer: tell the user which integration to connect under Integrations, then to ask again.", errMsg)
		}

		// Structural errors (missing depends_on, unknown task types, bad params) are always hard failures.
		// These indicate real bugs in the workflow definition that must be fixed.
		structuralErrorPatterns := []string{
			"depends_on",
			"references Tasks[",
			"unknown type",
			"duplicate task ID",
			"circular dependency",
			"parameters validation failed",
			"non-existent task",
			// Widened: runtime/engine errors that are unambiguously real and must never soft-pass.
			"template execution panic",
			"workflow stalled",
			"matrix",
			"failed to process",
		}
		for _, pattern := range structuralErrorPatterns {
			if strings.Contains(errMsg, pattern) {
				return fmt.Sprintf("Validation FAILED: %s\n\nThis is a structural error that must be fixed. Use modify_task to correct the issue, then call validate again.", errMsg)
			}
		}

		// Template rendering errors are fail-closed. Only defer the narrow case where the
		// expression genuinely references a runtime value (task output / config / input) that
		// cannot be evaluated statically. A template error that carries a syntax/filter marker
		// (bad filter, unsupported JMESPath projection, malformed expression) is a REAL bug and
		// must fail even though it shares the "unable to execute template" prefix — otherwise a
		// typo'd template soft-passes and only breaks at execution time.
		// NOTE: fully disambiguating ambiguous template errors needs an execution-grounded
		// dry-run (#31496); until then we err toward failing closed.
		if strings.Contains(errMsg, "unable to execute template") {
			if isRealTemplateSyntaxError(errMsg) || !referencesRuntimeValue(errMsg) {
				return fmt.Sprintf("Validation FAILED: %s\n\nThis template expression could not be evaluated and does not clearly reference a runtime value, so it is treated as a real error. Fix the template (check filters, expression syntax, and that any Tasks/Configs/Inputs reference is correct), then call validate again.", errMsg)
			}
			if len(triggerIssues) > 0 {
				return eventTriggerLintMessage(triggerIssues)
			}
			return "Validation OK (with template warnings). Some template expressions cannot be evaluated during validation because they reference runtime values (task outputs, configs, inputs). They will resolve correctly at execution time. The automation structure is valid. Proceed to finalize."
		}
		return fmt.Sprintf("Validation FAILED: %s", errMsg)
	}

	if msg := blockingLintMessage(validateResp, a.runsOnCustomerSide(ctx)); msg != "" {
		return msg
	}
	if len(triggerIssues) > 0 {
		return eventTriggerLintMessage(triggerIssues)
	}
	return "Validation OK. The automation is valid."
}

// blockingLintWarningCodes are the runbook-server lint warnings the builder must
// clear before finishing. For a person they are warnings — the definition saves
// and may run — but an automation the builder hands over with one of these runs
// as nobody intended: a script that signs itself in, or a switch branch that
// fails on a dependency it can never see.
var blockingLintWarningCodes = map[string]bool{
	"script_login_code":        true,
	"switch_target_depends_on": true,
}

// blockingLintMessage turns the known warnings in a successful validate response
// into a validation failure the loop must fix. "" when there are none.
//
// Login code only blocks on Nudgebee's own executor, where the step already runs
// as its account and a second sign-in cannot work. On the agent or a VM the
// script runs as that machine, and assuming another role there can be deliberate,
// so it stays a warning. runsOnCustomerSide reports that for a task id.
func blockingLintMessage(validateResp []byte, runsOnCustomerSide func(taskID string) bool) string {
	var body struct {
		Warnings []struct {
			Code    string `json:"code"`
			TaskID  string `json:"task_id"`
			Message string `json:"message"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal(validateResp, &body); err != nil {
		return ""
	}
	var lines []string
	for _, w := range body.Warnings {
		if !blockingLintWarningCodes[w.Code] {
			continue
		}
		if w.Code == "script_login_code" && runsOnCustomerSide != nil && runsOnCustomerSide(w.TaskID) {
			continue
		}
		lines = append(lines, "- "+w.Message)
	}
	if len(lines) == 0 {
		return ""
	}
	return "Validation FAILED:\n" + strings.Join(lines, "\n") +
		"\n\nFix each named task (set_task_params or modify_task), then call validate again."
}

// customerSideExecutors run a script on the customer's own machines — the agent
// inside their cluster, or a VM — rather than on Nudgebee's executor.
var customerSideExecutors = map[string]bool{
	"agent": true, "ssh": true, "aws_ssm": true, "azure_run_command": true, "gcp_compute_ssh": true,
}

// runsOnCustomerSide reports, per task id of the working automation, whether the
// step runs on the customer's side. An empty executor_type takes the account's
// default: the agent for a Kubernetes account, Nudgebee's executor for a cloud one.
func (a *WorkflowBuilderAgent) runsOnCustomerSide(ctx *security.RequestContext) func(taskID string) bool {
	kind := map[string]string{}
	if configs, err := toolcore.ListAllToolConfigs(ctx, a.accountId); err == nil {
		for _, cfg := range configs {
			if cloudAccountConfigTypes[strings.ToLower(cfg.Schema.ConfigType)] {
				if id := cloudAccountId(cfg); id != "" {
					kind[id] = strings.ToLower(cfg.Schema.ConfigType)
				}
			}
		}
	}
	params := map[string]map[string]interface{}{}
	definition, _ := a.state.WorkingWorkflow["definition"].(map[string]interface{})
	tasks, _ := definition["tasks"].([]interface{})
	walkTaskMaps(tasks, func(task map[string]interface{}) {
		if id, _ := task["id"].(string); id != "" {
			p, _ := task["params"].(map[string]interface{})
			params[id] = p
		}
	})
	return func(taskID string) bool {
		p := params[taskID]
		executor, _ := p["executor_type"].(string)
		if executor != "" {
			return customerSideExecutors[strings.ToLower(executor)]
		}
		accountId, _ := p["account_id"].(string)
		if accountId == "" {
			accountId = a.accountId
		}
		return kind[accountId] == "k8s"
	}
}

// dryRunBuilderTimeout bounds the synchronous dry-run call from the builder loop. The
// runbook dry-run handler can block up to its own ceiling; most automations finish in
// seconds. A longer one is reported as still-running rather than hanging the loop.
const dryRunBuilderTimeout = 3 * time.Minute

// toolDryRun executes the current automation against the runbook engine WITHOUT
// persisting external side effects, returning per-task status/errors. This is how the
// editor's assistant verifies an automation works and diagnoses a failure with real
// execution evidence (the engine supports dry-run even though there is no "dry-run
// mode" baked into the definition). The dry-run endpoint takes the inner definition.
func (a *WorkflowBuilderAgent) toolDryRun(ctx *security.RequestContext, args map[string]interface{}) string {
	// runbook-server refuses it too; this saves the call and tells the model not to retry.
	if !tools.AIDryRunEnabled(ctx) {
		return "Dry-run NOT started: dry runs from the AI assistant are turned off in this tenant (most steps would run for real). Tell the user they can use the Dry run button in the automation editor; do not retry."
	}
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	// WorkingWorkflow is the full workflow object ({name, definition, ...}); the
	// dry-run endpoint expects {definition: <inner>}. Fall back to sending the whole
	// thing if there's no nested definition key.
	var definition any = a.state.WorkingWorkflow
	if inner, ok := a.state.WorkingWorkflow["definition"]; ok {
		definition = inner
	}
	body := map[string]any{"definition": definition}
	if name, ok := a.state.WorkingWorkflow["name"].(string); ok && name != "" {
		body["name"] = name
	}
	// "Test it with namespace=X" is only testable if X reaches the run; without
	// inputs every dry-run used the defaults, whatever the user asked for.
	if inputs, ok := args["inputs"].(map[string]interface{}); ok && len(inputs) > 0 {
		body["inputs"] = inputs
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), dryRunBuilderTimeout)
	defer cancel()

	resp, err := tools.DoRunbookRequestWithContext(reqCtx, "POST", "workflows/dry-run", body, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return fmt.Sprintf("Dry-run is still running after %s — this automation is long-running. Trigger it as a real run and inspect the execution instead.", dryRunBuilderTimeout)
		}
		return fmt.Sprintf("Dry-run FAILED to start: %s", common.SanitizeErrorMessage(err.Error()))
	}
	return "Dry-run complete. Result (per-task status and errors):\n" + tools.SummarizeDryRunResponse(resp)
}

// isRealTemplateSyntaxError reports whether an "unable to execute template" error carries a marker
// of a genuine syntax/filter mistake (bad filter, unsupported JMESPath/JSONPath projection,
// malformed expression) rather than a value that is merely unknown until execution time. Such
// errors must fail validation — soft-passing them ships a template that only breaks at run time.
func isRealTemplateSyntaxError(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	markers := []string{
		"invalid expression",
		"unexpected",
		"unable to parse",
		"syntax error",
		"no filter named",
		"unknown filter",
		"filter not found",
		"invalid filter",
		"tojson", // common mistake: `tojson` instead of the supported `to_json`
		"[*]",    // JMESPath/JSONPath projections are not valid Jinja2 and fail validation
		"[?",
		"near \"",
	}
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// referencesRuntimeValue reports whether a template error clearly involves a value only known at
// execution time (task output / config / input). Those legitimately cannot render during static
// validation, so they are safe to defer to execution.
func referencesRuntimeValue(errMsg string) bool {
	markers := []string{"Tasks[", "Tasks.", "Configs.", "Inputs.", ".output", "runtime"}
	for _, m := range markers {
		if strings.Contains(errMsg, m) {
			return true
		}
	}
	return false
}

// toolFinalize returns the complete workflow JSON.
func (a *WorkflowBuilderAgent) toolFinalize() string {
	if a.state.WorkingWorkflow == nil {
		return "Error: automation not initialized."
	}

	result, err := json.MarshalIndent(a.state.WorkingWorkflow, "", "  ")
	if err != nil {
		return fmt.Sprintf("Error marshaling automation: %v", err)
	}
	return string(result)
}

// toolListExecutions lists recent runs of the current workflow. Fix mode only —
// requires a.state.WorkflowId to be set by handleEditEntry.
func (a *WorkflowBuilderAgent) toolListExecutions(ctx *security.RequestContext, args map[string]interface{}) string {
	if a.state.WorkflowId == "" {
		return "Error: no workflow id in context. This tool is only usable when debugging an existing automation."
	}

	queryParams := []string{}
	if val, ok := args["status"].(string); ok && val != "" {
		queryParams = append(queryParams, fmt.Sprintf("status=%s", val))
	}
	limit := "10"
	if val, ok := args["limit"]; ok {
		limit = fmt.Sprintf("%v", val)
	}
	queryParams = append(queryParams, fmt.Sprintf("limit=%s", limit))

	path := fmt.Sprintf("workflows/%s/runs?%s", a.state.WorkflowId, strings.Join(queryParams, "&"))
	resp, err := tools.DoRunbookRequest("GET", path, nil, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return fmt.Sprintf("Error listing executions: %v", err)
	}
	return string(resp)
}

// toolGetExecution returns the detailed event log for a specific run. Fix mode only.
// Large string fields are truncated to keep the LLM context manageable.
func (a *WorkflowBuilderAgent) toolGetExecution(ctx *security.RequestContext, args map[string]interface{}) string {
	if a.state.WorkflowId == "" {
		return "Error: no workflow id in context. This tool is only usable when debugging an existing automation."
	}
	executionId, _ := args["execution_id"].(string)
	if executionId == "" {
		return "Error: 'execution_id' is required"
	}

	path := fmt.Sprintf("workflows/%s/runs/%s", a.state.WorkflowId, executionId)
	resp, err := tools.DoRunbookRequest("GET", path, nil, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return fmt.Sprintf("Error fetching execution %s: %v", executionId, err)
	}
	return compactExecutionJSON(withoutDefinition(resp), 4096)
}

// withoutDefinition drops the automation definition a run echoes back. The loop
// already holds the working definition, and on an automation of long scripts the
// echo alone made single observations hundreds of KB — enough to time out the
// next model call.
func withoutDefinition(raw []byte) []byte {
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return raw
	}
	if _, ok := data["definition"]; !ok {
		return raw
	}
	delete(data, "definition")
	out, err := json.Marshal(data)
	if err != nil {
		return raw
	}
	return out
}

// compactExecutionJSON truncates oversized string fields in an execution detail blob
// (e.g. multi-MB stdout) to keep the LLM context manageable. Returns raw bytes if
// the response isn't valid JSON.
func compactExecutionJSON(raw []byte, maxStringBytes int) string {
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return string(raw)
	}
	out, err := json.MarshalIndent(truncateStringsInValue(data, maxStringBytes), "", "  ")
	if err != nil {
		return string(raw)
	}
	return string(out)
}

func truncateStringsInValue(v any, maxBytes int) any {
	switch val := v.(type) {
	case string:
		if len(val) > maxBytes {
			return core.TruncateMiddle(val, maxBytes/2, maxBytes/2)
		}
		return val
	case map[string]any:
		for k, vv := range val {
			val[k] = truncateStringsInValue(vv, maxBytes)
		}
		return val
	case []any:
		for i, vv := range val {
			val[i] = truncateStringsInValue(vv, maxBytes)
		}
		return val
	default:
		return val
	}
}

// executeWorkflowTool dispatches a tool call to the appropriate handler.
func (a *WorkflowBuilderAgent) executeWorkflowTool(ctx *security.RequestContext, toolName string, toolInput string, cachedTaskTypes string) string {
	// Parse tool input as JSON
	var args map[string]interface{}
	if toolInput != "" {
		if err := json.Unmarshal([]byte(toolInput), &args); err != nil {
			// Try to handle non-JSON inputs. Log first: this branch used to swallow the
			// payload whole, so a run where every add_task failed with "task 'id' is
			// required" left no way to tell a malformed <tool_input> from a wrong key
			// name (#35390). The preview is capped because a task payload can be large.
			if ctx != nil {
				ctx.GetLogger().Warn("workflow_builder: tool input is not valid JSON, wrapping as {\"input\": ...}",
					"tool", toolName, "error", err, "input_preview", core.TruncateHead(toolInput, 500))
			}
			args = map[string]interface{}{"input": toolInput}
		}
	}
	if args == nil {
		args = map[string]interface{}{}
	}

	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "init_workflow":
		return a.toolInitWorkflow(ctx, args)
	case "add_task":
		return a.toolAddTask(ctx, args)
	case "add_tasks":
		return a.toolAddTasks(ctx, args)
	case "get_task":
		return a.toolGetTask(args)
	case "modify_task":
		return a.toolModifyTask(ctx, args)
	case "set_task_params":
		return a.toolSetTaskParams(ctx, args)
	case "delete_task":
		return a.toolDeleteTask(args)
	case "list_tasks":
		return a.toolListTasks(args)
	case "get_task_schema":
		return a.toolGetTaskSchema(args, cachedTaskTypes)
	case "get_event_trigger_schema":
		return a.toolGetEventTriggerSchema(ctx)
	case "validate":
		result := a.toolValidate(ctx)
		// Taken after the call: validate itself rewrites account names to ids.
		a.validatedSnapshot = ""
		if strings.HasPrefix(result, "Validation OK") {
			a.validatedSnapshot = a.workflowSnapshot()
		}
		return result
	case "dry_run":
		return a.toolDryRun(ctx, args)
	case "finalize":
		// Capture the agent's plain-language explanation of the change so finalizeWithAutoSave can
		// surface the reasoning/approach in the summary instead of just "has been updated".
		if cs, ok := args["change_summary"].(string); ok {
			a.changeSummary = strings.TrimSpace(cs)
		}
		// finalize is the loop's commit point: only a finalized loop may persist
		// mutated working state (see resolveToolLoopOutcome).
		//
		// Re-finalizing an unchanged definition is a no-op that reads as success, which is
		// how one build spent nine calls in 31 seconds re-marshalling the same 2520 bytes
		// (#35390). The result is deliberately not the JSON: an identical reply is exactly
		// what invites another identical call.
		snapshot := a.workflowSnapshot()
		if a.loopFinalized && snapshot != "" && snapshot == a.finalizedSnapshot {
			if ctx != nil {
				ctx.GetLogger().Warn("workflow_builder: repeated finalize on an unchanged automation", "mode", a.state.Mode)
			}
			return "Error: this automation was already finalized and nothing has changed since. finalize does not save " +
				"by itself, so calling it again changes nothing. Emit your <final_answer> now."
		}
		a.loopFinalized = true
		a.finalizedSnapshot = snapshot
		return a.toolFinalize()
	case "list_executions":
		return a.toolListExecutions(ctx, args)
	case "get_execution":
		return a.toolGetExecution(ctx, args)
	default:
		return fmt.Sprintf("Unknown tool: '%s'. Available tools: init_workflow, add_task, add_tasks, get_task, modify_task, set_task_params, delete_task, list_tasks, get_task_schema, get_event_trigger_schema, validate, dry_run, finalize, list_executions, get_execution", toolName)
	}
}

// persistBuildToolCall records a single build-tool invocation to llm_conversation_tool_calls so a
// build is debuggable from the database. The bespoke runToolLoop calls the build tools as plain
// methods (not framework NBTools), so it bypasses the planner's automatic tool-call persistence and
// previously left zero rows across every build (#31492). Best-effort: a persistence failure or an
// unavailable DAO must never break the build itself.
func (a *WorkflowBuilderAgent) persistBuildToolCall(ctx *security.RequestContext, request core.NBAgentRequest, toolName, toolInput, thought, observation string) {
	// Skip when any identifier the row requires is missing: conversation_id, message_id and
	// agent_id are uuid columns that reject empty strings, and a row without them is unattributable
	// anyway. Persistence is best-effort observability and must never block the build.
	if request.ConversationId == "" || request.MessageId == "" || request.AgentId == "" || request.AccountId == "" {
		return
	}
	dao := core.GetConversationDao()
	if dao == nil {
		return
	}
	status := toolcore.NBToolResponseStatusSuccess
	if strings.HasPrefix(observation, "Error") || strings.Contains(observation, "Validation FAILED") || strings.HasPrefix(observation, "Unknown tool") {
		status = toolcore.NBToolResponseStatusError
	}
	// Fresh tool_id per call so each iteration is its own row (the upsert key includes tool_id).
	if err := dao.SaveConversationToolCall(
		request.ConversationId, request.AccountId, request.UserId, request.MessageId, request.AgentId,
		uuid.New().String(), toolName, toolInput, thought, "", observation,
		status, toolcore.NBToolTypeTool, nil, nil, nil, nil,
	); err != nil {
		ctx.GetLogger().Warn("workflow_builder: failed to persist build tool call", "tool", toolName, "error", err)
	}
}

// observationHistoryWindow is how many of the most recent tool observations stay verbatim in the
// tool-loop history. The loop re-sends its whole message slice on every iteration, so a task
// schema or workflow dump left verbatim in an early observation is paid for again on each of the
// remaining iterations — input cost quadratic in loop length (#31500). Older observations are
// shrunk to a head snippet: the model needs to remember that it ran the tool and roughly what came
// back, not the full payload.
const observationHistoryWindow = 3

// trimmedObservationHeadBytes is how much of an older observation survives trimming. Sized so the
// informative head of the biggest observations survives — the leading fields of a task schema, the
// status and first failing task of an execution blob, a whole validate report — while still cutting
// a typical schema by well over 80%. What the model concluded from the full payload is not lost
// either way: its own reasoning rides in the assistant turns, which are never trimmed.
const trimmedObservationHeadBytes = 1000

// staleObservationTrimBatchBytes is how much trimming has to save before it runs. Rewriting an
// observation changes the prompt from that message on, and the provider's prompt cache only covers
// what comes before the first change — so trimming the one observation that just left the window on
// every step kept the cached prefix at roughly the system prompt, under Gemini's ~16k-token floor,
// and builder steps cached nothing (#39972). Letting stale observations pile up to this many
// trimmable bytes and then trimming them all at once keeps the history append-only between
// batches. ~14k tokens of stale payload at most: simulated builds cost 10–40% less input than
// trimming every step, and grow far less than never trimming.
const staleObservationTrimBatchBytes = 48000

// loopObservation records where a tool observation landed in the tool-loop message history and
// what it contained, so trimStaleObservations can rewrite that message in place later.
type loopObservation struct {
	msgIdx  int
	tool    string
	body    string
	trimmed bool
}

// trimStaleObservations shrinks every observation that has fallen out of the recent window to a
// head snippet, rewriting its message in place — but only once that saves at least
// staleObservationTrimBatchBytes, so the history changes in rare batches rather than on every step.
// Trimming is one-way and idempotent — an already trimmed observation is skipped — so the whole
// loop costs one pass per observation. Any anti-thrash nudge appended to a trimmed observation goes
// with it; the nudge was a signal for the iteration it was delivered on. Between batches an old
// nudge can sit outside the window untrimmed — it was true when sent and still reads as history.
func trimStaleObservations(messages []llms.MessageContent, observations []loopObservation) {
	saving := 0
	for i := 0; i < len(observations)-observationHistoryWindow; i++ {
		if o := observations[i]; !o.trimmed && len(o.body) > trimmedObservationHeadBytes {
			saving += len(o.body) - trimmedObservationHeadBytes
		}
	}
	if saving < staleObservationTrimBatchBytes {
		return
	}
	for i := 0; i < len(observations)-observationHistoryWindow; i++ {
		o := &observations[i]
		if o.trimmed {
			continue
		}
		o.trimmed = true
		if len(o.body) <= trimmedObservationHeadBytes {
			continue
		}
		head := core.TruncateHead(o.body, trimmedObservationHeadBytes)
		messages[o.msgIdx] = llms.TextParts(llms.ChatMessageTypeHuman, fmt.Sprintf(
			"<observation>%s\n[earlier %s result truncated to save context — %d of %d characters shown]</observation>",
			head, o.tool, len(head), len(o.body)))
	}
}

// firstStep cuts a model reply down to its first step and closes the tags the stop words
// consumed, so the XML can be parsed.
//
// A reply is meant to hold one tool call or one final answer. The model sometimes writes out a
// whole run instead — a tool call, the result it imagines, the next call, and so on, each in a
// new <thought_action> it never closes, sometimes ending in an empty <final_answer>. Only the
// first call can be run; the rest is the model talking to itself about results that do not
// exist. Read whole, such a reply ran its first call, dropped the others without a word, and —
// when an empty <final_answer> trailed it — ended the build with a closing tag as its answer.
func firstStep(content string) string {
	// A call starts at the <action> that names a tool. An <action> that names none is text.
	action := -1
	if name := strings.Index(content, "<tool_name>"); name >= 0 {
		action = strings.LastIndex(content[:name], "<action>")
	}
	final := strings.Index(content, "<final_answer>")

	step := content
	switch {
	case action >= 0 && (final < 0 || action < final):
		// A tool call comes first.
		step = strings.TrimRight(content[:action+callEnd(content[action:])], " \t\r\n") + "</action>"
	case final >= 0:
		// A final answer comes first. One with nothing in it is not an answer.
		answer := content[final+len("<final_answer>"):]
		if i := strings.Index(answer, "</final_answer>"); i >= 0 {
			answer = answer[:i]
		}
		step = content[:final]
		if strings.TrimSpace(answer) != "" {
			step += "<final_answer>" + answer + "</final_answer>"
		}
	}
	if strings.Contains(step, "<thought_action>") && !strings.Contains(step, "</thought_action>") {
		step += "</thought_action>"
	}
	return step
}

// callEnd is where the tool call that opens call ends.
//
// A call ends with its input. Whatever the input holds is part of the call, so a script or a
// message that happens to contain one of the loop's own tags does not cut it short. A call
// whose input is missing or never closes ends at its closing tag, or failing that where the
// next step or a final answer begins.
func callEnd(call string) int {
	if name := strings.Index(call, "</tool_name>"); name >= 0 {
		input := name + len("</tool_name>")
		input += len(call[input:]) - len(strings.TrimLeft(call[input:], " \t\r\n"))
		if strings.HasPrefix(call[input:], "<tool_input>") {
			if i := strings.Index(call[input:], "</tool_input>"); i >= 0 {
				return input + i + len("</tool_input>")
			}
		}
	}
	if i := strings.Index(call, "</action>"); i >= 0 {
		return i
	}
	end := len(call)
	for _, next := range []string{"<thought_action>", "<final_answer>"} {
		if i := strings.Index(call, next); i >= 0 && i < end {
			end = i
		}
	}
	return end
}

// toolLoopStopWords end a reply after its first step. The model does not write <observation>
// (code injects it), so that cannot be the stop word: without one the model repeated the same
// tool call until it ran out of output tokens. </thought_action> alone is not enough either:
// the model can open a new <thought_action> without closing the last one and write out a whole
// run in one reply. It does close </action>, so that ends the reply at its first call;
// firstStep handles a reply that got past the stop words anyway.
var toolLoopStopWords = []string{"</action>", "</thought_action>", "</final_answer>"}

// toolLoopTurn asks the model for the tool loop's next step.
func (a *WorkflowBuilderAgent) toolLoopTurn(ctx *security.RequestContext, request core.NBAgentRequest, messages []llms.MessageContent, lowReasoning bool) (*llms.ContentResponse, error) {
	if a.toolLoopModel != nil {
		return a.toolLoopModel(messages)
	}
	thinkingLevel := ""
	if lowReasoning {
		thinkingLevel = lowReasoningLevel(llmruntime.GetLLMModelName(ctx, request.AccountId, "", a.GetName(), true, request.ConversationId))
	}
	// Cap max tokens at 8192 — a single tool call or final answer never needs more.
	return llmruntime.GenerateAndTrackLLMContent(ctx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.AgentId, true, messages, false, llms.WithTemperature(0.0), llms.WithStopWords(toolLoopStopWords), llms.WithMaxTokens(8192), llmruntime.WithThinkingLevel(thinkingLevel))
}

// lowReasoningLevel is the reasoning level to ask of model for a step that needs little
// reasoning: low where the model's default is higher, and no setting at all otherwise. Asking a
// model that does not reason by default for "low" would switch reasoning on and make the step
// slower, not faster.
func lowReasoningLevel(model string) string {
	level := llmruntime.GetLlmDefaultThinkingLevel(model)
	// The operator's override replaces the default of a model that has one.
	if level != "" && config.Config.LlmProviderThinkingLevel != "" {
		level = config.Config.LlmProviderThinkingLevel
	}
	switch strings.ToLower(level) {
	case llmruntime.ThinkingLevelMedium, llmruntime.ThinkingLevelHigh:
		return llmruntime.ThinkingLevelLow
	}
	return ""
}

// sizedStepBudget is the step budget of a loop that builds or edits the working automation.
func (a *WorkflowBuilderAgent) sizedStepBudget() int {
	return toolLoopStepBudget(a.state.WorkingWorkflow)
}

// fixedStepBudget is the step budget of a loop that only answers a question: the definition is
// already in its prompt, so the work does not grow with the automation.
func fixedStepBudget() int {
	return toolLoopBaseSteps
}

// toolLoopOptions is what differs between the tool loop's callers.
type toolLoopOptions struct {
	// stepBudget is read again on every step — see toolLoopStepBudget. Unset means the fixed
	// budget.
	stepBudget func() int

	// commitOnFinalize ends the loop when finalize succeeds on a definition that has passed
	// validate as it stands, and returns that definition without asking the model for a closing
	// answer. That closing answer is the whole definition typed out again — about a minute on a
	// sixteen-task automation — and a copy that differed would be saved without having passed
	// validate. A finalize on anything else leaves the loop to run on as it always has.
	//
	// Only a build may set it. Every part of a new automation is set through tools — name,
	// triggers, inputs and settings by init_workflow, tasks by the task tools — but no tool
	// changes the triggers, settings or name of an existing one, so an edit still makes
	// those changes in its closing answer.
	commitOnFinalize bool

	// lowReasoning asks the model for its low reasoning level on each step — see
	// lowReasoningLevel. A build carries out a plan the user has already approved, so its steps
	// are transcription rather than design, and at the default level the model paused before
	// every one of them — over half a minute before validate.
	lowReasoning bool
}

// runToolLoop runs an agentic tool-calling loop where the LLM reasons step-by-step
// and calls workflow manipulation tools. This follows the same XML format as the ReAct planner.
func (a *WorkflowBuilderAgent) runToolLoop(ctx *security.RequestContext, request core.NBAgentRequest, systemPrompt string, userMessage string, opts toolLoopOptions) (string, error) {
	if opts.stepBudget == nil {
		opts.stepBudget = fixedStepBudget
	}
	// Fresh commit marker for this loop — set only by a finalize tool call.
	a.loopFinalized = false
	a.finalizedSnapshot = ""
	a.validatedSnapshot = ""
	// Fresh correction budget per loop, so an edit turn is not penalised by a build turn.
	a.triggerShapeRejections = 0

	// Task types back every get_task_schema call and the schema-driven validation hints. Shared
	// with the intent/planning phases through the per-turn memo.
	cachedTaskTypes := a.fetchTaskRegistry(ctx)

	dryRunOn := tools.AIDryRunEnabled(ctx)
	toolDescriptions := getWorkflowToolDescriptions(dryRunOn)
	if !dryRunOn {
		systemPrompt = withoutBuilderDryRun(systemPrompt)
	}

	fullSystemPrompt := fmt.Sprintf(`%s

AVAILABLE TOOLS:
%s

RESPONSE FORMAT:
When you need to use a tool, respond with:
<thought_action>
<thought>Your reasoning about what to do next</thought>
<action>
    <tool_name>tool_name_here</tool_name>
    <tool_input>{"param": "value"}</tool_input>
</action>
</thought_action>

When you are done, respond with:
<final_answer>
<content>The complete workflow JSON here (after building or changing the automation) — or your prose answer when the request needed no change (a question, a test report, etc.)</content>
</final_answer>

RULES:
- Call ONE tool at a time, then wait for the observation.
- Do NOT generate <observation> tags — I will provide them.
- Do NOT output both <thought_action> and <final_answer> in the same response.
- Call validate before finalize.
- When you call finalize, pass change_summary: a short plain-language explanation of what you changed/built and why.
- Call finalize to return the completed workflow — put the JSON inside <content>.`, systemPrompt, toolDescriptions)

	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, core.WithAgentInstructions(request, fullSystemPrompt)),
		llms.TextParts(llms.ChatMessageTypeHuman, userMessage),
	}

	// Anti-thrash tracking: weaker models can loop on read-only inspection tools (e.g. repeated
	// get_task_schema) and burn every iteration without ever committing a mutation or finishing.
	// Track exact-duplicate calls and the length of the current read-only streak so we can nudge
	// the model decisively toward acting (mutate → validate → finalize) or finishing.
	toolCallSeen := map[string]int{}
	readOnlyToolStreak := 0

	// Observation history, oldest first — see trimStaleObservations.
	var observations []loopObservation

	i := 0
	for ; i < opts.stepBudget(); i++ {
		result, err := a.toolLoopTurn(ctx, request, messages, opts.lowReasoning)
		if err != nil {
			return "", fmt.Errorf("tool loop LLM call failed (iteration %d): %w", i+1, err)
		}

		content := ""
		if len(result.Choices) > 0 {
			// Keep the reply's first step only, with the closing tags the stop words consumed.
			content = firstStep(result.Choices[0].Content)
		}
		if strings.TrimSpace(content) == "" {
			ctx.GetLogger().Warn("workflow_builder: empty LLM response in tool loop", "iteration", i+1)
			// Retry with a nudge — use non-empty AI text to avoid Google AI CountTokens
			// crash on empty model parts.
			messages = append(messages,
				llms.TextParts(llms.ChatMessageTypeAI, "I need to continue processing."),
				llms.TextParts(llms.ChatMessageTypeHuman, "Please continue. Use a tool or provide your final answer."),
			)
			continue
		}

		// Check for final answer
		finalContent := core.FinalAnswerContent(content, common.XmlExtractTagContent)
		if finalContent == "" {
			finalContent = common.XmlExtractTagContent(content, "final_answer")
		}
		if finalContent != "" && strings.Contains(content, "<final_answer>") {
			// Clean up markdown code blocks if present
			finalContent = strings.TrimPrefix(finalContent, "```json")
			finalContent = strings.TrimPrefix(finalContent, "```")
			finalContent = strings.TrimSuffix(finalContent, "```")
			finalContent = strings.TrimSpace(finalContent)
			if correction := a.triggerShapeCorrection(ctx, finalContent); correction != "" {
				messages = append(messages,
					llms.TextParts(llms.ChatMessageTypeAI, finalContent),
					llms.TextParts(llms.ChatMessageTypeHuman, correction),
				)
				continue
			}
			return finalContent, nil
		}

		// Parse tool call
		// Normalised the way the dispatcher reads it, so the checks below see the same tool.
		toolName := strings.ToLower(strings.TrimSpace(common.XmlExtractTagContent(content, "tool_name")))
		toolInput := common.XmlExtractTagContent(content, "tool_input")

		if toolName == "" {
			// No tool call and no final answer — check if content looks like raw JSON (workflow).
			// Validate strictly: must be valid JSON with both "name" and "definition" keys.
			if isRawWorkflowJSON(content) {
				raw := strings.TrimSpace(content)
				if correction := a.triggerShapeCorrection(ctx, raw); correction != "" {
					messages = append(messages,
						llms.TextParts(llms.ChatMessageTypeAI, raw),
						llms.TextParts(llms.ChatMessageTypeHuman, correction),
					)
					continue
				}
				return raw, nil
			}

			// Nudge the LLM to use a tool or finish
			messages = append(messages,
				llms.TextParts(llms.ChatMessageTypeAI, content),
				llms.TextParts(llms.ChatMessageTypeHuman, "Please use a tool (init_workflow, add_task, get_task_schema, validate, finalize, etc.) or provide your <final_answer>."),
			)
			continue
		}

		// Execute the tool
		ctx.GetLogger().Info("workflow_builder: tool call", "tool", toolName, "iteration", i+1)
		thought := common.XmlExtractTagContent(content, "thought")
		observation := a.executeWorkflowTool(ctx, toolName, toolInput, cachedTaskTypes)
		if toolName == "add_tasks" && len(a.batchResults) > 0 {
			// One history row per task, recorded as add_task: the rows are what the progress
			// counter and later debugging read, and both are per task.
			for _, result := range a.batchResults {
				a.persistBuildToolCall(ctx, request, "add_task", result.input, thought, result.observation)
			}
		} else {
			a.persistBuildToolCall(ctx, request, toolName, toolInput, thought, observation)
		}

		// A build ends at a finalize call once the definition as it stands has been both
		// finalized and validated — whichever of the two came first.
		if opts.commitOnFinalize && toolName == "finalize" && a.loopFinalized &&
			a.finalizedSnapshot != "" && a.finalizedSnapshot == a.validatedSnapshot {
			if definition := a.toolFinalize(); isRawWorkflowJSON(definition) {
				return definition, nil
			}
		}

		// Anti-thrash: detect an exact-duplicate call or a long run of read-only inspection with no
		// progress, and append a decisive nudge so weak models stop exploring and either apply the
		// change (mutate → validate → finalize) or emit their <final_answer>.
		sig := toolName + "|" + strings.TrimSpace(toolInput)
		toolCallSeen[sig]++
		switch toolName {
		case "get_task_schema", "get_task", "list_tasks", "list_executions", "get_execution":
			readOnlyToolStreak++
		default:
			readOnlyToolStreak = 0
		}
		nudge := ""
		switch {
		case toolCallSeen[sig] >= 2:
			nudge = "\nNOTE: you already ran this exact tool call — the result is unchanged. Do NOT repeat it. Take the next concrete step now: apply the requested change (add_task / modify_task / delete_task), then validate, then finalize. If no change is needed, give your final answer now."
		case readOnlyToolStreak >= readOnlyToolStreakThreshold:
			nudge = "\nNOTE: you have gathered enough information. Stop inspecting and act now: apply the requested change (add_task / modify_task / delete_task), then validate, then finalize. If no change is needed, give your final answer now."
		}

		// Trim content to just the tool call XML before appending to message history.
		// This prevents context bloat from any extra content the LLM may have generated.
		trimmedContent := content
		if idx := strings.Index(content, "</thought_action>"); idx >= 0 {
			trimmedContent = content[:idx+len("</thought_action>")]
		}

		// Append assistant response + observation to message history
		messages = append(messages,
			llms.TextParts(llms.ChatMessageTypeAI, trimmedContent),
			llms.TextParts(llms.ChatMessageTypeHuman, fmt.Sprintf("<observation>%s</observation>%s", observation, nudge)),
		)
		// A batch result is left out of trimming: its warnings are the only feedback on every
		// task in the batch, and they have to stay readable until each one has been acted on.
		if toolName != "add_tasks" {
			observations = append(observations, loopObservation{msgIdx: len(messages) - 1, tool: toolName, body: observation})
		}
		trimStaleObservations(messages, observations)
	}

	// Out of steps. The working automation is NOT returned here, however complete it looks:
	// finalize is the loop's commit point, and returning unfinalized state had the callers save
	// half-applied edits and unvalidated builds and report them as done. The callers keep a
	// definition this loop finalized (finalizedAfterFailure) and otherwise surface this error,
	// which is the user's reply — so it says what happened and what to do.
	ctx.GetLogger().Warn("workflow_builder: tool loop ran out of steps", "steps", i, "finalized", a.loopFinalized, "mode", a.state.Mode)
	return "", fmt.Errorf("the builder used all %d of its steps without finishing, so nothing was changed or saved; try a smaller request, or split it into parts", i)
}

// ==================== EDIT MODE (AGENTIC) ====================

// handleEditEntry handles any change to an EXISTING automation — whether debugging a failure or
// adding/modifying/removing functionality. It fetches the current definition, loads it into the
// working workflow, and runs ONE agentic tool loop. The agent itself decides, from the user's
// request, whether to gather execution evidence (debug) or design a feature change (enhance) — there
// is no hardcoded "find the failed run" gate, so an enhancement request is never dead-ended with
// "No failed runs found". The edited definition is funnelled through the same checkMissingConfigs →
// finalizeWithAutoSave path as a build, so it auto-saves and the canvas refreshes; the user reviews
// the result on the canvas and Publishes.
func (a *WorkflowBuilderAgent) handleEditEntry(ctx *security.RequestContext, request core.NBAgentRequest, workflowId string) (core.NBAgentResponse, error) {
	// Fail fast at the boundary before any tenant-scoped fetch/write: a malformed workflow id would
	// only 404 later, and an empty tenant id would issue an unscoped runbook request. Reject both up
	// front (fail-closed) so a caller without proper tenant context can't reach edit logic.
	if _, err := uuid.Parse(workflowId); err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("handleEditEntry: invalid workflow id %q: %w", workflowId, err)
	}
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return core.NBAgentResponse{}, fmt.Errorf("handleEditEntry: empty tenant id; refusing tenant-scoped workflow fetch")
	}

	// Fetch existing workflow definition
	workflowResp, err := tools.DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", workflowId), nil, a.accountId, tenantId, ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("failed to fetch workflow %s: %w", workflowId, err)
	}

	// Load into workingWorkflow so the loop's read/mutate tools operate on the current definition.
	var workflow map[string]interface{}
	if err := json.Unmarshal(workflowResp, &workflow); err != nil {
		return core.NBAgentResponse{}, fmt.Errorf("failed to parse workflow JSON: %w", err)
	}
	a.state.WorkingWorkflow = workflow
	a.state.WorkflowId = workflowId
	// Mode "fix" keeps autoSaveWorkflow on the PUT-update path (vs POST-create) and makes
	// finalizeWithAutoSave persist the edit server-side so the canvas can refresh.
	a.state.Mode = "fix"
	a.state.OriginalQuery = request.Query

	// errorContext (from the UI) and a targeted execution id let the agent jump straight to the
	// relevant run when the user is debugging a specific failure; both are optional. They are
	// persisted on state so a resume after a clarification round still reaches the right run.
	a.state.ExecutionError = request.QueryContext
	a.state.ExecutionId = request.QueryConfig.ExecutionId

	// Ambiguity gate: when the requested CHANGE could be implemented more than one materially
	// different way, ask the user which approach to take (with a recommended option) instead of
	// silently guessing — then resume the edit with their answer as context. Skipped for failure
	// debugging (an error context or a target execution id means "fix this specific failure", which
	// is already a concrete intent). Non-fatal: on any classifier error we proceed straight to the
	// edit, so an ambiguity check can never dead-end the request.
	if a.state.ExecutionError == "" && a.state.ExecutionId == "" {
		questions, qErr := a.generateEditClarifyingQuestions(ctx, request, string(workflowResp))
		if qErr != nil {
			ctx.GetLogger().Warn("workflow_builder: edit clarification generation failed, proceeding directly", "error", qErr)
		} else if len(questions) > 0 {
			a.state.Stage = "clarification"
			a.state.ClarifyingQuestions = questions
			a.state.ClarifyingAnswers = make([]string, len(questions))
			a.state.ClarifyingIndex = 0
			return a.buildClarificationResponse(request, questions[0])
		}
	}

	return a.runEditToolLoop(ctx, request, "")
}

// runEditToolLoop applies the (now-disambiguated) change to the loaded automation and persists it.
// It is reached either directly from handleEditEntry when no clarification was needed, or from
// handleClarificationResponse after the user chose an approach — in which case clarificationContext
// carries their answers for the edit prompt. The working workflow is expected to be loaded on state;
// it is re-fetched defensively if a state round-trip dropped it. The agent decides from the request
// whether to gather execution evidence (debug) or design a feature change (enhance) — there is no
// hardcoded "find the failed run" gate, so an enhancement request is never dead-ended with "No
// failed runs found". The edited definition funnels through the same checkMissingConfigs →
// finalizeWithAutoSave path as a build, so it auto-saves and the canvas refreshes.
func (a *WorkflowBuilderAgent) runEditToolLoop(ctx *security.RequestContext, request core.NBAgentRequest, clarificationContext string) (core.NBAgentResponse, error) {
	// Defensive reload: handleEditEntry loads WorkingWorkflow before this runs, but a clarification
	// round-trips through persisted state — re-fetch if that dropped the in-memory definition.
	if a.state.WorkingWorkflow == nil && a.state.WorkflowId != "" {
		workflowResp, err := tools.DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", a.state.WorkflowId), nil, a.accountId, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId())
		if err != nil {
			return core.NBAgentResponse{}, fmt.Errorf("runEditToolLoop: failed to reload workflow %s: %w", a.state.WorkflowId, err)
		}
		var workflow map[string]interface{}
		if err := json.Unmarshal(workflowResp, &workflow); err != nil {
			return core.NBAgentResponse{}, fmt.Errorf("runEditToolLoop: failed to parse workflow JSON: %w", err)
		}
		a.state.WorkingWorkflow = workflow
	}

	schema := getWorkflowSchema()
	// Fast path for the common "fix it" turn that arrives with no error context and no target run:
	// the workflow record already carries the last failure message, so hand it to the prompt instead
	// of making the model spend list_executions + get_execution to rediscover it. Deliberately NOT
	// written back to a.state.ExecutionError — that field means "the user is debugging a specific
	// failure" and gates the ambiguity check in handleEditEntry.
	systemPrompt := getEditSystemPrompt(a.state.ExecutionError, a.state.ExecutionId, workflowLastExecutionError(a.state.WorkingWorkflow), schema) +
		a.toolLoopEnvironment(ctx)
	// Use OriginalQuery (the change request), not request.Query — on a clarification resume the latter
	// is the user's option answer, not the original instruction.
	userMessage := fmt.Sprintf("Apply the user's request to the existing automation: %s", a.state.OriginalQuery)
	// A reply like "yes" or "do it" only means something next to what was proposed
	// before it; without the recent turns the loop finalized "no changes needed".
	if recent := recentConversation(request.ConversationContext); recent != "" {
		userMessage = "Earlier in this conversation (most recent last):\n" + recent + "\n\n" + userMessage
	}
	if cc := strings.TrimSpace(clarificationContext); cc != "" {
		userMessage += "\n" + cc
	}

	before := a.workflowSnapshot()
	answer, err := a.runToolLoop(ctx, request, systemPrompt, userMessage, toolLoopOptions{stepBudget: a.sizedStepBudget})
	if err != nil {
		finalized, ok := a.finalizedAfterFailure(before)
		if !ok {
			return core.NBAgentResponse{}, fmt.Errorf("agentic edit failed: %w", err)
		}
		ctx.GetLogger().Warn("workflow_builder: tool loop failed after finalize; keeping the finalized edit", "error", err)
		return a.checkMissingConfigs(ctx, request, finalized)
	}

	// The loop legitimately ends two ways (the edit prompt allows a prose answer when no change
	// is asked — e.g. a question or a dry-run request): persist the definition when it changed,
	// otherwise return the prose. Never force-parse prose as workflow JSON.
	workflowJSON, prose := a.resolveToolLoopOutcome(answer, before)
	if prose != "" {
		return core.NBAgentResponse{Response: []string{prose}, IsTerminal: true}, nil
	}

	// Same missing-config detection + cloud-account-id resolution + auto-save as the build path.
	return a.checkMissingConfigs(ctx, request, workflowJSON)
}
