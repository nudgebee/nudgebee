package core

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"nudgebee/services/audit"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// MCPWriteToolsField is the MCP integration setting listing the server's
// tools that ask for approval before Nubi runs them (#40399).
const MCPWriteToolsField = "write_tools"

// MCPWriteByDefaultField is the MCP integration setting that makes every tool
// its server doesn't mark read-only (annotations.readOnlyHint) ask for approval
// too (#43649): "true" is on; "false", empty or no value is off.
const MCPWriteByDefaultField = "write_by_default"

// withMCPWriteByDefault turns the setting on for a new MCP integration,
// unless the caller chose a value. Integrations created before it existed have
// no value, so they keep running unmarked tools without asking.
func withMCPWriteByDefault(values []IntegrationConfigValue) []IntegrationConfigValue {
	for i, v := range values {
		if v.Name == MCPWriteByDefaultField {
			if v.Value == "" {
				values[i].Value = "true"
			}
			return values
		}
	}
	return append(values, IntegrationConfigValue{Name: MCPWriteByDefaultField, Value: "true"})
}

// UpdateMCPApproval saves only an MCP integration's approval settings, so the
// MCP Servers view can change them without re-submitting (and re-testing) the
// whole integration. A nil setting is left as it is. writeTools is the server's
// own tool names, comma separated (empty for none); writeByDefault makes every
// tool the server doesn't mark read-only ask too.
func UpdateMCPApproval(ctx *security.RequestContext, integrationID string, writeTools *string, writeByDefault *bool) error {
	if _, err := uuid.Parse(integrationID); err != nil {
		return errors.New("integrations: integration_id must be a valid id")
	}
	settings := [][2]string{}
	if writeTools != nil {
		names := []string{}
		for _, name := range strings.Split(*writeTools, ",") {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		settings = append(settings, [2]string{MCPWriteToolsField, strings.Join(names, ",")})
	}
	if writeByDefault != nil {
		settings = append(settings, [2]string{MCPWriteByDefaultField, strconv.FormatBool(*writeByDefault)})
	}
	if len(settings) == 0 {
		return errors.New("integrations: send write_tools or write_by_default")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("integrations: failed to get database manager: %w", err)
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	// One transaction, so a request that changes both settings saves both or neither.
	tx, err := dbms.Db.BeginTxx(ctx.GetContext(), nil)
	if err != nil {
		return fmt.Errorf("integrations: failed to start transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var name string
	err = tx.QueryRowxContext(ctx.GetContext(), `SELECT name FROM integrations WHERE id = $1 AND tenant_id = $2 AND lower(type) = 'mcp'`, integrationID, tenantID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("integrations: MCP integration not found")
	}
	if err != nil {
		return fmt.Errorf("integrations: failed to find MCP integration: %w", err)
	}

	now := time.Now()
	state := map[string]any{"type": "mcp", "name": name}
	prevState := map[string]any{}
	for _, setting := range settings {
		field, value := setting[0], setting[1]
		var previous sql.NullString
		_ = tx.QueryRowxContext(ctx.GetContext(), `SELECT value FROM integration_config_values WHERE integration_id = $1 AND name = $2`, integrationID, field).Scan(&previous)
		if _, err = tx.ExecContext(ctx.GetContext(), `
			INSERT INTO integration_config_values(id, integration_id, name, value, is_encrypted, created_at, updated_at, created_by, updated_by)
			VALUES ($1, $2, $3, $4, false, $5, $5, $6, $6)
			ON CONFLICT(integration_id, name)
			DO UPDATE SET value = excluded.value, is_encrypted = false, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
			uuid.NewString(), integrationID, field, value, now, userID); err != nil {
			return fmt.Errorf("integrations: failed to save %s: %w", field, err)
		}
		state[field] = value
		prevState[field] = previous.String
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("integrations: failed to save MCP approval settings: %w", err)
	}
	InvalidateIntegrationCache()

	auditEvent := audit.Audit{
		UserId:         userID,
		TenantId:       tenantID,
		EventTime:      now.UTC(),
		EventCategory:  audit.EventCategoryIntegration,
		EventTarget:    "integration",
		EventType:      audit.EventTypeIntegrationUpdate,
		EventState:     state,
		EventPrevState: prevState,
		EventActor:     audit.EventActorUiService,
		EventAction:    audit.EventActionUpdate,
		EventStatus:    audit.EventStatusSuccess,
		EventAttr:      map[string]any{"integration_id": integrationID},
	}
	if auditErr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}}); auditErr != nil {
		slog.Error("integrations: failed to audit MCP approval settings update", "error", auditErr)
	}
	return nil
}

// deleteToolApprovalRulesForIntegration removes the Tool Approvals rules pinned
// to an integration being deleted: they can never match again (#40399). Each is
// recorded in the rules' change log as deleted by whoever deleted the
// integration, as a rule deleted in Tool Approvals is; a deleter with no users
// row (a service caller) is recorded as no one rather than failing the delete.
func deleteToolApprovalRulesForIntegration(ctx *security.RequestContext, tx *sqlx.Tx, tenantID, integrationID string) error {
	var present bool
	if err := tx.QueryRowxContext(ctx.GetContext(), `SELECT to_regclass('public.llm_tool_approval_rules') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("integrations: failed to check for the tool approval rules table: %w", err)
	}
	if !present {
		return nil
	}
	var actor any
	if userID, err := uuid.Parse(ctx.GetSecurityContext().GetUserId()); err == nil {
		actor = userID
	}
	if _, err := tx.ExecContext(ctx.GetContext(), `
		WITH removed AS (
			DELETE FROM public.llm_tool_approval_rules
			WHERE tenant_id = $1 AND tool_config_id = $2
			RETURNING *
		)
		INSERT INTO public.llm_tool_approval_rule_events
			(tenant_id, account_id, rule_id, rule_revision, action, actor_id, rule_name, tool_name, tool_config_id,
			 match_kind, enabled, command_pattern, working_dir, conditions, allow_unattended)
		SELECT tenant_id, account_id, id, revision, 'delete', (SELECT u.id FROM public.users u WHERE u.id = $3::uuid), name, tool_name, tool_config_id,
			match_kind, enabled, command_pattern, working_dir, conditions, allow_unattended
		FROM removed`, tenantID, integrationID, actor); err != nil {
		return fmt.Errorf("integrations: failed to remove tool approval rules for the integration: %w", err)
	}
	return nil
}
