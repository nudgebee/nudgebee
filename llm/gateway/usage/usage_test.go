package usage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestCacheHitPct(t *testing.T) {
	assert.Equal(t, 0.0, cacheHitPct(0, 0))
	assert.Equal(t, 0.0, cacheHitPct(0, 100))
	assert.Equal(t, 50.0, cacheHitPct(50, 50))
	assert.InDelta(t, 20.0, cacheHitPct(20, 80), 0.001)
}

func newRouter(token string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterRoutes(r, token)
	return r
}

func post(r *gin.Engine, token, tenant, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/rpc/usage/aggregate", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-ACTION-TOKEN", token)
	}
	if tenant != "" {
		req.Header.Set("x-tenant-id", tenant) // injected by the RPC gateway in prod
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestServiceToken_RejectsMissingOrWrong(t *testing.T) {
	r := newRouter("secret")
	assert.Equal(t, http.StatusUnauthorized, post(r, "", "t1", `{}`).Code, "no token → 401")
	assert.Equal(t, http.StatusUnauthorized, post(r, "nope", "t1", `{}`).Code, "wrong token → 401")
}

func TestServiceToken_OptionalWhenUnset(t *testing.T) {
	r := newRouter("") // token optional: unset → plane stays open (not 401)
	// Past auth, but no x-tenant-id header → 400, proving auth did NOT reject it.
	assert.Equal(t, http.StatusBadRequest, post(r, "", "", `{}`).Code)
}

func TestListRequestsFilter(t *testing.T) {
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	base := ListRequest{TenantID: "t1", StartDate: start, EndDate: end}

	t.Run("no optional filters → base window only", func(t *testing.T) {
		where, args := listRequestsFilter(base)
		assert.Equal(t, "g.tenant_id = $1 AND g.created_at >= $2 AND g.created_at < $3", where)
		assert.Equal(t, []any{"t1", start, end}, args)
	})

	t.Run("user filter", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.user_id = $4")
		assert.Equal(t, []any{"t1", start, end, "u1"}, args)
	})

	t.Run("api key filter composes with the user scope", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		req.APIKeyID = "k1"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.user_id = $4 AND g.api_key_id = $5")
		assert.Equal(t, []any{"t1", start, end, "u1", "k1"}, args)
	})

	t.Run("providers and models get numbered IN placeholders", func(t *testing.T) {
		req := base
		req.Providers = []string{"anthropic", "openai"}
		req.Models = []string{"claude-fable-5"}
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.provider IN ($4,$5)")
		assert.Contains(t, where, "g.model IN ($6)")
		assert.Equal(t, []any{"t1", start, end, "anthropic", "openai", "claude-fable-5"}, args)
	})

	t.Run("status classes partition all rows", func(t *testing.T) {
		req := base
		req.Status = "success"
		whereOK, argsOK := listRequestsFilter(req)
		assert.Contains(t, whereOK, "AND g.status_code BETWEEN 200 AND 299")
		assert.Len(t, argsOK, 3) // status adds no args

		req.Status = "error"
		whereErr, _ := listRequestsFilter(req)
		assert.Contains(t, whereErr, "(g.status_code IS NULL OR g.status_code NOT BETWEEN 200 AND 299)")

		req.Status = "bogus" // unknown class → ignored, not an error
		whereAll, _ := listRequestsFilter(req)
		assert.NotContains(t, whereAll, "status_code")
	})

	t.Run("routing_reason filter (governance drill-in)", func(t *testing.T) {
		req := base
		req.RoutingReason = "substitute"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.routing_reason = $4")
		assert.Equal(t, []any{"t1", start, end, "substitute"}, args)

		// 'passthrough' is the synthetic label for an empty routing_reason — match
		// empty rows, add no arg.
		req.RoutingReason = "passthrough"
		wherePT, argsPT := listRequestsFilter(req)
		assert.Contains(t, wherePT, "COALESCE(g.routing_reason,'') = ''")
		assert.Len(t, argsPT, 3)
	})

	t.Run("reject_reason and dlp filters", func(t *testing.T) {
		req := base
		req.RejectReason = "secret_blocked"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "{derived,reject_reason}') = $4")
		assert.Equal(t, []any{"t1", start, end, "secret_blocked"}, args)

		req = base
		req.Dlp = true
		whereDlp, argsDlp := listRequestsFilter(req)
		assert.Contains(t, whereDlp, "{derived,dlp}') IS NOT NULL")
		assert.Len(t, argsDlp, 3) // dlp adds no arg
	})

	t.Run("session_id filter (session drill-in)", func(t *testing.T) {
		req := base
		req.SessionID = "sess-42"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.session_id = $4")
		assert.Equal(t, []any{"t1", start, end, "sess-42"}, args)
	})

	t.Run("all filters compose with correct placeholder numbering", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		req.Providers = []string{"anthropic"}
		req.Models = []string{"m1", "m2"}
		req.Status = "error"
		req.Tool = "Bash"
		where, args := listRequestsFilter(req)
		assert.Contains(t, where, "g.user_id = $4")
		assert.Contains(t, where, "g.provider IN ($5)")
		assert.Contains(t, where, "g.model IN ($6,$7)")
		assert.Contains(t, where, "tool_names")
		assert.Contains(t, where, "$8")
		assert.Equal(t, []any{"t1", start, end, "u1", "anthropic", "m1", "m2", "Bash"}, args)
	})
}

func TestSessionsFilter(t *testing.T) {
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	base := ListSessionsRequest{TenantID: "t1", StartDate: start, EndDate: end}

	t.Run("base scopes tenant + window + non-empty session", func(t *testing.T) {
		where, having, args := sessionsFilter(base)
		assert.Equal(t, "g.tenant_id = $1 AND g.created_at >= $2 AND g.created_at < $3 AND g.session_id <> ''", where)
		assert.Empty(t, having)
		assert.Equal(t, []any{"t1", start, end}, args)
	})

	t.Run("user scope", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		where, having, args := sessionsFilter(req)
		assert.Contains(t, where, "g.user_id = $4")
		assert.Empty(t, having)
		assert.Equal(t, []any{"t1", start, end, "u1"}, args)
	})

	t.Run("search wraps in wildcards (ILIKE)", func(t *testing.T) {
		req := base
		req.Search = "01f9"
		where, having, args := sessionsFilter(req)
		assert.Contains(t, where, "g.session_id ILIKE $4")
		assert.Empty(t, having)
		assert.Equal(t, []any{"t1", start, end, "%01f9%"}, args)
	})

	t.Run("user + search compose with correct numbering", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		req.Search = "abc"
		where, having, args := sessionsFilter(req)
		assert.Contains(t, where, "g.user_id = $4")
		assert.Contains(t, where, "g.session_id ILIKE $5")
		assert.Empty(t, having)
		assert.Equal(t, []any{"t1", start, end, "u1", "%abc%"}, args)
	})

	t.Run("model is a HAVING (keeps full session totals), numbered after where params", func(t *testing.T) {
		req := base
		req.UserID = "u1"
		req.Model = "gpt-5"
		where, having, args := sessionsFilter(req)
		assert.Contains(t, where, "g.user_id = $4")
		assert.NotContains(t, where, "g.model") // model must NOT be a WHERE (would shrink aggregates)
		assert.Equal(t, "bool_or(g.model = $5)", having)
		assert.Equal(t, []any{"t1", start, end, "u1", "gpt-5"}, args)
	})
}

func TestSessionsOrderBy(t *testing.T) {
	// Default + unknown keys fall back to last_seen DESC, always with the id tiebreaker.
	assert.Equal(t, "ORDER BY last_seen DESC, g.session_id DESC", sessionsOrderBy("", ""))
	assert.Equal(t, "ORDER BY last_seen DESC, g.session_id DESC", sessionsOrderBy("bogus", "desc"))
	// Allowlisted columns map to safe expressions; direction honors asc.
	assert.Equal(t, "ORDER BY cost_usd DESC, g.session_id DESC", sessionsOrderBy("cost", "desc"))
	assert.Equal(t, "ORDER BY requests ASC, g.session_id DESC", sessionsOrderBy("requests", "asc"))
	assert.Equal(t, "ORDER BY first_seen ASC, g.session_id DESC", sessionsOrderBy("first_seen", "asc"))
	assert.Equal(t, "ORDER BY (COALESCE(sum(g.input_tokens),0)+COALESCE(sum(g.output_tokens),0)) DESC, g.session_id DESC", sessionsOrderBy("tokens", ""))
}

func TestSplitNonEmpty(t *testing.T) {
	assert.Nil(t, splitNonEmpty(""))
	assert.Equal(t, []string{"a"}, splitNonEmpty("a"))
	assert.Equal(t, []string{"a", "b"}, splitNonEmpty("a,b"))
}

func TestAggregate_ValidatesRequest(t *testing.T) {
	r := newRouter("secret")
	// The RPC gateway wraps args as { input: { request: {…} } }.
	env := func(inner string) string { return `{"input":{"request":` + inner + `}}` }

	// Malformed JSON → 400.
	assert.Equal(t, http.StatusBadRequest, post(r, "secret", "t1", `{not json`).Code)
	// Missing tenant identity (no x-tenant-id header) → 400.
	assert.Equal(t, http.StatusBadRequest,
		post(r, "secret", "", env(`{"start_date":"2026-01-01T00:00:00Z","end_date":"2026-01-02T00:00:00Z"}`)).Code)
	// Tenant present but bad date → 400 (RPC-gateway envelope).
	assert.Equal(t, http.StatusBadRequest, post(r, "secret", "t1", env(`{"start_date":"nope","end_date":"nope"}`)).Code)
	// Direct/flat body (no envelope) is also accepted and reaches parsing → 400.
	assert.Equal(t, http.StatusBadRequest, post(r, "secret", "t1", `{"start_date":"nope","end_date":"nope"}`).Code)
}

func TestRedactUserBreakdown(t *testing.T) {
	m := &Metrics{Breakdowns: map[string][]GroupRow{"user": {{ID: "u1"}}, "model": {{ID: "m"}}}}
	redactUserBreakdown(m, false)
	assert.Empty(t, m.Breakdowns["user"])
	assert.Len(t, m.Breakdowns["model"], 1)

	m = &Metrics{Breakdowns: map[string][]GroupRow{"user": {{ID: "u1"}}}}
	redactUserBreakdown(m, true)
	assert.Len(t, m.Breakdowns["user"], 1)
}

func TestScopeToCaller(t *testing.T) {
	for _, tc := range []struct {
		name, asked, caller string
		viewer              bool
		want                string
		ok                  bool
	}{
		{"admin, all users", "", "me", true, "", true},
		{"admin, someone else", "bob", "me", true, "bob", true},
		{"non-admin, no filter → own rows", "", "me", false, "me", true},
		{"non-admin, own rows", "me", "me", false, "me", true},
		{"non-admin, someone else", "bob", "me", false, "", false},
		{"non-admin without caller id", "", "", false, "", false},
	} {
		got, ok := scopeToCaller(tc.asked, tc.caller, tc.viewer)
		assert.Equal(t, tc.ok, ok, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestAggregate_ScopesNonAdminToCaller(t *testing.T) {
	r := newRouter("secret")
	call := func(roles, userID string) int {
		req := httptest.NewRequest(http.MethodPost, "/rpc/usage/aggregate", strings.NewReader(`{"start_date":"nope","end_date":"nope"}`))
		req.Header.Set("X-ACTION-TOKEN", "secret")
		req.Header.Set("x-tenant-id", "t1")
		req.Header.Set("x-user-roles", roles)
		if userID != "" {
			req.Header.Set("x-user-id", userID)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	// A non-admin with no caller id has nothing to scope to → 403 before any query.
	assert.Equal(t, http.StatusForbidden, call("account_admin", ""))
	// With a caller id the scope check passes and the request reaches date parsing (400).
	assert.Equal(t, http.StatusBadRequest, call("account_admin", "u1"))
	assert.Equal(t, http.StatusBadRequest, call("tenant_admin", ""))
}

// A model recorded under two providers (here a vLLM model plus /v1 rejections logged under
// openai) is one Models row with combined totals; the provider breakdown keeps both.
func TestRollUp_OneRowPerModel(t *testing.T) {
	m := &Metrics{Breakdowns: map[string][]GroupRow{}}
	rollUp(m, []pmRow{
		{Provider: "vllm", Model: "Qwen/Qwen3.6-35B-A3B-FP8", Requests: 577, Input: 6_500_000, Output: 658_400, CacheRead: 650_000, LatencySum: 10_443_700, Cost: 3.281},
		{Provider: "openai", Model: "Qwen/Qwen3.6-35B-A3B-FP8", Requests: 63, LatencySum: 63},
		{Provider: "openai", Model: "gpt-5", Requests: 10, Input: 100, LatencySum: 20_000, Cost: 0.5},
		{Provider: "anthropic", Model: "claude-haiku-4-5", Requests: 10, LatencySum: 20_000},
	})

	models := m.Breakdowns["model"]
	assert.Len(t, models, 3)
	assert.Equal(t, GroupRow{
		Key: "Qwen/Qwen3.6-35B-A3B-FP8", CostUsd: 3.281, Requests: 640, InputTokens: 6_500_000, OutputTokens: 658_400,
		CachedInputTokens: 650_000, CacheHitRatePct: cacheHitPct(650_000, 6_500_000),
		AvgLatencySeconds: avgLatencySeconds(10_443_763, 640),
	}, models[0])
	assert.Equal(t, []string{"claude-haiku-4-5", "gpt-5"}, []string{models[1].Key, models[2].Key}, "equal counts sort by name")

	providers := map[string]int64{}
	for _, p := range m.Breakdowns["provider"] {
		providers[p.Key] = p.Requests
	}
	assert.Equal(t, map[string]int64{"vllm": 577, "openai": 73, "anthropic": 10}, providers)
	assert.Equal(t, int64(660), m.Totals.TotalRequests)
}

// #40446: $0 requests with tokens roll up as unpriced per model, so the Models tab can say
// "No price" instead of a free-looking $0.000; a priced model reports none.
func TestRollUp_CountsUnpricedRequests(t *testing.T) {
	m := &Metrics{Breakdowns: map[string][]GroupRow{}}
	rollUp(m, []pmRow{
		{Provider: "vllm", Model: "Qwen/Qwen3.6-35B-A3B-FP8", Requests: 229, Input: 3_100_000, Output: 351_200, Unpriced: 229},
		{Provider: "openai", Model: "Qwen/Qwen3.6-35B-A3B-FP8", Requests: 3, Unpriced: 0},
		{Provider: "googleai", Model: "gemini-3.8-flash", Requests: 9, Input: 57_700, Output: 7_000, Cost: 0.07},
	})

	unpriced := map[string]int64{}
	for _, g := range m.Breakdowns["model"] {
		unpriced[g.Key] = g.UnpricedRequests
	}
	assert.Equal(t, map[string]int64{"Qwen/Qwen3.6-35B-A3B-FP8": 229, "gemini-3.8-flash": 0}, unpriced)
}

// Each time-series point carries the input/output split, and the two add up to Tokens (#40390).
func TestFoldTimeSeries_SplitsTokens(t *testing.T) {
	d1 := time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)
	d2 := d1.AddDate(0, 0, 1)
	out := foldTimeSeries([]tsRow{
		{Bucket: d1, Requests: 40, Input: 352_200, Output: 29_127, Cost: 1.5},
		{Bucket: d2, Requests: 3, Input: 900, Output: 100, Cost: 0.01},
	})

	assert.Equal(t, []TimeSeriesRow{
		{Bucket: d1, Key: "overall", CostUsd: 1.5, Requests: 40, Tokens: 381_327, InputTokens: 352_200, OutputTokens: 29_127},
		{Bucket: d2, Key: "overall", CostUsd: 0.01, Requests: 3, Tokens: 1_000, InputTokens: 900, OutputTokens: 100},
	}, out)
}
