package agents

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewDashboardBuilderAgentProviderGate pins the allowlist: the backends
// api-server queries as PromQL are accepted, and every other one — including a
// backend nobody has listed yet — is refused before the LLM runs.
func TestNewDashboardBuilderAgentProviderGate(t *testing.T) {
	for _, provider := range []string{"prometheus", "victoria_metrics", "victoria-metrics", "chronosphere", "cubeapm", "openobserve", "", "Prometheus"} {
		t.Run("accepts "+provider, func(t *testing.T) {
			agent, err := newDashboardBuilderAgent("acct", services_server.ObservabilityProvider{Provider: provider})
			require.NoError(t, err)
			assert.Equal(t, DashboardBuilderAgentName, agent.GetName())
			assert.Equal(t, core.AgentPlannerTypeCustom, agent.GetPlannerType())
			assert.Equal(t, dashboardWriterAgentName, agent.writer.GetName())
		})
	}
	for _, provider := range []string{"ES", "elasticsearch", "opensearch", "datadog", "aws", "gcp", "azure", "newrelic", "NewRelic", "dynatrace", "solarwinds", "splunk_enterprise", "some-new-backend"} {
		t.Run("refuses "+provider, func(t *testing.T) {
			_, err := newDashboardBuilderAgent("acct", services_server.ObservabilityProvider{Provider: provider})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Prometheus-compatible")
			assert.Contains(t, err.Error(), provider)
		})
	}
}

func runDashboardBuilder(t *testing.T, writerAnswer string, writerErr error) core.NBAgentResponse {
	t.Helper()
	agent, err := newDashboardBuilderAgent("acct-1", services_server.ObservabilityProvider{Provider: "prometheus"})
	require.NoError(t, err)
	var gotCommand string
	agent.executor = func(toolCtx toolcore.NbToolContext, writer core.NBAgent, req toolcore.NBToolCallRequest) (core.NBAgentResponse, error) {
		assert.Equal(t, dashboardWriterAgentName, writer.GetName())
		assert.Equal(t, string(core.KnowledgeDisabled), toolCtx.KnowledgePolicy, "the writer must not get search_skills/load_skills")
		assert.True(t, toolCtx.KnowledgePolicyResolved)
		gotCommand = req.Command
		if writerErr != nil {
			return core.NBAgentResponse{}, writerErr
		}
		return core.NBAgentResponse{Response: []string{writerAnswer}}, nil
	}
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct-1"})
	resp, err := agent.Execute(ctx, core.NBAgentRequest{Query: "cluster health", AccountId: "acct-1"})
	require.NoError(t, err, "Execute reports failures in the response, never as an error")
	assert.Contains(t, gotCommand, "Design a monitoring dashboard")
	assert.True(t, strings.HasSuffix(gotCommand, "Dashboard description: cluster health"), gotCommand)
	return resp
}

func decodeDraft(t *testing.T, resp core.NBAgentResponse) generatedDashboard {
	t.Helper()
	require.Equal(t, core.ConversationStatusCompleted, resp.Status, "response: %v", resp.Response)
	require.Len(t, resp.Response, 1)
	var draft generatedDashboard
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &draft))
	return draft
}

func TestDashboardBuilderExecuteNormalisesTheDraft(t *testing.T) {
	answer := "```json\n" + `{
	  "title": "Cluster health",
	  "description": "Headline numbers then trends.",
	  "panels": [
	    {"title": "Ready nodes", "type": "stat", "unit": "nodes",
	     "targets": [{"expr": "sum(kube_node_status_condition{__CLUSTER__ condition=\"Ready\", status=\"true\"})"}]},
	    {"title": "CPU by namespace", "type": "line", "width": 20,
	     "targets": [{"expr": "sum by (namespace) (rate(container_cpu_usage_seconds_total{__CLUSTER__}[5m]))", "legend_format": "{{namespace}}"},
	                 {"expr": "sum(machine_cpu_cores{__CLUSTER__})"}]},
	    {"title": "Notes", "type": "text", "content": "Read me first."},
	    {"title": "Broken", "type": "timeseries", "targets": [{"expr": "sum(rate(foo[5m])"}]},
	    {"title": "Heat", "type": "heatmap", "targets": [{"expr": "up"}]}
	  ]
	}` + "\n```"

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Equal(t, "Cluster health", draft.Title)
	assert.Equal(t, "Headline numbers then trends.", draft.Description)
	require.Len(t, draft.Definition.Panels, 3)

	stat := draft.Definition.Panels[0]
	assert.Equal(t, 1, stat.Id)
	assert.Equal(t, "stat", stat.Type)
	assert.Equal(t, "metrics", stat.Datasource)
	assert.Equal(t, 3, stat.GridPos.W, "stat defaults to a quarter-row tile")
	assert.Equal(t, defaultPanelHeight, stat.GridPos.H)
	assert.Equal(t, "nodes", stat.Unit)
	require.Len(t, stat.Targets, 1)
	assert.Equal(t, "A", stat.Targets[0].RefId)

	chart := draft.Definition.Panels[1]
	assert.Equal(t, 2, chart.Id)
	assert.Equal(t, "timeseries", chart.Type, "'line' folds to timeseries")
	assert.Equal(t, 12, chart.GridPos.W, "width is clamped to the 12-column grid")
	require.Len(t, chart.Targets, 2)
	assert.Equal(t, []string{"A", "B"}, []string{chart.Targets[0].RefId, chart.Targets[1].RefId})
	assert.Equal(t, "{{namespace}}", chart.Targets[0].LegendFormat)

	text := draft.Definition.Panels[2]
	assert.Equal(t, 3, text.Id)
	assert.Equal(t, "text", text.Type)
	assert.Equal(t, "Read me first.", text.Content)
	assert.Equal(t, 12, text.GridPos.W)
	assert.Empty(t, text.Targets)

	warnings := strings.Join(draft.Warnings, "\n")
	assert.Contains(t, warnings, `"Broken": dropped — dropped a query that does not parse`)
	assert.Contains(t, warnings, `"Heat": dropped — unsupported panel type "heatmap"`)
}

func TestDashboardBuilderAcceptsPanelsUnderDefinition(t *testing.T) {
	answer := `{"title": "T", "definition": {"panels": [{"title": "Up", "type": "stat", "grid_pos": {"w": 4, "h": 5}, "targets": [{"expr": "sum(up{__CLUSTER__})"}]}]}}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 1)
	assert.Equal(t, 4, draft.Definition.Panels[0].GridPos.W)
	assert.Equal(t, 5, draft.Definition.Panels[0].GridPos.H)
	assert.Empty(t, draft.Warnings)
}

func TestDashboardBuilderKeepsAPanelWhenOnlySomeQueriesFail(t *testing.T) {
	answer := `{"title": "T", "panels": [{"title": "Mixed", "targets": [{"expr": "up{__CLUSTER__}"}, {"expr": "up; down"}, {"expr": ""}]}]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 1)
	panel := draft.Definition.Panels[0]
	assert.Equal(t, "timeseries", panel.Type, "a missing type defaults to timeseries")
	require.Len(t, panel.Targets, 1)
	assert.Equal(t, "topk(10, up{__CLUSTER__})", panel.Targets[0].Expr, "a bare selector on a chart is capped")
	require.Len(t, draft.Warnings, 1)
	assert.Contains(t, draft.Warnings[0], "one query per target")
	assert.Contains(t, draft.Warnings[0], "top 10 series")
}

func TestDashboardBuilderCapsPanelsAndQueries(t *testing.T) {
	targets := make([]string, 0, maxTargetsPerPanel+2)
	for i := 0; i < maxTargetsPerPanel+2; i++ {
		targets = append(targets, fmt.Sprintf(`{"expr": "up{__CLUSTER__ job=\"j%d\"}"}`, i))
	}
	panels := make([]string, 0, maxGeneratedPanels+3)
	for i := 0; i < maxGeneratedPanels+3; i++ {
		panels = append(panels, fmt.Sprintf(`{"title": "P%d", "targets": [%s]}`, i, strings.Join(targets, ",")))
	}
	answer := `{"title": "Big", "panels": [` + strings.Join(panels, ",") + `]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, maxGeneratedPanels)
	assert.Len(t, draft.Definition.Panels[0].Targets, maxTargetsPerPanel)
	assert.Contains(t, strings.Join(draft.Warnings, "\n"), "3 more were left out")
}

func TestDashboardBuilderFailsWhenNothingIsUsable(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  string
		err     error
		message string
	}{
		"writer error":     {err: fmt.Errorf("model timeout"), message: "dashboard generation: model timeout"},
		"empty answer":     {answer: "  ", message: "empty response"},
		"prose answer":     {answer: "I could not find any metrics for that.", message: "the answer was not a dashboard"},
		"no panels":        {answer: `{"title": "Empty", "panels": []}`, message: "the answer contained no panels"},
		"no panels, why":   {answer: `{"title": "Logs", "description": "No metric holds log lines; logs panels are not generated.", "panels": []}`, message: "no usable panels — No metric holds log lines"},
		"every panel bad":  {answer: `{"title": "Bad", "panels": [{"title": "X", "targets": [{"expr": "rate(("}]}]}`, message: `"X": dropped`},
		"text without any": {answer: `{"title": "T", "panels": [{"title": "Notes", "type": "text"}]}`, message: "text panel had no content"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := runDashboardBuilder(t, tc.answer, tc.err)
			assert.Equal(t, core.ConversationStatusFailed, resp.Status)
			require.Len(t, resp.Response, 1)
			assert.Contains(t, resp.Response[0], tc.message)
		})
	}
}

func TestDashboardBuilderDefaultsMissingTitles(t *testing.T) {
	answer := `{"panels": [{"type": "gauge", "targets": [{"expr": "avg(up{__CLUSTER__})"}]}]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Equal(t, "Generated dashboard", draft.Title)
	require.Len(t, draft.Definition.Panels, 1)
	assert.Equal(t, "Panel 1", draft.Definition.Panels[0].Title)
	assert.Equal(t, 3, draft.Definition.Panels[0].GridPos.W)
}

func TestDashboardWriterPrompt(t *testing.T) {
	writer := &dashboardWriterAgent{accountId: "acct"}
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct"})
	prompt := writer.GetSystemPrompt(ctx, core.NBAgentRequest{AccountId: "acct"})

	all := strings.Join(append(append([]string{prompt.Role, prompt.OutputFormat}, prompt.Instructions...), prompt.Constraints...), "\n")
	assert.NotContains(t, all, "TODO")
	assert.Contains(t, all, "__CLUSTER__")
	assert.Contains(t, all, "FUNCTION RESTRICTION")
	assert.Contains(t, all, "NEVER invent a metric name")
	assert.Equal(t, core.AgentPlannerTypeReAct, writer.GetPlannerType())
	assert.False(t, writer.CritiqueEnabled())
	assert.Equal(t, 8, writer.GetMaxIterations())
	assert.True(t, writer.OptOutDefaultTools(), "no shell_execute: with a shell the writer investigated instead of designing")
	assert.Equal(t, core.AgentKnowledgeDisabled, writer.GetKnowledgeMode())

	// Every example answer must itself survive the normaliser untouched: the
	// prompt teaches the shape the wrapper accepts.
	for _, ex := range dashboardWriterExamples() {
		draft, err := normaliseGeneratedDashboard(ex.Answer)
		require.NoError(t, err, "example %q", ex.Question)
		assert.Empty(t, draft.Warnings, "example %q", ex.Question)
		assert.NotEmpty(t, draft.Definition.Panels)
	}
}

// fakeDiscoveryTool answers every call with a fixed text.
type fakeDiscoveryTool struct {
	toolcore.NBTool
	output string
}

func (f fakeDiscoveryTool) Call(toolcore.NbToolContext, toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	return toolcore.NBToolResponse{Data: f.output}, nil
}

// The cap has to be on the tool result: react_4, the default engine, never calls
// an agent's UpdateToolResponseForPlanner, so a cap there only held on react_3.
func TestDashboardWriterCapsDiscoveryOutput(t *testing.T) {
	long := capDiscovery(fakeDiscoveryTool{output: strings.Repeat("x", 10000)})
	out, err := long.Call(toolcore.NbToolContext{}, toolcore.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Less(t, len(out.Data), 10000)
	assert.Contains(t, out.Data, "truncated")

	short := capDiscovery(fakeDiscoveryTool{output: "short"})
	out, err = short.Call(toolcore.NbToolContext{}, toolcore.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Equal(t, "short", out.Data)

	writer := &dashboardWriterAgent{accountId: "acct", discoveryProvider: "victoriametrics"}
	for _, tool := range writer.GetSupportedTools(nil) {
		capped, ok := tool.(tools.CappedOutputTool)
		require.True(t, ok, "%s must be capped", tool.Name())
		switch inner := capped.NBTool.(type) {
		case tools.MetricsListTool:
			assert.Equal(t, "victoriametrics", inner.Provider, "reuses the provider the builder resolved")
		case tools.ListMetricsLabelsTool:
			assert.Equal(t, "victoriametrics", inner.Provider, "reuses the provider the builder resolved")
		default:
			t.Fatalf("unexpected tool %T", inner)
		}
	}
}

// The builder runs the writer; it calls no tools itself, and answering with the
// writer's would resolve the account's provider again for nothing.
func TestDashboardBuilderHasNoToolsOfItsOwn(t *testing.T) {
	builder, err := newDashboardBuilderAgent("acct", services_server.ObservabilityProvider{Provider: "prometheus"})
	require.NoError(t, err)
	assert.Empty(t, builder.GetSupportedTools(nil))
}

// A range vector parses, and the browser's instant check reads its matrix as
// data, but every panel query fails on it once the chart runs a range query.
func TestCheckGeneratedPromQLRequiresAnInstantVector(t *testing.T) {
	for _, expr := range []string{`up{__CLUSTER__}[5m]`, `rate(x{__CLUSTER__}[5m])[30m:1m]`} {
		err := checkGeneratedPromQL(expr)
		require.Error(t, err, expr)
		assert.Contains(t, err.Error(), "range vector", expr)
	}
	for _, expr := range []string{`sum(rate(x{__CLUSTER__}[5m]))`, `scalar(sum(up))`, `42`, `max_over_time(rate(x[5m])[30m:1m])`} {
		assert.NoError(t, checkGeneratedPromQL(expr), expr)
	}
}

// A strict decode used to fail on one mistyped field, after which the generic JSON
// fallback took the first inner object — a panel — as the whole dashboard, losing
// every other panel with no warning.
func TestDashboardBuilderToleratesMistypedFields(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "A", "type": "stat", "width": "3", "height": 4.6, "targets": [{"expr": "sum(up{__CLUSTER__})"}]},
	  {"title": "B", "type": "timeseries", "width": 6, "targets": ["sum(rate(container_cpu_usage_seconds_total{__CLUSTER__}[5m]))"]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Equal(t, "T", draft.Title)
	require.Len(t, draft.Definition.Panels, 2)
	assert.Equal(t, 3, draft.Definition.Panels[0].GridPos.W)
	assert.Equal(t, 5, draft.Definition.Panels[0].GridPos.H)
	require.Len(t, draft.Definition.Panels[1].Targets, 1, "a bare query string is a target")
	assert.Empty(t, draft.Warnings)
}

func TestDashboardBuilderNeverTakesAPanelForTheDashboard(t *testing.T) {
	// Prose around the JSON pushes decoding onto the fallback path.
	answer := `Here you go: {"title": "Outer", "panels": [{"title": "Inner", "width": "wide", "targets": [{"expr": "up{__CLUSTER__}"}]}]} hope it helps`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Equal(t, "Outer", draft.Title)
	require.Len(t, draft.Definition.Panels, 1)
	assert.Equal(t, "Inner", draft.Definition.Panels[0].Title)
	assert.Equal(t, 6, draft.Definition.Panels[0].GridPos.W, "an unreadable width falls back to the type default")

	resp := runDashboardBuilder(t, `{"title": "Just a panel", "type": "stat", "targets": [{"expr": "up"}]}`, nil)
	assert.Equal(t, core.ConversationStatusFailed, resp.Status, "a lone panel is not a dashboard")
}

func TestDashboardBuilderCleansUnitsAndHeights(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "A", "unit": "requests per second", "height": 400, "targets": [{"expr": "up{__CLUSTER__}"}]},
	  {"title": "B", "unit": "µs µs µs µs µs µs", "height": 1, "targets": [{"expr": "up{__CLUSTER__}"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 2)
	assert.Equal(t, "requests per sec", draft.Definition.Panels[0].Unit)
	assert.Equal(t, maxPanelHeight, draft.Definition.Panels[0].GridPos.H)
	assert.Equal(t, "µs µs µs µs µs µ", draft.Definition.Panels[1].Unit, "cut by characters, never mid-rune, with no marker")
	assert.Equal(t, minPanelHeight, draft.Definition.Panels[1].GridPos.H)
}

// A live run on dev put a comma after __CLUSTER__ in every query; each failed to
// parse and the dashboard was lost. The relay supplies its own comma.
func TestDashboardBuilderDropsCommaAfterClusterPlaceholder(t *testing.T) {
	answer := `{"title": "Disk", "variables": [
	  {"name": "node", "type": "query", "query": "node_filesystem_size_bytes{__CLUSTER__,}", "label_key": "instance"}
	], "panels": [
	  {"title": "Free", "type": "stat", "targets": [{"expr": "sum(node_filesystem_avail_bytes{__CLUSTER__, mountpoint=\"/\", instance=~\"$node\"})"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 1)
	assert.Equal(t, `sum(node_filesystem_avail_bytes{__CLUSTER__ mountpoint="/", instance=~"$node"})`, draft.Definition.Panels[0].Targets[0].Expr)
	require.Len(t, draft.Definition.Variables, 1)
	assert.Equal(t, `node_filesystem_size_bytes{__CLUSTER__ }`, draft.Definition.Variables[0].Query)
	assert.Empty(t, draft.Warnings)
}

// The first live run on dev charted CPU by (namespace, pod): 593 series on a panel
// that draws 20. Chart queries that can fan out are capped; single-series shapes
// and stat panels are not touched.
func TestCapChartSeries(t *testing.T) {
	for expr, want := range map[string]string{
		`sum(rate(container_cpu_usage_seconds_total{image!=""}[5m])) by (namespace, pod)`: `topk(10, sum(rate(container_cpu_usage_seconds_total{image!=""}[5m])) by (namespace, pod))`,
		`rate(http_requests_total{__CLUSTER__}[5m])`:                                      `topk(10, rate(http_requests_total{__CLUSTER__}[5m]))`,
		`container_memory_working_set_bytes`:                                              `topk(10, container_memory_working_set_bytes)`,
		`(sum without (instance) (up))`:                                                   `topk(10, (sum without (instance) (up)))`,
		`sum(up)`:                                                                         `sum(up)`,
		`100 * sum(rate(a[5m])) / sum(b)`:                                                 `100 * sum(rate(a[5m])) / sum(b)`,
		`topk(5, sum by (pod) (up))`:                                                      `topk(5, sum by (pod) (up))`,
		`bottomk(3, up)`:                                                                  `bottomk(3, up)`,
		`vector(1) + 1`:                                                                   `vector(1) + 1`,
		`scalar(sum(up))`:                                                                 `scalar(sum(up))`,
		// One series out, though the top level is a function call.
		`histogram_quantile(0.99, sum by (le) (rate(x_bucket[5m])))`: `histogram_quantile(0.99, sum by (le) (rate(x_bucket[5m])))`,
		`round(sum(x))`:       `round(sum(x))`,
		`absent(up{job="a"})`: `absent(up{job="a"})`,
		// A handful of series: grouped only by labels with a fixed set of values.
		`count by (phase) (kube_pod_status_phase)`:                             `count by (phase) (kube_pod_status_phase)`,
		`sum by (condition) (kube_node_status_condition)`:                      `sum by (condition) (kube_node_status_condition)`,
		`sum by (status) (rate(http_requests_total[5m]))`:                      `topk(10, sum by (status) (rate(http_requests_total[5m])))`,
		`sum by (mode) (rate(node_cpu_seconds_total[5m])) / scalar(count(up))`: `sum by (mode) (rate(node_cpu_seconds_total[5m])) / scalar(count(up))`,
		`count by (namespace, phase) (kube_pod_status_phase)`:                  `topk(10, count by (namespace, phase) (kube_pod_status_phase))`,
		// Still one series per label value.
		`histogram_quantile(0.99, sum by (le, service) (rate(x_bucket[5m])))`: `topk(10, histogram_quantile(0.99, sum by (le, service) (rate(x_bucket[5m]))))`,
		`round(sum by (pod) (x))`:     `topk(10, round(sum by (pod) (x)))`,
		`sum(a) / on() group_right b`: `topk(10, sum(a) / on() group_right b)`,
	} {
		got, _ := capChartSeries(expr)
		assert.Equal(t, want, got, expr)
		require.NoError(t, checkGeneratedPromQL(got), "a capped query must still parse: %s", got)
	}
}

func TestDashboardBuilderCapsOnlyChartPanels(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "CPU by pod", "type": "timeseries", "targets": [{"expr": "sum(rate(container_cpu_usage_seconds_total[5m])) by (namespace, pod)"}]},
	  {"title": "Restarts", "type": "stat", "targets": [{"expr": "sum by (namespace) (kube_pod_container_status_restarts_total)"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 2)
	assert.True(t, strings.HasPrefix(draft.Definition.Panels[0].Targets[0].Expr, "topk(10, "))
	assert.Equal(t, "sum by (namespace) (kube_pod_container_status_restarts_total)", draft.Definition.Panels[1].Targets[0].Expr, "stat panels combine series themselves")
	require.Len(t, draft.Warnings, 1)
	assert.Contains(t, draft.Warnings[0], `"CPU by pod": limited a per-series query to the top 10 series at each point in time`)
}

// The executor renders every system prompt as a Go template and, on a render
// error, runs the agent with an EMPTY system prompt (agents/core/executor.go). The
// legend placeholders this prompt teaches ({{namespace}}) are template syntax, so
// the first live runs on dev had no instructions at all. Render it the same way.
func TestDashboardWriterPromptRendersAsTemplate(t *testing.T) {
	writer := &dashboardWriterAgent{accountId: "acct"}
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct"})
	req := core.NBAgentRequest{AccountId: "acct", Query: "cluster health"}
	for _, planner := range []core.AgentPlannerType{core.AgentPlannerTypeReAct, core.AgentPlannerTypeReAct3} {
		rendered, err := core.GetPromptTemplate(writer.GetSystemPrompt(ctx, req), req, planner).Format(map[string]any{"history": ""})
		require.NoError(t, err, "planner %s", planner)
		assert.Contains(t, rendered, "Design one monitoring dashboard", "planner %s: instructions must reach the model", planner)
		assert.Contains(t, rendered, `"legend_format": "{{namespace}}"`, "planner %s: placeholders reach the model literally", planner)
		assert.NotContains(t, rendered, `{{"{{"}}`, "planner %s: escape syntax must not leak", planner)
	}
}

// Pie and histogram are dashboard panel types. A pie draws one slice per series,
// so it is capped like a chart; a histogram pools every series into one
// distribution, so it is not.
func TestDashboardBuilderPieAndHistogram(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "Share", "type": "donut", "targets": [{"expr": "sum by (namespace) (container_memory_working_set_bytes{__CLUSTER__})"}]},
	  {"title": "Spread", "type": "histogram", "targets": [{"expr": "sum by (pod) (rate(container_cpu_usage_seconds_total{__CLUSTER__}[5m]))"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 2)
	pie, hist := draft.Definition.Panels[0], draft.Definition.Panels[1]
	assert.Equal(t, "pie", pie.Type, "'donut' folds to pie")
	assert.Equal(t, "topk(10, sum by (namespace) (container_memory_working_set_bytes{__CLUSTER__}))", pie.Targets[0].Expr)
	assert.Equal(t, "histogram", hist.Type)
	assert.Equal(t, "sum by (pod) (rate(container_cpu_usage_seconds_total{__CLUSTER__}[5m]))", hist.Targets[0].Expr, "a histogram keeps every series")
	assert.Equal(t, 6, hist.GridPos.W)
	require.Len(t, draft.Warnings, 1)
	assert.Contains(t, draft.Warnings[0], `"Share": limited a per-series query`)
}

// A threshold step is kept only in a shape the page draws, and on a panel that
// draws it. Nothing is guessed: a step that cannot be read is dropped and named.
func TestDashboardBuilderThresholds(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "CPU", "type": "gauge", "targets": [{"expr": "avg(up{__CLUSTER__})"}], "thresholds": [
	    {"value": "80", "color": "Yellow"},
	    {"value": 90, "color": "red", "op": ">="},
	    {"value": 10, "color": "blue", "op": "<"},
	    {"value": 95, "color": "purple"},
	    {"value": 99, "color": "red", "op": "between"},
	    {"value": "high", "color": "red"},
	    {"value": 97, "color": "red", "for": 300}
	  ]},
	  {"title": "Lines", "type": "timeseries", "targets": [{"expr": "sum(up{__CLUSTER__})"}], "options": {"thresholds": [
	    {"value": 1, "color": "red", "for": "5m"},
	    {"value": 2, "color": "red", "for": 600},
	    {"value": 3, "color": "red", "for": 30},
	    {"value": 4, "color": "red", "for": 7200},
	    {"value": 5, "color": "red", "for": 90}
	  ]}},
	  {"title": "Bars", "type": "bar", "targets": [{"expr": "sum(up{__CLUSTER__})"}], "thresholds": [{"value": 1, "color": "red"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 3)
	gauge := draft.Definition.Panels[0]
	require.NotNil(t, gauge.Options)
	assert.Equal(t, []generatedThreshold{
		{Value: 80, Color: "amber"},
		{Value: 90, Color: "red"},
		{Value: 10, Color: "blue", Op: "lt"},
	}, gauge.Options.Thresholds, "aliases fold, gte is the stored default")

	lines := draft.Definition.Panels[1]
	require.NotNil(t, lines.Options, "thresholds under options are read too")
	assert.Equal(t, []generatedThreshold{
		{Value: 1, Color: "red", For: 300},
		{Value: 2, Color: "red", For: 600},
	}, lines.Options.Thresholds)

	assert.Nil(t, draft.Definition.Panels[2].Options)

	warnings := strings.Join(draft.Warnings, "\n")
	assert.Contains(t, warnings, `"CPU": dropped a threshold step with colour "purple"`)
	assert.Contains(t, warnings, `dropped a threshold step with comparison "between"`)
	assert.Contains(t, warnings, "dropped a threshold step with no numeric value")
	assert.Contains(t, warnings, "only a timeseries panel can hold a threshold over time")
	assert.Contains(t, warnings, `"Lines": dropped a threshold step whose hold is not whole minutes from 2 to 60`)
	assert.Equal(t, 1, strings.Count(warnings, "whose hold is not whole minutes"), "one note per reason, not per step")
	assert.Contains(t, warnings, `"Bars": dropped its thresholds — only stat, gauge and timeseries panels colour by threshold`)
}

func TestThresholdHoldSeconds(t *testing.T) {
	for raw, want := range map[any]int{nil: 0, "": 0, float64(0): 0, float64(120): 120, "300": 300, "10m": 600, "1h": 3600} {
		got, ok := thresholdHoldSeconds(raw)
		assert.True(t, ok, "%v", raw)
		assert.Equal(t, want, got, "%v", raw)
	}
	for _, raw := range []any{float64(60), float64(150), float64(3660), "90s", "2h", "soon", true, float64(120.5)} {
		_, ok := thresholdHoldSeconds(raw)
		assert.False(t, ok, "%v", raw)
	}
}

// Data links are stored only where the server stores them: on a timeseries
// panel, pointing inside the product.
func TestDashboardBuilderDataLinks(t *testing.T) {
	answer := `{"title": "T", "panels": [
	  {"title": "Lines", "type": "timeseries", "targets": [{"expr": "sum(up{__CLUSTER__})"}], "data_links": [
	    {"title": "Open cluster", "url": "/kubernetes/details/{{__account_id}}"},
	    {"title": "Off site", "url": "https://evil.example/x"},
	    {"title": "Protocol relative", "url": "//evil.example"},
	    {"title": "Backslash", "url": "/\\evil.example"},
	    {"title": "", "url": "/x"}
	  ]},
	  {"title": "Tile", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__})"}], "data_links": [{"title": "X", "url": "/x"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 2)
	require.NotNil(t, draft.Definition.Panels[0].Options)
	assert.Equal(t, []generatedDataLink{{Title: "Open cluster", Url: "/kubernetes/details/{{__account_id}}"}}, draft.Definition.Panels[0].Options.DataLinks)
	assert.Nil(t, draft.Definition.Panels[1].Options)

	warnings := strings.Join(draft.Warnings, "\n")
	assert.Equal(t, 4, strings.Count(warnings, "it needs a title and a path inside the product"))
	assert.Contains(t, warnings, `"Tile": dropped its data links — only a timeseries panel has points to click`)
}

// Variables become dropdowns. A panel query may use only declared ones, an
// equality matcher on one is turned into the regex match the page needs, and a
// variable nothing uses is dropped.
func TestDashboardBuilderVariables(t *testing.T) {
	answer := `{"title": "T",
	  "variables": [
	    {"name": "$namespace", "label": "Namespace", "query": "kube_pod_status_phase{__CLUSTER__}", "label_key": "namespace", "multi": "true"},
	    {"name": "pod", "type": "query", "query": "kube_pod_status_phase{__CLUSTER__ namespace=\"$namespace\"}", "label_key": "pod"},
	    {"name": "phase", "type": "custom", "values": "Running, Pending,,Running"},
	    {"name": "unused", "type": "custom", "values": ["a"]},
	    {"name": "bad-name", "type": "custom", "values": ["a"]},
	    {"name": "phase", "type": "custom", "values": ["b"]},
	    {"name": "table", "type": "nudgebee", "table": "events", "column": "name"},
	    {"name": "noquery", "type": "query", "label_key": "x"},
	    {"name": "broken", "type": "query", "query": "sum(", "label_key": "x"},
	    {"name": "orphan", "type": "query", "query": "up{__CLUSTER__ job=~\"$nope\"}", "label_key": "job"}
	  ],
	  "panels": [
	    {"title": "By namespace", "type": "stat", "targets": [
	      {"expr": "sum(kube_pod_status_phase{__CLUSTER__ namespace=\"$namespace\", phase!=\"${phase}\"})"},
	      {"expr": "sum(up{__CLUSTER__ job=~\"$job\"})"}
	    ]},
	    {"title": "By pod", "type": "stat", "targets": [{"expr": "sum(kube_pod_status_phase{__CLUSTER__ pod=~\"${pod:regex}\"})"}]},
	    {"title": "Window", "type": "stat", "targets": [{"expr": "sum(rate(up{__CLUSTER__ namespace=~\"$namespace\"}[$namespace]))"}]}
	  ]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 2, "a variable used as a range does not parse, so that panel is dropped")
	assert.Equal(t, `sum(kube_pod_status_phase{__CLUSTER__ namespace=~"$namespace", phase!~"${phase}"})`, draft.Definition.Panels[0].Targets[0].Expr)
	require.Len(t, draft.Definition.Panels[0].Targets, 1, "the query using an undeclared $job is dropped")
	assert.Equal(t, `sum(kube_pod_status_phase{__CLUSTER__ pod=~"${pod:regex}"})`, draft.Definition.Panels[1].Targets[0].Expr)

	assert.Equal(t, []generatedVariable{
		{Name: "namespace", Label: "Namespace", Type: "query", Query: "kube_pod_status_phase{__CLUSTER__}", LabelKey: "namespace", Multi: true},
		{Name: "pod", Type: "query", Query: `kube_pod_status_phase{__CLUSTER__ namespace=~"$namespace"}`, LabelKey: "pod"},
		{Name: "phase", Type: "custom", Values: []string{"Running", "Pending"}},
	}, draft.Definition.Variables)

	warnings := strings.Join(draft.Warnings, "\n")
	for _, want := range []string{
		"Variable $bad-name: dropped — a name is letters, digits and underscores",
		"Variable $phase: dropped — declared twice",
		`Variable $table: dropped — type "nudgebee" is not one a generated dashboard can use`,
		"Variable $noquery: dropped — a query variable needs a query and the label to list",
		"Variable $broken: dropped — its query does not parse",
		"Variable $orphan: dropped — its query uses $nope, which the dashboard does not declare",
		"Variable $unused: dropped — no panel uses it",
		`"By namespace": dropped a query that uses $job, which the dashboard does not declare`,
		`"Window": dropped — dropped a query that does not parse`,
	} {
		assert.Contains(t, warnings, want)
	}
}

func TestDashboardBuilderVariablesCapAndDefinitionShape(t *testing.T) {
	vars := make([]string, 0, maxGeneratedVariables+2)
	uses := make([]string, 0, maxGeneratedVariables+2)
	for i := 0; i < maxGeneratedVariables+2; i++ {
		vars = append(vars, fmt.Sprintf(`{"name": "v%d", "type": "custom", "values": ["a"]}`, i))
		uses = append(uses, fmt.Sprintf(`l%d=~\"$v%d\"`, i, i))
	}
	// Variables under definition, as the dashboard stores them, are read too.
	answer := `{"title": "T", "definition": {"variables": [` + strings.Join(vars[:maxGeneratedVariables], ",") + `], "panels": [` +
		`{"title": "P", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__ ` + strings.Join(uses[:maxGeneratedVariables], ", ") + `})"}]}]}}`
	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))
	assert.Len(t, draft.Definition.Variables, maxGeneratedVariables)
	assert.Empty(t, draft.Warnings)

	answer = `{"title": "T", "variables": [` + strings.Join(vars, ",") + `], "panels": [` +
		`{"title": "P", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__ ` + strings.Join(uses[:maxGeneratedVariables], ", ") + `})"}]}]}`
	draft = decodeDraft(t, runDashboardBuilder(t, answer, nil))
	assert.Len(t, draft.Definition.Variables, maxGeneratedVariables)
	assert.Contains(t, strings.Join(draft.Warnings, "\n"), "Kept the first 5 variables; 2 more were left out.")
}

// The optional fields are read element by element: a mistyped one costs that
// field, never the dashboard.
func TestDashboardBuilderToleratesMistypedOptionalFields(t *testing.T) {
	answer := `{"title": "T", "variables": "namespace", "panels": [
	  {"title": "A", "type": "stat", "thresholds": {"value": 1}, "data_links": "x", "options": 5, "targets": [{"expr": "sum(up{__CLUSTER__})"}]},
	  {"title": "B", "type": "stat", "thresholds": [{"value": 1, "color": 7}, {"value": 2, "color": "red"}], "targets": [{"expr": "sum(up{__CLUSTER__})"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Equal(t, "T", draft.Title)
	require.Len(t, draft.Definition.Panels, 2)
	assert.Nil(t, draft.Definition.Panels[0].Options)
	require.NotNil(t, draft.Definition.Panels[1].Options)
	assert.Equal(t, []generatedThreshold{{Value: 2, Color: "red"}}, draft.Definition.Panels[1].Options.Thresholds)
	assert.Empty(t, draft.Definition.Variables)
}

// The draft is read by the page's importer, which keeps `options` and
// `definition.variables` as written: pin the JSON names it reads.
func TestDashboardBuilderDraftJSONShape(t *testing.T) {
	answer := `{"title": "T", "variables": [{"name": "ns", "query": "up{__CLUSTER__}", "label_key": "namespace"}], "panels": [
	  {"title": "A", "type": "timeseries", "targets": [{"expr": "sum(up{__CLUSTER__ namespace=~\"$ns\"})"}],
	   "thresholds": [{"value": 90, "color": "red", "op": "gt", "for": 300}], "data_links": [{"title": "Go", "url": "/x"}]}
	]}`

	resp := runDashboardBuilder(t, answer, nil)
	require.Equal(t, core.ConversationStatusCompleted, resp.Status, resp.Response)
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &raw))
	definition := raw["definition"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"name": "ns", "type": "query", "query": "up{__CLUSTER__}", "label_key": "namespace"}}, definition["variables"])
	panel := definition["panels"].([]any)[0].(map[string]any)
	assert.Equal(t, map[string]any{
		"thresholds": []any{map[string]any{"value": float64(90), "color": "red", "op": "gt", "for": float64(300)}},
		"data_links": []any{map[string]any{"title": "Go", "url": "/x"}},
	}, panel["options"])
}

func TestCheckGeneratedPromQLReadsVariablesAsAll(t *testing.T) {
	for _, expr := range []string{`sum(up{__CLUSTER__ namespace=~"$namespace"})`, `sum(up{a=~"${a}", b!~"${b:pipe}"})`} {
		assert.NoError(t, checkGeneratedPromQL(expr), expr)
	}
	for _, expr := range []string{`rate(up[$window])`, `topk($n, up)`} {
		assert.Error(t, checkGeneratedPromQL(expr), expr)
	}
}

func TestRegexMatchVariables(t *testing.T) {
	declared := map[string]bool{"ns": true, "pod": true}
	for in, want := range map[string]string{
		`up{namespace="$ns"}`:              `up{namespace=~"$ns"}`,
		`up{namespace = "${ns}"}`:          `up{namespace =~ "${ns}"}`,
		`up{pod!="$pod"}`:                  `up{pod!~"$pod"}`,
		`up{namespace=~"$ns"}`:             `up{namespace=~"$ns"}`,
		`up{job="$other"}`:                 `up{job="$other"}`,
		`up{namespace="$ns", pod!="$pod"}`: `up{namespace=~"$ns", pod!~"$pod"}`,
	} {
		assert.Equal(t, want, regexMatchVariables(in, declared), in)
	}
}

// `$1` is label_replace's capture group, not a variable: a variable name never
// starts with a digit, and the page leaves `$1` alone too.
func TestDashboardBuilderKeepsCaptureGroupReferences(t *testing.T) {
	expr := `label_replace(up{__CLUSTER__}, "short", "$1", "pod", "(.*)-abc")`
	answer := `{"title": "T", "panels": [{"title": "P", "type": "stat", "targets": [{"expr": ` + strconvQuote(expr) + `}]}]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 1)
	assert.Equal(t, expr, draft.Definition.Panels[0].Targets[0].Expr)
	assert.Empty(t, draft.Warnings)
}

func TestDashboardBuilderDropsASelfReferencingVariable(t *testing.T) {
	answer := `{"title": "T", "variables": [{"name": "ns", "query": "up{__CLUSTER__ namespace=~\"$ns\"}", "label_key": "namespace"}],
	  "panels": [{"title": "P", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__})"}]}]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	assert.Empty(t, draft.Definition.Variables)
	assert.Contains(t, strings.Join(draft.Warnings, "\n"), "Variable $ns: dropped — its query uses $ns")
}

// A variable whose query uses a dropped one is dropped too, wherever it sits in
// the list, and so is a panel that filters on it.
func TestDashboardBuilderDropsVariablesStrandedByADroppedOne(t *testing.T) {
	for name, order := range map[string]string{
		"user before dropped": `{"name": "pod", "query": "up{__CLUSTER__ namespace=~\"$ns\"}", "label_key": "pod"},
		  {"name": "ns", "query": "up{__CLUSTER__ job=~\"$missing\"}", "label_key": "namespace"}`,
		"user after dropped": `{"name": "ns", "query": "up{__CLUSTER__ job=~\"$missing\"}", "label_key": "namespace"},
		  {"name": "pod", "query": "up{__CLUSTER__ namespace=~\"$ns\"}", "label_key": "pod"}`,
	} {
		t.Run(name, func(t *testing.T) {
			answer := `{"title": "T", "variables": [` + order + `],
			  "panels": [{"title": "Filtered", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__ pod=~\"$pod\"})"}]},
			             {"title": "Plain", "type": "stat", "targets": [{"expr": "sum(up{__CLUSTER__})"}]}]}`

			draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

			assert.Empty(t, draft.Definition.Variables)
			warnings := strings.Join(draft.Warnings, "\n")
			assert.Contains(t, warnings, "Variable $ns: dropped — its query uses $missing")
			assert.Contains(t, warnings, "Variable $pod: dropped — its query uses $ns")
			require.Len(t, draft.Definition.Panels, 1)
			assert.Equal(t, "Plain", draft.Definition.Panels[0].Title)
		})
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// #41919: "Running pods per node" grouped kube_pod_status_phase by instance,
// which on kube-state-metrics series is kube-state-metrics itself, so the
// panel showed one number for the whole cluster.
func TestGroupsKubeStateMetricsByInstance(t *testing.T) {
	flagged := []string{
		`topk(10, count by (instance) (kube_pod_status_phase{__CLUSTER__ phase="Running"}))`,
		`sum by (instance) (kube_pod_info{__CLUSTER__})`,
		`sum by (instance, namespace) (kube_pod_container_status_running{__CLUSTER__} == 1)`,
	}
	for _, expr := range flagged {
		assert.True(t, groupsKubeStateMetricsByInstance(expr), expr)
	}
	kept := []string{
		// The node comes from kube_pod_info.
		`sum by (node) ((kube_pod_status_phase{__CLUSTER__ phase="Running"} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})`,
		`sum by (node) ((kube_pod_container_status_running{__CLUSTER__} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})`,
		// On node-exporter and cAdvisor series, instance is the node.
		`sum by (instance) (rate(node_cpu_seconds_total{__CLUSTER__ mode!="idle"}[5m]))`,
		`topk(10, count by (instance) (container_cpu_usage_seconds_total{__CLUSTER__ container!=""}))`,
		// kubelet_ and kubernetes_ are not kube_: on kubelet series instance is the node.
		`sum by (instance) (kubelet_running_pods{__CLUSTER__})`,
		`count by (instance) (kubernetes_build_info{__CLUSTER__})`,
		// Mixed with node_* series, instance can be the node.
		`sum by (instance) (kube_node_status_capacity{__CLUSTER__} * on (instance) group_left node_load1{__CLUSTER__})`,
		`sum without (instance) (kube_pod_info{__CLUSTER__})`,
		`sum by (node, instance) (kube_pod_info{__CLUSTER__})`,
		`sum(kube_pod_status_phase{__CLUSTER__ phase="Running"})`,
	}
	for _, expr := range kept {
		assert.False(t, groupsKubeStateMetricsByInstance(expr), expr)
	}
}

func TestDashboardBuilderDropsKubeStateMetricsGroupedByInstance(t *testing.T) {
	answer := `{"title": "Node pressure", "panels": [
	  {"title": "Running Pods per Node", "type": "bar",
	   "targets": [{"expr": "topk(10, count by (instance) (kube_pod_status_phase{__CLUSTER__ phase=\"Running\"}))"}]},
	  {"title": "Pods per node", "type": "table",
	   "targets": [{"expr": "sum by (node) ((kube_pod_status_phase{__CLUSTER__ phase=\"Running\"} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})", "legend_format": "{{node}}"}]}
	]}`

	draft := decodeDraft(t, runDashboardBuilder(t, answer, nil))

	require.Len(t, draft.Definition.Panels, 1)
	kept := draft.Definition.Panels[0]
	assert.Equal(t, "Pods per node", kept.Title)
	assert.Equal(t, `sum by (node) ((kube_pod_status_phase{__CLUSTER__ phase="Running"} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})`, kept.Targets[0].Expr, "a table is not capped and the join is left as written")
	warnings := strings.Join(draft.Warnings, "\n")
	assert.Contains(t, warnings, `"Running Pods per Node": dropped — dropped a query that groups kube_* series by instance`)
}

func TestDashboardWriterPromptTeachesNodeCounts(t *testing.T) {
	writer := &dashboardWriterAgent{accountId: "acct"}
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct"})
	prompt := writer.GetSystemPrompt(ctx, core.NBAgentRequest{AccountId: "acct"})
	all := strings.Join(append(append([]string{}, prompt.Instructions...), prompt.Constraints...), "\n")

	// The old blanket rule sent kube_* metrics to instance. The same words stay
	// in the cAdvisor metrics' own usage notes, where instance is the node.
	assert.NotContains(t, strings.Join(prompt.Instructions, "\n"), "Use 'instance' label for node filtering")
	assert.Contains(t, all, "never group a `kube_*` metric by `instance`")
	assert.Contains(t, all, "group_left(node) kube_pod_info{__CLUSTER__}")
	assert.Contains(t, all, "`bar`: stacked bars over time")
	// Both join metrics are in the list the writer may use without discovery.
	assert.Contains(t, all, "- kube_pod_info (gauge)")
	assert.Contains(t, all, "- kube_pod_container_status_running (gauge)")
	assert.NotContains(t, all, "Value represents the phase numerically")
}
