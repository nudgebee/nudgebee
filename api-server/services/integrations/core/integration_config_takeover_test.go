package core

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// postgresqlStub lets CreateIntegrationConfig run a dual-mode type without the
// real provider's schema. Registered under the source-qualified key so the
// real provider, if the test binary imports it, cannot shadow it.
type postgresqlStub struct{ stubIntegration }

func (postgresqlStub) ConfigSchema() IntegrationSchema {
	return IntegrationSchema{Type: ToolSchemaTypeObject, Properties: map[string]IntegrationSchemaProperty{
		"connection_mode": {Type: ToolSchemaTypeString},
	}}
}

func init() {
	RegisterIntegrationWithSource("postgresql", "user", postgresqlStub{stubIntegration{name: "postgresql"}})
}

// Saving a k8s-mode postgresql on an account takes the account over from other
// postgresql integrations, but must leave vm_agent-mode ones linked: they are
// separate forager datasources, and losing the link makes the forager drop them.
func TestCreateIntegrationConfig_TakeOverKeepsVMAgentSiblings(t *testing.T) {
	ctx := ctxForTenant(t, testTenant)

	pkgMock.ExpectBegin()
	pkgMock.ExpectExec(`set_config\('nudgebee\.audit_user_id'`).WithArgs("", "UI_SERVICE", "").WillReturnResult(sqlmock.NewResult(0, 0))
	pkgMock.ExpectQuery(`SELECT id::text FROM integrations\s+WHERE name`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	pkgMock.ExpectExec(`DELETE FROM integrations_cloud_accounts\s+WHERE integration_id IN \(\s+SELECT i.id FROM integrations i[\s\S]*NOT EXISTS \([\s\S]*v.name = 'connection_mode'\s+AND v.value = 'vm_agent'`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	pkgMock.ExpectQuery(`INSERT INTO integrations\(`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("int-new"))
	pkgMock.ExpectExec(`DELETE FROM integrations_cloud_accounts\s+WHERE integration_id = \S+\s+AND cloud_account_id NOT IN`).WillReturnResult(sqlmock.NewResult(0, 0))
	pkgMock.ExpectExec(`INSERT INTO integration_config_values`).WillReturnResult(sqlmock.NewResult(0, 1))
	pkgMock.ExpectExec(`INSERT INTO integrations_cloud_accounts`).WillReturnResult(sqlmock.NewResult(0, 1))
	pkgMock.ExpectCommit()

	_, err := CreateIntegrationConfig(ctx, "", "postgresql", "pg-k8s",
		[]IntegrationConfigValue{{Name: "connection_mode", Value: "k8s"}}, nil, []string{"acc-1"}, true, "user")
	require.NoError(t, err)
	require.NoError(t, pkgMock.ExpectationsWereMet())
}
