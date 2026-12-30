package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/relay"
	"nudgebee/llm/tools/core"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sshShellQuote returns a single-quoted shell-safe encoding of s, with any
// embedded single quote broken out via close-quote / escaped-quote /
// reopen-quote — the standard POSIX shell-quoting pattern. Used to
// stop the workspace pod's local shell from re-parsing the user's command
// (variable / positional-param / `$(...)` expansion) before ssh transmits it.
//
// Mirrors the same helper in
//   - api-server/services/integrations/ssh.go
//   - collector-server/.../workspace.go
//
// Keep all three in sync.
func sshShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshHostRe and sshUserRe gate caller-supplied host_name / user_name overrides
// for RelayJobSSH commands. The values are interpolated into a shell command
// in the SSH case below, so anything they accept must be safe in that
// position. Patterns are duplicated from
// `relay-server/pkg/server/handlers/workspace.go` (the other site that
// constructs the same ssh command) — kept in sync by convention; both modules
// have unit tests that vet the same metacharacter set.
var sshHostRe = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
var sshUserRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,31}$`)
var oracleServiceNameRe = regexp.MustCompile(`[^a-zA-Z0-9._\-$]`)

type RelayJob string

const (
	RelayJobShell      RelayJob = "shell"
	RelayJobKubectl    RelayJob = "kubectl"
	RelayJobHelm       RelayJob = "helm"
	RelayJobArgoCD     RelayJob = "argocd"
	RelayJobPostgres   RelayJob = "postgres"
	RelayJobMysql      RelayJob = "mysql"
	RelayJobRabbitmq   RelayJob = "rabbitmq"
	RelayJobKafka      RelayJob = "kafka"
	RelayJobRedis      RelayJob = "redis"
	RelayJobClickhouse RelayJob = "clickhouse"
	RelayJobMssql      RelayJob = "mssql"
	RelayJobOracle     RelayJob = "oracle"
	RelayJobSSH        RelayJob = "ssh"
	// RelayJobMongo identifies the MongoDB datasource module. MongoDB is routed
	// to forager via the proxy-agent path (executeMongoViaProxyAgent in
	// tool_mongodb.go), NOT through ExecuteContainerJob, so it is intentionally
	// absent from the ExecuteContainerJob allowlist below. The constant exists
	// for naming consistency with the other datasource modules.
	RelayJobMongo RelayJob = "mongo"
)

// getRelayCommandResponseData extracts the command-execution payload from a
// relay response. Two response shapes exist in production today:
//
//  1. The deeply-nested findings shape used by the analysis path:
//     data.findings[0].evidence[0].data → JSON → [0].data → JSON →
//     {response: "..."}. Handled by the original walk below.
//  2. A simpler shape returned by command-style executions (kubectl, helm,
//     etc.) where data carries the response directly without a findings
//     envelope.
//
// Before #32240 the parser hard-errored on shape #2 with "findings field
// not found or is nil from data" — the shim in the workspace pod surfaced
// that as `Error: Server returned 500: {…findings field not found…}` and
// the LLM had no way to interpret it. Production data showed ~10–15% of
// kubectl_execute calls hitting this path on perfectly valid commands
// (rollout history, exec, helm list). We now fall through to returning
// `data` directly so the caller's downstream `responseParsed["response"]`
// lookup gets a shot at it instead of being aborted with a parser error.
func getRelayCommandResponseData(relayResponse map[string]any) (map[string]any, error) {
	data1, ok := relayResponse["data"].(map[string]any)
	if !ok || data1 == nil {
		return nil, errors.New("data1 field not found or is nil from response")
	}
	findings, ok := data1["findings"].([]any)
	if !ok || findings == nil {
		// Shape #2 — no findings envelope. Treat data itself as the
		// already-extracted command payload; the caller's
		// responseParsed["response"] lookup is the next step.
		return data1, nil
	}

	if len(findings) == 0 {
		return map[string]any{}, nil
	}

	// Every assertion below is comma-ok guarded: the relay findings envelope
	// is external data, so a shape that doesn't match (non-map finding,
	// non-array evidence, non-string data payload) must degrade to "no data"
	// rather than panic and abort the whole agent run.
	firstArrayMap, ok := findings[0].(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}
	evidenceDataArray, ok := firstArrayMap["evidence"].([]any)
	if !ok || len(evidenceDataArray) == 0 {
		return map[string]any{}, nil
	}

	firstEvidence, ok := evidenceDataArray[0].(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}

	firstEvidenceData, ok := firstEvidence["data"].(string)
	if !ok {
		return map[string]any{}, nil
	}

	commandResponseArray := []any{}
	err := common.UnmarshalJson([]byte(firstEvidenceData), &commandResponseArray)
	if err != nil {
		return nil, err
	}

	if len(commandResponseArray) == 0 {
		return map[string]any{}, nil
	}

	firstResponse, ok := commandResponseArray[0].(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}

	firstResponseData, ok := firstResponse["data"].(string)
	if !ok {
		return map[string]any{}, nil
	}

	commandResponse := map[string]any{}
	err = common.UnmarshalJson([]byte(firstResponseData), &commandResponse)

	if err != nil {
		return map[string]any{}, err
	}

	return commandResponse, nil

}

// buildArgoCDFlags builds ArgoCD command flags based on configuration values
func buildArgoCDFlags(configValues []core.ToolConfigValue) string {
	var flags []string

	grpcWeb := false
	configFilePath := ""

	// Parse configuration values
	for _, cfg := range configValues {
		switch cfg.Name {
		case "grpc_web":
			if strings.ToLower(cfg.Value) == "true" {
				grpcWeb = true
			}
		case "config_file_path":
			if cfg.Value != "" {
				configFilePath = cfg.Value
			}
		}
	}

	// Password auth logs in first (argoCDLogin); the session it saves names
	// the server and holds the token.
	if !argoCDKeys(configValues).passwordAuth {
		flags = append(flags, "--server $ARGOCD_SERVER", "--auth-token $ARGOCD_AUTH_TOKEN")
	}

	// Certificates are not verified yet: servers with self-signed certificates
	// would fail, and the integration has no way to supply their CA.
	flags = append(flags, "--insecure")

	// Add optional flags
	if grpcWeb {
		flags = append(flags, "--grpc-web")
	}

	if configFilePath != "" {
		flags = append(flags, "--config", configFilePath)
	}

	return strings.Join(flags, " ")
}

// argoCDSecretKeys names the secret keys holding the ArgoCD server and
// credentials, and says which credentials the integration uses.
type argoCDSecretKeys struct {
	server, authToken, username, password string
	passwordAuth                          bool
}

func argoCDKeys(configValues []core.ToolConfigValue) argoCDSecretKeys {
	keys := argoCDSecretKeys{server: "ARGOCD_SERVER", authToken: "ARGOCD_AUTH_TOKEN", username: "ARGOCD_USERNAME", password: "ARGOCD_PASSWORD"}
	for _, cfg := range configValues {
		if cfg.Value == "" {
			continue
		}
		switch cfg.Name {
		case "server_key_in_secret":
			keys.server = cfg.Value
		case "auth_token_key_in_secret":
			keys.authToken = cfg.Value
		case "username_key_in_secret":
			keys.username = cfg.Value
		case "password_key_in_secret":
			keys.password = cfg.Value
		case "auth_method":
			keys.passwordAuth = cfg.Value == "password"
		}
	}
	return keys
}

var argoCDEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// argoCDLogin returns the `argocd login ... &&` a password-auth integration's
// command runs first, against the configured server; "" for token auth.
func argoCDLogin(configValues []core.ToolConfigValue) (string, error) {
	keys := argoCDKeys(configValues)
	if !keys.passwordAuth {
		return "", nil
	}
	for _, k := range []string{keys.server, keys.username, keys.password} {
		if !argoCDEnvName.MatchString(k) {
			return "", fmt.Errorf("relay: argocd secret key %q is not a valid environment variable name", k)
		}
	}
	return fmt.Sprintf(`argocd login "$%s" --username "$%s" --password "$%s" %s > /dev/null && `,
		keys.server, keys.username, keys.password, buildArgoCDFlags(configValues)), nil
}

// isVMAgentMode checks if the integration config has connection_mode=vm_agent
func isVMAgentMode(values []core.ToolConfigValue) bool {
	for _, v := range values {
		// Trimmed as api-server reads it, so both agree on the mode.
		if v.Name == "connection_mode" && strings.TrimSpace(v.Value) == "vm_agent" {
			return true
		}
	}
	return false
}

// isDBProxyModule returns true for database modules that the proxy agent supports
func isDBProxyModule(module RelayJob) bool {
	return slices.Contains([]RelayJob{RelayJobPostgres, RelayJobMysql, RelayJobClickhouse, RelayJobRedis, RelayJobMssql, RelayJobOracle}, module)
}

// isSSHProxyModule returns true for SSH module that the proxy agent supports
func isSSHProxyModule(module RelayJob) bool {
	return module == RelayJobSSH
}

// oracleWorkspaceCommand holds the parsed components of a workspace sqlplus command.
type oracleWorkspaceCommand struct {
	SQL      string
	Database string
}

// extractOracleWorkspaceCommand parses a workspace sqlplus command.
// Expected format: sqlplus [-d "database"] -Q "SQL"
// Handles escaped quotes (\") inside the SQL string.
func extractOracleWorkspaceCommand(command string) oracleWorkspaceCommand {
	lower := strings.ToLower(command)
	if !strings.HasPrefix(lower, "sqlplus") {
		return oracleWorkspaceCommand{SQL: command}
	}

	result := oracleWorkspaceCommand{}

	// Extract -d flag for database override
	if dIdx := strings.Index(lower, " -d "); dIdx >= 0 {
		result.Database = extractEscapedQuotedArg(command[dIdx+4:])
	}

	// Extract -Q flag for SQL
	if qIdx := strings.Index(lower, " -q "); qIdx >= 0 {
		result.SQL = extractEscapedQuotedArg(command[qIdx+4:])
	} else {
		result.SQL = command
	}

	return result
}

// extractEscapedQuotedArg extracts a possibly-quoted argument, handling both
// double-quoted (`"arg"`, with `\"` escapes — the format tool_mssql.go etc.
// produce) and POSIX-shell single-quoted (`'arg'`, with `'\”` shell-escape —
// the format the workspace shim reserializes os.Args into before POSTing back
// to /api/v1/workspace/execute). Mirrors forager's sanitizeQuery extractor so
// behaviour is consistent on either side of the relay.
func extractEscapedQuotedArg(s string) string {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return ""
	}

	// Double-quoted: scan for closing ", honouring \" escapes.
	if s[0] == '"' {
		var result strings.Builder
		i := 1 // skip opening quote
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) && s[i+1] == '"' {
				result.WriteByte('"')
				i += 2
				continue
			}
			if s[i] == '"' {
				return result.String()
			}
			result.WriteByte(s[i])
			i++
		}
		return result.String() // unclosed quote, return what we have
	}

	// Single-quoted: POSIX shells have no in-string escape for `'`, so the
	// standard trick is to close the quote, insert a literal `'` via `\'`,
	// and reopen — `'foo'\''bar'`. Reassemble by splitting on `'` and
	// collapsing any `'\''` sequence back into a single `'`.
	if s[0] == '\'' {
		inner := s[1:]
		var result strings.Builder
		for {
			end := strings.IndexByte(inner, '\'')
			if end < 0 {
				return result.String() // unclosed quote
			}
			result.WriteString(inner[:end])
			rest := inner[end+1:]
			if strings.HasPrefix(rest, `\''`) {
				result.WriteByte('\'')
				inner = rest[3:]
				continue
			}
			return result.String()
		}
	}

	// Unquoted: take the first space-delimited token.
	if idx := strings.IndexByte(s, ' '); idx >= 0 {
		return s[:idx]
	}
	return s
}

// unwrapCLIWrappedQuery strips the CLI-tool wrapping that the workspace shim
// adds (sqlcmd/psql/mariadb/sqlplus -Q/-c/-e "SQL") and returns the raw SQL
// plus any database flag found. Forager has equivalent logic in sanitizeQuery,
// but only on builds >= 2026-03-27 (commit 5754003). We unwrap here so the
// VM agent receives pure SQL regardless of forager version.
//
// Two guards against false positives:
//
//  1. We dispatch on `module` and only accept the wrapper prefix expected for
//     that module. A raw SQL query that happens to start with another tool's
//     name (e.g. a raw MSSQL query beginning with "psql") is returned
//     unchanged.
//
//  2. Database-flag lookups are bounded to the substring *before* the query
//     flag (`-Q` / `-c` / `-e`). The SQL payload lives after that flag, so
//     scanning the full string could match `-d` / `--dbname` tokens inside
//     string literals in the payload.
func unwrapCLIWrappedQuery(query string, module RelayJob) (sql string, database string) {
	q := strings.TrimSpace(query)
	lower := strings.ToLower(q)

	// flagArgBefore returns the value of `flag` if it appears before `limit`
	// in the lowered command line, otherwise "".
	flagArgBefore := func(flag string, limit int) string {
		head := lower
		if limit >= 0 && limit <= len(lower) {
			head = lower[:limit]
		}
		if idx := strings.Index(head, flag); idx >= 0 {
			return extractEscapedQuotedArg(q[idx+len(flag):])
		}
		return ""
	}

	switch module {
	case RelayJobMssql:
		// sqlcmd [-d "db"] -Q "SQL" -s "..." -W
		if !strings.HasPrefix(lower, "sqlcmd") {
			break
		}
		qIdx := strings.Index(lower, " -q ")
		if qIdx < 0 {
			break
		}
		return extractEscapedQuotedArg(q[qIdx+4:]), flagArgBefore(" -d ", qIdx)

	case RelayJobOracle:
		// sqlplus [-d "db"] -Q "SQL" (workspace convention; real sqlplus lacks -Q)
		if !strings.HasPrefix(lower, "sqlplus") {
			break
		}
		qIdx := strings.Index(lower, " -q ")
		if qIdx < 0 {
			break
		}
		return strings.TrimRight(extractEscapedQuotedArg(q[qIdx+4:]), "; \t\n"), flagArgBefore(" -d ", qIdx)

	case RelayJobPostgres:
		// psql [--dbname db] -c "\copy (SQL) TO stdout WITH CSV HEADER" | psql ... -c "SQL"
		if !strings.HasPrefix(lower, "psql") {
			break
		}
		cIdx := strings.Index(lower, " -c ")
		if cIdx < 0 {
			break
		}
		database = flagArgBefore(" --dbname ", cIdx)
		inner := extractEscapedQuotedArg(q[cIdx+4:])
		lowerInner := strings.ToLower(inner)
		if strings.HasPrefix(lowerInner, `\copy`) {
			open := strings.Index(inner, "(")
			closeMark := strings.LastIndex(strings.ToUpper(inner), ") TO")
			if open >= 0 && closeMark > open {
				return strings.TrimSpace(inner[open+1 : closeMark]), database
			}
		}
		return inner, database

	case RelayJobMysql:
		// mariadb [flags] -e "SQL" — no database flag extraction (connection uses $MYSQL_DATABASE env var).
		if !strings.HasPrefix(lower, "mariadb") && !strings.HasPrefix(lower, "mysql") {
			break
		}
		if idx := strings.Index(lower, " -e "); idx >= 0 {
			return extractEscapedQuotedArg(q[idx+4:]), ""
		}
	}
	// Wrong module prefix, unknown wrapper, or missing query flag — leave as-is.
	return query, ""
}

// getConfigValue returns the value of a named config from the tool config values.
func getConfigValue(values []core.ToolConfigValue, name string) string {
	for _, v := range values {
		if v.Name == name {
			return v.Value
		}
	}
	return ""
}

// executeViaProxyAgent sends a db_query request to the agent via the relay
func executeViaProxyAgent(toolContext core.NbToolContext, module RelayJob, query string, accountId string, configs map[string]any) (any, error) {
	// datasource_key is the agent-side datasource identifier — defaults to integration ID
	datasourceKey := getConfigValue(toolContext.ToolConfig.Values, "datasource_key")
	if datasourceKey == "" {
		if toolContext.ToolConfig.Id != "" {
			datasourceKey = toolContext.ToolConfig.Id
		} else {
			return nil, errors.New("vm_agent integration missing datasource_key config value")
		}
	}

	// agent_type is the relay agent type that handles this datasource (e.g. "k8s", "proxy")
	agentType := getConfigValue(toolContext.ToolConfig.Values, "agent_type")
	if agentType == "" {
		// Derive from connection_mode: vm_agent → proxy, otherwise k8s
		connectionMode := getConfigValue(toolContext.ToolConfig.Values, "connection_mode")
		if connectionMode == "vm_agent" {
			agentType = "proxy"
		} else {
			agentType = "k8s"
		}
	}

	params := map[string]any{
		"datasource_id": datasourceKey,
		"query":         query,
		"timeout_ms":    float64(config.Config.LlmServerRelayPodExecutionTimeoutSeconds * 1000),
	}
	if dbName, ok := configs["database"]; ok {
		if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
			params["database"] = dbNameStr
		}
	}

	actionParam := relay.ActionExecuteBody{
		AccountID:    accountId,
		ActionName:   "db_query",
		ActionParams: params,
		AgentType:    agentType,
		Timeout:      time.Second * time.Duration(config.Config.LlmServerRelayPodExecutionTimeoutSeconds),
	}

	response, err := relay.Execute(toolContext.GoContext(), relay.FromRequestContext(toolContext.Ctx), actionParam)
	if err != nil {
		return nil, fmt.Errorf("proxy agent db_query failed: %w", err)
	}

	return parseProxyDBResponse(response)
}

// parseProxyDBResponse converts the proxy agent's {columns, rows, row_count} response
// into an array-of-objects JSON string matching what callers expect.
func parseProxyDBResponse(response map[string]any) (string, error) {
	dataStr, ok := response["data"].(string)
	if !ok {
		return "", errors.New("proxy response missing 'data' field")
	}

	var dbResult map[string]any
	if err := json.Unmarshal([]byte(dataStr), &dbResult); err != nil {
		return "", fmt.Errorf("failed to parse proxy db_query data: %w", err)
	}

	// Check for error in response
	if errMsg, ok := dbResult["error"].(string); ok && errMsg != "" {
		return "", fmt.Errorf("proxy db_query error: %s", errMsg)
	}

	columnsRaw, ok := dbResult["columns"].([]any)
	if !ok && dbResult["columns"] != nil {
		return "", fmt.Errorf("proxy response 'columns' field has unexpected type %T", dbResult["columns"])
	}
	rowsRaw, ok2 := dbResult["rows"].([]any)
	if !ok2 && dbResult["rows"] != nil {
		return "", fmt.Errorf("proxy response 'rows' field has unexpected type %T", dbResult["rows"])
	}

	if columnsRaw == nil {
		return "[]", nil
	}

	// Extract column names from [{name: "col1", type: "text"}, ...]
	colNames := make([]string, len(columnsRaw))
	for i, c := range columnsRaw {
		if colMap, ok := c.(map[string]any); ok {
			if name, ok := colMap["name"].(string); ok {
				colNames[i] = name
			}
		}
	}

	// Convert rows [[val1, val2], ...] to [{col1: val1, col2: val2}, ...]
	result := make([]map[string]any, 0, len(rowsRaw))
	for _, row := range rowsRaw {
		rowArr, ok := row.([]any)
		if !ok {
			continue
		}
		obj := make(map[string]any, len(colNames))
		for i, colName := range colNames {
			if i < len(rowArr) {
				obj[colName] = rowArr[i]
			}
		}
		result = append(result, obj)
	}

	b, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// proxySSHTargetHost picks the host for a proxy-agent ssh_command: the
// per-call host_name, else the config's `host` value (the integration's own
// host, or the discovered VM's IP IdentifyConfig / resolveCallHost set on a
// copy of a dynamic integration). Empty when neither is set.
func proxySSHTargetHost(toolConfig core.ToolConfig, configs map[string]any) (string, error) {
	if hn, ok := configs["host_name"].(string); ok && strings.TrimSpace(hn) != "" {
		hn = strings.TrimSpace(hn)
		if !sshHostRe.MatchString(hn) {
			return "", fmt.Errorf("invalid host_name %q: must be a hostname or IPv4 address", hn)
		}
		return hn, nil
	}
	if host := strings.TrimSpace(getConfigValue(toolConfig.Values, "host")); host != "" {
		if !sshHostRe.MatchString(host) {
			return "", fmt.Errorf("invalid host %q in integration config", host)
		}
		return host, nil
	}
	return "", nil
}

// executeSSHViaProxyAgent sends an ssh_command request to the forager agent via the relay
func executeSSHViaProxyAgent(toolContext core.NbToolContext, command string, accountId string, configs map[string]any) (any, error) {
	host, err := proxySSHTargetHost(toolContext.ToolConfig, configs)
	if err != nil {
		return nil, err
	}
	if host == "" && isDynamicSSHConfig(toolContext.ToolConfig) {
		return nil, fmt.Errorf("no target host for dynamic ssh integration %s: pass host_name, or an instance id, IP or name of a VM it can reach", toolContext.ToolConfig.Name)
	}

	datasourceKey := getConfigValue(toolContext.ToolConfig.Values, "datasource_key")
	if datasourceKey == "" {
		if toolContext.ToolConfig.Id != "" {
			datasourceKey = toolContext.ToolConfig.Id
		} else {
			return nil, errors.New("vm_agent integration missing datasource_key config value")
		}
	}

	agentType := getConfigValue(toolContext.ToolConfig.Values, "agent_type")
	if agentType == "" {
		connectionMode := getConfigValue(toolContext.ToolConfig.Values, "connection_mode")
		if connectionMode == "vm_agent" {
			agentType = "proxy"
		} else {
			agentType = "k8s"
		}
	}

	params := map[string]any{
		"datasource_id": datasourceKey,
		"command":       command,
		"timeout_ms":    float64(config.Config.LlmServerRelayPodExecutionTimeoutSeconds * 1000),
	}
	if host != "" {
		params["host"] = host
	}

	actionParam := relay.ActionExecuteBody{
		AccountID:    accountId,
		ActionName:   "ssh_command",
		ActionParams: params,
		AgentType:    agentType,
		Timeout:      time.Second * time.Duration(config.Config.LlmServerRelayPodExecutionTimeoutSeconds),
	}

	response, err := relay.Execute(toolContext.GoContext(), relay.FromRequestContext(toolContext.Ctx), actionParam)
	if err != nil {
		return nil, fmt.Errorf("proxy agent ssh_command failed: %w", err)
	}

	return parseProxySSHResponse(response)
}

// parseProxySSHResponse extracts stdout/stderr from the proxy agent's SSH response.
func parseProxySSHResponse(response map[string]any) (string, error) {
	dataStr, ok := response["data"].(string)
	if !ok {
		return "", errors.New("proxy SSH response missing 'data' field")
	}

	var sshResult map[string]any
	if err := json.Unmarshal([]byte(dataStr), &sshResult); err != nil {
		return "", fmt.Errorf("failed to parse proxy ssh_command data: %w", err)
	}

	if errMsg, ok := sshResult["error"].(string); ok && errMsg != "" {
		return "", fmt.Errorf("proxy ssh_command error: %s", errMsg)
	}

	// Return as JSON with stdout/stderr fields
	result, err := json.Marshal(sshResult)
	if err != nil {
		return "", err
	}
	return string(result), nil
}

var (
	// rabbitmqAPIShimHeader parses the `METHOD /path [extra]` header of a
	// rabbitmq-api shim invocation. \s+ between the header tokens tolerates
	// tabs and multi-space runs; interior whitespace inside the optional
	// [extra] group is preserved so JSON bodies and shell-quoted args pass
	// through intact. Mirror of the regex in collector-server/.../workspace.go
	// — keep both in sync.
	rabbitmqAPIShimHeader = regexp.MustCompile(`^\s*rabbitmq-api\s+(\S+)\s+(\S+)(?:\s+([\s\S]*?))?\s*$`)

	// rabbitmqAPIPathAllowlist restricts the shim's /path segment to characters
	// that are both URL-legal AND safe to interpolate inside a double-quoted
	// shell string. Rejects $, `, \, ", ', ;, |, <, >, (, ), {, }, !, *,
	// whitespace — the characters that would let the path close the quoted
	// URL or trigger command substitution and defeat the scope-lock.
	rabbitmqAPIPathAllowlist = regexp.MustCompile(`^/[A-Za-z0-9\-._~/?&=#%@:+,\[\]]*$`)
)

// rewriteRabbitmqAPICommand transforms `rabbitmq-api METHOD /path [extra]`
// into an authenticated, scope-locked curl invocation against the customer's
// RabbitMQ HTTP Management API. Host/port are hard-locked to
// $RABBITMQ_HOST:$RABBITMQ_PORT (matching the port the sibling rabbitmqadmin
// rewrite uses — the mgmt API is served on $RABBITMQ_PORT per the mounted
// secret; do NOT hardcode 15672). Path is allowlist-filtered so it can't
// break out of the double-quoted URL (see PR #35005 for the shell-injection
// details Gemini flagged).
//
// Kept in sync with the twin implementation in
// collector-server/k8s-collector/relay-server/pkg/server/handlers/workspace.go.
// Both must accept the same input surface and produce equivalent curl strings
// — the outbound rewrite here fires on the rabbit_execute tool path and on
// the workspace-shim path via workspace_proxy; the relay-server helper fires
// on the direct shim → relay-server /workspace/execute endpoint.
func rewriteRabbitmqAPICommand(command string) (string, error) {
	m := rabbitmqAPIShimHeader.FindStringSubmatch(command)
	if m == nil {
		return "", fmt.Errorf("rabbitmq-api: expected 'rabbitmq-api METHOD /path [extra args]', got %q", command)
	}
	method := strings.ToUpper(m[1])
	switch method {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD":
	default:
		return "", fmt.Errorf("rabbitmq-api: unsupported HTTP method %q (allowed: GET/POST/PUT/DELETE/PATCH/HEAD)", m[1])
	}
	path := m[2]
	if !rabbitmqAPIPathAllowlist.MatchString(path) {
		return "", fmt.Errorf("rabbitmq-api: path %q contains characters outside the safe URL-path allowlist "+
			"(letters, digits, and -._~/?&=#%%@:+,[]); reject prevents shell breakout inside the double-quoted URL",
			path)
	}
	extra := ""
	if m[3] != "" {
		extra = " " + m[3]
	}
	return fmt.Sprintf(`curl -s -X %s -u "$RABBITMQ_USER:$RABBITMQ_PASSWORD" "http://$RABBITMQ_HOST:$RABBITMQ_PORT%s"%s`,
		method, path, extra), nil
}

func ExecuteContainerJob(toolContext core.NbToolContext, module RelayJob, query string, accountId string, configs map[string]any, raw bool) (any, error) {

	if !slices.Contains([]RelayJob{RelayJobShell, RelayJobPostgres, RelayJobMysql, RelayJobMssql, RelayJobClickhouse, RelayJobOracle, RelayJobKubectl, RelayJobRabbitmq, RelayJobRedis, RelayJobHelm, RelayJobArgoCD, RelayJobSSH, RelayJobKafka}, module) {
		return nil, errors.New("module not supported")
	}

	// This is the final shared boundary for kubectl relay execution. Several
	// legitimate callers dispatch here directly instead of going through
	// KubectlExecuteTool.Call, so enforcing the hard-deny policy here prevents
	// workspace shims and any current or future direct caller from reading
	// secret-bearing resources or mounted secret paths.
	if module == RelayJobKubectl {
		if err := ValidateKubectlRelayCommand(query); err != nil {
			return nil, &CommandBlockedError{Message: err.Error()}
		}
	}

	if database, ok := configs["database"].(string); ok && module == RelayJobPostgres {
		if err := dsCheckPsqlConninfo(database); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}
	}

	// Route DB queries to proxy agent for vm_agent integrations
	if isDBProxyModule(module) && isVMAgentMode(toolContext.ToolConfig.Values) {
		// When called from the workspace shim (raw=true) the query is already
		// wrapped in CLI-tool syntax (sqlcmd/psql/mariadb/sqlplus -Q/-c/-e "SQL").
		// Older forager builds don't strip this, so MSSQL/PG see the flags as
		// SQL tokens and fail with "Incorrect syntax near 'Q'/'d'". Unwrap here
		// to make the fix independent of forager binary version.
		if raw {
			unwrapped, db := unwrapCLIWrappedQuery(query, module)
			query = unwrapped
			if db != "" {
				if configs == nil {
					configs = map[string]any{}
				}
				configs["database"] = db
			}
		}
		return executeViaProxyAgent(toolContext, module, query, accountId, configs)
	}

	// Route SSH commands to proxy agent for vm_agent integrations
	if isSSHProxyModule(module) && isVMAgentMode(toolContext.ToolConfig.Values) {
		return executeSSHViaProxyAgent(toolContext, query, accountId, configs)
	}

	explainQuery := false
	switch module {
	case RelayJobSSH:
		// Resolution order per the integration field descriptions:
		//   (3) env-var defaults from the mounted k8s secret (SSH_USER / SSH_HOST)
		//   (2) integration's saved `host` / `username` config values
		//   (1) per-command host_name / user_name passed in `configs`
		// Any value that lands in the shell command is regex-checked —
		// including saved DB values (defense in depth).
		sshUser := "$SSH_USER"
		sshHost := "$SSH_HOST"
		if savedHost := strings.TrimSpace(getConfigValue(toolContext.ToolConfig.Values, "host")); savedHost != "" {
			if !sshHostRe.MatchString(savedHost) {
				return nil, fmt.Errorf("invalid saved host %q in integration config", savedHost)
			}
			sshHost = savedHost
		}
		if savedUser := strings.TrimSpace(getConfigValue(toolContext.ToolConfig.Values, "username")); savedUser != "" {
			if !sshUserRe.MatchString(savedUser) {
				return nil, fmt.Errorf("invalid saved username %q in integration config", savedUser)
			}
			sshUser = savedUser
		}
		if hn, ok := configs["host_name"].(string); ok && hn != "" {
			if !sshHostRe.MatchString(hn) {
				return nil, fmt.Errorf("invalid host_name %q: must be a hostname or IPv4 address", hn)
			}
			sshHost = hn
		}
		if un, ok := configs["user_name"].(string); ok && un != "" {
			if !sshUserRe.MatchString(un) {
				return nil, fmt.Errorf("invalid user_name %q: must start with a letter or underscore and contain only alphanumerics, dot, underscore, hyphen", un)
			}
			sshUser = un
		}
		// NOTE: keep the `mkdir / echo $SSH_KEY / ssh user@host '<cmd>'`
		// template in sync with the two other construction sites:
		//   - api-server/services/integrations/ssh.go (executeInternal)
		//   - collector-server/.../workspace.go (case "ssh" in buildWorkspaceAction)
		//
		// `sshShellQuote` single-quotes `query` so the workspace pod's local
		// shell can't re-parse it before ssh transmits it. Without this,
		// `$VAR` / `$1` / `$(...)` / backticks in the user's command get
		// expanded locally rather than on the remote host (e.g.
		// `awk '{print $1}'` was being delivered as `awk '{print }'`).
		//
		// `-o ConnectTimeout=10` surfaces unreachable-host failures within
		// 10s instead of waiting for the 60s pod-execution timeout.
		query = fmt.Sprintf(`mkdir -p ~/.ssh && echo "$SSH_KEY" > ~/.ssh/id_rsa && chmod 600 ~/.ssh/id_rsa && ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=10 %s@%s %s`, sshUser, sshHost, sshShellQuote(query))
	case RelayJobPostgres:
		pgFlags := ""
		if dbName, ok := configs["database"]; ok {
			if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
				pgFlags = " --dbname " + common.ShellEscape(dbNameStr)
			}
		}

		query = strings.TrimSpace(query)
		if !strings.HasPrefix(query, "psql") {
			if err := checkEmbeddedSQL("psql-copy", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			if (strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "explain ")) || (strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "explain analyze")) {
				query = fmt.Sprintf(`psql %s -c %s`, pgFlags, common.ShellEscape(query))
				explainQuery = true
			} else {
				query = strings.TrimSpace(query)
				query = strings.TrimSuffix(query, ";")
				query = fmt.Sprintf(`psql %s -c %s`, pgFlags, common.ShellEscape(`\copy (`+query+`) TO stdout WITH CSV HEADER`))
			}
		} else {
			if err := checkDatastoreCommand("postgres", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			query = strings.Replace(query, "psql", "psql "+pgFlags, 1)
		}
	case RelayJobMysql:
		mysqlFlags := `--user=$MYSQL_USER --ssl=0 --password=$MYSQL_PASSWD --host=$MYSQL_HOST --port=$MYSQL_PORT`
		if dbName, ok := configs["database"]; ok {
			if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
				mysqlFlags += " --database=" + common.ShellEscape(dbNameStr)
			}
		}

		query = strings.TrimSpace(query)
		if !raw {
			if err := checkEmbeddedSQL("mysql", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			if (strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "explain ")) || (strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "explain analyze")) {
				query = fmt.Sprintf(`mariadb %s -e %s`, mysqlFlags, common.ShellEscape(query))
				explainQuery = true
			} else {
				query = strings.TrimSpace(query)
				query = strings.TrimSuffix(query, ";")
				query = fmt.Sprintf(`mariadb %s -e %s`, mysqlFlags, common.ShellEscape(query))
			}
		} else {
			// The guard pins the first word to mysql or mariadb, so the
			// flags go right after it rather than after the first
			// "mysql" substring anywhere in the command.
			if err := checkDatastoreCommand("mysql", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			bin, rest := query, ""
			if i := strings.IndexAny(query, " \t"); i >= 0 {
				bin, rest = query[:i], query[i:]
			}
			query = bin + " " + mysqlFlags + rest
		}

	case RelayJobMssql:
		mssqlFlags := `-S "$MSSQL_HOST,$MSSQL_PORT" -U "$MSSQL_USER" -P "$MSSQL_PASSWORD"`
		if dbName, ok := configs["database"]; ok {
			if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
				mssqlFlags += " -d " + common.ShellEscape(dbNameStr)
			}
		}

		query = strings.TrimSpace(query)
		if !raw {
			if err := checkEmbeddedSQL("sqlcmd", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			query = strings.TrimSuffix(query, ";")
			query = fmt.Sprintf(`sqlcmd %s -Q %s -s "	" -W`, mssqlFlags, common.ShellEscape(query))
		} else {
			if err := checkDatastoreCommand("mssql", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			query = strings.Replace(query, "sqlcmd", "sqlcmd "+mssqlFlags, 1)
		}

	case RelayJobOracle:
		oracleService := "$ORACLE_SERVICE"
		if dbName, ok := configs["database"]; ok {
			if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
				// Sanitize service name: only allow alphanumeric, dot, underscore, hyphen, dollar
				oracleService = common.ShellEscape(oracleServiceNameRe.ReplaceAllString(dbNameStr, ""))
			}
		}

		if raw {
			// Workspace path: command is 'sqlplus [-d "db"] -Q "SQL"'.
			// Extract the SQL from the -Q flag and -d for database override.
			parsed := extractOracleWorkspaceCommand(query)
			query = parsed.SQL
			if parsed.Database != "" && oracleService == "$ORACLE_SERVICE" {
				oracleService = common.ShellEscape(oracleServiceNameRe.ReplaceAllString(parsed.Database, ""))
			}
		}

		query = strings.TrimSpace(query)
		query = strings.TrimSuffix(query, ";")
		if err := checkEmbeddedSQL("sqlplus", query); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}

		// Prevent heredoc breakout: remove any line that is exactly "EOF"
		lines := strings.Split(query, "\n")
		var safeLines []string
		for _, line := range lines {
			if strings.TrimSpace(line) != "EOF" {
				safeLines = append(safeLines, line)
			}
		}
		query = strings.Join(safeLines, "\n")

		// -R 3: restricted mode, so the SQL cannot run HOST, EDIT, @ or SPOOL.
		query = fmt.Sprintf(
			`sqlplus -S -R 3 $ORACLE_USER/$ORACLE_PASSWORD@//$ORACLE_HOST:${ORACLE_PORT:-1521}/%s <<'EOF'`+"\n"+
				`SET MARKUP CSV ON`+"\n"+
				`SET FEEDBACK OFF`+"\n"+
				`SET HEADING ON`+"\n"+
				`%s;`+"\n"+
				`EXIT;`+"\n"+
				`EOF`,
			oracleService, query,
		)

	case RelayJobClickhouse:
		chHost := "CLICKHOUSE_HOST"
		chPort := "9000"
		// The k8s secret's CLICKHOUSE_DATABASE, expanded in the pod; "default" when unset.
		chDatabase := "${CLICKHOUSE_DATABASE:-default}"
		chUserKeyInSecret := "CLICKHOUSE_USER"
		chPasswordKeyInSecret := "CLICKHOUSE_PASSWORD"
		chSecure := false

		for _, cfg := range toolContext.ToolConfig.Values {
			switch cfg.Name {
			case "host":
				chHost = cfg.Value
			case "port":
				if cfg.Value != "" {
					chPort = cfg.Value
				}
			case "database":
				if cfg.Value != "" {
					chDatabase = common.ShellEscape(cfg.Value)
				}
			case "secret_user_key":
				if cfg.Value != "" {
					chUserKeyInSecret = cfg.Value
				}
			case "secret_password_key":
				if cfg.Value != "" {
					chPasswordKeyInSecret = cfg.Value
				}
			case "secure_connection":
				if strings.ToLower(cfg.Value) == "true" {
					chSecure = true
					if chPort == "9000" && !configValueExists(toolContext.ToolConfig.Values, "port") {
						chPort = "9440"
					}
				}
			}
		}

		if dbName, ok := configs["database"]; ok {
			if dbNameStr, ok := dbName.(string); ok && dbNameStr != "" {
				chDatabase = common.ShellEscape(dbNameStr)
			}
		}

		secureFlag := ""
		if chSecure {
			secureFlag = "--secure"
		}

		// When host is the sentinel, expand it from the k8s secret env var at
		// runtime ($CLICKHOUSE_HOST). When it's an actual hostname from tool
		// config, embed it literally — matching relay-server's buildWorkspaceAction.
		hostExpr := "$" + chHost
		if chHost != "CLICKHOUSE_HOST" {
			hostExpr = chHost
		}
		chFlags := fmt.Sprintf(`--host %s --port %s --user $%s --password $%s --database %s %s`,
			hostExpr, chPort, chUserKeyInSecret, chPasswordKeyInSecret, chDatabase, secureFlag)

		query = strings.TrimSpace(query)
		if !raw {
			if err := checkEmbeddedSQL("clickhouse", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			query = strings.TrimSuffix(query, ";")
			query = fmt.Sprintf(`clickhouse client %s --query %s --format CSVWithNames --send_logs_level=none --progress=0`,
				chFlags, common.ShellEscape(query))
		} else {
			if err := checkDatastoreCommand("clickhouse", query); err != nil {
				return nil, datastoreRefused(toolContext, module, err)
			}
			// For raw mode, inject flags and normalise the binary name.
			// The relay shell image ships only the `clickhouse` multi-call binary
			// (no `clickhouse-client` symlink), so rewrite the hyphenated form to
			// the `clickhouse client` subcommand — matching buildWorkspaceAction
			// in the relay-server.
			if strings.HasPrefix(query, "clickhouse client") {
				query = strings.Replace(query, "clickhouse client", "clickhouse client "+chFlags, 1)
			} else if strings.HasPrefix(query, "clickhouse-client") {
				query = strings.Replace(query, "clickhouse-client", "clickhouse client "+chFlags, 1)
			}
		}

	case RelayJobRabbitmq:
		// Ordering: rabbitmq-api is the scoped HTTP Management API shim (PR #35005).
		// Its rewrite produces a fully-formed curl string with basic-auth already
		// injected and host/port hard-locked, so it must run BEFORE the generic
		// rabbitmqadmin / curl branches — otherwise the plain curl-injection
		// below would double-add -u and mangle the command. Kept in sync with
		// collector-server/.../workspace.go's rabbitmq case; the two rewrites
		// must accept the same inputs and produce equivalent curl strings.
		// checkDatastoreCommand pins the first word to rabbitmqadmin,
		// rabbitmq-api or curl, refuses options that pick another host or
		// credentials, and allows curl only against the broker's
		// management URL.
		query = strings.TrimSpace(query)
		if err := checkDatastoreCommand("rabbitmq", query); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}
		switch {
		case strings.HasPrefix(query, "rabbitmq-api"):
			rewritten, err := rewriteRabbitmqAPICommand(query)
			if err != nil {
				return nil, err
			}
			query = rewritten
		case strings.HasPrefix(query, "rabbitmqadmin"):
			query = strings.Replace(query, "rabbitmqadmin", "rabbitmqadmin --host $RABBITMQ_HOST --port $RABBITMQ_PORT --username $RABBITMQ_USER --password $RABBITMQ_PASSWORD ", 1)
		case strings.HasPrefix(query, "curl"):
			// Inject basic-auth credentials for RabbitMQ HTTP Management API calls.
			// The URL targets $RABBITMQ_HOST:$RABBITMQ_PORT — the same host/port the
			// working rabbitmqadmin path uses. Do NOT rewrite the port: the mgmt API
			// is served on $RABBITMQ_PORT per the mounted secret, so hardcoding 15672
			// (the previous behaviour) broke setups whose mgmt port differs.
			query = strings.Replace(query, "curl ", "curl -s -u $RABBITMQ_USER:$RABBITMQ_PASSWORD ", 1)
		}
	case RelayJobKafka:
		// Inject -b $KAFKA_BROKERS plus SASL/TLS -X flags. The SASL/TLS flags use ${VAR:+...}
		// so they expand to nothing when the key is absent from the secret (PLAINTEXT clusters),
		// and the value is double-quoted to survive spaces / shell metacharacters.
		kafkaFlags := `-b "$KAFKA_BROKERS"` +
			`${KAFKA_SECURITY_PROTOCOL:+ -X security.protocol="$KAFKA_SECURITY_PROTOCOL"}` +
			`${KAFKA_SASL_MECHANISM:+ -X sasl.mechanism="$KAFKA_SASL_MECHANISM"}` +
			`${KAFKA_SASL_USERNAME:+ -X sasl.username="$KAFKA_SASL_USERNAME"}` +
			`${KAFKA_SASL_PASSWORD:+ -X sasl.password="$KAFKA_SASL_PASSWORD"}`
		query = strings.TrimSpace(query)
		if !strings.HasPrefix(query, "kcat") {
			query = "kcat " + query
		}
		if err := checkDatastoreCommand("kafka", query); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}
		query = strings.Replace(query, "kcat", "kcat "+kafkaFlags, 1)
	case RelayJobRedis:
		query = strings.TrimSpace(query)
		if !strings.HasPrefix(query, "redis-cli") {
			query = "redis-cli " + query
		}
		if err := checkDatastoreCommand("redis", query); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}
		query = strings.Replace(query, "redis-cli", "redis-cli -h $REDIS_HOST --user $REDIS_USER --pass $REDIS_PASSWORD --no-auth-warning ", 1)
	case RelayJobArgoCD:
		// ArgoCD commands need server URL and authentication
		query = strings.TrimSpace(query)
		if !strings.HasPrefix(query, "argocd") {
			query = "argocd " + query
		}
		if err := checkDatastoreCommand("argocd", query); err != nil {
			return nil, datastoreRefused(toolContext, module, err)
		}

		// Build ArgoCD command with configuration options
		argoCDFlags := buildArgoCDFlags(toolContext.ToolConfig.Values)

		// Add server URL and authentication if provided via environment variables
		if strings.Contains(query, "argocd app") || strings.Contains(query, "argocd proj") || strings.Contains(query, "argocd cluster") || strings.Contains(query, "argocd repo") {
			query = strings.Replace(query, "argocd ", "argocd "+argoCDFlags+" ", 1)
		}
		login, err := argoCDLogin(toolContext.ToolConfig.Values)
		if err != nil {
			return nil, err
		}
		query = login + query
	}
	actionName := "pod_script_run_enricher"
	actionParams := map[string]any{
		"image":    config.Config.LlmServerShellImage,
		"command":  query,
		"pod_name": "nb-llm-" + uuid.NewString(),
	}
	if module == RelayJobClickhouse {
		envFromSecret := make(map[string]string)
		hostKey := "CLICKHOUSE_HOST"
		userKey := "CLICKHOUSE_USER"
		passKey := "CLICKHOUSE_PASSWORD"
		for _, cfg := range toolContext.ToolConfig.Values {
			if cfg.Name == "host_key_in_secret" && cfg.Value != "" {
				hostKey = cfg.Value
			}
			if cfg.Name == "user_key_in_secret" && cfg.Value != "" {
				userKey = cfg.Value
			}
			if cfg.Name == "password_key_in_secret" && cfg.Value != "" {
				passKey = cfg.Value
			}
		}
		// A literal host from tool config is embedded in the command and must not
		// be replaced by a same-named secret environment variable.
		chHostFromConfig := ""
		for _, cfg := range toolContext.ToolConfig.Values {
			if cfg.Name == "host" {
				chHostFromConfig = cfg.Value
				break
			}
		}
		if chHostFromConfig == "" || chHostFromConfig == "CLICKHOUSE_HOST" {
			envFromSecret[hostKey] = hostKey
		}
		envFromSecret[userKey] = userKey
		envFromSecret[passKey] = passKey
		actionParams["env_from_secret_keys"] = envFromSecret
	}

	if module == RelayJobMssql {
		envFromSecret := map[string]string{
			"MSSQL_HOST":     "MSSQL_HOST",
			"MSSQL_PORT":     "MSSQL_PORT",
			"MSSQL_USER":     "MSSQL_USER",
			"MSSQL_PASSWORD": "MSSQL_PASSWORD",
			"MSSQL_DATABASE": "MSSQL_DATABASE",
		}
		actionParams["env_from_secret_keys"] = envFromSecret
	}

	if module == RelayJobOracle {
		envFromSecret := map[string]string{
			"ORACLE_HOST":     "ORACLE_HOST",
			"ORACLE_PORT":     "ORACLE_PORT",
			"ORACLE_USER":     "ORACLE_USER",
			"ORACLE_PASSWORD": "ORACLE_PASSWORD",
			"ORACLE_SERVICE":  "ORACLE_SERVICE",
		}
		actionParams["env_from_secret_keys"] = envFromSecret
	}

	if module == RelayJobArgoCD {
		keys := argoCDKeys(toolContext.ToolConfig.Values)
		envFromSecret := map[string]string{keys.server: keys.server}
		if keys.passwordAuth {
			envFromSecret[keys.username] = keys.username
			envFromSecret[keys.password] = keys.password
		} else {
			envFromSecret[keys.authToken] = keys.authToken
		}
		actionParams["env_from_secret_keys"] = envFromSecret
	}

	if module == RelayJobKubectl {
		actionName = "kubectl_command_executor"
		actionParams["command"] = query
		if raw && configs[RelayOutputEncodingParam] == RelayOutputEncodingGzip {
			actionParams[RelayOutputEncodingParam] = RelayOutputEncodingGzip
		}
	}

	actionParam := relay.ActionExecuteBody{
		AccountID:    accountId,
		ActionName:   actionName,
		ActionParams: actionParams,
	}
	for _, v := range toolContext.ToolConfig.Values {
		if v.Name == "k8s_secret" {
			if strings.Contains(v.Value, "/") {
				namespaceAndSecret := strings.Split(v.Value, "/")
				actionParam.ActionParams["namespace"] = namespaceAndSecret[0]
				actionParam.ActionParams["secret"] = namespaceAndSecret[1]
			} else {
				actionParam.ActionParams["secret"] = v.Value
			}
			break
		}
	}
	actionParam.Timeout = time.Second * time.Duration(config.Config.LlmServerRelayPodExecutionTimeoutSeconds)
	response, err := relay.Execute(toolContext.GoContext(), relay.FromRequestContext(toolContext.Ctx), actionParam)
	limit := config.Config.LlmServerRelayMaxOutputBytes
	if errors.Is(err, relay.ErrResponseTooLarge) {
		return nil, &RelayOutputTooLargeError{Limit: limit}
	}
	if err != nil {
		return nil, err
	}
	// The relay forwards the agent's reply with HTTP 200 whatever its status, so
	// a refusal has to be read from the reply itself. Before this, the agent's
	// {"error": ...} was formatted below as the command's output and a write the
	// agent refused was reported as a success. The message is returned as the
	// result too, so callers that print output still show why.
	if refused := relayAgentRefusal(response); refused != nil {
		return refused.Message, refused
	}

	responseParsed, err := getRelayCommandResponseData(response)
	if err != nil {
		return nil, err
	}
	// A reply under the wire limit can still unpack to far more: gzip output is
	// a quarter of its size or less, and the workspace decompresses it and
	// feeds it to jq.
	n, sized := relayOutputBytes(responseParsed)
	if limit > 0 && !sized {
		return nil, errors.New("relay: gzip output without stdout_bytes, so its size is unknown and it was discarded")
	}
	// Output sizes over 1 MiB are logged to tune the cap from real commands.
	// The command can carry secrets or customer data: log its length only.
	if n > relayLargeOutputLogBytes {
		toolContext.Ctx.GetLogger().Info("relay: large command output", "module", module, "query_length", len(query),
			"output_bytes", n, "output_encoding", responseParsed[RelayOutputEncodingParam], "limit_bytes", limit, "discarded", limit > 0 && n > limit)
	}
	if limit > 0 && n > limit {
		return nil, &RelayOutputTooLargeError{Bytes: n, Limit: limit}
	}
	result, err := formatRelayCommandResponse(toolContext, module, query, raw, explainQuery, responseParsed)
	// Raw callers (the workspace shim and remediation) hand the output to
	// something that decides success from an exit status. The agent reports
	// the real one in exit_code, but the formatting below either merges
	// stdout/stderr (dropping it) or passes the envelope through for the shim
	// to print — either way a failed `kubectl describe pod gone` reached the
	// agent as a success. Surface it as a typed error; the output is kept.
	//
	// kubectl only: the agent's kubectl executor is read-verb-only, where a
	// non-zero exit always means the command failed. Other CLIs use non-zero
	// for informative successes (`argocd app diff` exits 1 when the app has
	// drifted), so they keep reporting success until each has its own rule.
	if err == nil && raw && module == RelayJobKubectl {
		if code, ok := relayExitCode(responseParsed); ok && code != 0 {
			return result, &RelayCommandExitError{ExitCode: code}
		}
	}
	return result, err
}

// A raw kubectl caller that can decode compressed output (the workspace shim)
// sets arguments.output_encoding="gzip". It is forwarded to the cluster agent,
// which then gzips stdout as it streams in and returns it base64-encoded in
// stdout_gzip_b64, with output_encoding and stdout_bytes beside it. The reply
// is passed back as-is and never decompressed here: an uncompressed copy of a
// command that printed hundreds of MB is what OOM-killed the agent, and would
// do the same to this server. An agent that predates the param returns plain
// stdout, so the caller reads output_encoding from the reply.
const (
	RelayOutputEncodingParam = "output_encoding"
	RelayOutputEncodingGzip  = "gzip"
)

// RelayCommandExitError reports a command that ran on the relay target and
// exited non-zero. It is not a transport failure: the command's output is
// returned alongside it.
type RelayCommandExitError struct {
	ExitCode int
}

func (e *RelayCommandExitError) Error() string {
	return fmt.Sprintf("command exited with status %d", e.ExitCode)
}

// RelayCommandRefusedError reports a request the cluster agent answered with a
// failure status instead of a command result: a verb its read-only allowlist
// refuses, an action it does not register, an overloaded agent, a task that
// timed out. Unlike RelayCommandExitError there is no exit code; StatusCode is
// the agent's reply status, not a process exit status.
type RelayCommandRefusedError struct {
	StatusCode int
	Message    string
}

func (e *RelayCommandRefusedError) Error() string {
	return fmt.Sprintf("cluster agent returned status %d: %s", e.StatusCode, e.Message)
}

// datastoreRefused logs a datastore command guard refusal and returns it as a
// blocked command, so the workspace proxy replies with the reason as the
// command's failure rather than as a server error.
func datastoreRefused(toolContext core.NbToolContext, module RelayJob, err error) error {
	if toolContext.Ctx != nil {
		toolContext.Ctx.GetLogger().Warn("relay: datastore command refused", "module", module, "reason", err.Error())
	}
	return &CommandBlockedError{Message: err.Error()}
}

// CommandBlockedError reports a command llm-server's own policy refused before
// sending it anywhere, such as kubectl reading a secret-bearing kind. Like
// RelayCommandRefusedError it fails the command rather than the request.
type CommandBlockedError struct {
	Message string
}

func (e *CommandBlockedError) Error() string { return e.Message }

// RelayOutputTooLargeError reports a command whose output was over
// llm_server_relay_max_output_bytes and was discarded instead of being passed
// on (#42521). Bytes is the output's uncompressed size, or 0 when the reply was
// cut off before it could be read. The message tells the model how to get the
// same answer with a command that prints less. No result is returned with it:
// the workspace would print one to stdout, into the command's pipe or file.
// It unwraps to relay.ErrResponseTooLarge, so layers that classify failures
// (circuit breaker, MCP health) treat both caps alike.
type RelayOutputTooLargeError struct {
	Bytes int64
	Limit int64
}

func (e *RelayOutputTooLargeError) Unwrap() error { return relay.ErrResponseTooLarge }

// relayLargeOutputLogBytes is the output size above which a command is logged.
const relayLargeOutputLogBytes = 1 << 20

func (e *RelayOutputTooLargeError) Error() string {
	size := "too large to read"
	if e.Bytes > 0 {
		size = fmt.Sprintf("%.1f MB", float64(e.Bytes)/(1<<20))
	}
	return fmt.Sprintf("command output was %s (limit %.1f MB), so it was discarded. Run a narrower command that prints less. "+
		"For metric discovery do not call Prometheus or VictoriaMetrics /api/v1/series through kubectl exec: list metric names with the metrics_list tool or `nbctl metrics list-metrics`, and a namespace's metric names with metrics_label_values (label __name__, match namespace=<ns>); "+
		"if you need /api/v1/series, pass a __name__ matcher and limit=. "+
		"For logs use the logs tools or `nbctl logs query` with a narrower selector and time window. "+
		"For kubectl, filter in the cluster (-n, -l, --field-selector, -o jsonpath) instead of piping a full dump into jq.",
		size, float64(e.Limit)/(1<<20))
}

// relayOutputBytes is the uncompressed size of a parsed relay command reply:
// stdout_bytes for gzip output, else the length of stdout or the legacy
// response string. It reports false for gzip output without stdout_bytes,
// whose size cannot be known without decompressing it.
func relayOutputBytes(responseParsed map[string]any) (int64, bool) {
	if responseParsed[RelayOutputEncodingParam] == RelayOutputEncodingGzip {
		n, ok := relayIntField(responseParsed, "stdout_bytes")
		return int64(n), ok
	}
	if s, ok := responseParsed["stdout"].(string); ok {
		return int64(len(s)), true
	}
	if s, ok := responseParsed["response"].(string); ok {
		return int64(len(s)), true
	}
	return 0, true
}

// relayAgentRefusal returns the failure a relay reply reports through a
// status_code of 400 or more, or nil. A reply without status_code is left
// alone. data is {"error": ...} when the agent's handler failed, and a plain
// string when the relay answers for an agent it lost ("agent connection lost").
// A data.error_msg reply never gets here: relay.Execute already returns it as
// an error.
func relayAgentRefusal(response map[string]any) *RelayCommandRefusedError {
	code, ok := relayIntField(response, "status_code")
	if !ok || code < 400 {
		return nil
	}
	message := ""
	switch data := response["data"].(type) {
	case string:
		message = data
	case map[string]any:
		if s, ok := data["error"].(string); ok {
			message = s
		}
	}
	if strings.TrimSpace(message) == "" {
		message = http.StatusText(code)
	}
	return &RelayCommandRefusedError{StatusCode: code, Message: message}
}

// relayExitCode reads exit_code from a parsed relay command response. Both
// shapes carry it at the top level: the Go agent's {stdout, stderr, exit_code}
// and the legacy {response, exit_code}. A missing or non-numeric value means
// the executor did not report one.
func relayExitCode(responseParsed map[string]any) (int, bool) {
	return relayIntField(responseParsed, "exit_code")
}

// relayIntField reads a numeric field from a decoded relay reply, whichever
// numeric type the decoder produced.
func relayIntField(m map[string]any, key string) (int, bool) {
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func formatRelayCommandResponse(toolContext core.NbToolContext, module RelayJob, query string, raw, explainQuery bool, responseParsed map[string]any) (any, error) {
	if responseAny, ok := responseParsed["response"]; ok {
		responseStr, ok := responseAny.(string)
		if !ok {
			b, _ := json.Marshal(responseAny)
			responseStr = string(b)
		}
		if raw {
			// If it's a JSON string (typical for relay executors), try to extract stdout/stderr
			trimmed := strings.TrimSpace(responseStr)
			if strings.HasPrefix(trimmed, "{") {
				var execResult map[string]any
				if err := json.Unmarshal([]byte(trimmed), &execResult); err == nil {
					stdout, hasStdout := execResult["stdout"].(string)
					stderr, hasStderr := execResult["stderr"].(string)
					if hasStdout || hasStderr {
						output := stdout
						if stderr != "" {
							if output != "" && !strings.HasSuffix(output, "\n") {
								output += "\n"
							}
							output += stderr
						}
						return output, nil
					}
				}
			}
			return responseStr, nil
		}
		switch module {
		case RelayJobPostgres:
			if explainQuery {
				return fmt.Sprintf(`[{"plan": %s}]`, responseStr), nil
			} else {
				return convertCsvToJsonString(toolContext, responseStr, rune(',')), nil
			}
		case RelayJobMysql:
			if explainQuery {
				return fmt.Sprintf(`[{"plan": %s}]`, responseStr), nil
			} else {
				return convertCsvToJsonString(toolContext, responseStr, rune('\t')), nil
			}
		case RelayJobMssql:
			return convertCsvToJsonString(toolContext, responseStr, rune('\t')), nil
		case RelayJobOracle:
			return convertCsvToJsonString(toolContext, responseStr, rune(',')), nil
		case RelayJobClickhouse:
			// some times response startswith -- "Decompressing the binary"
			// in those cases we need to remove that part
			// remove first line if it starts with "Decompressing the binary..."
			if strings.HasPrefix(responseStr, "Decompressing the binary") {
				lines := strings.Split(responseStr, "\n")
				if len(lines) > 1 {
					responseStr = strings.Join(lines[1:], "\n")
				}
			}
			return convertCsvToJsonString(toolContext, responseStr, rune(',')), nil
		default:
			outputformat := map[string]string{
				"stdout": responseStr,
			}
			outputformatBytes, err := common.MarshalJson(outputformat)
			if err != nil {
				return nil, err
			}
			return string(outputformatBytes), nil
		}
	}
	responseParsedbytes, err := common.MarshalJson(responseParsed)
	if err != nil {
		// The command and its result can carry secrets or customer data: log their size only.
		toolContext.Ctx.GetLogger().Error("unable to execute command", "query_length", len(query), "error", err)
		return nil, err
	}
	return string(responseParsedbytes), nil
}
