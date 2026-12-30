package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/services/internal/database"

	"github.com/google/uuid"
)

// ErrWebhookSignatureInvalid: the integration has a signing secret saved and the
// delivery's signature is missing, wrong or stale. The public webhook handler
// answers it with 401.
var ErrWebhookSignatureInvalid = errors.New("integrations: webhook signature invalid")

// WebhookSignatureError is why a delivery's signature was refused. Reason is
// safe to return to the sender.
type WebhookSignatureError struct {
	Reason string
}

func (e *WebhookSignatureError) Error() string {
	return "webhook signature rejected: " + e.Reason
}

func (e *WebhookSignatureError) Unwrap() error {
	return ErrWebhookSignatureInvalid
}

// WebhookSignatureVerifier is implemented by integrations whose sender can sign
// each delivery. Deliveries are checked only once a secret is saved in
// SigningSecretField; until then the token alone is enough, as for every other
// webhook integration.
type WebhookSignatureVerifier interface {
	SigningSecretField() string
	// VerifyWebhookSignature returns a *WebhookSignatureError when body is not
	// signed with secret. settings are the stored config values; only plain
	// (unencrypted) fields may be read from them.
	VerifyWebhookSignature(headers map[string]string, body []byte, secret string, settings []IntegrationConfigValue, now time.Time) error
}

// WebhookSenderVerifier is implemented by integrations whose sender proves who
// it is without a secret shared with us, such as a token signed by the
// sender's identity provider. The integration decides from its settings
// whether the check is on; when it is off VerifyWebhookSender returns nil.
// A refusal is a *WebhookSignatureError, answered and recorded like a bad
// signature; any other error means the check could not run (503).
type WebhookSenderVerifier interface {
	VerifyWebhookSender(headers map[string]string, settings []IntegrationConfigValue, now time.Time) error
}

// HeaderValue returns the value of the named header, matched case-insensitively.
func HeaderValue(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// MatchesHMACSHA256Hex reports whether any of signatures is the hex HMAC-SHA256
// of message under secret. Comparison is constant time.
func MatchesHMACSHA256Hex(secret string, message []byte, signatures []string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(message)
	expected := mac.Sum(nil)
	matched := false
	for _, s := range signatures {
		got, err := hex.DecodeString(strings.TrimSpace(s))
		if err != nil {
			continue
		}
		if hmac.Equal(got, expected) {
			matched = true
		}
	}
	return matched
}

// verifyWebhookSignature checks the delivery against the integration's signing
// secret, if it has one. A secret that is saved but cannot be decrypted is an
// error, not a skip: verification must never turn itself off.
func verifyWebhookSignature(dbms *database.DatabaseManager, info *webhookIntegrationInfo, headers map[string]string, body string, now time.Time) error {
	integration, found := GetIntegration(info.IntegrationType)
	if !found {
		return nil
	}
	verifier, signs := integration.(WebhookSignatureVerifier)
	senderVerifier, provesSender := integration.(WebhookSenderVerifier)
	if !signs && !provesSender {
		return nil
	}
	settings, err := loadIntegrationConfigValues(dbms, info.IntegrationID)
	if err != nil {
		return fmt.Errorf("integrations: failed to load signing settings: %w", err)
	}
	if provesSender {
		if err := senderVerifier.VerifyWebhookSender(headers, settings, now); err != nil {
			return err
		}
	}
	if !signs {
		return nil
	}
	field := verifier.SigningSecretField()
	for _, v := range settings {
		if v.Name != field || v.Value == "" {
			continue
		}
		secret, err := storedValuePlaintext(v.Value, v.IsEncrypted)
		if err != nil {
			return fmt.Errorf("integrations: signing secret of integration %s could not be decrypted: %w", info.IntegrationID, err)
		}
		if secret == "" {
			return nil
		}
		return verifier.VerifyWebhookSignature(headers, []byte(body), secret, settings, now)
	}
	return nil
}

// storeRejectedWebhook records a refused delivery in the integration's Activity
// Log so a wrong secret is visible. The body is not kept: it was not proven to
// come from the sender.
func storeRejectedWebhook(dbms *database.DatabaseManager, info *webhookIntegrationInfo, requestUrl string, rejected *WebhookSignatureError) {
	title := "Rejected: " + rejected.Reason
	_, err := dbms.Db.Exec(`INSERT INTO event_incoming_webhooks(id, tenant_id, account_id, integration_id, integration_type, webhook_id, event_type, event_id, event_url, event_status, event_priority, event_created_at, event_title, event_description, raw, processing_status, processing_error, request_url)
		VALUES ($1, $2, $3, $4, $5, '', '', '', '', '', '', $6, $7, '', '', $8, $9, $10)`,
		uuid.NewString(), info.TenantID, nullableAccountID(info.AccountID), info.IntegrationID, info.IntegrationType,
		time.Now(), title, webhookProcessingStatusFailed, rejected.Error(), webhookURLForStorage(requestUrl))
	if err != nil {
		slog.Error("integrations: failed to record rejected webhook", "integration_id", info.IntegrationID, "error", err)
	}
}
