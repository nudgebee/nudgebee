package integrations

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"nudgebee/services/integrations/promforager"
)

// ErrForagerTransportMissing is returned when a config reached through a
// forager has no transport attached: the request is refused rather than
// dialled from this process.
var ErrForagerTransportMissing = errors.New("this integration is reached through the proxy agent, but no proxy transport was attached; refusing to connect directly")

// foragerRoundTripper sends requests built against an integration's own
// base URL through the account's forager (#44486). The forager holds that
// base URL as the datasource's base_url, so only the part of the path after
// it, and the query, are sent. Requests for any other host are refused, and
// the Authorization header is dropped: the forager adds the credentials it
// holds, and none travel with the request.
type foragerRoundTripper struct {
	base *url.URL
	next http.RoundTripper
}

// newForagerRoundTripper reaches baseURL through accountID's forager datasource datasourceKey.
func newForagerRoundTripper(baseURL, accountID, datasourceKey, agentType string) (http.RoundTripper, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid base URL for the proxy agent: %q", baseURL)
	}
	if agentType == "" {
		agentType = "proxy"
	}
	return foragerRoundTripper{base: u, next: promforager.NewTransport(accountID, datasourceKey, agentType)}, nil
}

func (t foragerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, t.base.Host) || req.URL.Scheme != t.base.Scheme {
		return nil, fmt.Errorf("proxy agent: refusing a request for %s://%s; this datasource only reaches %s://%s",
			req.URL.Scheme, req.URL.Host, t.base.Scheme, t.base.Host)
	}
	// Cut on the escaped form so an encoded "/" (%2F) in a segment — a label
	// key like app.kubernetes.io/name in a tag path — stays one segment.
	relEsc, underBase := strings.CutPrefix(req.URL.EscapedPath(), t.base.EscapedPath())
	if !underBase || (relEsc != "" && !strings.HasPrefix(relEsc, "/")) {
		return nil, fmt.Errorf("proxy agent: path %q is outside the datasource's base path %q", req.URL.Path, t.base.Path)
	}
	rel, err := url.PathUnescape(relEsc)
	if err != nil {
		return nil, fmt.Errorf("proxy agent: invalid path %q: %w", relEsc, err)
	}

	out := req.Clone(req.Context())
	out.URL = &url.URL{Path: rel, RawPath: relEsc, RawQuery: req.URL.RawQuery}
	out.Header.Del("Authorization")
	out.Header.Del("Proxy-Authorization")
	return t.next.RoundTrip(out)
}
