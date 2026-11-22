package api

import (
	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"slices"
	"strings"
)

// integrationActionClass is the custom-role class each /rpc/integration action
// needs. It mirrors what app/src/lib/permissionCatalog.ts classifyAction gives
// the routed actions (all of module `integrations`), so the gateway and this
// handler agree on one (module, class) per action.
//
// Until this table existed the gateway was the only gate on these handlers: a
// request that reached the API server another way (any holder of the service
// token, a server-to-server caller acting as a user) ran every write with
// tenant isolation as its only check. This is the half that holds if the
// gateway decision is ever wrong or bypassed.
//
// Unknown action names are refused (fail closed), so a new case in
// handleIntegrationAction must be added here too —
// TestIntegrationActionClassCoversEveryRoutedAction pins the table against
// actions.yaml.
var integrationActionClass = map[string]string{
	"integrations_create_config":           "Write",
	"integrations_delete_config":           "Write",
	"integrations_update_status":           "Write",
	"integrations_update_mcp_approval":     "Write",
	"integrations_upsert_discovery_target": "Write",
	"integrations_check_llm_defaults":      "Read",
	"integrations_get_schema":              "Read",
	"integrations_autogen_options":         "Read",
	"integrations_check_connection":        "Read",
	"integrations_check_connection_config": "Read",
	"integrations_list_es_indexes":         "Read",
	// Legacy aliases of the check_* actions, still matched by the switch but no
	// longer routed by actions.yaml.
	"integrations_test_connection":        "Read",
	"integrations_test_connection_config": "Read",
	// Not routed by actions.yaml, so reachable only server-to-server. Held to
	// the same bar as the routed actions rather than left open.
	"integration_list_config":          "Read",
	"integrations_trigger_config_push": "Write",
}

// integrationActionsAuthorizedInHandler do their own authorization inside the
// handler and are deliberately not gated by integrationActionClass:
//   - integrations_diagnose_connection is open to account admins (actions.yaml)
//     and checks read access to a linked account per integration (a built-in
//     role, or the integrations:Read grant the gateway classifies it as).
//   - webhook_subject_mappings_sync requires a tenant or super admin.
var integrationActionsAuthorizedInHandler = map[string]bool{
	"integrations_diagnose_connection": true,
	"webhook_subject_mappings_sync":    true,
}

// observabilityIntegrationTypes are the integration types (stored
// integrations.type, lowercased) a per-provider grant can cover: the providers
// on the Integrations → Observability tab. The grant is the module
// providerGrantModulePrefix+type at class Write. The app's copy is
// OBSERVABILITY_INTEGRATION_PROVIDERS in app/src/lib/integrationProviderGrants.ts;
// TestObservabilityIntegrationTypesMatchApp keeps the two equal.
var observabilityIntegrationTypes = map[string]bool{
	integrations.IntegrationDatadog:          true,
	integrations.IntegrationDynatrace:        true,
	integrations.IntegrationLast9:            true,
	integrations.IntegrationLoggly:           true,
	integrations.IntegrationLoki:             true,
	integrations.IntegrationSignoz:           true,
	integrations.IntegrationOpenObserve:      true,
	integrations.IntegrationCubeAPM:          true,
	integrations.IntegrationObserve:          true,
	integrations.IntegrationAzureAppInsights: true,
	integrations.IntegrationPrometheus:       true,
	integrations.IntegrationChronosphere:     true,
	integrations.IntegrationOrion:            true,
	integrations.IntegrationScienceLogic:     true,
	integrations.IntegrationSite24x7:         true,
	"otel_clickhouse":                        true,
	integrations.IntegrationJaeger:           true,
	integrations.IntegrationNewRelic:         true,
	integrations.IntegrationSplunkO11y:       true,
	integrations.IntegrationSplunkEnterprise: true,
	integrations.IntegrationSolarWinds:       true,
	integrations.IntegrationGrafanaTempo:     true,
	"es":                                     true, // stored as "ES"
	integrations.IntegrationPinot:            true,
	integrations.IntegrationHive:             true,
}

const providerGrantModulePrefix = "integrations."

// providerGrantActions are the actions a per-provider grant covers: the 3
// writes, plus integrations_check_connection, which (like the writes) carries
// an integration_id and so is resolved to one entry by
// canManageIntegrationProvider. Everything else keeps the tenant-wide
// integrations rule: reads need integrations:Read, and discovery targets and
// config pushes are not per-provider.
var providerGrantActions = map[string]bool{
	"integrations_create_config":           true,
	"integrations_delete_config":           true,
	"integrations_update_status":           true,
	"integrations_check_connection":        true,
	"integrations_get_schema":              true,
	"integrations_check_connection_config": true,
}

// providerGrantTypeScopedActions are the providerGrantActions that carry no
// integration_id to resolve a single entry from: integrations_get_schema is
// keyed only by type (same static form schema for every entry of it), and
// integrations_check_connection_config dry-runs values the request itself
// supplies, which may not belong to any saved entry yet. Neither touches a
// saved entry's stored secret or returns anything entry-specific, so — unlike
// canManageIntegrationProvider's per-entry writes — a grant on ANY one entry
// of the type is enough; there is no specific entry in the request to match
// it against. Checked in canRunIntegrationAction before providerGrantActions.
var providerGrantTypeScopedActions = map[string]bool{
	"integrations_get_schema":              true,
	"integrations_check_connection_config": true,
}

// canReadIntegrationProviderType reports whether a grant on the provider
// type — tenant-wide, or scoped to any one entry of it — covers a
// providerGrantTypeScopedActions read.
func canReadIntegrationProviderType(ctx *security.RequestContext, target integrationActionTarget) bool {
	integrationType := strings.ToLower(target.IntegrationName)
	if !observabilityIntegrationTypes[integrationType] {
		return false
	}
	module := providerGrantModulePrefix + integrationType
	sc := ctx.GetSecurityContext()
	if sc == nil {
		return false
	}
	return sc.HasPermission(module, "Write") || sc.HasAnyIntegrationScopedPermission(module, "Write")
}

// getStoredIntegrationType returns the stored type of the tenant's integration
// with that id ("" when there is none). Swapped in tests.
var getStoredIntegrationType = core.GetIntegrationTypeByID

// getIntegrationIdByConfig returns the id of the tenant's integration
// identified by type, name and source ("" when there is none). Swapped in tests.
var getIntegrationIdByConfig = core.GetIntegrationIdByConfig

// listLinkedCloudAccountIDsByIntegrationID returns the cloud accounts
// currently linked to an integration, by id. Swapped in tests.
var listLinkedCloudAccountIDsByIntegrationID = core.ListLinkedCloudAccountIDsByIntegrationID

// getAccountDefaultFlag returns whether a per-account default-provider flag is
// currently on for one account's link to an integration. Swapped in tests.
var getAccountDefaultFlag = core.GetAccountDefaultFlag

// workflowWebhookIntegration is the integration type runbook-server creates and
// deletes on the user's behalf when a workflow with a webhook trigger is saved
// or removed (runbook-server/services/integrations/service.go). Those calls
// carry the end user's identity, and runbook-server has already authorized the
// workflow write — with built-in account access OR a workflows:Write grant, not
// an integrations grant — so the same rule is applied here.
const workflowWebhookIntegration = "workflow_webhook"

// integrationActionTarget is the part of an action's request the authorization
// decision reads. Fields are "" / nil when the request does not carry them.
type integrationActionTarget struct {
	IntegrationName       string
	IntegrationConfigName string
	IntegrationId         string
	Source                string
	AccountIds            []string
	// DefaultFlags: the integration_config_values entries naming a
	// per-account default-provider flag (see defaultFlagNames). Everything
	// else in integration_config_values is dropped.
	DefaultFlags []core.IntegrationConfigValue
	// Ambiguous is set when the request spells one of these fields more than
	// once in different case ("integration_name" and "INTEGRATION_NAME"). The
	// handlers' decoder takes the exact-case key, this check would take
	// whichever it met last, so no decision that reads the target is safe.
	Ambiguous bool
}

// defaultFlagNames are the per-account default-provider flags DefaultFlags
// keeps. DefaultLLMProvider is excluded — LLM isn't in
// observabilityIntegrationTypes, so it never reaches this path.
var defaultFlagNames = map[string]bool{
	core.DefaultLogProvider:     true,
	core.DefaultTraceProvider:   true,
	core.DefaultMetricsProvider: true,
}

// listWorkflowWebhookAccountIDs returns the accounts the tenant's workflow
// webhook of that name and source is linked to. Swapped in tests.
var listWorkflowWebhookAccountIDs = func(ctx *security.RequestContext, configName, source string) ([]string, error) {
	return core.ListLinkedCloudAccountIDs(ctx, workflowWebhookIntegration, configName, source)
}

// authorizeIntegrationAction reports whether the caller may run actionName.
// It reads only the fields it needs, leniently; validating the request is left
// to the handler, so an authorized caller still gets the handler's 400 for a
// malformed one.
func authorizeIntegrationAction(ctx *security.RequestContext, actionName string, input map[string]any) bool {
	var target integrationActionTarget
	if raw, ok := input["request"].(map[string]any); ok {
		target = integrationTargetFromRequest(raw)
	}
	return canRunIntegrationAction(ctx, actionName, target)
}

// integrationTargetFromRequest matches keys case-insensitively, as the
// handlers' decoder (common.UnmarshalMapToStruct, mapstructure) does, so a key
// spelled "Integration_Id" cannot reach the handler unseen by this check. Two
// spellings of the same field mark the target Ambiguous: mapstructure prefers
// the exact-case key, and this loop has no such order.
func integrationTargetFromRequest(raw map[string]any) integrationActionTarget {
	var target integrationActionTarget
	seen := map[string]bool{}
	for key, value := range raw {
		field := strings.ToLower(key)
		switch field {
		case "integration_name", "integration_config_name", "integration_id", "source", "account_ids", "integration_config_values":
			if seen[field] {
				target.Ambiguous = true
			}
			seen[field] = true
		}
		switch field {
		case "integration_name":
			target.IntegrationName, _ = value.(string)
		case "integration_config_name":
			target.IntegrationConfigName, _ = value.(string)
		case "integration_id":
			target.IntegrationId, _ = value.(string)
		case "source":
			target.Source, _ = value.(string)
		case "account_ids":
			list, _ := value.([]any)
			for _, a := range list {
				if s, ok := a.(string); ok {
					target.AccountIds = append(target.AccountIds, s)
				}
			}
		case "integration_config_values":
			list, _ := value.([]any)
			for _, entry := range list {
				m, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				var name, val string
				for k, v := range m {
					switch strings.ToLower(k) {
					case "name":
						name, _ = v.(string)
					case "value":
						val, _ = v.(string)
					}
				}
				if defaultFlagNames[strings.ToLower(name)] {
					target.DefaultFlags = append(target.DefaultFlags, core.IntegrationConfigValue{Name: strings.ToLower(name), Value: val})
				}
			}
		}
	}
	return target
}

func canRunIntegrationAction(ctx *security.RequestContext, actionName string, target integrationActionTarget) bool {
	if integrationActionsAuthorizedInHandler[actionName] {
		return true
	}
	class, ok := integrationActionClass[actionName]
	if !ok {
		return false
	}
	sc := ctx.GetSecurityContext()
	if sc.CanManage("integrations", class) {
		return true
	}
	// The gateway lets an integrations:Write grant satisfy a Read action, so
	// this side does too.
	if class == "Read" && sc.HasPermission("integrations", "Write") {
		return true
	}
	// Everything below decides by what the request targets.
	if target.Ambiguous {
		return false
	}
	if providerGrantTypeScopedActions[actionName] && canReadIntegrationProviderType(ctx, target) {
		return true
	}
	if providerGrantActions[actionName] && canManageIntegrationProvider(ctx, actionName, target) {
		return true
	}
	if target.IntegrationName == workflowWebhookIntegration {
		return canManageWorkflowWebhook(ctx, actionName, target)
	}
	return false
}

// canManageIntegrationProvider reports whether a per-provider grant covers the
// write: a tenant-wide grant (HasPermission), covering every entry of the
// type including ones created later, OR an integration-scoped grant
// (HasIntegrationScopedPermission) covering only the one entry the request
// targets. An account-bound assignment of the role stays inert here, as it
// does for the integrations module itself — accounts and integration entries
// are different scoping dimensions.
//   - delete and update_status find the row by type, name and source, so the
//     type in the request is the type of the row they change; the row's id
//     (needed to check a scoped grant) is looked up the same way.
//   - create with an integration_id updates that row without comparing its
//     stored type to the request's, so the stored type must match. A create
//     without an id inserts the request's type (or, for a name that already
//     exists, updates the row of that same type) — only a tenant-wide grant
//     can authorize this case, since a scoped grant can't name an entry that
//     doesn't exist yet.
func canManageIntegrationProvider(ctx *security.RequestContext, actionName string, target integrationActionTarget) bool {
	integrationType := strings.ToLower(target.IntegrationName)
	if !observabilityIntegrationTypes[integrationType] {
		return false
	}
	module := providerGrantModulePrefix + integrationType
	sc := ctx.GetSecurityContext()
	if !sc.HasPermission(module, "Write") {
		// Skip resolving which entry the request targets (a DB lookup for
		// delete/update_status) unless the holder has an integration-scoped
		// grant on this module at all — the common case for a request no
		// tenant-wide grant covers is "no grant, deny", not "look it up first".
		if !sc.HasAnyIntegrationScopedPermission(module, "Write") {
			return false
		}
		integrationId, err := resolveTargetIntegrationId(ctx, actionName, target, integrationType)
		if err != nil {
			ctx.GetLogger().Error("integrations: failed to resolve integration id for authorization",
				"error", err, "integration_config_name", target.IntegrationConfigName)
			return false
		}
		if integrationId == "" || !sc.HasIntegrationScopedPermission(integrationId, module, "Write") {
			return false
		}
	}
	// A provider grant covers the integration's own row, not which accounts
	// create_config links or sets defaults for — needs its own account access.
	// create_config fully replaces the entry's links (integration_config.go
	// ~705), so only the accounts actually added or removed need checking —
	// an edit resending an unchanged account must not require access to it.
	accountIds := target.AccountIds
	if actionName == "integrations_create_config" && target.IntegrationId != "" {
		linked, err := listLinkedCloudAccountIDsByIntegrationID(ctx, target.IntegrationId)
		if err != nil {
			ctx.GetLogger().Error("integrations: failed to list linked accounts for authorization",
				"error", err, "integration_id", target.IntegrationId)
			return false
		}
		accountIds = symmetricDifference(target.AccountIds, linked)
		// create_config also writes a per-account default flag for every
		// account in AccountIds regardless of link changes, so an unchanged
		// link whose flag changes still needs its own access check.
		changing, err := accountsWithChangingDefaultFlag(ctx, target.IntegrationId, target.DefaultFlags, target.AccountIds)
		if err != nil {
			ctx.GetLogger().Error("integrations: failed to resolve changing default-provider flags for authorization",
				"error", err, "integration_id", target.IntegrationId)
			return false
		}
		accountIds = append(accountIds, changing...)
	}
	for _, accountId := range accountIds {
		// CanReadAccountData(accountId, "accounts"): a provider/entry grant may
		// still link an account the holder can merely see (built-in read access,
		// or a scoped accounts:Read grant) — matches the Restricted-chip rule in
		// app/src/lib/auth.tsx (hasAccountsReadGrantOnAccount).
		if !sc.HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
			!sc.HasScopedPermission(accountId, "integrations", "Write") &&
			!sc.CanReadAccountData(accountId, "accounts") {
			return false
		}
	}
	if actionName != "integrations_create_config" || target.IntegrationId == "" {
		return true
	}
	stored, err := getStoredIntegrationType(ctx, target.IntegrationId)
	if err != nil {
		ctx.GetLogger().Error("integrations: failed to look up integration type for authorization",
			"error", err, "integration_id", target.IntegrationId)
		return false
	}
	return strings.EqualFold(stored, integrationType)
}

// symmetricDifference returns the ids present in exactly one of a and b.
func symmetricDifference(a, b []string) []string {
	inA := map[string]bool{}
	inB := map[string]bool{}
	for _, id := range a {
		inA[id] = true
	}
	for _, id := range b {
		inB[id] = true
	}
	var diff []string
	for _, id := range a {
		if !inB[id] {
			diff = append(diff, id)
		}
	}
	for _, id := range b {
		if !inA[id] {
			diff = append(diff, id)
		}
	}
	return diff
}

// accountsWithChangingDefaultFlag returns the ids in allowed whose stored
// default-flag value would actually change. Mirrors CreateIntegrationConfig's
// value resolution (integration_config.go ~912-929): a flag's Value is a
// literal "true"/"false" for every id in allowed, or a per-account JSON map.
func accountsWithChangingDefaultFlag(ctx *security.RequestContext, integrationId string, flags []core.IntegrationConfigValue, allowed []string) ([]string, error) {
	if len(flags) == 0 || len(allowed) == 0 {
		return nil, nil
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		allowedSet[id] = true
	}
	changed := map[string]bool{}
	for _, flag := range flags {
		wanted := map[string]bool{}
		var perAccount map[string]string
		if err := common.UnmarshalJson([]byte(flag.Value), &perAccount); err == nil {
			for accountId, v := range perAccount {
				if allowedSet[accountId] {
					wanted[accountId] = v == "true"
				}
			}
		} else {
			for accountId := range allowedSet {
				wanted[accountId] = flag.Value == "true"
			}
		}
		for accountId, want := range wanted {
			if changed[accountId] {
				continue
			}
			current, err := getAccountDefaultFlag(ctx, integrationId, accountId, flag.Name)
			if err != nil {
				return nil, err
			}
			if current != want {
				changed[accountId] = true
			}
		}
	}
	ids := make([]string, 0, len(changed))
	for accountId := range changed {
		ids = append(ids, accountId)
	}
	return ids, nil
}

// resolveTargetIntegrationId returns the id of the integration row actionName
// targets, for checking an integration-scoped grant against it. create_config
// carries the id directly when updating an existing row, and names none when
// inserting a new one (handled by the caller: only a tenant-wide grant
// authorizes that case). delete_config and update_status identify the row by
// type, name and source instead, so it is looked up the same way
// DeleteIntegrationConfig/UpdateIntegrationConfigStatus find it.
func resolveTargetIntegrationId(ctx *security.RequestContext, actionName string, target integrationActionTarget, integrationType string) (string, error) {
	if target.IntegrationId != "" {
		// Lowercased so the HasIntegrationScopedPermission map lookup — keyed
		// by what the DB returned — matches regardless of how the caller cased
		// the id, same convention integrationType already follows above.
		return strings.ToLower(target.IntegrationId), nil
	}
	if actionName == "integrations_create_config" {
		return "", nil
	}
	return getIntegrationIdByConfig(ctx, integrationType, target.IntegrationConfigName, target.Source)
}

// canManageWorkflowWebhook applies runbook-server's workflow-write rule to every
// account the webhook is or will be linked to.
//   - create: no integration_id. A create whose name already exists is promoted
//     to an update of that row by core.CreateIntegrationConfig, which also
//     unlinks every account the request does not name — so the accounts the row
//     is linked to now must pass as well as the ones the request names.
//   - delete: the row is found by type, name and source, so it cannot reach
//     another type; the accounts are the ones it is linked to now. Only a row
//     with no links falls back to the accounts the request names.
//
// The source lookup defaults to "user", as the handlers do.
func canManageWorkflowWebhook(ctx *security.RequestContext, actionName string, target integrationActionTarget) bool {
	source := target.Source
	if source == "" {
		source = "user"
	}
	linked, err := listWorkflowWebhookAccountIDs(ctx, target.IntegrationConfigName, source)
	if err != nil {
		ctx.GetLogger().Error("integrations: failed to list workflow webhook accounts for authorization",
			"error", err, "integration_config_name", target.IntegrationConfigName)
		return false
	}

	var accountIds []string
	var access security.SecurityAccessType
	switch actionName {
	case "integrations_create_config":
		if target.IntegrationId != "" || len(target.AccountIds) == 0 {
			return false
		}
		accountIds, access = append(slices.Clone(target.AccountIds), linked...), security.SecurityAccessTypeCreate
	case "integrations_delete_config":
		accountIds, access = linked, security.SecurityAccessTypeDelete
		if len(accountIds) == 0 {
			accountIds = target.AccountIds
		}
	default:
		return false
	}
	if len(accountIds) == 0 {
		return false
	}
	sc := ctx.GetSecurityContext()
	for _, accountId := range accountIds {
		if !sc.HasAccountAccess(accountId, access) && !sc.HasScopedPermission(accountId, "workflows", "Write") {
			return false
		}
	}
	return true
}
