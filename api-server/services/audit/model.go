package audit

import (
	"encoding/json"
	"nudgebee/services/common"
	"time"
)

type EventCategory string

const (
	EventCategoryUser           EventCategory = "USERS"
	EventCategoryGroup          EventCategory = "GROUPS"
	EventCategoryRole           EventCategory = "ROLES"
	EventCategoryTenant         EventCategory = "TENANTS"
	EventCategoryAccount        EventCategory = "ACCOUNTS"
	EventCategoryRecommendation EventCategory = "RECOMMENDATIONS"
	EventCategoryAutopilot      EventCategory = "AUTO_PILOT"
	// Deprecated: use EventCategoryAutomation. Retained for historical rows
	// already written under "AUTO_RUNBOOK"; new emissions must use AUTOMATION.
	EventCategoryAutorunbook       EventCategory = "AUTO_RUNBOOK"
	EventCategoryAutomation        EventCategory = "AUTOMATION"
	EventCategoryTickets           EventCategory = "TICKETS"
	EventCategoryNotifications     EventCategory = "NOTIFICATIONS"
	EventCategoryK8sAgent          EventCategory = "K8S_AGENT"
	EventCategoryK8sRelay          EventCategory = "K8S_RELAY"
	EventAlertManagerRelay         EventCategory = "ALERT_MANAGER"
	EventAlertEvent                EventCategory = "EVENTS"
	EventCategoryNotificationRules EventCategory = "NOTIFICATION_RULES"
	EventChatActions               EventCategory = "NOTIFICATIONS_CHAT_ACTIONS"
	// EventCategoryChatActions buckets in-app ("Nubi") web chat interactions (follow-up answers, delete); distinct from EventChatActions ("NOTIFICATIONS_CHAT_ACTIONS"), the messaging-platform transport layer.
	EventCategoryChatActions EventCategory = "CHAT_ACTIONS"
	EventCategorySecurity    EventCategory = "SECURITY"
	EventAgentToken          EventCategory = "AGENT_TOKEN"
	EventCategoryIntegration EventCategory = "INTEGRATIONS"
	EventCategoryTriage      EventCategory = "TRIAGE"
	EventCategoryOwnership   EventCategory = "OWNERSHIP"
	EventCategoryDashboard   EventCategory = "DASHBOARDS"
	// Runtime branding overrides (tenant_branding_override). Writes are
	// super-admin-only, and audit.LogChange skips super-admin actors, so these
	// rows appear only for a non-super-admin actor; recovery does not depend on
	// them (see tenant_branding_override.previous_overrides).
	EventCategoryBranding EventCategory = "BRANDING"
	// Operator edits to what the Knowledge Graph is built from: the coverage
	// filter (cloud accounts / flow sources) and manual dependency
	// declarations. Both deactivate nodes or edges on write, so who changed
	// them is worth keeping. Mirror any addition here in the Audits page's
	// CategoryListing (app/src/components/audits/common.ts) or the rows are
	// written but cannot be filtered.
	EventCategoryKnowledgeGraph EventCategory = "KNOWLEDGE_GRAPH"
	// Kept in sync with llm-server's audit/model.go (separate Go module —
	// cannot import this package); budget config writes happen in llm-server.
	EventCategoryBudget EventCategory = "BUDGET"
	// Support diagnostics bundle exports (Settings > Diagnostics). Mirrored in
	// the Audits page's CategoryListing.
	EventCategoryDiagnostics EventCategory = "DIAGNOSTICS"
)

type EventType string

const (
	EventTypeOwnershipAssign     EventType = "OWNERSHIP_ASSIGN"
	EventTypeOwnershipDelete     EventType = "OWNERSHIP_DELETE"
	EventTypeOwnershipRuleUpsert EventType = "OWNERSHIP_RULE_UPSERT"
	EventTypeOwnershipRuleDelete EventType = "OWNERSHIP_RULE_DELETE"

	EventTypeBrandingOverrideUpsert  EventType = "BRANDING_OVERRIDE_UPSERT"
	EventTypeBrandingOverrideDelete  EventType = "BRANDING_OVERRIDE_DELETE"
	EventTypeBrandingOverrideRestore EventType = "BRANDING_OVERRIDE_RESTORE"

	EventTypeUserCreate EventType = "USER_CREATE"
	EventTypeUserUpdate EventType = "USER_UPDATE"
	EventTypeUserDelete EventType = "USER_DELETE"

	EventTypeGroupCreate EventType = "GROUP_CREATE"
	EventTypeGroupUpdate EventType = "GROUP_UPDATE"
	EventTypeGroupDelete EventType = "GROUP_DELETE"

	EventTypeGroupUserCreate EventType = "GROUP_USER_CREATE"
	EventTypeGroupUserUpdate EventType = "GROUP_USER_UPDATE"
	EventTypeGroupUserDelete EventType = "GROUP_USER_DELETE"

	EventTypeRoleUserCreate    EventType = "ROLE_USER_CREATE"
	EventTypeRoleUserUpdate    EventType = "ROLE_USER_UPDATE"
	EventTypeRoleUserDelete    EventType = "ROLE_USER_DELETE"
	EventTypeRoleGroupCreate   EventType = "ROLE_GROUP_CREATE"
	EventTypeRoleGroupUpdate   EventType = "ROLE_GROUP_UPDATE"
	EventTypeRoleGroupDelete   EventType = "ROLE_GROUP_DELETE"
	EventTypeRoleAccountCreate EventType = "ROLE_ACCOUNT_CREATE"
	EventTypeRoleAccountUpdate EventType = "ROLE_ACCOUNT_UPDATE"
	EventTypeRoleAccountDelete EventType = "ROLE_ACCOUNT_DELETE"

	// Dynamic-RBAC custom roles (tenant-defined permission bundles).
	EventTypeCustomRoleCreate EventType = "CUSTOM_ROLE_CREATE"
	EventTypeCustomRoleUpdate EventType = "CUSTOM_ROLE_UPDATE"
	EventTypeCustomRoleDelete EventType = "CUSTOM_ROLE_DELETE"
	EventTypeCustomRoleAssign EventType = "CUSTOM_ROLE_ASSIGN"

	EventTypeKGCoverageUpdate      EventType = "KG_COVERAGE_UPDATE"
	EventTypeKGDependencyCreate    EventType = "KG_DEPENDENCY_CREATE"
	EventTypeKGDependencyUpdate    EventType = "KG_DEPENDENCY_UPDATE"
	EventTypeKGDependencyDelete    EventType = "KG_DEPENDENCY_DELETE"
	EventTypeKGDependencyDeleteAll EventType = "KG_DEPENDENCY_DELETE_ALL"
	EventTypeKGDependencyResolve   EventType = "KG_DEPENDENCY_RESOLVE"
	EventTypeKGDependencyReresolve EventType = "KG_DEPENDENCY_RERESOLVE"
	EventTypeKGNodeCreate          EventType = "KG_NODE_CREATE"
	EventTypeKGNodeUpdate          EventType = "KG_NODE_UPDATE"
	EventTypeKGNodeDelete          EventType = "KG_NODE_DELETE"
	EventTypeKGNodeDeleteAll       EventType = "KG_NODE_DELETE_ALL"
	EventTypeKGDeclarationsImport  EventType = "KG_DECLARATIONS_IMPORT"
	EventTypeKGNodeMerge           EventType = "KG_NODE_MERGE"
	EventTypeKGNodeRoleUpsert      EventType = "KG_NODE_ROLE_UPSERT"
	EventTypeKGNodeRoleDelete      EventType = "KG_NODE_ROLE_DELETE"

	// USER_AUTH_LOGIN and TENANT_SWITCH are written by the app (lib/authAudit.ts)
	// through /v1/audit: SUCCESS on a sign-in or switch, FAILURE on a refusal.
	EventTypeUserLogin       EventType = "USER_AUTH_LOGIN"
	EventTypeUserLoginCreate EventType = "USER_AUTH_CREATE"
	EventTypeUserLoginDelete EventType = "USER_AUTH_DELETE"

	EventTypeTenantCreate EventType = "TENANT_CREATE"
	EventTypeTenantUpdate EventType = "TENANT_UPDATE"
	EventTypeTenantDelete EventType = "TENANT_DELETE"

	EventTypeTenantAttributeUpsert EventType = "TENANT_USER_ATTRIBUTE_UPSERT"
	EventTypeTenantFeature         EventType = "TENANT_FEATURE"

	EventTypeTenantUserCreate EventType = "TENANT_USER_CREATE"
	EventTypeTenantUserUpdate EventType = "TENANT_USER_UPDATE"
	EventTypeTenantUserDelete EventType = "TENANT_USER_DELETE"
	EventTypeTenantSwitch     EventType = "TENANT_SWITCH"

	EventTypeAccountCreate EventType = "ACCOUNT_CREATE"
	EventTypeAccountUpdate EventType = "ACCOUNT_UPDATE"
	EventTypeAccountDelete EventType = "ACCOUNT_DELETE"

	EventTypeAutopilotCreate EventType = "AUTOPILOT_CREATE"
	EventTypeAutopilotUpdate EventType = "AUTOPILOT_UPDATE"
	EventTypeAutopilotDelete EventType = "AUTOPILOT_DELETE"

	// Deprecated: AUTORUNBOOK_CREATE/UPDATE/DELETE, MANUAL_RUN and
	// TASK_MANUAL_RUN are replaced by the AUTOMATION_* event types below for
	// new runbook-server emissions. Retained because historical rows carry
	// these values and the legacy auto_playbook pg trigger (V700) still
	// writes AUTORUNBOOK_CREATE/UPDATE/DELETE under category AUTO_RUNBOOK.
	// The AUTORUNBOOK_ACTION_* / SKIP / WEBHOOK_TRIGGER types belong to the
	// legacy playbook-action domain and have no AUTOMATION_* successors.
	EventTypeAutorunbookCreate             EventType = "AUTORUNBOOK_CREATE"
	EventTypeAutorunbookUpdate             EventType = "AUTORUNBOOK_UPDATE"
	EventTypeAutorunbookDelete             EventType = "AUTORUNBOOK_DELETE"
	EventTypeAutorunbookActionUpdate       EventType = "AUTORUNBOOK_ACTION_UPDATE"
	EventTypeAutorunbookActionCreate       EventType = "AUTORUNBOOK_ACTION_CREATE"
	EventTypeAutorunbookActionPublish      EventType = "AUTORUNBOOK_ACTION_PUBLISH"
	EventTypeAutorunbookManualRun          EventType = "AUTORUNBOOK_MANUAL_RUN"
	EventTypeAutorunbookSkip               EventType = "AUTORUNBOOK_SKIP"
	EventTypeAutorunbookTaskManualRun      EventType = "AUTORUNBOOK_TASK_MANUAL_RUN"
	EventTypeAutorunbookWebhookTrigger     EventType = "AUTORUNBOOK_WEBHOOK_TRIGGER"
	EventTypeAutorunbookActionStatusUpdate EventType = "AUTORUNBOOK_ACTION_STATUS_UPDATE"
	EventTypeAutorunbookActionExecute      EventType = "AUTORUNBOOK_ACTION_EXECUTE"

	// Workflow-automation event types (category AUTOMATION), emitted by
	// runbook-server's internal/workflow. One type per operation so the
	// Audits UI can filter and label each op. Kept in lockstep with
	// runbook-server/services/audit/model.go (separate Go module — cannot
	// import this package).
	EventTypeAutomationCreate              EventType = "AUTOMATION_CREATE"
	EventTypeAutomationUpdate              EventType = "AUTOMATION_UPDATE"
	EventTypeAutomationDelete              EventType = "AUTOMATION_DELETE"
	EventTypeAutomationManualRun           EventType = "AUTOMATION_MANUAL_RUN"
	EventTypeAutomationStatusUpdate        EventType = "AUTOMATION_STATUS_UPDATE"
	EventTypeAutomationPause               EventType = "AUTOMATION_PAUSE"
	EventTypeAutomationResume              EventType = "AUTOMATION_RESUME"
	EventTypeAutomationExecutionCancel     EventType = "AUTOMATION_EXECUTION_CANCEL"
	EventTypeAutomationTaskManualRun       EventType = "AUTOMATION_TASK_MANUAL_RUN"
	EventTypeAutomationVersionRestore      EventType = "AUTOMATION_VERSION_RESTORE"
	EventTypeAutomationVersionPublish      EventType = "AUTOMATION_VERSION_PUBLISH"
	EventTypeAutomationVersionSetLive      EventType = "AUTOMATION_VERSION_SET_LIVE"
	EventTypeAutomationVersionUpdate       EventType = "AUTOMATION_VERSION_UPDATE"
	EventTypeAutomationVersionStatusUpdate EventType = "AUTOMATION_VERSION_STATUS_UPDATE"
	EventTypeAutomationVersionDelete       EventType = "AUTOMATION_VERSION_DELETE"

	EventTypeRecommendationJobCreate EventType = "RECOMMENDATION_JOB_CREATE"
	EventTypeRecommendationApply     EventType = "RECOMMENDATION_APPLY"

	EventTypeEventResolve     EventType = "EVENT_RESOLVE"
	EventTypeEventUpdate      EventType = "EVENT_UPDATE"
	EventTypeEventInvestigate EventType = "EVENT_INVESTIGATE"

	EventTypeK8sAgentTask EventType = "K8SAGENT_TASK_CREATE"
	EventTypeK8sRelayTask EventType = "K8SRELAY_TASK_CREATE"

	// Emitted by relay-server when an agent's websocket session transitions
	// connection state. Kept in sync with the literals in relay-server's
	// pkg/audit (separate Go module — cannot import this package).
	EventTypeK8sRelayAgentConnected    EventType = "K8SRELAY_AGENT_CONNECTED"
	EventTypeK8sRelayAgentDisconnected EventType = "K8SRELAY_AGENT_DISCONNECTED"
	// Emitted by relay-server once per proxy-agent session, after the session's
	// datasource metadata is persisted, when the agent reports a discovery
	// datasource. The server sweeps the account's discovery datasources on it.
	EventTypeK8sRelayProxyDatasourcesReported EventType = "K8SRELAY_PROXY_DATASOURCES_REPORTED"

	EventTypeTicketConfigCreate EventType = "TICKET_CONFIGURATION_CREATE"
	EventTypeTicketConfigUpdate EventType = "TICKET_CONFIGURATION_UPDATE"
	EventTypeTicketConfigDelete EventType = "TICKET_CONFIGURATION_DELETE"

	EventTypeTicketCreate EventType = "TICKET_CREATE"
	EventTypeTicketUpdate EventType = "TICKET_UPDATE"
	EventTypeTicketDelete EventType = "TICKET_DELETE"

	EventTypeMessagingPlatformCreate EventType = "MESSAGING_PLATFORM_CREATE"
	EventTypeMessagingPlatformUpdate EventType = "MESSAGING_PLATFORM_UPDATE"
	EventTypeMessagingPlatformDelete EventType = "MESSAGING_PLATFORM_DELETE"

	EventTypeNotificationSlackConfigCreate EventType = "NOTIFICATION_SLACK_CONFIGURATION_CREATE"
	EventTypeNotificationSlackConfigUpdate EventType = "NOTIFICATION_SLACK_CONFIGURATION_UPDATE"
	EventTypeNotificationSlackConfigDelete EventType = "NOTIFICATION_SLACK_CONFIGURATION_DELETE"

	EventTypeNotificationSlackChannelCreate EventType = "NOTIFICATION_SLACK_CHANNEL_CREATE"
	EventTypeNotificationSlackChannelUpdate EventType = "NOTIFICATION_SLACK_CHANNEL_UPDATE"
	EventTypeNotificationSlackChannelDelete EventType = "NOTIFICATION_SLACK_CHANNEL_DELETE"

	EventTypeNotificationMsTeamsConfigCreate EventType = "NOTIFICATION_MS_TEAMS_CONFIGURATION_CREATE"
	EventTypeNotificationMsTeamsConfigUpdate EventType = "NOTIFICATION_MS_TEAMS_CONFIGURATION_UPDATE"
	EventTypeNotificationMsTeamsConfigDelete EventType = "NOTIFICATION_MS_TEAMS_CONFIGURATION_DELETE"

	EventTypeNotificationMsTeamsChannelCreate EventType = "NOTIFICATION_MS_TEAMS_CONFIGURATION_CREATE"
	EventTypeNotificationMsTeamsChannelUpdate EventType = "NOTIFICATION_MS_TEAMS_CHANNEL_UPDATE"
	EventTypeNotificationMsTeamsChannelDelete EventType = "NOTIFICATION_MS_TEAMS_CHANNEL_DELETE"

	EventTypeNotificationGoogleChatConfigCreate EventType = "NOTIFICATION_GOOGLE_CHAT_CONFIGURATION_CREATE"
	EventTypeNotificationGoogleChatConfigUpdate EventType = "NOTIFICATION_GOOGLE_CHAT_CONFIGURATION_UPDATE"
	EventTypeNotificationGoogleChatConfigDelete EventType = "NOTIFICATION_GOOGLE_CHAT_CONFIGURATION_DELETE"

	EventTypeNotificationGoogleChatChannelCreate EventType = "NOTIFICATION_GOOGLE_CHAT_CHANNEL_CREATE"
	EventTypeNotificationGoogleChatChannelUpdate EventType = "NOTIFICATION_GOOGLE_CHAT_CHANNEL_UPDATE"
	EventTypeNotificationGoogleChatChannelDelete EventType = "NOTIFICATION_GOOGLE_CHAT_CHANNEL_DELETE"

	EventTypeNotificationRulesCreate EventType = "NOTIFICATION_RULE_CREATE"
	EventTypeNotificationRulesUpdate EventType = "NOTIFICATION_RULE_UPDATE"
	EventTypeNotificationRulesDelete EventType = "NOTIFICATION_RULE_DELETE"

	EventTypeAlertManagerCreate  EventType = "ALERT_MANAGER_CREATE"
	EventTypeAlertManagerUpdate  EventType = "ALERT_MANAGER_UPDATE"
	EventTypeAlertManagerDisable EventType = "ALERT_MANAGER_DISABLE"

	EventTypeSLOCreate EventType = "SLO_CREATE"
	EventTypeSLOUpdate EventType = "SLO_UPDATE"
	EventTypeSLODelete EventType = "SLO_DELETE"

	EventTypeDashboardCreate EventType = "DASHBOARD_CREATE"
	EventTypeDashboardUpdate EventType = "DASHBOARD_UPDATE"
	EventTypeDashboardDelete EventType = "DASHBOARD_DELETE"

	EventTypeSlackCommand     EventType = "NOTIFICATIONS_SLACK_COMMAND"
	EventTypeSlackEvent       EventType = "NOTIFICATIONS_SLACK_EVENT"
	EventTypeSlackInteraction EventType = "NOTIFICATIONS_SLACK_INTERACTION"

	EventTypeUpdateAgentToken EventType = "UPDATE_AGENT_TOKEN"

	EventTypeIntegrationCreate EventType = "INTEGRATION_CREATE"
	EventTypeIntegrationDelete EventType = "INTEGRATION_DELETE"
	EventTypeIntegrationUpdate EventType = "INTEGRATION_UPDATE"
	// INTEGRATION_DEFAULT_PROVIDER_UPDATE is written only by the Postgres
	// triggers on integrations_cloud_accounts / integrations (one row per
	// account default log/metrics/traces flag gained or lost), never from Go.
	// Writers in a transaction label their rows with SetTxAuditContext, or
	// suppress them with SkipTxAudit (tx_context.go).
	EventTypeIntegrationDefaultProviderUpdate EventType = "INTEGRATION_DEFAULT_PROVIDER_UPDATE"

	EventTypeTriageClassify   EventType = "TRIAGE_CLASSIFY"
	EventTypeTriageRuleCreate EventType = "TRIAGE_RULE_CREATE"
	EventTypeTriageRuleUpdate EventType = "TRIAGE_RULE_UPDATE"
	EventTypeTriageRuleDelete EventType = "TRIAGE_RULE_DELETE"

	EventTypeDiagnosticsBundleGenerate EventType = "DIAGNOSTICS_BUNDLE_GENERATE"
	EventTypeTriageRuleEnable          EventType = "TRIAGE_RULE_ENABLE"
	EventTypeTriageRuleDisable         EventType = "TRIAGE_RULE_DISABLE"
	EventTypeTriageStatusUpdate        EventType = "TRIAGE_STATUS_UPDATE"
	EventTypeTriageBackfill            EventType = "TRIAGE_BACKFILL"
	// A tuning suggestion (#44030) applied, reverted or dismissed.
	EventTypeTriageTuningSuggestion EventType = "TRIAGE_TUNING_SUGGESTION"

	EventTypeTenantOnboardingCreate EventType = "TENANT_ONBOARDING_CREATE"
	EventTypeTenantOnboardingUpdate EventType = "TENANT_ONBOARDING_UPDATE"
	EventTypeTenantOnboardingDelete EventType = "TENANT_ONBOARDING_DELETE"

	// Chat Actions (EventCategoryChatActions) — follow-up answers are emitted by llm-server; conversation delete is emitted by api-server's feedback handler.
	EventTypeChatConversationDelete EventType = "CHAT_CONVERSATION_DELETE"

	// Budget config change history (EventCategoryBudget), emitted by llm-server
	// (llm_budget_config lives there). Kept in sync with llm-server's
	// audit/model.go — separate Go module, cannot import this package.
	EventTypeBudgetConfigCreate   EventType = "BUDGET_CONFIG_CREATE"
	EventTypeBudgetConfigDelete   EventType = "BUDGET_CONFIG_DELETE"
	EventTypeBudgetConfigIncrease EventType = "BUDGET_CONFIG_INCREASE"
	EventTypeBudgetConfigDecrease EventType = "BUDGET_CONFIG_DECREASE"
	EventTypeBudgetConfigEnable   EventType = "BUDGET_CONFIG_ENABLE"
	EventTypeBudgetConfigDisable  EventType = "BUDGET_CONFIG_DISABLE"
)

type EventActor string

const (
	EventActorApiService          EventActor = "API_SERVICE"
	EventActorMlService           EventActor = "ML_SERVICE"
	EventActorAutopilotService    EventActor = "AUTOPILOT_SERVICE"
	EventActorAutorunbookService  EventActor = "AUTORUNBOOK_SERVICE"
	EventActorNotificationService EventActor = "NOTIFICATION_SERVICE"
	EventActorTicketService       EventActor = "TICKET_SERVICE"
	EventActorK8sAgent            EventActor = "K8S_AGENT"
	EventActorK8sCollectorService EventActor = "K8S_COLLECTOR_SERVICE"
	EventActorUiService           EventActor = "UI_SERVICE"
	EventActorSlack               EventActor = "NOTIFICATIONS_SLACK"
	EventActorMsTeams             EventActor = "NOTIFICATIONS_MS_TEAMS"
	EventActotGoogleChat          EventActor = "NOTIFICATIONS_GOOGLE_CHAT"
	EventActorSuperAdmin          EventActor = "SUPER_ADMIN"
	EventActorRelayServer         EventActor = "RELAY_SERVER"
	// EventActorUnknown marks a trigger-written row whose writer set no audit
	// context and has no recognised application_name.
	EventActorUnknown EventActor = "UNKNOWN"
)

// SystemUserId is the user id recorded for writes made by the platform itself
// rather than a person. The Audit page renders it as SYSTEM and matches it with
// its SYSTEM user filter.
const SystemUserId = "00000000-0000-0000-0000-000000000000"

type EventAction string

const (
	EventActionCreate EventAction = "CREATE"
	EventActionUpdate EventAction = "UPDATE"
	EventActionDelete EventAction = "DELETE"
	EventActionRead   EventAction = "READ"
	// EventActionExecute marks run-type operations (manual runs, retriggers,
	// approval-task completions) as executions rather than CRUD. Same value
	// cloud-collector already writes; the UI action filter includes it.
	EventActionExecute EventAction = "EXECUTE"
)

type EventStatus string

const (
	EventStatusSuccess EventStatus = "SUCCESS"
	EventStatusFailure EventStatus = "FAILURE"
)

type Audit struct {
	Id             string         `json:"id,omitempty" db:"id"`
	UserId         string         `json:"user_id,omitempty" db:"user_id" validate:"omitempty,uuid4"`
	TenantId       string         `json:"tenant_id,omitempty" db:"tenant_id" validate:"omitempty,uuid4"`
	AccountId      string         `json:"account_id,omitempty" db:"account_id" validate:"omitempty,uuid4"`
	EventTime      time.Time      `json:"event_time,omitempty" db:"event_time" validate:"required"`
	EventCategory  EventCategory  `json:"event_category,omitempty" db:"event_category" validate:"required"`
	EventType      EventType      `json:"event_type,omitempty" db:"event_type" validate:"required"`
	EventPrevState any            `json:"event_prev_state,omitempty" db:"event_prev_state"`
	EventState     any            `json:"event_state,omitempty" db:"event_state" validate:"required"`
	EventActor     EventActor     `json:"event_actor,omitempty" db:"event_actor" validate:"required"`
	EventTarget    string         `json:"event_target,omitempty" db:"event_target" validate:"required"`
	EventAction    EventAction    `json:"event_action,omitempty" db:"event_action" validate:"required"`
	EventStatus    EventStatus    `json:"event_status,omitempty" db:"event_status" validate:"required"`
	TransactionId  string         `json:"transaction_id,omitempty" db:"transaction_id" validate:"omitempty"`
	EventAttr      map[string]any `json:"event_attr" db:"event_attr"`
}

func (a *Audit) UnmarshalJSON(data []byte) error {
	type Alias Audit
	aux := &struct {
		EventTime any `json:"event_time"`
		*Alias
	}{
		Alias: (*Alias)(a),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	if aux.EventTime != nil {
		t, err := common.ParseTimeValue(aux.EventTime)
		if err != nil {
			return err
		}
		a.EventTime = t
	}
	return nil
}

type AuditRequest struct {
	Audits []Audit `json:"audits"`
}
