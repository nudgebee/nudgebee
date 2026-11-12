package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// The /rpc/provider actions describe the integrations, default index and label
// mapping of the account they are given, and checked no account at all.
func TestProviderActionsNeedTheAccount(t *testing.T) {
	handler := func(a *ActionRequest, c *gin.Context) { handleAccountProviderAction(a, c, nil, nil, slog.Default()) }
	for _, action := range []string{"observability_list_provider_capabilities", "observability_get_label_mapping", "observability_get_default_provider"} {
		for _, caller := range scopeTestCallers {
			t.Run(action+"/"+caller.name, func(t *testing.T) {
				input := map[string]any{"request": map[string]any{"account_id": caller.account, "provider_type": "logs"}}
				rec := serveAsCaller(t, handler, action, input, caller.context)
				// Each case takes CanAccessAccount(Read), which tenant_usage does
				// not pass, and answers a refusal through RespondError (400).
				assert.Equal(t, caller.refused || caller.usage, providerRefused(rec), "status %d body %s", rec.Code, rec.Body.String())
			})
		}
	}
	t.Run("no account", func(t *testing.T) {
		rec := serveAsCaller(t, handler, "observability_get_default_provider", map[string]any{"request": map[string]any{"provider_type": "logs"}}, `"Roles":["tenant_admin"]`)
		// Refused by validation (account_id is required) before any lookup.
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "'required' tag")
	})
}

func providerRefused(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden || strings.Contains(strings.ToLower(rec.Body.String()), "not allowed")
}
