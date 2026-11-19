package core

import (
	"context"
	"errors"
	"nudgebee/llm/security"

	"github.com/samber/lo"
	"github.com/tmc/langchaingo/llms"
)

const (
	ToolMessageConfigToolConfigsKey        = "tool_configs"
	ToolMessageConfigClientToolsKey        = "client_tools"
	ToolMessageConfigCapabilitiesKey       = "capabilities"
	ToolMessageConfigToolConfirmationKey   = "tool_confirmations"
	ToolMessageConfigToolConfigMetadataKey = "tool_config_metadata"
)

var ErrUnableToFetchData = errors.New("error: unable to fetch data")

// TierModelPick is one task's credential+model choice. Lives here, not agents/core -> no import cycle.
// Without ConfigSource the pick inherits the conversation's pin -> not the user's choice.
type TierModelPick struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Empty on picks predating per-tier credentials -> falls back to the conversation-wide pin.
	ConfigSource string `json:"llm_config_source,omitempty"`
}

// NBQueryConfig is the typed config for agent requests & tool contexts.
// JSON tags match the old map[string]any keys -> DB-stored configs still decode.
// A new message inherits every field unless core.inheritableMessageConfig clears it (add per-request fields there).
type NBQueryConfig struct {
	// Observability/event context
	EventId          string `json:"event_id,omitempty"`
	RecommendationId string `json:"recommendation_id,omitempty"`
	// KnowledgeHints: short subject ids (event title, category, finding type) added to the knowledge search;
	// the prompt itself is too long to search with.
	KnowledgeHints []string `json:"knowledge_hints,omitempty"`

	// Kubernetes resource context
	Namespace string `json:"namespace,omitempty"`
	Workload  string `json:"workload,omitempty"`

	// Code analysis context
	GitRepo   string `json:"git_repo,omitempty"`
	AccountId string `json:"account_id,omitempty"`

	// Workflow context
	WorkflowId         string         `json:"workflow_id,omitempty"`
	ExecutionId        string         `json:"execution_id,omitempty"`
	WorkflowDefinition map[string]any `json:"workflow_definition,omitempty"`
	// The Worker Bee whose run asked (its agent, or one of its automations), sent by runbook-server. A pull
	// request the code agent opens names the bee and links to that run.
	Bee            string `json:"bee,omitempty"`
	BeeDisplayName string `json:"bee_display_name,omitempty"`
	BeeRunId       string `json:"bee_run_id,omitempty"`

	// Cluster the user is viewing when opening an automation-builder chat -> builder defaults to it (#30162).
	CurrentCluster   string `json:"current_cluster,omitempty"`    // display name
	CurrentClusterId string `json:"current_cluster_id,omitempty"` // cloud-account UUID

	// Query filtering labels (e.g. nb_cloud_account_id for AWS timeseries)
	Labels map[string]any `json:"labels,omitempty"`

	// K8sOrchestratorMode: "native" -> k8s_orchestrator_native; empty -> config.Config.K8sOrchestratorMode.
	// Case-insensitive; sticky via MergeFrom fill-if-zero.
	K8sOrchestratorMode string `json:"k8s_orchestrator_mode,omitempty"`

	// InvestigationDepth: quick|standard|deep, sticky via MergeFrom fill-if-zero. Read only by ee/investigationdepth;
	// OSS stores & ignores it.
	InvestigationDepth string `json:"investigation_depth,omitempty"`

	// Log provider override: outranks LLM_SERVER_LOG_PROVIDER_OVERRIDE and account
	// routing ("k8s" = kubectl path). Case-sensitive — api-server spells ES "ES".
	// Sticky within a conversation via MergeFrom's fill-if-zero, like LlmProvider.
	LogProviderOverride string `json:"log_provider_override,omitempty"`

	// LLM provider overrides (per-request)
	LlmProvider  string `json:"llm_provider,omitempty"`
	LlmModelName string `json:"llm_model_name,omitempty"`

	// Mutually exclusive with LlmProvider+LlmModelName above.
	LlmTierModels map[string]TierModelPick `json:"llm_tier_models,omitempty"`

	// LlmConfigSource pins credentials to one slot so they don't drift across sub-agent tiers; beats LlmProvider+LlmModelName.
	// Format {layer}:{scope}[:{name}], layer=env|db, scope=global|tier|agent; db form: db:<uuid>[:tier:<t>|:agent:<a>].
	// Sticky via MergeFrom fill-if-zero.
	LlmConfigSource string `json:"llm_config_source,omitempty"`
	// SelectedAccounts are the accounts picked for a new conversation. On every
	// turn the accounts the conversation works on replace it, so it can't change later.
	SelectedAccounts []string `json:"selected_accounts,omitempty"`

	// LlmConfigReset ("Clear all") drops blanket, per-tier & pin -> resolver's default walk. Distinct from
	// "no choice this turn", which inherits. One-shot, never inherited (see MergeFrom).
	LlmConfigReset bool `json:"llm_config_reset,omitempty"`

	// OriginalUserQuery survives planner rewrites so config selection still sees hints like "dev-aws".
	OriginalUserQuery string `json:"original_user_query,omitempty"`

	// SkipConversationHistory drops prior messages & memory: event re-analysis reuses one conversation per fingerprint,
	// and with history the agent reworded the last RCA without calling a tool. Inherited by sub-agents & resumes,
	// never by the next turn (see handleConversationRequest).
	SkipConversationHistory bool `json:"skip_conversation_history,omitempty"`

	// ReadOnlyRun keeps a restart-recovered alert investigation read-only (see core.WithReadOnlyRun).
	// Never inherited by the next turn.
	ReadOnlyRun bool `json:"read_only_run,omitempty"`

	// StrictReadOnly: kubectl_execute & cloud CLIs run only strict reads on the own target (tools.readOnlyCheckRefusal).
	// Set by the alert follow-up check only (#40734); inherited like ReadOnlyRun.
	StrictReadOnly bool `json:"strict_read_only,omitempty"`

	// RemediationPlanTurn marks a background planning turn (auto|ask|recheck|replan, #40734): propose_fix writes the
	// alert's plan, no follow-up run. Set with ReadOnlyRun & StrictReadOnly; inherited like them.
	RemediationPlanTurn string `json:"remediation_plan_turn,omitempty"`

	// SystemNote: one line the app shows as a NudgeBee note instead of a person's message. That message only, never inherited.
	SystemNote string `json:"system_note,omitempty"`

	// InvestigationRunId: the investigation run (log_analysis row id, #40734), saved as metadata.investigation_run_id
	// -> stage recovery stays in one run, history skips it. Never inherited by the next turn.
	InvestigationRunId string `json:"investigation_run_id,omitempty"`

	// PreviousConversationId: the alert's conversation this run archived before it started in a fresh one (#44529),
	// on the run's stage turns so the app links the earlier investigations from the note. Never inherited.
	PreviousConversationId string `json:"previous_conversation_id,omitempty"`

	// Memory overrides the server-wide memory settings for this request.
	Memory *MemoryOverrides `json:"memory,omitempty"`

	// Tool infrastructure (managed by executor/planner)
	ToolConfigs map[string]string `json:"tool_configs,omitempty"`
	// DelegatedTarget is per child-agent call: saved on the agent row for resume, never in message_config.
	DelegatedTarget *ExecutionTarget `json:"delegated_target,omitempty"`
	// ReadOnlyAgent: saved on each child agent row (like DelegatedTarget) -> a resumed sub-agent is still refused writes.
	ReadOnlyAgent string            `json:"read_only_agent,omitempty"`
	ClientTools   []NBToolCommand   `json:"client_tools,omitempty"`
	Capabilities  AgentCapabilities `json:"capabilities,omitzero"`
	// ToolConfirmations: approvals keyed per call (core.approvalKey); a caller may approve a tool by bare name for the request.
	// Inherited by a resume, not a new message (core.inheritableMessageConfig).
	ToolConfirmations map[string]string `json:"tool_confirmations,omitempty"`
	// ToolConfirmationRefs: per ToolConfirmations key, the answered follow-up & approver -> write recorded under it.
	// Scoped like ToolConfirmations.
	ToolConfirmationRefs map[string]ToolConfirmationRef `json:"tool_confirmation_refs,omitempty"`
	ToolConfigMetadata   map[string]any                 `json:"tool_config_metadata,omitempty"`
	DiscoveredTools      []string                       `json:"discovered_tools,omitempty"`
}

// ToolConfirmationRef is one answered write approval: the follow-up message
// the person answered, and the person.
type ToolConfirmationRef struct {
	MessageId  string `json:"message_id"`
	ApprovedBy string `json:"approved_by,omitempty"`
}

// IsEmpty returns true when the config has no meaningful values set.
func (q NBQueryConfig) IsEmpty() bool {
	return q.EventId == "" && q.RecommendationId == "" && len(q.KnowledgeHints) == 0 && q.Namespace == "" &&
		q.Workload == "" && q.GitRepo == "" && q.AccountId == "" &&
		q.WorkflowId == "" && q.ExecutionId == "" && len(q.WorkflowDefinition) == 0 && q.Bee == "" && q.BeeDisplayName == "" && q.BeeRunId == "" && len(q.Labels) == 0 &&
		q.CurrentCluster == "" && q.CurrentClusterId == "" && q.K8sOrchestratorMode == "" && q.InvestigationDepth == "" &&
		q.LlmProvider == "" && q.LlmModelName == "" && len(q.LlmTierModels) == 0 && q.LlmConfigSource == "" && !q.LlmConfigReset && len(q.ToolConfigs) == 0 && q.DelegatedTarget == nil &&
		len(q.ClientTools) == 0 && q.Capabilities.IsEmpty() && len(q.ToolConfirmations) == 0 && len(q.ToolConfirmationRefs) == 0 &&
		len(q.ToolConfigMetadata) == 0 && q.LogProviderOverride == "" && !q.SkipConversationHistory && !q.ReadOnlyRun && !q.StrictReadOnly && q.RemediationPlanTurn == "" && q.SystemNote == "" && q.InvestigationRunId == "" && q.PreviousConversationId == "" &&
		len(q.DiscoveredTools) == 0 && q.Memory.IsEmpty()
}

// MemoryOverrides narrows memory for one request; switches are independent (benchmark: read, no write).
// Pointers since server defaults are ON: nil = defer, false = off. Off-only: can't enable what
// deployment, tenant enrolment or user consent switched off.
type MemoryOverrides struct {
	// Read injects stored memory into the prompt and serves the memory tool.
	Read *bool `json:"read,omitempty"`
	// Write records what this turn learned; off keeps benchmark turns from contaminating the store.
	Write *bool `json:"write,omitempty"`
	// Rerank LLM-scores candidates before injection; off -> cosine order & no overfetch.
	Rerank *bool `json:"rerank,omitempty"`
}

// Clone deep-copies the switches: src is often the stored config shared by concurrent sub-agents -> aliasing races.
func (m *MemoryOverrides) Clone() *MemoryOverrides {
	if m == nil {
		return nil
	}
	return &MemoryOverrides{Read: cloneBool(m.Read), Write: cloneBool(m.Write), Rerank: cloneBool(m.Rerank)}
}

func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ReadSwitch is a nil-safe getter for the context carrier.
func (m *MemoryOverrides) ReadSwitch() *bool {
	if m == nil {
		return nil
	}
	return m.Read
}

// RerankSwitch is a nil-safe getter for the context carrier.
func (m *MemoryOverrides) RerankSwitch() *bool {
	if m == nil {
		return nil
	}
	return m.Rerank
}

// IsEmpty reports whether the caller set no override at all.
func (m *MemoryOverrides) IsEmpty() bool {
	return m == nil || (m.Read == nil && m.Write == nil && m.Rerank == nil)
}

// allowed resolves one switch: unset defers, set narrows.
func allowed(p *bool) bool { return p == nil || *p }

// MemoryReadAllowed is request scope only; deployment/tenant/consent are checked by each gate first.
func (q NBQueryConfig) MemoryReadAllowed() bool {
	return q.Memory == nil || allowed(q.Memory.Read)
}

// MemoryWriteAllowed: read off -> write off, so a memoryless turn can't shape later turns.
func (q NBQueryConfig) MemoryWriteAllowed() bool {
	return q.MemoryReadAllowed() && (q.Memory == nil || allowed(q.Memory.Write))
}

// MemoryRerankAllowed: read off -> rerank off (nothing to rank).
func (q NBQueryConfig) MemoryRerankAllowed() bool {
	return q.MemoryReadAllowed() && (q.Memory == nil || allowed(q.Memory.Rerank))
}

// MergeFrom fills q's zero-valued fields from src; fields q already set win.
func (q *NBQueryConfig) MergeFrom(src NBQueryConfig) {
	if q.EventId == "" {
		q.EventId = src.EventId
	}
	if q.RecommendationId == "" {
		q.RecommendationId = src.RecommendationId
	}
	if q.KnowledgeHints == nil {
		q.KnowledgeHints = src.KnowledgeHints
	}
	if q.Namespace == "" {
		q.Namespace = src.Namespace
	}
	if q.Workload == "" {
		q.Workload = src.Workload
	}
	if q.GitRepo == "" {
		q.GitRepo = src.GitRepo
	}
	if q.AccountId == "" {
		q.AccountId = src.AccountId
	}
	if q.WorkflowId == "" {
		q.WorkflowId = src.WorkflowId
	}
	if q.ExecutionId == "" {
		q.ExecutionId = src.ExecutionId
	}
	if q.WorkflowDefinition == nil {
		q.WorkflowDefinition = src.WorkflowDefinition
	}
	// The bee is carried as one: a request that names its own bee run keeps its own bee.
	if q.Bee == "" && q.BeeDisplayName == "" && q.BeeRunId == "" {
		q.Bee, q.BeeDisplayName, q.BeeRunId = src.Bee, src.BeeDisplayName, src.BeeRunId
	}
	if q.CurrentCluster == "" {
		q.CurrentCluster = src.CurrentCluster
	}
	if q.CurrentClusterId == "" {
		q.CurrentClusterId = src.CurrentClusterId
	}
	if src.Labels != nil {
		q.Labels = lo.Assign(src.Labels, q.Labels)
	}
	if q.K8sOrchestratorMode == "" {
		q.K8sOrchestratorMode = src.K8sOrchestratorMode
	}
	if q.InvestigationDepth == "" {
		q.InvestigationDepth = src.InvestigationDepth
	}
	if q.LogProviderOverride == "" {
		q.LogProviderOverride = src.LogProviderOverride
	}
	// Blanket & per-tier picks are exclusive (conversation row nulls one on write): inherit a side only if this
	// request didn't pick the other, else an old blanket model overrides new tier picks. Reset inherits none.
	if !q.LlmConfigReset {
		if len(q.LlmTierModels) == 0 {
			if q.LlmProvider == "" {
				q.LlmProvider = src.LlmProvider
			}
			if q.LlmModelName == "" {
				q.LlmModelName = src.LlmModelName
			}
		}
		if len(q.LlmTierModels) == 0 && src.LlmTierModels != nil && q.LlmProvider == "" && q.LlmModelName == "" {
			q.LlmTierModels = src.LlmTierModels
		}
		// Pin selects the credential, not the model -> inherits in either mode.
		if q.LlmConfigSource == "" {
			q.LlmConfigSource = src.LlmConfigSource
		}
	}
	// Log backend choice is independent of LLM config & reset.
	if q.LogProviderOverride == "" {
		q.LogProviderOverride = src.LogProviderOverride
	}
	if q.Memory == nil {
		q.Memory = src.Memory.Clone()
	} else if src.Memory != nil {
		// Per-switch fill-if-unset, copied by value.
		if q.Memory.Read == nil {
			q.Memory.Read = cloneBool(src.Memory.Read)
		}
		if q.Memory.Write == nil {
			q.Memory.Write = cloneBool(src.Memory.Write)
		}
		if q.Memory.Rerank == nil {
			q.Memory.Rerank = cloneBool(src.Memory.Rerank)
		}
	}
	if !q.SkipConversationHistory {
		q.SkipConversationHistory = src.SkipConversationHistory
	}
	if !q.ReadOnlyRun {
		q.ReadOnlyRun = src.ReadOnlyRun
	}
	if !q.StrictReadOnly {
		q.StrictReadOnly = src.StrictReadOnly
	}
	if q.RemediationPlanTurn == "" {
		q.RemediationPlanTurn = src.RemediationPlanTurn
	}
	if q.InvestigationRunId == "" {
		q.InvestigationRunId = src.InvestigationRunId
	}
	if src.ToolConfigs != nil {
		q.ToolConfigs = lo.Assign(src.ToolConfigs, q.ToolConfigs)
	}
	if q.ClientTools == nil {
		q.ClientTools = src.ClientTools
	}
	if !src.Capabilities.IsEmpty() {
		q.Capabilities = q.Capabilities.Merge(src.Capabilities)
	}
	if src.ToolConfirmations != nil {
		q.ToolConfirmations = lo.Assign(src.ToolConfirmations, q.ToolConfirmations)
	}
	if src.ToolConfirmationRefs != nil {
		q.ToolConfirmationRefs = lo.Assign(src.ToolConfirmationRefs, q.ToolConfirmationRefs)
	}
	if src.ToolConfigMetadata != nil {
		q.ToolConfigMetadata = lo.Assign(src.ToolConfigMetadata, q.ToolConfigMetadata)
	}
	if len(src.DiscoveredTools) > 0 {
		q.DiscoveredTools = lo.Uniq(append(q.DiscoveredTools, src.DiscoveredTools...))
	}
}

type NbToolContext struct {
	// AccountId is the conversation's (origin) account: owns workspace, records, billing.
	AccountId string
	// TargetAccountId is the account whose data this call reads; == AccountId unless cross-account. Use DataAccountID().
	TargetAccountId string
	// ExecutedTarget is the resolved cross-account target, recorded as MetadataExecutedTarget.
	ExecutedTarget *ExecutionTarget
	UserId         string
	Query          string
	QueryContext   string
	QueryConfig    NBQueryConfig
	ConversationId string
	ParentAgentId  string
	MessageId      string
	History        []llms.MessageContent
	Ctx            *security.RequestContext
	ToolConfig     ToolConfig
	ToolCallId     string
	AccountContext string
	AccountPrompt  string
	// Source is the conversation source (string -> no agents/core import); empty = unknown. Tells a live user
	// (asking/inferring ok) from an unattended run (a guess is silently wrong).
	Source string

	// SessionId is the top-level session, propagated so sub-agents can link external calls (e.g. workspace pod).
	SessionId string
	// InheritSkillsFromAgents: ancestors whose KBs merge into the sub-agent's <skill-lists>; delegators append
	// their name for load_skills. SkillsContext is rebuilt from this, so it isn't carried here.
	InheritSkillsFromAgents []string
	// Top-level skill selection, carried across delegation; see NBAgentRequest.
	OriginalQuery    string
	SelectedSkillIds []string
	// OriginalQueryFromUser mirrors NBAgentRequest.OriginalQueryFromUser.
	OriginalQueryFromUser bool
	// FollowupAnswer is the user's reply to this tool's sub-agent question, set only on resume -> pass to the sub-agent.
	FollowupAnswer string
	// KBPrestepContent, KBPrestepExecuted, and KBReferences carry the pre-step retrieval results
	// across delegation so sub-agents can reuse them without triggering redundant RAG executions.
	KBPrestepContent  string
	KBPrestepExecuted bool
	KBReferences      any
	// Resolved once per top-level call & propagated; strings -> no agents/core import. Framework-only.
	KnowledgePolicy         string
	KnowledgePolicyResolved bool
	// RequestType is the approval gate's verdict: a write type passed the gate; empty = called outside the planner -> read.
	RequestType ToolRequestType
	// Stats is the call's DB/relay accumulator, set at the top of Call(). Context is by value, so the shared pointer
	// lets helpers & goroutines hit one counter. Nil for non-recording tools; RecordDB/RecordRelay are nil-safe.
	Stats *ToolCallStats
}

// GoContext returns the request context for trace propagation, or Background() when none (discovery, tests).
func (tc NbToolContext) GoContext() context.Context {
	if tc.Ctx == nil || tc.Ctx.GetContext() == nil {
		return context.Background()
	}
	return tc.Ctx.GetContext()
}

// userConversationSources mirrors agents/core's isUserConversationSource (can't import it).
var userConversationSources = map[string]struct{}{
	"UserInvestigation":    {},
	"UserInvestigationCli": {},
}

// HasLiveUser reports whether someone waits on this call; false for event analysis, automations, etc.
// A sub-agent's request carries no source, so there the flag recorded with the original question decides.
func (c NbToolContext) HasLiveUser() bool {
	_, ok := userConversationSources[c.Source]
	return ok || (c.Source == "" && c.OriginalQueryFromUser)
}

func NewNbToolContext(ctx *security.RequestContext, tool NBTool, accountId string, userId string, conversationId string, messageId string, agenId string, query string, history []llms.MessageContent, queryContext string, queryConfig NBQueryConfig, toolCallId string, source ...string) NbToolContext {
	// Variadic so the ~37 existing callers stay untouched.
	conversationSource := ""
	if len(source) > 0 {
		conversationSource = source[0]
	}

	toolConfigs := map[string]string{}
	if queryConfig.ToolConfigs != nil {
		for k, v := range queryConfig.ToolConfigs {
			toolConfigs[k] = v
		}
	}

	targetAccountID := accountId
	if target := queryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		targetAccountID = target.AccountID
	}

	var toolConfig ToolConfig
	if tool != nil {
		configs, err := ListToolConfigs(ctx, accountId, tool)
		if err != nil {
			ctx.GetLogger().Error("tools: unable to build context", "erorr", err)
		}
		// A bee's run uses only an entry it may use; with none, the call is
		// left without a config and refused.
		if configs, err = UsableToolConfigs(ctx, targetAccountID, tool, configs); err != nil {
			ctx.GetLogger().Error("tools: unable to build context", "error", err)
		}
		if len(configs) == 1 && toolConfigs[tool.Name()] == "" {
			toolConfig = configs[0]
		} else if len(configs) > 0 && toolConfigs[tool.Name()] != "" {
			configName := toolConfigs[tool.Name()]
			for _, config := range configs {
				if config.Name == configName {
					toolConfig = config
					break
				}
			}
		}
	}

	toolContext := NbToolContext{
		AccountId:       accountId,
		TargetAccountId: targetAccountID,
		UserId:          userId,
		Query:           query,
		History:         history,
		ConversationId:  conversationId,
		ParentAgentId:   agenId,
		MessageId:       messageId,
		QueryConfig:     queryConfig,
		QueryContext:    queryContext,
		Ctx:             ctx,
		ToolConfig:      toolConfig,
		ToolCallId:      toolCallId,
		Source:          conversationSource,
	}
	return toolContext
}

// DataAccountID is the account this call reads: TargetAccountId if set (empty outside NewNbToolContext), else AccountId.
func (c NbToolContext) DataAccountID() string {
	if c.TargetAccountId != "" {
		return c.TargetAccountId
	}
	return c.AccountId
}

// ForTarget returns a context whose AccountId is the (already access-checked) data account.
// Keep the original for conversation-owned things (workspace files, conversation refs).
func (c NbToolContext) ForTarget() NbToolContext {
	c.AccountId = c.DataAccountID()
	c.TargetAccountId = c.AccountId
	c.QueryConfig.DelegatedTarget = nil
	return c
}
