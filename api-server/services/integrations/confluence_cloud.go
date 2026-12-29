package integrations

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// confluenceCloudAPIPath is where Cloud serves v2 of the REST API. Atlassian is removing the v1 space and content
// endpoints from Cloud one site at a time (HTTP 410), so Cloud uses v2 only. Data Center has no v2 and stays on v1.
const confluenceCloudAPIPath = "/wiki/api/v2"

func confluenceIsCloudAPI(apiBase string) bool {
	return strings.HasSuffix(apiBase, confluenceCloudAPIPath)
}

type confluenceCloudSpace struct {
	ID         string `json:"id"`
	Key        string `json:"key"`
	HomepageID string `json:"homepageId"`
}

type confluenceCloudContent struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	SpaceID string `json:"spaceId"`
	Type    string `json:"type"`
	Status  string `json:"status"`
}

var errConfluenceCloudLogin = errors.New("Confluence did not accept this login (HTTP 404). Check the email and the API token from id.atlassian.com, and that this account can open Confluence on this site")

// confluenceCloudLoginRefused recognises Cloud v2's answer to a wrong email or token, or to an account without
// Confluence access: a 404 with v2's own error body, where v1 sent 401 or 403.
func confluenceCloudLoginRefused(result *confluenceProbeResult) bool {
	if result.statusCode != http.StatusNotFound {
		return false
	}
	var body struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	return json.Unmarshal(result.body, &body) == nil && len(body.Errors) > 0 && body.Errors[0].Code != ""
}

// confluenceCloudFindSpace returns nil when the key is unknown or not visible to these credentials.
func confluenceCloudFindSpace(apiBase, authHeader, key string) (*confluenceCloudSpace, error) {
	result, err := confluenceProbeSpaces(apiBase, authHeader, key)
	if err != nil {
		return nil, fmt.Errorf("failed to look up Confluence space %q: %w", key, err)
	}
	if confluenceCloudLoginRefused(result) {
		return nil, errConfluenceCloudLogin
	}
	if result.statusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to look up Confluence space %q: Confluence returned HTTP %d", key, result.statusCode)
	}
	var list struct {
		Results []confluenceCloudSpace `json:"results"`
	}
	if err := json.Unmarshal(result.body, &list); err != nil {
		return nil, fmt.Errorf("failed to parse the Confluence space response for %q: %w", key, err)
	}
	for _, space := range list.Results {
		if strings.EqualFold(space.Key, key) {
			return &space, nil
		}
	}
	return nil, nil
}

func confluenceCloudResolvePage(apiBase, authHeader string, ref confluencePageRef) (confluencePage, error) {
	if ref.ID == "" {
		return confluenceCloudResolveTitle(apiBase, authHeader, ref)
	}
	var page confluenceCloudContent
	if err := confluenceCloudGetForPage(apiBase+"/pages/"+ref.ID, authHeader, nil, ref, &page); err != nil {
		return confluencePage{}, err
	}
	if page.ID == "" {
		return confluencePage{}, fmt.Errorf("Confluence returned no page ID for %q", ref.raw)
	}
	var space confluenceCloudSpace
	if err := confluenceCloudGetForPage(apiBase+"/spaces/"+url.PathEscape(page.SpaceID), authHeader, nil, ref, &space); err != nil {
		return confluencePage{}, err
	}
	return confluencePage{ID: page.ID, Title: page.Title, SpaceKey: space.Key}, nil
}

func confluenceCloudResolveTitle(apiBase, authHeader string, ref confluencePageRef) (confluencePage, error) {
	notFound := fmt.Errorf("no page titled %q exists in space %q, or it is not accessible to these credentials", ref.Title, ref.SpaceKey)
	space, err := confluenceCloudFindSpace(apiBase, authHeader, ref.SpaceKey)
	if err != nil {
		return confluencePage{}, err
	}
	if space == nil {
		return confluencePage{}, notFound
	}
	var list struct {
		Results []confluenceCloudContent `json:"results"`
	}
	params := map[string]string{"space-id": space.ID, "title": ref.Title, "status": "current", "limit": "1"}
	if err := confluenceCloudGetForPage(apiBase+"/pages", authHeader, params, ref, &list); err != nil {
		return confluencePage{}, err
	}
	if len(list.Results) == 0 || list.Results[0].ID == "" {
		return confluencePage{}, notFound
	}
	return confluencePage{ID: list.Results[0].ID, Title: list.Results[0].Title, SpaceKey: space.Key}, nil
}

func confluenceCloudGetForPage(fullURL, authHeader string, params map[string]string, ref confluencePageRef, out any) error {
	result, err := confluenceGet(fullURL, authHeader, params)
	if err != nil {
		return fmt.Errorf("failed to look up Confluence page %q: %w", ref.raw, err)
	}
	if err := confluencePageStatusError(result.statusCode, ref); err != nil {
		return err
	}
	if err := json.Unmarshal(result.body, out); err != nil {
		return fmt.Errorf("failed to parse the Confluence response for page %q: %w", ref.raw, err)
	}
	return nil
}

// confluenceLoadAncestors fills in Ancestors, which v2 serves separately from the page. On Data Center they already
// came with the page.
func confluenceLoadAncestors(apiBase, authHeader string, pages []confluencePage) error {
	if !confluenceIsCloudAPI(apiBase) {
		return nil
	}
	for i := range pages {
		var list struct {
			Results []confluenceCloudContent `json:"results"`
		}
		ref := confluencePageRef{ID: pages[i].ID, raw: pages[i].ID}
		if err := confluenceCloudGetForPage(apiBase+"/pages/"+pages[i].ID+"/ancestors", authHeader, map[string]string{"limit": "250"}, ref, &list); err != nil {
			return err
		}
		pages[i].Ancestors = nil
		for _, ancestor := range list.Results {
			pages[i].Ancestors = append(pages[i].Ancestors, ancestor.ID)
		}
	}
	return nil
}

func confluenceCloudListTopLevelPages(apiBase, authHeader, spaceKey string) ([]confluencePage, error) {
	space, err := confluenceCloudFindSpace(apiBase, authHeader, spaceKey)
	if err != nil {
		return nil, err
	}
	if space == nil {
		return nil, fmt.Errorf("Confluence space %q does not exist or is not accessible to these credentials", spaceKey)
	}
	if space.HomepageID == "" {
		return nil, fmt.Errorf("Confluence space %q has no homepage to list pages from", spaceKey)
	}
	ref := confluencePageRef{ID: space.HomepageID, raw: space.HomepageID}
	var homepage confluenceCloudContent
	if err := confluenceCloudGetForPage(apiBase+"/pages/"+space.HomepageID, authHeader, nil, ref, &homepage); err != nil {
		return nil, err
	}
	var children struct {
		Results []confluenceCloudContent `json:"results"`
	}
	if err := confluenceCloudGetForPage(apiBase+"/pages/"+space.HomepageID+"/direct-children", authHeader, map[string]string{"limit": "200"}, ref, &children); err != nil {
		return nil, err
	}
	pages := []confluencePage{{ID: homepage.ID, Title: homepage.Title, SpaceKey: spaceKey}}
	for _, child := range children.Results {
		// Folders, whiteboards and databases sit beside pages here; only pages are indexed.
		if child.Type == "page" && child.Status == "current" {
			pages = append(pages, confluencePage{ID: child.ID, Title: child.Title, SpaceKey: spaceKey})
		}
	}
	return pages, nil
}
