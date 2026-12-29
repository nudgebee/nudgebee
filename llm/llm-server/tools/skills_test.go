package tools

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strings"
	"testing"

	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchSkills_CandidatesLoadExactChunks(t *testing.T) {
	useLegacySkillLoading(t)
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(),
		AccountId: "search-roundtrip-account", ConversationId: "conversation", MessageId: "message"}
	docs := knowledge.RAGSearchResults{
		{Document: "first chunk <canary>", Metadata: map[string]any{"title": "Article", "url": "https://example.com/article"}},
		{Document: "second chunk", Metadata: map[string]any{"title": "Article", "url": "https://example.com/article"}},
		{Document: "   "},
	}
	results := cacheSearchKnowledgeCandidates(ctx, docs)
	require.Len(t, results, 2)
	var ids []string
	for i, result := range results {
		match := regexp.MustCompile(`id="(knowledge:[a-f0-9]+)"`).FindStringSubmatch(result)
		require.Len(t, match, 2)
		ids = append(ids, match[1])
		resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": match[1]}})
		require.NoError(t, err)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		assert.Contains(t, resp.Data, html.EscapeString(docs[i].Document))
		require.Len(t, resp.References, 1)
		assert.Equal(t, "https://example.com/article", resp.References[0].Url)
	}
	assert.NotEqual(t, ids[0], ids[1], "chunks sharing a URL must not overwrite each other")
	// Handles stay in the conversation history, so a later turn still loads them.
	ctx.MessageId = "different-turn"
	resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": ids[0]}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	ctx.ConversationId = "other-conversation"
	resp, err = (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": ids[0]}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
}

// A page marked SOP must reach the agent as a procedure however its candidate
// was built — including load_skills naming an integration knowledge base, which
// caches candidates without going through search_skills.
func TestCachedCandidatesCarryDocumentMarks(t *testing.T) {
	useLegacySkillLoading(t)
	previous := resolveDocumentCategoriesFn
	resolveDocumentCategoriesFn = func(_ *security.RequestContext, _ string, docs knowledge.RAGSearchResults) knowledge.RAGSearchResults {
		out := make(knowledge.RAGSearchResults, len(docs))
		for i, doc := range docs {
			metadata := map[string]any{}
			for k, v := range doc.Metadata {
				metadata[k] = v
			}
			if metadata["page_id"] == "101" {
				metadata[knowledge.DocumentNoteCategoryKey] = knowledge.KBNoteCategorySOP
			}
			doc.Metadata = metadata
			out[i] = doc
		}
		return out
	}
	t.Cleanup(func() { resolveDocumentCategoriesFn = previous })

	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(),
		AccountId: "marked-candidates-account", ConversationId: "conversation", MessageId: "message"}
	docs := knowledge.RAGSearchResults{
		{Document: "runbook steps", Metadata: map[string]any{"collection": "integration-a_knowledge_base", "page_id": "101", "title": "Runbook", "url": "https://wiki.test/101"}},
		{Document: "background", Metadata: map[string]any{"collection": "integration-a_knowledge_base", "page_id": "102", "title": "Notes", "url": "https://wiki.test/102"}},
	}
	results := cacheSearchKnowledgeCandidates(ctx, docs)
	require.Len(t, results, 2)
	var purposes []knowledge.KnowledgeContentPurpose
	for _, result := range results {
		match := regexp.MustCompile(`id="(knowledge:[a-f0-9]+)"`).FindStringSubmatch(result)
		require.Len(t, match, 2)
		candidate, ok := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, match[1])
		require.True(t, ok)
		purposes = append(purposes, candidate.Purpose)
	}
	assert.Equal(t, []knowledge.KnowledgeContentPurpose{knowledge.KnowledgePurposeProcedure, knowledge.KnowledgePurposeReference}, purposes)
}

func TestLoadSkillsTool_MixedValidAndExpiredCandidatesReportsMissing(t *testing.T) {
	useLegacySkillLoading(t)
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(),
		AccountId: "mixed-candidates-account", ConversationId: "conversation", MessageId: "message"}
	const valid = "knowledge:abcdef0123456789"
	const missing = "knowledge:missing"
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId,
		knowledge.KnowledgeCandidate{ID: valid, Content: "valid body"}))
	resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": valid + ", " + missing}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Contains(t, resp.Data, "The following requested skills were not found: "+missing)
	require.Len(t, resp.References, 1)
}

func TestLoadSkillsTool_SchemaValidationAcceptsLegacyAliases(t *testing.T) {
	tool := LoadSkillsTool{}

	for _, input := range []string{
		`{"skill_names":"EC2_CPUUtilization_alarm"}`,
		`{"skill_names":["EC2_CPUUtilization_alarm"]}`,
		`{"skills":"EC2_CPUUtilization_alarm"}`,
		`{"skill_names":[],"skills":"EC2_CPUUtilization_alarm"}`,
		`{"skill_names":"   ","skills":"EC2_CPUUtilization_alarm"}`,
	} {
		t.Run(input, func(t *testing.T) {
			assert.Nil(t, core.ValidateToolInput(tool, input))
		})
	}
}

func TestLoadSkillsTool_SchemaValidationNormalizerLeavesNonObjectsUnchanged(t *testing.T) {
	tool := LoadSkillsTool{}
	for _, input := range []string{"", "  null  ", " [] ", "plain skill name"} {
		t.Run(input, func(t *testing.T) {
			assert.Equal(t, input, tool.NormalizeInputForSchemaValidation(input))
		})
	}
}

func TestLoadSkillsTool_LoadDiscoveredKnowledgeCandidateWithoutDB(t *testing.T) {
	useLegacySkillLoading(t)
	const (
		accountID      = "account-candidate-test"
		conversationID = "conversation-candidate-test"
		messageID      = "message-candidate-test"
		candidateID    = "knowledge:0123456789abcdef"
	)
	require.NoError(t, knowledge.StoreKnowledgeCandidate(accountID, conversationID, knowledge.KnowledgeCandidate{
		ID:      candidateID,
		Title:   "Checkout log fields",
		Source:  "confluence",
		URL:     "https://example.atlassian.net/wiki/checkout-logs",
		Content: "Use service_name rather than service when querying checkout logs.",
		Purpose: knowledge.KnowledgePurposeProcedure,
	}))

	resp, err := (LoadSkillsTool{}).Call(core.NbToolContext{
		Ctx:            security.NewRequestContextForSuperAdmin(),
		AccountId:      accountID,
		ConversationId: conversationID,
		MessageId:      messageID,
	}, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": candidateID}})

	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Contains(t, resp.Data, "Use service_name rather than service")
	assert.Contains(t, resp.Data, "confluence")
	require.Len(t, resp.References, 1)
	assert.Equal(t, candidateID, resp.References[0].Url)
	// The reference names the page and keeps its purpose, not the knowledge: handle.
	assert.Equal(t, "Checkout log fields", resp.References[0].Text)
	assert.Equal(t, "procedure", resp.References[0].Purpose)
}

func TestLoadSkillsTool_ExpiredKnowledgeCandidateDoesNotRequireDB(t *testing.T) {
	useLegacySkillLoading(t)
	const candidateID = "knowledge:expired0000000"
	resp, err := (LoadSkillsTool{}).Call(core.NbToolContext{
		Ctx:            security.NewRequestContextForSuperAdmin(),
		AccountId:      "account-expired-candidate",
		ConversationId: "conversation-expired-candidate",
		MessageId:      "message-expired-candidate",
	}, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": candidateID}})

	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "has expired")
	assert.Contains(t, resp.Data, "search_skills with the document's title")
	assert.Empty(t, resp.References)
}

func TestLoadSkillsTool_ParseSkillNames(t *testing.T) {
	tool := LoadSkillsTool{}

	testCases := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "Single skill",
			input:    "k8s-docs",
			expected: []string{"k8s-docs"},
		},
		{
			name:     "Multiple skills comma-separated",
			input:    "k8s-docs, postgres-docs, redis-docs",
			expected: []string{"k8s-docs", "postgres-docs", "redis-docs"},
		},
		{
			name:     "Deduplicates case-insensitively",
			input:    "k8s-docs, K8S-Docs, postgres-docs",
			expected: []string{"k8s-docs", "postgres-docs"},
		},
		{
			name:     "Trims whitespace",
			input:    "  k8s-docs  ,  postgres-docs  ",
			expected: []string{"k8s-docs", "postgres-docs"},
		},
		{
			name:     "Skips empty segments",
			input:    "k8s-docs,,postgres-docs",
			expected: []string{"k8s-docs", "postgres-docs"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := tool.parseSkillNames(tc.input)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestSkillData_IntegrationTypeRouting(t *testing.T) {
	stringPtr := func(value string) *string { return &value }
	// Verify that the kb_type/kb_source fields correctly determine
	// which skills need RAG enrichment vs which have inline data.
	testCases := []struct {
		name     string
		skill    skillData
		needsRAG bool
	}{
		{
			name:     "Manual skill with data — no RAG needed",
			skill:    skillData{ID: "1", Data: "some content", KBType: "manual"},
			needsRAG: false,
		},
		{
			name:     "Integration skill with empty data — needs RAG",
			skill:    skillData{ID: "2", Data: "", KBType: "integration", KBSource: stringPtr("confluence")},
			needsRAG: true,
		},
		{
			name:     "Integration skill with whitespace-only data — needs RAG",
			skill:    skillData{ID: "3", Data: "   ", KBType: "integration", KBSource: stringPtr("servicenow")},
			needsRAG: true,
		},
		{
			name:     "Integration skill with data already populated — no RAG needed",
			skill:    skillData{ID: "4", Data: "cached content", KBType: "integration", KBSource: stringPtr("confluence")},
			needsRAG: false,
		},
		{
			name:     "Empty kb_type defaults to manual behavior — no RAG needed",
			skill:    skillData{ID: "5", Data: "content", KBType: ""},
			needsRAG: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			needsRAG := tc.skill.KBType == "integration" && len(strings.TrimSpace(tc.skill.Data)) == 0
			assert.Equal(t, tc.needsRAG, needsRAG)
		})
	}
}

func TestSearchSkillsTool_Metadata(t *testing.T) {
	tool := SearchSkillsTool{}
	assert.Equal(t, "search_skills", tool.Name())
	assert.Equal(t, core.NBToolTypeTool, tool.GetType())
	assert.Contains(t, tool.Description(), "knowledge bases")

	schema := tool.InputSchema()
	_, hasQuery := schema.Properties["query"]
	assert.True(t, hasQuery, "schema must have 'query' property")
	assert.Contains(t, schema.Required, "query")
}

func TestTruncateRunesExact(t *testing.T) {
	tests := []struct {
		name  string
		input string
		limit int
		want  string
	}{
		{name: "ascii", input: "abcdef", limit: 3, want: "abc"},
		{name: "multibyte", input: "你好世界", limit: 3, want: "你好世"},
		{name: "short", input: "你好", limit: 3, want: "你好"},
		{name: "zero", input: "content", limit: 0, want: ""},
		{name: "negative", input: "content", limit: -1, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, truncateRunesExact(tc.input, tc.limit))
		})
	}
}

func TestLoadSkillsTool_ArgumentParsing(t *testing.T) {
	tool := LoadSkillsTool{}

	testCases := []struct {
		name          string
		arguments     map[string]any
		command       string
		expectedSkill string
	}{
		{
			name: "Standard argument",
			arguments: map[string]any{
				"skill_name": "k8s-docs",
			},
			expectedSkill: "k8s-docs",
		},
		{
			name: "Unnamed argument",
			arguments: map[string]any{
				"value": "postgres-docs",
			},
			expectedSkill: "postgres-docs",
		},
		{
			name:          "Command with colon",
			command:       "skill_name: redis-docs",
			expectedSkill: "redis-docs",
		},
		{
			name:          "Command with equals",
			command:       "name=aws-docs",
			expectedSkill: "aws-docs",
		},
		{
			name:          "Command with quotes",
			command:       "load the skill 'datadog-docs' please",
			expectedSkill: "datadog-docs",
		},
		{
			name:          "Multiple skills in command with colon",
			command:       "Load skill guides: redis_internal_troubleshooting, rabbitmq_internal_guide, postgres_performance_tuning",
			expectedSkill: "redis_internal_troubleshooting, rabbitmq_internal_guide, postgres_performance_tuning",
		},
		{
			name: "skill_names as slice",
			arguments: map[string]any{
				"skill_names": []any{"postgres_performance_tuning"},
			},
			expectedSkill: "postgres_performance_tuning",
		},
		{
			name: "skill_names as string slice",
			arguments: map[string]any{
				"skill_names": []string{"postgres_performance_tuning", "redis-docs"},
			},
			expectedSkill: "postgres_performance_tuning,redis-docs",
		},
		{
			name: "skills as slice",
			arguments: map[string]any{
				"skills": []any{"postgres_performance_tuning"},
			},
			expectedSkill: "postgres_performance_tuning",
		},
		{
			name:          "Plain skill name as command",
			command:       "postgres_performance_tuning",
			expectedSkill: "postgres_performance_tuning",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// We test the parsing logic in isolation
			parsedSkill := tool.ParseSkillName(core.NBToolCallRequest{
				Arguments: tc.arguments,
				Command:   tc.command,
			})

			assert.Equal(t, tc.expectedSkill, parsedSkill)
		})
	}
}

// ---------------------------------------------------------------------------
// Integration tests — require TEST_ACCOUNT and TEST_USER env vars.
// These hit real DB and (if configured) RAG server.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Integration tests — RAG-based skill loading and search
// ---------------------------------------------------------------------------

// A search response states each purpose's guidance once, however many hits it
// has. The paragraph used to ride along with every hit.
func TestSearchResponsePrintsGuidanceOncePerPurpose(t *testing.T) {
	useLegacySkillLoading(t)
	previous := resolveDocumentCategoriesFn
	resolveDocumentCategoriesFn = func(_ *security.RequestContext, _ string, docs knowledge.RAGSearchResults) knowledge.RAGSearchResults {
		out := make(knowledge.RAGSearchResults, len(docs))
		for i, doc := range docs {
			metadata := map[string]any{}
			for k, v := range doc.Metadata {
				metadata[k] = v
			}
			if metadata["page_id"] == "101" {
				metadata[knowledge.DocumentNoteCategoryKey] = knowledge.KBNoteCategorySOP
			}
			doc.Metadata = metadata
			out[i] = doc
		}
		return out
	}
	t.Cleanup(func() { resolveDocumentCategoriesFn = previous })

	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(),
		AccountId: "guidance-once-account", ConversationId: "conversation", MessageId: "message"}
	var docs knowledge.RAGSearchResults
	for _, page := range []string{"101", "102", "103", "104", "105"} {
		docs = append(docs, knowledge.RAGSearchResult{Document: "steps " + page, Metadata: map[string]any{
			"collection": "integration-a_knowledge_base", "page_id": page, "title": "Page " + page, "url": "https://wiki.test/" + page}})
	}
	results := cacheSearchKnowledgeCandidates(ctx, docs)
	require.Len(t, results, 5)

	procedure := html.EscapeString(knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurposeProcedure))
	reference := html.EscapeString(knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurposeReference))
	for _, result := range results {
		assert.NotContains(t, result, procedure, "a hit no longer carries the guidance itself")
		assert.NotContains(t, result, reference, "a hit no longer carries the guidance itself")
		assert.Contains(t, result, `purpose="`)
	}

	response := withSearchGuidance(results, "\n\n---\n\n")
	assert.Equal(t, 1, strings.Count(response, procedure), "one procedure paragraph")
	assert.Equal(t, 1, strings.Count(response, reference), "one reference paragraph for four reference hits")
	assert.Less(t, strings.Index(response, procedure), strings.Index(response, reference), "procedure guidance first")
	procedureHits := 0
	for _, result := range results {
		if strings.Contains(result, `purpose="procedure"`) {
			procedureHits++
		}
	}
	assert.Equal(t, 1, procedureHits, "only the marked page is a procedure")
}

func TestSearchResponseOmitsGuidanceNoHitDeclares(t *testing.T) {
	assert.Equal(t, "", withSearchGuidance(nil, "\n"))
	onlyReference := []string{`<result system="internal" source="manual" name="a" purpose="reference">x</result>`}
	response := withSearchGuidance(onlyReference, "\n")
	assert.NotContains(t, response, `<guidance purpose="procedure">`)
	assert.Contains(t, response, `<guidance purpose="reference">`)
}

// Snippet text comes from the knowledge base, so it can say anything; quotes
// are escaped, so it cannot declare a purpose the hit does not have.
func TestSearchResponseGuidanceIgnoresPurposeTextInsideAHit(t *testing.T) {
	hit := fmt.Sprintf(`<result system="internal" source="manual" name="a" purpose="reference">%s</result>`,
		html.EscapeString(`purpose="procedure"`))
	response := withSearchGuidance([]string{hit}, "\n")
	assert.NotContains(t, response, `<guidance purpose="procedure">`)
}

func TestRagSkillUsable(t *testing.T) {
	docs := knowledge.RAGSearchResults{{Document: "  "}, {Document: "a"}, {Document: "b"}}
	assert.Equal(t, 2, ragSkillUsable(docs), "empty documents are not counted")
}

func TestSearchSkillsOverflowNote(t *testing.T) {
	assert.Empty(t, searchSkillsOverflowNote(ragSkillTopK-1, false))
	assert.Equal(t,
		fmt.Sprintf("Note: 2 more knowledge-base matches were not shown (top %d kept). Refine the query to find the others.", ragSkillTopK),
		searchSkillsOverflowNote(ragSkillTopK+2, false))
	assert.Contains(t, searchSkillsOverflowNote(ragSkillTopK, false),
		fmt.Sprintf("showing the top %d knowledge-base matches; more may exist", ragSkillTopK), "a full page means more may exist")
	manual := searchSkillsOverflowNote(0, true)
	assert.Contains(t, manual, fmt.Sprintf("more manual knowledge bases matched than the %d listed", manualKBSearchLimit))
	assert.NotContains(t, manual, "knowledge-base matches")
}

func retrievedProcedureCandidate(id string) knowledge.KnowledgeCandidate {
	return knowledge.KnowledgeCandidate{
		ID:          id,
		Title:       "SOP-02",
		Content:     "## Step 1",
		Purpose:     knowledge.KnowledgePurposeProcedure,
		ReferenceID: "kb-conf:abc",
		SourceKBID:  "kb-conf",
		DocumentID:  "doc-1",
	}
}

func TestLoadSkillsTool_ReferenceCarriesTheIdentityOfARetrievedDocument(t *testing.T) {
	useLegacySkillLoading(t)
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "identity-account", ConversationId: "conversation", MessageId: "message"}
	const handle = "knowledge:0123456789abcdef"
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, retrievedProcedureCandidate(handle)))

	resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": handle}})

	require.NoError(t, err)
	require.Len(t, resp.References, 1)
	ref := resp.References[0]
	assert.Equal(t, "knowledge_base", ref.Type)
	assert.Equal(t, "kb-conf:abc", ref.Url)
	assert.Equal(t, "kb-conf", ref.KBID)
	assert.Equal(t, "doc-1", ref.DocumentID)
	assert.Equal(t, "procedure", ref.Purpose)
}

func TestKnowledgeDocumentReference_CarriesTheIdentityOfARetrievedDocument(t *testing.T) {
	ref := knowledgeDocumentReference(retrievedProcedureCandidate("knowledge:1"), "read text")

	assert.Equal(t, "knowledge_base", ref.Type)
	assert.Equal(t, "SOP-02", ref.Text)
	assert.Equal(t, "kb-conf:abc", ref.Url)
	assert.Equal(t, "read text", ref.Snippet)
	assert.Equal(t, "kb-conf", ref.KBID)
	assert.Equal(t, "doc-1", ref.DocumentID)
	assert.Equal(t, "procedure", ref.Purpose)
	assert.Equal(t, knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurposeProcedure), ref.Description)
}

func TestKnowledgeDocumentReference_ManualKnowledgeBaseIsItsOwnDocument(t *testing.T) {
	c := knowledge.KnowledgeCandidate{ID: "knowledge:2", Title: "postgres_performance_tuning", Purpose: knowledge.KnowledgePurposeProcedure, KBID: "kb-manual"}

	ref := knowledgeDocumentReference(c, "")

	assert.Equal(t, "kb-manual", ref.KBID)
	assert.Equal(t, "kb-manual", ref.DocumentID)
}

func TestCacheSearchKnowledgeCandidates_RecordsTheOwningKnowledgeBase(t *testing.T) {
	old := resolveSourceKBIDFn
	resolveSourceKBIDFn = func(_ context.Context, accountID, collection string) string {
		if accountID == "identity-account" && collection == "int-1_knowledge_base" {
			return "kb-conf"
		}
		return ""
	}
	t.Cleanup(func() { resolveSourceKBIDFn = old })
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "identity-account", ConversationId: "conversation", MessageId: "message"}
	doc := knowledge.RAGSearchResult{Document: "## Step 1", Metadata: map[string]any{
		"title": "SOP-02", "collection": "int-1_knowledge_base", "retrieval_id": "doc-1", "url": "https://example.test/sop-02",
	}}

	menu := cacheSearchKnowledgeCandidates(ctx, knowledge.RAGSearchResults{doc})

	require.Len(t, menu, 1)
	id := regexp.MustCompile(`id="(knowledge:[0-9a-f]+)"`).FindStringSubmatch(menu[0])
	require.Len(t, id, 2)
	c, found := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, id[1])
	require.True(t, found)
	assert.Equal(t, "kb-conf", c.SourceKBID)
	assert.Equal(t, "doc-1", c.DocumentID)
}

// The owning knowledge base is what lets the "Runbook followed" footer name a runbook found by
// search_skills. The lookup reads no flag, so it is resolved once per collection.
func TestCacheSearchKnowledgeCandidates_ResolvesTheOwnerOncePerCollection(t *testing.T) {
	old := resolveSourceKBIDFn
	calls := 0
	resolveSourceKBIDFn = func(context.Context, string, string) string { calls++; return "kb-conf" }
	t.Cleanup(func() { resolveSourceKBIDFn = old })
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "identity-account", ConversationId: "conversation", MessageId: "message-off"}
	hit := func(id, title string) knowledge.RAGSearchResult {
		return knowledge.RAGSearchResult{Document: "## Step 1 " + id, Metadata: map[string]any{
			"title": title, "collection": "int-1_knowledge_base", "retrieval_id": id, "url": "https://example.test/" + id,
		}}
	}

	menu := cacheSearchKnowledgeCandidates(ctx, knowledge.RAGSearchResults{hit("doc-1", "SOP-02"), hit("doc-2", "SOP-03")})

	require.Len(t, menu, 2)
	assert.Equal(t, 1, calls, "one lookup for two hits in one collection")
	id := regexp.MustCompile(`id="(knowledge:[0-9a-f]+)"`).FindStringSubmatch(menu[0])
	require.Len(t, id, 2)
	c, found := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, id[1])
	require.True(t, found)
	assert.Equal(t, "kb-conf", c.SourceKBID)
}

// The workspace read path records the same identity as the legacy one, plus the handle and link
// the remediation step cites.
func TestKnowledgeDocumentReference_KeepsTheHandleAndLinkForTheWorkspacePath(t *testing.T) {
	c := retrievedProcedureCandidate("knowledge:large")
	c.URL = "https://example.test/sop-02"

	ref := knowledgeDocumentReference(c, "page")

	assert.Equal(t, "knowledge:large", ref.Handle)
	assert.Equal(t, "https://example.test/sop-02", ref.SourceUrl)
	assert.Equal(t, "procedure", ref.Purpose)
}
