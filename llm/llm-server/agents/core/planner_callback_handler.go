package core

import (
	"fmt"
	"maps"
	"nudgebee/llm/common"
	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"slices"
	"strings"
	"time"
)

func newPlannerExecutorCallbackHandler(ctx *security.RequestContext, request NBAgentRequest, agent NBAgent) NBAgentToolCallback {
	return &plannerExecutorCallbackHandler{
		ctx:     ctx,
		request: request,
		agent:   agent,
	}
}

type plannerExecutorCallbackHandler struct {
	ctx     *security.RequestContext
	request NBAgentRequest
	agent   NBAgent
}

var toolCallFailedResponse = []string{"[]", "", "{}", "null", "none", toolcore.ErrUnableToFetchData.Error(), "no data found", `{"result":[]}`}

// internalAdditionalDetailsKeys names the AdditionalDetails entries that are
// part of the in-process plumbing — sub-agent routing, orchestration,
// follow-up handoff, client-tool waiting/resume — and have no business landing
// in the persisted metadata column. Anything NOT in this set is treated as
// tool-surfaced telemetry the downstream consumers (ai_aggregate_tool_usage,
// conversation viewer) can reason about (e.g. delegate_agent's iterations_used
// / tools_used / budget_exhausted from PR #32334, which were being silently
// dropped before the merge below was wired in).
//
// The client-tool-waiting keys (`tool_name`, `tool_input`, `tool_id`,
// `followupId`) are filtered specifically because `tool_input` carries
// LLM-generated function-call arguments and sometimes user-typed content —
// not safe to land in the analytics surface as a side-effect of the persistence
// fix. Sourced inline from executor_planner.go:1477-1479, 2010-2012, 2093, 2474
// (no shared constants today; promote alongside the next refactor that touches
// the waiting/resume path).
var internalAdditionalDetailsKeys = map[string]struct{}{
	nbToolCallAdditionalDatailsAgentId:              {},
	nbToolCallAdditionalDatailsMessageId:            {},
	nbToolCallAdditionalDatailsQuery:                {},
	nbToolCallAdditionalDatailsFollowupRequest:      {},
	toolcore.ToolMessageConfigClientToolsKey:        {},
	toolcore.ToolMessageConfigToolConfigsKey:        {},
	toolcore.ToolMessageConfigCapabilitiesKey:       {},
	toolcore.ToolMessageConfigToolConfirmationKey:   {},
	toolcore.ToolMessageConfigToolConfigMetadataKey: {},
	"tool_name":  {},
	"tool_input": {},
	"tool_id":    {},
	"followupId": {},
}

// stripNullBytes removes null bytes (0x00) from strings.
// Null bytes are valid UTF-8 but rejected by PostgreSQL text columns.
func stripNullBytes(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

// mergeToolResponseMetadata flattens NBToolResponseMetadata + the non-internal
// subset of AdditionalDetails into a single JSONB blob for the
// llm_conversation_tool_calls.metadata column. Metadata wins on key collision
// (when Metadata sets the field — `omitempty` zero values are dropped before
// the merge, so an AD-supplied key with the same name survives in that case)
// because it's the typed contract the existing readers (tool_usage.go's
// `tc.metadata->>'execution_duration_ms'` / `tc.metadata->>'stderr'`) lean on;
// AdditionalDetails only fills tool-specific gaps without that contract.
//
// If the merged map can't be marshalled (e.g. an AdditionalDetails value
// contains an unmarshalable type — a channel, function, etc.), the helper
// falls back to marshalling Metadata alone. This preserves the pre-merge
// guarantee that a tool which correctly populates Metadata never loses its
// telemetry to a misbehaving AdditionalDetails value.
//
// Returns nil when there's nothing to persist so SaveConversationToolCall stores
// SQL NULL rather than an empty `{}`, matching prior behavior.
func mergeToolResponseMetadata(metadata *toolcore.NBToolResponseMetadata, additionalDetails map[string]any) ([]byte, error) {
	merged := map[string]any{}
	for k, v := range additionalDetails {
		if _, internal := internalAdditionalDetailsKeys[k]; internal {
			continue
		}
		merged[k] = v
	}
	var metaMap map[string]any
	if metadata != nil {
		b, mErr := common.MarshalJson(metadata)
		if mErr != nil {
			return nil, fmt.Errorf("mergeToolResponseMetadata: marshal Metadata: %w", mErr)
		}
		if uErr := common.UnmarshalJson(b, &metaMap); uErr != nil {
			return nil, fmt.Errorf("mergeToolResponseMetadata: unmarshal Metadata to map: %w", uErr)
		}
		// kubectl's stderr can echo what the command printed; it is stored, not shown to the model.
		if stderr, ok := metaMap["stderr"].(string); ok {
			metaMap["stderr"] = egressfilter.RedactForStorage(stderr)
		}
		maps.Copy(merged, metaMap)
	}
	if len(merged) == 0 {
		return nil, nil
	}
	if out, mErr := common.MarshalJson(merged); mErr == nil {
		return out, nil
	} else if metaMap != nil {
		// Fall back to Metadata-only marshal so a misbehaving AD value
		// doesn't take down the typed telemetry contract too.
		if out, mErr2 := common.MarshalJson(metaMap); mErr2 == nil {
			return out, nil
		}
		return nil, fmt.Errorf("mergeToolResponseMetadata: marshal merged map + Metadata fallback both failed: %w", mErr)
	} else {
		return nil, fmt.Errorf("mergeToolResponseMetadata: marshal merged map: %w", mErr)
	}
}

// withResolvedToolTarget copies additionalDetails and adds the config this tool
// call resolved to, plus the strategy that chose it. Returns the input unchanged
// when no config was involved (tools that need none).
func withResolvedToolTarget(additionalDetails map[string]any, queryConfig toolcore.NBQueryConfig, toolName string) map[string]any {
	// The executing tool context is authoritative for WHICH target ran and has
	// already recorded it; this only adds HOW it was chosen. Falling
	// back to the request map would attribute a stale name to a call that ran
	// against something else. Checked before cloning: this runs on every tool
	// call and most tools need no config at all.
	if _, ran := additionalDetails[toolcore.MetadataResolvedTarget]; !ran {
		return additionalDetails
	}
	out := maps.Clone(additionalDetails)
	if meta, ok := queryConfig.ToolConfigMetadata[toolName].(map[string]any); ok {
		if strategy, ok := meta["strategy"].(string); ok && strategy != "" {
			out[toolcore.MetadataResolvedBy] = strategy
		}
	}
	return out
}

func actionExecutionMetadata(action NBAgentPlannerToolAction) map[string]any {
	if action.ExecutionBatchID == "" && action.PlannerIteration <= 0 && action.PlanStep == "" {
		return nil
	}
	metadata := map[string]any{}
	if action.PlannerIteration > 0 {
		metadata["planner_iteration"] = action.PlannerIteration
	}
	if action.ExecutionBatchID != "" {
		metadata["execution_batch_id"] = action.ExecutionBatchID
		metadata["execution_mode"] = action.ExecutionMode
		metadata["execution_batch_size"] = action.ExecutionBatchSize
	}
	if action.ExecutionParallelismLimit > 0 {
		metadata["execution_parallelism_limit"] = action.ExecutionParallelismLimit
	}
	if action.SequentialFallbackReason != "" {
		metadata["sequential_fallback_reason"] = action.SequentialFallbackReason
	}
	if action.PlanStep != "" {
		metadata["plan_step"] = action.PlanStep
		if action.PlanStepInferred {
			metadata["plan_step_inferred"] = true
		}
	}
	return metadata
}

func mergeToolResponseMetadataWithAction(metadata *toolcore.NBToolResponseMetadata, additionalDetails map[string]any, action NBAgentPlannerToolAction) ([]byte, error) {
	executionMetadata := actionExecutionMetadata(action)
	if len(additionalDetails) == 0 && len(executionMetadata) == 0 {
		return mergeToolResponseMetadata(metadata, additionalDetails)
	}
	combined := maps.Clone(additionalDetails)
	if combined == nil {
		combined = map[string]any{}
	}
	for _, key := range []string{
		"planner_iteration",
		"execution_batch_id",
		"execution_mode",
		"execution_batch_size",
		"execution_parallelism_limit",
		"sequential_fallback_reason",
	} {
		delete(combined, key)
	}
	maps.Copy(combined, executionMetadata)
	if _, err := common.MarshalJson(combined); err != nil && len(executionMetadata) > 0 {
		// Tool-supplied AdditionalDetails may contain values encoding/json cannot
		// marshal. Preserve the executor-owned batch marker even when that optional
		// telemetry must be discarded.
		return mergeToolResponseMetadata(metadata, executionMetadata)
	}
	out, err := mergeToolResponseMetadata(metadata, combined)
	if err == nil || len(executionMetadata) == 0 {
		return out, err
	}
	return mergeToolResponseMetadata(metadata, executionMetadata)
}

func (h *plannerExecutorCallbackHandler) findTool(toolName string) (toolcore.NBTool, bool) {
	// check if it's a client tool first
	for _, ct := range h.request.ClientTools {
		if strings.EqualFold(ct.Name, toolName) {
			return toolcore.NewClientToolWrapper(ct), true
		}
	}

	nameToTool := getNameToTool(h.agent.GetSupportedTools(h.ctx))
	if tool, ok := nameToTool[strings.ToUpper(toolName)]; ok {
		return tool, true
	}

	canonicalToolName := toolcore.ResolveNBToolAlias(toolName)

	// Handle common aliases and prioritize system tools over custom agents/tools
	resolvedToolName := canonicalToolName
	if strings.EqualFold(resolvedToolName, "shell") {
		resolvedToolName = toolcore.ToolExecuteShellCommand
	}

	// check for registered system/custom tools FIRST
	if tool, found := toolcore.GetNBTool(h.request.AccountId, resolvedToolName); found && tool != nil {
		return tool, true
	}

	// fallback to custom agent with same name
	if agent, found := GetCustomNbAgent(h.ctx, h.request.AccountId, resolvedToolName, AgentStatusEnabled); found {
		return NewToolFromAgent(agent), true
	}

	return nil, false
}

// sqlVisibleTools keep their real input in `parameters` even when it contains SQL.
var sqlVisibleTools = map[string]struct{}{
	toolcore.ToolExecuteShellCommand: {},
	tools.ToolExecuteKubectlCommand:  {},
	tools.ToolExecuteMySQLQuery:      {},
	tools.ToolExecuteMSSQLQuery:      {},
	tools.ToolExecuteOracleQuery:     {},
	toolcore.NotebookToolName:        {},
}

func (h *plannerExecutorCallbackHandler) BeforeToolCall(toolcall NBAgentPlannerToolAction) {
	tool, ok := h.findTool(toolcall.Tool)

	if !ok {
		h.ctx.GetLogger().Error("toolcallbackhandler: tool not found", "tool", toolcall.Tool)
		return
	}
	userId := h.request.UserId
	if userId == "" {
		userId = h.ctx.GetSecurityContext().GetUserId()
	}
	var parameters = toolcall.ToolInput
	log := toolcall.Log
	var sqlArgs = ""
	if toolcall.Tool != tools.ToolExecutePostgresQuery && containsSQLQuery(fmt.Sprintf("%v", toolcall.ToolInput)) {
		sqlArgs = fmt.Sprintf("%v", toolcall.ToolInput)
		// Tools that query our own data (events, anomalies, traces) save no
		// `parameters`, so the UI shows no Query box for them. A command run on
		// the customer's systems, or the notebook text, is the user's to see.
		if _, visible := sqlVisibleTools[toolcall.Tool]; !visible {
			parameters = ""
		}
	}
	// memoryRefsJSON is the LLM's per-action attribution (point 7 of the
	// memory data-audit baseline). Marshalled here so the DAO layer stays
	// []byte-only. Nil ⇒ SQL '[]'::jsonb default. Written on the initial
	// in-progress insert; the AfterToolCallResponse UPDATE deliberately
	// doesn't touch memory_refs so the attribution survives status flips.
	var memoryRefsJSON []byte
	if len(toolcall.MemoryRefs) > 0 {
		var mErr error
		memoryRefsJSON, mErr = common.MarshalJson(toolcall.MemoryRefs)
		if mErr != nil {
			h.ctx.GetLogger().Warn("toolcallbackhandler: failed to marshal memory_refs, skipping attribution", "error", mErr)
			memoryRefsJSON = nil
		}
	}
	metadataJSON, mErr := mergeToolResponseMetadataWithAction(nil, nil, toolcall)
	if mErr != nil {
		h.ctx.GetLogger().Warn("toolcallbackhandler: failed to marshal tool execution metadata", "error", mErr)
	}
	err := GetConversationDao().SaveConversationToolCall(h.request.ConversationId, h.request.AccountId, userId, h.request.MessageId, h.request.AgentId, toolcall.ToolID, toolcall.Tool, stripNullBytes(parameters), stripNullBytes(log), stripNullBytes(sqlArgs), "", toolcore.NBToolResponseStatusInProgress, tool.GetType(), nil, nil, metadataJSON, memoryRefsJSON)
	if err != nil {
		h.ctx.GetLogger().Error("toolcallbackhandler: unable to save tool call", "error", err.Error())
	}
}

// skillReferenceMetadata builds the Additional Contexts row for one skill or
// knowledge-base reference produced by load_skills / search_skills.
//
// Description carries the purpose guidance, which is the same sentence for every
// knowledge base of a category. That is enough for a whole-document knowledge
// base, whose body the panel reads from the KB row itself — but not for a
// chunked one (a PDF's pages and figures), where the row would say nothing about
// WHICH chunk was read. Stamping the retrieved text as "content" mirrors what
// the pre-step already does, and the panel prefers it over the description.
func skillReferenceMetadata(kind, tool string, ref toolcore.NBToolResponseReference) map[string]any {
	metadata := map[string]any{
		// Skills share reference_type "knowledge_base" with pre-step documents;
		// kind is what tells them apart.
		"kind":        kind,
		"via":         tool,
		"name":        ref.Text,
		"description": ref.Description,
	}
	if snippet := strings.TrimSpace(ref.Snippet); snippet != "" {
		limit := kbRefSnippetMaxChars
		if kind == AgentReferenceKindKBDocument {
			// Synced pages have no stored KB body, so this is all the panel can show.
			limit = knowledge.MaxKnowledgeReferenceBytes
		}
		metadata["content"] = TruncateHead(snippet, limit)
	}
	if ref.Handle != "" {
		metadata["handle"] = ref.Handle
	}
	if ref.SourceUrl != "" {
		metadata["url"] = ref.SourceUrl
	}
	// Identity of a retrieved document, so it can be read again once its candidate handle
	// has expired.
	if ref.KBID != "" {
		metadata["kb_id"] = ref.KBID
	}
	if ref.DocumentID != "" {
		metadata["document_id"] = ref.DocumentID
	}
	if ref.Purpose != "" {
		metadata["purpose"] = ref.Purpose
	}
	return metadata
}

// skillKBReferences turns the references of one load_skills or search_skills call into the
// agent references saved for the Additional Contexts tab.
//
// A loaded document also gets load_order, a key that sorts documents into the order they were
// loaded. The rows of one message come back newest first, but rows saved in one transaction
// share a timestamp and agents run in parallel, so arrival order cannot say which document an
// answer read first; readers sort on this key instead. It is microseconds since the epoch plus
// the position within the call: small enough to stay exact when read back as a JSON number.
func skillKBReferences(tool string, refs []toolcore.NBToolResponseReference, now time.Time) []AgentReference {
	var kbRefs []AgentReference
	for _, ref := range refs {
		if (ref.Type != "skill" && ref.Type != "knowledge_base") || ref.Url == "" {
			continue
		}
		kind := AgentReferenceKindSkill
		if ref.Type == "knowledge_base" {
			kind = AgentReferenceKindKBDocument
		}
		metadata := skillReferenceMetadata(kind, tool, ref)
		if strings.EqualFold(tool, "load_skills") {
			metadata["load_order"] = now.UnixMicro() + int64(len(kbRefs))
		}
		kbRefs = append(kbRefs, AgentReference{Type: AgentReferenceTypeKB, ReferenceID: ref.Url, Metadata: metadata})
	}
	return kbRefs
}

func (h *plannerExecutorCallbackHandler) AfterToolCallResponse(tcr NBAgentPlannerToolAction, response toolcore.NBToolResponse) {
	tool, ok := h.findTool(tcr.Tool)

	if !ok {
		h.ctx.GetLogger().Error("toolcallbackhandler: tool not found", "tool", tcr.Tool)
		return
	}
	userId := h.request.UserId
	if userId == "" {
		userId = h.ctx.GetSecurityContext().GetUserId()
	}
	status := toolcore.NBToolResponseStatusSuccess
	if slices.Contains(toolCallFailedResponse, response.Data) {
		status = toolcore.NBToolResponseStatusError
	}
	if response.Status != "" {
		status = response.Status
	}
	var refAgentId *string
	if response.AdditionalDetails != nil && response.AdditionalDetails[nbToolCallAdditionalDatailsAgentId] != nil && response.AdditionalDetails[nbToolCallAdditionalDatailsAgentId] != "" {
		refAgentId2 := response.AdditionalDetails[nbToolCallAdditionalDatailsAgentId].(string)
		if refAgentId2 != h.request.AgentId {
			refAgentId = &refAgentId2
		}
	}

	// Build the V751 metadata JSONB blob: Metadata (typed telemetry) merged
	// with the non-internal subset of AdditionalDetails (per-tool extras like
	// delegate_agent's iterations_used / tools_used). Failure is non-fatal —
	// log and persist NULL so the row still lands.
	// Which target this call actually hit, and how it was chosen. Without this a
	// wrong-target answer is invisible in the transcript: an event investigation
	// queried another server entirely and the only way to notice was matching its
	// figures against a different run's output.
	additionalDetails := withResolvedToolTarget(response.AdditionalDetails, h.request.QueryConfig, tcr.Tool)
	metadataJSON, mErr := mergeToolResponseMetadataWithAction(response.Metadata, additionalDetails, tcr)
	if mErr != nil {
		h.ctx.GetLogger().Warn("toolcallbackhandler: failed to marshal tool metadata", "error", mErr)
	}
	// Pass nil for memoryRefs here — the ON CONFLICT UPDATE clause in
	// SaveConversationToolCall deliberately doesn't touch memory_refs, so
	// the attribution captured on the initial in-progress insert survives
	// this status-update path.
	err := GetConversationDao().SaveConversationToolCall(h.request.ConversationId, h.request.AccountId, userId, h.request.MessageId, h.request.AgentId, tcr.ToolID, tcr.Tool, "", stripNullBytes(tcr.Log), "", stripNullBytes(response.Data), status, tool.GetType(), refAgentId, response.References, metadataJSON, nil)
	if err != nil {
		h.ctx.GetLogger().Error("toolcallbackhandler: unable to save tool call", "error", err.Error())
	}

	// Sub-steps the tool recorded (inventory queries, cluster commands) become
	// their own rows under this one so the UI can show what actually ran.
	PersistToolCallSteps(h.ctx, h.request.ConversationId, h.request.AccountId, userId, h.request.MessageId,
		h.request.AgentId, tcr.ToolID, response.Metadata, tool.GetType())

	// Save skill references as agent-level KB references so they appear in the
	// "Additional Contexts" tab. The Url field carries the KB ID for the join.
	// Both load_skills (by name) and search_skills (by query) produce skill
	// references, so a mid-conversation search is recorded the same way.
	if (strings.EqualFold(tcr.Tool, "load_skills") || strings.EqualFold(tcr.Tool, "search_skills")) && status == toolcore.NBToolResponseStatusSuccess {
		kbRefs := skillKBReferences(tcr.Tool, response.References, time.Now())
		if len(kbRefs) > 0 {
			if refErr := GetConversationDao().SaveAgentReferences(h.request.AccountId, h.request.ConversationId, h.request.MessageId, h.request.AgentId, kbRefs); refErr != nil {
				h.ctx.GetLogger().Warn("toolcallbackhandler: failed to save skill KB references", "error", refErr)
			}
		}
	}
}
