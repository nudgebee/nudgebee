package core

import (
	"database/sql/driver"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/security"
)

// A delivery is stored with its URL, for the query labels. The token must not be
// stored with it, whether it came in the URL or in the Authorization header, and
// a delivery with the token in the URL must still be accepted.
func TestValidateAndStoreWebhook_StoresURLWithoutToken(t *testing.T) {
	cases := []struct {
		name      string
		url       string
		headers   map[string]string
		storedURL string
	}{
		{
			name:      "token in the URL",
			url:       "/api/webhooks/workflow?env=prod&api_key=abc&token=tok-1",
			storedURL: "/api/webhooks/workflow?env=prod&api_key=abc&token=REDACTED",
		},
		{
			name:      "token in the Authorization header",
			url:       "/api/webhooks/workflow?env=prod&api_key=abc",
			headers:   map[string]string{"Authorization": "Bearer tok-1"},
			storedURL: "/api/webhooks/workflow?env=prod&api_key=abc",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockMetastoreForRecovery(t)
			mock.ExpectQuery(`(?s)from integration_config_values\s+where value = \$1 and name = 'token'`).
				WithArgs("tok-1").
				WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cloud_account_id", "type"}).
					AddRow("int-1", testTenant, "", "workflow_webhook"))
			args := make([]driver.Value, 17)
			for i := range args {
				args[i] = sqlmock.AnyArg()
			}
			args[16] = tc.storedURL
			mock.ExpectExec(`INSERT INTO event_incoming_webhooks`).WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, 1))

			sc := security.NewRequestContext(t.Context(), security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)
			rowID, err := ValidateAndStoreWebhook(sc, tc.url, tc.headers, `{"action":"opened"}`)
			require.NoError(t, err)
			assert.NotEmpty(t, rowID)
			assert.NoError(t, mock.ExpectationsWereMet())

			// The labels read back from the stored URL are the live URL's.
			assert.Equal(t, map[string]string{"env": "prod", "api_key": "abc"}, extractWebhookQueryLabels(tc.storedURL))
			assert.Equal(t, extractWebhookQueryLabels(tc.url), extractWebhookQueryLabels(tc.storedURL))
		})
	}
}

func TestWebhookURLForStorage(t *testing.T) {
	cases := map[string]string{
		"/api/webhooks/event":                              "/api/webhooks/event",
		"/api/webhooks/event?env=prod":                     "/api/webhooks/event?env=prod",
		"/api/webhooks/event?token=t&token=u":              "/api/webhooks/event?token=REDACTED&token=REDACTED",
		"/api/webhooks/event?Token=t&AUTHORIZATION=Bearer": "/api/webhooks/event?Token=REDACTED&AUTHORIZATION=REDACTED",
		"/api/webhooks/event?%74oken=t":                    "/api/webhooks/event?%74oken=REDACTED",
		"/api/webhooks/event?my_token=x&token":             "/api/webhooks/event?my_token=x&token",
	}
	for in, want := range cases {
		assert.Equal(t, want, webhookURLForStorage(in), in)
	}
}
