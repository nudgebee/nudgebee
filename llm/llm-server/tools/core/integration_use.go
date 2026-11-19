package core

import (
	"fmt"
	"slices"
	"strings"

	"nudgebee/llm/security"
)

// UsesIntegration reports whether a call of tool reaches one of the tenant's
// integrations: an MCP integration tool, or a tool configured from
// integrations (config source integration, ticket or ticket_all).
func UsesIntegration(ctx *security.RequestContext, tool NBTool) bool {
	if tool == nil {
		return false
	}
	if ImplTypeFor(tool) == ToolImplTypeMCP {
		return true
	}
	configured, ok := tool.(NBToolConfig)
	if !ok {
		return false
	}
	switch configured.ConfigSchema(ctx).ConfigSource {
	case ToolConfigSourceIntegration, ToolConfigSourceTicket, ToolConfigSourceTicketAll:
		return true
	}
	return false
}

// BoundIntegrationType is the stored type of the integration a call of tool
// uses with config, the configuration the call resolved: "mcp" for an MCP
// tool, else the configuration's own type (a ticket_all configuration names
// it), else its schema's config type. "" when the call resolved none.
func BoundIntegrationType(tool NBTool, config ToolConfig) string {
	if tool != nil && ImplTypeFor(tool) == ToolImplTypeMCP {
		return "mcp"
	}
	for _, v := range config.Values {
		if v.Name == "type" && strings.TrimSpace(v.Value) != "" {
			return strings.TrimSpace(v.Value)
		}
	}
	return strings.TrimSpace(config.Schema.ConfigType)
}

// UsableToolConfigs narrows configs, tool's integrations as ListToolConfigs
// lists them, to the entries a bee's run (security.IsGrantScopedRun) may use
// on account: an entry stays when security.CheckIntegrationUse allows reading
// through it, the weakest use the call-time check asks for. account is the
// account that check runs on: the delegated target when there is one, else
// the conversation's account. Any other run, and a tool that uses no
// integration, gets configs unchanged; a bee's run without a security context
// is an error. configs itself is never changed.
func UsableToolConfigs(ctx *security.RequestContext, account string, tool NBTool, configs []ToolConfig) ([]ToolConfig, error) {
	if !security.IsGrantScopedRun(ctx) || !UsesIntegration(ctx, tool) {
		return configs, nil
	}
	if ctx.GetSecurityContext() == nil {
		return nil, fmt.Errorf("tools: %s integrations a bee may use: no security context", tool.Name())
	}
	usable := make([]ToolConfig, 0, len(configs))
	for _, c := range configs {
		if security.CheckIntegrationUse(ctx, account, BoundIntegrationType(tool, c), c.Id, false) == nil {
			usable = append(usable, c)
		}
	}
	return usable, nil
}

// NoUsableIntegrationMessage is what a bee's run is told when account has
// integrations for tool (configs, unfiltered) and its grants let it use none
// of them. "" when that is not the case (another run, nothing connected, or
// an entry it may use), so the caller's own message stands.
func NoUsableIntegrationMessage(ctx *security.RequestContext, account string, tool NBTool, configs []ToolConfig) string {
	if len(configs) == 0 {
		return ""
	}
	if usable, err := UsableToolConfigs(ctx, account, tool, configs); err == nil && len(usable) > 0 {
		return ""
	}
	var types, modules []string
	for _, c := range configs {
		if t := strings.ToLower(BoundIntegrationType(tool, c)); t != "" && !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	slices.Sort(types)
	for _, t := range types {
		modules = append(modules, security.IntegrationModule(t)+":Read")
	}
	what, needs := "integration "+tool.Name()+" uses", "a use grant"
	if len(types) > 0 {
		what, needs = strings.Join(types, " or ")+" integration", strings.Join(modules, " or ")
	}
	return fmt.Sprintf("permission denied: this bee has no grant for any %s on account %s (it needs %s on one of them). Do not retry this call; answer with what you have, or list what you could not check.", what, account, needs)
}
