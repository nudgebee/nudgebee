package integrations

import (
	"strconv"
	"strings"
	"time"

	"nudgebee/services/integrations/core"
)

const (
	WebhookConfigSigningSecret = "signing_secret"

	GrafanaWebhookConfigSignatureHeader = "signing_signature_header"
	GrafanaWebhookConfigTimestampHeader = "signing_timestamp_header"

	pagerDutySignatureHeader      = "X-PagerDuty-Signature"
	grafanaDefaultSignatureHeader = "X-Grafana-Alerting-Signature"
	grafanaMaxTimestampSkew       = 5 * time.Minute
)

func (m PagerDutyWebhook) SigningSecretField() string {
	return WebhookConfigSigningSecret
}

// VerifyWebhookSignature checks PagerDuty v3's "v1=<hex>" signatures over the
// raw body. While a secret is being rotated PagerDuty sends one per secret,
// comma-separated; any match is enough.
func (m PagerDutyWebhook) VerifyWebhookSignature(headers map[string]string, body []byte, secret string, _ []core.IntegrationConfigValue, _ time.Time) error {
	header := core.HeaderValue(headers, pagerDutySignatureHeader)
	if header == "" {
		return &core.WebhookSignatureError{Reason: pagerDutySignatureHeader + " header missing"}
	}
	var signatures []string
	for _, part := range strings.Split(header, ",") {
		if sig, ok := strings.CutPrefix(strings.TrimSpace(part), "v1="); ok {
			signatures = append(signatures, sig)
		}
	}
	if !core.MatchesHMACSHA256Hex(secret, body, signatures) {
		return &core.WebhookSignatureError{Reason: "signature does not match the saved signing secret"}
	}
	return nil
}

func (m GrafanaWebhook) SigningSecretField() string {
	return WebhookConfigSigningSecret
}

// VerifyWebhookSignature checks Grafana's hex HMAC-SHA256 signature. With a
// timestamp header configured Grafana signs "<unix seconds>:<body>" instead of
// the body, and the timestamp must be recent.
func (m GrafanaWebhook) VerifyWebhookSignature(headers map[string]string, body []byte, secret string, settings []core.IntegrationConfigValue, now time.Time) error {
	signatureHeader := strings.TrimSpace(core.ConfigValue(settings, GrafanaWebhookConfigSignatureHeader))
	if signatureHeader == "" {
		signatureHeader = grafanaDefaultSignatureHeader
	}
	signature := core.HeaderValue(headers, signatureHeader)
	if signature == "" {
		return &core.WebhookSignatureError{Reason: signatureHeader + " header missing"}
	}

	message := body
	if timestampHeader := strings.TrimSpace(core.ConfigValue(settings, GrafanaWebhookConfigTimestampHeader)); timestampHeader != "" {
		timestamp := strings.TrimSpace(core.HeaderValue(headers, timestampHeader))
		if timestamp == "" {
			return &core.WebhookSignatureError{Reason: timestampHeader + " header missing"}
		}
		seconds, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil {
			return &core.WebhookSignatureError{Reason: timestampHeader + " is not a Unix time in seconds"}
		}
		if skew := now.Sub(time.Unix(seconds, 0)); skew > grafanaMaxTimestampSkew || skew < -grafanaMaxTimestampSkew {
			return &core.WebhookSignatureError{Reason: "timestamp is more than 5 minutes from server time; check the sender's clock"}
		}
		message = append([]byte(timestamp+":"), body...)
	}

	if !core.MatchesHMACSHA256Hex(secret, message, []string{signature}) {
		return &core.WebhookSignatureError{Reason: "signature does not match the saved signing secret"}
	}
	return nil
}
