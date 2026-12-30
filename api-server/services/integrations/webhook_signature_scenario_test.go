package integrations_test

// Signing secrets against a real Postgres: what ValidateAndStoreWebhook stores
// and returns for signed, unsigned and altered deliveries, and that
// integrations without a secret behave as before. Skipped unless NB_TEST_PG_DSN
// is set (see event_webhook_scenario_test.go).

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	sigPagerDuty       = "7a1d0c3e-0000-4000-8000-0000000000d1"
	sigGrafanaNoSecret = "7a1d0c3e-0000-4000-8000-0000000000d2"
	sigGrafanaBadKey   = "7a1d0c3e-0000-4000-8000-0000000000d3"
	sigSecret          = "pd-signing-secret"
)

type sigRow struct {
	Raw    string `db:"raw"`
	Status string `db:"processing_status"`
	Title  string `db:"event_title"`
}

func sigSetup(t *testing.T) (*sqlx.DB, *security.RequestContext) {
	t.Helper()
	db, sc := caSetup(t)
	_, err := db.Exec(`
		insert into integrations values
		  ('` + sigPagerDuty + `', '` + caTenant + `', 'pagerduty_webhook', 'pd', 'enabled'),
		  ('` + sigGrafanaNoSecret + `', '` + caTenant + `', 'grafana_webhook', 'grafana', 'enabled'),
		  ('` + sigGrafanaBadKey + `', '` + caTenant + `', 'grafana_webhook', 'grafana-bad', 'enabled');
		insert into integration_config_values(integration_id, name, value, is_encrypted) values
		  ('` + sigPagerDuty + `', 'token', 'pd-token', false),
		  ('` + sigPagerDuty + `', 'signing_secret', '` + sigSecret + `', false),
		  ('` + sigGrafanaNoSecret + `', 'token', 'grafana-token', false),
		  ('` + sigGrafanaNoSecret + `', 'grafana_api_token', 'not-ciphertext', true),
		  ('` + sigGrafanaBadKey + `', 'token', 'grafana-bad-token', false),
		  ('` + sigGrafanaBadKey + `', 'signing_secret', 'not-ciphertext', true);`)
	require.NoError(t, err)
	return db, sc
}

func sigRows(t *testing.T, db *sqlx.DB, integrationID string) []sigRow {
	t.Helper()
	var rows []sigRow
	require.NoError(t, db.Select(&rows, `select coalesce(raw, '') as raw, processing_status, event_title
		from event_incoming_webhooks where integration_id = $1`, integrationID))
	return rows
}

func TestScenarioPagerDutySigningSecret(t *testing.T) {
	db, sc := sigSetup(t)
	body := `{"event":{"event_type":"incident.triggered"}}`
	mac := hmac.New(sha256.New, []byte(sigSecret))
	mac.Write([]byte(body))
	signature := "v1=" + hex.EncodeToString(mac.Sum(nil))
	url := "/api/webhooks/pagerduty?token=pd-token"

	_, err := core.ValidateAndStoreWebhook(sc, url, map[string]string{}, body)
	require.ErrorIs(t, err, core.ErrWebhookSignatureInvalid)
	_, err = core.ValidateAndStoreWebhook(sc, url,
		map[string]string{"X-Pagerduty-Signature": signature}, `{"event":{"event_type":"incident.resolved"}}`)
	require.ErrorIs(t, err, core.ErrWebhookSignatureInvalid)

	rejected := sigRows(t, db, sigPagerDuty)
	require.Len(t, rejected, 2)
	for _, r := range rejected {
		assert.Equal(t, "failed", r.Status)
		assert.Empty(t, r.Raw, "an unproven body is not stored")
	}
	assert.ElementsMatch(t, []string{
		"Rejected: X-PagerDuty-Signature header missing",
		"Rejected: signature does not match the saved signing secret",
	}, []string{rejected[0].Title, rejected[1].Title})

	rowID, err := core.ValidateAndStoreWebhook(sc, url,
		map[string]string{"X-Pagerduty-Signature": signature}, body)
	require.NoError(t, err)
	assert.NotEmpty(t, rowID)
	var stored sigRow
	require.NoError(t, db.Get(&stored, `select raw, processing_status, event_title from event_incoming_webhooks where id = $1`, rowID))
	assert.Equal(t, sigRow{Raw: body, Status: "pending", Title: ""}, stored)

	_, err = core.ValidateAndStoreWebhook(sc, "/api/webhooks/pagerduty?token=wrong",
		map[string]string{"X-Pagerduty-Signature": signature}, body)
	require.ErrorIs(t, err, core.ErrWebhookTokenInvalid, "a valid signature does not replace the token")
}

// An integration without a signing secret is unaffected, even when another of
// its encrypted fields cannot be decrypted.
func TestScenarioGrafanaWithoutSigningSecret(t *testing.T) {
	db, sc := sigSetup(t)
	rowID, err := core.ValidateAndStoreWebhook(sc, "/api/webhooks/grafana?token=grafana-token", map[string]string{}, `{"status":"firing","alerts":[]}`)
	require.NoError(t, err)
	assert.NotEmpty(t, rowID)
	assert.Len(t, sigRows(t, db, sigGrafanaNoSecret), 1)
}

// A saved secret that cannot be decrypted fails closed with an error the
// handler answers with 503, never by skipping the check.
func TestScenarioUndecryptableSigningSecret(t *testing.T) {
	db, sc := sigSetup(t)
	_, err := core.ValidateAndStoreWebhook(sc, "/api/webhooks/grafana?token=grafana-bad-token", map[string]string{}, `{"status":"firing","alerts":[]}`)
	require.Error(t, err)
	assert.NotErrorIs(t, err, core.ErrWebhookSignatureInvalid)
	assert.NotErrorIs(t, err, core.ErrWebhookTokenInvalid)
	assert.Contains(t, err.Error(), "signing secret of integration "+sigGrafanaBadKey+" could not be decrypted")
	assert.Empty(t, sigRows(t, db, sigGrafanaBadKey))
}
