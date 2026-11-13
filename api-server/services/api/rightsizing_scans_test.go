package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nudgebee/services/recommendation"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRightsizingScansShowProviderTextOnlyToWhoSeesEveryNamespace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const account = accessTestOwnAccount
	source, internal := "source", "internal"
	providerText := "failed to connect to SigNoz at http://signoz:8080 for Deployment shop/web"
	ourText := "RuntimeError: Semaphore is bound to a different event loop"
	original := listRightsizingScans
	t.Cleanup(func() { listRightsizingScans = original })
	listRightsizingScans = func(string) ([]recommendation.RightsizingScan, error) {
		return []recommendation.RightsizingScan{
			{AttemptId: "a-1", Kind: "vertical", Outcome: "stopped", ReasonKind: &source, Reason: &providerText, StartedAt: time.Now()},
			{AttemptId: "a-2", Kind: "volume", Outcome: "stopped", ReasonKind: &internal, Reason: &ourText, StartedAt: time.Now()},
		}, nil
	}

	call := func(t *testing.T, roles ...string) (int, map[string]any) {
		t.Helper()
		scoped := map[string][]string{}
		for _, r := range roles {
			scoped[r] = []string{account}
		}
		raw, err := json.Marshal(map[string]any{
			"TenantId": accessTestTenant, "UserId": "user-1", "AccountIds": []string{account},
			"Roles": roles, "ScopedEntityIds": scoped,
		})
		require.NoError(t, err)
		var sc security.SecurityContext
		require.NoError(t, json.Unmarshal(raw, &sc))
		ctx := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		respondRightsizingScans(c, ctx, account)
		body := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	reasons := func(t *testing.T, body map[string]any) (any, any) {
		t.Helper()
		rows, ok := body["data"].([]any)
		require.True(t, ok, "body: %v", body)
		require.Len(t, rows, 2)
		return rows[0].(map[string]any)["reason"], rows[1].(map[string]any)["reason"]
	}

	t.Run("no read access", func(t *testing.T) {
		code, body := call(t)
		assert.Equal(t, http.StatusForbidden, code)
		assert.Contains(t, body["message"], "unauthorized")
	})
	t.Run("account admin sees the provider's words, not where its server is", func(t *testing.T) {
		code, body := call(t, security.AUTH_ACCOUNT_ADMIN_ROLE)
		require.Equal(t, http.StatusOK, code)
		vertical, volume := reasons(t, body)
		assert.Equal(t, "failed to connect to SigNoz at <url> for Deployment shop/web", vertical)
		assert.Nil(t, volume, "our own errors are never shown as text")
	})
	t.Run("namespace admin sees no text: it can name a workload elsewhere", func(t *testing.T) {
		code, body := call(t, security.AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE)
		require.Equal(t, http.StatusOK, code)
		vertical, volume := reasons(t, body)
		assert.Nil(t, vertical)
		assert.Nil(t, volume)
	})
	t.Run("tenant admin still sees no internal text", func(t *testing.T) {
		code, body := call(t, security.AUTH_TENANT_ADMIN_ROLE)
		require.Equal(t, http.StatusOK, code)
		_, volume := reasons(t, body)
		assert.Nil(t, volume)
	})
}
