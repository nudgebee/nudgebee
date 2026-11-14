package observability

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/query"
)

// Several chips on one label mean OR (`=`) or "none of" (`!=`) for every provider. The
// UI sends them as one _in / _not_in matcher with Values, and every metrics renderer
// must render the list — never AND the values, never drop them (#42845).
func TestLabelMatcherLists_EveryMetricsRenderer(t *testing.T) {
	in := LabelMatcher{Label: "namespace", Operator: "_in", Values: []string{"datadog", "rabbit"}}
	notIn := LabelMatcher{Label: "namespace", Operator: "_not_in", Values: []string{"datadog", "rabbit"}}

	renderers := []struct {
		name   string
		render func(LabelMatcher) (string, error)
		in     string
		notIn  string
	}{
		{"PromQL", func(m LabelMatcher) (string, error) { return injectPromQLMatchers("up", []LabelMatcher{m}, nil) },
			`up{namespace=~"datadog|rabbit"}`, `up{namespace!~"datadog|rabbit"}`},
		{"SigNoz PromQL", func(m LabelMatcher) (string, error) {
			return injectPromQLMatchersWith("up", []LabelMatcher{m}, nil, signozPromQLLabelName)
		}, `up{namespace=~"datadog|rabbit"}`, `up{namespace!~"datadog|rabbit"}`},
		{"Datadog", datadogMatcherClause, `namespace IN (datadog,rabbit)`, `namespace NOT IN (datadog,rabbit)`},
		{"Dynatrace DQL", dqlMatcherClause,
			"in(`namespace`, array(\"datadog\", \"rabbit\"))", "not in(`namespace`, array(\"datadog\", \"rabbit\"))"},
		{"New Relic NRQL", nrqlMatcherClause, `namespace IN ('datadog', 'rabbit')`, `namespace NOT IN ('datadog', 'rabbit')`},
		{"Splunk Observability", splunkMatcherClause,
			`(dimension('namespace', 'datadog') or dimension('namespace', 'rabbit'))`,
			`not (dimension('namespace', 'datadog') or dimension('namespace', 'rabbit'))`},
		{"Azure App Insights", func(m LabelMatcher) (string, error) {
			c, err := azureWhereClauses("dims", nil, []LabelMatcher{m})
			return strings.Join(c, " and "), err
		}, `tostring(dims['namespace']) in ('datadog', 'rabbit')`, `tostring(dims['namespace']) !in ('datadog', 'rabbit')`},
		{"SolarWinds", swMetricMatcherTerm, `namespace:[datadog,rabbit]`, `NOT namespace:datadog NOT namespace:rabbit`},
		{"Splunk Enterprise", buildSplunkMetricMatcher,
			`k8s.namespace.name IN ("datadog", "rabbit")`, `NOT k8s.namespace.name IN ("datadog", "rabbit")`},
		{"Elasticsearch", func(m LabelMatcher) (string, error) {
			body, err := (&ElasticSaasMetricSource{}).buildESMetricsItemBody(QueryItem{LabelMatchers: []LabelMatcher{m}})
			if err != nil {
				return "", err
			}
			b, err := json.Marshal(body)
			return string(b), err
		}, `{"terms":{"namespace":["datadog","rabbit"]}}`,
			`"must_not":[{"bool":{"minimum_should_match":1,"should":[{"terms":{"namespace.keyword":["datadog","rabbit"]}},{"terms":{"namespace":["datadog","rabbit"]}}]}}]`},
	}
	for _, r := range renderers {
		t.Run(r.name, func(t *testing.T) {
			got, err := r.render(in)
			require.NoError(t, err)
			assert.Contains(t, got, r.in)

			got, err = r.render(notIn)
			require.NoError(t, err)
			assert.Contains(t, got, r.notIn)

			_, err = r.render(LabelMatcher{Label: "namespace", Operator: "_in"})
			assert.Error(t, err, "a list with no values must be refused, not rendered as an empty match")
		})
	}
}

// The rendered string, not just the matcher array, must parse: values are quoted for
// RE2 and then for the PromQL string, so `a.b` matches only itself (#42845 review).
func TestLabelMatcherLists_PromQLParsesAndMatchesExactly(t *testing.T) {
	expr, err := injectPromQLMatchers("up", []LabelMatcher{
		{Label: "instance", Operator: "_in", Values: []string{"10.0.0.1:9100", "a+b", `c"d\e`}},
		{Label: "job", Operator: "_not_in", Values: []string{"x.y"}},
	}, nil)
	require.NoError(t, err)

	parsed, err := parser.NewParser(parser.Options{}).ParseExpr(expr)
	require.NoError(t, err, expr)
	sel, ok := parsed.(*parser.VectorSelector)
	require.True(t, ok)

	byName := map[string]bool{}
	for _, m := range sel.LabelMatchers {
		switch m.Name {
		case "instance":
			byName["instance"] = true
			for _, v := range []string{"10.0.0.1:9100", "a+b", `c"d\e`} {
				assert.True(t, m.Matches(v), "%s should match %q", expr, v)
			}
			for _, v := range []string{"10x0x0x1:9100", "aab", "10.0.0.1:9100x"} {
				assert.False(t, m.Matches(v), "%s should not match %q", expr, v)
			}
		case "job":
			byName["job"] = true
			assert.False(t, m.Matches("x.y"))
			assert.True(t, m.Matches("xzy"), "the dot is literal")
		}
	}
	assert.Len(t, byName, 2)
}

// The older comma-separated Value still works where a source already took it, and
// Values wins over it, so a value carrying a comma is listed whole.
func TestLabelMatcherLists_ValuesWinOverCommaValue(t *testing.T) {
	got, err := buildSplunkMetricMatcher(LabelMatcher{Label: "team", Operator: "_in", Value: "a,b"})
	require.NoError(t, err)
	assert.Equal(t, `team IN ("a", "b")`, got)

	got, err = buildSplunkMetricMatcher(LabelMatcher{Label: "team", Operator: "_in", Values: []string{"a,b", "c"}})
	require.NoError(t, err)
	assert.Equal(t, `team IN ("a,b", "c")`, got)

	_, err = datadogMatcherClause(LabelMatcher{Label: "team", Operator: "_in", Values: []string{"a,b"}})
	assert.Error(t, err, "Datadog writes tag values unquoted, so a comma inside one must be refused")
}

// A log source that does not render _in / _not_in gets them as an OR of _eq / an AND
// of _neq; one that does gets them unchanged.
func TestExpandListOperators(t *testing.T) {
	where := query.QueryWhereClause{Binary: query.BinaryWhereClause{
		"namespace": {query.In: []any{"datadog", "rabbit"}},
		"pod":       {query.NotIn: []any{"a", "b"}},
		"app":       {query.Eq: "web"},
	}}

	got := expandListOperators(where, &LokiSource{})
	want := query.QueryWhereClause{And: []query.QueryWhereClause{
		{Binary: query.BinaryWhereClause{"app": {query.Eq: "web"}}},
		{Or: []query.QueryWhereClause{
			{Binary: query.BinaryWhereClause{"namespace": {query.Eq: "datadog"}}},
			{Binary: query.BinaryWhereClause{"namespace": {query.Eq: "rabbit"}}},
		}},
		{And: []query.QueryWhereClause{
			{Binary: query.BinaryWhereClause{"pod": {query.Nq: "a"}}},
			{Binary: query.BinaryWhereClause{"pod": {query.Nq: "b"}}},
		}},
	}}
	assert.Equal(t, want, got)

	assert.Equal(t, where, expandListOperators(where, &OtelClickhouseLogSource{}), "a source that renders lists gets them unchanged")

	nested := query.QueryWhereClause{Or: []query.QueryWhereClause{{Binary: query.BinaryWhereClause{"ns": {query.In: []any{"x"}}}}}}
	assert.Equal(t, query.QueryWhereClause{Or: []query.QueryWhereClause{{Binary: query.BinaryWhereClause{"ns": {query.Eq: "x"}}}}},
		expandListOperators(nested, &LokiSource{}))
}
