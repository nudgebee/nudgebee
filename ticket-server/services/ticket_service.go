package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/database"
	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"
	"nudgebee/tickets-server/services/tools"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const ActionCreated = "created"
const MessageCreatedSuccess = "Ticket created successfully"
const ActionCommented = "commented"
const MessageCommentedSuccess = "Existing ticket found, Added comment successfully"
const ActionCreatedUnlinked = "created_unlinked"

func GetErrorResponse(err string) models.TicketInsertResponse {
	return models.TicketInsertResponse{
		Data: models.Data{
			InsertTicketsOne: models.InsertTicketsOne{
				Error: err,
			},
		},
	}
}

// unlinkedTicketResponse builds the response for a ticket that was created
// successfully in the external tool but could not be saved to the tickets
// table (database outage, or a constraint violation on a field value that
// isn't recognized locally). Reporting this as a plain error would make the
// caller believe nothing was created and invite a retry — which creates a
// second real ticket upstream, since the dedup check in checkIfTicketExistsAndAddComment
// has no local row to match against. Reporting it as created-but-unlinked
// instead gives the user the real ticket ID/URL and tells them not to retry.
// See GitHub issue #39098.
func unlinkedTicketResponse(tool string, ticket models.Ticket) models.TicketInsertResponse {
	return models.TicketInsertResponse{
		Data: models.Data{
			InsertTicketsOne: models.InsertTicketsOne{
				Platform:    ticket.Platform,
				ReferenceId: ticket.ReferenceID,
				Severity:    ticket.Severity,
				Status:      ticket.Status,
				TicketID:    ticket.TicketID,
				URL:         ticket.URL,
				Action:      ActionCreatedUnlinked,
				Message: fmt.Sprintf(
					"Ticket %s was created in %s but could not be saved here, so it won't show up in the ticket list. Find it directly in %s — do not retry, that would create a duplicate.",
					ticket.TicketID, tool, tool,
				),
			},
		},
	}
}

// syncTicketToDB updates the Nudgebee tickets table after a successful external tool operation.
// This is fire-and-forget: runs in a goroutine so the API response is not blocked, and if the
// DB update fails we log the error but don't fail the already-succeeded external operation.
// Only columns known to exist in the tickets table are synced (status, severity, assignee,
// description). Fields like labels and project_key are excluded because they have no
// corresponding column in the tickets table.
func syncTicketToDB(ticketID, integrationID string, fields models.UpdateFields) {
	setClauses, args := buildUpdateClauses(fields)
	if len(setClauses) == 0 {
		return
	}
	go func() {
		dbManager, err := database.GetDatabaseManager()
		if err != nil {
			slog.Error("Failed to get database manager for ticket sync", "error", err)
			return
		}
		argIdx := len(args) + 1
		query := fmt.Sprintf("UPDATE tickets SET %s WHERE ticket_id = $%d AND integration_id = $%d",
			strings.Join(setClauses, ", "), argIdx, argIdx+1)
		args = append(args, ticketID, integrationID)
		_, err = dbManager.Exec(query, args...)
		if err != nil {
			slog.Error("Failed to sync ticket update to DB",
				"ticketID", ticketID, "integrationID", integrationID, "error", err)
		}
	}()
}

// buildUpdateClauses builds SET clause fragments and args from UpdateFields.
// Returns ([]string like ["status = $1"], []interface{} args).
func buildUpdateClauses(fields models.UpdateFields) ([]string, []interface{}) {
	var setClauses []string
	var args []interface{}
	idx := 1
	if fields.Status != "" {
		setClauses = append(setClauses, fmt.Sprintf("status = $%d", idx))
		args = append(args, fields.Status)
		idx++
	}
	if fields.Severity != "" {
		setClauses = append(setClauses, fmt.Sprintf("severity = $%d", idx))
		args = append(args, fields.Severity)
		idx++
	}
	if fields.Assignee != "" {
		setClauses = append(setClauses, fmt.Sprintf("assignee = $%d", idx))
		args = append(args, fields.Assignee)
		idx++
	}
	if fields.Description != "" {
		setClauses = append(setClauses, fmt.Sprintf("description = $%d", idx))
		args = append(args, fields.Description)
	}
	return setClauses, args
}

func fetchToolConfigurationByTenantIdAndTool(tenantId, tool string) (models.TicketConfigurations, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		slog.Error("Failed to get database manager:", "error", err)
		return models.TicketConfigurations{}, err
	}

	// Fetch integration with config values
	var integrationID string
	err = dbManager.Get(&integrationID, `
		SELECT id FROM integrations
		WHERE tenant_id = $1 AND type = $2 AND status = 'enabled'
		LIMIT 1
	`, tenantId, tool)
	if err != nil {
		slog.Error("Error fetching integration:", "error", err)
		return models.TicketConfigurations{}, fmt.Errorf("no ticket configuration found for tenant %s with tool %s", tenantId, tool)
	}

	return fetchIntegrationWithConfigValues(dbManager, integrationID)
}

func fetchToolConfiguration(configurationId string) (models.TicketConfigurations, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		slog.Error("Failed to get database manager:", "error", err)
		return models.TicketConfigurations{}, err
	}

	return fetchIntegrationWithConfigValues(dbManager, configurationId)
}

// fetchToolConfigurationForTenant fetches a tool configuration and verifies it belongs to the given tenant.
func fetchToolConfigurationForTenant(configurationId, tenantId string) (models.TicketConfigurations, error) {
	config, err := fetchToolConfiguration(configurationId)
	if err != nil {
		return config, err
	}
	if config.Tenant != tenantId {
		return models.TicketConfigurations{}, fmt.Errorf("integration %s does not belong to tenant %s", configurationId, tenantId)
	}
	return config, nil
}

// fetchIntegrationWithConfigValues fetches an integration and its config values, then reconstructs TicketConfigurations
func fetchIntegrationWithConfigValues(dbManager *database.DatabaseManager, integrationID string) (models.TicketConfigurations, error) {
	// Validate integrationID is not empty
	if integrationID == "" {
		return models.TicketConfigurations{}, fmt.Errorf("integration_id is required to fetch ticket configuration")
	}

	// Fetch integration metadata
	var config models.TicketConfigurations
	err := dbManager.Get(&config, `
		SELECT id, tenant_id as tenant, type as tool, name, status, created_by
		FROM integrations
		WHERE id = $1
	`, integrationID)
	if err != nil {
		slog.Error("Error fetching integration:", "error", err)
		return models.TicketConfigurations{}, fmt.Errorf("no ticket configuration found for integration_id %s", integrationID)
	}

	// Map status to is_active
	config.IsActive = config.Status == "enabled"

	// Fetch config values
	type ConfigValue struct {
		Name        string `db:"name"`
		Value       string `db:"value"`
		IsEncrypted bool   `db:"is_encrypted"`
	}

	var configValues []ConfigValue
	err = dbManager.Select(&configValues, `
		SELECT name, value, COALESCE(is_encrypted, false) as is_encrypted
		FROM integration_config_values
		WHERE integration_id = $1
	`, integrationID)
	if err != nil {
		slog.Error("Error fetching config values:", "error", err)
		return models.TicketConfigurations{}, err
	}

	// Parse config values into TicketConfigurations
	for _, cv := range configValues {
		value := cv.Value

		// Decrypt if encrypted
		if cv.IsEncrypted && value != "" {
			decrypted, err := common.Decrypt(value)
			if err != nil {
				slog.Error("Failed to decrypt config value:", "name", cv.Name, "error", err)
				return models.TicketConfigurations{}, err
			}
			value = decrypted
		}

		// Map config values to TicketConfigurations fields
		switch cv.Name {
		case "url":
			config.URL = value
		case "username":
			config.Username = value
		case "password":
			config.Password = value
		case "auth_type":
			config.AuthType = value
		case "app_id":
			config.AppID = value
		case "private_key":
			config.PrivateKey = value
		case "projects":
			if value != "" {
				if err := json.Unmarshal([]byte(value), &config.Projects); err != nil {
					slog.Warn("Failed to unmarshal projects config value", "integration_id", integrationID, "error", err)
				}
			}
		case "priorities":
			if value != "" {
				if err := json.Unmarshal([]byte(value), &config.Priorities); err != nil {
					slog.Warn("Failed to unmarshal priorities config value", "integration_id", integrationID, "error", err)
				}
			}
		case "users":
			if value != "" {
				if err := json.Unmarshal([]byte(value), &config.Users); err != nil {
					slog.Warn("Failed to unmarshal users config value", "integration_id", integrationID, "error", err)
				}
			}
		case "last_connected":
			if value != "" {
				lastConnected, err := time.Parse(time.RFC3339, value)
				if err == nil {
					config.LastConnected = &lastConnected
				}
			}
		}
	}

	return config, nil
}

// ListTicketConfigsForTenant returns the enabled ticketing integrations for a
// tenant with only the fields the create-ticket form (and other read-level
// pickers) need (id, name, tool, status, url, projects). url is plain
// metadata (e.g. a self-hosted GitLab base URL), not a credential, so it is
// safe to expose at read level to roles that can create tickets but not
// manage integrations (see ListTicketConfigs / NB-32822).
func ListTicketConfigsForTenant(tenantId string) ([]models.TicketConfigOption, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		slog.Error("Failed to get database manager:", "error", err)
		return nil, err
	}

	type configRow struct {
		ID                string  `db:"id"`
		Name              string  `db:"name"`
		Tool              string  `db:"tool"`
		Status            string  `db:"status"`
		URL               *string `db:"url"`
		Projects          *string `db:"projects"`
		ProjectsEncrypted bool    `db:"projects_encrypted"`
	}

	var rows []configRow
	// LEFT JOIN the 'url' and 'projects' config values so configs missing
	// either still appear in the dropdown. Only metadata is selected — no secrets.
	err = dbManager.Select(&rows, `
		SELECT i.id, i.name, i.type AS tool, i.status,
		       urlcv.value AS url,
		       cv.value AS projects,
		       COALESCE(cv.is_encrypted, false) AS projects_encrypted
		FROM integrations i
		LEFT JOIN integration_config_values cv
		  ON cv.integration_id = i.id AND cv.name = 'projects'
		LEFT JOIN integration_config_values urlcv
		  ON urlcv.integration_id = i.id AND urlcv.name = 'url'
		WHERE i.tenant_id = $1
		  AND i.status = 'enabled'
		  AND i.type IN ('jira', 'github', 'gitlab', 'servicenow', 'pagerduty', 'zenduty', 'freshdesk')
		ORDER BY i.name ASC`,
		tenantId)
	if err != nil {
		slog.Error("Error listing ticket configurations:", "tenant", tenantId, "error", slog.AnyValue(err))
		return nil, err
	}

	options := make([]models.TicketConfigOption, 0, len(rows))
	for _, r := range rows {
		opt := models.TicketConfigOption{
			ID:       r.ID,
			Name:     r.Name,
			Tool:     r.Tool,
			Status:   r.Status,
			Projects: []models.Project{},
		}
		if r.URL != nil {
			opt.URL = *r.URL
		}
		if r.Projects != nil && *r.Projects != "" {
			value := *r.Projects
			// projects is plain metadata in practice, but honour the flag so a
			// future encrypted value doesn't render as garbage.
			if r.ProjectsEncrypted {
				decrypted, derr := common.Decrypt(value)
				if derr != nil {
					slog.Warn("Failed to decrypt projects config value", "integration_id", r.ID, "error", derr)
					value = ""
				} else {
					value = decrypted
				}
			}
			if value != "" {
				if jerr := json.Unmarshal([]byte(value), &opt.Projects); jerr != nil {
					slog.Warn("Failed to unmarshal projects config value", "integration_id", r.ID, "error", jerr)
				}
			}
		}
		options = append(options, opt)
	}

	return options, nil
}

// encodeTicketAdditionalFields normalizes a ticket's additional_fields into its
// tool's wire shapes before create, using the cached create-meta that drove the
// form. Best-effort: on meta failure the payload passes through unchanged. Only
// Jira and Freshdesk need this - every other supported tool's create-meta
// fields already map directly to wire-ready scalars.
func encodeTicketAdditionalFields(ctx *gin.Context, configuration models.TicketConfigurations, ticket *models.Ticket) {
	// Gate first so a tool neither encoder knows about is a plain no-op, never
	// a silent fall-through to the wrong tool's encoder.
	switch configuration.Tool {
	case "jira", "freshdesk":
	default:
		return
	}

	additionalFields, ok := ticket.AdditionalFields.(map[string]interface{})
	if !ok || len(additionalFields) == 0 {
		return
	}
	var fieldMeta map[string]tools.FieldInfo
	if meta, err := fetchCreateMetaCached(ctx, configuration, ticket.ProjectKey); err != nil {
		slog.Warn("ticket create: create-meta unavailable, sending additional fields unencoded",
			"tool", configuration.Tool, "integration", configuration.ID, "project", ticket.ProjectKey, "error", slog.AnyValue(err))
	} else {
		fieldMeta = tools.FieldsForIssueType(meta, ticket.TicketType)
	}

	switch configuration.Tool {
	case "jira":
		ticket.AdditionalFields = tools.EncodeJiraAdditionalFields(fieldMeta, additionalFields)
	case "freshdesk":
		ticket.AdditionalFields = tools.EncodeFreshdeskAdditionalFields(fieldMeta, additionalFields)
	}
}

func CreateIssue(ctx *gin.Context, ticket models.Ticket) (models.TicketInsertResponse, error) {
	slog.Info("New ticket create request received for:", "ticket", ticket)

	configuration, err := fetchToolConfigurationForTenant(ticket.IntegrationID, ticket.Tenant)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "integrationID", ticket.IntegrationID, "tenant", ticket.Tenant, "error", slog.AnyValue(err))
		return GetErrorResponse(fmt.Sprintf("unable to find ticket configuration for integration %s", ticket.IntegrationID)), err
	}

	if !configuration.IsActive {
		slog.Error("Ticket configuration is disabled", "integrationID", configuration.ID, "tool", configuration.Tool)
		return GetErrorResponse(fmt.Sprintf("ticket configuration %q (%s) is disabled", configuration.Name, configuration.Tool)), fmt.Errorf("ticket configuration %s (%s) is disabled, cannot create ticket", configuration.ID, configuration.Tool)
	}

	if !ticket.New && ticket.ReferenceID != "" {
		tickets, err := checkIfTicketExistsAndAddComment(ctx, configuration, ticket)
		if err != nil {
			if !strings.Contains(err.Error(), "duplicate ticket") {
				slog.Error("Error checking if ticket exists and adding comment:", "error", slog.AnyValue(err))
			}
			return GetErrorResponse(err.Error()), err
		}
		if len(tickets) > 0 {
			slog.Info("Found ticket, duplicate for:", "Id", tickets[0].ID)
			var response models.TicketInsertResponse
			response.Data.InsertTicketsOne.ID = tickets[0].ID
			response.Data.InsertTicketsOne.TicketID = tickets[0].TicketID
			response.Data.InsertTicketsOne.ReferenceId = tickets[0].ReferenceID
			response.Data.InsertTicketsOne.Status = tickets[0].Status
			response.Data.InsertTicketsOne.Severity = tickets[0].Severity
			response.Data.InsertTicketsOne.URL = tickets[0].URL
			response.Data.InsertTicketsOne.Platform = tickets[0].Platform
			response.Data.InsertTicketsOne.Action = ActionCommented
			response.Data.InsertTicketsOne.Message = MessageCommentedSuccess
			return response, nil
		}
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return GetErrorResponse("unsupported ticketing tool."), fmt.Errorf("unsupported tool: %s", configuration.Tool)
	}
	encodeTicketAdditionalFields(ctx, configuration, &ticket)
	ticket, err = manager.Create(ctx, configuration, ticket)

	if err != nil {
		return GetErrorResponse(fmt.Sprintf("failed to create %s ticket: %v", configuration.Tool, err)), fmt.Errorf("unable to create ticket for %s (integration %s): %v", configuration.Tool, configuration.ID, err)
	}

	dbManager, dbErr := database.GetDatabaseManager()
	if dbErr != nil {
		slog.Error("ticket created upstream but database is unavailable to link it in NudgeBee",
			"tool", configuration.Tool, "ticketID", ticket.TicketID, "url", ticket.URL, "error", dbErr)
		return unlinkedTicketResponse(configuration.Tool, ticket), nil
	}

	var inserted models.Ticket
	err = dbManager.Get(&inserted, `
		INSERT INTO tickets (
			title, description, severity, tags, ticket_type, project_key,
			assignee, reporter, platform, source, reference_id, created_by,
			tenant, account_id, status, ticket_id, integration_id, url
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17, $18
		) RETURNING id, platform, reference_id, severity, status, ticket_id, url`,
		ticket.Title, ticket.Description, ticket.Severity, ticket.Tags, ticket.TicketType, ticket.ProjectKey,
		ticket.Assignee, ticket.Reporter, ticket.Platform, ticket.Source, ticket.ReferenceID, ticket.CreatedBy,
		ticket.Tenant, ticket.AccountID, ticket.Status, ticket.TicketID, ticket.IntegrationID, ticket.URL,
	)
	if err != nil {
		slog.Error("ticket created upstream but failed to save it to database; it will not be linked or deduplicated in NudgeBee",
			"tool", configuration.Tool, "ticketID", ticket.TicketID, "url", ticket.URL, "error", err)
		return unlinkedTicketResponse(configuration.Tool, ticket), nil
	}

	return models.TicketInsertResponse{
		Data: models.Data{
			InsertTicketsOne: models.InsertTicketsOne{
				ID:          inserted.ID,
				Platform:    inserted.Platform,
				ReferenceId: inserted.ReferenceID,
				Severity:    inserted.Severity,
				Status:      inserted.Status,
				TicketID:    inserted.TicketID,
				URL:         inserted.URL,
				Action:      ActionCreated,
				Message:     MessageCreatedSuccess,
			},
		},
	}, nil
}

// checkIfTicketExistsAndAddComment looks for tickets already created for the
// same reference, scoped to the requesting tenant, account, integration and
// project so a ticket from another integration/repo (or another tenant or
// account) can never satisfy the dedup. The project filter is skipped when the request has no project_key
// (tools where it's optional).
func checkIfTicketExistsAndAddComment(ctx *gin.Context, configuration models.TicketConfigurations, ticket models.Ticket) ([]models.Ticket, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return nil, fmt.Errorf("database unavailable: %v", err)
	}

	tickets, err := ticketsForReference(dbManager, configuration, ticket)
	if err != nil {
		slog.Error("Error querying existing tickets", "error", err)
		return nil, err
	}

	if len(tickets) > 0 {
		manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
		if !ok {
			return nil, fmt.Errorf("unsupported tool: %s", configuration.Tool)
		}
		for _, t := range tickets {
			if err := manager.AddComment(ctx, configuration, t); err != nil {
				slog.Error("Failed to add comment to existing ticket", "ticketID", t.TicketID, "tool", configuration.Tool, "error", err)
				return nil, fmt.Errorf("failed to add comment to ticket %s: %w", t.TicketID, err)
			}
		}
	}

	return tickets, nil
}

// ticketsForReference is the dedup lookup of checkIfTicketExistsAndAddComment.
// Without the account filter, naming another account's reference commented on
// that account's ticket and returned it.
func ticketsForReference(dbManager *database.DatabaseManager, configuration models.TicketConfigurations, ticket models.Ticket) ([]models.Ticket, error) {
	var tickets []models.Ticket
	err := dbManager.Select(&tickets, `
		SELECT id, platform, title, ticket_id, integration_id, reference_id,
		       severity, status, url, description, project_key
		FROM tickets
		WHERE reference_id = $1 AND platform = $2 AND tenant = $3
		  AND integration_id = $4 AND account_id = $6
		  AND ($5 = '' OR project_key = $5)`,
		ticket.ReferenceID, configuration.Tool, ticket.Tenant, ticket.IntegrationID, ticket.ProjectKey, ticket.AccountID)
	return tickets, err
}

// TicketRecord is the account, tool and repo a tickets row recorded an
// external ticket under.
type TicketRecord struct {
	AccountID  string `db:"account_id"`
	Platform   string `db:"platform"`
	ProjectKey string `db:"project_key"`
}

// TicketRecords returns the rows Nudgebee recorded for an external ticket in
// the tenant, newest first, through any of the tenant's integrations of the
// tool the request reaches: the named integration's type, else the tool source
// names (AddCommentToTicket then uses that tool's integration). Matching on the
// tool, not the integration: two integrations can point at one tracker, and a
// ticket recorded through one must not pass as unrecorded through the other.
// The cost is that the same id on two different sites of one tool counts as one
// ticket, which refuses rather than admits. A row with no account belongs to
// none and is left out. Ids match ignoring case and surrounding space, as Jira
// matches its keys.
func TicketRecords(tenant, integrationID, source, ticketID string) ([]TicketRecord, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return nil, fmt.Errorf("database unavailable: %w", err)
	}
	return ticketRecords(dbManager, tenant, integrationID, source, ticketID)
}

// ticketRecords narrows tickets by integration_id first, so the lookup is an
// idx_tickets_integration_id scan of the tenant's integrations of the tool
// rather than a scan of every tenant's tickets.
func ticketRecords(dbManager *database.DatabaseManager, tenant, integrationID, source, ticketID string) ([]TicketRecord, error) {
	var records []TicketRecord
	err := dbManager.Select(&records, `
		SELECT t.account_id::text AS account_id, t.platform, COALESCE(t.project_key, '') AS project_key
		FROM tickets t
		WHERE t.integration_id IN (
		        SELECT i.id FROM integrations i
		        WHERE i.tenant_id = $1::uuid
		          AND lower(i.type) = lower(CASE WHEN $3::text <> ''
		              THEN (SELECT n.type FROM integrations n WHERE n.id::text = $3::text AND n.tenant_id = $1::uuid)
		              ELSE $4::text END))
		  AND t.tenant = $1::uuid AND t.account_id IS NOT NULL
		  AND lower(btrim(t.ticket_id)) = lower(btrim($2::text))
		ORDER BY t.created_at DESC`,
		tenant, ticketID, integrationID, source)
	return records, err
}

func FindTicketsByReferenceId(filter models.TicketFilter) (interface{}, error) {
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return nil, fmt.Errorf("database unavailable: %v", err)
	}

	var tickets []models.Ticket
	err = dbManager.Select(&tickets, `
		SELECT id, platform, reference_id, severity, status, ticket_id, url
		FROM tickets
		WHERE source = $1 AND reference_id = $2 AND tenant = $3`,
		filter.Source, filter.ReferenceId, filter.Tenant)
	if err != nil {
		slog.Error("Error executing ticket lookup query", "referenceId", filter.ReferenceId, "source", filter.Source, "error", err)
		return nil, fmt.Errorf("failed to lookup tickets for reference %s (source: %s): %v", filter.ReferenceId, filter.Source, err)
	}

	return models.TicketResponse{
		Data: struct {
			Tickets []models.Ticket `json:"tickets"`
		}{Tickets: tickets},
	}, nil
}

// lookupStoredProjectKey returns the project_key persisted for a ticket at
// creation time, matched by external ticket ID within an integration. The query
// is tenant-scoped for isolation; callers pass the tenant from the fetched
// configuration. Returns "" when unavailable.
func lookupStoredProjectKey(ticket models.Ticket, tenant string) string {
	if ticket.TicketID == "" || ticket.IntegrationID == "" || tenant == "" {
		return ""
	}
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		slog.Warn("lookupStoredProjectKey: database unavailable", "error", err)
		return ""
	}
	var projectKey string
	// `<> ''` also excludes NULL, so rows without a stored key scan cleanly.
	err = dbManager.Get(&projectKey, `
		SELECT project_key FROM tickets
		WHERE ticket_id = $1 AND integration_id = $2 AND tenant = $3 AND project_key <> ''
		ORDER BY created_at DESC
		LIMIT 1`,
		ticket.TicketID, ticket.IntegrationID, tenant)
	if err != nil {
		slog.Debug("lookupStoredProjectKey: no stored project_key", "ticketID", ticket.TicketID, "integrationID", ticket.IntegrationID, "tenant", tenant, "error", err)
		return ""
	}
	return projectKey
}

func FetchTicketComments(ctx *gin.Context, ticket models.Ticket) (models.CommentsResponse, error) {
	configuration, err := fetchToolConfigurationForTenant(ticket.IntegrationID, ticket.Tenant)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "integrationID", ticket.IntegrationID, "tenant", ticket.Tenant, "error", slog.AnyValue(err))
		return GetErrorCommentResponse(fmt.Sprintf("unable to fetch configuration for integration %s", ticket.IntegrationID)), err
	}

	// For GitHub/GitLab, recover the issue's repo from the stored ticket when the
	// caller omitted project_key, so read-back doesn't default to the first project.
	if ticket.ProjectKey == "" {
		if tool := strings.ToLower(configuration.Tool); tool == "github" || tool == "gitlab" {
			ticket.ProjectKey = lookupStoredProjectKey(ticket, configuration.Tenant)
		}
	}

	// Override project key for platforms that need it (GitHub, GitLab).
	// Deep copy the Projects slice to avoid mutating shared configuration state.
	if ticket.ProjectKey != "" {
		projects := make([]models.Project, len(configuration.Projects))
		copy(projects, configuration.Projects)
		configuration.Projects = projects
		if len(configuration.Projects) > 0 {
			configuration.Projects[0].Key = ticket.ProjectKey
		} else {
			configuration.Projects = []models.Project{{Key: ticket.ProjectKey}}
		}
	} else {
		tool := strings.ToLower(configuration.Tool)
		if tool == "github" || tool == "gitlab" {
			return GetErrorCommentResponse(fmt.Sprintf("project_key (owner/repo) is required for %s — set it in the request or configure it in the integration", configuration.Tool)), nil
		}
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return GetErrorCommentResponse("unsupported platform"), nil
	}

	comments, err := manager.GetComments(ctx, configuration, ticket.TicketID)
	if errors.Is(err, ticketmgr.ErrNotSupported) {
		return GetErrorCommentResponse("comments not supported for this platform"), nil
	}
	if err != nil {
		return GetErrorCommentResponse(fmt.Sprintf("unable to fetch comments for %s ticket %s", configuration.Tool, ticket.TicketID)), err
	}

	return models.CommentsResponse{
		TicketID: ticket.TicketID,
		Comments: comments,
	}, nil
}

// FetchTicketAttachment streams a comment attachment's bytes for the platforms
// that need an authenticated proxy (ServiceNow, Jira) - the browser can't fetch
// those URLs directly since doing so requires credentials only ticket-server
// holds. Caller must close the returned ReadCloser when non-nil.
func FetchTicketAttachment(ctx *gin.Context, ticket models.Ticket) (contentType string, data io.ReadCloser, err error) {
	if ticket.AttachmentID == "" {
		return "", nil, fmt.Errorf("attachment_id is required")
	}

	configuration, err := fetchToolConfigurationForTenant(ticket.IntegrationID, ticket.Tenant)
	if err != nil {
		return "", nil, fmt.Errorf("unable to fetch configuration for integration %s: %w", ticket.IntegrationID, err)
	}

	// Mirrors the Projects[0] override in FetchTicketComments above - an integration
	// can have multiple repos, and the attachment isn't necessarily in the first one.
	tool := strings.ToLower(configuration.Tool)
	if ticket.ProjectKey == "" && (tool == "github" || tool == "gitlab") {
		ticket.ProjectKey = lookupStoredProjectKey(ticket, configuration.Tenant)
	}
	if ticket.ProjectKey != "" {
		projects := make([]models.Project, len(configuration.Projects))
		copy(projects, configuration.Projects)
		configuration.Projects = projects
		if len(configuration.Projects) > 0 {
			configuration.Projects[0].Key = ticket.ProjectKey
		} else {
			configuration.Projects = []models.Project{{Key: ticket.ProjectKey}}
		}
	} else if tool == "github" || tool == "gitlab" {
		return "", nil, fmt.Errorf("project_key (owner/repo) is required for %s — set it in the request or configure it in the integration", configuration.Tool)
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return "", nil, fmt.Errorf("unsupported platform %s", configuration.Tool)
	}

	return manager.GetAttachment(ctx, configuration, ticket.TicketID, ticket.AttachmentID)
}

func AddCommentToTicket(ctx *gin.Context, ticket models.Ticket) (models.CommentsResponse, error) {
	var (
		err      error
		config   models.TicketConfigurations
		comments []models.Comments
	)

	switch {
	case ticket.IntegrationID != "":
		config, err = fetchToolConfigurationForTenant(ticket.IntegrationID, ticket.Tenant)
	case ticket.Source != "":
		config, err = fetchToolConfigurationByTenantIdAndTool(ticket.Tenant, ticket.Source)
	default:
		return GetErrorCommentResponse("integration_id or source is required to add a comment"), nil
	}

	if err != nil {
		slog.Error("failed to fetch tool configuration", "integrationID", ticket.IntegrationID, "source", ticket.Source, "error", err)
		return GetErrorCommentResponse(fmt.Sprintf("unable to find ticket configuration for adding comment to ticket %s", ticket.TicketID)), err
	}

	ticket.Source = strings.ToLower(config.Tool)

	// For GitHub/GitLab, recover the issue's repo from the stored ticket when the
	// caller omitted project_key, and mirror it into Projects[0] so the comment
	// add and follow-up read-back don't default to the first project.
	if ticket.ProjectKey == "" {
		if tool := strings.ToLower(config.Tool); tool == "github" || tool == "gitlab" {
			ticket.ProjectKey = lookupStoredProjectKey(ticket, config.Tenant)
		}
	}
	if ticket.ProjectKey != "" {
		projects := make([]models.Project, len(config.Projects))
		copy(projects, config.Projects)
		if len(projects) > 0 {
			projects[0].Key = ticket.ProjectKey
		} else {
			projects = []models.Project{{Key: ticket.ProjectKey}}
		}
		config.Projects = projects
	}

	manager, ok := ticketmgr.GetTicketManager(config.Tool)
	if !ok {
		slog.Error("unsupported platform for adding comment", "source", ticket.Source, "config.Tool", config.Tool)
		return GetErrorCommentResponse(fmt.Sprintf("unsupported platform: %s", ticket.Source)), nil
	}

	if err := manager.AddComment(ctx, config, ticket); err != nil {
		slog.Error("failed to add comment", "ticketID", ticket.TicketID, "tool", config.Tool, "error", err)
		return GetErrorCommentResponse("unable to add comments to ticket"), err
	}

	// Try to fetch comments after adding (supported by some platforms like Jira)
	comments, err = manager.GetComments(ctx, config, ticket.TicketID)
	if err != nil && !errors.Is(err, ticketmgr.ErrNotSupported) {
		slog.Warn("failed to fetch comments after adding", "ticketID", ticket.TicketID, "error", err)
	}

	return models.CommentsResponse{
		TicketID: ticket.TicketID,
		Comments: comments,
	}, nil
}

func GetErrorCommentResponse(err string) models.CommentsResponse {
	return models.CommentsResponse{
		Error: err,
	}
}

// GetTicketByID retrieves a ticket from the external system by its ID.
func GetTicketByID(ctx *gin.Context, ticket models.Ticket) (*models.Ticket, error) {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return nil, fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return nil, fmt.Errorf("integration not found")
	}

	// For GitHub/GitLab, recover the issue's repo from the stored ticket when the
	// caller omitted project_key, so read-back doesn't default to the first project.
	if ticket.ProjectKey == "" {
		if tool := strings.ToLower(configuration.Tool); tool == "github" || tool == "gitlab" {
			ticket.ProjectKey = lookupStoredProjectKey(ticket, configuration.Tenant)
		}
	}

	// Override project key for platforms that need it (GitHub, GitLab).
	// Deep copy the Projects slice to avoid mutating shared configuration state.
	if ticket.ProjectKey != "" {
		projects := make([]models.Project, len(configuration.Projects))
		copy(projects, configuration.Projects)
		configuration.Projects = projects
		if len(configuration.Projects) > 0 {
			configuration.Projects[0].Key = ticket.ProjectKey
		} else {
			configuration.Projects = []models.Project{{Key: ticket.ProjectKey}}
		}
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return nil, fmt.Errorf("unsupported tool")
	}

	result, err := manager.Get(ctx, configuration, ticket.TicketID)
	if errors.Is(err, ticketmgr.ErrNotSupported) {
		return nil, fmt.Errorf("get ticket not supported for this platform")
	}
	if err != nil {
		slog.Error("Failed to get ticket from external system", "error", err)
		return nil, fmt.Errorf("failed to get ticket")
	}

	return result, nil
}

// AcknowledgeTicket acknowledges an incident ticket.
// This is only supported for incident management platforms (PagerDuty, ZenDuty).
func AcknowledgeTicket(ctx *gin.Context, ticket models.Ticket) error {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return fmt.Errorf("integration not found")
	}

	incidentManager, ok := ticketmgr.GetIncidentManager(configuration.Tool)
	if !ok {
		return fmt.Errorf("acknowledge not supported for platform: %s", configuration.Tool)
	}

	if err := incidentManager.Acknowledge(ctx, configuration, ticket.TicketID); err != nil {
		return err
	}
	syncTicketToDB(ticket.TicketID, ticket.IntegrationID, models.UpdateFields{Status: "acknowledged"})
	return nil
}

// EscalateTicket escalates an incident ticket.
// This is only supported for incident management platforms (PagerDuty, ZenDuty).
func EscalateTicket(ctx *gin.Context, ticket models.Ticket, escalationPolicy string) error {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return fmt.Errorf("integration not found")
	}

	incidentManager, ok := ticketmgr.GetIncidentManager(configuration.Tool)
	if !ok {
		return fmt.Errorf("escalate not supported for platform: %s", configuration.Tool)
	}

	if err := incidentManager.Escalate(ctx, configuration, ticket.TicketID, escalationPolicy); err != nil {
		return err
	}
	syncTicketToDB(ticket.TicketID, ticket.IntegrationID, models.UpdateFields{Status: "escalated"})
	return nil
}

// ResolveTicket resolves an incident ticket.
// This is only supported for incident management platforms (PagerDuty, ZenDuty).
func ResolveTicket(ctx *gin.Context, ticket models.Ticket, resolution string) error {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return fmt.Errorf("integration not found")
	}

	incidentManager, ok := ticketmgr.GetIncidentManager(configuration.Tool)
	if !ok {
		return fmt.Errorf("resolve not supported for platform: %s", configuration.Tool)
	}

	if err := incidentManager.Resolve(ctx, configuration, ticket.TicketID, resolution); err != nil {
		return err
	}
	syncTicketToDB(ticket.TicketID, ticket.IntegrationID, models.UpdateFields{Status: "resolved"})
	return nil
}

// UpdateTicket updates fields on a ticket.
func UpdateTicket(ctx *gin.Context, ticket models.Ticket, updateFields models.UpdateFields) error {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return fmt.Errorf("integration not found")
	}

	// Thread project_key from ticket to update fields for platforms that need it (GitHub, GitLab)
	if updateFields.ProjectKey == "" && ticket.ProjectKey != "" {
		updateFields.ProjectKey = ticket.ProjectKey
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return fmt.Errorf("unsupported platform: %s", configuration.Tool)
	}

	persistedStatus := updateFields.Status
	if statusManager, ok := manager.(ticketmgr.StatusReturningTicketManager); ok && updateFields.Status != "" {
		var err error
		persistedStatus, err = statusManager.UpdateWithStatus(ctx, configuration, ticket.TicketID, updateFields)
		if err != nil {
			return err
		}
	} else if err := manager.Update(ctx, configuration, ticket.TicketID, updateFields); err != nil {
		return err
	}
	if configuration.Tool == "servicenow" {
		// ServiceNow never takes a severity: it derives Priority from Impact and Urgency, so
		// the row must follow ServiceNow's result rather than whatever severity the caller sent.
		updateFields.Severity = ""
		if updateFields.Impact != "" || updateFields.Urgency != "" {
			if current, err := manager.Get(ctx, configuration, ticket.TicketID); err != nil {
				slog.Warn("ServiceNow: could not read back severity after update", "ticketID", ticket.TicketID, "error", slog.AnyValue(err))
			} else if current != nil {
				updateFields.Severity = current.Severity
			}
		}
	}
	updateFields.Status = ticketStatusToPersist(configuration.Tool, persistedStatus)
	syncTicketToDB(ticket.TicketID, ticket.IntegrationID, updateFields)
	return nil
}

// ListTicketsFromProvider retrieves tickets from the external system with filtering and pagination.
func ListTicketsFromProvider(ctx *gin.Context, integrationID, tenantID string, params models.ListParams) (*models.ListResult, error) {
	configuration, err := fetchToolConfigurationForTenant(integrationID, tenantID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "integrationID", integrationID, "tenant", tenantID, "error", slog.AnyValue(err))
		return nil, fmt.Errorf("unable to find ticket configuration for integration %s", integrationID)
	}

	if !configuration.IsActive {
		return nil, fmt.Errorf("ticket configuration %s (%s) is disabled", configuration.ID, configuration.Tool)
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return nil, fmt.Errorf("unsupported tool: %s", configuration.Tool)
	}

	result, err := manager.List(ctx, configuration, params)
	if errors.Is(err, ticketmgr.ErrNotSupported) {
		return nil, fmt.Errorf("list tickets not supported for platform: %s", configuration.Tool)
	}
	if err != nil {
		slog.Error("Failed to list tickets from external system", "tool", configuration.Tool, "error", err)
		return nil, fmt.Errorf("failed to list tickets: %w", err)
	}

	return result, nil
}

// A GitHub Project field is separate from the issue state stored in tickets.status.
func ticketStatusToPersist(tool, status string) string {
	if tool != "github" {
		return status
	}
	if strings.EqualFold(status, "open") || strings.EqualFold(status, "closed") {
		return strings.ToLower(status)
	}
	if strings.HasPrefix(status, "github-project:") {
		return ""
	}
	return status
}

// TransitionTicket changes the status of a ticket.
func TransitionTicket(ctx *gin.Context, ticket models.Ticket, status string) error {
	configuration, err := fetchToolConfiguration(ticket.IntegrationID)
	if err != nil {
		slog.Error("Error fetching tool configuration:", "error", slog.AnyValue(err))
		return fmt.Errorf("unable to find ticket configuration")
	}

	if configuration.Tenant != ticket.Tenant {
		slog.Warn("Cross-tenant access attempt", "requestTenant", ticket.Tenant, "configTenant", configuration.Tenant)
		return fmt.Errorf("integration not found")
	}

	// Override project key for platforms that need it (GitHub, GitLab).
	// Deep copy the Projects slice to avoid mutating shared configuration state.
	if ticket.ProjectKey != "" {
		projects := make([]models.Project, len(configuration.Projects))
		copy(projects, configuration.Projects)
		configuration.Projects = projects
		if len(configuration.Projects) > 0 {
			configuration.Projects[0].Key = ticket.ProjectKey
		} else {
			configuration.Projects = []models.Project{{Key: ticket.ProjectKey}}
		}
	}

	manager, ok := ticketmgr.GetTicketManager(configuration.Tool)
	if !ok {
		return fmt.Errorf("unsupported platform: %s", configuration.Tool)
	}

	persistedStatus := status
	if statusManager, ok := manager.(ticketmgr.StatusReturningTransitioner); ok {
		var err error
		persistedStatus, err = statusManager.TransitionWithStatus(ctx, configuration, ticket.TicketID, status)
		if err != nil {
			return err
		}
	} else if err := manager.Transition(ctx, configuration, ticket.TicketID, status); err != nil {
		return err
	}
	if storedStatus := ticketStatusToPersist(configuration.Tool, persistedStatus); storedStatus != "" {
		syncTicketToDB(ticket.TicketID, ticket.IntegrationID, models.UpdateFields{Status: storedStatus})
	}
	return nil
}
