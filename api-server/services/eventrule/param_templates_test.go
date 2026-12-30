package eventrule

import (
	"testing"

	"nudgebee/services/eventrule/playbooks"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each string param is rendered on its own. These pin what rules rely on.
func TestEvaluateRawParamsTemplates_PerValue(t *testing.T) {
	event := playbooks.PlaybookEvent{
		Labels:      map[string]string{"app": "checkout", "quoted": `a "b" \c`},
		Annotations: map[string]string{"summary": "disk full"},
	}
	outputs := map[string]any{"pods": []any{"p1", "p2"}}
	cases := []struct {
		name string
		in   map[string]any
		want map[string]any
	}{
		{"plain values untouched", map[string]any{"text": "abc\n", "n": 3, "on": true, "none": nil},
			map[string]any{"text": "abc\n", "n": float64(3), "on": true, "none": nil}},
		{"trailing newline kept", map[string]any{"q": "{{ labels.app }}\n"}, map[string]any{"q": "checkout\n"}},
		{"double quotes inside an expression", map[string]any{"v": `{{ labels.missing | default("N/A") }}`}, map[string]any{"v": "N/A"}},
		{"expression over several lines", map[string]any{"if": "{{\n  labels.app == 'checkout'\n}}"}, map[string]any{"if": "True"}},
		{"label with quotes and backslashes kept as is", map[string]any{"v": "{{ labels.quoted }}"}, map[string]any{"v": `a "b" \c`}},
		{"set used in the same value", map[string]any{"v": "{% set x = labels.app %}{{ x }}!"}, map[string]any{"v": "checkout!"}},
		{"tojson parsed back to a list", map[string]any{"pods": "{{ outputs.pods | tojson }}"}, map[string]any{"pods": []any{"p1", "p2"}}},
		{"nested maps and lists", map[string]any{"m": map[string]any{"a": "{{ annotations.summary }}", "l": []any{"{{ labels.app }}", 1}}},
			map[string]any{"m": map[string]any{"a": "disk full", "l": []any{"checkout", float64(1)}}}},
		{"keys never rendered", map[string]any{"{{ labels.app }}": "x"}, map[string]any{"{{ labels.app }}": "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluateRawParamsTemplates(tc.in, event, outputs, map[string]map[string]any{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEvaluateRawParamsTemplates_ForEachItem(t *testing.T) {
	got, err := evaluateRawParamsTemplatesWithExtraContext(map[string]any{"name": "{{ item.name }}"},
		playbooks.PlaybookEvent{}, map[string]any{}, map[string]map[string]any{}, map[string]any{"item": map[string]any{"name": "svc-a"}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"name": "svc-a"}, got)
}

func TestEvaluateRawParamsTemplates_NilParams(t *testing.T) {
	got, err := evaluateRawParamsTemplates(nil, playbooks.PlaybookEvent{}, map[string]any{}, map[string]map[string]any{})
	require.NoError(t, err)
	assert.Empty(t, got)
}
