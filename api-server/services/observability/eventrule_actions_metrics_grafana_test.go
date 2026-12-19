package observability

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/observability/alertrule"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Grafana-managed alert charts its own rule's query, run on the rule's
// datasource through Grafana's proxy, without an event_rules lookup.
func TestPrometheusAutoAction_GrafanaAlertChartsItsRuleOnItsDatasource(t *testing.T) {
	// No query is expected: the rule comes from Grafana, and the Chronosphere
	// link lookup failing on the mock just leaves the link off.
	mockMetastore(t)
	var gotQuery, gotAuth string
	grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/datasources/proxy/uid/ds1/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		gotQuery, gotAuth = r.URL.Query().Get("query"), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[
			{"metric":{"pod":"api-1"},"values":[[1761550000,"0.9"],[1761550060,"0.95"]]},
			{"metric":{"pod":"api-2"},"values":[[1761550000,"0.1"],[1761550060,"0.1"]]}]}}`))
	}))
	defer grafana.Close()

	var reads atomic.Int32
	orig := getGrafanaRuleQuery
	getGrafanaRuleQuery = func(_ *security.RequestContext, accountId, ruleUID string) (*alertrule.GrafanaRuleQuery, error) {
		reads.Add(1)
		assert.Equal(t, "acct-grafana-test", accountId)
		assert.Equal(t, "rule-1", ruleUID)
		return &alertrule.GrafanaRuleQuery{
			RuleUID: ruleUID, Expr: `avg by (pod) (cpu_usage) > 0.8`, DatasourceUID: "ds1",
			ProxyURL: grafana.URL + "/api/datasources/proxy/uid/ds1", Token: "tok",
		}, nil
	}
	t.Cleanup(func() { getGrafanaRuleQuery = orig })

	firedAt := time.Now().Add(-5 * time.Minute)
	ctx := playbooks.NewPlaybookActionContext("tenant-grafana-test", "acct-grafana-test", slog.Default(), playbooks.PlaybookEvent{
		Name:       "HighCPU",
		Source:     "grafana_webhook",
		Labels:     map[string]string{"alertname": "HighCPU", "pod": "api-1", "generatorURL": "https://grafana.example.com/alerting/grafana/rule-1/view?orgId=1"},
		DetectedAt: &firedAt,
	})

	action := &prometheusAction{}
	require.True(t, action.CanAutoExecute(ctx))
	resp, err := action.AutoExecute(ctx)
	require.NoError(t, err)

	// The rule aggregates by pod and the event names one, so it runs scoped to it.
	assert.Equal(t, `avg by (pod) (cpu_usage{pod="api-1"}) > 0.8`, gotQuery)
	assert.Equal(t, "Bearer tok", gotAuth)
	assert.Equal(t, int32(1), reads.Load(), "CanAutoExecute and AutoExecute share one Grafana read")

	promResp, ok := resp.(playbooks.PrometheusActionResponse)
	require.True(t, ok)
	series, _ := promResp.Data["series_list_result"].([]any)
	require.Len(t, series, 2)
	first, _ := series[0].(map[string]any)
	assert.Equal(t, true, first["alerting"], "the alert's own series is marked")
}

// The rule UID is in a Grafana generatorURL only; a Prometheus Alertmanager
// alert must not reach Grafana at all.
func TestPrometheusAutoAction_NonGrafanaAlertSkipsGrafana(t *testing.T) {
	mockMetastore(t)
	orig := getGrafanaRuleQuery
	getGrafanaRuleQuery = func(*security.RequestContext, string, string) (*alertrule.GrafanaRuleQuery, error) {
		t.Fatal("Grafana read for a non-Grafana alert")
		return nil, nil
	}
	t.Cleanup(func() { getGrafanaRuleQuery = orig })

	ctx := playbooks.NewPlaybookActionContext("tenant-grafana-test", "acct-grafana-test", slog.Default(), playbooks.PlaybookEvent{
		Name:   "HighCPU",
		Labels: map[string]string{"generatorURL": "http://prometheus:9090/graph?g0.expr=up"},
	})
	_, _ = (&prometheusAction{}).resolveAlertQuery(ctx)
}

// When the scoped query matches nothing (an event label naming its object
// differently from the series), the rule runs unscoped rather than the card
// coming back empty.
func TestPrometheusAutoAction_EmptyScopedQueryFallsBackToTheRule(t *testing.T) {
	mockMetastore(t)
	var queries []string
	grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		if q != `avg by (pod) (cpu_usage) > 0.8` {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[
			{"metric":{"pod":"api-1-7d9f"},"values":[[1761550000,"0.9"],[1761550060,"0.95"]]}]}}`))
	}))
	defer grafana.Close()

	orig := getGrafanaRuleQuery
	getGrafanaRuleQuery = func(_ *security.RequestContext, _, ruleUID string) (*alertrule.GrafanaRuleQuery, error) {
		return &alertrule.GrafanaRuleQuery{
			RuleUID: ruleUID, Expr: `avg by (pod) (cpu_usage) > 0.8`, DatasourceUID: "ds1",
			ProxyURL: grafana.URL, Token: "tok",
		}, nil
	}
	t.Cleanup(func() { getGrafanaRuleQuery = orig })

	firedAt := time.Now().Add(-5 * time.Minute)
	ctx := playbooks.NewPlaybookActionContext("tenant-grafana-test", "acct-grafana-test", slog.Default(), playbooks.PlaybookEvent{
		Name:       "HighCPU",
		Source:     "grafana_webhook",
		Labels:     map[string]string{"alertname": "HighCPU", "pod": "api-1", "generatorURL": "https://grafana.example.com/alerting/grafana/rule-2/view?orgId=1"},
		DetectedAt: &firedAt,
	})

	resp, err := (&prometheusAction{}).AutoExecute(ctx)
	require.NoError(t, err)

	assert.Equal(t, []string{`avg by (pod) (cpu_usage{pod="api-1"}) > 0.8`, `avg by (pod) (cpu_usage) > 0.8`}, queries)
	series, _ := resp.(playbooks.PrometheusActionResponse).Data["series_list_result"].([]any)
	assert.Len(t, series, 1, "the card shows the unscoped rule's result")
}
