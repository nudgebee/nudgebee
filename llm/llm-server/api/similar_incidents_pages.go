package api

import (
	"context"
	"io"
	"regexp"
	"strings"
	"time"

	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"

	"github.com/jmoiron/sqlx"
)

// Section B of the similar-incidents spec (#42424): Confluence pages under a tree an integration marks as
// incident_rca_trees. rag-server labels their chunks doc_role=incident_rca after each sync; here they are searched
// with that filter, read whole, and given to the judge after the past events. Their date, cause and fix are quoted
// from the page by the judge and kept only when the quote is in the page.

const (
	similarRCADocRole         = "incident_rca"
	similarPageSearchTimeout  = 10 * time.Second
	similarPageReadTimeout    = 20 * time.Second
	similarPageSearchHits     = 10
	similarMaxPages           = 5
	similarPageChars          = 8000
	similarPageQueryChars     = 1500
	similarPageScopeChunk     = "chunk"
	similarQuoteSeePage       = "see page"
	similarQuoteDateNotStated = "date not stated"
	// A quoted cause or fix shorter than this is a word, not a statement, and would match almost any page.
	similarMinStatementQuote = 15
	similarMinDateQuote      = 6
)

// similarPage is one RCA page as the judge reads it.
type similarPage struct {
	Title string
	URL   string
	Text  string
	// Scope is "document" when rag-server rebuilt the whole page, "chunk" when only the matching chunk came back.
	Scope string
}

// similarRCAConfigured says whether an enabled Confluence integration of the tenant, visible to this account,
// marks any incident RCA tree. Without one the search is not run and the result says "not_configured".
func similarRCAConfigured(ctx context.Context, db sqlx.QueryerContext, tenantID, accountID string) (bool, error) {
	var ok bool
	err := sqlx.GetContext(ctx, db, &ok, `SELECT EXISTS (
		SELECT 1 FROM integrations i
		  JOIN integration_config_values v ON v.integration_id = i.id AND v.name = 'incident_rca_trees'
		 WHERE i.tenant_id = $1 AND i.type = 'confluence' AND i.status = 'enabled'
		   AND btrim(COALESCE(v.value, '')) <> ''
		   AND (NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts x WHERE x.integration_id = i.id)
		        OR EXISTS (SELECT 1 FROM integrations_cloud_accounts x WHERE x.integration_id = i.id AND x.cloud_account_id = $2)))`,
		tenantID, accountID)
	return ok, err
}

// similarSearchPages and similarOpenPage are vars so tests can stub rag-server.
var similarSearchPages = func(ctx context.Context, userID, accountID, query string) (knowledge.RAGSearchResults, error) {
	return knowledge.QueryRAGDocumentsContext(ctx, userID, accountID, query, "knowledge_base", similarPageSearchHits,
		map[string]any{"doc_role": similarRCADocRole})
}

var similarOpenPage = func(ctx context.Context, accountID string, c knowledge.KnowledgeCandidate) (string, string, error) {
	stream, err := knowledge.OpenKnowledgeDocument(ctx, accountID, c, false)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = stream.Close() }()
	// Enough bytes for similarPageChars runes of any script.
	body, err := io.ReadAll(io.LimitReader(stream, int64(similarPageChars*4)))
	if err != nil {
		return "", "", err
	}
	return string(body), stream.Scope, nil
}

// loadSimilarPages searches the marked RCA pages for the current cause and reads each distinct page whole. It
// returns the pages and the rca_pages source status: ok, or failed when the search failed or no page could be read.
func loadSimilarPages(ctx *security.RequestContext, run similarRun, query string) ([]similarPage, string) {
	searchCtx, cancel := context.WithTimeout(ctx.GetContext(), similarPageSearchTimeout)
	hits, err := similarSearchPages(searchCtx, run.JudgeUser, run.AccountID, truncate(query, similarPageQueryChars))
	cancel()
	if err != nil {
		ctx.GetLogger().Warn("similar incidents: RCA page search failed", "account_id", run.AccountID, "error", err)
		return nil, similarSourceFailed
	}

	readCtx, cancelRead := context.WithTimeout(ctx.GetContext(), similarPageReadTimeout)
	defer cancelRead()
	var pages []similarPage
	seen := map[string]bool{}
	tried, failed := 0, 0
	for _, hit := range hits {
		if len(pages) == similarMaxPages {
			break
		}
		title, _ := hit.Metadata["title"].(string)
		url, _ := hit.Metadata["url"].(string)
		key := strings.TrimSpace(url)
		if key == "" {
			key = knowledge.KnowledgeDocumentIdentity(hit)
		}
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		tried++
		c := knowledge.KnowledgeCandidate{Title: title, URL: url, Content: hit.Document}
		knowledge.SetKnowledgeDocumentHandle(&c, hit)
		text, scope, err := similarOpenPage(readCtx, run.AccountID, c)
		if err != nil {
			// The page could not be rebuilt or re-checked: the judge still reads the chunk that matched.
			ctx.GetLogger().Warn("similar incidents: RCA page read fell back to its chunk", "url", url, "error", err)
			failed++
			text, scope = firstNonEmpty(hit.Chunk, hit.Document), similarPageScopeChunk
		}
		if scope != knowledge.KnowledgeScopeDocument {
			scope = similarPageScopeChunk
		}
		text = strings.TrimSpace(truncate(text, similarPageChars))
		if text == "" {
			continue
		}
		pages = append(pages, similarPage{Title: strings.TrimSpace(title), URL: strings.TrimSpace(url), Text: text, Scope: scope})
	}
	if tried > 0 && failed == tried {
		// No page could be read whole: the judge still sees the matching chunks, but the source is reported failed.
		return pages, similarSourceFailed
	}
	return pages, similarSourceOK
}

var similarQuoteNoise = regexp.MustCompile("[*_`|>#]+")
var similarQuoteSpace = regexp.MustCompile(`\s+`)

// normalizeQuote is the form a quote and a page are compared in: case, whitespace and markdown emphasis and table
// pipes don't count, since the judge reads the page as markdown and quotes it as prose.
func normalizeQuote(s string) string {
	s = similarQuoteNoise.ReplaceAllString(strings.ToLower(s), " ")
	return strings.TrimSpace(similarQuoteSpace.ReplaceAllString(s, " "))
}

// verbatimOr keeps a quote only when it is in the page; otherwise the fallback. A page's date, cause and fix come
// from the judge, so this is what stops a paraphrase or an invented fix from reaching the reader. normalizedPage is
// the page through normalizeQuote, done once by the caller for all three fields.
func verbatimOr(quote, normalizedPage, fallback string, minChars int) string {
	q := normalizeQuote(quote)
	if len([]rune(q)) < minChars || !strings.Contains(normalizedPage, q) {
		return fallback
	}
	return similarQuoteSpace.ReplaceAllString(strings.TrimSpace(quote), " ")
}

// pageMatch is the row for a page the judge matched.
func pageMatch(p similarPage, m similarJudgeMatch) similarMatch {
	page := normalizeQuote(p.Text)
	return similarMatch{
		Kind:      "page",
		Date:      verbatimOr(m.Date, page, similarQuoteDateNotStated, similarMinDateQuote),
		Title:     firstNonEmpty(p.Title, "RCA page"),
		Cause:     verbatimOr(m.Cause, page, similarQuoteSeePage, similarMinStatementQuote),
		Fix:       verbatimOr(m.Fix, page, similarQuoteSeePage, similarMinStatementQuote),
		URL:       p.URL,
		PageScope: p.Scope,
	}
}
