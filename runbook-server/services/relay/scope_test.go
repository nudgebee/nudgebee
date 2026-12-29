package relay

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/runbook/config"
	"nudgebee/runbook/services/security"
)

func TestScopeApply(t *testing.T) {
	cases := []struct {
		name  string
		scope Scope
		want  map[string]string
		err   error
	}{
		{"tenant and user", ForTenant("t-1", "u-1"), map[string]string{"X-TENANT-ID": "t-1", "X-USER-ID": "u-1"}, nil},
		{"system user dropped", ForTenant("t-1", security.GetSystemUserId()), map[string]string{"X-TENANT-ID": "t-1"}, nil},
		{"platform", Platform("svc/job"), map[string]string{"X-NB-PLATFORM-CALLER": "svc/job"}, nil},
		{"empty tenant refused", ForTenant("", "u-1"), map[string]string{}, ErrNoScope},
		{"zero scope refused", Scope{}, map[string]string{}, ErrNoScope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			if err := tc.scope.apply(got); !errors.Is(err, tc.err) {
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

func TestFromRequestContextNil(t *testing.T) {
	if got := FromRequestContext(nil); got != (Scope{}) {
		t.Fatalf("nil context: got %+v, want zero", got)
	}
}

// A zero scope is refused before any request is sent: no relay listens at the
// endpoint, so a transport error would mean the guard did not fire.
func TestExecuteRelayRefusesZeroScope(t *testing.T) {
	_, err := ExecuteRelay(Scope{}, ActionExecuteBody{AccountID: "a", ActionName: "x", AgentType: "proxy"})
	if !errors.Is(err, ErrNoScope) {
		t.Fatalf("ExecuteRelay(zero scope) err = %v, want ErrNoScope", err)
	}
}

// ExecuteRelay puts the scope on the wire as the relay reads it.
func TestExecuteRelaySendsScopeHeaders(t *testing.T) {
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
	_, _ = ExecuteRelay(ForTenant("t-1", "u-1"), body)
	if got.Get("X-TENANT-ID") != "t-1" || got.Get("X-USER-ID") != "u-1" || got.Get("X-NB-PLATFORM-CALLER") != "" {
		t.Fatalf("tenant scope headers = %v", got)
	}
	_, _ = ExecuteRelay(Platform("svc/job"), body)
	if got.Get("X-NB-PLATFORM-CALLER") != "svc/job" || got.Get("X-TENANT-ID") != "" {
		t.Fatalf("platform scope headers = %v", got)
	}
}
