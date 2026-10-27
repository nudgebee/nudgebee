package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateCustomAgentPrompt(t *testing.T) {
	tools := []string{"kubectl_execute", "Loki_Query"}
	tests := []struct {
		name      string
		prompt    string
		previous  string
		tools     []string
		variables []string
		wantErr   string
	}{
		{name: "typed prompt", prompt: `{"role":"r","instructions":["a"],"tool_usage":{"kubectl_execute":["use it"]}}`, tools: tools},
		{name: "tool_usage key matches case-insensitively", prompt: `{"tool_usage":{"loki_query":["x"]}}`, tools: tools},
		{name: "plain text", prompt: "You are a helpful agent.", tools: tools},
		{name: "go template plain text", prompt: "{{if .query}}hi{{end}}", tools: tools},
		{name: "legacy wizard shape", prompt: `{"instructions":["a\nb"],"constraints":[""],"tool_usage":{"toolUsage":""},"examples":"q"}`, tools: tools},
		{name: "string tool_usage", prompt: `{"tool_usage":"use kubectl first"}`, tools: tools},
		{name: "nil tools skips tool_usage check", prompt: `{"tool_usage":{"ghost":["x"]}}`, tools: nil},
		{name: "invalid JSON", prompt: `{"role": "r",}`, tools: tools, wantErr: "not valid JSON"},
		{name: "unknown tool_usage key", prompt: `{"tool_usage":{"ghost_tool":["x"]}}`, tools: tools, wantErr: "ghost_tool"},
		{name: "unknown tool_usage key with no tools", prompt: `{"tool_usage":{"ghost_tool":["x"]}}`, tools: []string{}, wantErr: "ghost_tool"},
		{name: "final_answer tag", prompt: `{"instructions":["Wrap the reply in <final_answer>"]}`, tools: tools, wantErr: "<final_answer>"},
		{name: "closing action tag in plain text", prompt: "end every step with </ACTION>", tools: tools, wantErr: "</ACTION>"},
		{name: "unchanged prompt is not re-checked", prompt: `{"tool_usage":{"ghost_tool":["x"]},"instructions":["<thought>"]}`, previous: `{"tool_usage":{"ghost_tool":["x"]},"instructions":["<thought>"]}`, tools: tools},
		{name: "tag already stored passes when another field changes", prompt: `{"role":"new","examples":"<action>"}`, previous: `{"role":"old","examples":"<action>"}`, tools: tools},
		{name: "new tag fails when another tag was stored", prompt: `{"examples":"<action> <final_answer>"}`, previous: `{"examples":"<action>"}`, tools: tools, wantErr: "<final_answer>"},
		{name: "stored tool_usage key passes when another field changes", prompt: `{"role":"new","tool_usage":{"old_tool":["x"]}}`, previous: `{"role":"old","tool_usage":{"old_tool":["x"]}}`, tools: tools},
		{name: "new tool_usage key fails beside a stored one", prompt: `{"tool_usage":{"old_tool":["x"],"ghost":["y"]}}`, previous: `{"tool_usage":{"old_tool":["x"]}}`, tools: tools, wantErr: "ghost"},
		{name: "plain text starting with a brace stays plain text", prompt: "{role} answers briefly. Be kind.", previous: "{role} answers briefly.", tools: tools},
		{name: "JSON prompt edited into broken JSON", prompt: `{"role":`, previous: `{"role":"r"}`, tools: tools, wantErr: "not valid JSON"},
		{name: "markdown tool usage for an unknown tool", prompt: "## Tool Usage\n### ghost_tool\nuse it", tools: tools, wantErr: "ghost_tool"},
		{name: "markdown tool usage for an agent tool", prompt: "## Tool Usage\n### kubectl_execute\nuse it", tools: tools},
		{name: "markdown tool usage already stored", prompt: "## Role\nnew\n## Tool Usage\n### old_tool\nx", previous: "## Role\nold\n## Tool Usage\n### old_tool\nx", tools: tools},
		{name: "tag stored JSON-escaped by a Go client", prompt: "## Instructions\nWrap it in <final_answer>", previous: `{"instructions":["Wrap it in \u003cfinal_answer\u003e"]}`, tools: tools},
		{name: "new plain text starting with a brace", prompt: "{Role} You are a helpful assistant.", tools: tools},
		{name: "broken JSON with a quoted key", prompt: `{"role": `, tools: tools, wantErr: "not valid JSON"},
		{name: "JSON-escaped tag in a new prompt", prompt: `{"instructions":["Wrap it in \u003cfinal_answer\u003e"]}`, tools: tools, wantErr: "<final_answer>"},
		{name: "built-in variable", prompt: "Account {{ .account_id }} for {{.user_id}}", tools: tools},
		{name: "declared variable", prompt: "Team {{.team}}", tools: tools, variables: []string{"team"}},
		{name: "unknown variable", prompt: "Namespace {{.namespace}}", tools: tools, wantErr: "{{.namespace}}"},
		{name: "unknown variable already stored", prompt: "## Role\nnew\nNamespace {{.namespace}}", previous: "## Role\nold\nNamespace {{.namespace}}", tools: tools},
		{name: "foreign template text is not a variable", prompt: "Helm {{ .Values.image.tag }} and ${{ secrets.TOKEN }}", tools: tools},
		{name: "other angle brackets are fine", prompt: `{"instructions":["Use <pod-name> placeholders and <b>bold</b>"]}`, tools: tools},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCustomAgentPrompt(tt.prompt, tt.previous, tt.tools, tt.variables)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}
