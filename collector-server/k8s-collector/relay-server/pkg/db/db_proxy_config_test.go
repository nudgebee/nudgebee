package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectProxyIntegrationRows scripts QueryProxyDatasources' two statements for one
// integration: the integration list, then that integration's config values.
func expectProxyIntegrationRows(mock sqlmock.Sqlmock, id, typ, name string, config [][3]any) {
	mock.ExpectQuery(`FROM integrations i`).
		WithArgs("acct-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "type", "name"}).AddRow(id, typ, name))
	rows := sqlmock.NewRows([]string{"name", "value", "is_encrypted"})
	for _, c := range config {
		rows.AddRow(c[0], c[1], c[2])
	}
	mock.ExpectQuery(`FROM integration_config_values`).WithArgs(id).WillReturnRows(rows)
}

// The sync built on a forager's (re)connect replaces its whole datasource list, so a type
// missing from this query was removed from the forager on every reconnect. Prometheus,
// Loki and SigNoz rows were missing, which dropped a VM account's hand-added metrics and
// logs datasources whenever the forager restarted.
func TestQueryProxyDatasources_ListsHTTPProxyTypes(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery(`lower\(i\.type\) IN \('postgresql'.*'rabbitmq', 'prometheus', 'loki', 'signoz', 'grafana_tempo', 'jaeger', 'es', 'splunk_enterprise', 'openobserve', 'pinot', 'cubeapm', 'chronosphere', 'loggly', 'solarwinds', 'datadog', 'newrelic', 'dynatrace', 'splunk_observability_platform', 'observe', 'azure_app_insights'\)`).
		WithArgs("acct-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "type", "name"}))

	_, err := store.QueryProxyDatasources(context.Background(), "acct-1")
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A forager-auth integration is pushed only from its sealed
// forager_datasource value: the account's blob is copied through as
// credentials_enc, the allow-listed config is used as is, and the
// integration's plaintext values — decrypted secrets included — never reach
// the push.
func TestQueryProxyDatasources_SealedDatasourceOnly(t *testing.T) {
	store, mock := newMockStore(t)
	sealed := `{"config":{"base_url":"https://tempo.internal","auth_type":"bearer","datasource_type":"grafana_tempo"},` +
		`"accounts":{"acct-1":{"blob":"c2VhbGVk","key_id":"0123456789abcdef"},"acct-2":{"blob":"b3RoZXI=","key_id":"fedcba9876543210"}}}`
	expectProxyIntegrationRows(mock, "int-1", "grafana_tempo", "tempo", [][3]any{
		{"connection_mode", "vm_agent", false},
		{"tempo_url", "https://tempo.internal", false},
		{"tempo_token", "tk-plain", false},
		{"forager_datasource", sealed, false},
	})

	got, err := store.QueryProxyDatasources(context.Background(), "acct-1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	ds := got[0]
	assert.Equal(t, "http-proxy", ds.ProxyType)
	assert.Equal(t, "c2VhbGVk", ds.CredentialsEnc, "the account's own blob")
	assert.Equal(t, "0123456789abcdef", ds.EncKeyID)
	assert.Empty(t, ds.Credentials)
	assert.Equal(t, map[string]any{"base_url": "https://tempo.internal", "auth_type": "bearer", "datasource_type": "grafana_tempo"}, ds.Config)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A forager-auth type with nothing sealed for the account — or a type this
// builder does not know — is left out of the push, never built from its
// plaintext config.
func TestQueryProxyDatasources_NoSealedValueIsNotPushed(t *testing.T) {
	cases := []struct {
		name, typ string
		config    [][3]any
	}{
		{"forager-auth type without a sealed value", "grafana_tempo", [][3]any{
			{"connection_mode", "vm_agent", false}, {"tempo_url", "https://tempo.internal", false}, {"tempo_token", "tk", false}}},
		{"sealed for another account only", "grafana_tempo", [][3]any{
			{"forager_datasource", `{"config":{"base_url":"https://t","auth_type":"bearer"},"accounts":{"acct-9":{"blob":"eA==","key_id":"k"}}}`, false}}},
		{"unreadable sealed value", "grafana_tempo", [][3]any{{"forager_datasource", "not json", false}}},
		{"type the builder does not know", "some_future_type", [][3]any{
			{"connection_mode", "vm_agent", false}, {"password", "secret", false}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, mock := newMockStore(t)
			expectProxyIntegrationRows(mock, "int-1", tc.typ, "x", tc.config)
			got, err := store.QueryProxyDatasources(context.Background(), "acct-1")
			require.NoError(t, err)
			assert.Empty(t, got)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// The integration list used to stay open while each integration's config was
// queried, so one call held two pool connections. With the pool capped, enough
// simultaneous proxy reconnects then waited on each other forever. A pool of one
// connection must be enough for a call that lists several integrations.
func TestQueryProxyDatasources_UsesOneConnectionAtATime(t *testing.T) {
	store, mock := newMockStore(t)
	store.db.SetMaxOpenConns(1)
	mock.ExpectQuery(`FROM integrations i`).
		WithArgs("acct-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "type", "name"}).
			AddRow("int-a", "http_proxy", "a").
			AddRow("int-b", "http_proxy", "b"))
	for _, id := range []string{"int-a", "int-b"} {
		mock.ExpectQuery(`FROM integration_config_values`).WithArgs(id).
			WillReturnRows(sqlmock.NewRows([]string{"name", "value", "is_encrypted"}))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := store.QueryProxyDatasources(ctx, "acct-1")
	require.NoError(t, err, "a second pool connection was needed while the first was held")
	assert.Len(t, got, 2)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A broken read of the integration list must fail the call: the caller replaces
// the agent's whole datasource list with the result, so a partial list would
// silently remove the integrations that were not read.
func TestQueryProxyDatasources_FailedListReadIsAnError(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery(`FROM integrations i`).
		WithArgs("acct-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "type", "name"}).
			AddRow("int-a", "http_proxy", "a").
			AddRow("int-b", "http_proxy", "b").
			RowError(1, errors.New("connection reset")))

	got, err := store.QueryProxyDatasources(context.Background(), "acct-1")
	require.Error(t, err)
	assert.Nil(t, got)
}

func TestQueryProxyDatasources_Prometheus(t *testing.T) {
	store, mock := newMockStore(t)
	expectProxyIntegrationRows(mock, "int-prom", "prometheus", "vm fleet prom", [][3]any{
		{"connection_mode", "vm_agent", false},
		{"prometheus_url", "https://prom.corp:9090/", false},
		{"auth_type", "basic", false},
		{"prometheus_username", "writer", false},
		{"prometheus_password", "s3cret", false},
		{"prometheus_additional_labels", `cluster="x"`, false},
		{"default_metrics_provider", "true", false},
	})

	got, err := store.QueryProxyDatasources(context.Background(), "acct-1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	ds := got[0]
	assert.Equal(t, "int-prom", ds.ID)
	assert.Equal(t, "prometheus", ds.Type)
	assert.Equal(t, "http-proxy", ds.ProxyType)
	assert.Equal(t, map[string]any{"base_url": "https://prom.corp:9090", "auth_type": "basic"}, ds.Config)
	assert.Equal(t, map[string]string{"username": "writer", "password": "s3cret"}, ds.Credentials)
	assert.Equal(t, "cloud_push", ds.CredentialSource)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryProxyDatasources_LokiAndSignozAndRabbitMQ(t *testing.T) {
	cases := []struct {
		name, typ, wantProxy string
		config               [][3]any
		wantConfig           map[string]any
		wantCreds            map[string]string
	}{
		{
			name: "loki", typ: "loki", wantProxy: "http-proxy",
			config: [][3]any{
				{"connection_mode", "vm_agent", false},
				{"loki_url", "https://loki.corp:3100/", false},
				{"loki_auth_type", "bearer_token", false},
				{"loki_bearer_token", "tok", false},
				{"loki_tenant_id", "team-a", false},
				{"default_log_provider", "true", false},
			},
			wantConfig: map[string]any{"base_url": "https://loki.corp:3100", "auth_type": "bearer"},
			wantCreds:  map[string]string{"bearer_token": "tok"},
		},
		{
			name: "signoz", typ: "signoz", wantProxy: "http-proxy",
			config: [][3]any{
				{"connection_mode", "vm_agent", false},
				{"signoz_url", "http://10.0.0.9:3301/", false},
				{"signoz_username", "ops@corp.example", false},
				{"signoz_password", "hunter2", false},
			},
			wantConfig: map[string]any{"base_url": "http://10.0.0.9:3301"},
			wantCreds:  map[string]string{},
		},
		{
			name: "rabbitmq", typ: "rabbitmq", wantProxy: "rabbitmq-proxy",
			config:     [][3]any{{"connection_mode", "vm_agent", false}, {"host", "mq.corp", false}},
			wantConfig: map[string]any{"host": "mq.corp"},
			wantCreds:  map[string]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, mock := newMockStore(t)
			expectProxyIntegrationRows(mock, "int-"+tc.name, tc.typ, tc.name, tc.config)

			got, err := store.QueryProxyDatasources(context.Background(), "acct-1")
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, tc.typ, got[0].Type)
			assert.Equal(t, tc.wantProxy, got[0].ProxyType)
			assert.Equal(t, tc.wantConfig, got[0].Config)
			assert.Equal(t, tc.wantCreds, got[0].Credentials)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestNormalizePrometheusProxyDatasource_Auth(t *testing.T) {
	t.Run("bearer", func(t *testing.T) {
		cfg := map[string]any{"prometheus_url": "http://p:9090", "auth_type": "bearer_token", "prometheus_bearer_token": "tok"}
		creds := map[string]string{}
		normalizePrometheusProxyDatasource(cfg, creds)
		assert.Equal(t, "bearer", cfg["auth_type"])
		assert.Equal(t, "tok", creds["bearer_token"])
		assert.NotContains(t, cfg, "prometheus_bearer_token", "a secret must not stay in the plain config")
	})
	t.Run("none sends no auth_type", func(t *testing.T) {
		cfg := map[string]any{"prometheus_url": "http://p:9090", "auth_type": "none"}
		normalizePrometheusProxyDatasource(cfg, map[string]string{})
		assert.NotContains(t, cfg, "auth_type")
	})
}

func TestNormalizeLokiProxyDatasource_NoAuth(t *testing.T) {
	cfg := map[string]any{"loki_url": "http://l:3100", "loki_auth_type": "none"}
	creds := map[string]string{}
	normalizeLokiProxyDatasource(cfg, creds)
	assert.Equal(t, map[string]any{"base_url": "http://l:3100"}, cfg)
	assert.Empty(t, creds)
}
