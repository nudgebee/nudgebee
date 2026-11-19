package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"regexp"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/samber/lo"

	toolcore "nudgebee/llm/tools/core"
)

// [Added for TicketV2] scratchpadTagRegex matches XML tags used in the agent scratchpad format
// (e.g. <observation>, </thought_action>, <final_answer>) to prevent injection.
// TicketV2 followups collect free-form user input (ticket descriptions, etc.) which could
// contain XML-like tags that break the scratchpad parsing when the agent resumes.
var scratchpadTagRegex = regexp.MustCompile(`</?(?:observation|thought_action|thought|action|tool_name|tool_input|final_answer)\b[^>]*>`)

// toolConfigCreationLocks serializes the lateral-dedup-and-create path for
// tool_config followups (#30515) keyed by (conversation_id, user_message_id,
// toolName). A pure lookup-then-insert lateral dedup is racy: N parallel
// sibling sub-agents can all run the lookup before any of them inserts, then
// all insert, producing N rows. Per-key mutex serializes the create-flow so
// the second waiter sees the first sibling's committed insert and dedups
// through FindActiveSiblingToolConfigFollowup.
//
// In-process only — sufficient because a conversation's parallel sub-agents
// run inside the same llm-server pod (the parent planner pins them). If we
// ever multi-pod a single conversation, this needs a Postgres advisory lock.
var toolConfigCreationLocks sync.Map

type FollowupType string

const (
	FollowupTypeText             FollowupType = "text"
	FollowupTypeSingleSelect     FollowupType = "single_select"
	FollowupTypeMultiSelect      FollowupType = "multi_select"
	FollowupTypeToolConfig       FollowupType = "tool_config"
	FollowupTypeToolConfirmation FollowupType = "tool_confirmation"
	FollowupTypeUserInput        FollowupType = "user_input"
	FollowupTypeAccountSelect    FollowupType = "account_select"
)

type FollowupRequest struct {
	Question        string         `json:"question"`
	FollowupType    FollowupType   `json:"followupType"`
	FollowupOptions []string       `json:"followupOptions"`
	FollowupData    map[string]any `json:"followupData,omitempty"`
	AgentName       string         `json:"agentName"`
	AgentId         uuid.UUID      `json:"agentId"`
	ToolName        string         `json:"toolName"`
	ToolId          string         `json:"toolId"`
	// ConfirmationKey is the key a tool_confirmation answer is recorded under in
	// QueryConfig.ToolConfirmations. Empty means the tool name (the historical
	// per-tool behavior); tools implementing toolcore.ToolConfirmationScope get
	// a per-action key here so each invocation is approved separately.
	ConfirmationKey string `json:"confirmationKey,omitempty"`
	// Target and Integration say where a tool_confirmation's write lands, for
	// the UI; CrossAccount marks a target other than the conversation's own.
	Target       *FollowupTarget `json:"target,omitempty"`
	CrossAccount bool            `json:"crossAccount,omitempty"`
	// Review is the assistant's assessment of a write, shown under a tool_confirmation's
	// question (what it affects, how to undo it). Nil when there is none.
	Review *WriteCardReview `json:"review,omitempty"`
}

// FollowupTarget is the cluster or account an approval's write lands on and
// the integration used there.
type FollowupTarget struct {
	Provider    string `json:"provider"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Integration string `json:"integration,omitempty"`
}

func FollowupRequestForToolOperationConfirmation(ctx *security.RequestContext, query NBAgentRequest, agent NBAgent, action NBAgentPlannerToolAction, toolRequestType toolcore.ToolRequestType, confirmationKey string, questionOverride string) (FollowupRequest, error) {
	question := questionOverride
	if question == "" {
		question = genericConfirmationQuestion(action, toolRequestType)
	}
	followUpRequest := FollowupRequest{
		Question:     question,
		FollowupType: FollowupTypeToolConfirmation,
		FollowupOptions: []string{
			"yes",
			"no",
		},
		AgentName:       agent.GetName(),
		AgentId:         uuid.MustParse(query.AgentId),
		ToolName:        action.Tool,
		ToolId:          action.ToolID,
		ConfirmationKey: confirmationKey,
	}
	return followUpRequest, nil
}

// genericConfirmationQuestion is the default card text used when no
// tool-specific prompt or destination applies.
func genericConfirmationQuestion(action NBAgentPlannerToolAction, toolRequestType toolcore.ToolRequestType) string {
	return writeCardQuestion(action, toolRequestType, "")
}

// maxCardReasonRunes caps the assistant's reason on an approval card so the
// command stays in view.
const maxCardReasonRunes = 200

// writeCardQuestion is the default approval card for a write: what it does and
// where, the assistant's own reason for the call, then the command. The facts
// come first and the reason is labelled as the assistant's, because it is
// model-written. The "Command - " tail is parsed by the audit
// (GetPendingFollowupInfo) and the app's approvals history; keep it last.
func writeCardQuestion(action NBAgentPlannerToolAction, requestType toolcore.ToolRequestType, where string) string {
	var sb strings.Builder
	sb.WriteString("Allow this change? It will ")
	sb.WriteString(string(requestType))
	sb.WriteString(" resources")
	if where != "" {
		sb.WriteString(" on ")
		sb.WriteString(where)
	}
	sb.WriteString(".")
	if reason := cardReason(action.Log); reason != "" {
		sb.WriteString("\nAssistant's reason: ")
		sb.WriteString(reason)
	}
	sb.WriteString("\nCommand - ")
	sb.WriteString(confirmationDisplayInput(action.ToolInput))
	return sb.String()
}

// cardReason is the first line of the planner's per-call thought, capped. The
// thought is meant to be one sentence, but falls back to the turn's prose when
// the model gives none. The prompt planner's "Invoking: <tool> with <args>" log
// is not a reason and would put the internal tool name back on the card, so it
// is dropped. A "Command - " inside the reason is neutralised: the card would
// otherwise show a second, model-written command line above the real one.
func cardReason(thought string) string {
	for rest := thought; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if strings.HasPrefix(line, "Invoking: ") {
			return ""
		}
		line = strings.ReplaceAll(line, "Command - ", "Command: ")
		if r := []rune(line); len(r) > maxCardReasonRunes {
			return strings.TrimSpace(string(r[:maxCardReasonRunes])) + "…"
		}
		return line
	}
	return ""
}

// ConfirmationDisplayInput is the command text an approval card shows for a
// tool input.
func ConfirmationDisplayInput(input string) string {
	return confirmationDisplayInput(input)
}

// confirmationDisplayInput is the part of a tool input an approver reads: the
// SQL of a query tool, else the raw input.
func confirmationDisplayInput(input string) string {
	if strings.Contains(input, `"query"`) {
		commandMap := map[string]any{}
		err := common.UnmarshalJson([]byte(input), &commandMap)
		if err == nil {
			// strings.Contains is only a substring guard — the literal "query"
			// may appear inside the SQL/command text while the top-level key is
			// something else (e.g. "command"), leaving commandMap["query"] nil.
			// Assert with the comma-ok form so a missing/non-string value falls
			// back to the raw ToolInput instead of panicking mid-confirmation.
			if q, ok := commandMap["query"].(string); ok {
				return q
			}
		}
	}
	return input
}

func FollowupRequestForMultipleToolConfigs(ctx *security.RequestContext, query NBAgentRequest, agent NBAgent, action NBAgentPlannerToolAction) (FollowupRequest, error) {
	// tool config refinement
	// look for all the tools in the flow 1 level, quick fix for planner agents, will rrequire some rethinking for better fix
	toolsInCompleteFlow := map[string]toolcore.NBTool{}
	for _, tool := range agent.GetSupportedTools(ctx) {
		if _, ok := tool.(toolcore.NBToolConfig); ok {
			toolsInCompleteFlow[tool.Name()] = tool
		}
		if tool.GetType() == toolcore.NBToolTypeAgent {
			if agent, ok := GetNBAgent(ctx, tool.Name(), query.AccountId, AgentStatusEnabled); ok {
				for _, t := range agent.GetSupportedTools(ctx) {
					if _, ok := t.(toolcore.NBToolConfig); ok {
						toolsInCompleteFlow[t.Name()] = t
					}
				}
			}
		}
	}

	// matchedTool: what the loop below matches on. Kept separate from action.Tool
	// so the original as-called casing is never overwritten.
	matchedTool := action.Tool
	if _, alreadyKnown := toolsInCompleteFlow[action.Tool]; !alreadyKnown {
		// doAction dispatches case-insensitively (nameToTool[ToUpper]); this map
		// lookup doesn't. Check fold-case first so casing alone isn't "unknown".
		found := false
		for name := range toolsInCompleteFlow {
			if strings.EqualFold(name, action.Tool) {
				matchedTool = name
				found = true
				break
			}
		}
		if !found {
			// action.Tool may be a search_tools discovery (auth_agent.go's
			// DiscoveredToolCanonicalName) not in GetSupportedTools — else it never gets asked.
			canonical, discovered := DiscoveredToolCanonicalName(query.ConversationId, action.Tool)
			if !discovered {
				canonical, discovered = QueryConfigDiscoveredToolCanonicalName(query.QueryConfig, action.Tool)
			}
			if discovered {
				if t, ok := toolcore.GetNBTool(query.AccountId, canonical); ok && t != nil {
					if _, hasConfig := t.(toolcore.NBToolConfig); hasConfig {
						toolsInCompleteFlow[t.Name()] = t
						// Use t.Name() (the map key just inserted), not canonical: they should
						// agree, but this guarantees the match loop below actually finds it.
						matchedTool = t.Name()
					}
				}
			}
		}
	}

	existingToolConfigs := map[string]string{}
	if query.QueryConfig.ToolConfigs != nil {
		for k, v := range query.QueryConfig.ToolConfigs {
			existingToolConfigs[k] = v
		}
	}

	for _, tool := range toolsInCompleteFlow {
		if tool.Name() != matchedTool {
			continue
		}
		// there is config already available
		if existingToolConfigs[tool.Name()] != "" {
			continue
		}
		configs, err := toolcore.ListToolConfigs(ctx, query.AccountId, tool)
		if err == nil {
			// A bee's run is never offered an entry it may not use.
			useAccount := query.AccountId
			if target := query.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
				useAccount = target.AccountID
			}
			configs, err = toolcore.UsableToolConfigs(ctx, useAccount, tool, configs)
		}
		if err != nil {
			ctx.GetLogger().Error("followup: unable to list tool configs", "error", err, "tool", tool.Name())
			return FollowupRequest{}, err
		}

		// Apply the tool's own narrowing (e.g. ticket_master_v2 infers the
		// platform from the user query) so the follow-up prompt doesn't offer
		// integrations the user clearly didn't ask for. Mirrors the executor's
		// strategy 3.1: planner-rewritten sub-agent queries can drop platform
		// hints, so prefer OriginalUserQuery with fallback to the rewritten one.
		if filterer, ok := tool.(toolcore.NBToolConfigsFilter); ok {
			originalUserQuery := query.QueryConfig.OriginalUserQuery
			if originalUserQuery == "" {
				originalUserQuery = query.Query
			}
			toolContext := toolcore.NewNbToolContext(ctx, tool, query.AccountId, query.UserId, query.ConversationId, query.MessageId, query.AgentId, originalUserQuery, nil, query.QueryContext, query.QueryConfig, action.ToolID)
			filtered := filterer.FilterConfigs(toolContext, configs)
			if len(filtered) > 0 && len(filtered) < len(configs) {
				ctx.GetLogger().Info("followup: narrowed tool configs via FilterConfigs",
					"tool", tool.Name(), "before", len(configs), "after", len(filtered))
				configs = filtered
			}
		}

		if len(configs) > 1 {
			return FollowupRequest{
				Question:        fmt.Sprintf("I have found multiple configurations for the tool %s, please select the one you are looking for:", tool.Name()),
				FollowupType:    FollowupTypeToolConfig,
				FollowupOptions: lo.Map(configs, func(c toolcore.ToolConfig, i int) string { return c.Name }),
				AgentName:       agent.GetName(),
				AgentId:         uuid.MustParse(query.AgentId),
				ToolName:        tool.Name(),
				ToolId:          action.ToolID,
			}, nil
		}
	}
	return FollowupRequest{}, nil
}

// PendingFollowupInfo describes the followup an agent is currently waiting on,
// used to enrich chat-action audits with consistent semantics across followup
// types: Query is always the originating user question, and the tool fields are
// populated only when the followup is a tool-confirmation.
type PendingFollowupInfo struct {
	// FollowupType is the kind of followup pending (text/single_select/
	// tool_config/tool_confirmation/…), recorded so security-relevant selections
	// (e.g. picking a cloud credential via tool_config) are filterable in audits.
	FollowupType string
	// IsToolConfirmation is true when the pending followup is the user
	// authorizing/declining a write/destructive tool action.
	IsToolConfirmation bool
	ToolName           string
	ToolId             string
	// Command is the operation the user is being asked to approve (tool-confirmation only), recorded so the audit shows what was accepted.
	Command string
	// Review is the assessment the approval card showed (tool-confirmation only), recorded so the audit shows what the approver read.
	Review *WriteCardReview
	// Query is the originating user question that raised the followup, recorded so an audit reader has the "why" behind the answer.
	Query string
}

// GetPendingFollowupInfo returns details of the followup the given agent is
// waiting on, or nil when it isn't waiting on one. It's a read-only lookup
// mirroring HandleFollowupResponse's resolution: Query comes from the followup's
// stored request context for any followup type, and the tool fields are filled
// only for tool-confirmation followups.
func GetPendingFollowupInfo(agentId, accountId, conversationId string) (*PendingFollowupInfo, error) {
	if agentId == "" {
		return nil, nil
	}
	dao := GetConversationDao()
	agents, err := dao.ListConversationAgents("", agentId)
	if err != nil {
		return nil, fmt.Errorf("GetPendingFollowupInfo: failed to list agents for %s: %w", agentId, err)
	}
	if len(agents) == 0 {
		return nil, nil
	}
	agent := agents[0]
	if !strings.EqualFold(string(agent.Status), string(AgentExecutionStatusWaiting)) || agent.FollowupMessageID == uuid.Nil {
		return nil, nil
	}
	followupMessage, err := dao.GetConversationMessage(agent.FollowupMessageID.String(), accountId, conversationId)
	if err != nil {
		return nil, fmt.Errorf("GetPendingFollowupInfo: failed to load followup message %s: %w", agent.FollowupMessageID, err)
	}

	info := &PendingFollowupInfo{}

	// Originating user question — message_context is the marshaled NBAgentRequest
	// captured when the followup was raised. Best-effort; leave empty if unreadable.
	if followupMessage.MessageContext != nil {
		var reqCtx struct {
			Query string `json:"query"`
		}
		if err := common.UnmarshalJson([]byte(*followupMessage.MessageContext), &reqCtx); err == nil {
			info.Query = strings.TrimSpace(reqCtx.Query)
		}
	}

	// Followup type + tool-confirmation specifics.
	if followupMessage.MessageConfig != nil {
		var followupReq FollowupRequest
		if err := common.UnmarshalJson([]byte(*followupMessage.MessageConfig), &followupReq); err == nil {
			info.FollowupType = string(followupReq.FollowupType)
			if followupReq.FollowupType == FollowupTypeToolConfirmation {
				info.IsToolConfirmation = true
				info.ToolName = followupReq.ToolName
				info.ToolId = followupReq.ToolId
				// Confirmation prompt ends with "Command - <cmd>"; take
				// the tail and unwrap a JSON-wrapped command so the audit shows the bare command.
				command := followupReq.Question
				if idx := strings.LastIndex(command, "Command - "); idx != -1 {
					command = command[idx+len("Command - "):]
				}
				info.Command = unwrapCommand(command)
				info.Review = followupReq.Review
			}
		}
	}

	return info, nil
}

// unwrapCommand returns the bare command from a confirmation-prompt tail. Tool
// inputs are often JSON like {"command":"…"} or {"query":"…"}; unwrap a
// well-known key (or a single string value) so the audit shows the raw command
// rather than a JSON blob.
func unwrapCommand(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}
	m := map[string]any{}
	if err := common.UnmarshalJson([]byte(trimmed), &m); err != nil {
		return trimmed
	}
	for _, k := range []string{"command", "query"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if len(m) == 1 {
		for _, v := range m {
			if v, ok := v.(string); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return trimmed
}

// followupMessageConfig builds the persisted message_config for a followup.
// Both the create path and the already-active-followup update path MUST build
// it here: a config missing confirmationKey records the user's answer under
// the bare tool name, which a per-action-scoped tool's resume can never match
// — the approval becomes invisible and the resume fails fast.
func followupMessageConfig(followupRequest FollowupRequest) map[string]any {
	cfg := map[string]any{
		"question":        followupRequest.Question,
		"followupType":    followupRequest.FollowupType,
		"followupOptions": followupRequest.FollowupOptions,
		"toolName":        followupRequest.ToolName,
		"toolId":          followupRequest.ToolId,
	}
	if followupRequest.ConfirmationKey != "" {
		cfg["confirmationKey"] = followupRequest.ConfirmationKey
	}
	if followupRequest.FollowupData != nil {
		cfg["followupData"] = followupRequest.FollowupData
	}
	if followupRequest.Target != nil {
		cfg["target"] = followupRequest.Target
		if followupRequest.CrossAccount {
			cfg["crossAccount"] = true
		}
	}
	if followupRequest.Review != nil {
		cfg["review"] = followupRequest.Review
	}
	return cfg
}

func GenerateFollowup(ctx *security.RequestContext, query NBAgentRequest, followupRequest FollowupRequest) (uuid.UUID, error) {
	// store followup question in context

	if followupRequest.AgentId == uuid.Nil {
		return uuid.Nil, errors.New("followup: agentid is required")
	}
	if followupRequest.AgentName == "" {
		return uuid.Nil, errors.New("followup: agentName is required")
	}
	if followupRequest.Question == "" {
		return uuid.Nil, errors.New("followup: question is required")
	}
	if followupRequest.FollowupType == "" {
		return uuid.Nil, errors.New("followup: followupType is required")
	}

	dao := GetConversationDao()

	// Lateral sibling dedup for tool_config followups (#30515).
	//
	// The same-agent dedup below catches re-entries on the SAME agent UUID;
	// the ancestor walk further down catches parent/child collisions. Neither
	// catches lateral siblings — when the top-level planner dispatches in
	// parallel to multiple sub-agent instances (each gets its own AgentId
	// UUID), each instance independently raises a tool_config followup for
	// the SAME tool, producing 2-3 identical "select <tool> config" cards in
	// the UI within seconds of each other.
	//
	// Reuse policy: if any sibling agent under the same user message_id
	// already has an active tool_config followup for the same toolName,
	// bind this agent's pointer to that followup and return its id. The
	// resume path at HandleFollowupAndResumeV2 separately walks all bound
	// siblings so they all advance when the user picks an answer.
	//
	// Scope: tool_config only. text/select/tool_confirmation legitimately
	// differ between siblings (e.g., two ticket sub-agents asking for
	// different field values) and must not be collapsed.
	if followupRequest.FollowupType == FollowupTypeToolConfig &&
		followupRequest.ToolName != "" &&
		query.MessageId != "" {
		// Serialize concurrent sibling sub-agents creating a tool_config
		// followup for the SAME (conv, user_msg, tool). The mutex holds
		// through the entire create flow below so the next waiting sibling
		// sees the committed insert and dedups via the lookup. See
		// toolConfigCreationLocks for the why.
		lockKey := query.ConversationId + ":" + query.MessageId + ":" + followupRequest.ToolName
		mu, _ := toolConfigCreationLocks.LoadOrStore(lockKey, &sync.Mutex{})
		mutex := mu.(*sync.Mutex)
		mutex.Lock()
		defer mutex.Unlock()

		existingId, lookupErr := dao.FindActiveSiblingToolConfigFollowup(
			query.AccountId, query.ConversationId, query.MessageId, followupRequest.ToolName,
		)
		if lookupErr == nil && existingId != uuid.Nil {
			ctx.GetLogger().Info("followup: sibling sub-agent already raised this tool-config followup, reusing",
				"conversationId", query.ConversationId,
				"userMessageId", query.MessageId,
				"tool", followupRequest.ToolName,
				"existingFollowupId", existingId,
				"currentAgentId", followupRequest.AgentId.String())
			// Bind this sibling to the existing followup. UpdateConversationAgentWithFollowup
			// also flips the agent's status to 'waiting' — exactly what we need so
			// bubble-up's CountWaitingSubAgents tracks it correctly. A bind failure
			// is logged but non-fatal: worst case the parent's resume retries the
			// followup creation and we re-hit this dedup branch on the next try.
			if bindErr := dao.UpdateConversationAgentWithFollowup(
				followupRequest.AgentId.String(), existingId.String(),
			); bindErr != nil {
				ctx.GetLogger().Warn("followup: failed to bind sibling agent to existing followup",
					"error", bindErr,
					"currentAgentId", followupRequest.AgentId.String(),
					"existingFollowupId", existingId)
			}
			return existingId, nil
		}
		if lookupErr != nil {
			// Lookup failure is benign — fall through to the regular create
			// path. Worst case we produce a duplicate followup, matching the
			// pre-fix behavior; that's strictly no-worse than silently failing.
			ctx.GetLogger().Warn("followup: lateral sibling lookup failed, falling back to create path",
				"error", lookupErr,
				"tool", followupRequest.ToolName)
		}
	}

	// Check if the agent already has an active followup message
	agents, err := dao.ListConversationAgents("", followupRequest.AgentId.String())
	if err == nil && len(agents) > 0 {
		existingAgent := agents[0]
		if existingAgent.FollowupMessageID != uuid.Nil {
			fmsg, fErr := dao.GetConversationMessage(existingAgent.FollowupMessageID.String(), query.AccountId, query.ConversationId)
			if fErr == nil && !IsTerminalConversationStatus(fmsg.Status) {
				ctx.GetLogger().Info("followup: agent already has an active followup message, updating config",
					"agentId", followupRequest.AgentId.String(),
					"followupMessageId", existingAgent.FollowupMessageID)
				if updateErr := dao.UpdateConversationMessageFollowupConfig(existingAgent.FollowupMessageID.String(), followupRequest); updateErr != nil {
					ctx.GetLogger().Error("followup: failed to update followup config", "error", updateErr)
				}
				return existingAgent.FollowupMessageID, nil
			}
		}
	}

	followupRequestConfig := followupMessageConfig(followupRequest)

	followUpContextJson, err := common.MarshalJson(query)
	if err != nil {
		return uuid.Nil, err
	}

	followupMessage, err := dao.SaveConversationMessage(uuid.NewString(), query.ConversationId, query.AccountId, query.UserId, MessageRoleAI, MessageTypeFollowup, followupRequest.Question, "", followupRequest.AgentName, followupRequest.AgentId, followupRequestConfig, string(followUpContextJson), "", "", ConversationStatusWaiting)
	if err != nil {
		return uuid.Nil, err
	}
	if runId := investigationRunOf(query.QueryConfig); runId != "" {
		// A follow-up an investigation stage raises belongs to that run, like the stage's own message.
		if err := dao.UpdateConversationMessageMetadata(followupMessage.String(), map[string]any{"investigation_run_id": runId}); err != nil {
			ctx.GetLogger().Warn("followup: investigation run not recorded on the follow-up", "error", err)
		}
	}
	err = dao.UpdateConversationMessage(query.MessageId, "", ConversationStatusWaiting)
	if err != nil {
		return uuid.Nil, err
	}

	// Ensure message ID fits within database column constraints
	err = dao.UpdateConversationAgentWithFollowup(followupRequest.AgentId.String(), followupMessage.String())
	if err != nil {
		return uuid.Nil, err
	}

	// Set followup on ancestor agents — but only if they don't already
	// have an active (non-completed) followup from another concurrent sub-agent.
	// Prevents overwriting when multiple parallel sub-agents each need independent
	// followups (#28141). Without this, redis's followup would clobber postgres's
	// on the common parent, and the parent's resume would only see one of them.
	//
	// Returns true if the agent's slot was set (now points at this followup), or
	// was already pointing at an active followup we shouldn't overwrite. Either
	// way the caller can skip generating a separate followup for that agent.
	setFollowupIfIdle := func(agentId string) bool {
		agents, lookupErr := dao.ListConversationAgents("", agentId)
		if lookupErr != nil || len(agents) == 0 {
			return false
		}
		existing := agents[0]
		if existing.FollowupMessageID != uuid.Nil {
			fmsg, fErr := dao.GetConversationMessage(existing.FollowupMessageID.String(), query.AccountId, query.ConversationId)
			if fErr == nil && !IsTerminalConversationStatus(fmsg.Status) {
				// Parent already has an active followup — don't overwrite.
				// A Failed/Killed/Terminated followup is considered inactive so
				// that a fresh followup from another sub-agent can reclaim the
				// parent's followup_message_id slot.
				return true
			}
		}
		if err := dao.UpdateConversationAgentWithFollowup(agentId, followupMessage.String()); err != nil {
			return false
		}
		return true
	}

	if followupRequest.AgentId.String() != query.AgentId && query.AgentId != "" && query.AgentId != uuid.Nil.String() {
		setFollowupIfIdle(query.AgentId)
	}

	// Walk the full ancestor chain so every agent above the one that raised the
	// followup points at the same followup_message_id. Without this, the parent's
	// executor runs, sees its own agent record has no followup, and calls
	// GenerateFollowup again — producing a duplicate followup card in the UI.
	// Bounded by maxAncestors to avoid infinite loops on malformed parent links.
	const maxAncestors = 16
	ancestorId := query.ParentAgentId
	visited := map[string]bool{
		followupRequest.AgentId.String(): true,
		query.AgentId:                    true,
	}
	for i := 0; i < maxAncestors; i++ {
		if ancestorId == "" || ancestorId == uuid.Nil.String() || visited[ancestorId] {
			break
		}
		visited[ancestorId] = true
		setFollowupIfIdle(ancestorId)
		parentId, _ := dao.GetConversationAgentParentAgentIdAndPreviousState(ancestorId)
		if parentId == ancestorId {
			break
		}
		ancestorId = parentId
	}

	return followupMessage, err
}

// FollowupResolutionMarker is the JSON payload written into the followup
// message's response column when the user dismisses a pending follow-up
// instead of answering it. Kept small and structured so the frontend and
// downstream analytics can tell "dismissed" apart from a real answer.
type FollowupResolutionMarker struct {
	Resolution string `json:"resolution"`
	Reason     string `json:"reason,omitempty"`
}

// agentBelongsToAccount reports whether agent is scoped to accountId.
// Shared by every follow-up resolution path (dismiss, legacy answer, V2
// resume) — none of them otherwise cross-check that a caller-supplied
// agentId actually belongs to the account the caller authenticated as; only
// conversation-level ownership gets validated upstream. (security review,
// PR #36564)
func agentBelongsToAccount(agent ConversationAgent, accountId string) bool {
	return agent.AccountID.String() == accountId
}

// HandleFollowupDismiss marks a pending follow-up question as dismissed
// without answering it. Soft cancel semantics: the associated agent moves to
// AgentExecutionStatusSkipped and the follow-up message moves to
// ConversationStatusTerminated with a structured marker (reason optional) in
// its response column. The caller is expected to terminate the broader
// conversation separately (see ConversationDao.TerminateConversation).
// Idempotent — a no-op if the agent is no longer waiting or has no active
// follow-up message. (#27582)
func HandleFollowupDismiss(ctx *security.RequestContext, accountId, conversationId, agentId, reason string) error {
	if agentId == "" {
		return errors.New("followup dismiss: agent_id is required")
	}
	dao := GetConversationDao()
	agents, err := dao.ListConversationAgents("", agentId)
	if err != nil {
		return fmt.Errorf("followup dismiss: lookup agent: %w", err)
	}
	if len(agents) == 0 {
		return errors.New("followup dismiss: agent not found")
	}
	agent := agents[0]
	// Cross-account guard: agentId alone would otherwise be sufficient to
	// look up and mutate any agent regardless of which account's
	// conversation it belongs to — the caller only validates
	// conversation-level ownership before reaching this agent-level
	// lookup. Same "not found" message as the zero-results case above so
	// an attacker probing IDs can't distinguish "doesn't exist" from
	// "exists in another account."
	if !agentBelongsToAccount(agent, accountId) {
		return errors.New("followup dismiss: agent not found")
	}
	// Cross-conversation guard: unlike HandleFollowupResponse and
	// TrySkipAndContinueFollowup, this function never calls
	// GetConversationMessage (whose query is already scoped by both
	// conversation_id and account_id), so nothing else here confirms the
	// agent belongs to the SUPPLIED conversationId — only that it belongs
	// to the right account. Two conversations in the same account would
	// otherwise let a caller dismiss the wrong one's follow-up. Same
	// "not found" message, deliberately.
	if agent.ConversationID.String() != conversationId {
		return errors.New("followup dismiss: agent not found")
	}
	if !strings.EqualFold(string(agent.Status), string(AgentExecutionStatusWaiting)) {
		ctx.GetLogger().Info("followup dismiss: agent not waiting, no-op",
			"agent_id", agentId, "status", agent.Status)
		return nil
	}
	if agent.FollowupMessageID == uuid.Nil {
		ctx.GetLogger().Info("followup dismiss: agent has no active followup message, no-op",
			"agent_id", agentId)
		return nil
	}
	markerJson, err := common.MarshalJson(FollowupResolutionMarker{
		Resolution: "dismissed",
		Reason:     reason,
	})
	if err != nil {
		return fmt.Errorf("followup dismiss: marshal marker: %w", err)
	}
	if err := dao.UpdateConversationMessage(agent.FollowupMessageID.String(), string(markerJson), ConversationStatusTerminated); err != nil {
		return fmt.Errorf("followup dismiss: update followup message: %w", err)
	}
	if err := dao.UpdateConversationAgentResponse(agent.ID.String(), "", AgentExecutionStatusSkipped, "", "", "", ""); err != nil {
		return fmt.Errorf("followup dismiss: update agent status: %w", err)
	}
	return nil
}

func HandleFollowupResponse(ctx *security.RequestContext, query NBAgentRequest) (ConversationMessage, error) {

	if query.AgentId == "" {
		return ConversationMessage{}, nil
	}

	dao := GetConversationDao()
	agents, err := dao.ListConversationAgents("", query.AgentId)
	if err != nil || len(agents) == 0 {
		return ConversationMessage{}, errors.New("followup: agentid is not found required")
	}
	agent := agents[0]
	// Cross-account guard — see agentBelongsToAccount's doc comment. Same
	// error as the not-found case above, deliberately.
	if !agentBelongsToAccount(agent, query.AccountId) {
		return ConversationMessage{}, errors.New("followup: agentid is not found required")
	}

	if !strings.EqualFold(string(agent.Status), string(AgentExecutionStatusWaiting)) {
		return ConversationMessage{}, nil
	}

	// store follwup question in context
	followupMessage, err := dao.GetConversationMessage(agent.FollowupMessageID.String(), query.AccountId, query.ConversationId)
	if err != nil {
		return ConversationMessage{}, err
	}
	if followupMessage.MessageConfig != nil {
		var followupReq FollowupRequest
		err := common.UnmarshalJson([]byte(*followupMessage.MessageConfig), &followupReq)
		if err == nil {
			if followupReq.ToolId != "" && followupReq.ToolName != "" && (followupReq.FollowupType == FollowupTypeUserInput || followupReq.FollowupType == FollowupTypeText || followupReq.FollowupType == FollowupTypeSingleSelect || followupReq.FollowupType == FollowupTypeMultiSelect) {
				// [Changed for TicketV2] Three fixes to followup response handling:
				// 1. Use original agent's message ID — the tool call was saved under the original request's
				//    message ID, not the followup response message ID. Previously caused DB lookup misses.
				// 2. Sanitize user input — TicketV2 collects free-form text (descriptions) that could contain
				//    XML-like tags breaking scratchpad parsing on agent resume.
				// 3. Format response with context — includes the original question so the LLM knows which
				//    field was answered and doesn't re-ask. Prevents duplicate followup loops.
				// Backward-compatible: FollowupTypeUserInput (old type) is still handled in the condition above.
				originalMessageId := agent.MessageID.String()

				var toolResponse string
				if followupReq.FollowupType == FollowupTypeMultiSelect {
					// For multi_select, query.Query is a JSON array string: '["opt1","opt2"]'
					var selectedOptions []string
					if err := json.Unmarshal([]byte(query.Query), &selectedOptions); err == nil && len(selectedOptions) > 0 {
						quoted := make([]string, len(selectedOptions))
						for i, opt := range selectedOptions {
							quoted[i] = fmt.Sprintf("%q", scratchpadTagRegex.ReplaceAllString(opt, ""))
						}
						toolResponse = fmt.Sprintf("User responded to \"%s\" by selecting: %s\nProceed with the user's selections. Do NOT ask this question again.", followupReq.Question, strings.Join(quoted, ", "))
					} else {
						// Fallback: treat as plain text if JSON parse fails
						sanitizedResponse := scratchpadTagRegex.ReplaceAllString(query.Query, "")
						toolResponse = fmt.Sprintf("User responded to \"%s\" with: %s\nProceed with the user's answer. Do NOT ask this question again.", followupReq.Question, sanitizedResponse)
					}
				} else {
					sanitizedResponse := scratchpadTagRegex.ReplaceAllString(query.Query, "")
					toolResponse = fmt.Sprintf("User responded to \"%s\" with: %s\nProceed with the user's answer. Do NOT ask this question again.", followupReq.Question, sanitizedResponse)
				}

				err = dao.UpdateConversationToolResponse(followupReq.ToolId, originalMessageId, query.ConversationId, query.AccountId, toolResponse, toolcore.NBToolResponseStatusSuccess)
				if err != nil {
					ctx.GetLogger().Warn("followup: unable to update tool response", "error", err, "toolId", followupReq.ToolId, "messageId", originalMessageId)
				}
			}
		} else {
			ctx.GetLogger().Error("followup: unable to unmarshal followup request", "error", err, "messageConfig", followupMessage.MessageConfig)
		}
	}
	// if followup message is of type toolConfig then, update messageContext

	if followupMessage.Status != ConversationStatusCompleted {
		// For multi_select, store the selected options as readable text in the DB
		responseText := query.Query
		var selectedOptions []string
		if json.Unmarshal([]byte(query.Query), &selectedOptions) == nil && len(selectedOptions) > 0 {
			responseText = strings.Join(selectedOptions, ", ")
		}

		err = dao.UpdateConversationMessage(agent.FollowupMessageID.String(), responseText, ConversationStatusCompleted)
		if err != nil {
			return ConversationMessage{}, err
		}
		err = dao.UpdateConversationMessage(query.MessageId, "", ConversationStatusInProgress)
		if err != nil {
			return ConversationMessage{}, err
		}
		err = dao.UpdateConversationAgentResponse(agent.ID.String(), "", AgentExecutionStatusInProgress, "", "", "", "")
		if err != nil {
			return ConversationMessage{}, err
		}

		followupMessage.Response = responseText

		return followupMessage, nil
	} else {
		err = dao.UpdateConversationAgentResponse(agent.ID.String(), "", AgentExecutionStatusInProgress, "", "", "", "")
		if err != nil {
			return ConversationMessage{}, err
		}
		return ConversationMessage{}, nil
	}
}
