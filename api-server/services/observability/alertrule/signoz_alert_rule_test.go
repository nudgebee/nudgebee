package alertrule

import (
	"encoding/json"
	"os"
	"testing"

	"nudgebee/services/integrations/signozclient"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roundTrip marshals a built body and decodes it generically, so assertions see
// exactly what is sent to SigNoz.
func roundTrip(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

func condition(body map[string]any) map[string]any {
	return body["condition"].(map[string]any)
}

func compositeQuery(body map[string]any) map[string]any {
	return condition(body)["compositeQuery"].(map[string]any)
}

// The v5 bodies below were accepted by a live SigNoz v0.145.0 (POST /api/v1/rules).
func TestBuildSignozAlertRule_V5PrometheusStyleExpressionIsWrapped(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name:        "pod down",
		AlertType:   "metric",
		Query:       `up{job="api"} == 0`,
		Severity:    "critical",
		Duration:    "2m",
		Enabled:     true,
		Annotations: map[string]string{"summary": "api down", "description": ""},
	}, signozclient.RuleSchemaV5, []string{"nudgebee"})
	require.NoError(t, err)
	got := roundTrip(t, body)

	assert.Equal(t, "v5", got["version"])
	assert.Equal(t, "METRIC_BASED_ALERT", got["alertType"])
	assert.Equal(t, "promql_rule", got["ruleType"])
	assert.Equal(t, false, got["disabled"])
	assert.Equal(t, []any{"nudgebee"}, got["preferredChannels"])
	assert.Equal(t, "2m0s", got["evalWindow"])
	assert.NotContains(t, got, "state")
	assert.Equal(t, map[string]any{"severity": "critical"}, got["labels"])
	assert.Equal(t, map[string]any{"summary": "api down"}, got["annotations"], "empty annotations are dropped")

	cond := condition(got)
	assert.Equal(t, "1", cond["op"])
	assert.Equal(t, 0.0, cond["target"])
	assert.Equal(t, "2", cond["matchType"], "a for-duration means all the time over that window")
	assert.Equal(t, "A", cond["selectedQueryName"])

	cq := compositeQuery(got)
	assert.Equal(t, "promql", cq["queryType"])
	assert.NotContains(t, cq, "promQueries")
	queries := cq["queries"].([]any)
	require.Len(t, queries, 1)
	q := queries[0].(map[string]any)
	assert.Equal(t, "promql", q["type"])
	assert.Equal(t, `(up{job="api"} == 0) * 0 + 1`, q["spec"].(map[string]any)["query"],
		"every series the expression returns must fire, even with value 0")
}

func TestBuildSignozAlertRule_BoolComparisonIsNotWrapped(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name: "x", AlertType: "metric", Query: `max(k8s_pod_restarts) > bool 5`, Enabled: true,
	}, signozclient.RuleSchemaV5, []string{"c"})
	require.NoError(t, err)
	spec := compositeQuery(roundTrip(t, body))["queries"].([]any)[0].(map[string]any)["spec"].(map[string]any)
	assert.Equal(t, `max(k8s_pod_restarts) > bool 5`, spec["query"], "a bool comparison is 0/1 already; wrapping would fire on every series")

	assert.True(t, promQLHasBoolModifier(`x > bool 1`))
	assert.True(t, promQLHasBoolModifier(`(x==bool 1)`))
	assert.False(t, promQLHasBoolModifier(`up{job="bool"} == 0`), "a label value is not the modifier")
	assert.False(t, promQLHasBoolModifier(`boolean_metric > 1`))
}

func TestBuildSignozAlertRule_ExplicitThresholdKeepsTheExpression(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name:           "memory",
		AlertType:      "metric",
		Query:          `max(container_memory_working_set_bytes)`,
		Severity:       "warning",
		Enabled:        false,
		ProviderConfig: map[string]any{"threshold": 6e8, "threshold_operator": ">="},
	}, signozclient.RuleSchemaV5, []string{"nudgebee"})
	require.NoError(t, err)
	got := roundTrip(t, body)

	assert.Equal(t, true, got["disabled"])
	assert.Equal(t, "1m0s", got["evalWindow"])
	cond := condition(got)
	assert.Equal(t, "5", cond["op"])
	assert.Equal(t, 6e8, cond["target"])
	assert.Equal(t, "1", cond["matchType"])
	spec := compositeQuery(got)["queries"].([]any)[0].(map[string]any)["spec"].(map[string]any)
	assert.Equal(t, `max(container_memory_working_set_bytes)`, spec["query"])
}

func TestBuildSignozAlertRule_OperatorWithoutThresholdKeepsAboveZero(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name: "x", AlertType: "metric", Query: "up == 0", ProviderConfig: map[string]any{"threshold_operator": "<"},
	}, signozclient.RuleSchemaV5, []string{"c"})
	require.NoError(t, err)
	assert.Equal(t, "1", condition(roundTrip(t, body))["op"], "a wrapped expression is always 1; only above 0 can fire")
}

func TestBuildSignozAlertRule_V4UsesPromQueries(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name: "x", AlertType: "metric", Query: `rate(x[5m]) > 1`, Enabled: true,
	}, signozclient.RuleSchemaV4, nil)
	require.NoError(t, err)
	got := roundTrip(t, body)

	assert.Equal(t, "v4", got["version"])
	assert.NotContains(t, got, "preferredChannels", "the builder adds only the channels it is given")
	cq := compositeQuery(got)
	assert.NotContains(t, cq, "queries")
	a := cq["promQueries"].(map[string]any)["A"].(map[string]any)
	assert.Equal(t, `(rate(x[5m]) > 1) * 0 + 1`, a["query"])
	assert.Equal(t, "A", a["name"])
}

func TestBuildSignozAlertRule_V4RejectsWhatItCannotExpress(t *testing.T) {
	_, err := buildSignozAlertRule(AlertRuleConfig{
		Name: "x", AlertType: "metric", Query: "x", ProviderConfig: map[string]any{"threshold": 1, "threshold_operator": "<="},
	}, signozclient.RuleSchemaV4, nil)
	assert.ErrorContains(t, err, "before v0.118")

	_, err = buildSignozAlertRule(AlertRuleConfig{Name: "x", AlertType: "log", Query: "body CONTAINS 'x'"}, signozclient.RuleSchemaV4, nil)
	assert.ErrorContains(t, err, "v0.118")
}

func TestBuildSignozAlertRule_V5LogRuleCountsMatchingLines(t *testing.T) {
	body, err := buildSignozAlertRule(AlertRuleConfig{
		Name: "errors", AlertType: "log", Query: `k8s.namespace.name = 'shop' AND body CONTAINS 'error'`, Enabled: true,
	}, signozclient.RuleSchemaV5, []string{"nudgebee"})
	require.NoError(t, err)
	got := roundTrip(t, body)

	assert.Equal(t, "LOGS_BASED_ALERT", got["alertType"])
	assert.Equal(t, "threshold_rule", got["ruleType"])
	cq := compositeQuery(got)
	assert.Equal(t, "builder", cq["queryType"])
	q := cq["queries"].([]any)[0].(map[string]any)
	assert.Equal(t, "builder_query", q["type"])
	spec := q["spec"].(map[string]any)
	assert.Equal(t, "logs", spec["signal"])
	assert.Equal(t, []any{map[string]any{"expression": "count()"}}, spec["aggregations"])
	assert.Equal(t, `k8s.namespace.name = 'shop' AND body CONTAINS 'error'`, spec["filter"].(map[string]any)["expression"])
}

func TestBuildSignozAlertRule_Errors(t *testing.T) {
	_, err := buildSignozAlertRule(AlertRuleConfig{Name: "x"}, signozclient.RuleSchemaV5, []string{"c"})
	assert.ErrorContains(t, err, "needs a query")

	_, err = buildSignozAlertRule(AlertRuleConfig{
		Name: "x", Query: "x", ProviderConfig: map[string]any{"threshold": 1, "threshold_operator": "~"},
	}, signozclient.RuleSchemaV5, []string{"c"})
	assert.ErrorContains(t, err, "unsupported SigNoz threshold operator")
}

func TestSignozChannelsForTokens_MatchesOnTokenNotPath(t *testing.T) {
	body := []byte(`{"status":"success","data":[
		{"name":"this-account","type":"webhook","data":"{\"name\":\"this-account\",\"webhook_configs\":[{\"url\":\"https://app.example.com/api/webhooks/signoz?token=tok-a\"}]}"},
		{"name":"other-account","type":"webhook","data":"{\"name\":\"other-account\",\"webhook_configs\":[{\"url\":\"https://app.example.com/api/webhooks/signoz?token=tok-b\"}]}"},
		{"name":"no-token","type":"webhook","data":"{\"name\":\"no-token\",\"webhook_configs\":[{\"url\":\"https://app.example.com/api/webhooks/signoz\"}]}"},
		{"name":"slack","type":"slack","data":"{\"name\":\"slack\",\"slack_configs\":[{\"api_url\":\"https://hooks.example.com/x?token=tok-a\"}]}"},
		{"name":"broken","type":"webhook","data":"not json"}
	]}`)
	assert.Equal(t, []string{"this-account"}, signozChannelsForTokens(body, []string{"tok-a"}))
	assert.Empty(t, signozChannelsForTokens(body, []string{"tok-c"}))
	assert.Empty(t, signozChannelsForTokens([]byte(`not json`), []string{"tok-a"}))
}

func TestParseSignozRuleList_V0145(t *testing.T) {
	body, err := os.ReadFile("testdata/signoz_v0145_rules.json")
	require.NoError(t, err)
	rules, err := parseSignozRuleList(body)
	require.NoError(t, err)
	require.Len(t, rules, 5)

	byName := map[string]ExternalAlertRule{}
	for _, r := range rules {
		ext, ok := r.external()
		require.True(t, ok)
		byName[ext.Name] = ext
	}

	mem := byName["nbtest demo pod memory high"]
	assert.Equal(t, "01a13ef7-e690-7691-b987-4dbb45e45058", mem.ExternalRuleId)
	assert.Equal(t, "metric", mem.AlertType)
	assert.Equal(t, "critical", mem.Severity)
	assert.True(t, mem.Enabled)
	assert.Contains(t, mem.Query, `"k8s.pod.memory.working_set"`)
	assert.Equal(t, "", mem.Duration)
	assert.Equal(t, "promql_rule", mem.ProviderConfig["rule_type"])

	wrapped := byName["nbtest wrapped up==0"]
	assert.Equal(t, `max by ("k8s.pod.name") ({"k8s.container.restarts", "k8s.namespace.name"="demo"}) > 100`, wrapped.Query,
		"the Prometheus-semantics wrapper Nudgebee adds is removed on read")
	assert.Equal(t, "2m0s", wrapped.Duration)

	logs := byName["nbtest log errors"]
	assert.Equal(t, "log", logs.AlertType)
	assert.Equal(t, `k8s.namespace.name = 'demo' AND body CONTAINS 'error'`, logs.Query)
}

func TestParseSignozRuleList_LegacyShape(t *testing.T) {
	body := []byte(`{"status":"success","data":{"rules":[
		{"id":7,"alert":"legacy","alertType":"METRIC_BASED_ALERT","ruleType":"promql_rule","disabled":true,
		 "labels":{"severity":"warning"},"evalWindow":"5m0s",
		 "condition":{"compositeQuery":{"queryType":"promql","promQueries":{"A":{"query":"up == 0"}}},"op":"1","target":0,"matchType":"1"}},
		{"id":"", "alert":"no id"}
	]}}`)
	rules, err := parseSignozRuleList(body)
	require.NoError(t, err)
	require.Len(t, rules, 2)

	ext, ok := rules[0].external()
	require.True(t, ok)
	assert.Equal(t, "7", ext.ExternalRuleId)
	assert.Equal(t, "up == 0", ext.Query)
	assert.False(t, ext.Enabled)

	_, ok = rules[1].external()
	assert.False(t, ok)
}

func TestParseSignozRuleList_EmptyAndBareArray(t *testing.T) {
	rules, err := parseSignozRuleList([]byte(`{"status":"success","data":{"rules":[]}}`))
	require.NoError(t, err)
	assert.Empty(t, rules)

	rules, err = parseSignozRuleList([]byte(`{"status":"success","data":[{"id":"a","alert":"b"}]}`))
	require.NoError(t, err)
	assert.Len(t, rules, 1)
}

func TestSignozAlertRuleSourceIsListable(t *testing.T) {
	assert.True(t, SupportsListing("signoz", "user"))
	assert.True(t, SupportsGet("signoz", "user"))
}

// The rule shape of current releases (schemaVersion v2alpha1): op/target live
// on each named threshold, and the window under evaluation.spec.
func TestSignozRuleExternal_V2alpha1Thresholds(t *testing.T) {
	body := []byte(`{"status":"success","data":{"rules":[
		{"id":"01a162a1-b70c","alert":"InventoryLatencySLOBurn-Critical","alertType":"TRACES_BASED_ALERT",
		 "ruleType":"threshold_rule","schemaVersion":"v2alpha1","version":"v5","state":"firing",
		 "labels":{"service":"inventory-service"},
		 "evaluation":{"kind":"rolling","spec":{"evalWindow":"10m0s","frequency":"1m0s"}},
		 "condition":{"selectedQueryName":"A","compositeQuery":{"queryType":"builder","unit":"ns","queries":[
		   {"type":"builder_query","spec":{"name":"A","signal":"traces",
		    "aggregations":[{"expression":"p95(duration_nano)"}],
		    "groupBy":[{"name":"service.name"}],
		    "filter":{"expression":"service.name = 'inventory-service'"}}}]},
		  "thresholds":{"kind":"basic","spec":[
		    {"name":"warning","target":500000000,"matchType":"at_least_once","op":"above"},
		    {"name":"critical","target":1000000000,"matchType":"all_the_times","op":"above","targetUnit":"ns"}]}}},
		{"id":"f1","alert":"error ratio","alertType":"TRACES_BASED_ALERT","schemaVersion":"v2alpha1",
		 "condition":{"selectedQueryName":"F1","compositeQuery":{"queryType":"builder","queries":[
		   {"type":"builder_query","spec":{"name":"A","signal":"traces","aggregations":[{"expression":"count()"}],"filter":{"expression":"has_error = true"}}},
		   {"type":"builder_query","spec":{"name":"B","signal":"traces","aggregations":[{"expression":"count()"}]}},
		   {"type":"builder_formula","spec":{"name":"F1","expression":"A / B * 100"}}]},
		  "thresholds":{"kind":"basic","spec":[{"name":"warning","target":5,"matchType":"at_least_once","op":"above"}]}}},
		{"id":"m1","alert":"pod memory","alertType":"METRIC_BASED_ALERT","schemaVersion":"v2alpha1",
		 "condition":{"selectedQueryName":"A","compositeQuery":{"queryType":"builder","queries":[
		   {"type":"builder_query","spec":{"name":"A","signal":"metrics",
		    "aggregations":[{"metricName":"k8s.pod.memory.working_set","timeAggregation":"avg","spaceAggregation":"max"},
		                    {"metricName":"k8s.pod.restarts","spaceAggregation":"sum"}]}}]},
		  "thresholds":{"kind":"basic","spec":[{"name":"critical","target":0.9,"matchType":"at_least_once","op":"above"}]}}}
	]}}`)
	rules, err := parseSignozRuleList(body)
	require.NoError(t, err)
	require.Len(t, rules, 3)

	slo, ok := rules[0].external()
	require.True(t, ok)
	assert.Equal(t, "metric", slo.AlertType, "event_rules.alert_type holds only log and metric")
	assert.Equal(t, "service.name = 'inventory-service'", slo.Query, "a builder rule keeps its filter as the query, as before")
	assert.Equal(t, "critical", slo.Severity, "no severity label: the critical threshold names it")
	assert.Equal(t, "10m0s", slo.Duration, "critical holds all_the_times over the evaluation window")
	pc := slo.ProviderConfig
	assert.Equal(t, "above", pc["op"])
	assert.Equal(t, float64(1000000000), pc["target"])
	assert.Equal(t, "all_the_times", pc["match_type"])
	assert.Equal(t, "10m0s", pc["eval_window"])
	assert.Equal(t, "1m0s", pc["frequency"])
	assert.Equal(t, "v2alpha1", pc["schema_version"])
	assert.Equal(t, "ns", pc["unit"])
	assert.Equal(t, []map[string]any{
		{"name": "warning", "target": float64(500000000), "op": "above", "match_type": "at_least_once"},
		{"name": "critical", "target": float64(1000000000), "op": "above", "match_type": "all_the_times", "target_unit": "ns"},
	}, pc["thresholds"])
	assert.Equal(t, map[string]any{
		"signal":       "traces",
		"aggregations": []string{"p95(duration_nano)"},
		"group_by":     []string{"service.name"},
		"filter":       "service.name = 'inventory-service'",
	}, pc["builder_query"])

	ratio, ok := rules[1].external()
	require.True(t, ok)
	assert.Equal(t, "", ratio.Query, "a formula is not a query; A / B must not be read as PromQL metric names")
	assert.Equal(t, "warning", ratio.Severity)
	assert.Equal(t, map[string]any{"formula": "A / B * 100"}, ratio.ProviderConfig["builder_query"])
	assert.Equal(t, float64(5), ratio.ProviderConfig["target"])

	mem, ok := rules[2].external()
	require.True(t, ok)
	assert.Equal(t, map[string]any{
		"signal":       "metrics",
		"aggregations": []string{"max(avg(k8s.pod.memory.working_set))", "sum(k8s.pod.restarts)"},
	}, mem.ProviderConfig["builder_query"])
}

// The list a real v0.148.1 returns for three v2alpha1 rules created through its
// API: a traces p95 rule with warning and critical, a PromQL rule and a logs
// count rule.
func TestParseSignozRuleList_V0148(t *testing.T) {
	body, err := os.ReadFile("testdata/signoz_v0148_rules.json")
	require.NoError(t, err)
	rules, err := parseSignozRuleList(body)
	require.NoError(t, err)
	require.Len(t, rules, 3)

	byName := map[string]ExternalAlertRule{}
	for _, r := range rules {
		ext, ok := r.external()
		require.True(t, ok)
		byName[ext.Name] = ext
	}

	lat := byName["NB InventoryLatency-Critical"]
	assert.Equal(t, "metric", lat.AlertType)
	assert.Equal(t, "critical", lat.Severity)
	assert.Equal(t, "10m", lat.Duration)
	assert.Equal(t, "above", lat.ProviderConfig["op"])
	assert.Equal(t, float64(1000000000), lat.ProviderConfig["target"])
	assert.Len(t, lat.ProviderConfig["thresholds"], 2)
	assert.Equal(t, []string{"p95(duration_nano)"}, lat.ProviderConfig["builder_query"].(map[string]any)["aggregations"])

	prom := byName["NB PodRestarts PromQL"]
	assert.Equal(t, `sum by ("k8s.pod.name") ({"k8s.container.restarts"})`, prom.Query)
	assert.Equal(t, float64(5), prom.ProviderConfig["target"])
	assert.Nil(t, prom.ProviderConfig["builder_query"])

	logs := byName["NB Error Logs"]
	assert.Equal(t, "log", logs.AlertType)
	assert.Equal(t, "warning", logs.Severity)
	assert.Equal(t, "severity_text = 'ERROR'", logs.Query)
	assert.Equal(t, float64(10), logs.ProviderConfig["target"])
}
