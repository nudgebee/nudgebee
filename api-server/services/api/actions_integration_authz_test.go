package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	authzAcctA = "11111111-1111-1111-1111-111111111111"
	authzAcctB = "22222222-2222-2222-2222-222222222222"
)

// authzRequestContext builds a caller from the SecurityContext wire format. The
// tenant owns both test accounts.
func authzRequestContext(t *testing.T, extra string) *security.RequestContext {
	t.Helper()
	wire := `{"TenantId":"tenant-1","UserId":"user-1","AccountIds":["` + authzAcctA + `","` + authzAcctB + `"]`
	if extra != "" {
		wire += "," + extra
	}
	wire += "}"
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(wire), &sc))
	return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
}

func TestCanRunIntegrationAction(t *testing.T) {
	previous, previousType, previousIdByConfig, previousLinked, previousDefaultFlag := listWorkflowWebhookAccountIDs, getStoredIntegrationType, getIntegrationIdByConfig, listLinkedCloudAccountIDsByIntegrationID, getAccountDefaultFlag
	t.Cleanup(func() {
		listWorkflowWebhookAccountIDs, getStoredIntegrationType, getIntegrationIdByConfig, listLinkedCloudAccountIDsByIntegrationID, getAccountDefaultFlag = previous, previousType, previousIdByConfig, previousLinked, previousDefaultFlag
	})
	getStoredIntegrationType = func(_ *security.RequestContext, id string) (string, error) {
		switch id {
		case "datadog-row", "entry-x", "entry-y", "entry-linked-ab", "entry-linked-b":
			return "datadog", nil
		case "es-row":
			return "ES", nil
		case "lookup-fails":
			return "", errors.New("db down")
		}
		return "", nil
	}
	getIntegrationIdByConfig = func(_ *security.RequestContext, _ string, name string, _ string) (string, error) {
		switch name {
		case "entry-x-cfg":
			return "entry-x", nil
		case "entry-y-cfg":
			return "entry-y", nil
		case "id-lookup-fails":
			return "", errors.New("db down")
		}
		return "", nil
	}
	listLinkedCloudAccountIDsByIntegrationID = func(_ *security.RequestContext, id string) ([]string, error) {
		switch id {
		case "entry-linked-ab":
			return []string{authzAcctA, authzAcctB}, nil
		case "entry-linked-b":
			return []string{authzAcctB}, nil
		case "linked-lookup-fails":
			return nil, errors.New("db down")
		}
		return nil, nil
	}
	getAccountDefaultFlag = func(_ *security.RequestContext, integrationId, _ string, _ string) (bool, error) {
		switch integrationId {
		case "entry-linked-ab":
			return false, errors.New("db down")
		}
		return false, nil // every other fixture's stored flag is "off"
	}
	listWorkflowWebhookAccountIDs = func(_ *security.RequestContext, name, source string) ([]string, error) {
		if source != "user" {
			// Only the default source has rows in this fixture.
			return nil, nil
		}
		switch name {
		case "wh-on-a":
			return []string{authzAcctA}, nil
		case "wh-on-b":
			return []string{authzAcctB}, nil
		case "wh-lookup-fails":
			return nil, errors.New("db down")
		}
		return nil, nil
	}

	const (
		tenantAdmin       = `"Roles":["tenant_admin"]`
		tenantReadonly    = `"Roles":["tenant_admin_readonly"]`
		superAdmin        = `"Roles":["super_admin"]`
		integrationsWrite = `"CustomPermissions":{"integrations:Write":true}`
		integrationsRead  = `"CustomPermissions":{"integrations:Read":true}`
		workflowsWrite    = `"CustomPermissions":{"workflows:Write":true}`
		accountAdminOnA   = `"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + authzAcctA + `"]}`
		workflowsWriteOnA = `"ScopedCustomPermissions":{"` + authzAcctA + `":{"workflows:Write":true}}`
		datadogOnly       = `"CustomPermissions":{"integrations:Read":true,"integrations.datadog:Write":true}`
		esOnly            = `"CustomPermissions":{"integrations:Read":true,"integrations.es:Write":true}`
		datadogOnAccountA = `"ScopedCustomPermissions":{"` + authzAcctA + `":{"integrations.datadog:Write":true}}`
		datadogRead       = `"CustomPermissions":{"integrations.datadog:Read":true}`
		datadogOnEntryX   = `"ScopedIntegrationPermissions":{"entry-x":{"integrations.datadog:Write":true}}`
		// Provider/entry grant plus real access to authzAcctA, for the account_ids checks below.
		datadogOnlyPlusAcctA     = `"CustomPermissions":{"integrations:Read":true,"integrations.datadog:Write":true},"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + authzAcctA + `"]}`
		datadogOnEntryXPlusAcctA = `"ScopedIntegrationPermissions":{"entry-x":{"integrations.datadog:Write":true}},"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + authzAcctA + `"]}`
		// Entry grant plus an accounts:Read (not Write) scoped grant on authzAcctA.
		datadogOnEntryXPlusAcctARead = `"ScopedIntegrationPermissions":{"entry-x":{"integrations.datadog:Write":true}},"ScopedCustomPermissions":{"` + authzAcctA + `":{"accounts:Read":true}}`
	)
	provider := func(name, id string) integrationActionTarget {
		return integrationActionTarget{IntegrationName: name, IntegrationConfigName: "cfg", IntegrationId: id}
	}
	providerNamed := func(name, configName string) integrationActionTarget {
		return integrationActionTarget{IntegrationName: name, IntegrationConfigName: configName}
	}
	providerWithAccounts := func(name, id string, accounts ...string) integrationActionTarget {
		return integrationActionTarget{IntegrationName: name, IntegrationConfigName: "cfg", IntegrationId: id, AccountIds: accounts}
	}
	webhook := func(name, id string, accounts ...string) integrationActionTarget {
		return integrationActionTarget{IntegrationName: workflowWebhookIntegration, IntegrationConfigName: name, IntegrationId: id, AccountIds: accounts}
	}

	cases := []struct {
		name   string
		caller string
		action string
		target integrationActionTarget
		want   bool
	}{
		{"tenant admin writes", tenantAdmin, "integrations_create_config", integrationActionTarget{IntegrationName: "datadog"}, true},
		{"super admin writes", superAdmin, "integrations_delete_config", integrationActionTarget{IntegrationName: "datadog"}, true},
		{"integrations:Write grant writes", integrationsWrite, "integrations_update_status", integrationActionTarget{}, true},
		{"integrations:Write grant satisfies a Read action", integrationsWrite, "integrations_get_schema", integrationActionTarget{}, true},
		{"integrations:Read grant reads", integrationsRead, "integrations_check_connection", integrationActionTarget{}, true},
		{"integrations:Read grant cannot write", integrationsRead, "integrations_create_config", integrationActionTarget{IntegrationName: "datadog"}, false},
		{"tenant read-only admin cannot write", tenantReadonly, "integrations_delete_config", integrationActionTarget{IntegrationName: "datadog"}, false},
		{"no grant cannot read", "", "integrations_list_es_indexes", integrationActionTarget{}, false},
		{"no grant cannot write", "", "integrations_create_config", integrationActionTarget{IntegrationName: "datadog"}, false},
		{"unknown action refused even for tenant admin", tenantAdmin, "integrations_drop_everything", integrationActionTarget{}, false},
		{"handler-authorized action passes through", "", "integrations_diagnose_connection", integrationActionTarget{}, true},

		// Workflow webhooks: runbook-server's rule, per linked account.
		{"account admin creates workflow webhook on own account", accountAdminOnA, "integrations_create_config", webhook("wh-new", "", authzAcctA), true},
		{"account admin cannot create workflow webhook on other account", accountAdminOnA, "integrations_create_config", webhook("wh-new", "", authzAcctB), false},
		{"account admin cannot create workflow webhook spanning accounts", accountAdminOnA, "integrations_create_config", webhook("wh-new", "", authzAcctA, authzAcctB), false},
		{"workflow webhook create needs an account", accountAdminOnA, "integrations_create_config", webhook("wh-new", ""), false},
		{"workflow webhook create cannot overwrite by id", accountAdminOnA, "integrations_create_config", webhook("wh-new", "existing-id", authzAcctA), false},
		{"scoped workflows:Write creates on its account", workflowsWriteOnA, "integrations_create_config", webhook("wh-new", "", authzAcctA), true},
		{"tenant workflows:Write creates", workflowsWrite, "integrations_create_config", webhook("wh-new", "", authzAcctB), true},
		{"account admin deletes webhook linked to own account", accountAdminOnA, "integrations_delete_config", webhook("wh-on-a", "", authzAcctA), true},
		{"delete uses linked accounts, not the claimed ones", accountAdminOnA, "integrations_delete_config", webhook("wh-on-b", "", authzAcctA), false},
		{"delete of an unlinked webhook falls back to the claimed accounts", accountAdminOnA, "integrations_delete_config", webhook("wh-unknown", "", authzAcctA), true},
		{"delete of an unlinked webhook on another account refused", accountAdminOnA, "integrations_delete_config", webhook("wh-unknown", "", authzAcctB), false},
		{"delete of an unlinked webhook with no accounts refused", accountAdminOnA, "integrations_delete_config", webhook("wh-unknown", ""), false},
		{"delete refused when lookup fails", accountAdminOnA, "integrations_delete_config", webhook("wh-lookup-fails", "", authzAcctA), false},
		{"create refused when lookup fails", accountAdminOnA, "integrations_create_config", webhook("wh-lookup-fails", "", authzAcctA), false},
		// A create whose name exists becomes an update of that row and unlinks
		// the accounts the request leaves out.
		{"create re-saving own existing webhook", accountAdminOnA, "integrations_create_config", webhook("wh-on-a", "", authzAcctA), true},
		{"create cannot take over another account's webhook by name", accountAdminOnA, "integrations_create_config", webhook("wh-on-b", "", authzAcctA), false},
		{"delete of another source's row is not decided by the user row", accountAdminOnA, "integrations_delete_config", integrationActionTarget{IntegrationName: workflowWebhookIntegration, IntegrationConfigName: "wh-on-b", Source: "agent", AccountIds: []string{authzAcctA}}, true},
		{"workflow carve-out does not cover status updates", accountAdminOnA, "integrations_update_status", webhook("wh-on-a", ""), false},
		{"workflow carve-out does not cover other types", accountAdminOnA, "integrations_create_config", integrationActionTarget{IntegrationName: "datadog", AccountIds: []string{authzAcctA}}, false},
		{"workflows grant does not cover other types", workflowsWrite, "integrations_delete_config", integrationActionTarget{IntegrationName: "datadog"}, false},
		{"ambiguous request refused on the workflow carve-out", accountAdminOnA, "integrations_create_config", integrationActionTarget{IntegrationName: workflowWebhookIntegration, IntegrationConfigName: "wh-new", AccountIds: []string{authzAcctA}, Ambiguous: true}, false},
		{"ambiguous request still allowed for a tenant admin", tenantAdmin, "integrations_create_config", integrationActionTarget{IntegrationName: "datadog", Ambiguous: true}, true},

		// Per-provider grants: integrations.<type>:Write covers that provider's writes only.
		{"provider grant creates its provider", datadogOnly, "integrations_create_config", provider("datadog", ""), true},
		{"provider grant deletes its provider", datadogOnly, "integrations_delete_config", provider("datadog", ""), true},
		{"provider grant updates status of its provider", datadogOnly, "integrations_update_status", provider("datadog", ""), true},
		{"provider grant matches the type case-insensitively", esOnly, "integrations_create_config", provider("ES", ""), true},
		{"provider grant cannot create another provider", datadogOnly, "integrations_create_config", provider("ES", ""), false},
		{"provider grant cannot delete another provider", datadogOnly, "integrations_delete_config", provider("ES", ""), false},
		{"provider grant cannot disable another provider", datadogOnly, "integrations_update_status", provider("prometheus", ""), false},
		{"provider grant edits its own row by id", datadogOnly, "integrations_create_config", provider("datadog", "datadog-row"), true},
		{"provider grant cannot edit another provider's row by claiming its own type", datadogOnly, "integrations_create_config", provider("datadog", "es-row"), false},
		{"provider grant edits by id with a stored type in another case", esOnly, "integrations_create_config", provider("es", "es-row"), true},
		{"provider grant refused when the stored type lookup fails", datadogOnly, "integrations_create_config", provider("datadog", "lookup-fails"), false},
		{"provider grant refused for an unknown id", datadogOnly, "integrations_create_config", provider("datadog", "missing-row"), false},
		{"provider grant does not cover discovery targets", datadogOnly, "integrations_upsert_discovery_target", provider("datadog", ""), false},
		{"provider grant does not cover config pushes", datadogOnly, "integrations_trigger_config_push", provider("datadog", ""), false},
		{"provider grant does not cover non-observability types", `"CustomPermissions":{"integrations.jira:Write":true}`, "integrations_create_config", provider("jira", ""), false},
		{"provider grant does not cover the provider's webhook", `"CustomPermissions":{"integrations.datadog_webhook:Write":true}`, "integrations_create_config", provider("datadog_webhook", ""), false},
		{"provider grant bound to an account is inert", datadogOnAccountA, "integrations_create_config", provider("datadog", ""), false},
		{"provider Read grant does not write", datadogRead, "integrations_create_config", provider("datadog", ""), false},
		{"provider grant alone reads its own type's schema", `"CustomPermissions":{"integrations.datadog:Write":true}`, "integrations_get_schema", provider("datadog", ""), true},
		{"provider grant alone cannot read another type's schema", `"CustomPermissions":{"integrations.datadog:Write":true}`, "integrations_get_schema", provider("ES", ""), false},
		{"provider grant alone checks connection config of its own type", `"CustomPermissions":{"integrations.datadog:Write":true}`, "integrations_check_connection_config", provider("datadog", ""), true},
		{"provider grant with integrations:Read reads", datadogOnly, "integrations_get_schema", provider("ES", ""), true},
		{"provider grant checks connection of its own provider", `"CustomPermissions":{"integrations.datadog:Write":true}`, "integrations_check_connection", provider("datadog", "datadog-row"), true},
		{"provider grant cannot check connection of another provider", `"CustomPermissions":{"integrations.datadog:Write":true}`, "integrations_check_connection", provider("es", "es-row"), false},
		{"provider grant refuses a request that spells the type twice", datadogOnly, "integrations_delete_config", integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", Ambiguous: true}, false},

		// Integration-scoped grants: integrations.<type>:Write covers one
		// specific entry only, found by id (create/update by id) or resolved
		// from type+name+source (delete, update_status).
		{"integration-scoped grant edits its own entry by id", datadogOnEntryX, "integrations_create_config", provider("datadog", "entry-x"), true},
		{"integration-scoped grant cannot edit a sibling entry by id", datadogOnEntryX, "integrations_create_config", provider("datadog", "entry-y"), false},
		{"integration-scoped grant cannot create a brand-new entry", datadogOnEntryX, "integrations_create_config", provider("datadog", ""), false},
		{"integration-scoped grant deletes its entry found by name", datadogOnEntryX, "integrations_delete_config", providerNamed("datadog", "entry-x-cfg"), true},
		{"integration-scoped grant updates status of its entry found by name", datadogOnEntryX, "integrations_update_status", providerNamed("datadog", "entry-x-cfg"), true},
		{"integration-scoped grant cannot delete a sibling entry found by name", datadogOnEntryX, "integrations_delete_config", providerNamed("datadog", "entry-y-cfg"), false},
		{"integration-scoped grant refused when the id-by-config lookup fails", datadogOnEntryX, "integrations_delete_config", providerNamed("datadog", "id-lookup-fails"), false},
		{"integration-scoped grant refused for an unresolved name", datadogOnEntryX, "integrations_delete_config", providerNamed("datadog", "unknown-cfg"), false},
		{"integration-scoped grant does not cover another provider's entry", datadogOnEntryX, "integrations_create_config", provider("es", "entry-x"), false},
		// get_schema/check_connection_config carry no integration_id to resolve
		// an entry from (see providerGrantTypeScopedActions) — an entry-scoped
		// grant on ANY one entry of the type covers them, the same as a
		// tenant-wide grant would.
		{"integration-scoped grant reads its type's schema though it names no entry", datadogOnEntryX, "integrations_get_schema", provider("datadog", ""), true},
		{"integration-scoped grant checks connection config of its type though it names no entry", datadogOnEntryX, "integrations_check_connection_config", provider("datadog", ""), true},
		{"integration-scoped grant does not read another type's schema", datadogOnEntryX, "integrations_get_schema", provider("es", ""), false},
		// check_connection DOES carry an integration_id (it tests one saved
		// entry's stored secret), so it stays entry-matched like the writes.
		{"integration-scoped grant checks connection of its own entry", datadogOnEntryX, "integrations_check_connection", provider("datadog", "entry-x"), true},
		{"integration-scoped grant cannot check connection of a sibling entry", datadogOnEntryX, "integrations_check_connection", provider("datadog", "entry-y"), false},

		{"provider grant cannot link an account it has no access to", datadogOnly, "integrations_create_config", providerWithAccounts("datadog", "", authzAcctA), false},
		{"provider grant links an account it has access to", datadogOnlyPlusAcctA, "integrations_create_config", providerWithAccounts("datadog", "", authzAcctA), true},
		{"provider grant cannot link one accessible and one inaccessible account", datadogOnlyPlusAcctA, "integrations_create_config", providerWithAccounts("datadog", "", authzAcctA, authzAcctB), false},
		{"integration-scoped grant cannot link an account it has no access to", datadogOnEntryX, "integrations_create_config", providerWithAccounts("datadog", "entry-x", authzAcctA), false},
		{"integration-scoped grant links an account it has access to", datadogOnEntryXPlusAcctA, "integrations_create_config", providerWithAccounts("datadog", "entry-x", authzAcctA), true},
		{"integration-scoped grant links an account via accounts:Read only", datadogOnEntryXPlusAcctARead, "integrations_create_config", providerWithAccounts("datadog", "entry-x", authzAcctA), true},

		// create_config fully replaces an entry's cloud-account links, so an
		// edit must be judged by what it actually adds or removes, not by the
		// full set it resends.
		{"edit resending every currently-linked account needs no account access", datadogOnly, "integrations_create_config", providerWithAccounts("datadog", "entry-linked-b", authzAcctB), true},
		{"edit dropping a currently-linked account needs access to the one unlinked", datadogOnlyPlusAcctA, "integrations_create_config", providerWithAccounts("datadog", "entry-linked-ab", authzAcctA), false},
		{"edit keeping and adding needs access only to the one added", datadogOnlyPlusAcctA, "integrations_create_config", providerWithAccounts("datadog", "entry-linked-b", authzAcctA, authzAcctB), true},
		{"edit refused when the linked-accounts lookup fails", datadogOnly, "integrations_create_config", provider("datadog", "linked-lookup-fails"), false},

		{"resending a linked account while flipping its default flag needs access to it", datadogOnly, "integrations_create_config",
			integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", IntegrationId: "entry-linked-b", AccountIds: []string{authzAcctB},
				DefaultFlags: []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: "true"}}}, false},
		{"resending a linked account with its default flag unchanged needs no account access", datadogOnly, "integrations_create_config",
			integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", IntegrationId: "entry-linked-b", AccountIds: []string{authzAcctB},
				DefaultFlags: []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: "false"}}}, true},
		{"a per-account default-flag map only requires access for the accounts it changes", datadogOnlyPlusAcctA, "integrations_create_config",
			integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", IntegrationId: "entry-linked-b", AccountIds: []string{authzAcctA, authzAcctB},
				DefaultFlags: []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: `{"` + authzAcctA + `":"true","` + authzAcctB + `":"false"}`}}}, true},
		{"a per-account default-flag map still refuses an inaccessible changed account", datadogOnlyPlusAcctA, "integrations_create_config",
			integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", IntegrationId: "entry-linked-b", AccountIds: []string{authzAcctA, authzAcctB},
				DefaultFlags: []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: `{"` + authzAcctA + `":"false","` + authzAcctB + `":"true"}`}}}, false},
		{"refused when the default-flag lookup fails", datadogOnly, "integrations_create_config",
			integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "cfg", IntegrationId: "entry-linked-ab", AccountIds: []string{authzAcctA, authzAcctB},
				DefaultFlags: []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: "true"}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := canRunIntegrationAction(authzRequestContext(t, tc.caller), tc.action, tc.target)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestCanManageIntegrationProvider_SkipsLookupWithNoScopedGrant pins the
// efficiency fix alongside the correctness one: a caller with no tenant-wide
// AND no integration-scoped grant for the module must be refused without ever
// resolving which entry the request targets (a DB round trip for
// delete/update_status) — the common case for a plain permission denial.
func TestCanManageIntegrationProvider_SkipsLookupWithNoScopedGrant(t *testing.T) {
	previousIdByConfig := getIntegrationIdByConfig
	t.Cleanup(func() { getIntegrationIdByConfig = previousIdByConfig })
	calls := 0
	getIntegrationIdByConfig = func(_ *security.RequestContext, _ string, _ string, _ string) (string, error) {
		calls++
		return "entry-x", nil
	}

	target := integrationActionTarget{IntegrationName: "datadog", IntegrationConfigName: "entry-x-cfg", AccountIds: []string{authzAcctA}}
	got := canRunIntegrationAction(authzRequestContext(t, ""), "integrations_delete_config", target)

	assert.False(t, got, "a caller with no grant at all must be refused")
	assert.Equal(t, 0, calls, "the id lookup must not run when the holder has no integration-scoped grant for the module")
}

func TestIntegrationTargetFromRequest(t *testing.T) {
	got := integrationTargetFromRequest(map[string]any{
		"integration_name":        "workflow_webhook",
		"integration_config_name": "wh-1",
		"integration_id":          "id-1",
		"source":                  "user",
		"account_ids":             []any{authzAcctA, 7, authzAcctB},
	})
	assert.Equal(t, integrationActionTarget{
		IntegrationName:       "workflow_webhook",
		IntegrationConfigName: "wh-1",
		IntegrationId:         "id-1",
		Source:                "user",
		AccountIds:            []string{authzAcctA, authzAcctB},
	}, got)
	// The handlers decode case-insensitively, so this check must too.
	assert.Equal(t, "id-2", integrationTargetFromRequest(map[string]any{"Integration_Id": "id-2"}).IntegrationId)
	assert.Equal(t, integrationActionTarget{}, integrationTargetFromRequest(map[string]any{"integration_name": 5}))
	// Two spellings of one field: the handler would decode the exact-case key,
	// so the target is ambiguous rather than whichever key came last.
	for _, field := range []string{"integration_name", "integration_config_name", "integration_id", "source", "account_ids", "integration_config_values"} {
		assert.True(t, integrationTargetFromRequest(map[string]any{field: "a", strings.ToUpper(field): "b"}).Ambiguous, field)
	}
	assert.False(t, integrationTargetFromRequest(map[string]any{"integration_name": "a", "integration_id": "b"}).Ambiguous)

	// Only default-provider flags are kept; a credential field is dropped.
	withConfigValues := integrationTargetFromRequest(map[string]any{
		"integration_config_values": []any{
			map[string]any{"name": "api_key", "value": "secret"},
			map[string]any{"Name": core.DefaultMetricsProvider, "Value": "true"},
			"not-a-map",
		},
	})
	assert.Equal(t, []core.IntegrationConfigValue{{Name: core.DefaultMetricsProvider, Value: "true"}}, withConfigValues.DefaultFlags)
}

// TestIntegrationActionClassCoversEveryRoutedAction pins integrationActionClass
// to actions.yaml: every action routed to /rpc/integration must be decided by
// the table or authorize itself in the handler, and a write verb must need
// Write. Without this a new action would be refused (fail closed) here while
// the gateway lets it through. The EE overlay of actions.yaml is not read: OSS
// code may not reference EE paths (scripts/check-oss-boundary.sh), and it routes
// no integration action today — one added there and not here is refused, the
// safe direction.
func TestIntegrationActionClassCoversEveryRoutedAction(t *testing.T) {
	raw, err := os.ReadFile("../../../app/src/lib/actions.yaml")
	require.NoError(t, err)
	var doc struct {
		Actions []struct {
			Name       string `yaml:"name"`
			Definition struct {
				Handler string `yaml:"handler"`
			} `yaml:"definition"`
		} `yaml:"actions"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	actions := doc.Actions

	writeVerbs := map[string]bool{"create": true, "update": true, "delete": true, "upsert": true}
	routed := 0
	for _, a := range actions {
		if !strings.HasSuffix(a.Definition.Handler, "/rpc/integration") {
			continue
		}
		routed++
		if integrationActionsAuthorizedInHandler[a.Name] {
			continue
		}
		class, ok := integrationActionClass[a.Name]
		if !assert.Truef(t, ok, "%s is routed to /rpc/integration but missing from integrationActionClass", a.Name) {
			continue
		}
		verb := strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(a.Name, "integrations_"), "integration_"), "_", 2)[0]
		if writeVerbs[verb] {
			assert.Equalf(t, "Write", class, "%s has write verb %q", a.Name, verb)
		} else {
			assert.Equalf(t, "Read", class, "%s has read verb %q", a.Name, verb)
		}
	}
	assert.NotZero(t, routed, "no /rpc/integration actions found — has the yaml shape changed?")
}

// TestObservabilityIntegrationTypesMatchApp pins observabilityIntegrationTypes
// to the app's OBSERVABILITY_INTEGRATION_PROVIDERS. The role editor offers a
// grant for each type in the app's list; one the Go list lacks would be a box
// that does nothing, and one only Go knows would be a grant no editor offers.
func TestObservabilityIntegrationTypesMatchApp(t *testing.T) {
	raw, err := os.ReadFile("../../../app/src/lib/integrationProviderGrants.ts")
	require.NoError(t, err)
	matches := regexp.MustCompile(`\{ section: '[A-Z0-9_]+', type: '([a-z0-9_]+)' \}`).FindAllStringSubmatch(string(raw), -1)
	appTypes := map[string]bool{}
	for _, m := range matches {
		appTypes[m[1]] = true
	}
	require.NotEmpty(t, appTypes, "no providers parsed — has the list's shape changed?")
	assert.Equal(t, appTypes, observabilityIntegrationTypes)
	for actionName := range providerGrantActions {
		assert.Contains(t, string(raw), "'"+actionName+"'", "PROVIDER_GRANT_ACTIONS is missing %s", actionName)
	}
}
