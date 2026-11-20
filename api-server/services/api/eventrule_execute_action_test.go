package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/services/eventrule"
	"nudgebee/services/eventrule/playbooks"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

type scopeProbeAction struct{ ran bool }

func (a *scopeProbeAction) Execute(playbooks.PlaybookActionContext, map[string]any) (playbooks.PlaybookActionResponse, error) {
	a.ran = true
	return nil, nil
}

// execute_action takes its tenant and account from the body, so it must run
// the scope check before the action.
func TestExecuteAction_ChecksScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	probe := &scopeProbeAction{}
	playbooks.RegisterAction("test_execute_action_scope_probe", probe)

	orig := checkManualActionScope
	t.Cleanup(func() { checkManualActionScope = orig })

	cases := []struct {
		name     string
		scopeErr error
		wantCode int
		wantRun  bool
	}{
		{"in scope", nil, http.StatusOK, true},
		{"out of scope", errors.New("the action names an account outside this organisation"), http.StatusForbidden, false},
		{"lookup failed", fmt.Errorf("%w: checking the account: %w", eventrule.ErrActionScopeUnverified, errors.New("dial tcp: db-host refused")), http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe.ran = false
			var gotTenant, gotAccount string
			var gotArgs map[string]any
			checkManualActionScope = func(tenant, account string, args map[string]any) error {
				gotTenant, gotAccount, gotArgs = tenant, account, args
				return tc.scopeErr
			}
			r := gin.New()
			handleEventRuleApis(r, nil, nil, slog.Default())
			body := `{"tenant_id":"t1","account_id":"a1","action_name":"test_execute_action_scope_probe","action_args":{"account_id":"a2"}}`
			req := httptest.NewRequest(http.MethodPost, "/v1/eventrule/execute_action", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			assert.Equal(t, tc.wantCode, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), "db-host", "internal error text leaked")
			assert.Equal(t, tc.wantRun, probe.ran)
			assert.Equal(t, "t1", gotTenant)
			assert.Equal(t, "a1", gotAccount)
			assert.Equal(t, map[string]any{"account_id": "a2"}, gotArgs)
		})
	}
}
