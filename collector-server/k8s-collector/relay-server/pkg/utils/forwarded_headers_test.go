package utils

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"nudgebee/relay-server/pkg/models"
)

func TestProxySerializersDoNotForwardRelayAuthHeader(t *testing.T) {
	for _, tc := range proxySerializers {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, strings.NewReader(""))
			req.Header.Set("X-SECRET-KEY", "relay-secret")
			req.Header["x-secret-key"] = []string{"noncanonical-relay-secret"}
			req.Header.Set("Authorization", "Bearer relay-secret")
			req.Header.Set("Content-Type", "application/json")

			got, err := tc.serialize(req)
			require.NoError(t, err)
			forwarded := http.Header(got.Header)
			require.Empty(t, forwarded.Get("X-SECRET-KEY"))
			for key := range forwarded {
				require.False(t, strings.EqualFold(key, "X-SECRET-KEY"))
			}
			require.Empty(t, forwarded.Get("Authorization"))
			require.Equal(t, "application/json", forwarded.Get("Content-Type"))
			require.Equal(t, "relay-secret", req.Header.Get("X-SECRET-KEY"))
		})
	}
}

var proxySerializers = []struct {
	name      string
	path      string
	serialize func(*http.Request) (*models.HTTPRequest, error)
}{
	{name: "grafana", path: "http://relay.test/grafana/api", serialize: SerializeHTTPRequest},
	{name: "prometheus", path: "http://relay.test/prometheus-v2/api", serialize: SerializePrometheusHTTPRequest},
	{name: "api proxy", path: "http://relay.test/api/proxy/v1", serialize: SerializeAPIProxyRequest},
}

func TestProxySerializersDropPlatformHeaders(t *testing.T) {
	platform := []string{
		"Authorization", "Proxy-Authorization", "X-TENANT-ID", "X-USER-ID", "X-NB-PLATFORM-CALLER", "X-NB-ACCOUNT-ID",
		"X-NB-Agent-Type", "X-NB-Datasource-ID", "X-Workspace-Token", "Cookie",
		"traceparent", "tracestate", "baggage", "X-Forwarded-For", "X-Forwarded-Port",
		"X-Real-IP", "CF-Connecting-IP", "Forwarded", "X-API-Base-URL",
	}
	for _, tc := range proxySerializers {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, strings.NewReader(""))
			for _, h := range platform {
				req.Header.Set(h, "platform-value")
			}
			req.Header["x-tenant-id"] = []string{"noncanonical"}

			got, err := tc.serialize(req)
			require.NoError(t, err)
			for key := range got.Header {
				for _, h := range platform {
					require.False(t, strings.EqualFold(key, h), "%s reached the agent", key)
				}
			}
			require.Equal(t, "platform-value", req.Header.Get("X-TENANT-ID"))
		})
	}
}

func TestProxySerializersKeepUpstreamAndAgentHeaders(t *testing.T) {
	kept := map[string]string{
		"X-NB-REQUEST-ID": "req-1",
		"X-Scope-OrgID":   "tenant-a",
		"Accept":          "application/json",
		"Content-Type":    "application/x-www-form-urlencoded",
		"X-Custom-Header": "custom",
	}
	for _, tc := range proxySerializers {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("query=up"))
			for h, v := range kept {
				req.Header.Set(h, v)
			}

			got, err := tc.serialize(req)
			require.NoError(t, err)
			forwarded := http.Header(got.Header)
			for h, v := range kept {
				require.Equal(t, v, forwarded.Get(h), h)
			}
		})
	}
}

func TestProxySerializersCanonicalizeHeaderKeys(t *testing.T) {
	for _, tc := range proxySerializers {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, strings.NewReader(""))
			req.Header["X-Nb-Request-Id"] = []string{"req-1"}
			req.Header["x-nb-request-id"] = []string{"req-2"}
			req.Header["x-scope-orgid"] = []string{"tenant-a"}

			got, err := tc.serialize(req)
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"req-1", "req-2"}, got.Header["X-Nb-Request-Id"])
			require.NotContains(t, got.Header, "x-nb-request-id")
			require.Equal(t, []string{"tenant-a"}, got.Header["X-Scope-Orgid"])
		})
	}
}
