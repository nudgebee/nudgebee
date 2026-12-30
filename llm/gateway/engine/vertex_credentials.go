package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// googleTokenURI replaces the token_uri in tenant keys, so a key cannot choose where we connect.
const googleTokenURI = "https://oauth2.googleapis.com/token"

// SanitizeVertexServiceAccountJSON accepts only service_account keys and rebuilds them from known
// fields. It is an allowlist: other types and fields can name local files or URLs (SR-127).
func SanitizeVertexServiceAccountJSON(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("service_account_json is empty")
	}
	var sa struct {
		Type         string `json:"type"`
		ProjectID    string `json:"project_id"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
		ClientID     string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(raw), &sa); err != nil {
		return "", fmt.Errorf("must be valid JSON (paste the full service-account key)")
	}
	if sa.Type != "service_account" {
		if sa.Type == "" {
			return "", fmt.Errorf(`does not look like a service-account key (missing "type": "service_account")`)
		}
		return "", fmt.Errorf("unsupported credential type %q: only a service_account key is accepted", sa.Type)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return "", fmt.Errorf("does not look like a service-account key (missing client_email/private_key)")
	}
	clean, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     sa.ProjectID,
		"private_key_id": sa.PrivateKeyID,
		"private_key":    sa.PrivateKey,
		"client_email":   sa.ClientEmail,
		"client_id":      sa.ClientID,
		"token_uri":      googleTokenURI,
	})
	if err != nil {
		return "", fmt.Errorf("could not re-serialize service-account key: %w", err)
	}
	return string(clean), nil
}
