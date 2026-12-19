package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/relay"

	"github.com/jmoiron/sqlx"
)

// The agent section reports each Kubernetes agent's own pods and their problem
// log lines. Agents often run in a cluster this server cannot reach, so they
// are read through actions every agent already serves (get_resource and
// logs_enricher); no agent upgrade is needed. The connection errors the agent
// reports on every heartbeat come from the agent table. Log text is filtered
// and masked here, with the same rules as the server's own logs.

const (
	// agentPodSelector selects the agent chart's pods (runner, forwarder,
	// node agents), never the rest of the namespace it is installed in.
	agentPodSelector      = "app.kubernetes.io/name=nudgebee-agent"
	maxAgentReports       = 10
	maxAgentLogContainers = 12
	agentLogTailLines     = 2000
	agentParallel         = 4
	agentCallTimeoutSecs  = 20
	agentSectionTimeout   = 120 * time.Second
)

type AgentReport struct {
	AgentID     string `json:"agent_id"`
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name"`
	Namespace   string `json:"namespace,omitempty"`
	Connected   bool   `json:"connected"`
	// ConnectionErrors are the datasource and agent errors from the last heartbeat.
	ConnectionErrors map[string]string `json:"connection_errors,omitempty"`
	Pods             []PodStatus       `json:"pods,omitempty"`
	Logs             []ContainerLog    `json:"logs,omitempty"`
	// LogsSkipped counts containers whose logs were not read because of the cap.
	LogsSkipped int    `json:"logs_skipped,omitempty"`
	Error       string `json:"error,omitempty"`
}

type AgentLogsSection struct {
	WindowHours int           `json:"window_hours"`
	Agents      []AgentReport `json:"agents"`
	// AgentsSkipped counts agents left out because of the cap.
	AgentsSkipped int `json:"agents_skipped,omitempty"`
}

// agentCaller runs one agent action and returns the action's response object.
type agentCaller func(ctx context.Context, accountID, action string, params map[string]any) (map[string]any, error)

func relayAgentCall(ctx context.Context, accountID, action string, params map[string]any) (map[string]any, error) {
	resp, _, err := relay.ExecuteAndExtractResponseContext(ctx, relay.RelayExecuteRequest{
		Body: relay.ActionExecuteBody{
			AccountID: accountID, ActionName: action, ActionParams: params, Origin: "services-server",
		},
		NoSinks: true, TimeoutSeconds: agentCallTimeoutSecs, MaxAttempts: 1,
	})
	return resp, err
}

type agentSource struct {
	AgentID     string `db:"agent_id"`
	AccountID   string `db:"account_id"`
	AccountName string `db:"account_name"`
	Status      []byte `db:"connection_status"`
}

func listK8sAgents(ctx context.Context, db *sqlx.DB) ([]agentSource, error) {
	var rows []agentSource
	err := db.SelectContext(ctx, &rows, `
		SELECT agent_id, account_id, account_name, connection_status FROM (
			-- One row per cluster: the relay routes to an account's newest k8s agent row.
			SELECT DISTINCT ON (a.cloud_account_id)
			       a.id::text AS agent_id, a.cloud_account_id::text AS account_id,
			       COALESCE(ca.account_name, '') AS account_name,
			       COALESCE(a.connection_status, '{}'::jsonb) AS connection_status,
			       a.status, a.last_connected_at
			FROM agent a
			LEFT JOIN cloud_accounts ca ON ca.id = a.cloud_account_id
			WHERE a.type = 'k8s' AND a.cloud_account_id IS NOT NULL
			ORDER BY a.cloud_account_id, a.last_connected_at DESC NULLS LAST
		) agents
		-- Connected agents first, so the cap drops disconnected ones.
		ORDER BY (status = 'CONNECTED') DESC, last_connected_at DESC NULLS LAST`)
	return rows, err
}

// heartbeatState reads the install namespace and the error fields from the
// agent's last heartbeat (agent.connection_status).
func heartbeatState(raw []byte) (string, map[string]string) {
	var status map[string]any
	if json.Unmarshal(raw, &status) != nil {
		return "", nil
	}
	ns, _ := status["installationNamespace"].(string)
	errs := map[string]string{}
	for k, v := range status {
		if s, ok := v.(string); ok && s != "" && strings.HasSuffix(k, "ConnectionError") {
			errs[k] = Redact(s)
		}
	}
	if list, ok := status["errors"].([]any); ok {
		var msgs []string
		for _, e := range list {
			if s, ok := e.(string); ok && s != "" {
				msgs = append(msgs, s)
			}
		}
		if len(msgs) > 0 {
			errs["errors"] = Redact(strings.Join(msgs, "\n"))
		}
	}
	if len(errs) == 0 {
		errs = nil
	}
	return ns, errs
}

func collectAgentLogs(ctx context.Context, db *sqlx.DB, call agentCaller, connected func(accountID string) bool) (*AgentLogsSection, error) {
	agents, err := listK8sAgents(ctx, db)
	if err != nil {
		return nil, err
	}
	out := &AgentLogsSection{WindowHours: int(logWindow.Hours()), Agents: []AgentReport{}}
	if len(agents) > maxAgentReports {
		out.AgentsSkipped = len(agents) - maxAgentReports
		agents = agents[:maxAgentReports]
	}
	out.Agents = make([]AgentReport, len(agents))
	sem := make(chan struct{}, agentParallel)
	var wg sync.WaitGroup
	for i, a := range agents {
		ns, errs := heartbeatState(a.Status)
		out.Agents[i] = AgentReport{
			AgentID: a.AgentID, AccountID: a.AccountID, AccountName: a.AccountName,
			Namespace: ns, ConnectionErrors: errs, Connected: connected(a.AccountID),
		}
		r := &out.Agents[i]
		switch {
		case !r.Connected:
			r.Error = "agent not connected"
			continue
		case ns == "":
			r.Error = "the agent has not reported its namespace"
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			readAgent(ctx, call, sem, r)
		}()
	}
	wg.Wait()
	return out, nil
}

// acquire takes a slot of sem, or reports ctx's error once the section is out of time.
func acquire(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func readAgent(ctx context.Context, call agentCaller, sem chan struct{}, r *AgentReport) {
	if err := acquire(ctx, sem); err != nil {
		r.Error = err.Error()
		return
	}
	// A bare string, not a list: agents before the list fix read only the
	// string form and otherwise list every pod in the cluster.
	resp, err := call(ctx, r.AccountID, "get_resource", map[string]any{
		"group": "", "version": "v1", "resource_type": "pods",
		"namespace": r.Namespace, "label_selector": agentPodSelector,
	})
	<-sem
	if err != nil {
		r.Error = "list agent pods: " + Redact(err.Error())
		return
	}
	pods, err := parseAgentPods(resp["data"], r.Namespace)
	if err != nil {
		r.Error = "list agent pods: " + err.Error()
		return
	}
	r.Pods = pods
	r.Logs, r.LogsSkipped = readAgentLogs(ctx, call, sem, r.AccountID, r.Namespace, pods)
}

type logTarget struct {
	pod, container string
	restarts       int32
}

// logTargets puts unhealthy containers first, so the cap drops healthy node agents, not the failing pod.
func logTargets(pods []PodStatus) []logTarget {
	type ranked struct {
		logTarget
		healthy bool
	}
	var all []ranked
	for _, p := range pods {
		for _, c := range p.Containers {
			all = append(all, ranked{logTarget{p.Name, c.Name, c.RestartCount}, c.Ready && c.RestartCount == 0})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return !all[i].healthy && all[j].healthy })
	out := make([]logTarget, len(all))
	for i, t := range all {
		out[i] = t.logTarget
	}
	return out
}

func readAgentLogs(ctx context.Context, call agentCaller, sem chan struct{}, accountID, ns string, pods []PodStatus) ([]ContainerLog, int) {
	targets := logTargets(pods)
	skipped := 0
	if len(targets) > maxAgentLogContainers {
		skipped = len(targets) - maxAgentLogContainers
		targets = targets[:maxAgentLogContainers]
	}
	since := time.Now().Add(-logWindow).Unix()
	results := make([]ContainerLog, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := ContainerLog{Pod: t.pod, Container: t.container}
			cur, err := readAgentLog(ctx, call, sem, accountID, ns, t, false, since)
			if err != nil {
				cl.Error = Redact(err.Error())
			} else {
				cl.Current = cur
			}
			if t.restarts > 0 {
				if prev, err := readAgentLog(ctx, call, sem, accountID, ns, t, true, 0); err == nil {
					cl.Previous = prev
				}
			}
			results[i] = cl
		}()
	}
	wg.Wait()
	return results, skipped
}

func readAgentLog(ctx context.Context, call agentCaller, sem chan struct{}, accountID, ns string, t logTarget, previous bool, since int64) (*FilteredLog, error) {
	if err := acquire(ctx, sem); err != nil {
		return nil, err
	}
	defer func() { <-sem }()
	params := map[string]any{
		"name": t.pod, "namespace": ns, "container_name": t.container,
		"previous": previous, "tail_lines": agentLogTailLines,
	}
	if since > 0 {
		params["since_time"] = since
	}
	resp, err := call(ctx, accountID, "logs_enricher", params)
	if err != nil {
		// The kubelet's "no logs" answers arrive as a failed action.
		if playbooks.ClusterHasNoLogs(err.Error()) {
			f := FilterLog("", logTailLines, logMaxProblems)
			return &f, nil
		}
		return nil, err
	}
	data, _ := resp["data"].(string)
	text, err := playbooks.DecodeAgentPayload(data)
	if err != nil {
		return nil, fmt.Errorf("decode agent log: %w", err)
	}
	text = string(keepNewest([]byte(stripLogTimestamps(text)), logMaxBytes))
	f := FilterLog(text, logTailLines, logMaxProblems)
	return &f, nil
}

// stripLogTimestamps drops the RFC 3339 timestamp the agent puts before every
// line, so JSON log lines are recognised by their level like the server's own.
func stripLogTimestamps(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		ts, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			lines[i] = rest
		}
	}
	return strings.Join(lines, "\n")
}

// parseAgentPods reads get_resource output. Agents return Kubernetes objects
// with snake_case keys (current agents) or camelCase ones, so both are read.
// Pods outside ns or without the agent label are dropped, for agents that
// ignore the namespace or selector.
func parseAgentPods(data any, ns string) ([]PodStatus, error) {
	if s, ok := data.(string); ok {
		if err := json.Unmarshal([]byte(s), &data); err != nil {
			return nil, fmt.Errorf("unreadable pod list: %w", err)
		}
	}
	items, ok := data.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected pod list type %T", data)
	}
	wantKey, wantValue, _ := strings.Cut(agentPodSelector, "=")
	pods := []PodStatus{}
	for _, it := range items {
		p, _ := it.(map[string]any)
		meta := obj(p, "metadata")
		labels := obj(meta, "labels")
		if str(meta, "namespace") != ns || str(labels, wantKey) != wantValue {
			continue
		}
		spec, status := obj(p, "spec"), obj(p, "status")
		ps := PodStatus{Name: str(meta, "name"), Phase: str(status, "phase"), Node: str(spec, "node_name", "nodeName"), Containers: []ContainerStatus{}}
		if t, err := time.Parse(time.RFC3339, str(status, "start_time", "startTime")); err == nil {
			ps.StartedAt = &t
		}
		images := map[string]string{}
		for _, c := range list(spec, "containers") {
			cm, _ := c.(map[string]any)
			images[str(cm, "name")] = str(cm, "image")
		}
		for _, c := range list(status, "container_statuses", "containerStatuses") {
			cm, _ := c.(map[string]any)
			cs := ContainerStatus{Name: str(cm, "name"), Image: images[str(cm, "name")], Ready: cm["ready"] == true,
				RestartCount: int32(num(cm, "restart_count", "restartCount"))}
			cs.State, cs.StateReason = stateOf(obj(cm, "state"))
			if term := obj(obj(cm, "last_state", "lastState"), "terminated"); term != nil {
				code := int32(num(term, "exit_code", "exitCode"))
				cs.LastTerminateReason, cs.LastExitCode = str(term, "reason"), &code
				if t, err := time.Parse(time.RFC3339, str(term, "finished_at", "finishedAt")); err == nil {
					cs.LastTerminatedAt = &t
				}
			}
			ps.Containers = append(ps.Containers, cs)
		}
		pods = append(pods, ps)
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	return pods, nil
}

func stateOf(s map[string]any) (string, string) {
	for _, k := range []string{"running", "waiting", "terminated"} {
		if v := obj(s, k); v != nil {
			return k, str(v, "reason")
		}
	}
	return "unknown", ""
}

func obj(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := m[k].(map[string]any); ok {
			return v
		}
	}
	return nil
}

func list(m map[string]any, keys ...string) []any {
	for _, k := range keys {
		if v, ok := m[k].([]any); ok {
			return v
		}
	}
	return nil
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			return v
		}
	}
	return ""
}

func num(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok {
			return v
		}
	}
	return 0
}
