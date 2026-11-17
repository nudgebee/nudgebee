package integrations

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeForager records what would be sent to the forager as http_request.
type fakeForager struct{ got *http.Request }

func (f *fakeForager) RoundTrip(req *http.Request) (*http.Response, error) {
	f.got = req
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

func newTestForagerRT(t *testing.T, base string) (foragerRoundTripper, *fakeForager) {
	t.Helper()
	// Same normalisation as newForagerRoundTripper.
	u, err := url.Parse(strings.TrimRight(base, "/"))
	require.NoError(t, err)
	f := &fakeForager{}
	return foragerRoundTripper{base: u, strip: []string{"Authorization", "Proxy-Authorization"}, next: f}, f
}

// The forager holds base_url, so only the path after it and the query travel;
// the credentials it holds replace any Authorization header.
func TestForagerRoundTripper_SendsRelativePathWithoutCredentials(t *testing.T) {
	rt, f := newTestForagerRT(t, "https://gw.corp.internal/tempo")
	req, _ := http.NewRequest("GET", "https://gw.corp.internal/tempo/api/search?tags=a%3Db&limit=20", nil)
	req.Header.Set("Authorization", "Bearer tk")
	req.Header.Set("X-Scope-OrgID", "team-a")

	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "/api/search?tags=a%3Db&limit=20", f.got.URL.RequestURI())
	assert.Empty(t, f.got.Header.Get("Authorization"))
	assert.Equal(t, "team-a", f.got.Header.Get("X-Scope-OrgID"), "the tenant header still travels")
	assert.Equal(t, "Bearer tk", req.Header.Get("Authorization"), "the caller's request is not mutated")
}

// An encoded slash inside a segment stays encoded: the tag path for a label
// key like app.kubernetes.io/name must reach Tempo as one segment.
func TestForagerRoundTripper_KeepsEscapedPath(t *testing.T) {
	rt, f := newTestForagerRT(t, "https://gw.corp.internal/tempo")
	req, _ := http.NewRequest("GET", "https://gw.corp.internal/tempo/api/v2/search/tag/"+url.PathEscape("resource.app.kubernetes.io/name")+"/values?q=%7B%7D", nil)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "/api/v2/search/tag/resource.app.kubernetes.io%2Fname/values?q=%7B%7D", f.got.URL.RequestURI())
}

// A base URL with no path forwards the whole path.
// A base URL saved with a trailing slash behaves like one without.
func TestForagerRoundTripper_TrailingSlashBase(t *testing.T) {
	rt, f := newTestForagerRT(t, "https://gw.corp.internal/tempo/")
	req, _ := http.NewRequest("GET", "https://gw.corp.internal/tempo/api/echo", nil)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "/api/echo", f.got.URL.RequestURI())
}

func TestForagerRoundTripper_EmptyBasePath(t *testing.T) {
	rt, f := newTestForagerRT(t, "http://tempo:3200")
	req, _ := http.NewRequest("GET", "http://tempo:3200/api/echo", nil)
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "/api/echo", f.got.URL.RequestURI())
}

func TestForagerRoundTripper_RefusesOtherTargets(t *testing.T) {
	rt, f := newTestForagerRT(t, "https://gw.corp.internal/tempo")
	for _, target := range []string{
		"https://evil.example/tempo/api/search",
		"http://gw.corp.internal/tempo/api/search",
		"https://gw.corp.internal/tempofoo/api",
		"https://gw.corp.internal/other/api",
		"https://gw.corp.internal:8443/tempo/api/search", // a second port is another target
	} {
		req, _ := http.NewRequest("GET", target, nil)
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err, target)
	}
	assert.Nil(t, f.got, "nothing reached the forager")
}

func TestNewForagerRoundTripper_RejectsBadBase(t *testing.T) {
	_, err := newForagerRoundTripper("not a url", "acc", "ds", "", nil)
	assert.Error(t, err)
}

// The headers a provider's table entry names are removed, not just
// Authorization: a credential header the server set by mistake never reaches
// the forager.
func TestForagerRoundTripper_StripsTableHeaders(t *testing.T) {
	rt, f := newTestForagerRT(t, "https://api.example.com")
	rt.strip = []string{"Authorization", "Dd-Api-Key", "Proxy-Authorization"}
	req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/api/v1/x", nil)
	req.Header.Set("DD-API-KEY", "leak")
	req.Header.Set("Authorization", "Bearer leak")
	req.Header.Set("Accept", "application/json")
	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Empty(t, f.got.Header.Get("DD-API-KEY"))
	assert.Empty(t, f.got.Header.Get("Authorization"))
	assert.Equal(t, "application/json", f.got.Header.Get("Accept"))
}

func TestForagerTransportFor_UnknownType(t *testing.T) {
	_, err := ForagerTransportFor("prometheus", "int-1", nil, "acc", "http://prom:9090")
	assert.ErrorContains(t, err, "cannot be reached through the proxy agent")
}
