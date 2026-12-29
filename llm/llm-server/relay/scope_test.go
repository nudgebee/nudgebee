package relay

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

func TestScopeApply(t *testing.T) {
	cases := []struct {
		name  string
		scope Scope
		want  map[string]string
		err   error
	}{
		{"tenant and user", ForTenant("t-1", "u-1"), map[string]string{"X-TENANT-ID": "t-1", "X-USER-ID": "u-1"}, nil},
		{"tenant only", ForTenant("t-1", ""), map[string]string{"X-TENANT-ID": "t-1"}, nil},
		{"platform", Platform("svc/job"), map[string]string{"X-NB-PLATFORM-CALLER": "svc/job"}, nil},
		{"empty tenant refused", ForTenant("  ", "u-1"), map[string]string{}, ErrNoScope},
		{"zero scope refused", Scope{}, map[string]string{}, ErrNoScope},
		{"empty platform refused", Platform(""), map[string]string{}, ErrNoScope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			err := tc.scope.apply(got)
			if !errors.Is(err, tc.err) {
				t.Fatalf("apply() err = %v, want %v", err, tc.err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("headers = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("header %s = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func TestFromRequestContext(t *testing.T) {
	tenantCtx := security.NewRequestContext(context.Background(),
		security.NewSecurityContextForTenantAccountAdmin("t-1", "u-1", []string{"a-1"}), slog.Default(), nil, nil)
	if got := FromRequestContext(tenantCtx); got.tenantID != "t-1" || got.userID != "u-1" {
		t.Fatalf("tenant context: got %+v", got)
	}
	if got := FromRequestContext(security.NewRequestContextForSuperAdmin()); got.platformCaller != superAdminCaller || got.tenantID != "" {
		t.Fatalf("superadmin context: got %+v", got)
	}
	if got := FromRequestContext(nil); got != (Scope{}) {
		t.Fatalf("nil context: got %+v, want zero", got)
	}
}

// A zero scope is refused before any request is sent: no relay is listening
// at the endpoint, so a transport error would mean the guard did not fire.
func TestExecuteRefusesZeroScope(t *testing.T) {
	_, err := Execute(context.Background(), Scope{}, ActionExecuteBody{AccountID: "a", ActionName: "x", NoAgent: true})
	if !errors.Is(err, ErrNoScope) {
		t.Fatalf("Execute(zero scope) err = %v, want ErrNoScope", err)
	}
}

// Execute puts the scope on the wire as the relay reads it.
func TestExecuteSendsScopeHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"status_code":200,"data":{}}`))
	}))
	defer srv.Close()
	prev := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = srv.URL
	defer func() { config.Config.RelayServerEndpoint = prev }()

	body := ActionExecuteBody{AccountID: "a", ActionName: "x", AgentType: "proxy"}
	_, _ = Execute(context.Background(), ForTenant("t-1", "u-1"), body)
	if got.Get("X-TENANT-ID") != "t-1" || got.Get("X-USER-ID") != "u-1" || got.Get("X-NB-PLATFORM-CALLER") != "" {
		t.Fatalf("tenant scope headers = %v", got)
	}
	_, _ = Execute(context.Background(), Platform("svc/job"), body)
	if got.Get("X-NB-PLATFORM-CALLER") != "svc/job" || got.Get("X-TENANT-ID") != "" {
		t.Fatalf("platform scope headers = %v", got)
	}
}
