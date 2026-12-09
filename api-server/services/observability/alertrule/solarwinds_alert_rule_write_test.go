package alertrule

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A real getAlertDefinitionById result from the na-01 dev organisation, with its
// ids made synthetic. Its condition — AVG(metric over 5m) > 5 — is the shape every
// alert in that organisation has.
func loadSolarWindsDefinition(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/solarwinds_alert_definition.json")
	require.NoError(t, err)
	var definition map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &definition))
	return definition
}

func withField(t *testing.T, definition map[string]json.RawMessage, field string, value any) map[string]json.RawMessage {
	t.Helper()
	out := make(map[string]json.RawMessage, len(definition))
	for k, v := range definition {
		out[k] = v
	}
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	out[field] = raw
	return out
}

func TestSolarWindsDefinitionInput(t *testing.T) {
	definition := loadSolarWindsDefinition(t)

	input, err := solarWindsDefinitionInput(definition)
	require.NoError(t, err)

	// Notification wiring and every scalar the update would otherwise clear are
	// carried over exactly as read.
	for _, field := range []string{"actions", "name", "description", "severity", "noDataResetSeconds",
		"triggerDelaySeconds", "triggerResetActions", "runbookLink", "templateId", "enabled"} {
		assert.JSONEq(t, string(definition[field]), string(input[field].(json.RawMessage)), field)
	}
	// Not part of AlertDefinitionInput: SolarWinds derives them.
	assert.NotContains(t, input, "conditionType")
	assert.NotContains(t, input, "targetEntityTypes")
	assert.NotContains(t, input, "flatCondition")

	encoded, err := json.Marshal(input["condition"])
	require.NoError(t, err)
	var condition []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &condition))
	require.Len(t, condition, 5)

	// The input numbers nodes with integers (a uuid is rejected with "Int cannot
	// represent non-integer value"), and operands point at those numbers in order.
	root := condition[0]
	assert.Equal(t, float64(1), root["id"])
	assert.Equal(t, "binaryOperator", root["type"])
	assert.Equal(t, ">", root["operator"])
	assert.Equal(t, []any{float64(2), float64(3)}, root["operandIds"])

	byID := map[float64]map[string]any{}
	for _, node := range condition {
		byID[node["id"].(float64)] = node
		// Null fields are left out rather than sent as explicit nulls.
		for key, value := range node {
			assert.NotNil(t, value, "node %v field %s", node["id"], key)
		}
	}
	aggregation := byID[2]
	assert.Equal(t, "AVG", aggregation["operator"])
	assert.Equal(t, []any{float64(4), float64(5)}, aggregation["operandIds"])
	assert.Equal(t, "5", byID[3]["value"])
	assert.Equal(t, "k8s.node.cpu.utilization", byID[4]["fieldName"])
	assert.Equal(t, map[string]any{"types": []any{"KubernetesNode"}, "query": "clusterUid:nudgebee",
		"fields": nil, "ids": nil}, byID[4]["entityFilter"])
	assert.Equal(t, "5m", byID[5]["value"])
}

// A shape not proven to round-trip is refused before anything is sent, because
// the write input has fields the read cannot return and they would be dropped.
func TestSolarWindsDefinitionInputRefusesUnprovenShapes(t *testing.T) {
	definition := loadSolarWindsDefinition(t)

	_, err := solarWindsDefinitionInput(withField(t, definition, "conditionType", "LOG"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `condition type "LOG"`)

	var nodes []map[string]any
	require.NoError(t, json.Unmarshal(definition["flatCondition"], &nodes))
	nodes[3]["value"].(map[string]any)["type"] = "logQuery"
	_, err = solarWindsDefinitionInput(withField(t, definition, "flatCondition", nodes))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"logQuery" node`)
}

func TestSolarWindsMetricFilterInputRebuildsTheTree(t *testing.T) {
	flat := json.RawMessage(`[
		{"id":"f1","links":[{"name":"children","values":["f2","f3"]}],"value":{"operation":"AND"}},
		{"id":"f2","links":[],"value":{"operation":"EQ","propertyName":"k8s.cluster.name","propertyValue":"a"}},
		{"id":"f3","links":[],"value":{"operation":"IN","propertyName":"ns","propertyValues":["x","y"],"propertyValue":null}}
	]`)
	tree, err := solarWindsMetricFilterInput(flat)
	require.NoError(t, err)

	encoded, err := json.Marshal(tree)
	require.NoError(t, err)
	assert.JSONEq(t, `{"operation":"AND","children":[
		{"operation":"EQ","propertyName":"k8s.cluster.name","propertyValue":"a"},
		{"operation":"IN","propertyName":"ns","propertyValues":["x","y"]}]}`, string(encoded))
}

// A metric filter that differs only in formatting is the same condition.
func TestSolarWindsSameConditionIgnoresMetricFilterFormatting(t *testing.T) {
	condition := func(filter string) json.RawMessage {
		return json.RawMessage(`[{"id":"n1","links":[],"value":{"type":"metricField","fieldName":"m","metricFilter":` + filter + `}}]`)
	}
	compact := condition(`[{"id":"f1","links":[],"value":{"operation":"IN","propertyName":"ns","propertyValues":["a","b"]}}]`)
	spaced := condition(`[{"id":"f9","links":[],"value":{"propertyValues": [ "a", "b" ], "propertyName": "ns", "operation": "IN"}}]`)
	changed := condition(`[{"id":"f1","links":[],"value":{"operation":"IN","propertyName":"ns","propertyValues":["a","c"]}}]`)

	assert.True(t, solarWindsSameCondition(compact, spaced))
	assert.False(t, solarWindsSameCondition(compact, changed))
}

// SolarWinds mints new node ids on every read, so the post-write check compares
// the condition's structure. A changed threshold must still be caught.
func TestSolarWindsCheckOnlyEnabledChanged(t *testing.T) {
	before := loadSolarWindsDefinition(t)

	var nodes []map[string]any
	require.NoError(t, json.Unmarshal(before["flatCondition"], &nodes))
	renamed := strings.NewReplacer("bbbbbbbb-", "cccccccc-")
	remintedRaw := renamed.Replace(string(before["flatCondition"]))
	reminted := withField(t, before, "enabled", false)
	reminted["flatCondition"] = json.RawMessage(remintedRaw)

	assert.NoError(t, solarWindsCheckOnlyEnabledChanged(before, reminted, false),
		"re-minted node ids are not a change")

	assert.ErrorContains(t, solarWindsCheckOnlyEnabledChanged(before, reminted, true),
		"enabled flag did not change")

	nodes[2]["value"].(map[string]any)["value"] = "50"
	threshold := withField(t, reminted, "flatCondition", nodes)
	assert.ErrorContains(t, solarWindsCheckOnlyEnabledChanged(before, threshold, false), "flatCondition")

	noActions := withField(t, reminted, "actions", []any{})
	err := solarWindsCheckOnlyEnabledChanged(before, noActions, false)
	assert.ErrorContains(t, err, "actions")
	assert.ErrorContains(t, err, "switched off")
}

// fakeSolarWinds holds one alert and answers the read and update documents the
// way /v1/tfproxy does, recording each update it receives.
type fakeSolarWinds struct {
	mu         sync.Mutex
	definition map[string]json.RawMessage
	updates    []map[string]any
	// mutate, when set, changes the stored alert on update beyond enabled, to
	// stand in for a write that lost something.
	mutate func(map[string]json.RawMessage)
}

func (f *fakeSolarWinds) serve(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var request solarWindsGraphQLRequest
		require.NoError(t, json.Unmarshal(raw, &request))
		require.Equal(t, swoAlertDocuments[request.OperationName], request.Query)

		f.mu.Lock()
		defer f.mu.Unlock()
		switch request.OperationName {
		case swoOpUpdateAlertDefinition:
			variables := request.Variables.(map[string]any)
			f.updates = append(f.updates, variables)
			enabled := variables["definition"].(map[string]any)["enabled"]
			f.definition["enabled"], _ = json.Marshal(enabled)
			if f.mutate != nil {
				f.mutate(f.definition)
			}
			_, _ = w.Write([]byte(`{"data":{"alertMutations":{"updateAlertDefinition":{}}}}`))
		default:
			body, _ := json.Marshal(map[string]any{"data": map[string]any{"alertQueries": map[string]any{
				"alertDefinitions": map[string]any{"alertDefinitions": []any{f.definition}}}}})
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestSetSolarWindsAlertEnabled(t *testing.T) {
	conn := solarWindsConn{APIToken: "t", DataCenter: "na-01"}

	t.Run("switches off and reports the previous state", func(t *testing.T) {
		fake := &fakeSolarWinds{definition: loadSolarWindsDefinition(t)}
		withSolarWindsEndpoint(t, fake.serve(t).URL)

		result, err := setSolarWindsAlertEnabled(conn, "aaaaaaaa-0000-0000-0000-000000000002", false)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"enabled": true}, result.Previous)
		require.Len(t, fake.updates, 1)
		assert.Equal(t, "aaaaaaaa-0000-0000-0000-000000000002", fake.updates[0]["updateAlertDefinitionId"])
		definition := fake.updates[0]["definition"].(map[string]any)
		assert.Equal(t, false, definition["enabled"])
		assert.Len(t, definition["actions"], 2, "notification actions are sent back unchanged")
	})

	t.Run("already in the requested state: no write", func(t *testing.T) {
		fake := &fakeSolarWinds{definition: loadSolarWindsDefinition(t)}
		withSolarWindsEndpoint(t, fake.serve(t).URL)

		_, err := setSolarWindsAlertEnabled(conn, "aaaaaaaa-0000-0000-0000-000000000002", true)
		require.NoError(t, err)
		assert.Empty(t, fake.updates)
	})

	t.Run("a write that changed more than enabled is reported", func(t *testing.T) {
		fake := &fakeSolarWinds{definition: loadSolarWindsDefinition(t), mutate: func(d map[string]json.RawMessage) {
			d["actions"] = json.RawMessage(`[]`)
		}}
		withSolarWindsEndpoint(t, fake.serve(t).URL)

		// The switch landed, so its result comes back with the error for the
		// caller to record.
		result, err := setSolarWindsAlertEnabled(conn, "aaaaaaaa-0000-0000-0000-000000000002", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "actions")
		require.NotNil(t, result)
		assert.Equal(t, map[string]any{"enabled": true}, result.Previous)
	})

	t.Run("a write that did not switch the alert returns no result", func(t *testing.T) {
		fake := &fakeSolarWinds{definition: loadSolarWindsDefinition(t), mutate: func(d map[string]json.RawMessage) {
			d["enabled"] = json.RawMessage(`true`)
		}}
		withSolarWindsEndpoint(t, fake.serve(t).URL)

		result, err := setSolarWindsAlertEnabled(conn, "aaaaaaaa-0000-0000-0000-000000000002", false)
		assert.ErrorIs(t, err, errSolarWindsEnabledUnchanged)
		assert.Nil(t, result)
	})
}

// Only switching an alert on or off is accepted; anything else is refused with a
// reason before any credentials are looked up.
func TestSolarWindsWritesAreRefusedWithAReason(t *testing.T) {
	source := &SolarWindsAlertRuleSource{}

	_, err := source.CreateAlertRule(nil, AlertRuleConfig{Name: "x"})
	assert.ErrorContains(t, err, "create it in SolarWinds")

	err = source.DeleteAlertRule(nil, "acct-1", "id")
	assert.ErrorContains(t, err, "switch it off instead")

	_, err = source.UpdateAlertRule(nil, "id", AlertRuleConfig{Name: "x", Duration: "10m"})
	assert.ErrorIs(t, err, errSolarWindsOnlyEnable)

	off := false
	_, err = source.UpdateAlertRule(nil, "", AlertRuleConfig{SetEnabled: &off})
	assert.ErrorContains(t, err, "an alert id is required")
}

func TestSolarWindsRequestedEnabled(t *testing.T) {
	on := true
	got, err := solarWindsRequestedEnabled(AlertRuleConfig{SetEnabled: &on})
	require.NoError(t, err)
	assert.True(t, got)

	got, err = solarWindsRequestedEnabled(AlertRuleConfig{Restore: map[string]any{"enabled": false}})
	require.NoError(t, err)
	assert.False(t, got)
}
