package core

import (
	"net/url"
	"nudgebee/llm/config"
	"path"
	"strings"
)

// ReferenceTypeStep marks a source that stands for the step that produced it. It has no
// URL: the app knows which step row each source came from and opens that step's Tool
// Details (the query, its chart and the raw response), which works for every provider
// and account type, where a page link does not.
const ReferenceTypeStep = "step"

// MetricsProviderMetadataKey names, in a metrics step's saved metadata, the store the
// step queried. The app reads the same literal to show that store's logo and name.
const MetricsProviderMetadataKey = "metrics_provider"

// MetricsQueryStepReference is the source a metrics query tool adds for the query it ran.
func MetricsQueryStepReference(query string) NBToolResponseReference {
	return NBToolResponseReference{Text: "Query step", Type: ReferenceTypeStep, Query: query}
}

func GetNudgebeeUIReferenceForClusterDetails(
	ctx NbToolContext,
	modules []string,
	text string,
	queryParameters map[string]string,
	query string,
) NBToolResponseReference {

	baseUrl := config.Config.BaseUrl
	if baseUrl == "" {
		baseUrl = "http://localhost:3000"
	}
	if !strings.HasSuffix(baseUrl, "/") {
		baseUrl = baseUrl + "/"
	}

	u, err := url.Parse(baseUrl)
	if err != nil {

		return NBToolResponseReference{}
	}

	// Build path
	u.Path = path.Join(u.Path, "kubernetes/details", ctx.AccountId)

	// Add query parameters
	q := u.Query()
	for k, v := range queryParameters {
		q.Set(k, v)
	}

	// Add `query` as a query parameter
	if query != "" {
		q.Set("query", query)
	}

	u.RawQuery = q.Encode()

	// Add fragment/hash
	if hash := strings.Join(modules, "/"); hash != "" {
		u.Fragment = hash
	}

	ref := NBToolResponseReference{
		Text:  text,
		Url:   u.String(),
		Query: query,
	}

	if query != "" {
		GenerateReferenceTitleAsync(ctx, ref, query)
	}

	return ref
}

// BuildAutomationURL returns the absolute /automation/<id>?accountId=... page URL.
// Returns "" if any input is missing; callers must then omit the link.
func BuildAutomationURL(accountId, workflowId string, extraQuery url.Values, fragment string) string {
	base := strings.TrimRight(config.Config.BaseUrl, "/")
	if base == "" || accountId == "" || workflowId == "" {
		return ""
	}
	q := url.Values{}
	for k, v := range extraQuery {
		q[k] = append([]string(nil), v...)
	}
	q.Set("accountId", accountId)
	link := base + "/automation/" + url.PathEscape(workflowId) + "?" + q.Encode()
	if fragment != "" {
		link += "#" + fragment
	}
	return link
}

func GetNudgebeeUIReference(ctx NbToolContext, page string, text string, queryParameters map[string]string, query string) NBToolResponseReference {
	url := config.Config.BaseUrl
	if url == "" {
		url = "http://localhost:3000"
	}
	if !strings.HasSuffix(url, "/") {
		url = url + "/"
	}

	url = url + page
	if len(queryParameters) > 0 {
		url = url + "?"
		for k, v := range queryParameters {
			url = url + k + "=" + v + "&"
		}
	}
	ref := NBToolResponseReference{
		Text:  text,
		Url:   url,
		Query: query,
	}

	if query != "" {
		GenerateReferenceTitleAsync(ctx, ref, query)
	}

	return ref
}
