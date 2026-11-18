package query

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"nudgebee/services/integrationhealth"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/lib/pq"
)

// Integration health (#42309): whether an integration last worked, as opposed to
// its status (whether it is switched on).
//
// Health is derived read-only from state the database already holds. Nothing here
// probes a provider, and no new writer exists for it: active checking stays in the
// diagnosis action (integrations_diagnose_connection). See the entry in
// docs/architecture-decisions.md.
//
// The integrations list carries the inputs in its integration_health column (see
// integrationHealthInputsSQL); enrichIntegrationHealth swaps them for the verdict
// after the query, with one agent read for all rows.

const (
	IntegrationHealthHealthy   = "healthy"
	IntegrationHealthUnhealthy = "unhealthy"
	IntegrationHealthUnknown   = "unknown"
)

// IntegrationHealthAllScopes is the scope of a verdict that is not per account.
const IntegrationHealthAllScopes = "*"

// ProviderStatusConnectionKey is the agent.connection_status key that holds the
// provider check stamped by observability.RefreshProviderStatus. Defined here
// because observability imports this package, not the other way round;
// observability.ProviderStatusKey is this constant.
const ProviderStatusConnectionKey = "providerStatus"

// integrationHealthPermissionModule is the module whose account read grants the
// caller must hold to see an account's entry.
const integrationHealthPermissionModule = "integrations"

// Reasons. They are fixed sentences: a provider's own error text never goes out,
// since it can carry hostnames, URLs or credential fragments.
const (
	reasonNotChecked        = "Not checked automatically. Run a diagnosis to test it."
	reasonNoAutomaticCheck  = "Not checked automatically."
	reasonMCPNotChecked     = "Not checked yet."
	reasonMCPUnreachable    = "Can't reach the server."
	reasonMCPAuthFailed     = "Login rejected."
	reasonMCPError          = "Error from the server."
	reasonStale             = "Last check is out of date."
	reasonDisabled          = "The integration is disabled."
	reasonNoAgent           = "No agent is installed for this account."
	reasonAgentDown         = "The agent is not connected, so its checks are not current."
	reasonAgentNotProvider  = "The agent does not report this as its current provider."
	reasonAgentNoReport     = "The agent does not report a check for this provider."
	reasonAgentFlagDown     = "The agent reports it cannot reach this provider."
	reasonProbeFailed       = "The last automatic connection check failed."
	reasonNoVisibleAccounts = "Not linked to an account you can see."
	reasonUnavailable       = "Health could not be read right now."
	reasonLLMNotChecked     = "Checked when AI calls use it. None has failed recently."
	reasonLLMLastFailureOld = "The last failed AI call was more than a day ago."
	reasonLLMFailing        = "AI calls through this integration are failing."
	reasonForagerDown       = "The forager is not connected, so its checks are not current."
	reasonDatasourceBad     = "The forager reports it cannot reach this datasource."
	reasonForagerUnverified = "The forager reaches it, but its check does not confirm the login."
)

// IntegrationHealthScope is one scope's verdict.
type IntegrationHealthScope struct {
	Status        string `json:"status"`
	Reason        string `json:"reason,omitempty"`
	LastCheckedAt string `json:"last_checked_at,omitempty"`
	LastSeenAt    string `json:"last_seen_at,omitempty"`
	FailingSince  string `json:"failing_since,omitempty"`
}

// IntegrationHealthOverall is the worst verdict across the scopes the caller sees.
type IntegrationHealthOverall struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// IntegrationHealth is the integration_health column as callers receive it.
type IntegrationHealth struct {
	Overall IntegrationHealthOverall          `json:"overall"`
	Scopes  map[string]IntegrationHealthScope `json:"scopes"`
}

// integrationHealthSource names where an integration's health is read from.
type integrationHealthSource string

const (
	// healthFromMCPVerdict: integrations.health, written by llm-server (#40994).
	healthFromMCPVerdict integrationHealthSource = "mcp_verdict"
	// healthFromLLMVerdict: the "*" entry of integrations.health that llm-server
	// writes when AI calls through the tenant's own LLM integration fail because
	// of its credentials or config (#43662). It records failures only.
	healthFromLLMVerdict integrationHealthSource = "llm_verdict"
	// healthFromProviderStatus: the provider check the observability cron stamps
	// on each account's agent row, for a non-agent default provider.
	healthFromProviderStatus integrationHealthSource = "provider_status"
	// healthFromAgentFlag: the agent's own report about its own provider.
	healthFromAgentFlag integrationHealthSource = "agent_flag"
	// healthFromDatasourceVerdict: the entry the integrationhealth worker stores
	// in integrations.health for a datasource reached through a forager, from the
	// forager's own periodic check of it.
	healthFromDatasourceVerdict integrationHealthSource = "datasource_verdict"
	// healthNotTracked: nothing stored says whether it works.
	healthNotTracked integrationHealthSource = "none"
)

// agentHealthFlag is the connection_status flag an agent sets for its own
// provider. Applies, when set, says whether the flag is about this integration
// at all: a flag describes whichever provider the agent uses now for its signal,
// so it only counts for the integration of that provider.
type agentHealthFlag struct {
	Flag    string
	Keys    []string // connection_status keys Applies reads
	Applies func(status map[string]any) bool
}

// Other connection_status keys read here.
const (
	agentHealthCheckedAtKey     = "healthCheckedAt"
	agentRelayLastSeenAtKey     = "relayLastSeenAt"
	agentLogsProviderKey        = "logsConnectionProvider"
	agentPrometheusURLKey       = "prometheusUrl"
	agentClickhouseLogsTableKey = "clickhouseLogsTable"
	providerStatusCheckedAtKey  = "checkedAt"
)

func statusString(status map[string]any, key string) string {
	v, _ := status[key].(string)
	return v
}

// metricsIsChronosphere mirrors the agent's own split: a Prometheus URL that
// points at Chronosphere means the metrics flag is about Chronosphere.
func metricsIsChronosphere(status map[string]any) bool {
	return strings.Contains(strings.ToLower(statusString(status, agentPrometheusURLKey)), "chronosphere")
}

func logsProviderIs(provider string) func(map[string]any) bool {
	return func(status map[string]any) bool {
		return strings.EqualFold(statusString(status, agentLogsProviderKey), provider)
	}
}

// agentProviderHealthFlags is the explicit table for the agent's own rows (the
// integration the collector registers under the provider's name). Flag names
// match observability.builtInHealthFlags. A type not listed is not tracked.
var agentProviderHealthFlags = map[string]agentHealthFlag{
	"prometheus": {Flag: "prometheusConnection", Keys: []string{agentPrometheusURLKey},
		Applies: func(s map[string]any) bool {
			return statusString(s, agentPrometheusURLKey) != "" && !metricsIsChronosphere(s)
		}},
	"chronosphere": {Flag: "prometheusConnection", Keys: []string{agentPrometheusURLKey},
		Applies: metricsIsChronosphere},
	"loki": {Flag: "logsConnection", Keys: []string{agentLogsProviderKey}, Applies: logsProviderIs("loki")},
	"ES":   {Flag: "logsConnection", Keys: []string{agentLogsProviderKey}, Applies: logsProviderIs("ES")},
	// The ClickHouse check is only about a logs table the agent reports.
	"otel_clickhouse": {Flag: "clickhouseLogsConnection", Keys: []string{agentClickhouseLogsTableKey},
		Applies: func(s map[string]any) bool { return statusString(s, agentClickhouseLogsTableKey) != "" }},
}

// Freshness. A stored check older than integrationHealthStaleAfter intervals of
// the job that writes it no longer describes the integration.
const (
	// providerStatusCheckInterval is the "Provider Status Check" cron schedule
	// (runbook-server/internal/system/cron_triggers.yaml, every 10 minutes) that
	// runs observability.RefreshProviderStatus.
	providerStatusCheckInterval = 10 * time.Minute
	// agentHealthReportInterval is the k8s agent's telemetry post, which the
	// collector stamps with healthCheckedAt (every 60 seconds).
	agentHealthReportInterval   = time.Minute
	integrationHealthStaleAfter = 3
)

// isStale reports whether an RFC 3339 check time is older than staleAfter
// intervals. An unreadable time counts as stale.
func isStale(checkedAt string, interval time.Duration, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, checkedAt)
	if err != nil {
		return true
	}
	return now.Sub(t) > integrationHealthStaleAfter*interval
}

// integrationHealthSourceFor is the one place that decides which stored signal
// answers for an integration.
func integrationHealthSourceFor(in integrationHealthInputs) integrationHealthSource {
	switch {
	case in.Type == "mcp":
		return healthFromMCPVerdict
	case in.Type == "llm":
		return healthFromLLMVerdict
	case in.Source == "agent" && in.Name == in.Type && in.ConnectionMode != "vm_agent":
		if _, ok := agentProviderHealthFlags[in.Type]; ok {
			return healthFromAgentFlag
		}
		return healthNotTracked
	case in.Source == "agent" || in.ConnectionMode == "vm_agent":
		// A datasource the agent registered under its own name, or one reached
		// through a forager: the forager's own check of it, never its liveness.
		return healthFromDatasourceVerdict
	default:
		return healthFromProviderStatus
	}
}

// integrationHealthInputs is what the integration_health column carries out of
// SQL, before enrichment.
type integrationHealthInputs struct {
	Id             string `json:"id"`
	Type           string `json:"type"`
	Name           string `json:"name"`
	Source         string `json:"source"`
	Status         string `json:"status"`
	ConnectionMode string `json:"connection_mode"`
	// Health is the integrations.health column for every row; the verdict a
	// type is read from is picked in Go (parseIntegrationHealthInputs), not
	// with a CASE per type in SQL.
	Health     json.RawMessage `json:"health"`
	AccountIds []string        `json:"account_ids"`

	MCP        map[string]mcpStoredVerdict        `json:"-"` // type mcp: every scope
	LLM        *llmStoredVerdict                  `json:"-"` // type llm: the "*" scope
	Datasource map[string]datasourceStoredVerdict `json:"-"` // forager datasources: per account
}

// datasourceStoredVerdict is one account's entry as the integrationhealth worker
// writes it (integrationhealth.Entry).
type datasourceStoredVerdict struct {
	Status        string `json:"status"`
	Source        string `json:"source"`
	LastCheckedAt string `json:"last_checked_at"`
	FailingSince  string `json:"failing_since"`
}

// foragerVerifiedTypes are the datasource types whose forager health check
// proves the datasource answered with the configured credentials, so a healthy
// report is shown as healthy. Checked against the forager's pkg/proxy (2026-11):
// http/proxy.go prometheusHealthCheck needs a 2xx from /-/ready or
// /api/v1/status/buildinfo sent with the configured auth; db/proxy.go safeProbe
// runs SELECT 1 on an authenticated pool; the redis and mongodb proxies Ping
// after authenticating. Every other type's check can pass without the login
// working (the generic HTTP check accepts any status below 500, so a 401 passes;
// a dynamic SSH proxy only checks its config is loaded), so its healthy report
// stays unknown. A type missing here is never shown healthy: add one only once
// its forager check fails on a rejected login.
var foragerVerifiedTypes = map[string]bool{
	"prometheus":    true,
	"postgresql":    true,
	"mysql":         true,
	"mssql":         true,
	"oracle":        true,
	"clickhouse":    true,
	"redis":         true,
	"mongodb_proxy": true,
}

// mcpStoredVerdict is one scope of integrations.health as llm-server writes it.
type mcpStoredVerdict struct {
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	LastCheckedAt string `json:"last_checked_at"`
	FailingSince  string `json:"failing_since"`
}

// llmStoredVerdict is the "*" entry llm-server writes for an LLM integration,
// in the shape of the integrationhealth worker's entries.
type llmStoredVerdict struct {
	Status            string `json:"status"`
	Reason            string `json:"reason"`
	Source            string `json:"source"`
	LastCheckedAt     string `json:"last_checked_at"`
	FailingSince      string `json:"failing_since"`
	StaleAfterSeconds int    `json:"stale_after_seconds"`
}

// What llm-server writes for an LLM integration. The reason is shown only when
// it carries llm-server's fixed wording, so no provider text can reach the page.
const (
	llmVerdictSource       = "llm_call"
	llmVerdictReasonPrefix = "AI calls are failing: "
	llmVerdictReasonMax    = 200
	llmVerdictStaleAfter   = 24 * time.Hour // when the entry carries none
)

// agentHealthState is one account's agent row, as far as health needs it.
type agentHealthState struct {
	Connected        bool
	LastSeenAt       string
	ConnectionStatus map[string]any
}

// integrationHealthInputsSQL is the integration_health column's expression in
// admin_get_integrations_v2: the inputs only. The verdict is computed in Go.
const integrationHealthInputsSQL = `json_build_object(
					'id', i.id::text,
					'type', i.type,
					'name', i.name,
					'source', i.source::text,
					'status', i.status::text,
					'health', i.health,
					'connection_mode', (
						SELECT icv_mode.value FROM integration_config_values icv_mode
						WHERE icv_mode.integration_id = i.id AND icv_mode.name = 'connection_mode'
						LIMIT 1
					),
					'account_ids', COALESCE((
						SELECT json_agg(ica_health.cloud_account_id::text)
						FROM integrations_cloud_accounts ica_health
						WHERE ica_health.integration_id = i.id
					), '[]'::json)
				)`

const integrationHealthColumn = "integration_health"

// enrichIntegrationHealth replaces each row's integration_health inputs with the
// verdict. It reads every visible account's agent row in one query. A failed read
// degrades every row to unknown instead of failing the list.
func enrichIntegrationHealth(ctx *security.RequestContext, rows []QueryRow) {
	type pending struct {
		row    QueryRow
		inputs integrationHealthInputs
	}
	var work []pending
	accountSet := map[string]struct{}{}
	visible := integrationHealthVisibility(ctx)

	for _, row := range rows {
		raw, ok := row[integrationHealthColumn]
		if !ok {
			continue
		}
		inputs, err := parseIntegrationHealthInputs(raw)
		if err != nil {
			ctx.GetLogger().Warn("query: unreadable integration health inputs", "error", err)
			row[integrationHealthColumn] = unavailableIntegrationHealth()
			continue
		}
		work = append(work, pending{row: row, inputs: inputs})
		src := integrationHealthSourceFor(inputs)
		if src != healthFromAgentFlag && src != healthFromProviderStatus {
			continue
		}
		for _, id := range inputs.AccountIds {
			if visible(id) {
				accountSet[id] = struct{}{}
			}
		}
	}
	if len(work) == 0 {
		return
	}

	agents := map[string]agentHealthState{}
	if len(accountSet) > 0 {
		ids := make([]string, 0, len(accountSet))
		for id := range accountSet {
			ids = append(ids, id)
		}
		loaded, err := loadIntegrationHealthAgents(ctx, ids)
		if err != nil {
			ctx.GetLogger().Error("query: failed to read agent state for integration health", "error", err)
			for _, p := range work {
				p.row[integrationHealthColumn] = unavailableIntegrationHealth()
			}
			return
		}
		agents = loaded
	}

	now := time.Now()
	for _, p := range work {
		p.row[integrationHealthColumn] = computeIntegrationHealth(p.inputs, agents, visible, now)
	}
}

// integrationHealthVisibility reports whether the caller may see an account's
// entry. It mirrors the list's own gate in ExecuteQuery: whoever reads the list
// tenant-wide (a tenant or super admin, or a tenant-wide integrations grant) sees
// every account, whose ids already come from tenant-filtered rows; anyone else
// sees only the accounts they can read.
func integrationHealthVisibility(ctx *security.RequestContext) func(string) bool {
	sc := ctx.GetSecurityContext()
	tenantWide := sc != nil && (sc.IsSuperAdmin() || sc.IsTenantReadAdmin() || sc.IsTenantAdmin() ||
		sc.HasPermission(integrationHealthPermissionModule, "Read") ||
		sc.HasPermission(integrationHealthPermissionModule, "Write"))
	return func(accountId string) bool {
		if accountId == IntegrationHealthAllScopes || tenantWide {
			return true
		}
		return sc != nil && sc.CanReadAccountData(accountId, integrationHealthPermissionModule)
	}
}

func parseIntegrationHealthInputs(raw any) (integrationHealthInputs, error) {
	var b []byte
	switch v := raw.(type) {
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return integrationHealthInputs{}, fmt.Errorf("query: integration health inputs have type %T", raw)
	}
	var in integrationHealthInputs
	if err := json.Unmarshal(b, &in); err != nil {
		return integrationHealthInputs{}, fmt.Errorf("query: decode integration health inputs: %w", err)
	}
	if len(in.Health) == 0 || string(in.Health) == "null" {
		return in, nil
	}
	switch in.Type {
	case "mcp":
		if err := json.Unmarshal(in.Health, &in.MCP); err != nil {
			return integrationHealthInputs{}, fmt.Errorf("query: decode mcp health: %w", err)
		}
	case "llm":
		// Only the "*" entry is llm-server's; the other keys belong to other
		// writers and are not read for an LLM integration.
		var scopes map[string]json.RawMessage
		if err := json.Unmarshal(in.Health, &scopes); err != nil {
			return integrationHealthInputs{}, fmt.Errorf("query: decode llm health: %w", err)
		}
		if raw, ok := scopes[IntegrationHealthAllScopes]; ok {
			var v llmStoredVerdict
			if json.Unmarshal(raw, &v) == nil {
				in.LLM = &v
			}
		}
	default:
		if integrationHealthSourceFor(in) != healthFromDatasourceVerdict {
			break
		}
		// One entry per account. Anything that does not decode is left out, so
		// the account (or, for a column that is not an object, every account)
		// reads as not checked, as it did before these entries were read.
		var scopes map[string]json.RawMessage
		if json.Unmarshal(in.Health, &scopes) != nil {
			break
		}
		in.Datasource = make(map[string]datasourceStoredVerdict, len(scopes))
		for key, raw := range scopes {
			var v datasourceStoredVerdict
			if json.Unmarshal(raw, &v) == nil {
				in.Datasource[key] = v
			}
		}
	}
	return in, nil
}

func unavailableIntegrationHealth() IntegrationHealth {
	return IntegrationHealth{
		Overall: IntegrationHealthOverall{Status: IntegrationHealthUnknown, Reason: reasonUnavailable},
		Scopes:  map[string]IntegrationHealthScope{},
	}
}

// agentHealthKeys is every connection_status key health reads, so the agent query
// returns those and not the whole (large) column.
func agentHealthKeys() []string {
	keys := []string{ProviderStatusConnectionKey, agentHealthCheckedAtKey, agentRelayLastSeenAtKey}
	for _, f := range agentProviderHealthFlags {
		keys = append(keys, f.Flag)
		keys = append(keys, f.Keys...)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// loadIntegrationHealthAgents reads the agent row of each account, straight from
// the table (the agent details cache can be 15 minutes behind).
func loadIntegrationHealthAgents(ctx *security.RequestContext, accountIds []string) (map[string]agentHealthState, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("query: integration health: %w", err)
	}
	// A typed NULL rather than '' so the uuid columns are compared uncast and
	// agent_tenant_account_type_non_proxy stays usable.
	var tenantId *string
	if sc := ctx.GetSecurityContext(); sc != nil {
		if tid := sc.GetTenantId(); tid != "" {
			tenantId = &tid
		}
	}
	const q = `
		SELECT a.cloud_account_id::text AS account_id,
		       a.status::text AS status,
		       a.last_connected_at,
		       COALESCE((
		         SELECT jsonb_object_agg(k, a.connection_status -> k)
		         FROM unnest($2::text[]) AS k
		         WHERE a.connection_status ? k
		       ), '{}'::jsonb)::text AS connection_status
		FROM agent a
		JOIN cloud_accounts ca ON ca.id = a.cloud_account_id
		WHERE a.cloud_account_id = ANY($1::uuid[])
		  AND a.type != 'proxy'
		  AND ($3::uuid IS NULL OR ca.tenant = $3::uuid)`
	var rows []struct {
		AccountId        string     `db:"account_id"`
		Status           *string    `db:"status"`
		LastConnectedAt  *time.Time `db:"last_connected_at"`
		ConnectionStatus string     `db:"connection_status"`
	}
	if err := dbms.Db.SelectContext(ctx.GetContext(), &rows, q, pq.Array(accountIds), pq.Array(agentHealthKeys()), tenantId); err != nil {
		return nil, fmt.Errorf("query: integration health: read agents: %w", err)
	}
	out := make(map[string]agentHealthState, len(rows))
	for _, r := range rows {
		if _, seen := out[r.AccountId]; seen {
			continue
		}
		cs := map[string]any{}
		if r.ConnectionStatus != "" {
			if err := json.Unmarshal([]byte(r.ConnectionStatus), &cs); err != nil {
				return nil, fmt.Errorf("query: integration health: decode connection_status: %w", err)
			}
		}
		state := agentHealthState{
			Connected:        r.Status != nil && *r.Status == "CONNECTED",
			ConnectionStatus: cs,
		}
		if seen, ok := cs[agentRelayLastSeenAtKey].(string); ok && seen != "" {
			state.LastSeenAt = seen
		} else if r.LastConnectedAt != nil {
			state.LastSeenAt = r.LastConnectedAt.UTC().Format(time.RFC3339)
		}
		out[r.AccountId] = state
	}
	return out, nil
}

// computeIntegrationHealth is the verdict for one integration. Pure, so the
// source table is tested without a database.
func computeIntegrationHealth(in integrationHealthInputs, agents map[string]agentHealthState, visible func(string) bool, now time.Time) IntegrationHealth {
	src := integrationHealthSourceFor(in)
	scopes := map[string]IntegrationHealthScope{}

	// The scopes an integration answers for: one per linked account, except a
	// direct MCP server, which the relay calls itself and has one verdict.
	keys := in.AccountIds
	if (src == healthFromMCPVerdict && in.ConnectionMode != "vm_agent") || src == healthFromLLMVerdict {
		// An LLM integration's credentials are the same for every account it serves.
		keys = []string{IntegrationHealthAllScopes}
	} else if len(keys) == 0 {
		keys = []string{IntegrationHealthAllScopes}
	}

	for _, key := range keys {
		if !visible(key) {
			continue
		}
		if in.Status == "disabled" {
			scopes[key] = IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonDisabled}
			continue
		}
		switch src {
		case healthFromMCPVerdict:
			scopes[key] = mcpScopeHealth(in.MCP, key)
		case healthFromLLMVerdict:
			scopes[key] = llmScopeHealth(in.LLM, now)
		case healthFromAgentFlag:
			scopes[key] = agentFlagScopeHealth(in.Type, agentForScope(agents, key), now)
		case healthFromProviderStatus:
			scopes[key] = providerStatusScopeHealth(in, key, agentForScope(agents, key), now)
		case healthFromDatasourceVerdict:
			scopes[key] = datasourceScopeHealth(in, key)
		default:
			scopes[key] = IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: notCheckedReason(in, key)}
		}
	}

	return IntegrationHealth{Overall: overallIntegrationHealth(scopes), Scopes: scopes}
}

// notCheckedReason offers a diagnosis only where one can run: the diagnosis
// tests through a linked account and has no test for inbound webhooks.
func notCheckedReason(in integrationHealthInputs, key string) string {
	if key == IntegrationHealthAllScopes || strings.HasSuffix(in.Type, "_webhook") {
		return reasonNoAutomaticCheck
	}
	return reasonNotChecked
}

// datasourceScopeHealth reads the forager's verdict the integrationhealth worker
// stored for one account. The worker writes unknown when the forager is not
// connected: a forager drops and reconnects within seconds routinely, so that is
// never shown as unhealthy. Only a type in foragerVerifiedTypes can read healthy.
func datasourceScopeHealth(in integrationHealthInputs, key string) IntegrationHealthScope {
	v, ok := in.Datasource[key]
	if !ok || v.Source != integrationhealth.SourceDatasource {
		return IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: notCheckedReason(in, key)}
	}
	scope := IntegrationHealthScope{LastCheckedAt: v.LastCheckedAt}
	switch v.Status {
	case integrationhealth.StatusConnected:
		if !foragerVerifiedTypes[in.Type] {
			scope.Status, scope.Reason = IntegrationHealthUnknown, reasonForagerUnverified
			return scope
		}
		scope.Status = IntegrationHealthHealthy
	case integrationhealth.StatusError:
		scope.Status, scope.Reason, scope.FailingSince = IntegrationHealthUnhealthy, reasonDatasourceBad, v.FailingSince
	case integrationhealth.StatusUnknown:
		scope.Status, scope.Reason = IntegrationHealthUnknown, reasonForagerDown
	default:
		return IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: notCheckedReason(in, key)}
	}
	return scope
}

func agentForScope(agents map[string]agentHealthState, key string) *agentHealthState {
	if a, ok := agents[key]; ok {
		return &a
	}
	return nil
}

func mcpScopeHealth(stored map[string]mcpStoredVerdict, key string) IntegrationHealthScope {
	v, ok := stored[key]
	if !ok || v.Status == "" {
		return IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonMCPNotChecked}
	}
	scope := IntegrationHealthScope{LastCheckedAt: v.LastCheckedAt, FailingSince: v.FailingSince}
	// Fixed sentences only: the stored reason can name the server's host.
	switch v.Status {
	case "connected":
		scope.Status = IntegrationHealthHealthy
	case "unreachable":
		scope.Status, scope.Reason = IntegrationHealthUnhealthy, reasonMCPUnreachable
	case "auth_failed":
		scope.Status, scope.Reason = IntegrationHealthUnhealthy, reasonMCPAuthFailed
	case "error":
		scope.Status, scope.Reason = IntegrationHealthUnhealthy, reasonMCPError
	default:
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonMCPNotChecked
	}
	return scope
}

// llmScopeHealth reads llm-server's failure verdict for an LLM integration.
// Nothing marks an LLM integration healthy: with no recent failure it is
// unknown, and a failure older than the entry's stale_after_seconds no longer
// counts (the integration may since have recovered, or no longer be used).
func llmScopeHealth(v *llmStoredVerdict, now time.Time) IntegrationHealthScope {
	if v == nil || v.Source != llmVerdictSource || v.Status != "error" {
		return IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonLLMNotChecked}
	}
	scope := IntegrationHealthScope{LastCheckedAt: v.LastCheckedAt, FailingSince: v.FailingSince}
	staleAfter := time.Duration(v.StaleAfterSeconds) * time.Second
	if staleAfter <= 0 {
		staleAfter = llmVerdictStaleAfter
	}
	checked, err := time.Parse(time.RFC3339, v.LastCheckedAt)
	if err != nil || now.Sub(checked) > staleAfter {
		scope.Status, scope.Reason = IntegrationHealthUnknown, reasonLLMLastFailureOld
		return scope
	}
	scope.Status = IntegrationHealthUnhealthy
	scope.Reason = reasonLLMFailing
	if strings.HasPrefix(v.Reason, llmVerdictReasonPrefix) && len(v.Reason) <= llmVerdictReasonMax {
		scope.Reason = v.Reason
	}
	return scope
}

// agentFlagScopeHealth reads the agent's report about its own provider. It is
// unhealthy only when a connected agent says the provider is down: a
// disconnected agent's flags are stale, and its liveness alone proves nothing.
func agentFlagScopeHealth(integrationType string, agent *agentHealthState, now time.Time) IntegrationHealthScope {
	if agent == nil {
		return IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: reasonNoAgent}
	}
	scope := IntegrationHealthScope{LastSeenAt: agent.LastSeenAt}
	if !agent.Connected {
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonAgentDown
		return scope
	}
	flag := agentProviderHealthFlags[integrationType]
	scope.LastCheckedAt = statusString(agent.ConnectionStatus, agentHealthCheckedAtKey)
	if flag.Applies != nil && !flag.Applies(agent.ConnectionStatus) {
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonAgentNotProvider
		return scope
	}
	up, ok := agent.ConnectionStatus[flag.Flag].(bool)
	if ok && isStale(scope.LastCheckedAt, agentHealthReportInterval, now) {
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonStale
		return scope
	}
	switch {
	case !ok:
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonAgentNoReport
	case up:
		scope.Status = IntegrationHealthHealthy
	default:
		scope.Status = IntegrationHealthUnhealthy
		scope.Reason = reasonAgentFlagDown
	}
	return scope
}

// providerStatusScopeHealth reads the observability cron's probe of a non-agent
// default provider. The stamp is per signal; an integration serving several
// signals is unhealthy when any of its probes failed.
func providerStatusScopeHealth(in integrationHealthInputs, key string, agent *agentHealthState, now time.Time) IntegrationHealthScope {
	integrationId := in.Id
	notChecked := IntegrationHealthScope{Status: IntegrationHealthUnknown, Reason: notCheckedReason(in, key)}
	if agent == nil {
		return notChecked
	}
	stamp, ok := agent.ConnectionStatus[ProviderStatusConnectionKey].(map[string]any)
	if !ok {
		return notChecked
	}
	found, connected := false, true
	failingSince := ""
	for signal, value := range stamp {
		if signal == providerStatusCheckedAtKey {
			continue
		}
		entry, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := entry["integration_id"].(string); id != integrationId {
			continue
		}
		found = true
		if up, _ := entry["connected"].(bool); !up {
			connected = false
			if since, _ := entry["failing_since"].(string); since != "" && (failingSince == "" || since < failingSince) {
				failingSince = since
			}
		}
	}
	if !found {
		return notChecked
	}
	scope := IntegrationHealthScope{Status: IntegrationHealthHealthy, LastCheckedAt: statusString(stamp, providerStatusCheckedAtKey)}
	if isStale(scope.LastCheckedAt, providerStatusCheckInterval, now) {
		scope.Status = IntegrationHealthUnknown
		scope.Reason = reasonStale
		return scope
	}
	if !connected {
		scope.Status = IntegrationHealthUnhealthy
		scope.Reason = reasonProbeFailed
		scope.FailingSince = failingSince
	}
	return scope
}

func integrationHealthRank(status string) int {
	switch status {
	case IntegrationHealthUnhealthy:
		return 2
	case IntegrationHealthUnknown:
		return 1
	default:
		return 0
	}
}

// overallIntegrationHealth is the worst scope: unhealthy, then unknown, then
// healthy. When the scopes disagree the reason says how many share the worst.
func overallIntegrationHealth(scopes map[string]IntegrationHealthScope) IntegrationHealthOverall {
	if len(scopes) == 0 {
		return IntegrationHealthOverall{Status: IntegrationHealthUnknown, Reason: reasonNoVisibleAccounts}
	}
	keys := make([]string, 0, len(scopes))
	for k := range scopes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	worst := scopes[keys[0]]
	for _, k := range keys[1:] {
		if integrationHealthRank(scopes[k].Status) > integrationHealthRank(worst.Status) {
			worst = scopes[k]
		}
	}
	same := 0
	for _, s := range scopes {
		if s.Status == worst.Status {
			same++
		}
	}
	reason := worst.Reason
	if same < len(scopes) && reason != "" {
		reason = fmt.Sprintf("%d of %d accounts: %s", same, len(scopes), reason)
	}
	return IntegrationHealthOverall{Status: worst.Status, Reason: reason}
}

// rejectIntegrationHealthFilters keeps integration_health out of where and
// order_by: in SQL it holds only the inputs, so a filter or sort on it would act
// on those, not on the verdict the caller sees.
func rejectIntegrationHealthFilters(_ *security.RequestContext, request QueryRequest) (QueryRequest, error) {
	for _, o := range request.OrderBy {
		if o.Column == integrationHealthColumn {
			return request, fmt.Errorf("query: %s cannot be sorted on", integrationHealthColumn)
		}
	}
	if whereMentions(request.Where, integrationHealthColumn) {
		return request, fmt.Errorf("query: %s cannot be filtered on", integrationHealthColumn)
	}
	return request, nil
}

// integrationScopeRowFilter is admin_get_integrations_v2's ScopedRowFilter: for
// a caller with neither a tenant-wide nor account-scoped bare "integrations"
// grant, it restricts the list to rows the caller's integrations.<type>
// grants can actually see — every entry of a type they manage or use
// tenant-wide (GrantedIntegrationTypes), plus any specific entry named by a
// narrower, entry-level grant (ScopedIntegrationIds) even of a type they hold
// no type-wide grant for. Reports false (deny) when neither applies, same as
// if this filter were not set.
func integrationScopeRowFilter(ctx *security.RequestContext) (QueryWhereClause, bool) {
	sc := ctx.GetSecurityContext()
	types := sc.GrantedIntegrationTypes()
	ids := sc.ScopedIntegrationIds()
	if len(types) == 0 && len(ids) == 0 {
		return QueryWhereClause{}, false
	}
	var or []QueryWhereClause
	if len(types) > 0 {
		or = append(or, QueryWhereClause{Binary: BinaryWhereClause{"type": {In: types}}})
	}
	if len(ids) > 0 {
		or = append(or, QueryWhereClause{Binary: BinaryWhereClause{"id": {In: ids}}})
	}
	if len(or) == 1 {
		return or[0], true
	}
	return QueryWhereClause{Or: or}, true
}

func whereMentions(w QueryWhereClause, column string) bool {
	if _, ok := w.Binary[column]; ok {
		return true
	}
	for _, c := range w.And {
		if whereMentions(c, column) {
			return true
		}
	}
	for _, c := range w.Or {
		if whereMentions(c, column) {
			return true
		}
	}
	return w.Not != nil && whereMentions(*w.Not, column)
}
