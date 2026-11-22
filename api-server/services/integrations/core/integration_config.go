package core

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/query"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"slices"
	"strings"
	"sync"
	"time"

	"nudgebee/services/internal/database"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

const integrationCacheTTL = 10 * time.Minute

// integrationByTypeCache caches GetIntegrationByType results per account+type
// with a TTL to avoid repeated DB lookups.
var integrationByTypeCache = struct {
	sync.RWMutex
	entries map[string]integrationCacheEntry
}{entries: make(map[string]integrationCacheEntry)}

type integrationCacheEntry struct {
	value     *IntegrationDto
	expiresAt time.Time
}

// InvalidateIntegrationCache clears all integration lookup caches.
// Call this after any integration create/update/delete operation.
func InvalidateIntegrationCache() {
	integrationByTypeCache.Lock()
	integrationByTypeCache.entries = make(map[string]integrationCacheEntry)
	integrationByTypeCache.Unlock()
	query.InvalidateTraceIntegrationCache()
}

func init() {
	common.OnReplicaBroadcast(common.ChangeIntegration, common.ReplicaHandler{
		OnKeys: dropIntegrationCacheForAccounts,
		OnAll: func() {
			integrationByTypeCache.Lock()
			defer integrationByTypeCache.Unlock()
			integrationByTypeCache.entries = make(map[string]integrationCacheEntry)
		},
	})
}

// dropIntegrationCacheForAccounts drops the accounts' cached integrations on
// this replica; the cache is keyed account:type:tenant.
func dropIntegrationCacheForAccounts(accountIds []string) {
	integrationByTypeCache.Lock()
	defer integrationByTypeCache.Unlock()
	for key := range integrationByTypeCache.entries {
		for _, accountId := range accountIds {
			if strings.HasPrefix(key, accountId+":") {
				delete(integrationByTypeCache.entries, key)
				break
			}
		}
	}
}

type IntegrationStatus string

const (
	IntegrationStatusEnabled  IntegrationStatus = "enabled"
	IntegrationStatusDisabled IntegrationStatus = "disabled"
	IntegrationStatusDraft    IntegrationStatus = "draft"
	IntegrationStatusError    IntegrationStatus = "error"
)

const (
	DefaultTraceProvider   = "default_traces_provider"
	DefaultLogProvider     = "default_log_provider"
	DefaultMetricsProvider = "default_metrics_provider"
	// DefaultLLMProvider marks which LLM integration an account resolves to
	// when several are enabled. Like the other default_* flags it lives on the
	// integrations_cloud_accounts link row. The same name also has one
	// integration_config_values row per LLM integration recording whether it is
	// the tenant's default provider (see applyLLMTenantDefault); llm-server
	// reads that map by key only, so the row never reaches a credential.
	DefaultLLMProvider    = "default_llm_provider"
	AccountId             = "account_id"
	IntegrationConfigName = "integration_config_name"
	// IntegrationID is added to the validation-only view on an update (never
	// persisted), so ValidateConfig can recognise a reference to the row itself.
	IntegrationID = "integration_id"
	AuthType      = "auth_type"

	// IntegrationConfigRCAWritebackEnabled is the per-tenant toggle that opts a
	// ticketing integration (e.g. ZenDuty) into posting NudgeBee RCA analysis
	// back onto the source incident. Declared here (rather than in the providers
	// or the event package) so the write side (ConfigSchema) and the read side
	// (event.loadRCAWritebackConfig) share one constant and cannot drift.
	IntegrationConfigRCAWritebackEnabled = "rca_writeback_enabled"
)

type IntegrationDto struct {
	Id      string                   `json:"id"`
	Name    string                   `json:"name"`
	Configs []IntegrationConfigValue `json:"configs"`
	Tags    map[string]any           `json:"tags"`
	Schema  IntegrationSchema        `json:"schema"`
	Source  string                   `json:"source"`
	Type    string                   `json:"type"`
}

// isTenantScoped reports whether an integration needs NO cloud-account mapping — either
// its category is tenant-scoped (ticketing/messaging) or it opts into
// TenantScopedIntegration (e.g. llm_gateway). Integrations that implement neither are
// account-scoped (the default), so existing types are unaffected.
func isTenantScoped(integration Integration) bool {
	if integration.Category().IsTenantScoped() {
		return true
	}
	if ts, ok := integration.(TenantScopedIntegration); ok {
		return ts.TenantScoped()
	}
	return false
}

// accountRequiredForConnectionTest reports whether a connection test needs an
// account. An LLM config saved with no accounts serves the whole organisation.
func accountRequiredForConnectionTest(integration Integration, integrationType string) bool {
	return !isTenantScoped(integration) && integrationType != "llm"
}

func CreateIntegrationConfig(
	ctx *security.RequestContext,
	integrationId string,
	intgerationType string,
	integrationConfigName string,
	integrationConfigValues []IntegrationConfigValue,
	tags map[string]any,
	accountIds []string,
	skipValidation bool,
	source string,
) (IntegrationDto, error) {
	if intgerationType == "" {
		return IntegrationDto{}, errors.New("integrations: integrationName is required")
	}

	// A name of only spaces saves as a blank name nothing can reference (#42404).
	if strings.TrimSpace(integrationConfigName) == "" {
		return IntegrationDto{}, errors.New("integrations: integrationConfig.name is required")
	}

	isUpdate := integrationId != ""

	// An update is validated as the saved row's own type and source, never as one
	// the caller names: another type's schema could check the same field less strictly.
	var savedType, savedSource string
	if isUpdate {
		var kindErr error
		savedType, savedSource, kindErr = savedIntegrationKind(ctx, integrationId)
		if kindErr != nil {
			return IntegrationDto{}, kindErr
		}
		if source == "" {
			source = savedSource
		}
	}

	integration, found := GetIntegrationBySource(intgerationType, source)
	if !found {
		return IntegrationDto{}, errors.New("integrations: integration not found")
	}
	if isUpdate && !matchesSavedKind(integration.Name(), source, savedType, savedSource) {
		return IntegrationDto{}, fmt.Errorf("integrations: this integration is saved as %s and cannot be updated as %s", savedType, integration.Name())
	}

	// The LLM default ticks ride in the config values; take them out before the
	// schema check, which rejects names it does not know.
	var llm LLMSaveOptions
	var llmExplicit bool
	if intgerationType == llmIntegrationType {
		llm, llmExplicit, integrationConfigValues = resolveLLMSaveOptions(integrationConfigValues)
	}

	// A cloud-account mapping is required unless the integration is tenant-scoped — either
	// by category (ticketing, messaging) or by opting into TenantScopedIntegration (e.g.
	// llm_gateway, which resolves credentials per-tenant and has no account concept).
	// An LLM integration with no accounts is tenant-wide: every account can pick it.
	if !isTenantScoped(integration) && len(accountIds) == 0 && intgerationType != llmIntegrationType {
		return IntegrationDto{}, errors.New("integrations: accountId is required")
	}

	// vm_agent requires exactly one account — validate before any DB writes
	if intgerationType == "vm_agent" && len(accountIds) != 1 {
		return IntegrationDto{}, errors.New("integrations: vm_agent requires exactly one account")
	}

	// Secrets the user left masked arrive flagged is_encrypted; swap in the saved
	// values before anything reads the slice. Runs even with skipValidation, which
	// would otherwise store the client's ciphertext as-is.
	integrationConfigValues, err := ResolveKeptSecrets(ctx, integrationId, integrationConfigValues)
	if err != nil {
		return IntegrationDto{}, err
	}

	integrationConfigSchema := integration.ConfigSchema()

	// Auto-allow account_mapping on all incident webhook integrations. Mapping is
	// applied centrally in integration_webhook.go, so every webhook supports it
	// without each ConfigSchema having to declare it.
	if integration.Category() == IntegrationCategoryIncidentWebhook {
		// Every ConfigSchema() today returns a freshly-allocated Properties map, but
		// that "returns a private copy" contract is implicit and unenforced. Mutating
		// the returned map in place would corrupt a shared global — and trigger a fatal
		// "concurrent map writes" panic under concurrent requests — the day an integration
		// returns a cached/static schema. Clone before injecting so this site is safe
		// regardless of how any ConfigSchema is implemented. (range over a nil map is a
		// no-op, so this also covers the previously nil-checked empty case.)
		cloned := make(map[string]IntegrationSchemaProperty, len(integrationConfigSchema.Properties)+2)
		for k, v := range integrationConfigSchema.Properties {
			cloned[k] = v
		}
		integrationConfigSchema.Properties = cloned
		if _, exists := integrationConfigSchema.Properties["account_mapping"]; !exists {
			integrationConfigSchema.Properties["account_mapping"] = IntegrationSchemaProperty{
				Type:        ToolSchemaTypeString,
				Description: "JSON mapping of labels to account IDs",
				Default:     "",
				Hidden:      true,
			}
		}
		// Auto-allow per-source webhook_label_mapping. Like account_mapping, it is
		// applied centrally in integration_webhook.go (applyConfiguredLabelMappings),
		// so every incident webhook accepts it without each ConfigSchema declaring
		// it. Stored as a JSON string: {"subject_name_labels":[...],
		// "namespace_labels":[...], "severity_labels":[...]} where each entry is a
		// label key, a "key|regex" capture, or a gonja template over labels.
		if _, exists := integrationConfigSchema.Properties["webhook_label_mapping"]; !exists {
			integrationConfigSchema.Properties["webhook_label_mapping"] = IntegrationSchemaProperty{
				Type:        ToolSchemaTypeString,
				Description: "JSON mapping of payload labels to subject name / namespace / severity",
				Default:     "",
				Hidden:      true,
			}
		}
	}

	integrationConfigSchema = injectSharedLogConfigProperties(integrationConfigSchema, integration.Category())

	// Shape-validate the label-mapping blobs before they reach the schema check below.
	// Deliberately lenient, mirroring the index_account_mapping contract: only the
	// array shape and a non-empty accountId are enforced, because an unknown account
	// or a blank field name simply contributes nothing at resolution time.
	for _, name := range []string{LogLabelMappingsConfigName, TraceLabelMappingsConfigName} {
		if err := validateLabelMappings(integrationConfigValues, name); err != nil {
			return IntegrationDto{}, err
		}
	}

	// Inject schema defaults that the frontend doesn't send (e.g. hidden
	// connection_mode=vm_agent).  Without this, proxy routing breaks for
	// user-created integrations.
	var storedNames map[string]bool
	var storedValues []IntegrationConfigValue
	if isUpdate {
		storedValues, err = storedConfigValues(ctx, integrationId)
		if err != nil {
			return IntegrationDto{}, err
		}
		storedNames = make(map[string]bool, len(storedValues))
		for _, row := range storedValues {
			storedNames[row.Name] = true
		}
	}

	// skip_validation is the client's hint, not its decision: a create always
	// validates, and an update validates whenever it changes a testable field.
	// Decided before defaults are injected, so only what the caller sent counts.
	// An overridden skip usually comes with a partial payload, so it is validated
	// against the saved values with the sent ones laid over them.
	validateMerged := false
	if skipValidation && (!isUpdate || testableFieldChanged(integrationConfigSchema, integrationConfigValues, storedValues)) {
		skipValidation = false
		validateMerged = isUpdate
	}

	integrationConfigValues = applySchemaDefaults(integration, integrationConfigValues, storedNames)

	// The sealed forager datasource is rebuilt from the stored credentials on
	// every save; a client cannot set it, and a UI that round-trips it must not
	// fail the schema check below.
	integrationConfigValues = dropServerOwnedConfig(integrationConfigValues)

	// validate config field names against schema
	// (index-based loop so the TrimSpace persists to the slice — downstream code
	// like IsProxyIntegration relies on normalized names/values)
	integrationConfigFields := []string{}
	for i := range integrationConfigValues {
		integrationConfigValues[i].Name = strings.TrimSpace(integrationConfigValues[i].Name)
		integrationConfigValues[i].Value = strings.TrimSpace(integrationConfigValues[i].Value)
		name := integrationConfigValues[i].Name
		if name == "" {
			return IntegrationDto{}, errors.New("integrations: integration config value name is required")
		}
		if _, ok := integrationConfigSchema.Properties[name]; !ok {
			// Integrations can opt into accepting dynamic keys that aren't enumerated
			// in their static schema — used by LLM to allow per-agent override keys
			// (llm_provider_<agent>, llm_model_name_<agent>, llm_tier_*) without
			// hard-coding every agent name in Go (the agent list lives in llm-server
			// and is fetched dynamically by the UI from ai_list_agents).
			if dyn, isDyn := integration.(interface{ AllowsDynamicKey(string) bool }); isDyn && dyn.AllowsDynamicKey(name) {
				// accepted
			} else {
				return IntegrationDto{}, fmt.Errorf("integrations: integration config (%s) not found in schema", name)
			}
		}
		integrationConfigFields = append(integrationConfigFields, name)
	}

	// Auto-inject token config for webhook integrations if schema defines "token" but caller didn't provide it
	if _, hasToken := integrationConfigSchema.Properties["token"]; hasToken {
		tokenFound := false
		for _, v := range integrationConfigValues {
			if v.Name == "token" {
				tokenFound = true
				break
			}
		}
		if !tokenFound {
			integrationConfigValues = append(integrationConfigValues, IntegrationConfigValue{Name: "token", Value: ""})
			integrationConfigFields = append(integrationConfigFields, "token")
		}
	}

	// Proxy integrations (always-proxy types like http_proxy/mongodb_proxy/kafka_proxy,
	// and dual-mode types like postgresql/mysql/redis/ssh when connection_mode=vm_agent)
	// represent a distinct backend each, addressed by name through the relay.
	// Consumed below by the proxy-connectivity test (which IS config-aware — only
	// vm_agent-mode dual rows need a live connectivity probe to the forager).
	isProxy := IsProxyIntegration(intgerationType, integrationConfigValues)

	// Check if an integration of the same type already exists for any of the given accounts.
	// Skip for vm_agent, workflow_webhook, and proxy integrations (which includes
	// mcp via `dualModeProxyMapping`) — multiple per account are legitimate.
	//
	// All dual-mode types are skipped via `IsProxyIntegrationType` (type-only),
	// regardless of `connection_mode`. This brings the create-path in line with
	// the enable-path below (`integration_config.go:~1500`), which has always
	// used the type-only check. Rationale:
	//
	//   - SSH: distinct targets need distinct keys; the post-#31532 per-call
	//     `host_name` override handles ephemeral hosts that share a key but not
	//     cases where each target has its own credential.
	//   - postgres / mysql / clickhouse / mssql / oracle / redis: distinct
	//     databases need distinct integrations even when they live on the same
	//     account; the integration is addressed by name at execute time via
	//     `IdentifyConfig` (llm-server/tools/) and each action injects its
	//     own `k8s_secret` via `injectK8sSecret` (relay-server/workspace.go),
	//     so multiple per account work end-to-end.
	//   - llm: an account may keep several credentials and pick one per
	//     request; which one serves an unpinned request is decided by the
	//     `default_llm_provider` flag on the account link row rather than by
	//     there being only one. llm-server resolves that flag explicitly and
	//     falls back to ENV when no single config is marked, so more than one
	//     per account is unambiguous.
	//
	// (`isProxy` is kept above because it's still consumed by the proxy-
	// connectivity test path further down — that path IS config-aware.)
	if len(accountIds) > 0 &&
		intgerationType != "vm_agent" &&
		intgerationType != "workflow_webhook" &&
		intgerationType != "llm" &&
		!IsProxyIntegrationType(intgerationType) {
		// Defense-in-depth: refuse the check (and therefore the save) if the
		// request has no tenant. The duplicate SELECT below filters by
		// `i.tenant_id = ?` — without a tenant filter the match could span
		// tenants for the same type, which is both wrong and a cross-tenant
		// leak. Mirrors the matching guard in the enable-path below.
		if ctx.GetSecurityContext().GetTenantId() == "" {
			return IntegrationDto{}, errors.New("integrations: tenant ID is required to save an integration")
		}
		dbmsCheck, dbErr := database.GetDatabaseManager(database.Metastore)
		if dbErr != nil {
			return IntegrationDto{}, dbErr
		}
		effectiveSource := source
		if effectiveSource == "" {
			effectiveSource = "user"
		}
		// Exclude the row being updated by id (not name) — otherwise renames of
		// single-instance types fail the check against their own old name.
		excludeId := integrationId
		if excludeId == "" {
			excludeId = "00000000-0000-0000-0000-000000000000"
		}
		// Disabled rows are treated as soft-removed for the duplicate check —
		// the read paths in this file already filter `status != 'disabled'`
		// (see the resolver queries below), so a disabled integration doesn't
		// participate in resolution. Counting it here would block the operator
		// from adding a replacement after they intentionally disabled the
		// previous one, which is the documented disable-then-replace flow.
		checkQuery, checkArgs, buildErr := sqlx.In(`
			SELECT ca.account_name, i.name
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
			JOIN cloud_accounts ca ON ca.id = ica.cloud_account_id
			WHERE i.type = ?
			  AND i.tenant_id = ?
			  AND i.source = ?
			  AND ca.tenant = ?
			  AND ica.cloud_account_id IN (?)
			  AND i.id::text != ?
			  AND i.status != 'disabled'
			LIMIT 1
		`, intgerationType, ctx.GetSecurityContext().GetTenantId(), effectiveSource,
			ctx.GetSecurityContext().GetTenantId(), accountIds, excludeId)
		if buildErr != nil {
			return IntegrationDto{}, fmt.Errorf("failed to build duplicate check query: %w", buildErr)
		}
		checkQuery = dbmsCheck.Db.Rebind(checkQuery)
		var existingAccountName, existingIntegrationName string
		scanErr := dbmsCheck.Db.QueryRow(checkQuery, checkArgs...).Scan(&existingAccountName, &existingIntegrationName)
		if scanErr == nil {
			return IntegrationDto{}, fmt.Errorf("account '%s' already has a '%s' integration ('%s'); only one '%s' integration per account is supported — edit the existing one or remove it before adding another", existingAccountName, intgerationType, existingIntegrationName, intgerationType)
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return IntegrationDto{}, fmt.Errorf("failed to check for existing integration: %w", scanErr)
		}
	}

	// Not skippable: skipValidation must not let this path link Nudgebee's GitHub App.
	// Runs on the trimmed values with schema defaults applied, as they will be saved.
	if err := refuseUnverifiedGithubAppLink(ctx, integration.Name(), integrationId, integrationConfigValues); err != nil {
		return IntegrationDto{}, err
	}

	// validate required config fields (skip when skipValidation is true,
	// e.g. agent-managed integrations toggling default provider)
	requiredCheckFields := slices.Clone(integrationConfigFields)
	if validateMerged {
		for name := range storedNames {
			requiredCheckFields = append(requiredCheckFields, name)
		}
	}
	if !skipValidation && len(integrationConfigSchema.Required) > 0 {
		for _, r := range integrationConfigSchema.Required {
			found := false
			for _, f := range requiredCheckFields {
				if r == f {
					found = true
					break
				}
			}
			if !found {
				return IntegrationDto{}, fmt.Errorf("integrations: field %s is required", r)
			}
		}
	}

	// validate configs for each account (skip if skipValidation is true)
	if !skipValidation {
		// For ticketing integrations (tenant-level), validate without account context
		accountsToValidate := accountIds
		if len(accountIds) == 0 {
			accountsToValidate = []string{""} // Single validation without account ID
		}

		for _, accId := range accountsToValidate {
			for integrationconfig := range integrationConfigValues {
				integrationConfigValues[integrationconfig].Value = strings.TrimSpace(integrationConfigValues[integrationconfig].Value)
			}
			// Canonicalise user input before validation so both ValidateConfig and
			// the save loop below see the stored form (the loop persists this slice).
			if normalizer, ok := integration.(ConfigNormalizer); ok {
				if err := normalizer.NormalizeConfig(ctx.GetSecurityContext(), integrationConfigValues); err != nil {
					return IntegrationDto{}, err
				}
			}
			// For LLM updates with omit-to-keep semantics: the UI omits secret
			// fields the user didn't retype, so RequiredWhen validation would
			// fail spuriously even when the stored value satisfies the contract.
			// Augment the validation-only view with stored secrets that aren't
			// in the payload. The save loop further down still skips upsert for
			// these (preserving the stored row), so this only affects what
			// ValidateConfig sees.
			configForValidation := integrationConfigValues
			if validateMerged {
				configForValidation = overlayOnStored(storedValues, integrationConfigValues)
			} else if isUpdate && intgerationType == "llm" {
				configForValidation = augmentLLMConfigWithStoredSecrets(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), integrationId, integrationConfigValues)
			}
			// integration_config_name is stored on integrations.name and intentionally
			// omitted from integration_config_values. Add it back only for validation so
			// integrations can identify the row being edited without duplicating metadata.
			configForValidation = append(slices.Clone(configForValidation), IntegrationConfigValue{
				Name:  IntegrationConfigName,
				Value: integrationConfigName,
			})
			if isUpdate {
				configForValidation = append(configForValidation, IntegrationConfigValue{Name: IntegrationID, Value: integrationId})
			}
			validationErrors := integration.ValidateConfig(ctx.GetSecurityContext(), configForValidation, accId)
			if len(validationErrors) > 0 {
				return IntegrationDto{}, validationErrors[0]
			}
		}
	}

	// A forager-auth integration in vm_agent mode is saved only when every
	// linked account has the one forager its sealed credentials go to — even
	// when the client asked to skip validation, since without it nothing can
	// be sealed. The sealing view is the sent values over the stored ones, so
	// an update that omits a secret it is not changing still seals it.
	// v1 serves HTTP datasources through one forager per account (replicas of
	// that forager are fine): a second proxy agent is refused while the account
	// has any, so their credentials never split across two agents.
	if intgerationType == "vm_agent" && integrationId == "" {
		for _, accId := range accountIds {
			if blockErr := refuseSecondForager(accId); blockErr != nil {
				return IntegrationDto{}, blockErr
			}
		}
	}

	if refErr := refuseUnrestrictedSecretRef(intgerationType, integrationId, isUpdate, storedValues, integrationConfigValues, accountIds); refErr != nil {
		return IntegrationDto{}, refErr
	}

	foragerSealed := IsForagerAuthType(intgerationType) && IsProxyIntegration(intgerationType, integrationConfigValues)
	foragerSealValues := integrationConfigValues
	if foragerSealed {
		if isUpdate {
			foragerSealValues = overlayOnStored(storedValues, integrationConfigValues)
		}
		for _, accId := range accountIds {
			if _, gateErr := foragerForAccount(accId); gateErr != nil {
				return IntegrationDto{}, gateErr
			}
		}
	}

	// For proxy integrations, test actual connectivity via the proxy agent before saving
	if !skipValidation && IsProxyIntegration(intgerationType, integrationConfigValues) {
		for _, accId := range accountIds {
			dsConfig, buildErr := BuildTestDatasourceConfig(intgerationType, accId, foragerSealValues)
			if buildErr != nil {
				return IntegrationDto{}, fmt.Errorf("failed to build datasource config for testing: %w", buildErr)
			}
			if testErr := relay.TestProxyDatasourceConfig(accId, dsConfig); testErr != nil {
				return IntegrationDto{}, fmt.Errorf("connection test failed: %w", testErr)
			}
		}
	}

	// save configs && values
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("integrations: failed to get database manager", "error", err)
		return IntegrationDto{}, err
	}

	labels := map[string]any{}
	if tags != nil {
		labels = tags
	}
	labelsJson, err := common.MarshalJson(labels)
	if err != nil {
		return IntegrationDto{}, err
	}

	if source == "" {
		source = "user"
	}

	// Read before the transaction so no HTTP call runs while the LLM lock is held.
	llmEnv := intgerationType == llmIntegrationType && LLMEnvConfigured(ctx.GetContext())

	// One transaction covers every write of the save — the integrations row,
	// account links, config values and default-provider flags — so a failure
	// part-way leaves the pre-save state intact. SELECT ... FOR UPDATE locks any
	// existing row with the same name, preventing concurrent requests from both
	// passing the check and creating duplicates.
	tx, txErr := dbms.BeginTx()
	if txErr != nil {
		return IntegrationDto{}, fmt.Errorf("failed to begin transaction: %w", txErr)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := audit.SetTxAuditContext(tx, ctx); err != nil {
		return IntegrationDto{}, fmt.Errorf("integrations: %w", err)
	}

	if intgerationType == llmIntegrationType {
		change := LLMDefaultsChange{Op: "save", IntegrationId: integrationId, AccountIds: accountIds,
			TenantDefault: llm.TenantDefault, AccountDefault: llm.AccountDefault}
		if err := enforceLLMChange(ctx, tx, change, llmEnv); err != nil {
			return IntegrationDto{}, err
		}
	}

	// Check integration_config_name uniqueness per (tenant, source, type).
	// FOR UPDATE locks the row so a concurrent request cannot bypass this check.
	var conflictingId string
	nameCheckErr := tx.QueryRow(`
		SELECT id::text FROM integrations
		WHERE name = $1 AND tenant_id = $2 AND source = $3 AND type = $4
		FOR UPDATE
	`, integrationConfigName, ctx.GetSecurityContext().GetTenantId(), source, integration.Name()).Scan(&conflictingId)
	if nameCheckErr == nil {
		if !isUpdate {
			// Incident-webhook integrations are inherently idempotent — the config row
			// stores a tenant-scoped token and a set of account mappings, both of which
			// the upsert path handles correctly. A caller that lost track of an
			// existing row (stale UI state, orphaned mappings, partial onboarding)
			// should not be punished with a fatal duplicate-name error. Promote the
			// create to an update against the conflicting row in the same tenant.
			if integration.Category() == IntegrationCategoryIncidentWebhook {
				integrationId = conflictingId
				isUpdate = true
			} else {
				return IntegrationDto{}, fmt.Errorf("integration config name '%s' already exists for this integration type", integrationConfigName)
			}
		} else if conflictingId != integrationId {
			return IntegrationDto{}, fmt.Errorf("integration config name '%s' already exists for this integration type", integrationConfigName)
		}
	} else if !errors.Is(nameCheckErr, sql.ErrNoRows) {
		return IntegrationDto{}, fmt.Errorf("failed to check integration name uniqueness: %w", nameCheckErr)
	}

	// Remove existing account mappings for integrations of the same type
	// so the new integration can take over those accounts.
	// Skip for vm_agent, workflow_webhook, mcp, rabbitmq, llm, and proxy integrations — multiple per
	// account are legitimate (each represents a distinct backend), so existing mappings must not be
	// detached. rabbitmq is k8s-secret-only (isProxy stays false) yet multiple-per-account like
	// mcp-direct, so it must be listed explicitly here. Reuses isProxy from above.
	//
	// llm belongs here for the same reason it is skipped by the duplicate checks
	// on create and enable: an account may hold several credentials and choose
	// between them per request. This take-over is the second half of the old
	// one-per-account rule — without it listed, adding a config silently
	// detaches every sibling config from the account, which is data loss the
	// operator never asked for and cannot see.
	if len(accountIds) > 0 && intgerationType != "vm_agent" && intgerationType != "workflow_webhook" && intgerationType != "mcp" && intgerationType != "rabbitmq" && intgerationType != "llm" && !isProxy {
		effectiveSource := source
		if effectiveSource == "" {
			effectiveSource = "user"
		}
		// Exclude the row being updated by id (not name), so a rename of a
		// single-instance integration does not detach its own account mapping.
		excludeId := integrationId
		if excludeId == "" {
			excludeId = "00000000-0000-0000-0000-000000000000"
		}
		// Siblings in vm_agent mode are separate forager datasources, not the
		// account's provider, so a non-proxy save of the same type must not
		// take them over: without the account link the relay stops pushing
		// them and the forager drops the datasource.
		deleteQuery, deleteArgs, buildErr := sqlx.In(`
			DELETE FROM integrations_cloud_accounts
			WHERE integration_id IN (
				SELECT i.id FROM integrations i
				WHERE i.type = ?
				  AND i.tenant_id = ?
				  AND i.source = ?
				  AND i.id::text != ?
				  AND NOT EXISTS (
					SELECT 1 FROM integration_config_values v
					WHERE v.integration_id = i.id
					  AND v.name = 'connection_mode'
					  AND v.value = 'vm_agent'
				  )
			)
			AND cloud_account_id IN (?)
		`, intgerationType, ctx.GetSecurityContext().GetTenantId(), effectiveSource,
			excludeId, accountIds)
		if buildErr != nil {
			return IntegrationDto{}, fmt.Errorf("failed to build duplicate cleanup query: %w", buildErr)
		}
		deleteQuery = dbms.Db.Rebind(deleteQuery)
		if _, execErr := tx.Exec(deleteQuery, deleteArgs...); execErr != nil {
			return IntegrationDto{}, fmt.Errorf("failed to clean up existing account mappings: %w", execErr)
		}
		defer InvalidateIntegrationCache()
	}

	var configId string
	var isNewIntegration bool

	if isUpdate {
		// Verify the integration exists and belongs to this tenant
		var existingCount int
		if chkErr := tx.QueryRow(`
			SELECT COUNT(*) FROM integrations WHERE id = $1 AND tenant_id = $2
		`, integrationId, ctx.GetSecurityContext().GetTenantId()).Scan(&existingCount); chkErr != nil || existingCount == 0 {
			return IntegrationDto{}, errors.New("integrations: integration not found or access denied")
		}

		// A changed config value resets the MCP health verdict in the
		// database (integration_config_values trigger, V1025, #40994).
		_, err = tx.Exec(`
			UPDATE integrations
			SET name = $1, labels = $2, updated_at = $3, updated_by = $4
			WHERE id = $5 AND tenant_id = $6`,
			integrationConfigName,
			string(labelsJson),
			time.Now(),
			ctx.GetSecurityContext().GetUserId(),
			integrationId,
			ctx.GetSecurityContext().GetTenantId(),
		)
		if err != nil {
			return IntegrationDto{}, fmt.Errorf("failed to update integration: %w", err)
		}
		configId = integrationId
		isNewIntegration = false
	} else {
		newId := uuid.NewString()
		// QueryRow, not Query: an unclosed Rows would hold the transaction's
		// connection and fail every later statement in this same tx.
		err := tx.QueryRow(`
			INSERT INTO integrations(id, tenant_id, type, source, name, status, created_at, updated_at, created_by, updated_by, labels)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			RETURNING id::text`,
			newId,
			ctx.GetSecurityContext().GetTenantId(),
			integration.Name(),
			source,
			integrationConfigName,
			IntegrationStatusEnabled,
			time.Now(),
			time.Now(),
			ctx.GetSecurityContext().GetUserId(),
			ctx.GetSecurityContext().GetUserId(),
			string(labelsJson),
		).Scan(&configId)
		if err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				return IntegrationDto{}, fmt.Errorf("integration config name '%s' already exists for this integration type", integrationConfigName)
			}
			return IntegrationDto{}, fmt.Errorf("failed to create integration: %w", err)
		}
		isNewIntegration = true
	}

	if len(accountIds) > 0 {
		query, args, err := sqlx.In(`
			DELETE FROM integrations_cloud_accounts
			WHERE integration_id = ?
			AND cloud_account_id NOT IN (?)
		`, configId, accountIds)
		if err != nil {
			return IntegrationDto{}, fmt.Errorf("failed to build delete query for cloud_accounts: %w", err)
		}
		query = dbms.Db.Rebind(query)

		_, err = tx.Exec(query, args...)
		if err != nil {
			return IntegrationDto{}, fmt.Errorf("failed to delete stale accounts: %w", err)
		}
	} else if isUpdate && intgerationType == llmIntegrationType {
		// No accounts selected: the LLM integration becomes tenant-wide.
		if _, err = tx.Exec(`DELETE FROM integrations_cloud_accounts WHERE integration_id = $1`, configId); err != nil {
			return IntegrationDto{}, fmt.Errorf("failed to unlink accounts: %w", err)
		}
	}

	// A dual-mode row switched out of vm_agent must still refresh the forager's
	// datasource list, or the forager keeps serving the old datasource and its
	// credentials. Read the stored mode before the values below overwrite it.
	wasProxy := false
	if isUpdate && IsProxyCapableType(intgerationType) {
		var prevMode string
		if modeErr := tx.QueryRow(`
			SELECT value FROM integration_config_values
			WHERE integration_id = $1 AND name = 'connection_mode'
		`, configId).Scan(&prevMode); modeErr != nil && !errors.Is(modeErr, sql.ErrNoRows) {
			return IntegrationDto{}, fmt.Errorf("failed to read previous connection_mode: %w", modeErr)
		}
		wasProxy = IsProxyIntegration(intgerationType, []IntegrationConfigValue{{Name: "connection_mode", Value: prevMode}})
	}

	parameters := []string{DefaultLogProvider, DefaultMetricsProvider, DefaultTraceProvider, DefaultLLMProvider}
	if !isUpdate && intgerationType == "mcp" {
		integrationConfigValues = withMCPWriteByDefault(integrationConfigValues)
	}

	// Seal the forager datasource now that the integration id is known; the
	// loop below stores it with the other values. Leaving vm_agent mode drops
	// it, so nothing sealed outlives the mode it was made for.
	if foragerSealed {
		sealed, sealErr := sealForagerDatasource(intgerationType, configId, foragerSealValues, accountIds)
		if sealErr != nil {
			return IntegrationDto{}, sealErr
		}
		integrationConfigValues = append(integrationConfigValues, IntegrationConfigValue{Name: ForagerDatasourceConfigName, Value: sealed})
	} else if isUpdate && IsForagerAuthType(intgerationType) {
		if _, delErr := tx.Exec(`DELETE FROM integration_config_values WHERE integration_id = $1 AND name = $2`,
			configId, ForagerDatasourceConfigName); delErr != nil {
			return IntegrationDto{}, fmt.Errorf("failed to drop sealed forager datasource: %w", delErr)
		}
	}
	// insert config values
	for i, v := range integrationConfigValues {
		value := v.Value
		// Preserve existing LLM credential rows when the caller sends an
		// empty value for a secret field. UI omit-to-keep semantics: the
		// LLM modal stops sending API key / access key / secret key /
		// session token when the user didn't type a new value (so the
		// stored secret never round-trips through the browser). A caller
		// that nonetheless sends an empty string here would otherwise
		// overwrite the stored ciphertext with "" and silently break the
		// integration. Skipping the upsert entirely keeps the existing
		// row intact with its per-row is_encrypted flag preserved.
		//
		// Scoped to LLM by integration type — other integrations may
		// legitimately use empty-value to clear a field.
		if intgerationType == "llm" && value == "" && isUpdate && IsLLMSecretFieldName(v.Name) {
			continue
		}
		// LLM tier / agent override DELETE: when the modal sends an empty
		// value for a non-secret LLM override key (e.g. user cleared a tier
		// model, or deleted an agent override row), interpret it as
		// "remove this row from the integration". Without this, the stored
		// row stays and the cleared field reappears the next time the
		// integration is loaded. Secrets are handled by the omit-to-keep
		// guard above and never reach here with value="".
		if isUpdate && intgerationType == "llm" && value == "" && isLLMOverrideKeyForDelete(v.Name) {
			if _, delErr := tx.Exec(
				`DELETE FROM integration_config_values WHERE integration_id = $1 AND name = $2`,
				configId, v.Name,
			); delErr != nil {
				return IntegrationDto{}, fmt.Errorf("failed to delete cleared LLM override %s: %w", v.Name, delErr)
			}
			continue
		}
		if value == "" && v.Name == "token" {
			// On update: preserve the existing token instead of regenerating.
			// Webhook integrations expose their token to users (URL with
			// ?token=...) — clobbering it on a partial update (e.g. binding
			// workflow_id to an existing workflow_webhook) silently breaks
			// every external system pointed at that URL.
			if isUpdate {
				var existingToken string
				scanErr := tx.QueryRow(`
					SELECT value FROM integration_config_values
					WHERE integration_id = $1 AND name = 'token'
					LIMIT 1
				`, configId).Scan(&existingToken)
				if scanErr == nil && existingToken != "" {
					integrationConfigValues[i].Value = existingToken
					value = existingToken
				}
			}
		}
		// Same preservation logic for workflow_webhook bindings: the
		// integration form (edit-from-Integrations-tab) doesn't know
		// about workflow_id and never includes it intentionally. If an
		// empty value sneaks through, keep the existing binding so editing
		// the filter_expression doesn't silently unbind the automation.
		if value == "" && v.Name == "workflow_id" && isUpdate {
			var existingWorkflowId string
			scanErr := tx.QueryRow(`
				SELECT value FROM integration_config_values
				WHERE integration_id = $1 AND name = 'workflow_id'
				LIMIT 1
			`, configId).Scan(&existingWorkflowId)
			if scanErr == nil && existingWorkflowId != "" {
				integrationConfigValues[i].Value = existingWorkflowId
				value = existingWorkflowId
			}
		}
		if value == "" && v.Name == "token" {
			randomToken, err := common.GenerateRandomHexString(36)
			if err != nil {
				return IntegrationDto{}, err
			}
			// Existence check only — QueryRow releases the pooled connection as
			// soon as Scan runs, so it needs no defer'd Close (a defer here binds
			// to the whole function, not this loop iteration).
			var dupID string
			dupErr := tx.QueryRow(`
				SELECT integration_id
				FROM integration_config_values
				WHERE value = $1 AND name = 'token'
				LIMIT 1`, randomToken).Scan(&dupID)
			if dupErr == nil {
				return IntegrationDto{}, errors.New("duplicate token found")
			}
			if !errors.Is(dupErr, sql.ErrNoRows) {
				return IntegrationDto{}, dupErr
			}
			integrationConfigValues[i].Value = randomToken
			value = randomToken
		}
		// shouldEncrypt resolves per-field whether the row must land encrypted.
		// The static schema's IsEncrypted flag handles every hardcoded field,
		// but the LLM integration also accepts dynamic per-agent/per-tier
		// secret keys (llm_provider_api_key_<agent>, _access_key_<agent>, etc.)
		// that AllowsDynamicKey lets through without a static schema entry.
		// Those rows must still be encrypted at rest — otherwise the global
		// `llm_provider_api_key` lands encrypted but the per-agent variant
		// lands in plaintext, an asymmetry that defeats encryption-at-rest.
		shouldEncrypt := isSecretConfigField(intgerationType, integrationConfigSchema, v.Name)
		if shouldEncrypt && value != "" && !v.IsEncrypted {
			value, err = common.Encrypt(value)
			if err != nil {
				return IntegrationDto{}, err
			}
		}

		// Skip schema-metadata fields whose source of truth is a dedicated column
		// on the integrations row, not integration_config_values:
		//   - integration_config_name → integrations.name
		// Storing them again here is a duplicate the rest of the code never reads.
		if v.Name == IntegrationConfigName {
			continue
		}

		if !slices.Contains(parameters, v.Name) {
			_, err = tx.Exec(`
			INSERT INTO integration_config_values(
				id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT(integration_id, name)
			DO UPDATE SET value=excluded.value, is_encrypted=excluded.is_encrypted, updated_at=excluded.updated_at, updated_by=excluded.updated_by`,
				uuid.NewString(),
				configId,
				v.Name,
				value,
				shouldEncrypt,
				time.Now(),
				time.Now(),
				ctx.GetSecurityContext().GetUserId(),
				ctx.GetSecurityContext().GetUserId(),
			)
			if err != nil {
				return IntegrationDto{}, fmt.Errorf("failed to insert config value: %w", err)
			}
		}

		// handle default provider flags in integrations_cloud_accounts
		// Allowlist via switch: v.Name -> physical column. Identifiers can't
		// be bound via $N placeholders, so the only safe interpolation source
		// is the closed set of literals enumerated here. Switch is preferred
		// over a map literal so the allowlist allocates nothing per loop
		// iteration.
		var column string
		switch v.Name {
		case DefaultLogProvider:
			column = "default_log_provider"
		case DefaultTraceProvider:
			column = "default_traces_provider"
		case DefaultMetricsProvider:
			column = "default_metrics_provider"
		case DefaultLLMProvider:
			column = "default_llm_provider"
		}
		if column == "default_llm_provider" {
			skipAccountFlags, err := applyLLMTenantDefault(tx, ctx.GetSecurityContext().GetTenantId(), ctx.GetSecurityContext().GetUserId(), configId, value)
			if err != nil {
				return IntegrationDto{}, err
			}
			if skipAccountFlags {
				continue
			}
		}
		if column != "" {

			// Check if value is a per-account JSON map (e.g. {"acc-id-1":"true","acc-id-2":"false"})
			perAccountValues := map[string]string{}
			if err := common.UnmarshalJson([]byte(value), &perAccountValues); err != nil {
				for _, accId := range accountIds {
					perAccountValues[accId] = value
				}
			} else {
				// Filter to only allowed account IDs
				allowedSet := make(map[string]bool, len(accountIds))
				for _, id := range accountIds {
					allowedSet[id] = true
				}
				for k := range perAccountValues {
					if !allowedSet[k] {
						delete(perAccountValues, k)
					}
				}
			}

			if err = restrictDefaultAccounts(tx, integration.Name(), column, perAccountValues); err != nil {
				return IntegrationDto{}, err
			}

			// Sorted, not map order: these row locks are held until COMMIT, so
			// concurrent saves over overlapping accounts must take them in the
			// same order or Postgres deadlocks one of them.
			for _, accId := range slices.Sorted(maps.Keys(perAccountValues)) {
				if err = writeAccountDefault(tx, ctx.GetSecurityContext().GetTenantId(), configId, accId, column, perAccountValues[accId] == "true"); err != nil {
					return IntegrationDto{}, err
				}
			}
		}
	}

	if len(accountIds) > 0 {
		for _, accId := range accountIds {
			_, err = tx.Exec(`
				INSERT INTO integrations_cloud_accounts (
					integration_id, cloud_account_id, tenant_id, link_role
				) VALUES ($1, $2, $3, 'own')
				ON CONFLICT (integration_id, cloud_account_id, tenant_id, link_role) DO NOTHING
			`,
				configId,
				accId,
				ctx.GetSecurityContext().GetTenantId(),
			)
			if err != nil {
				return IntegrationDto{}, fmt.Errorf("failed to ensure mapping for integration %s: %w", configId, err)
			}
		}
	}

	if intgerationType == llmIntegrationType {
		// A model-less LLM config must never be (or become) the default — the
		// resolver would pick it and run with no model. Covers both the explicit
		// ticks and the legacy default_llm_provider value (folded into `llm`).
		if err := ensureLLMDefaultHasModel(tx, configId, llm, isUpdate); err != nil {
			return IntegrationDto{}, err
		}
		if llmExplicit {
			if err := applyLLMSaveDefaults(ctx, tx, configId, accountIds, llm); err != nil {
				return IntegrationDto{}, err
			}
		}
		if err := markLLMDefaultsMigrated(tx, configId); err != nil {
			return IntegrationDto{}, err
		}
	}

	// Commit only once every account link, config value and default-provider
	// flag is written: a multi-account save must land whole or not at all (#39690).
	if err := tx.Commit(); err != nil {
		return IntegrationDto{}, fmt.Errorf("failed to commit integration transaction: %w", err)
	}
	committed = true

	// Link agent-sourced proxy datasources to their vm_agent integration
	if source == "agent" {
		isVMAgentDatasource := false
		for _, v := range integrationConfigValues {
			if v.Name == "connection_mode" && v.Value == "vm_agent" {
				isVMAgentDatasource = true
				break
			}
		}
		if isVMAgentDatasource && len(accountIds) > 0 {
			var vmAgentConfigId string
			if qErr := dbms.Db.QueryRow(`
				SELECT i.id FROM integrations i
				JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
				WHERE i.tenant_id = $1
				  AND i.type = 'vm_agent'
				  AND ica.cloud_account_id = $2
				LIMIT 1
			`, ctx.GetSecurityContext().GetTenantId(), accountIds[0]).Scan(&vmAgentConfigId); qErr != nil {
				slog.Warn("integrations: could not find parent vm_agent for datasource",
					"integration_id", configId, "account_id", accountIds[0], "error", qErr)
			}
			if vmAgentConfigId != "" {
				if _, execErr := dbms.Exec(`
					INSERT INTO integration_config_values(
						id, integration_id, name, value, is_encrypted,
						created_at, updated_at, created_by, updated_by
					) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
					ON CONFLICT(integration_id, name)
					DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
					uuid.NewString(), configId, "vm_agent_config_id", vmAgentConfigId, false,
					time.Now(), time.Now(),
					ctx.GetSecurityContext().GetUserId(), ctx.GetSecurityContext().GetUserId(),
				); execErr != nil {
					slog.Error("integrations: failed to store vm_agent_config_id",
						"integration_id", configId, "vm_agent_config_id", vmAgentConfigId, "error", execErr)
				}
			}
		}
	}

	// audit
	auditEvent := audit.Audit{
		UserId:         ctx.GetSecurityContext().GetUserId(),
		TenantId:       ctx.GetSecurityContext().GetTenantId(),
		EventTime:      time.Now().UTC(),
		EventCategory:  audit.EventCategoryIntegration,
		EventTarget:    "integration",
		EventType:      audit.EventTypeIntegrationCreate,
		EventState:     integrationConfigName,
		EventPrevState: nil,
		EventActor:     audit.EventActorUiService,
		EventAction:    audit.EventActionCreate,
		EventStatus:    audit.EventStatusSuccess,
		EventAttr:      map[string]any{},
	}
	_ = audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}})

	// Auto-create proxy agent for vm_agent integration type
	if intgerationType == "vm_agent" {
		if isNewIntegration {
			creds, agentErr := CreateProxyAgent(ctx, accountIds[0])
			if agentErr != nil {
				return IntegrationDto{}, fmt.Errorf("failed to create proxy agent: %w", agentErr)
			}
			// Store access_key as a config value (persistent, queryable for deletion)
			_, err = dbms.Exec(`
				INSERT INTO integration_config_values(
					id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
				ON CONFLICT(integration_id, name) DO UPDATE SET value=excluded.value`,
				uuid.NewString(), configId, "access_key", creds.AccessKey, false,
				time.Now(), time.Now(),
				ctx.GetSecurityContext().GetUserId(), ctx.GetSecurityContext().GetUserId(),
			)
			if err != nil {
				return IntegrationDto{}, fmt.Errorf("failed to store agent access_key: %w", err)
			}
			integrationConfigValues = append(integrationConfigValues,
				IntegrationConfigValue{Name: "access_key", Value: creds.AccessKey},
			)
			if creds.AccessSecret != "" {
				integrationConfigValues = append(integrationConfigValues,
					IntegrationConfigValue{Name: "access_secret", Value: creds.AccessSecret},
				)
			}
		} else {
			// Existing integration — return stored access_key so caller knows agent exists
			var existingKey string
			scanErr := dbms.Db.QueryRow(`
				SELECT value FROM integration_config_values
				WHERE integration_id = $1 AND name = 'access_key'
			`, configId).Scan(&existingKey)
			if scanErr == nil && existingKey != "" {
				integrationConfigValues = append(integrationConfigValues,
					IntegrationConfigValue{Name: "access_key", Value: existingKey},
				)
			}
		}
	}

	// Trigger proxy config push if this is, or just stopped being, a proxy integration.
	// A forager-auth integration in vm_agent mode waits for the forager's ack
	// and fails the save when the forager could not apply it, rather than
	// reporting success for a datasource that is not serving.
	if IsForagerAuthType(intgerationType) && IsProxyIntegration(intgerationType, integrationConfigValues) {
		if applyErr := pushAndConfirm(configId, accountIds); applyErr != nil {
			return IntegrationDto{}, applyErr
		}
	} else if wasProxy || IsProxyIntegration(intgerationType, integrationConfigValues) {
		for _, accId := range accountIds {
			TriggerProxyConfigPush(accId)
		}
	}

	// The slice now holds plaintext secrets (typed ones, and kept ones resolved
	// above) — never send those back.
	return IntegrationDto{
		Configs: redactSecretConfigValues(intgerationType, integrationConfigSchema, dropServerOwnedConfig(integrationConfigValues)),
		Name:    integrationConfigName,
		Tags:    tags,
		Schema:  integrationConfigSchema,
		Id:      configId,
	}, nil
}

// applyLLMTenantDefault records the "Default LLM provider" checkbox on the
// integration itself, as its default_llm_provider row in
// integration_config_values: the tenant has at most one integration with value
// 'true', and every account without its own default uses it. llm-server only
// reads that map by key, so the extra row never reaches a provider credential.
//
// Marking an integration sets 'false' on the tenant's other LLM integrations
// but leaves their per-account default_llm_provider flags alone, so changing
// the tenant default never re-routes accounts that already have a provider.
//
// It returns skipAccountFlags=true for a "false" save on an integration that
// was not the tenant default: that save is not an un-marking, so the
// per-account flags it would otherwise clear are kept. A per-account JSON map
// is the API-only form and leaves the tenant default untouched.
func applyLLMTenantDefault(dbms sqlx.Execer, tenantId, userId, integrationId, value string) (skipAccountFlags bool, err error) {
	if strings.HasPrefix(strings.TrimSpace(value), "{") {
		return false, nil
	}
	if value == "true" {
		if _, err := dbms.Exec(`
			UPDATE integration_config_values icv
			SET value = 'false', updated_at = now(), updated_by = $3
			FROM integrations i
			WHERE i.id = icv.integration_id
			  AND i.tenant_id = $1 AND i.type = 'llm' AND i.id != $2
			  AND icv.name = $4 AND icv.value = 'true'`,
			tenantId, integrationId, userId, DefaultLLMProvider); err != nil {
			return false, fmt.Errorf("failed to unmark the previous tenant default LLM provider: %w", err)
		}
		if _, err := dbms.Exec(`
			INSERT INTO integration_config_values(
				id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by
			) VALUES ($1, $2, $3, 'true', false, now(), now(), $4, $4)
			ON CONFLICT(integration_id, name)
			DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			uuid.NewString(), integrationId, DefaultLLMProvider, userId); err != nil {
			return false, fmt.Errorf("failed to set tenant default LLM provider: %w", err)
		}
		return false, nil
	}
	res, err := dbms.Exec(`
		UPDATE integration_config_values
		SET value = 'false', updated_at = now(), updated_by = $3
		WHERE integration_id = $1 AND name = $2 AND value = 'true'`,
		integrationId, DefaultLLMProvider, userId)
	if err != nil {
		return false, fmt.Errorf("failed to clear tenant default LLM provider: %w", err)
	}
	cleared, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("failed to read tenant default LLM provider update: %w", err)
	}
	return cleared == 0, nil
}

func ListIntegrationConfigs(context *security.RequestContext, accountId string, integrationName string) ([]IntegrationDto, error) {
	configs := []IntegrationDto{}

	if integrationName == "" {
		return configs, errors.New("integrations: integrationName is required")
	}

	tenantId := context.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		// integrations.tenant_id is uuid NOT NULL — interpolating '' would surface
		// as opaque "invalid input syntax for type uuid" from Postgres.
		slog.Error("integrations: missing tenant id on security context", "integration", integrationName, "account_id", accountId)
		return configs, errors.New("integrations: tenant id is required")
	}

	_, found := GetIntegration(integrationName)
	if !found {
		slog.Error("integrations: not found")
		return configs, errors.New("integrations: not found")
	}

	// Preview path: answer from the caller's unsaved values instead of the database,
	// but only for the exact (account, integration) they asked about. Placed after the
	// tenant and registry checks so a probe is still refused a tenant it cannot see,
	// and before the query so no DB round trip happens at all. Nothing here is cached —
	// a cached entry built from unsaved credentials would then be served to real
	// queries.
	if override, ok := configOverrideFor(context, accountId, integrationName); ok {
		return []IntegrationDto{override.syntheticDto()}, nil
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("integrations: failed to get database manager", "error", err)
		return configs, err
	}

	// Use string interpolation via BuildInClause instead of parameterized queries ($1, $2, $3)
	// to avoid lib/pq unnamed prepared statement collisions under concurrent goroutines.
	query := fmt.Sprintf(`
		SELECT i.id::text,
		       i.tenant_id::text,
		       ica.cloud_account_id::text AS account_id,
		       i.name::text,
		       i.labels::text,
		       i.source::text,
		       i.type::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica
		  ON i.id = ica.integration_id
		WHERE i.type = %s
		  AND i.tenant_id = %s
	`, dbms.BuildInClause(integrationName), dbms.BuildInClause(tenantId))

	var rows *sqlx.Rows
	if accountId != "" {
		query += fmt.Sprintf(" AND ica.cloud_account_id = %s", dbms.BuildInClause(accountId))
	}
	rows, err = dbms.Db.Queryx(query)
	if err != nil {
		slog.Error("integrations: failed to get", "error", err)
		return configs, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close config rows", "error", cerr)
		}
	}()

	// First pass: read the rows only. Config values are loaded after the cursor is
	// closed so this never holds one pool connection while asking for another.
	pending := []pendingIntegration{}
	for rows.Next() {
		var configId, tenantId, accId, configName, configLabels, source, integrationType *string
		err = rows.Scan(&configId, &tenantId, &accId, &configName, &configLabels, &source, &integrationType)
		if err != nil {
			slog.Error("integrations: failed to scan", "error", err)
			return configs, err
		}

		labels := map[string]any{}
		if configLabels != nil && *configLabels != "" {
			err = common.UnmarshalJson([]byte(*configLabels), &labels)
			if err != nil {
				slog.Error("integrations: failed to unmarshal integration config labels", "error", err)
				return configs, err
			}
		}

		pending = append(pending, pendingIntegration{
			id:              *configId,
			name:            *configName,
			labels:          labels,
			source:          *source,
			integrationType: *integrationType,
		})
	}
	if err := rows.Err(); err != nil {
		slog.Error("integrations: failed to iterate config rows", "error", err)
		return configs, err
	}
	if cerr := rows.Close(); cerr != nil {
		slog.Error("integrations: failed to close config rows", "error", cerr)
		return configs, cerr
	}

	// Second pass: the cursor is closed, so its connection is back in the pool.
	for _, p := range pending {
		values, err := loadIntegrationConfigValues(dbms, p.id)
		if err != nil {
			slog.Error("integrations: failed to get config values", "error", err)
			return configs, err
		}

		configs = append(configs, IntegrationDto{
			Id:      p.id,
			Name:    p.name,
			Configs: values,
			Tags:    p.labels,
			Source:  p.source,
			Type:    p.integrationType,
		})
	}

	return configs, nil
}

// ListIntegrationConfigsByTenant returns the config values for every integration
// of the given type for the caller's tenant, WITHOUT joining
// integrations_cloud_accounts. Ticketing integrations (zenduty/pagerduty/jira/…)
// are tenant-scoped and never get a cloud-account link row (ticket-server's
// SaveTicketConfiguration writes only integrations + integration_config_values),
// so ListIntegrationConfigs — which inner-joins on integrations_cloud_accounts —
// returns zero rows for them. Use this for any tenant-level (non-cloud-account)
// integration config read; it mirrors the webhook ingestion read path
// (getIntegrationSettings reads integration_config_values by integration id).
func ListIntegrationConfigsByTenant(context *security.RequestContext, integrationName string) ([]IntegrationDto, error) {
	configs := []IntegrationDto{}

	if integrationName == "" {
		return configs, errors.New("integrations: integrationName is required")
	}

	tenantId := context.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		slog.Error("integrations: missing tenant id on security context", "integration", integrationName)
		return configs, errors.New("integrations: tenant id is required")
	}

	if _, found := GetIntegration(integrationName); !found {
		slog.Error("integrations: not found", "integration", integrationName)
		return configs, errors.New("integrations: not found")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("integrations: failed to get database manager", "error", err)
		return configs, err
	}

	// String interpolation via BuildInClause (not $1/$2) to avoid lib/pq unnamed
	// prepared-statement collisions under concurrent goroutines — same rationale
	// as ListIntegrationConfigs.
	// Exclude disabled integrations: the disable mutation flips integrations.status
	// to 'disabled' without clearing integration_config_values, so a disabled
	// integration would otherwise still surface its config (consistent with the
	// other tenant-scoped reads in this file that filter `status != 'disabled'`).
	query := fmt.Sprintf(`
		SELECT i.id::text, i.name::text, i.labels::text, i.source::text, i.type::text
		FROM integrations i
		WHERE i.type = %s
		  AND i.tenant_id = %s
		  AND i.status != 'disabled'
	`, dbms.BuildInClause(integrationName), dbms.BuildInClause(tenantId))

	rows, err := dbms.Db.Queryx(query)
	if err != nil {
		slog.Error("integrations: failed to get", "error", err)
		return configs, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close config rows", "error", cerr)
		}
	}()

	// First pass: read the rows only. Config values are loaded after the cursor is
	// closed so this never holds one pool connection while asking for another.
	pending := []pendingIntegration{}
	for rows.Next() {
		var configId, configName, configLabels, source, integrationType *string
		if err = rows.Scan(&configId, &configName, &configLabels, &source, &integrationType); err != nil {
			slog.Error("integrations: failed to scan", "error", err)
			return configs, err
		}

		labels := map[string]any{}
		if configLabels != nil && *configLabels != "" {
			if err = common.UnmarshalJson([]byte(*configLabels), &labels); err != nil {
				slog.Error("integrations: failed to unmarshal integration config labels", "error", err)
				return configs, err
			}
		}

		pending = append(pending, pendingIntegration{
			id:              *configId,
			name:            *configName,
			labels:          labels,
			source:          *source,
			integrationType: *integrationType,
		})
	}
	if err := rows.Err(); err != nil {
		slog.Error("integrations: failed to iterate config rows", "error", err)
		return configs, err
	}
	if cerr := rows.Close(); cerr != nil {
		slog.Error("integrations: failed to close config rows", "error", cerr)
		return configs, cerr
	}

	// Second pass: the cursor is closed, so its connection is back in the pool.
	for _, p := range pending {
		values, err := loadIntegrationConfigValues(dbms, p.id)
		if err != nil {
			slog.Error("integrations: failed to get config values", "error", err)
			return configs, err
		}

		configs = append(configs, IntegrationDto{
			Id:      p.id,
			Name:    p.name,
			Configs: values,
			Tags:    p.labels,
			Source:  p.source,
			Type:    p.integrationType,
		})
	}

	return configs, nil
}

// pendingIntegration is one integrations row held between the two passes the
// listing functions make. The first pass only reads rows and then closes the
// cursor; the second loads each integration's config values. Keeping those
// separate matters because the cursor pins a pool connection for as long as it
// is open, so loading values inside the loop means holding one connection while
// asking for a second. With enough concurrent callers every connection in the
// pool ends up held by a loop waiting for a connection that can never come free,
// and the pod stops serving until it is restarted (see #34973).
type pendingIntegration struct {
	id              string
	name            string
	labels          map[string]any
	source          string
	integrationType string
}

// loadIntegrationConfigValues reads all config values for a single integration
// id. Shared by ListIntegrationConfigs and ListIntegrationConfigsByTenant so the
// query, scan loop, and close handling can't drift between them.
// Call this only after the caller's own cursor is closed.
func loadIntegrationConfigValues(dbms *database.DatabaseManager, integrationId string) ([]IntegrationConfigValue, error) {
	rows, err := dbms.Db.Queryx(fmt.Sprintf(`
		SELECT name::text, value::text, is_encrypted
		FROM integration_config_values
		WHERE integration_id = %s`, dbms.BuildInClause(integrationId)))
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close config value rows", "error", cerr)
		}
	}()

	values := []IntegrationConfigValue{}
	for rows.Next() {
		var name, value string
		var isEncrypted bool
		if err := rows.Scan(&name, &value, &isEncrypted); err != nil {
			slog.Error("integrations: failed to scan integration config value", "error", err, "configId", integrationId)
			continue
		}
		values = append(values, IntegrationConfigValue{Name: name, Value: value, IsEncrypted: isEncrypted})
	}
	return values, nil
}

// checkLLMFallbackNotReferenced blocks delete/disable of an LLM integration another one
// uses as its fallback (#36339) — else that fallback breaks unnoticed until the outage.
// Edits are deliberately not blocked, even ones that stop serving a referenced model:
// the dependent goes stale, llm-server skips it at runtime ("Configured fallback
// unavailable"), and the dependent's next save rejects it by name. Covered by
// TestReferencedIntegrationEditLeavesDependentStaleUntilResaved.
func checkLLMFallbackNotReferenced(tx *sqlx.Tx, integrationType, integrationId, tenantId, action string) error {
	if integrationType != "llm" {
		return nil
	}
	var name string
	err := tx.QueryRowx(`
		SELECT i.name FROM integrations i
		JOIN integration_config_values icv ON icv.integration_id = i.id
		WHERE i.tenant_id = $2::uuid AND i.type = 'llm' AND i.status = 'enabled' AND i.id <> $1::uuid
		  AND icv.name LIKE 'llm_fallback_ref_source%'
		  AND (icv.value = 'db:' || $1 OR icv.value LIKE 'db:' || $1 || ':%')
		LIMIT 1
	`, integrationId, tenantId).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("cannot %s this LLM integration: %q uses it as its fallback model. Change that integration's fallback first", action, name)
}

// LLMFallbackRefConfig returns the name & non-secret config of a referenced LLM integration
// if accountId can use it — llm-server getLLMIntegrationsForAccount's visibility rule.
func LLMFallbackRefConfig(tenantId, integrationId, accountId string) (string, map[string]string, error) {
	if _, err := uuid.Parse(integrationId); err != nil {
		return "", nil, fmt.Errorf("not an integration id: %q", integrationId)
	}
	// No account means the referencing config is tenant-wide: it may only use
	// what every account can use, the tenant-wide integrations and the tenant default.
	if accountId != "" {
		if _, err := uuid.Parse(accountId); err != nil {
			return "", nil, fmt.Errorf("not an account id: %q", accountId)
		}
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", nil, err
	}
	// Mirrors the model picker (llm-server llmPickableForAccount): linked to the
	// account, linked to no account, or the tenant default.
	var name string
	err = dbms.Db.QueryRowx(`
		SELECT i.name FROM integrations i
		WHERE i.id = $1::uuid AND i.tenant_id = $2::uuid AND i.type = 'llm' AND i.status = 'enabled'
		  AND (EXISTS (SELECT 1 FROM integrations_cloud_accounts ia WHERE ia.integration_id = i.id AND ia.cloud_account_id = NULLIF($3, '')::uuid)
		       OR NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts ia WHERE ia.integration_id = i.id)
		       OR EXISTS (SELECT 1 FROM integration_config_values d WHERE d.integration_id = i.id AND d.name = $4 AND d.value = 'true'))
	`, integrationId, tenantId, accountId, DefaultLLMProvider).Scan(&name)
	if err != nil {
		return "", nil, err
	}
	values, err := loadIntegrationConfigValues(dbms, integrationId)
	if err != nil {
		return "", nil, err
	}
	cfg := map[string]string{}
	for _, v := range values {
		if !IsLLMSecretFieldName(v.Name) {
			cfg[v.Name] = v.Value
		}
	}
	return name, cfg, nil
}

// checkWorkflowWebhookNotInUse blocks delete/disable of a workflow_webhook
// integration when the workflow it references still exists. The frontend has
// the same guard but is bypassable via direct GraphQL calls.
func checkWorkflowWebhookNotInUse(tx *sqlx.Tx, integrationType, integrationId, tenantId, action string) error {
	if integrationType != "workflow_webhook" {
		return nil
	}
	// integration_config_values has no tenant_id column. The integrationId
	// passed in is already tenant-scoped: callers resolve it from
	// `integrations` WHERE tenant_id = ? (DeleteIntegrationConfig and
	// UpdateIntegrationConfigStatus both do this), so a direct lookup by
	// integration_id is safe here. Cast the param to uuid so the
	// (integration_id, name) unique index is used.
	var workflowId string
	err := tx.QueryRowx(`
		SELECT value FROM integration_config_values
		WHERE integration_id = $1::uuid AND name = 'workflow_id'
		LIMIT 1
	`, integrationId).Scan(&workflowId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if workflowId == "" {
		return nil
	}
	// workflow_id is stored as text — guard against malformed values so a
	// bad row doesn't blow up the cast and block legitimate deletes.
	if _, parseErr := uuid.Parse(workflowId); parseErr != nil {
		slog.Warn("integrations: workflow_webhook has non-uuid workflow_id, treating as no-association",
			"integration_id", integrationId, "workflow_id", workflowId)
		return nil
	}
	var workflowName string
	err = tx.QueryRowx(`
		SELECT name FROM workflows
		WHERE id = $1::uuid AND tenant_id = $2::uuid
		LIMIT 1
	`, workflowId, tenantId).Scan(&workflowName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return fmt.Errorf("cannot %s workflow_webhook: automation %q (%s) is using it. Remove or update the automation first", action, workflowName, workflowId)
}

// DeleteGoogleChatSpaceBinding removes the google_chat_space integration for a
// space, looked up by its globally-unique name. Used by notifications-server when
// the bot is removed from a space (REMOVED_FROM_SPACE). Returns false if no
// binding exists.
func DeleteGoogleChatSpaceBinding(spaceID string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}

	var id string
	err = dbms.Db.QueryRow(`SELECT id::text FROM integrations WHERE type = 'google_chat_space' AND name = $1`, spaceID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	tx, err := dbms.Db.Beginx()
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err = tx.Exec(`DELETE FROM integration_config_values WHERE integration_id = $1`, id); err != nil {
		return false, err
	}
	// Same cleanup DeleteIntegrationConfig does — see its comment.
	if _, err = tx.Exec(`DELETE FROM custom_role_assignments WHERE entity_type = $1 AND entity_id = $2`,
		security.RBAC_ENTITY_TYPE_INTEGRATION, id); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`DELETE FROM integrations WHERE id = $1`, id); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	committed = true
	InvalidateIntegrationCache()
	return true, nil
}

func DeleteIntegrationConfig(
	ctx *security.RequestContext,
	integrationType string,
	integrationConfigName string,
	source string,
) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("integrations: failed to get database manager", "error", err)
		return err
	}

	llmEnv := strings.EqualFold(integrationType, llmIntegrationType) && LLMEnvConfigured(ctx.GetContext())

	tx, err := dbms.Db.Beginx()
	if err != nil {
		slog.Error("integrations: failed to begin transaction", "error", err)
		return err
	}
	// The commit is explicit, below, so the audit write and the proxy-config push
	// do not run while this transaction still holds its delete row locks. This
	// closure only has to release the transaction on every path that did not
	// commit. Rollback of an already-committed tx returns sql.ErrTxDone.
	committed := false
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			slog.Error("unable to to recover", p)
		} else if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := audit.SetTxAuditContext(tx, ctx); err != nil {
		return fmt.Errorf("integrations: %w", err)
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	if source == "" {
		source = "user"
	}

	// Find integration id
	var integrationId string
	if source != "" {
		err = tx.QueryRowx(`
			SELECT id
			FROM integrations
			WHERE tenant_id = $1
			  AND lower(type) = lower($2)
			  AND lower(name) = lower($3)
			  AND lower(source) = lower($4)
		`, tenantId, integrationType, integrationConfigName, source).Scan(&integrationId)
	} else {
		err = tx.QueryRowx(`
			SELECT id
			FROM integrations
			WHERE tenant_id = $1
			  AND lower(type) = lower($2)
			  AND lower(name) = lower($3)
		`, tenantId, integrationType, integrationConfigName).Scan(&integrationId)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("integrations: integration not found for given tenant and config")
		}
		slog.Error("integrations: failed to find integration", "error", err)
		return err
	}

	if err = checkLLMFallbackNotReferenced(tx, integrationType, integrationId, tenantId, "delete"); err != nil {
		return err
	}
	if strings.EqualFold(integrationType, llmIntegrationType) {
		if err = enforceLLMChange(ctx, tx, LLMDefaultsChange{Op: "delete", IntegrationId: integrationId}, llmEnv); err != nil {
			return err
		}
	}
	if err = checkWorkflowWebhookNotInUse(tx, integrationType, integrationId, tenantId, "delete"); err != nil {
		return err
	}

	// Check if this is a proxy integration by querying its config values
	var affectedAccountIDs []string
	isProxy := false
	if IsProxyCapableType(integrationType) {
		// Fetch config values to determine if this is a proxy integration
		configRows, qErr := tx.Queryx(`
			SELECT name::text, value::text FROM integration_config_values WHERE integration_id = $1
		`, integrationId)
		if qErr != nil {
			slog.Error("integrations: failed to query config values for proxy check",
				"integration_id", integrationId, "error", qErr)
			return qErr
		}
		defer func() {
			if cerr := configRows.Close(); cerr != nil {
				slog.Error("integrations: failed to close config rows", "error", cerr)
			}
		}()
		var configVals []IntegrationConfigValue
		for configRows.Next() {
			var cv IntegrationConfigValue
			if sErr := configRows.Scan(&cv.Name, &cv.Value); sErr != nil {
				slog.Error("integrations: failed to scan config value", "error", sErr)
				continue
			}
			configVals = append(configVals, cv)
		}
		if rowErr := configRows.Err(); rowErr != nil {
			return rowErr
		}

		isProxy = IsProxyIntegration(integrationType, configVals)
	}

	// Capture affected account IDs before deletion (for proxy config push)
	if isProxy {
		accountRows, qErr := tx.Queryx(`
			SELECT cloud_account_id::text FROM integrations_cloud_accounts WHERE integration_id = $1
		`, integrationId)
		if qErr != nil {
			slog.Error("integrations: failed to query affected accounts before delete",
				"integration_id", integrationId, "error", qErr)
			return qErr
		}
		defer func() {
			if cerr := accountRows.Close(); cerr != nil {
				slog.Error("integrations: failed to close account rows", "error", cerr)
			}
		}()
		for accountRows.Next() {
			var accID string
			if sErr := accountRows.Scan(&accID); sErr != nil {
				slog.Error("integrations: failed to scan account ID", "error", sErr)
				return sErr
			}
			affectedAccountIDs = append(affectedAccountIDs, accID)
		}
		if rowErr := accountRows.Err(); rowErr != nil {
			return rowErr
		}
	}

	// Delete from integrations_cloud_accounts
	_, err = tx.Exec(`
        DELETE FROM integrations_cloud_accounts
        WHERE integration_id = $1
    `, integrationId)
	if err != nil {
		slog.Error("integrations: failed to delete from integrations_cloud_accounts", "error", err)
		return err
	}

	// A custom-role binding scoped to this integration (entity_type='integration',
	// entity_id=this row's id) outlives the row with no FK to catch it — entity_id
	// is polymorphic (account id, now also integration id), so it can't carry one.
	// Mirrors the cleanup account/service.go's accountRowDeletePlan does for a
	// deleted cloud account's own entity_type='account' rows.
	_, err = tx.Exec(`
        DELETE FROM custom_role_assignments
        WHERE entity_type = $1 AND entity_id = $2
    `, security.RBAC_ENTITY_TYPE_INTEGRATION, integrationId)
	if err != nil {
		slog.Error("integrations: failed to delete scoped custom-role assignments", "error", err)
		return err
	}

	// Delete proxy agent if this is the last vm_agent integration using it
	if integrationType == "vm_agent" {
		var accessKey string
		scanErr := tx.QueryRowx(`
			SELECT value FROM integration_config_values
			WHERE integration_id = $1 AND name = 'access_key'
		`, integrationId).Scan(&accessKey)
		if scanErr == nil && accessKey != "" {
			var refCount int
			_ = tx.QueryRowx(`
				SELECT COUNT(*) FROM integration_config_values
				WHERE name = 'access_key' AND value = $1 AND integration_id != $2
			`, accessKey, integrationId).Scan(&refCount)
			if refCount == 0 {
				if delErr := DeleteProxyAgent(tx, accessKey); delErr != nil {
					slog.Error("integrations: failed to delete proxy agent on integration delete",
						"integration_id", integrationId, "error", delErr)
					return delErr
				}
			}
		}

		// Delete datasources created by this VM agent
		var linkedIntegrationIDs []string
		linkRows, qErr := tx.Queryx(`
			SELECT DISTINCT icv.integration_id
			FROM integration_config_values icv
			WHERE icv.name = 'vm_agent_config_id' AND icv.value = $1
		`, integrationId)
		if qErr != nil {
			slog.Error("integrations: failed to query linked datasources",
				"vm_agent_id", integrationId, "error", qErr)
			return qErr
		}
		defer func() { _ = linkRows.Close() }()
		for linkRows.Next() {
			var id string
			if sErr := linkRows.Scan(&id); sErr != nil {
				slog.Warn("integrations: failed to scan linked datasource id",
					"vm_agent_id", integrationId, "error", sErr)
				continue
			}
			linkedIntegrationIDs = append(linkedIntegrationIDs, id)
		}

		for _, intID := range linkedIntegrationIDs {
			for _, accID := range affectedAccountIDs {
				if _, execErr := tx.Exec(`
					DELETE FROM integrations_cloud_accounts
					WHERE integration_id = $1 AND cloud_account_id = $2
				`, intID, accID); execErr != nil {
					slog.Error("integrations: failed to unlink datasource from account",
						"integration_id", intID, "account_id", accID, "error", execErr)
					return execErr
				}
			}

			var remaining int
			if scanErr := tx.QueryRowx(`
				SELECT COUNT(*) FROM integrations_cloud_accounts
				WHERE integration_id = $1
			`, intID).Scan(&remaining); scanErr != nil {
				slog.Error("integrations: failed to count remaining accounts for datasource",
					"integration_id", intID, "error", scanErr)
				return scanErr
			}
			if remaining == 0 {
				if _, execErr := tx.Exec(`DELETE FROM integration_config_values WHERE integration_id = $1`, intID); execErr != nil {
					slog.Error("integrations: failed to delete config values for linked datasource",
						"integration_id", intID, "error", execErr)
					return execErr
				}
				if execErr := deleteToolApprovalRulesForIntegration(ctx, tx, tenantId, intID); execErr != nil {
					return execErr
				}
				// Same reasoning as the main integration's cleanup below — this
				// linked datasource is its own row with its own id, so a scoped
				// grant could name it independently of the vm_agent integration.
				if _, execErr := tx.Exec(`DELETE FROM custom_role_assignments WHERE entity_type = $1 AND entity_id = $2`,
					security.RBAC_ENTITY_TYPE_INTEGRATION, intID); execErr != nil {
					slog.Error("integrations: failed to delete scoped custom-role assignments for linked datasource",
						"integration_id", intID, "error", execErr)
					return execErr
				}
				if _, execErr := tx.Exec(`DELETE FROM integrations WHERE id = $1`, intID); execErr != nil {
					slog.Error("integrations: failed to delete linked datasource",
						"integration_id", intID, "error", execErr)
					return execErr
				}
				slog.Info("integrations: deleted vm_agent datasource",
					"integration_id", intID, "vm_agent_id", integrationId)
			}
		}
	}

	// Delete from integration_config_values
	_, err = tx.Exec(`
        DELETE FROM integration_config_values
        WHERE integration_id = $1
    `, integrationId)
	if err != nil {
		slog.Error("integrations: failed to delete from integration_config_values", "error", err)
		return err
	}

	if err = deleteToolApprovalRulesForIntegration(ctx, tx, tenantId, integrationId); err != nil {
		return err
	}

	// Delete integration itself
	_, err = tx.Exec(`
        DELETE FROM integrations
        WHERE id = $1
    `, integrationId)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23503" {
			return fmt.Errorf("cannot delete this integration because it has linked ticket(s)")
		}
		slog.Error("integrations: failed to delete integration", "error", err)
		return err
	}

	// Commit before the audit write and the proxy-config push. Neither uses this
	// tx: audit.CreateAudit acquires its own manager (ClickHouse Warehouse when
	// enabled — a remote round-trip — else a second Metastore connection), and
	// TriggerProxyConfigPush -> queryProxyDatasources takes a SECOND connection
	// from the same bounded Metastore pool. Running them before the commit held
	// the delete row locks idle-in-transaction and let concurrent deletes contend
	// with themselves for pool slots.
	if err = tx.Commit(); err != nil {
		slog.Error("integrations: commit failed", "error", err)
		return err
	}
	committed = true
	InvalidateIntegrationCache()

	// Audit
	auditEvent := audit.Audit{
		UserId:        ctx.GetSecurityContext().GetUserId(),
		TenantId:      tenantId,
		AccountId:     "", // not account-specific anymore
		EventTime:     time.Now().UTC(),
		EventCategory: audit.EventCategoryIntegration,
		EventTarget:   "integration",
		EventType:     audit.EventTypeIntegrationDelete,
		// EventState must be non-nil: audit.Audit validates it as "required", so
		// CreateAudit rejects the whole request before insert when it's nil —
		// which silently dropped every integration delete audit (#31417).
		EventState:     map[string]any{"type": integrationType, "name": integrationConfigName, "source": source},
		EventPrevState: integrationConfigName,
		EventActor:     audit.EventActorUiService,
		EventAction:    audit.EventActionDelete,
		EventStatus:    audit.EventStatusSuccess,
		EventAttr:      map[string]any{},
	}
	if auditErr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}}); auditErr != nil {
		slog.Error("integrations: failed to create integration delete audit", "error", auditErr)
	}

	// Trigger proxy config push for affected accounts (datasource was removed)
	for _, accID := range affectedAccountIDs {
		TriggerProxyConfigPush(accID)
	}

	return nil
}

func UpdateIntegrationConfigStatus(
	ctx *security.RequestContext,
	integrationType string,
	integrationConfigName string,
	integrationStatus string,
	source string,
) (err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("integrations: failed to get database manager", "error", err)
		return err
	}

	llmEnv := strings.EqualFold(integrationType, llmIntegrationType) && LLMEnvConfigured(ctx.GetContext())

	tx, err := dbms.Db.Beginx()
	if err != nil {
		slog.Error("integrations: failed to begin transaction", "error", err)
		return err
	}
	committed := false
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			slog.Error("unable to to recover", p)
			err = fmt.Errorf("recovered from panic: %v", p)
		} else if err != nil {
			_ = tx.Rollback()
		} else if !committed {
			if commitErr := tx.Commit(); commitErr != nil {
				slog.Error("integrations: commit failed", "error", commitErr)
				err = commitErr
			} else {
				InvalidateIntegrationCache()
			}
		}
	}()

	tenantId := ctx.GetSecurityContext().GetTenantId()

	// Find integration id. A name is unique per (tenant, source, type), so the
	// agent's own row and a hand-added one can share type and name; the source
	// says which of the two the caller means. Defaults to "user", as
	// DeleteIntegrationConfig does, so this agrees with the authz check
	// (GetIntegrationIdByConfig) that ran before this handler instead of
	// independently picking an arbitrary row when source is empty.
	if source == "" {
		source = "user"
	}
	var integrationId, integrationSource string
	err = tx.QueryRowx(`
        SELECT id, source
        FROM integrations
        WHERE tenant_id = $1
          AND lower(type) = lower($2)
          AND lower(name) = lower($3)
          AND lower(source) = lower($4)
    `, tenantId, integrationType, integrationConfigName, source).Scan(&integrationId, &integrationSource)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("integrations: integration not found for given tenant and config")
		}
		slog.Error("integrations: failed to find integration", "error", err)
		return err
	}

	if strings.EqualFold(integrationType, llmIntegrationType) {
		op := "enable"
		if integrationStatus == "disabled" {
			op = "disable"
		}
		if err = enforceLLMChange(ctx, tx, LLMDefaultsChange{Op: op, IntegrationId: integrationId}, llmEnv); err != nil {
			return err
		}
	}

	if integrationStatus == "disabled" {
		if err = checkLLMFallbackNotReferenced(tx, integrationType, integrationId, tenantId, "disable"); err != nil {
			return err
		}
		if err = checkWorkflowWebhookNotInUse(tx, integrationType, integrationId, tenantId, "disable"); err != nil {
			return err
		}
	}

	// Enabling: enforce the same one-per-(type, account) invariant the
	// create-path check enforces. Without this gate, enabling a previously-
	// disabled row while another row of the same type is already enabled
	// for an overlapping account leaves both rows active, and the resolver
	// has no deterministic way to pick — see the duplicate-check on create
	// above for the matching invariant.
	//
	// Skip the check for integration types that legitimately allow multiple
	// active configs per account (mirrors the create-path skip-list above).
	// IsProxyIntegrationType is type-only — dual-mode types (postgres / mysql /
	// clickhouse / mssql / oracle / redis / ssh) are skipped in both modes
	// because each row addresses a distinct backend by name at execute time
	// regardless of connection_mode. The create-path uses the same type-only
	// check so the create/enable behaviour is symmetric.
	// `mcp` is intentionally NOT in the explicit skip list: it's already in
	// `dualModeProxyMapping`, so `IsProxyIntegrationType("mcp")` returns true
	// and the trailing predicate skips the check. Keeping the explicit list
	// to types that aren't proxy-eligible (vm_agent, workflow_webhook, llm).
	if integrationStatus == "enabled" &&
		integrationType != "vm_agent" &&
		integrationType != "workflow_webhook" &&
		integrationType != "llm" &&
		!IsProxyIntegrationType(integrationType) {
		// Defense-in-depth: refuse the check (and therefore the enable) if
		// the request has no tenant. Without a tenant filter the duplicate
		// SELECT below would return matches across all tenants for the same
		// type, which would be both wrong and a cross-tenant leak.
		if tenantId == "" {
			return errors.New("integrations: tenant ID is required to enable an integration")
		}
		var conflictAccountName, conflictIntegrationName string
		scanErr := tx.QueryRow(`
            SELECT ca.account_name, i.name
            FROM integrations i
            JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
            JOIN cloud_accounts ca ON ca.id = ica.cloud_account_id
            WHERE i.tenant_id = $1
              AND i.type = $2
              AND i.status = 'enabled'
              AND i.id != $3
              AND ica.cloud_account_id IN (
                  SELECT cloud_account_id
                  FROM integrations_cloud_accounts
                  WHERE integration_id = $3
              )
            LIMIT 1
        `, tenantId, integrationType, integrationId).Scan(&conflictAccountName, &conflictIntegrationName)
		if scanErr == nil {
			return fmt.Errorf(
				"account '%s' already has an enabled '%s' integration ('%s'); only one '%s' integration per account can be enabled — disable it before enabling another",
				conflictAccountName, integrationType, conflictIntegrationName, integrationType,
			)
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			slog.Error("integrations: failed to check for existing enabled integration", "error", scanErr)
			return fmt.Errorf("failed to check for existing enabled integration: %w", scanErr)
		}
	}

	// A status change resets integrations.health in the database (trigger,
	// V1025, #40994).
	_, err = tx.Exec(`
        UPDATE integrations set status = $2
        WHERE id = $1
    `, integrationId, integrationStatus)
	if err != nil {
		slog.Error("integrations: failed to update integration status", "error", err)
		return err
	}

	// An agent-source row is shared by every cluster in the tenant, and the
	// collector's heartbeat keeps its status in step with this marker: disabled
	// while the marker exists, enabled otherwise. So for those rows the marker,
	// not the status written above, is what makes a user's Disable last.
	if integrationSource == "agent" {
		if integrationStatus == string(IntegrationStatusDisabled) {
			_, err = tx.Exec(`
				INSERT INTO integration_config_values(
					id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by
				) VALUES ($1, $2, $3, 'true', false, $4, $4, NULLIF($5, '')::uuid, NULLIF($5, '')::uuid)
				ON CONFLICT(integration_id, name)
				DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				uuid.NewString(), integrationId, AgentIntegrationUserDisabledConfigName,
				time.Now(), ctx.GetSecurityContext().GetUserId())
		} else {
			_, err = tx.Exec(`
				DELETE FROM integration_config_values WHERE integration_id = $1 AND name = $2`,
				integrationId, AgentIntegrationUserDisabledConfigName)
		}
		if err != nil {
			slog.Error("integrations: failed to record the user's switch on an agent integration", "error", err)
			return err
		}
	}

	// Commit before the audit write. audit.CreateAudit does not take this tx — it
	// acquires its own manager (ClickHouse Warehouse when enabled, a remote
	// round-trip; else a second Metastore connection). Leaving the commit to the
	// deferred closure would hold the integrations row lock idle-in-transaction
	// across that write on every enable/disable. Same idiom as SaveIntegrationConfig.
	if err = tx.Commit(); err != nil {
		slog.Error("integrations: commit failed", "error", err)
		return err
	}
	committed = true
	InvalidateIntegrationCache()

	// Audit
	auditEvent := audit.Audit{
		UserId:   ctx.GetSecurityContext().GetUserId(),
		TenantId: tenantId,

		EventTime:      time.Now().UTC(),
		EventCategory:  audit.EventCategoryIntegration,
		EventTarget:    "integration",
		EventType:      audit.EventTypeIntegrationUpdate,
		EventState:     map[string]string{"name": integrationConfigName, "status": integrationStatus},
		EventPrevState: integrationConfigName,
		EventActor:     audit.EventActorUiService,
		EventAction:    audit.EventActionUpdate,
		EventStatus:    audit.EventStatusSuccess,
		EventAttr:      map[string]any{},
	}
	if auditErr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}}); auditErr != nil {
		slog.Error("integrations: failed to create audit event", "error", auditErr)
	}

	return
}

// applySchemaDefaults fills in missing config values from the integration's schema defaults.
// This ensures hidden fields like connection_mode are always present, even when the caller
// (frontend or DB row) omits them. Without this, IsProxyIntegration may mis-route dual-mode
// integrations to the K8s validation path which only checks field presence, not connectivity.
//
// Skips schema-metadata fields (integration_config_name) that are stored as columns on the
// integrations row, not as integration_config_values rows. Injecting an empty string for
// them would land a redundant duplicate of the integration name in the values table.
//
// storedNames (nil on create) are the keys the integration already stores; a default
// never overrides one — on an update an omitted key means "leave it", not "reset it".
func applySchemaDefaults(integration Integration, configValues []IntegrationConfigValue, storedNames map[string]bool) []IntegrationConfigValue {
	schema := integration.ConfigSchema()
	existing := make(map[string]bool, len(configValues)+len(storedNames))
	for _, cv := range configValues {
		existing[cv.Name] = true
	}
	for name := range storedNames {
		existing[name] = true
	}
	existing[IntegrationConfigName] = true // skip — it's the integrations.name column
	for name, prop := range schema.Properties {
		if existing[name] || prop.Default == nil {
			continue
		}
		configValues = append(configValues, IntegrationConfigValue{
			Name:  name,
			Value: fmt.Sprintf("%v", prop.Default),
		})
	}
	return configValues
}

// storedConfigValues returns a saved integration's config values (tenant-scoped),
// secrets decrypted.
func storedConfigValues(ctx *security.RequestContext, integrationId string) ([]IntegrationConfigValue, error) {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return nil, errors.New("integrations: missing security context")
	}
	stored, err := loadStoredConfigValues(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), integrationId)
	if err != nil {
		return nil, fmt.Errorf("integrations: failed to load stored config values: %w", err)
	}
	for i := range stored {
		// These values are only compared and validated, never saved. An
		// unreadable one keeps its raw value, so its row still counts as stored
		// and no schema default is injected over it.
		if plaintext, err := storedValuePlaintext(stored[i].Value, stored[i].IsEncrypted); err == nil {
			stored[i].Value = plaintext
		}
		stored[i].IsEncrypted = false
	}
	return stored, nil
}

// savedIntegrationKind returns the type and source of a saved integration
// (tenant-scoped); a blank source reads as "user", as on create.
func savedIntegrationKind(ctx *security.RequestContext, integrationId string) (string, string, error) {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return "", "", errors.New("integrations: missing security context")
	}
	notFound := errors.New("integrations: integration not found or access denied")
	if _, parseErr := uuid.Parse(integrationId); parseErr != nil {
		return "", "", notFound
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", "", err
	}
	var integrationType, source string
	err = dbms.Db.QueryRowContext(ctx.GetContext(), `
		SELECT type, COALESCE(NULLIF(source, ''), 'user')
		FROM integrations
		WHERE id = $1 AND tenant_id = $2`,
		integrationId, ctx.GetSecurityContext().GetTenantId(),
	).Scan(&integrationType, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", notFound
	}
	if err != nil {
		return "", "", fmt.Errorf("integrations: failed to load integration: %w", err)
	}
	return integrationType, source, nil
}

// matchesSavedKind reports whether an update names the saved row's own type and source.
// Case-insensitive, like the integration registry.
func matchesSavedKind(integrationType, source, savedType, savedSource string) bool {
	if source == "" {
		source = "user"
	}
	return strings.EqualFold(integrationType, savedType) && strings.EqualFold(source, savedSource)
}

// testableFieldChanged reports whether sent sets any field the schema marks
// IsTestable to something other than its saved value. An empty value and a
// missing saved row count as the same.
func testableFieldChanged(schema IntegrationSchema, sent, stored []IntegrationConfigValue) bool {
	saved := make(map[string]string, len(stored))
	for _, row := range stored {
		saved[strings.TrimSpace(row.Name)] = strings.TrimSpace(row.Value)
	}
	for _, v := range sent {
		name := strings.TrimSpace(v.Name)
		if !schema.Properties[name].IsTestable {
			continue
		}
		if strings.TrimSpace(v.Value) != saved[name] {
			return true
		}
	}
	return false
}

// overlayOnStored returns the saved values with the sent ones laid over them,
// so a partial update is validated as the integration it will become.
func overlayOnStored(stored, sent []IntegrationConfigValue) []IntegrationConfigValue {
	sentNames := make(map[string]bool, len(sent))
	for _, v := range sent {
		sentNames[v.Name] = true
	}
	merged := slices.Clone(sent)
	for _, row := range stored {
		if !sentNames[row.Name] {
			merged = append(merged, row)
		}
	}
	return merged
}

// ConnectionNotesForIntegration returns advisory notes for a SAVED integration —
// the by-id counterpart to what TestIntegrationConnectionByConfig collects for an
// unsaved form. It does not probe connectivity: the caller has already done that,
// and a note must never influence whether a signal reads as connected.
func ConnectionNotesForIntegration(ctx *security.RequestContext, integrationType, source, accountID string) []string {
	integration, found := GetIntegrationBySource(integrationType, source)
	if !found {
		return nil
	}
	noter, ok := integration.(ConnectionNoter)
	if !ok {
		return nil
	}

	rows, err := ListIntegrationConfigs(ctx, accountID, integrationType)
	if err != nil || len(rows) == 0 {
		return nil
	}
	values, err := DecryptConfigValues(rows[0].Configs)
	if err != nil {
		// Advisory: failing to read a note must not surface as a fault.
		ctx.GetLogger().Warn("integrations: could not decrypt config for connection notes",
			"type", integrationType, "account_id", accountID, "error", err)
		return nil
	}
	return noter.ConnectionNotes(ctx, values, accountID)
}

// DecryptConfigValues returns a copy of the config values with encrypted fields
// decrypted (is_encrypted cleared). For values read from the database ONLY. Never
// pass it values from a request: decrypting client-supplied ciphertext is the
// decryption oracle of #39639. Request values go through ResolveKeptSecrets, which
// swaps a kept secret for the stored one instead.
func DecryptConfigValues(values []IntegrationConfigValue) ([]IntegrationConfigValue, error) {
	out := make([]IntegrationConfigValue, len(values))
	copy(out, values)
	for i := range out {
		if out[i].IsEncrypted && out[i].Value != "" {
			decrypted, err := common.Decrypt(out[i].Value)
			if err != nil {
				return nil, fmt.Errorf("failed to decrypt field %s: %w", out[i].Name, err)
			}
			out[i].Value = decrypted
			out[i].IsEncrypted = false
		}
	}
	return out, nil
}

// TestIntegrationConnectionByConfig tests connectivity using raw config values
// (before the integration is saved). Used by the "Test Connection" button in the add/edit form.
//
// The returned notes are ADVISORY: the connection passed, but something about it
// is worth telling the operator. They are deliberately not errors, because this
// probe's pass/fail is also what decides whether a signal reads as connected on
// the provider-status view (see observability/provider_status.go). Turning an
// advisory finding into a failure there would report working logs, metrics and
// traces as broken.
func TestIntegrationConnectionByConfig(
	ctx *security.RequestContext,
	integrationType string,
	configValues []IntegrationConfigValue,
	accountIds []string,
	source string,
	integrationID string,
) ([]string, error) {
	var notes []string
	if integrationType == "" {
		return nil, errors.New("integration_name is required")
	}

	integration, found := GetIntegrationBySource(integrationType, source)
	if !found {
		return nil, fmt.Errorf("integration type '%s' not registered", integrationType)
	}

	// Secrets the user left masked arrive flagged is_encrypted; swap in the saved values.
	configValues, err := ResolveKeptSecrets(ctx, integrationID, configValues)
	if err != nil {
		return nil, err
	}

	// Edit-flow augmentation: when the user clicks Test Connection on an edit
	// form, they may not have re-typed the API key — the SecretInput shows
	// "✓ Configured" and the UI sends an empty value (omit-to-keep semantics).
	// Without this augmentation the probe would run against a blank secret and
	// fail auth even when the stored secret was still valid. Mirror the
	// equivalent path in CreateIntegrationConfig that injects stored secrets
	// into the validation payload before ValidateConfig runs.
	//
	// Scoped to LLM integrations because the augmentLLMConfigWithStoredSecrets
	// helper knows the LLM secret-shaped prefixes (llm_provider_api_key,
	// llm_provider_access_key, etc.). For non-LLM types this loop is a no-op.
	if integrationType == "llm" && integrationID != "" {
		configValues = augmentLLMConfigWithStoredSecrets(
			ctx.GetContext(),
			ctx.GetSecurityContext().GetTenantId(),
			integrationID,
			configValues,
		)
		// The augmented entries come back encrypted (decrypted only at read).
		// Decrypt them so the per-target probe (which builds clients from raw
		// values) sees the plaintext credentials.
		for i := range configValues {
			if configValues[i].IsEncrypted && configValues[i].Value != "" {
				decrypted, decErr := common.Decrypt(configValues[i].Value)
				if decErr != nil {
					return nil, fmt.Errorf("failed to decrypt stored secret %s: %w", configValues[i].Name, decErr)
				}
				configValues[i].Value = decrypted
				configValues[i].IsEncrypted = false
			}
		}
	}

	// Tenant-scoped integrations (e.g. llm_gateway) have no account concept, so they don't
	// require an account_id nor index into one below.
	accountID := ""
	if len(accountIds) > 0 {
		accountID = accountIds[0]
	}
	if accountRequiredForConnectionTest(integration, integrationType) && accountID == "" {
		return nil, errors.New("at least one account_id is required for connection test")
	}

	// Apply schema defaults so hidden fields like connection_mode are always present
	configValues = applySchemaDefaults(integration, configValues, nil)

	// For proxy integrations, test via relay proxy agent
	if IsProxyIntegration(integrationType, configValues) {
		dsConfig, buildErr := BuildTestDatasourceConfig(integrationType, accountID, configValues)
		if buildErr != nil {
			return nil, fmt.Errorf("failed to build datasource config: %w", buildErr)
		}
		if testErr := relay.TestProxyDatasourceConfig(accountID, dsConfig); testErr != nil {
			return nil, fmt.Errorf("connection test failed: %w", testErr)
		}
		return notes, nil
	}

	// For K8s mode, use the integration's ValidateConfig.
	// Warn if a dual-mode type fell through to K8s validation — this likely means the proxy
	// path was expected but connection_mode was somehow still missing after applying defaults.
	if IsProxyIntegrationType(integrationType) {
		slog.Warn("integrations: dual-mode type routed to K8s validation instead of proxy test",
			"type", integrationType, "source", source)
	}
	if integrationID != "" {
		configValues = append(configValues, IntegrationConfigValue{Name: IntegrationID, Value: integrationID})
		// Like the save path, give ValidateConfig the edited row's name so it can exclude itself.
		if !slices.ContainsFunc(configValues, func(v IntegrationConfigValue) bool { return v.Name == IntegrationConfigName }) {
			name, err := integrationNameByID(ctx, integrationID)
			if err != nil {
				return nil, err
			}
			if name != "" {
				configValues = append(configValues, IntegrationConfigValue{Name: IntegrationConfigName, Value: name})
			}
		}
	}
	validationErrors := integration.ValidateConfig(ctx.GetSecurityContext(), configValues, accountID)
	if len(validationErrors) > 0 {
		return nil, validationErrors[0]
	}

	// If the integration opts into a real connectivity probe (via the
	// TestableIntegration interface), run it on top of structural validation.
	// Today only LLM uses this — for everything else this is a no-op cast and
	// we keep the prior "validation == success" behaviour.
	if multi, ok := integration.(MultiAccountConnectionTester); ok {
		if testErr := multi.TestConnectionForAccounts(ctx, configValues, accountIds); testErr != nil {
			return nil, testErr
		}
	} else if testable, ok := integration.(TestableIntegration); ok {
		if testErr := testable.TestConnection(ctx, configValues, accountID); testErr != nil {
			return nil, testErr
		}
	}

	// Collected only after the probe passes, and only from configValues — which by
	// this point carry the stored secrets an edit-time test leaves masked. Reading
	// the raw request instead would report a blanked-out field as unset.
	if noter, ok := integration.(ConnectionNoter); ok {
		notes = append(notes, noter.ConnectionNotes(ctx, configValues, accountID)...)
	}

	return notes, nil
}

// TestIntegrationConnection tests connectivity for an existing integration by ID.
// It fetches the integration config, decrypts encrypted values, and runs the
// integration's ValidateConfig (for K8s mode) or proxy connectivity test (for vm_agent mode).
func TestIntegrationConnection(ctx *security.RequestContext, integrationID string) error {
	return testIntegrationConnection(ctx, integrationID, "", false)
}

// TestIntegrationConnectionForAccount tests a saved integration through one
// exact linked account. The account is independently authorized here so callers
// cannot accidentally fall back to a different linked account during an active
// connection probe.
func TestIntegrationConnectionForAccount(ctx *security.RequestContext, integrationID, accountID string) error {
	if accountID == "" {
		return errors.New("integrations: account_id is required")
	}
	if !ctx.GetSecurityContext().CanAccessAccount(accountID, security.SecurityAccessTypeRead) {
		return errors.New("integrations: connection test is not permitted")
	}
	return testIntegrationConnection(ctx, integrationID, accountID, false)
}

// ErrConnectionTestNotSupported means structural configuration validation passed,
// but the integration has no active provider or proxy connectivity probe.
var ErrConnectionTestNotSupported = errors.New("integration connection test is not supported")

// DiagnoseIntegrationConnectionForAccount requires an active connectivity probe.
// Unlike the UI compatibility path above, validation alone is not reported as a
// successful connection test.
func DiagnoseIntegrationConnectionForAccount(ctx *security.RequestContext, integrationID, accountID string) error {
	if accountID == "" {
		return errors.New("integrations: account_id is required")
	}
	if !ctx.GetSecurityContext().CanAccessAccount(accountID, security.SecurityAccessTypeRead) {
		return errors.New("integrations: connection test is not permitted")
	}
	return testIntegrationConnection(ctx, integrationID, accountID, true)
}

func testIntegrationConnection(ctx *security.RequestContext, integrationID, requestedAccountID string, requireActiveProbe bool) error {
	if integrationID == "" {
		return errors.New("integrations: integration_id is required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("failed to get database manager: %w", err)
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()

	// Fetch integration record
	var integrationType, integrationSource, integrationName string
	err = dbms.Db.QueryRow(`
		SELECT type::text, source::text, COALESCE(name::text, '')
		FROM integrations
		WHERE id = $1 AND tenant_id = $2
	`, integrationID, tenantID).Scan(&integrationType, &integrationSource, &integrationName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("integration not found")
		}
		return fmt.Errorf("failed to query integration: %w", err)
	}

	integration, found := GetIntegrationBySource(integrationType, integrationSource)
	if !found {
		return fmt.Errorf("integration type '%s' not registered", integrationType)
	}

	// Fetch config values
	configRows, err := dbms.Db.Queryx(`
		SELECT name::text, value::text, is_encrypted
		FROM integration_config_values
		WHERE integration_id = $1
	`, integrationID)
	if err != nil {
		return fmt.Errorf("failed to query config values: %w", err)
	}
	defer func() {
		if cerr := configRows.Close(); cerr != nil {
			slog.Error("integrations: failed to close config rows", "error", cerr)
		}
	}()

	var configValues []IntegrationConfigValue
	for configRows.Next() {
		var cv IntegrationConfigValue
		if err := configRows.Scan(&cv.Name, &cv.Value, &cv.IsEncrypted); err != nil {
			return fmt.Errorf("failed to scan config value: %w", err)
		}
		configValues = append(configValues, cv)
	}

	// Decrypt encrypted values
	for i := range configValues {
		if configValues[i].IsEncrypted && configValues[i].Value != "" {
			decrypted, decErr := common.Decrypt(configValues[i].Value)
			if decErr != nil {
				return fmt.Errorf("failed to decrypt field %s: %w", configValues[i].Name, decErr)
			}
			configValues[i].Value = decrypted
			configValues[i].IsEncrypted = false
		}
	}

	// Fetch associated account IDs
	accountRows, err := dbms.Db.Queryx(`
		SELECT cloud_account_id::text
		FROM integrations_cloud_accounts
		WHERE integration_id = $1
	`, integrationID)
	if err != nil {
		return fmt.Errorf("failed to query account mappings: %w", err)
	}
	defer func() {
		if cerr := accountRows.Close(); cerr != nil {
			slog.Error("integrations: failed to close account rows", "error", cerr)
		}
	}()

	var accountIDs []string
	for accountRows.Next() {
		var accID string
		if err := accountRows.Scan(&accID); err != nil {
			return fmt.Errorf("failed to scan account ID: %w", err)
		}
		accountIDs = append(accountIDs, accID)
	}

	// Tenant-scoped integrations (messaging, ticketing, llm_gateway) have no
	// cloud-account mapping, so an empty list is expected for them.
	testAccountID := ""
	if len(accountIDs) > 0 {
		testAccountID = accountIDs[0]
	} else if !isTenantScoped(integration) {
		return errors.New("no accounts associated with this integration")
	}
	if requestedAccountID != "" {
		linked := false
		for _, accountID := range accountIDs {
			if accountID == requestedAccountID {
				linked = true
				break
			}
		}
		if !linked {
			return errors.New("integrations: connection test is not permitted")
		}
		testAccountID = requestedAccountID
	}

	// Surface the name to ValidateConfig / TestConnection (as CreateIntegrationConfig
	// does); some probes name the target in their output.
	if integrationName != "" {
		configValues = append(configValues, IntegrationConfigValue{Name: IntegrationConfigName, Value: integrationName})
	}

	// Apply schema defaults so hidden fields like connection_mode are always present
	configValues = applySchemaDefaults(integration, configValues, nil)

	// For proxy integrations, test via relay proxy agent
	if IsProxyIntegration(integrationType, configValues) {
		dsConfig, buildErr := BuildTestDatasourceConfig(integrationType, testAccountID, configValues)
		if buildErr != nil {
			return fmt.Errorf("failed to build datasource config: %w", buildErr)
		}
		if testErr := relay.TestProxyDatasourceConfig(testAccountID, dsConfig); testErr != nil {
			return fmt.Errorf("connection test failed: %w", testErr)
		}
		return nil
	}

	// For K8s mode, use the integration's ValidateConfig.
	if IsProxyIntegrationType(integrationType) {
		slog.Warn("integrations: dual-mode type routed to K8s validation instead of proxy test",
			"type", integrationType, "integration_id", integrationID)
	}
	validationErrors := integration.ValidateConfig(ctx.GetSecurityContext(), configValues, testAccountID)
	if len(validationErrors) > 0 {
		return validationErrors[0]
	}

	if testable, ok := integration.(TestableIntegration); ok {
		if testErr := testable.TestConnection(ctx, configValues, testAccountID); testErr != nil {
			return testErr
		}
		return nil
	}
	if requireActiveProbe {
		return ErrConnectionTestNotSupported
	}

	return nil
}

func IntegrationConfigs(context *security.RequestContext, integrationName string, source string) (IntegrationSchema, error) {
	if integrationName == "" {
		return IntegrationSchema{}, errors.New("integrations: integrationName is required")
	}

	integration, found := GetIntegrationBySource(integrationName, source)
	if !found {
		slog.Error("integrations: not found")
		return IntegrationSchema{}, errors.New("integrations: not found")
	}

	schema := integration.ConfigSchema()
	schema.Category = integration.Category()
	if describer, ok := integration.(WebhookLabelDescriber); ok {
		help := describer.WebhookLabelHelp()
		schema.WebhookLabelHelp = &help
	}
	// Same injection CreateIntegrationConfig applies, so the schema the form is built
	// from lists exactly the keys a save will accept. Without it the form would have no
	// way to know the shared log blobs are allowed.
	schema = injectSharedLogConfigProperties(schema, integration.Category())
	return schema, nil
}

func GetIntegrationByConfigNameValues(
	context *security.RequestContext,
	accountId string,
	configName string,
	configValue string,
) (*IntegrationDto, error) {
	if configName == "" || configValue == "" {
		return nil, errors.New("integrations: configName and configValue are required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("integrations: failed to get database manager", "error", err)
		return nil, err
	}

	var rows *sqlx.Rows

	if configName == DefaultLogProvider || configName == DefaultTraceProvider || configName == DefaultMetricsProvider || configName == DefaultLLMProvider {
		column := ""
		switch configName {
		case DefaultLogProvider:
			column = "default_log_provider"
		case DefaultTraceProvider:
			column = "default_traces_provider"
		case DefaultMetricsProvider:
			column = "default_metrics_provider"
		case DefaultLLMProvider:
			column = "default_llm_provider"
		}

		// Use BuildInClause to safely interpolate values into the query string
		// instead of using parameterized queries ($1, $2, $3) which trigger
		// lib/pq unnamed prepared statements that collide under concurrent goroutines.
		//
		// Ordered so that, when two links hold the default (a UI save racing a
		// k8s collector heartbeat, which the next heartbeat undoes), the answer is
		// the user's choice every time: one set from the UI (user_set_defaults),
		// then a user-sourced integration, then a fixed tie-break.
		rows, err = dbms.Db.Queryx(fmt.Sprintf(`
			SELECT i.id, i.name, i.source, i.type
			FROM integrations i
			JOIN integrations_cloud_accounts ica
				ON i.id = ica.integration_id
			WHERE ica.cloud_account_id = %s
			AND ica.%s = %s
			AND i.tenant_id = %s
			AND i.status != 'disabled'
			ORDER BY ('%s' = ANY(ica.user_set_defaults)) DESC, (i.source = 'user') DESC, i.id
			LIMIT 1
		`, dbms.BuildInClause(accountId), column, dbms.BuildInClause(configValue), dbms.BuildInClause(context.GetSecurityContext().GetTenantId()), column))
	} else {
		rows, err = dbms.Db.Queryx(fmt.Sprintf(`
			SELECT i.id, i.name, i.source, i.type
			FROM integrations i
			JOIN integrations_cloud_accounts ica
				ON i.id = ica.integration_id
			JOIN integration_config_values icv
				ON i.id = icv.integration_id
			WHERE ica.cloud_account_id = %s
			AND icv.name = %s
			AND icv.value = %s
			AND i.tenant_id = %s
			AND i.status != 'disabled'
			LIMIT 1
		`, dbms.BuildInClause(accountId), dbms.BuildInClause(configName), dbms.BuildInClause(configValue), dbms.BuildInClause(context.GetSecurityContext().GetTenantId())))
	}

	if err != nil {
		context.GetLogger().Error("integrations: failed to get integration by config values", "error", err)
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close integration by config values result", "error", cerr)
		}
	}()

	if rows.Next() {
		var integration IntegrationDto
		if err := rows.Scan(
			&integration.Id,
			&integration.Name,
			&integration.Source,
			&integration.Type,
		); err != nil {
			return nil, err
		}
		integration.Configs = []IntegrationConfigValue{}
		integration.Tags = map[string]any{}
		integration.Schema = IntegrationSchema{}

		return &integration, nil
	}

	return nil, nil
}

// ListActiveIntegrationsForAccount returns every active (non-disabled)
// integration linked to the given cloud account for the caller's tenant.
// Only identity columns (id, name, source, type) are populated — config
// values are intentionally not loaded since callers of this list path only
// need the type/source pair (e.g. to enumerate available observability
// providers). Mirrors the `status != 'disabled'` active-filter used by the
// other read paths in this file.
func ListActiveIntegrationsForAccount(
	context *security.RequestContext,
	accountId string,
) ([]IntegrationDto, error) {
	integrations := []IntegrationDto{}

	if accountId == "" {
		return integrations, errors.New("integrations: accountId is required")
	}

	tenantId := context.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return integrations, errors.New("integrations: tenant id is required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("integrations: failed to get database manager", "error", err)
		return integrations, err
	}

	// String interpolation via BuildInClause (not $1/$2) to avoid lib/pq
	// unnamed prepared-statement collisions under concurrent goroutines —
	// same rationale as ListIntegrationConfigs / GetIntegrationByConfigNameValues.
	rows, err := dbms.Db.Queryx(fmt.Sprintf(`
		SELECT i.id::text, i.name::text, i.source::text, i.type::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica
			ON i.id = ica.integration_id
		WHERE ica.cloud_account_id = %s
		  AND i.tenant_id = %s
		  AND i.status != 'disabled'
	`, dbms.BuildInClause(accountId), dbms.BuildInClause(tenantId)))
	if err != nil {
		context.GetLogger().Error("integrations: failed to list active integrations for account", "error", err)
		return integrations, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			context.GetLogger().Error("integrations: failed to close active integrations result", "error", cerr)
		}
	}()

	for rows.Next() {
		var id, name, source, integrationType string
		if err := rows.Scan(&id, &name, &source, &integrationType); err != nil {
			context.GetLogger().Error("integrations: failed to scan active integration row", "error", err)
			return integrations, err
		}
		integrations = append(integrations, IntegrationDto{
			Id:      id,
			Name:    name,
			Source:  source,
			Type:    integrationType,
			Configs: []IntegrationConfigValue{},
			Tags:    map[string]any{},
		})
	}
	if err := rows.Err(); err != nil {
		context.GetLogger().Error("integrations: error iterating active integration rows", "error", err)
		return integrations, err
	}

	return integrations, nil
}

// ListActiveIntegrationsByTypeWithConfigs returns the active integrations of one
// type linked to an account, oldest first, each carrying only the config values
// named in configNames — in ONE query, so a caller deciding how to reach every
// candidate (k8s secret or VM agent) pays one round trip rather than one per
// value per row. Values are returned as stored; encrypted ones stay encrypted.
func ListActiveIntegrationsByTypeWithConfigs(
	context *security.RequestContext,
	accountId string,
	integrationType string,
	configNames []string,
) ([]IntegrationDto, error) {
	integrations := []IntegrationDto{}
	if accountId == "" || integrationType == "" {
		return integrations, errors.New("integrations: accountId and integrationType are required")
	}
	tenantId := context.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return integrations, errors.New("integrations: tenant id is required")
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return integrations, err
	}

	// A config filter that matches nothing keeps the LEFT JOIN's shape when no
	// names are asked for. BuildInClause, as elsewhere in this file, to avoid
	// lib/pq unnamed prepared-statement collisions under concurrent goroutines.
	names := make([]any, 0, len(configNames))
	for _, n := range configNames {
		names = append(names, n)
	}
	nameFilter := "false"
	if len(names) > 0 {
		nameFilter = "icv.name IN (" + dbms.BuildInClause(names...) + ")"
	}
	rows, err := dbms.Db.Queryx(fmt.Sprintf(`
		SELECT i.id::text, i.name::text, i.source::text, i.type::text,
		       COALESCE(icv.name, '')::text, COALESCE(icv.value, '')::text, COALESCE(icv.is_encrypted, false)
		FROM integrations i
		JOIN integrations_cloud_accounts ica
			ON i.id = ica.integration_id
		LEFT JOIN integration_config_values icv
			ON icv.integration_id = i.id AND %s
		WHERE ica.cloud_account_id = %s
		  AND i.type = %s
		  AND i.tenant_id = %s
		  AND i.status != 'disabled'
		ORDER BY i.created_at, i.id
	`, nameFilter, dbms.BuildInClause(accountId), dbms.BuildInClause(integrationType), dbms.BuildInClause(tenantId)))
	if err != nil {
		context.GetLogger().Error("integrations: failed to list integrations with configs", "error", err)
		return integrations, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			context.GetLogger().Error("integrations: failed to close integrations with configs result", "error", cerr)
		}
	}()

	// One row per (integration, config value); an integration linked to the
	// account under two link roles arrives twice, so both are folded by id.
	index := map[string]int{}
	seenConfig := map[string]bool{}
	for rows.Next() {
		var id, name, source, iType, cfgName, cfgValue string
		var encrypted bool
		if err := rows.Scan(&id, &name, &source, &iType, &cfgName, &cfgValue, &encrypted); err != nil {
			return integrations, err
		}
		pos, ok := index[id]
		if !ok {
			pos = len(integrations)
			index[id] = pos
			integrations = append(integrations, IntegrationDto{
				Id: id, Name: name, Source: source, Type: iType,
				Configs: []IntegrationConfigValue{}, Tags: map[string]any{},
			})
		}
		if cfgName == "" || seenConfig[id+"\x00"+cfgName] {
			continue
		}
		seenConfig[id+"\x00"+cfgName] = true
		integrations[pos].Configs = append(integrations[pos].Configs, IntegrationConfigValue{Name: cfgName, Value: cfgValue, IsEncrypted: encrypted})
	}
	return integrations, rows.Err()
}

// cachedIntegrationByType reads the shared by-type cache, evicting an expired
// entry as it goes. Both by-type lookups use it so InvalidateIntegrationCache
// keeps clearing every variant after an integration is created or edited.
func cachedIntegrationByType(cacheKey string) (*IntegrationDto, bool) {
	integrationByTypeCache.RLock()
	entry, ok := integrationByTypeCache.entries[cacheKey]
	if ok && time.Now().Before(entry.expiresAt) {
		integrationByTypeCache.RUnlock()
		return entry.value, true
	}
	integrationByTypeCache.RUnlock()
	if !ok {
		return nil, false
	}
	integrationByTypeCache.Lock()
	if e, exists := integrationByTypeCache.entries[cacheKey]; exists && time.Now().After(e.expiresAt) {
		delete(integrationByTypeCache.entries, cacheKey)
	}
	integrationByTypeCache.Unlock()
	return nil, false
}

func storeIntegrationByType(cacheKey string, value *IntegrationDto) {
	integrationByTypeCache.Lock()
	integrationByTypeCache.entries[cacheKey] = integrationCacheEntry{
		value:     value,
		expiresAt: time.Now().Add(integrationCacheTTL),
	}
	integrationByTypeCache.Unlock()
}

// defaultProviderColumns are the integrations_cloud_accounts flags that record
// which integration an account chose for each kind of telemetry. Only these
// names may be interpolated into the ordering below.
var defaultProviderColumns = map[string]bool{
	"default_log_provider":     true,
	"default_traces_provider":  true,
	"default_metrics_provider": true,
	"default_llm_provider":     true,
}

// GetIntegrationByTypePreferringDefault returns the account's integration of the
// given type, preferring the one the account actually selected for this kind of
// telemetry (defaultColumn, e.g. default_metrics_provider).
//
// An account can hold two integrations of one type: the k8s agent registers its
// own Prometheus (and Chronosphere) row, carrying no URL or credentials, beside
// a connection somebody added by hand. Picking between them by source alone
// would override the operator's own choice, so the flag they set decides and
// the hand-added row is only a tie-break for when nothing is flagged.
//
// Kept separate from GetIntegrationByType because that one is shared with
// callers — dashboards resolving a datasource, for instance — that have no
// notion of a default telemetry provider and must keep their existing order.
func GetIntegrationByTypePreferringDefault(
	context *security.RequestContext,
	accountId string,
	integrationType string,
	defaultColumn string,
) (*IntegrationDto, error) {
	if !defaultProviderColumns[defaultColumn] {
		// Nothing to prefer by — behave exactly like the shared lookup.
		return GetIntegrationByType(context, accountId, integrationType)
	}

	// Same TTL cache as the shared lookup: the knowledge-graph sweep resolves a
	// provider once per load balancer and per DNS record, so an uncached join
	// here would be one query per resource. The column is part of the key, so
	// this can never serve the differently-ordered row the shared lookup cached.
	cacheKey := accountId + ":" + integrationType + ":" +
		context.GetSecurityContext().GetTenantId() + ":default=" + defaultColumn
	cacheable := !IsMsTeamsOwnedType(integrationType)
	if value, ok := cachedIntegrationByType(cacheKey); cacheable && ok {
		return value, nil
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}

	// BuildInClause for the values, as elsewhere in this file: parameterized
	// queries here trigger lib/pq unnamed prepared statements that collide under
	// concurrent goroutines. defaultColumn is allow-listed above, never a value.
	rows, err := dbms.Db.Queryx(fmt.Sprintf(`
        SELECT i.id, i.name, i.source, i.type
        FROM integrations i
        JOIN integrations_cloud_accounts ica
            ON i.id = ica.integration_id
        WHERE ica.cloud_account_id = %s
        AND i.type = %s
        AND i.tenant_id = %s
        AND i.status != 'disabled'
        ORDER BY (ica.%s = true) DESC,
                 CASE WHEN i.source = 'user' THEN 0 ELSE 1 END
        LIMIT 1
    `, dbms.BuildInClause(accountId), dbms.BuildInClause(integrationType),
		dbms.BuildInClause(context.GetSecurityContext().GetTenantId()), defaultColumn))
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close integration by type result", "error", cerr)
		}
	}()

	var result *IntegrationDto
	if rows.Next() {
		var integration IntegrationDto
		if err := rows.Scan(&integration.Id, &integration.Name, &integration.Source, &integration.Type); err != nil {
			return nil, err
		}
		result = &integration
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if cacheable {
		storeIntegrationByType(cacheKey, result)
	}
	return result, nil
}

func GetIntegrationByType(
	context *security.RequestContext,
	accountId string,
	integrationType string,
) (*IntegrationDto, error) {
	// Check cache first. notifications-server writes the Microsoft Teams types,
	// so a cached answer for them could outlive the row.
	cacheKey := accountId + ":" + integrationType + ":" + context.GetSecurityContext().GetTenantId()
	cacheable := !IsMsTeamsOwnedType(integrationType)
	integrationByTypeCache.RLock()
	if entry, ok := integrationByTypeCache.entries[cacheKey]; cacheable && ok {
		if time.Now().Before(entry.expiresAt) {
			integrationByTypeCache.RUnlock()
			return entry.value, nil
		}
		// Expired — evict the stale entry
		integrationByTypeCache.RUnlock()
		integrationByTypeCache.Lock()
		if e, exists := integrationByTypeCache.entries[cacheKey]; exists && time.Now().After(e.expiresAt) {
			delete(integrationByTypeCache.entries, cacheKey)
		}
		integrationByTypeCache.Unlock()
	} else {
		integrationByTypeCache.RUnlock()
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}

	rows, err := dbms.Db.Queryx(`
        SELECT i.id, i.name, i.source, i.type
        FROM integrations i
        JOIN integrations_cloud_accounts ica
            ON i.id = ica.integration_id
        WHERE ica.cloud_account_id = $1
        AND i.type = $2
        AND i.tenant_id = $3
        AND i.status != 'disabled'
        LIMIT 1
    `, accountId, integrationType, context.GetSecurityContext().GetTenantId())

	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close integration cloud accounts values result", "error", cerr)
		}
	}()

	var result *IntegrationDto
	if rows.Next() {
		var integration IntegrationDto
		if err := rows.Scan(
			&integration.Id,
			&integration.Name,
			&integration.Source,
			&integration.Type,
		); err != nil {
			return nil, err
		}
		integration.Configs = []IntegrationConfigValue{}
		integration.Tags = map[string]any{}
		integration.Schema = IntegrationSchema{}
		result = &integration
	}

	// Cache the result (including nil)
	if cacheable {
		integrationByTypeCache.Lock()
		integrationByTypeCache.entries[cacheKey] = integrationCacheEntry{
			value:     result,
			expiresAt: time.Now().Add(integrationCacheTTL),
		}
		integrationByTypeCache.Unlock()
	}

	return result, nil
}

// HasAccountSourceIntegration reports whether an integration of the given type
// and source is linked to the account.
func HasAccountSourceIntegration(
	context *security.RequestContext,
	accountId string,
	integrationType string,
	source string,
) (bool, error) {
	if context == nil || context.GetSecurityContext() == nil {
		return false, errors.New("integrations: request context and security context are required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}

	query := `
		SELECT EXISTS (
			SELECT 1
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
			WHERE ica.cloud_account_id = $1
			  AND i.tenant_id = $2
			  AND i.type = $3
			  AND i.source = $4
		)`
	args := []any{accountId, context.GetSecurityContext().GetTenantId(), integrationType, source}

	var exists bool
	err = dbms.Db.Get(&exists, query, args...)
	if err != nil {
		context.GetLogger().Error("integrations: failed to check account-source integration existence",
			"account_id", accountId, "type", integrationType, "source", source, "error", err)
		return false, err
	}
	return exists, nil
}

// AgentIntegrationUserDisabledConfigName names the integration_config_values row
// that records a user's Disable of an agent-source integration. The collector
// reads it on every heartbeat to set the row's status, so the name is shared
// with collector-server/k8s-collector/app/handlers/telemetry_handler.py.
const AgentIntegrationUserDisabledConfigName = "user_disabled"

// AgentIntegrationState answers, for one account and the agent's own
// integration of one type (the row the collector registers under the provider's
// name; datasources the relay registers under their own name are not it), the
// two questions that shared row cannot answer by its status:
//
//   - configured: the account is linked to that integration, and no user has
//     disabled it. The link is kept while the cluster's agent names the provider,
//     whether the provider is up or down.
//   - usable: configured, and the account's own agent is connected and reports
//     at least one of healthFlags true in its connection_status.
//
// Both are read straight from the database. The row's status is deliberately
// not consulted: it is tenant-wide, and an older collector wrote it from
// whichever cluster reported last.
func AgentIntegrationState(
	context *security.RequestContext,
	accountId string,
	integrationType string,
	healthFlags ...string,
) (configured bool, usable bool, err error) {
	if context == nil || context.GetSecurityContext() == nil {
		return false, false, errors.New("integrations: request context and security context are required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, false, err
	}

	query := `
		WITH linked AS (
			SELECT ica.cloud_account_id
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
			WHERE ica.cloud_account_id = $1
			  AND i.tenant_id = $2
			  AND i.type = $3
			  AND i.name = i.type
			  AND i.source = 'agent'
			  AND NOT EXISTS (
				SELECT 1 FROM integration_config_values m
				WHERE m.integration_id = i.id AND m.name = $4
			  )
		)
		SELECT
			EXISTS (SELECT 1 FROM linked),
			EXISTS (
				SELECT 1
				FROM linked l
				JOIN agent a ON a.cloud_account_id = l.cloud_account_id AND a.type != 'proxy'
				WHERE a.status = 'CONNECTED'
				  AND EXISTS (
					SELECT 1 FROM unnest($5::text[]) AS flag
					WHERE a.connection_status ->> flag = 'true'
				  )
			)`
	args := []any{
		accountId, context.GetSecurityContext().GetTenantId(), integrationType,
		AgentIntegrationUserDisabledConfigName, pq.Array(healthFlags),
	}

	if err = dbms.Db.QueryRowx(query, args...).Scan(&configured, &usable); err != nil {
		context.GetLogger().Error("integrations: failed to read agent integration state",
			"account_id", accountId, "type", integrationType, "error", err)
		return false, false, err
	}
	return configured, usable, nil
}

// AgentStatusFlagOn reports whether the account's agent reports key as true in its
// connection_status. A key an older agent never sends reads as false. Read from the
// row, not the 15-minute agent details cache, so a change counts at the agent's next
// heartbeat.
func AgentStatusFlagOn(context *security.RequestContext, accountId, key string) (bool, error) {
	if context == nil || context.GetSecurityContext() == nil {
		return false, errors.New("integrations: request context and security context are required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}

	const query = `
		SELECT EXISTS (
			SELECT 1
			FROM agent a
			JOIN cloud_accounts ca ON ca.id = a.cloud_account_id
			WHERE a.cloud_account_id = $1
			  AND ca.tenant = $2
			  AND a.type != 'proxy'
			  AND a.connection_status ->> $3 = 'true'
		)`
	var on bool
	if err = dbms.Db.QueryRowx(query, accountId, context.GetSecurityContext().GetTenantId(), key).Scan(&on); err != nil {
		context.GetLogger().Error("integrations: failed to read agent status flag",
			"account_id", accountId, "key", key, "error", err)
		return false, err
	}
	return on, nil
}

// GetIntegrationConfigValueByName returns the value of a single config entry
// for the given integration. Returns an empty string (no error) when the
// entry is not present. Encrypted values are returned as stored (encrypted);
// callers that need plaintext must decrypt themselves.
func GetIntegrationConfigValueByName(
	ctx *security.RequestContext,
	integrationId string,
	name string,
) (string, error) {
	if integrationId == "" || name == "" {
		return "", nil
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", err
	}
	var value string
	row := dbms.Db.QueryRowx(`
        SELECT value
        FROM integration_config_values
        WHERE integration_id = $1 AND name = $2
        LIMIT 1
    `, integrationId, name)
	if err := row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return value, nil
}
