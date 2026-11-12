package controllers

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services"
	ticketmgr "nudgebee/tickets-server/services/ticket"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// Seams over the database lookups the handlers authorize with; tests stub them.
var (
	ticketRecords     = services.TicketRecords
	canonicalTicketID = services.CanonicalTicketID
)

func headerUserID(c *gin.Context) string {
	return c.Request.Header.Get("x-user-id")
}

func headerTenantID(c *gin.Context) string {
	return c.Request.Header.Get("x-tenant-id")
}

func AddTicketConfiguration(ctx *gin.Context) {
	var configurationRequest models.ConfigurationRequest
	if err := ctx.ShouldBindJSON(&configurationRequest); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}

	configuration := configurationRequest.Input.Object
	userID := configurationRequest.SessionVariables.UserID
	configuration.CreatedBy = &userID
	configuration.UpdatedBy = &userID
	configuration.Tenant = configurationRequest.SessionVariables.UserTenantID

	configuration.Name = strings.TrimSpace(configuration.Name)
	if configuration.Name == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": "integration configuration name is required"})
		return
	}

	// Fail closed on a missing tenant before any DB lookup or persist, so we can't
	// read/write cross-tenant or insert an orphaned integration. Mirrors the guard
	// in TestConnectionByConfig.
	if configuration.Tenant == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": "tenant_id is required"})
		return
	}

	// A blank secret on edit keeps the stored one - here by rehydration, and in
	// SaveTicketConfiguration (matched by id or by name) by skipping blank values.
	// Either way the stored secret must not go to a URL other than the stored one.
	existing, err := services.LoadExistingConfig(configuration.ID, configuration.Tenant, configuration.Name, configuration.Tool)
	if err != nil {
		slog.Error("Failed to load existing integration", "tool", configuration.Tool, "name", configuration.Name, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"message": fmt.Sprintf("Failed to load existing integration: %v", err)})
		return
	}
	if err := services.CheckKeptSecretEndpoint(configuration, existing); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}

	// On edit, the frontend omits the password when the user didn't re-enter it,
	// and never sends auth_type. Rehydrate whatever the request left blank from
	// the stored integration so auth validation runs against the real config —
	// auth_type in particular selects the GitHub App vs user-token branch.
	if services.ShouldRehydrateCredentials(configuration.ID, configuration.Password, configuration.AuthType, configuration.PrivateKey) {
		if existing.Found {
			if configuration.Password == "" {
				configuration.Password = existing.Password
			}
			if configuration.AuthType == "" {
				configuration.AuthType = existing.AuthType
			}
			rehydrateGithubApp(&configuration, existing)
		}
	}
	if err := services.ResolveGithubAppInstallation(ctx, &configuration); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}
	if err := services.VerifyNudgebeeGithubAppLink(ctx, configuration, configurationRequest.Input.GithubUserToken); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, services.ErrGithubInstallationNotAccessible) {
			status = http.StatusForbidden
		}
		ctx.JSON(status, gin.H{"message": err.Error()})
		return
	}

	// Quick credential-only validation (fast, no full repo/project enumeration)
	if err := services.QuickValidateCredentials(ctx, configuration); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"message": err.Error()})
		return
	}

	// Save with empty metadata — projects/priorities/users will be populated asynchronously
	emptyMetadata := []map[string]interface{}{
		{"projects": []models.Project{}},
		{"priorities": []models.Priority{}},
	}
	config, err := services.SaveTicketConfiguration(configuration, emptyMetadata)
	if err != nil {
		slog.Error("Failed to save Ticket configuration", "tool", configuration.Tool, "error", err)
		ctx.JSON(http.StatusBadRequest, gin.H{"message": fmt.Sprintf("Failed to save %s ticket configuration: %v", configuration.Tool, err)})
		return
	}

	services.NotifyIntegrationChanged(ctx.Request.Context(), configuration.Tenant)

	// Populate full metadata (projects, priorities, users) in the background
	services.PopulateMetadataAsync(config.ID, configuration)

	ctx.JSON(http.StatusOK, config)
}

func CreateTicketAction(c *gin.Context) {
	var ticketRequest models.TicketRequest
	if err := c.ShouldBindJSON(&ticketRequest); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	} else {
		ticket := ticketRequest.Input.Object
		ticket.CreatedBy = ticketRequest.SessionVariables.UserID
		ticket.Tenant = ticketRequest.SessionVariables.UserTenantID

		if ticket.AccountID == "" {
			slog.Error("Failed to create a ticket due to no account id for tenant:", "tenant", ticket.Tenant)
			c.JSON(http.StatusOK, services.GetErrorResponse("Account id should not be empty"))
			return
		}

		if !hasTicketAccess(ticket.CreatedBy, ticket.Tenant, ticket.AccountID, permissionTrackerWrite) {
			c.JSON(http.StatusUnauthorized, services.GetErrorResponse("Unauthorized"))
			return
		}

		issue, err := services.CreateIssue(c, ticket)
		if err != nil {
			slog.Error("Failed to create a ticket due to:", "error", slog.AnyValue(err))
			c.JSON(http.StatusBadRequest, issue)
		} else {
			c.JSON(http.StatusOK, issue)
		}
	}
}

func CreateTicket(c *gin.Context) {
	var ticket models.Ticket
	if err := c.ShouldBindJSON(&ticket); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ticket.CreatedBy = headerUserID(c)
	ticket.Tenant = headerTenantID(c)

	if ticket.AccountID == "" && ticket.Tenant == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Both account_id and tenant_id are missing"})
		return
	} else if ticket.AccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "account_id is required"})
		return
	} else if ticket.Tenant == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required"})
		return
	}

	issue, err := services.CreateIssue(c, ticket)
	if err != nil {
		slog.Error("Failed to create ticket", "integrationID", ticket.IntegrationID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("Failed to create ticket: %v", err)})
		return
	}

	c.JSON(http.StatusOK, issue)
}

func SearchTicket(c *gin.Context) {
	var filter models.TicketFilter
	if err := c.ShouldBindJSON(&filter); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	filter.Tenant = headerTenantID(c)
	if filter.Tenant == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required"})
		return
	}

	tickets, err := services.FindTicketsByReferenceId(filter)
	if err != nil {
		slog.Error("Failed to lookup ticket due to:", "error", slog.AnyValue(err))
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to lookup ticket, " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, tickets)
}

func SyncTickets(c *gin.Context) {
	go services.SyncTickets()
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func SyncConfigurations(ctx *gin.Context) {
	go services.SyncConfigurations()
	ctx.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func GetIssueCreationTemplate(ctx *gin.Context) {
	var templateMetaRequest models.IssueTemplateMetaRequest
	if err := ctx.ShouldBindJSON(&templateMetaRequest); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	templates, err := services.FetchActiveIssueTemplates(ctx, templateMetaRequest)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Unable to fetch issue creation templates for integration %s, project %s: %v", templateMetaRequest.Input.IntegrationId, templateMetaRequest.Input.ProjectKey, err)})
		return
	}
	ctx.JSON(http.StatusOK, templates)
}

func GetTransitionMetadata(ctx *gin.Context) {
	var request models.IssueTemplateMetaRequest
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	metadata, err := services.FetchTransitionMetadata(ctx, request)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Unable to fetch ticket transition metadata for integration %s, project %s: %v", request.Input.IntegrationId, request.Input.ProjectKey, err)})
		return
	}
	ctx.JSON(http.StatusOK, metadata)
}

func QueryIssueFieldDetails(ctx *gin.Context) {
	var fieldValuesRequest models.FieldValuesRequest
	if err := ctx.ShouldBindJSON(&fieldValuesRequest); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	templates, err := services.QueryIssueFieldDetails(ctx, fieldValuesRequest)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Unable to fetch field details for integration %s, field %s: %v", fieldValuesRequest.Input.IntegrationId, fieldValuesRequest.Input.KEY, err)})
		return
	}
	ctx.JSON(http.StatusOK, templates)
}

// ListTicketConfigs returns the enabled ticketing integrations (id, name, tool,
// projects) for the caller's tenant so the create-ticket form can populate its
// config/project pickers. It is read-level on purpose: any role allowed to
// create a ticket (including readonly roles) may list configs, but the response
// carries each integration's url but no credentials. The gateway allow-list (actions.yaml:
// tickets_list_configs) is the role gate; tenant scoping comes from the
// authenticated x-tenant-id header. See NB-32822.
func ListTicketConfigs(ctx *gin.Context) {
	tenant := headerTenantID(ctx)
	if tenant == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required"})
		return
	}

	configs, err := services.ListTicketConfigsForTenant(tenant)
	if err != nil {
		// A failure here is a DB/service-level problem, not a malformed request.
		slog.Error("Failed to list ticket configurations:", "tenant", tenant, "error", slog.AnyValue(err))
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list ticket configurations"})
		return
	}

	ctx.JSON(http.StatusOK, models.ListTicketConfigsResponse{Rows: configs})
}

func GetTicketComments(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "read")
	if !ok {
		return
	}

	issue, err := services.FetchTicketComments(ctx, ticket)
	if err != nil {
		slog.Error("Failed to fetch comments due to:", "error", slog.AnyValue(err))
		ctx.JSON(http.StatusBadRequest, issue)
	} else {
		ctx.JSON(http.StatusOK, issue)
	}
}

// GetTicketAttachment streams a comment attachment's bytes (not JSON), for
// platforms whose attachments require ticket-server's stored credentials to
// fetch (ServiceNow, Jira). Called by the app's own proxy route, never
// directly by the browser - nothing here authenticates the end user, that
// happens one layer up where the session cookie is actually available.
func GetTicketAttachment(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "read")
	if !ok {
		return
	}

	contentType, data, err := services.FetchTicketAttachment(ctx, ticket)
	if errors.Is(err, ticketmgr.ErrAttachmentNotOnTicket) {
		ctx.JSON(http.StatusNotFound, gin.H{"error": "attachment not found"})
		return
	}
	if err != nil {
		slog.Error("Failed to fetch attachment due to:", "ticketID", ticket.TicketID, "attachmentID", ticket.AttachmentID, "error", slog.AnyValue(err))
		ctx.JSON(http.StatusBadGateway, gin.H{"error": "failed to fetch attachment"})
		return
	}
	defer func() { _ = data.Close() }()

	if contentType != "" {
		ctx.Header("Content-Type", contentType)
	}
	ctx.Status(http.StatusOK)
	if _, err := io.Copy(ctx.Writer, data); err != nil {
		slog.Error("Failed to stream attachment body", "ticketID", ticket.TicketID, "attachmentID", ticket.AttachmentID, "error", err)
	}
}

func AddTicketComment(ctx *gin.Context) {
	// Commenting is open to every built-in role that can view the ticket
	// (including readonly roles, NB-32932); see permissionTrackerWrite.
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, permissionTrackerWrite)
	if !ok {
		return
	}

	issue, err := services.AddCommentToTicket(ctx, ticket)
	if err != nil {
		slog.Error("Failed to Add comment due to:", "error", slog.AnyValue(err))
		ctx.JSON(http.StatusBadRequest, issue)
	} else {
		ctx.JSON(http.StatusOK, issue)
	}
}

func GetTicketByID(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "read")
	if !ok {
		return
	}

	result, err := services.GetTicketByID(ctx, ticket)
	if err != nil {
		slog.Error("Failed to get ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusOK, gin.H{"error": "Failed to get ticket"})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"data": result})
}

func GetTicket(c *gin.Context) {
	var ticket models.Ticket
	if err := c.ShouldBindJSON(&ticket); err != nil {
		slog.Error("Failed to bind ticket request", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload"})
		return
	}

	ticket.CreatedBy = headerUserID(c)

	if ticket.Tenant == "" {
		ticket.Tenant = headerTenantID(c)
	}

	if ticket.TicketID == "" || ticket.IntegrationID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ticket_id and integration_id are required"})
		return
	}

	if ticket.AccountID == "" || ticket.Tenant == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "account_id and tenant are required"})
		return
	}

	auth := &common.Authorization{
		UserID:     ticket.CreatedBy,
		TenantID:   ticket.Tenant,
		AccountID:  ticket.AccountID,
		Permission: "read",
		Category:   "TICKETS",
	}

	if !auth.HasAccess() {
		slog.Warn("Unauthorized access attempt", "user", ticket.CreatedBy, "tenant", ticket.Tenant)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	result, err := services.GetTicketByID(c, ticket)
	if err != nil {
		slog.Error("Failed to get ticket", "ticketID", ticket.TicketID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get ticket"})
		return
	}

	c.JSON(http.StatusOK, result)
}

func AcknowledgeTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	err := services.AcknowledgeTicket(ctx, ticket)
	if err != nil {
		slog.Error("Failed to acknowledge ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to acknowledge ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"status":    "acknowledged",
		"message":   "Ticket acknowledged successfully",
	})
}

func EscalateTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	// Get escalation_policy from additional fields if present
	escalationPolicy := ""
	if ticket.AdditionalFields != nil {
		if fields, ok := ticket.AdditionalFields.(map[string]any); ok {
			if ep, ok := fields["escalation_policy"].(string); ok {
				escalationPolicy = ep
			}
		}
	}

	err := services.EscalateTicket(ctx, ticket, escalationPolicy)
	if err != nil {
		slog.Error("Failed to escalate ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to escalate ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"status":    "escalated",
		"message":   "Ticket escalated successfully",
	})
}

func ResolveTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	// Get resolution from comment field
	resolution := ticket.Comment

	err := services.ResolveTicket(ctx, ticket, resolution)
	if err != nil {
		slog.Error("Failed to resolve ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resolve ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"status":    "resolved",
		"message":   "Ticket resolved successfully",
	})
}

func UpdateTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	// Build update fields from additional_fields
	updateFields := models.UpdateFields{}
	if ticket.AdditionalFields != nil {
		if fields, ok := ticket.AdditionalFields.(map[string]any); ok {
			if status, ok := fields["status"].(string); ok {
				updateFields.Status = status
			}
			if severity, ok := fields["severity"].(string); ok {
				updateFields.Severity = severity
			}
			if assignee, ok := fields["assignee"].(string); ok {
				updateFields.Assignee = assignee
			}
			if description, ok := fields["description"].(string); ok {
				updateFields.Description = description
			}
			updateFields.Impact = selectValue(fields["impact"])
			updateFields.Urgency = selectValue(fields["urgency"])
			updateFields.Raw = fields
			if labelsRaw, ok := fields["labels"].([]any); ok {
				labels := make([]string, 0, len(labelsRaw))
				for _, l := range labelsRaw {
					if s, ok := l.(string); ok {
						labels = append(labels, s)
					}
				}
				updateFields.Labels = labels
			}
		}
	}

	err := services.UpdateTicket(ctx, ticket, updateFields)
	if err != nil {
		slog.Error("Failed to update ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"status":    "updated",
		"message":   "Ticket updated successfully",
	})
}

// selectValue reads a select field that arrives as a string, a JSON number, or
// {"id": <string or number>}; anything else is "".
func selectValue(v any) string {
	if m, ok := v.(map[string]any); ok {
		v = m["id"]
	}
	switch val := v.(type) {
	case string:
		return val
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	default:
		return ""
	}
}

func TransitionTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	// Get target status from additional_fields
	status := ""
	if ticket.AdditionalFields != nil {
		if fields, ok := ticket.AdditionalFields.(map[string]any); ok {
			if s, ok := fields["status"].(string); ok {
				status = s
			}
		}
	}

	if status == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "status is required for transition"})
		return
	}

	err := services.TransitionTicket(ctx, ticket, status)
	if err != nil {
		slog.Error("Failed to transition ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to transition ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"status":    status,
		"message":   "Ticket transitioned successfully",
	})
}

// coerceStringSlice normalizes an additional_fields value that may be a single
// string or a JSON array ([]any / []string) into a trimmed, non-empty []string.
func coerceStringSlice(v any) []string {
	switch t := v.(type) {
	case string:
		if s := strings.TrimSpace(t); s != "" {
			return []string{s}
		}
	case []string:
		out := make([]string, 0, len(t))
		for _, s := range t {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	}
	return nil
}

func AssignTicket(ctx *gin.Context) {
	ticket, ok := bindAndAuthoriseTicketRequest(ctx, "write")
	if !ok {
		return
	}

	// Assignee arrives in additional_fields as either a single string (legacy
	// single-assignee workflows) or an array of strings (multi-assignee).
	var assignees []string
	if ticket.AdditionalFields != nil {
		if fields, ok := ticket.AdditionalFields.(map[string]any); ok {
			assignees = coerceStringSlice(fields["assignee"])
		}
	}

	if len(assignees) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "assignee is required"})
		return
	}

	updateFields := models.UpdateFields{Assignees: assignees}
	err := services.UpdateTicket(ctx, ticket, updateFields)
	if err != nil {
		slog.Error("Failed to assign ticket:", "ticketID", ticket.TicketID, "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to assign ticket: " + err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{
		"ticket_id": ticket.TicketID,
		"assignee":  assignees,
		"message":   "Ticket assigned successfully",
	})
}

func TestConnection(ctx *gin.Context) {
	var req models.TestConnectionRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	integrationID := req.Input.IntegrationID
	tenantID := req.SessionVariables.UserTenantID

	if integrationID == "" {
		ctx.JSON(http.StatusBadRequest, models.TestConnectionResponse{
			Success: false,
			Error:   "integration_id is required",
		})
		return
	}

	if tenantID == "" {
		ctx.JSON(http.StatusBadRequest, models.TestConnectionResponse{
			Success: false,
			Error:   "tenant_id is required",
		})
		return
	}

	result := services.TestConnection(ctx, integrationID, tenantID)
	ctx.JSON(http.StatusOK, result)
}

// TestConnectionByConfig validates ticketing credentials before they are persisted.
// The request body mirrors AddTicketConfiguration. On edit (configuration.ID set),
// an empty password is rehydrated from the stored encrypted value so users can
// re-test without re-entering their token — same convention as the save path.
func TestConnectionByConfig(ctx *gin.Context) {
	var req models.TestConnectionByConfigRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{
			Success: false,
			Error:   fmt.Sprintf("invalid request: %v", err),
		})
		return
	}

	configuration := req.Input.Object
	configuration.Tenant = req.SessionVariables.UserTenantID
	configuration.Name = strings.TrimSpace(configuration.Name)

	if configuration.Tool == "" {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{
			Success: false,
			Error:   "tool is required",
		})
		return
	}
	if configuration.Tenant == "" {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{
			Success: false,
			Tool:    configuration.Tool,
			Error:   "tenant_id is required",
		})
		return
	}

	// The frontend omits the password on re-test (keep stored secret) and never
	// sends auth_type. Rehydrate both from the stored integration so the test
	// validates the real config — without auth_type a GitHub App integration is
	// checked as a user token (its installation ID sent as a PAT) and 401s.
	if services.ShouldRehydrateCredentials(configuration.ID, configuration.Password, configuration.AuthType, configuration.PrivateKey) {
		existing, err := services.LoadExistingConfig(configuration.ID, configuration.Tenant, configuration.Name, configuration.Tool)
		if err != nil {
			slog.Error("TestConnectionByConfig: failed to load existing integration", "tool", configuration.Tool, "name", configuration.Name, "error", err)
			ctx.JSON(http.StatusOK, models.TestConnectionResponse{
				Success: false,
				Tool:    configuration.Tool,
				Error:   fmt.Sprintf("failed to load existing integration: %v", err),
			})
			return
		}
		if err := services.CheckKeptSecretEndpoint(configuration, existing); err != nil {
			ctx.JSON(http.StatusOK, models.TestConnectionResponse{Success: false, Tool: configuration.Tool, Error: err.Error()})
			return
		}
		if existing.Found {
			if configuration.Password == "" {
				configuration.Password = existing.Password
			}
			if configuration.AuthType == "" {
				configuration.AuthType = existing.AuthType
			}
			rehydrateGithubApp(&configuration, existing)
		}
	}
	if err := services.ResolveGithubAppInstallation(ctx, &configuration); err != nil {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{Success: false, Tool: configuration.Tool, Error: err.Error()})
		return
	}
	if err := services.VerifyNudgebeeGithubAppLink(ctx, configuration, req.Input.GithubUserToken); err != nil {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{Success: false, Tool: configuration.Tool, Error: err.Error()})
		return
	}

	if err := services.QuickValidateCredentials(ctx, configuration); err != nil {
		ctx.JSON(http.StatusOK, models.TestConnectionResponse{
			Success: false,
			Tool:    configuration.Tool,
			Error:   err.Error(),
		})
		return
	}

	ctx.JSON(http.StatusOK, models.TestConnectionResponse{
		Success: true,
		Tool:    configuration.Tool,
		Message: fmt.Sprintf("Successfully connected to %s", configuration.Tool),
	})
}

func ListTickets(c *gin.Context) {
	var req models.ListTicketsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload"})
		return
	}

	userID := headerUserID(c)
	tenantID := headerTenantID(c)

	if req.IntegrationID == "" || req.AccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "integration_id and account_id are required"})
		return
	}

	if tenantID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required"})
		return
	}

	if req.Params.ProjectKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "params.project_key is required"})
		return
	}

	// Apply defaults
	if req.Params.Limit <= 0 {
		req.Params.Limit = 20
	}
	if req.Params.Limit > 100 {
		req.Params.Limit = 100
	}
	if req.Params.Offset < 0 {
		req.Params.Offset = 0
	}
	if req.Params.SortBy == "" {
		req.Params.SortBy = "created_at"
	}
	if req.Params.SortOrder == "" {
		req.Params.SortOrder = "desc"
	}

	auth := &common.Authorization{
		UserID:     userID,
		TenantID:   tenantID,
		AccountID:  req.AccountID,
		Permission: "read",
		Category:   "TICKETS",
	}

	if !auth.HasAccess() {
		slog.Warn("Unauthorized access attempt", "user", userID, "tenant", tenantID)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	result, err := services.ListTicketsFromProvider(c, req.IntegrationID, tenantID, req.Params)
	if err != nil {
		slog.Error("Failed to list tickets", "integrationID", req.IntegrationID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, result)
}

func bindAndAuthoriseTicketRequest(ctx *gin.Context, permission string) (models.Ticket, bool) {
	var req models.TicketRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		slog.Error("failed to bind ticket request", "error", err)
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid request payload: %v", err)})
		return models.Ticket{}, false
	}

	ticket := req.Input.Object
	ticket.CreatedBy = req.SessionVariables.UserID
	ticket.Tenant = req.SessionVariables.UserTenantID

	if ticket.TicketID == "" || ticket.AccountID == "" {
		slog.Warn("input validation failed: missing TicketID or AccountID",
			"tenant", ticket.Tenant,
			"user", ticket.CreatedBy)
		ctx.JSON(http.StatusBadRequest, services.GetErrorCommentResponse("Account ID and Ticket ID should not be empty"))
		return models.Ticket{}, false
	}

	if req.SessionVariables.Role != "admin" {
		if !hasTicketAccess(ticket.CreatedBy, ticket.Tenant, ticket.AccountID, permission) {
			slog.Warn("unauthorized access attempt",
				"user", ticket.CreatedBy,
				"tenant", ticket.Tenant,
				"account", ticket.AccountID,
				"permission", permission)
			ctx.JSON(http.StatusUnauthorized, services.GetErrorCommentResponse("Unauthorized"))
			return models.Ticket{}, false
		}

		// The check above is on the account the caller names. Without this one,
		// tickets access on any account reached every other account's ticket by id.
		// The id is canonicalised first: an alias the tracker also accepts (a Jira
		// issue's numeric id, a ServiceNow sys_id, an issue number with leading
		// zeros) matches no record and would pass as a ticket never recorded.
		canonicalID, err := canonicalTicketID(ctx, ticket)
		if errors.Is(err, ticketmgr.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, services.GetErrorCommentResponse("ticket not found"))
			return models.Ticket{}, false
		}
		if err != nil {
			slog.Error("failed to resolve the ticket id", "ticketID", ticket.TicketID, "error", err)
			ctx.JSON(http.StatusInternalServerError, services.GetErrorCommentResponse("unable to verify ticket access"))
			return models.Ticket{}, false
		}
		ticket.TicketID = canonicalID
		records, err := ticketRecords(ticket.Tenant, ticket.IntegrationID, ticket.Source, ticket.TicketID)
		if err != nil {
			slog.Error("failed to look up the accounts a ticket was recorded under", "ticketID", ticket.TicketID, "error", err)
			ctx.JSON(http.StatusInternalServerError, services.GetErrorCommentResponse("unable to verify ticket access"))
			return models.Ticket{}, false
		}
		owned, projectKey := ticketBelongsTo(records, ticket.AccountID, ticket.ProjectKey)
		if !owned {
			slog.Warn("ticket recorded under another account",
				"user", ticket.CreatedBy,
				"tenant", ticket.Tenant,
				"account", ticket.AccountID,
				"ticketID", ticket.TicketID)
			ctx.JSON(http.StatusUnauthorized, services.GetErrorCommentResponse("Unauthorized"))
			return models.Ticket{}, false
		}
		ticket.ProjectKey = projectKey
	}

	return ticket, true
}

// permissionTrackerWrite is the check for creating a ticket and commenting on
// one: every built-in role that can read the account passes (actions.yaml
// admits the read-only roles to both), but a custom grant must be
// tickets:Write, the key the gateway classifies both actions under. Without
// the Write half, a grant reading account A and writing account B wrote on A.
const permissionTrackerWrite = "tracker_write"

// hasTicketAccess asks api-server whether the user may use tickets on the account.
func hasTicketAccess(userID, tenantID, accountID, permission string) bool {
	check := func(permission, category string) common.Authorization {
		return common.Authorization{UserID: userID, TenantID: tenantID, AccountID: accountID, Permission: permission, Category: category}
	}
	if permission != permissionTrackerWrite {
		return common.HasAnyAccess(userID, check(permission, "TICKETS"))
	}
	// validate_access lets a custom grant answer only for TICKETS (api-server
	// tenant/authz.go categoryCustomGrantModule), so the ACCOUNTS read is the
	// built-in roles' answer alone. Both go in one request.
	return common.HasAnyAccess(userID, check("create", "TICKETS"), check("read", "ACCOUNTS"))
}

// ticketBelongsTo reports whether a ticket may be reached through accountID,
// and the repo to read it in. A ticket Nudgebee never recorded belongs to no
// account and stays reachable as before; a recorded one only through the
// account it was recorded under. GitHub and GitLab issue numbers repeat across
// repos, so there a row of another repo is another ticket; with no repo named,
// the caller's own newest row names it, and the read then uses that repo.
func ticketBelongsTo(records []services.TicketRecord, accountID, projectKey string) (bool, string) {
	if projectKey == "" {
		for _, r := range records {
			if r.AccountID == accountID && repoScoped(r.Platform) && r.ProjectKey != "" {
				projectKey = r.ProjectKey
				break
			}
		}
	}
	for _, r := range records {
		if repoScoped(r.Platform) && otherRepo(r.ProjectKey, projectKey) {
			continue
		}
		if r.AccountID != accountID {
			return false, projectKey
		}
	}
	return true, projectKey
}

func repoScoped(platform string) bool {
	p := strings.ToLower(platform)
	return p == "github" || p == "gitlab"
}

// otherRepo reports whether two project keys name different repos. A key that
// is not an owner/repo path (a GitLab numeric project id) may name any repo.
func otherRepo(a, b string) bool {
	return strings.Contains(a, "/") && strings.Contains(b, "/") &&
		!strings.EqualFold(strings.Trim(a, "/"), strings.Trim(b, "/"))
}

// rehydrateGithubApp keeps a stored GitHub App id and private key the edit form
// left blank; the key is never sent back to the browser, so it is always blank there.
func rehydrateGithubApp(configuration *models.TicketConfigurations, existing services.ExistingConfig) {
	if configuration.AppID == "" {
		configuration.AppID = existing.AppID
	}
	if configuration.PrivateKey == "" {
		configuration.PrivateKey = existing.PrivateKey
	}
}
