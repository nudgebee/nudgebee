package core

import (
	"encoding/json"
	"errors"

	"nudgebee/llm/security"
)

// MetadataResolvedTarget is the tool-call metadata key naming the configured
// target a call ran against; MetadataResolvedBy names how it was chosen.
//
// Deliberately not "tool_config_name": that key is already carried in some
// tools' own call context (watch's poll contract) and can hold the
// "NoConfigToolsFound" sentinel, so reusing it would mix a tool's own value
// with what actually ran and make the recorded data unusable for counting.
const (
	MetadataResolvedTarget = "nb_resolved_target"
	MetadataResolvedBy     = "nb_resolved_by"
	// MetadataExecutedTarget records the cluster or account a call actually ran
	// on, as {provider, name, account_id}, when that is not the conversation's
	// own default. The conversation view shows it per step.
	MetadataExecutedTarget = "nb_executed_target"
	// MetadataApprovedByRule records the tool approval rule that waived this
	// call's confirmation, as {rule_id, rule_name, rule_revision}. The
	// conversation view shows it per step.
	MetadataApprovedByRule = "nb_approved_by_rule"
)

// WithExecutedTarget records where a call ran in its response details.
func WithExecutedTarget(details map[string]any, target *ExecutionTarget) map[string]any {
	if target == nil || target.Name == "" {
		return details
	}
	if details == nil {
		details = map[string]any{}
	}
	ran := map[string]any{"provider": target.Provider, "name": target.Name}
	if target.AccountID != "" {
		ran["account_id"] = target.AccountID
	}
	details[MetadataExecutedTarget] = ran
	return details
}

// ErrNoMatchingConfig means configs exist for this tool but none of them is the
// system the question is about. Distinct from having no configuration at all:
// the caller should be told which targets exist and that none matches, rather
// than being handed one of them.
var ErrNoMatchingConfig = errors.New("no configured target matches the subject")

type NBToolType string

const (
	NBToolTypeAgent NBToolType = "agent"
	NBToolTypeTool  NBToolType = "tool"
)

const ToolExecuteShellCommand = "shell_execute"

// The alert's remediation tools (#40734), defined in the api package, which owns plans and runs.
const (
	ToolGetRemediationPlan = "get_remediation_plan"
	ToolProposeFix         = "propose_fix"
	ToolScheduleRecheck    = "schedule_recheck"
	ToolRecordVerdict      = "record_verdict"
	ToolRunStep            = "run_step"
)

// NotebookToolName is the registered name of the update_notebook control tool.
// Canonical here (in tools/core) because both the tool implementation (package
// tools) and the ReAct4 planner (package agents/core) reference it and both
// import this package, avoiding a duplicated literal or an import cycle.
const NotebookToolName = "update_notebook"

// NotebookV2ToolName is the structured-plan successor of update_notebook,
// loaded instead of it by ReAct4 when NotebookV2Enabled is on (#41443).
const NotebookV2ToolName = "update_notebook_v2"

type NBToolCommand struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	InputSchema ToolSchema `json:"input"`
}

type NBTool interface {
	Name() string
	Description() string
	Call(ctx NbToolContext, input NBToolCallRequest) (NBToolResponse, error)
	GetType() NBToolType
	InputSchema() ToolSchema
}

// DelegatedTargetInputPreparer lets a tool apply a child agent's default
// target to its own input before write authorization and confirmation. Tools
// own the parsing and precedence of their explicit per-call selectors.
type DelegatedTargetInputPreparer interface {
	PrepareDelegatedTargetInput(target *ExecutionTarget, input string) (string, error)
}

// DelegatedTargetSupport lets an agent-tool say whether the agent behind it
// accepts a target; every other tool's support comes from its declared
// AccountScope (agents/tool_account_scopes.go).
type DelegatedTargetSupport interface {
	SupportsDelegatedTarget() bool
}

// IsTargetNeutral reports whether a tool uses no account-level data, so it
// may run whichever account a call is about.
func IsTargetNeutral(name string) bool {
	d, ok := AccountScopeOf(name)
	return ok && d.Scope == AccountScopeIndependent
}

// SupportsDelegatedTarget reports whether a tool can run for another account:
// it follows the call's target or routes one through its own selector.
func SupportsDelegatedTarget(tool NBTool) bool {
	if support, ok := tool.(DelegatedTargetSupport); ok {
		return support.SupportsDelegatedTarget()
	}
	d, ok := AccountScopeOf(tool.Name())
	return ok && (d.Scope == AccountScopeFollowsTarget || d.Scope == AccountScopeOwnSelector)
}

// WriteTargetInputValidator lets a tool refuse a write whose concrete target
// cannot be established before user approval.
type WriteTargetInputValidator interface {
	ValidateWriteTargetInput(input string) error
}

type NBToolCallRequest struct {
	Command   string         `json:"command"`
	Arguments map[string]any `json:"args"`
	Context   string         `json:"context"`
}

type NBMultiCommandTool interface {
	GetSubCommands() ([]NBToolCommand, error)
}

// ToolImplTypeBuiltin is the default tool-implementation label emitted on
// metrics for tools that don't override it via NBToolImplTypeProvider.
const ToolImplTypeBuiltin = "tool"

// NBToolImplTypeProvider is an optional interface tools can implement to
// report their implementation class as a metric label (e.g. "mcp" for
// MCP integration tools). Tools that don't implement it are labeled
// ToolImplTypeBuiltin. Used by the planner when emitting tool-operation
// metrics so dashboards can group calls by tool family.
type NBToolImplTypeProvider interface {
	GetImplType() string
}

// NBToolPromptProvider is an optional interface tools can implement to
// carry their own "how to use me" guidance — the invocation shape,
// safety rules, common command patterns, and gotchas — that today lives
// in the wrapping agent's system prompt. When a tool is named directly
// in `delegate_agent(tools=[...])`, the delegate folds the returned
// lines into its brief the same way it folds a Flattenable agent's
// guidance today.
//
// Description() vs ToolPrompt():
//   - Description() answers "should I pick this tool?" — kept short, shown in every tool-list impression.
//   - ToolPrompt() answers "how do I use it correctly?" — larger, only paid when the tool is in the caller's toolset.
//
// Phase 3 migration path: helm/redis/rabbitmq (and eventually argocd)
// move their per-agent instructions/examples onto their `*_execute`
// tools via this interface, so the wrapping agent can be flag-off'd
// without losing pedagogy.
type NBToolPromptProvider interface {
	ToolPrompt() []string
}

// ImplTypeFor returns the metric label identifying a tool's
// implementation class. Falls back to ToolImplTypeBuiltin when the tool
// does not implement NBToolImplTypeProvider, or when nil.
func ImplTypeFor(tool NBTool) string {
	if tool == nil {
		return ToolImplTypeBuiltin
	}
	if p, ok := tool.(NBToolImplTypeProvider); ok {
		return p.GetImplType()
	}
	return ToolImplTypeBuiltin
}

// MissingFieldsResponder lets a tool override the generic
// "<tool>: missing required fields — <field> (<type>): <description>"
// line the planner emits when schema-Required validation fails, without
// changing the schema (so the LLM still sees the correct spec at call
// time).
//
// The handler receives the request the LLM actually sent so it can
// inspect misplaced content (e.g. narration text landing on Command
// when Arguments["reasoning"] was required) and return a response that
// names the specific misuse instead of the generic line.
//
// Return nil to fall back to the generic message.
//
// Implementers SHOULD add a compile-time interface check next to their
// registration so a typo in the receiver-method name fails the build
// instead of silently opting the tool out of the escape hatch:
//
//	var _ core.MissingFieldsResponder = (*myTool)(nil)
type MissingFieldsResponder interface {
	OnMissingRequiredFields(request NBToolCallRequest, missing []string) *NBToolResponse
}

// SchemaValidationInputNormalizer lets a tool canonicalize legacy input shapes
// before its published InputSchema is enforced. The returned input is used only
// for validation; Call still receives the original payload so compatibility
// parsing and persisted tool parameters remain unchanged.
type SchemaValidationInputNormalizer interface {
	NormalizeInputForSchemaValidation(input string) string
}

type NBToolResposeType string

const (
	NBToolResponseTypeText  NBToolResposeType = "text"
	NBToolResponseTypeJson  NBToolResposeType = "json"
	NBToolResponseTypeTable NBToolResposeType = "table"
	NBToolResponseTypeImage NBToolResposeType = "image"
)

type NBToolResponseStatus string

const (
	NBToolResponseStatusSuccess          NBToolResponseStatus = "SUCCESS"
	NBToolResponseStatusError            NBToolResponseStatus = "ERROR"
	NBToolResponseStatusTerminated       NBToolResponseStatus = "TERMINATED"
	NBToolResponseStatusWaiting          NBToolResponseStatus = "WAITING"
	NBToolResponseStatusWaitingForClient NBToolResponseStatus = "WAITING_FOR_CLIENT"
	NBToolResponseStatusInProgress       NBToolResponseStatus = "IN_PROGRESS"
)

type NBToolResponseReference struct {
	Text        string `json:"text"`
	Url         string `json:"url"`
	Type        string `json:"type"` // "link", "file", "k8s_resource", "citation", "step"
	Query       string `json:"query"`
	Description string `json:"description"`
	// Snippet is the retrieved text this reference stands for. Description
	// carries the purpose guidance, which is identical for every knowledge base
	// of a category, so it cannot tell a reader WHICH page or figure was used —
	// the Additional Contexts panel renders this instead when it is set.
	Snippet string `json:"snippet,omitempty"`
	// Handle is the handle the model was given for this document, and SourceUrl the page it came from.
	// A remediation step cites the document by Handle (api/remediation_source.go), which reads both
	// back from the saved reference along with Snippet.
	Handle    string `json:"handle,omitempty"`
	SourceUrl string `json:"source_url,omitempty"`
	// KBID, DocumentID and Purpose identify a retrieved knowledge document well
	// enough to read it again after the turn-scoped candidate handle that loaded it
	// has expired. Set only for retrieved knowledge-base documents.
	KBID       string `json:"kb_id,omitempty"`
	DocumentID string `json:"document_id,omitempty"`
	Purpose    string `json:"purpose,omitempty"`
}

type NBToolResponse struct {
	Data              string                    `json:"data"`
	Type              NBToolResposeType         `json:"type"`
	Status            NBToolResponseStatus      `json:"status"`
	IsTerminal        bool                      `json:"is_terminal"`
	AdditionalDetails map[string]any            `json:"additional_details,omitempty"`
	References        []NBToolResponseReference `json:"references"`
	// Metadata carries execution telemetry (exit status, duration, stderr,
	// truncation) that the planner formats into the prompt at render time and
	// the persistence layer stores as a JSONB column. Kept off `Data` so the
	// observation text the UI renders stays byte-for-byte what the tool
	// produced. Nil for tools that don't populate it.
	Metadata *NBToolResponseMetadata `json:"metadata,omitempty"`
	// SubAgentEvidence is a small, budget-bounded manifest of the concrete tool
	// calls a sub-agent actually ran (set only for agent-type tools when the
	// evidence feature is enabled). Kept OFF `Data` deliberately: it is rendered
	// as a separate block after the observation and is exempt from scratchpad
	// compression, so the distilled artifacts survive even when the raw
	// observation is summarized as it ages. Empty for normal tools.
	SubAgentEvidence string `json:"sub_agent_evidence,omitempty"`
	// IsCircuitOpen marks a response built by NewCircuitOpenResponse — the
	// tool's circuit breaker fast-failed the call before it ran. Lets callers
	// (the planner's investigation-abort counter, tool-call metrics) treat
	// this distinctly from a genuine tool failure.
	IsCircuitOpen bool `json:"is_circuit_open,omitempty"`
	// IsBadInput marks an error caused by the caller's own arguments (a label
	// that does not exist), not by the tool failing. The planner counts it as
	// fail_validation so it stays out of tool-failure alerts.
	IsBadInput bool `json:"is_bad_input,omitempty"`
}

// NBToolResponseMetadata is the typed seam for tool-execution metadata. New
// fields land here without an interface change or DB migration (persisted as
// one JSONB column on llm_conversation_tool_calls).
type NBToolResponseMetadata struct {
	// ExitStatus mirrors POSIX intent: 1 failure, else 0 (empty-but-successful
	// counts as success). Derived from NBToolResponseStatus in the executor.
	ExitStatus int `json:"exit_status"`
	// ExecutionDurationMs is wall-clock duration of the tool call in
	// milliseconds. Clamped to 0 on negative input.
	ExecutionDurationMs int64 `json:"execution_duration_ms"`
	// Stderr is the stderr stream when the tool surfaces one separately
	// (today: kubectl). Empty when stdout is the only stream.
	Stderr string `json:"stderr,omitempty"`
	// Truncated is true when Data was clipped by truncateToolResponse before
	// persistence. OriginalLen records the pre-truncation byte length so
	// callers can tell the planner how much was dropped.
	Truncated   bool `json:"truncated,omitempty"`
	OriginalLen int  `json:"original_len,omitempty"`
	// Charts are the nb-chart specs a metrics tool built from its exact results,
	// keyed by chart_ref (#40909). Saved with the tool call; never rendered to
	// the planner, which only sees the ref.
	Charts map[string]json.RawMessage `json:"charts,omitempty"`
	// SavedOutputNote names the workspace file that holds a cut output in full
	// (or says why none was saved). It is added to the observation only when
	// the prompt is built, so Data, the stored response and the UI keep the
	// tool's own output shape.
	SavedOutputNote string `json:"saved_output_note,omitempty"`
	// FailureReason is set by a tool that judged its own OK reply to be a
	// failure; the executor only carries it.
	FailureReason FailureReason `json:"failure_reason,omitempty"`
	// DBQueries/DBMs and RelayCalls/RelayMs split a tool's wall-clock time by
	// where it went. ExecutionDurationMs alone can't answer the question that
	// actually matters for resource lookups — "did this hit the inventory DB or
	// fall through to the live kubectl cascade?" — because both look identical
	// from outside. Populated by tools that call ToolCallStats; absent (omitempty)
	// for tools that don't, so existing rows and readers are unaffected.
	// DBMs/RelayMs are ELAPSED time (earliest start to latest end). DBBusyMs and
	// RelayBusyMs are summed per-call durations. They differ once a tool issues
	// its calls concurrently, and only the elapsed figure is latency — the summed
	// one rises when work is parallelised, which reads as a regression when it is
	// the opposite. Busy ÷ elapsed is the effective concurrency.
	DBQueries   int   `json:"db_queries,omitempty"`
	DBMs        int64 `json:"db_ms,omitempty"`
	DBBusyMs    int64 `json:"db_busy_ms,omitempty"`
	RelayCalls  int   `json:"relay_calls,omitempty"`
	RelayMs     int64 `json:"relay_ms,omitempty"`
	RelayBusyMs int64 `json:"relay_busy_ms,omitempty"`
	// Steps carries the individual DB/relay operations for persistence as child
	// tool-call rows. json:"-" on purpose — these are written as their own rows,
	// and duplicating full command output inside the parent's metadata column
	// would bloat every row that carries them. StepsDropped is how many the
	// recorder's cap discarded, so a partial list is never shown as complete.
	Steps        []ToolCallStep `json:"-"`
	StepsDropped int            `json:"steps_dropped,omitempty"`
}

type ToolSchemaType string

const (
	ToolSchemaTypeString  ToolSchemaType = "string"
	ToolSchemaTypeInteger ToolSchemaType = "integer"
	ToolSchemaTypeNumber  ToolSchemaType = "number"
	ToolSchemaTypeBoolean ToolSchemaType = "boolean"
	ToolSchemaTypeObject  ToolSchemaType = "object"
	ToolSchemaTypeArray   ToolSchemaType = "array"
)

type ToolSchemaProperty struct {
	Type        ToolSchemaType `json:"type"`
	Description string         `json:"description,omitempty"`
	Items       map[string]any `json:"items,omitempty"`
	Enum        []any          `json:"enum,omitempty"`
	Default     any            `json:"default,omitempty"`
	Pattern     string         `json:"pattern,omitempty"`
	IsEncrypted bool           `json:"is_encrypted,omitempty"`
}

type ToolSchema struct {
	Type       ToolSchemaType                `json:"type"`
	Properties map[string]ToolSchemaProperty `json:"properties"`
	Required   []string                      `json:"required,omitempty"`
	// RequiredOneOf: each group needs ≥1 listed key present (non-null) — a
	// shape-only anyOf subset for aliased fields (e.g. command/query).
	RequiredOneOf [][]string `json:"required_one_of,omitempty"`
}

type ToolRequestType string

const (
	ToolRequestTypeCreate ToolRequestType = "create"
	ToolRequestTypeRead   ToolRequestType = "read"
	ToolRequestTypeUpdate ToolRequestType = "update"
	ToolRequestTypeDelete ToolRequestType = "delete"
)

type ToolRequestInference interface {
	InferToolRequestType(ctx *security.RequestContext, toolName, input string) (ToolRequestType, error)
}

// IntegrationTool is implemented by tools that belong to one integration, such
// as an MCP server's tools, so an approval rule can be pinned to it.
type IntegrationTool interface {
	IntegrationID() string
}

// ReadOnlyTool is embedded by tools that only ever read (observability
// queries, searches, read-only views, skills, the notebook). It classifies every
// call as a read, so the approval check does not log it as unchecked (#39880
// C7). Embed it only if no input can make the tool change anything outside the
// workspace.
type ReadOnlyTool struct{}

func (ReadOnlyTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (ToolRequestType, error) {
	return ToolRequestTypeRead, nil
}

// ReadOnly marks a tool that embeds ReadOnlyTool, so lists can show it never
// asks for approval.
func (ReadOnlyTool) ReadOnly() bool { return true }

// ToolApproval says when calls of a tool ask for approval, as tool lists show it.
type ToolApproval string

const (
	// ToolApprovalAlways: every call asks (an MCP or custom tool marked as a write).
	ToolApprovalAlways ToolApproval = "always"
	// ToolApprovalAuto: decided per call; reads run, writes ask.
	ToolApprovalAuto ToolApproval = "auto"
	// ToolApprovalNever: calls run without asking.
	ToolApprovalNever ToolApproval = "never"
)

// ApprovalMode is when calls of the tool ask for approval. Agents have none:
// the tools they call decide.
func ApprovalMode(tool NBTool) ToolApproval {
	if tool == nil || tool.GetType() != NBToolTypeTool {
		return ""
	}
	if marked, ok := tool.(interface{ ReadOnly() bool }); ok && marked.ReadOnly() {
		return ToolApprovalNever
	}
	// An interface, not a type switch, so a value or a pointer both match.
	if marked, ok := tool.(interface{ approvalMark() ToolApproval }); ok {
		return marked.approvalMark()
	}
	_, static := tool.(ToolRequestInference)
	_, prompt := tool.(ToolRequestInferencePrompt)
	if static || prompt {
		return ToolApprovalAuto
	}
	// Unclassified calls run as reads.
	return ToolApprovalNever
}

// ResultCanChangeTool is implemented by tools whose result for the same input
// can differ between two calls in one turn: a browser page re-read after a
// click, a job status checked while it runs (#39635). The planner runs every
// call of such a tool for real instead of reusing an earlier identical call's
// result. All MCP tools report true: an MCP server gives no reliable signal
// that a result is stable; custom container tools report true too.
type ResultCanChangeTool interface {
	ResultCanChange() bool
}

// ResultCanChange reports whether tool's result for the same input can differ
// between calls. False for nil and for tools that do not say.
func ResultCanChange(tool NBTool) bool {
	if t, ok := tool.(ResultCanChangeTool); ok {
		return t.ResultCanChange()
	}
	return false
}

// ReadOnlySafety is implemented by tools that can tell, without a classifier,
// that a call cannot change anything. Read-only modes refuse an undecided call
// of such a tool unless it is safe.
type ReadOnlySafety interface {
	ReadOnlySafe(input string) bool
}

// ReadOnlyClassifier gives the prompt that judges a whole input, for a
// read-only mode to classify an input the tool cannot vouch for.
type ReadOnlyClassifier interface {
	ReadOnlyClassifierPrompt() string
}

type ToolRequestInferencePrompt interface {
	InferToolRequestTypePrompt(ctx *security.RequestContext, toolName, input string) (string, error)
}

// ShellWrappable is implemented by CLI tools whose executable name (`kubectl`,
// `aws`, `gh`, ...) can also appear as the leading token of a `shell_execute`
// command. When shell_execute is invoked with such a command, the shell tool's
// classifier walks registered ShellWrappable tools and delegates
// InferToolRequestType to the matching implementation — so the destructive-
// action confirmation gate fires the same way as if the CLI tool had been
// invoked directly. Without this, `shell_execute("kubectl delete deploy X")`
// would run unconfirmed while `kubectl_execute("kubectl delete deploy X")`
// asks for approval — a bypass that defeats the per-tool consent layer.
//
// A tool implementing ShellWrappable must also implement at least one of
// ToolRequestInference or ToolRequestInferencePrompt so shell_execute can
// delegate its classification.
// TestShellCommandPrefixRegistry_CoversExpectedCLIs pins the expected built-in
// CLI set. When adding a CLI tool, update that list as part of registration.
//
// Prefixes are the command name as typed at the shell (`gh`, `glab`, `az`) —
// which frequently differs from the tool name (`github_execute`,
// `gitlab_execute`, `azure_execute`). List every alias the CLI accepts (e.g.
// `aws` alone; not `awscli`).
type ShellWrappable interface {
	ShellCommandPrefixes() []string
}

// ToolConfirmationScope is an optional interface for write tools whose user
// confirmation must be per-action rather than per-tool. By default a
// write-confirmation is recorded under the tool name, so the first "yes"
// covers every later call to the same tool in the conversation. A tool
// implementing this interface returns a key that varies with the input
// (e.g. name + input hash), making each distinct invocation pause for its
// own approval.
type ToolConfirmationScope interface {
	ConfirmationKey(toolInput string) string
}

// PerCallTargetTool is an optional interface for account-sourced tools that
// let one call name a target (cluster, cloud account) other than the
// conversation's saved config. The executor checks write access on the named
// target, since that is where a write lands.
type PerCallTargetTool interface {
	RequestedTarget(toolInput string) (string, error)
}

// AccountArgTool is implemented by write tools whose call may name another
// account (by id) to act on, rather than a cluster or cloud connection: an
// automation runs on the account it belongs to. The executor checks write
// access on that account and scopes the approval to it. "" means the
// conversation's own account.
type AccountArgTool interface {
	RequestedAccountID(toolInput string) string
}

// ToolConfirmationExempt is an optional interface for write tools that may skip
// the user-confirmation card for a particular invocation. It never affects
// authorization: the tool is still classified as a write, so the RBAC check in
// IsAgentToolAuthorizedToProcessRequest runs exactly as it would otherwise, and
// a user who may not perform the action is still refused. All this removes is
// the "are you sure" step.
//
// It exists for automations whose author has explicitly opted them in to
// unattended AI invocation (workflows.ai_auto_approve). Returning true on a
// tool nobody made that decision about would be a silent removal of the only
// human checkpoint on a write, so implement it only where a human said so.
type ToolConfirmationExempt interface {
	SkipWriteConfirmation(toolInput string) bool
}

// ToolConfirmationPrompt is an optional interface for write tools that can
// express a pending action in operator terms. The confirmation card shows the
// returned question instead of the default "Allow this change? It will <type>
// resources … / Command - <raw input>" rendering — raw tool input is
// often just ids, which tells the approver nothing about the actual change.
// Return "" to fall back to the default rendering.
type ToolConfirmationPrompt interface {
	ConfirmationQuestion(toolInput string) string
}

// ToolConfirmationPromptFor is ToolConfirmationPrompt for a card that reads data as the asked user,
// on the conversation's account (runbook-server refuses reads with no user).
type ToolConfirmationPromptFor interface {
	ConfirmationQuestionFor(accountId, userId, toolInput string) string
}

// ApprovalInputTool is an optional interface for a tool whose Call() resolves
// its command from its own config rather than the LLM's call arguments (e.g.
// a fixed Container Command). Tool Approval matching and the confirmation
// card use ApprovalInput's result instead of the raw tool input when present.
type ApprovalInputTool interface {
	ApprovalInput(toolInput string) string
}

type ToolConfigSource string

const (
	ToolConfigSourceLLMAgent        ToolConfigSource = "llm-agent"
	ToolConfigSourceAccountAgent    ToolConfigSource = "account-agent"
	ToolConfigSourceAccountAgentAll ToolConfigSource = "account-agent-all"
	ToolConfigSourceAccount         ToolConfigSource = "account"
	ToolConfigSourceIntegration     ToolConfigSource = "integration"
	ToolConfigSourceTicket          ToolConfigSource = "ticket"
	ToolConfigSourceTicketAll       ToolConfigSource = "ticket_all"
)

type ToolConfigSchema struct {
	Type         ToolSchemaType                `json:"type"`
	Properties   map[string]ToolSchemaProperty `json:"properties"`
	Required     []string                      `json:"required,omitempty"`
	ConfigType   string                        `json:"config_type,omitempty"`
	ConfigSource ToolConfigSource              `json:"config_source,omitempty"`
}

type NBToolConfig interface {
	ConfigSchema(ctx *security.RequestContext) ToolConfigSchema
}

type NBToolConfigIdentifier interface {
	IdentifyConfig(ctx NbToolContext, input NBToolCallRequest, availableConfigs []ToolConfig) (ToolConfig, error)
}

// NBToolConfigsFilter narrows the candidate config list before resolution
// strategies (findConfigInQuery, IdentifyConfig, LLM selection) run. Useful
// when the tool's ConfigSource returns a superset — e.g. ToolConfigSourceTicketAll
// returns every ticket integration regardless of platform, but the user query
// mentions only Jira, so GitHub/GitLab/ServiceNow/etc. should be filtered out.
//
// Implementations MUST return a non-empty subset when they successfully narrow,
// and SHOULD return the original configs unchanged when no filtering is possible.
// Returning an empty slice is treated as "no narrowing".
type NBToolConfigsFilter interface {
	FilterConfigs(ctx NbToolContext, configs []ToolConfig) []ToolConfig
}

type ToolConfigValue struct {
	Name        string `json:"name"`
	Value       string `json:"value"`
	IsEncrypted bool   `json:"is_encrypted"`
}

// Placeholder config names. They stand for "no config" and "this account's
// agent" and name no integration, so they are never recorded as one.
const (
	ToolConfigNameNone         = "NoConfigToolsFound"
	ToolConfigNameAccountAgent = "Agent"
)

type ToolConfig struct {
	Id     string            `json:"id"`
	Values []ToolConfigValue `json:"values"`
	Tags   map[string]string `json:"tags"`
	Schema ToolConfigSchema  `json:"schema"`
	Name   string            `json:"name"`
}
