package core

import (
	"encoding/json"
	"testing"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpCapturingTool is an MCP integration tool that records whether it ran.
type mcpCapturingTool struct {
	capturingTool
	readOnly bool
	ran      bool
}

func (*mcpCapturingTool) GetImplType() string     { return toolcore.ToolImplTypeMCP }
func (m *mcpCapturingTool) MCPReadOnlyHint() bool { return m.readOnly }
func (m *mcpCapturingTool) Call(ctx toolcore.NbToolContext, req toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	m.ran = true
	return m.capturingTool.Call(ctx, req)
}

// kubectlLike is a cluster tool named like kubectl.
type kubectlLike struct{ capturingTool }

func (kubectlLike) Name() string { return "kubectl_execute" }

// grantedContext is a context in tenant t (accounts acct-a, acct-b) whose
// principal holds only grants on acct-a.
func grantedContext(t *testing.T, grants map[string]bool) *security.RequestContext {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a", "acct-b"},
		"ScopedCustomPermissions": map[string]any{"acct-a": grants},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
}

func callAs(t *testing.T, ctx *security.RequestContext, tool toolcore.NBTool, requestType toolcore.ToolRequestType) toolcore.NBToolResponse {
	t.Helper()
	resp, err := callNbTool(ctx, NBAgentRequest{AccountId: "acct-a", UserId: "u", ConversationId: "conversation", MessageId: "message", AgentId: "agent"}, "bee", tool, `{"command":"search"}`, nil, "", "tool-call-1", "", requestType)
	require.NoError(t, err)
	return resp
}

// In a run that acts only through its grants, an integration is used only
// with a grant for its type, on the integration the call resolved.
func TestCallNbToolChecksIntegrationUseInAGrantCheckedRun(t *testing.T) {
	bee := security.WithGrantScopedRun(grantedContext(t, map[string]bool{"k8s:Read": true}))
	tool := &mcpCapturingTool{}
	resp := callAs(t, bee, tool, toolcore.ToolRequestTypeRead)
	assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "integrations.mcp:Read on account acct-a")
	assert.False(t, tool.ran, "refused before the call")

	bee = security.WithGrantScopedRun(grantedContext(t, map[string]bool{"integrations.mcp:Read": true}))
	tool = &mcpCapturingTool{}
	callAs(t, bee, tool, toolcore.ToolRequestTypeRead)
	assert.True(t, tool.ran)

	// A call nothing classified is a change, unless the server marks the tool read-only.
	tool = &mcpCapturingTool{}
	resp = callAs(t, bee, tool, "")
	assert.Contains(t, resp.Data, "integrations.mcp:Execute")
	assert.False(t, tool.ran)
	tool = &mcpCapturingTool{readOnly: true}
	callAs(t, bee, tool, "")
	assert.True(t, tool.ran)

	// A person without a built-in role on the account is checked the same way.
	person := grantedContext(t, nil)
	tool = &mcpCapturingTool{}
	resp = callAs(t, person, tool, toolcore.ToolRequestTypeRead)
	assert.Contains(t, resp.Data, "integrations.mcp:Read on account acct-a")
	assert.False(t, tool.ran, "a person needs the integration's use grant too")
	tool = &mcpCapturingTool{}
	callAs(t, grantedContext(t, map[string]bool{"integrations.mcp:Read": true}), tool, toolcore.ToolRequestTypeRead)
	assert.True(t, tool.ran)

	// A built-in role on the account keeps today's rules.
	tool = &mcpCapturingTool{}
	callAs(t, builtInContext(t, "account_admin"), tool, "")
	assert.True(t, tool.ran)
}

func TestMayWrite(t *testing.T) {
	kubectl := &kubectlLike{}
	mcp := &mcpCapturingTool{}
	other := &capturingTool{}

	bee := security.WithGrantScopedRun(grantedContext(t, map[string]bool{"k8s:Read": true}))
	assert.False(t, mayWrite(bee, kubectl, "acct-a"), "k8s:Read does not change a cluster")
	assert.True(t, mayWrite(bee, mcp, "acct-a"), "an integration is checked where the call resolves it")
	assert.False(t, mayWrite(bee, other, "acct-a"), "a tool with no module is refused")

	bee = security.WithGrantScopedRun(grantedContext(t, map[string]bool{"k8s:Execute": true}))
	assert.True(t, mayWrite(bee, kubectl, "acct-a"))
	assert.False(t, mayWrite(bee, kubectl, "acct-b"))

	// A person whose access comes from custom roles writes through the same grant.
	person := grantedContext(t, map[string]bool{"k8s:Execute": true})
	assert.True(t, mayWrite(person, kubectl, "acct-a"))
	assert.False(t, mayWrite(person, kubectl, "acct-b"), "no grant on acct-b")
	assert.False(t, mayWrite(person, other, "acct-a"), "a tool with no module is refused")
	assert.True(t, mayWrite(person, mcp, "acct-a"), "left to the integration check where the call resolves it")
	assert.False(t, mayWrite(grantedContext(t, map[string]bool{"k8s:Write": true}), kubectl, "acct-a"), "Write does not run changes")

	// A built-in role keeps the built-in check.
	admin := builtInContext(t, "account_admin")
	assert.True(t, mayWrite(admin, kubectl, "acct-a"))
	assert.True(t, mayWrite(admin, other, "acct-a"))
	readOnly := builtInContext(t, "account_admin_readonly")
	assert.False(t, mayWrite(readOnly, kubectl, "acct-a"))
	assert.False(t, mayWrite(readOnly, mcp, "acct-a"), "the integration check does not run for a built-in role, so it may not be deferred to")

	// No security context: nothing may be written.
	assert.False(t, mayWrite(nil, kubectl, "acct-a"))
	assert.False(t, mayWrite(security.NewRequestContext(t.Context(), nil, nil, nil, nil), kubectl, "acct-a"))
}

// builtInContext is a request context whose principal holds role scoped to acct-a.
func builtInContext(t *testing.T, role string) *security.RequestContext {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a", "acct-b"},
		"Roles": []string{role}, "ScopedEntityIds": map[string]any{role: []string{"acct-a"}},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
}

// namedTool is capturingTool under a chosen registered name.
type namedTool struct {
	capturingTool
	name string
}

func (n *namedTool) Name() string { return n.name }

// A person whose access to the account comes from custom roles reads through a
// tool only with Read on every module of its scope; the refusal names the grant.
func TestReadGrantMissing(t *testing.T) {
	listEvents := &namedTool{name: "list_events"}
	datadogLogs := &namedTool{name: "datadog_log_execute"}
	think := &namedTool{name: "think"}
	unknown := &namedTool{name: "custom_container_tool"}

	person := grantedContext(t, map[string]bool{"k8s:Read": true})
	assert.Equal(t, "events:Read", readGrantMissing(person, listEvents, "acct-a"))
	assert.Equal(t, "", readGrantMissing(person, &kubectlLike{}, "acct-a"), "kubectl reads through k8s:Read")
	assert.Equal(t, "", readGrantMissing(person, think, "acct-a"), "unscoped tools read no account data")
	assert.Equal(t, "a built-in role", readGrantMissing(person, unknown, "acct-a"), "a tool with no scope needs a built-in role")
	assert.Equal(t, "", readGrantMissing(person, &mcpCapturingTool{}, "acct-a"), "an integration is checked where the call resolves it")
	assert.Equal(t, "logs:Read", readGrantMissing(person, datadogLogs, "acct-a"), "a provider's logs also need logs:Read")
	assert.Equal(t, "events:Read", readGrantMissing(person, listEvents, "acct-b"), "no grant on acct-b")

	withEvents := grantedContext(t, map[string]bool{"k8s:Read": true, "events:Read": true})
	assert.Equal(t, "", readGrantMissing(withEvents, listEvents, "acct-a"))
	writer := grantedContext(t, map[string]bool{"events:Write": true})
	assert.Equal(t, "", readGrantMissing(writer, listEvents, "acct-a"), "Write implies Read")

	// A built-in role on the account and a bee's run keep their own checks.
	assert.Equal(t, "", readGrantMissing(builtInContext(t, "account_admin_readonly"), unknown, "acct-a"))
	assert.Equal(t, "", readGrantMissing(security.WithGrantScopedRun(person), listEvents, "acct-a"))
}

// The knowledge-graph tools read every account of the tenant (api-server scopes
// KG reads to the tenant only), so a custom grant reaches them only
// tenant-wide: kg:Read bound to the run's account does not open them (nor show
// them to the model), a tenant-wide kg Read or Write grant does, and a built-in
// role on the account keeps its access.
func TestKnowledgeGraphToolsNeedATenantWideGrant(t *testing.T) {
	tenantWide := func(grant string) *security.RequestContext {
		raw, err := json.Marshal(map[string]any{"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a", "acct-b"},
			"CustomPermissions": map[string]bool{grant: true}})
		require.NoError(t, err)
		var sc security.SecurityContext
		require.NoError(t, json.Unmarshal(raw, &sc))
		return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
	}
	for _, name := range []string{"kg_search_nodes", "kg_traverse", "kg_get_node"} {
		t.Run(name, func(t *testing.T) {
			tool := &namedTool{name: name}
			for _, grant := range []string{"kg:Read", "kg:Write"} {
				bound := grantedContext(t, map[string]bool{grant: true})
				assert.Equal(t, "a tenant-wide kg:Read grant", readGrantMissing(bound, tool, "acct-a"), "%s bound to the account", grant)
				assert.Empty(t, ToolsForPrompt(bound, "acct-a", []toolcore.NBTool{tool}))
				assert.Equal(t, "", readGrantMissing(tenantWide(grant), tool, "acct-a"), "tenant-wide %s", grant)
			}
			assert.Equal(t, "a tenant-wide kg:Read grant", readGrantMissing(tenantWide("kg:Execute"), tool, "acct-a"))
			assert.Equal(t, "a tenant-wide kg:Read grant", readGrantMissing(tenantWide("k8s:Read"), tool, "acct-a"))
			assert.Equal(t, "", readGrantMissing(builtInContext(t, "account_admin"), tool, "acct-a"), "built-in roles unchanged")
			assert.Equal(t, "", readGrantMissing(builtInContext(t, "account_admin_readonly"), tool, "acct-a"))
		})
	}
	// Other modules keep the bound grant.
	assert.Equal(t, "", readGrantMissing(grantedContext(t, map[string]bool{"k8s:Read": true}), &kubectlLike{}, "acct-a"))
}

// The model is shown only the tools a grants-only person may read through; the
// input list (the account's cached list) is never changed, and a built-in role
// sees every tool.
func TestToolsForPrompt(t *testing.T) {
	listEvents := &namedTool{name: "list_events"}
	think := &namedTool{name: "think"}
	kubectl := &kubectlLike{}
	all := []toolcore.NBTool{kubectl, listEvents, think}
	before := append([]toolcore.NBTool(nil), all...)

	person := grantedContext(t, map[string]bool{"k8s:Read": true})
	got := ToolsForPrompt(person, "acct-a", all)
	assert.Equal(t, []toolcore.NBTool{kubectl, think}, got)
	assert.Equal(t, before, all, "the cached list is not filtered in place")

	assert.Equal(t, all, ToolsForPrompt(builtInContext(t, "account_admin"), "acct-a", all))
	assert.Equal(t, all, ToolsForPrompt(security.WithGrantScopedRun(person), "acct-a", all), "a bee's run keeps its own gates")
}

// Review follow-ups: the shared workspace, integration use grants, and reads
// that resolve to another account.
func TestReadGrantMissingEdges(t *testing.T) {
	// Workspace readers see files other people's conversations saved there.
	shell := &namedTool{name: "shell_execute"}
	person := grantedContext(t, map[string]bool{"metrics:Read": true})
	assert.Equal(t, "a built-in role", readGrantMissing(person, shell, "acct-a"))
	assert.Equal(t, "", readGrantMissing(builtInContext(t, "account_admin_readonly"), shell, "acct-a"))

	// An integration module follows the use-grant rule: Write manages it, it does not use it.
	vm := &namedTool{name: "vm_execute"}
	manager := grantedContext(t, map[string]bool{"cloud:Read": true, "integrations.ssh:Write": true})
	assert.Equal(t, "integrations.ssh:Read", readGrantMissing(manager, vm, "acct-a"))
	user := grantedContext(t, map[string]bool{"cloud:Read": true, "integrations.ssh:Execute": true})
	assert.Equal(t, "", readGrantMissing(user, vm, "acct-a"))

	// A read that resolves to another account needs the grant there too.
	prom := &namedTool{name: "prometheus_execute"}
	onlyA := grantedContext(t, map[string]bool{"metrics:Read": true})
	assert.Equal(t, "", TargetReadGrantMissing(onlyA, prom, "acct-a", ""), "no target: the dispatch check covered it")
	assert.Equal(t, "", TargetReadGrantMissing(onlyA, prom, "acct-a", "acct-a"))
	assert.Equal(t, "metrics:Read", TargetReadGrantMissing(onlyA, prom, "acct-a", "acct-b"))
}

// githubTool is a GitHub CLI tool whose integrations are the tenant's GitHub
// entries; it records the context it ran with.
type githubTool struct {
	capturingTool
	ran bool
}

func (*githubTool) Name() string { return "github_execute" }
func (*githubTool) ConfigSchema(*security.RequestContext) toolcore.ToolConfigSchema {
	return toolcore.ToolConfigSchema{ConfigSource: toolcore.ToolConfigSourceTicket, ConfigType: "github"}
}
func (g *githubTool) Call(ctx toolcore.NbToolContext, req toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	g.ran = true
	return g.capturingTool.Call(ctx, req)
}

// A bee given Read on one of the tenant's two GitHub integrations (G2) uses
// that one: the chooser has a single entry to pick, the call runs on it, and
// nothing it can be pushed to makes it use G1.
func TestBeeUsesTheGrantedOfTwoGitHubIntegrations(t *testing.T) {
	const account = "acct-gh-entries"
	schema := (&githubTool{}).ConfigSchema(nil)
	data, err := common.MarshalJson([]toolcore.ToolConfig{
		{Id: "entry-g1", Name: "gh-one", Schema: schema},
		{Id: "entry-g2", Name: "gh-two", Schema: schema},
	})
	require.NoError(t, err)
	key := "list_tool_configs:" + account + ":github_execute"
	require.NoError(t, common.CacheSet(toolcore.CacheNamespaceLlmToolConfig, key, data))
	t.Cleanup(func() { _ = common.CacheDelete(toolcore.CacheNamespaceLlmToolConfig, key) })

	withGrants := func(fields map[string]any) *security.RequestContext {
		fields["TenantId"], fields["UserId"], fields["AccountIds"] = "t", "bee", []string{account}
		raw, err := json.Marshal(fields)
		require.NoError(t, err)
		var sc security.SecurityContext
		require.NoError(t, json.Unmarshal(raw, &sc))
		return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
	}
	entryOnG2 := map[string]any{"ScopedIntegrationPermissions": map[string]any{"entry-g2": map[string]bool{"integrations.github:Read": true}}}
	bee := security.WithGrantScopedRun(WithReadOnlyRun(withGrants(entryOnG2)))
	request := func(queryConfig toolcore.NBQueryConfig) NBAgentRequest {
		return NBAgentRequest{AccountId: account, UserId: "bee", ConversationId: "conversation", MessageId: "message", AgentId: uuid.NewString(), QueryConfig: queryConfig}
	}
	call := func(ctx *security.RequestContext, tool *githubTool, req NBAgentRequest) toolcore.NBToolResponse {
		resp, err := callNbTool(ctx, req, "bee", tool, `{"command":"gh search code x --repo o/r"}`, nil, "", "tool-call-1", "", toolcore.ToolRequestTypeRead)
		require.NoError(t, err)
		return resp
	}

	// The chooser sees only G2, so it is the sole choice.
	tool := &githubTool{}
	e := plannerExecutor{ctx: bee, agent: &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, agentRequest: request(toolcore.NBQueryConfig{Bee: "sql_dba"})}
	steps, finish, err := e.followupForMultipleToolConfigs(tool, NBAgentPlannerToolAction{Tool: tool.Name(), ToolID: "c1"})
	require.NoError(t, err)
	require.Empty(t, steps)
	require.Nil(t, finish)
	assert.Equal(t, "gh-two", e.agentRequest.QueryConfig.ToolConfigs[tool.Name()])
	assert.Equal(t, "sole_config", e.agentRequest.QueryConfig.ToolConfigMetadata[tool.Name()].(map[string]any)["strategy"])

	// The call runs on G2.
	resp := call(bee, tool, e.agentRequest)
	assert.Equal(t, toolcore.NBToolResponseStatusSuccess, resp.Status, resp.Data)
	assert.Equal(t, "entry-g2", tool.got.ToolConfig.Id)

	// Pushed to G1, nothing runs: the bee may not use that entry.
	tool = &githubTool{}
	resp = call(bee, tool, request(toolcore.NBQueryConfig{Bee: "sql_dba", ToolConfigs: map[string]string{"github_execute": "gh-one"}}))
	assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
	assert.False(t, tool.ran)
	assert.ErrorContains(t, security.CheckIntegrationUse(bee, account, "github", "entry-g1", false), "permission denied")

	// The bee is not asked to choose, and a person sees both.
	asked, err := FollowupRequestForMultipleToolConfigs(bee, request(toolcore.NBQueryConfig{Bee: "sql_dba"}), &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, NBAgentPlannerToolAction{Tool: tool.Name(), ToolID: "c2"})
	require.NoError(t, err)
	assert.Empty(t, asked.Question)
	asked, err = FollowupRequestForMultipleToolConfigs(withGrants(entryOnG2), request(toolcore.NBQueryConfig{}), &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, NBAgentPlannerToolAction{Tool: tool.Name(), ToolID: "c3"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"gh-one", "gh-two"}, asked.FollowupOptions, "people's choices are unchanged")

	// A bee with no grant on either entry is told so, not to configure one.
	noGrant := security.WithGrantScopedRun(WithReadOnlyRun(withGrants(map[string]any{})))
	e = plannerExecutor{ctx: noGrant, agent: &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, agentRequest: request(toolcore.NBQueryConfig{Bee: "sql_dba"})}
	steps, _, err = e.followupForMultipleToolConfigs(tool, NBAgentPlannerToolAction{Tool: tool.Name(), ToolID: "c4"})
	require.NoError(t, err)
	require.Len(t, steps, 1)
	assert.Contains(t, steps[0].Observation, "this bee has no grant for any github integration on account "+account)
	assert.NotContains(t, steps[0].Observation, "configure")
	tool = &githubTool{}
	resp = call(noGrant, tool, request(toolcore.NBQueryConfig{Bee: "sql_dba"}))
	assert.Contains(t, resp.Data, "this bee has no grant for any github integration")
	assert.False(t, tool.ran)
}
