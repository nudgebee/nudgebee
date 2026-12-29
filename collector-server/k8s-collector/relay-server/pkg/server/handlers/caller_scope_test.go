package handlers

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	tracer "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/relay-server/pkg/config"
)

const (
	scopeOwnAccount   = "11111111-1111-1111-1111-11111111111a"
	scopeOtherAccount = "22222222-2222-2222-2222-22222222222b"
)

// setupCallerScopeRouter mounts every client route whose handler does the
// caller-scope check, the way router.go does, minus the secret-key middleware
// (legacy prometheus keeps its middleware because it sets the account).
func setupCallerScopeRouter(t *testing.T, requireScope bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := &config.Config{}
	cfg.Security.SecretKey = "test-secret"
	cfg.Security.RequireCallerScope = requireScope
	tr := tracer.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// allowed=false: a request that passes the check stops at the
	// agent-not-connected / fallback branch, never reaching an agent.
	store := &fakeStore{allowed: false, tenants: map[string]string{
		scopeOwnAccount: "tenant-a", scopeOtherAccount: "tenant-b",
	}}
	topo := &fakeEnsurer{}
	r.POST("/request", NewRequestHandler(store, fakeRPCClient{}, topo, nil, cfg, nil, &tr, &meter, logger))
	r.POST("/ws", WSHandler(store, fakeRPCClient{}, cfg, nil, &tr, &meter, logger))
	r.Any("/grafana/*path", NewGrafanaHandler(store, fakeRPCClient{}, nil, cfg, nil, &tr, &meter, logger))
	r.Any("/prometheus-v2/*path", NewPrometheusHandler(store, fakeRPCClient{}, nil, cfg, nil, &tr, &meter, logger))
	r.Any("/api/proxy/*path", NewAPIProxyHandler(store, fakeRPCClient{}, nil, cfg, nil, &tr, &meter, logger))
	r.POST("/proxy/config/test", NewProxyConfigTestHandler(store, fakeRPCClient{}, topo, cfg, nil, &tr, &meter, logger))
	HandlePrometheusApis(r, &tr, &meter, logger, store, cfg, fakeRPCClient{})
	return r
}

// newScopedRequest builds a request for route that names account the way that
// route reads it (body, X-NB-ACCOUNT-ID or X-Scope-OrgID).
func newScopedRequest(route, account string) *http.Request {
	var req *http.Request
	switch route {
	case "/request":
		req = httptest.NewRequest(http.MethodPost, route,
			bytes.NewBufferString(fmt.Sprintf(`{"account_id":%q,"action":"get_resource","action_params":{}}`, account)))
	case "/ws":
		req = httptest.NewRequest(http.MethodPost, route,
			bytes.NewBufferString(fmt.Sprintf(`{"account_id":%q}`, account)))
	case "/proxy/config/test":
		req = httptest.NewRequest(http.MethodPost, route,
			bytes.NewBufferString(fmt.Sprintf(`{"account_id":%q,"datasource":{}}`, account)))
	case "/prometheus/api/v1/query":
		req = httptest.NewRequest(http.MethodGet, route+"?query=up", nil)
		req.Header.Set("Authorization", "Bearer test-secret")
		req.Header.Set("X-Scope-OrgID", account)
	default:
		req = httptest.NewRequest(http.MethodGet, route, nil)
		req.Header.Set("X-NB-ACCOUNT-ID", account)
	}
	req.Header.Set("Content-Type", "application/json")
	return req
}

var callerScopeRoutes = []string{
	"/request", "/ws", "/grafana/api/health", "/prometheus-v2/api/v1/query",
	"/api/proxy/x", "/proxy/config/test", "/prometheus/api/v1/query",
}

// Every client route refuses a tenant that does not own the account, and lets
// platform callers and (flag off) unscoped callers through.
func TestCallerScope_EveryClientRoute(t *testing.T) {
	router := setupCallerScopeRouter(t, false)
	for _, route := range callerScopeRoutes {
		for _, tc := range []struct {
			name, tenant, platform, account string
			refused                         bool
		}{
			{"own account", "tenant-a", "", scopeOwnAccount, false},
			{"other tenant's account", "tenant-a", "", scopeOtherAccount, true},
			{"tenant wins over platform", "tenant-a", "svc/job", scopeOtherAccount, true},
			{"platform caller", "", "svc/job", scopeOtherAccount, false},
			{"no scope, flag off", "", "", scopeOtherAccount, false},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				req := newScopedRequest(route, tc.account)
				if tc.tenant != "" {
					req.Header.Set("X-TENANT-ID", tc.tenant)
				}
				if tc.platform != "" {
					req.Header.Set("X-NB-PLATFORM-CALLER", tc.platform)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				if tc.refused {
					require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
				} else {
					require.NotEqual(t, http.StatusForbidden, w.Code, w.Body.String())
				}
			})
		}
	}
}

func TestCallerScope_RequireFlagRefusesUnscoped(t *testing.T) {
	router := setupCallerScopeRouter(t, true)
	for _, route := range callerScopeRoutes {
		t.Run(route, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, newScopedRequest(route, scopeOwnAccount))
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "missing caller scope")

			req := newScopedRequest(route, scopeOwnAccount)
			req.Header.Set("X-NB-PLATFORM-CALLER", "svc/job")
			w = httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.NotEqual(t, http.StatusForbidden, w.Code, w.Body.String())
		})
	}
}
