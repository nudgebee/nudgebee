package integrationhealth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func k8sAgent(status string, cs map[string]any) Agent {
	return Agent{Type: "k8s", Status: status, ConnectionStatus: cs}
}

func TestDerive_AgentOwnProvider(t *testing.T) {
	prom := Integration{Id: "i-prom", Type: "prometheus", Name: "prometheus", Source: "agent"}
	cases := []struct {
		name   string
		in     Integration
		agents []Agent
		want   *Entry
	}{
		{"flag up", prom, []Agent{k8sAgent("CONNECTED", map[string]any{
			"prometheusUrl": "http://prom:9090", "prometheusConnection": true, "healthCheckedAt": "2026-11-01T11:59:00Z"})},
			&Entry{Status: StatusConnected, LastCheckedAt: "2026-11-01T11:59:00Z", Source: SourceAgent}},
		{"flag down", prom, []Agent{k8sAgent("CONNECTED", map[string]any{
			"prometheusUrl": "http://prom:9090", "prometheusConnection": false})},
			&Entry{Status: StatusError, Reason: reasonAgentFlagDown, FailingSince: "2026-11-01T12:00:00Z", Source: SourceAgent}},
		{"agent down is unknown, never error", prom, []Agent{k8sAgent("NOT_CONNECTED", map[string]any{
			"prometheusUrl": "http://prom:9090", "prometheusConnection": false})},
			&Entry{Status: StatusUnknown, Reason: reasonAgentDown, Source: SourceAgent}},
		{"no flag reported", prom, []Agent{k8sAgent("CONNECTED", map[string]any{"prometheusUrl": "http://prom:9090"})}, nil},
		{"no agent", prom, nil, nil},
		{"chronosphere URL is not about prometheus", prom, []Agent{k8sAgent("CONNECTED", map[string]any{
			"prometheusUrl": "https://x.chronosphere.io", "prometheusConnection": true})}, nil},
		{"chronosphere row reads the same flag",
			Integration{Id: "i-c", Type: "chronosphere", Name: "chronosphere", Source: "agent"},
			[]Agent{k8sAgent("CONNECTED", map[string]any{"prometheusUrl": "https://x.chronosphere.io", "prometheusConnection": true})},
			&Entry{Status: StatusConnected, Source: SourceAgent}},
		{"loki flag only for the agent's current logs provider",
			Integration{Id: "i-l", Type: "loki", Name: "loki", Source: "agent"},
			[]Agent{k8sAgent("CONNECTED", map[string]any{"logsConnectionProvider": "ES", "logsConnection": true})}, nil},
		{"ES matches case-insensitively",
			Integration{Id: "i-e", Type: "ES", Name: "ES", Source: "agent"},
			[]Agent{k8sAgent("CONNECTED", map[string]any{"logsConnectionProvider": "es", "logsConnection": true})},
			&Entry{Status: StatusConnected, Source: SourceAgent}},
		{"clickhouse needs a logs table",
			Integration{Id: "i-ch", Type: "otel_clickhouse", Name: "otel_clickhouse", Source: "agent"},
			[]Agent{k8sAgent("CONNECTED", map[string]any{"clickhouseLogsConnection": true})}, nil},
		{"an untracked agent type",
			Integration{Id: "i-x", Type: "alertmanager", Name: "alertmanager", Source: "agent"},
			[]Agent{k8sAgent("CONNECTED", map[string]any{})}, nil},
		{"the most recently connected agent answers", prom, []Agent{
			{Type: "k8s", Status: "NOT_CONNECTED", LastConnectedAt: ptrTime(testNow.Add(-time.Hour)),
				ConnectionStatus: map[string]any{"prometheusUrl": "http://old", "prometheusConnection": false}},
			{Type: "k8s", Status: "CONNECTED", LastConnectedAt: ptrTime(testNow.Add(-time.Minute)),
				ConnectionStatus: map[string]any{"prometheusUrl": "http://new", "prometheusConnection": true}},
		}, &Entry{Status: StatusConnected, Source: SourceAgent}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Derive(tc.in, tc.agents, nil, testNow))
		})
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestDerive_FailingSinceIsKept(t *testing.T) {
	prom := Integration{Id: "i-prom", Type: "prometheus", Name: "prometheus", Source: "agent"}
	agents := []Agent{k8sAgent("CONNECTED", map[string]any{"prometheusUrl": "http://p", "prometheusConnection": false})}
	previous := &Entry{Status: StatusError, FailingSince: "2026-10-31T08:00:00Z", Source: SourceAgent}
	got := Derive(prom, agents, previous, testNow)
	require.NotNil(t, got)
	assert.Equal(t, "2026-10-31T08:00:00Z", got.FailingSince)

	// A recovery and a new failure start over.
	got = Derive(prom, agents, &Entry{Status: StatusConnected, Source: SourceAgent}, testNow)
	assert.Equal(t, "2026-11-01T12:00:00Z", got.FailingSince)
}

func TestDerive_Datasource(t *testing.T) {
	forager := func(status string, ds map[string]any) Agent {
		return Agent{Type: "proxy", Status: status, ConnectionStatus: map[string]any{"datasources": ds}}
	}
	byKey := Integration{Id: "i-pg", Type: "postgresql", Name: "dev-pg", Source: "agent", DatasourceKey: "local:dev-pg"}
	byId := Integration{Id: "i-pg2", Type: "postgresql", Name: "orders", Source: "user", ConnectionMode: "vm_agent"}

	got := Derive(byKey, []Agent{forager("CONNECTED", map[string]any{
		"local:dev-pg": map[string]any{"status": "healthy", "last_check": "2026-11-01T11:58:00Z"}})}, nil, testNow)
	assert.Equal(t, &Entry{Status: StatusConnected, LastCheckedAt: "2026-11-01T11:58:00Z", Source: SourceDatasource}, got)

	got = Derive(byId, []Agent{forager("CONNECTED", map[string]any{
		"i-pg2": map[string]any{"status": "unhealthy", "error": "dial tcp 10.0.0.5:5432: refused"}})}, nil, testNow)
	require.NotNil(t, got)
	assert.Equal(t, StatusError, got.Status)
	assert.Equal(t, reasonDatasourceBad, got.Reason, "the forager's error text is never stored")

	got = Derive(byKey, []Agent{forager("NOT_CONNECTED", map[string]any{
		"local:dev-pg": map[string]any{"status": "unhealthy"}})}, nil, testNow)
	assert.Equal(t, StatusUnknown, got.Status)

	// A connected forager's report wins over a disconnected one's.
	got = Derive(byKey, []Agent{
		forager("NOT_CONNECTED", map[string]any{"local:dev-pg": map[string]any{"status": "unhealthy"}}),
		forager("CONNECTED", map[string]any{"local:dev-pg": map[string]any{"status": "healthy"}}),
	}, nil, testNow)
	assert.Equal(t, StatusConnected, got.Status)

	// The k8s agent says nothing about a datasource.
	assert.Nil(t, Derive(byKey, []Agent{k8sAgent("CONNECTED", map[string]any{})}, nil, testNow))
}

func TestDerive_ProviderCheck(t *testing.T) {
	dd := Integration{Id: "i-dd", Type: "datadog", Name: "Datadog", Source: "user"}
	stamp := func(signals map[string]any) []Agent {
		signals["checkedAt"] = "2026-11-01T11:50:00Z"
		return []Agent{k8sAgent("CONNECTED", map[string]any{"providerStatus": signals})}
	}

	got := Derive(dd, stamp(map[string]any{
		"metrics": map[string]any{"integration_id": "i-dd", "connected": true},
		"logs":    map[string]any{"integration_id": "other", "connected": false},
	}), nil, testNow)
	assert.Equal(t, &Entry{Status: StatusConnected, LastCheckedAt: "2026-11-01T11:50:00Z",
		Source: SourceProviderCheck, StaleAfterSeconds: 1800}, got)

	got = Derive(dd, stamp(map[string]any{
		"metrics": map[string]any{"integration_id": "i-dd", "connected": true},
		"traces":  map[string]any{"integration_id": "i-dd", "connected": false, "failing_since": "2026-10-30T00:00:00Z", "error": "401 https://secret"},
	}), nil, testNow)
	require.NotNil(t, got)
	assert.Equal(t, StatusError, got.Status)
	assert.Equal(t, "2026-10-30T00:00:00Z", got.FailingSince)
	assert.Equal(t, reasonProbeFailed, got.Reason)

	assert.Nil(t, Derive(dd, stamp(map[string]any{"logs": map[string]any{"integration_id": "other", "connected": true}}), nil, testNow))
	assert.Nil(t, Derive(dd, []Agent{k8sAgent("CONNECTED", map[string]any{})}, nil, testNow))
}

func TestOwnsSource(t *testing.T) {
	for _, s := range []string{SourceAgent, SourceDatasource, SourceProviderCheck} {
		assert.True(t, OwnsSource(s))
	}
	for _, s := range []string{"", "test", "mcp"} {
		assert.False(t, OwnsSource(s))
	}
}
