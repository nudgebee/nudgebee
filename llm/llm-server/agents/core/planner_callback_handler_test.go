package core

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"nudgebee/llm/security"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/knowledge"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
)

// TestMergeToolResponseMetadata_NilInputsReturnNil pins the historical contract:
// a tool that populates neither Metadata nor AdditionalDetails persists NULL on
// the metadata column (not `{}`). SaveConversationToolCall checks `len(blob)==0`
// before binding the JSONB param, so the helper returning nil keeps NULL on disk.
func TestMergeToolResponseMetadata_NilInputsReturnNil(t *testing.T) {
	blob, err := mergeToolResponseMetadata(nil, nil)
	assert.NoError(t, err)
	assert.Nil(t, blob)
}

// TestMergeToolResponseMetadata_OnlyInternalAdditionalDetailsReturnsNil locks in
// the filter: a tool response that ONLY carries internal-routing keys (agent_id,
// client_tools, follow-up handoff) must NOT produce a metadata blob. Persisting
// {"agent_id":"<uuid>"} would leak the in-process routing identifier into the
// downstream analytics query surface (tool_usage.go reads `tc.metadata->>'…'`).
func TestMergeToolResponseMetadata_OnlyInternalAdditionalDetailsReturnsNil(t *testing.T) {
	blob, err := mergeToolResponseMetadata(nil, map[string]any{
		nbToolCallAdditionalDatailsAgentId:         "00000000-0000-0000-0000-000000000001",
		nbToolCallAdditionalDatailsMessageId:       "msg-1",
		nbToolCallAdditionalDatailsQuery:           "what is broken?",
		nbToolCallAdditionalDatailsFollowupRequest: map[string]any{"foo": "bar"},
		toolcore.ToolMessageConfigClientToolsKey:   []any{"client-tool-1"},
	})
	assert.NoError(t, err)
	assert.Nil(t, blob, "all-internal AdditionalDetails must collapse to NULL — none of these keys belong in the persisted JSONB")
}

// TestMergeToolResponseMetadata_MetadataOnlyMatchesLegacyShape proves the
// pre-merge code path (Metadata alone, no AdditionalDetails) still produces the
// exact same on-disk JSON. Any drift here breaks tool_usage.go's
// `tc.metadata->>'execution_duration_ms'` reader, which is the cost-analyser
// data source.
func TestMergeToolResponseMetadata_MetadataOnlyMatchesLegacyShape(t *testing.T) {
	meta := &toolcore.NBToolResponseMetadata{
		ExitStatus:          1,
		ExecutionDurationMs: 1234,
		Stderr:              "permission denied",
	}
	blob, err := mergeToolResponseMetadata(meta, nil)
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, float64(1), got["exit_status"])
	assert.Equal(t, float64(1234), got["execution_duration_ms"])
	assert.Equal(t, "permission denied", got["stderr"])
	// `omitempty` fields must not leak as zero values.
	_, hasTruncated := got["truncated"]
	assert.False(t, hasTruncated, "truncated=false should be omitted via omitempty")
	_, hasOriginalLen := got["original_len"]
	assert.False(t, hasOriginalLen, "original_len=0 should be omitted via omitempty")
}

// #43660: kubectl's stderr is stored with the tool call, so it is masked like the output.
func TestMergeToolResponseMetadata_MasksStderr(t *testing.T) {
	enableToolOutputRedaction(t)
	meta := &toolcore.NBToolResponseMetadata{Stderr: "error: DB_PASSWORD=s3cr3tValue9 rejected"}
	blob, err := mergeToolResponseMetadata(meta, nil)
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, "error: DB_PASSWORD=[REDACTED:secret-assignment] rejected", got["stderr"])
	assert.Equal(t, "error: DB_PASSWORD=s3cr3tValue9 rejected", meta.Stderr, "the caller's metadata is not changed")
}

// TestMergeToolResponseMetadata_DelegateTelemetryPersists is the regression
// guard for the bug this helper fixes: delegate_agent emits per-call telemetry
// (iterations_used / tools_used / budget_exhausted / iteration_budget /
// total_steps from agent_delegate.go:192-201) via AdditionalDetails, and PR
// #32334's whole point was to surface that signal. Before the merge, those keys
// were dropped on the floor and the only "metadata" persisted was the typed
// Metadata struct — which delegate_agent doesn't populate at all.
func TestMergeToolResponseMetadata_DelegateTelemetryPersists(t *testing.T) {
	additional := map[string]any{
		nbToolCallAdditionalDatailsAgentId: "00000000-0000-0000-0000-000000000001", // internal — must drop
		"iteration_budget":                 10,
		"iterations_used":                  4,
		"total_steps":                      7,
		"budget_exhausted":                 false,
		"tools_used":                       map[string]any{"kubectl": 2, "fetch_logs": 2},
	}
	blob, err := mergeToolResponseMetadata(nil, additional)
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))

	_, hasAgentID := got["agent_id"]
	assert.False(t, hasAgentID, "internal agent_id key must NOT land in the persisted blob")
	assert.Equal(t, float64(10), got["iteration_budget"])
	assert.Equal(t, float64(4), got["iterations_used"])
	assert.Equal(t, float64(7), got["total_steps"])
	assert.Equal(t, false, got["budget_exhausted"])
	tu, ok := got["tools_used"].(map[string]any)
	assert.True(t, ok, "tools_used must round-trip as a JSON object")
	assert.Equal(t, float64(2), tu["kubectl"])
	assert.Equal(t, float64(2), tu["fetch_logs"])
}

// TestMergeToolResponseMetadata_MetadataWinsOnKeyCollision pins the precedence
// rule: if a tool ever populates AdditionalDetails with a key that collides
// with NBToolResponseMetadata's typed schema, the typed value wins. Otherwise
// a buggy tool could overwrite e.g. `execution_duration_ms` and corrupt the
// downstream latency aggregates in tool_usage.go.
func TestMergeToolResponseMetadata_MetadataWinsOnKeyCollision(t *testing.T) {
	meta := &toolcore.NBToolResponseMetadata{
		ExitStatus:          0,
		ExecutionDurationMs: 999,
	}
	additional := map[string]any{
		"exit_status":           42,     // would corrupt aggregates if it won
		"execution_duration_ms": 111111, // ditto
		"iterations_used":       3,      // legitimately new
	}
	blob, err := mergeToolResponseMetadata(meta, additional)
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, float64(0), got["exit_status"], "Metadata.ExitStatus must win on collision")
	assert.Equal(t, float64(999), got["execution_duration_ms"], "Metadata.ExecutionDurationMs must win on collision")
	assert.Equal(t, float64(3), got["iterations_used"], "non-colliding AdditionalDetails key must still land")
}

// TestMergeToolResponseMetadata_MixedInternalAndPublicAdditionalDetails covers
// the realistic delegate_agent shape: a single AdditionalDetails map carrying
// BOTH the internal agent_id (used for refAgentId routing in
// AfterToolCallResponse) AND public telemetry the persisted blob should keep.
// Failure mode this guards against: a regex-style filter that's too broad and
// drops the public keys, or one that's too narrow and lets agent_id leak.
func TestMergeToolResponseMetadata_MixedInternalAndPublicAdditionalDetails(t *testing.T) {
	meta := &toolcore.NBToolResponseMetadata{
		ExitStatus:          0,
		ExecutionDurationMs: 4500,
	}
	additional := map[string]any{
		nbToolCallAdditionalDatailsAgentId:         "sub-agent-uuid", // internal
		nbToolCallAdditionalDatailsFollowupRequest: map[string]any{}, // internal
		toolcore.ToolMessageConfigClientToolsKey:   []any{},          // internal
		"iterations_used":                          4,                // public
		"tools_used":                               map[string]any{"shell": 1, "kubectl": 3},
		"budget_exhausted":                         true,
	}
	blob, err := mergeToolResponseMetadata(meta, additional)
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))

	for _, internal := range []string{
		nbToolCallAdditionalDatailsAgentId,
		nbToolCallAdditionalDatailsFollowupRequest,
		toolcore.ToolMessageConfigClientToolsKey,
	} {
		_, found := got[internal]
		assert.Falsef(t, found, "internal key %q must NOT land in the persisted blob", internal)
	}
	assert.Equal(t, float64(0), got["exit_status"])
	assert.Equal(t, float64(4500), got["execution_duration_ms"])
	assert.Equal(t, float64(4), got["iterations_used"])
	assert.Equal(t, true, got["budget_exhausted"])
	tu, ok := got["tools_used"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, float64(1), tu["shell"])
	assert.Equal(t, float64(3), tu["kubectl"])
}

// TestInternalAdditionalDetailsKeys_StaysInSyncWithCallsites is a structural
// reminder: if you add a new internal AD key to factory_agent.go or
// tool_context.go, add it to internalAdditionalDetailsKeys too — otherwise the
// next contributor will be debugging why a routing UUID leaked into the cost
// analyser.
func TestInternalAdditionalDetailsKeys_StaysInSyncWithCallsites(t *testing.T) {
	for _, k := range []string{
		nbToolCallAdditionalDatailsAgentId,
		nbToolCallAdditionalDatailsMessageId,
		nbToolCallAdditionalDatailsQuery,
		nbToolCallAdditionalDatailsFollowupRequest,
		toolcore.ToolMessageConfigClientToolsKey,
		toolcore.ToolMessageConfigToolConfigsKey,
		toolcore.ToolMessageConfigCapabilitiesKey,
		toolcore.ToolMessageConfigToolConfirmationKey,
		toolcore.ToolMessageConfigToolConfigMetadataKey,
	} {
		_, ok := internalAdditionalDetailsKeys[k]
		assert.Truef(t, ok, "internalAdditionalDetailsKeys must include %q (defined in factory_agent.go or tool_context.go)", k)
	}
}

// TestMergeToolResponseMetadata_FiltersClientToolWaitingKeys pins the
// orchestration-key filter added after the initial review: when the planner
// emits a "Waiting for client to execute tool" response
// (executor_planner.go:2009-2012, 2092, 2473, 1477-1479), it stamps tool_name
// / tool_input / tool_id / followupId into AdditionalDetails so the resume
// flow can pick them up. tool_input in particular carries LLM-generated
// function-call arguments and sometimes user-typed content — none of which
// belongs in the metadata analytics surface. These keys are filtered as
// aggressively as the routing UUIDs.
func TestMergeToolResponseMetadata_FiltersClientToolWaitingKeys(t *testing.T) {
	blob, err := mergeToolResponseMetadata(nil, map[string]any{
		"tool_name":       "internal_runbook_step",
		"tool_input":      map[string]any{"user_email": "a@b.c", "free_text": "<llm-generated args>"},
		"tool_id":         "tc-abc-123",
		"followupId":      "fup-xyz-789",
		"iterations_used": 2, // legitimate public telemetry — MUST survive
	})
	assert.NoError(t, err)
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	for _, k := range []string{"tool_name", "tool_input", "tool_id", "followupId"} {
		_, found := got[k]
		assert.Falsef(t, found, "%q is orchestration state, not telemetry — must NOT land in metadata", k)
	}
	assert.Equal(t, float64(2), got["iterations_used"], "non-orchestration AD key must still land alongside")
}

// TestMergeToolResponseMetadata_FallsBackToMetadataOnAdMarshalFail is the
// regression guard for the marshal-fail concern surfaced in self-review: a
// future tool could put an unmarshalable value (channel, func, complex
// struct) in AdditionalDetails. Pre-merge, that input only dropped AD; the
// Metadata typed telemetry was unaffected because it took an independent
// marshal path. The merge step joins them, so without the fallback BOTH
// would now be lost. The helper must isolate the failure — Metadata-only
// blob is the correct degradation, matching pre-merge behavior.
func TestMergeToolResponseMetadata_FallsBackToMetadataOnAdMarshalFail(t *testing.T) {
	meta := &toolcore.NBToolResponseMetadata{
		ExitStatus:          0,
		ExecutionDurationMs: 1234,
	}
	additional := map[string]any{
		"iterations_used":  3,
		"unmarshalable_ch": make(chan int), // encoding/json refuses to marshal channels
	}
	blob, err := mergeToolResponseMetadata(meta, additional)
	assert.NoError(t, err, "marshal-fail on AD must NOT propagate as a hard error — Metadata fallback should absorb it")
	assert.NotNil(t, blob, "fallback must produce a Metadata-only blob, not NULL")
	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, float64(0), got["exit_status"])
	assert.Equal(t, float64(1234), got["execution_duration_ms"])
	_, hasIter := got["iterations_used"]
	assert.False(t, hasIter, "fallback path is Metadata-only; AD keys are dropped — corollary: a misbehaving tool loses its public AD telemetry but keeps the typed contract")
}

// TestMergeToolResponseMetadata_FallsBackHardWhenMetadataIsNil locks in the
// other half of the fallback semantics: if there's no Metadata to fall back
// to and the merged map can't be marshalled, surface the error so the caller
// can log it. The previous helper version swallowed this case silently.
func TestMergeToolResponseMetadata_FallsBackHardWhenMetadataIsNil(t *testing.T) {
	blob, err := mergeToolResponseMetadata(nil, map[string]any{
		"iterations_used":  3,
		"unmarshalable_ch": make(chan int),
	})
	assert.Error(t, err, "no Metadata to fall back to + AD marshal-fail must surface an error")
	assert.Nil(t, blob)
}

func TestMergeToolResponseMetadataWithAction_EmptyInputRemainsNil(t *testing.T) {
	blob, err := mergeToolResponseMetadataWithAction(nil, nil, NBAgentPlannerToolAction{})
	assert.NoError(t, err)
	assert.Nil(t, blob, "single-action calls without telemetry must preserve NULL metadata")
}

func TestMergeToolResponseMetadataWithAction_PersistsExecutionBatch(t *testing.T) {
	action := NBAgentPlannerToolAction{
		PlannerIteration:          2,
		ExecutionBatchID:          "batch-1",
		ExecutionMode:             executionModeParallelDispatch,
		ExecutionBatchSize:        3,
		ExecutionParallelismLimit: 2,
	}
	blob, err := mergeToolResponseMetadataWithAction(&toolcore.NBToolResponseMetadata{
		ExecutionDurationMs: 125,
	}, map[string]any{
		"execution_batch_id": "tool-supplied-value",
		"custom_metric":      "kept",
	}, action)
	assert.NoError(t, err)

	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, "batch-1", got["execution_batch_id"], "executor metadata must override tool-supplied collisions")
	assert.EqualValues(t, 2, got["planner_iteration"])
	assert.Equal(t, executionModeParallelDispatch, got["execution_mode"])
	assert.Equal(t, float64(3), got["execution_batch_size"])
	assert.Equal(t, float64(2), got["execution_parallelism_limit"])
	assert.Equal(t, float64(125), got["execution_duration_ms"])
	assert.Equal(t, "kept", got["custom_metric"])
}

func TestMergeToolResponseMetadataWithAction_PersistsSingleToolIteration(t *testing.T) {
	blob, err := mergeToolResponseMetadataWithAction(nil, nil, NBAgentPlannerToolAction{PlannerIteration: 3})
	assert.NoError(t, err)

	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.EqualValues(t, 3, got["planner_iteration"])
	_, hasBatchID := got["execution_batch_id"]
	assert.False(t, hasBatchID)
}

func TestMergeToolResponseMetadataWithAction_PersistsSequentialFallback(t *testing.T) {
	action := NBAgentPlannerToolAction{
		ExecutionBatchID:         "batch-2",
		ExecutionMode:            executionModeSequentialDispatch,
		ExecutionBatchSize:       4,
		SequentialFallbackReason: "unresolved_tool_config",
	}
	blob, err := mergeToolResponseMetadataWithAction(nil, nil, action)
	assert.NoError(t, err)

	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, "batch-2", got["execution_batch_id"])
	assert.Equal(t, executionModeSequentialDispatch, got["execution_mode"])
	assert.Equal(t, float64(4), got["execution_batch_size"])
	assert.Equal(t, "unresolved_tool_config", got["sequential_fallback_reason"])
	_, hasLimit := got["execution_parallelism_limit"]
	assert.False(t, hasLimit, "sequential batches must not advertise unused parallelism")
}

func TestMergeToolResponseMetadataWithAction_BadToolTelemetryKeepsExecutionBatch(t *testing.T) {
	action := NBAgentPlannerToolAction{
		ExecutionBatchID:   "batch-3",
		ExecutionMode:      executionModeParallelDispatch,
		ExecutionBatchSize: 2,
	}
	blob, err := mergeToolResponseMetadataWithAction(&toolcore.NBToolResponseMetadata{
		ExecutionDurationMs: 50,
	}, map[string]any{
		"unmarshalable_ch": make(chan int),
	}, action)
	assert.NoError(t, err)

	var got map[string]any
	assert.NoError(t, json.Unmarshal(blob, &got))
	assert.Equal(t, "batch-3", got["execution_batch_id"])
	assert.Equal(t, executionModeParallelDispatch, got["execution_mode"])
	assert.Equal(t, float64(2), got["execution_batch_size"])
	assert.Equal(t, float64(50), got["execution_duration_ms"])
	_, hasBadValue := got["unmarshalable_ch"]
	assert.False(t, hasBadValue)
}

// TestSkillReferenceMetadata_SnippetBecomesContent pins the Additional Contexts
// row for a chunked knowledge base. Without "content" the panel falls back to
// the description — the same guidance sentence on every chunk of the document —
// so a PDF's four figure rows all read identically and name no page.
func TestSkillReferenceMetadata_SnippetBecomesContent(t *testing.T) {
	ref := toolcore.NBToolResponseReference{
		Text:        "pod_memory_reaching_limit",
		Url:         "kb-1",
		Description: "Reference: use as supporting information, not as a required procedure.",
		Snippet:     "runbook.pdf — page 2, figure 1\nservices-server 1Gi 85.5% raise to 1536Mi (CAB-2291)",
	}

	got := skillReferenceMetadata(AgentReferenceKindKBDocument, "load_skills", ref)

	assert.Equal(t, ref.Snippet, got["content"])
	assert.Equal(t, ref.Description, got["description"])
	assert.Equal(t, "load_skills", got["via"])
	assert.Equal(t, AgentReferenceKindKBDocument, got["kind"])
}

// A reference with no retrieved text must not invent an empty content key: the
// panel's COALESCE treats ” as present and would render a blank row.
func TestSkillReferenceMetadata_NoSnippetLeavesContentUnset(t *testing.T) {
	got := skillReferenceMetadata(AgentReferenceKindSkill, "search_skills",
		toolcore.NBToolResponseReference{Text: "runbook", Url: "kb-2", Snippet: "   "})

	_, ok := got["content"]
	assert.False(t, ok, "empty snippet must not set content")
}

// The snippet is capped so one long chunk cannot bloat every reference row.
func TestSkillReferenceMetadata_SnippetTruncated(t *testing.T) {
	long := strings.Repeat("x", kbRefSnippetMaxChars+500)
	got := skillReferenceMetadata(AgentReferenceKindSkill, "load_skills",
		toolcore.NBToolResponseReference{Text: "big", Url: "kb-3", Snippet: long})

	assert.LessOrEqual(t, len(got["content"].(string)), kbRefSnippetMaxChars)
}

// A loaded document keeps its page so the panel can show more than the first 700 characters.
func TestSkillReferenceMetadata_DocumentKeepsPage(t *testing.T) {
	page := strings.Repeat("x", 9000)
	got := skillReferenceMetadata(AgentReferenceKindKBDocument, "load_skills",
		toolcore.NBToolResponseReference{Text: "runbook", Url: "https://kb/1", Snippet: page})
	assert.Equal(t, page, got["content"])

	huge := strings.Repeat("x", knowledge.MaxKnowledgeReferenceBytes+500)
	got = skillReferenceMetadata(AgentReferenceKindKBDocument, "load_skills",
		toolcore.NBToolResponseReference{Text: "runbook", Url: "https://kb/1", Snippet: huge})
	assert.LessOrEqual(t, len(got["content"].(string)), knowledge.MaxKnowledgeReferenceBytes)
}

func TestSkillReferenceMetadataKeepsTheDocumentsHandleAndLink(t *testing.T) {
	got := skillReferenceMetadata(AgentReferenceKindKBDocument, "load_skills", toolcore.NBToolResponseReference{
		Text: "Queue runbook", Snippet: "Step 1", Handle: "knowledge:a", SourceUrl: "https://wiki.example.com/queue"})
	assert.Equal(t, "knowledge:a", got["handle"])
	assert.Equal(t, "https://wiki.example.com/queue", got["url"])
	assert.Equal(t, "Step 1", got["content"])

	got = skillReferenceMetadata(AgentReferenceKindSkill, "load_skills", toolcore.NBToolResponseReference{Text: "skill"})
	assert.NotContains(t, got, "handle")
	assert.NotContains(t, got, "url")
}

// toolArgsDao records the parameters and params_sql each tool-call row is saved with.
type toolArgsDao struct {
	fakeConversationDao
	toolArgs, toolArgsSql string
}

func (d *toolArgsDao) SaveConversationToolCall(_, _, _, _, _, _, _, toolArgs, _, toolArgsSql, _ string, _ toolcore.NBToolResponseStatus, _ toolcore.NBToolType, _ *string, _ []toolcore.NBToolResponseReference, _, _ []byte) error {
	d.toolArgs, d.toolArgsSql = toolArgs, toolArgsSql
	return nil
}

// SQL in a customer-side command (shell, kubectl, customer DBs) or the notebook is
// saved as-is in `parameters`, which the UI shows as the Query box. Tools that
// query our own data save no `parameters`, so no Query box. The SQL always goes
// to params_sql.
func TestBeforeToolCall_SQLInputParameters(t *testing.T) {
	input := `{"command":"kubectl exec postgres-0 -- psql -c \"select state, count(*) from pg_stat_activity group by 1\""}`
	cases := []struct {
		tool, wantParams string
	}{
		{"shell_execute", input},
		{"update_notebook", input},
		{"events_execute", ""},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			dao := &toolArgsDao{}
			previous := GetConversationDao()
			SetConversationDao(dao)
			t.Cleanup(func() { SetConversationDao(previous) })

			tool := &MockContextCapturingTool{NameVal: tc.tool}
			request := NBAgentRequest{ConversationId: "c", MessageId: "m", AgentId: "a", AccountId: "acc", UserId: "u"}
			handler := newPlannerExecutorCallbackHandler(security.NewRequestContextForSuperAdmin(), request, &MockAgent{SupportedTools: []toolcore.NBTool{tool}})

			handler.BeforeToolCall(NBAgentPlannerToolAction{Tool: tc.tool, ToolID: tc.tool + "-1", ToolInput: input})

			assert.Equal(t, tc.wantParams, dao.toolArgs)
			assert.Equal(t, input, dao.toolArgsSql)
		})
	}
}

// The metrics step's provider (agents.MetricsProviderMetadataKey; core cannot import
// agents) must survive into the saved metadata, where the app reads it for the logo.
func TestMergeToolResponseMetadata_KeepsMetricsProvider(t *testing.T) {
	out, err := mergeToolResponseMetadata(nil, map[string]any{"metrics_provider": "sciencelogic"})
	assert.NoError(t, err)
	assert.JSONEq(t, `{"metrics_provider":"sciencelogic"}`, string(out))
}

// A loaded procedure is recorded as one, so a later reader can tell the SOP an
// answer followed from reference material.
func TestSkillReferenceMetadata_StampsPurpose(t *testing.T) {
	got := skillReferenceMetadata(AgentReferenceKindSkill, "load_skills",
		toolcore.NBToolResponseReference{Text: "Disk full runbook", Url: "kb-1", Purpose: "procedure"})
	assert.Equal(t, "procedure", got["purpose"])

	got = skillReferenceMetadata(AgentReferenceKindSkill, "load_skills",
		toolcore.NBToolResponseReference{Text: "x", Url: "kb-2"})
	_, ok := got["purpose"]
	assert.False(t, ok, "no purpose declared, none recorded")
}

// A retrieved document's identity (owning knowledge base, document id, purpose) has to survive
// into the saved reference, because the handle that loads it expires long before follow-up
// suggestions are generated.

func identityTestKBs() []knowledge.Knowledgebase {
	return []knowledge.Knowledgebase{
		{Id: "kb-conf", Name: "dev-confluence", Status: "active", Enabled: true, KBType: knowledge.KBTypeIntegration, KBSource: strPtr("confluence")},
	}
}

func TestAttributeKBReferences_RecordsTheDocumentIdAndPurpose(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	docs := knowledge.RAGSearchResults{
		{
			Document:        "Step 1 — confirm.",
			Metadata:        map[string]any{"source": "confluence", "url": "https://example.atlassian.net/wiki/pages/1", "title": "SOP-02", "retrieval_id": "doc-1", "kind": "sop"},
			SimilarityScore: 0.9,
		},
		{
			Document:        "Background reading.",
			Metadata:        map[string]any{"source": "confluence", "url": "https://example.atlassian.net/wiki/pages/2", "title": "Overview", "kind": "knowledge"},
			SimilarityScore: 0.8,
		},
	}

	refs, _, _ := attributeKBReferences(ctx, "acct", docs, identityTestKBs())

	require.Len(t, refs, 2)
	assert.Equal(t, "kb-conf", refs[0].Metadata["kb_id"])
	assert.Equal(t, "doc-1", refs[0].Metadata["document_id"])
	assert.Equal(t, string(knowledge.KnowledgePurposeProcedure), refs[0].Metadata["purpose"])
	assert.NotContains(t, refs[1].Metadata, "document_id", "a document with no retrieval id records none")
	assert.Equal(t, string(knowledge.KnowledgePurposeReference), refs[1].Metadata["purpose"])
}

func TestBuildKnowledgeCandidateMenu_CandidateRemembersTheOwningKnowledgeBase(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	docs := knowledge.RAGSearchResults{{
		Document:        "Step 1 — confirm.",
		Metadata:        map[string]any{"source": "confluence", "url": "https://example.atlassian.net/wiki/pages/1", "title": "SOP-02", "retrieval_id": "doc-1", "kind": "sop"},
		SimilarityScore: 0.9,
	}}
	refs, attributed, _ := attributeKBReferences(ctx, "acct", docs, identityTestKBs())
	require.Len(t, refs, 1)

	var candidates []knowledge.KnowledgeCandidate
	menu := buildKnowledgeCandidateMenuCollect(ctx, NBAgentRequest{AccountId: "acct", ConversationId: "conv", MessageId: "msg"}, attributed, refs, &candidates)

	require.NotEmpty(t, menu)
	require.Len(t, candidates, 1)
	assert.Equal(t, "kb-conf", candidates[0].SourceKBID)
	assert.Equal(t, "doc-1", candidates[0].DocumentID)
	assert.Equal(t, knowledge.KnowledgePurposeProcedure, candidates[0].Purpose)
	assert.Empty(t, candidates[0].KBID, "KBID still means a manual knowledge base only")
}

func TestSkillKBReferences_StampsALoadOrderOnLoadedDocumentsOnly(t *testing.T) {
	now := time.UnixMicro(1_790_000_000_000_000)
	refs := []toolcore.NBToolResponseReference{
		{Type: "knowledge_base", Text: "A", Url: "kb-a"},
		{Type: "metric", Text: "not a knowledge reference", Url: "x"},
		{Type: "skill", Text: "no id", Url: ""},
		{Type: "skill", Text: "B", Url: "kb-b"},
	}

	loaded := skillKBReferences("load_skills", refs, now)

	require.Len(t, loaded, 2)
	assert.Equal(t, AgentReferenceKindKBDocument, loaded[0].Metadata["kind"])
	assert.Equal(t, AgentReferenceKindSkill, loaded[1].Metadata["kind"])
	// One call's documents keep their order, and a later call sorts after them.
	assert.Equal(t, now.UnixMicro(), loaded[0].Metadata["load_order"])
	assert.Equal(t, now.UnixMicro()+1, loaded[1].Metadata["load_order"])
	later := skillKBReferences("load_skills", refs[:1], now.Add(time.Millisecond))
	assert.Greater(t, later[0].Metadata["load_order"], loaded[1].Metadata["load_order"])

	for _, ref := range skillKBReferences("search_skills", refs, now) {
		assert.NotContains(t, ref.Metadata, "load_order", "a search hit is offered, not loaded")
	}
	// The key must survive a JSON round trip exactly: a float64 holds 2^53.
	assert.Less(t, now.UnixMicro(), int64(1)<<53)
}
