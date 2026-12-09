package core

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmruntime "nudgebee/llm/llms/runtime"
)

func TestParsePromptToNBAgentPromptReadsStandardHeadings(t *testing.T) {
	text := `## Role
You are an SRE helper.

## Instructions
Check pods first.

Then read events.

## Constraints
Read only.

## Tool Usage
### kubectl_execute
use get
use describe

## Output Format
Markdown

## Examples
**Question:** why is the pod down?
**Answer:** it was OOMKilled
---
**Question:** list pods
**Answer Steps:**
1. Tool: kubectl_execute
   Input: get pods
`
	p := ParsePromptToNBAgentPrompt(text)
	assert.Equal(t, "an SRE helper", p.Role)
	assert.Equal(t, []string{"Check pods first.", "Then read events."}, p.Instructions)
	assert.Equal(t, []string{"Read only."}, p.Constraints)
	assert.Equal(t, map[string][]string{"kubectl_execute": {"use get\nuse describe"}}, p.ToolUsage)
	assert.Equal(t, "Markdown", p.OutputFormat)
	require.Len(t, p.Examples, 2)
	assert.Equal(t, "it was OOMKilled", p.Examples[0].Answer)
	assert.Equal(t, []NBAgentPromptExampleAnswerStep{{Tool: "kubectl_execute", Input: "get pods"}}, p.Examples[1].AnswerSteps)

	// Same headings, same result as the built-in agents' parser.
	builtin := ParsePromptToNBAgentPrompt(text)
	assert.Equal(t, builtin.Role, p.Role)
	assert.Equal(t, builtin.Instructions, p.Instructions)
	assert.Equal(t, builtin.Examples, p.Examples)
}

func TestParsePromptToNBAgentPromptDropsNothing(t *testing.T) {
	text := `# Deploy helper
You handle deployments.

## Background
We run three clusters.

## Tool Usage
Prefer read-only commands.
### kubectl_execute
use get

## Examples
Answer in two lines at most.
`
	p := ParsePromptToNBAgentPrompt(text)
	assert.Equal(t, []string{
		"# Deploy helper\nYou handle deployments.",
		"Background:\nWe run three clusters.",
		"Tool Usage:\nPrefer read-only commands.",
		"Examples:\nAnswer in two lines at most.",
	}, p.Instructions)
	assert.Equal(t, map[string][]string{"kubectl_execute": {"use get"}}, p.ToolUsage)
	assert.Empty(t, p.Examples)
}

func TestParsePromptToNBAgentPromptKeepsCodeFences(t *testing.T) {
	text := "Intro\n```bash\n## a shell comment\nls\n\nls -la\n```\n\n## Instructions\nRun:\n\n```yaml\na: 1\n\n---\nb: 2\n```\n"
	p := ParsePromptToNBAgentPrompt(text)
	assert.Equal(t, []string{
		"Intro\n```bash\n## a shell comment\nls\n\nls -la\n```",
		"Run:",
		"```yaml\na: 1\n\n---\nb: 2\n```",
	}, p.Instructions)
}

func TestParsePromptToNBAgentPromptExamplesLoseNothing(t *testing.T) {
	text := `## Examples
**Question:** q1
**Answer:** a1 with a table
| a | b |
|---|---|
| 1 | 2 |
---
some free note
---
**Question:** first line
second line of the question
**Answer:** a3
`
	p := ParsePromptToNBAgentPrompt(text)
	require.Len(t, p.Examples, 1)
	assert.Equal(t, "q1", p.Examples[0].Question)
	assert.Equal(t, "a1 with a table\n| a | b |\n|---|---|\n| 1 | 2 |", p.Examples[0].Answer)
	assert.Equal(t, []string{
		"Examples:\nsome free note",
		"Examples:\n**Question:** first line\nsecond line of the question\n**Answer:** a3",
	}, p.Instructions)
}

func TestParsePromptToNBAgentPromptRepeatedSections(t *testing.T) {
	p := ParsePromptToNBAgentPrompt("## Role\nYou are X\n\n## Role\nYou are Y\n\n## Output Format\nMarkdown\n\n## Output Format\nShort answers\n")
	assert.Equal(t, "X", p.Role)
	assert.Equal(t, []string{"Role:\nYou are Y"}, p.Instructions)
	assert.Equal(t, "Markdown\n\nShort answers", p.OutputFormat)
}

func TestParsePromptToNBAgentPromptCRLF(t *testing.T) {
	p := ParsePromptToNBAgentPrompt("## Role\r\nAn SRE helper\r\n\r\n## Instructions\r\nCheck pods.\r\nThen nodes.\r\n\r\nRead events.\r\n")
	assert.Equal(t, "An SRE helper", p.Role)
	assert.Equal(t, []string{"Check pods.\nThen nodes.", "Read events."}, p.Instructions)
}

func TestParsePromptToNBAgentPromptPlainText(t *testing.T) {
	p := ParsePromptToNBAgentPrompt("You are a helper.\nBe brief.\n\nNever delete.")
	assert.Equal(t, []string{"You are a helper.\nBe brief.", "Never delete."}, p.Instructions)
}

func TestCustomAgentMarkdownPromptReachesModelInSections(t *testing.T) {
	agent := &nbCustomAgent{agent: AgentDto{
		Name:         "md_agent",
		SystemPrompt: "## Role\nAn SRE helper\n\n## Instructions\nCheck pods first.\n\n## Output Format\nMarkdown\n",
	}}
	req := NBAgentRequest{Query: "q"}
	rendered, err := GetPromptTemplate(agent.GetSystemPrompt(nil, req), req, AgentPlannerTypeReAct).Format(map[string]any{"input": req.Query})
	require.NoError(t, err)
	assert.Contains(t, rendered, "You are An SRE helper.")
	assert.Contains(t, rendered, "<instructions>\n- Check pods first.\n")
	assert.NotContains(t, rendered, "Investigation Summary", "an output format in the prompt replaces the default investigation format")

	// Without one, a custom agent answers in Markdown, not the planner's investigation template.
	agent = &nbCustomAgent{agent: AgentDto{Name: "md_agent", SystemPrompt: "## Instructions\nCheck pods first.\n"}}
	prompt := agent.GetSystemPrompt(nil, req)
	assert.Equal(t, "Markdown", prompt.OutputFormat)
	rendered, err = GetPromptTemplate(prompt, req, AgentPlannerTypeReAct).Format(map[string]any{"input": req.Query})
	require.NoError(t, err)
	assert.NotContains(t, rendered, "Investigation Summary")

	// An agent managed by an extension (a bee) keeps the planner default.
	agent = &nbCustomAgent{agent: AgentDto{Name: "bee_agent", SystemPrompt: "Check pods first.", Config: map[string]any{"requires_extension": "bee"}}}
	assert.Empty(t, agent.GetSystemPrompt(nil, req).OutputFormat)
}

func TestCustomAgentMaxIterations(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		want   int
	}{
		{name: "not set", config: nil, want: 0},
		{name: "set (JSON number)", config: map[string]any{"max_turns": float64(12)}, want: 12},
		{name: "negative", config: map[string]any{"max_turns": float64(-3)}, want: 0},
		{name: "not a number", config: map[string]any{"max_turns": "12"}, want: 0},
		{name: "bee keeps its budget to its own runs", config: map[string]any{"max_turns": float64(30), "requires_extension": "bee"}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &nbCustomAgent{agent: AgentDto{Config: tt.config}}
			assert.Equal(t, tt.want, agent.GetMaxIterations())
		})
	}

	// The cap only lowers the server limit.
	low := &nbCustomAgent{agent: AgentDto{Config: map[string]any{"max_turns": float64(1)}}}
	assert.Equal(t, 1, resolveMaxIterations(low, NBAgentRequest{}))
	high := &nbCustomAgent{agent: AgentDto{Config: map[string]any{"max_turns": float64(100000)}}}
	assert.Equal(t, resolveMaxIterations(&nbCustomAgent{}, NBAgentRequest{}), resolveMaxIterations(high, NBAgentRequest{}))
}

// Memory and read-only are opt-in config switches; anything but true is off,
// and a bee never takes account memory.
func TestCustomAgentMemoryAndReadOnly(t *testing.T) {
	agent := func(config map[string]any) *nbCustomAgent { return &nbCustomAgent{agent: AgentDto{Config: config}} }
	assert.False(t, agent(nil).GetMemoryEnabled())
	assert.False(t, agent(nil).ReadOnly())
	assert.True(t, agent(map[string]any{"memory": true}).GetMemoryEnabled())
	assert.False(t, agent(map[string]any{"memory": "true"}).GetMemoryEnabled())
	assert.False(t, agent(map[string]any{"memory": true, "requires_extension": "bee"}).GetMemoryEnabled())
	assert.True(t, agent(map[string]any{"read_only": true}).ReadOnly())
	assert.False(t, ResolveAgentMemoryEnabled(agent(nil)))
}

func TestCustomAgentBuiltinVariablesMatchSubstitution(t *testing.T) {
	vars := (&nbCustomAgent{}).customPromptVariables(NBAgentRequest{})
	assert.ElementsMatch(t, customPromptBuiltinVariables, lo.Keys(vars))
}

func TestCustomAgentPromptVariables(t *testing.T) {
	tests := []struct {
		name   string
		prompt string
		want   []string
	}{
		{
			name:   "known variables filled, foreign templates kept",
			prompt: "Account {{.account_id}}. Helm {{ .Values.image.tag }}. Actions ${{ secrets.TOKEN }}. Jinja {{ name }}.",
			want:   []string{"Account acc-1.", "Helm {{ .Values.image.tag }}.", "Actions ${{ secrets.TOKEN }}.", "Jinja {{ name }}."},
		},
		{
			name:   "unknown variable kept as written",
			prompt: "Namespace {{ .namespace }} for {{ .user_id }}",
			want:   []string{"Namespace {{ .namespace }} for user-1"},
		},
		{
			name:   "declared variable has no value",
			prompt: "Team [{{.team}}]",
			want:   []string{"Team []"},
		},
		{
			name:   "query with quotes inside a JSON prompt",
			prompt: `{"instructions":["User asked: {{.query}}"]}`,
			want:   []string{`User asked: why is "api" down?`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &nbCustomAgent{agent: AgentDto{Name: "vars", SystemPrompt: tt.prompt, SystemPromptVariables: []string{"team"}}}
			req := NBAgentRequest{AccountId: "acc-1", UserId: "user-1", Query: `why is "api" down?`}
			rendered, err := GetPromptTemplate(agent.GetSystemPrompt(nil, req), req, AgentPlannerTypeReAct).Format(map[string]any{"input": req.Query})
			require.NoError(t, err)
			for _, w := range tt.want {
				assert.Contains(t, rendered, w)
			}
		})
	}
}

func TestCustomAgentModelTier(t *testing.T) {
	tests := []struct {
		config map[string]any
		want   llmruntime.ModelTier
	}{
		{config: nil, want: llmruntime.ModelTierReasoning},
		{config: map[string]any{"model_tier": "summary"}, want: llmruntime.ModelTierSummary},
		{config: map[string]any{"model_tier": " Retrieval "}, want: llmruntime.ModelTierRetrieval},
		{config: map[string]any{"model_tier": "decision"}, want: llmruntime.ModelTierReasoning},
		{config: map[string]any{"model_tier": 3}, want: llmruntime.ModelTierReasoning},
	}
	for _, tt := range tests {
		agent := &nbCustomAgent{agent: AgentDto{Config: tt.config}}
		assert.Equal(t, tt.want, agent.GetModelCategory(), "%v", tt.config)
	}
}
