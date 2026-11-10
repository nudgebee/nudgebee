package dashboard

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"nudgebee/services/relay"
	"nudgebee/services/security"
)

const (
	// vmAgentQueryTimeoutSeconds bounds the statement on the agent; the relay
	// call gets a little longer so the agent's own timeout error, which names
	// the cause, arrives before the relay gives up.
	vmAgentQueryTimeoutSeconds = 30
	vmAgentRelayTimeoutSeconds = vmAgentQueryTimeoutSeconds + 10
)

// Indirected so tests can see exactly what is sent without a relay.
var executeProxy = relay.ExecuteProxySingleAttempt

/*
executeVMAgentQuery runs a validated panel command through the integration's
VM agent (forager) rather than a pod.

Postgres goes to `db_query` as the BARE statement. The k8s path wraps it as
`psql … -c 'BEGIN READ ONLY' -c "<sql>" -c 'ROLLBACK'`, and forager's (and
llm-server's) CLI unwrapping keeps only the first `-c` — it would run
`BEGIN READ ONLY` and drop the query. Read-only is asked of the database
instead, through `read_only`, which forager runs as a read-only transaction.
An agent that predates that parameter ignores it and runs the statement
outside one; the keyword filter and function denylist in validateReadOnlySQL
are then the only guard, so that case is logged.

Redis goes to `redis_command`, verb and arguments apart — forager hands them
to the client as separate words. Forager keeps its own verb allowlist, which is
narrower than ours (no CONFIG, PING, TIME, ROLE, LATENCY or COMMAND); its
refusal is shown as it is rather than mirrored here, where a copy would drift.

Single attempt, like the pod path: a retry after a timeout only makes the
answer later and runs the statement on the customer's database again.
*/
func executeVMAgentQuery(ctx *security.RequestContext, req ExecuteQueryRequest, integration PanelIntegration) (*QueryResult, error) {
	command := strings.TrimSpace(req.Command)
	switch req.Datasource {
	case DatasourcePostgres:
		params := map[string]any{
			"query": command,
			// One past the cap, so capRows can tell a full answer from a cut one.
			"max_rows":   maxQueryRows + 1,
			"timeout_ms": vmAgentQueryTimeoutSeconds * 1000,
			"read_only":  true,
		}
		resp, err := executeProxy(ctx.GetContext(), req.AccountId, "db_query", integration.DatasourceKey, params, vmAgentRelayTimeoutSeconds, integration.AgentType)
		if err != nil {
			return nil, vmAgentError(req.Datasource, err)
		}
		if applied, _ := resp["read_only"].(bool); !applied {
			ctx.GetLogger().Warn("dashboard: VM agent ran a panel query without a read-only transaction; upgrade forager",
				"account_id", req.AccountId, "integration_id", integration.Id)
		}
		return proxyRowsResult(resp), nil
	case DatasourceRedis:
		fields := strings.Fields(command)
		// ExecuteQuery has already refused an empty command; checked again so this
		// function does not rely on its caller to keep fields[0] in range.
		if len(fields) == 0 {
			return nil, fmt.Errorf("a %s panel needs a command", req.Datasource)
		}
		args := make([]any, 0, len(fields)-1)
		for _, f := range fields[1:] {
			args = append(args, f)
		}
		params := map[string]any{"command": strings.ToUpper(fields[0]), "args": args}
		resp, err := executeProxy(ctx.GetContext(), req.AccountId, "redis_command", integration.DatasourceKey, params, vmAgentRelayTimeoutSeconds, integration.AgentType)
		if err != nil {
			return nil, vmAgentError(req.Datasource, err)
		}
		return redisValueResult(resp["result"]), nil
	default:
		return nil, fmt.Errorf("a %s panel cannot run through the VM agent; connect this integration with a Kubernetes secret", req.Datasource)
	}
}

func vmAgentError(datasource string, err error) error {
	return fmt.Errorf("the VM agent could not run this %s query: %w", datasource, err)
}

// proxyRowsResult maps forager's `{columns: [{name, type}], rows: [[…]]}` onto
// a QueryResult the way the psql path would have printed it.
func proxyRowsResult(resp map[string]any) *QueryResult {
	rawColumns, _ := resp["columns"].([]any)
	columns := make([]string, 0, len(rawColumns))
	for _, c := range rawColumns {
		name := ""
		if m, ok := c.(map[string]any); ok {
			name, _ = m["name"].(string)
		}
		columns = append(columns, name)
	}
	rawRows, _ := resp["rows"].([]any)
	result := &QueryResult{Columns: columns, Rows: make([][]string, 0, min(len(rawRows), maxQueryRows+1))}
	for _, r := range rawRows {
		cells, _ := r.([]any)
		row := make([]string, len(columns))
		for i := range row {
			if i < len(cells) {
				row[i] = proxyCellText(cells[i])
			}
		}
		result.Rows = append(result.Rows, row)
	}
	return capRows(result)
}

/*
proxyCellText renders one typed value as the psql path would show it: NULL as
empty, booleans as t/f, numbers without exponent notation. A json/jsonb or
array column arrives decoded, so it is encoded back to its JSON text.

The values crossed the relay as JSON, so an integer beyond 2^53 has already
lost precision as a float64 — the price of the agent's typed response.
*/
func proxyCellText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "t"
		}
		return "f"
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(b)
	}
}

/*
redisValueResult tabulates a typed `redis_command` reply.

A string is what redis-cli would have printed (INFO, CLIENT LIST, CLUSTER
INFO), so it goes through the same parser. A map (a RESP3 reply such as
MEMORY STATS) is already key/value. A list is one row per element, as
redis-cli prints it, with nested replies as JSON — not through the text
parser, whose `key:value` split would cut an element like `127.0.0.1:6379`.
*/
func redisValueResult(v any) *QueryResult {
	switch t := v.(type) {
	case string:
		return parseRedisOutput(t)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		result := &QueryResult{Columns: []string{"Key", "Value"}, Rows: make([][]string, 0, min(len(keys), maxQueryRows+1))}
		for _, k := range keys {
			result.Rows = append(result.Rows, []string{k, proxyCellText(t[k])})
		}
		return capRows(result)
	case []any:
		result := &QueryResult{Columns: []string{"Output"}, Rows: make([][]string, 0, min(len(t), maxQueryRows+1))}
		for _, e := range t {
			result.Rows = append(result.Rows, []string{proxyCellText(e)})
		}
		return capRows(result)
	default:
		return &QueryResult{Columns: []string{"Output"}, Rows: [][]string{{proxyCellText(t)}}}
	}
}
