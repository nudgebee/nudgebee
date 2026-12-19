package core

import (
	"errors"
	"strings"
	"testing"

	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const guardedStubType = "guarded_stub"

var errGuardedURL = errors.New("url must be on the allowed host")

// guardedStub checks url only when mode is "custom", like a type whose guard
// depends on another field.
type guardedStub struct{ stubIntegration }

func (guardedStub) Category() IntegrationCategory { return IntegrationCategoryTicketing }

func (guardedStub) ConfigSchema() IntegrationSchema {
	return IntegrationSchema{Type: ToolSchemaTypeObject, Properties: map[string]IntegrationSchemaProperty{
		"mode":  {Type: ToolSchemaTypeString, IsTestable: true},
		"url":   {Type: ToolSchemaTypeString, IsTestable: true},
		"label": {Type: ToolSchemaTypeString},
	}}
}

func (guardedStub) ValidateConfig(_ *security.SecurityContext, values []IntegrationConfigValue, _ string) []error {
	cfg := map[string]string{}
	for _, v := range values {
		cfg[v.Name] = v.Value
	}
	if cfg["mode"] == "custom" && !strings.HasPrefix(cfg["url"], "https://allowed.example") {
		return []error{errGuardedURL}
	}
	return nil
}

func init() {
	RegisterIntegration(guardedStub{stubIntegration{name: guardedStubType}})
}

func TestCreateIntegrationConfig_ServerDecidesSkipValidation(t *testing.T) {
	const integrationId = "3f1e2d4c-5b6a-4978-8a9b-0c1d2e3f4a5b"
	values := func(kv ...string) []IntegrationConfigValue {
		var out []IntegrationConfigValue
		for i := 0; i+1 < len(kv); i += 2 {
			out = append(out, IntegrationConfigValue{Name: kv[i], Value: kv[i+1]})
		}
		return out
	}
	expectSaved := func(savedType string, stored ...string) {
		pkgMock.ExpectQuery(`SELECT type, COALESCE\(NULLIF\(source`).WithArgs(integrationId, testTenant).
			WillReturnRows(sqlmock.NewRows([]string{"type", "source"}).AddRow(savedType, "user"))
		if savedType != guardedStubType {
			return
		}
		rows := sqlmock.NewRows([]string{"name", "value", "is_encrypted"})
		for i := 0; i+1 < len(stored); i += 2 {
			rows.AddRow(stored[i], stored[i+1], false)
		}
		pkgMock.ExpectQuery(`SELECT icv\.name::text`).WithArgs(integrationId, testTenant).WillReturnRows(rows)
		pkgMock.ExpectQuery(`SELECT type FROM integrations WHERE id`).WithArgs(integrationId, testTenant).
			WillReturnRows(sqlmock.NewRows([]string{"type"}).AddRow(savedType))
	}

	t.Run("an update that changes a testable field is validated despite the flag", func(t *testing.T) {
		expectSaved(guardedStubType, "mode", "custom", "url", "https://allowed.example")
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), integrationId, guardedStubType, "cfg",
			values("url", "http://169.254.169.254"), nil, nil, true, "user")
		require.ErrorIs(t, err, errGuardedURL)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a changed testable field is validated with the saved values it leaves in place", func(t *testing.T) {
		// mode switches the guard on for a url saved while it was off.
		expectSaved(guardedStubType, "mode", "off", "url", "http://169.254.169.254")
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), integrationId, guardedStubType, "cfg",
			values("mode", "custom"), nil, nil, true, "user")
		require.ErrorIs(t, err, errGuardedURL)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("an update that leaves every testable field as saved keeps the skip", func(t *testing.T) {
		expectSaved(guardedStubType, "mode", "custom", "url", "http://169.254.169.254")
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), integrationId, guardedStubType, "cfg",
			values("label", "renamed", "url", "http://169.254.169.254"), nil, nil, true, "user")
		// Validation is skipped, so the save goes on to the database, which this test does not mock.
		require.Error(t, err)
		assert.NotErrorIs(t, err, errGuardedURL)
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("a create is validated despite the flag", func(t *testing.T) {
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), "", guardedStubType, "cfg",
			values("mode", "custom", "url", "http://169.254.169.254"), nil, nil, true, "user")
		require.ErrorIs(t, err, errGuardedURL)
	})

	t.Run("an update naming another type than the saved row is refused", func(t *testing.T) {
		expectSaved("slack_webhook")
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), integrationId, guardedStubType, "cfg",
			values("label", "x"), nil, nil, true, "user")
		require.ErrorContains(t, err, "saved as slack_webhook")
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})

	t.Run("an update of another tenant's row is refused", func(t *testing.T) {
		pkgMock.ExpectQuery(`SELECT type, COALESCE\(NULLIF\(source`).WithArgs(integrationId, testTenant).
			WillReturnRows(sqlmock.NewRows([]string{"type", "source"}))
		_, err := CreateIntegrationConfig(ctxForTenant(t, testTenant), integrationId, guardedStubType, "cfg",
			values("label", "x"), nil, nil, true, "user")
		require.ErrorContains(t, err, "not found or access denied")
		assert.NoError(t, pkgMock.ExpectationsWereMet())
	})
}
