package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/tickets-server/clients"
	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services/ticket"
	"nudgebee/tickets-server/utils"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	pagerduty "github.com/PagerDuty/go-pagerduty"
)

const (
	// pagerDutyPageSize is the largest limit PagerDuty's list endpoints accept.
	pagerDutyPageSize = 100
	// pagerDutyMaxPages matches PagerDuty's own ceiling: offset+limit above
	// 10000 is rejected with a 400.
	pagerDutyMaxPages = 100
)

type PagerDutyService struct{}

var _ ticket.IncidentManager = (*PagerDutyService)(nil)

func init() {
	ticket.RegisterIncidentManager("pagerduty", &PagerDutyService{})
}

// resolveIncidentAPIID resolves a ticket ID (which may be a numeric incident number
// like "7903" or an alphanumeric API ID like "Q3H55HZ939W3WI") to the PagerDuty
// alphanumeric API ID required by the PagerDuty REST API.
// Supports both formats for backwards compatibility with existing stored tickets.
func resolveIncidentAPIID(ctx *gin.Context, client *pagerduty.Client, ticketID string) (string, error) {
	// If it's not purely numeric, assume it's already an API ID
	if _, err := strconv.ParseUint(ticketID, 10, 64); err != nil {
		return ticketID, nil
	}

	// It's a numeric incident number — try to get the incident directly first.
	// PagerDuty's GetIncident only accepts the alphanumeric ID, so this will fail
	// for numeric IDs. We use it as a fast-path for alphanumeric IDs.
	incident, err := client.GetIncidentWithContext(ctx, ticketID)
	if err == nil && incident != nil {
		return incident.ID, nil
	}

	// Numeric ID failed — search by listing incidents and matching by number.
	incidentNum, _ := strconv.ParseUint(ticketID, 10, 64)

	// Page through incidents to find the matching number
	offset := uint(0)
	for {
		resp, err := client.ListIncidentsWithContext(ctx, pagerduty.ListIncidentsOptions{
			Limit:     100,
			Offset:    offset,
			DateRange: "all",
		})
		if err != nil {
			return "", fmt.Errorf("failed to resolve incident number %s: %w", ticketID, err)
		}

		for _, inc := range resp.Incidents {
			if uint64(inc.IncidentNumber) == incidentNum {
				return inc.ID, nil
			}
		}

		if !resp.More {
			break
		}
		offset += 100
	}

	return "", fmt.Errorf("PagerDuty incident with number %s not found: %w", ticketID, ticket.ErrNotFound)
}

func (s *PagerDutyService) Create(ctx *gin.Context, config models.TicketConfigurations, t models.Ticket) (models.Ticket, error) {
	return CreatePagerDutyIncident(ctx, config, t)
}

func (s *PagerDutyService) GetCreateMeta(ctx *gin.Context, config models.TicketConfigurations, projectKey string) (interface{}, error) {
	return FetchPagerDutyIncidentCreateMeta(ctx, config, projectKey)
}

func (s *PagerDutyService) AddComment(ctx *gin.Context, config models.TicketConfigurations, t models.Ticket) error {
	return AddPagerDutyIncidentComment(ctx, config, t)
}

func (s *PagerDutyService) GetComments(ctx *gin.Context, config models.TicketConfigurations, ticketID string) ([]models.Comments, error) {
	if err := utils.ValidatePagerDutyIncidentID(ticketID); err != nil {
		return nil, fmt.Errorf("invalid ticket ID: %w", err)
	}

	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, ticketID)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve PagerDuty incident for comments: %w", err)
	}

	notes, err := client.ListIncidentNotesWithContext(ctx, apiID)
	if err != nil {
		return nil, fmt.Errorf("failed to list PagerDuty incident notes: %w", err)
	}

	comments := make([]models.Comments, len(notes))
	for i, note := range notes {
		comments[i] = models.Comments{
			Author:  note.User.Summary,
			Comment: note.Content,
			Created: note.CreatedAt,
			Updated: note.CreatedAt,
		}
	}
	// PagerDuty's notes endpoint returns newest-first by default and exposes no
	// query param to request otherwise (ListIncidentNotesWithContext takes no
	// options) - sort here instead. CreatedAt is RFC3339 (confirmed from a real
	// incident), which sorts correctly as a plain string.
	sort.SliceStable(comments, func(i, j int) bool { return comments[i].Created < comments[j].Created })
	return comments, nil
}

// GetAttachment is unimplemented: PagerDuty incident notes have no attachment
// concept in their API (IncidentNote carries only id/user/content/created_at).
func (s *PagerDutyService) GetAttachment(ctx *gin.Context, config models.TicketConfigurations, ticketID, attachmentID string) (string, io.ReadCloser, error) {
	return "", nil, ticket.ErrNotSupported
}

func (s *PagerDutyService) Get(ctx *gin.Context, config models.TicketConfigurations, ticketID string) (*models.Ticket, error) {
	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, ticketID)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve PagerDuty incident: %w", err)
	}

	incident, full, err := readPagerDutyIncident(ctx, client, clients.NormalizePagerDutyEndpoint(""), apiID)
	if err != nil {
		if pagerDutyIsNotFound(err) {
			return nil, fmt.Errorf("pagerduty incident %s not found: %w", ticketID, ticket.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to get PagerDuty incident: %w", err)
	}

	var createdAt *time.Time
	if incident.CreatedAt != "" {
		parsed, err := time.Parse(time.RFC3339, incident.CreatedAt)
		if err == nil {
			createdAt = &parsed
		}
	}

	// PagerDuty has no generic "updated" timestamp; the last status change is
	// the closest signal of when the incident last moved.
	var updatedAt *time.Time
	if incident.LastStatusChangeAt != "" {
		parsed, err := time.Parse(time.RFC3339, incident.LastStatusChangeAt)
		if err == nil {
			updatedAt = &parsed
		}
	}

	assignees := make([]string, 0, len(incident.Assignments))
	for _, a := range incident.Assignments {
		if name := a.Assignee.Summary; name != "" {
			assignees = append(assignees, name)
		}
	}
	var assignee string
	if len(assignees) > 0 {
		assignee = assignees[0]
	}

	var urgency string
	if incident.Urgency != "" {
		urgency = incident.Urgency
	}

	return &models.Ticket{
		TicketID:    incident.ID,
		Title:       incident.Title,
		Description: incident.Description,
		Status:      incident.Status,
		Severity:    urgency,
		Assignee:    assignee,
		Assignees:   assignees,
		Platform:    "pagerduty",
		URL:         incident.HTMLURL,
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		Raw:         pagerDutyRaw(incident, full),
	}, nil
}

// maxPagerDutyIncidentBytes bounds how much of one incident response is read.
const maxPagerDutyIncidentBytes = 10 << 20

type pagerDutyStatusError struct{ statusCode int }

func (e pagerDutyStatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.statusCode, http.StatusText(e.statusCode))
}

// pagerDutyIsNotFound reports whether err means the incident does not exist
// upstream (deleted, or never valid), covering both read paths
// readPagerDutyIncident can return: getPagerDutyIncidentWithCustomFields's
// own status wrapper, and the SDK's own error type from the plain fallback
// read.
func pagerDutyIsNotFound(err error) bool {
	var statusErr pagerDutyStatusError
	if errors.As(err, &statusErr) {
		return statusErr.statusCode == http.StatusNotFound
	}
	var apiErr pagerduty.APIError
	return errors.As(err, &apiErr) && apiErr.NotFound()
}

// retryWithoutCustomFields says whether the plain SDK read can succeed where the
// read with custom fields failed. A cancelled request, a rejected token or a
// missing incident fail the same way without the include, so they are returned
// as they are.
func retryWithoutCustomFields(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var statusErr pagerDutyStatusError
	if errors.As(err, &statusErr) {
		return statusErr.statusCode != http.StatusUnauthorized && statusErr.statusCode != http.StatusNotFound
	}
	return true
}

// readPagerDutyIncident reads an incident with its custom fields. The SDK's
// Incident struct keeps only the keys it models, so custom fields and anything
// else PagerDuty adds are lost if the SDK decodes the response; the full body is
// kept here alongside the typed incident. If that read fails, for example on an
// account that does not accept the custom_fields include, it falls back to the
// SDK read, which returns full as nil, unless the plain read would fail too.
func readPagerDutyIncident(ctx context.Context, client *pagerduty.Client, endpoint, apiID string) (*pagerduty.Incident, map[string]any, error) {
	incident, full, err := getPagerDutyIncidentWithCustomFields(ctx, client, endpoint, apiID)
	if err == nil {
		return incident, full, nil
	}
	if !retryWithoutCustomFields(ctx, err) {
		return nil, nil, err
	}
	slog.Warn("PagerDuty incident read with custom fields failed; reading without them", "incident_id", apiID, "error", err)
	incident, err = client.GetIncidentWithContext(ctx, apiID)
	return incident, nil, err
}

func getPagerDutyIncidentWithCustomFields(ctx context.Context, client *pagerduty.Client, endpoint, apiID string) (*pagerduty.Incident, map[string]any, error) {
	target := endpoint + "/incidents/" + url.PathEscape(apiID) + "?include[]=custom_fields"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := client.Do(req, true)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, pagerDutyStatusError{statusCode: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPagerDutyIncidentBytes))
	if err != nil {
		return nil, nil, err
	}

	var envelope struct {
		Incident json.RawMessage `json:"incident"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, nil, err
	}
	if len(envelope.Incident) == 0 {
		return nil, nil, fmt.Errorf("response has no incident")
	}
	var incident pagerduty.Incident
	if err := json.Unmarshal(envelope.Incident, &incident); err != nil {
		return nil, nil, err
	}
	var full map[string]any
	if err := json.Unmarshal(envelope.Incident, &full); err != nil {
		return nil, nil, err
	}
	return &incident, full, nil
}

// pagerDutyRaw is the incident as PagerDuty sent it when that is available. It
// holds every key the SDK's struct would have, since each struct field is
// omitempty under the same JSON name, plus the keys the SDK drops (custom_fields
// among them). After a fallback read only the SDK's struct is available.
func pagerDutyRaw(incident *pagerduty.Incident, full map[string]any) map[string]any {
	if full != nil {
		return full
	}
	return marshalToMap(incident)
}

// Acknowledge acknowledges a PagerDuty incident.
func (s *PagerDutyService) Acknowledge(ctx *gin.Context, config models.TicketConfigurations, incidentID string) error {
	if err := utils.ValidatePagerDutyIncidentID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}

	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, incidentID)
	if err != nil {
		return err
	}

	_, err = client.ManageIncidentsWithContext(ctx, config.Username, []pagerduty.ManageIncidentsOptions{
		{
			ID:     apiID,
			Type:   "incident_reference",
			Status: "acknowledged",
		},
	})
	return err
}

// Escalate escalates a PagerDuty incident.
func (s *PagerDutyService) Escalate(ctx *gin.Context, config models.TicketConfigurations, incidentID string, escalationPolicy string) error {
	if err := utils.ValidatePagerDutyIncidentID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}

	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, incidentID)
	if err != nil {
		return err
	}

	_, err = client.ManageIncidentsWithContext(ctx, config.Username, []pagerduty.ManageIncidentsOptions{
		{
			ID:               apiID,
			Type:             "incident_reference",
			EscalationPolicy: &pagerduty.APIReference{ID: escalationPolicy, Type: "escalation_policy_reference"},
		},
	})
	return err
}

// Resolve resolves a PagerDuty incident.
func (s *PagerDutyService) Resolve(ctx *gin.Context, config models.TicketConfigurations, incidentID string, resolution string) error {
	if err := utils.ValidatePagerDutyIncidentID(incidentID); err != nil {
		return fmt.Errorf("invalid incident ID: %w", err)
	}

	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, incidentID)
	if err != nil {
		return err
	}

	// Add resolution note if provided
	if resolution != "" {
		note := pagerduty.IncidentNote{
			Content: resolution,
			User: pagerduty.APIObject{
				Summary: config.Username,
				Type:    "user_reference",
			},
		}
		if _, err := client.CreateIncidentNoteWithContext(ctx, apiID, note); err != nil {
			slog.Warn("Failed to add resolution note", "error", err, "incident_id", incidentID)
		}
	}

	_, err = client.ManageIncidentsWithContext(ctx, config.Username, []pagerduty.ManageIncidentsOptions{
		{
			ID:     apiID,
			Type:   "incident_reference",
			Status: "resolved",
		},
	})
	return err
}

// GetUrgencies returns available urgency levels for PagerDuty.
func (s *PagerDutyService) GetUrgencies() []string {
	return []string{"low", "high"}
}

// Update updates fields on a PagerDuty incident
func (s *PagerDutyService) Update(ctx *gin.Context, config models.TicketConfigurations, ticketID string, updateFields models.UpdateFields) error {
	if err := utils.ValidatePagerDutyIncidentID(ticketID); err != nil {
		return fmt.Errorf("invalid ticket ID: %w", err)
	}

	// PagerDuty supports only status transitions; reject other fields so the
	// workflow author sees an explicit error rather than a silent no-op.
	if updateFields.Severity != "" || updateFields.HasAssignee() || updateFields.Description != "" || len(updateFields.Labels) > 0 {
		return fmt.Errorf("PagerDuty update supports only status; severity, assignee, description, and labels are not supported")
	}

	if updateFields.Status != "" {
		return s.Transition(ctx, config, ticketID, updateFields.Status)
	}
	return nil
}

// Transition changes the status of a PagerDuty incident
func (s *PagerDutyService) Transition(ctx *gin.Context, config models.TicketConfigurations, ticketID string, status string) error {
	if err := utils.ValidatePagerDutyIncidentID(ticketID); err != nil {
		return fmt.Errorf("invalid ticket ID: %w", err)
	}

	client := clients.CreatePagerdutyClient(config.Password)

	apiID, err := resolveIncidentAPIID(ctx, client, ticketID)
	if err != nil {
		return err
	}

	// Map common status names to PagerDuty statuses
	pdStatus := status
	switch strings.ToLower(status) {
	case "acknowledged", "ack":
		pdStatus = "acknowledged"
	case "resolved", "done", "closed":
		pdStatus = "resolved"
	case "triggered", "open", "reopened":
		// Cannot re-trigger a resolved incident via status change
		return fmt.Errorf("cannot transition to 'triggered' status")
	default:
		// Use as-is
	}

	_, err = client.ManageIncidentsWithContext(ctx, config.Username, []pagerduty.ManageIncidentsOptions{
		{
			ID:     apiID,
			Type:   "incident_reference",
			Status: pdStatus,
		},
	})
	return err
}

// List retrieves incidents from PagerDuty with filtering and pagination.
func (s *PagerDutyService) List(ctx *gin.Context, config models.TicketConfigurations, params models.ListParams) (*models.ListResult, error) {
	return listPagerDutyIncidents(ctx, clients.CreatePagerdutyClient(config.Password), params)
}

func listPagerDutyIncidents(ctx context.Context, client *pagerduty.Client, params models.ListParams) (*models.ListResult, error) {
	opts := pagerduty.ListIncidentsOptions{
		Limit:  uint(params.Limit),
		Offset: uint(params.Offset),
	}

	if params.ProjectKey != "" {
		opts.ServiceIDs = []string{params.ProjectKey}
	}
	if params.Status != "" {
		opts.Statuses = []string{params.Status}
	}
	if params.Priority != "" {
		opts.Urgencies = []string{params.Priority}
	}
	if params.SortBy == "updated_at" {
		// PagerDuty doesn't support sort by updated_at for incidents
		// Use created_at as fallback
		opts.SortBy = "created_at:" + params.SortOrder
	} else {
		opts.SortBy = "created_at:" + params.SortOrder
	}
	if params.CreatedAfter != "" {
		opts.Since = params.CreatedAfter
	}
	if params.CreatedBefore != "" {
		opts.Until = params.CreatedBefore
	}

	response, err := client.ListIncidentsWithContext(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to list PagerDuty incidents: %w", err)
	}

	tickets := make([]models.Ticket, 0, len(response.Incidents))
	for _, incident := range response.Incidents {
		var createdAt *time.Time
		if incident.CreatedAt != "" {
			if parsed, parseErr := time.Parse(time.RFC3339, incident.CreatedAt); parseErr == nil {
				createdAt = &parsed
			}
		}

		tickets = append(tickets, models.Ticket{
			TicketID:  incident.ID,
			Title:     incident.Title,
			Status:    incident.Status,
			Severity:  incident.Urgency,
			Platform:  "pagerduty",
			URL:       incident.HTMLURL,
			CreatedAt: createdAt,
		})
	}

	total := int(response.Total)

	return &models.ListResult{
		Tickets: tickets,
		Total:   total,
		Limit:   params.Limit,
		Offset:  params.Offset,
		HasMore: response.More,
	}, nil
}

// normalizePagerDutyUrgency maps an incoming severity token to PagerDuty's two
// supported urgencies. PagerDuty has no "medium", so anything not explicitly low
// is treated as high; an empty/unknown token returns "" so the service default applies.
func normalizePagerDutyUrgency(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "":
		return ""
	case "low", "0":
		return "low"
	default:
		return "high"
	}
}

func CreatePagerDutyIncident(ctx *gin.Context, configuration models.TicketConfigurations, ticket models.Ticket) (models.Ticket, error) {
	client := clients.CreatePagerdutyClient(configuration.Password)

	incident := &pagerduty.CreateIncidentOptions{
		Title: ticket.Title,
		Service: &pagerduty.APIReference{
			ID:   ticket.ProjectKey,
			Type: "service_reference",
		},
		Body: &pagerduty.APIDetails{
			Details: ticket.Description,
			Type:    "incident_body",
		},
	}
	// Severity flows in via the basic ticket.Severity field (create-meta tags the
	// "urgency" field as the severity source). PagerDuty only supports high/low.
	urgency := normalizePagerDutyUrgency(ticket.Severity)
	if urgency != "" {
		incident.Urgency = urgency
	}
	createdIncident, err := client.CreateIncidentWithContext(ctx, configuration.Username, incident)
	if err != nil {
		slog.Error("Error creating PagerDuty incident:", "error", slog.AnyValue(err))
		return ticket, err
	}

	slog.Info("PagerDuty incident created:", "ID", createdIncident.ID, "Number", createdIncident.IncidentNumber)

	// Store the alphanumeric API ID as ticket ID — PagerDuty REST API requires this
	// for all operations (get, update, acknowledge, resolve, notes, etc.).
	// The numeric IncidentNumber is user-facing only and can be retrieved from incident details.
	ticket.TicketID = createdIncident.ID
	ticket.Status = "triggered"
	ticket.Severity = createdIncident.Urgency
	if ticket.Severity == "" {
		ticket.Severity = "NA"
	}
	ticket.URL = createdIncident.HTMLURL
	ticket.Platform = "pagerduty"
	now := time.Now()
	ticket.CreatedAt = &now

	return ticket, nil
}

// FetchPagerDutyIncidentCreateMeta fetches and formats the PagerDuty incident creation metadata.
func FetchPagerDutyIncidentCreateMeta(ctx *gin.Context, configuration models.TicketConfigurations, serviceID string) (any, error) {
	return pagerDutyCreateMeta(ctx, clients.CreatePagerdutyClient(configuration.Password))
}

// listPagerDutyPages walks an offset-paged list. A failed page, an empty page
// that still claims more rows, or reaching pagerDutyMaxPages is an error, never
// a short list, so the result can be stored or shown as complete.
func listPagerDutyPages[T any](fetch func(offset uint) (rows []T, more bool, err error)) ([]T, error) {
	var all []T
	var offset uint
	for page := 0; page < pagerDutyMaxPages; page++ {
		rows, more, err := fetch(offset)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if !more {
			return all, nil
		}
		if len(rows) == 0 {
			return nil, fmt.Errorf("pagerduty list returned an empty page at offset %d but claims more results", offset)
		}
		offset += uint(len(rows))
	}
	return nil, fmt.Errorf("pagerduty list still has more results after %d pages", pagerDutyMaxPages)
}

// ListPagerDutyServices returns every service the token can read.
func ListPagerDutyServices(ctx context.Context, client *pagerduty.Client) ([]pagerduty.Service, error) {
	return listPagerDutyPages(func(offset uint) ([]pagerduty.Service, bool, error) {
		resp, err := client.ListServicesWithContext(ctx, pagerduty.ListServiceOptions{Limit: pagerDutyPageSize, Offset: offset})
		if err != nil {
			return nil, false, err
		}
		return resp.Services, resp.More, nil
	})
}

func listPagerDutyUsers(ctx context.Context, client *pagerduty.Client) ([]pagerduty.User, error) {
	return listPagerDutyPages(func(offset uint) ([]pagerduty.User, bool, error) {
		resp, err := client.ListUsersWithContext(ctx, pagerduty.ListUsersOptions{Limit: pagerDutyPageSize, Offset: offset})
		if err != nil {
			return nil, false, err
		}
		return resp.Users, resp.More, nil
	})
}

func pagerDutyCreateMeta(ctx context.Context, client *pagerduty.Client) (any, error) {
	// Fetch users for possible assignees
	users, err := listPagerDutyUsers(ctx, client)
	if err != nil {
		slog.Error("Error fetching PagerDuty users:", "error", slog.AnyValue(err))
		return nil, err
	}

	assigneeValues := make([]interface{}, len(users))
	for i, user := range users {
		assigneeValues[i] = map[string]interface{}{
			"id":    user.ID,
			"name":  user.Name,
			"value": user.ID,
		}
	}

	// Fetch services
	services, err := ListPagerDutyServices(ctx, client)
	if err != nil {
		return nil, err
	}

	serviceValues := make([]interface{}, len(services))
	for i, service := range services {
		serviceValues[i] = map[string]interface{}{
			"id":    service.ID,
			"name":  service.Name,
			"value": service.ID,
		}
	}

	// Format the data
	template := Template{
		Name: "PagerDuty Incident",
		Fields: map[string]FieldInfo{
			"assignee": {
				AllowedValues: assigneeValues,
				Key:           "assignee",
				Name:          "Assignee",
				Required:      false,
				Type:          "select",
			},
			"service": {
				AllowedValues: serviceValues,
				Key:           "service",
				Name:          "Service",
				Required:      true,
				Type:          "select",
			},
			// PagerDuty incidents have exactly two urgencies (high/low). Tagged as
			// the severity source so the static Severity dropdown renders it and
			// CreatePagerDutyIncident maps ticket.Severity -> incident.Urgency.
			"urgency": {
				AllowedValues: []interface{}{
					map[string]interface{}{"id": "high", "name": "High", "value": "high"},
					map[string]interface{}{"id": "low", "name": "Low", "value": "low"},
				},
				Key:      "urgency",
				Name:     "Urgency",
				Required: false,
				Type:     "select",
				Group:    FieldGroupSeverity,
			},
			"summary": {
				AllowedValues: nil,
				Key:           "summary",
				Name:          "Summary",
				Required:      true,
				Type:          "string",
				Group:         FieldGroupTitle,
			},
			"description": {
				AllowedValues: nil,
				Key:           "description",
				Name:          "Description",
				Required:      false,
				Type:          "string",
				Group:         FieldGroupDescription,
			},
		},
	}

	// Match the Jira/GitHub shape: {"data": [Template, ...]}.
	return map[string]interface{}{"data": []Template{template}}, nil
}

func AddPagerDutyIncidentComment(ctx *gin.Context, configuration models.TicketConfigurations, ticket models.Ticket) error {
	client := clients.CreatePagerdutyClient(configuration.Password)
	if client == nil {
		return fmt.Errorf("failed to create PagerDuty client for incident %s (integration %s)", ticket.TicketID, configuration.ID)
	}

	// Resolve to API ID — new tickets already store the alphanumeric API ID,
	// but old tickets may have stored a numeric incident number.
	apiID, err := resolveIncidentAPIID(ctx, client, ticket.TicketID)
	if err != nil {
		return fmt.Errorf("failed to resolve PagerDuty incident for comment: %w", err)
	}

	noteBody := ticket.Comment
	if noteBody == "" {
		noteBody = fmt.Sprintf(
			"Found *%s* again at *%s*\n\n*Description:*\n%s",
			ticket.Title,
			time.Now().Format("02 Jan 2006 15:04:05"),
			ticket.Description,
		)
	}

	note := pagerduty.IncidentNote{
		Content: noteBody,
		User: pagerduty.APIObject{
			Summary: configuration.Username,
			Type:    "user_reference",
		},
	}

	_, err = client.CreateIncidentNoteWithContext(ctx, apiID, note)
	if err != nil {
		slog.Error("failed to create PagerDuty incident note",
			"incidentID", ticket.TicketID,
			"error", err,
		)
		return fmt.Errorf("failed to create PagerDuty note for incident %s: %w", ticket.TicketID, err)
	}

	slog.Info("PagerDuty incident note added successfully", "incidentID", ticket.TicketID)
	return nil
}
