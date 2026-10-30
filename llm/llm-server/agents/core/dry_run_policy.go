package core

import (
	"strings"

	"nudgebee/llm/security"
	"nudgebee/llm/tools"
)

// noAIDryRunRule is what every agent is told when its tenant has
// tools.AIWorkflowDryRunFeature off: asked to dry-run an automation, the router
// fell back to the automation's own run tool, a real run (#42752).
const noAIDryRunRule = "Dry runs of automations are turned off for the AI assistant in this tenant. " +
	"If the user asks to dry run or test an automation, say so and that they can use the Dry run button in the automation editor. " +
	"Do NOT run the automation for real instead (workflow_trigger, workflow_execution_retrigger or an automation_<name> tool) " +
	"unless the user explicitly asks for a real run."

// applyAIDryRunPolicy removes the dry-run tool from every agent of a request whose
// tenant has tools.AIWorkflowDryRunFeature off, and tells the agent not to swap in
// a real run. runbook-server refuses the dry run itself; this keeps it from being offered.
func applyAIDryRunPolicy(ctx *security.RequestContext, request *NBAgentRequest) {
	if tools.AIDryRunEnabled(ctx) {
		return
	}
	// Merged first: Merge keeps the receiver's non-empty DisabledTools, so adding
	// to an empty list here would otherwise hide the account's own disabled_tools.
	caps := request.Capabilities.Merge(request.QueryConfig.Capabilities)
	// Copy before appending: sibling delegates may share slice storage.
	caps.DisabledTools = append(append([]string(nil), caps.DisabledTools...), tools.ToolWorkflowDryRun)
	request.Capabilities = caps
	request.AgentInstructions = strings.TrimSpace(request.AgentInstructions + "\n\n" + noAIDryRunRule)
}
