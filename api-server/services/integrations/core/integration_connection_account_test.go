package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegrationConnectionForAccountRequiresAccountReadAccess(t *testing.T) {
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{
		"TenantId":"tenant-1",
		"UserId":"user-1",
		"AccountIds":["account-A"],
		"Roles":["account_admin_readonly"],
		"ScopedEntityIds":{"account_admin_readonly":["account-A"]}
	}`), &sc))
	ctx := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)

	err := TestIntegrationConnectionForAccount(ctx, "integration-1", "account-B")
	assert.EqualError(t, err, "integrations: connection test is not permitted")
}

// The VM status probes (logs_check_vm_status, metrics_check_vm_status) run under
// the action's grant: a grant bound to the account reaches the probe there, and
// not on another account.
func TestIntegrationConnectionForAccountHonoursABoundGrant(t *testing.T) {
	const key = "logs:Read"
	ctx := func(t *testing.T) *security.RequestContext {
		return grantCaller(t, key, []string{}, nil, nil, map[string]map[string]bool{"account-A": {key: true}})
	}

	t.Run("the bound account", func(t *testing.T) {
		mock := stopAtDatabase(t)
		mock.ExpectQuery("FROM integrations").WillReturnError(errPastAuthorization)
		assert.ErrorIs(t, TestIntegrationConnectionForAccount(ctx(t), "integration-1", "account-A"), errPastAuthorization)
		assert.NoError(t, mock.ExpectationsWereMet())
	})
	t.Run("another account", func(t *testing.T) {
		mock := stopAtDatabase(t)
		assert.EqualError(t, TestIntegrationConnectionForAccount(ctx(t), "integration-1", "account-B"), "integrations: connection test is not permitted")
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}
