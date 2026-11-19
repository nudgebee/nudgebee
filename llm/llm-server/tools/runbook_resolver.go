package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"nudgebee/llm/common"
)

// Runbook resolution turns a `runbook_url` alert label into runbook *content*
// for the automatic event-RCA prompt. Prometheus/Alertmanager and NewRelic
// alerts carry this label (see api-server prometheus_alertmanager_wehbook.go /
// newrelic_webhook.go); historically the analyzer only consulted the manual
// `knowledge_base` DB table keyed on the aggregation key, so the runbook the
// operator actually attached to the alert never reached RCA. ResolveRunbook
// closes that gap with three source routes chosen by the URL shape.
const (
	// runbookFetchTimeout bounds the synchronous fetch on the RCA prompt-build
	// path — a slow runbook host must not stall event analysis. On timeout the
	// caller falls back to the DB knowledge_base.
	runbookFetchTimeout = 10 * time.Second
	// runbookMaxReadBytes caps how much of the response body we read before
	// stripping, guarding against a pathologically large page.
	runbookMaxReadBytes = 512 * 1024
	// runbookMaxContentChars caps the stripped text injected into the prompt so
	// a long runbook can't blow the token budget.
	runbookMaxContentChars = 8000
)

var (
	// Confluence Cloud page URLs embed the numeric page id after /pages/
	// (…/wiki/spaces/SPACE/pages/12345/Title) or as a ?pageId= query param.
	confluencePageIDRe = regexp.MustCompile(`/pages/(\d+)`)
	confluencePageQPRe = regexp.MustCompile(`[?&]pageId=(\d+)`)
	// Data Center / Server "pretty" links name the page by space key and title
	// (…/display/SPACE/Page+Title) and carry no numeric id.
	confluenceDisplayRe = regexp.MustCompile(`/display/([^/?#]+)/([^/?#]+)`)
	// runbookTextURLRe finds links written into free text such as an alert
	// description.
	runbookTextURLRe = regexp.MustCompile(`https?://[^\s<>"'\x60)\]]+`)
	// ServiceNow KB deep links carry the article number (KB0010001) or the
	// record sys_id in a query param.
	serviceNowNumberRe = regexp.MustCompile(`(?i)(?:sysparm_article|number)=(KB\d+)`)
	serviceNowSysIDRe  = regexp.MustCompile(`(?i)(?:sys_id|kb)=([0-9a-f]{32})`)
	// HTML cleanup for fetched runbook bodies.
	runbookScriptStyleRe = regexp.MustCompile(`(?is)<(script|style)\b[^>]*>.*?</(script|style)>`)
	runbookHTMLTagRe     = regexp.MustCompile(`(?s)<[^>]+>`)
	runbookBlankLinesRe  = regexp.MustCompile(`\n[ \t]*\n(?:[ \t]*\n)+`)
	runbookTitleRe       = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

// RunbookRef is a resolved runbook: its cleaned body plus the metadata needed
// to cite it back to the user (title, source URL, and which integration served
// it). Source is one of "confluence", "servicenow", "public".
type RunbookRef struct {
	Text   string
	Title  string
	URL    string
	Source string
	// Err is set instead of Text when a link the alert names could not be read,
	// so the RCA can say so rather than silently skipping it.
	Err string
}

// maxDescriptionRunbookLinks bounds how many links from an alert description are
// tried, so a description full of links can't fan out into many fetches.
const maxDescriptionRunbookLinks = 3

// runbookMarkerRe matches the word that introduces a runbook link ("runbook:
// https://…"), looked for in the text just before a URL.
var runbookMarkerRe = regexp.MustCompile(`(?i)runbook`)

// runbookCandidates returns the distinct links in text that name a Confluence
// page or a ServiceNow article, those written after a "runbook" marker first,
// capped at maxDescriptionRunbookLinks. Dashboard links and bare Jira links carry
// no page reference and are not candidates.
func runbookCandidates(text string) []string {
	var marked, other []string
	seen := map[string]bool{}
	for _, loc := range runbookTextURLRe.FindAllStringIndex(text, -1) {
		raw := strings.TrimRight(text[loc[0]:loc[1]], ".,;:!?")
		if seen[raw] {
			continue
		}
		seen[raw] = true
		hasServiceNowRef := serviceNowNumberRe.MatchString(raw) || serviceNowSysIDRe.MatchString(raw)
		if !confluenceHasPageRef(raw) && !hasServiceNowRef {
			continue
		}
		before := text[:loc[0]]
		if len(before) > 30 {
			before = before[len(before)-30:]
		}
		if runbookMarkerRe.MatchString(before) {
			marked = append(marked, raw)
		} else {
			other = append(other, raw)
		}
	}
	all := append(marked, other...)
	if len(all) > maxDescriptionRunbookLinks {
		all = all[:maxDescriptionRunbookLinks]
	}
	return all
}

// ResolveRunbookFromText resolves a runbook link written into free text (the
// alert description). It returns the first candidate link that resolves. If
// there are candidates and none resolves it returns a ref carrying Err for the
// first one, including when the account has no integration that could read it,
// so the RCA reports the link rather than skipping it. It returns nil when the
// text has no candidate link.
func ResolveRunbookFromText(accountId, text string) *RunbookRef {
	var firstFailure *RunbookRef
	for _, raw := range runbookCandidates(text) {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			continue
		}
		var failure string
		if resolveRunbookSource(accountId, strings.ToLower(u.Hostname()), u.Path, raw) == "public" {
			failure = "no Confluence or ServiceNow integration is configured for " + u.Hostname()
		} else if ref, err := ResolveRunbook(accountId, raw); err == nil {
			return &ref
		} else {
			failure = runbookErrReason(err)
		}
		if firstFailure == nil {
			firstFailure = &RunbookRef{URL: raw, Err: failure}
		}
	}
	return firstFailure
}

// RunbookFailure builds the ref that reports a runbook link that could not be
// read.
func RunbookFailure(rawURL string, err error) *RunbookRef {
	return &RunbookRef{URL: rawURL, Err: runbookErrReason(err)}
}

// runbookErrReason is the short, user-facing reason a runbook could not be
// read. It is shown in the RCA, so it is sanitized and capped.
func runbookErrReason(err error) string {
	return truncateForError(common.SanitizeErrorMessage(err.Error()), 200)
}

// runbookStatusReason names an HTTP failure from an integration API in words,
// without echoing the response body (which can be a login page or a stack
// trace) into the RCA.
func runbookStatusReason(code int) string {
	switch code {
	case http.StatusUnauthorized:
		return "the integration credentials were rejected (401)"
	case http.StatusForbidden:
		return "the integration is not allowed to read the page (403)"
	case http.StatusNotFound:
		return "the page was not found (404)"
	default:
		return fmt.Sprintf("the server answered %d", code)
	}
}

// ResolveRunbook fetches runbook content for rawURL, authenticating against the
// account's Confluence or ServiceNow integration when the URL points at one and
// falling back to an unauthenticated GET for public runbooks. It returns the
// cleaned, length-capped body plus citation metadata, or (zero, err) on any
// failure so the caller can fall back to the DB knowledge_base. It never panics
// and never blocks longer than runbookFetchTimeout on the network.
func ResolveRunbook(accountId, rawURL string) (RunbookRef, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return RunbookRef{}, fmt.Errorf("runbook: empty url")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: parse url %q: %w", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return RunbookRef{}, fmt.Errorf("runbook: unsupported url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return RunbookRef{}, fmt.Errorf("runbook: empty host in url %q", rawURL)
	}
	switch resolveRunbookSource(accountId, strings.ToLower(u.Hostname()), u.Path, rawURL) {
	case "confluence":
		return fetchConfluenceRunbook(accountId, rawURL)
	case "servicenow":
		return fetchServiceNowRunbook(accountId, rawURL)
	default:
		return fetchPublicRunbook(rawURL)
	}
}

// classifyRunbookSource decides which fetch path a runbook_url takes. It routes
// to an integration only when the URL is unambiguously that integration: an
// Atlassian host, or a generic /wiki/ path that actually carries a Confluence
// page id (likewise a ServiceNow host, or a servicenow path carrying an article
// ref). Public wikis/blogs that merely contain "/wiki/" or "servicenow" in the
// URL stay on the public path instead of failing against an integration that
// can't resolve them.
func classifyRunbookSource(host, path, rawURL string) string {
	if strings.Contains(host, "atlassian.net") || (strings.Contains(path, "/wiki/") && confluenceHasPageRef(rawURL)) {
		return "confluence"
	}
	hasServiceNowRef := serviceNowNumberRe.MatchString(rawURL) || serviceNowSysIDRe.MatchString(rawURL)
	if strings.Contains(host, "service-now.com") || (strings.Contains(host, "servicenow") && hasServiceNowRef) {
		return "servicenow"
	}
	return "public"
}

func confluenceHasPageRef(rawURL string) bool {
	return confluencePageIDRe.MatchString(rawURL) || confluencePageQPRe.MatchString(rawURL) || confluenceDisplayRe.MatchString(rawURL)
}

// resolveRunbookSource classifies rawURL, falling back to the account's
// configured Confluence host when the URL shape alone is inconclusive. Data
// Center instances are served from arbitrary internal hostnames under arbitrary
// context paths, so the shape heuristics above can only ever recognise Cloud.
//
// The integration lookup is deliberately gated behind a page-reference check: without
// one there is nothing for fetchConfluenceRunbook to resolve, so a public
// runbook never pays for the query.
func resolveRunbookSource(accountId, host, path, rawURL string) string {
	if source := classifyRunbookSource(host, path, rawURL); source != "public" {
		return source
	}
	if !confluenceHasPageRef(rawURL) {
		return "public"
	}
	configs, err := getConfluenceIntegrationConfig(accountId)
	if err != nil {
		return "public"
	}
	configured, err := url.Parse(strings.TrimSpace(configs["host"]))
	if err != nil || configured.Hostname() == "" {
		return "public"
	}
	if strings.EqualFold(configured.Hostname(), host) {
		return "confluence"
	}
	return "public"
}

// fetchPublicRunbook fetches a public runbook page (e.g. the prometheus-operator
// runbooks) with no credentials. The runbook_url host is attacker-controllable
// (it comes straight from an alert label), so this goes through the shared
// SSRF-guarded fetcher, which blocks loopback/private/link-local/metadata
// destinations at dial time (closing the DNS-rebinding window) and restricts
// the response to text-like content types. The Confluence/ServiceNow paths do
// not need this: they fetch the account's *configured* integration host, not
// the raw URL.
func fetchPublicRunbook(rawURL string) (RunbookRef, error) {
	_, data, err := common.FetchImageSafely(context.Background(), rawURL, common.SafeFetchOptions{
		MaxSizeBytes:        runbookMaxReadBytes,
		Timeout:             runbookFetchTimeout,
		AllowedMIMEPrefixes: []string{"text/", "application/json", "application/xhtml"},
	})
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: fetch %q: %w", rawURL, err)
	}
	text := htmlToRunbookText(string(data))
	if strings.TrimSpace(text) == "" {
		return RunbookRef{}, fmt.Errorf("runbook: %q returned no text", rawURL)
	}
	return RunbookRef{Text: text, Title: htmlTitle(string(data)), URL: rawURL, Source: "public"}, nil
}

// fetchConfluenceRunbook resolves a Confluence page id from the URL and pulls
// its rendered body via the Confluence REST content API, authenticated with the
// account's Confluence integration credentials.
func fetchConfluenceRunbook(accountId, rawURL string) (RunbookRef, error) {
	pageID := ""
	if m := confluencePageIDRe.FindStringSubmatch(rawURL); m != nil {
		pageID = m[1]
	} else if m := confluencePageQPRe.FindStringSubmatch(rawURL); m != nil {
		pageID = m[1]
	}
	space, title := "", ""
	if pageID == "" {
		m := confluenceDisplayRe.FindStringSubmatch(rawURL)
		if m == nil {
			return RunbookRef{}, fmt.Errorf("runbook: no confluence page id in %q", rawURL)
		}
		var errS, errT error
		space, errS = url.QueryUnescape(m[1])
		title, errT = url.QueryUnescape(m[2])
		if errS != nil || errT != nil {
			return RunbookRef{}, fmt.Errorf("runbook: malformed confluence display url %q", rawURL)
		}
	}

	configs, err := getConfluenceIntegrationConfig(accountId)
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: confluence config: %w", err)
	}
	host := strings.TrimSuffix(configs["host"], "/")
	mode := confluenceAuthType(configs["auth_type"])
	apiBase := confluenceAPIBase(host, mode)
	apiURL := fmt.Sprintf("%s/content/%s?expand=body.view", apiBase, pageID)
	var queryParams []common.HttpOption
	if pageID == "" {
		// A display link names the page by space and title; the content search
		// returns it as a one-element results list.
		apiURL = apiBase + "/content"
		queryParams = append(queryParams, common.HttpWithQueryParams(map[string]string{
			"spaceKey": space, "title": title, "expand": "body.view", "limit": "1",
		}))
	}

	resp, err := common.HttpGet(apiURL, append(queryParams,
		common.HttpWithTimeout(runbookFetchTimeout),
		common.HttpWithHeaders(map[string]string{
			"Authorization": confluenceAuthHeader(mode, configs["username"], configs["token"]),
			"Content-Type":  "application/json",
		}))...,
	)
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: confluence GET: %w", err)
	}
	defer closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		return RunbookRef{}, fmt.Errorf("runbook: confluence: %s", runbookStatusReason(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, runbookMaxReadBytes))
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: confluence read: %w", err)
	}
	type confluenceContent struct {
		Title string `json:"title"`
		Body  struct {
			View struct {
				Value string `json:"value"`
			} `json:"view"`
		} `json:"body"`
	}
	var content confluenceContent
	if pageID == "" {
		var search struct {
			Results []confluenceContent `json:"results"`
		}
		if err := common.UnmarshalJson(body, &search); err != nil {
			return RunbookRef{}, fmt.Errorf("runbook: confluence unmarshal: %w", err)
		}
		if len(search.Results) == 0 {
			return RunbookRef{}, fmt.Errorf("runbook: confluence page %q not found in space %q", title, space)
		}
		content = search.Results[0]
	} else if err := common.UnmarshalJson(body, &content); err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: confluence unmarshal: %w", err)
	}
	text := htmlToRunbookText(content.Body.View.Value)
	if content.Title != "" {
		text = content.Title + "\n\n" + text
	}
	if strings.TrimSpace(text) == "" {
		return RunbookRef{}, fmt.Errorf("runbook: confluence page %s empty", rawURL)
	}
	return RunbookRef{Text: text, Title: content.Title, URL: rawURL, Source: "confluence"}, nil
}

// fetchServiceNowRunbook resolves a KB article number / sys_id from the URL and
// pulls the article body via the ServiceNow Table API (kb_knowledge),
// authenticated with the account's ServiceNow integration credentials.
func fetchServiceNowRunbook(accountId, rawURL string) (RunbookRef, error) {
	var query string
	if m := serviceNowNumberRe.FindStringSubmatch(rawURL); m != nil {
		query = "number=" + m[1]
	} else if m := serviceNowSysIDRe.FindStringSubmatch(rawURL); m != nil {
		query = "sys_id=" + m[1]
	} else {
		return RunbookRef{}, fmt.Errorf("runbook: no servicenow article ref in %q", rawURL)
	}

	configs, err := getServiceNowIntegrationConfig(accountId)
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow config: %w", err)
	}
	instance := strings.TrimSuffix(configs["url"], "/")
	if !strings.HasPrefix(instance, "http") {
		instance = "https://" + instance
	}
	auth := base64.StdEncoding.EncodeToString([]byte(configs["username"] + ":" + configs["password"]))
	apiURL := fmt.Sprintf("%s/api/now/table/kb_knowledge", instance)

	resp, err := common.HttpGet(apiURL,
		common.HttpWithTimeout(runbookFetchTimeout),
		common.HttpWithQueryParams(map[string]string{
			"sysparm_query":  query,
			"sysparm_fields": "number,short_description,text",
			"sysparm_limit":  "1",
		}),
		common.HttpWithHeaders(map[string]string{
			"Authorization": "Basic " + auth,
			"Accept":        "application/json",
		}),
	)
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow GET: %w", err)
	}
	defer closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow: %s", runbookStatusReason(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, runbookMaxReadBytes))
	if err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow read: %w", err)
	}
	var snResp struct {
		Result []struct {
			Number           string `json:"number"`
			ShortDescription string `json:"short_description"`
			Text             string `json:"text"`
		} `json:"result"`
	}
	if err := common.UnmarshalJson(body, &snResp); err != nil {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow unmarshal: %w", err)
	}
	if len(snResp.Result) == 0 {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow article not found for %q", query)
	}
	article := snResp.Result[0]
	text := htmlToRunbookText(article.Text)
	if article.ShortDescription != "" {
		text = article.ShortDescription + "\n\n" + text
	}
	if strings.TrimSpace(text) == "" {
		return RunbookRef{}, fmt.Errorf("runbook: servicenow article %s empty", article.Number)
	}
	return RunbookRef{Text: text, Title: article.ShortDescription, URL: rawURL, Source: "servicenow"}, nil
}

// getServiceNowIntegrationConfig mirrors getConfluenceIntegrationConfig for the
// ServiceNow integration: url / username / password, with the password
// decrypted best-effort (legacy plaintext rows fall through unchanged).
func getServiceNowIntegrationConfig(accountId string) (map[string]string, error) {
	query := `SELECT i.id, icv.name, icv.value FROM integrations i JOIN integrations_cloud_accounts ia ON i.id = ia.integration_id JOIN integration_config_values icv ON i.id = icv.integration_id WHERE i."type" = 'servicenow' AND ia.cloud_account_id = :ac_id`
	if err := sqlValidateReadOnly(query, ""); err != nil {
		return nil, err
	}

	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}

	rows, err := dbManager.Db.NamedQuery(query, map[string]any{"ac_id": accountId})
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
		if name == "password" {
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

	requiredKeys := []string{"url", "username", "password"}
	for _, config := range allconfig {
		allKeysFound := true
		for _, key := range requiredKeys {
			if _, ok := config[key]; !ok {
				allKeysFound = false
				break
			}
		}
		if allKeysFound {
			return config, nil
		}
	}
	return nil, fmt.Errorf("unable to find servicenow integration config for account: %s", accountId)
}

// htmlToRunbookText reduces an HTML (or plain-text) runbook body to prompt-safe
// text: drops script/style blocks, strips tags (which also neutralises
// prompt-injection markup like </instructions>), unescapes entities, collapses
// blank-line runs, and caps the length.
func htmlToRunbookText(s string) string {
	// Unescape entities FIRST, then strip tags. Doing it the other way round
	// lets an attacker smuggle prompt-injection markup past the tag stripper by
	// HTML-encoding it (e.g. `&lt;instructions&gt;` survives the stripper and is
	// then unescaped into a live `<instructions>` tag). Unescaping first means
	// any `<...>` an entity decodes into is caught by the tag stripper. The
	// trade-off — literal placeholders like `<name>` written as `&lt;name&gt;`
	// are also stripped — is acceptable for external content bound for a prompt.
	s = html.UnescapeString(s)
	s = runbookScriptStyleRe.ReplaceAllString(s, " ")
	s = runbookHTMLTagRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = runbookBlankLinesRe.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)
	return truncateForError(s, runbookMaxContentChars)
}

// htmlTitle extracts the <title> text from an HTML document, or "" if absent.
// Used to label public runbook pages that have no structured title field.
func htmlTitle(s string) string {
	m := runbookTitleRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(m[1]))
}

func closeBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		if err := resp.Body.Close(); err != nil {
			fmt.Printf("Error closing response body: %v\n", err)
		}
	}
}
