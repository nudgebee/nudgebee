package agents

import (
	"fmt"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"strings"
	"sync"
	"time"
)

const AgentVMOrchestratorName = "vm_orchestrator"

func init() {
	core.RegisterNBAgentFactoryWithAliases(AgentVMOrchestratorName, func(accountID string) (core.NBAgent, error) {
		return VMOrchestratorAgent{accountID: accountID}, nil
	}, "vm_debug")
}

type VMOrchestratorAgent struct{ accountID string }

func (a VMOrchestratorAgent) GetName() string { return AgentVMOrchestratorName }
func (a VMOrchestratorAgent) GetNameAliases() []string {
	return []string{"VM Troubleshooter", "VM Fleet"}
}
func (a VMOrchestratorAgent) GetDescription() string {
	return "Investigates an account-scoped fleet of virtual machines through verified inventory and target-bound SSH execution."
}
func (a VMOrchestratorAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeOrchestrating
}
func (a VMOrchestratorAgent) GetModelCategory() llmruntime.ModelTier {
	return llmruntime.ModelTierReasoning
}
func (a VMOrchestratorAgent) GetCacheScope() llmruntime.CacheScope {
	return llmruntime.CacheScopeAccount
}

func (a VMOrchestratorAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	allowed := map[string]bool{
		tools.ToolVMList:                 true,
		tools.ToolVMExecute:              true,
		toolcore.ToolExecuteShellCommand: true,
		FinOpsAgentName:                  true,
		DelegateAgentToolName:            true,
		SearchToolsToolName:              true,
		tools.SearchSkillsToolName:       true,
		NudgebeeAgentName:                true,
		AgentCodeAnalyzer:                true,
		tools.ToolIMMessageSend:          true,
	}
	// A VM account whose metrics provider holds its machines' history (ScienceLogic
	// SL1, Site24x7) can read it; every other VM account keeps exactly this list.
	if vmMetricsAgentProviders[vmMetricsProvider(a.accountID)] {
		allowed[MetricsAgentName] = true
	}
	for _, name := range appendMemoryToolName(nil) {
		allowed[name] = true
	}
	var out []toolcore.NBTool
	for _, tool := range toolcore.GetEnabledNBTools(ctx, a.accountID) {
		if allowed[tool.Name()] {
			out = append(out, tool)
		}
	}
	return out
}

func (a VMOrchestratorAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	content, err := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptVMLean, query.AccountId)
	if err != nil {
		ctx.GetLogger().Error("vm orchestrator: prompt load failed", "error", err)
		return core.NBAgentPrompt{}
	}
	prompt := core.ParsePromptToNBAgentPrompt(content + linkedServicesBlock(ctx, query.AccountId) + sl1MetricsBlock(query.AccountId) + site24x7MetricsBlock(query.AccountId))
	if n := memoryNudgeIfEnabled(); n != "" {
		prompt.Instructions = append(prompt.Instructions, n)
	}
	return prompt
}

// sl1MetricsBlock tells the agent its metrics come from ScienceLogic SL1, when they
// do. Empty otherwise, so other accounts' prompts are unchanged.
func sl1MetricsBlock(accountID string) string {
	if !vmMetricsFromSL1(accountID) {
		return ""
	}
	return "\n\n## Metrics history (ScienceLogic SL1)\n" +
		"This account's metrics provider is ScienceLogic SL1, which polls these machines about every 5 minutes and keeps about a day of samples. " +
		"For CPU, memory, load, disk or network over time, ask the `" + MetricsAgentName + "` tool, naming the machine as SL1 knows it " +
		"(its SL1 device name, often the hostname). Use SSH for the live state of a machine; use SL1 for how it got there.\n"
}

// site24x7MetricsBlock tells the agent its metrics come from Site24x7, when they do.
// Empty otherwise, so other accounts' prompts are unchanged.
func site24x7MetricsBlock(accountID string) string {
	if vmMetricsProvider(accountID) != "site24x7" {
		return ""
	}
	return "\n\n## Metrics history (Site24x7)\n" +
		"This account's metrics provider is Site24x7, whose server agent polls these machines about every minute and keeps 30 days. " +
		"For CPU, memory, disk or load over time, ask the `" + MetricsAgentName + "` tool, naming the machine by its IP address " +
		"(Site24x7's monitor name can differ from the name shown here). Use SSH for the live state of a machine; use Site24x7 for how it got there.\n"
}

// vmMetricsAgentProviders are the metrics providers that give a VM account's chat
// the metrics tool.
var vmMetricsAgentProviders = map[string]bool{"sciencelogic": true, "site24x7": true}

const vmMetricsProviderTTL = time.Minute

type vmMetricsProviderEntry struct {
	provider string
	at       time.Time
}

var (
	vmMetricsProviderCache sync.Map // account id -> vmMetricsProviderEntry
	// vmMetricsProviderLookup resolves the account's metrics provider; a variable so
	// tests need no services-server.
	vmMetricsProviderLookup = func(accountID string) (string, error) {
		p, err := tools.GetMetricsProvider(accountID)
		return p.Provider, err
	}
	vmMetricsNow = time.Now
)

// vmMetricsFromSL1 reports whether the account reads metrics from ScienceLogic SL1.
func vmMetricsFromSL1(accountID string) bool {
	return vmMetricsProvider(accountID) == "sciencelogic"
}

// vmMetricsProvider is the account's metrics provider, lower-cased. Cached a minute
// per account: the tool list and the prompt both ask, on every planner step. A
// failed lookup counts as none and is not cached.
func vmMetricsProvider(accountID string) string {
	if accountID == "" {
		return ""
	}
	now := vmMetricsNow()
	if v, ok := vmMetricsProviderCache.Load(accountID); ok {
		if e := v.(vmMetricsProviderEntry); now.Sub(e.at) < vmMetricsProviderTTL {
			return e.provider
		}
	}
	provider, err := vmMetricsProviderLookup(accountID)
	if err != nil {
		return ""
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	vmMetricsProviderCache.Store(accountID, vmMetricsProviderEntry{provider: provider, at: now})
	return provider
}

// linkedServicesBlock tells the agent which repository and branch each service of the
// account's VMs runs, so it can pass them to code_analyzer. Empty when nothing is linked.
func linkedServicesBlock(ctx *security.RequestContext, accountId string) string {
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Warn("vm orchestrator: unable to read linked services", "error", err)
		return ""
	}
	links, err := services_server.ListVMServiceCodeLinks(dbm, accountId)
	if err != nil {
		ctx.GetLogger().Warn("vm orchestrator: unable to read linked services", "error", err)
		return ""
	}
	return formatLinkedServices(links)
}

func formatLinkedServices(links []services_server.VMServiceLink) string {
	if len(links) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n  Services with a linked repository (VM, service, repository, branch):\n")
	for _, l := range links {
		branch := l.Branch
		if branch == "" {
			branch = "default branch"
		}
		fmt.Fprintf(&b, "  - %s, %s, %s, %s\n", l.VM, l.Service, l.Repo, branch)
	}
	return b.String()
}
