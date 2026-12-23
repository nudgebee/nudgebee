package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfluenceAPIBase(t *testing.T) {
	cases := []struct {
		name string
		host string
		mode string
		want string
	}{
		{"cloud bare host", "https://acme.atlassian.net", confluenceAuthCloudAPIToken, "https://acme.atlassian.net/wiki/rest/api"},
		{"cloud host already carries /wiki", "https://acme.atlassian.net/wiki", confluenceAuthCloudAPIToken, "https://acme.atlassian.net/wiki/rest/api"},
		{"absent mode is cloud", "https://acme.atlassian.net", "", "https://acme.atlassian.net/wiki/rest/api"},
		{"dc pat", "https://wiki.acme.internal", confluenceAuthDataCenterPAT, "https://wiki.acme.internal/rest/api"},
		{"dc basic", "https://wiki.acme.internal", confluenceAuthDataCenterPassword, "https://wiki.acme.internal/rest/api"},
		{"dc context path", "https://wiki.acme.internal/confluence/", confluenceAuthDataCenterPAT, "https://wiki.acme.internal/confluence/rest/api"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, confluenceAPIBase(c.host, c.mode))
		})
	}
}

func TestConfluenceSiteBase(t *testing.T) {
	assert.Equal(t, "https://acme.atlassian.net/wiki", confluenceSiteBase("https://acme.atlassian.net", confluenceAuthCloudAPIToken))
	assert.Equal(t, "https://acme.atlassian.net/wiki", confluenceSiteBase("https://acme.atlassian.net/wiki/", confluenceAuthCloudAPIToken))
	assert.Equal(t, "https://wiki.acme.internal", confluenceSiteBase("https://wiki.acme.internal", confluenceAuthDataCenterPAT))
	assert.Equal(t, "https://wiki.acme.internal/confluence", confluenceSiteBase("https://wiki.acme.internal/confluence", confluenceAuthDataCenterPassword))
}

func TestConfluenceAuthHeader(t *testing.T) {
	const wantBasic = "Basic bWVAYWNtZS5jb206dG9r" // base64("me@acme.com:tok")

	assert.Equal(t, wantBasic, confluenceAuthHeader(confluenceAuthCloudAPIToken, "me@acme.com", "tok"))
	assert.Equal(t, wantBasic, confluenceAuthHeader(confluenceAuthDataCenterPassword, "me@acme.com", "tok"))
	assert.Equal(t, wantBasic, confluenceAuthHeader("", "me@acme.com", "tok"))
	assert.Equal(t, "Bearer tok", confluenceAuthHeader(confluenceAuthDataCenterPAT, "", "tok"))
}

func TestConfluencePageURL(t *testing.T) {
	// Confluence reports its own base URL, which already accounts for Cloud's
	// /wiki prefix and any Data Center context path.
	assert.Equal(t,
		"https://acme.atlassian.net/wiki/spaces/ENG/pages/123/Runbook",
		confluencePageURL("https://acme.atlassian.net/wiki", "/spaces/ENG/pages/123/Runbook", "https://ignored"))

	assert.Equal(t,
		"https://wiki.acme.internal/confluence/display/ENG/Runbook",
		confluencePageURL("https://wiki.acme.internal/confluence/", "/display/ENG/Runbook", "https://ignored"))

	// Falls back only when the response omits _links.base.
	assert.Equal(t,
		"https://wiki.acme.internal/display/ENG/Runbook",
		confluencePageURL("", "/display/ENG/Runbook", "https://wiki.acme.internal/"))

	assert.Equal(t, "", confluencePageURL("https://acme.atlassian.net/wiki", "", "https://fallback"))
}

func TestConfluenceConfigComplete(t *testing.T) {
	// A personal access token carries its own identity, so requiring a username
	// would reject every Data Center PAT configuration.
	assert.True(t, confluenceConfigComplete(map[string]string{
		"auth_type": confluenceAuthDataCenterPAT,
		"host":      "https://wiki.acme.internal",
		"token":     "pat",
	}))

	assert.False(t, confluenceConfigComplete(map[string]string{
		"auth_type": confluenceAuthDataCenterPassword,
		"host":      "https://wiki.acme.internal",
		"token":     "pw",
	}))

	// Legacy rows have no auth_type and must keep validating as Cloud + Basic.
	assert.True(t, confluenceConfigComplete(map[string]string{
		"host":     "https://acme.atlassian.net",
		"username": "me@acme.com",
		"token":    "tok",
	}))

	assert.False(t, confluenceConfigComplete(map[string]string{
		"auth_type": confluenceAuthDataCenterPAT,
		"host":      "https://wiki.acme.internal",
	}))
}

func TestConfluenceScopeCQL(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		pageTrees string
		want      string
	}{
		{name: "no scope", want: ""},
		{name: "space only", namespace: " SRE ", want: ` AND space="SRE"`},
		{name: "trees only", pageTrees: "100, 200", want: " AND (ancestor in (100,200) OR id in (100,200))"},
		{name: "space and trees", namespace: "SRE", pageTrees: "100", want: ` AND space="SRE" AND (ancestor in (100) OR id in (100))`},
		{name: "non-numeric entries are dropped", pageTrees: `100,https://x/pages/5/t,7 OR 1=1`, want: " AND (ancestor in (100) OR id in (100))"},
		{name: "quotes in space key are escaped", namespace: `A"B`, want: ` AND space="A\"B"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, confluenceScopeCQL(tc.namespace, tc.pageTrees))
		})
	}
}

func TestConfluencePageRequest(t *testing.T) {
	const cloud, dc = "https://acme.atlassian.net", "https://wiki.acme.internal/confluence"
	cases := []struct {
		name, host, mode, pageID, space, title string
		wantURL                                string
		wantParams                             map[string]string
	}{
		{name: "cloud by id uses v2", host: cloud, mode: confluenceAuthCloudAPIToken, pageID: "42",
			wantURL: cloud + "/wiki/api/v2/pages/42", wantParams: map[string]string{"body-format": "view"}},
		{name: "cloud by title uses CQL search", host: cloud + "/wiki", mode: "", space: "OPS", title: `Say "hi" \o/`,
			wantURL: cloud + "/wiki/rest/api/content/search",
			wantParams: map[string]string{"expand": "body.view", "limit": "1",
				"cql": `type=page AND space="OPS" AND title="Say \"hi\" \\o/"`}},
		{name: "dc by id stays on v1", host: dc, mode: confluenceAuthDataCenterPAT, pageID: "42",
			wantURL: dc + "/rest/api/content/42", wantParams: map[string]string{"expand": "body.view"}},
		{name: "dc by title stays on v1", host: dc, mode: confluenceAuthDataCenterPassword, space: "OPS", title: "Restart",
			wantURL:    dc + "/rest/api/content",
			wantParams: map[string]string{"spaceKey": "OPS", "title": "Restart", "expand": "body.view", "limit": "1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotURL, gotParams := confluencePageRequest(c.host, c.mode, c.pageID, c.space, c.title)
			assert.Equal(t, c.wantURL, gotURL)
			assert.Equal(t, c.wantParams, gotParams)
		})
	}
}
