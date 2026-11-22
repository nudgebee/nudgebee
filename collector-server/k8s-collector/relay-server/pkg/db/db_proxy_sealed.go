package db

import (
	"encoding/json"
	"log/slog"
)

// foragerDatasourceConfigName is the config value api-server writes for a
// forager-auth integration: the allow-listed datasource config and, per
// linked account, the credentials sealed to that account's forager key
// (api-server integrations/core/forager_seal.go). The relay copies one
// account's sealed blob into the push and never opens it.
const foragerDatasourceConfigName = "forager_datasource"

// legacyProxyTypes are the integration types this builder knows how to push
// from their own config values. Any other type it is asked for is pushed
// only from a forager_datasource value, or not at all.
var legacyProxyTypes = map[string]bool{
	"http_proxy": true, "mcp_proxy": true, "mongodb_proxy": true, "kafka_proxy": true,
	"postgresql": true, "mysql": true, "clickhouse": true, "mssql": true, "oracle": true,
	"redis": true, "ssh": true, "mcp": true, "rabbitmq": true,
	"prometheus": true, "loki": true, "signoz": true,
}

type foragerDatasourceValue struct {
	Config   map[string]any `json:"config"`
	Accounts map[string]struct {
		Blob  string `json:"blob"`
		KeyID string `json:"key_id"`
	} `json:"accounts"`
	// Creds is the credentials encrypted at rest with the server key, written
	// when api-server's forager_seal_credentials is off (v1). The relay opens
	// it and pushes the credentials over TLS, as for Prometheus.
	Creds string `json:"creds"`
}

// foragerAuthDatasource builds the pushed datasource for accountID from a
// forager_datasource value. ok is false — and the datasource is left out of
// the push — when there is no value, it does not parse, or nothing is sealed
// for this account yet (api-server's reseal loop fills it in and pushes).
func foragerAuthDatasource(integrationID, integrationType, integrationName, accountID, raw string, decrypt func(string) (string, error)) (ProxyDatasource, bool) {
	if raw == "" {
		slog.Warn("proxy datasource has no sealed forager config; not pushed",
			"integration_id", integrationID, "type", integrationType, "account_id", accountID)
		return ProxyDatasource{}, false
	}
	var v foragerDatasourceValue
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v.Config == nil {
		slog.Error("unreadable sealed forager config; not pushed",
			"integration_id", integrationID, "account_id", accountID, "err", err)
		return ProxyDatasource{}, false
	}
	sealed, ok := v.Accounts[accountID]
	if !ok || sealed.Blob == "" {
		if v.Creds == "" {
			if _, auth := v.Config["auth_type"]; !auth {
				// The forager adds no auth to this datasource (Tempo with
				// auth "none"), so there are no credentials to seal or
				// store; push it as it is. api-server's builder does the same.
				return ProxyDatasource{
					ID: integrationID, Type: integrationType, ProxyType: "http-proxy", Name: integrationName,
					Config: v.Config, CredentialSource: "cloud_push",
				}, true
			}
			slog.Warn("nothing sealed or stored for this account yet; not pushed",
				"integration_id", integrationID, "account_id", accountID)
			return ProxyDatasource{}, false
		}
		creds, err := openAtRestCreds(decrypt, v.Creds)
		if err != nil {
			slog.Error("forager credentials unreadable; not pushed",
				"integration_id", integrationID, "account_id", accountID, "err", err)
			return ProxyDatasource{}, false
		}
		return ProxyDatasource{
			ID: integrationID, Type: integrationType, ProxyType: "http-proxy", Name: integrationName,
			Config: v.Config, CredentialSource: "cloud_push", Credentials: creds,
		}, true
	}
	return ProxyDatasource{
		ID:               integrationID,
		Type:             integrationType,
		ProxyType:        "http-proxy",
		Name:             integrationName,
		Config:           v.Config,
		CredentialSource: "cloud_push",
		CredentialsEnc:   sealed.Blob,
		EncKeyID:         sealed.KeyID,
	}, true
}

// openAtRestCreds decrypts the at-rest credentials of a forager_datasource
// value (api-server's common.Encrypt over their JSON) with the store's
// decrypter, which also tries the previous key during a key rotation.
func openAtRestCreds(decrypt func(string) (string, error), enc string) (map[string]string, error) {
	raw, err := decrypt(enc)
	if err != nil {
		return nil, err
	}
	var creds map[string]string
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return nil, err
	}
	return creds, nil
}
