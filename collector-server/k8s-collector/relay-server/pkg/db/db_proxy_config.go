package db

import (
	"context"
	"strconv"
	"strings"
)

// QueryProxyDatasources queries all proxy integration configs for an account,
// decrypts credentials, and returns them ready to push to the proxy agent.
// This mirrors the API server's queryProxyDatasources logic, and must list the same
// integration types: the sync it feeds replaces the agent's whole datasource list, so a
// type this query does not know is removed from the agent on every reconnect.
func (p *pgStore) QueryProxyDatasources(ctx context.Context, accountID string) ([]ProxyDatasource, error) {
	integrations, err := p.listProxyIntegrations(ctx, accountID)
	if err != nil {
		return nil, err
	}

	var datasources []ProxyDatasource

	for _, integration := range integrations {
		integrationID, integrationType, integrationName := integration.id, integration.typ, integration.name

		configMap := map[string]any{}
		credentials := map[string]string{}
		var proxyType, credentialSource, credentialRef, foragerDS string

		if err := func() error {
			configRows, err := p.db.QueryxContext(ctx, `
				SELECT name::text, value::text, is_encrypted
				FROM integration_config_values
				WHERE integration_id = $1
			`, integrationID)
			if err != nil {
				return err
			}
			defer func() { _ = configRows.Close() }()

			for configRows.Next() {
				var name, value string
				var isEncrypted bool
				if err := configRows.Scan(&name, &value, &isEncrypted); err != nil {
					continue
				}

				if isEncrypted && value != "" {
					decrypted, err := p.decrypt(value)
					if err != nil {
						continue
					}
					value = decrypted
				}

				switch name {
				case "proxy_type":
					proxyType = value
				case "credential_source":
					credentialSource = value
				case "secret_ref":
					credentialRef = value
				case foragerDatasourceConfigName:
					foragerDS = value
				case "username", "password", "bearer_token", "custom_header_name", "custom_header_value",
					"private_key", "passphrase", "sasl_username", "sasl_password":
					credentials[name] = value
				case "account_id", "integration_config_name", "connection_mode", "k8s_secret",
					"agent_type", "datasource_key":
					// Skip meta fields
				default:
					configMap[name] = coerceConfigValue(name, value)
				}
			}
			if err := configRows.Err(); err != nil {
				return err
			}
			return nil
		}(); err != nil {
			continue
		}

		// A forager-auth integration (api-server forager_seal.go) is pushed
		// only from its sealed forager_datasource value: the relay never reads
		// its plaintext credentials. Any type this builder does not know the
		// old way gets the same treatment, so a type added to the query
		// before this switch learns it is left out rather than pushed from
		// its plaintext config.
		if foragerDS != "" || !legacyProxyTypes[strings.ToLower(integrationType)] {
			if ds, ok := foragerAuthDatasource(integrationID, integrationType, integrationName, accountID, foragerDS, p.decrypt); ok {
				datasources = append(datasources, ds)
			}
			continue
		}

		if credentialSource == "" {
			credentialSource = "cloud_push"
		}

		// Derive proxy_type if not explicitly set
		switch proxyType {
		case "":
			switch strings.ToLower(integrationType) {
			case "http_proxy":
				proxyType = "http-proxy"
			case "mcp_proxy", "mcp":
				proxyType = "mcp-proxy"
			case "ssh":
				proxyType = "ssh-proxy"
			case "mongodb_proxy":
				proxyType = "mongo-proxy"
			case "kafka_proxy":
				proxyType = "kafka-proxy"
			case "postgresql", "mysql", "clickhouse", "mssql", "oracle":
				proxyType = "db-proxy"
				configMap["db_type"] = strings.ToLower(integrationType)
			case "redis":
				proxyType = "redis-proxy"
			case "rabbitmq":
				proxyType = "rabbitmq-proxy"
			case "prometheus", "loki", "signoz":
				// Ride the agent's generic http proxy; the datasource type stays the
				// integration type so the agent applies its Prometheus health check.
				proxyType = "http-proxy"
			}
		case "db-proxy":
			// Ensure db_type is set for db-proxy
			if _, ok := configMap["db_type"]; !ok {
				configMap["db_type"] = strings.ToLower(integrationType)
			}
		}

		switch strings.ToLower(integrationType) {
		case "prometheus":
			normalizePrometheusProxyDatasource(configMap, credentials)
		case "loki":
			normalizeLokiProxyDatasource(configMap, credentials)
		case "signoz":
			normalizeSignozProxyDatasource(configMap)
		}

		datasources = append(datasources, ProxyDatasource{
			ID:               integrationID,
			Type:             integrationType,
			ProxyType:        proxyType,
			Name:             integrationName,
			Config:           configMap,
			Credentials:      credentials,
			CredentialSource: credentialSource,
			CredentialRef:    credentialRef,
		})
	}

	return datasources, nil
}

type proxyIntegrationRow struct{ id, typ, name string }

// listProxyIntegrations reads the account's proxy integrations and closes its
// rows before returning, so QueryProxyDatasources never queries the pool while
// rows still holds a connection. Doing that took two connections per call, and
// simultaneous proxy reconnects after a relay restart could exhaust the capped
// pool with every caller waiting on another. A failed read is an error, not a
// shorter list: the list replaces the agent's whole datasource list, so a
// partial one would drop the rest.
func (p *pgStore) listProxyIntegrations(ctx context.Context, accountID string) ([]proxyIntegrationRow, error) {
	rows, err := p.db.QueryxContext(ctx, `
		SELECT i.id::text, i.type::text, i.name::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
		WHERE ica.cloud_account_id = $1
		AND i.status = 'enabled'
		AND (
			i.type IN ('http_proxy', 'mcp_proxy', 'mongodb_proxy', 'kafka_proxy')
			OR (
				-- lower(): Elasticsearch is stored as "ES"; api-server keys types lower-case.
				lower(i.type) IN ('postgresql', 'mysql', 'clickhouse', 'mssql', 'oracle', 'redis', 'ssh', 'mcp', 'rabbitmq', 'prometheus', 'loki', 'signoz', 'grafana_tempo', 'jaeger', 'es', 'splunk_enterprise', 'openobserve', 'pinot', 'cubeapm', 'chronosphere', 'loggly', 'solarwinds', 'datadog', 'newrelic', 'dynatrace', 'splunk_observability_platform', 'observe', 'azure_app_insights')
				AND EXISTS (
					SELECT 1 FROM integration_config_values icv
					WHERE icv.integration_id = i.id
					AND icv.name = 'connection_mode' AND icv.value = 'vm_agent'
				)
			)
		)
		AND NOT EXISTS (
			SELECT 1 FROM integration_config_values icv
			WHERE icv.integration_id = i.id
			AND icv.name = 'datasource_key'
		)
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() // nolint:errcheck

	var integrations []proxyIntegrationRow
	for rows.Next() {
		var r proxyIntegrationRow
		if err := rows.Scan(&r.id, &r.typ, &r.name); err != nil {
			continue
		}
		integrations = append(integrations, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return integrations, nil
}

// coerceConfigValue converts known boolean and integer config fields from their
// string database representation to native Go types so the forager agent can
// unmarshal them correctly.
func coerceConfigValue(name, value string) any {
	switch name {
	case "tls_enabled":
		if b, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			return b
		}
	case "port", "max_open_connections", "max_idle_connections", "max_lifetime_sec":
		if i, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return i
		}
	}
	return value
}
