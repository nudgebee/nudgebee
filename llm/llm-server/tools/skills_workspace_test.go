package tools

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"nudgebee/llm/knowledge"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
)

func TestKnowledgeSelectiveLargeDocument(t *testing.T) {
	body := strings.Repeat("ordinary line\n", 200000) + "FINAL-CANARY Ω quasar escalation\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	text, err := readKnowledgeLines(strings.NewReader(body), version, "FINAL-CANARY", 1)
	require.NoError(t, err)
	require.Contains(t, text, "200001: FINAL-CANARY")
	require.Less(t, len(text), config.Config.LlmServerKnowledgeReadBytes)
	text, err = readKnowledgeLines(strings.NewReader(body), version, "", 200001)
	require.NoError(t, err)
	require.Contains(t, text, "FINAL-CANARY")
	_, err = readKnowledgeLines(strings.NewReader(body+"tampered"), version, "FINAL-CANARY", 1)
	require.ErrorContains(t, err, "changed")
}

func TestKnowledgeLongAndBoundaryLines(t *testing.T) {
	for _, body := range []string{strings.Repeat("x", 2*1024*1024) + "QUASAR", strings.Repeat("x", 32765) + "QUASAR\n", strings.Repeat("İ", 16380) + "QUASAR"} {
		version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		text, err := readKnowledgeLines(strings.NewReader(body), version, "QUASAR", 1)
		require.NoError(t, err)
		require.Contains(t, text, "QUASAR")
		require.Less(t, len(text), config.Config.LlmServerKnowledgeReadBytes)
	}
}

type countingKnowledgeReader struct {
	io.Reader
	bytes int
}

func (r *countingKnowledgeReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += n
	return n, err
}

func TestKnowledgeLongLineContinuationAndIntegrityScan(t *testing.T) {
	body := "Scope: " + strings.Repeat("x", config.Config.LlmServerKnowledgeReadBytes+4*1024) + " FINAL-RESTRICTION\nNext step\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	firstReader := &countingKnowledgeReader{Reader: strings.NewReader(body)}
	first, err := readKnowledgeLines(firstReader, version, "", 1)
	require.NoError(t, err)
	require.Equal(t, len(body), firstReader.bytes, "the integrity check scans to EOF even for a bounded response")
	require.NotContains(t, first, "FINAL-RESTRICTION")
	require.Contains(t, first, "start_byte=")
	var cursor int64
	_, err = fmt.Sscanf(first[strings.Index(first, "start_byte="):], "start_byte=%d", &cursor)
	require.NoError(t, err)
	secondReader := &countingKnowledgeReader{Reader: strings.NewReader(body)}
	second, err := readKnowledgeLinesFromByte(secondReader, version, "", 1, cursor, knowledge.KnowledgePurposeReference)
	require.NoError(t, err)
	require.Equal(t, len(body), secondReader.bytes)
	require.Contains(t, second, "FINAL-RESTRICTION")
	require.Contains(t, second, "Next step")
	_, err = readKnowledgeLinesFromByte(strings.NewReader(body+"changed"), version, "", 1, cursor, knowledge.KnowledgePurposeReference)
	require.ErrorContains(t, err, "changed")
}

func BenchmarkKnowledgeLateRead(b *testing.B) {
	body := strings.Repeat("ordinary line\n", 200000) + "FINAL-CANARY\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	for _, tc := range []struct {
		name    string
		keyword string
		line    int
	}{
		{"late-line", "", 200001},
		{"late-keyword", "FINAL-CANARY", 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(body)), "input-bytes/op")
			for i := 0; i < b.N; i++ {
				if _, err := readKnowledgeLines(strings.NewReader(body), version, tc.keyword, tc.line); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestKnowledgeWorkspaceToolRoundTrip(t *testing.T) {
	old := config.Config
	t.Cleanup(func() { config.Config = old })
	config.Config.LlmServerKnowledgeWorkspaceEnabled = true
	body := strings.Repeat("reference text\n", 200000) + "FINAL-CANARY\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	downloads, uploads, validations := 0, 0, 0
	allowed := true
	var saved string
	rag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "account", req["account_id"])
		require.Equal(t, "docs", req["collection_name"])
		require.Equal(t, "point", req["document_id"])
		if !allowed {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("X-Content-SHA256", version)
		if req["validate_only"] == true {
			validations++
			w.WriteHeader(204)
			return
		}
		downloads++
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	defer rag.Close()
	config.Config.RAGServerUrl = rag.URL + "/"
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			require.Equal(t, "/api/v1/files/save", r.URL.Path)
			uploads++
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, "conv", body["conversation_id"])
			require.Regexp(t, `^knowledge/[a-f0-9]{64}\.txt$`, body["path"])
			saved = body["content"]
			_, _ = io.WriteString(w, `{}`)
			return
		}
		require.Equal(t, "conv", r.URL.Query().Get("conversation_id"))
		_, _ = io.WriteString(w, saved)
	}))
	defer ws.Close()
	config.Config.LlmServerWorkspaceLocalUrl = ws.URL
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv", MessageId: t.Name()}
	c := knowledge.KnowledgeCandidate{ID: "knowledge:large", Title: "Article", ReferenceID: "https://source/article", Collection: "docs", DocumentID: "point", Version: version, Bytes: int64(len(body))}
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c))
	call := func() core.NBToolResponse {
		resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID, "keyword": "FINAL-CANARY"}})
		require.NoError(t, err)
		return resp
	}
	first := call()
	require.Equal(t, core.NBToolResponseStatusSuccess, first.Status)
	require.Contains(t, fmt.Sprint(first.Data), "FINAL-CANARY")
	require.Len(t, first.References, 2)
	// The reference carries the page from its start, not the keyword's numbered read window.
	require.Equal(t, body[:min(len(body), knowledge.MaxKnowledgeReferenceBytes)], first.References[0].Snippet)
	cached, ok := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, c.ID)
	require.True(t, ok)
	require.Empty(t, cached.Content)
	require.NotEmpty(t, cached.Path)
	require.Equal(t, core.NBToolResponseStatusSuccess, call().Status)
	require.Equal(t, 1, downloads)
	require.Equal(t, 1, uploads)
	require.Equal(t, 1, validations)
	continued, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID, "start_byte": float64(len(body) - len("FINAL-CANARY\n"))}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, continued.Status)
	require.Contains(t, continued.Data, "FINAL-CANARY")
	for _, args := range []map[string]any{
		{"skill_name": c.ID, "start_byte": 1, "keyword": "FINAL-CANARY"},
		{"skill_name": c.ID, "start_byte": 1, "start_line": 1},
		{"skill_name": c.ID, "start_byte": 0, "keyword": ""},
		{"skill_name": c.ID, "start_byte": 0, "start_line": 1},
	} {
		invalid, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: args})
		require.NoError(t, err)
		require.Equal(t, core.NBToolResponseStatusError, invalid.Status, args)
		require.Contains(t, invalid.Data, "cannot be combined", args)
	}
	inline, ref, err := PrepareKnowledgeForAnalysis(ctx, c)
	require.NoError(t, err)
	require.Empty(t, inline)
	require.NotNil(t, ref)
	require.Equal(t, "conv", ref.ConversationID)
	require.Equal(t, cached.Path, ref.Path)
	require.Equal(t, version, ref.SHA256)
	require.Equal(t, int64(len(body)), ref.Bytes)
	allowed = false
	require.Equal(t, core.NBToolResponseStatusError, call().Status)
	allowed = true
	saved += "changed"
	require.Equal(t, core.NBToolResponseStatusError, call().Status)
	ctx.AccountId = "other"
	require.Equal(t, core.NBToolResponseStatusError, call().Status)
}

func TestKnowledgeIdenticalExcerptsRetainDistinctHandles(t *testing.T) {
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "c", MessageId: "m"}
	docs := knowledge.RAGSearchResults{}
	for _, id := range []string{"one", "two"} {
		docs = append(docs, knowledge.RAGSearchResult{Document: "same excerpt", Metadata: map[string]any{"collection": "docs", "url": "same", "retrieval_id": id, "content_sha256": strings.Repeat("a", 64), "kb_id": "external-owner"}})
	}
	menu := strings.Join(cacheSearchKnowledgeCandidates(ctx, docs), "\n")
	ids := regexp.MustCompile(`id="(knowledge:[^"]+)"`).FindAllStringSubmatch(menu, -1)
	require.Len(t, ids, 2)
	require.NotEqual(t, ids[0][1], ids[1][1])
	for _, id := range ids {
		candidate, ok := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, id[1])
		require.True(t, ok)
		require.Empty(t, candidate.KBID)
	}
}

func TestKnowledgeSmallManualHandleRejectsChangedVersion(t *testing.T) {
	old := config.Config.LlmServerKnowledgeWorkspaceEnabled
	config.Config.LlmServerKnowledgeWorkspaceEnabled = true
	t.Cleanup(func() { config.Config.LlmServerKnowledgeWorkspaceEnabled = old })
	db, mock := skillFetchingDB(t)
	defer func() { _ = db.Close() }()
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg"}
	c := knowledge.KnowledgeCandidate{ID: "knowledge:manual", KBID: "manual", Version: "old", FileSHA256: strings.Repeat("a", 64), Content: "old body"}
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c))
	mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "manual", c.ID).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "kb_type", "integration_id", "md5", "bytes", "note_category", "data_format"}).AddRow("manual", "Manual", "manual", nil, "new", 8, "sop", ""))
	resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusError, resp.Status)
	require.Contains(t, resp.Data, "changed")
	require.NoError(t, mock.ExpectationsWereMet())
}

// A handle from search_skills stays in the history, so the next user message
// must still resolve it instead of failing with "candidate expired".
func TestKnowledgeHandleResolvesInLaterMessage(t *testing.T) {
	db, mock := skillFetchingDB(t)
	defer func() { _ = db.Close() }()
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "first"}
	c := knowledge.KnowledgeCandidate{ID: "knowledge:manual", KBID: "manual", Version: "old", FileSHA256: strings.Repeat("a", 64), Content: "old body"}
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c))
	ctx.MessageId = "second"
	mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "manual", c.ID).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "kb_type", "integration_id", "md5", "bytes", "note_category", "data_format"}).AddRow("manual", "Manual", "manual", nil, "new", 8, "sop", ""))
	resp, err := (LoadSkillsTool{}).callWorkspaceKnowledge(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID}}, c.ID)
	require.NoError(t, err)
	require.NotContains(t, resp.Data, "expired")
	require.Contains(t, resp.Data, "changed", "the cached handle was found and its KB row rechecked")
	require.NoError(t, mock.ExpectationsWereMet())
}

// An expired handle must tell the model how to get a fresh one: search by
// the title shown next to the handle in the earlier result.
func TestKnowledgeExpiredHandleExplainsRecovery(t *testing.T) {
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg"}
	resp, err := (LoadSkillsTool{}).callWorkspaceKnowledge(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": "knowledge:0123456789abcdef"}}, "knowledge:0123456789abcdef")
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusError, resp.Status)
	require.Contains(t, resp.Data, "knowledge:0123456789abcdef has expired")
	require.Contains(t, resp.Data, "search_skills with the document's title")
}

// Models pass alert or document titles as skill_name; the error must point
// them at a search_skills handle rather than surface "sql: no rows".
func TestKnowledgeUnknownNameExplainsHandles(t *testing.T) {
	db, mock := skillFetchingDB(t)
	defer func() { _ = db.Close() }()
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg"}
	mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "", "Kube Pod Not Ready").WillReturnError(sql.ErrNoRows)
	resp, err := (LoadSkillsTool{}).callWorkspaceKnowledge(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": "Kube Pod Not Ready"}}, "Kube Pod Not Ready")
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusError, resp.Status)
	require.Contains(t, resp.Data, `"Kube Pod Not Ready"`)
	require.Contains(t, resp.Data, "search_skills")
	require.NotContains(t, resp.Data, "no rows")
	require.NoError(t, mock.ExpectationsWereMet())
}

// Optional local cross-service check using the real RAG controller and workspace
// file handler. Only the indexed source store is a fixture; no LLM is required.
func TestKnowledgeLocalServices(t *testing.T) {
	ragURL, workspaceURL := os.Getenv("KNOWLEDGE_E2E_RAG_URL"), os.Getenv("KNOWLEDGE_E2E_WORKSPACE_URL")
	if ragURL == "" || workspaceURL == "" {
		t.Skip("local knowledge services not configured")
	}
	old := config.Config
	t.Cleanup(func() { config.Config = old })
	config.Config.LlmServerKnowledgeWorkspaceEnabled = true
	config.Config.RAGServerUrl = ragURL
	config.Config.LlmServerWorkspaceLocalUrl = workspaceURL
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "knowledge-local-e2e", MessageId: t.Name()}
	docs := knowledge.QueryRAG("user", ctx.AccountId, "QUASAR escalation", ragKBModule, 1, ctx.ConversationId, ctx.MessageId, "", false)
	require.Len(t, docs, 1)
	require.LessOrEqual(t, len(docs[0].Document), knowledge.KnowledgeExcerptBytes)
	menu := strings.Join(cacheSearchKnowledgeCandidates(ctx, docs), "\n")
	id := regexp.MustCompile(`knowledge:[a-f0-9]+`).FindString(menu)
	require.NotEmpty(t, id)
	resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": id, "keyword": "QUASAR"}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, fmt.Sprint(resp.Data))
	require.Contains(t, resp.Data, "PAY-ESC-2")
	require.Less(t, len(fmt.Sprint(resp.Data)), config.Config.LlmServerKnowledgeReadBytes)
	require.Len(t, resp.References, 2)
	cached, ok := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, id)
	require.True(t, ok)
	require.Empty(t, cached.Content)
	again, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": id, "start_line": 150001}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, again.Status)
	require.Contains(t, again.Data, "PAY-ESC-2")
	t.Logf("indexed bytes=%d discovery bytes=%d response bytes=%d cached body bytes=%d file=%s", cached.Bytes, len(docs[0].Document), len(fmt.Sprint(resp.Data)), len(cached.Content), cached.Path)
}

type failedKnowledgeWorkspace struct{ workspace.WorkspaceManager }

func (failedKnowledgeWorkspace) CallAPIOrLazyCreate(*security.RequestContext, string, string, string, map[string]string, any) ([]byte, error) {
	return nil, fmt.Errorf("workspace upload unavailable")
}
func TestKnowledgeFailedUploadDoesNotPublishHandle(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	body := strings.Repeat("x", knowledge.KnowledgeExcerptBytes+1)
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-SHA256", version)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	config.Config.RAGServerUrl = server.URL + "/"
	c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: version, Bytes: int64(len(body))}
	err := materializeKnowledge(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv"}, failedKnowledgeWorkspace{}, &c)
	require.ErrorContains(t, err, "upload unavailable")
	require.Empty(t, c.Path)
	files, err := os.ReadDir(temp)
	require.NoError(t, err)
	require.Empty(t, files)
}

// A manual source uses character offsets in SQL, while transfer limits and
// hashes use UTF-8 bytes. Revoke the row between chunks to verify fail-closed.
func TestKnowledgeManualChunkMaterialization(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprint(revoke), func(t *testing.T) {
			db, mock := skillFetchingDB(t)
			defer func() { _ = db.Close() }()
			body := strings.Repeat("reference Ω\n", 30000) + "FINAL-MANUAL-CANARY"
			c := knowledge.KnowledgeCandidate{KBID: "manual", Collection: "kb_manual", Version: "db-version", Bytes: int64(len(body))}
			ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv"}
			runes := []rune(body)
			const chunk = 256 * 1024
			for offset := 0; offset <= len(runes); offset += chunk {
				expectation := mock.ExpectQuery(`SELECT substring.*status='active' AND enabled.*md5`).WithArgs(ctx.AccountId, c.KBID, offset+1, chunk, c.Version)
				if revoke && offset > 0 {
					expectation.WillReturnError(sql.ErrNoRows)
					break
				}
				expectation.WillReturnRows(sqlmock.NewRows([]string{"data"}).AddRow(string(runes[offset:min(offset+chunk, len(runes))])))
				if offset+chunk >= len(runes) {
					mock.ExpectQuery(`SELECT substring`).WithArgs(ctx.AccountId, c.KBID, offset+chunk+1, chunk, c.Version).WillReturnRows(sqlmock.NewRows([]string{"data"}).AddRow(""))
					break
				}
			}
			wm := &knowledgeUploadCapture{}
			err := materializeKnowledge(ctx, wm, &c)
			if revoke {
				require.ErrorContains(t, err, "unavailable")
				require.Empty(t, c.Path)
				require.Zero(t, wm.bytes)
			} else {
				require.NoError(t, err)
				require.Equal(t, int64(len(body)), wm.bytes)
				require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), c.FileSHA256)
				require.Empty(t, c.Content)
				require.NotEmpty(t, c.Path)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

type knowledgeUploadCapture struct {
	workspace.WorkspaceManager
	bytes int64
	path  string
}

func (w *knowledgeUploadCapture) CallAPIOrLazyCreate(_ *security.RequestContext, _ string, _ string, _ string, _ map[string]string, body any) ([]byte, error) {
	w.bytes = int64(len(body.(map[string]string)["content"]))
	w.path = body.(map[string]string)["path"]
	return nil, nil
}

// A large skill is saved as SKILL.md in its own folder, where copying the
// skill for its scripts writes the same file; other knowledge, and a skill
// whose name can't be a folder name, keep the hashed knowledge/ path.
func TestKnowledgeLargeSkillGoesToItsFolder(t *testing.T) {
	body := strings.Repeat("step\n", 2000)
	for title, want := range map[string]string{
		"PromQL Helper": "skills/promql-helper/SKILL.md",
		"..":            "knowledge/",
		"":              "knowledge/",
	} {
		t.Run(title, func(t *testing.T) {
			db, mock := skillFetchingDB(t)
			defer func() { _ = db.Close() }()
			c := knowledge.KnowledgeCandidate{KBID: "manual", Title: title, Collection: "kb_manual", Version: "v", Bytes: int64(len(body))}
			ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv"}
			mock.ExpectQuery(`SELECT substring`).WithArgs(ctx.AccountId, c.KBID, 1, 256*1024, c.Version).WillReturnRows(sqlmock.NewRows([]string{"data"}).AddRow(body))
			mock.ExpectQuery(`SELECT substring`).WithArgs(ctx.AccountId, c.KBID, 256*1024+1, 256*1024, c.Version).WillReturnRows(sqlmock.NewRows([]string{"data"}).AddRow(""))
			wm := &knowledgeUploadCapture{}
			require.NoError(t, materializeKnowledge(ctx, wm, &c))
			require.True(t, strings.HasPrefix(wm.path, want), wm.path)
			require.Equal(t, wm.path, c.Path)
		})
	}
}

func TestKnowledgeWorkspaceRefreshesManualPurpose(t *testing.T) {
	old := config.Config
	t.Cleanup(func() { config.Config = old })
	config.Config.LlmServerKnowledgeWorkspaceEnabled = true
	body := "Check prerequisites before proceeding.\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		_, _ = io.WriteString(w, body)
	}))
	defer ws.Close()
	config.Config.LlmServerWorkspaceLocalUrl = ws.URL
	db, mock := skillFetchingDB(t)
	defer func() { _ = db.Close() }()
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg"}
	c := knowledge.KnowledgeCandidate{ID: "knowledge:purpose", KBID: "manual", Version: "same-body", Path: "knowledge/existing.txt", FileSHA256: digest, Purpose: knowledge.KnowledgePurposeReference}
	require.NoError(t, knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c))
	for _, category := range []string{"sop", "fact"} {
		mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "manual", c.ID).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "kb_type", "integration_id", "md5", "bytes", "note_category", "data_format"}).AddRow("manual", "Manual", "manual", nil, "same-body", len(body), category, ""))
		resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID}})
		require.NoError(t, err)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		guidance := knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurpose("manual", category))
		require.Contains(t, resp.Data, guidance)
		require.Len(t, resp.References, 2)
		require.Contains(t, resp.References[1].Description, guidance)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestKnowledgeProcedureReadsPastHundredLinesWithinByteBudget(t *testing.T) {
	body := strings.Repeat("step\n", 110) + "Scope: SQL only; no metrics delegation.\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	text, err := readKnowledgeLinesForPurpose(strings.NewReader(body), version, "", 1, knowledge.KnowledgePurposeProcedure)
	require.NoError(t, err)
	require.Contains(t, text, "Scope: SQL only")
	require.NotContains(t, text, "Read output limited")
	reference, err := readKnowledgeLines(strings.NewReader(body), version, "", 1)
	require.NoError(t, err)
	require.NotContains(t, reference, "Scope: SQL only")
	large := strings.Repeat("a longer procedure step\n", 2000)
	text, err = readKnowledgeLinesForPurpose(strings.NewReader(large), fmt.Sprintf("%x", sha256.Sum256([]byte(large))), "", 1, knowledge.KnowledgePurposeProcedure)
	require.NoError(t, err)
	require.LessOrEqual(t, len(text), config.Config.LlmServerKnowledgeReadBytes)
	require.Contains(t, text, "Read output limited")
}

func TestKnowledgePDFNamedLoadPreservesPurpose(t *testing.T) {
	for _, category := range []string{"sop", "fact"} {
		t.Run(category, func(t *testing.T) {
			old := config.Config
			t.Cleanup(func() { config.Config = old })
			config.Config.LlmServerKnowledgeWorkspaceEnabled = true
			db, mock := skillFetchingDB(t)
			defer func() { _ = db.Close() }()
			ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg", Query: "PDF guide"}
			mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "", "PDF guide").WillReturnRows(sqlmock.NewRows([]string{"id", "name", "kb_type", "integration_id", "md5", "bytes", "note_category", "data_format"}).AddRow("pdf-test", "PDF guide", "manual", nil, "version", 100, category, "pdf"))
			mock.ExpectQuery(`SELECT id, name, .*LEFT.* FROM llm_knowledgebases`).WithArgs(ctx.AccountId, sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "data", "data_format", "note_category"}).AddRow("pdf-test", "PDF guide", "", "pdf", category))
			rag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				// Indexed one document per page (before #43237): several documents, so a menu.
				_, _ = io.WriteString(w, `[{"document":"Last page scope","metadata":{"collection":"kb_pdf-test","retrieval_id":"page-6","content_sha256":"abc","content_bytes":15},"similarity_score":0.9},{"document":"First page","metadata":{"collection":"kb_pdf-test","retrieval_id":"page-1","content_sha256":"def","content_bytes":10},"similarity_score":0.8}]`)
			}))
			defer rag.Close()
			config.Config.RAGServerUrl = rag.URL + "/"
			resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": "PDF guide"}})
			require.NoError(t, err)
			require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, fmt.Sprint(resp.Data))
			require.Contains(t, fmt.Sprint(resp.Data), "Select an exact indexed document")
			require.Contains(t, fmt.Sprint(resp.Data), knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurpose("manual", category)))
			id := regexp.MustCompile(`knowledge:[a-f0-9]+`).FindString(fmt.Sprint(resp.Data))
			candidate, ok := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, id)
			require.True(t, ok)
			require.Equal(t, knowledge.KnowledgePurpose("manual", category), candidate.Purpose)
			require.Empty(t, candidate.KBID)
			require.Equal(t, "page-6", candidate.DocumentID)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A PDF is indexed as one document (#43237), so naming it, with or without a
// trailing slash, reads that document whole like its handle does, not a menu
// with one excerpt (#44592). A large PDF still reads within the read window.
func TestKnowledgePDFNamedLoadReadsTheWholeDocument(t *testing.T) {
	chunk := "Page 2: flush the warm-up key, then restart the zebra-sync sidecar."
	small := "Page 1: Zebra runbook.\n\n" + chunk + "\n\nPage 3: escalation code CHARLIE-THREE-7731.\n"
	large := "Page 1: Zebra runbook.\n\n" + chunk + "\n\n" + strings.Repeat("filler line\n", 2000) + "Page 3: escalation code CHARLIE-THREE-7731.\n"
	for _, tc := range []struct {
		name, skill, pdf string
		whole            bool
	}{
		{"exact name", "qa_zebra_runbook", small, true},
		{"trailing slash", "qa_zebra_runbook/", small, true},
		{"larger than the read window", "qa_zebra_runbook", large, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, oldGet := config.Config, getSkillFolderFn
			t.Cleanup(func() { config.Config, getSkillFolderFn = old, oldGet })
			config.Config.LlmServerKnowledgeWorkspaceEnabled = true
			getSkillFolderFn = func(*security.RequestContext, string, string) (*knowledge.SkillFolder, error) { return nil, nil }
			db, mock := skillFetchingDB(t)
			defer func() { _ = db.Close() }()
			ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: t.Name(), ConversationId: "conv", MessageId: "msg", Query: "what is the escalation code?"}
			mock.ExpectQuery(`SELECT id, name, COALESCE`).WithArgs(ctx.AccountId, "", "qa_zebra_runbook").WillReturnRows(sqlmock.NewRows([]string{"id", "name", "kb_type", "integration_id", "md5", "bytes", "note_category", "data_format"}).AddRow("pdf-test", "qa_zebra_runbook", "manual", nil, "version", 100, "sop", "pdf"))
			mock.ExpectQuery(`SELECT id, name, .*LEFT.* FROM llm_knowledgebases`).WithArgs(ctx.AccountId, sqlmock.AnyArg()).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "data", "data_format", "note_category"}).AddRow("pdf-test", "qa_zebra_runbook", "", "pdf", "sop"))
			var requests []map[string]any
			document := ragDocumentServer(t, chunk, tc.pdf, true, &requests)
			defer document.Close()
			rag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "knowledge/document") {
					document.Config.Handler.ServeHTTP(w, r)
					return
				}
				var search map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&search))
				// The reranker's cutoff could drop the only hit of a named PDF.
				require.Equal(t, false, search["use_reranking"])
				require.Equal(t, true, search["restrict_to_collection"])
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `[{"document":%q,"metadata":{"collection":"kb_pdf-test","retrieval_id":"chunk-2","content_sha256":"%x","content_bytes":%d},"similarity_score":0.9}]`, chunk, sha256.Sum256([]byte(chunk)), len(chunk))
			}))
			defer rag.Close()
			config.Config.RAGServerUrl = rag.URL + "/"
			var saved string
			ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var body map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					saved = body["content"]
					_, _ = io.WriteString(w, `{}`)
					return
				}
				_, _ = io.WriteString(w, saved)
			}))
			defer ws.Close()
			config.Config.LlmServerWorkspaceLocalUrl = ws.URL

			resp, err := (LoadSkillsTool{}).Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": tc.skill}})
			require.NoError(t, err)
			data := fmt.Sprint(resp.Data)
			require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, data)
			require.NotContains(t, data, "Select an exact indexed document")
			require.Contains(t, data, "Page 1: Zebra runbook.")
			require.Contains(t, data, knowledge.KnowledgePurposeGuidance(knowledge.KnowledgePurpose("manual", "sop")))
			require.Equal(t, true, requests[len(requests)-1]["whole_document"])
			if tc.whole {
				require.Contains(t, data, "CHARLIE-THREE-7731")
			} else {
				require.Equal(t, tc.pdf, saved, "the whole PDF is saved to the workspace")
				require.NotContains(t, data, "CHARLIE-THREE-7731")
				require.Contains(t, data, "Continue this document with start_byte=")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// ragDocumentServer answers /knowledge/document the way rag-server does for a
// chunked page: the chunk when whole_document is off or the page cannot be
// rebuilt, the page (with its own hash, size and scope) otherwise.
func ragDocumentServer(t *testing.T, chunk, page string, rebuild bool, requests *[]map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		*requests = append(*requests, req)
		body, scope := chunk, "chunk"
		if req["whole_document"] == true && rebuild {
			body, scope = page, "document"
		}
		w.Header().Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(body))))
		w.Header().Set("X-Content-Bytes", fmt.Sprint(len(body)))
		w.Header().Set("X-Content-Scope", scope)
		if req["validate_only"] == true {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
}

func TestKnowledgeWholePageReplacesTheChunkSizeAndHash(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	chunk := strings.Repeat("c", 400)
	page := strings.Repeat("step one\n", 900)
	var requests []map[string]any
	server := ragDocumentServer(t, chunk, page, true, &requests)
	defer server.Close()
	config.Config.RAGServerUrl = server.URL + "/"
	chunkSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(chunk)))
	c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: chunkSHA, Bytes: int64(len(chunk)), ExcerptOnly: true}
	wm := &knowledgeUploadCapture{}
	require.NoError(t, materializeKnowledge(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv"}, wm, &c))

	require.Equal(t, true, requests[0]["whole_document"])
	require.Equal(t, int64(len(page)), c.Bytes)
	require.Equal(t, int64(len(page)), wm.bytes)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(page))), c.FileSHA256)
	require.Equal(t, chunkSHA, c.Version, "the handle stays pinned to the chunk the search returned")

	// The saved file is checked against the page hash on every later read.
	text, err := readKnowledgeLines(strings.NewReader(page), c.FileSHA256, "", 1)
	require.NoError(t, err)
	require.Contains(t, text, "step one")

	// A re-validation of the handle stays chunk-level and does not ask for the page.
	validation, err := knowledge.OpenKnowledgeDocument(context.Background(), "account", c, true)
	require.NoError(t, err)
	_ = validation.Close()
	require.Equal(t, false, requests[len(requests)-1]["whole_document"])
}

func TestKnowledgeSmallWholePageIsReturnedInline(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	chunk, page := strings.Repeat("c", 400), strings.Repeat("d", 1500)
	var requests []map[string]any
	server := ragDocumentServer(t, chunk, page, true, &requests)
	defer server.Close()
	config.Config.RAGServerUrl = server.URL + "/"
	c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: fmt.Sprintf("%x", sha256.Sum256([]byte(chunk))), Bytes: int64(len(chunk))}
	require.NoError(t, materializeKnowledge(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv"}, &knowledgeUploadCapture{}, &c))
	require.Equal(t, page, c.Content)
	require.Equal(t, int64(len(page)), c.Bytes)
	require.False(t, c.ExcerptOnly)
}

func TestKnowledgeFallsBackToTheChunkWhenTheServerCannotRebuildThePage(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	chunk := strings.Repeat("c", 400)
	var requests []map[string]any
	server := ragDocumentServer(t, chunk, "unused", false, &requests)
	defer server.Close()
	config.Config.RAGServerUrl = server.URL + "/"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(chunk)))
	c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: version, Bytes: int64(len(chunk))}
	require.NoError(t, materializeKnowledge(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv"}, &knowledgeUploadCapture{}, &c))
	require.Equal(t, chunk, c.Content)
	require.Equal(t, int64(len(chunk)), c.Bytes)
	require.Equal(t, version, c.FileSHA256)
}

func TestKnowledgeRejectsAWholePageThatDoesNotMatchItsDeclaredHash(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	page := strings.Repeat("d", 1500)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte("something else"))))
		w.Header().Set("X-Content-Bytes", fmt.Sprint(len(page)))
		w.Header().Set("X-Content-Scope", "document")
		_, _ = io.WriteString(w, page)
	}))
	defer server.Close()
	config.Config.RAGServerUrl = server.URL + "/"
	c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: strings.Repeat("a", 64), Bytes: 400}
	err := materializeKnowledge(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "account", ConversationId: "conv"}, &knowledgeUploadCapture{}, &c)
	require.ErrorContains(t, err, "content version mismatch")
}

func TestKnowledgeRejectsAMalformedWholePageResponse(t *testing.T) {
	old := config.Config.RAGServerUrl
	t.Cleanup(func() { config.Config.RAGServerUrl = old })
	for name, declared := range map[string]string{
		"missing size":   "",
		"oversized page": fmt.Sprint(knowledge.MaxKnowledgeDocumentBytes + 1),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Content-SHA256", strings.Repeat("b", 64))
				w.Header().Set("X-Content-Scope", "document")
				if declared != "" {
					w.Header().Set("X-Content-Bytes", declared)
				}
				_, _ = io.WriteString(w, "page")
			}))
			defer server.Close()
			config.Config.RAGServerUrl = server.URL + "/"
			c := knowledge.KnowledgeCandidate{Collection: "docs", DocumentID: "point", Version: strings.Repeat("a", 64), Bytes: 400}
			_, err := knowledge.OpenKnowledgeDocument(context.Background(), "account", c, false)
			require.ErrorContains(t, err, "whole-document response")
		})
	}
}

func TestKnowledgeReadBytesIsConfigurable(t *testing.T) {
	old := config.Config.LlmServerKnowledgeReadBytes
	t.Cleanup(func() { config.Config.LlmServerKnowledgeReadBytes = old })
	require.Equal(t, 16384, config.Config.LlmServerKnowledgeReadBytes, "default from config")

	body := strings.Repeat("a longer procedure step\n", 2000)
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	config.Config.LlmServerKnowledgeReadBytes = 32 * 1024
	text, err := readKnowledgeLinesForPurpose(strings.NewReader(body), version, "", 1, knowledge.KnowledgePurposeProcedure)
	require.NoError(t, err)
	require.Greater(t, len(text), 16384)
	require.LessOrEqual(t, len(text), 32*1024)

	config.Config.LlmServerKnowledgeReadBytes = 10
	text, err = readKnowledgeLinesForPurpose(strings.NewReader(body), version, "", 1, knowledge.KnowledgePurposeProcedure)
	require.NoError(t, err)
	require.Contains(t, text, "a longer procedure step", "a tiny setting still returns content")
	require.LessOrEqual(t, len(text), minKnowledgeReadBytes)
}

func TestKnowledgeWorkspaceToolRoundTripWithRunScope(t *testing.T) {
	old := config.Config
	t.Cleanup(func() { config.Config = old })
	config.Config.LlmServerKnowledgeWorkspaceEnabled = true
	body := strings.Repeat("reference text\n", 1000) + "FINAL-CANARY\n"
	version := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	downloads := 0
	rag := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("X-Content-SHA256", version)
		if req["validate_only"] == true {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		downloads++
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	defer rag.Close()
	config.Config.RAGServerUrl = rag.URL + "/"

	wsFiles := map[string]string{}
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			require.Equal(t, "/api/v1/files/save", r.URL.Path)
			var req map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			wsFiles[req["path"]] = req["content"]
			_, _ = io.WriteString(w, `{}`)
			return
		}
		require.Equal(t, "/api/v1/files/content", r.URL.Path)
		p := r.URL.Query().Get("path")
		content, ok := wsFiles[p]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"File not found"}`)
			return
		}
		_, _ = io.WriteString(w, content)
	}))
	defer ws.Close()
	config.Config.LlmServerWorkspaceLocalUrl = ws.URL

	c := knowledge.KnowledgeCandidate{ID: "knowledge:scoped", Title: "Article", ReferenceID: "https://source/article", Collection: "docs", DocumentID: "point", Version: version, Bytes: int64(len(body))}
	require.NoError(t, knowledge.StoreKnowledgeCandidate("account", "conv-scoped", c))

	// Run 1: materialized and read inside runs/msg-run-1/ without 404.
	reqCtx1 := security.NewRequestContextForSuperAdmin()
	reqCtx1.SetContext(workspace.WithRunScope(reqCtx1.GetContext(), "msg-run-1"))
	ctx1 := core.NbToolContext{Ctx: reqCtx1, AccountId: "account", ConversationId: "conv-scoped", MessageId: "msg-run-1"}
	resp1, err := (LoadSkillsTool{}).Call(ctx1, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID, "keyword": "FINAL-CANARY"}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp1.Status, resp1.Data)
	require.Contains(t, fmt.Sprint(resp1.Data), "FINAL-CANARY")
	cached, ok := knowledge.LoadKnowledgeCandidate(reqCtx1.GetContext(), "account", "conv-scoped", c.ID)
	require.True(t, ok)
	require.Regexp(t, `^knowledge/[a-f0-9]{64}\.txt$`, cached.Path)
	require.Contains(t, wsFiles, "runs/msg-run-1/"+cached.Path)

	// Run 2: reusing the cached handle in a different run scope sees 404 in
	// runs/msg-run-2/ and transparently re-materializes into the new run scope.
	reqCtx2 := security.NewRequestContextForSuperAdmin()
	reqCtx2.SetContext(workspace.WithRunScope(reqCtx2.GetContext(), "msg-run-2"))
	ctx2 := core.NbToolContext{Ctx: reqCtx2, AccountId: "account", ConversationId: "conv-scoped", MessageId: "msg-run-2"}
	resp2, err := (LoadSkillsTool{}).Call(ctx2, core.NBToolCallRequest{Arguments: map[string]any{"skill_name": c.ID, "keyword": "FINAL-CANARY"}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp2.Status, resp2.Data)
	require.Contains(t, fmt.Sprint(resp2.Data), "FINAL-CANARY")
	require.Contains(t, wsFiles, "runs/msg-run-2/"+cached.Path)
	require.Equal(t, 2, downloads)
}

func TestIsWorkspaceFileMissingError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "status 404", err: errors.New(`status 404: {"error":"File not found"}`), want: true},
		{name: "local status 404", err: errors.New(`local workspace stream returned status 404: {"error":"File not found"}`), want: true},
		{name: "pod missing", err: errors.New(`failed to get pod info: pods "workspace-acct" not found`), want: true},
		{name: "k8s proxy missing", err: errors.New(`proxy stream failed: the server could not find the requested resource`), want: true},
		{name: "pod not ready", err: errors.New(`workspace pod is not ready: pod IP is not assigned yet`), want: false},
		{name: "k8s NotFound", err: k8serrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "workspace-acct"), want: true},
		{name: "500 internal error", err: errors.New(`status 500: internal server error`), want: false},
		{name: "500 with 404 digits", err: errors.New(`status 500: request id 404123 failed`), want: false},
		{name: "connection reset", err: errors.New(`connection reset by peer`), want: false},
		{name: "knowledge base not found", err: errors.New(`knowledge base not found`), want: false},
		{name: "conversation not found", err: errors.New(`conversation not found`), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isWorkspaceFileMissingError(tc.err))
		})
	}
}
