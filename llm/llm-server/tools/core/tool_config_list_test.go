package core

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
)

// registerMockMetastore wires a sqlmock-backed DB as the Metastore so
// ListAllToolConfigs runs against canned rows. The default sqlmock matcher is
// regexp, so query expectations match on substrings.
func registerMockMetastore(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		common.RegisterDatabaseManagerHook(common.Metastore, nil)
		_ = db.Close()
	})
	sqlxDB := sqlx.NewDb(db, "postgresql")
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlxDB}, nil
	})
	return mock
}

// TestListAllToolConfigs_IncludesTenantScopedIntegrations is the regression
// guard for #32019: tenant-scoped integrations (messaging / ticketing) carry no
// integrations_cloud_accounts row, and the old INNER JOIN on that table silently
// dropped them — so the workflow builder reported a configured Slack workspace as
// "not configured". The query must now return both account-scoped integrations
// mapped to this account AND tenant-scoped integrations with no account mapping.
func TestListAllToolConfigs_IncludesTenantScopedIntegrations(t *testing.T) {
	mock := registerMockMetastore(t)

	const accountId = "acct-1"
	const tenantId = "tenant-1"

	// 1. tenant lookup for the account
	mock.ExpectQuery(`SELECT tenant FROM cloud_accounts WHERE id = \$1`).
		WithArgs(accountId).
		WillReturnRows(sqlmock.NewRows([]string{"tenant"}).AddRow(tenantId))

	// 2. cloud accounts for the tenant (none — keeps the test focused on integrations)
	mock.ExpectQuery(`FROM cloud_accounts\s+WHERE tenant = \$1`).
		WithArgs(tenantId).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account_name", "account_number", "cloud_provider"}))

	// 3. integrations: account-scoped (postgres, mapped) + tenant-scoped (slack, unmapped).
	//    The fix passes (tenantId, accountId) — assert that arg order too.
	integrationCols := []string{"id", "name", "type", "labels", "config_name", "config_value", "config_encrypted"}
	mock.ExpectQuery(`FROM integrations i.*NOT EXISTS`).
		WithArgs(tenantId, accountId).
		WillReturnRows(sqlmock.NewRows(integrationCols).
			AddRow("int-pg", "prod-pg", "postgresql", "{}", "host", "db.internal", false).
			AddRow("int-slack", "acme-workspace", "slack", "{}", "default_channel_id", "C123", false))

	ctx := &security.RequestContext{}
	configs, err := ListAllToolConfigs(ctx, accountId)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())

	byType := map[string]string{} // lower(type) -> name
	for _, cfg := range configs {
		byType[cfg.Schema.ConfigType] = cfg.Name
	}

	assert.Equal(t, "prod-pg", byType["postgresql"], "account-scoped integration must still be returned")
	assert.Equal(t, "acme-workspace", byType["slack"],
		"tenant-scoped integration (no integrations_cloud_accounts row) must be returned — #32019")
}

// registerUnavailableMetastore makes cache-only tests deterministic instead of
// depending on a closed mock from another test or a real database connection.
func registerUnavailableMetastore(t *testing.T) {
	t.Helper()
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return nil, errors.New("metastore unavailable in cache-only test")
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })
}

func TestCurrentAccountConfig_DoesNotFallBackToOtherTenantAccounts(t *testing.T) {
	configs := []ToolConfig{
		{Name: "k8s-dev", Values: []ToolConfigValue{{Name: "id", Value: "active-1"}}},
		{Name: "k8s-prod", Values: []ToolConfigValue{{Name: "id", Value: "active-2"}}},
	}

	assert.Nil(t, currentAccountConfig(configs, "inactive-current"))
	assert.Equal(t, []ToolConfig{configs[1]}, currentAccountConfig(configs, "active-2"))
}

// useContext is a request context in tenant t (accounts acct-a, acct-b) with
// the given SecurityContext wire fields.
func useContext(t *testing.T, fields map[string]any) *security.RequestContext {
	t.Helper()
	fields["TenantId"], fields["UserId"], fields["AccountIds"] = "t", "u", []string{"acct-a", "acct-b"}
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
}

// A bee's run sees only the GitHub entries it holds a grant for; everyone
// else sees the account's list unchanged.
func TestUsableToolConfigs(t *testing.T) {
	github := schemaTool{fakeNBTool: fakeNBTool{name: "github_execute"}, schema: ToolConfigSchema{ConfigSource: ToolConfigSourceTicket, ConfigType: "github"}}
	g1 := ToolConfig{Id: "entry-g1", Name: "gh-one", Schema: github.schema}
	g2 := ToolConfig{Id: "entry-g2", Name: "gh-two", Schema: github.schema}
	both := []ToolConfig{g1, g2}
	entryOnG2 := map[string]any{"ScopedIntegrationPermissions": map[string]any{"entry-g2": map[string]bool{"integrations.github:Read": true}}}

	bee := security.WithGrantScopedRun(useContext(t, entryOnG2))
	got, err := UsableToolConfigs(bee, "acct-a", github, both)
	require.NoError(t, err)
	assert.Equal(t, []ToolConfig{g2}, got, "an entry grant on G2 reaches G2 only")
	assert.Equal(t, []ToolConfig{g1, g2}, both, "the listed configs are not changed")

	accountWide := security.WithGrantScopedRun(useContext(t, map[string]any{"ScopedCustomPermissions": map[string]any{"acct-a": map[string]bool{"integrations.github:Read": true}}}))
	got, err = UsableToolConfigs(accountWide, "acct-a", github, both)
	require.NoError(t, err)
	assert.Equal(t, both, got, "an account-scoped Read reaches every entry there")
	got, err = UsableToolConfigs(accountWide, "acct-b", github, both)
	require.NoError(t, err)
	assert.Empty(t, got, "not on another account")

	// People are not filtered: a custom-role-only person, a built-in role, no context.
	for name, ctx := range map[string]*security.RequestContext{
		"custom-role-only person": useContext(t, entryOnG2),
		"built-in role":           useContext(t, map[string]any{"Roles": []string{"account_admin"}, "ScopedEntityIds": map[string]any{"account_admin": []string{"acct-a"}}}),
		"no context":              nil,
	} {
		got, err := UsableToolConfigs(ctx, "acct-a", github, both)
		require.NoError(t, err, name)
		assert.Equal(t, both, got, name)
	}

	// A tool that uses no integration is not filtered, even for a bee.
	plain := schemaTool{fakeNBTool: fakeNBTool{name: "aws_execute"}, schema: ToolConfigSchema{ConfigSource: ToolConfigSourceAccount, ConfigType: "aws"}}
	got, err = UsableToolConfigs(bee, "acct-a", plain, both)
	require.NoError(t, err)
	assert.Equal(t, both, got)

	// A bee's run without a security context cannot tell what it may use.
	_, err = UsableToolConfigs(security.WithGrantScopedRun(security.NewRequestContext(t.Context(), nil, nil, nil, nil)), "acct-a", github, both)
	assert.Error(t, err)

	// The bee with no usable entry is told it lacks a grant, not to configure one.
	none := security.WithGrantScopedRun(useContext(t, map[string]any{"ScopedCustomPermissions": map[string]any{"acct-a": map[string]bool{"k8s:Read": true}}}))
	msg := NoUsableIntegrationMessage(none, "acct-a", github, both)
	assert.Contains(t, msg, "permission denied: this bee has no grant for any github integration on account acct-a")
	assert.Contains(t, msg, "integrations.github:Read")
	assert.Empty(t, NoUsableIntegrationMessage(bee, "acct-a", github, both), "it may use G2")
	assert.Empty(t, NoUsableIntegrationMessage(none, "acct-a", github, nil), "nothing connected keeps the caller's message")
	assert.Empty(t, NoUsableIntegrationMessage(useContext(t, map[string]any{}), "acct-a", github, both), "people keep their message")
}

// listToolConfigsCallers is every place a tool's integrations are listed with
// ListToolConfigs (directly or through a package variable holding it), and
// whether a bee's run must only see the entries it may use there ("filter":
// the result goes through UsableToolConfigs in the same function) or not
// ("none": with why).
var listToolConfigsCallers = map[string]string{
	"agents/core/executor_planner.go:followupForMultipleToolConfigs": "filter",
	"agents/core/executor_planner.go:followupForTargetIntegration":   "filter",
	"agents/core/executor_planner.go:unresolvedTargetMessage":        "filter",
	"agents/core/followup.go:FollowupRequestForMultipleToolConfigs":  "filter",
	"tools/core/tool_context.go:NewNbToolContext":                    "filter",
	"tools/integration_target.go:targetIntegrationConfig":            "filter",
	"tools/tool_shell.go:resolveScmToolConfig":                       "filter",
	"api/scm_proxy.go:resolveScmUpstream":                            "none: resolves the bound name, then checks a bee's entry by id",
	"agents/core/executor_planner.go:doIteration":                    "none: counts configs to choose sequential dispatch",
	"agents/core/write_target.go:destinationOf":                      "none: approval card text; the call-time check decides",
	"agents/core/write_target.go:runsWhereItWouldAnyway":             "none: compares a chosen name with a sole one; the call-time check decides",
	"agents/core/tool_approval_policy.go:toolApprovalTarget":         "none: approval target of a chosen or sole config",
	"agents/integration_precheck.go:EnsureAgentIntegrations":         "none: only whether an @agent has any integration",
	"tools/core/tool.go:GetEnabledNBTools":                           "none: whether a tool is configured at all",
	"tools/core/tool_config.go:GetToolConfigByName":                  "none: resolves a name already chosen",
	"tools/core/tool_config.go:ListToolConfigs":                      "none: an agent tool's leaf tools",
	"tools/integration_target.go:IntegrationNamedByCall":             "none: the name a call gives; the call-time check decides",
	"tools/integration_target.go:IntegrationConfigByName":            "none: workspace proxy resolves the name a call was bound to",
	"tools/tenant_clusters_testing.go:StubIntegrationConfigs":        "none: test seam",
	"tools/shell_target.go:ShellTargetConfigs":                       "none: not an integration entry",
	"tools/execution_targets.go:executionTargets":                    "none: not an integration entry",
	"tools/cloud_helpers.go:ExecuteCloudCli":                         "none: not an integration entry",
	"tools/server_vm_target.go:sshVMTargets":                         "none: not an integration entry",
	"api/toolapproval_config.go:validateToolApprovalIdentity":        "none: admin API, never a bee",
	"api/toolapproval_config.go:toolApprovalConfigOptions":           "none: admin API, never a bee",
	"watch/source.go:Observe":                                        "none: watches are never offered to a bee",
}

// A new caller of ListToolConfigs must decide whether a bee's run may see an
// entry it holds no grant for there, and say so in listToolConfigsCallers.
func TestListToolConfigsCallersAreDecided(t *testing.T) {
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	fset := token.NewFileSet()
	type file struct {
		rel string
		ast *ast.File
	}
	var files []file
	aliases := map[string]map[string]bool{} // dir -> package variables holding ListToolConfigs
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files = append(files, file{filepath.ToSlash(rel), f})
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Names) == 1 && len(vs.Values) == 1 && mentions(vs.Values[0], "ListToolConfigs") {
					dir := filepath.Dir(rel)
					if aliases[dir] == nil {
						aliases[dir] = map[string]bool{}
					}
					aliases[dir][vs.Names[0].Name] = true
				}
			}
		}
		return nil
	}))

	found := map[string]bool{}
	for _, f := range files {
		names := append([]string{"ListToolConfigs"}, keys(aliases[filepath.Dir(f.rel)])...)
		for _, decl := range f.ast.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || !mentions(fd.Body, names...) {
				continue
			}
			key := f.rel + ":" + fd.Name.Name
			found[key] = true
			decision, decided := listToolConfigsCallers[key]
			if !assert.True(t, decided, "%s lists a tool's integrations (ListToolConfigs). Decide whether a bee's run must see only the entries it may use there: wrap the result in UsableToolConfigs (\"filter\"), or not (\"none\": counts or names only, or a path a bee never reaches). Then add it to listToolConfigsCallers with that decision.", key) {
				continue
			}
			if decision == "filter" {
				assert.True(t, mentions(fd.Body, "UsableToolConfigs"), "%s is decided \"filter\" but no longer calls UsableToolConfigs", key)
			}
		}
	}
	for key := range listToolConfigsCallers {
		assert.True(t, found[key], "%s no longer lists a tool's integrations; remove it from listToolConfigsCallers", key)
	}
}

// mentions reports whether node refers to any of names.
func mentions(node ast.Node, names ...string) bool {
	hit := false
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && slices.Contains(names, id.Name) {
			hit = true
		}
		return !hit
	})
	return hit
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
