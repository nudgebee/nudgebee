package core

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	nbprompts "nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/prompts"
)

// renderReact3Base renders the embedded react_3 base system prompt with the
// given notebook / hypothesis gates. It exercises the same template the planner
// uses, so it also guards against conditional-block imbalance or a referenced
// template variable that was never declared (both would fail Format).
func renderReact3Base(t *testing.T, notebookEnabled, hypothesisModeEnabled bool) string {
	t.Helper()
	return renderReact3BaseWithRolesAndGrounding(t, notebookEnabled, hypothesisModeEnabled, false, false, false)
}

// renderReact3BaseWithRoles is renderReact3Base with the orchestrator/executor
// role-overlay gates exposed, mirroring resolveOrchestratorRoleModes outputs.
func renderReact3BaseWithRoles(t *testing.T, notebookEnabled, hypothesisModeEnabled, orchestratorMode, executorMode bool) string {
	t.Helper()
	return renderReact3BaseWithRolesAndGrounding(t, notebookEnabled, hypothesisModeEnabled, orchestratorMode, executorMode, false)
}

func renderReact3BaseWithRolesAndGrounding(t *testing.T, notebookEnabled, hypothesisModeEnabled, orchestratorMode, executorMode, groundingEnabled bool) string {
	t.Helper()
	base := nbprompts.GetPrompt(context.Background(), nbprompts.PromptReact3Base, "")
	assert.NotEmpty(t, base, "embedded react_3 base prompt must load")

	vars := []string{
		"tool_names", "tool_descriptions",
		"delegate_agent_enabled", "notebook_enabled", "hypothesis_mode_enabled",
		"is_top_level", "orchestrator_mode", "executor_mode", "grounding_enabled", "is_investigation",
		"conversation_context_enabled", "context_management_rules", "time_handling_rules",
		"data_protection_rules", "code_analysis_rules", "security_rules",
		"memory_consumption_rules", "async_completion_rules",
	}
	tmpl := prompts.NewPromptTemplate(base, vars)
	out, err := tmpl.Format(map[string]any{
		"tool_names":                   "kubectl, logs, metrics",
		"tool_descriptions":            "kubectl: ...",
		"delegate_agent_enabled":       false,
		"notebook_enabled":             notebookEnabled,
		"hypothesis_mode_enabled":      hypothesisModeEnabled,
		"is_top_level":                 true,
		"orchestrator_mode":            orchestratorMode,
		"executor_mode":                executorMode,
		"grounding_enabled":            groundingEnabled,
		"is_investigation":             true, // keep the full (investigation) prompt for these role/hypothesis fences
		"conversation_context_enabled": false,
		"context_management_rules":     "",
		"time_handling_rules":          "",
		"data_protection_rules":        "",
		"code_analysis_rules":          "",
		"security_rules":               "",
		"memory_consumption_rules":     "",
		"async_completion_rules":       "",
	})
	assert.NoError(t, err, "react_3 base prompt must render without template errors")
	return out
}

func TestReAct3CustomAgentPromptHidesBuiltInToolAssumptions(t *testing.T) {
	base := nbprompts.GetPrompt(context.Background(), nbprompts.PromptReact3CustomBase, "")
	require.NotEmpty(t, base)
	tmpl := prompts.NewPromptTemplate(base, []string{
		"tool_names", "tool_descriptions", "notebook_enabled", "is_investigation",
		"time_handling_rules", "security_rules",
	})
	out, err := tmpl.Format(map[string]any{
		"tool_names": "custom_shell_execute", "tool_descriptions": "custom_shell_execute: raw shell input",
		"notebook_enabled": true, "is_investigation": true,
		"time_handling_rules": "", "security_rules": "",
	})
	require.NoError(t, err)

	assert.NotContains(t, out, "Specialized Agent Priority")
	assert.NotContains(t, out, "Specialized Agents vs. Shell")
	assert.NotContains(t, out, "If a `remediation` tool is available")
	assert.NotContains(t, out, "Step 1 — target is unknown")
	assert.Contains(t, out, "A dependency is concrete")
	assert.Contains(t, out, "fan out the cheapest independent checks")
	assert.Contains(t, out, "When no model interpretation is required")
	assert.NotContains(t, out, "read-only")
	assert.Contains(t, out, "generic approach, not a requirement")
	assert.Contains(t, out, "independent checks may span several hypotheses")
}

func TestReAct3CustomAgentQueryOmitsInvestigationPolicy(t *testing.T) {
	base := nbprompts.GetPrompt(context.Background(), nbprompts.PromptReact3CustomBase, "")
	tmpl := prompts.NewPromptTemplate(base, []string{
		"tool_names", "tool_descriptions", "notebook_enabled", "is_investigation",
		"time_handling_rules", "security_rules",
	})
	out, err := tmpl.Format(map[string]any{
		"tool_names": "custom_tool", "tool_descriptions": "custom_tool: ...",
		"notebook_enabled": false, "is_investigation": false,
		"time_handling_rules": "", "security_rules": "",
	})
	require.NoError(t, err)
	assert.NotContains(t, out, "INVESTIGATION PATTERN")
	assert.NotContains(t, out, "plausible failure domains")
}

func TestReAct3GroundingPromptFence(t *testing.T) {
	const groundingHeader = "GROUND THE REQUEST BEFORE COMMITTING TO AN INVESTIGATION PATH"
	const softOrdering = "Prefer an early, inexpensive authoritative check"

	t.Run("enabled: shared soft contract renders", func(t *testing.T) {
		out := renderReact3BaseWithRolesAndGrounding(t, false, false, false, false, true)
		assert.Contains(t, out, groundingHeader)
		assert.Contains(t, out, softOrdering)
		assert.Contains(t, out, "ask one focused clarification")
	})

	t.Run("disabled: contract is absent", func(t *testing.T) {
		out := renderReact3BaseWithRolesAndGrounding(t, false, false, false, false, false)
		assert.NotContains(t, out, groundingHeader)
		assert.NotContains(t, out, softOrdering)
	})
}

func TestResolveOrchestratorGroundingScope(t *testing.T) {
	originalGrounding := config.Config.OrchestratorGroundingEnabled
	originalPremise := config.Config.PremiseVerificationEnabled
	t.Cleanup(func() {
		config.Config.OrchestratorGroundingEnabled = originalGrounding
		config.Config.PremiseVerificationEnabled = originalPremise
	})

	orchestrator := &MockAgent{}
	regularReAct := notebookOptOutAgent{}
	top := NBAgentRequest{AgentId: "top", Query: "why is the api failing?"}
	child := NBAgentRequest{AgentId: "child", ParentAgentId: "top", Query: top.Query}

	config.Config.OrchestratorGroundingEnabled = true
	assert.True(t, resolveOrchestratorGroundingEnabled(top, orchestrator))
	assert.False(t, resolveOrchestratorGroundingEnabled(child, orchestrator))
	assert.False(t, resolveOrchestratorGroundingEnabled(top, regularReAct))

	config.Config.PremiseVerificationEnabled = true
	assert.True(t, resolvePremiseVerificationEnabled(top, orchestrator))
	assert.False(t, resolvePremiseVerificationEnabled(child, orchestrator))
	assert.False(t, resolvePremiseVerificationEnabled(top, regularReAct))
	top.Query = "list the pods"
	assert.False(t, resolvePremiseVerificationEnabled(top, orchestrator))
}

// TestReAct3HypothesisModeFence verifies the hypothesis-driven investigation
// discipline is fenced to the top-level orchestrator: it appears only when
// hypothesis_mode_enabled is set, while the lightweight notebook still renders
// for sub-agents (notebook on, hypothesis off), and nothing renders when the
// notebook is disabled entirely.
func TestReAct3HypothesisModeFence(t *testing.T) {
	const notebookHeader = "NOTEBOOK — YOUR WORKING MEMORY"
	const hypothesisHeader = "HYPOTHESIS-DRIVEN INVESTIGATION"
	const hypothesisGate = "Completion gate (hypothesis-based"

	t.Run("top-level investigation: notebook + hypothesis machinery", func(t *testing.T) {
		out := renderReact3Base(t, true, true)
		assert.Contains(t, out, notebookHeader)
		assert.Contains(t, out, hypothesisHeader)
		assert.Contains(t, out, hypothesisGate)
		assert.Contains(t, out, "## Hypothesis Tree")
	})

	t.Run("sub-agent: lightweight notebook only, no hypothesis machinery", func(t *testing.T) {
		out := renderReact3Base(t, true, false)
		assert.Contains(t, out, notebookHeader)
		assert.NotContains(t, out, hypothesisHeader)
		assert.NotContains(t, out, hypothesisGate)
	})

	t.Run("notebook disabled: neither section", func(t *testing.T) {
		out := renderReact3Base(t, false, false)
		assert.NotContains(t, out, notebookHeader)
		assert.NotContains(t, out, hypothesisHeader)
	})

	t.Run("hypothesis on but notebook off never happens, and renders no notebook", func(t *testing.T) {
		// Defensive: the planner only sets hypothesis_mode_enabled when notebook
		// is also enabled, but the template must not leak the hypothesis block
		// outside the notebook block even if the flags are inconsistent.
		out := renderReact3Base(t, false, true)
		assert.NotContains(t, out, notebookHeader)
		assert.NotContains(t, out, hypothesisHeader)
	})
}

func TestReAct3InvestigationPromptDistinguishesDependenciesFromParallelBranches(t *testing.T) {
	out := renderReact3Base(t, true, true)

	assert.Contains(t, out, "Start another planner turn only at a reasoning boundary")
	assert.Contains(t, out, "background jobs plus `wait`")
	assert.Contains(t, out, "shared purpose, target, hypothesis, or tool name does not by itself create a dependency")
	assert.NotContains(t, out, "read-only")
	assert.NotContains(t, out, "Never parallelize actions that create")
	assert.NotContains(t, out, "Worked investigation pattern")
	assert.NotContains(t, out, "at most one targeted confirmation")
}

func TestCustomAgentsOptOutOfAccountContext(t *testing.T) {
	custom := &nbCustomAgent{}
	assert.False(t, ResolveAgentAccountContextEnabled(custom))

	builtIn := &MockAgent{}
	assert.True(t, ResolveAgentAccountContextEnabled(builtIn),
		"agents without an explicit capability retain the existing default")
}

func TestCustomAgentsOptOutOfMemory(t *testing.T) {
	custom := &nbCustomAgent{}
	assert.False(t, ResolveAgentMemoryEnabled(custom))

	builtIn := &MockAgent{}
	assert.True(t, ResolveAgentMemoryEnabled(builtIn),
		"agents without an explicit capability retain the existing default")
}

func TestReact3BasePromptNameIsolatesDatabaseBackedCustomAgents(t *testing.T) {
	assert.Equal(t, nbprompts.PromptReact3CustomBase, react3BasePromptName(&nbCustomAgent{}))
	assert.Equal(t, nbprompts.PromptReact3Base, react3BasePromptName(&MockAgent{}))
}

func TestReActPlannerStopWordsCoverAttributedObservations(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		want     []string
	}{
		{
			name:     "Bedrock Claude",
			provider: "bedrock",
			model:    "us.anthropic.claude-sonnet-4-6",
			want:     []string{"<observation"},
		},
		{
			name:     "custom Vertex endpoint",
			provider: llmruntime.ProviderCustom,
			model:    "vertex/claude-sonnet-4-6",
			want:     []string{"<observation"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopWords := reactPlannerStopWords(tc.provider, tc.model)
			require.Equal(t, tc.want, stopWords)
			for _, observation := range []string{"<observation>", `<observation step="E1">`} {
				assert.True(t, strings.HasPrefix(observation, stopWords[0]))
			}
		})
	}
}

// TestReAct3RoleOverlayFence verifies the orchestrator/executor role overlays
// are mutually exclusive and both absent when the feature is off, so the
// legacy prompt is unchanged for deployments that haven't opted in.
func TestReAct3RoleOverlayFence(t *testing.T) {
	const contractHeader = "ANSWER CONTRACT — DEFINE \"DONE\" BEFORE ACTING"
	const executorHeader = "SCOPED SUB-TASK REPORTING"
	const thoughtException = "Exception: on the FIRST step of a task"
	const safetyClaimsHeader = "SAFETY & COMPLETION CLAIMS"
	const perMessageContract = "EVERY qualifying user message"
	const targetResolution = "Resolve the request's concrete targets before investigating"
	const anomalyReconciliation = "Reconcile every anomaly your sub-agents surfaced"
	const requeryThin = "Re-query thin sub-agent answers"
	const evidenceReporting = "include the decisive evidence behind your finding"
	// Orchestrator-fenced rules from the RCA-fidelity hardening (issue #33867).
	const realPathMeasure = "an actual measurement of the running path"
	const citationIntegrity = "A citation must point at non-empty evidence"
	const regressionOnset = "Regressions need onset-and-change"
	// UNFENCED rules — they target failures that occur inside sub-agents (the
	// reconstructed-query trap; the ANALYZE that silently did nothing in #33867),
	// so they must reach the executor path too and render regardless of overlay.
	const evidenceFidelity = "Evidence must be the real artifact, not a reconstruction of it"
	const verifyStateChange = "Verify a state-changing action took effect"

	t.Run("orchestrator: answer contract + thought exception, no executor block", func(t *testing.T) {
		out := renderReact3BaseWithRoles(t, true, true, true, false)
		assert.Contains(t, out, contractHeader)
		assert.Contains(t, out, thoughtException)
		assert.Contains(t, out, "## Answer Contract", "notebook-enabled orchestrator records the contract in the notebook")
		assert.Contains(t, out, "hypothesis completion gate below", "hypothesis-mode orchestrator links contract to the hypothesis gate")
		assert.Contains(t, out, safetyClaimsHeader, "unconditional safety-claims rule must render for orchestrators")
		assert.Contains(t, out, perMessageContract, "contract must be framed per user message, not per conversation")
		assert.Contains(t, out, targetResolution, "orchestrator must be told to resolve locator/subject pointers to concrete entities before investigating")
		assert.Contains(t, out, anomalyReconciliation, "orchestrator must reconcile sub-agent-surfaced anomalies before finalizing")
		assert.Contains(t, out, requeryThin, "orchestrator must re-query thin sub-agent answers instead of concluding from them")
		assert.Contains(t, out, realPathMeasure, "orchestrator must require a measurement of the real path for root-cause claims")
		assert.Contains(t, out, verifyStateChange, "orchestrator must verify a state-changing action took effect")
		assert.Contains(t, out, citationIntegrity, "orchestrator citations must point at non-empty evidence")
		assert.Contains(t, out, regressionOnset, "orchestrator must require onset-and-change for regressions")
		assert.Contains(t, out, evidenceFidelity, "unfenced evidence-fidelity rule also renders for the orchestrator")
		assert.NotContains(t, out, evidenceReporting, "sender-side evidence-reporting rule belongs to the executor overlay, not the orchestrator")
		assert.NotContains(t, out, executorHeader)
	})

	t.Run("orchestrator without notebook: contract present, no notebook reference", func(t *testing.T) {
		out := renderReact3BaseWithRoles(t, false, false, true, false)
		assert.Contains(t, out, contractHeader)
		assert.Contains(t, out, safetyClaimsHeader)
		assert.NotContains(t, out, "## Answer Contract")
		assert.NotContains(t, out, "hypothesis completion gate below")
	})

	t.Run("executor: reporting block only, no contract or thought exception", func(t *testing.T) {
		out := renderReact3BaseWithRoles(t, true, false, false, true)
		assert.Contains(t, out, executorHeader)
		assert.Contains(t, out, evidenceReporting, "executor must report the decisive evidence behind its finding, not a bare conclusion")
		assert.Contains(t, out, evidenceFidelity, "unfenced evidence-fidelity rule must reach sub-agents (the executor path)")
		assert.Contains(t, out, verifyStateChange, "unfenced verify-state-change rule must reach sub-agents (the executor path)")
		assert.NotContains(t, out, contractHeader)
		assert.NotContains(t, out, thoughtException)
		assert.NotContains(t, out, safetyClaimsHeader)
		assert.NotContains(t, out, requeryThin, "re-query rule is orchestrator-side, must not render for executors")
		assert.NotContains(t, out, realPathMeasure, "real-path measurement rule is orchestrator-side")
		assert.NotContains(t, out, citationIntegrity, "citation integrity rule is orchestrator-side")
		assert.NotContains(t, out, regressionOnset, "regression onset rule is orchestrator-side")
	})

	t.Run("feature off: neither overlay renders (legacy prompt)", func(t *testing.T) {
		out := renderReact3BaseWithRoles(t, true, true, false, false)
		assert.NotContains(t, out, contractHeader)
		assert.NotContains(t, out, executorHeader)
		assert.NotContains(t, out, thoughtException)
		assert.NotContains(t, out, safetyClaimsHeader)
		assert.NotContains(t, out, targetResolution)
		assert.NotContains(t, out, anomalyReconciliation)
		assert.NotContains(t, out, requeryThin)
		assert.NotContains(t, out, evidenceReporting)
		assert.NotContains(t, out, realPathMeasure)
		assert.NotContains(t, out, citationIntegrity)
		assert.NotContains(t, out, regressionOnset)
		// Evidence-fidelity and verify-state-change are unfenced: they render even
		// with both overlays off.
		assert.Contains(t, out, evidenceFidelity, "evidence-fidelity rule is unfenced and must render regardless of role overlay")
		assert.Contains(t, out, verifyStateChange, "verify-state-change rule is unfenced and must render regardless of role overlay")
	})
}

// TestReAct3AnswerContractNudge verifies the deterministic contract
// enforcement in buildScratchpad: with orchestrator mode on, a turn that has
// run 2+ tool actions while the notebook lacks an `## Answer Contract`
// section gets a system nudge; trivial turns, sub-agents, contract-carrying
// notebooks do not.
func TestReAct3AnswerContractNudge(t *testing.T) {
	step := func(id string) NBAgentPlannerToolActionStep {
		return NBAgentPlannerToolActionStep{
			Action:      NBAgentPlannerToolAction{Tool: "kubectl", ToolInput: "get pods", Log: "checking", ToolID: id},
			Observation: "ok",
			Status:      ToolStatusSuccess,
		}
	}
	twoSteps := []NBAgentPlannerToolActionStep{step("t1"), step("t2")}
	const nudgeMarker = "ANSWER CONTRACT MISSING"

	t.Run("orchestrator, 2+ steps, no contract: nudge fires", func(t *testing.T) {
		planner := &NBReActPlanner3{request: NBAgentRequest{AgentId: "a1", ParentAgentId: ""}}
		assert.Contains(t, planner.buildScratchpad(twoSteps), nudgeMarker)
	})

	t.Run("contract present in notebook: no nudge", func(t *testing.T) {
		planner := &NBReActPlanner3{
			request:  NBAgentRequest{AgentId: "a1", ParentAgentId: ""},
			Notebook: "## Answer Contract\n- [ ] sub-question 1\n\n## Scope\n...",
		}
		assert.NotContains(t, planner.buildScratchpad(twoSteps), nudgeMarker)
	})

	t.Run("contract header with different casing: no nudge", func(t *testing.T) {
		// LLM outputs vary casing; the check is case-insensitive, matching
		// analyzeNotebook's section scans.
		planner := &NBReActPlanner3{
			request:  NBAgentRequest{AgentId: "a1", ParentAgentId: ""},
			Notebook: "## ANSWER CONTRACT\n- [ ] sub-question 1",
		}
		assert.NotContains(t, planner.buildScratchpad(twoSteps), nudgeMarker)
	})

	t.Run("single step (trivial turn): no nudge", func(t *testing.T) {
		planner := &NBReActPlanner3{request: NBAgentRequest{AgentId: "a1", ParentAgentId: ""}}
		assert.NotContains(t, planner.buildScratchpad([]NBAgentPlannerToolActionStep{step("t1")}), nudgeMarker)
	})

	t.Run("resumed conversation: prior turns' steps don't count toward the threshold", func(t *testing.T) {
		// Two historical steps from earlier turns, none yet this turn — a
		// trivial follow-up must not be nudged for a contract.
		planner := &NBReActPlanner3{
			request:            NBAgentRequest{AgentId: "a1", ParentAgentId: ""},
			turnStartStepIndex: 2,
		}
		assert.NotContains(t, planner.buildScratchpad(twoSteps), nudgeMarker)

		// Once the CURRENT turn accumulates 2+ steps on top of the history,
		// the nudge fires again.
		fourSteps := append(append([]NBAgentPlannerToolActionStep{}, twoSteps...), step("t3"), step("t4"))
		assert.Contains(t, planner.buildScratchpad(fourSteps), nudgeMarker)
	})

	t.Run("sub-agent: no nudge", func(t *testing.T) {
		planner := &NBReActPlanner3{request: NBAgentRequest{AgentId: "a2", ParentAgentId: "a1"}}
		assert.NotContains(t, planner.buildScratchpad(twoSteps), nudgeMarker)
	})
}

// TestResolveOrchestratorRoleModes verifies that role gates are mutually
// exclusive according to ParentAgentId.
func TestResolveOrchestratorRoleModes(t *testing.T) {
	topLevel := NBAgentRequest{AgentId: "a1", ParentAgentId: ""}
	selfParent := NBAgentRequest{AgentId: "a1", ParentAgentId: "a1"}
	subAgent := NBAgentRequest{AgentId: "a2", ParentAgentId: "a1"}

	for name, req := range map[string]NBAgentRequest{"empty parent": topLevel, "self parent": selfParent} {
		orch, exec := resolveOrchestratorRoleModes(req)
		assert.True(t, orch, "%s must resolve as orchestrator", name)
		assert.False(t, exec, "%s must not resolve as executor", name)
	}
	orch, exec := resolveOrchestratorRoleModes(subAgent)
	assert.False(t, orch, "sub-agent must not resolve as orchestrator")
	assert.True(t, exec, "sub-agent must resolve as executor")
}

// TestOrchestratorDeepThinking verifies the elevated thinking level is scoped
// to the orchestrator's direction-setting calls: first plan call of a turn and
// post-critique refinement passes — never sub-agents or mid-loop iterations.
func TestOrchestratorDeepThinking(t *testing.T) {
	prevLevel := config.Config.LlmServerOrchestratorThinkingLevel
	defer func() {
		config.Config.LlmServerOrchestratorThinkingLevel = prevLevel
	}()
	config.Config.LlmServerOrchestratorThinkingLevel = "medium"

	orchestrator := &NBReActPlanner3{request: NBAgentRequest{AgentId: "a1", ParentAgentId: ""}}
	subAgent := &NBReActPlanner3{request: NBAgentRequest{AgentId: "a2", ParentAgentId: "a1"}}

	assert.True(t, orchestrator.orchestratorDeepThinking(true), "orchestrator first plan call of the turn")
	assert.False(t, orchestrator.orchestratorDeepThinking(false), "orchestrator mid-loop iteration")
	orchestrator.refinementAttempts = 1
	assert.True(t, orchestrator.orchestratorDeepThinking(false), "orchestrator post-critique refinement pass")

	assert.False(t, subAgent.orchestratorDeepThinking(true), "executor sub-agent never gets the override")

	config.Config.LlmServerOrchestratorThinkingLevel = ""
	orchestrator.refinementAttempts = 0
	assert.False(t, orchestrator.orchestratorDeepThinking(true), "empty level disables the override")
}

// TestResolveOrchestratorThinkingLevel verifies the override is elevate-only:
// it applies only when configured above the model's dynamic default (or the
// global LlmProviderThinkingLevel override), and never lowers thinking.
func TestResolveOrchestratorThinkingLevel(t *testing.T) {
	prevOrch := config.Config.LlmServerOrchestratorThinkingLevel
	prevGlobal := config.Config.LlmProviderThinkingLevel
	defer func() {
		config.Config.LlmServerOrchestratorThinkingLevel = prevOrch
		config.Config.LlmProviderThinkingLevel = prevGlobal
	}()
	config.Config.LlmProviderThinkingLevel = ""
	config.Config.LlmServerOrchestratorThinkingLevel = "medium"

	// gemini-3 pro defaults to "low" → medium elevates.
	assert.Equal(t, "medium", resolveOrchestratorThinkingLevel("gemini-3-pro-preview"))
	// gemini-3 flash defaults to "medium" → override is not an elevation, skip.
	assert.Equal(t, "", resolveOrchestratorThinkingLevel("gemini-3-flash-preview"))
	// No dynamic default (non-thinking-level model) → override applies; the
	// central clamp + provider layer ignore it where unsupported.
	assert.Equal(t, "medium", resolveOrchestratorThinkingLevel("claude-sonnet-4"))

	// Global override already at/above the orchestrator level → never lower.
	config.Config.LlmProviderThinkingLevel = "high"
	assert.Equal(t, "", resolveOrchestratorThinkingLevel("gemini-3-pro-preview"))
	// Global override below the orchestrator level → elevate past it.
	config.Config.LlmProviderThinkingLevel = "low"
	assert.Equal(t, "medium", resolveOrchestratorThinkingLevel("gemini-3-pro-preview"))

	// Invalid configured level → disabled.
	config.Config.LlmProviderThinkingLevel = ""
	config.Config.LlmServerOrchestratorThinkingLevel = "turbo"
	assert.Equal(t, "", resolveOrchestratorThinkingLevel("gemini-3-pro-preview"))
}

// renderReactCritiquer renders the embedded react critiquer prompt with the
// given question_type / hypothesis / SDG-grounding gates, using the same variable
// set runCritique declares. It guards against conditional-block imbalance and
// undeclared template variables (both would fail Format), and lets the fence
// tests assert that gate-scoped rules only render when their respective flag is on.
func renderReactCritiquer(t *testing.T, questionType string, hypothesisModeEnabled, sdgGroundingEnabled, premiseVerificationEnabled bool) string {
	t.Helper()
	base := nbprompts.GetPrompt(context.Background(), nbprompts.PromptReactCritiquer, "")
	assert.NotEmpty(t, base, "embedded react critiquer prompt must load")

	vars := []string{
		"input", "scratchpad", "final_answer", "question_type", "tool_names",
		"tool_descriptions", "tools_invoked", "hypothesis_mode_enabled",
		"sdg_grounding_enabled", "premise_verification_enabled", "notebook", "today",
	}
	tmpl := prompts.NewPromptTemplate(base, vars)
	out, err := tmpl.Format(map[string]any{
		"input":                        "why is the api slow?",
		"scratchpad":                   "E1: kubectl get pods -> Running",
		"final_answer":                 "Root cause: ...",
		"today":                        "Mon, 01 Jan 2024 00:00:00 UTC",
		"notebook":                     "## Hypothesis Tree\n- H1 [High][OPEN] saturation",
		"question_type":                questionType,
		"tool_names":                   "kubectl, logs, metrics",
		"tool_descriptions":            "kubectl: ...",
		"tools_invoked":                "kubectl",
		"hypothesis_mode_enabled":      hypothesisModeEnabled,
		"sdg_grounding_enabled":        sdgGroundingEnabled,
		"premise_verification_enabled": premiseVerificationEnabled,
	})
	assert.NoError(t, err, "react critiquer prompt must render without template errors")
	return out
}

// TestReAct3CritiquerHypothesisGateFence verifies the independent hypothesis
// completion-gate checks render in the critiquer prompt only when
// hypothesis_mode_enabled is set, and never leak into plain query/investigation
// critiques that carry no hypothesis tree.
func TestReAct3CritiquerHypothesisGateFence(t *testing.T) {
	const gateHeader = "Hypothesis Completion Gate"
	const toolFailureCarveOut = "Tool failures are \"unchecked\", not refutation"
	const staleMarkerCarveOut = "Stale-marker carve-out"

	t.Run("hypothesis mode on: completion gate present", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", true, false, false)
		assert.Contains(t, out, gateHeader)
		assert.Contains(t, out, toolFailureCarveOut)
		assert.Contains(t, out, staleMarkerCarveOut,
			"(a) must carry the stale-marker carve-out so an evidence-backed answer is accepted even if an [OPEN] hypothesis was never flipped")
	})

	t.Run("investigation without hypothesis mode: no completion gate", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", false, false, false)
		assert.NotContains(t, out, gateHeader)
		assert.NotContains(t, out, staleMarkerCarveOut)
	})

	t.Run("plain query: no completion gate", func(t *testing.T) {
		out := renderReactCritiquer(t, "query", false, false, false)
		assert.NotContains(t, out, gateHeader)
	})
}

// TestReAct3CritiquerSDGGroundingGateFence verifies Rule 8 (dependency-claim
// grounding) renders in the critiquer prompt only when sdg_grounding_enabled is
// set, and — critically — that the rule's balance holds: it accepts multiple
// evidence forms (SDG, ConfigMap, log line, kubectl endpoint) and carves out
// short greeting responses, general architectural discussion, and prior
// "no data for this account" observations. If any of these balance clauses go
// missing in a future refactor, this test flags it before the rule ships as
// too-strict "SDG or reject" enforcement.
func TestReAct3CritiquerSDGGroundingGateFence(t *testing.T) {
	const ruleHeader = "Dependency-Claim Grounding"
	const acceptSDGCitation = "[KG Traverse - E#]"
	const acceptConfigMapEvidence = "ConfigMap / env-var value"
	const acceptLogEvidence = "log line showing the call attempt"
	const acceptKubectlEndpoint = "kubectl output showing a Service selector"
	const softAdvisoryLanguage = "add a soft advisory in feedback"
	const noDataCarveOut = "no data available for this account"
	const greetingCarveOut = "short greeting responses"
	const availableToolsCarveOut = "Skip entirely when `service_dependency_graph` is NOT in `<available_tools>`"

	t.Run("sdg_grounding_enabled on: rule + all balance clauses present", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", true, true, false)
		assert.Contains(t, out, ruleHeader, "Rule 8 header must render")
		assert.Contains(t, out, acceptSDGCitation, "SDG citation must be listed as an accepted evidence form")
		assert.Contains(t, out, acceptConfigMapEvidence, "ConfigMap / env-var evidence must be accepted (balance clause)")
		assert.Contains(t, out, acceptLogEvidence, "log-line evidence must be accepted (balance clause)")
		assert.Contains(t, out, acceptKubectlEndpoint, "kubectl endpoint evidence must be accepted (balance clause)")
		assert.Contains(t, out, softAdvisoryLanguage, "non-SDG evidence with SDG-not-invoked must produce advisory, not reject")
		assert.Contains(t, out, noDataCarveOut, "prior 'no data for this account' observation must carve the rule out")
		assert.Contains(t, out, greetingCarveOut, "short greeting responses must carve the rule out to prevent capability-blurb false positives")
		assert.Contains(t, out, availableToolsCarveOut, "rule must skip entirely when SDG is not in the agent's available tools")
	})

	t.Run("sdg_grounding_enabled off: rule completely absent", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", true, false, false)
		assert.NotContains(t, out, ruleHeader, "Rule 8 must not render when flag is off")
		assert.NotContains(t, out, acceptConfigMapEvidence)
		assert.NotContains(t, out, softAdvisoryLanguage)
	})

	t.Run("sdg_grounding on works for plain query too (rule is question-type agnostic)", func(t *testing.T) {
		out := renderReactCritiquer(t, "query", false, true, false)
		assert.Contains(t, out, ruleHeader,
			"Rule 8 does not gate on question_type — a dependency claim in a plain-query answer is just as ungrounded as in an investigation")
	})
}

// TestReAct3CritiquerPremiseGateFence verifies the Symptom Confirmation Gate
// (rule 0b) renders only when premise_verification_enabled is set, carries both
// terminal-accepting clauses (disproven / unconfirmable), and stays absent when
// the flag is off — so it can be A/B'd cleanly and never regresses the shared
// critiquer when off.
func TestReAct3CritiquerPremiseGateFence(t *testing.T) {
	const gateHeader = "Symptom Confirmation Gate"
	const disprovenAccept = "Symptom actively DISPROVEN"
	const unconfirmable = "Symptom UNCONFIRMABLE"
	const failedMeasurement = `A failed or empty measurement is "unconfirmed", never "confirmed"`

	t.Run("premise_verification on: gate + both honest-terminal clauses present", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", false, false, true)
		assert.Contains(t, out, gateHeader, "the Symptom Confirmation Gate must render when the flag is on")
		assert.Contains(t, out, disprovenAccept, "the disproven→accept clause must render")
		assert.Contains(t, out, unconfirmable, "the unconfirmable→no-RCA clause must render")
		assert.Contains(t, out, failedMeasurement, "the failed-measurement-is-unconfirmed clause must render")
	})

	t.Run("premise_verification off: gate completely absent", func(t *testing.T) {
		out := renderReactCritiquer(t, "investigation", false, false, false)
		assert.NotContains(t, out, gateHeader, "gate must not render when the flag is off")
		assert.NotContains(t, out, disprovenAccept)
		assert.NotContains(t, out, unconfirmable)
	})

	t.Run("render helper follows the caller-provided gate", func(t *testing.T) {
		out := renderReactCritiquer(t, "query", false, false, true)
		assert.Contains(t, out, gateHeader)
	})
}

// notebookOptOutAgent is a minimal NBAgent that opts out of the notebook
// section via NBAgentNotebookSectionProvider. Used to verify that runtime
// notebook-handling paths (system_nudge, hallucination capture) are
// suppressed for opt-out agents.
type notebookOptOutAgent struct{}

func (notebookOptOutAgent) GetName() string                  { return "notebook_optout_test" }
func (notebookOptOutAgent) GetNameAliases() []string         { return nil }
func (notebookOptOutAgent) GetDescription() string           { return "test" }
func (notebookOptOutAgent) GetPlannerType() AgentPlannerType { return AgentPlannerTypeReAct }
func (notebookOptOutAgent) GetSupportedTools(_ *security.RequestContext) []toolcore.NBTool {
	return nil
}
func (notebookOptOutAgent) GetSystemPrompt(_ *security.RequestContext, _ NBAgentRequest) NBAgentPrompt {
	return NBAgentPrompt{}
}
func (notebookOptOutAgent) GetNotebookEnabled() bool { return false }

// react3HandlerAgent embeds the minimal NBAgent mock and additionally
// implements NBAgentExecutorLlmResponseHandler, so we can exercise the OUTER
// parseOutput delegation path. The inner parseOutputInternal is covered directly
// by the tests above; this covers the handler hand-off that wraps it. fn lets
// each test script the post-processing.
type react3HandlerAgent struct {
	notebookOptOutAgent
	fn func([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error)
}

func (h react3HandlerAgent) UpdateExecutorLlmResponse(
	actions []NBAgentPlannerToolAction,
	finish *NBAgentPlannerFinishAction,
	err error,
) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	return h.fn(actions, finish, err)
}

// TestReAct3ParseOutput_HandlerRewritesActions proves parseOutput routes the
// internal parse result through a registered NBAgentExecutorLlmResponseHandler
// and surfaces the handler's post-processed actions, not the raw ones.
func TestReAct3ParseOutput_HandlerRewritesActions(t *testing.T) {
	output := `<thought_action>
		<thought>Check the pods.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>kubectl get pods</tool_input>
		</action>
	</thought_action>`
	response := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: output}}}

	planner := &NBReActPlanner3{nbAgent: react3HandlerAgent{
		fn: func(actions []NBAgentPlannerToolAction, finish *NBAgentPlannerFinishAction, err error) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
			for i := range actions {
				actions[i].Tool = "patched_" + actions[i].Tool
			}
			return actions, finish, err
		},
	}}

	actions, finish, err := planner.parseOutput(response, []NBAgentPlannerToolActionStep{})
	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.Len(t, actions, 1)
	assert.Equal(t, "patched_kubectl", actions[0].Tool)
}

// TestReAct3ParseOutput_HandlerEmptyResultIsParseFailure proves the guard at the
// tail of parseOutput for the finish path: the internal parse yields a finish
// (so actions start nil), the handler then discards everything (nil actions, nil
// finish, nil error), and the planner reports ErrParseFailure instead of
// silently returning an empty, terminal-looking result.
//
// NOTE: this only reaches ErrParseFailure because actions were already nil — see
// TestReAct3ParseOutput_HandlerNilAfterActionsKeepsOriginals for the asymmetric
// action path.
func TestReAct3ParseOutput_HandlerEmptyResultIsParseFailure(t *testing.T) {
	output := `<final_answer>
		<thought>Done.</thought>
		<content>All systems healthy.</content>
	</final_answer>`
	response := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: output}}}

	planner := &NBReActPlanner3{nbAgent: react3HandlerAgent{
		fn: func([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
			return nil, nil, nil
		},
	}}

	actions, finish, err := planner.parseOutput(response, []NBAgentPlannerToolActionStep{})
	assert.Nil(t, actions)
	assert.Nil(t, finish)
	assert.ErrorIs(t, err, ErrParseFailure)
}

// TestReAct3ParseOutput_HandlerNilAfterActionsKeepsOriginals documents a current
// asymmetry in parseOutput: when the internal parse produced actions (non-nil)
// and the handler then returns all-nil, the planner does NOT map this to
// ErrParseFailure. The `if actionCopy != nil` guard in planner_react_3.go means
// a nil handler result leaves the original actions in place, so the empty-result
// guard fires only on the finish path (test above), not the action path.
//
// This locks in the present behavior (original actions are returned, no error).
// Flagged for triage: if a nil handler result should be a hard failure
// regardless of the original parse, the planner needs the fix and this
// expectation should flip to ErrParseFailure.
func TestReAct3ParseOutput_HandlerNilAfterActionsKeepsOriginals(t *testing.T) {
	output := `<thought_action>
		<thought>Check the pods.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>kubectl get pods</tool_input>
		</action>
	</thought_action>`
	response := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: output}}}

	planner := &NBReActPlanner3{nbAgent: react3HandlerAgent{
		fn: func([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
			return nil, nil, nil
		},
	}}

	actions, finish, err := planner.parseOutput(response, []NBAgentPlannerToolActionStep{})
	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
}

func TestReAct3ParseSingleAction(t *testing.T) {
	output := `<thought_action>
		<thought>I need to search for the service status.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>kubectl get pods -n default</tool_input>
		</action>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
	assert.Equal(t, "kubectl get pods -n default", actions[0].ToolInput)
}

func TestReAct3ParseParallelActions(t *testing.T) {
	output := `<thought_action>
		<thought>I know the service is checkout-svc. I can fetch logs, metrics, and events in parallel.</thought>
		<actions>
			<action>
				<tool_name>logs</tool_name>
				<tool_input>{"service": "checkout-svc"}</tool_input>
			</action>
			<action>
				<tool_name>metrics</tool_name>
				<tool_input>{"service": "checkout-svc"}</tool_input>
			</action>
			<action>
				<tool_name>kubectl</tool_name>
				<tool_input>kubectl get events --field-selector involvedObject.name=checkout-svc</tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 3)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Equal(t, "metrics", actions[1].Tool)
	assert.Equal(t, "kubectl", actions[2].Tool)

	// All actions should share the same thought/log
	assert.Equal(t, actions[0].Log, actions[1].Log)
	assert.Equal(t, actions[1].Log, actions[2].Log)
	assert.Contains(t, actions[0].Log, "checkout-svc")
}

func TestReAct3ParseParallelActionsStopsAtFirstPlannerDecision(t *testing.T) {
	// Regression for conversation d3492f42: the model emitted several
	// thought/action decisions in one completion. The parser previously paired
	// the first <actions> with the final </actions> and flattened every action
	// into one speculative mega-batch.
	output := `<thought_action>
		<thought>First gather independent evidence.</thought>
		<actions>
			<action><tool_name>logs</tool_name><tool_input>collector errors</tool_input></action>
			<action><tool_name>kubectl</tool_name><tool_input>kubectl get pods</tool_input></action>
		</actions>
	</thought_action>
	<thought_action>
		<thought>Speculative follow-up that must wait for observations.</thought>
		<actions>
			<action><tool_name>kubectl</tool_name><tool_input>kubectl logs pod-a</tool_input></action>
			<action><tool_name>metrics</tool_name><tool_input>collector traffic</tool_input></action>
		</actions>
	</thought_action>
	<final_answer><content>Speculative conclusion.</content></final_answer>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, nil)

	require.NoError(t, err)
	assert.Nil(t, finish)
	require.Len(t, actions, 2)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Equal(t, "kubectl", actions[1].Tool)
	assert.NotContains(t, actions[1].ToolInput, "pod-a")
}

func TestReAct3ParseParallelActionsWithCDATA(t *testing.T) {
	output := `<thought_action>
		<thought>Fetching logs and metrics for the service.</thought>
		<actions>
			<action>
				<tool_name>logs</tool_name>
				<tool_input><![CDATA[{"service": "api-gw", "filter": "level=error & status>=500"}]]></tool_input>
			</action>
			<action>
				<tool_name>metrics</tool_name>
				<tool_input><![CDATA[{"service": "api-gw", "metric": "latency_p99"}]]></tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 2)
	// XmlExtractTagContent handles CDATA and unescapes entities
	assert.Contains(t, actions[0].ToolInput, "api-gw")
	assert.Contains(t, actions[1].ToolInput, "latency_p99")
}

func TestReAct3ParseParallelMixedCDATAAndPlain(t *testing.T) {
	// One action uses CDATA, the other uses plain text — common real-world pattern
	output := `<thought_action>
		<thought>Checking multiple sources.</thought>
		<actions>
			<action>
				<tool_name>logs</tool_name>
				<tool_input><![CDATA[{"filter": "level=error & code>=500"}]]></tool_input>
			</action>
			<action>
				<tool_name>kubectl</tool_name>
				<tool_input>get pods -n production</tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.Len(t, actions, 2)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Contains(t, actions[0].ToolInput, "level=error & code>=500")
	assert.Equal(t, "kubectl", actions[1].Tool)
	assert.Equal(t, "get pods -n production", actions[1].ToolInput)
}

func TestReAct3ParseParallelEmptyActionsBlock(t *testing.T) {
	// Empty <actions> block — should fall through to singular parsing, then fail
	output := `<thought_action>
		<thought>Thinking.</thought>
		<actions></actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	_, _, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.Error(t, err)
}

func TestReAct3DropsEmptyShellExecutionActions(t *testing.T) {
	output := `<thought_action>
		<thought>Collect independent evidence.</thought>
		<actions>
			<action><tool_name>custom_shell_execute</tool_name><tool_input></tool_input></action>
			<action><tool_name>custom_shell_execute</tool_name><tool_input>query metrics</tool_input></action>
			<action><tool_name>custom_shell_execute</tool_name><tool_input>query logs</tool_input></action>
		</actions>
	</thought_action>`

	planner := &NBReActPlanner3{}
	actions := planner.processToolActions(output)

	require.Len(t, actions, 2)
	assert.Equal(t, "query metrics", actions[0].ToolInput)
	assert.Equal(t, "query logs", actions[1].ToolInput)
}

func TestReAct3RejectsSingularEmptyShellExecutionAction(t *testing.T) {
	output := `<thought_action>
		<thought>I have no command to run.</thought>
		<action><tool_name>tbench_shell_execute</tool_name><tool_input>   </tool_input></action>
	</thought_action>`

	planner := &NBReActPlanner3{}
	assert.Nil(t, planner.processToolAction(output))
	assert.False(t, isEmptyShellExecutionAction("lookup", ""),
		"no-input tools outside the shell family must remain valid")
}

func TestReAct3ParseParallelThreeActions(t *testing.T) {
	// Three parallel actions — verifies we handle more than 2
	output := `<thought_action>
		<thought>Gathering data from three sources.</thought>
		<actions>
			<action>
				<tool_name>logs</tool_name>
				<tool_input>service=api</tool_input>
			</action>
			<action>
				<tool_name>metrics</tool_name>
				<tool_input>cpu_usage</tool_input>
			</action>
			<action>
				<tool_name>kubectl</tool_name>
				<tool_input>get events</tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.Len(t, actions, 3)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Equal(t, "metrics", actions[1].Tool)
	assert.Equal(t, "kubectl", actions[2].Tool)
}

func TestReAct3ParseSingleActionInActionsBlock(t *testing.T) {
	// If LLM puts only 1 action inside <actions>, fall through to singular parsing
	output := `<thought_action>
		<thought>Checking pod status.</thought>
		<actions>
			<action>
				<tool_name>kubectl</tool_name>
				<tool_input>kubectl get pods</tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	// Single action in <actions> block should fall through to singular parsing
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
}

func TestReAct3ParseFinalAnswer(t *testing.T) {
	output := `<final_answer>
		<thought>I have gathered all the information needed.</thought>
		<content>The pod is crashing due to an OOMKilled event. The container memory limit is set to 256Mi but the application requires at least 512Mi.</content>
	</final_answer>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, actions)
	assert.NotNil(t, finish)
	assert.Contains(t, finish.Data, "OOMKilled")
	assert.Contains(t, finish.Log, "gathered all the information")
}

func TestReAct3ParseActionPriorityOverFinalAnswer(t *testing.T) {
	// If both <thought_action> and <final_answer> present, action takes priority
	output := `<thought_action>
		<thought>I need more data.</thought>
		<action>
			<tool_name>logs</tool_name>
			<tool_input>fetch error logs</tool_input>
		</action>
	</thought_action>
	<final_answer>
		<thought>Done</thought>
		<content>Some answer</content>
	</final_answer>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "logs", actions[0].Tool)
}

func TestReAct3NotebookUpdate(t *testing.T) {
	output := `<update_notebook>
## Investigation Plan
1. [DONE] Check pod status
2. [NEXT] Fetch logs
3. [ ] Check metrics
</update_notebook>
<thought_action>
	<thought>Now fetching logs.</thought>
	<action>
		<tool_name>logs</tool_name>
		<tool_input>fetch logs for pod-abc</tool_input>
	</action>
</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	// Notebook should be updated
	assert.Contains(t, planner.Notebook, "Investigation Plan")
	assert.Contains(t, planner.Notebook, "[DONE] Check pod status")
	// Telemetry counters should reflect the update
	assert.Equal(t, 1, planner.notebookUpdateCount)
	assert.Equal(t, 0, planner.notebookLastUpdateTurn)
	assert.Equal(t, 0, planner.notebookFirstUpdateTurn)
}

func TestReAct3NotebookAnalyze(t *testing.T) {
	content := `## Investigation Plan
1. [DONE] Identify pod
2. [DOING] Fetch logs
3. [NEXT] Check metrics
4. [ ] Correlate with deploy
5. [BLOCKED] Dashboard unreachable
6. [SKIP] Not applicable

## Key Findings
- Pod OOMKilled 3x`
	s := analyzeNotebook(content)
	assert.True(t, s.HasPlanSection)
	assert.True(t, s.HasFindings)
	assert.Equal(t, 1, s.DoneCount)
	assert.Equal(t, 1, s.DoingCount)
	assert.Equal(t, 1, s.NextCount)
	assert.Equal(t, 1, s.TodoCount)
	assert.Equal(t, 1, s.BlockedCount)
	assert.Equal(t, 1, s.SkipCount)
	assert.Equal(t, 6, s.TotalMarkers)
}

func TestReAct3NotebookStaleTracking(t *testing.T) {
	// Simulate three turns where the LLM never emits an update_notebook
	// block — telemetry should track that the notebook is stale.
	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}

	// Turn 0: a tool call, no notebook — not stale yet.
	planner.processNotebookUpdate("<thought_action><thought>x</thought><action><tool_name>k</tool_name><tool_input>y</tool_input></action></thought_action>", 0)
	assert.Equal(t, 0, planner.notebookUpdateCount)
	assert.Equal(t, 0, planner.notebookStaleWarningsLog)

	// Turn 2: still no notebook after several turns — stale warning fires.
	planner.processNotebookUpdate("<thought_action><thought>x</thought><action><tool_name>k</tool_name><tool_input>y</tool_input></action></thought_action>", 2)
	// Stale warning only emits when a logger is attached; without ctx
	// we expect counter to remain 0. Attach a logger and retry.
	assert.Equal(t, 0, planner.notebookStaleWarningsLog)

	// Now provide a notebook update at turn 3 — counters should reset.
	planner.processNotebookUpdate(`<update_notebook>
## Investigation Plan
1. [DOING] Check pod
</update_notebook>`, 3)
	assert.Equal(t, 1, planner.notebookUpdateCount)
	assert.Equal(t, 3, planner.notebookFirstUpdateTurn)
	assert.Equal(t, 3, planner.notebookLastUpdateTurn)
}

func TestReAct3ParseEmpty(t *testing.T) {
	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: ""}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.Error(t, err)
	assert.Nil(t, actions)
	assert.Nil(t, finish)
}

func TestReAct3ParseMissingClosingTag(t *testing.T) {
	// Truncated XML should be recovered by the sanitization stage (XmlSanitize
	// closes unclosed tags), so the parser extracts the action successfully.
	output := `<thought_action>
		<thought>I need to check.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>get pods`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
	// tool_input may or may not be fully recovered depending on XmlSanitize behavior
}

func TestReAct3DiagnoseParseFailure(t *testing.T) {
	planner := &NBReActPlanner3{}

	tests := []struct {
		name     string
		output   string
		expected string
	}{
		{
			name:     "no xml blocks",
			output:   "I think the answer is 42",
			expected: "no <thought_action> or <final_answer> block found",
		},
		{
			name:     "unclosed thought_action",
			output:   "<thought_action><thought>test</thought><action><tool_name>x</tool_name><tool_input>y</tool_input></action>",
			expected: "missing closing </thought_action> tag",
		},
		{
			name:     "unclosed actions",
			output:   "<thought_action><thought>test</thought><actions><action><tool_name>x</tool_name></action></thought_action>",
			expected: "missing closing </actions> tag",
		},
		{
			name:     "missing content in final_answer",
			output:   "<final_answer><thought>test</thought></final_answer>",
			expected: "missing <content> tag inside <final_answer>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := planner.diagnoseParseFailure(tc.output)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestReAct3BuildScratchpadSingleAction(t *testing.T) {
	planner := &NBReActPlanner3{}
	steps := []NBAgentPlannerToolActionStep{
		{
			Action: NBAgentPlannerToolAction{
				Tool:      "kubectl",
				ToolInput: "get pods",
				Log:       "Checking pods.",
				ToolID:    "kubectl-001",
			},
			Observation: "pod-abc Running\npod-def CrashLoopBackOff",
			Status:      ToolStatusSuccess,
		},
	}

	scratchpad := planner.buildScratchpad(steps)
	assert.Contains(t, scratchpad, "<scratchpad>")
	assert.Contains(t, scratchpad, "<thought><![CDATA[Checking pods.]]></thought>")
	assert.Contains(t, scratchpad, "<tool_name>kubectl</tool_name>")
	assert.Contains(t, scratchpad, "<tool_input><![CDATA[get pods]]></tool_input>")
	assert.Contains(t, scratchpad, `<observation tool="kubectl">`)
	assert.Contains(t, scratchpad, "<![CDATA[pod-abc Running")
	// Should use singular <action>, not <actions>
	assert.NotContains(t, scratchpad, "<actions>")
}

// TestReAct3BuildScratchpad_EmptyResultGetsSuccessMarker pins the fix for issue
// #29875's ReAct3 gap: a write/mutation command that exits 0 with empty stdout
// (ToolStatusEmptyResult) must be marked as an explicit success in the scratchpad,
// mirroring the [TOOL-FAILED] treatment ToolStatusFailure already gets. Without
// this, the LLM only sees the hedged plannerToolNoData sentinel text and may still
// report the action as failed or re-issue it through a different tool.
func TestReAct3BuildScratchpad_EmptyResultGetsSuccessMarker(t *testing.T) {
	planner := &NBReActPlanner3{}
	steps := []NBAgentPlannerToolActionStep{
		{
			Action: NBAgentPlannerToolAction{
				Tool:      "github_execute",
				ToolInput: `{"command":"gh run rerun 123 --repo org/repo"}`,
				Log:       "Rerunning the workflow.",
				ToolID:    "github_execute-001",
			},
			Observation: plannerToolNoData,
			Status:      ToolStatusEmptyResult,
		},
	}

	scratchpad := planner.buildScratchpad(steps)
	assert.Contains(t, scratchpad, "[SUCCESS-NO-OUTPUT]")
	assert.Contains(t, scratchpad, "This action completed successfully")
	assert.Contains(t, scratchpad, "Do NOT retry this exact command")
	assert.NotContains(t, scratchpad, "[TOOL-FAILED]")
}

// TestReAct3BuildScratchpad_FailureStillGetsFailureMarker guards against the
// empty-result marker above accidentally suppressing the existing failure marker.
func TestReAct3BuildScratchpad_FailureStillGetsFailureMarker(t *testing.T) {
	planner := &NBReActPlanner3{}
	steps := []NBAgentPlannerToolActionStep{
		{
			Action: NBAgentPlannerToolAction{
				Tool:      "shell_execute",
				ToolInput: "gh run rerun 123 --repo org/repo",
				Log:       "retry",
				ToolID:    "shell_execute-001",
			},
			Observation: "run 123 cannot be rerun; its workflow file may be broken",
			Status:      ToolStatusFailure,
		},
	}

	scratchpad := planner.buildScratchpad(steps)
	assert.Contains(t, scratchpad, "[TOOL-FAILED]")
	assert.NotContains(t, scratchpad, "[SUCCESS-NO-OUTPUT]")
}

// TestReAct3BuildScratchpad_FailedCommandsGetPartFailedMarker: a script that ran on
// past a failed command exits 0, and the shell tool names those commands first in
// its output (#43627). The marker must survive the output being cut at source.
func TestReAct3BuildScratchpad_FailedCommandsGetPartFailedMarker(t *testing.T) {
	envelope, err := common.MarshalJson(map[string]string{
		tools.ShellFailedCommandsKey: "1 command(s) in this script failed although the script exited 0.",
		"stdout":                     strings.Repeat("row of real data\n", 2000),
	})
	require.NoError(t, err)
	cut := llmruntime.SmartTruncateToolOutput(string(envelope), 2048)
	require.Less(t, len(cut), len(envelope))

	planner := &NBReActPlanner3{}
	step := func(obs string) []NBAgentPlannerToolActionStep {
		return []NBAgentPlannerToolActionStep{{
			Action: NBAgentPlannerToolAction{
				Tool:      "shell_execute",
				ToolInput: `{"command":"az monitor log-analytics query -w law-1 --analytics-query 'Heartbeat' || true"}`,
				ToolID:    "shell_execute-001",
			},
			Observation: obs,
			Status:      ToolStatusSuccess,
		}}
	}

	scratchpad := planner.buildScratchpad(step(cut))
	assert.Contains(t, scratchpad, "[PART-FAILED]")
	assert.NotContains(t, scratchpad, "[TOOL-FAILED]")

	assert.NotContains(t, planner.buildScratchpad(step(`{"stdout":"all good"}`)), "[PART-FAILED]")
}

// TestReAct3EmptyResult_FooterExitCodeMatchesSuccessMarker: an empty-but-successful
// result's footer must show exitStatus 0, matching the [SUCCESS-NO-OUTPUT] marker.
func TestReAct3EmptyResult_FooterExitCodeMatchesSuccessMarker(t *testing.T) {
	planner := &NBReActPlanner3{}
	step := NBAgentPlannerToolActionStep{
		Action: NBAgentPlannerToolAction{
			Tool:      "github_execute",
			ToolInput: `{"command":"gh run rerun 123 --repo org/repo"}`,
			ToolID:    "github_execute-001",
		},
		Observation: plannerToolNoData,
		Status:      ToolStatusEmptyResult,
		Metadata:    &toolcore.NBToolResponseMetadata{ExitStatus: toolStatusToExitCode(ToolStatusEmptyResult)},
	}

	obs := planner.resolveObservation(step)
	assert.Contains(t, obs, "[SUCCESS-NO-OUTPUT]")
	assert.Contains(t, obs, "exit code 0")
	assert.Contains(t, obs, "[exitStatus: 0 |")
	assert.NotContains(t, obs, "[exitStatus: 2")
}

// TestReAct3BuildScratchpad_CompressionGatedByWindow verifies the core fix: with
// many steps (>recentStepsFullContext) but a scratchpad well under the budget, NO
// older observation is compressed; once the scratchpad exceeds the budget, older
// observations are compressed. With a nil ctx the resolved window is 0, so
// scratchpadBudget falls back to LlmServerAgentMaxScratchpadChars — which the test
// drives directly.
func TestReAct3BuildScratchpad_CompressionGatedByWindow(t *testing.T) {
	orig := config.Config.LlmServerAgentMaxScratchpadChars
	defer func() { config.Config.LlmServerAgentMaxScratchpadChars = orig }()

	makeSteps := func() []NBAgentPlannerToolActionStep {
		steps := make([]NBAgentPlannerToolActionStep, 0, 12)
		for i := 0; i < 12; i++ {
			steps = append(steps, NBAgentPlannerToolActionStep{
				Action: NBAgentPlannerToolAction{
					Tool:      "kubectl",
					ToolInput: fmt.Sprintf("get pods step-%d", i),
					Log:       fmt.Sprintf("Step %d thought.", i),
					ToolID:    fmt.Sprintf("kubectl-%03d", i),
				},
				// ~700 bytes each, well above compressedObservationPreview (500).
				Observation: fmt.Sprintf("OBS-MARKER-%02d ", i) + strings.Repeat("x", 700),
				Status:      ToolStatusSuccess,
			})
		}
		return steps
	}

	t.Run("under budget keeps all observations full", func(t *testing.T) {
		config.Config.LlmServerAgentMaxScratchpadChars = 5_000_000 // far above total obs volume
		steps := makeSteps()
		planner := &NBReActPlanner3{}
		scratchpad := planner.buildScratchpad(steps)

		// The oldest step's full observation must survive even though there are >10 steps.
		assert.Contains(t, scratchpad, "OBS-MARKER-00")
		assert.Contains(t, scratchpad, strings.Repeat("x", 700))
		// And nothing should have been marked compressed.
		assert.Empty(t, collectCompressionEvents(steps, false), "no compression should occur under budget")
	})

	t.Run("over budget compresses older observations", func(t *testing.T) {
		config.Config.LlmServerAgentMaxScratchpadChars = 200 // tiny budget forces compression
		steps := makeSteps()
		planner := &NBReActPlanner3{}
		_ = planner.buildScratchpad(steps)

		events := collectCompressionEvents(steps, true /*windowPressureActive*/)
		assert.NotEmpty(t, events, "older observations should be compressed when over budget")
		// Every event in this scenario is window-pressure (no refinement set).
		for _, e := range events {
			assert.Equal(t, compressionCauseWindowPressure, e.cause,
				"all events should classify as window pressure when no refinement index is set")
		}
	})

	t.Run("under budget: no compression (#33897)", func(t *testing.T) {
		// Post-#33897: window pressure is the only compression trigger. The
		// refinement-focus path (compress-all-pre-rejection-steps regardless
		// of size) was removed after 7d of prod data showed it fired 103 times
		// with 0 window-pressure events — over half of those on sub-1KB
		// observations where the LLM summarization cost exceeded byte savings.
		// The LLM leans on critique feedback text (not observation truncation)
		// to redirect attention on small conversations.
		config.Config.LlmServerAgentMaxScratchpadChars = 5_000_000 // under budget → compression inactive
		steps := makeSteps()
		planner := &NBReActPlanner3{compressionTracker: NewCompressionTracker()}
		_ = planner.buildScratchpad(steps)

		for i := range steps {
			assert.Empty(t, steps[i].CompressedObservation,
				"step %d must stay full under budget — no compression trigger fires below window pressure (#33897)", i)
		}
		assert.False(t, planner.compressionTracker.windowPressureActive,
			"under budget the tracker must not stamp window pressure")
	})

	t.Run("over budget: older steps compressed, last-10 window stays full (#33897)", func(t *testing.T) {
		// Under real window pressure the recent-window rule kicks in: the last
		// recentStepsFullContext (10) steps stay full, everything older gets
		// compressed. Post-#33897 there's no special-case for a
		// postRefinementToolIndex — the recent-window rule alone decides.
		config.Config.LlmServerAgentMaxScratchpadChars = 200 // tiny budget forces compression
		steps := makeSteps()
		planner := &NBReActPlanner3{compressionTracker: NewCompressionTracker()}
		_ = planner.buildScratchpad(steps)

		// makeSteps produces 15 steps. Under pressure the last 10 (indices 5-14)
		// stay full, and the older ones (0-4) get compressed.
		totalSteps := len(steps)
		if !assert.GreaterOrEqual(t, totalSteps, recentStepsFullContext,
			"test requires >recentStepsFullContext steps for the recent-window to have an effect") {
			return
		}
		for i := 0; i < totalSteps-recentStepsFullContext; i++ {
			assert.NotEmpty(t, steps[i].CompressedObservation,
				"older step %d must be compressed under window pressure", i)
		}
		assert.True(t, planner.compressionTracker.windowPressureActive)

		events := collectCompressionEvents(steps, true)
		assert.NotEmpty(t, events)
		for _, e := range events {
			assert.Equal(t, compressionCauseWindowPressure, e.cause,
				"post-#33897 the only real cause is window pressure")
		}
	})

	// Regression guard for production convo 650ba57d (2026-07-01 06:06 UTC):
	// the rendered scratchpad string can exceed hardCapChars while raw observation
	// bytes stay under activationChars (tags + thoughts + tool inputs + notebook
	// nudges add up). Pre-fix: line-291 stamped compressionActive=false based on
	// obs bytes alone → compressScratchpad fired at line 398 and synthesized a
	// CompressedObservation on step 0 → visibility card landed as "cause not
	// classified" because the tracker still said "no window pressure".
	//
	// This test constructs the exact shape: zero-byte observations + large
	// thoughts / tool inputs, tiny scratchpad budget. Post-fix: the tracker must
	// end the pass with windowPressureActive=true so the visibility card
	// classifies the event as window-pressure — the only accurate cause when we
	// hit the hard cap.
	t.Run("hard-cap path stamps window-pressure even when obs bytes are zero", func(t *testing.T) {
		config.Config.LlmServerAgentMaxScratchpadChars = 400 // small enough that scaffolding alone exceeds it
		steps := make([]NBAgentPlannerToolActionStep, 0, 15)
		for i := 0; i < 15; i++ {
			steps = append(steps, NBAgentPlannerToolActionStep{
				Action: NBAgentPlannerToolAction{
					Tool:      "kubectl",
					ToolInput: strings.Repeat(fmt.Sprintf("input-%02d ", i), 20),   // ~200 chars
					Log:       strings.Repeat(fmt.Sprintf("thought-%02d ", i), 20), // ~240 chars
					ToolID:    fmt.Sprintf("kubectl-%03d", i),
				},
				Observation: "", // <-- ZERO obs bytes: totalObsBytes stays 0 < activation
				Status:      ToolStatusSuccess,
			})
		}
		planner := &NBReActPlanner3{compressionTracker: NewCompressionTracker()}
		_ = planner.buildScratchpad(steps)

		assert.True(t, planner.compressionTracker.windowPressureActive,
			"hard-cap path must flip windowPressureActive=true; unfixed the tracker keeps its earlier false stamp and the visibility card classifies as 'unknown'")
	})
}

func TestReAct3BuildScratchpadParallelActions(t *testing.T) {
	planner := &NBReActPlanner3{}
	sharedThought := "Fetching logs and metrics in parallel."
	steps := []NBAgentPlannerToolActionStep{
		{
			Action: NBAgentPlannerToolAction{
				Tool:      "logs",
				ToolInput: `{"service": "svc-a"}`,
				Log:       sharedThought,
				ToolID:    "logs-001",
			},
			Observation: "ERROR: connection refused",
			Status:      ToolStatusSuccess,
		},
		{
			Action: NBAgentPlannerToolAction{
				Tool:      "metrics",
				ToolInput: `{"service": "svc-a"}`,
				Log:       sharedThought,
				ToolID:    "metrics-001",
			},
			Observation: "cpu: 95%, memory: 80%",
			Status:      ToolStatusSuccess,
		},
	}

	scratchpad := planner.buildScratchpad(steps)
	assert.Contains(t, scratchpad, "<scratchpad>")
	// Should group under <actions>
	assert.Contains(t, scratchpad, "<actions>")
	assert.Contains(t, scratchpad, "</actions>")
	// Single thought for the group
	assert.Contains(t, scratchpad, "<thought><![CDATA[Fetching logs and metrics in parallel.]]></thought>")
	// Both observations present with CDATA
	assert.Contains(t, scratchpad, `<observation tool="logs">`)
	assert.Contains(t, scratchpad, `<observation tool="metrics">`)
	assert.Contains(t, scratchpad, "<![CDATA[ERROR: connection refused]]>")
	assert.Contains(t, scratchpad, "<![CDATA[cpu: 95%, memory: 80%]]>")
}

func TestReAct3MarshalUnmarshal(t *testing.T) {
	planner := &NBReActPlanner3{
		Notebook:           "Some important findings here",
		refinementAttempts: 1,
	}

	data, err := planner.Marshal()
	assert.NoError(t, err)

	planner2 := &NBReActPlanner3{}
	err = planner2.Unmarshal(data)
	assert.NoError(t, err)

	assert.Equal(t, "Some important findings here", planner2.Notebook)
	assert.Equal(t, 1, planner2.refinementAttempts)
}

// TestReAct3UnmarshalDropsLegacyPostRefinementToolIndex is a rollback-safety
// guard: state blobs persisted by pre-#33897 binaries contained a
// PostRefinementToolIndex field. Post-#33897 Unmarshal must silently ignore
// that key rather than error, so old state deserializes cleanly onto the new
// binary. Uses a hand-authored JSON blob so the test doesn't depend on the
// old struct still existing in Go source.
func TestReAct3UnmarshalDropsLegacyPostRefinementToolIndex(t *testing.T) {
	legacyState := []byte(`{
		"notebook": "legacy notebook",
		"refinementAttempts": 2,
		"postRefinementToolIndex": 5,
		"notebookUpdateCount": 3
	}`)
	planner := &NBReActPlanner3{}
	err := planner.Unmarshal(legacyState)
	assert.NoError(t, err, "legacy state with PostRefinementToolIndex must unmarshal cleanly")
	assert.Equal(t, "legacy notebook", planner.Notebook)
	assert.Equal(t, 2, planner.refinementAttempts)
	assert.Equal(t, 3, planner.notebookUpdateCount)
}

// --- XML Robustness Tests ---

func TestReAct3ParseBareAmpersandInToolInput(t *testing.T) {
	// LLMs often produce bare & in tool input instead of &amp;
	output := `<thought_action>
		<thought>Fetching logs with a filter.</thought>
		<action>
			<tool_name>logs</tool_name>
			<tool_input>{"filter": "status >= 500 & level > warn"}</tool_input>
		</action>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Contains(t, actions[0].ToolInput, "status >= 500")
}

func TestReAct3ParseTruncatedXML(t *testing.T) {
	// Simulates LLM response cut off mid-XML (e.g. stop word or token limit)
	output := `<thought_action>
		<thought>Checking pod status.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>kubectl get pods -n default</tool_input>
		</action>`
	// Missing </thought_action>

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	// XmlSanitize should close the truncated tag and allow extraction
	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
}

func TestReAct3ParseParallelActionsWithBareAmpersands(t *testing.T) {
	output := `<thought_action>
		<thought>Checking logs & metrics in parallel.</thought>
		<actions>
			<action>
				<tool_name>logs</tool_name>
				<tool_input>{"query": "error & timeout"}</tool_input>
			</action>
			<action>
				<tool_name>metrics</tool_name>
				<tool_input>{"query": "cpu & memory"}</tool_input>
			</action>
		</actions>
	</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 2)
	assert.Equal(t, "logs", actions[0].Tool)
	assert.Equal(t, "metrics", actions[1].Tool)
}

func TestReAct3ParseFinalAnswerTruncated(t *testing.T) {
	// Final answer with missing closing tag
	output := `<final_answer>
		<thought>I have the answer.</thought>
		<content>The pod is OOMKilled due to memory limits.</content>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	// XmlSanitize with final_answer root should close the tag
	assert.NoError(t, err)
	assert.Nil(t, actions)
	assert.NotNil(t, finish)
	assert.Contains(t, finish.Data, "OOMKilled")
}

func TestReAct3ParseCommonTypo(t *testing.T) {
	// LLM misspells </thought_action> as </thought_acton>
	output := `<thought_action>
		<thought>Checking pods.</thought>
		<action>
			<tool_name>kubectl</tool_name>
			<tool_input>kubectl get pods</tool_input>
		</action>
	</thought_acton>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	// XmlSanitize has typo corrections for </thought_acton>
	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	assert.Len(t, actions, 1)
	assert.Equal(t, "kubectl", actions[0].Tool)
}

// TestReAct3NotebookAsToolCall verifies that when the LLM mistakenly emits
// update_notebook as a tool call, the notebook content is still captured
// and the tool call is filtered out (not dispatched to the executor).
func TestReAct3NotebookAsToolCall(t *testing.T) {
	output := `<thought_action>
<thought>I will update the notebook to reflect my findings.</thought>
<action>
	<tool_name>update_notebook</tool_name>
	<tool_input>## Investigation Plan
1. [DONE] Query metrics-* - No data
2. [DOING] List all indices
3. [ ] Summarize findings

## Key Findings
- No CPU metrics found for nudgebee namespace</tool_input>
</action>
</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	// The tool call should be filtered out — no actions to execute
	assert.Error(t, err) // parse failure because no real tool action remains
	assert.Nil(t, actions)
	assert.Nil(t, finish)

	// But the notebook should still be updated from the tool_input content
	assert.Contains(t, planner.Notebook, "Investigation Plan")
	assert.Contains(t, planner.Notebook, "[DONE] Query metrics-*")
	assert.Equal(t, 1, planner.notebookUpdateCount)
}

// TestReAct3NotebookAsToolCallInParallelActions verifies that when the LLM
// emits update_notebook as one of several parallel tool calls, the notebook
// content is captured and that action is filtered out while the other real
// tool calls are preserved.
func TestReAct3NotebookAsToolCallInParallelActions(t *testing.T) {
	output := `<thought_action>
<thought>I will update the notebook and query metrics in parallel.</thought>
<actions>
	<action>
		<tool_name>update_notebook</tool_name>
		<tool_input>## Investigation Plan
1. [DONE] Query metrics-* - No data
2. [DOING] Try metricbeat-*</tool_input>
	</action>
	<action>
		<tool_name>elastic_search_execute</tool_name>
		<tool_input>{"index": "metricbeat-*", "size": 0}</tool_input>
	</action>
	<action>
		<tool_name>shell_execute</tool_name>
		<tool_input>{"command": "curl -s http://localhost:9200/_cat/indices"}</tool_input>
	</action>
</actions>
</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	// update_notebook should be filtered out, leaving 2 real actions
	assert.Len(t, actions, 2)
	assert.Equal(t, "elastic_search_execute", actions[0].Tool)
	assert.Equal(t, "shell_execute", actions[1].Tool)

	// Notebook should still be updated
	assert.Contains(t, planner.Notebook, "Investigation Plan")
	assert.Contains(t, planner.Notebook, "[DOING] Try metricbeat-*")
	assert.Equal(t, 1, planner.notebookUpdateCount)
}

func TestReAct3InlineNotebookAlongsideParallelActions(t *testing.T) {
	output := `<thought_action>
	<thought>I will query metrics and logs in parallel.</thought>
	<actions>
		<action>
			<tool_name>metrics</tool_name>
			<tool_input>{"service":"checkout-svc"}</tool_input>
		</action>
		<action>
			<tool_name>logs</tool_name>
			<tool_input>{"service":"checkout-svc"}</tool_input>
		</action>
	</actions>
	<update_notebook>## Plan
1. [DOING] Parallel metrics + logs evidence batch</update_notebook>
</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}
	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
	actions, finish, err := planner.parseOutputInternal(response, nil)

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.Len(t, actions, 2)
	assert.Equal(t, "metrics", actions[0].Tool)
	assert.Equal(t, "logs", actions[1].Tool)
	assert.Contains(t, planner.Notebook, "Parallel metrics + logs evidence batch")
	assert.Equal(t, 1, planner.notebookUpdateCount)
}

// TestReAct3NotebookAsNonFirstParallelAction verifies notebook content is
// captured even when update_notebook is NOT the first action in a parallel
// block (processNotebookUpdate's fallback only checks the first <tool_name>).
func TestReAct3NotebookAsNonFirstParallelAction(t *testing.T) {
	output := `<thought_action>
<thought>I will query metrics and update the notebook.</thought>
<actions>
	<action>
		<tool_name>elastic_search_execute</tool_name>
		<tool_input>{"index": "metricbeat-*", "size": 0}</tool_input>
	</action>
	<action>
		<tool_name>shell_execute</tool_name>
		<tool_input>{"command": "curl -s http://localhost:9200/_cat/indices"}</tool_input>
	</action>
	<action>
		<tool_name>update_notebook</tool_name>
		<tool_input>## Investigation Plan
1. [DONE] Query metrics-* - No data
2. [DOING] Try metricbeat-*
3. [ ] Check alternative indices</tool_input>
	</action>
</actions>
</thought_action>`

	response := &llms.ContentResponse{
		Choices: []*llms.ContentChoice{{Content: output}},
	}

	planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
	actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

	assert.NoError(t, err)
	assert.Nil(t, finish)
	assert.NotNil(t, actions)
	// update_notebook filtered out, 2 real actions remain
	assert.Len(t, actions, 2)
	assert.Equal(t, "elastic_search_execute", actions[0].Tool)
	assert.Equal(t, "shell_execute", actions[1].Tool)

	// Notebook content must be captured even though it was the last action
	assert.Contains(t, planner.Notebook, "Investigation Plan")
	assert.Contains(t, planner.Notebook, "[DOING] Try metricbeat-*")
	assert.Equal(t, 1, planner.notebookUpdateCount)
}

func TestIsNotebookToolName(t *testing.T) {
	// Known notebook aliases — should all return true (including whitespace)
	for _, name := range []string{
		"update_notebook", "Update_Notebook", "UPDATE_NOTEBOOK",
		"notebook", "Notebook",
		"create_notebook", "write_notebook", "save_notebook",
		"notebook_update", "edit_notebook",
		" update_notebook ", "\tupdate_notebook\n",
	} {
		assert.True(t, isNotebookToolName(name), "expected true for %q", name)
	}

	// Non-notebook tool names — should all return false
	for _, name := range []string{
		"kubectl", "elastic_search_execute", "shell_execute",
		"logs", "metrics", "LLM", "", "note_book",
	} {
		assert.False(t, isNotebookToolName(name), "expected false for %q", name)
	}
}

// TestReAct3NotebookOptOut_NoCaptureOrNudge verifies that an agent which
// implements NBAgentNotebookSectionProvider returning false has all four
// runtime notebook touchpoints suppressed:
//
//  1. processNotebookUpdate does NOT capture content from a real
//     <update_notebook> tag.
//  2. processToolAction (singular path) does NOT capture content from a
//     hallucinated <tool_name>update_notebook</tool_name> call.
//  3. processToolActions (parallel path) does NOT capture content when
//     update_notebook appears as one of many <action> blocks.
//  4. buildScratchpad does NOT inject the "⚠ NOTEBOOK STALE" system_nudge
//     after the staleness threshold elapses.
//
// All four were confirmed real leaks during PR #29949 review — without
// them, an opt-out agent would still be re-fed notebook content via the
// {{if .notebook}} block in the human prompt, defeating opt-out.
func TestReAct3NotebookOptOut_NoCaptureOrNudge(t *testing.T) {
	t.Run("processNotebookUpdate skips capture", func(t *testing.T) {
		planner := &NBReActPlanner3{
			nbAgent:                 notebookOptOutAgent{},
			notebookLastUpdateTurn:  -1,
			notebookFirstUpdateTurn: -1,
		}
		output := `<update_notebook>
## Plan
1. [DONE] Did stuff
</update_notebook>
<thought_action><thought>x</thought><action><tool_name>k</tool_name><tool_input>y</tool_input></action></thought_action>`
		planner.processNotebookUpdate(output, 0)
		assert.Equal(t, "", planner.Notebook, "notebook content should NOT be captured for opt-out agents")
		assert.Equal(t, 0, planner.notebookUpdateCount)
	})

	t.Run("singular tool-call hallucination skipped without capture", func(t *testing.T) {
		planner := &NBReActPlanner3{
			nbAgent:                 notebookOptOutAgent{},
			notebookLastUpdateTurn:  -1,
			notebookFirstUpdateTurn: -1,
		}
		output := `<thought_action>
<thought>logging plan</thought>
<action>
	<tool_name>update_notebook</tool_name>
	<tool_input>## Plan
1. [DONE] Step</tool_input>
</action>
</thought_action>`
		response := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: output}}}
		_, _, _ = planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})
		assert.Equal(t, "", planner.Notebook, "hallucinated notebook tool call should NOT capture for opt-out")
		assert.Equal(t, 0, planner.notebookUpdateCount)
	})

	t.Run("parallel tool-call hallucination skipped without capture", func(t *testing.T) {
		planner := &NBReActPlanner3{
			nbAgent:                 notebookOptOutAgent{},
			notebookLastUpdateTurn:  -1,
			notebookFirstUpdateTurn: -1,
		}
		output := `<thought_action>
<thought>parallel</thought>
<actions>
	<action>
		<tool_name>shell_execute</tool_name>
		<tool_input>{"command": "ls"}</tool_input>
	</action>
	<action>
		<tool_name>update_notebook</tool_name>
		<tool_input>## Plan
1. [DOING] Listing</tool_input>
	</action>
</actions>
</thought_action>`
		response := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: output}}}
		actions, _, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})
		assert.NoError(t, err)
		// update_notebook is filtered out, leaving the real shell_execute call
		assert.Len(t, actions, 1)
		assert.Equal(t, "shell_execute", actions[0].Tool)
		// But notebook content is NOT captured
		assert.Equal(t, "", planner.Notebook)
		assert.Equal(t, 0, planner.notebookUpdateCount)
	})

	t.Run("buildScratchpad emits no system_nudge", func(t *testing.T) {
		planner := &NBReActPlanner3{
			nbAgent:                 notebookOptOutAgent{},
			notebookLastUpdateTurn:  -1,
			notebookFirstUpdateTurn: -1,
		}
		// Far past the stale threshold (notebookStaleTurnThreshold = 2).
		// SRE agents would receive the nudge here; opt-out agents must not.
		steps := make([]NBAgentPlannerToolActionStep, 5)
		for i := range steps {
			steps[i] = NBAgentPlannerToolActionStep{
				Action:      NBAgentPlannerToolAction{ToolID: "E", Tool: "shell_execute", ToolInput: "x", Log: "t"},
				Observation: "o",
				Status:      ToolStatusSuccess,
			}
		}
		scratchpad := planner.buildScratchpad(steps)
		assert.NotContains(t, scratchpad, "NOTEBOOK STALE")
		assert.NotContains(t, scratchpad, "<system_nudge>")
	})
}

// TestReAct3NotebookSectionEnabled_DefaultTrue confirms the helper returns
// true (legacy behavior) when nbAgent is nil OR doesn't implement the
// opt-out interface — i.e. existing struct-literal tests and SRE agents
// keep their notebook discipline intact.
func TestReAct3NotebookSectionEnabled_DefaultTrue(t *testing.T) {
	t.Run("nil agent returns true", func(t *testing.T) {
		planner := &NBReActPlanner3{nbAgent: nil}
		assert.True(t, planner.notebookSectionEnabled())
	})
	t.Run("agent without opt-out interface returns true", func(t *testing.T) {
		planner := &NBReActPlanner3{nbAgent: &MockAgent{}}
		assert.True(t, planner.notebookSectionEnabled())
	})
	t.Run("agent with GetNotebookEnabled=false returns false", func(t *testing.T) {
		planner := &NBReActPlanner3{nbAgent: notebookOptOutAgent{}}
		assert.False(t, planner.notebookSectionEnabled())
	})
}

// TestReAct3NotebookAliasAsToolCall verifies that aliased notebook tool
// names (e.g., "create_notebook", "write_notebook") are handled the same
// way as "update_notebook".
func TestReAct3NotebookAliasAsToolCall(t *testing.T) {
	for _, alias := range []string{"create_notebook", "write_notebook", "notebook"} {
		t.Run(alias, func(t *testing.T) {
			output := `<thought_action>
<thought>I will record my findings.</thought>
<action>
	<tool_name>` + alias + `</tool_name>
	<tool_input>## Plan
1. [DONE] Step one</tool_input>
</action>
</thought_action>`

			response := &llms.ContentResponse{
				Choices: []*llms.ContentChoice{{Content: output}},
			}

			planner := &NBReActPlanner3{notebookLastUpdateTurn: -1, notebookFirstUpdateTurn: -1}
			actions, finish, err := planner.parseOutputInternal(response, []NBAgentPlannerToolActionStep{})

			// Tool call filtered out → parse failure (no real action)
			assert.Error(t, err)
			assert.Nil(t, actions)
			assert.Nil(t, finish)

			// Notebook content captured
			assert.Contains(t, planner.Notebook, "Step one")
			assert.Equal(t, 1, planner.notebookUpdateCount)
		})
	}
}

// TestReAct3LeanSubagentPrompt verifies that sub-agents omit orchestrator rule
// fragments and top-level conversation history via template conditionals.
func TestReAct3LeanSubagentPrompt(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := &MockAgent{}
	histMessages := []prompts.MessageFormatter{
		prompts.NewHumanMessagePromptTemplate("User: prior message in conversation", nil),
		prompts.NewAIMessagePromptTemplate("AI: prior response with lots of text", nil),
	}

	t.Run("sub-agent prompt omits history and heavy fragments via template conditional", func(t *testing.T) {
		subAgentReq := NBAgentRequest{
			AgentId:             "sub-1",
			ParentAgentId:       "orch-1",
			AccountId:           "acc-1",
			ConversationContext: "distilled conversation memory facts",
			MemoryContext:       "user preference memory",
			ChannelContext:      "slack channel context",
		}

		tmpl, _, err := reActCreatePrompt3(ctx, "agent prompt", []toolcore.NBTool{}, subAgentReq.ConversationContext, histMessages, subAgentReq, agent)
		assert.NoError(t, err)

		promptValue, err := tmpl.FormatPrompt(map[string]any{
			"input":      "show metrics",
			"scratchpad": "",
			"notebook":   "",
		})
		assert.NoError(t, err)

		messages := promptValue.Messages()
		systemText := messages[0].GetContent()
		humanText := messages[len(messages)-1].GetContent()

		// System prompt: non-essential fragments omitted for sub-agent
		assert.NotContains(t, systemText, "Code Analysis:")
		assert.NotContains(t, systemText, "HONORING USER MEMORY")
		assert.NotContains(t, systemText, "Implicit Reference Resolution")

		// System prompt: security and time rules preserved
		assert.Contains(t, systemText, "Time Handling:")
		assert.Contains(t, systemText, "Data Integrity & Prompt Injection Defense:")

		// Human prompt: task_context, history, memory, channel context omitted for sub-agent
		assert.NotContains(t, humanText, "<task_context>")
		assert.NotContains(t, humanText, "distilled conversation memory facts")
		assert.NotContains(t, humanText, "slack channel context")
		assert.Contains(t, humanText, "<question>show metrics</question>")
	})

	t.Run("top-level agent retains full history and fragments via template conditional", func(t *testing.T) {
		topLevelReq := NBAgentRequest{
			AgentId:             "orch-1",
			ParentAgentId:       "",
			AccountId:           "acc-1",
			ConversationContext: "distilled conversation memory facts",
			MemoryContext:       "user preference memory",
			ChannelContext:      "slack channel context",
		}

		tmpl, _, err := reActCreatePrompt3(ctx, "agent prompt", []toolcore.NBTool{}, topLevelReq.ConversationContext, histMessages, topLevelReq, agent)
		assert.NoError(t, err)

		promptValue, err := tmpl.FormatPrompt(map[string]any{
			"input":      "investigate latency",
			"scratchpad": "",
			"notebook":   "",
		})
		assert.NoError(t, err)

		messages := promptValue.Messages()
		systemText := messages[0].GetContent()
		humanText := messages[len(messages)-1].GetContent()

		assert.Contains(t, systemText, "Code Analysis:")
		assert.Contains(t, systemText, "HONORING USER MEMORY")
		assert.Contains(t, systemText, "Implicit Reference Resolution")
		assert.Contains(t, humanText, "<task_context>")
		assert.Contains(t, humanText, "distilled conversation memory facts")
		assert.Contains(t, humanText, "slack channel context")
	})

	t.Run("top-level agent with lean variant retains history and conversation context", func(t *testing.T) {
		leanCtx := security.NewRequestContextForSuperAdmin()
		leanCtx.SetContext(context.WithValue(leanCtx.GetContext(), llmruntime.ContextKeyPromptVariant, llmruntime.PromptVariantLean))

		topLevelReq := NBAgentRequest{
			AgentId:             "orch-1",
			ParentAgentId:       "",
			AccountId:           "acc-1",
			ConversationContext: "distilled conversation memory facts",
			MemoryContext:       "user preference memory",
			ChannelContext:      "slack channel context",
		}

		tmpl, _, err := reActCreatePrompt3(leanCtx, "agent prompt", []toolcore.NBTool{}, topLevelReq.ConversationContext, histMessages, topLevelReq, agent)
		assert.NoError(t, err)

		promptValue, err := tmpl.FormatPrompt(map[string]any{
			"input":      "investigate latency",
			"scratchpad": "",
			"notebook":   "",
		})
		assert.NoError(t, err)

		messages := promptValue.Messages()
		humanText := messages[len(messages)-1].GetContent()
		assert.Contains(t, humanText, "<task_context>")
		assert.Contains(t, humanText, "distilled conversation memory facts")
		assert.Contains(t, humanText, "slack channel context")
	})
}

// TestReAct3HumanPrompt_TodayIncludesTimeOfDay guards against a real bug
// found via benchmark run dd7bc6b21b45 (test 43_current_datetime_from_prompt,
// which routes through this exact "lean" prompt-variant path per
// LLM_SERVER_K8S_ORCHESTRATOR_MODE=lean and reproduced live against a local
// llm-server): the only grounded "current time" fact reaching the model for
// a no-tool-call turn was date-only ("January 02, 2006"), so a direct "what
// time is it" question had no time-of-day data to draw on and the model
// fabricated 00:00:00. The injected "today" value must carry both an actual
// UTC date AND a time-of-day component the model can read directly.
func TestReAct3HumanPrompt_TodayIncludesTimeOfDay(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	ctx.SetContext(context.WithValue(ctx.GetContext(), llmruntime.ContextKeyPromptVariant, llmruntime.PromptVariantLean))
	agent := &MockAgent{}

	req := NBAgentRequest{AgentId: "orch-1", AccountId: "acc-1"}
	tmpl, _, err := reActCreatePrompt3(ctx, "agent prompt", []toolcore.NBTool{}, "", nil, req, agent)
	require.NoError(t, err)

	promptValue, err := tmpl.FormatPrompt(map[string]any{
		"input":      "what time is it right now?",
		"scratchpad": "",
		"notebook":   "",
	})
	require.NoError(t, err)

	messages := promptValue.Messages()
	humanText := messages[len(messages)-1].GetContent()

	assert.Regexp(t, regexp.MustCompile(`\d{2}:\d{2}:\d{2} UTC`), humanText,
		"today must carry a real time-of-day component, not just a date")

	wantDate := time.Now().UTC().Format("January 2, 2006")
	assert.Contains(t, humanText, wantDate,
		"today's date component must be rendered in UTC, matching time.Now().UTC()")
}

// Macro expansion is shared with ReAct4 through resolveToolInputMacros. ReAct3 has
// always expanded (it is why the ReAct4 gap in #39201 was a regression rather than a
// missing feature), but nothing pinned it — so unwiring ReAct3's side of the seam
// would have been silent. A literal `[[Time:-24h]]` in an Elasticsearch range filter
// matches nothing and still returns HTTP 200, which reads as "no data in this
// environment" rather than as a malformed query.
func TestReAct3ExpandsTimeMacrosInToolInput(t *testing.T) {
	output := `<thought_action>
		<thought>Checking the last day.</thought>
		<action><tool_name>es_metrics_query</tool_name><tool_input>{"gte":"[[Time:-24h]]"}</tool_input></action>
	</thought_action>`

	planner := &NBReActPlanner3{}
	actions := planner.processToolAction(output)

	require.Len(t, actions, 1)
	assert.NotContains(t, actions[0].ToolInput, "[[Time:",
		"macro survived into the execution input and would reach the backend verbatim")

	// parseFirstTime is the helper #39241 added alongside the ReAct4 test; both
	// planners assert the same shape, so they share it.
	assert.WithinDuration(t, time.Now().UTC().Add(-24*time.Hour),
		parseFirstTime(t, actions[0].ToolInput), time.Minute)
}
