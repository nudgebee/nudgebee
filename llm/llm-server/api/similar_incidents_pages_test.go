package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"

	"github.com/stretchr/testify/require"
)

const rcaPageText = `# RCA: orders-db connection pool exhausted

| Date | Severity |
|---|---|
| 3 Mar 2026 | P1 |

**Root cause:** The orders-consumer opened a new connection per message and never returned it, exhausting the pool.

**Fix:** Rolled back orders-consumer to v1.4.2 and set DB_MAX_OPEN_CONNS=20.`

func TestVerbatimOrKeepsOnlyQuotesFromThePage(t *testing.T) {
	// Case, whitespace, markdown emphasis and table pipes don't count.
	const stmt, date = similarMinStatementQuote, similarMinDateQuote
	page := normalizeQuote(rcaPageText)
	require.Equal(t, "3 Mar 2026", verbatimOr("3 Mar 2026", page, similarQuoteDateNotStated, date))
	require.Equal(t, "root cause: the orders-consumer opened a new connection per message",
		verbatimOr("root cause: the orders-consumer opened a new   connection per message", page, similarQuoteSeePage, stmt))
	require.Equal(t, "Rolled back orders-consumer to v1.4.2", verbatimOr("Rolled back orders-consumer to v1.4.2", page, similarQuoteSeePage, stmt))
	// A paraphrase, an invented fix, or nothing: the fallback.
	require.Equal(t, similarQuoteSeePage, verbatimOr("They restarted the consumer", page, similarQuoteSeePage, stmt))
	require.Equal(t, similarQuoteDateNotStated, verbatimOr("", page, similarQuoteDateNotStated, date))
	require.Equal(t, similarQuoteSeePage, verbatimOr("   ", page, similarQuoteSeePage, stmt))
	// A single word is in almost any page; it is not a quoted cause or fix.
	require.Equal(t, similarQuoteSeePage, verbatimOr("Fix", page, similarQuoteSeePage, stmt))
	require.Equal(t, similarQuoteSeePage, verbatimOr("orders-db", page, similarQuoteSeePage, stmt))
}

func TestPageMatchQuotesOrFallsBack(t *testing.T) {
	p := similarPage{Title: "RCA: orders-db connection pool exhausted", URL: "https://wiki/pages/1", Text: rcaPageText, Scope: "document"}
	m := pageMatch(p, similarJudgeMatch{I: 1, S: 0.9, Date: "3 Mar 2026",
		Cause: "exhausting the pool", Fix: "Restarted the pods"})
	require.Equal(t, similarMatch{Kind: "page", Date: "3 Mar 2026", Title: p.Title, Cause: "exhausting the pool",
		Fix: similarQuoteSeePage, URL: p.URL, PageScope: "document"}, m)
}

func TestSimilarJudgeInputNumbersPagesAfterEvents(t *testing.T) {
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	in, err := buildSimilarJudgeInput("Checkout latency", "### "+similarCausalityChainHeader+"\npool", []similarCandidate{{Title: "Old", StartsAt: at, Cause: "pool"}},
		similarPage{Title: "RCA: pool", Text: rcaPageText})
	require.NoError(t, err)
	var got similarJudgeInput
	require.NoError(t, json.Unmarshal([]byte(in), &got))
	require.Len(t, got.Candidates, 2)
	require.Equal(t, similarJudgeItem{I: 0, Kind: "event", Date: "2026-10-02", Title: "Old", Cause: "pool"}, got.Candidates[0])
	require.Equal(t, similarJudgeItem{I: 1, Kind: "page", Title: "RCA: pool", Text: rcaPageText}, got.Candidates[1])
}

func TestSimilarMatchesMapsEventsAndPages(t *testing.T) {
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	reps := []similarCandidate{{ID: "e1", Title: "Old", StartsAt: at, Cause: "pool", Fix: "Ran kubectl rollout restart"}}
	pages := []similarPage{{Title: "RCA", URL: "https://wiki/1", Text: rcaPageText, Scope: "chunk"}}
	out := similarJudgeOutput{Matches: []similarJudgeMatch{
		{I: 1, S: 0.9, Date: "3 Mar 2026", Cause: "exhausting the pool", Fix: "set DB_MAX_OPEN_CONNS=20"},
		{I: 0, S: 0.8},
		{I: 2, S: 1}, // out of range: dropped
	}}
	got := similarMatches(out, reps, pages, "a1")
	require.Len(t, got, 2)
	require.Equal(t, "page", got[0].Kind)
	require.Equal(t, "set DB_MAX_OPEN_CONNS=20", got[0].Fix)
	require.Equal(t, "chunk", got[0].PageScope)
	require.Equal(t, "event", got[1].Kind)
	require.Equal(t, "Ran kubectl rollout restart", got[1].Fix)
}

func stubPages(t *testing.T, hits knowledge.RAGSearchResults, searchErr error, open func(knowledge.KnowledgeCandidate) (string, string, error)) {
	t.Helper()
	search, openPage := similarSearchPages, similarOpenPage
	t.Cleanup(func() { similarSearchPages, similarOpenPage = search, openPage })
	similarSearchPages = func(ctx context.Context, userID, accountID, query string) (knowledge.RAGSearchResults, error) {
		require.LessOrEqual(t, len([]rune(query)), similarPageQueryChars+3) // the cut adds "..."
		return hits, searchErr
	}
	similarOpenPage = func(ctx context.Context, accountID string, c knowledge.KnowledgeCandidate) (string, string, error) {
		return open(c)
	}
}

func hit(url, chunk string) knowledge.RAGSearchResult {
	return knowledge.RAGSearchResult{Document: chunk, Chunk: chunk, Metadata: map[string]any{"url": url, "title": "RCA " + url}}
}

func testRequestContext() *security.RequestContext {
	return security.NewRequestContext(context.Background(), security.NewSecurityContextForTenantAccountAdmin("t1", "u1", []string{"a1"}), nil, nil, nil)
}

func TestLoadSimilarPagesReadsDistinctPagesWhole(t *testing.T) {
	hits := knowledge.RAGSearchResults{hit("u1", "c1"), hit("u1", "c1b"), hit("u2", "c2")}
	for i := 3; i < 10; i++ {
		hits = append(hits, hit("u"+string(rune('0'+i)), "c"))
	}
	stubPages(t, hits, nil, func(c knowledge.KnowledgeCandidate) (string, string, error) {
		return "whole " + c.URL, knowledge.KnowledgeScopeDocument, nil
	})
	pages, status := loadSimilarPages(testRequestContext(), similarRun{AccountID: "a1", JudgeUser: "u1"}, strings.Repeat("q", 5000))
	require.Equal(t, similarSourceOK, status)
	require.Len(t, pages, similarMaxPages)
	require.Equal(t, similarPage{Title: "RCA u1", URL: "u1", Text: "whole u1", Scope: "document"}, pages[0])
	require.Equal(t, "u2", pages[1].URL) // the second chunk of u1 is not a second page
}

func TestLoadSimilarPagesFallsBackToTheChunk(t *testing.T) {
	stubPages(t, knowledge.RAGSearchResults{hit("u1", "the chunk"), hit("u2", "other")}, nil,
		func(c knowledge.KnowledgeCandidate) (string, string, error) {
			if c.URL == "u1" {
				return "", "", errors.New("exact indexed document handle unavailable")
			}
			return "page two", "", nil // an older rag-server answers without a scope: it is the chunk
		})
	pages, status := loadSimilarPages(testRequestContext(), similarRun{AccountID: "a1"}, "q")
	require.Equal(t, similarSourceOK, status)
	require.Equal(t, []similarPage{
		{Title: "RCA u1", URL: "u1", Text: "the chunk", Scope: similarPageScopeChunk},
		{Title: "RCA u2", URL: "u2", Text: "page two", Scope: similarPageScopeChunk},
	}, pages)
}

func TestLoadSimilarPagesReportsFailures(t *testing.T) {
	stubPages(t, nil, errors.New("rag down"), nil)
	pages, status := loadSimilarPages(testRequestContext(), similarRun{AccountID: "a1"}, "q")
	require.Equal(t, similarSourceFailed, status)
	require.Empty(t, pages)

	// Every read failed: the judge still gets the chunks, and the source says failed.
	stubPages(t, knowledge.RAGSearchResults{hit("u1", "chunk")}, nil, func(knowledge.KnowledgeCandidate) (string, string, error) {
		return "", "", errors.New("gone")
	})
	pages, status = loadSimilarPages(testRequestContext(), similarRun{AccountID: "a1"}, "q")
	require.Equal(t, similarSourceFailed, status)
	require.Len(t, pages, 1)

	// Nothing marked matched: searched, nothing to judge.
	stubPages(t, nil, nil, nil)
	pages, status = loadSimilarPages(testRequestContext(), similarRun{AccountID: "a1"}, "q")
	require.Equal(t, similarSourceOK, status)
	require.Empty(t, pages)
}

func TestSimilarRCAConfiguredPostgres(t *testing.T) {
	db := similarTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(`
CREATE TABLE integrations (id uuid PRIMARY KEY, tenant_id uuid, type text, status text);
CREATE TABLE integration_config_values (integration_id uuid, name text, value text);
CREATE TABLE integrations_cloud_accounts (integration_id uuid, cloud_account_id uuid);`)
	require.NoError(t, err)
	tenant, acct, other := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "33333333-3333-3333-3333-333333333333"
	integ := func(id, typ, status, trees string, accounts ...string) {
		_, err := db.Exec(`INSERT INTO integrations VALUES ($1, $2, $3, $4)`, id, tenant, typ, status)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO integration_config_values VALUES ($1, 'incident_rca_trees', $2)`, id, trees)
		require.NoError(t, err)
		for _, a := range accounts {
			_, err = db.Exec(`INSERT INTO integrations_cloud_accounts VALUES ($1, $2)`, id, a)
			require.NoError(t, err)
		}
	}
	check := func(want bool, msg string) {
		got, err := similarRCAConfigured(ctx, db, tenant, acct)
		require.NoError(t, err)
		require.Equal(t, want, got, msg)
	}

	check(false, "no integration")
	integ("aaaaaaaa-0000-0000-0000-000000000001", "confluence", "enabled", "  ")
	check(false, "an empty marker is not a marker")
	integ("aaaaaaaa-0000-0000-0000-000000000002", "confluence", "disabled", "300")
	check(false, "a disabled integration")
	integ("aaaaaaaa-0000-0000-0000-000000000003", "confluence", "enabled", "300", other)
	check(false, "an integration bound to another account")
	integ("aaaaaaaa-0000-0000-0000-000000000004", "servicenow", "enabled", "300")
	check(false, "not Confluence")
	integ("aaaaaaaa-0000-0000-0000-000000000005", "confluence", "enabled", "300", acct, other)
	check(true, "bound to this account")

	got, err := similarRCAConfigured(ctx, db, "44444444-4444-4444-4444-444444444444", acct)
	require.NoError(t, err)
	require.False(t, got, "another tenant")
}
