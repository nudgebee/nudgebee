package agents

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/prometheus/prometheus/promql/parser"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

// DashboardBuilderAgentName backs the Dashboards page's "Generate with AI" option.
// It turns a description into a custom-dashboard draft in the same file shape the
// page's Import option reads; the page opens that draft in the editor unsaved, so
// nothing is stored until the user presses Save there.
const DashboardBuilderAgentName = "dashboard_builder"

// dashboardWriterAgentName is the ReAct agent that does the discovery and writing.
// DashboardBuilderAgent wraps it the way metricsQueryAgent wraps promql_query: the
// writer answers in JSON and the wrapper checks that answer in Go before it is
// handed to the page.
const dashboardWriterAgentName = "dashboard_writer"

const (
	// maxGeneratedPanels bounds one draft. Every panel is one query per render, so
	// a runaway answer would also be a slow dashboard.
	maxGeneratedPanels = 24
	// maxTargetsPerPanel matches the editor's practical limit: charts cap at 20
	// series, and more than a few queries on one panel is never what was asked.
	maxTargetsPerPanel = 5
	maxPanelUnitLength = 16
	defaultPanelHeight = 8
	// Height is in 30px grid rows; the server validates only width, so an
	// unclamped height is a 12,000px panel.
	minPanelHeight = 3
	maxPanelHeight = 24
	// maxChartSeries is the topk a per-series chart query is capped to. The panel
	// draws at most 20 series; on dev the writer's per-pod CPU chart returned 593.
	maxChartSeries = 10
	// maxGeneratedVariables bounds the dropdown row; each query variable is one
	// more request when the dashboard opens.
	maxGeneratedVariables = 5
	maxThresholdSteps     = 5
	maxDataLinks          = 3
	// A threshold hold is whole minutes from two to sixty, in seconds — the range
	// the panel editor offers (app panelThresholds.ts FOR_MIN/MAX_SECONDS).
	minThresholdHold = 120
	maxThresholdHold = 3600
)

// generatedPanelTypes are the dashboard panel types a generated draft may use.
// Mirrors api-server dashboard.Viz* (model.go); logs/traces/entity tables are out
// of scope for generation, so every non-text panel here is a metrics panel.
var generatedPanelTypes = map[string]bool{
	"timeseries": true,
	"stat":       true,
	"gauge":      true,
	"bar":        true,
	"pie":        true,
	"histogram":  true,
	"table":      true,
	"text":       true,
}

// panelTypeAliases folds names a model reaches for into the dashboard's own.
var panelTypeAliases = map[string]string{
	"line":         "timeseries",
	"graph":        "timeseries",
	"chart":        "timeseries",
	"singlestat":   "stat",
	"number":       "stat",
	"barchart":     "bar",
	"piechart":     "pie",
	"donut":        "pie",
	"doughnut":     "pie",
	"distribution": "histogram",
	"markdown":     "text",
}

// thresholdPanelTypes are the panels that colour by threshold: stat and gauge
// judge their one number, timeseries each line (app panelThresholds.ts
// hasThresholds). A step anywhere else is stored config nothing draws.
var thresholdPanelTypes = map[string]bool{"stat": true, "gauge": true, "timeseries": true}

var thresholdColorAliases = map[string]string{
	"red": "red", "amber": "amber", "green": "green", "blue": "blue",
	"yellow": "amber", "orange": "amber",
}

var thresholdOpAliases = map[string]string{
	"gte": "gte", "gt": "gt", "lte": "lte", "lt": "lt",
	">=": "gte", ">": "gt", "<=": "lte", "<": "lt",
}

// variableNamePattern is what the dashboard server accepts as a variable name
// (api-server dashboard/service.go).
var variableNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// variableTokenPattern matches a reference to a dashboard variable — `$name`,
// `${name}` or `${name:format}` — the token the page substitutes (app
// templating.ts TOKEN_RE). A name cannot start with a digit, so `$1` in
// label_replace's replacement stays a capture group, as it does on the page.
var variableTokenPattern = regexp.MustCompile(`\$\{([A-Za-z_]\w*)(?::[\w-]+)?\}|\$([A-Za-z_]\w*)`)

// clusterComma is a comma after the __CLUSTER__ placeholder. The relay replaces
// the placeholder with `cluster="…" , ` (comma included) or with nothing, so a
// comma written after it always leaves `, ,` or `{,` and the query cannot run.
// A live run on dev wrote `{__CLUSTER__, mountpoint="/"}` in every query and
// lost the whole dashboard to it.
var clusterComma = regexp.MustCompile(`__CLUSTER__\s*,\s*`)

// dropClusterComma removes that comma, leaving the space the prompt asks for.
func dropClusterComma(expr string) string {
	return clusterComma.ReplaceAllString(expr, "__CLUSTER__ ")
}

// variableEqualityMatcher finds `label="$var"` and `label!="$var"`. A variable
// is sent as a regex — `a|b` for two picks, `.*` for All — so as an equality
// matcher it matches nothing until exactly one value is picked.
var variableEqualityMatcher = regexp.MustCompile(`(!?)=(\s*"\$\{?)(\w+)`)

// DashboardBuilderAgent is a Custom agent: it runs the writer, then normalises and
// checks its answer. It is not registered in the agent catalogue — like
// metrics_query it is reached only through its own endpoint, which builds it per
// request after checking the account's metrics backend.
type DashboardBuilderAgent struct {
	accountId string
	provider  string
	writer    core.NBAgent
	executor  agentExecutorFunc
}

// NewDashboardBuilderAgent returns the builder for an account, or an error the
// endpoint shows as-is when the account's metrics backend does not speak PromQL.
func NewDashboardBuilderAgent(ctx *security.RequestContext, accountId string) (core.NBAgent, error) {
	provider, err := tools.GetMetricsProvider(accountId)
	if err != nil {
		return nil, fmt.Errorf("dashboard_builder: resolve metrics provider: %w", err)
	}
	return newDashboardBuilderAgent(accountId, provider)
}

func newDashboardBuilderAgent(accountId string, provider services_server.ObservabilityProvider) (*DashboardBuilderAgent, error) {
	providerName := strings.ToLower(strings.TrimSpace(provider.Provider))
	if !dashboardProviderSpeaksPromQL(providerName) {
		return nil, fmt.Errorf("AI dashboard generation currently supports Prometheus-compatible metrics backends only; this account's metrics come from %q", provider.Provider)
	}
	return &DashboardBuilderAgent{
		accountId: accountId,
		provider:  providerName,
		// The provider is already resolved; the writer's discovery tools reuse it
		// rather than asking the api-server again.
		writer: &dashboardWriterAgent{accountId: accountId, discoveryProvider: tools.MetricsDiscoveryProviderFor(provider)},
	}, nil
}

// dashboardProviderSpeaksPromQL is an allowlist: only the backends api-server
// runs a metrics query against as PromQL (observability/service.go's utilisation
// switch: prometheus, victoria_metrics, chronosphere, cubeapm, and openobserve,
// a PromQL subset whose gaps the browser's panel check catches), plus an
// unresolved provider, which falls back to the agent's Prometheus. Everything
// else — New Relic (NRQL), Dynatrace, SolarWinds, Splunk, Datadog,
// Elasticsearch, the cloud consoles, and any backend added later — is refused
// before the LLM runs, since the writer only writes PromQL.
func dashboardProviderSpeaksPromQL(provider string) bool {
	switch provider {
	case "", "prometheus", "victoria_metrics", "victoria-metrics", "victoriametrics", "chronosphere", "cubeapm", "openobserve":
		return true
	}
	return false
}

func (a *DashboardBuilderAgent) GetName() string { return DashboardBuilderAgentName }

func (a *DashboardBuilderAgent) GetNameAliases() []string { return []string{"Dashboard Builder"} }

func (a *DashboardBuilderAgent) GetDescription() string {
	return `Builds a custom dashboard draft (timeseries, stat, gauge, bar, pie, histogram, table and text panels, with thresholds, variable dropdowns and drill-down links where asked) from a natural-language description, using metric names that exist on the account. Generation only — it never saves the dashboard.`
}

func (a *DashboardBuilderAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	return core.NBAgentPrompt{Role: "an SRE expert that designs monitoring dashboards"}
}

// GetSupportedTools: the builder calls no tools itself; the writer it runs has
// its own. Answering with the writer's would resolve its provider for nothing.
func (a *DashboardBuilderAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	return []toolcore.NBTool{}
}

func (a *DashboardBuilderAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeCustom
}

// GetMemoryEnabled: a dashboard request is a one-off build, not a conversation
// worth mining for long-term memory.
func (a *DashboardBuilderAgent) GetMemoryEnabled() bool { return false }

func (a *DashboardBuilderAgent) Execute(ctx *security.RequestContext, query core.NBAgentRequest) (core.NBAgentResponse, error) {
	nbRequestContext := toolcore.NbToolContext{
		Ctx:                     ctx,
		AccountId:               a.accountId,
		ConversationId:          query.ConversationId,
		ParentAgentId:           nestedAgentParentID(query),
		MessageId:               query.MessageId,
		QueryContext:            query.QueryContext,
		QueryConfig:             query.QueryConfig,
		UserId:                  query.UserId,
		InheritSkillsFromAgents: append(query.InheritSkillsFromAgents, a.GetName()),
		OriginalQuery:           query.OriginalQuery,
		OriginalQueryFromUser:   query.OriginalQueryFromUser,
		SelectedSkillIds:        query.SelectedSkillIds,
		// Disabled outright, not inherited: the planner injects search_skills /
		// load_skills from the request's policy, and on dev the writer spent two
		// of its four minutes searching the knowledge base for "dashboard JSON".
		KnowledgePolicy:         string(core.KnowledgeDisabled),
		KnowledgePolicyResolved: true,
	}

	nbToolCallRequest := toolcore.NBToolCallRequest{
		Command:   dashboardWriterCommand(query.Query),
		Context:   query.QueryContext,
		Arguments: map[string]any{},
	}

	executor := a.executor
	if executor == nil {
		executor = core.ExecuteAgentToolCall
	}
	resp, err := executor(nbRequestContext, a.writer, nbToolCallRequest)
	if err != nil {
		return errorResponse(a.GetName(), fmt.Errorf("dashboard generation: %w", err)), nil
	}
	if len(resp.Response) == 0 {
		return errorResponse(a.GetName(), fmt.Errorf("dashboard generation: %s returned no answer", a.writer.GetName())), nil
	}

	draft, err := normaliseGeneratedDashboard(resp.Response[0])
	if err != nil {
		return errorResponse(a.GetName(), err), nil
	}

	data, err := common.MarshalJson(draft)
	if err != nil {
		return errorResponse(a.GetName(), fmt.Errorf("dashboard generation: marshal result: %w", err)), nil
	}

	return core.NBAgentResponse{
		AgentName: a.GetName(),
		Response:  []string{string(data)},
		Status:    core.ConversationStatusCompleted,
	}, nil
}

// dashboardWriterCommand frames the user's text as a design brief. Passed bare, a
// description such as "Kubernetes cluster health: CPU, memory, pod restarts" is
// indistinguishable from a question about the cluster, and the writer answered it
// as one.
func dashboardWriterCommand(description string) string {
	return "Design a monitoring dashboard for the following description and return only the dashboard JSON object. " +
		"Do not answer the description as a question about the current state of the system.\n\nDashboard description: " +
		strings.TrimSpace(description)
}

// generatedDashboard is the draft handed to the page. It is the dashboard file
// shape the page's Import option reads (`{title, description, definition:
// {panels}}`), plus the notes the normaliser made while checking it. The page
// applies the account scope; no panel here names an account.
type generatedDashboard struct {
	Title       string              `json:"title"`
	Description string              `json:"description,omitempty"`
	Definition  generatedDefinition `json:"definition"`
	// Warnings lists what the normaliser dropped or changed, for the page to show
	// next to the draft. Not part of the dashboard; the importer ignores it.
	Warnings []string `json:"warnings,omitempty"`
}

type generatedDefinition struct {
	Panels    []generatedPanel    `json:"panels"`
	Variables []generatedVariable `json:"variables,omitempty"`
}

type generatedPanel struct {
	Id          int                    `json:"id"`
	Title       string                 `json:"title"`
	Description string                 `json:"description,omitempty"`
	Type        string                 `json:"type"`
	Datasource  string                 `json:"datasource"`
	GridPos     generatedGridPos       `json:"grid_pos"`
	Targets     []generatedTarget      `json:"targets,omitempty"`
	Unit        string                 `json:"unit,omitempty"`
	Content     string                 `json:"content,omitempty"`
	Options     *generatedPanelOptions `json:"options,omitempty"`
}

// generatedPanelOptions is the subset of a panel's `options` a draft may carry,
// in the shape the dashboard stores (app api1/dashboards/types.ts).
type generatedPanelOptions struct {
	Thresholds []generatedThreshold `json:"thresholds,omitempty"`
	DataLinks  []generatedDataLink  `json:"data_links,omitempty"`
}

// generatedThreshold is one step: the panel takes Color when its value is on the
// Op side of Value. Op absent means gte; For (seconds) absent means the latest
// sample alone decides.
type generatedThreshold struct {
	Value float64 `json:"value"`
	Color string  `json:"color"`
	Op    string  `json:"op,omitempty"`
	For   int     `json:"for,omitempty"`
}

type generatedDataLink struct {
	Title string `json:"title"`
	Url   string `json:"url"`
}

// generatedVariable is one dashboard dropdown. Only the metrics kinds: a
// `query` variable lists LabelKey's values across what Query returns, a
// `custom` one offers Values. The `nudgebee` kind reads event tables the
// writer knows nothing about.
type generatedVariable struct {
	Name     string   `json:"name"`
	Label    string   `json:"label,omitempty"`
	Type     string   `json:"type"`
	Query    string   `json:"query,omitempty"`
	LabelKey string   `json:"label_key,omitempty"`
	Values   []string `json:"values,omitempty"`
	Multi    bool     `json:"multi,omitempty"`
}

type generatedGridPos struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

type generatedTarget struct {
	RefId        string `json:"ref_id"`
	Expr         string `json:"expr"`
	LegendFormat string `json:"legend_format,omitempty"`
}

// writerDashboard is what the writer is asked for. It accepts panels either at the
// top level or under definition, since both shapes appear in the examples a model
// has seen, and is lenient about a panel's width/height spelling.
//
// The optional fields added with the newer dashboard options (variables,
// thresholds, data links) are kept raw and read element by element: a strict
// decode failing on one of them would fail the whole answer, as a mistyped
// target once did.
type writerDashboard struct {
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Panels      []writerPanel   `json:"panels"`
	Variables   json.RawMessage `json:"variables"`
	Definition  struct {
		Panels    []writerPanel   `json:"panels"`
		Variables json.RawMessage `json:"variables"`
	} `json:"definition"`
}

type writerPanel struct {
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Type        string  `json:"type"`
	Unit        string  `json:"unit"`
	Content     string  `json:"content"`
	Width       flexInt `json:"width"`
	Height      flexInt `json:"height"`
	GridPos     struct {
		W flexInt `json:"w"`
		H flexInt `json:"h"`
	} `json:"grid_pos"`
	Targets []writerTarget `json:"targets"`
	// Thresholds and DataLinks are asked for at the panel's top level; Options
	// is where the dashboard stores them, and a model may write them there too.
	Thresholds json.RawMessage `json:"thresholds"`
	DataLinks  json.RawMessage `json:"data_links"`
	Options    json.RawMessage `json:"options"`
}

type writerThreshold struct {
	Value any    `json:"value"`
	Color string `json:"color"`
	Op    string `json:"op"`
	For   any    `json:"for"`
}

type writerDataLink struct {
	Title string `json:"title"`
	Url   string `json:"url"`
}

type writerVariable struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Query    string `json:"query"`
	LabelKey string `json:"label_key"`
	Values   any    `json:"values"`
	Multi    any    `json:"multi"`
}

func (d writerDashboard) variables() []writerVariable {
	if list := lenientList[writerVariable](d.Variables); len(list) > 0 {
		return list
	}
	return lenientList[writerVariable](d.Definition.Variables)
}

func (p writerPanel) options() (opts struct {
	Thresholds json.RawMessage `json:"thresholds"`
	DataLinks  json.RawMessage `json:"data_links"`
}) {
	_ = json.Unmarshal(p.Options, &opts) // anything that is not an object reads as no options
	return opts
}

func (p writerPanel) thresholds() []writerThreshold {
	if list := lenientList[writerThreshold](p.Thresholds); len(list) > 0 {
		return list
	}
	return lenientList[writerThreshold](p.options().Thresholds)
}

func (p writerPanel) dataLinks() []writerDataLink {
	if list := lenientList[writerDataLink](p.DataLinks); len(list) > 0 {
		return list
	}
	return lenientList[writerDataLink](p.options().DataLinks)
}

// lenientList decodes a JSON array element by element, skipping elements that do
// not decode; anything that is not an array reads as empty.
func lenientList[T any](raw json.RawMessage) []T {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := make([]T, 0, len(items))
	for _, item := range items {
		var v T
		if err := json.Unmarshal(item, &v); err == nil {
			out = append(out, v)
		}
	}
	return out
}

type writerTarget struct {
	Expr         string `json:"expr"`
	LegendFormat string `json:"legend_format"`
}

// UnmarshalJSON accepts a bare query string as well as {"expr": ...}. A strict
// decode failing on one panel would fail the whole answer.
func (t *writerTarget) UnmarshalJSON(data []byte) error {
	var expr string
	if err := json.Unmarshal(data, &expr); err == nil {
		t.Expr = expr
		return nil
	}
	type plain writerTarget
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("dashboard target: %w", err)
	}
	*t = writerTarget(p)
	return nil
}

// flexInt decodes a number, a fractional number or a numeric string, and treats
// anything else as unset. Models write "width": "6" and "width": 4.5; failing the
// decode for that would throw away an otherwise good dashboard.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	var n float64
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexInt(math.Round(n))
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err == nil {
		if v, perr := strconv.ParseFloat(strings.TrimSpace(str), 64); perr == nil {
			*f = flexInt(math.Round(v))
			return nil
		}
	}
	*f = 0
	return nil
}

// normaliseGeneratedDashboard turns the writer's answer into a draft the dashboard
// server will accept, dropping (with a warning) every panel it cannot vouch for.
//
// What it guarantees per kept panel: a known type, a title, a width of 1..12, and
// for a metrics panel at least one target whose PromQL parses. It does not run the
// queries — the page does that through the same request a panel renders with, so
// "returns data" is checked on the path that will actually draw the chart.
//
// It never returns a draft with zero panels and a nil error: an empty editor after
// a spinner gives the user nothing to act on.
func normaliseGeneratedDashboard(raw string) (generatedDashboard, error) {
	trimmed := stripQueryCodeFence(strings.TrimSpace(raw))
	if trimmed == "" {
		return generatedDashboard{}, fmt.Errorf("dashboard generation: empty response")
	}
	parsed, ok := decodeWriterDashboard(trimmed)
	if !ok {
		return generatedDashboard{}, fmt.Errorf("dashboard generation: the answer was not a dashboard (%s)", truncateString(trimmed, 200))
	}
	panels := parsed.panels()

	draft := generatedDashboard{
		Title:       strings.TrimSpace(parsed.Title),
		Description: strings.TrimSpace(parsed.Description),
		Definition:  generatedDefinition{Panels: []generatedPanel{}},
	}
	if draft.Title == "" {
		draft.Title = "Generated dashboard"
	}

	// Variables first: a panel query is checked against the names declared here.
	variables, variableWarnings := normaliseGeneratedVariables(parsed.variables())
	draft.Warnings = append(draft.Warnings, variableWarnings...)
	declared := map[string]bool{}
	for _, v := range variables {
		declared[v.Name] = true
	}

	for i, p := range panels {
		label := strings.TrimSpace(p.Title)
		if label == "" {
			label = fmt.Sprintf("panel %d", i+1)
		}
		if len(draft.Definition.Panels) == maxGeneratedPanels {
			draft.Warnings = append(draft.Warnings, fmt.Sprintf("Kept the first %d panels; %d more were left out.", maxGeneratedPanels, len(panels)-i))
			break
		}
		panel, warning := normaliseGeneratedPanel(p, len(draft.Definition.Panels)+1, declared)
		if warning != "" {
			draft.Warnings = append(draft.Warnings, fmt.Sprintf("%q: %s", label, warning))
		}
		if panel != nil {
			draft.Definition.Panels = append(draft.Definition.Panels, *panel)
		}
	}

	if len(draft.Definition.Panels) == 0 {
		// A writer that finds nothing to chart says why in the description (no
		// metric for logs or events, say); that is the only answer the user gets.
		reason := "the answer contained no panels"
		if len(draft.Warnings) > 0 {
			reason = strings.Join(draft.Warnings, "; ")
		} else if description := strings.TrimSpace(parsed.Description); description != "" {
			reason = description
		}
		return generatedDashboard{}, fmt.Errorf("dashboard generation: no usable panels — %s", reason)
	}

	used, unusedWarnings := usedVariables(variables, draft.Definition.Panels)
	draft.Definition.Variables = used
	draft.Warnings = append(draft.Warnings, unusedWarnings...)
	return draft, nil
}

// normaliseGeneratedVariables keeps the variables the dashboard server and the
// page can use, with a note for each one dropped.
func normaliseGeneratedVariables(raw []writerVariable) ([]generatedVariable, []string) {
	var kept []generatedVariable
	var warnings []string
	seen := map[string]bool{}
	for i, v := range raw {
		name := strings.TrimPrefix(strings.TrimSpace(v.Name), "$")
		label := name
		if label == "" {
			label = fmt.Sprintf("%d", i+1)
		}
		drop := func(reason string) {
			warnings = append(warnings, fmt.Sprintf("Variable $%s: dropped — %s", label, reason))
		}
		if len(kept) == maxGeneratedVariables {
			warnings = append(warnings, fmt.Sprintf("Kept the first %d variables; %d more were left out.", maxGeneratedVariables, len(raw)-i))
			break
		}
		if !variableNamePattern.MatchString(name) {
			drop("a name is letters, digits and underscores")
			continue
		}
		if seen[name] {
			drop("declared twice")
			continue
		}
		variable := generatedVariable{
			Name:  name,
			Label: strings.TrimSpace(v.Label),
			Type:  strings.ToLower(strings.TrimSpace(v.Type)),
			Multi: flexBool(v.Multi),
		}
		switch variable.Type {
		case "", "query":
			variable.Type = "query"
			variable.Query = dropClusterComma(strings.TrimSpace(v.Query))
			variable.LabelKey = strings.TrimSpace(v.LabelKey)
			if variable.Query == "" || variable.LabelKey == "" {
				drop("a query variable needs a query and the label to list")
				continue
			}
			if err := checkGeneratedPromQL(variable.Query); err != nil {
				drop(fmt.Sprintf("its query does not parse (%s)", err))
				continue
			}
		case "custom":
			variable.Values = flexStrings(v.Values)
			if len(variable.Values) == 0 {
				drop("a custom variable needs at least one value")
				continue
			}
		default:
			drop(fmt.Sprintf("type %q is not one a generated dashboard can use (query or custom)", v.Type))
			continue
		}
		seen[name] = true
		kept = append(kept, variable)
	}

	// A variable's query can use another variable, as a panel's can — but not
	// itself: its options would depend on its own pick. Dropping one can strand
	// another that uses it, earlier or later in the list, so repeat until none drops.
	declared := map[string]bool{}
	for _, v := range kept {
		declared[v.Name] = true
	}
	stranded := map[string][]string{}
	for changed := true; changed; {
		changed = false
		for _, v := range kept {
			if v.Type != "query" || !declared[v.Name] {
				continue
			}
			declared[v.Name] = false
			if missing := undeclaredVariables(v.Query, declared); len(missing) > 0 {
				stranded[v.Name] = missing
				changed = true
				continue
			}
			declared[v.Name] = true
		}
	}
	out := kept[:0]
	for _, v := range kept {
		if missing, ok := stranded[v.Name]; ok {
			warnings = append(warnings, fmt.Sprintf("Variable $%s: dropped — its query uses %s, which the dashboard does not declare", v.Name, joinVariableNames(missing)))
			continue
		}
		if v.Type == "query" {
			v.Query = regexMatchVariables(v.Query, declared)
		}
		out = append(out, v)
	}
	return out, warnings
}

// usedVariables drops the variables no kept panel (or other kept variable)
// refers to: a dropdown that changes nothing reads as a broken one.
func usedVariables(variables []generatedVariable, panels []generatedPanel) ([]generatedVariable, []string) {
	if len(variables) == 0 {
		return nil, nil
	}
	referenced := map[string]bool{}
	for _, p := range panels {
		for _, t := range p.Targets {
			for _, name := range referencedVariableNames(t.Expr) {
				referenced[name] = true
			}
		}
	}
	for _, v := range variables {
		for _, name := range referencedVariableNames(v.Query) {
			if name != v.Name {
				referenced[name] = true
			}
		}
	}
	var kept []generatedVariable
	var warnings []string
	for _, v := range variables {
		if !referenced[v.Name] {
			warnings = append(warnings, fmt.Sprintf("Variable $%s: dropped — no panel uses it", v.Name))
			continue
		}
		kept = append(kept, v)
	}
	return kept, warnings
}

func referencedVariableNames(expr string) []string {
	var names []string
	seen := map[string]bool{}
	for _, m := range variableTokenPattern.FindAllStringSubmatch(expr, -1) {
		name := m[1]
		if name == "" {
			name = m[2]
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

func undeclaredVariables(expr string, declared map[string]bool) []string {
	var missing []string
	for _, name := range referencedVariableNames(expr) {
		if !declared[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func joinVariableNames(names []string) string {
	return "$" + strings.Join(names, ", $")
}

// regexMatchVariables turns `label="$var"` into `label=~"$var"` (and `!=` into
// `!~`) for declared variables, since the page sends a variable as a regex.
// Models write the equality form often, and with it the panel would show nothing
// until exactly one value is picked.
func regexMatchVariables(expr string, declared map[string]bool) string {
	return variableEqualityMatcher.ReplaceAllStringFunc(expr, func(match string) string {
		m := variableEqualityMatcher.FindStringSubmatch(match)
		if !declared[m[3]] {
			return match
		}
		op := "=~"
		if m[1] == "!" {
			op = "!~"
		}
		return op + m[2] + m[3]
	})
}

// normaliseThresholds keeps the steps the panel can draw. Each step is all or
// nothing: a step whose colour, comparison or hold cannot be read is dropped
// rather than guessed, since guessing changes when the panel turns red.
func normaliseThresholds(panelType string, raw []writerThreshold) ([]generatedThreshold, []string) {
	if len(raw) == 0 {
		return nil, nil
	}
	if !thresholdPanelTypes[panelType] {
		return nil, []string{"dropped its thresholds — only stat, gauge and timeseries panels colour by threshold"}
	}
	var steps []generatedThreshold
	var notes []string
	note := func(n string) {
		for _, existing := range notes {
			if existing == n {
				return
			}
		}
		notes = append(notes, n)
	}
	for _, t := range raw {
		if len(steps) == maxThresholdSteps {
			note(fmt.Sprintf("kept the first %d threshold steps", maxThresholdSteps))
			break
		}
		value, ok := flexFloat(t.Value)
		if !ok {
			note("dropped a threshold step with no numeric value")
			continue
		}
		color, ok := thresholdColorAliases[strings.ToLower(strings.TrimSpace(t.Color))]
		if !ok {
			note(fmt.Sprintf("dropped a threshold step with colour %q (red, amber, green or blue)", t.Color))
			continue
		}
		op := ""
		if opText := strings.ToLower(strings.TrimSpace(t.Op)); opText != "" {
			if op, ok = thresholdOpAliases[opText]; !ok {
				note(fmt.Sprintf("dropped a threshold step with comparison %q (gte, gt, lte or lt)", t.Op))
				continue
			}
			if op == "gte" {
				op = "" // the stored default
			}
		}
		hold, ok := thresholdHoldSeconds(t.For)
		if !ok {
			note("dropped a threshold step whose hold is not whole minutes from 2 to 60")
			continue
		}
		// A stat or gauge judges one sample; the page leaves a step with a hold
		// undrawn there, so it would look like a threshold that never fires.
		if hold > 0 && panelType != "timeseries" {
			note("dropped a threshold step with a hold — only a timeseries panel can hold a threshold over time")
			continue
		}
		steps = append(steps, generatedThreshold{Value: value, Color: color, Op: op, For: hold})
	}
	return steps, notes
}

// thresholdHoldSeconds reads a hold given as seconds or as a duration ("5m").
// Absent or zero is no hold; anything else must be a whole number of minutes
// from two to sixty.
func thresholdHoldSeconds(raw any) (int, bool) {
	var seconds float64
	switch v := raw.(type) {
	case nil:
		return 0, true
	case float64:
		seconds = v
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, true
		}
		if n, err := strconv.ParseFloat(s, 64); err == nil {
			seconds = n
		} else if d, err := time.ParseDuration(s); err == nil {
			seconds = d.Seconds()
		} else {
			return 0, false
		}
	default:
		return 0, false
	}
	if seconds == 0 {
		return 0, true
	}
	if seconds != math.Trunc(seconds) || int(seconds)%60 != 0 || seconds < minThresholdHold || seconds > maxThresholdHold {
		return 0, false
	}
	return int(seconds), true
}

// normaliseDataLinks keeps the drill-down links the dashboard server will store:
// on a timeseries panel, titled, pointing at a path inside the product.
func normaliseDataLinks(panelType string, raw []writerDataLink) ([]generatedDataLink, []string) {
	if len(raw) == 0 {
		return nil, nil
	}
	if panelType != "timeseries" {
		return nil, []string{"dropped its data links — only a timeseries panel has points to click"}
	}
	var links []generatedDataLink
	var notes []string
	for _, l := range raw {
		if len(links) == maxDataLinks {
			notes = append(notes, fmt.Sprintf("kept the first %d data links", maxDataLinks))
			break
		}
		title := strings.TrimSpace(l.Title)
		url := strings.TrimSpace(l.Url)
		if title == "" || !validDataLinkUrl(url) {
			notes = append(notes, fmt.Sprintf("dropped data link %q — it needs a title and a path inside the product starting with /", title))
			continue
		}
		links = append(links, generatedDataLink{Title: title, Url: url})
	}
	return links, notes
}

// validDataLinkUrl mirrors the dashboard server's validLinkUrl
// (api-server dashboard/table_columns.go): every viewer follows a stored link,
// so only a relative in-app path is accepted — no scheme, no `//`, no
// whitespace or control characters, no backslash (`/\host` parses as `//host`).
func validDataLinkUrl(url string) bool {
	if !strings.HasPrefix(url, "/") || strings.HasPrefix(url, "//") {
		return false
	}
	for _, r := range url {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '\\' {
			return false
		}
	}
	return true
}

// flexFloat reads a number or a numeric string.
func flexFloat(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return 0, false
}

// flexBool reads true, "true" or "yes"; anything else is false.
func flexBool(raw any) bool {
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		return s == "true" || s == "yes"
	}
	return false
}

// flexStrings reads a list of strings or numbers, or one comma-separated string,
// dropping blanks and repeats.
func flexStrings(raw any) []string {
	var items []string
	switch v := raw.(type) {
	case string:
		items = strings.Split(v, ",")
	case []any:
		for _, item := range v {
			switch x := item.(type) {
			case string:
				items = append(items, x)
			case float64:
				items = append(items, strconv.FormatFloat(x, 'f', -1, 64))
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

func (d writerDashboard) panels() []writerPanel {
	if len(d.Panels) > 0 {
		return d.Panels
	}
	return d.Definition.Panels
}

// decodeWriterDashboard reads the answer as a dashboard: directly when it is clean
// JSON, else from the first embedded object that carries panels. Requiring panels
// matters for the fallback — common.ExtractAndUnmarshalJSON accepts the first inner
// block that decodes to anything, and a lone panel object decodes as a dashboard
// titled after that panel.
func decodeWriterDashboard(text string) (writerDashboard, bool) {
	var direct writerDashboard
	if err := json.Unmarshal([]byte(text), &direct); err == nil && len(direct.panels()) > 0 {
		return direct, true
	}
	var extracted writerDashboard
	if err := common.ExtractAndUnmarshalJSON([]byte(text), &extracted); err == nil && len(extracted.panels()) > 0 {
		return extracted, true
	}
	// A clean but panel-less dashboard is a real (empty) answer, reported as such.
	if err := json.Unmarshal([]byte(text), &direct); err == nil && strings.HasPrefix(text, "{") {
		return direct, true
	}
	return writerDashboard{}, false
}

// normaliseGeneratedPanel returns the panel to keep (nil to drop it) and a note on
// what was dropped or changed ("" when nothing was). declared names the
// dashboard's variables, the only `$name` tokens a query may use.
func normaliseGeneratedPanel(p writerPanel, id int, declared map[string]bool) (*generatedPanel, string) {
	panelType := strings.ToLower(strings.TrimSpace(p.Type))
	if alias, ok := panelTypeAliases[panelType]; ok {
		panelType = alias
	}
	if panelType == "" {
		panelType = "timeseries"
	}
	if !generatedPanelTypes[panelType] {
		return nil, fmt.Sprintf("dropped — unsupported panel type %q", p.Type)
	}

	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = fmt.Sprintf("Panel %d", id)
	}

	panel := &generatedPanel{
		Id:          id,
		Title:       title,
		Description: strings.TrimSpace(p.Description),
		Type:        panelType,
		// The importer writes the same placeholder on text panels; the server
		// stops validating a text panel before it reads the datasource.
		Datasource: "metrics",
		GridPos: generatedGridPos{
			W: clampPanelWidth(firstPositive(int(p.Width), int(p.GridPos.W)), panelType),
			H: clampPanelHeight(firstPositive(int(p.Height), int(p.GridPos.H))),
		},
		Unit: truncateRunesPlain(strings.TrimSpace(p.Unit), maxPanelUnitLength),
	}

	if panelType == "text" {
		panel.Content = strings.TrimSpace(p.Content)
		if panel.Content == "" {
			return nil, "dropped — text panel had no content"
		}
		panel.Unit = ""
		return panel, ""
	}

	var notes []string
	for _, t := range p.Targets {
		expr := dropClusterComma(strings.TrimSpace(t.Expr))
		if expr == "" {
			continue
		}
		if len(panel.Targets) == maxTargetsPerPanel {
			notes = append(notes, fmt.Sprintf("kept the first %d queries", maxTargetsPerPanel))
			break
		}
		// Left in, an undeclared `$name` is sent literally and the panel is empty.
		if missing := undeclaredVariables(expr, declared); len(missing) > 0 {
			notes = append(notes, fmt.Sprintf("dropped a query that uses %s, which the dashboard does not declare", joinVariableNames(missing)))
			continue
		}
		expr = regexMatchVariables(expr, declared)
		if err := checkGeneratedPromQL(expr); err != nil {
			notes = append(notes, fmt.Sprintf("dropped a query that does not parse (%s)", err))
			continue
		}
		if groupsKubeStateMetricsByInstance(expr) {
			notes = append(notes, "dropped a query that groups kube_* series by instance, which is kube-state-metrics itself, not a node (the node comes from kube_pod_info)")
			continue
		}
		// A pie draws one slice per series, so it is capped like a chart. A
		// histogram is not: it pools every series' samples into one distribution.
		if panelType == "timeseries" || panelType == "bar" || panelType == "pie" {
			if capped, ok := capChartSeries(expr); ok {
				expr = capped
				notes = append(notes, fmt.Sprintf("limited a per-series query to the top %d series at each point in time", maxChartSeries))
			}
		}
		panel.Targets = append(panel.Targets, generatedTarget{
			RefId:        refIdFor(len(panel.Targets)),
			Expr:         expr,
			LegendFormat: strings.TrimSpace(t.LegendFormat),
		})
	}
	if len(panel.Targets) == 0 {
		reason := "no query"
		if len(notes) > 0 {
			reason = strings.Join(notes, "; ")
		}
		return nil, "dropped — " + reason
	}

	thresholds, thresholdNotes := normaliseThresholds(panelType, p.thresholds())
	links, linkNotes := normaliseDataLinks(panelType, p.dataLinks())
	notes = append(append(notes, thresholdNotes...), linkNotes...)
	if len(thresholds) > 0 || len(links) > 0 {
		panel.Options = &generatedPanelOptions{Thresholds: thresholds, DataLinks: links}
	}
	return panel, strings.Join(notes, "; ")
}

// promQLAsRun is an expression as the parser should see it: without the
// __CLUSTER__ placeholder (the metrics layer expands it) and with every variable
// token as `.*`, the value the page sends for All.
func promQLAsRun(expr string) string {
	return variableTokenPattern.ReplaceAllString(strings.ReplaceAll(expr, "__CLUSTER__", ""), ".*")
}

// checkGeneratedPromQL parses one expression the way promql_query checks its own
// answers: the __CLUSTER__ placeholder is removed first (it is not PromQL; the
// metrics layer expands it), and semicolon-joined multi-queries are refused rather
// than split, because one panel target is one query. Variables are read as All,
// so one used outside a label matcher (`[$window]`) fails here as it would on
// the page.
func checkGeneratedPromQL(expr string) error {
	clean := promQLAsRun(expr)
	if strings.Contains(clean, ";") {
		return fmt.Errorf("one query per target, found ';'")
	}
	parsed, err := promQLParser.ParseExpr(clean)
	if err != nil {
		return fmt.Errorf("%s", truncateString(err.Error(), 160))
	}
	// Panels run their queries as instant or range queries, and both reject a
	// range vector (`x[5m]`, a subquery) as the result. The parse alone let one
	// through, and the browser check could not catch it either: its instant
	// query reads the matrix as data, then the chart's range query fails on
	// every load.
	switch parsed.Type() {
	case parser.ValueTypeVector, parser.ValueTypeScalar:
		return nil
	case parser.ValueTypeMatrix:
		return fmt.Errorf("the query returns a range vector; a panel needs an instant vector (wrap a [range] in rate() or a *_over_time() function)")
	default:
		return fmt.Errorf("the query returns a %s; a panel needs an instant vector", parsed.Type())
	}
}

// groupsKubeStateMetricsByInstance reports whether a query aggregates
// kube-state-metrics series (kube_*) by `instance` without `node`. On those
// series `instance` is the kube-state-metrics pod that exported them, not a
// node, so a "per node" panel comes out as one bar for the whole cluster
// (#41919). Only an aggregation whose every series is a kube_* metric counts:
// over node_* or cAdvisor series, `instance` is the node.
func groupsKubeStateMetricsByInstance(expr string) bool {
	parsed, err := promQLParser.ParseExpr(promQLAsRun(expr))
	if err != nil {
		return false
	}
	found := false
	parser.Inspect(parsed, func(node parser.Node, _ []parser.Node) error {
		agg, ok := node.(*parser.AggregateExpr)
		if ok && !agg.Without && slices.Contains(agg.Grouping, "instance") && !slices.Contains(agg.Grouping, "node") && onlyKubeStateMetrics(agg.Expr) {
			found = true
		}
		return nil
	})
	return found
}

// onlyKubeStateMetrics reports whether every series an expression reads is a
// kube_* metric, and it reads at least one.
func onlyKubeStateMetrics(expr parser.Expr) bool {
	selectors, kube := 0, 0
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			selectors++
			if strings.HasPrefix(vs.Name, "kube_") {
				kube++
			}
		}
		return nil
	})
	return selectors > 0 && kube == selectors
}

// capChartSeries wraps a chart query in topk when it can return one series per
// pod, container or label value. The prompt asks for this and the model does not
// reliably do it — the first live run charted CPU by (namespace, pod), 593 series
// for a panel that draws 20. Queries that return one series (an aggregation with
// no grouping, `histogram_quantile` over `by (le)`, arithmetic over them) and
// queries already ranked with topk/bottomk are left as written. topk ranks at
// each step of a range query, so a chart can show more than 10 distinct series
// across its window when the leaders change; it bounds each step, not the window.
func capChartSeries(expr string) (string, bool) {
	parsed, err := promQLParser.ParseExpr(promQLAsRun(expr))
	if err != nil || parsed.Type() != parser.ValueTypeVector {
		return expr, false
	}
	if !returnsManySeries(parsed) {
		return expr, false
	}
	return fmt.Sprintf("topk(%d, %s)", maxChartSeries, expr), true
}

// returnsManySeries reports whether an expression can return more than one series.
// It errs towards false for shapes it cannot read: a wrongly skipped cap costs a
// busy chart, a wrongly applied one a false warning on every single-series panel.
func returnsManySeries(node parser.Node) bool {
	switch n := node.(type) {
	case *parser.ParenExpr:
		return returnsManySeries(n.Expr)
	case *parser.UnaryExpr:
		return returnsManySeries(n.Expr)
	case *parser.StepInvariantExpr:
		return returnsManySeries(n.Expr)
	case *parser.VectorSelector, *parser.MatrixSelector:
		return true
	case *parser.SubqueryExpr:
		return returnsManySeries(n.Expr)
	case *parser.AggregateExpr:
		switch n.Op {
		case parser.TOPK, parser.BOTTOMK:
			return false // already ranked
		case parser.COUNT_VALUES:
			return true // one series per distinct value
		}
		if n.Without {
			return true
		}
		// Grouped only by labels with a fixed handful of values, the result
		// cannot pass the cap, and capping it only adds a warning to the panel.
		for _, label := range n.Grouping {
			if !fewValuedLabels[label] {
				return true
			}
		}
		return false
	case *parser.BinaryExpr:
		return returnsManySeries(n.LHS) || returnsManySeries(n.RHS)
	case *parser.Call:
		switch n.Func.Name {
		case "vector", "time", "scalar", "absent", "absent_over_time", "pi":
			return false
		case "histogram_quantile":
			// Its result keeps every label but `le`: `by (le)` alone is one series.
			if len(n.Args) == 2 {
				if agg, ok := unwrapParens(n.Args[1]).(*parser.AggregateExpr); ok && !agg.Without {
					for _, label := range agg.Grouping {
						if label != "le" {
							return true
						}
					}
					return false
				}
				return returnsManySeries(n.Args[1])
			}
		}
		for _, arg := range n.Args {
			switch arg.Type() {
			case parser.ValueTypeVector, parser.ValueTypeMatrix:
				return returnsManySeries(arg)
			}
		}
		return false
	}
	return false
}

// fewValuedLabels hold a fixed set of at most 10 values: pod phase (5), node
// condition and CPU mode (10). The live run on dev warned "limited to the top
// 10" on a pod-by-phase chart of 5 series. `status` is left out: on HTTP
// metrics it is the status code, with no fixed bound.
var fewValuedLabels = map[string]bool{"phase": true, "condition": true, "mode": true}

func unwrapParens(node parser.Expr) parser.Expr {
	for {
		paren, ok := node.(*parser.ParenExpr)
		if !ok {
			return node
		}
		node = paren.Expr
	}
}

// clampPanelWidth keeps a width inside the 12-column grid, defaulting by type:
// stat and gauge read as a row of small tiles, text and tables as full or half rows.
func clampPanelWidth(w int, panelType string) int {
	if w <= 0 {
		switch panelType {
		case "stat", "gauge":
			return 3
		case "text":
			return 12
		default:
			return 6
		}
	}
	if w > 12 {
		return 12
	}
	return w
}

func clampPanelHeight(h int) int {
	switch {
	case h <= 0:
		return defaultPanelHeight
	case h < minPanelHeight:
		return minPanelHeight
	case h > maxPanelHeight:
		return maxPanelHeight
	}
	return h
}

// truncateRunesPlain cuts to n characters with no marker: the result is shown to users
// as a unit suffix, so the agents package's truncateString (which appends a
// "... (truncated" note and cuts by bytes) cannot be used here.
func truncateRunesPlain(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n]))
}

func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func refIdFor(i int) string {
	return string(rune('A' + i))
}

// dashboardWriterAgent discovers metric names and writes the dashboard JSON. It is
// a ReAct agent with promql_query's discovery tools and PromQL rules; its answer is
// checked by DashboardBuilderAgent, never shown to the user directly.
type dashboardWriterAgent struct {
	accountId string
	// discoveryProvider is the metrics_list provider, set when the builder has
	// already resolved the account's backend; empty means resolve it here.
	discoveryProvider string
}

func (w *dashboardWriterAgent) GetName() string { return dashboardWriterAgentName }

func (w *dashboardWriterAgent) GetNameAliases() []string { return []string{"Dashboard Writer"} }

func (w *dashboardWriterAgent) GetDescription() string {
	return `Writes a custom dashboard as JSON (metrics and text panels with PromQL queries, optional thresholds, variables and drill-down links) from a description, after checking which metrics exist.`
}

func (w *dashboardWriterAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

// GetMaxIterations: discovery is one metrics_list per technology plus the odd
// label lookup, then the answer. More than this is a retry loop, not progress.
func (w *dashboardWriterAgent) GetMaxIterations() int { return 8 }

// CritiqueEnabled: the answer is JSON checked in Go, not prose for a critic.
func (w *dashboardWriterAgent) CritiqueEnabled() bool { return false }

func (w *dashboardWriterAgent) GetMemoryEnabled() bool { return false }

// OptOutDefaultTools keeps the framework from adding shell_execute (and watch
// tools) to the writer. With a shell, a request like "cluster health" reads as a
// question to investigate: on dev the writer ran kubectl and answered with a prose
// health report instead of a dashboard. Discovery tools are all it needs.
func (w *dashboardWriterAgent) OptOutDefaultTools() bool { return true }

// GetKnowledgeMode: knowledge-base skills are runbooks and SOPs, not metric
// names; loading them only gives the writer another way to wander off.
func (w *dashboardWriterAgent) GetKnowledgeMode() core.AgentKnowledgeMode {
	return core.AgentKnowledgeDisabled
}

func (w *dashboardWriterAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	metricsProvider := w.discoveryProvider
	if metricsProvider == "" {
		// Resolved once rather than per tool, as promql_query does: the lookup is
		// an uncached call to the api-server.
		metricsProvider = tools.MetricsDiscoveryProvider(w.accountId)
	}
	return []toolcore.NBTool{
		capDiscovery(tools.MetricsListTool{Provider: metricsProvider}),
		capDiscovery(tools.ListMetricsLabelsTool{Provider: metricsProvider}),
	}
}

// discoveryOutputCap caps discovery output for the same reason promql_query
// does: a broad keyword returns dozens of metric families with full label
// metadata and floods the scratchpad.
func capDiscovery(tool toolcore.NBTool) toolcore.NBTool {
	return tools.CappedOutputTool{NBTool: tool, MaxChars: discoveryOutputCap(), Hint: "use a more specific keyword to narrow results"}
}

func discoveryOutputCap() int {
	if maxChars := config.Config.LlmServerAgentPromqlMaxToolRespChars; maxChars > 0 {
		return maxChars
	}
	return 3000
}

func (w *dashboardWriterAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	instructions := []string{
		"**GOAL:** Design one monitoring dashboard for the user's description and return it as a single JSON object. You only write the dashboard; it is not saved or executed here. The user reviews it in the dashboard editor before saving.",
		"**Plan the panels first:** pick the 4–10 signals that best answer the description. Lead with a row of headline numbers (stat or gauge), then trends over time (timeseries, or bar for counts per interval), then breakdowns as they stand now (table or pie) and distributions (histogram). Add one text panel only if the description asks for notes or context.",
		"**Ground every query in real metrics:**",
		"   - For Kubernetes cluster, node, pod and container signals, prefer the ground truth metrics listed in the constraints.",
		"   - For anything else (redis, kafka, postgres, jvm, nginx, an application's own metrics), call `metrics_list` once per technology keyword and use only metric names it returns.",
		"   - Call `metrics_labels_list` only when you need a label name to group or filter by.",
		"   - You may call several discovery tools in the same step when the technologies are independent.",
		"   - NEVER invent a metric name. If no metric exists for a signal the user asked for, leave that panel out and say so in the dashboard description.",
		"**PromQL rules:**",
		"   - ALWAYS include the `__CLUSTER__` label (with no value) as the first label in every metric selector, e.g. `sum(rate(container_cpu_usage_seconds_total{__CLUSTER__ namespace=\"default\"}[5m]))`.",
		"   - One expression per target. Never join queries with `;`.",
		"   - Use `rate()` over a range (typically `[5m]`) for counters; never chart a raw counter.",
		"   - A counter (`_total`) on a stat or gauge is `increase(...[1h])` (or the window the description names), with the window in the title — \"Restarts (1h)\". Its raw value counts since the process started and only grows, so a limit on it would stay red. This holds when the description says \"total\".",
		"   - Stat and gauge panels must reduce to a single number (wrap in `sum(...)`, `avg(...)` or `max(...)`); they are evaluated as instant queries.",
		"   - Timeseries and bar panels should aggregate by a meaningful label (`sum by (namespace) (...)`) and keep to roughly 20 series or fewer — use `topk(10, ...)` for per-pod or per-container breakdowns.",
		"   - Per node: node-exporter (`node_*`) and cAdvisor (`container_*`) series name the node in `instance`. kube-state-metrics series (`kube_*`) do not: their `instance` is kube-state-metrics itself, so never group a `kube_*` metric by `instance`. Only `kube_pod_info` and `kube_node_*` carry the node, in `node`. Count pods or containers per node by joining to `kube_pod_info`: running pods `sum by (node) ((kube_pod_status_phase{__CLUSTER__ phase=\"Running\"} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})`, running containers `sum by (node) ((kube_pod_container_status_running{__CLUSTER__} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})`.",
		"   - `kube_pod_status_phase` has one series per pod for every phase, 1 for the phase the pod is in and 0 for the rest: count pods in a phase with `sum(...)` or `== 1`, never `count(...)`, which counts every pod. Count running containers with `kube_pod_container_status_running`, never by counting `container_*` series, which include containers that stopped minutes ago.",
		"   - For latency, use a P99 `histogram_quantile` over `_bucket` series rather than an average.",
		"**Panel fields:**",
		"   - `type`: one of timeseries, stat, gauge, bar, pie, histogram, table, text.",
		"      - `table`: each series' current value as a row, from an instant query — the way to compare nodes, namespaces or pods right now (pods per node, restarts per namespace).",
		"      - `bar`: stacked bars over time, one bar per time step — counts per interval. It is not a comparison across nodes or namespaces; use `table` or `pie` for that.",
		"      - `pie`: each series' share of a whole right now — one slice per series from an instant query, positive values only. Group by one label and keep to about 10 slices: `topk(10, sum by (namespace) (...))`.",
		"      - `histogram`: how values are spread over the time range — every sample of every series is pooled into equal-width buckets. Use a per-pod or per-instance query without topk (CPU per pod, request rate per instance). It is not for `_bucket` series; use a P99 timeseries for latency.",
		"   - `width`: columns out of 12 — use 3 for stat/gauge tiles, 6 for charts side by side, 12 for a full-width chart or text.",
		"   - `unit`: a short suffix shown after the number (`%`, `bytes`, `cores`, `req/s`, `ms`, `pods`). It is display text only and does not scale values — divide in the query if you want MiB or percent.",
		"   - `targets`: one or more `{ \"expr\": \"<PromQL>\", \"legend_format\": \"{{label}}\" }`. `legend_format` is optional.",
		"   - `content`: text panels only, plain prose or simple markdown.",
		"**Thresholds (optional, stat, gauge and timeseries only):**",
		"   - Add `thresholds` when the description names a limit or SLO, and for utilisation percentages, error rates and restarts where a limit is conventional. Leave them out elsewhere.",
		"   - Each step: `{ \"value\": <number>, \"color\": \"red|amber|green|blue\", \"op\": \"gte|gt|lte|lt\" }`. The panel takes the colour when its value is on that side of `value`; `op` defaults to `gte`. `value` is in the query's own units (90 for a 0–100 percentage, 0.9 for a 0–1 ratio).",
		"   - Upper limits: amber at the warning level, red at the critical one (utilisation: amber 80, red 90). Lower limits (ready nodes, availability): use `lt` or `lte`.",
		"   - Timeseries only: `for` (seconds, whole minutes from 120 to 3600) makes a step fire only when a line stays past it that long — `\"for\": 300` for \"above 90% for 5 minutes\". Never put `for` on a stat or gauge.",
		"**Variables (optional dropdowns):**",
		"   - Declare top-level `variables` only when the description asks to filter or choose (by namespace, node, pod, service, instance, …). Each becomes a dropdown at the top of the dashboard; at most 5.",
		"   - Query variable: `{ \"name\": \"namespace\", \"label\": \"Namespace\", \"type\": \"query\", \"query\": \"kube_pod_status_phase{__CLUSTER__}\", \"label_key\": \"namespace\", \"multi\": true }` — the dropdown lists the values of `label_key` across the series `query` returns, so pick a metric that carries that label, with `__CLUSTER__` in its selector.",
		"   - Custom variable: `{ \"name\": \"phase\", \"type\": \"custom\", \"values\": [\"Running\", \"Pending\", \"Failed\"] }`.",
		"   - Use a variable in a query as `label=~\"$name\"` — always `=~`, never `=`, because All is sent as `.*` and several picks as `a|b`. Use it only inside a label matcher.",
		"   - Every variable must be used by at least one panel, and every `$name` in a query must be declared.",
		"**Drill-down links (optional, timeseries only):**",
		"   - Add `data_links` only when the description asks for links or drill-downs: `[{ \"title\": \"Open cluster\", \"url\": \"/kubernetes/details/{{__account_id}}\" }]`.",
		"   - `url` is a path inside the product starting with `/`, never a full URL. Placeholders: a series label (`{{namespace}}`), `{{__account_id}}`, `{{__from}}`, `{{__to}}`, `{{__time}}`. The only destination you can rely on is `/kubernetes/details/{{__account_id}}`; use another path only if the description gives it.",
		"   - A link is titled for where it goes. Asked to link each node, pod or service to its own page, link the cluster, title it \"Open cluster\" (never \"Node page\" or similar), and say in the dashboard description that per-item pages cannot be linked.",
		"**Do not** add account, cluster, time-range or refresh fields — the dashboard is scoped to an account and given a time range when it is opened.",
	}
	availableFns := getAvailablePrometheusFunctions()
	if len(availableFns) > 0 {
		instructions = append(instructions,
			"**CRITICAL - FUNCTION RESTRICTION:** Your queries MUST ONLY use the following Prometheus functions. Any other function will cause the query to fail: "+
				strings.Join(availableFns, ", "),
		)
	}

	constraints := []string{
		"You are an SRE expert who designs monitoring dashboards for Kubernetes and cloud environments.",
		"Return exactly one JSON object as the entire final answer — no prose, no explanation, no code fence.",
		"Do not add job name filters to queries.",
		"Every metric name in every query must come from the ground truth list below or from a discovery tool result in this conversation.",
	}
	constraints = append(constraints, staticGroundTruthConstraints...)

	examples := dashboardWriterExamples()

	toolUsage := map[string][]string{
		tools.ToolMetricsList: {
			"Discovers metric names by technology keyword (substring match).",
			"Input: (required) a single technology keyword (e.g. 'redis', 'kafka', 'pg', 'jvm', 'nginx').",
			"Output: matching metric names (capped). Call it once per technology; do not retry the same technology with other keywords.",
		},
		tools.ToolMetricsLabelsList: {
			"Lists the labels of one metric. Use only when you need a label to group or filter by.",
			"Input: (required) exact metric name.",
		},
	}

	for i := range examples {
		examples[i].Answer = templateLiteral(examples[i].Answer)
	}
	return core.NBAgentPrompt{
		Role:         "an SRE expert who designs monitoring dashboards from Prometheus metrics",
		Instructions: templateLiterals(instructions),
		Constraints:  templateLiterals(constraints),
		Examples:     examples,
		OutputFormat: templateLiteral(`A single JSON object: {"title": "...", "description": "...", "variables": [<optional, see Variables>], "panels": [{"title": "...", "description": "...", "type": "timeseries|stat|gauge|bar|pie|histogram|table|text", "width": 3-12, "unit": "...", "targets": [{"expr": "<PromQL>", "legend_format": "{{label}}"}], "thresholds": [<optional, stat/gauge/timeseries>], "data_links": [<optional, timeseries>], "content": "<text panels only>"}]}. CRITICAL: queries MUST ONLY use functions listed in the **CRITICAL - FUNCTION RESTRICTION** section.`),
		ToolUsage:    toolUsage,
	}
}

// dashboardWriterExamples are the worked answers in the writer prompt, as the
// model should write them (unescaped). GetSystemPrompt escapes a copy.
func dashboardWriterExamples() []core.NBAgentPromptExample {
	return []core.NBAgentPromptExample{
		{
			Question: "Kubernetes cluster health: CPU, memory, pod restarts, node count and pods per node",
			Answer: `{"title": "Cluster health", "description": "CPU, memory, restarts and node readiness across the cluster.", "panels": [` +
				`{"title": "Ready nodes", "type": "stat", "width": 3, "unit": "nodes", "targets": [{"expr": "sum(kube_node_status_condition{__CLUSTER__ condition=\"Ready\", status=\"true\"})"}]}, ` +
				`{"title": "Cluster CPU utilisation", "type": "gauge", "width": 3, "unit": "%", "thresholds": [{"value": 80, "color": "amber"}, {"value": 90, "color": "red"}], "targets": [{"expr": "100 * sum(rate(node_cpu_seconds_total{__CLUSTER__ mode!=\"idle\"}[5m])) / sum(machine_cpu_cores{__CLUSTER__})"}]}, ` +
				`{"title": "Cluster memory utilisation", "type": "gauge", "width": 3, "unit": "%", "thresholds": [{"value": 80, "color": "amber"}, {"value": 90, "color": "red"}], "targets": [{"expr": "100 * (1 - sum(node_memory_MemAvailable_bytes{__CLUSTER__}) / sum(node_memory_MemTotal_bytes{__CLUSTER__}))"}]}, ` +
				`{"title": "Pod restarts (1h)", "type": "stat", "width": 3, "unit": "restarts", "targets": [{"expr": "sum(increase(kube_pod_container_status_restarts_total{__CLUSTER__}[1h]))"}]}, ` +
				`{"title": "CPU by namespace", "type": "timeseries", "width": 6, "unit": "cores", "targets": [{"expr": "topk(10, sum by (namespace) (rate(container_cpu_usage_seconds_total{__CLUSTER__ container!=\"\"}[5m])))", "legend_format": "{{namespace}}"}]}, ` +
				`{"title": "Memory by namespace", "type": "timeseries", "width": 6, "unit": "bytes", "targets": [{"expr": "topk(10, sum by (namespace) (container_memory_working_set_bytes{__CLUSTER__ container!=\"\"}))", "legend_format": "{{namespace}}"}]}, ` +
				`{"title": "Running pods per node", "type": "table", "width": 12, "unit": "pods", "targets": [{"expr": "sum by (node) ((kube_pod_status_phase{__CLUSTER__ phase=\"Running\"} == 1) * on (namespace, pod) group_left(node) kube_pod_info{__CLUSTER__})", "legend_format": "{{node}}"}]}]}`,
			Explanation: "All metrics are ground truth Kubernetes metrics, so no discovery call was needed. Headline tiles first, with conventional utilisation thresholds on the gauges, then per-namespace trends limited with topk, then pods per node as a table, the node taken from kube_pod_info.",
		},
		{
			Question: "Workloads by namespace with a namespace filter: restarts, memory share, how CPU is spread across pods, and deployments missing replicas for 10 minutes, linking to the cluster",
			Answer: `{"title": "Workloads by namespace", "description": "Restarts, memory and CPU for the namespaces picked above.", ` +
				`"variables": [{"name": "namespace", "label": "Namespace", "type": "query", "query": "kube_pod_status_phase{__CLUSTER__}", "label_key": "namespace", "multi": true}], "panels": [` +
				`{"title": "Pod restarts (1h)", "type": "stat", "width": 4, "unit": "restarts", "thresholds": [{"value": 1, "color": "amber"}, {"value": 5, "color": "red"}], "targets": [{"expr": "sum(increase(kube_pod_container_status_restarts_total{__CLUSTER__ namespace=~\"$namespace\"}[1h]))"}]}, ` +
				`{"title": "Memory share by namespace", "type": "pie", "width": 4, "unit": "bytes", "targets": [{"expr": "topk(10, sum by (namespace) (container_memory_working_set_bytes{__CLUSTER__ container!=\"\", namespace=~\"$namespace\"}))", "legend_format": "{{namespace}}"}]}, ` +
				`{"title": "CPU per pod (distribution)", "type": "histogram", "width": 4, "unit": "cores", "targets": [{"expr": "sum by (pod) (rate(container_cpu_usage_seconds_total{__CLUSTER__ container!=\"\", namespace=~\"$namespace\"}[5m]))"}]}, ` +
				`{"title": "Unavailable replicas by deployment", "type": "timeseries", "width": 12, "unit": "replicas", "thresholds": [{"value": 1, "color": "red", "for": 600}], ` +
				`"data_links": [{"title": "Open cluster", "url": "/kubernetes/details/{{__account_id}}"}], ` +
				`"targets": [{"expr": "topk(10, sum by (namespace, deployment) (kube_deployment_status_replicas_unavailable{__CLUSTER__ namespace=~\"$namespace\"}))", "legend_format": "{{namespace}}/{{deployment}}"}]}]}`,
			Explanation: "A namespace dropdown was asked for, so one query variable lists namespaces and every panel filters with namespace=~\"$namespace\". A pie shows shares, a histogram the spread across pods, and the replica chart turns red only after 10 minutes unavailable.",
		},
		{
			Question: "Redis overview",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{Tool: tools.ToolMetricsList, Input: "redis",
					Explanation: "Redis metrics are not in the ground truth list, so discover the names this account actually has."},
			},
			Answer: `{"title": "Redis overview", "description": "Memory, clients and command throughput for Redis.", "panels": [` +
				`{"title": "Connected clients", "type": "stat", "width": 3, "unit": "clients", "targets": [{"expr": "sum(redis_connected_clients{__CLUSTER__})"}]}, ` +
				`{"title": "Memory used", "type": "timeseries", "width": 6, "unit": "bytes", "targets": [{"expr": "topk(10, sum by (instance) (redis_memory_used_bytes{__CLUSTER__}))", "legend_format": "{{instance}}"}]}, ` +
				`{"title": "Commands per second", "type": "timeseries", "width": 6, "unit": "ops/s", "targets": [{"expr": "sum(rate(redis_commands_processed_total{__CLUSTER__}[5m]))"}]}]}`,
			Explanation: "Every metric name came from the metrics_list result. Panels for signals with no matching metric were left out.",
		},
	}
}

// braceEscaper turns template delimiters into template literals. The executor
// renders every system prompt as a Go template (core.GetPromptTemplate(...).Format)
// and, when that fails, runs the agent with an EMPTY system prompt. This prompt
// teaches legend placeholders such as {{namespace}}, which parse as a call to an
// undefined template function — the first runs on dev went out with no
// instructions at all. strings.Replacer works in one non-overlapping pass, so the
// inserted text is not itself rewritten.
var braceEscaper = strings.NewReplacer("{{", `{{"{{"}}`, "}}", `{{"}}"}}`)

func templateLiteral(s string) string { return braceEscaper.Replace(s) }

func templateLiterals(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = templateLiteral(line)
	}
	return out
}

// Compile-time checks that the writer opts into the hooks the planner looks for.
var (
	_ core.NBAgentIterationProvider           = (*dashboardWriterAgent)(nil)
	_ core.NBAgentMemoryProvider              = (*dashboardWriterAgent)(nil)
	_ core.NBAgentReActPlannerCritiqueSupport = (*dashboardWriterAgent)(nil)
	_ core.DefaultToolsOptOut                 = (*dashboardWriterAgent)(nil)
	_ core.NBAgentKnowledgeModeProvider       = (*dashboardWriterAgent)(nil)
	_ core.NBCustomAgent                      = (*DashboardBuilderAgent)(nil)
)
