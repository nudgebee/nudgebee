//go:build !e2e

package tools

import (
	"encoding/json"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

func TestValidateURL_SSRFProtection(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{"loopback IPv4", "http://127.0.0.1/admin", true},
		{"loopback hostname", "http://localhost/admin", true},
		{"private 10.x", "http://10.0.0.1/secret", true},
		{"private 192.168.x", "http://192.168.1.1/", true},
		{"link-local metadata", "http://169.254.169.254/latest/meta-data/", true},
		{"unspecified 0.0.0.0", "http://0.0.0.0/", true},
		{"IPv6 loopback", "http://[::1]/", true},
		{"empty hostname", "http:///path", true},
		{"non-http scheme", "ftp://example.com/file", true},
		{"no scheme", "example.com", true},
		{"valid external https", "https://example.com/", false},
		{"valid external http", "http://example.com/", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateURL(tt.url)
			if tt.wantErr {
				assert.Error(t, err, "expected validateURL to reject %q", tt.url)
			} else {
				assert.NoError(t, err, "expected validateURL to allow %q", tt.url)
			}
		})
	}
}

// newTestToolContext creates a minimal NbToolContext for tool-level tests.
func newTestToolContext(t *testing.T, tool core.NBTool, query string) core.NbToolContext {
	t.Helper()
	sc := security.NewRequestContextForSuperAdmin()
	accountId := os.Getenv("TEST_ACCOUNT")
	if accountId == "" {
		accountId = "test-account"
	}
	return core.NewNbToolContext(sc, tool, accountId, "test-user", uuid.NewString(), uuid.NewString(), uuid.NewString(), query, []llms.MessageContent{}, "", core.NBQueryConfig{}, "")
}

// TestJinaSearch verifies that searchViaJina returns at least one result for a
// well-known query. Requires JINA_API_KEY — Jina Search returns 401 without one.
func TestJinaSearch(t *testing.T) {
	key := os.Getenv("JINA_API_KEY")
	if key == "" {
		t.Skip("Skipping: JINA_API_KEY not set (Jina Search requires an API key)")
	}
	config.Config.LlmServerJinaApiKey = key

	toolCtx := newTestToolContext(t, SearchExecuteTool{}, "kubernetes release notes")
	links, err := searchViaJina(toolCtx, "kubernetes release notes")

	require.Nil(t, err)
	require.NotEmpty(t, links, "expected at least one search result from Jina")

	for _, link := range links {
		assert.NotEmpty(t, link["url"], "each result should have a url")
	}

	t.Logf("Jina search returned %d results, first URL: %s", len(links), links[0]["url"])
}

// TestJinaCrawl verifies that crawlViaJina fetches and returns readable content
// from a known stable URL. Runs against Jina's free tier — no API key required.
// Set JINA_API_KEY to test with higher rate limits.
func TestJinaCrawl(t *testing.T) {
	if key := os.Getenv("JINA_API_KEY"); key != "" {
		config.Config.LlmServerJinaApiKey = key
	} else {
		// The free tier needs outbound network and is aggressively rate-limited
		// (HTTP 403 from CI/sandbox egress), so gate on a key for determinism.
		t.Skip("Skipping: JINA_API_KEY not set (Jina Reader free tier is rate-limited / needs network)")
	}

	targetURL := "https://kubernetes.io/docs/concepts/overview/what-is-kubernetes/"
	toolCtx := newTestToolContext(t, CrawlExecuteTool{}, targetURL)

	resp, err := crawlViaJina(toolCtx, targetURL)

	require.Nil(t, err)
	require.NotEmpty(t, resp.Data)
	assert.Equal(t, core.NBToolResponseTypeJson, resp.Type)

	var parsed struct {
		URL     string `json:"url"`
		Content string `json:"content"`
	}
	require.Nil(t, json.Unmarshal([]byte(resp.Data), &parsed))
	assert.NotEmpty(t, parsed.Content, "crawled content should not be empty")
	assert.Greater(t, len(parsed.Content), 100, "crawled content should have meaningful length")

	t.Logf("Jina crawl returned %d chars of content for %s", len(parsed.Content), targetURL)
}

// TestJinaSearchAndCrawl is an end-to-end test: searches via Jina, takes the first
// result URL, and crawls it via Jina Reader. Validates the full search→crawl pipeline
// using only Jina — useful for verifying behaviour from cloud deployments where
// Playwright is bot-blocked but Jina is not.
// Requires JINA_API_KEY since Jina Search returns 401 without one.
func TestJinaSearchAndCrawl(t *testing.T) {
	key := os.Getenv("JINA_API_KEY")
	if key == "" {
		t.Skip("Skipping: JINA_API_KEY not set (Jina Search requires an API key)")
	}
	config.Config.LlmServerJinaApiKey = key

	query := "helm chart deployment tutorial"
	toolCtx := newTestToolContext(t, SearchExecuteTool{}, query)

	// Step 1: search
	links, err := searchViaJina(toolCtx, query)
	require.Nil(t, err, "Jina search should not fail")
	require.NotEmpty(t, links, "Jina search should return at least one result")

	firstURL := links[0]["url"]
	require.NotEmpty(t, firstURL, "first result must have a URL")
	t.Logf("Jina search: first result URL = %s", firstURL)

	// Step 2: crawl the first result
	crawlCtx := newTestToolContext(t, CrawlExecuteTool{}, firstURL)
	resp, err := crawlViaJina(crawlCtx, firstURL)
	require.Nil(t, err, "Jina crawl of first search result should not fail")
	require.NotEmpty(t, resp.Data)

	var parsed struct {
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(resp.Data), &parsed) == nil {
		t.Logf("Jina crawl: got %d chars of content from %s", len(parsed.Content), firstURL)
	}
}

func TestSearchExecuteTool(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires a configured web-search provider and outbound network; set TEST_ACCOUNT to run")
	}

	tool := SearchExecuteTool{}
	sc := security.NewRequestContextForSuperAdmin()

	testCases :=
		[]struct {
			SessionId string
			Query     string
			AccountId string
			UserId    string
		}{
			{
				SessionId: "ut-prom-chain-1",
				Query:     `Release notes of Helm`,
				AccountId: os.Getenv("TEST_LOKICHAIN_ACCOUNT"),
				UserId:    os.Getenv("TEST_LOKICHAIN_USER"),
			},
		}
	for _, tc := range testCases {

		ntc := core.NewNbToolContext(sc, tool, tc.AccountId, tc.UserId, uuid.NewString(), uuid.NewString(), uuid.NewString(), tc.Query, []llms.MessageContent{}, "", core.NBQueryConfig{}, "")
		resp, err := tool.Call(ntc, core.NBToolCallRequest{
			Command: tc.Query,
		})
		assert.Nil(t, err)
		assert.NotNil(t, resp)
	}
}

func TestSearchExecuteTool2(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires a configured web-search provider and outbound network; set TEST_ACCOUNT to run")
	}

	tool := SearchExecuteTool{}
	sc := security.NewRequestContextForSuperAdmin()

	testCases :=
		[]struct {
			SessionId string
			Query     string
			AccountId string
			UserId    string
		}{
			{
				SessionId: "ut-prom-chain-1",
				Query:     `Release notes of Helm`,
				AccountId: os.Getenv("TEST_LOKICHAIN_ACCOUNT"),
				UserId:    os.Getenv("TEST_LOKICHAIN_USER"),
			},
		}
	for _, tc := range testCases {

		ntc := core.NewNbToolContext(sc, tool, tc.AccountId, tc.UserId, uuid.NewString(), uuid.NewString(), uuid.NewString(), tc.Query, []llms.MessageContent{}, "", core.NBQueryConfig{}, "")
		resp, err := tool.Call(ntc, core.NBToolCallRequest{
			Command: tc.Query,
		})
		assert.Nil(t, err)
		assert.NotNil(t, resp)
	}
}

func TestCrawlExecuteTool(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires outbound network for crawling; set TEST_ACCOUNT to run")
	}

	tool := CrawlExecuteTool{}
	sc := security.NewRequestContextForSuperAdmin()

	testCases :=
		[]struct {
			SessionId string
			Query     string
			AccountId string
			UserId    string
		}{
			{
				SessionId: "ut-prom-chain-1",
				AccountId: os.Getenv("TEST_ESCHAIN_ACCOUNT"),
				UserId:    os.Getenv("TEST_K8SCHAIN_USER"),
				Query:     `https://hub.docker.com/_/redis/tags`,
			},
		}
	for _, tc := range testCases {

		ntc := core.NewNbToolContext(sc, tool, tc.AccountId, tc.UserId, uuid.NewString(), uuid.NewString(), uuid.NewString(), tc.Query, []llms.MessageContent{}, "", core.NBQueryConfig{}, "")
		resp, err := tool.Call(ntc, core.NBToolCallRequest{
			Command: tc.Query,
		})
		t.Error(resp.Data)
		assert.Nil(t, err)
		assert.NotNil(t, resp)
	}
}

func TestCrawlExecuteTool2(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("requires outbound network for crawling; set TEST_ACCOUNT to run")
	}

	tool := CrawlExecuteTool{}
	sc := security.NewRequestContextForSuperAdmin()

	testCases :=
		[]struct {
			SessionId string
			Query     string
			AccountId string
			UserId    string
		}{
			{
				SessionId: "ut-prom-chain-1",
				AccountId: os.Getenv("TEST_ESCHAIN_ACCOUNT"),
				UserId:    os.Getenv("TEST_K8SCHAIN_USER"),
				Query:     `https://hub.docker.com/r/arm32v6/redis/`,
			},
		}
	for _, tc := range testCases {

		ntc := core.NewNbToolContext(sc, tool, tc.AccountId, tc.UserId, uuid.NewString(), uuid.NewString(), uuid.NewString(), tc.Query, []llms.MessageContent{}, "", core.NBQueryConfig{}, "")
		resp, err := tool.Call(ntc, core.NBToolCallRequest{
			Command: tc.Query,
		})
		t.Error(resp.Data)
		assert.Nil(t, err)
		assert.NotNil(t, resp)
	}
}
func TestCapWebSearchLinks(t *testing.T) {
	links := func(n int) []map[string]string {
		out := make([]map[string]string, n)
		for i := range out {
			out[i] = map[string]string{"url": "https://example.test/" + string(rune('a'+i))}
		}
		return out
	}

	t.Run("under the cap is unchanged", func(t *testing.T) {
		assert.Equal(t, links(3), capWebSearchLinks(links(3), 5))
	})

	t.Run("over the cap keeps the top links and says how many matched", func(t *testing.T) {
		got := capWebSearchLinks(links(8), 5)
		assert.Len(t, got, 6)
		assert.Equal(t, links(5), got[:5])
		assert.Equal(t, "Showing the top 5 of 8 results. Refine the query to find others.", got[5]["note"])
	})
}
