package integrations

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strconv"
	"testing"
	"time"

	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sign(secret, message string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func requireRejected(t *testing.T, err error, reason string) {
	t.Helper()
	require.ErrorIs(t, err, core.ErrWebhookSignatureInvalid)
	var rejected *core.WebhookSignatureError
	require.ErrorAs(t, err, &rejected)
	assert.Contains(t, rejected.Reason, reason)
}

func TestPagerDutyWebhookSignature(t *testing.T) {
	const secret = "pd-secret"
	body := `{"event":{"event_type":"incident.triggered"}}`
	pd := PagerDutyWebhook{}
	verify := func(header string, payload string) error {
		headers := map[string]string{}
		if header != "" {
			// Go canonicalises the name to X-Pagerduty-Signature.
			headers["X-Pagerduty-Signature"] = header
		}
		return pd.VerifyWebhookSignature(headers, []byte(payload), secret, nil, time.Now())
	}

	assert.NoError(t, verify("v1="+sign(secret, body), body))
	assert.NoError(t, verify("v1="+sign("old-secret", body)+", v1="+sign(secret, body), body), "any signature may match while a secret is rotated")

	requireRejected(t, verify("", body), "X-PagerDuty-Signature header missing")
	requireRejected(t, verify("v1="+sign(secret, body), body+" "), "does not match")
	requireRejected(t, verify("v1="+sign("wrong", body), body), "does not match")
	requireRejected(t, verify(sign(secret, body), body), "does not match")
	requireRejected(t, verify("v2="+sign(secret, body), body), "does not match")
	requireRejected(t, verify("v1=not-hex", body), "does not match")
}

func TestGrafanaWebhookSignature(t *testing.T) {
	const secret = "grafana-secret"
	body := `{"status":"firing","alerts":[]}`
	now := time.Unix(1_800_000_000, 0)
	g := GrafanaWebhook{}

	t.Run("body only, default header", func(t *testing.T) {
		headers := map[string]string{"X-Grafana-Alerting-Signature": sign(secret, body)}
		assert.NoError(t, g.VerifyWebhookSignature(headers, []byte(body), secret, nil, now))

		requireRejected(t, g.VerifyWebhookSignature(headers, []byte(body+"x"), secret, nil, now), "does not match")
		requireRejected(t, g.VerifyWebhookSignature(map[string]string{}, []byte(body), secret, nil, now), "X-Grafana-Alerting-Signature header missing")
	})

	t.Run("renamed signature header", func(t *testing.T) {
		settings := []core.IntegrationConfigValue{{Name: GrafanaWebhookConfigSignatureHeader, Value: "X-My-Sig"}}
		headers := map[string]string{"X-My-Sig": sign(secret, body)}
		assert.NoError(t, g.VerifyWebhookSignature(headers, []byte(body), secret, settings, now))

		defaultOnly := map[string]string{"X-Grafana-Alerting-Signature": sign(secret, body)}
		requireRejected(t, g.VerifyWebhookSignature(defaultOnly, []byte(body), secret, settings, now), "X-My-Sig header missing")
	})

	t.Run("timestamp header", func(t *testing.T) {
		settings := []core.IntegrationConfigValue{{Name: GrafanaWebhookConfigTimestampHeader, Value: "X-Grafana-Alerting-Timestamp"}}
		signedAt := func(ts time.Time) map[string]string {
			stamp := strconv.FormatInt(ts.Unix(), 10)
			return map[string]string{
				"X-Grafana-Alerting-Signature": sign(secret, stamp+":"+body),
				"X-Grafana-Alerting-Timestamp": stamp,
			}
		}

		assert.NoError(t, g.VerifyWebhookSignature(signedAt(now.Add(-4*time.Minute)), []byte(body), secret, settings, now))
		assert.NoError(t, g.VerifyWebhookSignature(signedAt(now.Add(4*time.Minute)), []byte(body), secret, settings, now))

		requireRejected(t, g.VerifyWebhookSignature(signedAt(now.Add(-6*time.Minute)), []byte(body), secret, settings, now), "more than 5 minutes")
		requireRejected(t, g.VerifyWebhookSignature(signedAt(now.Add(6*time.Minute)), []byte(body), secret, settings, now), "more than 5 minutes")

		for _, extreme := range []int64{math.MaxInt64, math.MinInt64, math.MaxInt64 / 2, math.MinInt64 / 2} {
			stamp := strconv.FormatInt(extreme, 10)
			headers := map[string]string{
				"X-Grafana-Alerting-Signature": sign(secret, stamp+":"+body),
				"X-Grafana-Alerting-Timestamp": stamp,
			}
			requireRejected(t, g.VerifyWebhookSignature(headers, []byte(body), secret, settings, now), "more than 5 minutes")
		}

		bodyOnly := map[string]string{"X-Grafana-Alerting-Signature": sign(secret, body)}
		requireRejected(t, g.VerifyWebhookSignature(bodyOnly, []byte(body), secret, settings, now), "X-Grafana-Alerting-Timestamp header missing")

		replayed := signedAt(now)
		replayed["X-Grafana-Alerting-Timestamp"] = strconv.FormatInt(now.Add(time.Second).Unix(), 10)
		requireRejected(t, g.VerifyWebhookSignature(replayed, []byte(body), secret, settings, now), "does not match")

		notANumber := signedAt(now)
		notANumber["X-Grafana-Alerting-Timestamp"] = "yesterday"
		requireRejected(t, g.VerifyWebhookSignature(notANumber, []byte(body), secret, settings, now), "not a Unix time")
	})
}
