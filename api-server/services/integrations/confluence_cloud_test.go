package integrations

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/require"
)

// fakeConfluenceCloud is a Cloud site whose v1 endpoints are gone. Space SRE (id 10) has homepage 1, whose children are
// page 100 "Runbooks", a folder and an archived page; page 300 is beneath 100. Page 200 is in space OPS (id 20).
func fakeConfluenceCloud(t *testing.T) *httptest.Server {
	t.Helper()
	replies := map[string]string{
		"/spaces":                    `{"results":[{"id":"10","key":"SRE","homepageId":"1"}]}`,
		"/spaces?keys=SRE":           `{"results":[{"id":"10","key":"SRE","homepageId":"1"}]}`,
		"/spaces?keys=NOPE":          `{"results":[]}`,
		"/spaces/10":                 `{"id":"10","key":"SRE","homepageId":"1"}`,
		"/spaces/20":                 `{"id":"20","key":"OPS","homepageId":"2"}`,
		"/pages/1":                   `{"id":"1","title":"Site Reliability","spaceId":"10"}`,
		"/pages/100":                 `{"id":"100","title":"Runbooks","spaceId":"10"}`,
		"/pages/200":                 `{"id":"200","title":"Other","spaceId":"20"}`,
		"/pages/300":                 `{"id":"300","title":"Incident RCAs","spaceId":"10"}`,
		"/pages/400":                 `{"id":"400","title":"Loose notes","spaceId":"10"}`,
		"/pages/300/ancestors":       `{"results":[{"id":"1","type":"page"},{"id":"100","type":"page"}]}`,
		"/pages/400/ancestors":       `{"results":[{"id":"1","type":"page"}]}`,
		"/pages?space=10&t=Runbooks": `{"results":[{"id":"100","title":"Runbooks","spaceId":"10"}]}`,
		"/pages?space=10&t=Missing":  `{"results":[]}`,
		"/pages/1/direct-children": `{"results":[{"id":"100","title":"Runbooks","type":"page","status":"current"},
			{"id":"7","title":"Drafts","type":"folder","status":"current"},{"id":"8","title":"Old","type":"page","status":"archived"}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path, isV2 := strings.CutPrefix(r.URL.Path, "/wiki/api/v2")
		if !isV2 {
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"statusCode":410,"message":"This deprecated endpoint has been removed."}`))
			return
		}
		q := r.URL.Query()
		if keys := q.Get("keys"); keys != "" {
			path += "?keys=" + keys
		}
		if title := q.Get("title"); title != "" {
			path += "?space=" + q.Get("space-id") + "&t=" + title
		}
		reply, ok := replies[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			reply = `{"errors":[{"status":404,"code":"NOT_FOUND","title":"Not Found","detail":null}]}`
		}
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConfluenceCloud_ValidateConfig_WorksWithoutV1(t *testing.T) {
	srv := fakeConfluenceCloud(t)
	validate := func(extra ...core.IntegrationConfigValue) []error {
		return Confluence{}.ValidateConfig(nil, append(confluenceCfg(srv.URL, ConfluenceAuthCloudAPIToken), extra...), "")
	}

	require.Empty(t, validate())
	require.Empty(t, validate(cv("namespace", "SRE"), cv(confluencePageTreesField, "100"), cv(confluenceRCATreesField, "300")))

	for name, tc := range map[string]struct {
		extra []core.IntegrationConfigValue
		want  string
	}{
		"unknown space":           {[]core.IntegrationConfigValue{cv("namespace", "NOPE")}, `space "NOPE" does not exist`},
		"unknown page":            {[]core.IntegrationConfigValue{cv(confluencePageTreesField, "404")}, "does not exist or is not accessible"},
		"page in another space":   {[]core.IntegrationConfigValue{cv("namespace", "SRE"), cv(confluencePageTreesField, "200")}, `is in space "OPS"`},
		"rca page is not indexed": {[]core.IntegrationConfigValue{cv(confluencePageTreesField, "100"), cv(confluenceRCATreesField, "400")}, "is never indexed"},
	} {
		t.Run(name, func(t *testing.T) {
			errs := validate(tc.extra...)
			require.Len(t, errs, 1)
			require.ErrorContains(t, errs[0], tc.want)
		})
	}
}

func TestConfluenceCloud_RefusedLoginIsNotReportedAsWrongURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"status":404,"code":"NOT_FOUND","title":"Not Found","detail":null}]}`))
	}))
	defer srv.Close()

	errs := Confluence{}.ValidateConfig(nil, confluenceCfg(srv.URL, ConfluenceAuthCloudAPIToken), "")
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[0], "did not accept this login")

	// Saving resolves a pasted title URL before the connection is tested, so it must name the login too.
	values := append(confluenceCfg(srv.URL, ConfluenceAuthCloudAPIToken), cv(confluencePageTreesField, srv.URL+"/display/SRE/Runbooks"))
	require.ErrorContains(t, Confluence{}.NormalizeConfig(nil, values), "did not accept this login")

	// A Data Center login on a Cloud site still points at the authentication method.
	errs = Confluence{}.ValidateConfig(nil, confluenceCfg(srv.URL, ConfluenceAuthDataCenterPassword), "")
	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[0], "looks like Confluence Cloud")
}

func TestConfluenceCloud_PagePicker(t *testing.T) {
	srv := fakeConfluenceCloud(t)
	base := confluenceAPIBase(srv.URL, ConfluenceAuthCloudAPIToken)

	pages, err := confluenceListTopLevelPages(base, "Basic x", "SRE")
	require.NoError(t, err)
	require.Equal(t, []confluencePage{
		{ID: "1", Title: "Site Reliability", SpaceKey: "SRE"},
		{ID: "100", Title: "Runbooks", SpaceKey: "SRE"},
	}, pages, "folders and archived pages are not offered")

	page, err := confluenceResolvePage(base, "Basic x", confluencePageRef{SpaceKey: "SRE", Title: "Runbooks", raw: "url"})
	require.NoError(t, err)
	require.Equal(t, confluencePage{ID: "100", Title: "Runbooks", SpaceKey: "SRE"}, page)

	for _, ref := range []confluencePageRef{{SpaceKey: "SRE", Title: "Missing"}, {SpaceKey: "NOPE", Title: "Runbooks"}} {
		_, err = confluenceResolvePage(base, "Basic x", ref)
		require.ErrorContains(t, err, "no page titled")
	}
}
