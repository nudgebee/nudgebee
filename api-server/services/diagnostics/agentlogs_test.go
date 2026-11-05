package diagnostics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Current agents snake_case the pod object; labels keep their keys.
const agentPodsSnake = `[
 {"metadata":{"name":"agent-runner-1","namespace":"nb-agent","labels":{"app.kubernetes.io/name":"nudgebee-agent"}},
  "spec":{"node_name":"node-a","containers":[{"name":"runner","image":"registry.example.com/agent:0.1.31"}]},
  "status":{"phase":"Running","start_time":"2026-11-05T10:00:00Z","container_statuses":[{"name":"runner","ready":false,"restart_count":3,
    "state":{"waiting":{"reason":"CrashLoopBackOff"}},
    "last_state":{"terminated":{"reason":"Error","exit_code":1,"finished_at":"2026-11-05T11:00:00Z"}}}]}},
 {"metadata":{"name":"agent-node-1","namespace":"nb-agent","labels":{"app.kubernetes.io/name":"nudgebee-agent"}},
  "spec":{"containers":[{"name":"node-agent","image":"registry.example.com/node:1"}]},
  "status":{"phase":"Running","container_statuses":[{"name":"node-agent","ready":true,"restart_count":0,"state":{"running":{}}}]}},
 {"metadata":{"name":"app-1","namespace":"nb-agent","labels":{"app.kubernetes.io/name":"services-server"}},
  "spec":{"containers":[{"name":"app"}]},"status":{"phase":"Running"}},
 {"metadata":{"name":"agent-runner-other","namespace":"other","labels":{"app.kubernetes.io/name":"nudgebee-agent"}},
  "spec":{"containers":[{"name":"runner"}]},"status":{"phase":"Running"}}
]`

func TestParseAgentPods(t *testing.T) {
	pods, err := parseAgentPods(agentPodsSnake, "nb-agent")
	require.NoError(t, err)
	// The non-agent pod and the other namespace's pod are dropped.
	require.Len(t, pods, 2)
	runner := pods[1]
	assert.Equal(t, "agent-runner-1", runner.Name)
	assert.Equal(t, "node-a", runner.Node)
	c := runner.Containers[0]
	assert.Equal(t, "registry.example.com/agent:0.1.31", c.Image)
	assert.Equal(t, int32(3), c.RestartCount)
	assert.Equal(t, "waiting", c.State)
	assert.Equal(t, "CrashLoopBackOff", c.StateReason)
	assert.Equal(t, "Error", c.LastTerminateReason)
	require.NotNil(t, c.LastExitCode)
	assert.Equal(t, int32(1), *c.LastExitCode)
	assert.Equal(t, "running", pods[0].Containers[0].State)
}

func TestParseAgentPodsCamelCase(t *testing.T) {
	data := []any{map[string]any{
		"metadata": map[string]any{"name": "r", "namespace": "ns", "labels": map[string]any{"app.kubernetes.io/name": "nudgebee-agent"}},
		"spec":     map[string]any{"nodeName": "n1", "containers": []any{map[string]any{"name": "runner"}}},
		"status": map[string]any{"containerStatuses": []any{map[string]any{
			"name": "runner", "restartCount": float64(2), "lastState": map[string]any{"terminated": map[string]any{"reason": "OOMKilled", "exitCode": float64(137)}},
		}}},
	}}
	pods, err := parseAgentPods(data, "ns")
	require.NoError(t, err)
	require.Len(t, pods, 1)
	assert.Equal(t, "n1", pods[0].Node)
	assert.Equal(t, int32(2), pods[0].Containers[0].RestartCount)
	assert.Equal(t, "OOMKilled", pods[0].Containers[0].LastTerminateReason)
}

func TestParseAgentPodsBadData(t *testing.T) {
	_, err := parseAgentPods("not json", "ns")
	assert.Error(t, err)
	_, err = parseAgentPods(map[string]any{}, "ns")
	assert.Error(t, err)
}

func TestHeartbeatState(t *testing.T) {
	ns, errs := heartbeatState([]byte(`{"installationNamespace":"nb-agent",
		"prometheusConnectionError":"HTTP 401: token=abcdef123456 expired","logsConnectionError":"",
		"errors":["dial https://user:hunter2@prom.example.com failed"],"prometheusConnection":false}`))
	assert.Equal(t, "nb-agent", ns)
	assert.Len(t, errs, 2)
	assert.NotContains(t, errs["prometheusConnectionError"], "abcdef123456")
	assert.NotContains(t, errs["errors"], "hunter2")

	ns, errs = heartbeatState([]byte(`{}`))
	assert.Empty(t, ns)
	assert.Nil(t, errs)
}

func TestStripLogTimestamps(t *testing.T) {
	in := "2026-11-05T10:00:00.123456789Z {\"level\":\"ERROR\",\"msg\":\"x\"}\nno timestamp here\n"
	assert.Equal(t, "{\"level\":\"ERROR\",\"msg\":\"x\"}\nno timestamp here\n", stripLogTimestamps(in))
}

func TestLogTargetsUnhealthyFirst(t *testing.T) {
	pods := []PodStatus{
		{Name: "a-node", Containers: []ContainerStatus{{Name: "n", Ready: true}}},
		{Name: "b-runner", Containers: []ContainerStatus{{Name: "r", Ready: false, RestartCount: 4}}},
	}
	got := logTargets(pods)
	assert.Equal(t, "b-runner", got[0].pod)
	assert.Equal(t, int32(4), got[0].restarts)
}

func gzPayload(t *testing.T, s string) string {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(s))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return "b'" + base64.StdEncoding.EncodeToString(buf.Bytes()) + "'"
}

type fakeAgent struct {
	mu    sync.Mutex
	calls []map[string]any
	t     *testing.T
}

func (f *fakeAgent) call(_ context.Context, accountID, action string, params map[string]any) (map[string]any, error) {
	f.mu.Lock()
	f.calls = append(f.calls, map[string]any{"account": accountID, "action": action, "params": params})
	f.mu.Unlock()
	switch action {
	case "get_resource":
		return map[string]any{"data": agentPodsSnake}, nil
	case "logs_enricher":
		if params["container_name"] == "node-agent" {
			return nil, errors.New(`container "node-agent" in pod "agent-node-1" is waiting to start: ContainerCreating`)
		}
		if params["previous"] == true {
			return map[string]any{"data": gzPayload(f.t, "2026-11-05T10:59:59Z panic: relay password=hunter2xyz rejected\n")}, nil
		}
		return map[string]any{"data": gzPayload(f.t, "2026-11-05T11:00:01Z {\"level\":\"INFO\",\"msg\":\"starting\"}\n")}, nil
	}
	return nil, errors.New("unexpected action " + action)
}

func TestCollectAgentLogs(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	db := sqlx.NewDb(raw, "postgres")
	mock.ExpectQuery(`FROM agent a`).WillReturnRows(sqlmock.NewRows([]string{"agent_id", "account_id", "account_name", "connection_status"}).
		AddRow("ag-1", "acc-1", "cluster-a", []byte(`{"installationNamespace":"nb-agent","prometheusConnectionError":"HTTP 503"}`)).
		AddRow("ag-2", "acc-2", "cluster-b", []byte(`{"installationNamespace":"nb-agent"}`)).
		AddRow("ag-3", "acc-3", "cluster-c", []byte(`{}`)))

	f := &fakeAgent{t: t}
	connected := func(id string) bool { return id != "acc-2" }
	sec, err := collectAgentLogs(context.Background(), db, f.call, connected)
	require.NoError(t, err)
	require.Len(t, sec.Agents, 3)

	a := sec.Agents[0]
	assert.Empty(t, a.Error)
	assert.Equal(t, "HTTP 503", a.ConnectionErrors["prometheusConnectionError"])
	require.Len(t, a.Pods, 2)
	require.Len(t, a.Logs, 2)
	runner := a.Logs[0]
	assert.Equal(t, "agent-runner-1", runner.Pod)
	require.NotNil(t, runner.Previous)
	joined := strings.Join(runner.Previous.Problems, "\n")
	assert.Contains(t, joined, "panic: relay")
	assert.NotContains(t, joined, "hunter2xyz")
	require.NotNil(t, runner.Current)
	assert.Equal(t, `{"level":"INFO","msg":"starting"}`, runner.Current.Tail[0])
	// The kubelet's "no logs yet" answer is an empty log, not an error.
	assert.Empty(t, a.Logs[1].Error)

	assert.Equal(t, "agent not connected", sec.Agents[1].Error)
	assert.Contains(t, sec.Agents[2].Error, "namespace")

	// Pods are listed by namespace string and agent label, logs within the window.
	for _, c := range f.calls {
		p := c["params"].(map[string]any)
		switch c["action"] {
		case "get_resource":
			assert.Equal(t, "nb-agent", p["namespace"])
			assert.Equal(t, agentPodSelector, p["label_selector"])
		case "logs_enricher":
			if p["previous"] == false {
				assert.NotNil(t, p["since_time"])
			}
		}
		assert.NotEqual(t, "acc-2", c["account"])
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCollectAgentLogsCapsAgents(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	rows := sqlmock.NewRows([]string{"agent_id", "account_id", "account_name", "connection_status"})
	for range maxAgentReports + 3 {
		rows.AddRow("ag", "acc", "c", []byte(`{}`))
	}
	mock.ExpectQuery(`FROM agent a`).WillReturnRows(rows)
	sec, err := collectAgentLogs(context.Background(), sqlx.NewDb(raw, "postgres"), (&fakeAgent{t: t}).call, func(string) bool { return false })
	require.NoError(t, err)
	assert.Len(t, sec.Agents, maxAgentReports)
	assert.Equal(t, 3, sec.AgentsSkipped)
}
