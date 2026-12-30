package tools

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/knowledge"
	_ "nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/samber/lo"
	"github.com/tmc/langchaingo/schema"
)

func init() {
	core.RegisterNBToolFactory(SearchDocsToolName, func(accountId string) (core.NBTool, error) {
		return DocsAgentTool{}, nil
	})
}

const SearchDocsToolName = "search_docs"

type DocsAgentTool struct{ core.ReadOnlyTool }

func (m DocsAgentTool) Name() string {
	return SearchDocsToolName
}

func (m DocsAgentTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m DocsAgentTool) Description() string {
	return `Executes a query to search Documentations and other related sources.`
}

func (m DocsAgentTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "Search string",
			},
		},
		Required: []string{"command"},
	}
}

func (m DocsAgentTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	if withheld, ok := knowledgeWithheld(nbRequestContext); ok {
		return withheld, nil
	}
	query := strings.TrimSpace(input.Command)
	response, refs, err := searchDocumentation(nbRequestContext, query)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("searchDocs: search failed", "error", err.Error())
		return core.NBToolResponse{}, err
	}

	resp := core.NBToolResponse{
		Data: response,
		Type: core.NBToolResponseTypeText,
	}

	if len(refs) > 0 {
		resp.References = lo.Map(refs, func(ref string, _ int) core.NBToolResponseReference {
			return core.NBToolResponseReference{
				Text: ref,
				Url:  ref,
				Type: "external",
			}
		})
	}

	return resp, nil
}

func searchDocumentation(nbRequestContext core.NbToolContext, query string) (string, []string, error) {
	if strings.TrimSpace(query) == "" {
		return "", nil, fmt.Errorf("query cannot be empty")
	}

	if nbRequestContext.KnowledgePolicy == "disabled" || nbRequestContext.KnowledgePolicy == "llm_only" {
		return "No documentation found for your query. Please try a different search term.", nil, nil
	}

	var matchingDocs []schema.Document

	// Try fetching from RAG. All indexed doc sources (user KBs, Confluence,
	// ServiceNow, Nudgebee product docs) are tagged ``module="knowledge_base"``
	// in rag-server, so this one call covers every searchable source. Falls
	// back to live Confluence below when the index has zero hits.
	var refs []string
	searchCtx, traceID := knowledge.WithRetrievalTraceID(nbRequestContext.Ctx.GetContext())
	document := knowledge.QueryRAGCollection(searchCtx, nbRequestContext.UserId, nbRequestContext.AccountId, "", query, "knowledge_base", "", 3, nbRequestContext.ConversationId, nbRequestContext.MessageId, nbRequestContext.ParentAgentId, true)
	document = knowledge.JudgeKBResults(nbRequestContext.Ctx, nbRequestContext.AccountId, nbRequestContext.UserId,
		nbRequestContext.ConversationId, nbRequestContext.MessageId, query, document, traceID)
	if len(document) > 0 {
		for _, doc := range document {
			matchingDocs = append(matchingDocs, schema.Document{
				PageContent: doc.Document,
				Metadata:    doc.Metadata,
				Score:       doc.SimilarityScore,
			})
			if url, ok := doc.Metadata["url"]; ok {
				refs = append(refs, url.(string))
			}
		}
	} else if _, cfgErr := getConfluenceIntegrationConfig(nbRequestContext.AccountId); cfgErr == nil {
		// Fallback to Confluence only if the integration is configured
		wikiPages, baseUrl, err := searchConfluence(query, nbRequestContext.AccountId)
		if err != nil {
			slog.Error("Could not connect to confluence", "error", err.Error())
			return "", nil, fmt.Errorf("could not connect to Confluence, please check your integration")
		}
		if len(wikiPages.Results) == 0 {
			return "No documentation found for your query. Please try a different search term.", nil, nil
		}

		baseUrl = strings.TrimSuffix(baseUrl, "/")

		for _, doc := range wikiPages.Results {
			pageUrl := confluencePageURL(doc.Links.Base, doc.Links.WebUi, baseUrl)
			matchingDocs = append(matchingDocs, schema.Document{
				PageContent: doc.Body.View.Value,
				Metadata: map[string]any{
					"id":  doc.ID,
					"url": pageUrl,
				},
				Score: 0.0,
			})
			refs = append(refs, pageUrl)
		}
	}

	if len(matchingDocs) == 0 {
		return "No documentation found for your query. Please try a different search term.", nil, nil
	}

	matchingDocBytes, err := common.MarshalJson(matchingDocs)
	if err != nil {
		slog.Error("unable to marshal matchingDocs", "error", err.Error())
		return "", nil, fmt.Errorf("unable to match docs, please try a different search term")
	}

	return string(matchingDocBytes), refs, nil
}

type WikiPage struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  struct {
		View struct {
			Value string `json:"value"`
		}
	} `json:"body"`
	Links struct {
		Self   string `json:"self"`
		Base   string `json:"base"`
		TinyUi string `json:"tinyui"`
		EditUi string `json:"editui"`
		WebUi  string `json:"webui"`
		EditV2 string `json:"edituiv2"`
	} `json:"_links"`
}

type ConfluenceSearchResponse struct {
	Results []WikiPage `json:"results"`
	Links   struct {
		Base string `json:"base"`
	} `json:"_links"`
}

func searchConfluence(query string, accountId string) (ConfluenceSearchResponse, string, error) {
	configs, err := getConfluenceIntegrationConfig(accountId)
	if err != nil {
		return ConfluenceSearchResponse{}, "", err
	}

	host := strings.TrimSuffix(configs["host"], "/")
	mode := confluenceAuthType(configs["auth_type"])
	siteBase := confluenceSiteBase(host, mode)

	cql := fmt.Sprintf(`text~"%s"`, strings.ReplaceAll(query, `"`, `\"`)) + confluenceScopeCQL(configs["namespace"], configs["page_trees"])
	escapedCQL := strings.ReplaceAll(url.QueryEscape(cql), "+", "%20")
	searchUrl := fmt.Sprintf("%s/content/search?cql=%s&expand=body.view", confluenceAPIBase(host, mode), escapedCQL)

	req, err := http.NewRequest("GET", searchUrl, nil)
	if err != nil {
		return ConfluenceSearchResponse{}, "", fmt.Errorf("confluence: failed to build request: %w", err)
	}
	req.Header.Set("Authorization", confluenceAuthHeader(mode, configs["username"], configs["token"]))
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{
		Transport: common.HttpClient().Transport,
		Timeout:   30 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return ConfluenceSearchResponse{}, "", err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Printf("Error closing response body: %v\n", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return ConfluenceSearchResponse{}, "", fmt.Errorf("confluence API error: %s", body)
	}

	body, _ := io.ReadAll(resp.Body)
	var response ConfluenceSearchResponse
	if err := common.UnmarshalJson(body, &response); err != nil {
		return ConfluenceSearchResponse{}, "", fmt.Errorf("failed to unmarshal response: %w", err)
	}
	// Prefer the instance's own idea of its base URL; it already accounts for
	// Cloud's /wiki prefix and any Data Center context path.
	if response.Links.Base != "" {
		return response, response.Links.Base, nil
	}
	return response, siteBase, nil
}

func getConfluenceIntegrationConfig(accountId string) (map[string]string, error) {
	query := `SELECT i.id, icv.name, icv.value FROM integrations i JOIN integrations_cloud_accounts ia ON i.id = ia.integration_id JOIN integration_config_values icv ON i.id = icv.integration_id WHERE i."type" = 'confluence' AND ia.cloud_account_id = :ac_id`
	err := sqlValidateReadOnly(query, "")
	if err != nil {
		return nil, err
	}

	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}

	params := map[string]any{
		"ac_id": accountId,
	}

	rows, err := dbManager.Db.NamedQuery(query, params)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			fmt.Printf("Error closing rows: %v\n", err)
		}
	}()
	allconfig := make(map[string]map[string]string)
	for rows.Next() {
		var id, name, value string
		if err := rows.Scan(&id, &name, &value); err != nil {
			return nil, err
		}
		// The token is encrypted at rest (confluence.go schema marks it
		// IsEncrypted). Try-decrypt best-effort: legacy rows written before
		// encryption was enabled are plaintext and fail common.Decrypt's
		// hex/AES-GCM cleanly, so fall back to the raw value rather than error.
		if name == "token" {
			if dec, derr := common.Decrypt(value); derr == nil {
				value = dec
			} else {
				common.MetricsDecryptFailed("integration_config_values")
			}
		}
		if _, ok := allconfig[id]; !ok {
			allconfig[id] = make(map[string]string)
		}
		allconfig[id][name] = value
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, config := range allconfig {
		if confluenceConfigComplete(config) {
			return config, nil
		}
	}

	return nil, fmt.Errorf("unable to find confluence integration config for account: %s", accountId)
}
