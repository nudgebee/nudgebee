package alertrule

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	neturl "net/url"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/integrations/promclient"
	"nudgebee/services/integrations/promforager"
	"nudgebee/services/integrations/signozclient"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// integrationConfigValue holds a single config key/value from integration_config_values.
type integrationConfigValue struct {
	Name        string
	Value       string
	IsEncrypted bool
}

// listIntegrationConfigValues fetches config values for a given integration type, tenant, and optional account.
// This is a local replacement for core.ListIntegrationConfigs to avoid import cycles.
func listIntegrationConfigValues(sc *security.RequestContext, accountId, integrationType string) ([]integrationConfigValue, error) {
	return listIntegrationConfigValuesWithSource(sc, accountId, integrationType, "")
}

// hasIntegrationWithSource reports whether the account has an integration of this type
// and source. Unlike listIntegrationConfigValuesWithSource it treats "no such row" as a
// normal answer (false, nil) rather than an error, so callers asking a question about
// configuration can tell an absent integration apart from a failed query.
func hasIntegrationWithSource(sc *security.RequestContext, accountId, integrationType, source string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, fmt.Errorf("failed to get database manager: %w", err)
	}

	var exists bool
	err = dbms.Db.Get(&exists, `
		SELECT EXISTS (
			SELECT 1
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
			WHERE i.type = $1
			  AND i.tenant_id = $2
			  AND ica.cloud_account_id = $3
			  AND i.source = $4
		)`, integrationType, sc.GetSecurityContext().GetTenantId(), accountId, source)
	if err != nil {
		return false, fmt.Errorf("failed to check for %s/%s integration: %w", integrationType, source, err)
	}
	return exists, nil
}

// listIntegrationConfigValuesWithSource is like listIntegrationConfigValues but optionally filters by source.
func listIntegrationConfigValuesWithSource(sc *security.RequestContext, accountId, integrationType, source string) ([]integrationConfigValue, error) {
	values, _, err := listIntegrationConfigValuesAndID(sc, accountId, integrationType, source)
	return values, err
}

// listIntegrationConfigValuesAndID also returns the integration row id, which
// the forager uses as the datasource key when the row defines none.
func listIntegrationConfigValuesAndID(sc *security.RequestContext, accountId, integrationType, source string) ([]integrationConfigValue, string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get database manager: %w", err)
	}

	tenantId := sc.GetSecurityContext().GetTenantId()

	// Build parameterized query
	args := []interface{}{integrationType, tenantId}
	query := `
		SELECT i.id::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
		WHERE i.type = $1 AND i.tenant_id = $2`

	paramIdx := 3
	if accountId != "" {
		query += fmt.Sprintf(" AND ica.cloud_account_id = $%d", paramIdx)
		args = append(args, accountId)
		paramIdx++
	}
	if source != "" {
		query += fmt.Sprintf(" AND i.source = $%d", paramIdx)
		args = append(args, source)
	}
	query += " LIMIT 1"

	var integrationId string
	err = dbms.Db.QueryRow(query, args...).Scan(&integrationId)
	if err != nil {
		return nil, "", fmt.Errorf("integration %s not found for account %s: %w", integrationType, accountId, err)
	}

	rows, err := dbms.Db.Queryx(
		`SELECT name::text, value::text, is_encrypted
		FROM integration_config_values
		WHERE integration_id = $1`, integrationId)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get config values: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var values []integrationConfigValue
	for rows.Next() {
		var name, value string
		var isEncrypted bool
		if err := rows.Scan(&name, &value, &isEncrypted); err != nil {
			slog.Error("alertrule: failed to scan config value", "error", err)
			continue
		}
		values = append(values, integrationConfigValue{
			Name:        name,
			Value:       value,
			IsEncrypted: isEncrypted,
		})
	}

	return values, integrationId, nil
}

// decryptConfigValue decrypts a config value if it's encrypted.
func decryptConfigValue(cfg integrationConfigValue) (string, error) {
	if cfg.IsEncrypted && cfg.Value != "" {
		return common.Decrypt(cfg.Value)
	}
	return cfg.Value, nil
}

// getDatadogConfigs returns (apiKey, appKey, site) for a Datadog integration.
func getDatadogConfigs(sc *security.RequestContext, accountId string) (string, string, string, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "datadog")
	if err != nil {
		return "", "", "", fmt.Errorf("failed to list datadog integration configs: %w", err)
	}

	var apiKey, appKey, site string
	viaForager := false
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return "", "", "", fmt.Errorf("failed to decrypt datadog config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "api_key":
			apiKey = value
		case "app_key":
			appKey = value
		case "site":
			site = value
		case "connection_mode":
			viaForager = strings.TrimSpace(value) == "vm_agent"
		}
	}
	if viaForager {
		// Monitor reads and writes would dial Datadog from this process.
		return "", "", "", fmt.Errorf("datadog alert rules are not available through the proxy agent yet")
	}

	if site == "" {
		site = "api.datadoghq.com"
	}

	return apiKey, appKey, site, nil
}

// getNewRelicConfigs returns (apiKey, nrAccountId, region) for a New Relic integration.
func getNewRelicConfigs(sc *security.RequestContext, accountId string) (string, string, string, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "newrelic")
	if err != nil {
		return "", "", "", fmt.Errorf("failed to list newrelic integration configs: %w", err)
	}

	var apiKey, nrAccountId, region string
	viaForager := false
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return "", "", "", fmt.Errorf("failed to decrypt newrelic config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "api_key":
			apiKey = value
		case "account_nr_id":
			nrAccountId = value
		case "region":
			region = value
		case "connection_mode":
			viaForager = strings.TrimSpace(value) == "vm_agent"
		}
	}
	if viaForager {
		// Alert-policy calls would dial NerdGraph from this process.
		return "", "", "", fmt.Errorf("new relic alert rules are not available through the proxy agent yet")
	}

	return apiKey, nrAccountId, region, nil
}

// getNewRelicEndpoint returns the appropriate API endpoint based on region.
func getNewRelicEndpoint(region string) string {
	if region == "EU" {
		return "api.eu.newrelic.com"
	}
	return "api.newrelic.com"
}

// getDynatraceConfigs returns (apiToken, baseUrl) for a Dynatrace integration.
func getDynatraceConfigs(sc *security.RequestContext, accountId string) (string, string, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "dynatrace")
	if err != nil {
		return "", "", fmt.Errorf("failed to list dynatrace integration configs: %w", err)
	}

	var apiToken, baseURL string
	viaForager := false
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return "", "", fmt.Errorf("failed to decrypt dynatrace config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "api_token":
			apiToken = value
		case "base_url":
			baseURL = value
		case "connection_mode":
			viaForager = strings.TrimSpace(value) == "vm_agent"
		}
	}
	if viaForager {
		// Settings API calls would dial Dynatrace from this process.
		return "", "", fmt.Errorf("dynatrace alert rules are not available through the proxy agent yet")
	}

	return apiToken, baseURL, nil
}

// splunkO11yConfig holds Splunk Observability Platform connection config.
type splunkO11yConfig struct {
	Realm       string
	AccessToken string
}

// getSplunkO11yConfigs returns Splunk Observability Platform configs.
func getSplunkO11yConfigs(sc *security.RequestContext, accountId string) (splunkO11yConfig, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "splunk_observability_platform")
	if err != nil {
		return splunkO11yConfig{}, fmt.Errorf("failed to list splunk integration configs: %w", err)
	}

	var realm, accessToken string
	viaForager := false
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return splunkO11yConfig{}, fmt.Errorf("failed to decrypt splunk config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "realm":
			realm = value
		case "access_token":
			accessToken = value
		case "connection_mode":
			viaForager = strings.TrimSpace(value) == "vm_agent"
		}
	}
	if viaForager {
		// Detector API calls would dial Splunk Observability Cloud from this process.
		return splunkO11yConfig{}, fmt.Errorf("splunk observability cloud alert rules are not available through the proxy agent yet")
	}

	return splunkO11yConfig{Realm: realm, AccessToken: accessToken}, nil
}

// elasticsearchConfig holds Elasticsearch connection config.
type elasticsearchConfig struct {
	Url      string
	Username string
	Password string
	AuthType string
	ApiKey   string
	// KibanaUrl is the Kibana endpoint (:5601 by convention), which is a
	// different host and port from Url (:9200). Optional: only rule listing
	// needs it, and it cannot be derived from the Elasticsearch URL.
	KibanaUrl string
	// TlsSkipVerify mirrors the integration's es_tls_skip_verify. Self-hosted
	// Elastic commonly serves a self-signed certificate — it is the ECK default
	// — so without honouring this, rule listing fails at the TLS handshake for
	// exactly the deployments most likely to need it.
	TlsSkipVerify bool
}

// lokiRulerConfig is the resolved connection for the Loki ruler API.
type lokiRulerConfig struct {
	Url string
	// RulesUrl is the ruler endpoint when it is a separate service from the query
	// endpoint; empty means the ruler shares Url (single-binary Loki).
	RulesUrl string
	// AuthType mirrors the integration form's loki_auth_type; only the selected
	// method's credential is sent.
	AuthType    string
	Username    string
	Password    string
	BearerToken string
	TenantID    string
	Headers     map[string]string
}

// RulerBaseURL returns the base URL ruler calls should target.
func (c *lokiRulerConfig) RulerBaseURL() string {
	if c.RulesUrl != "" {
		return c.RulesUrl
	}
	return c.Url
}

// getLokiConfigs returns Loki configs (user-sourced integrations only). Agent-sourced
// rows carry no URL — LokiAlertRuleSource serves those over the relay instead.
func getLokiConfigs(sc *security.RequestContext, accountId string) (*lokiRulerConfig, error) {
	configs, err := listIntegrationConfigValuesWithSource(sc, accountId, "loki", "user")
	if err != nil {
		return nil, fmt.Errorf("failed to get loki integration: %w", err)
	}

	cfg := &lokiRulerConfig{Headers: map[string]string{}}
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt loki config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "connection_mode":
			// Rules are read and written over Loki's ruler API from this process; a Loki
			// behind a forager is not reachable here, and the forager carries no rules API.
			if value == "vm_agent" {
				return nil, fmt.Errorf("loki alert rules are not supported for a Loki reached through a forager")
			}
		case "loki_url":
			cfg.Url = strings.TrimRight(strings.TrimSpace(value), "/")
		case "loki_rules_url":
			cfg.RulesUrl = strings.TrimRight(strings.TrimSpace(value), "/")
		case "loki_auth_type":
			cfg.AuthType = strings.TrimSpace(value)
		case "loki_username":
			cfg.Username = strings.TrimSpace(value)
		case "loki_password":
			cfg.Password = value
		case "loki_bearer_token":
			cfg.BearerToken = strings.TrimSpace(value)
		case "loki_tenant_id":
			cfg.TenantID = strings.TrimSpace(value)
		case "loki_headers":
			headers := map[string]string{}
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				if err := json.Unmarshal([]byte(trimmed), &headers); err != nil {
					return nil, fmt.Errorf("loki integration has invalid loki_headers: %w", err)
				}
			}
			cfg.Headers = headers
		}
	}

	// Integrations saved before the auth selector existed carry no loki_auth_type.
	if cfg.AuthType == "" {
		switch {
		case cfg.Username != "" && cfg.Password != "":
			cfg.AuthType = "basic"
		case cfg.BearerToken != "":
			cfg.AuthType = "bearer_token"
		default:
			cfg.AuthType = "none"
		}
	}

	if cfg.Url == "" {
		return nil, fmt.Errorf("missing required loki configuration values")
	}
	return cfg, nil
}

// getElasticsearchConfigs returns Elasticsearch configs (user-sourced integrations only).
func getElasticsearchConfigs(sc *security.RequestContext, accountId string) (*elasticsearchConfig, error) {
	configs, err := listIntegrationConfigValuesWithSource(sc, accountId, "ES", "user")
	if err != nil {
		return nil, fmt.Errorf("failed to get elasticsearch integration: %w", err)
	}

	cfg := &elasticsearchConfig{AuthType: "basic"}
	viaForager := false
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt elasticsearch config %s: %w", c.Name, err)
		}
		// The `elasticsearch_*` spellings never matched anything: the ES
		// integration stores its values as `url` / `username` / `password` /
		// `auth_type` (see integrations/elasticsearch.go ConfigSchema), so this
		// function previously always failed with "missing required
		// elasticsearch configuration values" and the Watcher-based
		// create/update/delete path could never have run. Both spellings are
		// accepted so any row written under the old names still resolves.
		switch c.Name {
		case "url", "elasticsearch_url":
			cfg.Url = value
		case "username", "elasticsearch_username":
			cfg.Username = value
		case "password", "elasticsearch_password":
			cfg.Password = value
		case "auth_type", "elasticsearch_auth_type":
			cfg.AuthType = value
		case "api_key":
			cfg.ApiKey = value
		case "kibana_url":
			cfg.KibanaUrl = value
		case "es_tls_skip_verify":
			cfg.TlsSkipVerify = strings.EqualFold(strings.TrimSpace(value), "true")
		case "connection_mode":
			viaForager = strings.TrimSpace(value) == "vm_agent"
		}
	}
	if viaForager {
		// Watcher and Kibana calls would dial the cluster from this process.
		return nil, fmt.Errorf("elasticsearch alert rules are not available through the proxy agent yet")
	}

	// An API key is a complete credential on its own, so username/password are
	// only required when they are the auth method.
	if cfg.Url == "" || (cfg.ApiKey == "" && (cfg.Username == "" || cfg.Password == "")) {
		return nil, fmt.Errorf("missing required elasticsearch configuration values")
	}
	cfg.Url = strings.TrimRight(cfg.Url, "/")
	cfg.KibanaUrl = strings.TrimRight(cfg.KibanaUrl, "/")

	if cfg.AuthType == "" {
		cfg.AuthType = "basic"
	}

	return cfg, nil
}

// getSignozCredentials returns the credentials of the account's user-configured
// SigNoz. Logging in, and which login API to use, is left to signozclient, the
// same client the logs source uses; only the selected auth type's secret is
// read, and stored secrets are decrypted.
func getSignozCredentials(sc *security.RequestContext, accountId string) (signozclient.Credentials, error) {
	configs, err := listIntegrationConfigValuesWithSource(sc, accountId, "signoz", "user")
	if err != nil {
		return signozclient.Credentials{}, fmt.Errorf("failed to get signoz integration: %w", err)
	}
	stored := map[string]integrationConfigValue{}
	for _, c := range configs {
		stored[c.Name] = c
	}
	// Alert rules are managed over SigNoz's API from this process; a SigNoz
	// behind a forager is not reachable here, and the forager carries no rules API.
	if stored["connection_mode"].Value == "vm_agent" {
		return signozclient.Credentials{}, fmt.Errorf("signoz alert rules are not supported for a SigNoz reached through a forager")
	}

	creds := signozclient.Credentials{
		BaseURL:  strings.TrimRight(strings.TrimSpace(stored["signoz_url"].Value), "/"),
		Mode:     stored["signoz_mode"].Value,
		AuthType: stored["signoz_auth_type"].Value,
		Email:    stored["signoz_username"].Value,
	}
	if creds.AuthType == "" {
		creds.AuthType = signozclient.AuthPassword
	}
	secretName := "signoz_password"
	if creds.AuthType == signozclient.AuthAPIKey {
		secretName = "signoz_api_key"
	}
	secret, err := decryptConfigValue(stored[secretName])
	if err != nil {
		return signozclient.Credentials{}, fmt.Errorf("failed to decrypt %s: %w", secretName, err)
	}
	if creds.AuthType == signozclient.AuthAPIKey {
		creds.APIKey = secret
	} else {
		creds.Password = secret
	}

	if creds.BaseURL == "" || secret == "" || (creds.AuthType != signozclient.AuthAPIKey && creds.Email == "") {
		return signozclient.Credentials{}, fmt.Errorf("missing required signoz configuration values")
	}
	return creds, nil
}

// listWebhookTokens returns the tokens of the account's enabled webhook
// integrations of integrationType (signoz_webhook, splunk_observability_webhook).
// A provider-side notification channel belongs to this account only when its URL
// carries one of them: the token, not the path, is what the webhook receiver
// resolves the account from.
func listWebhookTokens(sc *security.RequestContext, accountId, integrationType string) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}
	var tokens []string
	err = dbms.Db.Select(&tokens, `
		SELECT DISTINCT icv.value::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		JOIN integration_config_values icv ON icv.integration_id = i.id AND icv.name = 'token'
		WHERE i.type = $3 AND i.status = 'enabled'
		  AND i.tenant_id = $1 AND ica.cloud_account_id = $2 AND icv.value <> ''`,
		sc.GetSecurityContext().GetTenantId(), accountId, integrationType)
	if err != nil {
		return nil, fmt.Errorf("failed to list %s integrations: %w", integrationType, err)
	}
	return tokens, nil
}

// getGrafanaConfigs returns (grafanaUrl, apiToken) for a Grafana integration.
func getGrafanaConfigs(sc *security.RequestContext, accountId string) (string, string, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "grafana")
	if err != nil {
		return "", "", fmt.Errorf("failed to get grafana integration: %w", err)
	}

	var grafanaUrl, apiToken string
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return "", "", fmt.Errorf("failed to decrypt grafana config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "grafana_url":
			grafanaUrl = value
		case "grafana_api_token":
			apiToken = value
		}
	}

	if grafanaUrl == "" || apiToken == "" {
		return "", "", fmt.Errorf("missing required Grafana configuration (grafana_url, grafana_api_token)")
	}

	return grafanaUrl, apiToken, nil
}

// getChronosphereConfigs returns (chronosphereUrl, bearerToken) for a Chronosphere integration.
func getChronosphereConfigs(sc *security.RequestContext, accountId string) (string, string, error) {
	configs, err := listIntegrationConfigValues(sc, accountId, "chronosphere")
	if err != nil {
		return "", "", fmt.Errorf("failed to get chronosphere integration: %w", err)
	}

	var chronoUrl, bearerToken string
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return "", "", fmt.Errorf("failed to decrypt chronosphere config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "connection_mode":
			if strings.TrimSpace(value) == "vm_agent" {
				// Monitors are written from this process, not through the proxy agent.
				return "", "", fmt.Errorf("chronosphere alert rules are not available through the proxy agent yet")
			}
		case "chronosphere_url":
			chronoUrl = value
		case "chronosphere_token":
			bearerToken = value
		}
	}

	if chronoUrl == "" || bearerToken == "" {
		return "", "", fmt.Errorf("missing required Chronosphere configuration (chronosphere_url, chronosphere_token)")
	}

	return chronoUrl, bearerToken, nil
}

// getPrometheusUserConfig loads the account's user-source Prometheus row into the
// shared client config. Like getLokiConfigs, this reads the row locally: the
// package cannot import integrations (eventrule → alertrule → integrations →
// eventrule), so the row is read here and handed to promclient, which holds the
// one auth implementation the metric queries also use.
func getPrometheusUserConfig(sc *security.RequestContext, accountId string) (promclient.PrometheusUserConfig, error) {
	// Same hazard as getCubeAPMConfigs: the cloud_account_id filter is conditional
	// and the query ends in LIMIT 1, so an empty accountId resolves to an arbitrary
	// user Prometheus in the tenant and the rule lands in the wrong account's ruler.
	// CreateEventRule reaches here with an empty account for super admins, whom
	// HasAccountAccess lets through for any account id.
	if accountId == "" {
		return promclient.PrometheusUserConfig{}, fmt.Errorf("account_id is required to resolve a Prometheus integration")
	}

	configs, integrationID, err := listIntegrationConfigValuesAndID(sc, accountId, "prometheus", "user")
	if err != nil {
		return promclient.PrometheusUserConfig{}, fmt.Errorf("failed to get prometheus integration: %w", err)
	}

	values := make(map[string]string, len(configs))
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return promclient.PrometheusUserConfig{}, fmt.Errorf("failed to decrypt prometheus config %s: %w", c.Name, err)
		}
		values[c.Name] = value
	}

	cfg, err := promclient.NewPrometheusUserConfig(values)
	if err != nil {
		return cfg, fmt.Errorf("prometheus integration has invalid settings: %w", err)
	}
	if cfg.URL == "" {
		return cfg, fmt.Errorf("missing required prometheus configuration values")
	}
	if cfg.ViaForager {
		// Same datasource key the metric-query loader uses: the row's own
		// datasource_key, else the integration id.
		datasourceKey := values["datasource_key"]
		if datasourceKey == "" {
			datasourceKey = integrationID
		}
		cfg.ProxyTransport = promforager.NewTransport(accountId, datasourceKey, values["agent_type"])
	}
	return cfg, nil
}

// cubeAPMConn holds CubeAPM connection config for alert-rule management.
//
// Duplicated from integrations.CubeAPMConfig rather than reused: this package
// cannot import integrations (integrations → event → triage → alertrule is an
// import cycle), which is the same reason listIntegrationConfigValues exists.
// Only the fields alert-rule management needs are carried — the query URL is here
// solely to explain, in the error, why the admin URL could not be derived.
type cubeAPMConn struct {
	QueryURL   string
	AdminURL   string
	AdminToken string
}

// CubeAPM port pair. The admin API is a separate server from the query API, and
// on a standard deployment they differ only by port — so an unset admin URL is
// derived rather than demanded.
const (
	cubeAPMQueryPort = "3140"
	cubeAPMAdminPort = "3199"
)

// getCubeAPMConfigs returns CubeAPM connection config for alert-rule management.
func getCubeAPMConfigs(sc *security.RequestContext, accountId string) (cubeAPMConn, error) {
	// listIntegrationConfigValues is always tenant-scoped, but its
	// cloud_account_id filter is conditional and the query ends in LIMIT 1 — so an
	// empty accountId returns an arbitrary CubeAPM integration from the tenant
	// rather than none, and alert rules would be written to the wrong account's
	// CubeAPM.
	if accountId == "" {
		return cubeAPMConn{}, fmt.Errorf("account_id is required to resolve a CubeAPM integration")
	}

	configs, err := listIntegrationConfigValues(sc, accountId, "cubeapm")
	if err != nil {
		return cubeAPMConn{}, fmt.Errorf("failed to list cubeapm integration configs: %w", err)
	}

	var conn cubeAPMConn
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return cubeAPMConn{}, fmt.Errorf("failed to decrypt cubeapm config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "connection_mode":
			if strings.TrimSpace(value) == "vm_agent" {
				// The admin API is a second host the proxy agent does not reach.
				return cubeAPMConn{}, fmt.Errorf("cubeapm alert rules are not available through the proxy agent yet")
			}
		case "cubeapm_url":
			conn.QueryURL = normalizeCubeAPMBaseURL(value, cubeAPMQueryPort)
		case "cubeapm_admin_url":
			conn.AdminURL = normalizeCubeAPMBaseURL(value, cubeAPMAdminPort)
		case "cubeapm_admin_token":
			conn.AdminToken = strings.TrimSpace(value)
		}
	}

	if conn.AdminURL == "" {
		conn.AdminURL = deriveCubeAPMAdminBaseURL(conn.QueryURL)
	}
	return conn, nil
}

// normalizeCubeAPMBaseURL strips any path/query/fragment so a URL pasted from the
// browser still resolves. The port is preserved deliberately — for CubeAPM it
// selects which server answers.
//
// An http:// URL with no port gets defaultPort; https:// is left alone because
// it means a TLS-terminating proxy on 443. Must match integrations'
// normalizeCubeAPMURL, or queries and alert rules resolve different hosts.
func normalizeCubeAPMBaseURL(raw, defaultPort string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	host := parsed.Host
	if parsed.Scheme == "http" && parsed.Port() == "" && defaultPort != "" {
		host = net.JoinHostPort(parsed.Hostname(), defaultPort)
	}
	return parsed.Scheme + "://" + host
}

// deriveCubeAPMAdminBaseURL turns a query URL into the admin URL by swapping the
// port. Returns "" when the query URL is on a non-standard port: guessing there
// would silently target whatever else is listening, so the caller asks the
// operator for the admin URL explicitly instead.
func deriveCubeAPMAdminBaseURL(queryURL string) string {
	parsed, err := neturl.Parse(queryURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || port != cubeAPMQueryPort {
		return ""
	}
	return parsed.Scheme + "://" + net.JoinHostPort(host, cubeAPMAdminPort)
}

// cubeAPMAdminHeaders builds the header set for an admin API call. The
// Authorization header is omitted entirely when no token is configured: CubeAPM's
// http-token-admin setting is optional, and sending `Bearer ` with an empty value
// is a malformed credential rather than an absent one.
func cubeAPMAdminHeaders(token string) map[string]string {
	headers := map[string]string{"Content-Type": "application/json"}
	if token = strings.TrimSpace(token); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return headers
}

// solarWindsConn holds the SolarWinds connection config for alert-rule management.
//
// Duplicated from integrations.GetSolarWindsConfigs rather than reused, for the
// same reason cubeAPMConn is: this package cannot import integrations
// (integrations → event → triage → alertrule is an import cycle).
type solarWindsConn struct {
	APIToken   string
	DataCenter string
}

// SolarWinds data centers, mirroring integrations/solarwinds.go. An unknown one
// is rejected rather than interpolated, because the result would be a hostname
// that does not resolve and an error that blames the network.
var solarWindsDataCenters = map[string]bool{
	"na-01": true, "na-02": true, "eu-01": true, "ap-01": true,
}

// solarWindsDefaultDataCenter matches the integrations package's default for an
// integration saved before the field existed.
const solarWindsDefaultDataCenter = "na-01"

// getSolarWindsConfigs returns the SolarWinds connection config for alert-rule
// management.
func getSolarWindsConfigs(sc *security.RequestContext, accountId string) (solarWindsConn, error) {
	// listIntegrationConfigValues is always tenant-scoped, but its
	// cloud_account_id filter is conditional and the query ends in LIMIT 1 — so an
	// empty accountId returns an arbitrary SolarWinds integration from the tenant
	// rather than none, and an alert would be read or written in the wrong
	// account's SolarWinds organisation.
	if accountId == "" {
		return solarWindsConn{}, fmt.Errorf("account_id is required to resolve a SolarWinds integration")
	}

	configs, err := listIntegrationConfigValues(sc, accountId, "solarwinds")
	if err != nil {
		return solarWindsConn{}, fmt.Errorf("failed to list solarwinds integration configs: %w", err)
	}

	conn := solarWindsConn{DataCenter: solarWindsDefaultDataCenter}
	for _, c := range configs {
		value, err := decryptConfigValue(c)
		if err != nil {
			return solarWindsConn{}, fmt.Errorf("failed to decrypt solarwinds config %s: %w", c.Name, err)
		}
		switch c.Name {
		case "connection_mode":
			if strings.TrimSpace(value) == "vm_agent" {
				// The GraphQL alert API is called from this process, not through the proxy agent.
				return solarWindsConn{}, fmt.Errorf("solarwinds alert rules are not available through the proxy agent yet")
			}
		case "api_token":
			conn.APIToken = strings.TrimSpace(value)
		case "data_center":
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				conn.DataCenter = trimmed
			}
		}
	}

	if conn.APIToken == "" {
		return solarWindsConn{}, fmt.Errorf("the SolarWinds integration for account %s has no api_token", accountId)
	}
	if !solarWindsDataCenters[conn.DataCenter] {
		return solarWindsConn{}, fmt.Errorf("unknown SolarWinds data center %q on the integration for account %s", conn.DataCenter, accountId)
	}
	return conn, nil
}

// graphQLURL is the /v1/tfproxy endpoint for this connection's data center.
//
// The base-URL shape is duplicated from integrations.SolarWindsAPIBaseURL for
// the import-cycle reason above; keep the two in step.
func (c solarWindsConn) graphQLURL() string {
	return fmt.Sprintf("https://api.%s.cloud.solarwinds.com/v1/tfproxy", c.DataCenter)
}
