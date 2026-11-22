package flow_sources

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"nudgebee/services/integrations"
)

type nerdGraphRecordingRT struct{ got *http.Request }

func (r *nerdGraphRecordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

// Through the proxy agent the NerdGraph relationship fetch goes to the
// agent's transport with no API key of ours; directly, the default doer.
func TestNerdGraphDoerFor_ViaForager(t *testing.T) {
	cfg := integrations.NewRelicConfig{APIKey: "secret", AccountID: "1", Region: "us", ViaForager: true}
	resp, err := nerdGraphDoerFor(cfg)(cfg.GraphQLURL(), cfg.APIKey, "{}")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, integrations.ErrForagerTransportMissing) {
		t.Fatalf("no transport: want ErrForagerTransportMissing, got %v", err)
	}

	rt := &nerdGraphRecordingRT{}
	cfg.Transport = rt
	resp, err = nerdGraphDoerFor(cfg)(cfg.GraphQLURL(), cfg.APIKey, "{ actor { user { id } } }")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	_ = resp.Body.Close()
	if rt.got == nil {
		t.Fatal("the request did not reach the proxy agent's transport")
	}
	if v := rt.got.Header.Get("API-Key"); v != "" {
		t.Fatalf("API-Key travelled to the proxy agent: %q", v)
	}
	if rt.got.URL.String() != "https://api.newrelic.com/graphql" {
		t.Fatalf("unexpected URL %s", rt.got.URL)
	}

	cfg.ViaForager = false
	if nerdGraphDoerFor(cfg) == nil {
		t.Fatal("direct mode must use the default doer")
	}
}
