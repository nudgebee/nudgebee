package events

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildAuthoredEvidenceReadsTheFieldsForThePickedType(t *testing.T) {
	evidence := buildAuthoredEvidence(map[string]any{
		"type":     "markdown",
		"title":    "  Rollout blocked  ",
		"severity": "Critical",
		"content":  "The new pods never became ready.",
	})

	assert.Equal(t, "markdown", evidence.Type)
	assert.Equal(t, "Rollout blocked", evidence.Title)
	assert.Equal(t, "Critical", evidence.Severity)
	assert.Equal(t, "The new pods never became ready.", evidence.Content)
}

func TestBuildAuthoredEvidenceAcceptsRealJsonValuesNotJustText(t *testing.T) {
	// The form sends a string, but a YAML- or Nubi-authored automation can pass
	// the real thing.
	evidence := buildAuthoredEvidence(map[string]any{
		"type":      "json",
		"json_data": map[string]any{"replicas": 3},
	})
	assert.Equal(t, `{"replicas":3}`, evidence.JsonData)

	table := buildAuthoredEvidence(map[string]any{
		"type":    "table",
		"headers": []any{"Pod", "Reason"},
		"rows":    []any{[]any{"api-7f9", "CrashLoopBackOff"}},
	})
	assert.Equal(t, []string{"Pod", "Reason"}, table.Headers)
	assert.Equal(t, `[["api-7f9","CrashLoopBackOff"]]`, table.Rows)
}

func TestInputSchemaOffersOnlyDisplayableTypes(t *testing.T) {
	schema := (&EventsAddEvidenceTask{}).InputSchema()

	typeProp := schema.Properties["type"]
	assert.Equal(t, []string{"markdown", "json", "table", "html"}, typeProp.Options)
	// Neither required nor defaulted: the builder stamps defaults onto a step as
	// soon as it is opened, so either would make an automation written before
	// this form existed unsavable the moment someone looks at it.
	assert.False(t, typeProp.Required)
	assert.Nil(t, typeProp.Default)

	for field, expectedTypes := range map[string][]string{
		"content":   {"markdown", "html"},
		"json_data": {"json"},
		"headers":   {"table"},
		"rows":      {"table"},
	} {
		prop := schema.Properties[field]
		require.NotNilf(t, prop.VisibleWhen, "%s should only show for its own type", field)
		assert.Equal(t, "type", prop.VisibleWhen.Field)
		assert.Equal(t, expectedTypes, prop.VisibleWhen.Value)
		require.NotNilf(t, prop.RequiredWhen, "%s should be required for its own type", field)
		assert.Equal(t, expectedTypes, prop.RequiredWhen.Value)
	}

	// html is skipped by the RCA prompt and by notifications, so the form has
	// to tell an author before they put a finding in one.
	assert.Contains(t, schema.Properties["content"].Description, "not read by AI analysis or notifications")

	// Picking a type has to clear a legacy step's array, or it would keep
	// winning over every field the author just filled in.
	evidences := schema.Properties["evidences"]
	assert.True(t, evidences.Hidden)
	assert.Equal(t, []string{"type"}, evidences.DependsOn)
}

func TestInputSchemaValidatesAuthoredAndLegacyParams(t *testing.T) {
	schema := (&EventsAddEvidenceTask{}).InputSchema()

	require.NoError(t, schema.Validate(map[string]any{
		"event_id": "e1", "type": "markdown", "content": "body",
	}))
	require.NoError(t, schema.Validate(map[string]any{
		"event_id": "e1", "type": "table", "headers": []any{"Pod"}, "rows": `[["api-7f9"]]`,
	}))

	// An automation written before the form existed.
	require.NoError(t, schema.Validate(map[string]any{
		"event_id":  "e1",
		"evidences": []any{map[string]any{"type": "markdown"}},
	}))

	err := schema.Validate(map[string]any{"event_id": "e1", "type": "json"})
	require.ErrorContains(t, err, "json_data")
}

func TestBuildAuthoredEvidenceCarriesTheAuthorsHighlight(t *testing.T) {
	evidence := buildAuthoredEvidence(map[string]any{
		"type": "markdown", "summary": "3 pods never became ready", "severity": "Critical", "content": "body",
	})
	assert.Equal(t, "3 pods never became ready", evidence.Summary)
	assert.Equal(t, "Critical", evidence.Severity)
}

// Issue #41851: Validate runs the same evidence checks the run does.
func TestValidateAddEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		want   string
	}{
		{"table without headers", map[string]any{"type": "table", "rows": `[["a"]]`}, "headers are required for table evidence"},
		{"table without rows", map[string]any{"type": "table", "headers": []any{"Pod"}}, "rows must be a JSON array of arrays"},
		{"markdown without content", map[string]any{"type": "markdown"}, "content is required for markdown evidence"},
		{"invalid json", map[string]any{"type": "json", "json_data": "{not json"}, "json_data is not valid JSON"},
		{"unknown type", map[string]any{"type": "chart"}, "type must be one of"},
		{"html without content", map[string]any{"type": "html"}, "content is required for html evidence"},
		{"html over the limit", map[string]any{"type": "html", "content": "<p>" + strings.Repeat("a", maxHtmlEvidenceBytes) + "</p>"}, "over the 1048576 byte limit"},
		{"valid html", map[string]any{"type": "html", "content": "<html><body><p>Host down</p></body></html>"}, ""},
		{"unknown severity", map[string]any{"type": "markdown", "content": "c", "severity": "Low"}, "severity must be one of"},
		{"valid table", map[string]any{"event_id": "e1", "type": "table", "headers": []any{"Pod"}, "rows": `[["api-7f9"]]`}, ""},
		{"valid json", map[string]any{"type": "json", "json_data": `{"replicas": 3}`}, ""},
		{"no type", map[string]any{"event_id": "e1"}, ""},
		{"legacy evidences", map[string]any{"evidences": []any{map[string]any{"type": "markdown", "data": "x"}}}, ""},
		{"templated json", map[string]any{"type": "json", "json_data": "{{ Tasks.s.output }}"}, ""},
		{"templated event id is not a card field", map[string]any{"event_id": "{{ Inputs.event.id }}", "type": "markdown"}, "content is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAddEvidence(tc.params)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestBuildAuthoredEvidenceCarriesGroupAndVariant(t *testing.T) {
	evidence := buildAuthoredEvidence(map[string]any{
		"type": "html", "title": "Original alert email", "content": "<p>hi</p>",
		"group": "  alert-email-msg-1 ", "variant": " Original ",
	})
	assert.Equal(t, "alert-email-msg-1", evidence.Group)
	assert.Equal(t, "Original", evidence.Variant)
	require.NoError(t, validateAuthoredEvidence(evidence))
}

func TestValidateAuthoredEvidenceGroupingFields(t *testing.T) {
	base := map[string]any{"type": "markdown", "content": "body"}
	with := func(extra map[string]any) error {
		params := map[string]any{}
		for k, v := range base {
			params[k] = v
		}
		for k, v := range extra {
			params[k] = v
		}
		return validateAuthoredEvidence(buildAuthoredEvidence(params))
	}
	require.ErrorContains(t, with(map[string]any{"variant": "Summary"}), "needs a group")
	require.ErrorContains(t, with(map[string]any{"group": strings.Repeat("g", maxEvidenceGroupLength+1)}), "group is")
	require.ErrorContains(t, with(map[string]any{"group": "g", "variant": strings.Repeat("v", maxEvidenceVariantLength+1)}), "variant is")
	require.NoError(t, with(map[string]any{"group": "g"}))
}

func TestInputSchemaOffersGroupAndVariant(t *testing.T) {
	props := authoredEvidenceProperties()
	require.Contains(t, props, "group")
	require.Contains(t, props, "variant")
	assert.False(t, props["group"].Required)
	assert.False(t, props["variant"].Required)
}
