package core

import "nudgebee/services/security"

type IntegrationCategory string

const (
	IntegrationCategoryMessagingQueue        IntegrationCategory = "messaging_queue"
	IntegrationCategoryDatabase              IntegrationCategory = "database"
	IntegrationCategoryLog                   IntegrationCategory = "log"
	IntegrationCategoryTrace                 IntegrationCategory = "trace"
	IntegrationCategoryMetrics               IntegrationCategory = "metrics"
	IntegrationCategoryIncidentWebhook       IntegrationCategory = "incident_webhook"
	IntegrationCategoryDocs                  IntegrationCategory = "docs"
	IntegrationCategoryObservabilityPlatform IntegrationCategory = "observability_platform"
	IntegrationCategoryCICD                  IntegrationCategory = "ci_cd"
	IntegrationLLM                           IntegrationCategory = "llm"
	IntegrationCategoryTicketing             IntegrationCategory = "ticketing"
	IntegrationCategoryProxy                 IntegrationCategory = "proxy"
	IntegrationCategoryMessaging             IntegrationCategory = "messaging"
)

// IsTenantScoped reports whether integrations of this category bind to a
// tenant directly rather than to a (tenant, cloud_account) pair. Tenant-scoped
// integrations accept empty accountIds in CreateIntegrationConfig.
func (c IntegrationCategory) IsTenantScoped() bool {
	switch c {
	case IntegrationCategoryTicketing, IntegrationCategoryMessaging:
		return true
	}
	return false
}

type Integration interface {
	Name() string
	Category() IntegrationCategory
	ValidateConfig(ctx *security.SecurityContext, values []IntegrationConfigValue, accountId string) []error
	ConfigSchema() IntegrationSchema
}

// TestableIntegration is an optional capability an Integration may implement to
// provide a real live-connectivity probe distinct from structural ValidateConfig.
// TestIntegrationConnectionByConfig will type-assert to this interface after
// ValidateConfig passes and invoke TestConnection if present. Implementations
// MUST NOT mutate the configuration and SHOULD be fast (a few seconds at most).
type TestableIntegration interface {
	TestConnection(ctx *security.RequestContext, values []IntegrationConfigValue, accountId string) error
}

// ConnectionNoter is an optional capability for an integration whose connection
// test can pass while something about the connection is still worth reporting.
//
// It exists because TestConnection answers one boolean for a service that may
// have several independent surfaces. CubeAPM is the case in point: queries and
// alert-rule management answer on different ports with different credentials, so
// a working query path says nothing about whether alert rules can be managed.
// Failing the test on the second surface is not an option — the same probe backs
// the provider-status view, where a failure marks logs, metrics and traces
// disconnected.
//
// Notes are returned only when the connection test itself passed, and must never
// be used to signal that the integration is unusable. That is what an error is for.
type ConnectionNoter interface {
	ConnectionNotes(ctx *security.RequestContext, values []IntegrationConfigValue, accountId string) []string
}

// MultiAccountConnectionTester: a connection test that needs every account the config is
// saved for, not just the first (LLM: a referenced fallback resolves per account).
type MultiAccountConnectionTester interface {
	TestConnectionForAccounts(ctx *security.RequestContext, values []IntegrationConfigValue, accountIds []string) error
}

// TenantScopedIntegration is an optional capability an Integration may implement to
// declare that it binds to the tenant directly and needs NO cloud-account mapping (no
// account_id). The generic create + connection-test paths skip the account_id requirement
// for these — e.g. llm_gateway resolves credentials per-tenant and has no account concept.
// This is the per-integration counterpart to IntegrationCategory.IsTenantScoped (which
// scopes whole categories like ticketing/messaging); an integration is treated as
// tenant-scoped if EITHER says so. Default (interface not implemented) = account-scoped,
// so existing integrations are unaffected.
type TenantScopedIntegration interface {
	TenantScoped() bool
}

// ConfigNormalizer is an optional capability an Integration may implement to
// rewrite user input into the canonical form every consumer of the stored
// config reads (e.g. a pasted page URL into the page ID). CreateIntegrationConfig
// invokes it on decrypted values before ValidateConfig, and persists the
// rewritten values. Implementations must be idempotent: canonical input must
// pass through unchanged, because the hook runs once per account.
type ConfigNormalizer interface {
	NormalizeConfig(ctx *security.SecurityContext, values []IntegrationConfigValue) error
}

type IntegrationSchemaType string

const (
	ToolSchemaTypeString  IntegrationSchemaType = "string"
	ToolSchemaTypeInteger IntegrationSchemaType = "integer"
	ToolSchemaTypeNumber  IntegrationSchemaType = "number"
	ToolSchemaTypeBoolean IntegrationSchemaType = "boolean"
	ToolSchemaTypeObject  IntegrationSchemaType = "object"
	ToolSchemaTypeArray   IntegrationSchemaType = "array"
)

type IntegrationSchemaProperty struct {
	Type IntegrationSchemaType `json:"type"`
	// DisplayName overrides the field label, which otherwise title-cases the
	// property key. Use it when the storage key is not the clearest name for
	// the user (e.g. page_trees -> "Limit to pages"); the key itself is a
	// stored contract and must not be renamed to improve wording.
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	// SearchPlaceholder overrides the placeholder inside a picker's search box.
	// Only meaningful on fields rendered as a dropdown.
	SearchPlaceholder string         `json:"search_placeholder,omitempty"`
	Items             map[string]any `json:"items,omitempty"`
	Enum              []any          `json:"enum,omitempty"`
	Default           any            `json:"default,omitempty"`
	Pattern           string         `json:"pattern,omitempty"`
	IsEncrypted       bool           `json:"is_encrypted,omitempty"`
	AutoGenerateFunc  string         `json:"auto_generate_func,omitempty"`
	// DependsOn lists other field names whose values are inputs to
	// AutoGenerateFunc. The frontend watches these fields and refetches the
	// autogen options when any of them changes. Used for cascading dropdowns
	// (e.g. column-name suggestions that depend on host/database/table).
	DependsOn    []string       `json:"depends_on,omitempty"`
	RequiredWhen map[string]any `json:"required_when,omitempty"`
	ShowWhen     map[string]any `json:"show_when,omitempty"`
	Priority     int            `json:"priority,omitempty"`
	AllowEdit    bool           `json:"allow_edit,omitempty"`
	Hidden       bool           `json:"hidden,omitempty"`
	Multiline    bool           `json:"multiline,omitempty"`
	// Widget names a custom frontend renderer for this field, overriding the default
	// input for its Type (which is unchanged, so the stored value + validation still
	// apply). E.g. "model_alias_list" renders a string field of comma-joined
	// `alias=served` entries as a two-column name → served-model editor.
	Widget     string `json:"widget,omitempty"`
	IsTestable bool   `json:"is_testable,omitempty"`
	// SingleSelect, on an array-typed property with auto_generate_func='listAccounts',
	// tells the frontend to render a single-select dropdown instead of the default
	// multi-select. Used for integrations that bind 1:1 to an account (e.g.
	// workflow_webhook, which is bound to one workflow per row).
	SingleSelect bool `json:"single_select,omitempty"`
	// PerAccountOnly, on a default-provider flag, means the flag is only ever set
	// for one linked account at a time: a save must send a per-account JSON map
	// ({"<account id>":"true"}), and a single value, which the save would apply to
	// every linked account, is refused. For an integration shared by many accounts
	// (one ScienceLogic SL1 serving a service provider's customers), where making
	// it every linked account's default by accident would move each customer's
	// pages onto it. Such a property must not declare a Default either, or
	// applySchemaDefaults would inject that single value on every save.
	PerAccountOnly bool `json:"per_account_only,omitempty"`
	// Advanced moves the field into the form's collapsed "Advanced Settings"
	// section, for options most users never touch. The field is still part of
	// the schema and is validated and stored like any other.
	Advanced bool `json:"advanced,omitempty"`
}

// WebhookLabelSource is one row of an incident webhook's label help: a label name
// account mapping can match on, and the payload field it is read from. A Label
// written with angle brackets (`<alert label>`, `tag_<name>`) stands for a family of
// names rather than one literal name.
type WebhookLabelSource struct {
	Label  string `json:"label"`
	Source string `json:"source"`
}

// WebhookLabelHelp tells the integration form which label names an incident webhook
// produces, so account mapping and webhook label mapping are not configured blind.
// Labels lists the common names, not every name the parser can set. Notes carry what
// a user would otherwise get wrong, such as a field that looks like a label and is not.
type WebhookLabelHelp struct {
	Summary string               `json:"summary"`
	Labels  []WebhookLabelSource `json:"labels,omitempty"`
	Notes   []string             `json:"notes,omitempty"`
}

// WebhookLabelDescriber is implemented by every incident webhook integration, next
// to the parser that builds its labels. Keep it in step with that parser: it is the
// only place a user learns which names to type.
type WebhookLabelDescriber interface {
	WebhookLabelHelp() WebhookLabelHelp
}

type IntegrationSchema struct {
	Type IntegrationSchemaType `json:"type"`
	// Category mirrors the owning integration's Category(). Surfaced to the
	// frontend so the account_id dropdown can pick the right account list:
	// webhook integrations (incident_webhook) route alerts to any account and
	// show all of them, while relay/agent integrations target a K8s cluster and
	// must exclude cloud accounts. Populated in IntegrationConfigs, not by each
	// ConfigSchema().
	Category IntegrationCategory `json:"category,omitempty"`
	// WebhookLabelHelp is set for incident webhooks only. Populated in
	// IntegrationConfigs from the integration's WebhookLabelDescriber.
	WebhookLabelHelp *WebhookLabelHelp `json:"webhook_label_help,omitempty"`
	// Description is an optional schema-level notice rendered as a banner
	// above the form. Useful for integration-specific prerequisites the user
	// must satisfy (e.g. "the source table must be time-partitioned").
	Description  string                               `json:"description,omitempty"`
	Properties   map[string]IntegrationSchemaProperty `json:"properties"`
	Required     []string                             `json:"required,omitempty"`
	Testable     bool                                 `json:"testable,omitempty"`
	TestableWhen map[string]any                       `json:"testable_when,omitempty"`
}

type IntegrationConfigValue struct {
	Name        string `json:"name" db:"name"`
	Value       string `json:"value" db:"value"`
	IsEncrypted bool   `json:"is_encrypted,omitempty" db:"is_encrypted"`
}
