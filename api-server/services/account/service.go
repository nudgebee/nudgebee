package account

import (
	"bytes"
	"cmp"
	ctx "context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/license"
	"nudgebee/services/security"
	tenantpkg "nudgebee/services/tenant"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/subscription/armsubscription"
)

// A fleet of bare VMs reached through an agent rather than a provider API —
// the same shape as `kubernetes` (one since V104), except the agent fronts
// machines instead of a cluster and there is no cloud account behind it to
// authenticate against or bill from.
//
// The two columns carry different facts and must not be collapsed:
// account_type says *what* is managed (vm / kubernetes / cloud), cloud_provider
// says *who runs it* (SelfHosted / AWS / GCP / ...). That split is what lets a
// VM fleet discovered by an agent inside a cloud VPC keep account_type `vm`
// while naming its real provider.
//
// account_type is a free-text column with no database constraint, and several
// integrations already define their own values (jira, slack, snowflake, ...),
// so adding one needs no migration. cloud_provider does have one — see V848.
const (
	AccountTypeVM             = "vm"
	AccountProviderSelfHosted = "SelfHosted"
)

const (
	// azureCostWarningPrefix starts the message shown when an Azure account is
	// created but its credentials can't read cost data. The reason that follows
	// comes from the collector, which names the cause and who can fix it.
	azureCostWarningPrefix = "Azure account created, but its cost data can't be read yet, so spend and cost recommendations stay empty. "
	// azureCostWarningFallback is used when the collector gave no reason.
	azureCostWarningFallback = "Check that the service principal has the Reader or Cost Management Reader role on the subscription."
	// azureCostWarningSuffix ends the Azure cost warning.
	azureCostWarningSuffix = " The next daily sync picks up the change once it is fixed."

	// awsNoCurWarningMsg is the message shown when an AWS account is created
	// without a usable Cost & Usage Report. Onboarding no longer blocks on this
	// (the account works for everything except cost), so this is the only place
	// the user is told cost data will be missing.
	awsNoCurWarningMsg = "AWS account created successfully, but no usable Cost & Usage Report was found, so spend, rightsizing and cost recommendations will stay empty. Create a CUR in the AWS billing console with TimeUnit=DAILY and Format=text/csv (the newer Data Exports / CUR 2.0 format is not supported), then attach it via Edit Billing Config on the account. The system also picks it up automatically on the next daily sync."

	// azureBulkOnboardConcurrency caps how many subscriptions AzureBulkOnboard
	// creates at once, and so how much of the connection pool (20 per pod) one
	// caller-sized request can hold. CreateAccount runs several queries and spawns
	// its own initial-load goroutine, and the subscription count comes straight
	// from the request body.
	azureBulkOnboardConcurrency = 4
)

type GcpOnboardRequest struct {
	AccountName    string `json:"account_name"`
	AccountEnv     string `json:"account_env,omitempty" validate:"omitempty,oneof=prod non_prod"`
	GcpProjectId   string `json:"gcp_project_id"`
	GcpCredentials string `json:"gcp_credentials"`
}

type GcpOnboardResponse struct {
	Id string `json:"id"`
}

func GcpOnboard(context *security.RequestContext, query GcpOnboardRequest) (GcpOnboardResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return GcpOnboardResponse{}, err
	}

	createdBy := context.GetSecurityContext().GetUserId()
	tenant := context.GetSecurityContext().GetTenantId()
	if createdBy == "" && tenant == "" && !context.GetSecurityContext().IsSuperAdmin() {
		return GcpOnboardResponse{}, fmt.Errorf("account: unauthorized")
	}

	// Validate GCP credentials
	var gcpCredentials struct {
		ProjectID string `json:"project_id"`
	}
	err = json.Unmarshal([]byte(query.GcpCredentials), &gcpCredentials)
	if err != nil {
		return GcpOnboardResponse{}, fmt.Errorf("failed to parse GCP credentials JSON: %w", err)
	}
	if gcpCredentials.ProjectID == "" {
		return GcpOnboardResponse{}, fmt.Errorf("invalid GCP credentials, 'project_id' field is missing")
	}

	// Validate credentials by calling collector-server
	validationResult := validateGCPCredentialsInternal(context.GetContext(), query.GcpCredentials, query.GcpProjectId, "", "", "")
	if !validationResult.Success {
		return GcpOnboardResponse{}, fmt.Errorf("invalid GCP credentials: %s", validationResult.ErrorMessage)
	}

	// Encrypt and save the service account key
	encryptedServiceAccountKey, err := common.Encrypt(query.GcpCredentials)
	if err != nil {
		return GcpOnboardResponse{}, fmt.Errorf("failed to encrypt service account key: %w", err)
	}

	// Create the account in the database
	createAccountRequest := AccountCreateRequest{
		AccountName:   query.AccountName,
		AccountEnv:    query.AccountEnv,
		CloudProvider: "GCP",
		AccountType:   "cloud",
		Tenant:        tenant,
		CreatedBy:     createdBy,
		UpdatedBy:     createdBy,
		AccessSecret:  encryptedServiceAccountKey,
		AccountNumber: gcpCredentials.ProjectID,
	}

	createAccountResponse, err := CreateAccount(context, createAccountRequest)
	if err != nil {
		return GcpOnboardResponse{}, fmt.Errorf("failed to create account in database: %w", err)
	}

	return GcpOnboardResponse{Id: createAccountResponse.Id}, nil
}

// ListGCPProjects discovers all accessible GCP projects using provided service account credentials
func ListGCPProjects(context *security.RequestContext, query GcpListProjectsRequest) (GcpListProjectsResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return GcpListProjectsResponse{}, err
	}

	projects, err := listGCPProjectsInternal(context.GetContext(), query.CredentialsJSON)
	if err != nil {
		return GcpListProjectsResponse{}, fmt.Errorf("failed to list GCP projects: %w", err)
	}

	return GcpListProjectsResponse{Projects: projects}, nil
}

// GcpBulkOnboard creates multiple cloud_accounts rows for a list of GCP project IDs,
// sharing the same service account credentials and optional billing configuration.
func GcpBulkOnboard(context *security.RequestContext, query GcpBulkOnboardRequest) (GcpBulkOnboardResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return GcpBulkOnboardResponse{}, err
	}

	if len(query.ProjectIDs) == 0 {
		return GcpBulkOnboardResponse{}, fmt.Errorf("at least one project ID is required")
	}

	createdBy := context.GetSecurityContext().GetUserId()
	tenant := context.GetSecurityContext().GetTenantId()

	// Parse and validate credentials once
	var gcpCredentials struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal([]byte(query.CredentialsJSON), &gcpCredentials); err != nil {
		return GcpBulkOnboardResponse{}, fmt.Errorf("failed to parse GCP credentials JSON: %w", err)
	}

	// Trim billing fields up front so they are consistent everywhere downstream:
	// the non-empty guards below, the validation call, and the stored billing_data
	// (whitespace in dataset/table would otherwise break the spends sync's
	// `project.dataset.table` query).
	query.BillingProjectID = strings.TrimSpace(query.BillingProjectID)
	query.BillingDatasetID = strings.TrimSpace(query.BillingDatasetID)
	query.BillingTableID = strings.TrimSpace(query.BillingTableID)

	// Validate credentials once via collector using the SA's home project. Pass
	// the billing fields through so the collector also checks the SA can query
	// the BigQuery billing export. Billing is optional: a billing-permission gap
	// is reported as a warning, not a failure, and the spends sync keeps such an
	// account connected without cost data.
	validationResult := validateGCPCredentialsInternal(context.GetContext(), query.CredentialsJSON, gcpCredentials.ProjectID, query.BillingProjectID, query.BillingDatasetID, query.BillingTableID)
	if !validationResult.Success {
		return GcpBulkOnboardResponse{}, fmt.Errorf("invalid GCP credentials: %s", validationResult.ErrorMessage)
	}

	// Build billing data map if provided
	var billingData map[string]any
	if query.BillingDatasetID != "" && query.BillingTableID != "" {
		billingData = map[string]any{
			"billing_project_id": query.BillingProjectID,
			"dataset_name":       query.BillingDatasetID,
			"table_name":         query.BillingTableID,
		}
		if billingData["billing_project_id"] == "" {
			billingData["billing_project_id"] = gcpCredentials.ProjectID
		}
	}

	response := GcpBulkOnboardResponse{
		Accounts: make([]BulkOnboardAccountResult, 0, len(query.ProjectIDs)),
	}

	// The SA's home project becomes the parent account. If it's not in the
	// selected list, use the first selected project as parent instead.
	parentProjectID := ""
	for _, pid := range query.ProjectIDs {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			continue
		}
		if pid == gcpCredentials.ProjectID {
			parentProjectID = pid
			break
		}
		if parentProjectID == "" {
			parentProjectID = pid
		}
	}
	if parentProjectID == "" {
		return GcpBulkOnboardResponse{}, fmt.Errorf("no valid project IDs provided")
	}

	parentAccountName := query.AccountName
	if len(query.ProjectIDs) > 1 {
		parentAccountName = fmt.Sprintf("%s - %s", query.AccountName, parentProjectID)
	}

	parentData := map[string]any{"project_id": parentProjectID}
	if billingData != nil {
		parentData["billing_data"] = billingData
	}

	parentResp, err := CreateAccount(context, AccountCreateRequest{
		AccountName:   parentAccountName,
		AccountEnv:    query.AccountEnv,
		CloudProvider: "GCP",
		AccountType:   "cloud",
		Tenant:        tenant,
		CreatedBy:     createdBy,
		UpdatedBy:     createdBy,
		AccessSecret:  query.CredentialsJSON,
		AccountNumber: parentProjectID,
		Data:          parentData,
	})
	if err != nil {
		return GcpBulkOnboardResponse{}, fmt.Errorf("failed to create parent account for project %s: %w", parentProjectID, err)
	}

	parentID := parentResp.Id
	response.ParentID = parentID
	response.Accounts = append(response.Accounts, BulkOnboardAccountResult{
		ProjectID: parentProjectID,
		AccountID: parentResp.Id,
		Status:    "created",
	})

	// Create remaining projects as children
	for _, projectID := range query.ProjectIDs {
		projectID = strings.TrimSpace(projectID)
		if projectID == "" || projectID == parentProjectID {
			continue
		}

		result := BulkOnboardAccountResult{ProjectID: projectID}

		data := map[string]any{"project_id": projectID}
		if billingData != nil {
			data["billing_data"] = billingData
		}

		accountName := fmt.Sprintf("%s - %s", query.AccountName, projectID)

		createResp, err := CreateAccount(context, AccountCreateRequest{
			AccountName:     accountName,
			AccountEnv:      query.AccountEnv,
			CloudProvider:   "GCP",
			AccountType:     "cloud",
			Tenant:          tenant,
			CreatedBy:       createdBy,
			UpdatedBy:       createdBy,
			AccessSecret:    query.CredentialsJSON,
			AccountNumber:   projectID,
			Data:            data,
			ParentAccountId: parentID,
		})
		if err != nil {
			result.Status = "error"
			result.Error = err.Error()
			response.Accounts = append(response.Accounts, result)
			continue
		}

		result.AccountID = createResp.Id
		result.Status = "created"
		response.Accounts = append(response.Accounts, result)
	}

	return response, nil
}

type tableDetails struct {
	name              string
	accountColumnName string
	whereSubclause    string
	// optional marks a table that no migration creates: it exists only on
	// databases older than the migration history, so it is skipped when absent.
	optional bool
}

// accountColumn is the column the table is deleted on when it has no
// whereSubclause.
func (t tableDetails) accountColumn(defaultAccountIdColumn string) string {
	if t.accountColumnName != "" {
		return t.accountColumnName
	}
	if defaultAccountIdColumn != "" {
		return defaultAccountIdColumn
	}
	return "cloud_account_id"
}

// deleteGroup is a run of tables whose account column defaults to
// defaultAccountIdColumn.
type deleteGroup struct {
	defaultAccountIdColumn string
	tables                 []tableDetails
}

// accountDataDeletePlan is every per-account table DeleteAccount clears, in the
// order it clears them. A table has to be cleared before any table it holds a
// RESTRICT / NO ACTION foreign key to, and every such referencing table has to
// be listed, or the delete fails on a foreign-key error.
// TestAccountDeletePlanCoversForeignKeys_DB checks both against the migrated
// schema, so a migration that adds an account-scoped table fails CI until the
// table is listed here.
var accountDataDeletePlan = []deleteGroup{
	// projects tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "project_accounts", accountColumnName: "account_id"}}},
	// metrices & spends; the second spends pass is a one off for a data population issue
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "spends", accountColumnName: "cloud_account"},
		{name: "cloud_resource_metrics"},
		{name: "cloud_resource_metrics", whereSubclause: "cloud_resource_id in (select id from cloud_resourses where account = $1)"},
		{name: "spends", whereSubclause: "cloud_resource_id in (select id from cloud_resourses WHERE account = $1)"},
	}},
	// recommendations
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "recommendation_resolution", whereSubclause: "recommendation_id in (select id from recommendation where cloud_account_id = $1)"}, {name: "recommendation"}}},
	// dw tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "dw_pipe_usage"}, {name: "dw_pipe"}, {name: "dw_queries", accountColumnName: "account_id"}, {name: "dw_query_profile_data"}, {name: "dw_tables"}}},
	// agent related tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "agent_task"}, {name: "agent_playbook"}, {name: "agent"}}},
	// auto_pilot
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "auto_pilot_task", whereSubclause: "account_id = $1 OR auto_pilot_id in (select id from auto_pilot WHERE account_id = $1)"},
		{name: "runbook_task_output"},
		{name: "auto_pilot_reviewee"}, {name: "auto_pilot_reviewers"}, {name: "auto_pilot_approvals"}, {name: "auto_pilot_approval_policy"}, {name: "auto_playbook_task"}, {name: "auto_playbook_executions"}, {name: "auto_optimize_resource_map"}, {name: "auto_pilot"}, {name: "auto_playbook"},
	}},
	// notifications; repointNotificationRuleMirrors has already moved the mirror
	// off this account for rules that cover others, so notification_rules loses
	// only the rules scoped to this account alone
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "notification_channel_account_mappings", accountColumnName: "account_id"},
		{name: "notification_rules"},
		{name: "notification_rule_accounts"},
	}},
	// tickets
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{{name: "tickets"}}},
	// event related tables; they go before the resource tables because
	// events.cloud_resource_id references cloud_resourses on older databases, and
	// event_bulk_operations before events because deleting an event cascades to
	// the event_classification rows a bulk operation references
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "event_bulk_operations", accountColumnName: "account_id"},
		{name: "event_resolution", whereSubclause: "event_id in (select id from events where cloud_account_id = $1)"},
		{name: "event_duplicates"}, {name: "event_rules", accountColumnName: "account_id"}, {name: "event_log_analysis"}, {name: "events"},
		{name: "event_incoming_webhooks", accountColumnName: "account_id"},
		// incident_members cascade from incidents
		{name: "incidents"},
	}},
	// user_history and cloud resource attributes
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "user_history"},
		{name: "cloud_resource_attributes", whereSubclause: "resource_id in (select id from cloud_resourses WHERE account = $1)"},
	}},
	// resources tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "application_group_mapping", accountColumnName: "account_id"}, {name: "application_profile"}, {name: "k8s_namespaces"}, {name: "k8s_pods"}, {name: "k8s_workloads"}, {name: "k8s_nodes"},
		{name: "cloud_resource_relationships", whereSubclause: "source_id in (select id from cloud_resourses where account = $1) OR destination_id in (select id from cloud_resourses where account = $1)", optional: true},
		{name: "cloud_resourses", accountColumnName: "account"},
	}},
	// insight tables
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{{name: "insight"}}},
	// alert playbooks: per-alert state event analysis keeps in llm_knowledgebases.
	// They have no search collection, so unlike the account's knowledge bases
	// (accountDeleteBlockers) they are removed here, by a clean as well as by a
	// delete.
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "llm_knowledgebases", whereSubclause: "account_id = $1 AND kb_type = 'alert_playbook'"},
	}},
	// llm related tables
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{{name: "llm_retrieval_trace", accountColumnName: "cloud_account_id"}, {name: "llm_rags"}, {name: "llm_conversation_history"}, {name: "llm_conversation_saved", whereSubclause: "conversation_id in (select id from llm_conversations where account_id = $1)"}, {name: "llm_functions"}, {name: "llm_tools", whereSubclause: "visibility = 'account' AND id IN (select tool_id from llm_tools_installation where account_id = $1)"}, {name: "llm_agents", whereSubclause: "visibility = 'account' AND id::text IN (select agent_id from llm_agents_installation where account_id = $1)"}, {name: "llm_tools_installation"}, {name: "llm_agents_installation"}, {name: "llm_conversation_feedback", accountColumnName: "cloud_account_id"}, {name: "llm_conversation_tool_calls"}, {name: "llm_conversation_agent"}, {name: "llm_conversation_messages"}, {name: "llm_conversation_attachments"}, {name: "llm_conversation_references"}, {name: "llm_conversation_token_usage", whereSubclause: "conversation_id IN (SELECT id FROM llm_conversations WHERE account_id = $1)"}, {name: "llm_conversation_token_usage", whereSubclause: "conversation_id IS NULL AND tenant_id IS NOT NULL AND account_id = $1"}, {name: "llm_conversation_token_usage", whereSubclause: "conversation_id IS NULL AND tenant_id IS NOT NULL AND conversation_account_id = $1"}, {name: "llm_usage_daily"}, {name: "llm_conversations"}}},
	// anomaly/slo related tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "anomaly_config"}, {name: "anomaly", accountColumnName: "account_id"}, {name: "slo_report"}, {name: "slo_config"}}},
	// knowledge graph; edges carry no foreign key to nodes, and a cross-account
	// edge belongs to the other account, so edges that point at this account's
	// nodes go too
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "knowledge_graph_edge"},
		{name: "knowledge_graph_edge", whereSubclause: "source_node_id in (select id from knowledge_graph_node where cloud_account_id = $1)"},
		{name: "knowledge_graph_edge", whereSubclause: "destination_node_id in (select id from knowledge_graph_node where cloud_account_id = $1)"},
		{name: "knowledge_graph_node"},
		{name: "knowledge_graph_metadata"},
	}},
	// discovery snapshots, workload criticality (keyed by resource ids that
	// rediscovery issues afresh), predictions, delivered notifications and
	// threshold suggestions
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "active_resources"},
		{name: "workload_criticality"},
		{name: "discovery_batch_progress"},
		{name: "ml_inference", accountColumnName: "account_id"},
		{name: "sent_notifications", accountColumnName: "account_id"},
		{name: "event_threshold_suggestions"},
	}},
	// integration related tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "integrations_cloud_accounts"}}},
	// additional tables
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{{name: "cloud_account_score"}, {name: "billing_usage_cost", accountColumnName: "account_id"}, {name: "cloud_api_permission_errors"}, {name: "feature_flag", accountColumnName: "account_id"}, {name: "upgrade_plan_steps", accountColumnName: "account_id"}, {name: "upgrade_plan_audit", accountColumnName: "account_id"}}},
}

// accountRoleGrants matches built-in role grants scoped to the account or to one
// of its namespaces, whose entity_id is "<accountId>:<namespace>".
var accountRoleGrants = "(entity_type = '" + security.RBAC_ENTITY_TYPE_ACCOUNT + "' AND entity_id = $1) OR " +
	"(entity_type = '" + security.RBAC_ENTITY_TYPE_K8S_NAMESPACE + "' AND split_part(entity_id, ':', 1) = $1)"

// accountRowDeletePlan runs after accountDataDeletePlan when the account itself
// is removed rather than only cleaned.
var accountRowDeletePlan = []deleteGroup{
	// role grants and per-account settings
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "user_roles", whereSubclause: accountRoleGrants},
		{name: "group_roles", whereSubclause: accountRoleGrants},
		{name: "custom_role_assignments", whereSubclause: "entity_type = '" + security.RBAC_ENTITY_TYPE_ACCOUNT + "' AND entity_id = $1"},
		{name: "llm_budget_config", whereSubclause: "entity_type = 'account' AND entity_id = $1"},
		{name: "configs"},
		{name: "llm_prompt_configuration"},
		{name: "event_triage_rule_overrides"},
		{name: "event_triage_rules"},
	}},
	{defaultAccountIdColumn: "account_id", tables: []tableDetails{
		{name: "workflow_templates"},
		{name: "llm_kb_agent_mappings"},
		{name: "llm_global_contexts"},
	}},
	{defaultAccountIdColumn: "cloud_account_id", tables: []tableDetails{
		{name: "cloud_account_attrs"},
		{name: "cloud_accounts", accountColumnName: "id"},
	}},
}

// eeAccountRowTables are cleared with the account row but exist only in EE
// schema, so OSS never names them; EE code adds them via RegisterEEAccountRowTable.
var eeAccountRowTables []tableDetails

// RegisterEEAccountRowTable adds an EE-only table that removing an account clears.
func RegisterEEAccountRowTable(name, accountColumnName string) {
	eeAccountRowTables = append(eeAccountRowTables, tableDetails{name: name, accountColumnName: accountColumnName})
}

type accountDeleteBlocker struct {
	table             string
	accountColumnName string
	label             string
	// where, when set, narrows the rows counted (ANDed to the account match).
	where string
}

// accountDeleteBlockers are account-owned rows whose owning service tears down
// state outside Postgres when it deletes them: Temporal schedules and running
// executions for an automation (runbook-server), the Qdrant collection for a
// knowledge base (llm-server). Deleting the rows here would orphan that state
// with nothing left that names it, so an account is not removed while any exist.
// Alert playbooks are not knowledge bases a person can delete; the delete plan
// removes them.
var accountDeleteBlockers = []accountDeleteBlocker{
	{table: "workflows", accountColumnName: "account_id", label: "automations"},
	// An alert playbook is internal event-analysis state with no search collection: it is deleted with the account's
	// data, so it never blocks the delete.
	{table: "llm_knowledgebases", accountColumnName: "account_id", label: "knowledge bases", where: "kb_type <> 'alert_playbook'"},
}

// countQuery counts the rows of the account (bound to $1) that block its removal.
func (b accountDeleteBlocker) countQuery() string {
	query := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s = $1", b.table, b.accountColumnName)
	if b.where != "" {
		query += " AND " + b.where
	}
	return query
}

// CheckAccountDeletable returns an error naming what has to be deleted first
// while the account still owns rows in accountDeleteBlockers.
func CheckAccountDeletable(accountId string) error {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	var remaining []string
	for _, blocker := range accountDeleteBlockers {
		var count int
		err = databaseManager.Db.Get(&count, blocker.countQuery(), accountId)
		if err != nil {
			return err
		}
		if count > 0 {
			remaining = append(remaining, fmt.Sprintf("%s (%d)", blocker.label, count))
		}
	}
	if len(remaining) > 0 {
		return fmt.Errorf("account %s still has %s; delete them first", accountId, strings.Join(remaining, " and "))
	}
	return nil
}

func deleteTables(context *security.RequestContext, tx *sql.Tx, tables []tableDetails, accountId string, defaultAccountIdColumn string) error {
	for _, table := range tables {
		if table.optional {
			var exists bool
			if err := tx.QueryRow("SELECT to_regclass($1) IS NOT NULL", table.name).Scan(&exists); err != nil {
				return rollbackTableDelete(context, tx, table.name, err)
			}
			if !exists {
				continue
			}
		}

		context.GetLogger().Info("Deleting table", "table", table.name, "account_id", accountId)
		var err error
		if table.whereSubclause != "" {
			_, err = tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE %s", table.name, table.whereSubclause), accountId)
		} else {
			_, err = tx.Exec(fmt.Sprintf("DELETE FROM %s WHERE %s = $1", table.name, table.accountColumn(defaultAccountIdColumn)), accountId)
		}
		if err != nil {
			return rollbackTableDelete(context, tx, table.name, err)
		}
	}
	return nil
}

// repointNotificationRuleMirrors moves notification_rules.account_id, the
// first-account mirror older clients read, off accountId for every rule that
// covers another account too. The mirror of a rule scoped to accounts must
// never be NULL: older code reads NULL as every account.
func repointNotificationRuleMirrors(context *security.RequestContext, tx *sql.Tx, accountId string) error {
	_, err := tx.Exec(`
		UPDATE notification_rules r
		SET account_id = other.account_id, cluster = other.account_name
		FROM (
			SELECT DISTINCT ON (nra.rule_id) nra.rule_id, nra.account_id, ca.account_name
			FROM notification_rule_accounts nra
			JOIN cloud_accounts ca ON ca.id = nra.account_id
			WHERE nra.account_id <> $1
			  AND nra.rule_id IN (SELECT id FROM notification_rules WHERE account_id = $1)
			ORDER BY nra.rule_id, nra.account_id
		) other
		WHERE r.id = other.rule_id`, accountId)
	if err != nil {
		return rollbackTableDelete(context, tx, "notification_rules", err)
	}
	return nil
}

func rollbackTableDelete(context *security.RequestContext, tx *sql.Tx, table string, err error) error {
	context.GetLogger().Error("Error deleting", "table", table, "error", err)
	if err1 := tx.Rollback(); err1 != nil {
		context.GetLogger().Error("Error rolling back transaction", "error", err1)
	}
	return err
}

func DeleteAccount(context *security.RequestContext, query AccountDeleteRequest) (AccountDeleteResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return AccountDeleteResponse{}, err
	}

	// Only a super admin, or an admin of the caller's own tenant, may delete an
	// account. The roles come from the calling service (the app gateway, or an
	// in-cluster caller holding the action token), so this backs up that token
	// rather than replacing it.
	sc := context.GetSecurityContext()
	tenant := sc.GetTenantId()
	if !sc.HasTenantAccess(security.SecurityAccessTypeDelete) || (tenant == "" && !sc.IsSuperAdmin()) {
		return AccountDeleteResponse{}, fmt.Errorf("Unauthorized")
	}

	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("Unable to create databasebase manager", "error", err)
		return AccountDeleteResponse{}, err
	}

	context.GetLogger().Info("deleting account", "account_id", query.Id)

	// A super admin deletes across tenants: tenant_delete runs as one, whatever
	// tenant its own session carries. Everyone else only inside their tenant.
	var accountDetailRow *sqlx.Row
	if sc.IsSuperAdmin() {
		accountDetailRow = databaseManager.Db.QueryRowx("SELECT * FROM cloud_accounts WHERE id = $1", query.Id)
	} else {
		accountDetailRow = databaseManager.Db.QueryRowx("SELECT * FROM cloud_accounts WHERE id = $1 AND tenant = $2", query.Id, tenant)
	}

	if accountDetailRow.Err() != nil {
		return AccountDeleteResponse{}, fmt.Errorf("invalid Account Id - %s", query.Id)
	}

	accountDetail := map[string]any{}
	err = accountDetailRow.MapScan(accountDetail)
	if err != nil {
		return AccountDeleteResponse{}, err
	}

	removeAccount := !query.OnlyClean
	if removeAccount {
		if err := CheckAccountDeletable(query.Id); err != nil {
			return AccountDeleteResponse{}, err
		}
	}

	// remove all in single transaction
	tx, err := databaseManager.Db.Begin()
	if err != nil {
		return AccountDeleteResponse{}, err
	}
	// Every early return must release the transaction, or its connection stays
	// idle in transaction holding the DELETEs' row locks. A no-op after Commit
	// or after a helper's own rollback.
	defer func() { _ = tx.Rollback() }()
	// A clean keeps the account, so its default-provider changes are recorded;
	// a full delete's ACCOUNT_DELETE event already covers the links it removes.
	if removeAccount {
		err = audit.SkipTxAudit(tx)
	} else {
		err = audit.SetTxAuditContext(tx, context)
	}
	if err != nil {
		return AccountDeleteResponse{}, fmt.Errorf("delete account: %w", err)
	}
	if err := repointNotificationRuleMirrors(context, tx, query.Id); err != nil {
		return AccountDeleteResponse{}, err
	}
	plan := accountDataDeletePlan
	if removeAccount {
		plan = slices.Clone(plan)
		if len(eeAccountRowTables) > 0 {
			plan = append(plan, deleteGroup{defaultAccountIdColumn: "account_id", tables: eeAccountRowTables})
		}
		plan = append(plan, accountRowDeletePlan...)
	}
	orphanedLLM, err := llmIntegrationsOnlyLinkedTo(tx, query.Id)
	if err != nil {
		return AccountDeleteResponse{}, err
	}
	for _, group := range plan {
		err = deleteTables(context, tx, group.tables, query.Id, group.defaultAccountIdColumn)
		if err != nil {
			return AccountDeleteResponse{}, err
		}
	}
	if err := disableLLMIntegrations(tx, orphanedLLM); err != nil {
		return AccountDeleteResponse{}, err
	}

	err = tx.Commit()
	if err != nil {
		return AccountDeleteResponse{}, err
	}

	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryAccount,
		EventType:     audit.EventTypeAccountDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      query.Id,
		AccountID:     query.Id,
		TableName:     "cloud_accounts",
		OldData:       accountDetail,
	})

	if err := audit.PublishAuditEvent(context, audit.Audit{
		AccountId:     query.Id,
		TenantId:      context.GetSecurityContext().GetTenantId(),
		UserId:        context.GetSecurityContext().GetUserId(),
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryAccount,
		EventType:     audit.EventTypeAccountDelete,
		EventState:    accountDetail,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "account",
		EventAction:   audit.EventActionDelete,
		EventStatus:   audit.EventStatusSuccess,
	}); err != nil {
		context.GetLogger().Error("failed to publish audit event", "error", err)
	}

	return AccountDeleteResponse{
		Id: query.Id,
	}, nil

}

// insertRowFromMap inserts a row into the given table using a map of column->value pairs.
// It dynamically builds the INSERT query and returns the generated id.
func insertRowFromMap(dbms *database.DatabaseManager, table string, data map[string]any) (string, error) {
	cols := make([]string, 0, len(data))
	placeholders := make([]string, 0, len(data))
	args := make([]any, 0, len(data))
	i := 1
	for col, val := range data {
		cols = append(cols, `"`+col+`"`)
		placeholders = append(placeholders, fmt.Sprintf("$%d", i))
		// Marshal map/slice values to JSON for JSONB columns
		switch v := val.(type) {
		case map[string]any, []any:
			jsonBytes, err := json.Marshal(v)
			if err != nil {
				return "", fmt.Errorf("failed to marshal %s: %w", col, err)
			}
			args = append(args, string(jsonBytes))
		default:
			args = append(args, val)
		}
		i++
	}

	query := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s) RETURNING id`,
		table, strings.Join(cols, ", "), strings.Join(placeholders, ", "))

	var id string
	err := dbms.Db.QueryRowx(query, args...).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, nil
}

// structToInsertMap converts a struct to a map using JSON marshaling (matching RPC behavior).
// Fields with omitempty that are zero-valued are excluded.
func structToInsertMap(obj any) (map[string]any, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// onboardingErrorConfig builds the copy of a create request that is stored with
// a failed onboarding in cloud_account_onboarding_errors.config. The row exists
// for diagnosis, and nothing reads credentials back from it, so they are
// redacted before the copy is encrypted. That covers access_secret, password,
// agent secrets, and a GCP service-account key passed in data.
func onboardingErrorConfig(query AccountCreateRequest) (string, error) {
	jsonQuery, err := common.MarshalJson(audit.RedactSecrets(query))
	if err != nil {
		return "", err
	}
	return common.Encrypt(string(jsonQuery))
}

func insertCloudAccountOnboardingError(tenantId string, createdBy string, cloudProvider string, config string, errorMessage any) (any, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}

	errorMessageJson, err := common.MarshalJson(errorMessage)
	if err != nil {
		return nil, err
	}

	_, err = dbManager.Db.Exec(`insert into cloud_account_onboarding_errors (tenant_id, created_by, account_name, config, error_message) values ($1, $2, $3, $4, $5)`, tenantId, createdBy, cloudProvider, config, string(errorMessageJson))
	if err != nil {
		return nil, err
	}

	return nil, nil
}

// Wire-compatible with collector-server's own CloudAccountCostReportJob
// (cloud-collector/account/etl_usage_report.go) — same exchange/queue, same
// consumer (ConsumeCloudAccountCostReportJobs), two Go modules that can't
// share the type directly.
type cloudAccountCostReportJob struct {
	JobId     string `json:"job_id"`
	AccountId string `json:"account_id"`
	TenantId  string `json:"tenant_id"`
	Month     int    `json:"month"`
	Year      int    `json:"year"`
	Backfill  bool   `json:"backfill"`
}

func CreateAccount(context *security.RequestContext, query AccountCreateRequest) (AccountCreateResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return AccountCreateResponse{}, err
	}

	createdBy := context.GetSecurityContext().GetUserId()
	tenant := context.GetSecurityContext().GetTenantId()
	if createdBy == "" && tenant == "" && !context.GetSecurityContext().IsSuperAdmin() {
		return AccountCreateResponse{}, fmt.Errorf("account: unauthorized")
	}

	if !common.IsValidK8sAccountName(query.AccountName) && strings.EqualFold(query.CloudProvider, "k8s") {
		return AccountCreateResponse{}, fmt.Errorf("account: account name is not valid")
	}

	// Normalize cloud_provider for AWS, Azure, GCP BEFORE duplicate check and validation
	// This ensures consistent matching against database enum values
	if strings.EqualFold(query.CloudProvider, "aws") {
		query.CloudProvider = "AWS"

		// Fold the optional region allowlist into the data blob the collector
		// reads, and pin the SDK bootstrap region to it. Validated here rather
		// than downstream: a malformed region yields an empty crawl that looks
		// healthy, so the person who typed it must see the error.
		data, region, regionErr := applyAWSRegions(query.Data, query.Regions, query.Region)
		if regionErr != nil {
			return AccountCreateResponse{}, regionErr
		}
		query.Data, query.Region = data, region
	} else if strings.EqualFold(query.CloudProvider, "azure") {
		query.CloudProvider = "Azure"
	} else if strings.EqualFold(query.CloudProvider, "gcp") {
		query.CloudProvider = "GCP"
	} else if strings.EqualFold(query.CloudProvider, "cloudfoundry") {
		query.CloudProvider = "CloudFoundry"
	}

	// License validation for all account types
	currentAccounts, err := getCurrentAccountCount(tenant)
	if err != nil {
		return AccountCreateResponse{}, err
	}

	maxAccounts := license.GetMaxAccounts()
	if maxAccounts == 0 {
		context.GetLogger().Warn("account create rejected: license gate",
			"reason", "max_accounts_zero",
			"tenant", tenant)
		return AccountCreateResponse{}, fmt.Errorf("account: can not add a new account, your license has expired")
	} else if maxAccounts > 0 && currentAccounts >= maxAccounts {
		context.GetLogger().Warn("account create rejected: license limit",
			"reason", "max_accounts_exceeded",
			"current", currentAccounts,
			"max", maxAccounts,
			"tenant", tenant)
		return AccountCreateResponse{}, fmt.Errorf("account: account limit exceeded for your license. maximum allowed accounts: %d", maxAccounts)
	}

	// Check for existing account to ensure idempotency
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountCreateResponse{}, fmt.Errorf("account: unable to process request, please try again")
	}
	var existingId string
	err = dbManager.Db.Get(&existingId, "SELECT id FROM cloud_accounts WHERE tenant = $1 AND account_name = $2", tenant, query.AccountName)
	if err == nil && existingId != "" {
		context.GetLogger().Warn("account: attempt to create a duplicate account", "name", query.AccountName, "tenant", tenant)
		return AccountCreateResponse{}, fmt.Errorf("account: an account with name '%s' already exists", query.AccountName)
	}

	query.CreatedBy = context.GetSecurityContext().GetUserId()
	query.UpdatedBy = context.GetSecurityContext().GetUserId()
	query.Tenant = context.GetSecurityContext().GetTenantId()

	encrtptedAccountCreateRequestConfig, err := onboardingErrorConfig(query)
	if err != nil {
		return AccountCreateResponse{}, err
	}

	if query.CloudProvider == "" {
		return AccountCreateResponse{}, fmt.Errorf("cloud_provider is required")
	}

	context.GetLogger().Info("creating account", "account_id", query.AccountType)

	k8sAccessSecret := ""
	azureCostManagementWarning := "" // Track Azure Cost Management permission issue
	awsNoCurWarning := ""            // Track AWS account onboarded without a Cost & Usage Report

	if strings.EqualFold(query.CloudProvider, "k8s") || strings.EqualFold(query.AccountType, "kubernetes") {
		k8sAccessKey := common.GenerateUUID()
		k8sAccessSecret, err = common.GenerateRandomHexString(36)
		if err != nil {
			return AccountCreateResponse{}, err
		}
		k8sAccessSecretHashed, err := common.HashPassword(k8sAccessSecret)
		if err != nil {
			return AccountCreateResponse{}, err
		}

		query.AgentAccessKey = k8sAccessKey
		query.AgentAccessSecretV2 = k8sAccessSecretHashed
		query.CloudProvider = "K8s"
		query.AccountType = "kubernetes"
	} else if strings.EqualFold(query.CloudProvider, AccountProviderSelfHosted) || strings.EqualFold(query.AccountType, AccountTypeVM) {
		// A self-hosted VM fleet has no cloud behind it: no provider API to
		// authenticate against, no billing source, no region. So unlike the cloud
		// branch below there is nothing to validate.
		//
		// It also issues no credentials, unlike the kubernetes branch above. A
		// cluster has exactly one agent, so minting its credentials alongside the
		// account is natural; a VM account holds *many* foragers, one per network
		// segment, and each gets its own identity from the VM agent integration
		// (CreateProxyAgent) together with its install command. An account-level
		// credential here would be a second, unused identity implying a one-agent
		// model we do not have.
		//
		// Without this branch the request falls through to "unknown cloud
		// provider", which is why VM fleets are currently onboarded as kubernetes
		// accounts (see #35683).
		query.CloudProvider = AccountProviderSelfHosted
		query.AccountType = AccountTypeVM
	} else if strings.EqualFold("cloud", query.AccountType) || slices.Contains([]string{"aws", "azure", "gcp", "cloudfoundry"}, strings.ToLower(query.CloudProvider)) {
		switch query.CloudProvider {
		case "AWS":
			hasRole := strings.TrimSpace(query.AssumeRole) != ""
			hasKeys := strings.TrimSpace(query.AccessKey) != "" && strings.TrimSpace(query.AccessSecret) != ""
			if !hasRole && !hasKeys {
				return AccountCreateResponse{}, fmt.Errorf("account: only supported authentication types are Secret Key and Assume Role")
			}
			if hasRole && hasKeys {
				return AccountCreateResponse{}, fmt.Errorf("account: provide either assume_role or access_key+access_secret, not both")
			}

			// Re-run validation server-side at create time (STS + CUR + S3
			// probe). Only the STS/auth step blocks onboarding: the validator
			// leaves Success=true when just the cost steps fail, so an account
			// with no usable Cost & Usage Report is created without cost data
			// rather than refused. The user is warned below and can attach a
			// CUR later via Edit Billing Config.
			validationResult := validateAWSCredentialsInternal(context.GetContext(), AwsValidateInternalRequest{
				AssumeRole:   query.AssumeRole,
				ExternalID:   query.ExternalId,
				AccessKey:    query.AccessKey,
				AccessSecret: query.AccessSecret,
				Region:       query.Region,
			})
			if !validationResult.Success {
				context.GetLogger().Error("account: AWS validation failed at create time", "error", validationResult.ErrorMessage)
				_, err2 := insertCloudAccountOnboardingError(query.Tenant, query.CreatedBy, query.CloudProvider, encrtptedAccountCreateRequestConfig, fmt.Errorf("%s", validationResult.ErrorMessage))
				if err2 != nil {
					context.GetLogger().Error("account: failed to add cloud account onboarding error", "error", err2)
				}
				return AccountCreateResponse{}, fmt.Errorf("account: %s", validationResult.ErrorMessage)
			}

			query.AccountNumber = validationResult.AccountNumber

			// Persist discovered CUR config into cloud_accounts.data using the
			// same JSON keys the CF callback uses (event_org_registration.go:676-686)
			// so collector ingestion is identical across CF / role / keys flows.
			if validationResult.Cur != nil {
				if query.Data == nil {
					query.Data = map[string]any{}
				}
				query.Data["cost_report_s3_bucket"] = validationResult.Cur.BucketName
				query.Data["cost_report_name"] = validationResult.Cur.ReportName
				query.Data["cost_report_s3_prefix"] = validationResult.Cur.Prefix
				query.Data["cost_report_s3_region"] = validationResult.Cur.Region
				query.Data["cost_report_compression"] = validationResult.Cur.Compression
				query.Data["cost_report_time_unit"] = validationResult.Cur.TimeUnit
				query.Data["cost_report_versioning"] = validationResult.Cur.Versioning
				query.Data["cost_report_format"] = validationResult.Cur.Format
				if _, ok := query.Data["cur_source"]; !ok {
					if hasKeys {
						query.Data["cur_source"] = "access_keys"
					} else {
						query.Data["cur_source"] = "manual_role"
					}
				}
			} else {
				// No usable CUR. The account is still created — cost is
				// optional — but spend, rightsizing and cost recommendations
				// stay empty until one is attached, so say so explicitly
				// rather than letting the user discover it as silence.
				awsNoCurWarning = awsNoCurWarningMsg
				context.GetLogger().Warn("aws: account will be created without cost & usage report",
					"account_number", validationResult.AccountNumber,
					"missing_permissions", validationResult.MissingPermissions)
			}
		case "Azure":
			// AccountNumber = Tenant (Directory) ID
			// AssumeRole = Subscription ID
			// AccessKey = Application (Client) ID
			if query.AssumeRole != "" {
				// Validate Azure credentials via collector-server
				validationResult := validateAzureCredentialsInternal(context.GetContext(),
					query.AccountNumber, query.AccessKey, query.AccessSecret, query.AssumeRole)

				if !validationResult.Success {
					context.GetLogger().Error("account: failed to validate azure credentials",
						"tenant_id", query.AccountNumber, "error", validationResult.ErrorMessage)
					return AccountCreateResponse{}, fmt.Errorf("account: failed to authenticate with Azure: %s", validationResult.ErrorMessage)
				}

				// Check if cost management permission is missing (non-blocking)
				if azureCostManagementWarning = azureCostWarning(validationResult); azureCostManagementWarning != "" {
					context.GetLogger().Warn("azure: account will be created without cost management access", "subscription_id", query.AssumeRole)
				}
			} else if query.AccountNumber != "" {
				cred, err := azidentity.NewClientSecretCredential(query.AccountNumber, query.AccessKey, query.AccessSecret, nil)
				if err != nil {
					context.GetLogger().Error("failed to create credential", "error", err)
				}
				scope := "https://management.azure.com/.default"
				_, err = cred.GetToken(ctx.Background(), policy.TokenRequestOptions{
					Scopes: []string{scope},
				})

				if err != nil {
					context.GetLogger().Error("account: failed to validate azure credentials", "error", err, "tenant_id", query.AccountNumber)
					return AccountCreateResponse{}, fmt.Errorf("account: failed to authenticate with Azure, please verify your credentials")
				}
				subClient, err := armsubscription.NewSubscriptionsClient(cred, nil)
				if err != nil {
					context.GetLogger().Error("failed to create subscriptions client", "error", err, "tenant_id", query.AccountNumber)
					return AccountCreateResponse{}, fmt.Errorf("failed to create subscriptions client")
				}
				var subscriptionIDs []string
				pager := subClient.NewListPager(nil)
				for pager.More() {
					page, err := pager.NextPage(ctx.Background())
					if err != nil {
						context.GetLogger().Error("failed to get next page of subscriptions", "error", err, "tenant_id", query.AccountNumber)
						return AccountCreateResponse{}, fmt.Errorf("account: failed to retrieve Azure subscriptions, please verify your credentials and permissions")
					}

					for _, sub := range page.Value {
						if sub.SubscriptionID != nil {
							subscriptionIDs = append(subscriptionIDs, *sub.SubscriptionID)
						}
					}
				}
				query.AssumeRole = strings.Join(subscriptionIDs, ",")
				if query.AssumeRole == "" {
					return AccountCreateResponse{}, fmt.Errorf("azure: no subscriptions found for the provided credentials. Ensure the service principal has Reader role on at least one subscription")
				}

				// Validate Azure credentials for the first subscription via collector-server (non-blocking)
				// If multiple subscriptions exist, check the first one as a representative sample
				// Note: Cost management permissions are granted per-subscription. Checking only the first
				// subscription may not reflect the permissions on other subscriptions.
				if len(subscriptionIDs) > 0 {
					validationResult := validateAzureCredentialsInternal(context.GetContext(),
						query.AccountNumber, query.AccessKey, query.AccessSecret, subscriptionIDs[0])

					if azureCostManagementWarning = azureCostWarning(validationResult); azureCostManagementWarning != "" {
						context.GetLogger().Warn("azure: account will be created without cost management access",
							"tenant_id", query.AccountNumber,
							"subscriptions_count", len(subscriptionIDs),
							"checked_subscription", subscriptionIDs[0])
					}
				}
			} else {
				return AccountCreateResponse{}, fmt.Errorf("account: only supported authentication types are Secret Key and Assume Role")
			}
		case "GCP":
			if query.AccessSecret == "" && query.Data == nil {
				return AccountCreateResponse{}, fmt.Errorf("account: access secret or data is required for GCP")
			}

			// validate credentials
			var credsJSON string
			if query.AccessSecret != "" {
				credsJSON = query.AccessSecret
			} else if query.Data != nil {
				// Fallback to data field if access_secret is empty
				// query.Data is a structured map[string]any; marshal it to JSON string.
				b, err := common.MarshalJson(query.Data)
				if err != nil {
					return AccountCreateResponse{}, fmt.Errorf("account: failed to marshal GCP credentials from data: %w", err)
				}
				credsJSON = string(b)
			}

			var gcpCredentials struct {
				ProjectID string `json:"project_id"`
			}
			err := json.Unmarshal([]byte(credsJSON), &gcpCredentials)
			if err != nil {
				return AccountCreateResponse{}, fmt.Errorf("account: failed to parse GCP credentials JSON: %w", err)
			}
			if gcpCredentials.ProjectID == "" {
				return AccountCreateResponse{}, fmt.Errorf("account: invalid GCP credentials, 'project_id' field is missing")
			}

			// Set account number from credentials if not already provided (e.g., by bulk onboard)
			if query.AccountNumber == "" {
				query.AccountNumber = gcpCredentials.ProjectID
			}
			validationResult := validateGCPCredentialsInternal(context.GetContext(), credsJSON, gcpCredentials.ProjectID, "", "", "")
			if !validationResult.Success {
				return AccountCreateResponse{}, fmt.Errorf("account: invalid GCP credentials: %s", validationResult.ErrorMessage)
			}
		case "CloudFoundry":
			// CF API URL is required in the data field
			if query.Data == nil {
				return AccountCreateResponse{}, fmt.Errorf("account: data field with cf_api_url is required for CloudFoundry")
			}
			cfAPIURL, _ := query.Data["cf_api_url"].(string)
			if cfAPIURL == "" {
				return AccountCreateResponse{}, fmt.Errorf("account: cf_api_url is required for CloudFoundry")
			}

			// AccessSecret holds the token or client_secret
			if query.AccessSecret == "" {
				return AccountCreateResponse{}, fmt.Errorf("account: access_secret (bearer token or UAA client secret) is required for CloudFoundry")
			}

			// Set account number from CF API URL host if not provided
			if query.AccountNumber == "" {
				parsedURL, parseErr := url.Parse(cfAPIURL)
				if parseErr == nil {
					query.AccountNumber = parsedURL.Host
				} else {
					query.AccountNumber = cfAPIURL
				}
			}

			// Validate connectivity by calling CF API /v3/info
			err := validateCFCredentialsInternal(context.GetContext(), cfAPIURL, query.AccessSecret, query.AccessKey, query.Data)
			if err != nil {
				return AccountCreateResponse{}, fmt.Errorf("account: CloudFoundry credential validation failed: %w", err)
			}
		}
	} else {
		return AccountCreateResponse{}, errors.New("account: unknown cloud provider")
	}

	if query.AccessSecret != "" {
		encryptedAccessSecret, err := common.Encrypt(query.AccessSecret)
		if err != nil {
			return AccountCreateResponse{}, err
		}
		query.AccessSecret = encryptedAccessSecret
	}

	// Generate external_id for cloud accounts (AWS/Azure/GCP) - used for EventBridge token-based account lookup
	if slices.Contains([]string{"AWS", "Azure", "GCP", "CloudFoundry"}, query.CloudProvider) && query.ExternalId == "" {
		query.ExternalId = common.GenerateUUID()
		context.GetLogger().Info("account: generated external_id for cloud account", "external_id", query.ExternalId, "provider", query.CloudProvider)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountCreateResponse{}, fmt.Errorf("failed to get database manager: %w", err)
	}

	accountFields, err := structToInsertMap(query)
	if err != nil {
		return AccountCreateResponse{}, fmt.Errorf("account: failed to convert request: %w", err)
	}
	// Remove agent-only fields that are not cloud_accounts columns
	delete(accountFields, "agent_access_key")
	delete(accountFields, "agent_access_secret")
	// regions is request-only: it was folded into the data blob above, and
	// cloud_accounts has no such column.
	delete(accountFields, "regions")

	newAccountId, err := insertRowFromMap(dbms, "cloud_accounts", accountFields)
	if err != nil {
		context.GetLogger().Error("account: failed to add cloud account", "error", err, "query", slog.AnyValue(query))
		_, err2 := insertCloudAccountOnboardingError(query.Tenant, query.CreatedBy, query.CloudProvider, encrtptedAccountCreateRequestConfig, err)
		if err2 != nil {
			context.GetLogger().Error("account: failed to add cloud account onboarding error", "error", err2)
		}

		if strings.Contains(err.Error(), "duplicate key") {
			return AccountCreateResponse{}, fmt.Errorf("account: an account with this name already exists")
		}
		return AccountCreateResponse{}, fmt.Errorf("account: unable to create account, please try again")
	}

	if query.AgentAccessKey != "" {
		agentFields := map[string]any{
			"cloud_account_id": newAccountId,
			"tenant":           query.Tenant,
			"access_key":       query.AgentAccessKey,
			"status":           "NOT_CONNECTED",
			"type":             "k8s",
		}
		if query.AgentAccessSecretV2 != "" {
			agentFields["access_secret_v2"] = query.AgentAccessSecretV2
		}
		if query.AgentAccessSecret != "" {
			agentFields["access_secret"] = query.AgentAccessSecret
		}

		_, err := insertRowFromMap(dbms, "agent", agentFields)
		if err != nil {
			context.GetLogger().Error("failed to add cloud account agent", "error", err)
			_, err2 := insertCloudAccountOnboardingError(query.Tenant, query.CreatedBy, query.CloudProvider, encrtptedAccountCreateRequestConfig, err)
			if err2 != nil {
				context.GetLogger().Error("failed to add cloud account onboarding error", "error", err2)
			}
			return AccountCreateResponse{}, fmt.Errorf("account: unable to complete account setup, please try again")
		}
	}

	// invalidate tenant cache
	err = security.InvalidateCacheForTenant(context.GetSecurityContext().GetTenantId())
	if err != nil {
		context.GetLogger().Error("unable to invalidate tenant cache", "error", err)
	}

	//load initial data
	if query.CloudProvider == "AWS" || query.CloudProvider == "Azure" || query.CloudProvider == "GCP" || query.CloudProvider == "CloudFoundry" {
		context.GetLogger().Info("account: triggering intial load for account", "account", newAccountId)
		// Backfill: this is the account's first sync, so the current month on
		// its own is whatever fraction of it has elapsed. An account connected
		// on the 20th would otherwise show 20 days of spend and no history at
		// all — no month-on-month comparison, an empty trend chart, and no
		// baseline for spend-anomaly detection to work from. The organisation
		// auto-registration path already asks for this; account creation from
		// the UI never did.
		// UTC, not local: billing periods are UTC, so a server west of it would
		// ask for the previous month during the first hours of a new UTC month.
		// That month is also what the backfill skips as already-processed, so a
		// local-time answer would skip the wrong one.
		now := time.Now().UTC()
		// #41116: this used to call cloud.StoreUsageReport synchronously in a
		// goroutine — a plain HTTP POST with no explicit timeout, so it
		// inherited common.HttpPost's 30s default. The collector runs the
		// actual billing read bound to that same request's context, so a
		// slow BigQuery export got its read cancelled at 30s: written up as
		// a failed first sync, history backfill skipped, even though the
		// account and every other sync were fine. The daily cron never hits
		// this — it publishes a CloudAccountCostReportJob to this same
		// queue instead of calling store_usage directly
		// (etl_usage_report.go, StoreDailyUsageReportForAllAccounts), so a
		// worker with no HTTP deadline does the read. Onboarding now does
		// the same: publish and return, don't block the account-create
		// response on it.
		job := cloudAccountCostReportJob{
			JobId:     uuid.New().String(),
			AccountId: newAccountId,
			TenantId:  context.GetSecurityContext().GetTenantId(),
			Month:     int(now.Month()),
			Year:      now.Year(),
			Backfill:  true,
		}
		if err := common.MqPublish(config.Config.RabbitMqCloudAccountCostReportExchange, config.Config.RabbitMqCloudAccountCostReportQueue, job,
			common.MqPublishWithContext(context.GetContext())); err != nil {
			context.GetLogger().Error("account: failed to publish cost report job for initial load", "account", newAccountId, "error", err)
		}
	}

	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryAccount,
		EventType:     audit.EventTypeAccountCreate,
		EventAction:   audit.EventActionCreate,
		TargetID:      newAccountId,
		AccountID:     newAccountId,
		TableName:     "cloud_accounts",
		NewData:       accountFields,
	})

	newAccount, err := GetAccount(context, newAccountId)
	if err != nil {
		context.GetLogger().Error("failed to get newly created account", "error", err)
	} else {
		if err := audit.PublishAuditEvent(context, audit.Audit{
			AccountId:     newAccountId,
			TenantId:      context.GetSecurityContext().GetTenantId(),
			UserId:        context.GetSecurityContext().GetUserId(),
			EventTime:     time.Now(),
			EventCategory: audit.EventCategoryAccount,
			EventType:     audit.EventTypeAccountCreate,
			EventState:    newAccount,
			EventActor:    audit.EventActorApiService,
			EventTarget:   "account",
			EventAction:   audit.EventActionCreate,
			EventStatus:   audit.EventStatusSuccess,
		}); err != nil {
			context.GetLogger().Error("failed to publish audit event", "error", err)
		}
	}
	return AccountCreateResponse{
		Id:           newAccountId,
		AccessKey:    query.AgentAccessKey,
		AccessSecret: k8sAccessSecret,
		Warning:      cmp.Or(azureCostManagementWarning, awsNoCurWarning),
	}, nil
}

func getCurrentAccountCount(tenantId string) (int, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return 0, err
	}
	var count int
	err = databaseManager.Db.Get(&count, "SELECT COUNT(*) FROM cloud_accounts WHERE tenant = $1 AND status = 'active'", tenantId)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// extractAwsAccountIdFromRoleArn extracts the AWS account ID from an IAM role ARN
// ARN format: arn:aws:iam::ACCOUNT_ID:role/ROLE_NAME
func extractAwsAccountIdFromRoleArn(roleArn string) (string, error) {
	if roleArn == "" {
		return "", fmt.Errorf("role ARN is empty")
	}

	// Split by ':' to parse ARN components
	parts := strings.Split(roleArn, ":")
	if len(parts) < 5 {
		return "", fmt.Errorf("invalid IAM role ARN format: %s", roleArn)
	}

	// ARN format: arn:aws:iam::ACCOUNT_ID:role/ROLE_NAME
	// parts[0] = "arn"
	// parts[1] = "aws"
	// parts[2] = "iam"
	// parts[3] = "" (empty for IAM)
	// parts[4] = ACCOUNT_ID
	accountId := parts[4]
	if accountId == "" {
		return "", fmt.Errorf("account ID not found in IAM role ARN: %s", roleArn)
	}

	return accountId, nil
}

// extractQueueNameFromSqsIdentifier extracts the queue name from SQS ARN, URL, or name
// Supports:
// - ARN: arn:aws:sqs:<region>:<aws-account-id>:nudgebee-eventbridge-queue
// - URL: https://sqs.<region>.amazonaws.com/<aws-account-id>/nudgebee-eventbridge-queue
// - Name: nudgebee-eventbridge-queue
func extractQueueNameFromSqsIdentifier(identifier string) string {
	if identifier == "" {
		return "nudgebee-eventbridge-queue" // default
	}

	// Check if it's an ARN (arn:aws:sqs:region:account-id:queue-name)
	if strings.HasPrefix(identifier, "arn:aws:sqs:") {
		parts := strings.Split(identifier, ":")
		if len(parts) == 6 {
			return parts[5] // queue name is the last part
		}
	}

	// Check if it's a URL (https://sqs.region.amazonaws.com/account-id/queue-name)
	if strings.Contains(identifier, "sqs.") && strings.Contains(identifier, "amazonaws.com") {
		parts := strings.Split(identifier, "/")
		if len(parts) >= 3 {
			return parts[len(parts)-1] // queue name is the last part after /
		}
	}

	// Otherwise assume it's just the queue name
	return identifier
}

func AwsOnBoardUrl(context *security.RequestContext, query AccountCreateRequest) (AwsOnBoardResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return AwsOnBoardResponse{}, err
	}
	if query.CloudProvider == "AWS" {
		createdBy := context.GetSecurityContext().GetUserId()
		tenant := context.GetSecurityContext().GetTenantId()
		randomId := fmt.Sprintf("%d", time.Now().UnixNano()/int64(time.Millisecond))
		stackName := fmt.Sprintf("connectToNudgebee-%s", randomId)
		reportName := fmt.Sprintf("nudgebeeReport-%s", randomId)
		bucketName := fmt.Sprintf("nudgebee-cur-%s", randomId)

		// Generate external_id for EventBridge token-based account lookup
		externalId := common.GenerateUUID()
		context.GetLogger().Info("account: generated external_id for AWS onboarding", "external_id", externalId)

		// Generate per-request verification token for auto-registration
		// Keyed by external_id (already unique per request)
		verificationToken, err := common.GenerateRandomHexString(32)
		if err != nil {
			return AwsOnBoardResponse{}, fmt.Errorf("account: failed to generate verification token: %w", err)
		}

		// Determine access mode (default: readwrite)
		accessMode := "readwrite"
		if query.AccountAccess == "readonly" {
			accessMode = "readonly"
		}

		// Store SHA-256 hash in tenant_attrs keyed by external_id, along with access mode
		tokenHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(verificationToken)))
		tenantAttrs := []tenantpkg.AttributeObject{
			{Name: fmt.Sprintf("aws_onboard_token_%s", externalId), Value: tokenHash},
		}
		if accessMode == "readonly" {
			tenantAttrs = append(tenantAttrs, tenantpkg.AttributeObject{
				Name: fmt.Sprintf("aws_onboard_access_mode_%s", externalId), Value: accessMode,
			})
		}
		if query.SsmAccess {
			tenantAttrs = append(tenantAttrs, tenantpkg.AttributeObject{
				Name: fmt.Sprintf("aws_onboard_ssm_access_%s", externalId), Value: "enabled",
			})
		}
		// The cloud_accounts row is created later by cloud-collector when the stack calls
		// back, so the chosen environment has to travel through tenant_attrs like the
		// access mode above. Only stored when it differs from the column default.
		if query.AccountEnv != "" && query.AccountEnv != "non_prod" {
			tenantAttrs = append(tenantAttrs, tenantpkg.AttributeObject{
				Name: fmt.Sprintf("aws_onboard_env_%s", externalId), Value: query.AccountEnv,
			})
		}
		_, err = tenantpkg.UpsertTenantAttributes(context, tenantpkg.TenantAttributeUpsertRequest{
			Object: tenantAttrs,
		})
		if err != nil {
			return AwsOnBoardResponse{}, fmt.Errorf("account: failed to store onboard token: %w", err)
		}

		// Extract AWS account ID from the instance role ARN instead of using config
		nudgebeeAwsAccountId, err := extractAwsAccountIdFromRoleArn(config.Config.NUDGEBEE_INSTANCE_ROLE)
		if err != nil {
			context.GetLogger().Error("account: failed to extract AWS account ID from instance role ARN", "error", err, "role_arn", config.Config.NUDGEBEE_INSTANCE_ROLE)
			return AwsOnBoardResponse{}, fmt.Errorf("failed to extract AWS account ID from instance role: %w", err)
		}
		context.GetLogger().Debug("account: extracted AWS account ID from instance role", "account_id", nudgebeeAwsAccountId, "role_arn", config.Config.NUDGEBEE_INSTANCE_ROLE)

		// Build CloudFormation URL using net/url package for better maintainability
		baseURL := "https://us-east-1.console.aws.amazon.com/cloudformation/home"
		params := url.Values{}
		params.Set("region", "us-east-1")

		// Fragment parameters (after #)
		fragmentParams := url.Values{}
		fragmentParams.Set("templateURL", config.Config.AWS_TEMPLATE_URL)
		fragmentParams.Set("stackName", stackName)
		fragmentParams.Set("param_NudgebeeID", tenant)
		fragmentParams.Set("param_NudgebeeExternalId", externalId)
		fragmentParams.Set("param_NudgebeeAwsAccountId", nudgebeeAwsAccountId)
		fragmentParams.Set("param_NudgebeeDomain", config.Config.BaseUrl)
		fragmentParams.Set("param_NudgebeeIamRole", config.Config.NUDGEBEE_INSTANCE_ROLE)
		fragmentParams.Set("param_ReportName", reportName)
		fragmentParams.Set("param_BucketName", bucketName)
		fragmentParams.Set("param_NudgebeeUserId", createdBy)
		fragmentParams.Set("param_NudgebeeAccountName", query.AccountName)

		// Extract queue name from SQS identifier (can be ARN, URL, or name)
		sqsQueueName := extractQueueNameFromSqsIdentifier(config.Config.CloudCollectorAwsEventbridgeSqs)
		fragmentParams.Set("param_NudgebeeSqsQueueName", sqsQueueName)

		// SNS auto-registration parameters (conditional in CF template)
		if config.Config.AwsOrgSnsTopicArn != "" {
			fragmentParams.Set("param_NudgebeePingbackArn", config.Config.AwsOrgSnsTopicArn)
			fragmentParams.Set("param_NudgebeeVerificationToken", verificationToken)
		}

		// Access mode parameter (readonly skips write policies and EventBridge)
		fragmentParams.Set("param_NudgebeeAccessMode", accessMode)

		// SSM access parameter
		if query.SsmAccess {
			fragmentParams.Set("param_NudgebeeSsmAccess", "enabled")
		}

		// Without a Cost & Usage Report the stack creates no report or bucket, so an
		// account that may not create one still connects, without cost data.
		if query.SkipCostReport {
			fragmentParams.Set("param_NudgebeeCostReport", "disabled")
		}

		cloudFormationURL := fmt.Sprintf("%s?%s#/stacks/quickcreate?%s",
			baseURL,
			params.Encode(),
			fragmentParams.Encode())

		context.GetLogger().Info("account: AWS onboard URL generated with auto-registration",
			"externalId", externalId, "tenantId", tenant)

		return AwsOnBoardResponse{
			Url:                  cloudFormationURL,
			BucketName:           bucketName,
			ExternalId:           externalId,
			AutoDetectionEnabled: config.Config.AwsOrgSnsTopicArn != "",
		}, nil
	}
	return AwsOnBoardResponse{}, fmt.Errorf("account: only for AWS")
}

// AwsOnboardStatus checks if a single-account auto-registration has completed.
func AwsOnboardStatus(ctx *security.RequestContext, req AwsOnboardStatusRequest) (AwsOnboardStatusResponse, error) {
	err := common.ValidateStruct(req)
	if err != nil {
		return AwsOnboardStatusResponse{Status: "pending"}, err
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AwsOnboardStatusResponse{Status: "pending"}, fmt.Errorf("account: failed to get database manager: %w", err)
	}

	var result struct {
		Id            string    `db:"id"`
		AccountName   string    `db:"account_name"`
		AccountNumber string    `db:"account_number"`
		CreatedAt     time.Time `db:"created_at"`
		UpdatedAt     time.Time `db:"updated_at"`
	}
	err = manager.Db.Get(&result,
		`SELECT id, account_name, account_number, created_at, updated_at
		FROM cloud_accounts
		WHERE tenant = $1 AND external_id = $2
		LIMIT 1`,
		tenantId, req.ExternalId,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AwsOnboardStatusResponse{Status: "pending"}, nil
		}
		return AwsOnboardStatusResponse{Status: "pending"}, fmt.Errorf("account: failed to query onboard status: %w", err)
	}

	isReconnected := result.UpdatedAt.Sub(result.CreatedAt) > time.Minute

	return AwsOnboardStatusResponse{
		Status:        "completed",
		AccountId:     result.Id,
		AccountName:   result.AccountName,
		AccountNumber: result.AccountNumber,
		IsReconnected: isReconnected,
	}, nil
}

const latestTemplateVersion = "5"

func CloudUpdateCloudformationPermissions(context *security.RequestContext, req CloudUpdateCloudformationPermissionsRequest) (CloudUpdateCloudformationPermissionsResponse, error) {
	err := common.ValidateStruct(req)
	if err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, err
	}

	if !context.GetSecurityContext().CanAccessAccount(req.AccountId, security.SecurityAccessTypeUpdate) {
		return CloudUpdateCloudformationPermissionsResponse{}, common.ErrorUnauthorized("unauthorized")
	}

	// Call cloud-collector to discover the stack
	body, err := json.Marshal(map[string]string{"account_id": req.AccountId})
	if err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	collectorURL := fmt.Sprintf("%s/v1/cloud/aws_cf_stack_info", config.Config.CloudCollectorServerUrl)
	httpReq, err := http.NewRequestWithContext(context.GetContext(), "POST", collectorURL, bytes.NewReader(body))
	if err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(config.Config.CloudCollectorServerTokenHeader, config.Config.CloudCollectorServerToken)
	httpReq.Header.Set("x-tenant-id", context.GetSecurityContext().GetTenantId())

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, common.PeerTransportError(context.GetContext(), "cloud collector", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != 200 {
		return CloudUpdateCloudformationPermissionsResponse{}, common.PeerResponseError(context.GetContext(), "cloud collector", resp.StatusCode, respBody)
	}

	var stackInfo struct {
		StackName       string `json:"stack_name"`
		StackRegion     string `json:"stack_region"`
		StackStatus     string `json:"stack_status"`
		TemplateVersion string `json:"template_version"`
	}
	if err := json.Unmarshal(respBody, &stackInfo); err != nil {
		return CloudUpdateCloudformationPermissionsResponse{}, fmt.Errorf("failed to parse stack info: %w", err)
	}

	needsUpdate := stackInfo.TemplateVersion != latestTemplateVersion

	// Build CloudFormation update URL
	region := stackInfo.StackRegion
	if region == "" {
		region = "us-east-1"
	}

	updateURL := fmt.Sprintf(
		"https://%s.console.aws.amazon.com/cloudformation/home?region=%s#/stacks/update/template?stackId=%s&templateURL=%s",
		region,
		region,
		url.QueryEscape(stackInfo.StackName),
		url.QueryEscape(config.Config.AWS_TEMPLATE_URL),
	)

	latest := latestTemplateVersion
	return CloudUpdateCloudformationPermissionsResponse{
		Url:             &updateURL,
		StackName:       &stackInfo.StackName,
		TemplateVersion: &stackInfo.TemplateVersion,
		LatestVersion:   &latest,
		NeedsUpdate:     &needsUpdate,
	}, nil
}

func AzureEventGridOnboardUrl(context *security.RequestContext, req AzureEventGridOnboardRequest) (AzureEventGridOnboardResponse, error) {
	if !context.GetSecurityContext().CanAccessAccount(req.AccountId, security.SecurityAccessTypeUpdate) {
		return AzureEventGridOnboardResponse{}, common.ErrorUnauthorized("unauthorized")
	}

	err := common.ValidateStruct(req)
	if err != nil {
		return AzureEventGridOnboardResponse{}, err
	}

	tenantId := context.GetSecurityContext().GetTenantId()

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AzureEventGridOnboardResponse{}, fmt.Errorf("account: failed to get database manager: %w", err)
	}

	var account struct {
		ExternalId *string `db:"external_id"`
	}
	err = manager.Db.Get(&account,
		`SELECT external_id FROM cloud_accounts
		WHERE id = $1 AND tenant = $2 AND lower(cloud_provider) = 'azure' AND status = 'active'
		LIMIT 1`,
		req.AccountId, tenantId,
	)
	if err != nil {
		return AzureEventGridOnboardResponse{}, fmt.Errorf("account: azure account not found: %w", err)
	}

	// Generate and persist external_id for accounts created before this field existed
	if account.ExternalId == nil || *account.ExternalId == "" {
		newExternalId := common.GenerateUUID()
		_, err = manager.Db.Exec(
			`UPDATE cloud_accounts SET external_id = $1 WHERE id = $2 AND tenant = $3`,
			newExternalId, req.AccountId, tenantId,
		)
		if err != nil {
			return AzureEventGridOnboardResponse{}, fmt.Errorf("account: failed to generate external_id: %w", err)
		}
		account.ExternalId = &newExternalId
		context.GetLogger().Info("account: generated external_id for existing azure account",
			slog.String("account_id", req.AccountId),
			slog.String("external_id", newExternalId),
		)
	}

	armTemplateURL := config.Config.AzureARMTemplateURL
	baseUrl := config.Config.BaseUrl

	if armTemplateURL == "" {
		return AzureEventGridOnboardResponse{}, fmt.Errorf("account: azure_arm_template_url config is not set")
	}
	if baseUrl == "" {
		return AzureEventGridOnboardResponse{}, fmt.Errorf("account: base_url config is not set")
	}

	// Build the webhook URL that Event Grid will POST events to
	webhookUrl := fmt.Sprintf("%s/api/webhooks/azure-eventgrid?token=%s", baseUrl, *account.ExternalId)

	// Build Azure Portal ARM template deployment URL
	deployURL := fmt.Sprintf(
		"https://portal.azure.com/#create/Microsoft.Template/uri/%s",
		url.PathEscape(armTemplateURL),
	)

	context.GetLogger().Info("account: generated Azure EventGrid ARM template URL",
		slog.String("account_id", req.AccountId),
	)

	// Create azure_monitor_webhook integration record if one doesn't already exist for this account.
	// This enables the frontend to show a "Real-Time Events" indicator on the accounts page.
	var existingCount int
	countErr := manager.Db.Get(&existingCount,
		`SELECT COUNT(*) FROM integrations i
		 JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		 WHERE i.type = 'azure_monitor_webhook' AND i.tenant_id = $1 AND ica.cloud_account_id = $2`,
		tenantId, req.AccountId,
	)
	if countErr != nil {
		context.GetLogger().Warn("account: failed to check existing azure_monitor_webhook integration (non-fatal)",
			slog.String("account_id", req.AccountId),
			slog.String("error", countErr.Error()),
		)
	}
	if existingCount == 0 && countErr == nil {
		integrationId := common.GenerateUUID()
		now := time.Now()
		userId := context.GetSecurityContext().GetUserId()
		tx, txErr := manager.Db.Beginx()
		if txErr == nil {
			_, txErr = tx.Exec(
				`INSERT INTO integrations (id, tenant_id, type, source, name, status, created_at, updated_at, created_by, updated_by)
				 VALUES ($1, $2, 'azure_monitor_webhook', 'user', $3, 'enabled', $4, $4, $5, $5)
				 ON CONFLICT DO NOTHING`,
				integrationId, tenantId, fmt.Sprintf("Azure Event Grid - %s", req.AccountId), now, userId,
			)
			if txErr == nil {
				_, txErr = tx.Exec(
					`INSERT INTO integration_config_values (id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by)
					 VALUES ($1, $2, 'token', $3, false, $4, $4, $5, $5)
					 ON CONFLICT DO NOTHING`,
					common.GenerateUUID(), integrationId, *account.ExternalId, now, userId,
				)
			}
			if txErr == nil {
				_, txErr = tx.Exec(
					`INSERT INTO integrations_cloud_accounts (integration_id, cloud_account_id, tenant_id)
					 VALUES ($1, $2, $3)
					 ON CONFLICT DO NOTHING`,
					integrationId, req.AccountId, tenantId,
				)
			}
			if txErr == nil {
				_ = tx.Commit()
			} else {
				database.LogRollback(tx, context.GetLogger())
				context.GetLogger().Warn("account: failed to create azure_monitor_webhook integration (non-fatal)",
					slog.String("account_id", req.AccountId),
					slog.String("error", txErr.Error()),
				)
			}
		}
	}

	return AzureEventGridOnboardResponse{
		Url:        deployURL,
		ExternalId: *account.ExternalId,
		WebhookUrl: webhookUrl,
	}, nil
}

func AwsEventBridgeOnboardUrl(context *security.RequestContext, req AwsEventBridgeOnboardRequest) (AwsEventBridgeOnboardResponse, error) {
	if !context.GetSecurityContext().CanAccessAccount(req.AccountId, security.SecurityAccessTypeUpdate) {
		return AwsEventBridgeOnboardResponse{}, common.ErrorUnauthorized("unauthorized")
	}

	err := common.ValidateStruct(req)
	if err != nil {
		return AwsEventBridgeOnboardResponse{}, err
	}

	tenantId := context.GetSecurityContext().GetTenantId()

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AwsEventBridgeOnboardResponse{}, fmt.Errorf("account: failed to get database manager: %w", err)
	}

	var acct struct {
		ExternalId *string `db:"external_id"`
	}
	err = manager.Db.Get(&acct,
		`SELECT external_id FROM cloud_accounts
		WHERE id = $1 AND tenant = $2 AND lower(cloud_provider) = 'aws' AND status = 'active'
		LIMIT 1`,
		req.AccountId, tenantId,
	)
	if err != nil {
		return AwsEventBridgeOnboardResponse{}, fmt.Errorf("account: aws account not found: %w", err)
	}

	// Generate and persist external_id for accounts created before this field existed
	if acct.ExternalId == nil || *acct.ExternalId == "" {
		newExternalId := common.GenerateUUID()
		_, err = manager.Db.Exec(
			`UPDATE cloud_accounts SET external_id = $1 WHERE id = $2 AND tenant = $3`,
			newExternalId, req.AccountId, tenantId,
		)
		if err != nil {
			return AwsEventBridgeOnboardResponse{}, fmt.Errorf("account: failed to generate external_id: %w", err)
		}
		acct.ExternalId = &newExternalId
		context.GetLogger().Info("account: generated external_id for existing aws account",
			slog.String("account_id", req.AccountId),
			slog.String("external_id", newExternalId),
		)
	}

	addonTemplateURL := config.Config.AwsEventBridgeAddonTemplateURL
	if addonTemplateURL == "" {
		return AwsEventBridgeOnboardResponse{}, fmt.Errorf("account: aws_eventbridge_addon_template_url config is not set")
	}

	nudgebeeAwsAccountId, err := extractAwsAccountIdFromRoleArn(config.Config.NUDGEBEE_INSTANCE_ROLE)
	if err != nil {
		return AwsEventBridgeOnboardResponse{}, fmt.Errorf("account: failed to extract AWS account ID: %w", err)
	}

	sqsQueueName := extractQueueNameFromSqsIdentifier(config.Config.CloudCollectorAwsEventbridgeSqs)

	// Build CloudFormation quickcreate URL for the EventBridge addon template
	baseURL := "https://us-east-1.console.aws.amazon.com/cloudformation/home"
	params := url.Values{}
	params.Set("region", "us-east-1")

	fragmentParams := url.Values{}
	fragmentParams.Set("templateURL", addonTemplateURL)
	fragmentParams.Set("stackName", fmt.Sprintf("nudgebee-eventbridge-%s", (*acct.ExternalId)[:8]))
	fragmentParams.Set("param_NudgebeeExternalId", *acct.ExternalId)
	fragmentParams.Set("param_NudgebeeAwsAccountId", nudgebeeAwsAccountId)
	fragmentParams.Set("param_NudgebeeSqsQueueName", sqsQueueName)

	cloudFormationURL := fmt.Sprintf("%s?%s#/stacks/quickcreate?%s",
		baseURL,
		params.Encode(),
		fragmentParams.Encode())

	context.GetLogger().Info("account: AWS EventBridge onboard URL generated",
		slog.String("account_id", req.AccountId),
		slog.String("external_id", *acct.ExternalId),
	)

	// Stamp connection_status.eventbridge.connected_at so the "Real-Time Events"
	// indicator can flip to active immediately. The collector overwrites
	// last_event_at on every received event; this field is only set once at
	// onboarding and represents "user has clicked Connect EventBridge".
	//
	// Use the jsonb `||` deep-merge operator instead of `jsonb_set` because
	// jsonb_set does not create intermediate objects: if the agent row's
	// connection_status has no `eventbridge` key yet, jsonb_set with path
	// '{eventbridge,connected_at}' returns the document unchanged. The merge
	// approach also preserves any sibling keys the collector has already set
	// (regions, last_event_at, etc).
	//
	// The IS NULL guard makes the call idempotent — repeated clicks of
	// Connect EventBridge don't rewrite the same value.
	now := time.Now().Format(time.RFC3339)
	if _, stampErr := manager.Db.Exec(`
		UPDATE agent
		SET updated_at = NOW(),
			connection_status = COALESCE(connection_status, '{}'::jsonb) ||
				jsonb_build_object(
					'eventbridge',
					COALESCE(connection_status->'eventbridge', '{}'::jsonb) ||
						jsonb_build_object('connected_at', $1::text)
				)
		WHERE cloud_account_id = $2
		  AND tenant IS NOT DISTINCT FROM $3
		  AND type = 'AWS'
		  AND (connection_status->'eventbridge'->'connected_at') IS NULL`,
		now, req.AccountId, tenantId,
	); stampErr != nil {
		context.GetLogger().Warn("account: failed to stamp eventbridge.connected_at (non-fatal)",
			slog.String("account_id", req.AccountId),
			slog.String("error", stampErr.Error()),
		)
	}

	return AwsEventBridgeOnboardResponse{
		Url:        cloudFormationURL,
		ExternalId: *acct.ExternalId,
	}, nil
}

func SetupGCPMonitoringWebhook(ctx *security.RequestContext, req GcpMonitoringWebhookSetupRequest) (GcpMonitoringWebhookSetupResponse, error) {
	if !ctx.GetSecurityContext().CanAccessAccount(req.AccountId, security.SecurityAccessTypeUpdate) {
		return GcpMonitoringWebhookSetupResponse{}, common.ErrorUnauthorized("unauthorized")
	}

	err := common.ValidateStruct(req)
	if err != nil {
		return GcpMonitoringWebhookSetupResponse{}, err
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	// Proxy to cloud-collector which has the SA credentials
	body, err := json.Marshal(req)
	if err != nil {
		return GcpMonitoringWebhookSetupResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	collectorURL := fmt.Sprintf("%s/v1/cloud/setup_gcp_monitoring_webhook", config.Config.CloudCollectorServerUrl)
	httpReq, err := http.NewRequestWithContext(ctx.GetContext(), "POST", collectorURL, bytes.NewReader(body))
	if err != nil {
		return GcpMonitoringWebhookSetupResponse{}, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(config.Config.CloudCollectorServerTokenHeader, config.Config.CloudCollectorServerToken)
	httpReq.Header.Set("x-tenant-id", tenantId)

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return GcpMonitoringWebhookSetupResponse{}, common.PeerTransportError(ctx.GetContext(), "cloud collector", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return GcpMonitoringWebhookSetupResponse{}, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return GcpMonitoringWebhookSetupResponse{}, common.PeerResponseError(ctx.GetContext(), "cloud collector", resp.StatusCode, respBody)
	}

	var apiResponse struct {
		Data struct {
			ChannelName string `json:"channel_name"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBody, &apiResponse); err != nil {
		return GcpMonitoringWebhookSetupResponse{}, fmt.Errorf("failed to parse response: %w", err)
	}
	if len(apiResponse.Errors) > 0 {
		return GcpMonitoringWebhookSetupResponse{}, fmt.Errorf("%s", apiResponse.Errors[0].Message)
	}

	ctx.GetLogger().Info("setup GCP monitoring webhook", "accountId", req.AccountId, "channelName", apiResponse.Data.ChannelName)

	return GcpMonitoringWebhookSetupResponse{
		ChannelName: apiResponse.Data.ChannelName,
	}, nil
}

// canUseStoredCredentials reports whether the caller may have accountId's
// stored credentials used for them: validated against the provider, or used to
// probe a permission there. That is a built-in role that reads the account, or
// a cloud Read or Write grant there (tenant-wide or bound to it). The actions
// doing it are classified accounts:Read, but an accounts grant only enumerates
// the accounts catalog and never unlocks per-account operational access
// (docs/architecture-decisions.md, the 2026-07 accounts:Read entry), so the
// action's own key is not what is checked here.
func canUseStoredCredentials(ctx *security.RequestContext, accountId string) bool {
	return ctx.GetSecurityContext().CanReadAccountData(accountId, "cloud")
}

func CheckGCPMonitoringPermission(ctx *security.RequestContext, req GcpCheckMonitoringPermissionRequest) (GcpCheckMonitoringPermissionResponse, error) {
	if !canUseStoredCredentials(ctx, req.AccountId) {
		return GcpCheckMonitoringPermissionResponse{}, common.ErrorUnauthorized("unauthorized")
	}

	err := common.ValidateStruct(req)
	if err != nil {
		return GcpCheckMonitoringPermissionResponse{}, err
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	body, err := json.Marshal(req)
	if err != nil {
		return GcpCheckMonitoringPermissionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	collectorURL := fmt.Sprintf("%s/v1/cloud/check_gcp_monitoring_permission", config.Config.CloudCollectorServerUrl)
	httpReq, err := http.NewRequestWithContext(ctx.GetContext(), "POST", collectorURL, bytes.NewReader(body))
	if err != nil {
		return GcpCheckMonitoringPermissionResponse{}, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(config.Config.CloudCollectorServerTokenHeader, config.Config.CloudCollectorServerToken)
	httpReq.Header.Set("x-tenant-id", tenantId)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return GcpCheckMonitoringPermissionResponse{}, common.PeerTransportError(ctx.GetContext(), "cloud collector", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return GcpCheckMonitoringPermissionResponse{}, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return GcpCheckMonitoringPermissionResponse{}, common.PeerResponseError(ctx.GetContext(), "cloud collector", resp.StatusCode, respBody)
	}

	var apiResponse struct {
		Data struct {
			HasPermission bool   `json:"has_permission"`
			ErrorDetail   string `json:"error_detail"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBody, &apiResponse); err != nil {
		return GcpCheckMonitoringPermissionResponse{}, fmt.Errorf("failed to parse response: %w", err)
	}
	if len(apiResponse.Errors) > 0 {
		return GcpCheckMonitoringPermissionResponse{}, fmt.Errorf("%s", apiResponse.Errors[0].Message)
	}

	return GcpCheckMonitoringPermissionResponse{
		HasPermission: apiResponse.Data.HasPermission,
		ErrorDetail:   apiResponse.Data.ErrorDetail,
	}, nil
}

func GetResource(ctx *security.RequestContext, id string) (models.Resource, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return models.Resource{}, err
	}
	r := databaseManager.Db.QueryRowx(`SELECT id, created_at, created_by, updated_at, updated_by, resourse_id, name, type,
			status, resourse_created_on, account, cloud_provider, region, arn, tenant, tags, meta,
			service_name, first_seen, last_seen, is_active, external_resource_id
		FROM cloud_resourses WHERE id = $1`, id)
	if r.Err() != nil {
		return models.Resource{}, r.Err()
	}
	rcrc := models.Resource{}
	err = r.StructScan(&rcrc)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Resource{}, common.ErrorNotFound(fmt.Sprintf("cloud resource %s not found", id))
	}
	return rcrc, err
}

func ListResource(ctx *security.RequestContext, id string) (models.Resource, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return models.Resource{}, err
	}
	r := databaseManager.Db.QueryRowx(`SELECT id, created_at, created_by, updated_at, updated_by, resourse_id, name, type,
			status, resourse_created_on, account, cloud_provider, region, arn, tenant, tags, meta,
			service_name, first_seen, last_seen, is_active, external_resource_id
		FROM cloud_resourses WHERE id = $1`, id)
	if r.Err() != nil {
		return models.Resource{}, r.Err()
	}
	rcrc := models.Resource{}
	err = r.StructScan(&rcrc)
	return rcrc, err
}

// GetResourceByWorkload resolves a K8s workload resource from cloud_resourses using
// the cloud account id plus the workload's namespace and name. It is a fallback for
// events that carry no cloud_resource_id (e.g. resolved before the resource synced).
//
// K8s workload resourse_id is "<namespace>/<Kind>/<name>" (see k8s-collector
// discovery_handler.process_service_discovery). We match on the name column plus a
// "<namespace>/%/<name>" resourse_id pattern so the Kind's exact casing comes from the
// stored row rather than being guessed from the event's SubjectType. When subjectType is
// provided it is matched case-insensitively against the type column, disambiguating the
// common case of a Deployment/Service/Ingress sharing a name in the same namespace.
//
// The query is tenant-scoped (in addition to account) for multi-tenant isolation and
// fails fast on an empty tenant, per the security-context SQL-filter convention. Returns
// an empty Resource (nil error) when nothing matches, so callers can apply their own
// not-found handling.
func GetResourceByWorkload(ctx *security.RequestContext, accountId, namespace, name, subjectType string) (models.Resource, error) {
	if accountId == "" || namespace == "" || name == "" {
		return models.Resource{}, nil
	}
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return models.Resource{}, fmt.Errorf("tenant id is required to resolve resource by workload")
	}
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return models.Resource{}, err
	}
	const columns = `id, created_at, created_by, updated_at, updated_by, resourse_id, name, type,
			status, resourse_created_on, account, cloud_provider, region, arn, tenant, tags, meta,
			service_name, first_seen, last_seen, is_active, external_resource_id`
	pattern := namespace + "/%/" + name
	var r *sqlx.Row
	if subjectType != "" {
		r = databaseManager.Db.QueryRowx(`SELECT `+columns+`
			FROM cloud_resourses
			WHERE tenant = $1 AND account = $2 AND name = $3 AND resourse_id LIKE $4
				AND LOWER(type) = $5 AND cloud_provider = 'K8s'
			ORDER BY last_seen DESC NULLS LAST
			LIMIT 1`, tenantId, accountId, name, pattern, strings.ToLower(subjectType))
	} else {
		r = databaseManager.Db.QueryRowx(`SELECT `+columns+`
			FROM cloud_resourses
			WHERE tenant = $1 AND account = $2 AND name = $3 AND resourse_id LIKE $4
				AND cloud_provider = 'K8s'
			ORDER BY last_seen DESC NULLS LAST
			LIMIT 1`, tenantId, accountId, name, pattern)
	}
	if r.Err() != nil {
		return models.Resource{}, r.Err()
	}
	rcrc := models.Resource{}
	err = r.StructScan(&rcrc)
	if errors.Is(err, sql.ErrNoRows) {
		return models.Resource{}, nil
	}
	return rcrc, err
}

func GetAccount(ctx *security.RequestContext, id string) (models.Account, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return models.Account{}, err
	}
	r := databaseManager.Db.QueryRowx(`SELECT id, cloud_provider, account_number, account_name, created_at, created_by,
			updated_at, updated_by, billing_source, start_date, tenant, assume_role, region, status,
			account_url, budget, synced_at, sync_status, account_access, account_purpose, data,
			access_key, access_secret, account_type, agent_access_key, agent_access_secret,
			agent_synced_at, sync_status_message, external_id, etl_attempt, parent_account_id,
			access_secret_v2, account_env
		FROM cloud_accounts WHERE id = $1`, id)
	if r.Err() != nil {
		return models.Account{}, r.Err()
	}
	acnt := models.Account{}
	err = r.StructScan(&acnt)
	return acnt, err
}

func ListAccounts(ctx *security.RequestContext, tenantId string) ([]models.Account, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return []models.Account{}, err
	}
	rows, err := databaseManager.Db.Queryx(`SELECT id, cloud_provider, account_number, account_name, created_at, created_by,
			updated_at, updated_by, billing_source, start_date, tenant, assume_role, region, status,
			account_url, budget, synced_at, sync_status, account_access, account_purpose, data,
			access_key, access_secret, account_type, agent_access_key, agent_access_secret,
			agent_synced_at, sync_status_message, external_id, etl_attempt, parent_account_id,
			access_secret_v2, account_env
		FROM cloud_accounts WHERE tenant = $1 AND cloud_provider = 'K8s' AND status = 'active'`, tenantId)
	if err != nil {
		return []models.Account{}, err
	}
	defer func(ctx *security.RequestContext) {
		err := rows.Close()
		if err != nil {
			ctx.GetLogger().Error("Error closing rows", "error", err)
		}
	}(ctx)

	rowsMap := make([]models.Account, 0)
	for rows.Next() {
		var row = models.Account{}
		err = rows.StructScan(&row)
		if err != nil {
			return nil, err
		}
		rowsMap = append(rowsMap, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return rowsMap, nil
}

// ListActiveAccountsWithConnectedAgents returns a tenant's active accounts.
// When includeCloudAccounts is false (the original behavior), only K8s
// accounts with a CONNECTED agent qualify. When true, every active account of
// any cloud_provider qualifies, except a K8s account whose agent is not
// CONNECTED — so stale recommendations from a disconnected cluster are still
// excluded, but AWS/Azure/GCP accounts (which have no agent row at all) are
// never gated on agent status.
func ListActiveAccountsWithConnectedAgents(ctx *security.RequestContext, tenantId string, includeCloudAccounts bool) ([]models.Account, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return []models.Account{}, err
	}
	query := `SELECT DISTINCT ca.id, ca.cloud_provider, ca.account_number, ca.account_name,
			ca.created_at, ca.created_by, ca.updated_at, ca.updated_by, ca.billing_source, ca.start_date,
			ca.tenant, ca.assume_role, ca.region, ca.status, ca.account_url, ca.budget, ca.synced_at,
			ca.sync_status, ca.account_access, ca.account_purpose, ca.data, ca.access_key,
			ca.access_secret, ca.account_type, ca.agent_access_key, ca.agent_access_secret,
			ca.agent_synced_at, ca.sync_status_message, ca.external_id, ca.etl_attempt,
			ca.parent_account_id, ca.access_secret_v2, ca.account_env
		FROM cloud_accounts ca, agent ag
		WHERE ca.cloud_provider = 'K8s' AND ca.status = 'active' AND ca.id = ag.cloud_account_id
			AND ag.status = 'CONNECTED' AND ca.tenant = $1`
	if includeCloudAccounts {
		query = `SELECT DISTINCT ca.id, ca.cloud_provider, ca.account_number, ca.account_name,
			ca.created_at, ca.created_by, ca.updated_at, ca.updated_by, ca.billing_source, ca.start_date,
			ca.tenant, ca.assume_role, ca.region, ca.status, ca.account_url, ca.budget, ca.synced_at,
			ca.sync_status, ca.account_access, ca.account_purpose, ca.data, ca.access_key,
			ca.access_secret, ca.account_type, ca.agent_access_key, ca.agent_access_secret,
			ca.agent_synced_at, ca.sync_status_message, ca.external_id, ca.etl_attempt,
			ca.parent_account_id, ca.access_secret_v2, ca.account_env
		FROM cloud_accounts ca
		WHERE ca.status = 'active' AND ca.tenant = $1
			AND (
				ca.cloud_provider <> 'K8s'
				OR EXISTS (SELECT 1 FROM agent ag WHERE ag.cloud_account_id = ca.id AND ag.status = 'CONNECTED')
			)`
	}
	rows, err := databaseManager.Db.Queryx(query, tenantId)
	if err != nil {
		return []models.Account{}, err
	}
	defer func(ctx *security.RequestContext) {
		err := rows.Close()
		if err != nil {
			ctx.GetLogger().Error("Error closing rows", "error", err)
		}
	}(ctx)

	rowsMap := make([]models.Account, 0)
	for rows.Next() {
		var row = models.Account{}
		err = rows.StructScan(&row)
		if err != nil {
			return nil, err
		}
		rowsMap = append(rowsMap, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return rowsMap, nil
}

func GetActiveK8sNodeCountForAccounts(tenantId string) ([]models.AccountNodeCount, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	rows, err := databaseManager.Db.Queryx("SELECT kn.cloud_account_id, count(kn.name) FROM k8s_nodes kn, tenant t WHERE kn.is_active AND kn.tenant_id = t.id AND t.id = $1 GROUP BY cloud_account_id", tenantId)
	if err != nil {
		return nil, err
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			slog.Error("Error closing rows", "error", err)
		}
	}()

	accountNodeCounts := make([]models.AccountNodeCount, 0)
	for rows.Next() {
		var accountNodeCount models.AccountNodeCount
		if err := rows.Scan(&accountNodeCount.CloudAccountId, &accountNodeCount.Count); err != nil {
			return nil, err
		}
		accountNodeCounts = append(accountNodeCounts, accountNodeCount)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return accountNodeCounts, nil
}

// ValidateCloudCredentials validates cloud provider credentials and checks required permissions
// This function does NOT create an account - it only validates credentials and permissions
// Returns a list of missing permissions (if any) but always succeeds for valid credentials
func ValidateCloudCredentials(context *security.RequestContext, query ValidateCloudCredentialsRequest) (ValidateCloudCredentialsResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return ValidateCloudCredentialsResponse{}, err
	}

	// Normalize cloud provider name
	provider := strings.TrimSpace(query.CloudProvider)
	if strings.EqualFold(provider, "azure") {
		provider = "Azure"
	} else if strings.EqualFold(provider, "gcp") {
		provider = "GCP"
	} else if strings.EqualFold(provider, "aws") {
		provider = "AWS"
	}

	context.GetLogger().Info("validating cloud credentials", "provider", provider)

	switch provider {
	case "AWS":
		// AccountID resolves the credentials of an already-onboarded account
		// server-side, for callers (Edit Billing Config) that only have a CUR
		// report name and no raw secret. Mirrors the GCP branch below, but AWS
		// has two credential shapes: assume_role is stored in plaintext, while
		// access_secret is encrypted at rest.
		if query.AccountID != "" {
			if !canUseStoredCredentials(context, query.AccountID) {
				return ValidateCloudCredentialsResponse{}, common.ErrorUnauthorized("unauthorized")
			}
			acct, err := GetAccount(context, query.AccountID)
			if err != nil {
				return ValidateCloudCredentialsResponse{}, fmt.Errorf("failed to load account %s: %w", query.AccountID, err)
			}
			switch {
			case acct.AssumeRole != nil && strings.TrimSpace(*acct.AssumeRole) != "":
				query.AssumeRole = *acct.AssumeRole
				if acct.ExternalId != nil {
					query.ExternalID = *acct.ExternalId
				}
			case acct.AccessKey != nil && strings.TrimSpace(*acct.AccessKey) != "" && acct.AccessSecret != nil && *acct.AccessSecret != "":
				decrypted, derr := common.Decrypt(*acct.AccessSecret)
				if derr != nil {
					return ValidateCloudCredentialsResponse{}, fmt.Errorf("failed to decrypt credentials for account %s: %w", query.AccountID, derr)
				}
				query.AccessKey = *acct.AccessKey
				query.AccessSecret = decrypted
			default:
				return ValidateCloudCredentialsResponse{
					Success:      false,
					Provider:     provider,
					ErrorMessage: "no stored credentials found for this account",
				}, nil
			}
			if query.Region == "" && acct.Region != nil {
				query.Region = *acct.Region
			}
		}

		hasRole := strings.TrimSpace(query.AssumeRole) != ""
		hasKeys := strings.TrimSpace(query.AccessKey) != "" && strings.TrimSpace(query.AccessSecret) != ""
		if !hasRole && !hasKeys {
			return ValidateCloudCredentialsResponse{
				Success:      false,
				Provider:     provider,
				ErrorMessage: "AWS credentials require either assume_role or access_key+access_secret",
			}, nil
		}
		if hasRole && hasKeys {
			return ValidateCloudCredentialsResponse{
				Success:      false,
				Provider:     provider,
				ErrorMessage: "provide either assume_role or access_key+access_secret, not both",
			}, nil
		}

		result := validateAWSCredentialsInternal(context.GetContext(), AwsValidateInternalRequest{
			AssumeRole:    query.AssumeRole,
			ExternalID:    query.ExternalID,
			AccessKey:     query.AccessKey,
			AccessSecret:  query.AccessSecret,
			Region:        query.Region,
			CurReportName: query.CurReportName,
			CurS3Bucket:   query.CurS3Bucket,
		})

		if !result.Success {
			context.GetLogger().Warn("aws credentials validation failed",
				"assume_role", query.AssumeRole != "",
				"access_key", query.AccessKey != "",
				"error", result.ErrorMessage)
		} else {
			context.GetLogger().Info("aws credentials validated successfully",
				"account_number", result.AccountNumber)
		}

		return result, nil

	case "Azure":
		// AccountID resolves an already-onboarded account's stored identity
		// server-side, for callers (the Rotate Client Secret flow) that hold only
		// the account id and the new secret. Mirrors the AWS/GCP branches above.
		// The tenant/client ID and a representative subscription come from the row;
		// only the secret is supplied fresh by the caller.
		if query.AccountID != "" {
			if !canUseStoredCredentials(context, query.AccountID) {
				return ValidateCloudCredentialsResponse{}, common.ErrorUnauthorized("unauthorized")
			}
			acct, err := GetAccount(context, query.AccountID)
			if err != nil {
				return ValidateCloudCredentialsResponse{}, fmt.Errorf("failed to load account %s: %w", query.AccountID, err)
			}
			if query.TenantID == "" && acct.AccountNumber != nil {
				query.TenantID = *acct.AccountNumber
			}
			if query.ClientID == "" && acct.AccessKey != nil {
				query.ClientID = *acct.AccessKey
			}
			// assume_role holds comma-joined subscription IDs; validate against the
			// first as a representative sample (same strategy as AzureBulkOnboard).
			if query.SubscriptionID == "" && acct.AssumeRole != nil {
				query.SubscriptionID = firstSubscription(*acct.AssumeRole)
			}
		}

		// Validate required Azure fields
		if query.TenantID == "" || query.ClientID == "" || query.ClientSecret == "" || query.SubscriptionID == "" {
			return ValidateCloudCredentialsResponse{
				Success:      false,
				Provider:     provider,
				ErrorMessage: "Azure credentials require tenant_id, client_id, client_secret, and subscription_id",
			}, nil
		}

		// Call internal validator
		result := validateAzureCredentialsInternal(context.GetContext(), query.TenantID, query.ClientID, query.ClientSecret, query.SubscriptionID)

		// Log results
		if len(result.MissingPermissions) > 0 {
			context.GetLogger().Warn("azure credentials validated with missing permissions",
				"subscription_id", query.SubscriptionID,
				"missing_permissions", result.MissingPermissions)
		} else {
			context.GetLogger().Info("azure credentials validated successfully",
				"subscription_id", query.SubscriptionID)
		}

		return result, nil

	case "GCP":
		// AccountID resolves the credentials of an already-onboarded account
		// server-side, for callers (e.g. Edit Billing Config) that only have
		// billing fields and no raw service account key.
		if query.AccountID != "" {
			if !canUseStoredCredentials(context, query.AccountID) {
				return ValidateCloudCredentialsResponse{}, common.ErrorUnauthorized("unauthorized")
			}
			acct, err := GetAccount(context, query.AccountID)
			if err != nil {
				return ValidateCloudCredentialsResponse{}, fmt.Errorf("failed to load account %s: %w", query.AccountID, err)
			}
			if acct.AccessSecret == nil || *acct.AccessSecret == "" {
				return ValidateCloudCredentialsResponse{
					Success:      false,
					Provider:     provider,
					ErrorMessage: "no stored credentials found for this account",
				}, nil
			}
			decrypted, err := common.Decrypt(*acct.AccessSecret)
			if err != nil {
				return ValidateCloudCredentialsResponse{}, fmt.Errorf("failed to decrypt credentials for account %s: %w", query.AccountID, err)
			}
			query.CredentialsJSON = decrypted
			if query.ProjectID == "" && acct.AccountNumber != nil {
				query.ProjectID = *acct.AccountNumber
			}
		}

		// Validate required GCP fields
		if query.CredentialsJSON == "" || query.ProjectID == "" {
			return ValidateCloudCredentialsResponse{
				Success:      false,
				Provider:     provider,
				ErrorMessage: "GCP credentials require credentials_json and project_id",
			}, nil
		}

		// Call internal validator
		result := validateGCPCredentialsInternal(context.GetContext(), query.CredentialsJSON, query.ProjectID, query.BillingProjectID, query.BillingDatasetID, query.BillingTableID)

		// Log results
		if len(result.MissingPermissions) > 0 {
			context.GetLogger().Warn("gcp credentials validated with missing permissions",
				"project_id", query.ProjectID,
				"missing_permissions", result.MissingPermissions)
		} else {
			context.GetLogger().Info("gcp credentials validated successfully",
				"project_id", query.ProjectID)
		}

		return result, nil

	default:
		return ValidateCloudCredentialsResponse{
			Success:      false,
			ErrorMessage: fmt.Sprintf("unsupported cloud provider: %s (supported: AWS, Azure, GCP)", provider),
		}, nil
	}
}

// ListAzureSubscriptions discovers all accessible Azure subscriptions using provided service principal credentials
func ListAzureSubscriptions(context *security.RequestContext, query AzureListSubscriptionsRequest) (AzureListSubscriptionsResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return AzureListSubscriptionsResponse{}, err
	}

	subscriptions, err := listAzureSubscriptionsInternal(context.GetContext(), query.TenantID, query.ClientID, query.ClientSecret)
	if err != nil {
		return AzureListSubscriptionsResponse{}, fmt.Errorf("failed to list Azure subscriptions: %w", err)
	}

	return AzureListSubscriptionsResponse{Subscriptions: subscriptions}, nil
}

// AzureBulkOnboard creates multiple cloud_accounts rows for a list of Azure subscriptions,
// sharing the same service principal credentials.
func AzureBulkOnboard(context *security.RequestContext, query AzureBulkOnboardRequest) (AzureBulkOnboardResponse, error) {
	err := common.ValidateStruct(query)
	if err != nil {
		return AzureBulkOnboardResponse{}, err
	}

	if len(query.Subscriptions) == 0 {
		return AzureBulkOnboardResponse{}, fmt.Errorf("at least one subscription is required")
	}

	createdBy := context.GetSecurityContext().GetUserId()
	tenant := context.GetSecurityContext().GetTenantId()

	// Validate credentials once using the first subscription
	firstSub := query.Subscriptions[0]
	validationResult := validateAzureCredentialsInternal(context.GetContext(),
		query.TenantID, query.ClientID, query.ClientSecret, firstSub.SubscriptionID)
	if !validationResult.Success {
		return AzureBulkOnboardResponse{}, fmt.Errorf("invalid Azure credentials: %s", validationResult.ErrorMessage)
	}

	response := AzureBulkOnboardResponse{
		Accounts: make([]AzureBulkOnboardAccountResult, 0, len(query.Subscriptions)),
	}

	// Create the first subscription as the parent account
	firstAccountName := query.AccountName
	if len(query.Subscriptions) > 1 {
		displayName := firstSub.DisplayName
		if displayName == "" {
			displayName = firstSub.SubscriptionID
		}
		firstAccountName = fmt.Sprintf("%s - %s", query.AccountName, displayName)
	}

	firstResp, err := CreateAccount(context, AccountCreateRequest{
		AccountName:   firstAccountName,
		AccountEnv:    query.AccountEnv,
		CloudProvider: "Azure",
		AccountType:   "cloud",
		Tenant:        tenant,
		CreatedBy:     createdBy,
		UpdatedBy:     createdBy,
		AccountNumber: query.TenantID,
		AccessKey:     query.ClientID,
		AccessSecret:  query.ClientSecret,
		AssumeRole:    firstSub.SubscriptionID,
	})
	if err != nil {
		return AzureBulkOnboardResponse{}, fmt.Errorf("failed to create parent account for subscription %s: %w", firstSub.SubscriptionID, err)
	}

	parentID := firstResp.Id
	response.ParentID = parentID
	response.Accounts = append(response.Accounts, AzureBulkOnboardAccountResult{
		SubscriptionID: firstSub.SubscriptionID,
		AccountID:      firstResp.Id,
		Status:         "created",
		Warning:        firstResp.Warning,
	})

	// Create remaining subscriptions as children concurrently
	remaining := query.Subscriptions[1:]
	if len(remaining) > 0 {
		results := make([]AzureBulkOnboardAccountResult, len(remaining))
		var wg sync.WaitGroup
		sem := make(chan struct{}, azureBulkOnboardConcurrency)
		for i, sub := range remaining {
			wg.Add(1)
			go func(idx int, sub AzureBulkOnboardSubInput) {
				defer wg.Done()
				sem <- struct{}{}        // Acquire token
				defer func() { <-sem }() // Release token
				result := AzureBulkOnboardAccountResult{SubscriptionID: sub.SubscriptionID}

				displayName := sub.DisplayName
				if displayName == "" {
					displayName = sub.SubscriptionID
				}
				accountName := fmt.Sprintf("%s - %s", query.AccountName, displayName)

				createResp, err := CreateAccount(context, AccountCreateRequest{
					AccountName:     accountName,
					AccountEnv:      query.AccountEnv,
					CloudProvider:   "Azure",
					AccountType:     "cloud",
					Tenant:          tenant,
					CreatedBy:       createdBy,
					UpdatedBy:       createdBy,
					AccountNumber:   query.TenantID,
					AccessKey:       query.ClientID,
					AccessSecret:    query.ClientSecret,
					AssumeRole:      sub.SubscriptionID,
					ParentAccountId: parentID,
				})
				if err != nil {
					result.Status = "error"
					result.Error = err.Error()
				} else {
					result.AccountID = createResp.Id
					result.Status = "created"
					result.Warning = createResp.Warning
				}
				results[idx] = result
			}(i, sub)
		}
		wg.Wait()
		response.Accounts = append(response.Accounts, results...)
	}

	return response, nil
}

func RegenerateAgentKeys(ctx *security.RequestContext, accountId string, agentType string) (AgentRegenerateKeyResponse, error) {
	if agentType == "" {
		agentType = "k8s"
	}
	if !ctx.GetSecurityContext().CanAccessAccount(accountId, security.SecurityAccessTypeUpdate) {
		return AgentRegenerateKeyResponse{}, common.ErrorUnauthorized("unauthorized")
	}
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AgentRegenerateKeyResponse{}, err
	}

	agent := models.Agent{}
	err = databaseManager.Db.Get(&agent, `SELECT id, created_at, updated_at, tenant, cloud_account_id, type, status,
			last_connected_at, access_key, access_secret, status_message, last_synced_at, version,
			k8s_version, connection_status, k8s_provider, access_secret_v2
		FROM agent WHERE cloud_account_id = $1 AND type = $2`, accountId, agentType)
	if err != nil {
		return AgentRegenerateKeyResponse{}, err
	}

	oldAccessKey := ""
	if agent.AccessKey != nil {
		oldAccessKey = *agent.AccessKey
	}

	secretKey, err := common.GenerateRandomHexString(36)
	if err != nil {
		return AgentRegenerateKeyResponse{}, err
	}
	accessKey := common.GenerateUUID()
	hashedKey, err := common.HashPassword(secretKey)
	if err != nil {
		return AgentRegenerateKeyResponse{}, err
	}
	agent.AccessSecretV2 = &hashedKey
	agent.AccessKey = &accessKey

	tx, err := databaseManager.Db.Beginx()
	if err != nil {
		return AgentRegenerateKeyResponse{}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	_, err = tx.Exec("UPDATE agent SET access_key = $1, access_secret_v2 = $2, access_secret='' WHERE id = $3", *agent.AccessKey, *agent.AccessSecretV2, agent.Id)
	if err != nil {
		return AgentRegenerateKeyResponse{}, err
	}

	switch agentType {
	case "k8s":
		_, err = tx.Exec("UPDATE cloud_accounts SET agent_access_key = $1, access_secret_v2 = $2, agent_access_secret='' WHERE id = $3", *agent.AccessKey, *agent.AccessSecretV2, accountId)
		if err != nil {
			return AgentRegenerateKeyResponse{}, err
		}
	case "proxy":
		_, err = tx.Exec("UPDATE integration_config_values SET value = $1, updated_at = NOW() WHERE name = 'access_key' AND value = $2", *agent.AccessKey, oldAccessKey)
		if err != nil {
			return AgentRegenerateKeyResponse{}, err
		}
	}

	if err = tx.Commit(); err != nil {
		return AgentRegenerateKeyResponse{}, fmt.Errorf("failed to commit transaction: %w", err)
	}

	// Single audit row under the K8s Agent category so token (re)generation
	// surfaces on the Audit page's "K8s Agent" tab. Emitted here (not in the
	// API handler) so it reflects the real success path and isn't double-written
	// alongside a separate ACCOUNTS change-log row.
	if auditErr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		AccountId:     accountId,
		TenantId:      ctx.GetSecurityContext().GetTenantId(),
		UserId:        ctx.GetSecurityContext().GetUserId(),
		EventTime:     time.Now().UTC(),
		EventCategory: audit.EventCategoryK8sAgent,
		EventType:     audit.EventTypeUpdateAgentToken,
		EventState:    map[string]any{"account_id": accountId, "agent_type": agentType},
		EventActor:    audit.EventActorApiService,
		EventTarget:   accountId,
		EventAction:   audit.EventActionUpdate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"agent_type": agentType},
	}}}); auditErr != nil {
		ctx.GetLogger().Error("failed to create agent token audit", "error", auditErr)
	}

	return AgentRegenerateKeyResponse{
		AccessKey:    *agent.AccessKey,
		AccessSecret: secretKey,
		AccountId:    accountId,
	}, nil
}
func CleanUpAgentTask(ctx *security.RequestContext) error {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	taskCleanupDuration := 1800
	_, err = databaseManager.Db.Exec(fmt.Sprintf("update agent_task set status = 'TIMEOUT' where status = 'TODO' and created_at < (CURRENT_TIMESTAMP - INTERVAL '%d seconds')", taskCleanupDuration))
	if err != nil {
		return err
	}

	// A PROCESSING task was picked up, so the agent may have applied it and may still
	// report back. The marker lets readers say so (adapter.agentTaskResolution).
	_, err = databaseManager.Db.Exec(fmt.Sprintf(`update agent_task set status = 'TIMEOUT', response = COALESCE(response, '{}'::jsonb) || '{"timed_out_after_pickup": true}'::jsonb where status = 'PROCESSING' and created_at < (CURRENT_TIMESTAMP - INTERVAL '%d seconds')`, taskCleanupDuration*2))
	if err != nil {
		return err
	}
	return nil
}

func canWriteAccountAttrs(sc *security.SecurityContext, accountId string) bool {
	if accountId == "" {
		return false
	}
	// HasAccountAccess also accepts namespace roles; this action is account-admin/tenant-admin only.
	return sc.HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		(sc.IsSuperAdmin() || sc.IsTenantAdmin() || sc.HasScopedRole(security.AUTH_ACCOUNT_ADMIN_ROLE, accountId))
}

// eeAttrValidators check EE-only account attributes on write; OSS never names
// them. EE code adds them via RegisterEEAttrValidator.
var eeAttrValidators []func(sc *security.SecurityContext, attr AccountAttr) error

// RegisterEEAttrValidator adds a check UpsertAccountAttrs runs on every
// attribute written. It returns nil for attributes it does not own.
func RegisterEEAttrValidator(validate func(sc *security.SecurityContext, attr AccountAttr) error) {
	eeAttrValidators = append(eeAttrValidators, validate)
}

// UpsertAccountAttrs inserts or updates cloud account attributes, scoped to tenant
func UpsertAccountAttrs(context *security.RequestContext, request AccountAttrUpsertRequest) (AccountAttrUpsertResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return AccountAttrUpsertResponse{}, err
	}

	sc := context.GetSecurityContext()
	tenantId := sc.GetTenantId()
	if tenantId == "" {
		return AccountAttrUpsertResponse{}, fmt.Errorf("unauthorized: missing tenant")
	}

	for _, attr := range request.Objects {
		if !canWriteAccountAttrs(sc, attr.CloudAccountId) {
			return AccountAttrUpsertResponse{}, common.ErrorUnauthorized("Not Allowed")
		}
		if err := validateKnowledgePolicyAttribute(sc, attr); err != nil {
			return AccountAttrUpsertResponse{}, err
		}
		if err := validateEventAnalysisAttribute(sc, attr); err != nil {
			return AccountAttrUpsertResponse{}, err
		}
		if err := validateNudgebeeWorkloadsAttribute(context.GetSecurityContext(), attr); err != nil {
			return AccountAttrUpsertResponse{}, err
		}
		if err := validateMaxReplicasAttribute(context.GetSecurityContext(), attr); err != nil {
			return AccountAttrUpsertResponse{}, err
		}
		for _, validate := range eeAttrValidators {
			if err := validate(context.GetSecurityContext(), attr); err != nil {
				return AccountAttrUpsertResponse{}, err
			}
		}
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountAttrUpsertResponse{}, fmt.Errorf("failed to get database: %w", err)
	}

	// Collect unique account IDs and verify tenant ownership in a single query
	accountIdSet := make(map[string]struct{})
	for _, attr := range request.Objects {
		accountIdSet[attr.CloudAccountId] = struct{}{}
	}
	uniqueAccountIds := make([]string, 0, len(accountIdSet))
	for id := range accountIdSet {
		if !context.GetSecurityContext().CanAccessAccount(id, security.SecurityAccessTypeUpdate) {
			return AccountAttrUpsertResponse{}, common.ErrorUnauthorized("access denied for account")
		}
		uniqueAccountIds = append(uniqueAccountIds, id)
	}

	query, args, err := sqlx.In("SELECT id FROM cloud_accounts WHERE id IN (?) AND tenant = ?", uniqueAccountIds, tenantId)
	if err != nil {
		return AccountAttrUpsertResponse{}, fmt.Errorf("failed to build query: %w", err)
	}
	query = dbms.Db.Rebind(query)

	var verifiedIds []string
	err = dbms.Db.Select(&verifiedIds, query, args...)
	if err != nil {
		return AccountAttrUpsertResponse{}, fmt.Errorf("failed to verify account ownership: %w", err)
	}

	if len(verifiedIds) != len(uniqueAccountIds) {
		verifiedSet := make(map[string]struct{}, len(verifiedIds))
		for _, id := range verifiedIds {
			verifiedSet[id] = struct{}{}
		}
		for _, id := range uniqueAccountIds {
			if _, ok := verifiedSet[id]; !ok {
				return AccountAttrUpsertResponse{}, fmt.Errorf("unauthorized: account %s not found or does not belong to tenant", id)
			}
		}
	}

	// Build a single bulk INSERT ... ON CONFLICT statement
	valueStrings := make([]string, 0, len(request.Objects))
	valueArgs := make([]any, 0, len(request.Objects)*3)
	for i, attr := range request.Objects {
		base := i*3 + 1
		valueStrings = append(valueStrings, fmt.Sprintf("($%d, $%d, $%d)", base, base+1, base+2))
		valueArgs = append(valueArgs, attr.CloudAccountId, attr.Name, attr.Value)
	}

	bulkQuery := fmt.Sprintf(
		`INSERT INTO cloud_account_attrs (cloud_account_id, name, value) VALUES %s
		ON CONFLICT (cloud_account_id, name) DO UPDATE SET value = EXCLUDED.value`,
		strings.Join(valueStrings, ", "))

	result, err := dbms.Db.Exec(bulkQuery, valueArgs...)
	if err != nil {
		return AccountAttrUpsertResponse{}, fmt.Errorf("failed to upsert account attributes: %w", err)
	}

	affected, _ := result.RowsAffected()
	return AccountAttrUpsertResponse{AffectedRows: int(affected)}, nil
}

// UpdateAccountByAction updates a cloud account's status or name, scoped to tenant
func UpdateAccountByAction(context *security.RequestContext, request AccountUpdateRequest) (AccountUpdateResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return AccountUpdateResponse{}, err
	}

	tenantId := context.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return AccountUpdateResponse{}, fmt.Errorf("unauthorized: missing tenant")
	}

	// Gate on access to the target account. tenant_admin passes for any
	// account in the tenant; account_admin only for its assigned accounts.
	// Required because callers now include per-account roles (actions.yaml)
	// and the UPDATE below is scoped by tenant only.
	if !context.GetSecurityContext().CanAccessAccount(request.Id, security.SecurityAccessTypeUpdate) {
		return AccountUpdateResponse{}, common.ErrorUnauthorized("Not Allowed")
	}

	if request.Status == "" && request.AccountName == "" && request.AccountEnv == "" && len(request.Data) == 0 && request.Regions == nil {
		return AccountUpdateResponse{}, fmt.Errorf("at least one of status, account_name, account_env, data, or regions must be provided")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountUpdateResponse{}, fmt.Errorf("failed to get database: %w", err)
	}

	setClauses := []string{}
	args := []any{}
	argIdx := 1

	if request.Status != "" {
		setClauses = append(setClauses, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, request.Status)
		argIdx++
	}
	if request.AccountName != "" {
		if strings.EqualFold(strings.TrimSpace(request.AccountName), "demo") {
			return AccountUpdateResponse{}, fmt.Errorf("account name 'Demo' is reserved and cannot be used")
		}
		setClauses = append(setClauses, fmt.Sprintf("account_name = $%d", argIdx))
		args = append(args, request.AccountName)
		argIdx++
	}
	if request.AccountEnv != "" {
		setClauses = append(setClauses, fmt.Sprintf("account_env = $%d", argIdx))
		args = append(args, request.AccountEnv)
		argIdx++
	}
	// data and regions both write the data column, so they resolve to a single
	// assignment — emitting one SET clause each makes Postgres reject the whole
	// statement with "multiple assignments to same column".
	dataToWrite := request.Data
	regionToWrite := ""
	// Whether to emit the clause at all, tracked separately from the map being
	// non-empty: clearing the last key leaves an empty map that must still be
	// written, or the deletion is silently dropped.
	writeData := len(request.Data) > 0
	if request.Regions != nil {
		// Merge rather than replace: the data blob also carries the CUR billing
		// config, and writing a regions-only object here would wipe it.
		merged, region, regionErr := mergeAccountRegions(dbms, request.Id, tenantId, *request.Regions, request.Data)
		if regionErr != nil {
			return AccountUpdateResponse{}, regionErr
		}
		dataToWrite = merged
		regionToWrite = region
		writeData = true
	} else if writeData {
		// A data write replaces the whole column, so an unrelated edit — the CUR
		// billing config, say — would drop the region allowlist and silently
		// return the account to region auto-discovery, breaking collection for a
		// region-scoped role. Carry the stored allowlist across such a write.
		carried, carryErr := carryForwardRegions(dbms, request.Id, tenantId, request.Data)
		if carryErr != nil {
			return AccountUpdateResponse{}, carryErr
		}
		dataToWrite = carried
	}
	if writeData {
		dataJSON, jsonErr := json.Marshal(dataToWrite)
		if jsonErr != nil {
			return AccountUpdateResponse{}, fmt.Errorf("failed to marshal data: %w", jsonErr)
		}
		setClauses = append(setClauses, fmt.Sprintf("data = $%d", argIdx))
		args = append(args, string(dataJSON))
		argIdx++
	}
	if regionToWrite != "" {
		setClauses = append(setClauses, fmt.Sprintf("region = $%d", argIdx))
		args = append(args, regionToWrite)
		argIdx++
	}

	setClauses = append(setClauses, fmt.Sprintf("updated_by = $%d", argIdx))
	args = append(args, context.GetSecurityContext().GetUserId())
	argIdx++

	setClauses = append(setClauses, "updated_at = now()")

	query := fmt.Sprintf("UPDATE cloud_accounts SET %s WHERE id = $%d AND tenant = $%d",
		strings.Join(setClauses, ", "), argIdx, argIdx+1)
	args = append(args, request.Id, tenantId)

	result, err := dbms.Db.Exec(query, args...)
	if err != nil {
		return AccountUpdateResponse{}, fmt.Errorf("failed to update account: %w", err)
	}

	affected, _ := result.RowsAffected()
	if affected > 0 {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryAccount,
			EventType:     audit.EventTypeAccountUpdate,
			EventAction:   audit.EventActionUpdate,
			TargetID:      request.Id,
			AccountID:     request.Id,
			TableName:     "cloud_accounts",
			NewData:       map[string]any{"id": request.Id, "status": request.Status, "account_name": request.AccountName, "account_env": request.AccountEnv},
		})
	}
	return AccountUpdateResponse{AffectedRows: int(affected)}, nil
}

// llmIntegrationsOnlyLinkedTo returns the enabled LLM integrations linked to
// this account and no other, except the tenant default. Deleting the account
// would leave them with no accounts, which makes an LLM integration
// tenant-wide; nobody chose that, so they are disabled instead and an admin
// decides their scope. The tenant default stays enabled: every account without
// its own default already uses it, so nothing changes for anyone.
func llmIntegrationsOnlyLinkedTo(tx *sql.Tx, accountId string) ([]string, error) {
	rows, err := tx.Query(`
		SELECT i.id::text FROM integrations i
		JOIN integrations_cloud_accounts ia ON ia.integration_id = i.id
		WHERE ia.cloud_account_id = $1 AND i.type = 'llm' AND i.status = 'enabled'
		  AND NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts o
		                  WHERE o.integration_id = i.id AND o.cloud_account_id <> $1)
		  AND NOT EXISTS (SELECT 1 FROM integration_config_values d
		                  WHERE d.integration_id = i.id AND d.name = 'default_llm_provider' AND d.value = 'true')`, accountId)
	if err != nil {
		return nil, fmt.Errorf("account: failed to find LLM integrations linked only to %s: %w", accountId, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func disableLLMIntegrations(tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// A status change resets integrations.health in the database (trigger,
	// V1025, #40994).
	if _, err := tx.Exec(`UPDATE integrations SET status = 'disabled', updated_at = now() WHERE id = ANY($1::uuid[])`, pq.Array(ids)); err != nil {
		return fmt.Errorf("account: failed to disable LLM integrations left with no accounts: %w", err)
	}
	return nil
}

// firstSubscription returns the first subscription ID from a comma-joined
// assume_role value. Azure stores an account's subscription IDs comma-joined in
// assume_role; validation only needs one representative subscription.
func firstSubscription(assumeRole string) string {
	return strings.TrimSpace(strings.Split(assumeRole, ",")[0])
}

// UpdateAccountCredentials rotates a connected account's stored credential in
// place, keeping its history. Supported: an Azure client secret, a GCP
// service-account key, and AWS access keys or role ARN. The new credential is
// validated against the account's stored identity before it is written.
//
// A credential belongs to an identity, not to one account: an Azure secret to
// an app registration, a GCP key to a service account, an AWS key to an IAM
// user or a role ARN to a role. Bulk onboarding stores a
// copy on every subscription's or project's row, so the write covers every
// account in the tenant on the same identity that the caller may update —
// otherwise the siblings keep the dead credential and stay dark. Collection
// then restarts at once (resumeCollection) instead of waiting for the daily
// cost sync and the events backoff.
//
// ValidateOnly runs every check — including the provider's live validation —
// and reports how many accounts a save would update, without writing. The
// modal's Validate button uses it, so it checks exactly what Save will.
//
// It deliberately does NOT extend the generic UpdateAccountByAction: rotation
// is validate-before-write and security-sensitive, and does not belong in the
// generic column setter.
func UpdateAccountCredentials(context *security.RequestContext, request AccountUpdateCredentialsRequest) (AccountUpdateCredentialsResponse, error) {
	if err := common.ValidateStruct(request); err != nil {
		return AccountUpdateCredentialsResponse{}, err
	}

	sc := context.GetSecurityContext()
	tenantId := sc.GetTenantId()
	if tenantId == "" {
		return AccountUpdateCredentialsResponse{}, fmt.Errorf("unauthorized: missing tenant")
	}

	// Gate on the target account (same check as UpdateAccountByAction).
	if !sc.HasAccountAccess(request.Id, security.SecurityAccessTypeUpdate) {
		return AccountUpdateCredentialsResponse{}, common.ErrorUnauthorized("Not Allowed")
	}

	acct, err := GetAccount(context, request.Id)
	if err != nil {
		return AccountUpdateCredentialsResponse{}, fmt.Errorf("failed to load account %s: %w", request.Id, err)
	}
	if acct.Tenant != tenantId {
		return AccountUpdateCredentialsResponse{}, common.ErrorUnauthorized("Not Allowed")
	}
	if !strings.EqualFold(strings.TrimSpace(request.CloudProvider), acct.CloudProvider) {
		return AccountUpdateCredentialsResponse{}, fmt.Errorf("account %s is not a %s account", request.Id, request.CloudProvider)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountUpdateCredentialsResponse{}, fmt.Errorf("failed to get database: %w", err)
	}

	var rotation credentialRotation
	switch strings.ToLower(acct.CloudProvider) {
	case "azure":
		rotation, err = prepareAzureRotation(context, dbms, tenantId, acct, request)
	case "gcp":
		rotation, err = prepareGcpRotation(context, dbms, tenantId, acct, request)
	case "aws":
		rotation, err = prepareAwsRotation(context, dbms, tenantId, acct, request)
	default:
		err = fmt.Errorf("credential rotation is supported for Azure, GCP and AWS accounts only")
	}
	if err != nil {
		return AccountUpdateCredentialsResponse{}, err
	}

	targets := credentialRotationTargets(request.Id, rotation.group, func(id string) bool {
		return sc.HasAccountAccess(id, security.SecurityAccessTypeUpdate)
	})
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.Id)
	}
	if request.ValidateOnly {
		return AccountUpdateCredentialsResponse{AffectedRows: len(ids)}, nil
	}

	// A NULL parameter leaves its column as it is, so one fixed statement
	// serves every provider.
	var updated []string
	err = dbms.Db.Select(&updated, `UPDATE cloud_accounts SET
			access_secret = COALESCE($1, access_secret),
			access_key = COALESCE($2, access_key),
			assume_role = COALESCE($3, assume_role),
			updated_by = $4, updated_at = now()
		WHERE id = ANY($5::uuid[]) AND tenant = $6 RETURNING id::text`,
		rotation.accessSecret, rotation.accessKey, rotation.assumeRole, sc.GetUserId(), pq.Array(ids), tenantId)
	if err != nil {
		return AccountUpdateCredentialsResponse{}, fmt.Errorf("failed to update credentials: %w", err)
	}
	affected := len(updated)

	// Never record the credential itself in the audit trail.
	for _, id := range updated {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryAccount,
			EventType:     audit.EventTypeAccountUpdate,
			EventAction:   audit.EventActionUpdate,
			TargetID:      id,
			AccountID:     id,
			TableName:     "cloud_accounts",
			NewData:       map[string]any{"id": id, "cloud_provider": acct.CloudProvider, "credential_rotated": true, "rotated_from_account": request.Id},
		})
	}

	resumeCollection(context, dbms, tenantId, activeTargets(targets, updated))

	context.GetLogger().Info("credential rotation succeeded", "provider", acct.CloudProvider,
		"account_id", request.Id, "accounts_updated", affected, "accounts_sharing_identity", len(rotation.group))

	return AccountUpdateCredentialsResponse{AffectedRows: affected}, nil
}

// credentialRotation is what a provider's preparation hands back: the
// cloud_accounts credential columns to write (nil leaves a column unchanged;
// accessSecret is already encrypted), and every account in the tenant on the
// same identity (before the caller's per-account access check).
type credentialRotation struct {
	accessSecret *string
	accessKey    *string
	assumeRole   *string
	group        []credentialGroupMember
}

// encryptSecret encrypts a credential for the access_secret column.
func encryptSecret(secret string) (*string, error) {
	encrypted, err := common.Encrypt(secret)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt credential: %w", err)
	}
	return &encrypted, nil
}

// prepareAzureRotation validates a new client secret against the account's
// stored tenant, client ID and first subscription, and finds every Azure
// account on the same app registration.
func prepareAzureRotation(context *security.RequestContext, dbms *database.DatabaseManager, tenantId string, acct models.Account, request AccountUpdateCredentialsRequest) (credentialRotation, error) {
	if acct.AccountNumber == nil || acct.AccessKey == nil || acct.AssumeRole == nil {
		return credentialRotation{}, fmt.Errorf("account %s is missing its Azure tenant, client ID or subscription", request.Id)
	}
	if strings.TrimSpace(request.ClientSecret) == "" {
		return credentialRotation{}, fmt.Errorf("a new client secret is required")
	}

	// Validate the NEW secret against the account's stored identity before any
	// write. assume_role holds comma-joined subscription IDs — validate against
	// the first as a representative sample.
	validation := validateAzureCredentialsInternal(context.GetContext(),
		*acct.AccountNumber, *acct.AccessKey, request.ClientSecret, firstSubscription(*acct.AssumeRole))
	if !validation.Success {
		context.GetLogger().Warn("azure credential rotation: validation failed",
			"account_id", request.Id, "error", validation.ErrorMessage)
		msg := validation.ErrorMessage
		if msg == "" {
			msg = "the new secret could not be validated with Azure"
		}
		return credentialRotation{}, fmt.Errorf("account: %s", msg)
	}

	var group []credentialGroupMember
	err := dbms.Db.Select(&group, `SELECT id::text AS id, status FROM cloud_accounts
		WHERE tenant = $1 AND lower(cloud_provider) = 'azure' AND account_number = $2 AND access_key = $3`,
		tenantId, *acct.AccountNumber, *acct.AccessKey)
	if err != nil {
		return credentialRotation{}, fmt.Errorf("failed to find accounts sharing this app registration: %w", err)
	}
	secret, err := encryptSecret(request.ClientSecret)
	if err != nil {
		return credentialRotation{}, err
	}
	return credentialRotation{accessSecret: secret, group: group}, nil
}

// gcpServiceAccountKey is the part of a GCP service-account key JSON that
// rotation checks. The rest of the key is stored as given.
type gcpServiceAccountKey struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

// parseGcpServiceAccountKey checks that keyJSON is a complete service-account
// key — the same fields the onboarding modal requires.
func parseGcpServiceAccountKey(keyJSON string) (gcpServiceAccountKey, error) {
	var key gcpServiceAccountKey
	if err := json.Unmarshal([]byte(keyJSON), &key); err != nil {
		return gcpServiceAccountKey{}, fmt.Errorf("the new key is not valid JSON")
	}
	if key.Type != "service_account" {
		return gcpServiceAccountKey{}, fmt.Errorf("the new key is not a service-account key (type is %q)", key.Type)
	}
	if key.ProjectID == "" || key.ClientEmail == "" || key.PrivateKey == "" {
		return gcpServiceAccountKey{}, fmt.Errorf("the new key is missing project_id, client_email or private_key")
	}
	return key, nil
}

// gcpBillingConfig reads the BigQuery billing export an account was set up
// with (cloud_accounts.data.billing_data), so the new key is checked against
// the same table the cost sync reads. Empty strings when none is configured.
func gcpBillingConfig(data *string) (projectID, datasetID, tableID string) {
	if data == nil || *data == "" {
		return "", "", ""
	}
	var parsed struct {
		BillingData struct {
			BillingProjectID string `json:"billing_project_id"`
			DatasetName      string `json:"dataset_name"`
			TableName        string `json:"table_name"`
		} `json:"billing_data"`
	}
	if err := json.Unmarshal([]byte(*data), &parsed); err != nil {
		return "", "", ""
	}
	b := parsed.BillingData
	return b.BillingProjectID, b.DatasetName, b.TableName
}

// prepareGcpRotation validates a new service-account key for the account's
// project (and its billing export, if set up) and finds every GCP account in the
// tenant using the same service account. The new key must belong to the same
// service account as the stored one: a different service account carries
// different permissions, which is a re-onboarding, not a rotation.
//
// The service account's email lives only inside the encrypted key, so finding
// the accounts that share it means decrypting each GCP account's key in the
// tenant. An account whose key can't be read is left out of the group.
func prepareGcpRotation(context *security.RequestContext, dbms *database.DatabaseManager, tenantId string, acct models.Account, request AccountUpdateCredentialsRequest) (credentialRotation, error) {
	if acct.AccountNumber == nil || *acct.AccountNumber == "" {
		return credentialRotation{}, fmt.Errorf("account %s is missing its GCP project ID", request.Id)
	}
	if strings.TrimSpace(request.CredentialsJSON) == "" {
		return credentialRotation{}, fmt.Errorf("a new service-account key is required")
	}
	newKey, err := parseGcpServiceAccountKey(request.CredentialsJSON)
	if err != nil {
		return credentialRotation{}, fmt.Errorf("account: %w", err)
	}

	storedEmail, err := storedGcpServiceAccountEmail(acct.AccessSecret)
	if err != nil {
		return credentialRotation{}, fmt.Errorf("account: can't read the key stored on this account, so the new key can't be matched to it: %w", err)
	}
	if !strings.EqualFold(newKey.ClientEmail, storedEmail) {
		return credentialRotation{}, fmt.Errorf("account: the new key belongs to %s, but this account uses %s. Upload a new key for %s", newKey.ClientEmail, storedEmail, storedEmail)
	}

	billingProject, billingDataset, billingTable := gcpBillingConfig(acct.Data)
	validation := validateGCPCredentialsInternal(context.GetContext(), request.CredentialsJSON, *acct.AccountNumber, billingProject, billingDataset, billingTable)
	if !validation.Success {
		context.GetLogger().Warn("gcp credential rotation: validation failed",
			"account_id", request.Id, "error", validation.ErrorMessage)
		msg := validation.ErrorMessage
		if msg == "" {
			msg = "the new key could not be validated with GCP"
		}
		return credentialRotation{}, fmt.Errorf("account: %s", msg)
	}

	var rows []struct {
		Id           string  `db:"id"`
		Status       string  `db:"status"`
		AccessSecret *string `db:"access_secret"`
	}
	err = dbms.Db.Select(&rows, `SELECT id::text AS id, status, access_secret FROM cloud_accounts
		WHERE tenant = $1 AND lower(cloud_provider) = 'gcp'`, tenantId)
	if err != nil {
		return credentialRotation{}, fmt.Errorf("failed to find accounts sharing this service account: %w", err)
	}
	var group []credentialGroupMember
	for _, r := range rows {
		email, err := storedGcpServiceAccountEmail(r.AccessSecret)
		if err != nil {
			context.GetLogger().Warn("gcp credential rotation: skipping an account whose stored key can't be read", "account_id", r.Id, "error", err)
			continue
		}
		if strings.EqualFold(email, storedEmail) {
			group = append(group, credentialGroupMember{Id: r.Id, Status: r.Status})
		}
	}
	secret, err := encryptSecret(request.CredentialsJSON)
	if err != nil {
		return credentialRotation{}, err
	}
	return credentialRotation{accessSecret: secret, group: group}, nil
}

// awsRoleArnPattern matches an IAM role ARN in the aws partition or a
// hyphenated one (aws-cn, aws-us-gov, aws-iso-b, ...) and captures the 12-digit
// AWS account ID it belongs to.
var awsRoleArnPattern = regexp.MustCompile(`^arn:aws(?:-[a-z]+)*:iam::(\d{12}):role/.+$`)

// awsRoleArnAccount returns the AWS account ID an IAM role ARN belongs to.
func awsRoleArnAccount(roleArn string) (string, bool) {
	m := awsRoleArnPattern.FindStringSubmatch(roleArn)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// awsCurConfig reads the Cost & Usage Report an AWS account was set up with
// (cloud_accounts.data), so new credentials are checked against the same
// report the cost sync reads. Empty strings when none is recorded.
func awsCurConfig(data *string) (reportName, bucket string) {
	if data == nil || *data == "" {
		return "", ""
	}
	var parsed struct {
		ReportName string `json:"cost_report_name"`
		Bucket     string `json:"cost_report_s3_bucket"`
	}
	if err := json.Unmarshal([]byte(*data), &parsed); err != nil {
		return "", ""
	}
	return parsed.ReportName, parsed.Bucket
}

func trimmedOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

// prepareAwsRotation replaces an AWS account's credentials in the mode it was
// connected with: a new role ARN for a role account, a new key pair for an
// access-key account. Switching modes is refused — the collector picks the mode
// from which columns are set, and does so in a different order in its SDK and
// CLI paths, so an account must never hold both. The external ID is kept:
// CloudFormation accounts also use it to match their EventBridge events.
//
// The new credentials must belong to the account's AWS account ID. For a role
// that is checked from the ARN before any AWS call, so the stored external ID is
// never sent to a role in another AWS account; for keys, STS reports it.
func prepareAwsRotation(context *security.RequestContext, dbms *database.DatabaseManager, tenantId string, acct models.Account, request AccountUpdateCredentialsRequest) (credentialRotation, error) {
	awsAccountID := trimmedOrEmpty(acct.AccountNumber)
	if awsAccountID == "" {
		return credentialRotation{}, fmt.Errorf("account %s is missing its AWS account ID", request.Id)
	}
	storedRole := trimmedOrEmpty(acct.AssumeRole)
	storedKey := trimmedOrEmpty(acct.AccessKey)
	if storedRole != "" && storedKey != "" {
		// Onboarding never stores both, but the org registrar can add a role to a
		// key account. The collector's SDK path prefers the key and its CLI path
		// the role, so rotating either one would leave the other in charge
		// somewhere. Re-adding the account resolves it cleanly.
		return credentialRotation{}, fmt.Errorf("account: this account has both an IAM role and access keys stored, so it isn't clear which one to replace. Re-add it with a single connection type")
	}
	newRole := strings.TrimSpace(request.AssumeRole)
	newKey := strings.TrimSpace(request.AccessKey)
	newSecret := strings.TrimSpace(request.AccessSecret)
	curReport, curBucket := awsCurConfig(acct.Data)

	validationRequest := AwsValidateInternalRequest{
		Region:        trimmedOrEmpty(acct.Region),
		CurReportName: curReport,
		CurS3Bucket:   curBucket,
	}
	var rotation credentialRotation
	switch {
	case storedRole != "":
		if newKey != "" || newSecret != "" {
			return credentialRotation{}, fmt.Errorf("account: this account connects with an IAM role. Enter the new role ARN; switching to access keys isn't supported here")
		}
		if newRole == "" {
			return credentialRotation{}, fmt.Errorf("account: a new role ARN is required")
		}
		roleAccount, ok := awsRoleArnAccount(newRole)
		if !ok {
			return credentialRotation{}, fmt.Errorf("account: %q is not an IAM role ARN (arn:aws:iam::<account-id>:role/<name>)", newRole)
		}
		if roleAccount != awsAccountID {
			return credentialRotation{}, fmt.Errorf("account: the role belongs to AWS account %s, but this account is %s", roleAccount, awsAccountID)
		}
		validationRequest.AssumeRole = newRole
		validationRequest.ExternalID = trimmedOrEmpty(acct.ExternalId)
		rotation.assumeRole = &newRole
	case storedKey != "":
		if newRole != "" {
			return credentialRotation{}, fmt.Errorf("account: this account connects with access keys. Enter a new access key pair; switching to a role isn't supported here")
		}
		if newKey == "" || newSecret == "" {
			return credentialRotation{}, fmt.Errorf("account: a new access key ID and secret access key are required")
		}
		validationRequest.AccessKey = newKey
		validationRequest.AccessSecret = newSecret
		secret, err := encryptSecret(newSecret)
		if err != nil {
			return credentialRotation{}, err
		}
		rotation.accessKey = &newKey
		rotation.accessSecret = secret
	default:
		return credentialRotation{}, fmt.Errorf("account %s has no stored AWS role or access key to replace", request.Id)
	}

	validation := validateAWSCredentialsInternal(context.GetContext(), validationRequest)
	if !validation.Success {
		context.GetLogger().Warn("aws credential rotation: validation failed",
			"account_id", request.Id, "error", validation.ErrorMessage)
		msg := validation.ErrorMessage
		if msg == "" {
			msg = "the new credentials could not be validated with AWS"
		}
		return credentialRotation{}, fmt.Errorf("account: %s", msg)
	}
	if validation.AccountNumber == "" {
		return credentialRotation{}, fmt.Errorf("account: AWS didn't report which account these credentials belong to, so they can't be matched to %s", awsAccountID)
	}
	if validation.AccountNumber != awsAccountID {
		return credentialRotation{}, fmt.Errorf("account: these credentials belong to AWS account %s, but this account is %s", validation.AccountNumber, awsAccountID)
	}

	// Match siblings on the column's stored value as-is, not the trimmed one, so
	// stray whitespace in stored data doesn't drop the group.
	var err error
	if rotation.assumeRole != nil {
		err = dbms.Db.Select(&rotation.group, `SELECT id::text AS id, status FROM cloud_accounts
			WHERE tenant = $1 AND lower(cloud_provider) = 'aws' AND assume_role = $2`, tenantId, *acct.AssumeRole)
	} else {
		err = dbms.Db.Select(&rotation.group, `SELECT id::text AS id, status FROM cloud_accounts
			WHERE tenant = $1 AND lower(cloud_provider) = 'aws' AND access_key = $2`, tenantId, *acct.AccessKey)
	}
	if err != nil {
		return credentialRotation{}, fmt.Errorf("failed to find accounts sharing these AWS credentials: %w", err)
	}
	return rotation, nil
}

// storedGcpServiceAccountEmail decrypts a stored GCP key and returns the
// service account it belongs to.
func storedGcpServiceAccountEmail(accessSecret *string) (string, error) {
	if accessSecret == nil || *accessSecret == "" {
		return "", fmt.Errorf("no key stored")
	}
	decrypted, err := common.Decrypt(*accessSecret)
	if err != nil {
		return "", fmt.Errorf("decrypt: %w", err)
	}
	var key gcpServiceAccountKey
	if err := json.Unmarshal([]byte(decrypted), &key); err != nil || key.ClientEmail == "" {
		return "", fmt.Errorf("stored key has no client_email")
	}
	return key.ClientEmail, nil
}

// credentialGroupMember is one account on the same identity (Azure app
// registration, GCP service account, AWS role or access key) as the account
// being rotated.
type credentialGroupMember struct {
	Id     string `db:"id"`
	Status string `db:"status"`
}

// credentialRotationTargets picks the accounts a rotation writes: every member
// of the identity's group the caller may update. The account the rotation was
// started from is always included (its access was checked before validation),
// even if the group query somehow missed it.
func credentialRotationTargets(requestedId string, group []credentialGroupMember, canUpdate func(id string) bool) []credentialGroupMember {
	targets := make([]credentialGroupMember, 0, len(group)+1)
	foundRequested := false
	for _, m := range group {
		if m.Id == requestedId {
			foundRequested = true
			targets = append(targets, m)
			continue
		}
		if canUpdate(m.Id) {
			targets = append(targets, m)
		}
	}
	if !foundRequested {
		targets = append(targets, credentialGroupMember{Id: requestedId, Status: "active"})
	}
	return targets
}

// activeTargets returns the ids among targets that were actually updated and are
// active. Disabled accounts get the new credential but aren't collected, so
// there is nothing to restart for them.
func activeTargets(targets []credentialGroupMember, updated []string) []string {
	wasUpdated := make(map[string]bool, len(updated))
	for _, id := range updated {
		wasUpdated[id] = true
	}
	var ids []string
	for _, t := range targets {
		if wasUpdated[t.Id] && t.Status == "active" {
			ids = append(ids, t.Id)
		}
	}
	return ids
}

// resumeCollection restarts collection for accounts whose credential was just
// rotated, so the user doesn't wait for the schedules to notice:
//   - Events: a rejected credential backs event polling off to once an hour
//     (#40393). Dropping retry_after and auth_failures from
//     agent.connection_status.events puts the account back on the next
//     10-minute tick.
//   - Cost: the cost sync is daily. One current-month job per account, the same
//     job onboarding publishes. One per account only — the collector drops a
//     second concurrent job for the same account.
//
// Best-effort: the credential is already saved, and the schedules recover on
// their own if any of this fails, so errors are logged and not returned.
func resumeCollection(context *security.RequestContext, dbms *database.DatabaseManager, tenantId string, accountIds []string) {
	if len(accountIds) == 0 {
		return
	}
	if _, err := dbms.Db.Exec(`UPDATE agent
		SET connection_status = connection_status #- '{events,retry_after}' #- '{events,auth_failures}'
		WHERE cloud_account_id = ANY($1::uuid[]) AND connection_status->'events' IS NOT NULL`,
		pq.Array(accountIds)); err != nil {
		context.GetLogger().Error("credential rotation: failed to clear events backoff", "error", err, "accounts", accountIds)
	}

	now := time.Now().UTC()
	for _, id := range accountIds {
		job := cloudAccountCostReportJob{
			JobId:     uuid.New().String(),
			AccountId: id,
			TenantId:  tenantId,
			Month:     int(now.Month()),
			Year:      now.Year(),
		}
		if err := common.MqPublish(config.Config.RabbitMqCloudAccountCostReportExchange, config.Config.RabbitMqCloudAccountCostReportQueue, job,
			common.MqPublishWithContext(context.GetContext())); err != nil {
			context.GetLogger().Error("credential rotation: failed to publish cost sync job", "account", id, "error", err)
		}
	}
}
