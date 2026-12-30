package tools

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// Confluence auth types, mirroring the api-server integration schema
// (api-server/services/integrations/confluence.go). The type determines both
// the credential shape and the REST API base path: Cloud serves the API under
// /wiki and authenticates with Basic, while Data Center serves it at the
// instance root and issues personal access tokens as bearer tokens.
//
// api-server and llm-server are separate Go modules, so these helpers are
// duplicated rather than shared. Any change here must be mirrored there.
const (
	confluenceAuthCloudAPIToken      = "cloud_api_token"
	confluenceAuthDataCenterPAT      = "datacenter_pat"
	confluenceAuthDataCenterPassword = "datacenter_password"
)

// confluenceAuthType normalises the stored auth_type. Integrations created
// before Data Center support have no auth_type row, so an empty value must
// resolve to Cloud + Basic — which is what they already do.
func confluenceAuthType(v string) string {
	switch strings.TrimSpace(v) {
	case confluenceAuthDataCenterPAT:
		return confluenceAuthDataCenterPAT
	case confluenceAuthDataCenterPassword:
		return confluenceAuthDataCenterPassword
	default:
		return confluenceAuthCloudAPIToken
	}
}

func confluenceIsCloud(mode string) bool {
	return confluenceAuthType(mode) == confluenceAuthCloudAPIToken
}

// confluenceAPIBase returns the REST API root for a host. Cloud serves it under
// /wiki; Data Center serves it directly beneath whatever context path the
// instance is deployed at, so the host is used verbatim.
func confluenceAPIBase(host, mode string) string {
	base := strings.TrimRight(strings.TrimSpace(host), "/")
	if !confluenceIsCloud(mode) {
		return base + "/rest/api"
	}
	base = strings.TrimSuffix(base, "/wiki")
	return base + "/wiki/rest/api"
}

// confluencePageRequest is the request that reads one page's rendered body: by ID, or by space and title when pageID is
// empty, which answers with a results list. Atlassian is removing the v1 content endpoints from Cloud (HTTP 410), so
// Cloud reads a page from v2. The v1 CQL search stays, and v2 cannot find a page by title and render it in one request.
func confluencePageRequest(host, mode, pageID, space, title string) (string, map[string]string) {
	v1 := confluenceAPIBase(host, mode)
	switch {
	case pageID != "" && confluenceIsCloud(mode):
		return strings.TrimSuffix(v1, "/rest/api") + "/api/v2/pages/" + pageID, map[string]string{"body-format": "view"}
	case pageID != "":
		return v1 + "/content/" + pageID, map[string]string{"expand": "body.view"}
	case confluenceIsCloud(mode):
		quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
		cql := fmt.Sprintf(`type=page AND space="%s" AND title="%s"`, quote.Replace(space), quote.Replace(title))
		return v1 + "/content/search", map[string]string{"cql": cql, "expand": "body.view", "limit": "1"}
	default:
		return v1 + "/content", map[string]string{"spaceKey": space, "title": title, "expand": "body.view", "limit": "1"}
	}
}

// confluenceSiteBase is the browser-facing base URL. Only used as a fallback
// when a Confluence response omits _links.base.
func confluenceSiteBase(host, mode string) string {
	base := strings.TrimRight(strings.TrimSpace(host), "/")
	if !confluenceIsCloud(mode) {
		return base
	}
	base = strings.TrimSuffix(base, "/wiki")
	return base + "/wiki"
}

// confluenceAuthHeader builds the Authorization header value. Data Center
// personal access tokens are bearer tokens; every other type is HTTP Basic.
func confluenceAuthHeader(mode, username, token string) string {
	if confluenceAuthType(mode) == confluenceAuthDataCenterPAT {
		return "Bearer " + token
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+token))
}

// confluencePageURL builds an absolute page URL from a Confluence _links block.
// Confluence reports its own base URL in every response, which is already
// correct for Cloud (where it includes /wiki) and for Data Center served under
// a context path — both of which we would otherwise have to reconstruct.
// fallbackBase is used only when the response omits _links.base.
func confluencePageURL(linksBase, webui, fallbackBase string) string {
	if webui == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(linksBase), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(fallbackBase), "/")
	}
	return base + webui
}

// confluenceConfigComplete reports whether an integration config carries every
// credential its auth mode needs. Personal access tokens have no username, so
// requiring one would reject every Data Center PAT configuration.
func confluenceConfigComplete(config map[string]string) bool {
	if config["host"] == "" || config["token"] == "" {
		return false
	}
	if confluenceAuthType(config["auth_type"]) == confluenceAuthDataCenterPAT {
		return true
	}
	return config["username"] != ""
}

// confluenceScopeCQL narrows a live search to what the RAG scraper indexes for
// the same integration: the configured space, and the configured page trees.
// CQL's ancestor operator excludes the root page itself, hence the id clause.
// page_trees holds only numeric IDs (api-server resolves URLs at save); anything
// else is dropped rather than interpolated into the query.
func confluenceScopeCQL(namespace, pageTrees string) string {
	var clauses []string
	if key := strings.TrimSpace(namespace); key != "" {
		clauses = append(clauses, fmt.Sprintf(`space="%s"`, strings.ReplaceAll(key, `"`, `\"`)))
	}
	var ids []string
	for _, entry := range strings.Split(pageTrees, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" && strings.Trim(entry, "0123456789") == "" {
			ids = append(ids, entry)
		}
	}
	if len(ids) > 0 {
		list := strings.Join(ids, ",")
		clauses = append(clauses, fmt.Sprintf("(ancestor in (%s) OR id in (%s))", list, list))
	}
	if len(clauses) == 0 {
		return ""
	}
	return " AND " + strings.Join(clauses, " AND ")
}
