// Package integrationhealth records, in integrations.health, what an account's
// agents already report about its integrations (#42309).
//
// integrations.health (V1025) holds per-scope verdicts. MCP servers' are written
// by llm-server. This package owns the agent-derived ones, one per linked
// account, each tagged with its source:
//
//   - SourceAgent: the agent's own metrics / logs provider, from its flag
//     (prometheusConnection, ...).
//   - SourceDatasource: a datasource reached through a forager, from the
//     forager's per-datasource report.
//   - SourceProviderCheck: a default provider that is not the agent's own, from
//     the observability cron's probe (connection_status.providerStatus).
//
// A trigger on agent (V1085) queues an account whenever the part of its agent
// rows these rules read changes; RefreshQueued recomputes the queued accounts.
// Nothing here calls a customer system.
package integrationhealth

import (
	"strings"
	"time"
)

// Stored statuses.
const (
	StatusConnected = "connected"
	StatusError     = "error"
	StatusUnknown   = "unknown"
)

// Sources this package owns. An entry with any other source (an MCP verdict, a
// Test Connection result) is never replaced by an absent verdict here.
const (
	SourceAgent         = "agent"
	SourceDatasource    = "datasource"
	SourceProviderCheck = "provider_check"
)

// OwnsSource reports whether an entry of this source is written by this package.
func OwnsSource(source string) bool {
	return source == SourceAgent || source == SourceDatasource || source == SourceProviderCheck
}

// Reasons are fixed sentences: a provider's own error text can carry hostnames,
// URLs or credential fragments, so it is never stored.
const (
	reasonAgentDown     = "The agent is not connected, so its checks are not current."
	reasonAgentFlagDown = "The agent reports it cannot reach this provider."
	reasonForagerDown   = "The forager is not connected, so its checks are not current."
	reasonDatasourceBad = "The forager reports it cannot reach this datasource."
	reasonProbeFailed   = "The last automatic connection check failed."
)

// providerCheckStaleAfter is three runs of the 10-minute Provider Status Check
// (runbook-server/internal/system/cron_triggers.yaml): a stamp older than that
// no longer describes the integration, and readers show it as out of date.
const providerCheckStaleAfter = 30 * time.Minute

// Entry is one account's verdict in integrations.health.
type Entry struct {
	Status            string `json:"status"`
	Reason            string `json:"reason,omitempty"`
	LastCheckedAt     string `json:"last_checked_at,omitempty"`
	FailingSince      string `json:"failing_since,omitempty"`
	Source            string `json:"source"`
	StaleAfterSeconds int    `json:"stale_after_seconds,omitempty"`
}

// Integration is what the rules read about an integration.
type Integration struct {
	Id             string
	Type           string
	Name           string
	Source         string // integrations.source: "agent" when an agent registered it
	ConnectionMode string // connection_mode config value
	DatasourceKey  string // datasource_key config value
}

// Agent is one agent row of the account.
type Agent struct {
	Type             string
	Status           string
	LastConnectedAt  *time.Time
	ConnectionStatus map[string]any
}

// connection_status keys read here. providerStatusKey is
// observability.ProviderStatusKey; it is not imported to keep this package free
// of observability's dependencies.
const (
	providerStatusKey           = "providerStatus"
	providerStatusCheckedAtKey  = "checkedAt"
	agentHealthCheckedAtKey     = "healthCheckedAt"
	agentLogsProviderKey        = "logsConnectionProvider"
	agentPrometheusURLKey       = "prometheusUrl"
	agentClickhouseLogsTableKey = "clickhouseLogsTable"
	agentDatasourcesKey         = "datasources"
	agentConnected              = "CONNECTED"
	proxyAgentType              = "proxy"
)

// agentProviderFlag is the flag an agent sets for its own provider of a type, and
// whether the flag is about this integration at all: it describes whichever
// provider the agent uses now for that signal.
type agentProviderFlag struct {
	Flag    string
	Applies func(status map[string]any) bool
}

func statusString(status map[string]any, key string) string {
	v, _ := status[key].(string)
	return v
}

// metricsIsChronosphere mirrors the agent's own split: a Prometheus URL pointing
// at Chronosphere means the metrics flag is about Chronosphere.
func metricsIsChronosphere(status map[string]any) bool {
	return strings.Contains(strings.ToLower(statusString(status, agentPrometheusURLKey)), "chronosphere")
}

func logsProviderIs(provider string) func(map[string]any) bool {
	return func(status map[string]any) bool {
		return strings.EqualFold(statusString(status, agentLogsProviderKey), provider)
	}
}

// agentProviderFlags is the explicit table for the agent's own rows (the
// integration the collector registers under the provider's name). Flag names
// match observability.builtInHealthFlags. V1085's fn_agent_health_signature must
// list every key read here.
var agentProviderFlags = map[string]agentProviderFlag{
	"prometheus": {Flag: "prometheusConnection", Applies: func(s map[string]any) bool {
		return statusString(s, agentPrometheusURLKey) != "" && !metricsIsChronosphere(s)
	}},
	"chronosphere": {Flag: "prometheusConnection", Applies: metricsIsChronosphere},
	"loki":         {Flag: "logsConnection", Applies: logsProviderIs("loki")},
	"ES":           {Flag: "logsConnection", Applies: logsProviderIs("ES")},
	// The ClickHouse check is only about a logs table the agent reports.
	"otel_clickhouse": {Flag: "clickhouseLogsConnection", Applies: func(s map[string]any) bool {
		return statusString(s, agentClickhouseLogsTableKey) != ""
	}},
}

// Derive is the agent-derived verdict for one integration on one account, or
// nil when no agent of the account answers for it. agents are the account's
// agent rows; previous is the entry stored now, so a failure keeps the time it
// started.
func Derive(in Integration, agents []Agent, previous *Entry, now time.Time) *Entry {
	switch {
	case in.Source == "agent" && in.Name == in.Type && in.ConnectionMode != "vm_agent":
		if flag, ok := agentProviderFlags[in.Type]; ok {
			return agentFlagEntry(flag, ownAgent(agents), previous, now)
		}
		return nil
	case in.Source == "agent" || in.ConnectionMode == "vm_agent":
		// A datasource the forager registered, or one reached through it.
		return datasourceEntry(in, agents, previous, now)
	default:
		return providerCheckEntry(in, ownAgent(agents), previous, now)
	}
}

// ownAgent is the account's non-proxy agent, the most recently connected if
// there are several.
func ownAgent(agents []Agent) *Agent {
	var best *Agent
	for i := range agents {
		a := &agents[i]
		if a.Type == proxyAgentType {
			continue
		}
		if best == nil || newer(a.LastConnectedAt, best.LastConnectedAt) {
			best = a
		}
	}
	return best
}

func newer(a, b *time.Time) bool {
	switch {
	case a == nil:
		return false
	case b == nil:
		return true
	default:
		return a.After(*b)
	}
}

func failing(source, reason, checkedAt, since string, previous *Entry, now time.Time) *Entry {
	if since == "" {
		if previous != nil && previous.Status == StatusError && previous.FailingSince != "" {
			since = previous.FailingSince
		} else {
			since = now.UTC().Format(time.RFC3339)
		}
	}
	return &Entry{Status: StatusError, Reason: reason, LastCheckedAt: checkedAt, FailingSince: since, Source: source}
}

// agentFlagEntry reads the agent's report about its own provider. A
// disconnected agent's flags are stale, and its liveness alone proves nothing,
// so that is unknown, never error.
func agentFlagEntry(flag agentProviderFlag, agent *Agent, previous *Entry, now time.Time) *Entry {
	if agent == nil || !flag.Applies(agent.ConnectionStatus) {
		return nil
	}
	checkedAt := statusString(agent.ConnectionStatus, agentHealthCheckedAtKey)
	if agent.Status != agentConnected {
		return &Entry{Status: StatusUnknown, Reason: reasonAgentDown, LastCheckedAt: checkedAt, Source: SourceAgent}
	}
	up, ok := agent.ConnectionStatus[flag.Flag].(bool)
	switch {
	case !ok:
		return nil
	case up:
		return &Entry{Status: StatusConnected, LastCheckedAt: checkedAt, Source: SourceAgent}
	default:
		return failing(SourceAgent, reasonAgentFlagDown, checkedAt, "", previous, now)
	}
}

// datasourceEntry reads a forager's report. connection_status.datasources is
// keyed by integration id, or by the datasource_key of a datasource the forager
// configured itself.
func datasourceEntry(in Integration, agents []Agent, previous *Entry, now time.Time) *Entry {
	var found map[string]any
	var forager *Agent
	for i := range agents {
		a := &agents[i]
		if a.Type != proxyAgentType {
			continue
		}
		datasources, _ := a.ConnectionStatus[agentDatasourcesKey].(map[string]any)
		ds, ok := datasources[in.Id].(map[string]any)
		if !ok && in.DatasourceKey != "" {
			ds, ok = datasources[in.DatasourceKey].(map[string]any)
		}
		if !ok {
			continue
		}
		// A connected forager's report wins over a disconnected one's.
		if forager == nil || (a.Status == agentConnected && forager.Status != agentConnected) {
			found, forager = ds, a
		}
	}
	if forager == nil {
		return nil
	}
	checkedAt := statusString(found, "last_check")
	if forager.Status != agentConnected {
		return &Entry{Status: StatusUnknown, Reason: reasonForagerDown, LastCheckedAt: checkedAt, Source: SourceDatasource}
	}
	switch statusString(found, "status") {
	case "":
		return nil
	case "healthy":
		return &Entry{Status: StatusConnected, LastCheckedAt: checkedAt, Source: SourceDatasource}
	default:
		return failing(SourceDatasource, reasonDatasourceBad, checkedAt, "", previous, now)
	}
}

// providerCheckEntry reads the observability cron's probe of a non-agent default
// provider. The stamp is per signal; an integration serving several signals
// fails when any of its probes failed.
func providerCheckEntry(in Integration, agent *Agent, previous *Entry, now time.Time) *Entry {
	if agent == nil {
		return nil
	}
	stamp, ok := agent.ConnectionStatus[providerStatusKey].(map[string]any)
	if !ok {
		return nil
	}
	found, up := false, true
	since := ""
	for signal, value := range stamp {
		if signal == providerStatusCheckedAtKey {
			continue
		}
		entry, ok := value.(map[string]any)
		if !ok || statusString(entry, "integration_id") != in.Id {
			continue
		}
		found = true
		if connected, _ := entry["connected"].(bool); !connected {
			up = false
			if s := statusString(entry, "failing_since"); s != "" && (since == "" || s < since) {
				since = s
			}
		}
	}
	if !found {
		return nil
	}
	checkedAt := statusString(stamp, providerStatusCheckedAtKey)
	e := &Entry{Status: StatusConnected, LastCheckedAt: checkedAt, Source: SourceProviderCheck}
	if !up {
		e = failing(SourceProviderCheck, reasonProbeFailed, checkedAt, since, previous, now)
	}
	e.StaleAfterSeconds = int(providerCheckStaleAfter / time.Second)
	return e
}
