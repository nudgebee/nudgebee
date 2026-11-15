package core

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// defaultsStub registers under its own source so the atomic-save stub is not shadowed.
type defaultsStub struct{ stubIntegration }

func (defaultsStub) ConfigSchema() IntegrationSchema {
	return IntegrationSchema{Type: ToolSchemaTypeObject, Properties: map[string]IntegrationSchemaProperty{
		"llm_provider":     {Type: ToolSchemaTypeString},
		"llm_model_name":   {Type: ToolSchemaTypeString},
		"llm_auth_type":    {Type: ToolSchemaTypeString, Default: "api_key"},
		DefaultLLMProvider: {Type: ToolSchemaTypeBoolean, Default: false},
	}}
}

const defaultsTestSource = "defaults-test"

func init() {
	RegisterIntegrationWithSource("llm", defaultsTestSource, defaultsStub{stubIntegration{name: "llm"}})
}

func valueNames(values []IntegrationConfigValue) []string {
	names := make([]string, 0, len(values))
	for _, v := range values {
		names = append(names, v.Name)
	}
	return names
}

func TestApplySchemaDefaults(t *testing.T) {
	stub := defaultsStub{}
	sent := []IntegrationConfigValue{{Name: "llm_provider", Value: "openai"}}

	t.Run("create fills every absent default and leaves sent keys alone", func(t *testing.T) {
		out := applySchemaDefaults(stub, sent, nil)
		assert.ElementsMatch(t, []string{"llm_provider", "llm_auth_type", DefaultLLMProvider}, valueNames(out))
		for _, v := range out {
			switch v.Name {
			case "llm_provider":
				assert.Equal(t, "openai", v.Value)
			case "llm_auth_type":
				assert.Equal(t, "api_key", v.Value)
			case DefaultLLMProvider:
				assert.Equal(t, "false", v.Value)
			}
		}
	})

	t.Run("update never overrides a key the integration already stores", func(t *testing.T) {
		stored := map[string]bool{"llm_auth_type": true, DefaultLLMProvider: true}
		out := applySchemaDefaults(stub, sent, stored)
		assert.Equal(t, []string{"llm_provider"}, valueNames(out))
	})

	t.Run("update still fills a key the integration never stored", func(t *testing.T) {
		stored := map[string]bool{DefaultLLMProvider: true}
		out := applySchemaDefaults(stub, sent, stored)
		assert.ElementsMatch(t, []string{"llm_provider", "llm_auth_type"}, valueNames(out))
	})

	t.Run("a sent value wins over its default on create and update", func(t *testing.T) {
		explicit := []IntegrationConfigValue{{Name: "llm_auth_type", Value: "oauth_client_credentials"}}
		for _, stored := range []map[string]bool{nil, {"llm_auth_type": true}} {
			out := applySchemaDefaults(stub, explicit, stored)
			for _, v := range out {
				if v.Name == "llm_auth_type" {
					assert.Equal(t, "oauth_client_credentials", v.Value)
				}
			}
		}
	})
}

// Before the fix the injected defaults were upserted on a model-only save: llm_auth_type
// went back to api_key and default_llm_provider=false un-marked the tenant default.
func TestCreateIntegrationConfig_PartialUpdateKeepsStoredValuesOverSchemaDefaults(t *testing.T) {
	const integrationId = "8a4d6f0e-2b1c-4e7a-9d3f-5c6b7a8e9f01"
	payload := []IntegrationConfigValue{{Name: "llm_provider", Value: "openai"}}

	storedRows := func(withAuthType bool) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"name", "value", "is_encrypted"}).
			AddRow("llm_provider", "openai", false).
			AddRow("llm_model_name", "gpt-4o", false).
			AddRow(DefaultLLMProvider, "true", false)
		if withAuthType {
			rows.AddRow("llm_auth_type", "oauth_client_credentials", false)
		}
		return rows
	}
	expectUpdateUpTo := func(stored *sqlmock.Rows) {
		pkgMock.ExpectQuery(`SELECT type, COALESCE\(NULLIF\(source`).WithArgs(integrationId, testTenant).WillReturnRows(sqlmock.NewRows([]string{"type", "source"}).AddRow("llm", defaultsTestSource))
		pkgMock.ExpectQuery(`SELECT type FROM integrations WHERE id`).WithArgs(integrationId, testTenant).WillReturnRows(sqlmock.NewRows([]string{"type"}).AddRow("llm"))
		pkgMock.ExpectQuery(`SELECT icv\.name::text`).WithArgs(integrationId, testTenant).WillReturnRows(stored)
		pkgMock.ExpectBegin()
		pkgMock.ExpectExec(`set_config\('nudgebee\.audit_user_id'`).WithArgs("", "UI_SERVICE", "").WillReturnResult(sqlmock.NewResult(0, 0))
		pkgMock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
		pkgMock.ExpectQuery(`FROM integrations i\s+LEFT JOIN integrations_cloud_accounts`).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "status", "accounts", "account_defaults", "tenant_default"}))
		pkgMock.ExpectQuery(`FROM cloud_accounts WHERE tenant`).WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
		pkgMock.ExpectQuery(`SELECT id::text FROM integrations\s+WHERE name`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(integrationId))
		pkgMock.ExpectQuery(`SELECT COUNT\(\*\) FROM integrations WHERE id`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		pkgMock.ExpectExec(`UPDATE integrations\s+SET name`).WillReturnResult(sqlmock.NewResult(0, 1))
		pkgMock.ExpectExec(`DELETE FROM integrations_cloud_accounts WHERE integration_id = \$1`).WillReturnResult(sqlmock.NewResult(0, 0))
		pkgMock.ExpectExec(`INSERT INTO integration_config_values\(`).
			WithArgs(sqlmock.AnyArg(), integrationId, "llm_provider", "openai", false, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	expectTail := func() {
		pkgMock.ExpectQuery(`EXISTS\(SELECT 1 FROM integration_config_values`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
		pkgMock.ExpectQuery(`COALESCE\(MAX\(value\), ''\)`).WillReturnRows(sqlmock.NewRows([]string{"model"}).AddRow("gpt-4o"))
		pkgMock.ExpectExec(`INSERT INTO integration_config_values \(integration_id, name, value, is_encrypted\)`).
			WithArgs(integrationId, llmDefaultsMigratedKey).WillReturnResult(sqlmock.NewResult(0, 1))
		pkgMock.ExpectCommit()
	}

	t.Run("stored auth type and tenant default survive a model-only save", func(t *testing.T) {
		ctx := ctxForTenant(t, testTenant)
		expectUpdateUpTo(storedRows(true))
		// nothing else is written: no llm_auth_type upsert, no un-marking UPDATE
		expectTail()

		dto, err := CreateIntegrationConfig(ctx, integrationId, "llm", "openai-main", payload, nil, nil, true, defaultsTestSource)
		require.NoError(t, err)
		assert.Equal(t, integrationId, dto.Id)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a default still fills a key the config never stored", func(t *testing.T) {
		ctx := ctxForTenant(t, testTenant)
		expectUpdateUpTo(storedRows(false))
		pkgMock.ExpectExec(`INSERT INTO integration_config_values\(`).
			WithArgs(sqlmock.AnyArg(), integrationId, "llm_auth_type", "api_key", false, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectTail()

		_, err := CreateIntegrationConfig(ctx, integrationId, "llm", "openai-main", payload, nil, nil, true, defaultsTestSource)
		require.NoError(t, err)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})
}

func TestStoredConfigValues_FailsClosedWithoutASecurityContext(t *testing.T) {
	values, err := storedConfigValues(nil, "int-1")
	require.ErrorContains(t, err, "missing security context")
	assert.Nil(t, values)
}

// A new MCP integration asks for approval on tools its server doesn't mark
// read-only unless the caller chose a value (#43649).
func TestWithMCPWriteByDefault(t *testing.T) {
	added := withMCPWriteByDefault([]IntegrationConfigValue{{Name: "url", Value: "https://mcp.example"}})
	assert.Contains(t, added, IntegrationConfigValue{Name: MCPWriteByDefaultField, Value: "true"})

	assert.Equal(t, []IntegrationConfigValue{{Name: MCPWriteByDefaultField, Value: "true"}},
		withMCPWriteByDefault([]IntegrationConfigValue{{Name: MCPWriteByDefaultField, Value: ""}}), "an empty value from the hidden form field is on")
	assert.Equal(t, []IntegrationConfigValue{{Name: MCPWriteByDefaultField, Value: "false"}},
		withMCPWriteByDefault([]IntegrationConfigValue{{Name: MCPWriteByDefaultField, Value: "false"}}), "a caller's choice is kept")
}

// Both approval settings are saved in one transaction: when the second write
// fails, the first is rolled back and nothing is committed.
func TestUpdateMCPApproval_SavesBothOrNeither(t *testing.T) {
	const integrationID = "3c1e2f4a-5b6d-4e7f-8a9b-0c1d2e3f4a5b"
	ctx := ctxForTenant(t, testTenant)
	pkgMock.ExpectBegin()
	pkgMock.ExpectQuery(`SELECT name FROM integrations WHERE id`).WithArgs(integrationID, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("jira"))
	pkgMock.ExpectQuery(`SELECT value FROM integration_config_values`).WithArgs(integrationID, MCPWriteToolsField).
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	pkgMock.ExpectExec(`INSERT INTO integration_config_values\(`).
		WithArgs(sqlmock.AnyArg(), integrationID, MCPWriteToolsField, "create_issue", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	pkgMock.ExpectQuery(`SELECT value FROM integration_config_values`).WithArgs(integrationID, MCPWriteByDefaultField).
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	pkgMock.ExpectExec(`INSERT INTO integration_config_values\(`).
		WithArgs(sqlmock.AnyArg(), integrationID, MCPWriteByDefaultField, "true", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnError(assert.AnError)
	pkgMock.ExpectRollback()

	writeTools, writeByDefault := " create_issue ,create_issue", true
	err := UpdateMCPApproval(ctx, integrationID, &writeTools, &writeByDefault)
	require.ErrorContains(t, err, "failed to save write_by_default")
	assert.NoError(t, pkgMock.ExpectationsWereMet())

	assert.ErrorContains(t, UpdateMCPApproval(ctx, integrationID, nil, nil), "send write_tools or write_by_default")
}
