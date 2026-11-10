package core

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListActiveIntegrationsByTypeWithConfigs(t *testing.T) {
	// The account, type, tenant and active filters are what keep one account's
	// panel from naming another's database, so the query shape is pinned here.
	query := `(?s)FROM integrations i.*JOIN integrations_cloud_accounts ica.*LEFT JOIN integration_config_values icv.*` +
		`icv\.name IN \('connection_mode','k8s_secret'\).*` +
		`ica\.cloud_account_id = 'acc-1'.*i\.type = 'postgresql'.*i\.tenant_id = '` + testTenant + `'.*` +
		`i\.status != 'disabled'.*ORDER BY i\.created_at, i\.id`

	t.Run("folds config rows into each integration, oldest first", func(t *testing.T) {
		cols := []string{"id", "name", "source", "type", "cfg_name", "cfg_value", "is_encrypted"}
		pkgMock.ExpectQuery(query).WillReturnRows(sqlmock.NewRows(cols).
			AddRow("int-old", "orders", "user", "postgresql", "connection_mode", "k8s", false).
			AddRow("int-old", "orders", "user", "postgresql", "k8s_secret", "pg-secret", false).
			// Linked to the account under a second link role: arrives twice.
			AddRow("int-old", "orders", "user", "postgresql", "k8s_secret", "pg-secret", false).
			AddRow("int-new", "ledger", "agent", "postgresql", "", "", false))

		got, err := ListActiveIntegrationsByTypeWithConfigs(ctxForTenant(t, testTenant), "acc-1", "postgresql",
			[]string{"connection_mode", "k8s_secret"})
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "int-old", got[0].Id)
		assert.Equal(t, []IntegrationConfigValue{
			{Name: "connection_mode", Value: "k8s"},
			{Name: "k8s_secret", Value: "pg-secret"},
		}, got[0].Configs)
		assert.Equal(t, "int-new", got[1].Id)
		assert.Empty(t, got[1].Configs, "an integration with none of the named configs still appears")
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("refuses without an account or type", func(t *testing.T) {
		_, err := ListActiveIntegrationsByTypeWithConfigs(ctxForTenant(t, testTenant), "", "postgresql", nil)
		assert.Error(t, err)
		_, err = ListActiveIntegrationsByTypeWithConfigs(ctxForTenant(t, testTenant), "acc-1", "", nil)
		assert.Error(t, err)
	})
}
