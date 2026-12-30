package knowledge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/llm/config"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryRAGRerankedFilteredContextSendsFilter(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		// FailNow must run on the test goroutine, so the handler only reports.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodies = append(bodies, body)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	previousURL := config.Config.RAGServerUrl
	config.Config.RAGServerUrl = server.URL
	t.Cleanup(func() { config.Config.RAGServerUrl = previousURL })

	filter := map[string]any{"must_not": []any{map[string]any{"field": "source", "value": "nudgebee_docs"}}}
	QueryRAGRerankedFilteredContext(context.Background(), "user", "account", "q", "knowledge_base", 8, "", "", "", false, filter)
	QueryRAGRerankedContext(context.Background(), "user", "account", "q", "knowledge_base", 8, "", "", "", false)

	require.Len(t, bodies, 2)
	assert.Equal(t, filter, bodies[0]["metadata_filter"])
	assert.Equal(t, true, bodies[0]["use_reranking"])
	_, hasFilter := bodies[1]["metadata_filter"]
	assert.False(t, hasFilter, "the unfiltered search sends no metadata_filter")
}

// A page marked excluded stays indexed but never reaches an agent: every search
// passes through executeRAGCall, which drops it. Unmarked and manual-KB hits stay.
func TestSearchDropsDocumentsMarkedExcluded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"document": "how to recover from OOMKilled (test)", "metadata": {"collection": "sn_knowledge_base", "kb_number": "KB0012345"}},
			{"document": "real OOM runbook", "metadata": {"collection": "sn_knowledge_base", "kb_number": "KB0010001"}},
			{"document": "manual note", "metadata": {"collection": "kb_manual-a"}}
		]`))
	}))
	defer server.Close()
	previousURL := config.Config.RAGServerUrl
	config.Config.RAGServerUrl = server.URL
	t.Cleanup(func() { config.Config.RAGServerUrl = previousURL })
	mock := mockKBDatabase(t)
	mock.ExpectQuery(`SELECT document_key, note_category FROM llm_kb_capability_entries`).
		WithArgs("account-a", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"document_key", "note_category"}).
			AddRow("sn_knowledge_base|KB0012345", KBNoteCategoryExcluded).
			AddRow("sn_knowledge_base|KB0010001", KBNoteCategorySOP))

	got := QueryRAGRerankedContext(context.Background(), "user", "account-a", "oom killed", "knowledge_base", 8, "", "", "", false)

	require.Len(t, got, 2)
	assert.Equal(t, "real OOM runbook", got[0].Document)
	assert.Equal(t, "manual note", got[1].Document)
	require.NoError(t, mock.ExpectationsWereMet())
}

// The marks lookup failing must not fail the search: the hits come back unfiltered.
func TestSearchKeepsEveryHitWhenExclusionsCannotBeRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"document": "page", "metadata": {"collection": "sn_knowledge_base", "kb_number": "KB0012345"}}]`))
	}))
	defer server.Close()
	previousURL := config.Config.RAGServerUrl
	config.Config.RAGServerUrl = server.URL
	t.Cleanup(func() { config.Config.RAGServerUrl = previousURL })
	mock := mockKBDatabase(t)
	mock.ExpectQuery(`SELECT document_key, note_category FROM llm_kb_capability_entries`).WillReturnError(assert.AnError)

	got := QueryRAGRerankedContext(context.Background(), "user", "account-a", "q", "knowledge_base", 8, "", "", "", false)

	require.Len(t, got, 1)
}

func TestListMemoryIndexPointsPagesThroughRagServer(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.URL.Query().Get("offset") == "" {
			_, _ = w.Write([]byte(`{"data":{"items":[{"point_id":"p1","id":"r1"},{"point_id":"x9","id":"r1"}],"next_offset":"p2"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[{"point_id":"p2","id":"r2"}],"next_offset":null}}`))
	}))
	defer server.Close()
	previousURL := config.Config.RAGServerUrl
	config.Config.RAGServerUrl = server.URL
	t.Cleanup(func() { config.Config.RAGServerUrl = previousURL })

	items, next, err := ListMemoryIndexPoints(context.Background(), "t1", "memory_patterns", "", 500)
	require.NoError(t, err)
	assert.Equal(t, []MemoryIndexPoint{{PointID: "p1", ID: "r1"}, {PointID: "x9", ID: "r1"}}, items)
	assert.Equal(t, "p2", next)

	items, next, err = ListMemoryIndexPoints(context.Background(), "t1", "memory_patterns", next, 500)
	require.NoError(t, err)
	assert.Equal(t, []MemoryIndexPoint{{PointID: "p2", ID: "r2"}}, items)
	assert.Empty(t, next, "null next_offset ends the walk")
	assert.Equal(t, []string{"/memory/t1/memory_patterns/ids?limit=500", "/memory/t1/memory_patterns/ids?limit=500&offset=p2"}, paths)
}

func TestListMemoryIndexPointsReportsRagServerErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()
	previousURL := config.Config.RAGServerUrl
	config.Config.RAGServerUrl = server.URL
	t.Cleanup(func() { config.Config.RAGServerUrl = previousURL })

	_, _, err := ListMemoryIndexPoints(context.Background(), "t1", "memory_patterns", "", 500)
	require.Error(t, err)
}
