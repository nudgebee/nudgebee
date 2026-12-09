package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
)

// customAgentToolsCache is a module-level TTL cache for resolved tool lists, keyed by
// "accountId:agentName". Avoids repeated DB lookups for sub-agent tools on every request
// since nbCustomAgent instances are created fresh per invocation.
type customAgentToolsCache struct {
	mu   sync.RWMutex
	data map[string]struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}
}

const customAgentToolsCacheTTL = 30 * time.Minute

var customAgentToolsCacheInst = &customAgentToolsCache{
	data: make(map[string]struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}),
}

func init() {
	RegisterAgentCacheInvalidator(func(accountId, agentName string) {
		customAgentToolsCacheInst.delete(accountId, agentName)
	})
	toolcore.RegisterToolCacheInvalidator(func(accountId string) {
		customAgentToolsCacheInst.delete(accountId, "")
	})
}

func (c *customAgentToolsCache) get(accountId, agentName string) ([]toolcore.NBTool, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	key := accountId + ":" + agentName
	item, ok := c.data[key]
	if ok && time.Now().Before(item.expiry) {
		return item.tools, true
	}
	return nil, false
}

func (c *customAgentToolsCache) set(accountId, agentName string, tools []toolcore.NBTool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[accountId+":"+agentName] = struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}{tools: tools, expiry: time.Now().Add(customAgentToolsCacheTTL)}
}

func (c *customAgentToolsCache) delete(accountId, agentName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if agentName == "" {
		for k := range c.data {
			if strings.HasPrefix(k, accountId+":") {
				delete(c.data, k)
			}
		}
	} else {
		delete(c.data, accountId+":"+agentName)
	}
}

// InvalidateCustomAgentToolsCache evicts cached tool lists for a custom agent.
// Must be called after any Create / Update / Delete that changes the agent's tool list.
func InvalidateCustomAgentToolsCache(accountId, agentName string) {
	// The agent cache invalidators (customAgentToolsCacheInst among them) run
	// here and on every other replica.
	common.ReplicaBroadcast(context.Background(), common.ChangeAgentConfig, agentConfigKey(accountId, agentName))
}

type nbCustomAgent struct {
	agent     AgentDto
	accountId string
	tools     []toolcore.NBTool
}

// Compile-time checks: database-backed agents keep their user-curated operational
// tool list while allowing the framework-owned knowledge loader when discovery
// has attached a candidate menu.
var _ DefaultToolsOptOut = (*nbCustomAgent)(nil)
var _ DefaultSkillsInjectOverride = (*nbCustomAgent)(nil)
var _ NBAgentAccountContextProvider = (*nbCustomAgent)(nil)
var _ NBAgentMemoryProvider = (*nbCustomAgent)(nil)
var _ NBAgentThinkingLevelProvider = (*nbCustomAgent)(nil)
var _ NBAgentReActPlannerCritiqueSupport = (*nbCustomAgent)(nil)
var _ NBAgentIterationProvider = (*nbCustomAgent)(nil)

// OptOutDefaultTools implements DefaultToolsOptOut. Custom agents are user-curated:
// the operator picks the operational tool list explicitly via the UI/API. If the
// operator wants shell or watch tools, they must add those tools themselves.
func (a *nbCustomAgent) OptOutDefaultTools() bool {
	return true
}

// InjectDefaultSkills keeps discovered knowledge usable by declarative ReAct and
// orchestrating agents. FilterAndInjectDefaultTools still requires a non-empty
// <skill-lists> marker, so this does not add load_skills when discovery found no
// relevant account knowledge. The carve-out grants no shell or watch capability.
func (a *nbCustomAgent) InjectDefaultSkills() bool {
	return true
}

// GetAccountContextEnabled keeps database-backed custom agents scoped to the
// instructions and tools explicitly configured by their owner. Global Context
// can be large and may introduce unrelated infrastructure assumptions.
func (a *nbCustomAgent) GetAccountContextEnabled() bool {
	return false
}

// GetMemoryEnabled keeps database-backed custom agents isolated from account
// and conversation memory unless the agent opts in with config memory: true.
// Otherwise their stored prompt and selected tools define the context
// available to the agent. Extension-managed agents (bees) never opt in.
func (a *nbCustomAgent) GetMemoryEnabled() bool {
	enabled, _ := a.agent.Config["memory"].(bool)
	return enabled && !extensionManaged(a.agent.Config)
}

// ReadOnly reports config read_only: true, an agent that refuses changes.
func (a *nbCustomAgent) ReadOnly() bool {
	readOnly, _ := a.agent.Config["read_only"].(bool)
	return readOnly
}

// CritiqueEnabled keeps the shared ReAct critiquer opt-in for database-backed
// custom agents. Their stored prompt and selected tools define an independent
// completion contract that the built-in critiquer must not override by default.
func (a *nbCustomAgent) CritiqueEnabled() bool {
	enabled, _ := a.agent.Config["enable_shared_critiquer"].(bool)
	return enabled
}

// GetMaxIterations reads the optional step cap (config max_turns). It can only
// lower the server's limit (resolveMaxIterations), and an agent that sets one
// is not adjusted by investigation depth. Agents managed by an extension (bees)
// return 0: their max_turns is a budget for their own runs, applied there by
// the run policy.
func (a *nbCustomAgent) GetMaxIterations() int {
	if extensionManaged(a.agent.Config) {
		return 0
	}
	switch v := a.agent.Config["max_turns"].(type) {
	case float64:
		return max(int(v), 0)
	case int:
		return max(v, 0)
	}
	return 0
}

// CustomAgentDefaults are the server limits a custom agent's max_turns can
// lower, shown in the agent form. Investigation depth may adjust them per run.
type CustomAgentDefaults struct {
	MaxTurns         int `json:"max_turns"`
	SubAgentMaxTurns int `json:"sub_agent_max_turns"`
}

// GetCustomAgentDefaults returns the server's step limits for an agent run
// directly and for one called by another agent.
func GetCustomAgentDefaults() CustomAgentDefaults {
	return CustomAgentDefaults{
		MaxTurns:         config.Config.LLMServerAgentReActMaxIterations,
		SubAgentMaxTurns: config.Config.LLMServerAgentReActSubAgentMaxIterations,
	}
}

// GetThinkingLevel reads the optional custom-agent planner preference. Custom
// agents default to low reasoning so their focused prompt/tool contract does not
// inherit a potentially expensive provider default. A valid explicit setting
// remains authoritative.
func (a *nbCustomAgent) GetThinkingLevel() string {
	level, _ := a.agent.Config["thinking_level"].(string)
	level = strings.ToLower(strings.TrimSpace(level))
	switch level {
	case llmruntime.ThinkingLevelMinimal, llmruntime.ThinkingLevelLow, llmruntime.ThinkingLevelMedium, llmruntime.ThinkingLevelHigh:
		return level
	}
	return llmruntime.ThinkingLevelLow
}

func (a *nbCustomAgent) GetName() string {
	return a.agent.Name
}

func (a *nbCustomAgent) GetNameAliases() []string {
	return []string{}
}

func (a *nbCustomAgent) GetDisplayName() string {
	return a.agent.Name
}

func (a *nbCustomAgent) GetDescription() string {
	return a.agent.Description
}

func (a *nbCustomAgent) GetPlannerType() AgentPlannerType {
	return a.agent.ExecutorType
}

// GetModelCategory reads the optional custom-agent model tier (config
// model_tier). Custom agents default to the reasoning tier.
func (a *nbCustomAgent) GetModelCategory() llmruntime.ModelTier {
	tier, _ := a.agent.Config["model_tier"].(string)
	switch t := llmruntime.ModelTier(strings.ToLower(strings.TrimSpace(tier))); t {
	case llmruntime.ModelTierReasoning, llmruntime.ModelTierRetrieval, llmruntime.ModelTierSummary:
		return t
	}
	return llmruntime.ModelTierReasoning
}

func (a *nbCustomAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	// Per-instance cache: warm within a single request (GetSupportedTools called by both
	// GetSystemPrompt and the executor).
	if len(a.tools) > 0 {
		return a.tools
	}
	// The run policy may shape the set, so only the stored list goes in the
	// 30-minute cache.
	a.tools = policyFor(ctx).AgentTools(ctx, a, a.configuredTools(ctx))
	return a.tools
}

// configuredTools resolves the tools on the agent's stored list.
func (a *nbCustomAgent) configuredTools(ctx *security.RequestContext) []toolcore.NBTool {
	// A governed run resolves its agent's list fresh, never from or into the
	// cross-request cache, so a change to the agent's record reaches its next
	// run.
	governed := RunProfileOf(ctx) != nil
	// Module-level TTL cache shared across requests for this account+agent.
	if !governed {
		if cached, ok := customAgentToolsCacheInst.get(a.accountId, a.agent.Name); ok {
			return cached
		}
	}

	nbTools := make([]toolcore.NBTool, 0, len(a.agent.Tools))
	if len(a.agent.Tools) == 0 {
		if !governed {
			customAgentToolsCacheInst.set(a.accountId, a.agent.Name, nbTools)
		}
		return nbTools
	}
	allResolved := true
	for _, tool := range a.agent.Tools {
		if tool == "" {
			continue
		}
		t, b := toolcore.GetNBTool(a.accountId, tool)
		if b {
			nbTools = append(nbTools, t)
		} else {
			agent, found := GetCustomNbAgent(ctx, a.accountId, tool, AgentStatusEnabled)
			if found {
				nbTools = append(nbTools, NewToolFromAgent(agent))
			} else {
				allResolved = false
				if ctx != nil && ctx.GetContext() != nil {
					slog.WarnContext(ctx.GetContext(), "custom_agent: tool configured for agent not found",
						"agent", a.agent.Name, "tool", tool, "account_id", a.accountId)
				} else {
					slog.Warn("custom_agent: tool configured for agent not found",
						"agent", a.agent.Name, "tool", tool, "account_id", a.accountId)
				}
			}
		}
	}
	// Only cache across requests if all configured tools were successfully resolved.
	// If any tool failed to resolve, avoid poisoning the 30-minute cache with an incomplete list.
	if allResolved && !governed {
		customAgentToolsCacheInst.set(a.accountId, a.agent.Name, nbTools)
	}
	return nbTools
}

func (a *nbCustomAgent) GetSystemPrompt(ctx *security.RequestContext, query NBAgentRequest) NBAgentPrompt {
	promptText := a.agent.SystemPrompt
	prompt := NBAgentPrompt{}
	err := common.UnmarshalJson([]byte(promptText), &prompt)
	if err != nil {
		//custom parsing
		prompt = NBAgentPrompt{}
		promptMap := make(map[string]any)
		err = common.UnmarshalJson([]byte(promptText), &promptMap)
		if err != nil {
			// Not JSON: the open agent format, Markdown with optional headings.
			prompt = ParsePromptToNBAgentPrompt(promptText)
		} else {
			if prompt.Role == "" {
				if role, ok := promptMap["role"]; ok {
					if role, ok := role.(string); ok {
						prompt.Role = role
					}
				}
			}

			if len(prompt.Instructions) == 0 {
				if instructions, ok := promptMap["instructions"]; ok {
					if instructionsAny, ok := instructions.([]any); ok {
						for _, instruction := range instructionsAny {
							if instruction, ok := instruction.(string); ok {
								prompt.Instructions = append(prompt.Instructions, instruction)
							}
						}
					} else if instructionsStrs, ok := instructions.([]string); ok {
						prompt.Instructions = append(prompt.Instructions, instructionsStrs...)
					} else if instructionsStrs, ok := instructions.(string); ok {
						prompt.Instructions = append(prompt.Instructions, instructionsStrs)
					}
				}
			}

			if len(prompt.OutputFormat) == 0 {
				if outputFormat, ok := promptMap["output_format"]; ok {
					if outputFormat, ok := outputFormat.(string); ok {
						prompt.OutputFormat = outputFormat
					} else {
						prompt.OutputFormat = "Markdown"
					}
				}
			}

			if len(prompt.ToolUsage) == 0 {
				prompt.ToolUsage = make(map[string][]string)
				if toolUsage, ok := promptMap["tool_usage"]; ok {
					if toolUsageStr, ok := toolUsage.(string); ok {
						if strings.TrimSpace(toolUsageStr) != "" {
							prompt.Instructions = append(prompt.Instructions, toolUsageStr)
						}
					} else if toolUsageMap, ok := toolUsage.(map[string]any); ok {
						for key, value := range toolUsageMap {
							if key == "toolUsage" {
								if str, ok := value.(string); ok && strings.TrimSpace(str) != "" {
									prompt.Instructions = append(prompt.Instructions, str)
								}
								continue
							}
							if valueStr, ok := value.(string); ok {
								prompt.ToolUsage[key] = []string{valueStr}
							} else if values, ok := value.([]any); ok {
								for _, v := range values {
									if v, ok := v.(string); ok {
										prompt.ToolUsage[key] = append(prompt.ToolUsage[key], v)
									}
								}
							} else if values, ok := value.([]string); ok {
								prompt.ToolUsage[key] = values
							}
						}
					}
				}
			}

			if len(prompt.Constraints) == 0 {
				if constraintsAny, ok := promptMap["constraints"]; ok {
					if constraints, ok := constraintsAny.([]any); ok {
						for _, constraint := range constraints {
							if constraint, ok := constraint.(string); ok {
								prompt.Constraints = append(prompt.Constraints, constraint)
							}
						}
					} else if constraints, ok := constraintsAny.([]string); ok {
						prompt.Constraints = constraints
					} else if constraints, ok := constraintsAny.(string); ok {
						prompt.Constraints = []string{constraints}
					}
				}

			}

			if len(prompt.Schema) == 0 {
				if schemaAny, ok := promptMap["schema"]; ok {
					if schemas, ok := schemaAny.([]any); ok {
						for _, schema := range schemas {
							if schemaStr, ok := schema.(string); ok {
								prompt.Schema = append(prompt.Schema, schemaStr)
							}
						}
					} else if schema, ok := schemaAny.([]string); ok {
						prompt.Schema = schema
					} else if schema, ok := schemaAny.(string); ok {
						prompt.Schema = []string{schema}
					}
				}
			}

			if len(prompt.Examples) == 0 {
				if examplesAny, ok := promptMap["examples"]; ok {
					if examples, ok := examplesAny.([]any); ok {
						for _, example := range examples {
							if schemaStr, ok := example.(string); ok {
								ex := NBAgentPromptExample{}
								ex.Answer = schemaStr
								prompt.Examples = append(prompt.Examples, ex)
							} else if exMap, ok := example.(map[string]any); ok {
								// Decode the whole object so answer_steps survive too.
								var ex NBAgentPromptExample
								if raw, err := json.Marshal(exMap); err == nil && json.Unmarshal(raw, &ex) == nil {
									prompt.Examples = append(prompt.Examples, ex)
								}
							}
						}
					} else if exampleStr, ok := examplesAny.(string); ok {
						if strings.TrimSpace(exampleStr) != "" {
							prompt.Examples = append(prompt.Examples, NBAgentPromptExample{Answer: exampleStr})
						}
					}
				}
			}
		}
	}

	substituteCustomPromptVariables(&prompt, a.customPromptVariables(query))

	// The wizard used to save an empty field as [""], which renders as a blank bullet.
	isBlank := func(s string, _ int) bool { return strings.TrimSpace(s) == "" }
	prompt.Instructions = lo.Reject(prompt.Instructions, isBlank)
	prompt.Constraints = lo.Reject(prompt.Constraints, isBlank)

	// Clean up legacy phantom toolUsage key if present in prompt.ToolUsage
	if tu, ok := prompt.ToolUsage["toolUsage"]; ok {
		delete(prompt.ToolUsage, "toolUsage")
		for _, u := range tu {
			if strings.TrimSpace(u) != "" {
				prompt.Instructions = append(prompt.Instructions, u)
			}
		}
	}

	// A custom agent's answer format lives in its prompt (## Output Format).
	// Without one it answers in Markdown, not the planner's investigation
	// template; agents managed by an extension keep the planner default.
	if strings.TrimSpace(prompt.OutputFormat) == "" && !extensionManaged(a.agent.Config) {
		prompt.OutputFormat = "Markdown"
	}

	// Answer instructions from the run policy. Added before the escaping
	// below, which also covers them.
	if format := policyFor(ctx).AnswerInstructions(ctx, a); format != "" {
		prompt.Instructions = append(prompt.Instructions, format)
	}

	// The prompt is later rendered as a Go template (GetPromptTemplate), and a
	// render failure leaves the agent with an empty system prompt. Known
	// variables were already substituted above, so any "{{" left is literal
	// user text — e.g. `${{ secrets.X }}` or a Helm value in an example.
	escapeCustomPromptTemplateSyntax(&prompt)

	// A stored orchestrating-agent prompt may contain legacy XML plan instructions
	// that conflict with the current planner protocol. Append a corrective note so
	// the planner's base prompt format takes precedence over stale user-authored rules.
	if a.agent.ExecutorType == AgentPlannerTypeOrchestrating {
		prompt.Instructions = append(prompt.Instructions,
			"Use the ReAct thought/action/observation format. Do not generate an XML step plan.")
	}

	tools := a.GetSupportedTools(ctx)
	if len(tools) == 0 {
		return prompt
	}

	// A custom agent's stored prompt may have no tool_usage key at all — the
	// field is omitempty, and anything not authored through the UI usually
	// leaves it out — which unmarshals to a nil map. Writing to it below panics
	// and takes the whole conversation down with it, so the agent is unusable
	// from its first tool call. UpdatePromptForMultiCommandTool already guards
	// the same map for the same reason.
	if prompt.ToolUsage == nil {
		prompt.ToolUsage = make(map[string][]string)
	}

	// populate tool usage in the prompt
	for _, tool := range tools {
		existingUsage, ok := prompt.ToolUsage[tool.Name()]
		if !ok {
			prompt.ToolUsage[tool.Name()] = []string{}
			existingUsage = prompt.ToolUsage[tool.Name()]
		}
		existingUsage = append(existingUsage, tool.Description())
		prompt.ToolUsage[tool.Name()] = existingUsage
	}

	isMultiToolSupport := false
	for _, t := range tools {
		if _, ok := t.(toolcore.NBMultiCommandTool); ok {
			isMultiToolSupport = true
		}
	}

	if !isMultiToolSupport {
		return prompt
	}

	prompt1, err := UpdatePromptForMultiCommandTool(query, tools, prompt)
	if err != nil {
		slog.Error("agent: failed to get prompt for multi command tool", "error", err)
	} else {
		prompt = prompt1
	}

	return prompt
}

// escapeCustomPromptTemplateSyntax makes every user-authored field of a custom
// agent's prompt render verbatim through GetPromptTemplate. Only "{{" opens a
// template action, so it is the only thing rewritten — to {{"{{"}}, which renders
// back as exactly "{{". Text without "{{" (the common case) is left untouched.
func escapeCustomPromptTemplateSyntax(p *NBAgentPrompt) {
	mapCustomPromptText(p, func(s string) string { return strings.ReplaceAll(s, "{{", `{{"{{"}}`) })
}

// customPromptVariableRe matches {{.name}} / {{ .name }}, the only template
// syntax a custom prompt is given values for.
var customPromptVariableRe = regexp.MustCompile(`\{\{-?\s*\.([A-Za-z_][A-Za-z0-9_]*)\s*-?\}\}`)

// customPromptBuiltinVariables are the variables every custom prompt can use;
// the wizard lists the same four.
var customPromptBuiltinVariables = []string{"account_id", "user_id", "query", "conversation_id"}

// customPromptVariables are the values a custom prompt may reference: the
// request's account, user, query and conversation, plus each declared
// SystemPromptVariable, which has no value source and stays "".
func (a *nbCustomAgent) customPromptVariables(query NBAgentRequest) map[string]string {
	vars := map[string]string{
		"account_id":      query.AccountId,
		"user_id":         query.UserId,
		"query":           query.Query,
		"conversation_id": query.ConversationId,
	}
	for _, v := range a.agent.SystemPromptVariables {
		if _, exists := vars[v]; !exists {
			vars[v] = ""
		}
	}
	return vars
}

// substituteCustomPromptVariables fills in the known variables and leaves any
// other "{{ … }}" exactly as written. The prompt used to go through
// text/template as a whole, so one Helm or GitHub Actions snippet anywhere in
// it made the template fail and no variable was filled in, and an unknown
// {{ .x }} became "<no value>".
func substituteCustomPromptVariables(p *NBAgentPrompt, vars map[string]string) {
	mapCustomPromptText(p, func(s string) string {
		if !strings.Contains(s, "{{") {
			return s
		}
		return customPromptVariableRe.ReplaceAllStringFunc(s, func(m string) string {
			if v, ok := vars[customPromptVariableRe.FindStringSubmatch(m)[1]]; ok {
				return v
			}
			return m
		})
	})
}

// mapCustomPromptText applies f to every user-authored text field of p.
func mapCustomPromptText(p *NBAgentPrompt, f func(string) string) {
	p.Role = f(p.Role)
	p.OutputFormat = f(p.OutputFormat)
	for _, list := range [][]string{p.Instructions, p.Constraints, p.Schema} {
		for i := range list {
			list[i] = f(list[i])
		}
	}
	for tool, usages := range p.ToolUsage {
		for i := range usages {
			usages[i] = f(usages[i])
		}
		p.ToolUsage[tool] = usages
	}
	for i := range p.Examples {
		ex := &p.Examples[i]
		ex.Question = f(ex.Question)
		ex.Answer = f(ex.Answer)
		ex.Explanation = f(ex.Explanation)
		for j := range ex.AnswerSteps {
			ex.AnswerSteps[j].Input = f(ex.AnswerSteps[j].Input)
			ex.AnswerSteps[j].Explanation = f(ex.AnswerSteps[j].Explanation)
		}
	}
}
