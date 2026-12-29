package query

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func allVisible(string) bool { return true }

var testNow = time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)

// connectedAgent is a connected agent that reported its health a moment ago.
func connectedAgent(status map[string]any) agentHealthState {
	if _, ok := status["healthCheckedAt"]; !ok {
		status["healthCheckedAt"] = "2026-10-30T09:59:30Z"
	}
	return agentHealthState{Connected: true, LastSeenAt: "2026-10-30T10:00:00Z", ConnectionStatus: status}
}

func TestIntegrationHealthSourceFor(t *testing.T) {
	cases := []struct {
		name string
		in   integrationHealthInputs
		want integrationHealthSource
	}{
		{"mcp", integrationHealthInputs{Type: "mcp", Source: "user"}, healthFromMCPVerdict},
		{"mcp registered by an agent", integrationHealthInputs{Type: "mcp", Source: "agent", Name: "x"}, healthFromMCPVerdict},
		{"tenant's own llm", integrationHealthInputs{Type: "llm", Source: "user", Name: "Azure-OpenAi"}, healthFromLLMVerdict},
		{"agent's own prometheus", integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus"}, healthFromAgentFlag},
		{"agent's own loki", integrationHealthInputs{Type: "loki", Source: "agent", Name: "loki"}, healthFromAgentFlag},
		{"agent's own type without a flag", integrationHealthInputs{Type: "jaeger", Source: "agent", Name: "jaeger"}, healthNotTracked},
		{"forager datasource", integrationHealthInputs{Type: "postgresql", Source: "agent", Name: "orders-db"}, healthFromDatasourceVerdict},
		{"forager prometheus under its own name", integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "team-prom"}, healthFromDatasourceVerdict},
		{"forager prometheus under the type's name", integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", ConnectionMode: "vm_agent"}, healthFromDatasourceVerdict},
		{"vm_agent user integration", integrationHealthInputs{Type: "loki", Source: "user", Name: "loki", ConnectionMode: "vm_agent"}, healthFromDatasourceVerdict},
		{"user datadog", integrationHealthInputs{Type: "datadog", Source: "user", Name: "Datadog"}, healthFromProviderStatus},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, integrationHealthSourceFor(tc.in))
		})
	}
}

func TestComputeIntegrationHealth_MCP(t *testing.T) {
	direct := integrationHealthInputs{Type: "mcp", Source: "user", Status: "enabled", AccountIds: []string{"acc-1"},
		MCP: map[string]mcpStoredVerdict{"*": {Status: "auth_failed", Reason: "login rejected", LastCheckedAt: "t1", FailingSince: "t0"}}}
	h := computeIntegrationHealth(direct, nil, allVisible, testNow)
	require.Contains(t, h.Scopes, "*")
	assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnhealthy, Reason: reasonMCPAuthFailed, LastCheckedAt: "t1", FailingSince: "t0"}, h.Scopes["*"])
	assert.Equal(t, IntegrationHealthUnhealthy, h.Overall.Status)

	direct.MCP = map[string]mcpStoredVerdict{"*": {Status: "connected", LastCheckedAt: "t2"}}
	assert.Equal(t, IntegrationHealthHealthy, computeIntegrationHealth(direct, nil, allVisible, testNow).Overall.Status)

	direct.MCP = nil // NULL: not checked yet
	assert.Equal(t, IntegrationHealthUnknown, computeIntegrationHealth(direct, nil, allVisible, testNow).Overall.Status)

	vm := integrationHealthInputs{Type: "mcp", Source: "user", Status: "enabled", ConnectionMode: "vm_agent", AccountIds: []string{"acc-1", "acc-2"},
		MCP: map[string]mcpStoredVerdict{"acc-1": {Status: "connected"}, "acc-2": {Status: "unreachable", Reason: "dial tcp 10.1.2.3:443: i/o timeout"}, "acc-gone": {Status: "error"}}}
	h = computeIntegrationHealth(vm, nil, allVisible, testNow)
	assert.Len(t, h.Scopes, 2, "accounts no longer linked are not reported")
	assert.Equal(t, IntegrationHealthUnhealthy, h.Overall.Status)
	assert.Equal(t, "1 of 2 accounts: "+reasonMCPUnreachable, h.Overall.Reason, "the stored reason, which can name a host, never goes out")
}

func TestComputeIntegrationHealth_LLM(t *testing.T) {
	failing := func(checkedAt time.Time, reason string) *llmStoredVerdict {
		return &llmStoredVerdict{Status: "error", Reason: reason, Source: "llm_call",
			LastCheckedAt: checkedAt.Format(time.RFC3339), FailingSince: "2026-10-29T08:00:00Z", StaleAfterSeconds: 86400}
	}
	const rejected = "AI calls are failing: the provider rejected the API key for the main model."
	in := integrationHealthInputs{Type: "llm", Source: "user", Status: "enabled", AccountIds: []string{"acc-1", "acc-2"},
		LLM: failing(testNow.Add(-time.Hour), rejected)}

	h := computeIntegrationHealth(in, nil, allVisible, testNow)
	require.Len(t, h.Scopes, 1, "one verdict for every account the integration serves")
	assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnhealthy, Reason: rejected,
		LastCheckedAt: testNow.Add(-time.Hour).Format(time.RFC3339), FailingSince: "2026-10-29T08:00:00Z"}, h.Scopes["*"])
	assert.Equal(t, IntegrationHealthUnhealthy, h.Overall.Status)

	in.LLM = failing(testNow.Add(-25*time.Hour), rejected)
	assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonLLMLastFailureOld,
		LastCheckedAt: testNow.Add(-25 * time.Hour).Format(time.RFC3339), FailingSince: "2026-10-29T08:00:00Z"},
		computeIntegrationHealth(in, nil, allVisible, testNow).Scopes["*"], "a failure older than a day no longer counts")

	in.LLM = failing(testNow.Add(-time.Hour), "dial tcp 10.1.2.3:443: connection refused")
	assert.Equal(t, reasonLLMFailing, computeIntegrationHealth(in, nil, allVisible, testNow).Scopes["*"].Reason,
		"text without llm-server's fixed wording never goes out")

	in.LLM = nil
	assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonLLMNotChecked},
		computeIntegrationHealth(in, nil, allVisible, testNow).Scopes["*"])

	in.LLM = &llmStoredVerdict{Status: "error", Source: "provider_check", LastCheckedAt: testNow.Format(time.RFC3339)}
	assert.Equal(t, IntegrationHealthUnknown, computeIntegrationHealth(in, nil, allVisible, testNow).Overall.Status,
		"only llm-server's entry counts")

	in.LLM = failing(testNow.Add(-time.Hour), rejected)
	in.Status = "disabled"
	assert.Equal(t, reasonDisabled, computeIntegrationHealth(in, nil, allVisible, testNow).Scopes["*"].Reason)
}

func TestParseIntegrationHealthInputs_PicksTheVerdictByType(t *testing.T) {
	llm, err := parseIntegrationHealthInputs(`{"type":"llm","status":"enabled","health":{
		"*":{"status":"error","reason":"AI calls are failing: x","source":"llm_call","last_checked_at":"2026-10-30T09:00:00Z"},
		"acc-1":{"status":"connected","source":"provider_check"}}}`)
	require.NoError(t, err)
	require.NotNil(t, llm.LLM)
	assert.Equal(t, "AI calls are failing: x", llm.LLM.Reason)
	assert.Nil(t, llm.MCP)

	mcp, err := parseIntegrationHealthInputs(`{"type":"mcp","health":{"*":{"status":"connected"}}}`)
	require.NoError(t, err)
	assert.Equal(t, map[string]mcpStoredVerdict{"*": {Status: "connected"}}, mcp.MCP)
	assert.Nil(t, mcp.LLM)

	none, err := parseIntegrationHealthInputs(`{"type":"llm","health":null}`)
	require.NoError(t, err)
	assert.Nil(t, none.LLM)

	other, err := parseIntegrationHealthInputs(`{"type":"datadog","health":{"acc-1":{"status":"error"}}}`)
	require.NoError(t, err)
	assert.Nil(t, other.MCP)
	assert.Nil(t, other.LLM)

	_, err = parseIntegrationHealthInputs(`{"type":"mcp","health":"not an object"}`)
	assert.Error(t, err)

	forager, err := parseIntegrationHealthInputs(`{"type":"prometheus","source":"user","connection_mode":"vm_agent","health":{
		"acc-1":{"status":"connected","source":"datasource","last_checked_at":"2026-10-30T09:50:00Z"},
		"acc-2":{"status":42}}}`)
	require.NoError(t, err)
	assert.Equal(t, map[string]datasourceStoredVerdict{"acc-1": {Status: "connected", Source: "datasource", LastCheckedAt: "2026-10-30T09:50:00Z"}},
		forager.Datasource, "an entry that does not decode is left out, not fatal")
	assert.Nil(t, other.Datasource, "a direct integration's entries are not read as forager verdicts")

	notAnObject, err := parseIntegrationHealthInputs(`{"type":"loki","source":"agent","name":"x","health":[1]}`)
	require.NoError(t, err, "a forager row whose column is not an object reads as not checked, not as unreadable")
	assert.Empty(t, notAnObject.Datasource)
}

func TestComputeIntegrationHealth_ForagerDatasource(t *testing.T) {
	forager := func(integrationType string, entries map[string]datasourceStoredVerdict) integrationHealthInputs {
		return integrationHealthInputs{Type: integrationType, Source: "user", Status: "enabled", ConnectionMode: "vm_agent",
			AccountIds: []string{"acc-1"}, Datasource: entries}
	}
	entry := func(status string) map[string]datasourceStoredVerdict {
		return map[string]datasourceStoredVerdict{"acc-1": {Status: status, Source: "datasource",
			LastCheckedAt: "2026-10-30T09:50:00Z", FailingSince: "2026-10-30T09:40:00Z"}}
	}
	scope := func(in integrationHealthInputs) IntegrationHealthScope {
		return computeIntegrationHealth(in, nil, allVisible, testNow).Scopes["acc-1"]
	}

	t.Run("a verified check reads healthy", func(t *testing.T) {
		for _, typ := range []string{"prometheus", "postgresql", "redis"} {
			assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthHealthy, LastCheckedAt: "2026-10-30T09:50:00Z"},
				scope(forager(typ, entry("connected"))), typ)
		}
	})
	t.Run("a failed check reads unhealthy for any type", func(t *testing.T) {
		for _, typ := range []string{"prometheus", "loki"} {
			assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnhealthy, Reason: reasonDatasourceBad,
				LastCheckedAt: "2026-10-30T09:50:00Z", FailingSince: "2026-10-30T09:40:00Z"}, scope(forager(typ, entry("error"))), typ)
		}
	})
	t.Run("a check that does not prove the login never reads healthy", func(t *testing.T) {
		// The forager's generic HTTP check passes on a 401, so a Loki with a
		// rejected token is reported healthy by the forager.
		for _, typ := range []string{"loki", "signoz", "ssh", "a_type_added_later"} {
			got := scope(forager(typ, entry("connected")))
			assert.Equal(t, IntegrationHealthUnknown, got.Status, typ)
			assert.Equal(t, reasonForagerUnverified, got.Reason, typ)
		}
	})
	t.Run("a forager that is not connected reads unknown, not unhealthy", func(t *testing.T) {
		got := scope(forager("prometheus", entry("unknown")))
		assert.Equal(t, IntegrationHealthUnknown, got.Status)
		assert.Equal(t, reasonForagerDown, got.Reason)
	})
	t.Run("no entry, or another writer's entry, reads not checked", func(t *testing.T) {
		assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonNotChecked}, scope(forager("prometheus", nil)))
		other := map[string]datasourceStoredVerdict{"acc-1": {Status: "connected", Source: "provider_check"}}
		assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonNotChecked}, scope(forager("prometheus", other)))
	})
	t.Run("a disabled integration ignores its entry", func(t *testing.T) {
		in := forager("prometheus", entry("error"))
		in.Status = "disabled"
		assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonDisabled}, scope(in))
	})
	t.Run("each account reads its own entry", func(t *testing.T) {
		in := forager("prometheus", map[string]datasourceStoredVerdict{
			"acc-1": {Status: "connected", Source: "datasource"},
			"acc-2": {Status: "error", Source: "datasource"},
		})
		in.AccountIds = []string{"acc-1", "acc-2"}
		h := computeIntegrationHealth(in, nil, allVisible, testNow)
		assert.Equal(t, IntegrationHealthHealthy, h.Scopes["acc-1"].Status)
		assert.Equal(t, IntegrationHealthUnhealthy, h.Scopes["acc-2"].Status)
		assert.Equal(t, "1 of 2 accounts: "+reasonDatasourceBad, h.Overall.Reason)
	})
}

func TestComputeIntegrationHealth_AgentFlag(t *testing.T) {
	in := integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", Status: "enabled", AccountIds: []string{"acc-1"}}

	t.Run("flag true with agent connected is healthy", func(t *testing.T) {
		agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"prometheusConnection": true, "prometheusUrl": "http://prom:9090", "healthCheckedAt": "2026-10-30T09:59:00Z"})}
		s := computeIntegrationHealth(in, agents, allVisible, testNow).Scopes["acc-1"]
		assert.Equal(t, IntegrationHealthHealthy, s.Status)
		assert.Equal(t, "2026-10-30T09:59:00Z", s.LastCheckedAt)
		assert.Equal(t, "2026-10-30T10:00:00Z", s.LastSeenAt)
	})
	t.Run("flag false with agent connected is unhealthy", func(t *testing.T) {
		agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"prometheusConnection": false, "prometheusUrl": "http://prom:9090"})}
		h := computeIntegrationHealth(in, agents, allVisible, testNow)
		assert.Equal(t, IntegrationHealthUnhealthy, h.Scopes["acc-1"].Status)
		assert.Equal(t, reasonAgentFlagDown, h.Overall.Reason)
	})
	t.Run("agent down is unknown, even with a stale false flag", func(t *testing.T) {
		agents := map[string]agentHealthState{"acc-1": {Connected: false, LastSeenAt: "t3", ConnectionStatus: map[string]any{"prometheusConnection": false}}}
		s := computeIntegrationHealth(in, agents, allVisible, testNow).Scopes["acc-1"]
		assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonAgentDown, LastSeenAt: "t3"}, s)
	})
	t.Run("no agent row is unknown", func(t *testing.T) {
		assert.Equal(t, IntegrationHealthUnknown, computeIntegrationHealth(in, nil, allVisible, testNow).Overall.Status)
	})
	t.Run("flag not reported is unknown", func(t *testing.T) {
		agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"prometheusUrl": "http://prom:9090"})}
		assert.Equal(t, reasonAgentNoReport, computeIntegrationHealth(in, agents, allVisible, testNow).Scopes["acc-1"].Reason)
	})
	t.Run("logs flag only counts for the provider the agent uses", func(t *testing.T) {
		loki := integrationHealthInputs{Type: "loki", Source: "agent", Name: "loki", Status: "enabled", AccountIds: []string{"acc-1"}}
		agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"logsConnection": false, "logsConnectionProvider": "ES"})}
		assert.Equal(t, IntegrationHealthUnknown, computeIntegrationHealth(loki, agents, allVisible, testNow).Overall.Status)
		agents["acc-1"].ConnectionStatus["logsConnectionProvider"] = "loki"
		assert.Equal(t, IntegrationHealthUnhealthy, computeIntegrationHealth(loki, agents, allVisible, testNow).Overall.Status)
	})
}

func TestComputeIntegrationHealth_NeverHealthyFromAgentLiveness(t *testing.T) {
	// A forager datasource on a cluster whose agent is connected and every flag up.
	agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{
		"prometheusConnection": true, "logsConnection": true, "clickhouseLogsConnection": true,
	})}
	for _, in := range []integrationHealthInputs{
		{Type: "postgresql", Source: "agent", Name: "orders-db", Status: "enabled", AccountIds: []string{"acc-1"}},
		{Type: "prometheus", Source: "agent", Name: "team-prom", Status: "enabled", AccountIds: []string{"acc-1"}},
		{Type: "loki", Source: "user", Name: "loki", ConnectionMode: "vm_agent", Status: "enabled", AccountIds: []string{"acc-1"}},
	} {
		h := computeIntegrationHealth(in, agents, allVisible, testNow)
		assert.Equal(t, IntegrationHealthUnknown, h.Overall.Status, in.Name)
		assert.Equal(t, reasonNotChecked, h.Scopes["acc-1"].Reason, in.Name)
	}
}

func TestComputeIntegrationHealth_ProviderStatus(t *testing.T) {
	in := integrationHealthInputs{Id: "int-dd", Type: "datadog", Source: "user", Name: "Datadog", Status: "enabled", AccountIds: []string{"acc-1", "acc-2"}}
	agents := map[string]agentHealthState{
		"acc-1": connectedAgent(map[string]any{"providerStatus": map[string]any{
			"checkedAt": "2026-10-30T09:50:00Z",
			"logs":      map[string]any{"integration_id": "int-dd", "connected": true},
			"metrics":   map[string]any{"integration_id": "int-dd", "connected": true},
		}}),
		"acc-2": {Connected: false, ConnectionStatus: map[string]any{"providerStatus": map[string]any{
			"checkedAt": "2026-10-30T09:55:00Z",
			"logs":      map[string]any{"integration_id": "int-dd", "connected": false, "error": "dial tcp 10.0.0.1: secret-host", "failing_since": "2026-10-30T08:00:00Z"},
			"metrics":   map[string]any{"integration_id": "other", "connected": true},
		}}},
	}
	h := computeIntegrationHealth(in, agents, allVisible, testNow)
	assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthHealthy, LastCheckedAt: "2026-10-30T09:50:00Z"}, h.Scopes["acc-1"])
	assert.Equal(t, IntegrationHealthScope{
		Status: IntegrationHealthUnhealthy, Reason: reasonProbeFailed,
		LastCheckedAt: "2026-10-30T09:55:00Z", FailingSince: "2026-10-30T08:00:00Z",
	}, h.Scopes["acc-2"], "the probe is server-side, so it counts whatever the agent's state; the raw error never goes out")
	assert.Equal(t, IntegrationHealthUnhealthy, h.Overall.Status)
	assert.NotContains(t, h.Overall.Reason, "secret-host")

	t.Run("no stamp entry for this integration is unknown", func(t *testing.T) {
		other := integrationHealthInputs{Id: "int-es", Type: "ES", Source: "user", Name: "es", Status: "enabled", AccountIds: []string{"acc-1"}}
		assert.Equal(t, reasonNotChecked, computeIntegrationHealth(other, agents, allVisible, testNow).Overall.Reason)
	})
	t.Run("not linked to any account is unknown", func(t *testing.T) {
		unlinked := integrationHealthInputs{Id: "int-x", Type: "slack", Source: "user", Name: "slack", Status: "enabled"}
		h := computeIntegrationHealth(unlinked, agents, allVisible, testNow)
		assert.Equal(t, IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonNoAutomaticCheck}, h.Scopes["*"],
			"a diagnosis needs a linked account, so none is offered")
	})
}

func TestComputeIntegrationHealth_Disabled(t *testing.T) {
	in := integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", Status: "disabled", AccountIds: []string{"acc-1"}}
	agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"prometheusConnection": true, "prometheusUrl": "http://prom:9090"})}
	h := computeIntegrationHealth(in, agents, allVisible, testNow)
	assert.Equal(t, IntegrationHealthOverall{Status: IntegrationHealthUnknown, Reason: reasonDisabled}, h.Overall)
}

func TestComputeIntegrationHealth_ScopesFilteredToVisibleAccounts(t *testing.T) {
	in := integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", Status: "enabled", AccountIds: []string{"acc-mine", "acc-other"}}
	agents := map[string]agentHealthState{
		"acc-mine":  connectedAgent(map[string]any{"prometheusConnection": true, "prometheusUrl": "http://prom:9090"}),
		"acc-other": connectedAgent(map[string]any{"prometheusConnection": false, "prometheusUrl": "http://prom:9090"}),
	}
	ctx := scopedCtx(t, `{
		"TenantId":"t1","UserId":"u1","Roles":[],"AccountIds":["acc-mine","acc-other"],
		"ScopedCustomPermissions":{"acc-mine":{"integrations:Read":true}}
	}`)
	h := computeIntegrationHealth(in, agents, integrationHealthVisibility(ctx), testNow)
	assert.Equal(t, []string{"acc-mine"}, keysOf(h.Scopes), "another account's entry must not leak")
	assert.Equal(t, IntegrationHealthHealthy, h.Overall.Status, "the overall verdict ignores accounts the caller cannot see")

	none := computeIntegrationHealth(in, agents, func(string) bool { return false }, testNow)
	assert.Equal(t, IntegrationHealthOverall{Status: IntegrationHealthUnknown, Reason: reasonNoVisibleAccounts}, none.Overall)
}

func TestOverallIntegrationHealth_WorstOf(t *testing.T) {
	scope := func(s string) IntegrationHealthScope { return IntegrationHealthScope{Status: s, Reason: s} }
	assert.Equal(t, IntegrationHealthHealthy, overallIntegrationHealth(map[string]IntegrationHealthScope{"a": scope("healthy"), "b": scope("healthy")}).Status)
	assert.Equal(t, IntegrationHealthUnknown, overallIntegrationHealth(map[string]IntegrationHealthScope{"a": scope("healthy"), "b": scope("unknown")}).Status)
	got := overallIntegrationHealth(map[string]IntegrationHealthScope{"a": scope("unknown"), "b": scope("unhealthy"), "c": scope("healthy")})
	assert.Equal(t, IntegrationHealthOverall{Status: IntegrationHealthUnhealthy, Reason: "1 of 3 accounts: unhealthy"}, got)
}

func TestEnrichIntegrationHealth_ReplacesInputsWithoutDatabase(t *testing.T) {
	// No agent-backed source, so no agent read: the inputs become the verdict.
	ctx := scopedCtx(t, `{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin"],"AccountIds":["acc-1"]}`)
	rows := []QueryRow{
		{"id": "1", integrationHealthColumn: `{"id":"1","type":"mcp","source":"user","name":"m","status":"enabled","health":{"*":{"status":"connected","last_checked_at":"t"}},"account_ids":[]}`},
		{"id": "2", integrationHealthColumn: []byte(`{"id":"2","type":"postgresql","source":"agent","name":"db","status":"enabled","account_ids":["acc-1"]}`)},
		{"id": "3"},
		{"id": "4", integrationHealthColumn: `not json`},
	}
	enrichIntegrationHealth(ctx, rows)
	assert.Equal(t, IntegrationHealthHealthy, rows[0][integrationHealthColumn].(IntegrationHealth).Overall.Status)
	assert.Equal(t, IntegrationHealthUnknown, rows[1][integrationHealthColumn].(IntegrationHealth).Overall.Status)
	assert.NotContains(t, rows[2], integrationHealthColumn, "a row that did not ask for health is left alone")
	assert.Equal(t, reasonUnavailable, rows[3][integrationHealthColumn].(IntegrationHealth).Overall.Reason)
}

func TestAgentHealthKeys_CoverEveryFlag(t *testing.T) {
	keys := agentHealthKeys()
	for typ, f := range agentProviderHealthFlags {
		assert.Contains(t, keys, f.Flag, typ)
		for _, k := range f.Keys {
			assert.Contains(t, keys, k, typ)
		}
	}
	assert.Contains(t, keys, ProviderStatusConnectionKey)
}

func keysOf(m map[string]IntegrationHealthScope) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestComputeIntegrationHealth_StaleChecksAreUnknown(t *testing.T) {
	prom := integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", Status: "enabled", AccountIds: []string{"acc-1"}}
	agents := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{
		"prometheusConnection": false, "prometheusUrl": "http://prom:9090", "healthCheckedAt": "2026-10-30T09:50:00Z",
	})}
	assert.Equal(t, IntegrationHealthScope{
		Status: IntegrationHealthUnknown, Reason: reasonStale, LastCheckedAt: "2026-10-30T09:50:00Z", LastSeenAt: "2026-10-30T10:00:00Z",
	}, computeIntegrationHealth(prom, agents, allVisible, testNow).Scopes["acc-1"], "10 minutes is past 3 agent report intervals")

	dd := integrationHealthInputs{Id: "int-dd", Type: "datadog", Source: "user", Name: "Datadog", Status: "enabled", AccountIds: []string{"acc-1"}}
	stamp := func(checkedAt string) map[string]agentHealthState {
		return map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"providerStatus": map[string]any{
			"checkedAt": checkedAt, "logs": map[string]any{"integration_id": "int-dd", "connected": true},
		}})}
	}
	assert.Equal(t, IntegrationHealthHealthy, computeIntegrationHealth(dd, stamp("2026-10-30T09:35:00Z"), allVisible, testNow).Overall.Status, "25 minutes is within 3 cron runs")
	stale := computeIntegrationHealth(dd, stamp("2026-10-30T09:25:00Z"), allVisible, testNow)
	assert.Equal(t, IntegrationHealthOverall{Status: IntegrationHealthUnknown, Reason: reasonStale}, stale.Overall, "35 minutes is past 3 cron runs")
	assert.Equal(t, reasonStale, computeIntegrationHealth(dd, stamp("not a time"), allVisible, testNow).Overall.Reason)
}

func TestComputeIntegrationHealth_FlagOnlyCountsForTheProviderItDescribes(t *testing.T) {
	clickhouse := integrationHealthInputs{Type: "otel_clickhouse", Source: "agent", Name: "otel_clickhouse", Status: "enabled", AccountIds: []string{"acc-1"}}
	noTable := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"clickhouseLogsConnection": false})}
	assert.Equal(t, reasonAgentNotProvider, computeIntegrationHealth(clickhouse, noTable, allVisible, testNow).Overall.Reason,
		"without a reported logs table the ClickHouse check is not about this integration")
	withTable := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{"clickhouseLogsConnection": false, "clickhouseLogsTable": "otel.logs"})}
	assert.Equal(t, IntegrationHealthUnhealthy, computeIntegrationHealth(clickhouse, withTable, allVisible, testNow).Overall.Status)

	prom := integrationHealthInputs{Type: "prometheus", Source: "agent", Name: "prometheus", Status: "enabled", AccountIds: []string{"acc-1"}}
	chrono := integrationHealthInputs{Type: "chronosphere", Source: "agent", Name: "chronosphere", Status: "enabled", AccountIds: []string{"acc-1"}}
	viaChronosphere := map[string]agentHealthState{"acc-1": connectedAgent(map[string]any{
		"prometheusConnection": false, "prometheusUrl": "https://acme.chronosphere.io/data/metrics",
	})}
	assert.Equal(t, reasonAgentNotProvider, computeIntegrationHealth(prom, viaChronosphere, allVisible, testNow).Overall.Reason)
	assert.Equal(t, IntegrationHealthUnhealthy, computeIntegrationHealth(chrono, viaChronosphere, allVisible, testNow).Overall.Status)
}

func TestComputeIntegrationHealth_NoDiagnosisOfferedForWebhooks(t *testing.T) {
	in := integrationHealthInputs{Id: "w", Type: "pagerduty_webhook", Source: "user", Name: "pd", Status: "enabled", AccountIds: []string{"acc-1"}}
	assert.Equal(t, reasonNoAutomaticCheck, computeIntegrationHealth(in, nil, allVisible, testNow).Overall.Reason)
}

func TestIntegrationHealthVisibility_TenantWideGrantSeesEveryAccount(t *testing.T) {
	ctx := scopedCtx(t, `{
		"TenantId":"t1","UserId":"u1","Roles":[],"AccountIds":["acc-1","acc-2"],
		"CustomPermissions":{"integrations:Read":true}
	}`)
	visible := integrationHealthVisibility(ctx)
	assert.True(t, visible("acc-1"))
	assert.True(t, visible("acc-2"))

	scoped := scopedCtx(t, `{
		"TenantId":"t1","UserId":"u1","Roles":[],"AccountIds":["acc-1","acc-2"],
		"ScopedCustomPermissions":{"acc-1":{"integrations:Read":true}}
	}`)
	visible = integrationHealthVisibility(scoped)
	assert.True(t, visible("acc-1"))
	assert.False(t, visible("acc-2"))
}

func TestRejectIntegrationHealthFilters(t *testing.T) {
	_, err := rejectIntegrationHealthFilters(nil, QueryRequest{OrderBy: []QueryOrderBy{{Column: "integration_health"}}})
	assert.Error(t, err)
	nested := QueryRequest{Where: QueryWhereClause{And: []QueryWhereClause{{Not: &QueryWhereClause{
		Binary: BinaryWhereClause{"integration_health": {Eq: "x"}},
	}}}}}
	_, err = rejectIntegrationHealthFilters(nil, nested)
	assert.Error(t, err)
	ok := QueryRequest{Where: QueryWhereClause{Binary: BinaryWhereClause{"status": {Eq: "enabled"}}}, OrderBy: []QueryOrderBy{{Column: "name"}}}
	_, err = rejectIntegrationHealthFilters(nil, ok)
	assert.NoError(t, err)
}
