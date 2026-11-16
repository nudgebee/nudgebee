package core

import (
	"fmt"
	"nudgebee/llm/attachments"
	"nudgebee/llm/prompts"
	"nudgebee/llm/tools/core" // Assuming this is the correct import path for toolcore
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// --- Mock Tools ---

// Mock standard tool
type mockStandardTool struct{}

func (m mockStandardTool) Name() string { return "standard_tool" }
func (m mockStandardTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}
func (m mockStandardTool) Description() string { return "A standard tool description." }
func (m mockStandardTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"query": {Type: core.ToolSchemaTypeString, Description: "The query string."},
		},
		Required: []string{"query"},
	}
}
func (m mockStandardTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	return core.NBToolResponse{Data: "Standard tool called"}, nil
}

// Mock multi-command tool
type mockMultiCommandTool struct{}

func (m mockMultiCommandTool) Name() string { return "multi_tool" }
func (m mockMultiCommandTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}
func (m mockMultiCommandTool) Description() string { return "A tool with multiple subcommands." }
func (m mockMultiCommandTool) InputSchema() core.ToolSchema {
	// For multi-command, the top-level schema might be less relevant,
	// as the input is expected to be JSON specifying command and args.
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "The subcommand to execute.",
				Enum:        []any{"sub1", "sub2"},
			},
			"args": {
				Type:        core.ToolSchemaTypeObject,
				Description: "Arguments for the subcommand.",
				Items: map[string]any{
					"arg1": core.ToolSchemaProperty{Type: core.ToolSchemaTypeString, Description: "First argument."},
					"arg2": core.ToolSchemaProperty{Type: core.ToolSchemaTypeInteger, Description: "Second argument.", Enum: []any{1, 2, 3}},
				},
			},
		},
	}
}
func (m mockMultiCommandTool) GetSubCommands() ([]core.NBToolCommand, error) {
	return []core.NBToolCommand{
		{
			Name:        "sub1",
			Description: "First subcommand.",
			InputSchema: core.ToolSchema{
				Type: core.ToolSchemaTypeObject,
				Properties: map[string]core.ToolSchemaProperty{
					"arg1": {Type: core.ToolSchemaTypeString, Description: "First argument."},
					"arg2": {Type: core.ToolSchemaTypeInteger, Description: "Second argument.", Enum: []any{1, 2, 3}},
				},
				Required: []string{"arg1"},
			},
		},
		{
			Name:        "sub2",
			Description: "Second subcommand, no args.",
			InputSchema: core.ToolSchema{
				Type:       core.ToolSchemaTypeObject,
				Properties: map[string]core.ToolSchemaProperty{},
			},
		},
	}, nil
}
func (m mockMultiCommandTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// In a real scenario, this would parse input.Command and input.Args
	return core.NBToolResponse{Data: "Multi tool called with command: " + input.Command}, nil
}

// --- Test Function ---

func TestGetPromptTemplateForMultiCommandTool(t *testing.T) {
	mockReq := NBAgentRequest{
		Query:          "Test query using tools",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
	}

	mockTools := []core.NBTool{
		mockStandardTool{},
		mockMultiCommandTool{},
	}

	prompt, err := UpdatePromptForMultiCommandTool(mockReq, mockTools, NBAgentPrompt{
		Examples: []NBAgentPromptExample{},
		Rag:      NBAgentPromptRag{},
		Role:     "Test Agent",
	})

	assert.NoError(t, err)
	assert.NotNil(t, prompt)

	promptTemplate := GetPromptTemplate(prompt, mockReq, AgentPlannerTypeReAct)

	// Format the prompt to get the final string (using dummy input for now)
	promptString, err := promptTemplate.Format(map[string]any{"input": mockReq.Query})
	assert.NoError(t, err)

	t.Log("Generated Prompt:\n", promptString) // Log the prompt for manual inspection

	// --- Assertions ---
	// Check for general multi-command instructions (should be wrapped in <instructions> because we updated GetPromptTemplate)
	assert.Contains(t, promptString, "<instructions>")
	assert.Contains(t, promptString, "When a tool requires a subcommand, you MUST respond *only* with a valid JSON object")
	assert.Contains(t, promptString, "`{\"command\": \"<subcommand_name>\", \"args\": {<arguments>}}`")
	assert.Contains(t, promptString, "Remember: For tools listed with subcommands, your response *must* be ONLY a JSON object")
	assert.Contains(t, promptString, "</instructions>")

	// Check standard tool description (should be wrapped in <tool_usage_instructions>)
	assert.Contains(t, promptString, "<tool_usage_instructions>")
	assert.Contains(t, promptString, "**standard_tool**")
	assert.Contains(t, promptString, "A standard tool description.")
	assert.Contains(t, promptString, "`query` (string) (required): The query string.")
	assert.Contains(t, promptString, "</tool_usage_instructions>")

	// Check multi-command tool description
	assert.Contains(t, promptString, "**multi_tool**")
	assert.Contains(t, promptString, "A tool with multiple subcommands.")
	assert.Contains(t, promptString, "**This tool uses subcommands.** Respond ONLY with JSON:")
	assert.Contains(t, promptString, "**Available Subcommands:**")

	// Check subcommand 1 details
	assert.Contains(t, promptString, "**sub1**: First subcommand.")
	assert.Contains(t, promptString, "`arg1` (string) (required): First argument.")
	assert.Contains(t, promptString, "`arg2` (integer): Second argument. (Enum: 1, 2, 3)") // Check enum formatting

	// Check subcommand 2 details
	assert.Contains(t, promptString, "**sub2**: Second subcommand, no args.")
	assert.Contains(t, promptString, "*No arguments required for this subcommand.*")

	// Check Output Format section (conditionally added for multi-tools)
	assert.Contains(t, promptString, "FINAL ANSWER REQUIREMENTS (CRITICAL):")
	assert.Contains(t, promptString, "If using a tool with subcommands, respond ONLY with a valid JSON object")
}

func TestGetPromptTemplateForReAct(t *testing.T) {
	mockReq := NBAgentRequest{
		Query:          "Test query for ReAct",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
	}

	p := NBAgentPrompt{
		Role: "Expert ReAct Agent",
		Instructions: []string{
			"Instruction 1",
			"Instruction 2",
		},
		Constraints: []string{
			"Constraint 1",
		},
		Schema: []string{
			"Schema 1",
		},
		ToolUsage: map[string][]string{
			"tool1": {"Usage 1"},
		},
		Examples: []NBAgentPromptExample{
			{
				Question:    "Question 1?",
				Answer:      "Final Answer 1",
				Explanation: "Thought 1",
			},
			{
				Question: "Question 2?",
				AnswerSteps: []NBAgentPromptExampleAnswerStep{
					{
						Tool:        "tool1",
						Input:       "input1",
						Explanation: "Step Thought 1",
					},
				},
				Explanation: "Example Plan 2",
			},
		},
		OutputFormat: "Custom Markdown",
	}

	promptTemplate := GetPromptTemplate(p, mockReq, AgentPlannerTypeReAct)
	promptString, err := promptTemplate.Format(map[string]any{"input": mockReq.Query})
	assert.NoError(t, err)

	fmt.Println("Generated ReAct Prompt:\n", promptString)

	// Verify sections are wrapped in XML tags
	assert.Contains(t, promptString, "<instructions>")
	assert.Contains(t, promptString, "- Instruction 1")
	assert.Contains(t, promptString, "</instructions>")

	assert.Contains(t, promptString, "<constraints>")
	assert.Contains(t, promptString, "- Constraint 1")
	assert.Contains(t, promptString, "</constraints>")

	assert.Contains(t, promptString, "<schema>")
	assert.Contains(t, promptString, "- Schema 1")
	assert.Contains(t, promptString, "</schema>")

	assert.Contains(t, promptString, "<tool_usage_instructions>")
	assert.Contains(t, promptString, "**tool1**")
	assert.Contains(t, promptString, "- Usage 1")
	assert.Contains(t, promptString, "</tool_usage_instructions>")

	// Verify examples are wrapped in XML tags
	assert.Contains(t, promptString, "<examples>")
	assert.Contains(t, promptString, "<example>")
	assert.Contains(t, promptString, "<question>Question 1?</question>")
	assert.Contains(t, promptString, "<answer>")
	assert.Contains(t, promptString, "<final_answer>")
	assert.Contains(t, promptString, "<thought>Thought 1</thought>")
	assert.Contains(t, promptString, "<content>Final Answer 1</content>")
	assert.Contains(t, promptString, "</final_answer>")
	assert.Contains(t, promptString, "</answer>")
	assert.Contains(t, promptString, "</example>")

	assert.Contains(t, promptString, "<question>Question 2?</question>")
	assert.Contains(t, promptString, "<thought>Example Plan 2</thought>") // Top level explanation
	assert.Contains(t, promptString, "<thought_action>")
	assert.Contains(t, promptString, "<thought>Step Thought 1</thought>")
	assert.Contains(t, promptString, "<action>")
	assert.Contains(t, promptString, "<tool_name>tool1</tool_name>")
	assert.Contains(t, promptString, "<tool_input>input1</tool_input>")
	assert.Contains(t, promptString, "</action>")
	assert.Contains(t, promptString, "</thought_action>")
	assert.Contains(t, promptString, "</examples>")
}

func TestGetPromptTemplateForOrchestrating(t *testing.T) {
	mockReq := NBAgentRequest{
		Query:          "Test query for orchestrating agent",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
	}

	p := NBAgentPrompt{
		Role: "Expert Orchestrating Agent",
		Instructions: []string{
			"Instruction 1",
		},
		Examples: []NBAgentPromptExample{
			{
				Question: "Question 1?",
				Answer:   "Final Answer 1",
			},
		},
	}

	promptTemplate := GetPromptTemplate(p, mockReq, AgentPlannerTypeOrchestrating)
	promptString, err := promptTemplate.Format(map[string]any{"input": mockReq.Query})
	assert.NoError(t, err)

	// Verify sections are not wrapped in XML tags for orchestrating agents.
	assert.NotContains(t, promptString, "<instructions>")
	assert.Contains(t, promptString, "Instructions:")
	assert.Contains(t, promptString, "- Instruction 1")

	// Verify examples are not wrapped in XML tags for orchestrating agents.
	assert.NotContains(t, promptString, "<examples>")
	assert.Contains(t, promptString, "Examples:")
	assert.Contains(t, promptString, "question: Question 1?")
	assert.Contains(t, promptString, "answer: Final Answer 1")

	// No image instructions when no images
	assert.NotContains(t, promptString, "Image Analysis Instructions")
}

func TestGetPromptTemplate_ImageInstructions_Orchestrating(t *testing.T) {
	mockReq := NBAgentRequest{
		Query:          "What's wrong with this pod?",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
		Images: []attachments.ImageAttachment{
			{Data: "dGVzdA==", MIMEType: "image/png"},
		},
	}

	p := NBAgentPrompt{
		Role:         "K8s Debug Agent",
		Instructions: []string{"Debug Kubernetes issues"},
	}

	promptTemplate := GetPromptTemplate(p, mockReq, AgentPlannerTypeOrchestrating)
	promptString, err := promptTemplate.Format(map[string]any{"input": mockReq.Query})
	assert.NoError(t, err)

	// Should contain image analysis instructions without XML wrappers.
	assert.Contains(t, promptString, "Image Analysis Instructions:")
	assert.Contains(t, promptString, "attached image(s)")
	assert.Contains(t, promptString, "extract all visible technical details")
	assert.Contains(t, promptString, "first-class evidence")
	assert.NotContains(t, promptString, "<image_analysis_instructions>")
}

func TestGetPromptTemplate_ImageInstructions_ReAct(t *testing.T) {
	mockReq := NBAgentRequest{
		Query:          "Check this error screenshot",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
		Images: []attachments.ImageAttachment{
			{URL: "https://example.com/screenshot.png", MIMEType: "image/png"},
		},
	}

	p := NBAgentPrompt{
		Role:         "Debug Agent",
		Instructions: []string{"Investigate errors"},
	}

	promptTemplate := GetPromptTemplate(p, mockReq, AgentPlannerTypeReAct)
	promptString, err := promptTemplate.Format(map[string]any{"input": mockReq.Query})
	assert.NoError(t, err)

	// Should contain image analysis instructions wrapped in XML tags for ReAct
	assert.Contains(t, promptString, "<image_analysis_instructions>")
	assert.Contains(t, promptString, "</image_analysis_instructions>")
	assert.Contains(t, promptString, "attached image(s)")
	assert.Contains(t, promptString, "error codes, metric values")
}

// TestDefaultReactOutputFormat_UsesCanonicalHeader guards against a class of
// data-quality bug where a ReAct agent with no explicit OutputFormat gets
// injected the default template that used to hardcode `### Causality Chain
// (5-Whys)`. That header is on planner_react_3_base.txt's forbidden-variant
// list; downstream DB consumers pattern-match on the canonical
// `### Causality Chain (Root Cause)`. The formatter (which would rewrite the
// variant) only runs on multi-agent turns per executor.go:1035, so single-agent
// orchestrator turns leaked ~80 responses/week with the un-normalized header
// until this test's underlying fix landed.
func TestDefaultReactOutputFormat_UsesCanonicalHeader(t *testing.T) {
	// Empty OutputFormat + ReAct planner → defaultReactOutputFormat is injected.
	p := NBAgentPrompt{
		Role:         "Investigation Agent",
		Instructions: []string{"Do the thing"},
	}
	req := NBAgentRequest{
		Query:          "why is the pod restarting",
		AccountId:      uuid.NewString(),
		ConversationId: uuid.NewString(),
		UserId:         uuid.NewString(),
		MessageId:      uuid.NewString(),
	}

	promptTemplate := GetPromptTemplate(p, req, AgentPlannerTypeReAct3)
	promptString, err := promptTemplate.Format(map[string]any{"input": req.Query})
	assert.NoError(t, err)

	assert.Contains(t, promptString, "### Causality Chain (Root Cause)",
		"canonical Causality Chain header must be present in the default ReAct output format")
	// Forbid the OLD un-normalized variant everywhere in the injected prompt.
	assert.NotContains(t, promptString, "### Causality Chain (5-Whys)",
		"forbidden variant `(5-Whys)` must not appear in the default output format — downstream DB consumers pattern-match on `(Root Cause)`")
	assert.NotContains(t, promptString, "### Causality Chain (Five Whys)",
		"forbidden variant `(Five Whys)` must not appear either")
}

func TestGetPromptTemplate_ExamplesWithoutQuestion(t *testing.T) {
	p := NBAgentPrompt{
		Role: "Custom Agent",
		Examples: []NBAgentPromptExample{
			{
				Answer: "Here is an example response snippet.",
			},
			{
				Question: "How do I check memory?",
				Answer:   "Run free -m",
			},
		},
	}
	req := NBAgentRequest{
		Query: "help me with memory",
	}

	// ReAct style
	promptTemplate := GetPromptTemplate(p, req, AgentPlannerTypeReAct3)
	promptString, err := promptTemplate.Format(map[string]any{"input": req.Query})
	assert.NoError(t, err)
	assert.Contains(t, promptString, "<examples>")
	assert.Contains(t, promptString, "<content>Here is an example response snippet.</content>")
	assert.Contains(t, promptString, "<question>How do I check memory?</question>")
	assert.Contains(t, promptString, "<content>Run free -m</content>")

	// Non-ReAct style
	promptTemplateNonReact := GetPromptTemplate(p, req, AgentPlannerTypeCustom)
	promptStringNonReact, err := promptTemplateNonReact.Format(map[string]any{"input": req.Query})
	assert.NoError(t, err)
	assert.Contains(t, promptStringNonReact, "Examples:")
	assert.Contains(t, promptStringNonReact, "answer: Here is an example response snippet.")
	assert.Contains(t, promptStringNonReact, "question: How do I check memory?")
	assert.Contains(t, promptStringNonReact, "answer: Run free -m")
}

// With the NUBI_RUNBOOK_STEPS flag off, the answer format the agent is given has nothing of the
// runbook-steps feature, and with it on the section and the escalation line are there.
func TestDefaultReactOutputFormat_RunbookStepsFollowsTheFlag(t *testing.T) {
	off := prompts.ApplyRunbookSteps(defaultReactOutputFormat, false)
	for _, forbidden := range []string{"Runbook Steps", "📖", "Escalation rule", "done or skipped", "another procedure", "a person must decide", "⟦rb⟧", "⟦/rb⟧"} {
		assert.NotContains(t, off, forbidden)
	}
	assert.Contains(t, off, "**CRITICAL: Citation Format Rule**", "the rest of the format is untouched")

	on := prompts.ApplyRunbookSteps(defaultReactOutputFormat, true)
	assert.Contains(t, on, "### 📖 Runbook Steps")
	assert.Contains(t, on, "Escalation rule:")
	// #40555: a hand-off to another procedure is followed, and a person's decision is not taken.
	assert.Contains(t, on, "A step that sends you to another procedure is a step: load that procedure with load_skills")
	assert.Contains(t, on, "stop at that step and ask instead of deciding it yourself")
	assert.False(t, strings.Contains(on, "⟦rb⟧") || strings.Contains(on, "⟦/rb⟧"), "no markers left")
}

// GetPromptTemplate, the form every caller without a flag read uses, never carries the section.
func TestGetPromptTemplate_DefaultsToNoRunbookSteps(t *testing.T) {
	render := func(runbookSteps bool) string {
		msgs, err := GetPromptTemplateWithRunbookSteps(NBAgentPrompt{Role: "an SRE"}, NBAgentRequest{}, AgentPlannerTypeReAct3, runbookSteps).Format(map[string]any{"history": ""})
		assert.NoError(t, err)
		return msgs
	}
	assert.NotContains(t, render(false), "Runbook Steps")
	assert.Contains(t, render(true), "Runbook Steps")
	defaultRender, err := GetPromptTemplate(NBAgentPrompt{Role: "an SRE"}, NBAgentRequest{}, AgentPlannerTypeReAct3).Format(map[string]any{"history": ""})
	assert.NoError(t, err)
	assert.Equal(t, render(false), defaultRender)
}
