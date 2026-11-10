package dashboard

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// integrationRow builds a listed integration with the config values given.
func integrationRow(id, name, source string, configs map[string]string) core.IntegrationDto {
	dto := core.IntegrationDto{Id: id, Name: name, Source: source, Type: DatasourcePostgres}
	for k, v := range configs {
		dto.Configs = append(dto.Configs, core.IntegrationConfigValue{Name: k, Value: v})
	}
	return dto
}

type proxyCall struct {
	accountID, action, datasourceKey, agentType string
	params                                      map[string]any
}

// stubIntegrations makes every lookup return rows (for the account asked) and
// records the proxy call instead of reaching a relay.
func stubIntegrations(t *testing.T, accountId string, rows []core.IntegrationDto, proxyResp map[string]any) *[]proxyCall {
	t.Helper()
	origList, origProxy := listIntegrationsWithConfigs, executeProxy
	t.Cleanup(func() { listIntegrationsWithConfigs, executeProxy = origList, origProxy })

	listIntegrationsWithConfigs = func(_ *security.RequestContext, acc, _ string, names []string) ([]core.IntegrationDto, error) {
		assert.ElementsMatch(t, panelIntegrationConfigs, names)
		if acc != accountId {
			return []core.IntegrationDto{}, nil
		}
		return rows, nil
	}
	calls := &[]proxyCall{}
	executeProxy = func(_ context.Context, acc, action, key string, params map[string]any, _ int, agentType string) (map[string]any, error) {
		*calls = append(*calls, proxyCall{accountID: acc, action: action, datasourceKey: key, agentType: agentType, params: params})
		return proxyResp, nil
	}
	return calls
}

func panelCtx() *security.RequestContext {
	return security.NewRequestContext(context.Background(), &security.SecurityContext{}, slog.Default(), nil, nil)
}

func TestListPanelIntegrations_ConnectionModeDecidesThePath(t *testing.T) {
	stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("k8s-1", "orders", "user", map[string]string{"connection_mode": "k8s", "k8s_secret": "pg"}),
		// Switched to the VM agent with the old secret still stored: the mode wins.
		integrationRow("vm-1", "ledger", "user", map[string]string{"connection_mode": "vm_agent", "k8s_secret": "stale"}),
		integrationRow("vm-2", "billing", "agent", map[string]string{"connection_mode": "vm_agent", "datasource_key": "billing-db", "agent_type": "proxy"}),
	}, nil)

	got, err := listPanelIntegrations(panelCtx(), "acc-1", DatasourcePostgres)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, PanelIntegration{Id: "k8s-1", Name: "orders", Source: "user", ConnectionMode: "k8s", K8sSecret: "pg"}, got[0])
	assert.True(t, got[1].VMAgent)
	assert.Empty(t, got[1].K8sSecret, "a stale secret must not route a vm_agent integration to a pod")
	assert.Equal(t, "vm-1", got[1].DatasourceKey, "a hand-added vm_agent row is keyed by its own id")
	assert.Equal(t, "billing-db", got[2].DatasourceKey)
	assert.Equal(t, "proxy", got[2].AgentType)
}

func TestResolvePanelIntegration(t *testing.T) {
	k8s := PanelIntegration{Id: "k8s", Name: "orders", Source: "user", K8sSecret: "pg"}
	k8sNewer := PanelIntegration{Id: "k8s-2", Name: "orders-replica", Source: "user", K8sSecret: "pg2"}
	vmUser := PanelIntegration{Id: "vm-user", Name: "ledger", Source: "user", VMAgent: true, DatasourceKey: "vm-user"}
	vmForager := PanelIntegration{Id: "vm-agent", Name: "billing", Source: "agent", VMAgent: true, DatasourceKey: "billing"}
	broken := PanelIntegration{Id: "broken", Name: "half-set-up", Source: "user"}

	cases := []struct {
		name       string
		candidates []PanelIntegration
		pinned     string
		want       string
		wantErr    string
	}{
		// What every working panel ran against before integration_id existed.
		{name: "k8s secret first", candidates: []PanelIntegration{vmForager, vmUser, k8s}, want: "k8s"},
		{name: "oldest k8s when several", candidates: []PanelIntegration{k8s, k8sNewer}, want: "k8s"},
		{name: "hand-added vm before forager-registered", candidates: []PanelIntegration{vmForager, vmUser}, want: "vm-user"},
		{name: "forager-registered alone", candidates: []PanelIntegration{broken, vmForager}, want: "vm-agent"},
		{name: "pin overrides the automatic choice", candidates: []PanelIntegration{k8s, vmForager}, pinned: "vm-agent", want: "vm-agent"},
		{name: "none connected", wantErr: "no postgresql integration is connected"},
		{name: "none runnable", candidates: []PanelIntegration{broken}, wantErr: "neither a Kubernetes secret nor a VM agent"},
		// Another account's (or tenant's) id is simply not in the list.
		{name: "pin not linked to this account", candidates: []PanelIntegration{k8s}, pinned: "someone-elses", wantErr: "not connected to this account"},
		{name: "pin not runnable", candidates: []PanelIntegration{broken}, pinned: "broken", wantErr: "no Kubernetes secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolvePanelIntegration(tc.candidates, DatasourcePostgres, tc.pinned)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Id)
		})
	}
}

func TestListPanelIntegrations_MarksTheAutomaticChoice(t *testing.T) {
	stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("vm-1", "ledger", "agent", map[string]string{"connection_mode": "vm_agent"}),
		integrationRow("broken", "half-set-up", "user", nil),
		integrationRow("k8s-1", "orders", "user", map[string]string{"k8s_secret": "pg"}),
	}, nil)

	got, err := ListPanelIntegrations(panelCtx(), ListIntegrationsRequest{AccountId: "acc-1", Datasource: DatasourcePostgres})
	require.NoError(t, err)
	require.Len(t, got, 2, "an integration a panel cannot reach is not offered")
	assert.Equal(t, "vm-1", got[0].Id)
	assert.False(t, got[0].Automatic)
	assert.Equal(t, "k8s-1", got[1].Id)
	assert.True(t, got[1].Automatic)

	_, err = ListPanelIntegrations(panelCtx(), ListIntegrationsRequest{AccountId: "acc-1", Datasource: DatasourceKubectl})
	assert.Error(t, err, "kubectl runs on the account's agent, not an integration")
}

func TestExecuteQuery_VMAgentPostgresSendsBareReadOnlySQL(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("vm-1", "ledger", "agent", map[string]string{"connection_mode": "vm_agent", "datasource_key": "ledger-db", "agent_type": "proxy"}),
	}, map[string]any{
		"columns":   []any{map[string]any{"name": "state"}, map[string]any{"name": "n"}, map[string]any{"name": "waiting"}, map[string]any{"name": "settings"}},
		"rows":      []any{[]any{"active", float64(12), false, map[string]any{"a": float64(1)}}, []any{nil, float64(1500000), true, nil}},
		"read_only": true,
	})

	sql := "SELECT state, count(*) AS n FROM pg_stat_activity WHERE state = 'active' GROUP BY state"
	got, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourcePostgres, Command: sql})
	require.NoError(t, err)

	require.Len(t, *calls, 1)
	call := (*calls)[0]
	assert.Equal(t, "db_query", call.action)
	assert.Equal(t, "ledger-db", call.datasourceKey)
	assert.Equal(t, "proxy", call.agentType)
	// Bare SQL: forager keeps only the first -c of a psql string, so the k8s
	// wrapper would run BEGIN READ ONLY and drop the query.
	assert.Equal(t, sql, call.params["query"])
	assert.NotContains(t, call.params["query"], "-c")
	assert.NotContains(t, call.params["query"], "BEGIN")
	assert.Equal(t, true, call.params["read_only"])
	assert.Equal(t, maxQueryRows+1, call.params["max_rows"])

	assert.Equal(t, []string{"state", "n", "waiting", "settings"}, got.Columns)
	assert.Equal(t, [][]string{{"active", "12", "f", `{"a":1}`}, {"", "1500000", "t", ""}}, got.Rows)
}

func TestExecuteQuery_VMAgentStillValidates(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("vm-1", "ledger", "agent", map[string]string{"connection_mode": "vm_agent"}),
	}, map[string]any{})

	for _, cmd := range []string{
		"WITH d AS (DELETE FROM orders RETURNING *) SELECT * FROM d",
		"SELECT pg_terminate_backend(42)",
		"SELECT 1; DROP TABLE orders",
	} {
		_, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourcePostgres, Command: cmd})
		assert.Error(t, err, cmd)
	}
	assert.Empty(t, *calls, "a refused statement must never reach the agent")
}

func TestExecuteQuery_PinFromAnotherAccountReachesNothing(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("vm-1", "ledger", "agent", map[string]string{"connection_mode": "vm_agent"}),
	}, map[string]any{})

	_, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-2", Datasource: DatasourcePostgres, Command: "SELECT 1", IntegrationId: "vm-1"})
	require.Error(t, err)
	assert.Empty(t, *calls)
}

func TestExecuteQuery_VMAgentRedis(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", []core.IntegrationDto{
		{Id: "redis-1", Name: "cache", Source: "agent", Type: DatasourceRedis, Configs: []core.IntegrationConfigValue{{Name: "connection_mode", Value: "vm_agent"}}},
	}, map[string]any{"result": "# Memory\r\nused_memory:1024\r\nmaxmemory:0\r\n"})

	got, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourceRedis, Command: "info memory"})
	require.NoError(t, err)
	require.Len(t, *calls, 1)
	assert.Equal(t, "redis_command", (*calls)[0].action)
	// Verb and arguments apart: forager hands them to the client as words.
	assert.Equal(t, "INFO", (*calls)[0].params["command"])
	assert.Equal(t, []any{"memory"}, (*calls)[0].params["args"])
	assert.Equal(t, []string{"Key", "Value"}, got.Columns)
	assert.Equal(t, [][]string{{"used_memory", "1024"}, {"maxmemory", "0"}}, got.Rows)
}

func TestExecuteQuery_VMAgentRabbitMQRefused(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", []core.IntegrationDto{
		{Id: "mq-1", Name: "events", Source: "user", Type: DatasourceRabbitMQ, Configs: []core.IntegrationConfigValue{{Name: "connection_mode", Value: "vm_agent"}}},
	}, map[string]any{})

	_, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourceRabbitMQ, Command: "list queues"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot run through the VM agent")
	assert.Empty(t, *calls)
}

func TestExecuteQuery_VMAgentErrorIsNamed(t *testing.T) {
	stubIntegrations(t, "acc-1", []core.IntegrationDto{
		integrationRow("vm-1", "ledger", "agent", map[string]string{"connection_mode": "vm_agent"}),
	}, nil)
	executeProxy = func(context.Context, string, string, string, map[string]any, int, string) (map[string]any, error) {
		return nil, errors.New(`proxy agent error: command "config" not allowed`)
	}
	_, err := ExecuteQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourcePostgres, Command: "SELECT 1"})
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "the VM agent could not run this postgresql query"), err.Error())
}

func TestRedisValueResult(t *testing.T) {
	// A list element that contains a colon stays whole — the text parser would
	// split `127.0.0.1:6379` into a key and a value.
	got := redisValueResult([]any{"127.0.0.1:6379", float64(3), []any{"GET", "k"}})
	assert.Equal(t, []string{"Output"}, got.Columns)
	assert.Equal(t, [][]string{{"127.0.0.1:6379"}, {"3"}, {`["GET","k"]`}}, got.Rows)

	got = redisValueResult(map[string]any{"peak.allocated": float64(2048), "keys.count": float64(7)})
	assert.Equal(t, [][]string{{"keys.count", "7"}, {"peak.allocated", "2048"}}, got.Rows)

	got = redisValueResult(float64(42))
	assert.Equal(t, [][]string{{"42"}}, got.Rows)
}

func TestProxyRowsResult_CapsRows(t *testing.T) {
	rows := make([]any, maxQueryRows+1)
	for i := range rows {
		rows[i] = []any{float64(i)}
	}
	got := proxyRowsResult(map[string]any{"columns": []any{map[string]any{"name": "id"}}, "rows": rows})
	assert.Len(t, got.Rows, maxQueryRows)
	assert.True(t, got.Truncated)
}

func TestValidateDefinition_IntegrationId(t *testing.T) {
	build := func(mutate func(*Panel)) Definition {
		p := Panel{
			Id: 1, Title: "connections", Type: VizTable, Datasource: DatasourcePostgres,
			AccountIds: []string{"acc-1"}, GridPos: GridPos{W: 6, H: 8},
			IntegrationId: "int-1",
			Targets:       []PanelTarget{{RefId: "A", Expr: "SELECT 1"}},
		}
		mutate(&p)
		return Definition{Panels: []Panel{p}}
	}

	assert.NoError(t, ValidateDefinition(build(func(*Panel) {})))
	assert.Error(t, ValidateDefinition(build(func(p *Panel) { p.AccountIds = []string{"acc-1", "acc-2"} })),
		"one integration on a panel fanning out to two accounts fails one of them")
	assert.Error(t, ValidateDefinition(build(func(p *Panel) { p.AccountIds = nil; p.AccountType = "K8s" })),
		"a type-scoped panel resolves to accounts unknown at save")
	assert.Error(t, ValidateDefinition(build(func(p *Panel) {
		p.Datasource = DatasourceKubectl
		p.AccountType = ""
		p.Targets[0].Expr = "get pods"
	})), "kubectl has no integration to pin")
	assert.NoError(t, ValidateDefinition(build(func(p *Panel) { p.IntegrationId = "" })), "no pin is always fine")
}

func TestExecuteVMAgentQuery_EmptyRedisCommandIsRefused(t *testing.T) {
	calls := stubIntegrations(t, "acc-1", nil, map[string]any{})
	vm := PanelIntegration{Id: "redis-1", VMAgent: true, DatasourceKey: "redis-1"}
	for _, cmd := range []string{"", "   ", "\t\n"} {
		_, err := executeVMAgentQuery(panelCtx(), ExecuteQueryRequest{AccountId: "acc-1", Datasource: DatasourceRedis, Command: cmd}, vm)
		require.Error(t, err, "%q", cmd)
	}
	assert.Empty(t, *calls)
}
