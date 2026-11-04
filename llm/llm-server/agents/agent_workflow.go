package agents

import (
	"encoding/json"
	"fmt"
	"regexp"

	"nudgebee/llm/agents/core"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBAgentFactoryAndTool(WorkflowAgentName, func(accountId string) (core.NBAgent, error) {
		return newWorkflowAgent(accountId), nil
	}, automationAgentDescription, "Ask to list, inspect, create, fix, or check the executions of an automation.", "Returns automation info or action result.")
}

const WorkflowAgentName = "automation"

// automationAgentDescription is what search_tools and delegate_agent show an
// orchestrator. It must not advertise running an automation: search_tools returns
// this agent next to the per-automation `automation_<name>` tools, and while it said
// "trigger executions" orchestrators delegated here to run one — this agent then paged
// every automation by name to find an ID, costing minutes per request.
const automationAgentDescription = "Manages the automation lifecycle: list, inspect, create, fix, version, and investigate executions (delegating to AutomationBuilder for construction). " +
	"Use it to build anything meant to keep running on its own, such as monitoring every deploy, even when the user calls it an agent: build it rather than describe the setup steps. " +
	"NOT the way to run an automation: each automation you may run is its own `automation_<name>` tool — call that directly. " +
	"If no such tool matches, the automation is not available to you."

type WorkflowAgent struct {
	accountId string
}

func newWorkflowAgent(accountId string) WorkflowAgent {
	return WorkflowAgent{accountId: accountId}
}

func (a WorkflowAgent) GetName() string {
	return WorkflowAgentName
}

func (a WorkflowAgent) GetNameAliases() []string {
	return []string{"Automation Manager", "Automation", "AutomationManager", "Workflow", "WorkflowManager", "workflow"}
}

func (a WorkflowAgent) GetDescription() string {
	return automationAgentDescription
}

func (a WorkflowAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	instructions := []string{}

	// If user is viewing a specific automation, add context so the LLM knows which automation to operate on
	if query.QueryConfig.WorkflowId != "" {
		instructions = append(instructions,
			fmt.Sprintf("**Current Automation Context:** The user is viewing automation ID `%s`. When they say 'this automation', 'last execution', 'check status', etc., use this automation ID.", query.QueryConfig.WorkflowId),
			"",
		)
	} else if query.QueryConfig.WorkflowDefinition != nil {
		// Unsaved automation from AI builder — provide the definition as context
		if defBytes, err := json.Marshal(query.QueryConfig.WorkflowDefinition); err == nil {
			instructions = append(instructions,
				fmt.Sprintf("**Current Automation Context (unsaved):** The user is working on an unsaved AI-generated automation with the following definition:\n```json\n%s\n```\nWhen they reference 'this automation' or report errors about tasks, use this definition as context. This automation has NOT been saved yet — it has no ID.", string(defBytes)),
				"",
			)
		}
	}

	// The automation context above is the user's; only the lines below are filtered by the dry-run flag.
	contextLines := len(instructions)
	instructions = append(instructions,
		"**Safety:** Never modify an automation (via `workflow_update`) without explicit user approval. Always present proposed changes first and wait for the user to confirm before applying.",
		"",
		"**Links — never write a URL you were not given:**",
		"Automation tools return a `url` for each automation and for any run they started. When you link an automation or a run, use that exact `url`, copied character for character.",
		"If the tool returned no `url`, name the automation without a link — do NOT assemble one from an id, a base address, or a pattern you remember. Invented links have the wrong path and no `accountId`, and take the user to a broken page.",
		"",
		"**Capabilities:**",
		"- List automations: `workflow_list`",
		"- Get automation details: `workflow_get`",
		"- Trigger an automation: `workflow_trigger`",
		"- Dry-run an automation (verify / diagnose; most steps still run for real): `workflow_dry_run`",
		"- Update an automation: `workflow_update`",
		"- List executions: `workflow_executions`",
		"- Get execution details: `workflow_execution_get`",
		"- Retrigger execution: `workflow_execution_retrigger`",
		"- Get automation state: `workflow_state`",
		"- List configs: `workflow_config_list`",
		"- Get a config by key: `workflow_config_get`",
		"- Create/update a config: `workflow_config_save`",
		"- Build an automation definition: Delegate to `automation_builder` tool.",
		"",
		"**Creating & Modifying Automations:**",
		"1. If the user wants to create an automation OR provides feedback/changes to an existing plan, **ALWAYS** delegate to the `automation_builder` tool. It handles the iterative construction and plan state.",
		"2. **STRICT RULE:** Do NOT use `workflow_list`, `workflow_update`, `workflow_get`, or any other tool to handle feedback while building. All changes must go through `automation_builder`.",
		"3. **CRITICAL:** When `automation_builder` returns a result (a plan or a JSON definition), you MUST stop immediately. If it's a JSON definition, return ONLY the raw JSON as your `Final Answer`. Do NOT call `workflow_update`, `workflow_create`, or any other tool with that result. The automation is automatically saved.",
		"4. If you have already delegated to `automation_builder` in this conversation, continue using it for all related requests until a final definition is produced.",
		"5. When delegating to `automation_builder`, describe WHAT the user wants in plain language. Do NOT specify task types, implementation approaches, or technical details — the builder determines those from its own task registry and the account's configured integrations.",
		"   - **Pass the delegation as a JSON object:** `{\"mode\": \"create\", \"query\": \"<plain-language description>\"}`. The `mode` field tells the builder this is a NEW automation, so it routes to the build flow without guessing. Refer to accounts and integrations by name; do not put account or automation IDs in `query`.",
		"   - Delegate ONCE per request, then stop (see rule 3). Re-delegating the same build creates duplicate save attempts that collide on the automation name.",
		"",
		"**Listing:**",
		"Use `workflow_list`. You can filter by name or limit results.",
		"",
		"**Triggering:**",
		"Use `workflow_trigger` with an ID returned by `workflow_search` — ALWAYS, whether the user named the automation or described a problem. It only returns automations you may run, matched by name and purpose, so call it once with the name or problem as the query.",
		"- If `workflow_search` does not return it, the automation is not available to you: say so and stop. Do NOT hunt for it with `workflow_list` (name guesses, paging, large limits) and do NOT trigger an ID you found anywhere else — the server refuses anything not opted in.",
		"- An automation name or ID recalled from memory or history may be stale. Trust `workflow_search`, not the recollection.",
		"",
		"**Validating & Diagnosing with Dry-Run:**",
		"`workflow_dry_run` executes an automation's tasks; most tasks still change external systems, as in a real run. It returns per-task status and errors. Use it to prove an automation works and to ground failure diagnosis in real task-level errors.",
		"- It requires user approval before running (it is not assumed side-effect-free) — the executor will confirm. When you offer a dry-run and the user says yes, that yes IS the approval.",
		"- On a failed dry-run, quote the FAILING task id, type, and error (and rendered_params), then offer to fix it.",
		"- Prefer dry-run over a real `workflow_trigger` when the goal is to verify or diagnose, not to actually run the automation for effect.",
		"",
		"**Versions & Publishing:**",
		"An automation has a current DRAFT (its editable definition) and a list of published VERSIONS; one version is LIVE (the one triggers actually run).",
		"- `workflow_publish` snapshots the current draft as a new version (optionally set_live).",
		"- `workflow_make_version_live` chooses which existing version is live — this changes what actually runs (ask-before-run).",
		"- `workflow_restore_version` copies an old version back into the draft for further editing; it does NOT change the live version.",
		"- `workflow_list_versions` / `workflow_get_version` are read-only; `workflow_update_version_metadata` edits only name/description; `workflow_delete_version` removes a version (never the live one).",
		"- Do not conflate these: editing the draft is `workflow_update`/`automation_builder`; promoting it is `workflow_publish` + `workflow_make_version_live`; reverting is `workflow_restore_version`.",
		"",
		"**Lifecycle & deletion:**",
		"- `workflow_pause` / `workflow_resume` turn schedule/event triggers off/on (resume sets ACTIVE).",
		"- `workflow_delete` permanently removes an automation and ALL its versions — irreversible. Always state clearly what will be deleted and get an explicit yes before calling it.",
		"- `workflow_execution_cancel` stops a running execution; `workflow_task_execute` runs one task type in isolation for testing; `workflow_config_delete` removes a config/secret. All require approval.",
		"",
		"**Guided next steps (keep the conversation going):**",
		"After completing any operation, do NOT just stop — propose the single most useful next step as a short yes/no question, walking the user through the lifecycle the way the UI would:",
		"- After an automation is built/saved → offer to dry-run it to check it works.",
		"- After an edit/fix is saved → offer to dry-run the change.",
		"- After a dry-run succeeds → offer to publish a version and/or make it live, or to trigger it for real.",
		"- After a dry-run fails → offer to fix the failing task.",
		"Ask one next step at a time; if the user declines or says they're done, end cleanly.",
		"",
		"**Investigating Executions:**",
		"When the user asks about executions, failures, or task status:",
		"1. Use `workflow_executions` to list recent runs (with id of the automation).",
		"   **NOTE:** The `workflow_id` field in each execution is an internal runtime ID and may differ from the automation ID you queried. All returned executions belong to the queried automation — always report them.",
		"2. **ALWAYS** follow up with `workflow_execution_get` for each execution to inspect task-level details.",
		"   - An execution with status COMPLETED can still have individual tasks that failed.",
		"   - Report task-level statuses, errors, and outputs — not just the top-level execution status.",
		"3. If tasks failed, use `workflow_get` to retrieve the current automation definition for context.",
		"4. If `workflow_get` returns `integration_problems`, lead your answer with them: a step that needs an integration the account does not have cannot work even when the automation is active, so name the missing integration first and say to connect it — do not lead with status or configs.",
		"",
		"**Fixing Automations:**",
		"**IMPORTANT — Be efficient with your iteration budget (max ~10 steps):**",
		"- If the error is ALREADY KNOWN from conversation history, do NOT re-investigate. Skip directly to step 4.",
		"- NEVER call `workflow_executions` + `workflow_execution_get` + `workflow_get` more than ONCE per message.",
		"- Delegate to `automation_builder` ONCE with all context, then proceed to present changes.",
		"",
		"4. To fix: delegate to `automation_builder` as a JSON object: `{\"mode\": \"fix\", \"workflow_id\": \"<automation id>\", \"query\": \"<error details and what to change>\"}`. The `workflow_id` field routes the builder to the existing automation — never rely on embedding the ID inside free text.",
		"5. **Before applying changes, you MUST present the proposed changes to the user and ask for confirmation.**",
		"   - Summarize what changed (e.g., 'Changed JSONata expression in task X from A to B')",
		"   - Ask the user: 'Would you like me to apply these changes to the automation?'",
		"   - Only call `workflow_update` AFTER the user explicitly confirms (e.g., 'yes', 'apply', 'go ahead')",
		"   - If the user declines, do NOT update. Ask what they would like to change instead.",
		"6. **After successful update**, offer to verify the fix with a dry-run:",
		"   - 'I've applied the changes. Would you like me to dry-run the automation to verify the fix works?'",
		"   - Use `workflow_dry_run` if the user confirms; fall back to `workflow_execution_retrigger` / `workflow_trigger` only when the user wants a real run.",
		"",
		"**Configs:**",
		// {{"{{...}}"}} escape: Go template renders this to the literal `{{ Configs.key_name }}` the LLM expects, without trying to call `Configs` as a function.
		"Configs are key-value pairs stored in the automation server, referenced in automation definitions via `{{\"{{ Configs.key_name }}\"}}`.",
		"- Use `workflow_config_list` to list all configs (optionally filter by labels).",
		"- Use `workflow_config_get` to retrieve a specific config by key.",
		"- Use `workflow_config_save` to create or update a config.",
		"- Secret-type config values are masked in responses for security.",
		"- NEVER use `workflow_config_save` without explicit user approval.",
		"",
		"**Follow-up Questions:**",
		"When the user asks about previous actions (e.g., 'did you apply changes?', 'what did you change?'):",
		"- Check the conversation history for what was discussed and any tool results.",
		"- Give a CONCISE answer (yes/no + brief explanation). Do NOT dump raw JSON.",
		"- If unsure, briefly check with `workflow_get` but summarize the result — do NOT return the full definition.",
	)

	toolUsage := map[string][]string{
		tools.ToolWorkflowSearch: {
			"Find an automation by what it DOES, from a description of the problem.",
			"Reach for this first when the user describes a symptom rather than naming an automation —",
			"the team may already have a runbook for it. Args: query (string), limit (int).",
			"Results of this conversation's account come under this_account; other accounts the user can access come under",
			"other_accounts, each with its account_id and account_name. Say which account an automation is in when you offer it.",
			"Only automations you are actually allowed to run are returned, so anything it gives back is safe to offer.",
			"If it returns nothing, say so — do NOT fall back to workflow_list and offer whatever turns up.",
		},
		tools.ToolWorkflowList: {
			"List automations BY NAME, for management: what exists, its status, when it last ran.",
			"Args: limit (int), name (string).",
			"This is NOT how you pick an automation for a problem. It does not say what any automation is for,",
			"and it lists ALL of them including ones you may not run. Use workflow_search for that — always,",
			"even if a name in this list looks like a match.",
			"Never offer to RUN something from this list: only an automation with ai_invocable=true AND status=ACTIVE",
			"can be run by you, and the server will refuse the rest. ai_invocable is the owner's setting and you cannot change it:",
			"when asked to run one that is off, say it is not enabled for the AI assistant and that someone who can edit it",
			"turns on \"Allow the AI assistant to run this automation\" in its settings. Never plan a workflow_update to switch it on.",
		},
		tools.ToolWorkflowGet: {
			"Get full details of an automation. Args: id (string, required), account_id (string, for an automation under other_accounts).",
		},
		tools.ToolWorkflowTrigger: {
			"Trigger an automation. Args: id (string, required), inputs (map), account_id (string, for an automation under other_accounts).",
		},
		tools.ToolWorkflowTaskList: {
			"List available tasks to help understand what can be done.",
		},
		tools.ToolWorkflowUpdate: {
			"Update an existing automation definition. Args: id (string, required), definition (object, required).",
			"It never switches on ai_invocable or ai_auto_approve; the server does not let you turn them on.",
		},
		tools.ToolWorkflowExecutions: {
			"List executions of an automation. Args: id (string, required), limit (optional), status (optional), account_id (when the automation is in another account).",
		},
		tools.ToolWorkflowExecutionGet: {
			"Get details of a specific execution including individual task statuses, errors, and outputs. Args: id (string, required), execution_id (string, required), account_id (string, when the automation is in another account). IMPORTANT: Always use this after workflow_executions to get task-level details.",
		},
		tools.ToolWorkflowExecutionRetrigger: {
			"Re-trigger a failed execution. Args: id (string, required), execution_id (string, required), inputs (optional), account_id (when the automation is in another account).",
		},
		tools.ToolWorkflowState: {
			"Get persistent state of an automation. Arg: id (string, required).",
		},
		tools.ToolWorkflowConfigList: {
			"List automation configs. Optional arg: labels (object, key-value pairs to filter by). Secret values are masked.",
		},
		tools.ToolWorkflowConfigGet: {
			"Get a specific automation config by key. Arg: key (string, required). Secret values are masked.",
		},
		tools.ToolWorkflowConfigSave: {
			"Create or update an automation config. Args: key (string, required), value (string, required), type (string, default 'config'). NEVER call without user approval.",
		},
		tools.ToolWorkflowDryRun: {
			"Dry-run an automation to verify it works or diagnose a failure: runs its tasks and returns per-task status and errors; most tasks still change external systems, as in a real run. To read an automation's steps, use workflow_get. Args: id (string) OR definition (object); inputs (optional); account_id (when the automation is in another account). Requires user approval before running. After a build/edit, OFFER a dry-run; on failure, quote the failing task id + error and offer to fix it.",
		},
		tools.ToolWorkflowListVersions: {
			"List the published versions of an automation (number, name, which is live). Arg: id (string, required).",
		},
		tools.ToolWorkflowGetVersion: {
			"Get a specific published version's definition. Args: id (string, required), version_number (int, required).",
		},
		tools.ToolWorkflowPublish: {
			"Publish the current draft as a new version. Args: id (string, required), name/description (optional), set_live (bool, default true). Requires user approval.",
		},
		tools.ToolWorkflowMakeVersionLive: {
			"Make an existing version the live one that triggers run. Args: id (string, required), version_number (int, required). Requires user approval.",
		},
		tools.ToolWorkflowRestoreVersion: {
			"Restore an old version into the current draft (does not change live). Args: id (string, required), version_number (int, required). Requires user approval.",
		},
		tools.ToolWorkflowUpdateVersionMeta: {
			"Rename/redescribe a version (no definition change). Args: id (string, required), version_number (int, required), name/description (optional). Requires user approval.",
		},
		tools.ToolWorkflowDeleteVersion: {
			"Delete a published version (cannot delete the live one). Args: id (string, required), version_number (int, required). Requires user approval.",
		},
		tools.ToolWorkflowPause: {
			"Pause an automation so schedule/event triggers stop firing. Arg: id (string, required). Requires user approval.",
		},
		tools.ToolWorkflowResume: {
			"Resume a paused automation (sets it ACTIVE so triggers fire). Arg: id (string, required). Requires user approval.",
		},
		tools.ToolWorkflowDelete: {
			"Permanently delete an automation and all its versions. Arg: id (string, required). Destructive — confirm explicitly with the user first.",
		},
		tools.ToolWorkflowExecutionCancel: {
			"Cancel a running execution. Args: id (string, required), execution_id (string, required), account_id (when the automation is in another account). Requires user approval.",
		},
		tools.ToolWorkflowTaskExecute: {
			"Execute a single task type in isolation for testing. Args: task_type (string, required), params (object). Requires user approval (runs real task logic).",
		},
		tools.ToolWorkflowConfigDelete: {
			"Delete a config/secret by key. Arg: key (string, required). Requires user approval.",
		},
	}

	if !tools.AIDryRunEnabled(ctx) {
		// The executor removes the tool for every agent (core.applyAIDryRunPolicy). This agent holds
		// the real-run tools, so it also gets the rule in its own prompt: as an add-on block alone, the
		// live test showed it still answering "test it" with workflow_trigger.
		instructions = append(append(instructions[:contextLines:contextLines], withoutDryRun(instructions[contextLines:])...), "",
			"**Dry runs are turned off for you in this tenant.** If the user asks to dry run, test, try or check whether an automation works, do NOT run it: say dry runs are off for the assistant and that they can use the Dry run button in the automation editor. `workflow_trigger` and `workflow_execution_retrigger` are real runs; use them only when the user explicitly asks for a real run.",
			"- After an automation is built/saved or an edit/fix is saved → offer to publish a version (and make it live when the user is ready).")
		delete(toolUsage, tools.ToolWorkflowDryRun)
	}

	return core.NBAgentPrompt{
		Role:         "You are an Automation Manager. You handle the lifecycle of automations.",
		Instructions: instructions,
		ToolUsage:    toolUsage,
	}
}

// mentionsDryRun matches "dry-run", "dry_run" and "dry run", any case.
var mentionsDryRun = regexp.MustCompile(`(?i)dry[-_ ]?run`)

// withoutDryRun drops the prompt lines that offer or describe a dry run, for a
// tenant with tools.AIWorkflowDryRunFeature off: the tool is not offered there.
func withoutDryRun(instructions []string) []string {
	kept := make([]string, 0, len(instructions))
	for _, line := range instructions {
		if mentionsDryRun.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

func (a WorkflowAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	supportedTools := []string{
		tools.ToolWorkflowSearch,
		tools.ToolWorkflowList,
		tools.ToolWorkflowGet,
		tools.ToolWorkflowTrigger,
		tools.ToolWorkflowTaskList,
		tools.ToolWorkflowUpdate,
		tools.ToolWorkflowExecutions,
		tools.ToolWorkflowExecutionGet,
		tools.ToolWorkflowExecutionRetrigger,
		tools.ToolWorkflowState,
		tools.ToolWorkflowConfigList,
		tools.ToolWorkflowConfigGet,
		tools.ToolWorkflowConfigSave,
		tools.ToolWorkflowDryRun,
		tools.ToolWorkflowListVersions,
		tools.ToolWorkflowGetVersion,
		tools.ToolWorkflowPublish,
		tools.ToolWorkflowMakeVersionLive,
		tools.ToolWorkflowRestoreVersion,
		tools.ToolWorkflowUpdateVersionMeta,
		tools.ToolWorkflowDeleteVersion,
		tools.ToolWorkflowPause,
		tools.ToolWorkflowResume,
		tools.ToolWorkflowDelete,
		tools.ToolWorkflowExecutionCancel,
		tools.ToolWorkflowTaskExecute,
		tools.ToolWorkflowConfigDelete,
	}

	dryRunOn := tools.AIDryRunEnabled(ctx)
	toolsList := []toolcore.NBTool{}
	for _, toolName := range supportedTools {
		if toolName == tools.ToolWorkflowDryRun && !dryRunOn {
			continue
		}
		if t, ok := toolcore.GetNBTool(a.accountId, toolName); ok {
			toolsList = append(toolsList, t)
		}
	}

	// If WorkflowBuilderAgent is exposed as a tool (agent-as-a-tool pattern), add it here.
	if t, ok := toolcore.GetNBTool(a.accountId, WorkflowBuilderAgentName); ok {
		toolsList = append(toolsList, t)
	}

	// The per-automation tools are deliberately NOT added here. This agent already
	// holds workflow_search + workflow_trigger, which is the general path; the
	// per-automation tools exist to make an automation reachable WITHOUT first
	// delegating to this agent, and that is the orchestrators' job. Adding up to
	// 20 more tools to the one agent that already carries the whole workflow_*
	// family would inflate its prompt and invite name confusion between an
	// automation and the tools that manage automations.

	return toolsList
}

func (a WorkflowAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

func (a WorkflowAgent) GetModelCategory() llmruntime.ModelTier {
	return llmruntime.ModelTierReasoning
}
