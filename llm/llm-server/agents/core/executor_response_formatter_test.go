package core

import (
	"context"
	"testing"

	nbprompts "nudgebee/llm/prompts"

	"github.com/stretchr/testify/assert"
	"github.com/tmc/langchaingo/llms"
)

func TestIsSlackReqest(t *testing.T) {
	testCases := []struct {
		name      string
		sessionID string
		expected  bool
	}{
		{
			name:      "Valid Slack Channel ID with timestamp",
			sessionID: "C064YLRJAHG-1757766276.809109",
			expected:  true,
		},
		{
			name:      "Valid Slack Channel ID without timestamp",
			sessionID: "C064YLRJAHG",
			expected:  true,
		},
		{
			name:      "Valid Slack User ID",
			sessionID: "U024BE7LH",
			expected:  true,
		},
		{
			name:      "Valid ID with minimum length",
			sessionID: "W12345678",
			expected:  true,
		},
		{
			name:      "Empty Session ID",
			sessionID: "",
			expected:  false,
		},
		{
			name:      "Non-Slack ID",
			sessionID: "not-a-slack-id",
			expected:  false,
		},
		{
			name:      "ID with wrong prefix",
			sessionID: "X024BE7LH",
			expected:  false,
		},
		{
			name:      "ID too short",
			sessionID: "C1234567",
			expected:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			request := NBAgentRequest{SessionId: tc.sessionID}
			assert.Equal(t, tc.expected, isSlackRequest(request))
		})
	}
}

func TestResolvePlatform(t *testing.T) {
	testCases := []struct {
		name      string
		platform  string
		sessionID string
		expected  string
	}{
		{name: "explicit slack wins over a non-slack-shaped session id", platform: "slack", sessionID: "some-uuid-session", expected: PlatformSlack},
		{name: "explicit ms_teams wins over a slack-shaped session id", platform: "ms_teams", sessionID: "C064YLRJAHG-1757766276.809109", expected: PlatformMSTeams},
		{name: "explicit google_chat", platform: "google_chat", sessionID: "", expected: PlatformGoogleChat},
		{name: "explicit web", platform: "web", sessionID: "C064YLRJAHG", expected: PlatformWeb},
		{name: "unrecognized explicit value falls back to the session id guess", platform: "discord", sessionID: "C064YLRJAHG", expected: PlatformSlack},
		{name: "explicit value is normalized for case and whitespace", platform: "  Slack  ", sessionID: "some-uuid-session", expected: PlatformSlack},
		{name: "normalized value returned, not the original casing", platform: "MS_TEAMS", sessionID: "", expected: PlatformMSTeams},
		{name: "no explicit platform, slack-shaped session id", platform: "", sessionID: "C064YLRJAHG-1757766276.809109", expected: PlatformSlack},
		{name: "no explicit platform, teams 19: session id", platform: "", sessionID: "19:abcdef@thread.tacv2", expected: PlatformMSTeams},
		{name: "no explicit platform, teams a: session id", platform: "", sessionID: "a:abcdef", expected: PlatformMSTeams},
		{name: "no explicit platform, google chat session id", platform: "", sessionID: "spaces/AAAA/threads/BBBB", expected: PlatformGoogleChat},
		{name: "no explicit platform, unrecognized session id shape defaults to web", platform: "", sessionID: "not-a-known-shape", expected: PlatformWeb},
		{name: "no explicit platform, empty session id defaults to web", platform: "", sessionID: "", expected: PlatformWeb},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			request := NBAgentRequest{SessionId: tc.sessionID, Platform: tc.platform}
			assert.Equal(t, tc.expected, resolvePlatform(request))
		})
	}
}

func TestConvertMarkdownToSlackMarkdown(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Headings",
			input:    "# Title\n## Subtitle",
			expected: "*Title*\n*Subtitle*",
		},
		{
			name:     "Links",
			input:    "Here is a [link](https://example.com) to a website.",
			expected: "Here is a <https://example.com|link> to a website.",
		},
		{
			name:     "Strikethrough",
			input:    "This is ~~wrong~~ right.",
			expected: "This is ~wrong~ right.",
		},
		{
			name:     "Bold",
			input:    "This is **bold** and so is __this__.",
			expected: "This is *bold* and so is *this*.",
		},
		{
			name:     "Italic",
			input:    "This is *italic* and so is _this_.",
			expected: "This is _italic_ and so is _this_.",
		},
		{
			name:     "Bold and Italic",
			input:    "***This is both.***",
			expected: "_*This is both.*_",
		},
		{
			name:     "Inline code",
			input:    "Use the `my_function()` function.",
			expected: "Use the `my_function()` function.",
		},
		{
			name:     "Double-backtick GFM code span normalizes to single-backtick",
			input:    "The workload is in namespace ``prometheus``.",
			expected: "The workload is in namespace `prometheus`.",
		},
		{
			name:     "Double-backtick cell next to a single-backtick cell in a table",
			input:    "| Namespace | Pod |\n|---|---|\n| ``prometheus`` | `prometheus-0` |",
			expected: "| Namespace | Pod |\n|---|---|\n| `prometheus` | `prometheus-0` |",
		},
		{
			name:     "Single-backtick spans around a double-backtick span stay independent",
			input:    "`a` ``b`` `c`",
			expected: "`a` `b` `c`",
		},
		{
			name:     "Fenced code block strips language tag",
			input:    "```go\nfunc main() {\n\tfmt.Println(\"Hello, World!\")\n}\n```",
			expected: "```\nfunc main() {\n\tfmt.Println(\"Hello, World!\")\n}\n```",
		},
		{
			name:     "Fenced markdown block strips language tag, contents intact",
			input:    "```markdown\n# Automation\n**bold**\n```",
			expected: "```\n# Automation\n**bold**\n```",
		},
		{
			name:     "Fence with no language tag is unchanged",
			input:    "```\nplain code\n```",
			expected: "```\nplain code\n```",
		},
		{
			name:     "Single word content on its own line is not treated as a language tag",
			input:    "```\nyaml\nkey: val\n```",
			expected: "```\nyaml\nkey: val\n```",
		},
		{
			name:     "Markdown inside code block",
			input:    "```\n# This is not a heading\n**This is not bold**\n```",
			expected: "```\n# This is not a heading\n**This is not bold**\n```",
		},
		{
			name:     "Complex mixed content",
			input:    "# Report\nHere is the data you requested:\n\n- **Metric A**: 123\n- *Metric B*: 456\n\nSee `generate_report()` for details. [Dashboard](https://dashboard.link).",
			expected: "*Report*\nHere is the data you requested:\n\n- *Metric A*: 123\n- _Metric B_: 456\n\nSee `generate_report()` for details. <https://dashboard.link|Dashboard>.",
		},
		{
			name:     "Simple Bold Asterisk",
			input:    "**bold**",
			expected: "*bold*",
		},
		{
			name:     "Markdown in inline code",
			input:    "this is `**not bold**`",
			expected: "this is `**not bold**`",
		},
		{
			name:     "Markdown in fenced code",
			input:    "```\n**not bold**\n```",
			expected: "```\n**not bold**\n```",
		},
		{
			// Regression guard: "*_text_*" is redundant same-level GFM
			// emphasis - "*x*" and "_x_" both mean italic, nesting them
			// doesn't add bold. Before reNestedItalic existed, reItalic
			// captured "_John_" (underscores included) as flat content and
			// wrapped it again, producing "__John__" - invalid Slack syntax
			// that renders as bold, not italic.
			name:     "Single-asterisk wrapping a complete underscore span collapses to italic",
			input:    "This is *_John_* here.",
			expected: "This is _John_ here.",
		},
		{
			// Genuine GFM bold-italic ("**_text_**") must still convert
			// correctly: reBold consumes the whole span before
			// reNestedItalic ever sees it, so this is unaffected by the fix.
			name:     "Double-asterisk wrapping a complete underscore span stays bold+italic",
			input:    "This is **_John_** here.",
			expected: "This is *_John_* here.",
		},
		{
			// Plain single-asterisk italic (content isn't itself a
			// complete underscore span) is unaffected.
			name:     "Plain single-asterisk italic is unaffected",
			input:    "This is *plain* here.",
			expected: "This is _plain_ here.",
		},
		{
			// Plain snake_case content isn't itself wrapped in underscores
			// ("*my_bucket_name*", not "*_my_bucket_name_*"), so it doesn't
			// start with "_" and reNestedItalic never matches - falls
			// through to reItalic exactly as before, unaffected by the fix.
			name:     "Snake_case identifier in single asterisks is unaffected",
			input:    "Use *my_bucket_name* here.",
			expected: "Use _my_bucket_name_ here.",
		},
		{
			// reNestedItalic's content must allow underscores, not just
			// exclude them, or a redundant wrap around a multi-underscore
			// identifier (common in FinOps/technical content) skips the
			// collapse and falls to reItalic instead, producing invalid
			// "__my_bucket_name__" (bold) instead of italic.
			name:     "Single-asterisk wrapping an underscore span containing underscores still collapses to italic",
			input:    "This is *_my_bucket_name_* here.",
			expected: "This is _my_bucket_name_ here.",
		},
		{
			// A #task-<id> target only resolves in the app; as a Slack link
			// it shows up as raw "<#task-<id>|Shell Execute - E3>".
			name:     "Step citations keep only their label",
			input:    "1. [Shell Execute - E3](#task-a627508a-da6a-431a-8a21-ea8b4b54f54b) & [Events - E13](#task-E13) -> see [docs](https://example.com)",
			expected: "1. [Shell Execute - E3] & [Events - E13] -> see <https://example.com|docs>",
		},
		{
			name:     "Text in parentheses right after a step citation is not read as a link",
			input:    "cause [Tool - E3](#task-abc)(see docs) x",
			expected: "cause [Tool - E3](see docs) x",
		},
		{
			name:     "Step citation without a label is dropped",
			input:    "Ingress routes /status [](#task-E3).",
			expected: "Ingress routes /status .",
		},
		{
			name:     "Step citation inside inline code is left alone",
			input:    "Literal `[Tool - E1](#task-E1)` here.",
			expected: "Literal `[Tool - E1](#task-E1)` here.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := convertMarkdownToSlackMarkdown(tc.input, "")
			assert.Equal(t, tc.expected, actual)
		})
	}
}

// TestConvertMarkdownToSlackMarkdown_LinksStepCitations: with the app page
// known, a citation of a stored step links to that step there; an old
// step-number citation has no step to open and keeps its label.
func TestConvertMarkdownToSlackMarkdown_LinksStepCitations(t *testing.T) {
	const page = "https://app.example.com/ask-nudgebee?accountId=acc&session_id=C0123456789-1.2"
	input := "Pods are fine [Shell **Execute** - E3](#task-A627508A-da6a-431a-8a21-ea8b4b54f54b)(see note) and [Logs - E4](#task-E4), docs [here](https://example.com)."
	expected := "Pods are fine <" + page + "#task-A627508A-da6a-431a-8a21-ea8b4b54f54b|Shell **Execute** - E3>(see note) and [Logs - E4], docs <https://example.com|here>."
	assert.Equal(t, expected, convertMarkdownToSlackMarkdown(input, page))
}

// TestResolveEffectivePlannerType pins the declared→runtime planner mapping:
// Orchestrating and ReAct agents both execute via ReAct3; everything else runs
// as declared. Callers that reason about runtime behavior (prompt style,
// DisplayID assignment, response formatting) depend on this.
func TestResolveEffectivePlannerType(t *testing.T) {
	cases := []struct {
		declared AgentPlannerType
		want     AgentPlannerType
	}{
		{AgentPlannerTypeOrchestrating, AgentPlannerTypeReAct3},
		{AgentPlannerTypeReAct, AgentPlannerTypeReAct3},
		{AgentPlannerTypeReAct3, AgentPlannerTypeReAct3},
		{AgentPlannerTypeTool, AgentPlannerTypeTool},
		{AgentPlannerTypeCustom, AgentPlannerTypeCustom},
		{AgentPlannerTypeClassification, AgentPlannerTypeClassification},
		{AgentPlannerTypeConversational, AgentPlannerTypeConversational},
	}
	for _, c := range cases {
		t.Run(string(c.declared), func(t *testing.T) {
			assert.Equal(t, c.want, resolveEffectivePlannerType(c.declared))
		})
	}
}

func toolStep(name, content string) ToolInvocation {
	return ToolInvocation{
		Call:     llms.ToolCall{FunctionCall: &llms.FunctionCall{Name: name}},
		Response: llms.ToolCallResponse{Content: content},
	}
}

// TestBuildStepReferenceParts_GuideForReAct3ExecutedAgents is the regression
// guard for the bug where orchestrating agents skipped the Step Reference Guide.
// An orchestrating agent resolves to the effective ReAct3 type and MUST get the
// guide (it assigns sequential DisplayIDs); a tool agent must NOT.
func TestBuildStepReferenceParts_GuideForReAct3ExecutedAgents(t *testing.T) {
	resp := NBAgentResponse{
		AgentStepResponse: []ToolInvocation{
			toolStep("aws", "region us-east-1"),
			toolStep("cloudwatch", "5xx spike at 10:00"),
		},
	}

	t.Run("orchestrating agent → effective react_3 → guide built", func(t *testing.T) {
		effective := resolveEffectivePlannerType(AgentPlannerTypeOrchestrating)
		guide, supporting := buildStepReferenceParts(resp, effective)

		assert.Contains(t, guide, "Step Reference Guide")
		assert.Contains(t, guide, "E1 = aws")
		assert.Contains(t, guide, "E2 = cloudwatch")
		// Supporting data is labeled with the same IDs so citations line up.
		assert.Contains(t, supporting, "[E1 (aws)]")
		assert.Contains(t, supporting, "[E2 (cloudwatch)]")
	})

	t.Run("react_3 agent → guide built", func(t *testing.T) {
		guide, _ := buildStepReferenceParts(resp, AgentPlannerTypeReAct3)
		assert.Contains(t, guide, "E1 = aws")
	})

	t.Run("tool agent → no guide, raw supporting data", func(t *testing.T) {
		guide, supporting := buildStepReferenceParts(resp, AgentPlannerTypeTool)
		assert.Empty(t, guide)
		assert.NotContains(t, supporting, "[E1")
		assert.Contains(t, supporting, "region us-east-1")
	})
}

// TestFormatterTemplate_GatesCausalityOnQuery pins that the formatter prompt's
// causality-chain instructions are present for investigation turns and absent for
// query/generation turns — so a query-type response is never even told how to build
// a Causality Chain.
func TestFormatterTemplate_GatesCausalityOnQuery(t *testing.T) {
	raw := nbprompts.GetPrompt(context.Background(), nbprompts.PromptResponseFormatter, "")
	inv := renderFormatterTemplate(raw, map[string]interface{}{"is_investigation": true})
	qry := renderFormatterTemplate(raw, map[string]interface{}{"is_investigation": false})

	// Investigation keeps the build spec + preserve-causality directive.
	assert.Contains(t, inv, "you MUST include a section titled")
	assert.Contains(t, inv, "PRESERVE CAUSALITY")
	// Query drops the build spec and forbids a causality chain instead.
	assert.NotContains(t, qry, "you MUST include a section titled")
	assert.NotContains(t, qry, "PRESERVE CAUSALITY")
	assert.Contains(t, qry, "No Causality Chain")
	assert.Contains(t, qry, "NO CAUSAL EMBELLISHMENT")
	// Both branches must render with no leftover template tokens.
	assert.NotContains(t, inv, "{{")
	assert.NotContains(t, qry, "{{")
}

// TestBasePromptTemplate_GatesRcaFrameworkOnQuery pins that the PLANNER base prompt
// (not just the formatter) drops the investigation RCA answer-format spec on a query
// turn — so the planner never emits a Causality Chain for a simple question in the
// first place (the formatter's query-branch can prevent adding one but not reliably
// strip one already generated). Gated on the same is_investigation signal.
func TestBasePromptTemplate_GatesRcaFrameworkOnQuery(t *testing.T) {
	raw := nbprompts.GetPrompt(context.Background(), nbprompts.PromptReact3Base, "")
	inv := renderFormatterTemplate(raw, map[string]interface{}{"is_investigation": true})
	qry := renderFormatterTemplate(raw, map[string]interface{}{"is_investigation": false})

	// Investigation keeps the full RCA framework.
	assert.Contains(t, inv, "ROOT CAUSE ANALYSIS FRAMEWORK")
	assert.Contains(t, inv, "Causality Chain (Root Cause)")
	assert.Contains(t, inv, "SYMPTOM VS. ROOT CAUSE CHECK")

	// Query drops the entire RCA framework — the planner is never told how to build one.
	// (The retained "Question type" line legitimately still MENTIONS the term to say
	// "do NOT use Causality Chain / Evidence Chain for queries" — that is guidance, not
	// the build spec, so we assert on the spec markers, not the bare term.)
	assert.NotContains(t, qry, "ROOT CAUSE ANALYSIS FRAMEWORK")
	assert.NotContains(t, qry, "Causality Chain (Root Cause)")
	assert.NotContains(t, qry, "SYMPTOM VS. ROOT CAUSE CHECK")
	// The retained guidance still tells the model not to use the RCA format for queries.
	assert.Contains(t, qry, "Do NOT use the investigation output format")

	// ...but the GENERAL final-answer mechanics stay for BOTH (not inside the gate).
	assert.Contains(t, inv, "single `<final_answer>` block")
	assert.Contains(t, qry, "single `<final_answer>` block")
	assert.Contains(t, qry, "GREETINGS & ANSWERING WITHOUT TOOLS")

	// No leftover template tokens on either branch (balanced {{if}}/{{end}}).
	assert.NotContains(t, inv, "{{")
	assert.NotContains(t, qry, "{{")
}
